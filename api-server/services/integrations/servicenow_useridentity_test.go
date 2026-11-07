package integrations

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	tableapi "github.com/michaeldcanady/servicenow-sdk-go/table-api"
	"nudgebee/services/integrations/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ServiceNow must be discoverable as a core.UserLister so identity sync pulls its users.
func TestServiceNow_ImplementsUserLister(t *testing.T) {
	var _ core.UserLister = ServiceNow{}

	intg, found := core.GetIntegration(IntegrationServiceNow)
	assert.True(t, found, "servicenow must be registered")
	_, ok := intg.(core.UserLister)
	assert.True(t, ok, "servicenow must implement core.UserLister")
}

// newTestRecord builds a sys_user row the way the SDK models it. TableRecord is a
// struct rather than the plain map TableEntry used to be, so fields go in via
// SetValue instead of a composite literal.
func newTestRecord(t *testing.T, fields map[string]any) *tableapi.TableRecord {
	t.Helper()
	rec := tableapi.NewTableRecord()
	for k, v := range fields {
		assert.NoError(t, rec.SetValue(k, v))
	}
	return rec
}

func TestMapServiceNowUser(t *testing.T) {
	tests := []struct {
		name string
		row  map[string]any
		want core.ExternalUser
	}{
		{
			name: "full row auto-matches by email",
			row:  map[string]any{"sys_id": "abc123", "user_name": "jdoe", "email": "jdoe@example.com", "name": "John Doe"},
			want: core.ExternalUser{ID: "abc123", Username: "jdoe", Email: "jdoe@example.com", DisplayName: "John Doe"},
		},
		{
			name: "no email stays login-only",
			row:  map[string]any{"sys_id": "svc1", "user_name": "integration.user", "email": "", "name": "Integration User"},
			want: core.ExternalUser{ID: "svc1", Username: "integration.user", Email: "", DisplayName: "Integration User"},
		},
		{
			name: "trims whitespace and tolerates missing fields",
			row:  map[string]any{"sys_id": "  x9 ", "email": " a@b.com "},
			want: core.ExternalUser{ID: "x9", Username: "", Email: "a@b.com", DisplayName: ""},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, mapServiceNowUser(newTestRecord(t, tt.row)))
		})
	}
}

// A nil record must not panic — ListUsers skips nils, but the mapper is exported
// to the package and should stay total.
func TestMapServiceNowUser_NilRecord(t *testing.T) {
	assert.Equal(t, core.ExternalUser{}, mapServiceNowUser(nil))
}

// Offset paging is only safe over a stable order, so every page must ask for a
// sys_id sort, and the walk must continue until a short page.
func TestServiceNow_ListUsers_PagesInStableOrder(t *testing.T) {
	total := serviceNowUserPageSize + 3
	var queries []string
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasSuffix(r.URL.Path, "/table/sys_user") {
			http.NotFound(w, r)
			return
		}
		q := r.URL.Query()
		queries = append(queries, q.Get("sysparm_query"))
		offset, _ := strconv.Atoi(q.Get("sysparm_offset"))
		limit, _ := strconv.Atoi(q.Get("sysparm_limit"))
		rows := make([]string, 0, limit)
		for i := offset; i < total && i < offset+limit; i++ {
			rows = append(rows, fmt.Sprintf(`{"sys_id":"u%03d","user_name":"user%03d","email":"user%03d@example.com","name":"User %03d"}`, i, i, i, i))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":[` + strings.Join(rows, ",") + `]}`))
	}))
	defer ts.Close()
	orig := http.DefaultTransport
	http.DefaultTransport = ts.Client().Transport
	defer func() { http.DefaultTransport = orig }()

	users, err := ServiceNow{}.ListUsers(context.Background(), []core.IntegrationConfigValue{
		{Name: ServiceNowConfigUrl, Value: ts.URL},
		{Name: ServiceNowConfigUsername, Value: "u"},
		{Name: ServiceNowConfigPassword, Value: "p"},
	})
	assert.NoError(t, err)
	assert.Len(t, users, total)
	assert.Equal(t, []string{"active=true^ORDERBYsys_id", "active=true^ORDERBYsys_id"}, queries)
}

func TestNormalizeServiceNowURL(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		// A bare host used to work, because the old client prefixed "https://"
		// itself. The SDK's url.ParseRequestURI rejects it, so keep accepting it.
		{"bare host gets https", "acme.service-now.com", "https://acme.service-now.com"},
		{"already fully qualified", "https://acme.service-now.com", "https://acme.service-now.com"},
		// "{+baseurl}/api/now" is a reserved expansion, so a trailing slash would
		// otherwise produce "//api/now".
		{"trailing slash removed", "https://acme.service-now.com/", "https://acme.service-now.com"},
		{"several trailing slashes removed", "https://acme.service-now.com///", "https://acme.service-now.com"},
		{"surrounding whitespace removed", "  https://acme.service-now.com/  ", "https://acme.service-now.com"},
		{"explicit http preserved", "http://acme.service-now.com", "http://acme.service-now.com"},
		{"port preserved", "https://acme.service-now.com:8443/", "https://acme.service-now.com:8443"},
		{"subpath kept, trailing slash dropped", "https://acme.service-now.com/nav/", "https://acme.service-now.com/nav"},
		{"empty stays empty", "", ""},
		{"whitespace only stays empty", "   ", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, normalizeServiceNowURL(tt.in))
		})
	}
}

// Hitting the page safety cap while the source still returns full pages must flag
// the list incomplete rather than report it as the full user set.
func TestServiceNow_ListUsers_SafetyCapIsIncomplete(t *testing.T) {
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("sysparm_offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("sysparm_limit"))
		rows := make([]string, 0, limit)
		for i := offset; i < offset+limit; i++ {
			rows = append(rows, fmt.Sprintf(`{"sys_id":"u%d","user_name":"u%d","email":"u%d@example.com","name":"U"}`, i, i, i))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":[` + strings.Join(rows, ",") + `]}`))
	}))
	defer ts.Close()
	orig := http.DefaultTransport
	http.DefaultTransport = ts.Client().Transport
	defer func() { http.DefaultTransport = orig }()

	users, err := ServiceNow{}.ListUsers(context.Background(), []core.IntegrationConfigValue{
		{Name: ServiceNowConfigUrl, Value: ts.URL},
		{Name: ServiceNowConfigUsername, Value: "u"},
		{Name: ServiceNowConfigPassword, Value: "p"},
	})
	require.ErrorIs(t, err, core.ErrIncompleteUserList)
	assert.Len(t, users, serviceNowMaxPages*serviceNowUserPageSize)
}

// Read ACLs remove rows after the page window is taken, so a page can come back
// short or empty with more users after it. While ServiceNow sends a rel="next"
// link the walk must go on; it ends on the page that has none.
func TestServiceNow_ListUsers_ACLShortPagesFollowNextLink(t *testing.T) {
	const total = 2*serviceNowUserPageSize + 50
	// hidden reports whether a read ACL removes this row: most of page one, all of
	// page two.
	hidden := func(i int) bool {
		return (i >= 5 && i < serviceNowUserPageSize) || (i >= serviceNowUserPageSize && i < 2*serviceNowUserPageSize)
	}
	var offsets []int
	ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("sysparm_offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("sysparm_limit"))
		offsets = append(offsets, offset)
		rows := []string{}
		for i := offset; i < total && i < offset+limit; i++ {
			if !hidden(i) {
				rows = append(rows, fmt.Sprintf(`{"sys_id":"u%d","user_name":"u%d","email":"u%d@example.com","name":"U"}`, i, i, i))
			}
		}
		if offset+limit < total {
			next := fmt.Sprintf("https://%s/api/now/table/sys_user?sysparm_offset=%d&sysparm_limit=%d", r.Host, offset+limit, limit)
			w.Header().Set("Link", fmt.Sprintf(`<%s>;rel="next"`, next))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"result":[` + strings.Join(rows, ",") + `]}`))
	}))
	defer ts.Close()
	orig := http.DefaultTransport
	http.DefaultTransport = ts.Client().Transport
	defer func() { http.DefaultTransport = orig }()

	users, err := ServiceNow{}.ListUsers(context.Background(), []core.IntegrationConfigValue{
		{Name: ServiceNowConfigUrl, Value: ts.URL},
		{Name: ServiceNowConfigUsername, Value: "u"},
		{Name: ServiceNowConfigPassword, Value: "p"},
	})
	require.NoError(t, err)
	assert.Equal(t, []int{0, serviceNowUserPageSize, 2 * serviceNowUserPageSize}, offsets, "short and empty pages with a next link are read past")
	assert.Len(t, users, 5+50)
}

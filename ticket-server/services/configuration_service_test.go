package services

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"nudgebee/tickets-server/models"
	ticketmgr "nudgebee/tickets-server/services/ticket"

	"github.com/gin-gonic/gin"
	"github.com/google/go-github/v67/github"
	"github.com/lib/pq"
)

// A ticket-read-only Freshdesk key can read tickets but not list groups (403).
// validateFreshdeskConfigurationAndReturnMetadata must treat that as non-fatal so
// SyncConfigurations does not disable an otherwise-valid integration; it returns
// metadata with empty projects and no error.
func TestValidateFreshdeskMetadata_GroupListForbiddenIsNonFatal(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/tickets", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/api/v2/groups", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
	})
	stub := httptest.NewServer(mux)
	defer stub.Close()

	cfg := models.TicketConfigurations{URL: stub.URL, Password: "api-key-123", Tool: "freshdesk"}
	meta, err := validateFreshdeskConfigurationAndReturnMetadata(context.Background(), cfg)
	if err != nil {
		t.Fatalf("expected nil error when groups are forbidden for a read-only key, got %v", err)
	}
	projects, ok := meta[0]["projects"].([]models.Project)
	if !ok {
		t.Fatalf("expected a projects entry, got %#v", meta[0])
	}
	if len(projects) != 0 {
		t.Errorf("expected empty projects when group-list fails, got %d", len(projects))
	}
}

// A genuinely bad credential (ticket read returns 401) must still be fatal so the
// integration is correctly disabled.
func TestValidateFreshdeskMetadata_BadCredentialsIsFatal(t *testing.T) {
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer stub.Close()

	cfg := models.TicketConfigurations{URL: stub.URL, Password: "bad", Tool: "freshdesk"}
	if _, err := validateFreshdeskConfigurationAndReturnMetadata(context.Background(), cfg); err == nil {
		t.Fatal("expected an error when the ticket connectivity check returns 401")
	}
}

func freshdeskGroupsStub(t *testing.T, total, failPage, failStatus int) models.TicketConfigurations {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v2/tickets", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[]`))
	})
	mux.HandleFunc("/api/v2/groups", func(w http.ResponseWriter, r *http.Request) {
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		if page == failPage {
			w.WriteHeader(failStatus)
			return
		}
		rows := []map[string]any{}
		for i := (page - 1) * 100; i < min(page*100, total); i++ {
			rows = append(rows, map[string]any{"id": i + 1, "name": fmt.Sprintf("group %d", i+1)})
		}
		_ = json.NewEncoder(w).Encode(rows)
	})
	stub := httptest.NewServer(mux)
	t.Cleanup(stub.Close)
	return models.TicketConfigurations{URL: stub.URL, Password: "api-key-123", Tool: "freshdesk"}
}

func TestValidateFreshdeskMetadata_StoresEveryGroup(t *testing.T) {
	meta, err := validateFreshdeskConfigurationAndReturnMetadata(context.Background(), freshdeskGroupsStub(t, 230, 0, 0))
	if err != nil {
		t.Fatalf("validate error = %v", err)
	}
	projects, ok := meta[0]["projects"].([]models.Project)
	if !ok || len(projects) != 230 {
		t.Fatalf("projects = %d (ok=%v), want 230", len(projects), ok)
	}
}

// Returning metadata here is what overwrites the stored projects, so any
// failure short of the read-only key's 403 must return an error instead. It
// must also read as transient, or SyncConfigurations disables the integration.
func TestValidateFreshdeskMetadata_GroupFailureKeepsStoredProjects(t *testing.T) {
	cases := map[string]struct{ failPage, failStatus int }{
		"first page 500": {failPage: 1, failStatus: http.StatusInternalServerError},
		"later page 500": {failPage: 2, failStatus: http.StatusInternalServerError},
		"later page 403": {failPage: 2, failStatus: http.StatusForbidden},
		"later page 401": {failPage: 2, failStatus: http.StatusUnauthorized},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			meta, err := validateFreshdeskConfigurationAndReturnMetadata(context.Background(), freshdeskGroupsStub(t, 230, tc.failPage, tc.failStatus))
			if err == nil {
				t.Fatalf("expected an error, got metadata %#v", meta)
			}
			if meta != nil {
				t.Errorf("metadata = %#v, want nil so nothing is stored", meta)
			}
			if isAuthFailure(err) {
				t.Errorf("isAuthFailure(%v) = true, want a transient failure", err)
			}
		})
	}
}

func pagerDutyServicesStub(t *testing.T, total, failAtOffset int) models.TicketConfigurations {
	t.Helper()
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if offset == failAtOffset {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		rows := []map[string]string{}
		for i := offset; i < min(offset+limit, total); i++ {
			rows = append(rows, map[string]string{"id": fmt.Sprintf("P%d", i), "name": fmt.Sprintf("service %d", i)})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"services": rows, "limit": limit, "offset": offset, "more": offset+limit < total})
	}))
	t.Cleanup(stub.Close)
	return models.TicketConfigurations{URL: stub.URL, Password: "pd-token", Tool: "pagerduty"}
}

func TestValidatePagerDutyMetadata_StoresEveryService(t *testing.T) {
	meta, err := validatePagerDutyConfigurationAndReturnMetadata(context.Background(), pagerDutyServicesStub(t, 230, -1))
	if err != nil {
		t.Fatalf("validate error = %v", err)
	}
	projects, ok := meta[0]["projects"].([]models.Project)
	if !ok || len(projects) != 230 {
		t.Fatalf("projects = %d (ok=%v), want 230", len(projects), ok)
	}
}

func TestValidatePagerDutyMetadata_MidPagingFailureKeepsStoredProjects(t *testing.T) {
	meta, err := validatePagerDutyConfigurationAndReturnMetadata(context.Background(), pagerDutyServicesStub(t, 230, 100))
	if err == nil {
		t.Fatalf("expected an error, got metadata %#v", meta)
	}
	if meta != nil {
		t.Errorf("metadata = %#v, want nil so nothing is stored", meta)
	}
}

// fakeManager is a no-op TicketManager that counts GetCreateMeta calls so we can
// assert fetchCreateMetaCached serves the second call from cache.
type fakeManager struct{ calls int }

func (f *fakeManager) GetCreateMeta(_ *gin.Context, _ models.TicketConfigurations, _ string) (interface{}, error) {
	f.calls++
	return map[string]interface{}{"data": []interface{}{map[string]interface{}{"name": "Fake"}}}, nil
}

// Unused interface methods.
func (f *fakeManager) Create(_ *gin.Context, _ models.TicketConfigurations, t models.Ticket) (models.Ticket, error) {
	return t, nil
}
func (f *fakeManager) AddComment(_ *gin.Context, _ models.TicketConfigurations, _ models.Ticket) error {
	return nil
}
func (f *fakeManager) GetComments(_ *gin.Context, _ models.TicketConfigurations, _ string) ([]models.Comments, error) {
	return nil, nil
}
func (f *fakeManager) GetAttachment(_ *gin.Context, _ models.TicketConfigurations, _ string, _ string) (string, io.ReadCloser, error) {
	return "", nil, nil
}
func (f *fakeManager) Get(_ *gin.Context, _ models.TicketConfigurations, _ string) (*models.Ticket, error) {
	return nil, nil
}
func (f *fakeManager) Update(_ *gin.Context, _ models.TicketConfigurations, _ string, _ models.UpdateFields) error {
	return nil
}
func (f *fakeManager) Transition(_ *gin.Context, _ models.TicketConfigurations, _ string, _ string) error {
	return nil
}
func (f *fakeManager) List(_ *gin.Context, _ models.TicketConfigurations, _ models.ListParams) (*models.ListResult, error) {
	return nil, nil
}

func TestFetchCreateMetaCached(t *testing.T) {
	fake := &fakeManager{}
	const tool = "faketool_cachetest"
	ticketmgr.RegisterTicketManager(tool, fake)

	cfg := models.TicketConfigurations{ID: "cfg-cache-1", Tool: tool}
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())

	// fetchCreateMetaCached writes to a package-level cache keyed by cfg.ID, which
	// survives across repeated runs in the same process (e.g. `go test -count=N`).
	// Clear this key up front (and on cleanup) so the first fetch is a guaranteed
	// miss and the test stays hermetic regardless of run order or count.
	invalidateCreateMetaCache(cfg.ID)
	t.Cleanup(func() { invalidateCreateMetaCache(cfg.ID) })

	// First call: miss -> registry invoked, result cached.
	if _, err := fetchCreateMetaCached(ctx, cfg, "PROJ"); err != nil {
		t.Fatalf("first fetch errored: %v", err)
	}
	// Second call (same key): hit -> registry NOT invoked again.
	if _, err := fetchCreateMetaCached(ctx, cfg, "PROJ"); err != nil {
		t.Fatalf("second fetch errored: %v", err)
	}
	if fake.calls != 1 {
		t.Errorf("GetCreateMeta called %d times, want 1 (second should be cached)", fake.calls)
	}

	// Invalidation drops the entry; the next fetch hits the registry again.
	invalidateCreateMetaCache(cfg.ID)
	if _, err := fetchCreateMetaCached(ctx, cfg, "PROJ"); err != nil {
		t.Fatalf("post-invalidation fetch errored: %v", err)
	}
	if fake.calls != 2 {
		t.Errorf("GetCreateMeta called %d times after invalidation, want 2", fake.calls)
	}

	// Unknown tool surfaces a clear error rather than caching nonsense.
	if _, err := fetchCreateMetaCached(ctx, models.TicketConfigurations{ID: "x", Tool: "nope_tool"}, "P"); err == nil {
		t.Error("expected error for unregistered tool")
	}
}

// TestShouldRehydrateCredentials pins the id gate: a create (no id) must not
// rehydrate, so a token config can't inherit a same-named App's auth_type (#33173).
func TestShouldRehydrateCredentials(t *testing.T) {
	cases := []struct {
		name       string
		id         string
		password   string
		authType   string
		privateKey string
		want       bool
	}{
		{"create with token, no auth_type (the reported bug) -> no rehydrate", "", "ghp_pat", "", "", false},
		{"create with token and auth_type -> no rehydrate", "", "ghp_pat", "token", "", false},
		{"create with everything blank, no id -> no rehydrate", "", "", "", "", false},
		{"edit, password omitted -> rehydrate", "cfg-1", "", "token", "", true},
		{"edit, auth_type omitted -> rehydrate", "cfg-1", "ghp_pat", "", "", true},
		{"edit, both omitted -> rehydrate", "cfg-1", "", "", "", true},
		{"edit, both present -> no rehydrate", "cfg-1", "ghp_pat", "token", "", false},
		{"edit, GitHub App with key -> no rehydrate", "cfg-1", "42", "application", "pem", false},
		{"edit, GitHub App without key -> rehydrate to keep the stored key", "cfg-1", "42", "application", "", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldRehydrateCredentials(tc.id, tc.password, tc.authType, tc.privateKey); got != tc.want {
				t.Errorf("ShouldRehydrateCredentials(%q, %q, %q, key set=%v) = %v, want %v", tc.id, tc.password, tc.authType, tc.privateKey != "", got, tc.want)
			}
		})
	}
}

// TestDuplicateNameError: a 23505 becomes a friendly name-bearing message; every
// other error passes through as nil.
func TestDuplicateNameError(t *testing.T) {
	if err := duplicateNameError(&pq.Error{Code: "23505"}, "acme", "github"); err == nil {
		t.Fatal("expected a friendly error for a 23505 unique violation, got nil")
	} else if !strings.Contains(err.Error(), "acme") || !strings.Contains(err.Error(), "already exists") {
		t.Errorf("friendly error missing name/context: %q", err.Error())
	}

	if err := duplicateNameError(&pq.Error{Code: "23503"}, "acme", "github"); err != nil {
		t.Errorf("non-23505 pq error should pass through as nil, got %v", err)
	}
	if err := duplicateNameError(errors.New("connection refused"), "acme", "github"); err != nil {
		t.Errorf("non-pq error should pass through as nil, got %v", err)
	}
	if err := duplicateNameError(nil, "acme", "github"); err != nil {
		t.Errorf("nil error should pass through as nil, got %v", err)
	}
}

func TestInterpretServiceNowError(t *testing.T) {
	tests := []struct {
		name       string
		inputErr   error
		wantErrSub string
	}{
		{
			name:       "html content type error with factory registered",
			inputErr:   errors.New("content type text/html does not have a factory registered to be parsed"),
			wantErrSub: "received HTML response instead of JSON",
		},
		{
			name:       "html response error without factory registered keyword",
			inputErr:   errors.New("received text/html error page from gateway"),
			wantErrSub: "received HTML response instead of JSON",
		},
		{
			name:       "factory registered error without text/html keyword",
			inputErr:   errors.New("content type application/xml does not have a factory registered to be parsed"),
			wantErrSub: "received HTML response instead of JSON",
		},
		{
			name:       "401 unauthorized",
			inputErr:   errors.New("no error factory is registered for this code: 401"),
			wantErrSub: "servicenow authentication failed: invalid username or password",
		},
		{
			name:       "403 forbidden",
			inputErr:   errors.New("no error factory is registered for this code: 403"),
			wantErrSub: "servicenow authentication failed: user lacks permission to read the incident table",
		},
		{
			name:       "404 not found",
			inputErr:   errors.New("no error factory is registered for this code: 404"),
			wantErrSub: "servicenow connection failed: instance URL not found",
		},
		{
			name:       "other generic error wrapped",
			inputErr:   errors.New("connection timeout"),
			wantErrSub: "servicenow auth failed: connection timeout",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := interpretServiceNowError(tt.inputErr)
			if got == nil {
				t.Fatalf("expected error, got nil")
			}
			if !strings.Contains(got.Error(), tt.wantErrSub) {
				t.Errorf("interpretServiceNowError(%q) = %q, want substring %q", tt.inputErr.Error(), got.Error(), tt.wantErrSub)
			}
		})
	}
}

func TestIsGithubForbidden(t *testing.T) {
	forbidden := &github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusForbidden}}
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"plain 403", forbidden, true},
		{"wrapped 403", fmt.Errorf("list collaborators: %w", forbidden), true},
		{"404", &github.ErrorResponse{Response: &http.Response{StatusCode: http.StatusNotFound}}, false},
		{"no response", &github.ErrorResponse{}, false},
		{"primary rate limit", &github.RateLimitError{Response: &http.Response{StatusCode: http.StatusForbidden}}, false},
		{"secondary rate limit", &github.AbuseRateLimitError{Response: &http.Response{StatusCode: http.StatusForbidden}}, false},
		{"non-github error", errors.New("connection reset"), false},
		{"nil error", nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := isGithubForbidden(tc.err); got != tc.want {
				t.Errorf("isGithubForbidden() = %v, want %v", got, tc.want)
			}
		})
	}
}

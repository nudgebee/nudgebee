package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/services/security"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	actionKeyAccountA = "11111111-1111-1111-1111-111111111111"
	actionKeyAccountB = "22222222-2222-2222-2222-222222222222"
)

// triageKeyCaller is a caller in a tenant of accounts A and B, with the action's
// grant key recorded as buildContextFromPayload records it.
func triageKeyCaller(t *testing.T, key, extra string) *security.RequestContext {
	t.Helper()
	var sc security.SecurityContext
	raw := `{"TenantId":"tenant-1","UserId":"user-1","AccountIds":["` + actionKeyAccountA + `","` + actionKeyAccountB + `"]` + extra + `}`
	require.NoError(t, json.Unmarshal([]byte(raw), &sc))
	ctx := security.NewRequestContext(context.Background(), &sc, slog.Default(), nil, nil)
	ctx.SetActionPermission(key)
	return ctx
}

func triageKeyBoundGrant(account, key string) string {
	return `,"Roles":[],"ScopedCustomPermissions":{"` + account + `":{"` + key + `":true}}`
}

func triageKeyGinContext() (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	return c, rec
}

// The triage account check took only an events Read/Write grant, so the three
// events:Execute actions (dry-run classification, dry-run triage rule, confirm a
// remediation) refused the Execute grant the gateway admitted them on, bound or
// tenant-wide. It now also takes the action's own key.
func TestRequireTriageAccountAccessTakesTheActionsKey(t *testing.T) {
	adminReadonlyOfA := `,"Roles":["account_admin_readonly"],"ScopedEntityIds":{"account_admin_readonly":["` + actionKeyAccountA + `"]}`
	for _, tc := range []struct {
		name    string
		key     string
		extra   string
		account string
		access  security.SecurityAccessType
		allowed bool
	}{
		{"Execute grant bound to A, a read of A", "events:Execute", triageKeyBoundGrant(actionKeyAccountA, "events:Execute"), actionKeyAccountA, security.SecurityAccessTypeRead, true},
		{"Execute grant bound to A, a write to A", "events:Execute", triageKeyBoundGrant(actionKeyAccountA, "events:Execute"), actionKeyAccountA, security.SecurityAccessTypeUpdate, true},
		{"Execute grant bound to A, a read of B", "events:Execute", triageKeyBoundGrant(actionKeyAccountA, "events:Execute"), actionKeyAccountB, security.SecurityAccessTypeRead, false},
		{"Execute grant bound to A, a write to B", "events:Execute", triageKeyBoundGrant(actionKeyAccountA, "events:Execute"), actionKeyAccountB, security.SecurityAccessTypeUpdate, false},
		{"tenant-wide Execute grant, a write to B", "events:Execute", `,"Roles":[],"CustomPermissions":{"events:Execute":true}`, actionKeyAccountB, security.SecurityAccessTypeUpdate, true},
		{"Execute grant without the action's key", "", triageKeyBoundGrant(actionKeyAccountA, "events:Execute"), actionKeyAccountA, security.SecurityAccessTypeRead, false},
		{"another module's Execute grant", "events:Execute", triageKeyBoundGrant(actionKeyAccountA, "k8s:Execute"), actionKeyAccountA, security.SecurityAccessTypeRead, false},
		{"a Read key never authorizes a write", "events:Read", triageKeyBoundGrant(actionKeyAccountA, "events:Read"), actionKeyAccountA, security.SecurityAccessTypeUpdate, false},
		// The module path is unchanged: a Write grant on the module still writes.
		{"Write grant bound to A, under another key", "events:Execute", triageKeyBoundGrant(actionKeyAccountA, "events:Write"), actionKeyAccountA, security.SecurityAccessTypeUpdate, true},
		{"account_admin_readonly reads its account", "events:Execute", adminReadonlyOfA, actionKeyAccountA, security.SecurityAccessTypeRead, true},
		{"account_admin_readonly does not write", "events:Execute", adminReadonlyOfA, actionKeyAccountA, security.SecurityAccessTypeUpdate, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := triageKeyGinContext()
			got := requireTriageAccountAccess(c, triageKeyCaller(t, tc.key, tc.extra), tc.account, "events", tc.access)
			assert.Equal(t, tc.allowed, got)
			if !tc.allowed {
				assert.Equal(t, http.StatusForbidden, rec.Code)
			}
		})
	}
}

// incidents_list is classified incidents:Read, but its account filter looked for
// events grants: an incidents grant was refused and an events grant admitted.
// The filter now takes the action's module.
func TestReadableEventAccountsTakesTheActionsModule(t *testing.T) {
	const key = "incidents:Read"
	for _, tc := range []struct {
		name      string
		extra     string
		requested []string
		want      []string // nil: refused
	}{
		{"incidents grant bound to A reads A", triageKeyBoundGrant(actionKeyAccountA, key), []string{actionKeyAccountA}, []string{actionKeyAccountA}},
		{"incidents grant bound to A is refused B", triageKeyBoundGrant(actionKeyAccountA, key), []string{actionKeyAccountB}, nil},
		{"incidents grant bound to A, no account named", triageKeyBoundGrant(actionKeyAccountA, key), nil, []string{actionKeyAccountA}},
		{"an events grant is not an incidents grant", triageKeyBoundGrant(actionKeyAccountA, "events:Read"), []string{actionKeyAccountA}, nil},
		{"an events grant, no account named", triageKeyBoundGrant(actionKeyAccountA, "events:Read"), nil, nil},
		{"tenant-wide incidents grant, no account named: every account", `,"Roles":[],"CustomPermissions":{"incidents:Read":true}`, nil, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, rec := triageKeyGinContext()
			got, ok := readableEventAccounts(c, triageKeyCaller(t, key, tc.extra), "incidents", tc.requested)
			if tc.want == nil {
				assert.False(t, ok)
				assert.Equal(t, http.StatusForbidden, rec.Code)
				return
			}
			require.True(t, ok)
			assert.ElementsMatch(t, tc.want, got)
		})
	}
}

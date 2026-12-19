package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nudgebee/services/common"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const scopeTestOtherAccount = "22222222-2222-2222-2222-222222222222"

// scopeTestCallers: an account admin of one account of a two-account tenant, on
// the other account and on its own, and tenant_usage, which has no per-account
// scope and reaches every account of its tenant.
var scopeTestCallers = []struct {
	name    string
	context string
	account string
	refused bool
	usage   bool // the tenant_usage caller, which some handlers refuse
}{
	{"account admin, another account of the tenant", `"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + miscGrantAccount + `"]}`, scopeTestOtherAccount, true, false},
	{"account admin, its own account", `"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + miscGrantAccount + `"]}`, miscGrantAccount, false, false},
	{"tenant_usage, any account of the tenant", `"Roles":["tenant_usage"]`, scopeTestOtherAccount, false, true},
}

// serveAsCaller runs handler for action as a user of a tenant holding both test
// accounts, with the given role fields; the metastore has no expectations, so
// past the access check the handler fails on its first query.
func serveAsCaller(t *testing.T, handler func(*ActionRequest, *gin.Context), action string, input map[string]any, roles string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	mockMetastore(t)
	tenantId := "tenant-scope"
	userId := "user-" + strings.NewReplacer("/", "-", " ", "-").Replace(t.Name())
	sc := `{"TenantId":"` + tenantId + `","UserId":"` + userId + `","AccountIds":["` + miscGrantAccount + `","` + scopeTestOtherAccount + `"],` + roles + `}`
	require.NoError(t, common.CacheSet("security_context_v3", tenantId+":"+userId, []byte(sc)))
	t.Cleanup(func() { _ = common.CacheDelete("security_context_v3", tenantId+":"+userId) })

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/rpc/test", nil)
	c.Request.Header.Set("x-tenant-id", tenantId)
	c.Request.Header.Set("x-user-id", userId)
	handler(&ActionRequest{Action: ActionRequestAction{Name: action}, Input: input}, c)
	return rec
}

// insights_aggregate and the profile actions checked only that the account was
// the caller's tenant's, so an admin of one account read the insights of, and
// profiled pods on, another.
func TestInsightAndProfileActionsNeedTheAccount(t *testing.T) {
	actions := []struct {
		action  string
		handler func(*ActionRequest, *gin.Context)
		input   func(account string) map[string]any
		// usageRefused: the profile actions take CanAccessAccount, which
		// tenant_usage does not pass (#44142, profile_access_test.go).
		usageRefused bool
	}{
		{"insights_aggregate", func(a *ActionRequest, c *gin.Context) { handleInsights(a, c, nil, nil, slog.Default()) },
			func(account string) map[string]any {
				return map[string]any{"request": map[string]any{"account_id": account}}
			}, false},
		{"applications_execute_profile", func(a *ActionRequest, c *gin.Context) { handleApplicationEvent(a, c, nil, nil, slog.Default()) },
			func(account string) map[string]any {
				return map[string]any{"account_id": account, "namespace": "ns", "pod_name": "pod"}
			}, true},
		{"applications_get_profile_status", func(a *ActionRequest, c *gin.Context) { handleApplicationEvent(a, c, nil, nil, slog.Default()) },
			func(account string) map[string]any {
				return map[string]any{"account_id": account, "profile_id": "task-1"}
			}, true},
	}
	for _, a := range actions {
		for _, caller := range scopeTestCallers {
			t.Run(a.action+"/"+caller.name, func(t *testing.T) {
				rec := serveAsCaller(t, a.handler, a.action, a.input(caller.account), caller.context)
				want := caller.refused || (a.usageRefused && caller.usage)
				assert.Equal(t, want, rec.Code == http.StatusForbidden, "status %d body %s", rec.Code, rec.Body.String())
			})
		}
	}
}

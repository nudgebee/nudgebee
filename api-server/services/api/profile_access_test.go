package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/services/common"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Must match securityContextCacheNamespace in security/security_context.go.
const profileTestSecurityContextNs = "security_context_v3"

// A profile run starts a privileged debugger pod on the account, so it needs
// write access there; reading its status needs read access. The caller's
// context is seeded in the security-context cache, so no role lookup runs.
func TestProfileActionsRequireAccountAccess(t *testing.T) {
	gin.SetMode(gin.TestMode)
	readOnly := `{"TenantId":"` + accessTestTenant + `","UserId":"profile-readonly","AccountIds":["` + accessTestOwnAccount + `"],"Roles":["account_admin_readonly"],"ScopedEntityIds":{"account_admin_readonly":["` + accessTestOwnAccount + `"]}}`
	usage := `{"TenantId":"` + accessTestTenant + `","UserId":"profile-usage","AccountIds":["` + accessTestOwnAccount + `"],"Roles":["tenant_usage"]}`

	cases := []struct {
		name, userId, context, action string
		input                         map[string]any
		forbidden                     bool
	}{
		{"read-only admin cannot run a profile", "profile-readonly", readOnly, "applications_execute_profile", map[string]any{"account_id": accessTestOwnAccount, "namespace": "ns", "pod_name": "pod"}, true},
		{"tenant_usage cannot read a profile status", "profile-usage", usage, "applications_get_profile_status", map[string]any{"account_id": accessTestOwnAccount, "profile_id": "task-1"}, true},
		{"read-only admin can read a profile status", "profile-readonly", readOnly, "applications_get_profile_status", map[string]any{"account_id": accessTestOwnAccount, "profile_id": "task-1"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_ = mockMetastore(t)
			key := accessTestTenant + ":" + tc.userId
			require.NoError(t, common.CacheSet(profileTestSecurityContextNs, key, []byte(tc.context)))
			t.Cleanup(func() { _ = common.CacheDelete(profileTestSecurityContextNs, key) })

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/rpc/test", nil)
			c.Request.Header.Set("x-tenant-id", accessTestTenant)
			c.Request.Header.Set("x-user-id", tc.userId)

			handleApplicationEvent(&ActionRequest{Action: ActionRequestAction{Name: tc.action}, Input: tc.input}, c, nil, nil, slog.Default())

			if tc.forbidden {
				assert.Equal(t, http.StatusForbidden, rec.Code)
			} else {
				assert.NotEqual(t, http.StatusForbidden, rec.Code)
			}
		})
	}
}

package tenant

import (
	"context"
	"testing"

	"nudgebee/services/common"
	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The escalation these guards close: UpsertTenantAttributes / UpsertFeatureFlags
// are CanManage-gated, so a `tenants:Write` custom grant
// reaches them. Without the denylist that grant also carried "switch off
// entitlement metering" and "switch off K8s RBAC / dynamic RBAC itself".
func TestPrivilegedTenantAttributes(t *testing.T) {
	for _, name := range []string{
		"entitlement_bypass", "Entitlement_Bypass", "  entitlement_bypass  ",
		"allowed_domains", "Allowed_Domains", "auth_default_role", " AUTH_DEFAULT_ROLE ",
	} {
		if !isPrivilegedTenantAttribute(name) {
			t.Errorf("%q must require a tenant admin (case/whitespace must not bypass the check)", name)
		}
	}
	// Ordinary tenant config stays delegable — the denylist must not creep, or
	// the `tenants:Write` persona the feature exists for stops working.
	for _, name := range []string{"log_labels", "trace_labels", "connection_mode", "pod_right_sizing", ""} {
		if isPrivilegedTenantAttribute(name) {
			t.Errorf("%q is ordinary tenant config and must stay writable by a tenants:Write grant", name)
		}
	}
}

// #44752: a `tenants:Write` grant could set allowed_domains=["gmail.com"] and
// auth_default_role=tenant_admin, and every new Gmail sign-in joined the tenant
// as its admin. The keys that decide sign-in must be refused to the grant, on
// write and on delete, before anything reaches the database.
func TestSignInAttributesNeedTenantAdmin(t *testing.T) {
	const tenantId = "00000000-0000-0000-0000-0000000044a1"
	grantHolder := security.NewRequestContext(context.Background(),
		contextFor(t, `{"TenantId":"`+tenantId+`","UserId":"u-grant","Roles":[],"CustomPermissions":{"tenants:Write":true}}`),
		nil, nil, nil)
	tenantAdmin := security.NewRequestContext(context.Background(),
		contextFor(t, `{"TenantId":"`+tenantId+`","UserId":"u-admin","Roles":["tenant_admin"]}`),
		nil, nil, nil)
	require.True(t, grantHolder.GetSecurityContext().CanManage("tenants", "Write"), "fixture must hold the grant")
	require.False(t, grantHolder.GetSecurityContext().IsTenantAdmin(), "fixture must not be a tenant admin")

	assertForbidden := func(t *testing.T, err error) {
		t.Helper()
		var apiErr common.Error
		require.ErrorAs(t, err, &apiErr)
		assert.Equal(t, 403, apiErr.Code)
		require.NoError(t, ffMockDB.ExpectationsWereMet(), "a refused call must not touch the database")
	}

	for _, name := range []string{"auth_default_role", "allowed_domains", "Auth_Default_Role"} {
		t.Run("grant holder cannot write "+name, func(t *testing.T) {
			_, err := UpsertTenantAttributes(grantHolder, TenantAttributeUpsertRequest{
				Object: []AttributeObject{{Name: "log_labels", Value: "{}"}, {Name: name, Value: "tenant_admin"}},
			})
			assertForbidden(t, err)
		})
		t.Run("grant holder cannot delete "+name, func(t *testing.T) {
			_, err := DeleteTenantAttributes(grantHolder, TenantAttributeDeleteRequest{Names: []string{"log_labels", name}})
			assertForbidden(t, err)
		})
	}

	// The mock's driver name has no sqlx bindvar mapping, so Rebind leaves `?`.
	deleteQuery := "DELETE FROM tenant_attrs WHERE tenant_id = ? AND name IN (?)"

	t.Run("grant holder can still delete ordinary config", func(t *testing.T) {
		ffMockDB.ExpectExec(deleteQuery).WithArgs(tenantId, "log_labels").WillReturnResult(sqlmock.NewResult(0, 1))
		resp, err := DeleteTenantAttributes(grantHolder, TenantAttributeDeleteRequest{Names: []string{"log_labels"}})
		require.NoError(t, err)
		assert.Equal(t, int64(1), resp.AffectedRows)
		require.NoError(t, ffMockDB.ExpectationsWereMet())
	})

	t.Run("tenant admin can delete sign-in settings", func(t *testing.T) {
		ffMockDB.ExpectExec(deleteQuery).WithArgs(tenantId, "allowed_domains").WillReturnResult(sqlmock.NewResult(0, 1))
		_, err := DeleteTenantAttributes(tenantAdmin, TenantAttributeDeleteRequest{Names: []string{"allowed_domains"}})
		require.NoError(t, err)
		require.NoError(t, ffMockDB.ExpectationsWereMet())
	})
}

func TestPrivilegedFeatureFlags(t *testing.T) {
	// RBAC_K8S gates K8s RBAC enforcement; CUSTOM_ROLES is the switch for the
	// grant mechanism doing the checking, so a grant holder must not reach it.
	for _, id := range []string{FEATURE_RBACK_K8S_ACCESS, "CUSTOM_ROLES", "custom_roles", " rbac_k8s "} {
		if !isPrivilegedFeatureFlag(id) {
			t.Errorf("%q must require a tenant admin", id)
		}
	}
	for _, id := range []string{FEATURE_ANOMALY_DETECTION, ""} {
		if isPrivilegedFeatureFlag(id) {
			t.Errorf("%q is a product flag and must stay toggleable by a tenants:Write grant", id)
		}
	}
}

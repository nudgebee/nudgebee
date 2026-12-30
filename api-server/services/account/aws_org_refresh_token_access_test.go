package account

import (
	"encoding/json"
	"testing"

	"nudgebee/services/security"

	"github.com/stretchr/testify/require"
)

// Backend-side re-check for #43863: the gateway's custom-grant decision can be
// up to SESSION_CONTEXT_TTL_SECONDS stale after a role or grant is revoked,
// so aws_org_refresh_token must be re-verified against the fresh per-request
// security context, not trusted on the gateway's say-so alone.
func TestCanManageAwsOrg(t *testing.T) {
	ctx := func(raw string) *security.SecurityContext {
		var sc security.SecurityContext
		require.NoError(t, json.Unmarshal([]byte(raw), &sc))
		return &sc
	}

	if !CanManageAwsOrg(ctx(`{"TenantId":"t1","UserId":"u1","Roles":["tenant_admin"],"AccountIds":[]}`)) {
		t.Error("tenant_admin must be allowed")
	}
	if !CanManageAwsOrg(ctx(`{"TenantId":"t1","UserId":"u2","Roles":["account_admin"],"AccountIds":[]}`)) {
		t.Error("account_admin must be allowed, as actions.yaml permits it")
	}
	if !CanManageAwsOrg(ctx(`{"TenantId":"t1","UserId":"u3","Roles":[],"AccountIds":[],"CustomPermissions":{"aws:Execute":true}}`)) {
		t.Error("a tenant-wide aws:Execute grant must be allowed")
	}
	if CanManageAwsOrg(ctx(`{"TenantId":"t1","UserId":"u4","Roles":[],"AccountIds":[]}`)) {
		t.Error("a caller with no role and no grant must NOT be allowed — this is the #43863 revocation case")
	}
	if CanManageAwsOrg(nil) {
		t.Error("nil security context must NOT be allowed")
	}
	if CanManageAwsOrg(ctx(`{"TenantId":"t1","UserId":"u5","Roles":["account_admin_readonly"],"AccountIds":[]}`)) {
		t.Error("a read-only role must NOT be allowed to refresh the verification token")
	}
	if CanManageAwsOrg(ctx(`{"TenantId":"t1","UserId":"u6","Roles":[],"AccountIds":[],"CustomPermissions":{"ai_kbs:Write":true}}`)) {
		t.Error("a grant on a different module must NOT be allowed")
	}
}

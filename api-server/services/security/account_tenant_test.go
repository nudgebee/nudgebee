package security

import "testing"

// A super admin signed into one tenant must not reach another tenant's account
// from there: the handler would store the session tenant next to the foreign
// account. Only synthetic server contexts, which carry no tenant, skip
// the membership check.
func TestHasAccountAccess_SuperAdminStaysInTenant(t *testing.T) {
	const own = "11111111-1111-1111-1111-111111111111"
	const foreign = "22222222-2222-2222-2222-222222222222"

	full := &SecurityContext{tenantId: "t1", accountIds: []string{own}, roles: []string{AUTH_SUPER_ADMIN_FULL_ROLE}}
	if !full.HasAccountAccess(own, SecurityAccessTypeUpdate) {
		t.Error("super admin should write accounts of the tenant they are signed into")
	}
	if full.HasAccountAccess(foreign, SecurityAccessTypeRead) {
		t.Error("super admin must not reach another tenant's account without switching tenant")
	}

	readonly := &SecurityContext{tenantId: "t1", accountIds: []string{own}, roles: []string{AUTH_SUPER_ADMIN_READONLY_ROLE}}
	if !readonly.HasAccountAccess(own, SecurityAccessTypeRead) {
		t.Error("readonly super admin should read accounts of their tenant")
	}
	if readonly.HasAccountAccess(own, SecurityAccessTypeUpdate) {
		t.Error("readonly super admin must not write")
	}
	if readonly.HasAccountAccess(foreign, SecurityAccessTypeRead) {
		t.Error("readonly super admin must not read another tenant's account")
	}

	if !NewSecurityContextForSuperAdmin().HasAccountAccess(foreign, SecurityAccessTypeUpdate) {
		t.Error("server-internal context has no tenant and must keep its bypass")
	}
}

func TestIsTenantAccount(t *testing.T) {
	sc := &SecurityContext{tenantId: "t1", accountIds: []string{"a1"}}
	if !sc.IsTenantAccount("a1") {
		t.Error("a1 belongs to the tenant")
	}
	if sc.IsTenantAccount("b1") || sc.IsTenantAccount("") {
		t.Error("only the tenant's own accounts belong to it")
	}
	var missing *SecurityContext
	if missing.IsTenantAccount("a1") {
		t.Error("a nil security context must fail closed")
	}
}

// A read-only tenant admin who is also Account Admin of one account (directly or
// through a group) writes that account only; roles add up (#41073).
func TestHasAccountAccess_ReadOnlyTenantAdminWithAccountAdmin(t *testing.T) {
	const own = "11111111-1111-1111-1111-111111111111"
	const other = "33333333-3333-3333-3333-333333333333"

	both := &SecurityContext{
		tenantId:        "t1",
		accountIds:      []string{own, other},
		roles:           []string{AUTH_TENANT_READ_ADMIN_ROLE, AUTH_ACCOUNT_ADMIN_ROLE},
		scopedEntityIds: map[string][]string{AUTH_ACCOUNT_ADMIN_ROLE: {own}},
	}
	if !both.HasAccountAccess(own, SecurityAccessTypeUpdate) {
		t.Error("account admin of this account should write it despite the read-only tenant role")
	}
	if both.HasAccountAccess(other, SecurityAccessTypeUpdate) {
		t.Error("read-only tenant admin must not write an account they don't administer")
	}
	if !both.HasAccountAccess(other, SecurityAccessTypeRead) {
		t.Error("read-only tenant admin should still read every account")
	}

	readOnly := &SecurityContext{tenantId: "t1", accountIds: []string{own}, roles: []string{AUTH_TENANT_READ_ADMIN_ROLE}}
	if readOnly.HasAccountAccess(own, SecurityAccessTypeUpdate) {
		t.Error("read-only tenant admin with no account role must not write")
	}
}

package security

import (
	"testing"

	"nudgebee/services/internal/database"

	"github.com/DATA-DOG/go-sqlmock"
)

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

// An account onboarded after the caller's context was cached is missing from
// its account list for up to the cache TTL. A tenant-wide reader still reads it
// on a tenant_usage-open read: IsTenantAccount confirms it in the database. An
// account-scoped role gets no such fallback (it never named that account), and
// an account of another tenant is refused either way.
func TestCanReadAccountOrTenantUsage_FreshAccount(t *testing.T) {
	const tenant = "10000000-0000-4000-8000-000000000001"
	const cached = "11111111-1111-1111-1111-111111111111"
	const fresh = "22222222-2222-2222-2222-222222222222"
	db, mock, err := mockPg()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	t.Cleanup(func() { database.RegisterDatabaseManagerHook(database.Metastore, nil) })
	inTenant := func(found bool) {
		mock.ExpectQuery(`SELECT EXISTS \(SELECT 1 FROM cloud_accounts WHERE id = \$1::uuid AND tenant = \$2::uuid\)`).
			WithArgs(fresh, tenant).WillReturnRows(sqlmock.NewRows([]string{"exists"}).AddRow(found))
	}

	for _, role := range []string{AUTH_TENANT_ADMIN_ROLE, AUTH_TENANT_READ_ADMIN_ROLE, AUTH_TENANT_USAGE_ROLE} {
		sc := &SecurityContext{tenantId: tenant, accountIds: []string{cached}, roles: []string{role}}
		inTenant(true)
		if !sc.CanReadAccountOrTenantUsage(fresh) {
			t.Errorf("%s must read an account of the tenant missing from the cached list", role)
		}
		inTenant(false)
		if sc.CanReadAccountOrTenantUsage(fresh) {
			t.Errorf("%s must not read an account the tenant does not have", role)
		}
	}

	scoped := &SecurityContext{tenantId: tenant, accountIds: []string{cached}, roles: []string{AUTH_ACCOUNT_ADMIN_ROLE},
		scopedEntityIds: map[string][]string{AUTH_ACCOUNT_ADMIN_ROLE: {cached}}}
	if scoped.CanReadAccountOrTenantUsage(fresh) {
		t.Error("an account admin of another account must not read it")
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Error(err)
	}
}

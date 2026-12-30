package security

import (
	"nudgebee/services/internal/database"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
)

// The deployment-level kill switch must be answerable without a database — it is
// the escape hatch used when the metastore (or the flag rows themselves) are the
// problem, so it has to short-circuit before any query is attempted.
func TestCustomRolesEnabled_EnvKillSwitch(t *testing.T) {
	for _, value := range []string{"true", "TRUE", "True"} {
		t.Setenv(EnvDisableCustomRoles, value)
		if CustomRolesEnabled("11111111-1111-1111-1111-111111111111") {
			t.Fatalf("expected custom roles disabled with %s=%q", EnvDisableCustomRoles, value)
		}
	}
}

// An empty tenant id can never carry a per-tenant flag, so it resolves to off
// without touching the database (NewSecurityContextForSuperAdmin-style synthetic
// contexts have no tenant).
func TestCustomRolesEnabled_NoTenant(t *testing.T) {
	t.Setenv(EnvDisableCustomRoles, "")
	if CustomRolesEnabled("") {
		t.Fatal("expected custom roles disabled for an empty tenant id")
	}
}

// With no grants resolved (the state every tenant is in while the feature is
// off), the gate helpers must reduce to exactly their built-in-role behavior.
// This is the property the whole plug-and-play design rests on.
func TestGatesReduceToBuiltInRolesWithoutGrants(t *testing.T) {
	const acct = "22222222-2222-2222-2222-222222222222"

	admin := SecurityContext{tenantId: "t1", userId: "u1", roles: []string{AUTH_TENANT_ADMIN_ROLE}, accountIds: []string{acct}}
	if !admin.CanManage("notifications", "Write") {
		t.Fatal("tenant admin must still manage tenant config with no custom grants")
	}
	if !admin.CanReadAccountData(acct, "traces") {
		t.Fatal("tenant admin must still read account data with no custom grants")
	}

	accountRead := SecurityContext{
		tenantId:        "t1",
		userId:          "u2",
		roles:           []string{AUTH_ACCOUNT_READ_ADMIN_ROLE},
		accountIds:      []string{acct},
		scopedEntityIds: map[string][]string{AUTH_ACCOUNT_READ_ADMIN_ROLE: {acct}},
	}
	if accountRead.CanManage("notifications", "Write") {
		t.Fatal("a read-only account role must not manage tenant config")
	}
	if !accountRead.CanReadAccountData(acct, "traces") {
		t.Fatal("a read-only account role must keep reading its own account")
	}
	if accountRead.HasPermission("traces", "Read") {
		t.Fatal("HasPermission must be false with no resolved grants")
	}
	if len(accountRead.ScopedAccountIdsForModule("traces")) != 0 {
		t.Fatal("ScopedAccountIdsForModule must be empty with no resolved grants")
	}
	if len(accountRead.GetCustomPermissions()) != 0 || len(accountRead.GetScopedPermissionKeys()) != 0 {
		t.Fatal("no grant keys may be baked into the session with no resolved grants")
	}
}

// Account-scoped and integration-scoped assignment rows must land in their
// own, separate maps — not a shared map keyed blindly by entity_id regardless
// of entity_type, which would make an integration-scoped grant invisible to
// HasIntegrationScopedPermission (and, by accident of id-space overlap,
// visible to HasScopedPermission instead). An unrecognized entity_type must
// grant nothing rather than landing in either map.
func TestResolveCustomGrants_SplitsByEntityType(t *testing.T) {
	db, mock, err := mockPg()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	const acctId = "22222222-2222-2222-2222-222222222222"
	const integrationId = "33333333-3333-3333-3333-333333333333"
	mock.ExpectQuery("select crp.module").WillReturnRows(sqlmock.NewRows([]string{"module", "class", "etype", "eid", "integration_type"}).
		AddRow("integrations.postgresql", "Write", "", "", "").
		AddRow("integrations.postgresql", "Read", RBAC_ENTITY_TYPE_ACCOUNT, acctId, "").
		AddRow("integrations.postgresql", "Execute", RBAC_ENTITY_TYPE_INTEGRATION, integrationId, "postgresql").
		AddRow("notifications", "Write", "k8s_namespace", "some-namespace", ""))
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		t.Fatal(err)
	}
	perms, scoped, scopedIntegration, err := resolveCustomGrants(dbms, "t1", "u1")
	if err != nil {
		t.Fatal(err)
	}
	if !perms["integrations.postgresql:Write"] {
		t.Fatal("the tenant-global row must resolve as tenant-global")
	}
	if !scoped[acctId]["integrations.postgresql:Read"] {
		t.Fatal("the account-scoped row must land in the account map")
	}
	if scoped[acctId]["integrations.postgresql:Execute"] || scoped[integrationId] != nil {
		t.Fatal("the integration-scoped row must NOT land in the account map")
	}
	if !scopedIntegration[integrationId]["integrations.postgresql:Execute"] {
		t.Fatal("the integration-scoped row must land in the integration map")
	}
	if scopedIntegration[acctId] != nil {
		t.Fatal("the account-scoped row must NOT land in the integration map")
	}
	if len(perms) != 1 || len(scoped) != 1 || len(scopedIntegration) != 1 {
		t.Fatalf("an unrecognized entity_type must grant nothing: perms=%v scoped=%v scopedIntegration=%v", perms, scoped, scopedIntegration)
	}
}

// Only the entry's own type's grant lands in scopedIntegrationPermissions —
// an unrelated module (k8s:Write, bare integrations:Write) on the same
// binding does not.
func TestResolveCustomGrants_IntegrationScopeIgnoresUnrelatedModules(t *testing.T) {
	db, mock, err := mockPg()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	const integrationId = "33333333-3333-3333-3333-333333333333"
	mock.ExpectQuery("select crp.module").WillReturnRows(sqlmock.NewRows([]string{"module", "class", "etype", "eid", "integration_type"}).
		AddRow("integrations.datadog", "Write", RBAC_ENTITY_TYPE_INTEGRATION, integrationId, "datadog").
		AddRow("k8s", "Write", RBAC_ENTITY_TYPE_INTEGRATION, integrationId, "datadog").
		AddRow("integrations", "Write", RBAC_ENTITY_TYPE_INTEGRATION, integrationId, "datadog").
		AddRow("integrations.postgresql", "Write", RBAC_ENTITY_TYPE_INTEGRATION, integrationId, "datadog"))
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		t.Fatal(err)
	}
	_, _, scopedIntegration, err := resolveCustomGrants(dbms, "t1", "u1")
	if err != nil {
		t.Fatal(err)
	}
	if !scopedIntegration[integrationId]["integrations.datadog:Write"] {
		t.Fatal("the entry's own type grant must land in the integration map")
	}
	if len(scopedIntegration[integrationId]) != 1 {
		t.Fatalf("k8s:Write, bare integrations:Write and another type's grant must NOT land in the integration map, got %v", scopedIntegration[integrationId])
	}
}

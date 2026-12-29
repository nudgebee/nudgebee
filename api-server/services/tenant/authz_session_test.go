package tenant

import (
	"testing"

	"nudgebee/services/common"
	"nudgebee/services/security"
)

// buildSessionContext is the projection the Next.js session now loads instead of
// baking the same payload into the NextAuth cookie. The mapping below is the
// contract: get any bucket wrong and the UI silently grants or denies access.
func TestBuildSessionContext_ProjectsScopedRoles(t *testing.T) {
	const (
		writeAcct    = "11111111-1111-1111-1111-111111111111"
		readAcct     = "22222222-2222-2222-2222-222222222222"
		nsAcct       = "33333333-3333-3333-3333-333333333333"
		nsReadAcct   = "44444444-4444-4444-4444-444444444444"
		tenantOnly   = "55555555-5555-5555-5555-555555555555"
		unheldScoped = "66666666-6666-6666-6666-666666666666"
	)

	// AccountIds here is the tenant's FULL account list (SecurityContext
	// semantics) and deliberately includes accounts the user holds no scoped
	// role on — the projection must never leak it into SessionContext.AccountIds.
	wire := []byte(`{
		"TenantId": "t1",
		"UserId": "u1",
		"AccountIds": ["` + writeAcct + `", "` + readAcct + `", "` + tenantOnly + `"],
		"Roles": ["account_admin", "account_admin_readonly", "k8s_namespace_admin", "k8s_namespace_admin_readonly"],
		"ScopedEntityIds": {
			"account_admin": ["` + writeAcct + `"],
			"account_admin_readonly": ["` + readAcct + `"],
			"k8s_namespace_admin": ["` + nsAcct + `"],
			"k8s_namespace_admin_readonly": ["` + nsReadAcct + `"],
			"tenant_admin": ["` + unheldScoped + `"]
		},
		"K8sNamespaces": {"` + nsAcct + `": ["kube-system"]},
		"CustomPermissions": {"notifications:Write": true},
		"ScopedCustomPermissions": {"` + writeAcct + `": {"events:Read": true}},
		"ScopedIntegrationPermissions": {"pg-1": {"integrations.postgresql:Write": true}}
	}`)

	var sc security.SecurityContext
	if err := common.UnmarshalJson(wire, &sc); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}

	// Empty tenantId keeps CustomRolesEnabled DB-free (it short-circuits false).
	got := buildSessionContext("", &sc)

	assertIds(t, "AccountIds", got.AccountIds, []string{writeAcct})
	assertIds(t, "ReadOnlyAccountIds", got.ReadOnlyAccountIds, []string{readAcct})
	assertIds(t, "NamespacedAccountIds", got.NamespacedAccountIds, []string{nsAcct})
	assertIds(t, "NamespacedReadOnlyAccountIds", got.NamespacedReadOnlyAccountIds, []string{nsReadAcct})

	if len(got.K8sNamespaces[nsAcct]) != 1 || got.K8sNamespaces[nsAcct][0] != "kube-system" {
		t.Errorf("K8sNamespaces = %v, want {%s: [kube-system]}", got.K8sNamespaces, nsAcct)
	}

	// Tenant-global grants pass through bare; account-scoped and integration-scoped
	// ones both carry the prefix the gateway keys on.
	assertIds(t, "Permissions", got.Permissions, []string{
		"notifications:Write",
		security.ScopedPermissionPrefix + "events:Read",
		security.ScopedPermissionPrefix + "integrations.postgresql:Write",
	})

	// The per-account half of the scoped grant: which account it applies to.
	// Without it the UI's per-account gates (hasGrantOnAccount) answer false.
	if len(got.BoundGrants) != 1 {
		t.Errorf("BoundGrants = %v, want only %s", got.BoundGrants, writeAcct)
	}
	assertIds(t, "BoundGrants["+writeAcct+"]", got.BoundGrants[writeAcct], []string{"events:Read"})

	// The per-entry half of the integration-scoped grant: which integration it
	// applies to. Without it the UI's per-row gate (hasIntegrationScopedPermission,
	// the Edit/Delete menu in ListIntegrations.jsx) answers false for every row.
	if len(got.IntegrationBoundGrants) != 1 {
		t.Errorf("IntegrationBoundGrants = %v, want only pg-1", got.IntegrationBoundGrants)
	}
	assertIds(t, "IntegrationBoundGrants[pg-1]", got.IntegrationBoundGrants["pg-1"], []string{"integrations.postgresql:Write"})
}

// A role present in ScopedEntityIds but absent from Roles must project to an
// empty bucket — a stale scope entry is not a grant.
func TestBuildSessionContext_IgnoresScopesForRolesNotHeld(t *testing.T) {
	const acct = "11111111-1111-1111-1111-111111111111"

	wire := []byte(`{
		"TenantId": "t1",
		"UserId": "u1",
		"Roles": ["account_admin_readonly"],
		"ScopedEntityIds": {
			"account_admin": ["` + acct + `"],
			"account_admin_readonly": ["` + acct + `"]
		}
	}`)

	var sc security.SecurityContext
	if err := common.UnmarshalJson(wire, &sc); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}

	got := buildSessionContext("", &sc)
	if len(got.AccountIds) != 0 {
		t.Errorf("AccountIds = %v, want empty (account_admin is not held)", got.AccountIds)
	}
	assertIds(t, "ReadOnlyAccountIds", got.ReadOnlyAccountIds, []string{acct})
}

// Every slice must marshal as [] rather than null: the frontend spreads these
// arrays directly, and a null would read as "no grants" only by accident.
func TestBuildSessionContext_EmptyContextHasNoNilSlices(t *testing.T) {
	var sc security.SecurityContext
	if err := common.UnmarshalJson([]byte(`{"TenantId":"t1","UserId":"u1"}`), &sc); err != nil {
		t.Fatalf("unmarshal failed: %v", err)
	}

	got := buildSessionContext("", &sc)
	for name, ids := range map[string][]string{
		"AccountIds":                   got.AccountIds,
		"ReadOnlyAccountIds":           got.ReadOnlyAccountIds,
		"NamespacedAccountIds":         got.NamespacedAccountIds,
		"NamespacedReadOnlyAccountIds": got.NamespacedReadOnlyAccountIds,
		"Permissions":                  got.Permissions,
	} {
		if ids == nil {
			t.Errorf("%s is nil, want empty slice", name)
		}
	}
	if got.K8sNamespaces == nil {
		t.Error("K8sNamespaces is nil, want empty map")
	}
	if got.BoundGrants == nil {
		t.Error("BoundGrants is nil, want empty map")
	}
	if got.IntegrationBoundGrants == nil {
		t.Error("IntegrationBoundGrants is nil, want empty map")
	}
	if got.CustomRolesEnabled {
		t.Error("CustomRolesEnabled = true for an unresolvable tenant, want false")
	}
}

func assertIds(t *testing.T, field string, got []string, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s = %v, want %v", field, got, want)
		return
	}
	seen := map[string]bool{}
	for _, g := range got {
		seen[g] = true
	}
	for _, w := range want {
		if !seen[w] {
			t.Errorf("%s = %v, missing %q", field, got, w)
		}
	}
}

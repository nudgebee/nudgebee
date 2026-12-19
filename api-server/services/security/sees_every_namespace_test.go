package security

import "testing"

func TestSeesEveryNamespace(t *testing.T) {
	const a, b = "aaaaaaaa-0000-0000-0000-000000000000", "bbbbbbbb-0000-0000-0000-000000000000"
	user := func(roles []string, scoped map[string][]string, accounts ...string) *SecurityContext {
		return &SecurityContext{tenantId: "t", userId: "u", roles: roles, accountIds: accounts, scopedEntityIds: scoped}
	}
	only := func(role string, accounts ...string) *SecurityContext {
		return user([]string{role}, map[string][]string{role: accounts}, accounts...)
	}

	cases := []struct {
		name    string
		sc      *SecurityContext
		account string
		want    bool
	}{
		{"no context", nil, a, false},
		{"server-internal identity", NewSecurityContextForSuperAdmin(), a, false},
		{"tenant context with no user, built for a service call", &SecurityContext{tenantId: "t",
			roles: []string{AUTH_ACCOUNT_ADMIN_ROLE, AUTH_TENANT_ADMIN_ROLE}, accountIds: []string{a}, scopedEntityIds: map[string][]string{}}, a, false},
		{"super admin", only(AUTH_SUPER_ADMIN_FULL_ROLE, a), a, true},
		{"read-only super admin", only(AUTH_SUPER_ADMIN_READONLY_ROLE, a), a, true},
		{"tenant admin", only(AUTH_TENANT_ADMIN_ROLE, a), a, true},
		{"read-only tenant admin", only(AUTH_TENANT_READ_ADMIN_ROLE, a), a, true},
		{"tenant admin, on another tenant's account", only(AUTH_TENANT_ADMIN_ROLE, a), b, false},
		{"account admin", only(AUTH_ACCOUNT_ADMIN_ROLE, a), a, true},
		{"read-only account admin", only(AUTH_ACCOUNT_READ_ADMIN_ROLE, a), a, true},
		{"namespace admin", only(AUTH_K8S_NAMESPACE_ADMIN_ROLE, a), a, false},
		{"read-only namespace admin", only(AUTH_K8S_NAMESPACE_READ_ADMIN_ROLE, a), a, false},
		{"account admin on A, namespace admin on B: on A",
			user([]string{AUTH_ACCOUNT_ADMIN_ROLE, AUTH_K8S_NAMESPACE_ADMIN_ROLE},
				map[string][]string{AUTH_ACCOUNT_ADMIN_ROLE: {a}, AUTH_K8S_NAMESPACE_ADMIN_ROLE: {b}}, a, b), a, true},
		{"account admin on A, namespace admin on B: on B",
			user([]string{AUTH_ACCOUNT_ADMIN_ROLE, AUTH_K8S_NAMESPACE_ADMIN_ROLE},
				map[string][]string{AUTH_ACCOUNT_ADMIN_ROLE: {a}, AUTH_K8S_NAMESPACE_ADMIN_ROLE: {b}}, a, b), b, false},
		// The account role reads every namespace of the account, whatever else the user holds there.
		{"read-only account admin and namespace admin on the same account",
			user([]string{AUTH_ACCOUNT_READ_ADMIN_ROLE, AUTH_K8S_NAMESPACE_ADMIN_ROLE},
				map[string][]string{AUTH_ACCOUNT_READ_ADMIN_ROLE: {a}, AUTH_K8S_NAMESPACE_ADMIN_ROLE: {a}}, a), a, true},
		{"tenant-wide custom grant only", &SecurityContext{tenantId: "t", userId: "u", accountIds: []string{a},
			customPermissions: map[string]bool{"recommendations:Read": true}}, a, false},
		{"custom grant bound to the account", &SecurityContext{tenantId: "t", userId: "u", accountIds: []string{a},
			scopedCustomPermissions: map[string]map[string]bool{a: {"recommendations:Read": true}}}, a, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.sc.SeesEveryNamespace(tc.account); got != tc.want {
				t.Errorf("SeesEveryNamespace(%s) = %v, want %v", tc.account, got, tc.want)
			}
		})
	}
}

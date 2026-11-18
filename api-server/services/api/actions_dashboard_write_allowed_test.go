package api

import (
	"context"
	"encoding/json"
	"testing"

	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #44286: a custom role's dashboards:Write grant bound to one of the tenant's
// accounts must admit that account same as a tenant-wide grant or a built-in
// role would — dashboardWriteAllowed's per-account loop checked HasAccountAccess
// only and never saw a scoped custom-role grant.
func TestDashboardWriteAllowedHonoursScopedGrant(t *testing.T) {
	const accountA = "11111111-1111-1111-1111-111111111111"
	const accountB = "22222222-2222-2222-2222-222222222222"
	cases := map[string]struct {
		json  string
		allow bool
	}{
		"grant scoped to the tenant's only account": {
			json:  `{"AccountIds":["` + accountA + `"],"ScopedCustomPermissions":{"` + accountA + `":{"dashboards:Write":true}}}`,
			allow: true,
		},
		"grant scoped to one of several tenant accounts": {
			json:  `{"AccountIds":["` + accountA + `","` + accountB + `"],"ScopedCustomPermissions":{"` + accountB + `":{"dashboards:Write":true}}}`,
			allow: true,
		},
		"scoped grant for a different module": {
			json:  `{"AccountIds":["` + accountA + `"],"ScopedCustomPermissions":{"` + accountA + `":{"cloud:Write":true}}}`,
			allow: false,
		},
		"no grant at all": {
			json:  `{"AccountIds":["` + accountA + `"]}`,
			allow: false,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			sc := &security.SecurityContext{}
			require.NoError(t, json.Unmarshal([]byte(tc.json), sc))
			ctx := security.NewRequestContext(context.Background(), sc, nil, nil, nil)
			assert.Equal(t, tc.allow, dashboardWriteAllowed(ctx))
		})
	}
}

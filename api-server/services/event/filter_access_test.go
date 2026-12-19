package event

import (
	"context"
	"encoding/json"
	"log/slog"
	"testing"

	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The event filter values (and the triage sources built on them) honour an
// events grant bound to an account: it reads that account, is refused another,
// and with no account named reads exactly the accounts it is bound to.
func TestGetAccessibleAccountIDsHonoursBoundGrants(t *testing.T) {
	const (
		accountA = "11111111-1111-1111-1111-111111111111"
		accountB = "22222222-2222-2222-2222-222222222222"
		foreign  = "33333333-3333-3333-3333-333333333333" // another tenant's
	)
	caller := func(t *testing.T, extra string) *security.RequestContext {
		t.Helper()
		var sc security.SecurityContext
		raw := `{"TenantId":"t1","UserId":"u1","AccountIds":["` + accountA + `","` + accountB + `"]` + extra + `}`
		require.NoError(t, json.Unmarshal([]byte(raw), &sc))
		return security.NewRequestContext(context.Background(), &sc, slog.Default(), nil, nil)
	}
	boundToA := `,"ScopedCustomPermissions":{"` + accountA + `":{"events:Read":true}}`
	otherModuleBoundToA := `,"ScopedCustomPermissions":{"` + accountA + `":{"k8s:Read":true}}`
	tenantWide := `,"CustomPermissions":{"events:Read":true}`
	adminOfA := `,"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["` + accountA + `"]}`
	adminOfABoundToB := adminOfA + `,"ScopedCustomPermissions":{"` + accountB + `":{"events:Write":true}}`

	for _, tc := range []struct {
		name      string
		extra     string
		requested string
		want      []string // nil: refused
	}{
		{"grant bound to A reads A", boundToA, accountA, []string{accountA}},
		{"grant bound to A is refused B", boundToA, accountB, nil},
		{"grant bound to A, no account named", boundToA, "", []string{accountA}},
		{"another module's grant bound to A is refused A", otherModuleBoundToA, accountA, nil},
		{"another module's grant, no account named", otherModuleBoundToA, "", []string{}},
		{"tenant-wide grant reads B", tenantWide, accountB, []string{accountB}},
		{"tenant-wide grant is refused another tenant's account", tenantWide, foreign, nil},
		{"tenant-wide grant, no account named", tenantWide, "", []string{accountA, accountB}},
		{"account_admin of A is refused B", adminOfA, accountB, nil},
		{"account_admin of A, no account named", adminOfA, "", []string{accountA}},
		{"account_admin of A and a grant bound to B, no account named", adminOfABoundToB, "", []string{accountA, accountB}},
		{"no grant, no account named", "", "", []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requested *string
			if tc.requested != "" {
				requested = &tc.requested
			}
			got, err := getAccessibleAccountIDs(caller(t, tc.extra), requested)
			if tc.want == nil {
				assert.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.ElementsMatch(t, tc.want, got)
		})
	}
}

package security

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// A user with account_admin on A and a grant bound to B reads both accounts'
// data, not whichever check runs first (#43860).
func TestReadableAccountIdsUnionsRoleAndBoundAccounts(t *testing.T) {
	sc := SecurityContext{
		tenantId:        "t1",
		userId:          "u1",
		roles:           []string{AUTH_ACCOUNT_ADMIN_ROLE},
		accountIds:      []string{"acctA", "acctB", "acctC"},
		scopedEntityIds: map[string][]string{AUTH_ACCOUNT_ADMIN_ROLE: {"acctA"}},
		scopedCustomPermissions: map[string]map[string]bool{
			"acctB": {"ai_conversations:Read": true},
			"acctA": {"ai_conversations:Write": true},
			"acctC": {"events:Read": true},
		},
	}

	assert.Equal(t, []string{"acctA", "acctB"}, sc.ReadableAccountIds("ai_conversations"))
	assert.Equal(t, []string{"acctA", "acctC"}, sc.ReadableAccountIds("events"))
	assert.Equal(t, []string{"acctA"}, sc.ReadableAccountIds("traces"))
}

func TestReadableAccountIdsWithoutARoleIsTheBoundAccounts(t *testing.T) {
	sc := SecurityContext{
		tenantId:                "t1",
		userId:                  "u1",
		accountIds:              []string{"acctA", "acctB"},
		scopedCustomPermissions: map[string]map[string]bool{"acctB": {"events:Write": true}},
	}

	assert.Equal(t, []string{"acctB"}, sc.ReadableAccountIds("events"))
	assert.Empty(t, sc.ReadableAccountIds("traces"))
}

func TestListAccountIdsWithGrantsAddsTheBoundAccountsOnce(t *testing.T) {
	sc := SecurityContext{
		tenantId:        "t1",
		roles:           []string{AUTH_ACCOUNT_ADMIN_ROLE},
		accountIds:      []string{"acctA", "acctB", "acctC", "acctD"},
		scopedEntityIds: map[string][]string{AUTH_ACCOUNT_ADMIN_ROLE: {"acctD", "acctA"}},
		scopedCustomPermissions: map[string]map[string]bool{
			"acctC": {"events:Read": true},
			"acctA": {"events:Read": true},
			"acctB": {"events:Write": true},
		},
	}

	assert.Equal(t, []string{"acctD", "acctA", "acctB", "acctC"}, sc.ListAccountIdsWithGrants("events"),
		"the role's accounts first, then each bound account it lacks")
	assert.Equal(t, []string{"acctD", "acctA"}, sc.ListAccountIdsWithGrants("traces"))
	assert.Equal(t, []string{"acctA", "acctB", "acctC"}, sc.ScopedAccountIdsForModule("events"), "sorted, so the SQL filter is stable")

	// A tenant admin's ListAccountIds is the context's own slice.
	admin := SecurityContext{tenantId: "t1", roles: []string{AUTH_TENANT_ADMIN_ROLE}, accountIds: []string{"acctA", "acctB"}}
	ids := admin.ListAccountIdsWithGrants("events")
	ids[0] = "overwritten"
	assert.Equal(t, []string{"acctA", "acctB"}, admin.ListAccountIds(), "the union is a copy, not the context's slice")
}

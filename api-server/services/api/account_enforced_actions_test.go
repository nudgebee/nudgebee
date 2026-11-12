package api

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
)

// The gateway admits an account-bound grant for a custom-handler action only
// when actions.yaml flags it `account_enforced` (the handler checks every account
// it touches) or `account_agnostic` (it touches none) — app/src/lib/rpcGateway.ts.
// Each flagged api-server action must be a case of a grant table run against
// the matching callers: an account_enforced one is refused for a grant bound to
// another account, an account_agnostic one is admitted for it. The lists are
// exported by app/src/lib/__tests__/actionKeysExport.test.ts.
func TestAccountEnforcedActionsHaveABoundGrantCase(t *testing.T) {
	enforced := map[string]bool{}
	for _, cases := range [][]miscGrantCase{miscGrantCases, accountsBoundGrantCases, eventsBoundGrantCases} {
		for _, tc := range cases {
			enforced[tc.action] = true
		}
	}
	requireFlaggedCovered(t, "../security/account_enforced_actions.json", enforced, "account_enforced")
}

func TestAccountAgnosticActionsHaveABoundGrantCase(t *testing.T) {
	agnostic := map[string]bool{}
	for _, cases := range [][]miscGrantCase{accountsAgnosticCases, eventsAgnosticCases} {
		for _, tc := range cases {
			agnostic[tc.action] = true
		}
	}
	requireFlaggedCovered(t, "../security/account_agnostic_actions.json", agnostic, "account_agnostic")
}

// requireFlaggedCovered requires every api-server action of the ledger file to
// be covered, and every covered action to be flagged — a case for an unflagged
// action proves a refusal the gateway never lets the handler make.
func requireFlaggedCovered(t *testing.T, ledger string, covered map[string]bool, flag string) {
	t.Helper()
	raw, err := os.ReadFile(ledger)
	require.NoError(t, err)
	var flagged map[string]string
	require.NoError(t, json.Unmarshal(raw, &flagged))
	for action, service := range flagged {
		if service == "api-server" {
			require.True(t, covered[action], "%s is %s but has no case in a grant table", action, flag)
		}
	}
	for action := range covered {
		if flag == "account_agnostic" {
			require.Equal(t, "api-server", flagged[action], "%s has an %s case but is not flagged %s", action, flag, flag)
		}
	}
}

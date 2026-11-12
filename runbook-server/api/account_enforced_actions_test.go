package api

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// boundGrantPinOwners names the package whose pin test covers each family of
// flagged runbook-server actions. A family is pinned where its handlers' checks
// live: the bees in the enterprise bee package, the workflow actions in internal/workflow
// (both test their services directly), the autopilot here.
var boundGrantPinOwners = map[string]string{
	"bees_":         "the enterprise bee package TestAccountEnforcedActionsHaveABoundGrantCase",
	"workflow_":     "internal/workflow TestWorkflowFlaggedActionsHaveABoundGrantCase",
	"workflows_":    "internal/workflow TestWorkflowFlaggedActionsHaveABoundGrantCase",
	"executions_":   "internal/workflow TestWorkflowFlaggedActionsHaveABoundGrantCase",
	"autooptimize_": "api TestAutopilotFlaggedActionsHaveABoundGrantCase",
}

// The gateway admits a grant bound to an account for a custom-handler action
// only when actions.yaml flags it `account_enforced` or `account_agnostic`
// (app/src/lib/rpcGateway.ts), and each flag is vouched for by a bound-grant
// case in the package that owns the action's family. A flagged runbook-server
// action of any other family would be pinned nowhere.
func TestFlaggedRunbookActionsHaveAPinOwner(t *testing.T) {
	for _, ledger := range []string{
		"../services/security/account_enforced_actions.json",
		"../services/security/account_agnostic_actions.json",
	} {
		for action := range runbookFlagged(t, ledger) {
			owned := false
			for prefix := range boundGrantPinOwners {
				owned = owned || strings.HasPrefix(action, prefix)
			}
			assert.True(t, owned, "%s is flagged in %s but no package pins its family", action, ledger)
		}
	}
}

// Every flagged autopilot action is a route of TestGrantableActionsHonourCustomGrants,
// whose "on another account" callers pin the refusal, and every route there is
// flagged account_enforced. The handlers check the request's account
// (getActionRequestDetails) and the services check the row's
// (TestAutoOptimizeOfAnotherAccountIsRefused in services/optimizer).
func TestAutopilotFlaggedActionsHaveABoundGrantCase(t *testing.T) {
	enforced := runbookFlagged(t, "../services/security/account_enforced_actions.json")
	agnostic := runbookFlagged(t, "../services/security/account_agnostic_actions.json")
	covered := map[string]bool{}
	for _, route := range autopilotGrantRoutes {
		covered[route.action] = true
		assert.True(t, enforced[route.action], "%s has a bound-grant case but is not flagged account_enforced", route.action)
	}
	for action := range enforced {
		if strings.HasPrefix(action, "autooptimize_") {
			assert.True(t, covered[action], "%s is account_enforced but has no case in autopilotGrantRoutes", action)
		}
	}
	for action := range agnostic {
		assert.False(t, strings.HasPrefix(action, "autooptimize_"), "%s is account_agnostic but every autopilot action reads an account", action)
	}
}

// runbookFlagged reads the runbook-server actions of a flag ledger.
func runbookFlagged(t *testing.T, ledger string) map[string]bool {
	t.Helper()
	raw, err := os.ReadFile(ledger)
	require.NoError(t, err)
	var flagged map[string]string
	require.NoError(t, json.Unmarshal(raw, &flagged))
	out := map[string]bool{}
	for action, service := range flagged {
		if service == "runbook-server" {
			out[action] = true
		}
	}
	return out
}

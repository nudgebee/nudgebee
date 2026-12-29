//go:build e2e

// TestRunScopeIsolatesFiringsE2E drives a real Kubernetes workspace pod, so it
// needs a kubeconfig and a reachable cluster and is kept out of the default run.
//
//	cd llm/llm-server && set -a && source .env && set +a && \
//	  go test -v -tags=e2e ./workspace/ -run TestRunScopeIsolatesFiringsE2E
package workspace

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"testing"

	"nudgebee/llm/security"

	"github.com/stretchr/testify/require"
)

// One conversation, two runs, as an alert's conversation is reused for every
// firing. The control is the same workspace with no run scope — today's
// behaviour — which must show the first run's file to the second. That control
// is the point: if it does not reproduce, this test proves nothing.
func TestRunScopeIsolatesFiringsE2E(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelWarn}))
	base := security.NewRequestContext(context.Background(), nil, logger, nil, nil)

	accountID := os.Getenv("E2E_ACCOUNT_ID")
	conversationID := os.Getenv("E2E_CONVERSATION_ID")
	require.NotEmpty(t, accountID, "set E2E_ACCOUNT_ID")
	require.NotEmpty(t, conversationID, "set E2E_CONVERSATION_ID to a throwaway id")

	mgr := NewWorkspaceManager()
	t.Cleanup(func() {
		// Only what this test wrote, inside its own throwaway conversation. The
		// pod itself belongs to the account and is left alone.
		if _, err := mgr.ExecuteOrLazyCreate(base, accountID, conversationID,
			"rm -rf runs/e2e-firing-one runs/e2e-firing-two", map[string]string{}); err != nil {
			t.Logf("cleanup: could not remove the test run directories: %v", err)
		}
	})

	run := func(ctx *security.RequestContext, command string) string {
		out, err := mgr.ExecuteOrLazyCreate(ctx, accountID, conversationID, command, map[string]string{})
		require.NoError(t, err, "command %q", command)
		return out
	}

	firstRun := base.WithContext(WithRunScope(base.GetContext(), "e2e-firing-one"))
	secondRun := base.WithContext(WithRunScope(base.GetContext(), "e2e-firing-two"))

	// Firing one writes the file a later firing used to pick up.
	run(firstRun, "echo 'evidence from firing one' > firing_one_evidence.json")
	own := run(firstRun, "ls -la")
	require.Contains(t, own, "firing_one_evidence.json", "a run must see the file it just wrote")
	t.Logf("FIRING ONE, scoped, ls -la:\n%s", own)

	// Firing two, the fix: its own directory, so firing one's file is not there.
	scoped := run(secondRun, "ls -la")
	t.Logf("FIRING TWO, scoped, ls -la:\n%s", scoped)
	require.NotContains(t, scoped, "firing_one_evidence.json",
		"a later firing must not list an earlier firing's file")

	// Control, today's behaviour: the same workspace with no run scope sees both.
	control := run(base, "ls -R | head -n 40")
	t.Logf("CONTROL, unscoped, ls -R:\n%s", control)
	require.Contains(t, control, "firing_one_evidence.json",
		"control must reproduce: unscoped, the earlier firing's file is still there")
	require.True(t, strings.Contains(control, "runs"),
		"control should show the per-run directories the fix creates")
}

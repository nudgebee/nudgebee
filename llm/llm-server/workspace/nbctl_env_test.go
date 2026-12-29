package workspace

import (
	"net/http"
	"testing"
	"time"

	"nudgebee/llm/config"
	"nudgebee/llm/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAddNbctlEnvPointsAtTheProxy(t *testing.T) {
	prevURL := config.Config.LlmServerUrl
	t.Cleanup(func() { config.Config.LlmServerUrl = prevURL })
	config.Config.LlmServerUrl = "http://llm-server:8000/"

	env := map[string]string{}
	addNbctlEnv(env, "tok", "workspace-account", "target-account")
	assert.Equal(t, map[string]string{
		"NUDGEBEE_ENDPOINT":         "http://llm-server:8000/api/v1/workspace/nbctl",
		"NUDGEBEE_API_KEY":          "tok",
		"NUDGEBEE_ACCOUNT_ID":       "target-account",
		"NUDGEBEE_ENABLED_COMMANDS": "metrics,logs",
		"NUDGEBEE_HTTP_TIMEOUT":     "52s",
	}, env)
}

// A script that swallows nbctl's stderr turns refused or failed requests into an
// empty result; the command's report names them (#44718).
func TestNbctlOutcomeReport(t *testing.T) {
	prevMax := config.Config.LlmServerWorkspaceNbctlMaxRequests
	t.Cleanup(func() { config.Config.LlmServerWorkspaceNbctlMaxRequests = prevMax })
	config.Config.LlmServerWorkspaceNbctlMaxRequests = 30
	ctx := security.NewRequestContextForSuperAdmin()

	for i := 0; i < 30; i++ {
		RecordNbctlOutcome(ctx, "tok-a", "ok")
	}
	for i := 0; i < 244; i++ {
		RecordNbctlOutcome(ctx, "tok-a", "budget")
	}
	RecordNbctlOutcome(ctx, "tok-a", "backend_error")
	RecordNbctlOutcome(ctx, "tok-b", "ok")

	out := appendNbctlReport(ctx, "Found 0 devices\n", "tok-a")
	stdout, report := SplitNbctlReport(out)
	assert.Equal(t, "Found 0 devices\n", stdout)
	assert.Contains(t, report, "245 of the 275 nbctl requests in this command returned no data")
	assert.Contains(t, report, "244 refused because the command used up its limit of 30 nbctl requests")
	assert.Contains(t, report, "1 failed at the metrics or logs backend")
	assert.Contains(t, report, "never as empty, zero or absent")
	assert.Contains(t, report, "one query with a selector")

	assert.Empty(t, TakeNbctlReport(ctx, "tok-a"), "a report is read once")
	assert.Equal(t, "ok", appendNbctlReport(ctx, "ok", "tok-b"), "no report when every request returned data")
	assert.Equal(t, "ok", appendNbctlReport(ctx, "ok", "tok-none"), "no report for a command that ran no nbctl")

	RecordNbctlOutcome(ctx, "tok-c", "refused_account")
	report = TakeNbctlReport(ctx, "tok-c")
	assert.Contains(t, report, "1 of the 1 nbctl requests")
	assert.NotContains(t, report, "one query with a selector", "fewer requests is advice for limit refusals only")
}

func TestCommandEnvNeverSendsTheReportRequestToThePod(t *testing.T) {
	executionTokenTestSetup(t)
	w := &workspaceManager{httpClient: &http.Client{Timeout: 60 * time.Second}}
	ctx := security.NewRequestContextForTenantAccountAdmin("t1", "u1", []string{"ws-acct"})
	env, err := w.commandEnv(ctx, "ws-acct", "conv-1", map[string]string{ENV_NB_NBCTL_REPORT: "1"})
	require.NoError(t, err)
	_, leaked := env[ENV_NB_NBCTL_REPORT]
	assert.False(t, leaked)
}

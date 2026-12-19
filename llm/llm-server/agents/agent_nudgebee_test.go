package agents

import (
	"fmt"
	"strings"
	"testing"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNudgebeeAgentRegistrationAndAlias(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	for _, name := range []string{"nudgebee", "nubi"} {
		agent, ok := core.GetNBAgent(ctx, name, "account-1", "")
		require.True(t, ok, "%s must resolve", name)
		assert.Equal(t, NudgebeeAgentName, agent.GetName())
	}
	assert.True(t, core.IsSystemAgentAlias("nubi"))
}

func TestNudgebeeAgentToolAllowlist(t *testing.T) {
	agent := newNudgebeeAgent("account-1")
	got := map[string]bool{}
	for _, tool := range agent.GetSupportedTools(security.NewRequestContextForSuperAdmin()) {
		got[tool.Name()] = true
	}
	want := []string{
		tools.ToolNudgebeeDocsSearch,
		tools.ToolNudgebeeAccountsList,
		tools.ToolNudgebeeAccountsCount,
		tools.ToolNudgebeeAccountGet,
		tools.ToolNudgebeeIntegrationsList,
		tools.ToolNudgebeeIntegrationsCount,
		tools.ToolNudgebeeIntegrationGetStatus,
		tools.ToolNudgebeeIntegrationDiagnose,
		tools.ToolNudgebeeAgentHealthGet,
		tools.ToolNudgebeeNotificationDeliveriesList,
		tools.ToolNudgebeeNotificationRulesList,
	}
	assert.Len(t, got, len(want))
	for _, name := range want {
		assert.True(t, got[name], "missing tool %s", name)
	}
}

func TestNudgebeeAgentEffectiveToolSurfaceIsClosed(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	agent := newNudgebeeAgent("account-1")
	supported := agent.GetSupportedTools(ctx)
	effective := core.FilterAndInjectDefaultTools(
		"account-1",
		agent,
		"<skill-lists>must not enable default skills</skill-lists>",
		supported,
		toolcore.AgentCapabilities{},
	)

	got := make([]string, 0, len(effective))
	for _, tool := range effective {
		got = append(got, tool.Name())
	}
	assert.Len(t, got, 11)
	assert.NotContains(t, got, toolcore.ToolExecuteShellCommand)
	assert.NotContains(t, got, tools.LoadSkillsToolName)
}

func TestNudgebeeAgentUsesBoundedNonInvestigationPlanner(t *testing.T) {
	agent := newNudgebeeAgent("account-1")
	optOut, ok := interface{}(agent).(core.DefaultToolsOptOut)
	require.True(t, ok)
	assert.True(t, optOut.OptOutDefaultTools())
	assert.False(t, agent.GetNotebookEnabled())
	assert.Equal(t, 4, agent.GetMaxIterations())
}

func TestNudgebeeAgentPromptSeparatesDocsFromLiveState(t *testing.T) {
	prompt := newNudgebeeAgent("account-1").GetSystemPrompt(nil, core.NBAgentRequest{})
	text := strings.Join(prompt.Instructions, "\n") + "\n" + strings.Join(prompt.Constraints, "\n")
	assert.Contains(t, text, tools.ToolNudgebeeDocsSearch)
	assert.Contains(t, text, tools.ToolNudgebeeIntegrationGetStatus)
	assert.Contains(t, text, tools.ToolNudgebeeIntegrationDiagnose)
	assert.Contains(t, text, "Never answer current state from documentation")
	assert.Contains(t, text, "do not infer that a disabled match is the one the user meant")
	assert.Contains(t, text, "If nudgebee_integration_diagnose returns an error, stop")
	assert.Contains(t, text, "test_status not_supported")
	assert.Contains(t, text, "connectivity was not tested")
	assert.Contains(t, text, tools.ToolNudgebeeAgentHealthGet)
	assert.Contains(t, text, "authoritative over the user's premise")
	assert.Contains(t, text, "deployment_model, overall_health, health_signal, and feature_health")
	assert.Contains(t, text, "do not enumerate Kubernetes feature names as missing")
	assert.Contains(t, text, "only when the relevant row, synchronization feature, or datasource returns health_error.reason_code")
	assert.Contains(t, text, "report synchronization_health per feature")
	assert.Contains(t, text, "report the heartbeat separately from datasource_health")
	assert.Contains(t, text, "Call nudgebee_agent_health_get exactly once without account_id")
	assert.Contains(t, text, "Do not call account or integration inventory tools")
	assert.Contains(t, text, "does not apply to a question about one configured integration")
	assert.Contains(t, text, "raw status and last_connected_at are compatibility fields")
	assert.Contains(t, text, "use its reason_code instead of interpreting status_message")
	assert.Contains(t, text, "Documentation may explain possible checks, but it does not prove")
	assert.Contains(t, text, "Never broaden a current-account health question")
	assert.Contains(t, text, "server-managed OpenCost")
	assert.Contains(t, text, "updated_at only as the time the integration record was last updated")
	assert.Contains(t, text, "Never invent or accept a tenant id")
	assert.Contains(t, text, "answer from its health field")
	assert.Contains(t, text, "Never equate enabled with healthy")
	assert.Contains(t, text, "When health is unknown, say no stored signal covers it and offer to run a diagnosis")
	assert.Contains(t, text, "Don't run one unless the user asks why it isn't working or connected")
	assert.Contains(t, text, "When the user explicitly asks why an integration is not working or connected, or explicitly asks to test its connection")
}

func TestGetAgentRoutesNudgebeeNamesToCanonicalAgent(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	for _, name := range []string{"nudgebee", "nubi", "NudgebeeAgent"} {
		agent, ok := getAgent(ctx, name, "account-1")
		require.True(t, ok)
		assert.Equal(t, NudgebeeAgentName, agent.GetName())
	}

	legacyDocs, ok := getAgent(ctx, "nudgebee_docs", "account-1")
	require.True(t, ok)
	assert.Equal(t, WebSearchAgentName, legacyDocs.GetName())
}

// TestGetAgentRoutesCloudOrchestratorsToThemselves pins that an explicit cloud
// orchestrator name (or its legacy *_debug alias) is not remapped to the
// account's default investigate agent.
func TestGetAgentRoutesCloudOrchestratorsToThemselves(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	tests := []struct {
		name string
		want string
	}{
		{name: "aws_orchestrator", want: "aws_orchestrator"},
		{name: "aws_debug", want: "aws_orchestrator"},
		{name: "gcp_orchestrator", want: "gcp_orchestrator"},
		{name: "Azure_Orchestrator", want: "azure_orchestrator"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			agent, ok := getAgent(ctx, tt.name, "account-1")
			require.True(t, ok)
			assert.Equal(t, tt.want, agent.GetName())
		})
	}
}

func TestNudgebeeAgentPromptStatesWhetherRuntimeInspectionIsPossible(t *testing.T) {
	prompt := strings.Join(newNudgebeeAgent("account-1").GetSystemPrompt(security.NewRequestContextForSuperAdmin(), core.NBAgentRequest{}).Instructions, "\n")
	assert.Contains(t, prompt, "say whether runtime inspection is possible")
	assert.Contains(t, prompt, "commands cannot run on this cluster through Nudgebee")
	assert.Contains(t, prompt, "exact account and namespace")
}

// #42309: an orchestrator turned "Is my Prometheus integration working?" into
// the task "Diagnose integration prometheus and iteration-vm-prom", and the
// agent read that task as the user's explicit request to diagnose.
func TestNudgebeeDelegatedPromptCarriesUserQuestion(t *testing.T) {
	agent := newNudgebeeAgent("account-1")
	const userQuestion = "Is my Prometheus integration working?"

	cases := []struct {
		name    string
		request core.NBAgentRequest
		want    bool
	}{
		{"delegated task from a typed question", core.NBAgentRequest{Query: "Diagnose integration prometheus and iteration-vm-prom", OriginalQuery: userQuestion, OriginalQueryFromUser: true}, true},
		{"direct call", core.NBAgentRequest{Query: userQuestion}, false},
		{"task equals the question", core.NBAgentRequest{Query: userQuestion, OriginalQuery: userQuestion, OriginalQueryFromUser: true}, false},
		{"generated question (event investigation)", core.NBAgentRequest{Query: "Diagnose integration prometheus", OriginalQuery: "Investigate alert X", OriginalQueryFromUser: false}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			constraints := strings.Join(agent.GetSystemPrompt(nil, tc.request).Constraints, "\n")
			got := strings.Contains(constraints, fmt.Sprintf("%q", tc.request.OriginalQuery)) && strings.Contains(constraints, "nudgebee_integration_diagnose")
			if got != tc.want {
				t.Fatalf("user question in constraints = %v, want %v; constraints:\n%s", got, tc.want, constraints)
			}
		})
	}
}

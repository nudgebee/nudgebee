package agents

import (
	"strings"
	"testing"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/prompts"
)

// search_tools lists this agent beside the per-automation `automation_<name>` run
// tools. While its description advertised triggering, orchestrators delegated here to
// run an automation, and this agent paged every automation with workflow_list to find
// an ID — minutes per request. Guard the routing contract on both sides.
func TestWorkflowAgent_RoutesRunsToPerAutomationTools(t *testing.T) {
	t.Parallel()

	agent := newWorkflowAgent("test_account")
	desc := strings.ToLower(agent.GetDescription())
	assert.NotContains(t, desc, "trigger", "description must not advertise running automations")
	assert.Contains(t, desc, "automation_<name>", "description must point runs at the per-automation tools")

	ctx := security.NewRequestContextForTenantAccountAdmin("t", "u", []string{"test_account"})
	prompt := strings.Join(agent.GetSystemPrompt(ctx, core.NBAgentRequest{AccountId: "test_account"}).Instructions, "\n")
	assert.NotContains(t, prompt, "`workflow_list` finds the ID by name",
		"a named automation must be resolved with workflow_search, not by paging workflow_list")
	assert.Contains(t, prompt, "Do NOT hunt for it with `workflow_list`")
}

// Repro for issue #30120: the WorkflowAgent's "Configs" instruction contained
// a literal `{{ Configs.key_name }}` that Go's text/template parsed as a call
// to an undefined function `Configs`, making GetPromptTemplate.Format() fail
// silently. The empty systemMessage was then sent to Bedrock Converse, which
// rejected the request with `system[N].text` length-violation 400.
//
// The fix escapes the `{{ ... }}` literal in the instruction so Format renders
// the literal automation syntax the LLM expects.
func TestWorkflowAgent_SystemPromptRendersWithoutTemplateError(t *testing.T) {
	t.Parallel()

	agent := newWorkflowAgent("test_account")
	ctx := security.NewRequestContextForTenantAccountAdmin("t", "u", []string{"test_account"})

	basePrompt := agent.GetSystemPrompt(ctx, core.NBAgentRequest{AccountId: "test_account"})

	// Render via the same path the executor uses (executor.go:~428).
	rendered, err := core.GetPromptTemplate(basePrompt, core.NBAgentRequest{AccountId: "test_account"}, core.AgentPlannerTypeReAct3).
		Format(map[string]any{"history": ""})

	require.NoError(t, err, "Format must not fail on the WorkflowAgent's instructions")
	require.NotEmpty(t, strings.TrimSpace(rendered), "rendered system prompt must not be empty")

	// The LLM still needs to see the literal automation syntax `{{ Configs.key_name }}`.
	assert.Contains(t, rendered, "{{ Configs.key_name }}",
		"rendered prompt should contain the literal automation syntax the LLM expects")

	// Second-pass behaviour: planner_react_3.go must NOT route the already-rendered
	// systemMessage through Go's text/template a second time, otherwise literal
	// `{{ Configs.key_name }}` is re-parsed and FormatMessages fails with
	// `formatting system message: template parse failure: function "Configs" not defined`.
	// LiteralSystemMessage is the wrapper that bypasses templating for already-rendered content.
	secondRender, err := core.LiteralSystemMessage{Content: rendered}.FormatMessages(map[string]any{})
	require.NoError(t, err, "LiteralSystemMessage must not re-render rendered content")
	require.Len(t, secondRender, 1)
	assert.Contains(t, secondRender[0].GetContent(), "{{ Configs.key_name }}",
		"the literal automation syntax must reach the LLM unchanged")

	// Sanity: confirm the old NewSystemMessagePromptTemplate path would still fail on the
	// rendered content — this is what the LiteralSystemMessage swap protects against.
	_, errOld := prompts.NewSystemMessagePromptTemplate(rendered, []string{}).
		FormatMessages(map[string]any{})
	require.Error(t, errOld, "guardrail: pre-fix path must still fail so we notice if behaviour drifts")
	assert.Contains(t, errOld.Error(), `function "Configs" not defined`)
}

// withAIDryRun sets the tenant's AI_WORKFLOW_DRY_RUN flag for the test. Tests using it
// must not be parallel: they swap a package var.
func withAIDryRun(t *testing.T, on bool) {
	t.Helper()
	prev := tools.AIDryRunEnabled
	tools.AIDryRunEnabled = func(*security.RequestContext) bool { return on }
	t.Cleanup(func() { tools.AIDryRunEnabled = prev })
}

// #42752: with the tenant flag off, the agent's prompt neither describes nor offers a
// dry run, and points the next step at publishing. The tool itself is removed for
// every agent by core.applyAIDryRunPolicy.
func TestWorkflowAgent_DryRunFollowsTenantFlag(t *testing.T) {
	agent := newWorkflowAgent("test_account")
	ctx := security.NewRequestContextForTenantAccountAdmin("t", "u", []string{"test_account"})
	request := core.NBAgentRequest{AccountId: "test_account"}

	withAIDryRun(t, false)
	assert.NotContains(t, workflowAgentToolNames(agent, ctx), tools.ToolWorkflowDryRun)
	off := agent.GetSystemPrompt(ctx, request)
	offText := strings.Join(off.Instructions, "\n")
	assert.NotContains(t, offText, "workflow_dry_run")
	assert.NotRegexp(t, `(?i)dry[-_]run`, offText)
	assert.Contains(t, offText, "use them only when the user explicitly asks for a real run")
	assert.NotContains(t, off.ToolUsage, tools.ToolWorkflowDryRun)
	assert.Contains(t, offText, "offer to publish a version")
	assert.Contains(t, offText, "`workflow_trigger`", "the rest of the prompt stays")

	withAIDryRun(t, true)
	assert.Contains(t, workflowAgentToolNames(agent, ctx), tools.ToolWorkflowDryRun)
	on := agent.GetSystemPrompt(ctx, request)
	assert.Contains(t, strings.Join(on.Instructions, "\n"), "workflow_dry_run")
	assert.Contains(t, on.ToolUsage, tools.ToolWorkflowDryRun)
}

// The user's own automation is kept whole when the flag is off, even if it mentions dry_run.
func TestWorkflowAgent_DryRunFlagOffKeepsTheAutomationContext(t *testing.T) {
	withAIDryRun(t, false)
	agent := newWorkflowAgent("test_account")
	ctx := security.NewRequestContextForTenantAccountAdmin("t", "u", []string{"test_account"})
	request := core.NBAgentRequest{AccountId: "test_account"}
	request.QueryConfig.WorkflowDefinition = map[string]any{"inputs": []any{map[string]any{"id": "dry_run", "type": "boolean"}}}

	prompt := strings.Join(agent.GetSystemPrompt(ctx, request).Instructions, "\n")
	assert.Contains(t, prompt, "Current Automation Context (unsaved)")
	assert.Contains(t, prompt, `"id":"dry_run"`)
}

func workflowAgentToolNames(agent WorkflowAgent, ctx *security.RequestContext) []string {
	var names []string
	for _, tool := range agent.GetSupportedTools(ctx) {
		names = append(names, tool.Name())
	}
	return names
}

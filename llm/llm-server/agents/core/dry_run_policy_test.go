package core

import (
	"testing"

	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
)

func withAIDryRunFlag(t *testing.T, on bool) {
	t.Helper()
	prev := tools.AIDryRunEnabled
	tools.AIDryRunEnabled = func(*security.RequestContext) bool { return on }
	t.Cleanup(func() { tools.AIDryRunEnabled = prev })
}

// #42752: with the tenant flag off, no agent (the router included) is handed the
// dry-run tool, and each is told not to swap in a real run.
func TestApplyAIDryRunPolicy(t *testing.T) {
	ctx := security.NewRequestContextForTenantAccountAdmin("t", "u", []string{"a"})
	dryRun := &stubTool{name: tools.ToolWorkflowDryRun}
	trigger := &stubTool{name: tools.ToolWorkflowTrigger}

	withAIDryRunFlag(t, false)
	shared := []string{"other_tool"}
	off := NBAgentRequest{AgentInstructions: "always-on skill", Capabilities: toolcore.AgentCapabilities{DisabledTools: shared[:1:1]}}
	applyAIDryRunPolicy(ctx, &off)
	assert.Equal(t, []string{tools.ToolWorkflowTrigger}, dryRunPolicyToolNames(FilterTools([]toolcore.NBTool{dryRun, trigger}, off.Capabilities)))
	assert.Contains(t, off.AgentInstructions, "always-on skill")
	assert.Contains(t, off.AgentInstructions, "Do NOT run the automation for real instead")
	assert.Equal(t, []string{"other_tool"}, shared, "the caller's slice is not written to")

	withAIDryRunFlag(t, true)
	on := NBAgentRequest{AgentInstructions: "always-on skill"}
	applyAIDryRunPolicy(ctx, &on)
	assert.Len(t, FilterTools([]toolcore.NBTool{dryRun, trigger}, on.Capabilities), 2)
	assert.Equal(t, "always-on skill", on.AgentInstructions)
}

func dryRunPolicyToolNames(list []toolcore.NBTool) []string {
	var names []string
	for _, t := range list {
		names = append(names, t.Name())
	}
	return names
}

// The account's own disabled_tools, carried in QueryConfig, still apply.
func TestApplyAIDryRunPolicyKeepsAccountDisabledTools(t *testing.T) {
	withAIDryRunFlag(t, false)
	ctx := security.NewRequestContextForTenantAccountAdmin("t", "u", []string{"a"})
	request := NBAgentRequest{Capabilities: toolcore.AgentCapabilities{AllowedTools: []string{"x"}}}
	request.QueryConfig.Capabilities = toolcore.AgentCapabilities{DisabledTools: []string{"postgres_query_execute"}}
	applyAIDryRunPolicy(ctx, &request)
	assert.ElementsMatch(t, []string{"postgres_query_execute", tools.ToolWorkflowDryRun}, request.Capabilities.DisabledTools)
	assert.Equal(t, []string{"x"}, request.Capabilities.AllowedTools)
}

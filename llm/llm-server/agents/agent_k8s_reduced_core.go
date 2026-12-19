package agents

import (
	"strings"

	"nudgebee/llm/config"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"

	"github.com/samber/lo"
)

// The reduced k8s core tool set is the on-demand-reach-back preloaded set used by the
// lean orchestrator (the production default): the core investigation tools plus
// search_tools + delegate_agent for reaching specialists on demand, instead of preloading
// the full specialist set. (It was previously also shared with the experimental
// @k8s_orchestrator_trim eval handle, since removed.)

// trimmedK8sCoreToolNames is the lean preloaded set. The conditional tail mirrors
// the production orchestrator's exactly (remediation/memory/followup) so the
// ONLY difference from the direct orchestrator is the removed specialist agents.
// search_tools is always registered, so it survives the enabled-filter; specialists are
// reached on-demand via search_tools + delegate_agent.
func trimmedK8sCoreToolNames() []string {
	names := []string{
		tools.ToolExecuteKubectlCommand,
		LogsAgentName,
		EventsAgentName,
		MetricsAgentName,
		TracesAgentName,
		// Resource discovery via the direct DB tools, NOT the resource_search agent
		// (removed, #32503 Phase 2): resource_search_execute resolves k8s resources
		// (with namespace) and cloud_resource_search_execute resolves cloud resources —
		// both over the unified cloud_resourses inventory in one query, no 12-30s LLM
		// agent / parallel fan-out. Both preloaded so the primary/hybrid k8s entrypoint
		// resolves cross-platform without the agent.
		tools.ToolResourceSearch,
		tools.ToolCloudResourceSearch,
		ServiceDependencyGraph,
		// Recommendation records come from the raw SQL tool, one hop and a
		// query: the tool carries the SQL and listing rules in its ToolPrompt.
		// finops (below) is the agent for cost analysis, resolution history
		// and every write on a recommendation.
		tools.ToolRecommendationExecuteSql,
		// websearch is preloaded so the model can ground error-message /
		// version-specific investigation questions ("what's the fix for X CVE",
		// "is Y a known bug in kubernetes 1.29") without needing to route via
		// search_tools + delegate_agent first. Parity with aws_lean which has
		// had websearch preloaded from day one; k8s/azure/gcp lean previously
		// omitted it, so error-shape lookups on those paths silently fell back
		// to the model's training knowledge.
		WebSearchAgentName,
		// finops is preloaded rather than reached on-demand: unmentioned cost/
		// spend questions default-route to this agent (the router reaches finops
		// only via @mention), and nothing steers the planner to search for it.
		FinOpsAgentName,
		// Unmentioned self-awareness questions arrive at the environment
		// orchestrator. Mount Nubi so its description can route delegation.
		NudgebeeAgentName,
		// code_analyzer is preloaded rather than reached on-demand: code and
		// CI-failure questions arrive at the environment orchestrator, and when it
		// was only reachable via search_tools the planner browsed repositories one
		// file per shell call instead (49-50 calls, hitting the iteration cap).
		// It is offered only where a GitHub/GitLab integration exists
		// (CodeAgent2.ConfigTools).
		AgentCodeAnalyzer,
		DelegateAgentToolName,
		SearchToolsToolName,
		// search_skills preload preserved so the model can query knowledge bases
		// by keyword directly, without an extra delegate_agent+search_tools hop.
		// Same invariant PR #34819 established across every orchestrator.
		tools.SearchSkillsToolName,
		// im_message_send is preloaded rather than reached on-demand: a tool
		// search_tools surfaces is not declared to the model, so asked to post to a
		// Slack or Teams channel the planner tried delegate_agent (which refuses it)
		// or said it couldn't, instead of calling it.
		tools.ToolIMMessageSend,
		// automation is preloaded rather than reached on-demand: the router sends
		// unmentioned requests here, and with the agent found only through
		// search_tools the planner answered "monitor every deploy" with setup steps
		// from the docs, or wrote the JSON itself, instead of building it.
		WorkflowAgentName,
	}
	if config.Config.RemediationAgentEnabled {
		names = append(names, RemediationAgentName)
	}
	names = append(names, toolcore.ToolExecuteShellCommand)
	// analyze_metric_series computes trend, baseline and time-to-threshold over a
	// metric file a metrics or CLI step saved, so an investigation quotes computed
	// numbers instead of extrapolating them (#41760).
	names = append(names, tools.ToolAnalyzeMetricSeries)
	names = appendMemoryToolName(names)
	if llmruntime.IsAgentsFollowupEnabled() {
		names = append(names, FollowupAgentName)
	}
	return names
}

// getTrimmedK8sSupportedTools resolves the reduced core name list to enabled NBTools
// (account-authorized + configured via GetEnabledNBTools) and merges MCP tools fresh.
// Cached per (accountId, agentName), so trim and lean get isolated cache slots.
//
// ALWAYS returns a fresh slice — never the raw cached backing array. Downstream
// planner code appends to this slice (`FilterAndInjectDefaultTools` calls
// `toolList = append(toolList, ...)` at utils.go:122, and other injection paths
// do the same). Returning the cached slice directly would let an in-place append
// mutate the cached entry across concurrent requests / accounts. The MCP-merge
// branch already returned a fresh slice; this makes the no-MCP branch match.
func getTrimmedK8sSupportedTools(ctx *security.RequestContext, accountId, agentName string) []toolcore.NBTool {
	var staticTools []toolcore.NBTool
	if cached, ok := agentSupportedToolsCacheInstance.get(accountId, agentName); ok {
		staticTools = cached
	} else {
		enabledTools := toolcore.GetEnabledNBTools(ctx, accountId)
		enabledMap := make(map[string]toolcore.NBTool, len(enabledTools))
		for _, t := range enabledTools {
			enabledMap[strings.ToLower(t.Name())] = t
		}
		agentTools := []toolcore.NBTool{}
		for _, name := range trimmedK8sCoreToolNames() {
			if t, ok := enabledMap[strings.ToLower(name)]; ok {
				agentTools = append(agentTools, t)
			}
		}
		staticTools = lo.UniqBy(agentTools, func(t toolcore.NBTool) string { return t.Name() })
		agentSupportedToolsCacheInstance.set(accountId, agentName, staticTools)
	}

	// With MCP tools on demand the prompt names the integrations and
	// search_tools finds their tools, so none are declared here.
	var mcpTools []toolcore.NBTool
	if !config.Config.LlmServerMCPToolsOnDemandEnabled {
		mcpTools = toolcore.ListMCPIntegrationTools(accountId)
	}
	if len(mcpTools) == 0 {
		// Defensive copy: downstream may append; never hand out the cached slice.
		out := make([]toolcore.NBTool, len(staticTools))
		copy(out, staticTools)
		return out
	}
	merged := make([]toolcore.NBTool, len(staticTools)+len(mcpTools))
	copy(merged, staticTools)
	copy(merged[len(staticTools):], mcpTools)
	return lo.UniqBy(merged, func(t toolcore.NBTool) string { return t.Name() })
}

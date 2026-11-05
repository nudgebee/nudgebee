package agents

import (
	"nudgebee/llm/agents/core"
	"nudgebee/llm/config"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/prompts"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	"strings"
	"sync"
	"time"

	toolcore "nudgebee/llm/tools/core"
)

// Lean-only (plus opt-in native): delegating/direct dropped 2026-08-11 (#32503 Phase 1).
// The K8s orchestrator now runs the lean-loop implementation under the primary
// handle by default, with an opt-in K8s-native mode for kubectl-first accounts.
// The always-direct / always-delegating eval handles were removed with the collapse.
const AgentK8sOrchestratorName = "k8s_orchestrator"

func init() {
	core.RegisterNBAgentFactoryWithAliases(AgentK8sOrchestratorName, func(accountId string) (core.NBAgent, error) {
		return newK8sOrchestratorAgent(accountId), nil
	}, "k8s_debug")
	core.RegisterAgentCacheInvalidator(func(accountId string, agentName string) {
		if agentName == "" || agentName == AgentK8sOrchestratorName {
			InvalidateAgentSupportedToolsCache(accountId, AgentK8sOrchestratorName)
		}
	})
	toolcore.RegisterToolCacheInvalidator(func(accountId string) {
		InvalidateAgentSupportedToolsCache(accountId, AgentK8sOrchestratorName)
	})
}

// K8sOrchestratorMode* are the values of config llm_server_k8s_orchestrator_mode,
// the single boot-time knob for what the router-selected k8s_orchestrator runs.
const (
	K8sOrchestratorModeLean   = "lean"   // reduced tool core + minimal prompt — the DEFAULT
	K8sOrchestratorModeNative = "native" // K8s-native: kubectl-first, no cloud/NL-wrapper sub-agents (see agent_k8s_orchestrator_native.go)
)

// newK8sOrchestratorAgent is the primary, router-selected agent. Its behavior is
// chosen by config.K8sOrchestratorMode (boot-time; rollback = change + redeploy).
// Only lean and native remain after the delegating/direct collapse in #32503 Phase 1.
// Unknown/empty falls back to lean (the production default).
func newK8sOrchestratorAgent(accountId string) core.NBAgent {
	if strings.ToLower(strings.TrimSpace(config.Config.K8sOrchestratorMode)) == K8sOrchestratorModeNative {
		return newK8sNativeAgentNamed(accountId, AgentK8sOrchestratorName)
	}
	return newK8sLeanAgentNamed(accountId, AgentK8sOrchestratorName)
}

// K8sLeanAgent is the K8s lean-loop orchestrator: the reduced k8s core
// (kubectl_execute + logs/events/metrics/traces + resource_search + SDG +
// recommendations + websearch + finops + delegate_agent + search_tools +
// search_skills) plus a short principle-level prompt (agent_k8s_lean). Every
// specialist (databases, helm, cloud CLIs, …) is dropped from context and
// reached on-demand via search_tools + delegate_agent. Everything else —
// including the answer critique — runs through the runtime-selected ReAct
// planner under the standard gates.
type K8sLeanAgent struct {
	accountId string
	// name is the handle this instance runs under. Currently always
	// AgentK8sOrchestratorName; retained to keep the distinct-name → distinct
	// cache key contract intact for any future eval handles.
	name string
}

func newK8sLeanAgentNamed(accountId, name string) *K8sLeanAgent {
	return &K8sLeanAgent{accountId: accountId, name: name}
}

func (l *K8sLeanAgent) GetName() string { return l.name }

func (l *K8sLeanAgent) AcceptsExecutionTarget() {}

func (l *K8sLeanAgent) GetNameAliases() []string {
	return []string{"Kubernetes Troubleshooter", "Debugger", "k8s_debug"}
}

func (l *K8sLeanAgent) GetDescription() string {
	return `Lean-loop SRE/DevOps troubleshooting orchestrator: workspace-based Kubernetes reads and local analysis, approval-aware direct kubectl mutations, and specialists such as Helm reached on-demand via search_tools + delegate_agent.`
}

func (l *K8sLeanAgent) GetPlannerType() core.AgentPlannerType {
	return core.AgentPlannerTypeOrchestrating
}

func (l *K8sLeanAgent) GetModelCategory() llmruntime.ModelTier { return llmruntime.ModelTierReasoning }
func (l *K8sLeanAgent) GetCacheScope() llmruntime.CacheScope   { return llmruntime.CacheScopeAccount }

// IsWatchCapable: drives action sub-agents (restart/scale/rollout) whose outcome
// completes later, so it may register a background watch.
func (l *K8sLeanAgent) IsWatchCapable() bool { return true }

// NB: no CritiqueEnabled() method on purpose — the orchestrator does not
// implement NBAgentReActPlannerCritiqueSupport, so critique is governed by the
// standard gate (top-level && investigation).

func (l *K8sLeanAgent) GetSupportedTools(ctx *security.RequestContext) []toolcore.NBTool {
	// Reduced k8s core (kubectl_execute + logs/events/metrics/traces + SDG +
	// resource_search + recommendations + delegate_agent + search_tools);
	// specialists reached on-demand via search_tools + delegate_agent.
	return withAlertPlanTools(ctx, l.accountId, getTrimmedK8sSupportedTools(ctx, l.accountId, l.GetName()))
}

func (l *K8sLeanAgent) GetSystemPrompt(ctx *security.RequestContext, query core.NBAgentRequest) core.NBAgentPrompt {
	promptText, promptErr := prompts.GetPromptStrict(ctx.GetContext(), prompts.PromptK8sLean, query.AccountId)
	if promptErr != nil {
		// Return nothing rather than continue: everything appended below is
		// decoration, so carrying on yields a "system prompt" that is just a memory
		// nudge — worse than empty, because it looks like a prompt. MustResolveAll
		// covers default/v1 at startup; this catches a malformed provider- or
		// version-specific override added later.
		ctx.GetLogger().Error("k8s orchestrator: system prompt failed to load", "error", promptErr)
		return core.NBAgentPrompt{}
	}
	if nudge := memoryNudgeIfEnabled(); nudge != "" {
		promptText += "\n\n" + nudge
	}
	if nudge := workspaceNbctlNudgeIfEnabled(query.AccountId); nudge != "" {
		promptText += "\n\n" + nudge
	}
	if nudge := logCountRoutingNudge(query.AccountId); nudge != "" {
		promptText += "\n\n" + nudge
	}
	if grounding := k8sGroundingIfEnabled(query); grounding != "" {
		promptText += "\n\n" + grounding
	}
	if n := mcpIntegrationsNudge(query.AccountId); n != "" {
		promptText += "\n\n" + n
	}
	return core.ParsePromptToNBAgentPrompt(promptText)
}

// ---- shared cache + memory-nudge helpers (used by lean + native) ----

type agentSupportedToolsCache struct {
	mutex sync.RWMutex
	data  map[string]struct {
		tools  []toolcore.NBTool
		expiry time.Time
	}
}

var agentSupportedToolsCacheInstance = &agentSupportedToolsCache{
	data: make(map[string]struct {
		tools  []toolcore.NBTool
		expiry time.Time
	}),
}

func (c *agentSupportedToolsCache) get(accountId, agent string) ([]toolcore.NBTool, bool) {
	c.mutex.RLock()
	defer c.mutex.RUnlock()
	key := accountId + ":" + agent
	item, exists := c.data[key]
	if exists && time.Now().Before(item.expiry) {
		return item.tools, true
	}
	return nil, false
}

func (c *agentSupportedToolsCache) set(accountId, agent string, tools []toolcore.NBTool) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	key := accountId + ":" + agent
	c.data[key] = struct {
		tools  []toolcore.NBTool
		expiry time.Time
	}{
		tools:  tools,
		expiry: time.Now().Add(30 * time.Minute),
	}
}

func (c *agentSupportedToolsCache) delete(accountId, agent string) {
	c.mutex.Lock()
	defer c.mutex.Unlock()
	if agent == "" {
		// If agent not specified, clear all for this account
		for k := range c.data {
			if strings.HasPrefix(k, accountId+":") {
				delete(c.data, k)
			}
		}
	} else {
		delete(c.data, accountId+":"+agent)
	}
}

func InvalidateAgentSupportedToolsCache(accountId string, agentName string) {
	agentSupportedToolsCacheInstance.delete(accountId, agentName)
}

// appendMemoryToolName adds the on-demand memory tools to a tool-name list
// when LLM_MEMORY_TOOLS_ENABLED is on.
//
// Automation / event / cron runs can SEE memory_write in their tool list
// (we don't hide it per-source), but memoryWriteTool.Call refuses the write
// at the top when ctx.Source is a known automation source. This closes the
// alert-text-becomes-tenant-fact path — in those runs the "human" turn
// carries external payload text, so without this gate an agent-authored
// type=fact write would land in tenant-wide Collective memory sourced
// from alert content. The per-request MemoryWriteAllowed switch (PR #39737)
// is the intended control plane but no caller sets it today, and
// collectUserTurnsIncludingCurrent's isAutomated check only covers the
// user-attribution half.
func appendMemoryToolName(names []string) []string {
	if config.Config.MemoryToolsEnabled {
		// Tool names kept in sync with the Name() method of memoryReadTool /
		// memoryWriteTool in ee/memory/tool_memory.go. The literals here are
		// the public contract the model is trained to call.
		names = append(names, "memory_read", "memory_write")
	}
	return names
}

// workspaceNbctlNudgeIfEnabled tells the orchestrator how to get raw metrics
// and logs into a file for analysis in code when nbctl is enabled in the
// workspace (#40463), followed by the account's providers. It is the one
// scoped exception to "do not reproduce an observability tool through the
// CLI": fetching raw data.
func workspaceNbctlNudgeIfEnabled(accountId string) string {
	return workspaceNbctlNudgeFor(accountId, true)
}

// workspaceNbctlNudgeFor is the nbctl nudge for an orchestrator that holds the logs
// tool or not. One without it (k8s-native) keeps nbctl's own counting advice: telling
// it to ask the logs tool would send it to a tool it cannot call.
func workspaceNbctlNudgeFor(accountId string, holdsLogs bool) string {
	if !config.Config.LlmServerWorkspaceNbctlEnabled {
		return ""
	}
	// One lookup for the whole nudge: NbctlAccountProviders caches an account with no
	// log provider too, where GetLogProvider would ask again on every turn.
	providers := tools.NbctlAccountProviders(accountId)
	nudge := workspaceNbctlNudge
	if holdsLogs && config.Config.LlmServerFetchLogsCountModeEnabled && providers.LogsCanCount {
		nudge = workspaceNbctlNudgeLogsCount
	}
	if summary := providers.Summary(); summary != "" {
		return nudge + " **This account:** " + summary
	}
	return nudge
}

// logCountRoutingNudge sends log-line counts to the logs tool on an account whose log
// backend counts them, when the nbctl nudge (which carries the same sentence) is off.
// Without it an orchestrator that holds kubectl answers "count error lines per pod"
// by reading each pod with kubectl in a script: minutes, and a count of only the
// lines each pod still holds. Empty when count mode is off, the backend cannot count,
// or the nbctl nudge already says it.
func logCountRoutingNudge(accountId string) string {
	if accountId == "" || config.Config.LlmServerWorkspaceNbctlEnabled || !config.Config.LlmServerFetchLogsCountModeEnabled {
		return ""
	}
	if !tools.NbctlAccountProviders(accountId).LogsCanCount {
		return ""
	}
	return logCountRoutingAdvice
}

const logCountRoutingAdvice = "**Counting log lines** (\"how many error lines per pod in the last hour\", \"error counts per namespace\"): ask the `logs` tool. This account's log backend counts every matching line over exactly the window asked for; counting with kubectl or a script reads only the recent lines each pod still holds, and takes minutes."

// The nudge in parts, so the counting sentence is the one thing an account whose log
// backend counts gets differently: it is told to ask the logs tool for log-line counts
// instead of being given nbctl count queries and then told to ignore them.
const (
	workspaceNbctlNudgeHead   = "**Raw metrics and logs for analysis in code:** when you need the data itself in a script (spikes, percentiles, correlations, counts over a window), fetch it in the workspace shell with `nbctl metrics query --query '<query>' --start-time <RFC3339> --end-time <RFC3339> [--step 5m] -o json > file.json` or `nbctl logs query --query '<query>' --start-time ... --end-time ... --limit <n> -o json > file.json`, then read the file with python or jq. nbctl runs the query as written, so write it in the query language of the account's provider and discover field names with `nbctl logs list-labels` / `nbctl metrics list-metrics`. Never call Prometheus, Elasticsearch, Loki or other metrics/log endpoints over HTTP from the shell: the workspace cannot reach them. "
	workspaceNbctlNudgeStderr = "nbctl prints its warnings (cut-off lines, failed queries) on stderr, so keep stderr when scripting. "
	workspaceNbctlNudgeEnd    = "For questions that do not need code, keep using the `metrics` and `logs` tools."

	// workspaceNbctlCountAdvice is the counting sentence where the log backend does not count.
	workspaceNbctlCountAdvice = "For counts, ask the provider to count instead of pulling every line: an Elasticsearch aggregation comes back as `series`, a LogQL `count_over_time` as entries whose `message` is the count. "
	// workspaceLogsCountAdvice is the counting sentence where it does: the logs tool counts
	// every matching line over exactly the window asked for, where a LogQL count_over_time
	// through nbctl returns buckets on its step grid.
	workspaceLogsCountAdvice = "**Counting log lines** (\"how many error lines per pod in the last hour\"): ask the `logs` tool, not nbctl; it has the log backend count every matching line over exactly that window. Ask nbctl for a count only when a script needs it in a file. "

	// workspaceNbctlComputeRoute sends work that needs code straight to nbctl. On an account
	// whose log backend counts, log-line counts are the exception (workspaceLogsComputeRoute):
	// the logs tool counts them exactly, where nbctl's LogQL count_over_time returns step-grid buckets.
	workspaceNbctlComputeRoute = "A count, aggregate or comparison over a window needs code, so go straight to nbctl rather than `logs` first. "
	workspaceLogsComputeRoute  = "Any other aggregate or comparison over a window needs code, so go straight to nbctl rather than `logs` first. "

	workspaceNbctlNudge          = workspaceNbctlNudgeHead + workspaceNbctlCountAdvice + workspaceNbctlNudgeStderr + workspaceNbctlComputeRoute + workspaceNbctlNudgeEnd
	workspaceNbctlNudgeLogsCount = workspaceNbctlNudgeHead + workspaceLogsCountAdvice + workspaceNbctlNudgeStderr + workspaceLogsComputeRoute + workspaceNbctlNudgeEnd
)

// mcpIntegrationsNudge names the account's MCP integrations when their tools
// are found with search_tools rather than declared; empty otherwise.
func mcpIntegrationsNudge(accountId string) string {
	if !config.Config.LlmServerMCPToolsOnDemandEnabled {
		return ""
	}
	return toolcore.MCPIntegrationsPromptBlock(toolcore.ListMCPIntegrationTools(accountId))
}

// memoryNudgeIfEnabled returns the memory-tools prompt nudge when the tools
// are enabled.
func memoryNudgeIfEnabled() string {
	if config.Config.MemoryToolsEnabled {
		return memoryReadWriteNudge
	}
	return ""
}

// memoryReadWriteNudge teaches the model when to call the new memory tools —
// the concrete triggers that a tool description alone can't convey reliably
// enough to survive across LLM providers. Deliberately terse and example-
// heavy: models converge on the shape from patterns better than from
// abstract rules. Ordered "read first, write when appropriate" because the
// model is more likely to over-write than over-read. The shapes and type
// definitions come from toolcore.MemoryWriteShapes, shared with the tool's
// own description.
const memoryReadWriteNudge = "**memory_read before running live tools** when a resource id, subject, or preference key could plausibly be in memory. Pass `filters` with a specific field (resource_id, subject, or key) — at least one field is required. Only add `query` when you don't know the exact key and want a semantic broaden.\n\n" +
	"**Call memory_write when the user's turn is clearly telling you something to remember going forward.** " +
	toolcore.MemoryWriteShapes + "\n" +
	"Pass the user's own words verbatim as `evidence` (min 15 chars). For type=playbook the evidence must appear verbatim in a recent user turn — the runtime refuses agent-fabricated playbooks.\n\n" +
	"**When both apply in one user turn** — read first (recall what's known), then write (persist what's new). Call memory_write on the same turn the user stated the durable content; do not defer to a later turn.\n\n" +
	"**Do NOT call memory_write for** your own methodology or interim findings during an investigation. That path is auto-consolidated when investigations resolve. And do NOT call it for questions the user asks (\"what are the pods?\" is a query, not a save-intent)."

// k8sGroundingNudge is the "ground before you fan out" discipline. k8s_lean is the
// only lean orchestrator missing the "start where the symptom shows" paragraph its
// aws/gcp/azure siblings carry, and in practice the planner opens live-symptom
// investigations by delegating a heavy metrics/logs sub-agent and blocking on it —
// before running the cheap authoritative kubectl tools it already holds. This adds
// two disciplines: (1) probe cheap-and-local first, then delegate scoped; (2) for a
// hostname/URL symptom, resolve WHAT SERVES the host before assuming a workload, and
// say so honestly when nothing in-cluster serves it (rather than diagnosing a
// similarly-named workload — the observed "external marketing host → similarly-named
// in-cluster dev host" subject swap). It scopes the investigation, never replaces it. Appended (not baked into k8s_lean.yaml)
// so it stays behind OrchestratorGroundingEnabled for a clean A/B and cannot regress the shared
// prompt when the flag is off.
const k8sGroundingNudge = "**Ground before scoped investigation when the target is unknown.** For a live symptom — a CPU/memory surge, restarts, pending pods, a workload erroring right now — use the cheap authoritative tools you already hold: `kubectl top`/`get`/`describe` on the named workload and its recent `events`, issued together in one parallel batch. If the workload, namespace, symptom, and time window are already known, issue independent historical evidence calls (`metrics`, `logs`, or `traces`) alongside that live batch instead of waiting. If their inputs depend on what the live snapshot reveals, observe it first and then delegate with the resolved scope. When the symptom is a hostname or URL (e.g. an uptime/downtime alert), first resolve WHAT SERVES IT — `kubectl get ingress -A` (or the Service) for that host — before assuming a workload; if no in-cluster ingress serves that host, say so plainly (\"not served by this cluster\") rather than diagnosing a similarly-named workload. Grounding SCOPES the investigation; it never replaces it — a healthy live snapshot doesn't close a \"why did it happen\" question, so carry it through to the mechanism."

// k8sGroundingIfEnabled returns the grounding discipline when the flag is on, else "".
func k8sGroundingIfEnabled(query core.NBAgentRequest) string {
	isTopLevel := query.ParentAgentId == "" || query.ParentAgentId == query.AgentId
	if config.Config.OrchestratorGroundingEnabled && isTopLevel {
		return k8sGroundingNudge
	}
	return ""
}

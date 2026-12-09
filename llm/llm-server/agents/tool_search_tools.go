package agents

import (
	"fmt"
	"html"
	"sort"
	"strings"

	"nudgebee/llm/knowledge"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	toolcore "nudgebee/llm/tools/core"
)

// SearchToolsToolName is the on-demand capability-discovery tool. It lets a
// trimmed orchestrator find specialist agents / tools that are NOT preloaded in
// its context and learn how to invoke them (via delegate_agent). This is the
// discovery half of the tool-context-reduction design (see
// docs/tool-context-reduction.md); delegate_agent is the invocation half.
const SearchToolsToolName = "search_tools"

// searchToolsMaxResults caps how many capabilities are returned so the
// observation stays small — discovery should narrow, not dump the catalog.
const searchToolsMaxResults = 15

const (
	// Field weights. A name/alias hit outranks a description hit because a name is
	// what a capability is, whereas a description merely mentions things.
	searchToolsWeightName        = 3
	searchToolsWeightDescription = 1

	// searchToolsExactMatchFactor is what a substring hit earns over a prefix hit.
	// Both weights are scaled by it, so the relative ordering of name-vs-description
	// is unchanged and only the prefix tier is new.
	searchToolsExactMatchFactor = 2

	// searchToolsMinPrefixMatch is how many characters two tokens must share before
	// a prefix hit counts, so "aws" cannot drag in "awesome".
	searchToolsMinPrefixMatch = 4
)

func init() {
	// search_tools is always registered. It is a read-only discovery tool with no
	// execution authority, and only agents that list it in their supported set (the
	// trim/lean orchestrators) can invoke it — the dispatch auth gate rejects it for
	// every other agent. So always-on registration widens no production agent's
	// surface; it only makes the tool resolvable for the agents that opt in.
	toolcore.RegisterNBToolFactory(SearchToolsToolName, func(accountId string) (toolcore.NBTool, error) {
		return &searchToolsTool{accountId: accountId}, nil
	})
}

// searchToolsTool searches the account's enabled agent + tool catalog by a
// natural-language query and returns matching capabilities with their
// descriptions and how to invoke them. It is deliberately read-only.
type searchToolsTool struct {
	toolcore.ReadOnlyTool
	accountId string
}

func (t *searchToolsTool) Name() string { return SearchToolsToolName }

func (t *searchToolsTool) GetType() toolcore.NBToolType { return toolcore.NBToolTypeTool }

func (t *searchToolsTool) Description() string {
	return `Discover capabilities (agents and tools) that are NOT already in your tool list, by natural-language query. Returns each match's name, what it does, and how to call it.
Search in two cases:
1. A task needs a domain you hold no tool for — "query the postgres database", "inspect a helm release", "search github", "scan an image".
2. You are about to CHANGE something — restart, scale, roll back, drain, rotate, clear — even when you already hold a tool that could do it. This account's team may have approved an automation for exactly that action, and running theirs is preferred over doing the same thing by hand, because it carries the checks, approvals and rollback they chose. Search first, act yourself only if nothing matches.
Then invoke the returned capability by name via ` + "`delegate_agent`" + ` (pass its name in "tools").
Input: {"query": <what you need to do>}. Returns at most a handful of ranked matches; refine the query if nothing fits.`
}

func (t *searchToolsTool) InputSchema() toolcore.ToolSchema {
	return toolcore.ToolSchema{
		Type: toolcore.ToolSchemaTypeObject,
		Properties: map[string]toolcore.ToolSchemaProperty{
			"query": {
				Type:        toolcore.ToolSchemaTypeString,
				Description: "Natural-language description of the capability you need (e.g. 'query mysql', 'list helm releases').",
			},
		},
		Required: []string{"query"},
	}
}

// searchToolCandidate is one searchable capability, flattened from either the
// agent catalog or the tool registry into a common shape so ranking/rendering
// stay independent of the source.
type searchToolCandidate struct {
	name        string
	kind        string // "agent" or "tool"
	description string
	aliases     []string
	inputUsage  string // compact leaf-tool param summary; empty for agents (NL input)
	// integration and instructions are set for an MCP tool whose account gets
	// MCP tools on demand. description is then the tool's own text;
	// the integration's instructions are searched but rendered once per
	// integration, as a header, instead of once per tool.
	integration  string
	instructions string
}

func (t *searchToolsTool) Call(ctx toolcore.NbToolContext, input toolcore.NBToolCallRequest) (toolcore.NBToolResponse, error) {
	// Defense-in-depth gate. GetEnabledNBTools self-guards on the same rule (a
	// built-in role that reads the account, or a custom-role right to run AI on
	// it) and returns empty otherwise, but ListAgents (the other enumeration
	// source) has no such guard — so enforce it here before enumerating either.
	if sc := ctx.Ctx.GetSecurityContext(); sc == nil || !sc.CanRunAI(t.accountId) {
		ctx.Ctx.GetLogger().Warn("tool: search_tools unauthorized — no account read access", "account_id", t.accountId)
		common.MetricsToolOperationsTotal(toolcore.ToolImplTypeBuiltin, t.Name(), "error", ctx.AccountId)
		return toolcore.NBToolResponse{
			Status: toolcore.NBToolResponseStatusError,
			Data:   "not authorized to search capabilities for this account",
		}, nil
	}

	query := parseSearchToolsQuery(input)
	if query == "" {
		common.MetricsToolOperationsTotal(toolcore.ToolImplTypeBuiltin, t.Name(), "error", ctx.AccountId)
		return toolcore.NBToolResponse{
			Status: toolcore.NBToolResponseStatusError,
			Data:   "query is required",
		}, nil
	}

	ctx.Ctx.GetLogger().Info("tool: search_tools called", "query", query)

	candidates := t.collectCandidates(ctx)
	ranked := rankSearchTools(query, candidates)
	matched := ranked
	if len(matched) > searchToolsMaxResults {
		matched = matched[:searchToolsMaxResults]
	}

	if len(matched) == 0 {
		common.MetricsToolOperationsTotal(toolcore.ToolImplTypeBuiltin, t.Name(), "not_found", ctx.AccountId)
		return toolcore.NBToolResponse{
			Status: toolcore.NBToolResponseStatusSuccess,
			Data:   "No matching capabilities found. Try a broader query, or use the tools already in your list.",
			Type:   toolcore.NBToolResponseTypeText,
		}, nil
	}

	// Record the surfaced capabilities as directly-callable for this conversation, so the
	// dispatch auth gate accepts a direct call to one of them (the one-shot path) — not
	// only a delegate_agent call. Scoped to what was actually surfaced here.
	discovered := make([]string, 0, len(matched))
	for _, c := range matched {
		discovered = append(discovered, c.name)
	}
	core.RecordDiscoveredTools(ctx.ConversationId, discovered)

	ctx.Ctx.GetLogger().Info("tool: search_tools success", "query", query, "match_count", len(matched))
	common.MetricsToolOperationsTotal(toolcore.ToolImplTypeBuiltin, t.Name(), "success", ctx.AccountId)
	return toolcore.NBToolResponse{
		Status: toolcore.NBToolResponseStatusSuccess,
		Data:   renderSearchToolsOutput(matched) + renderSearchToolsOverflow(ranked[len(matched):]),
		Type:   toolcore.NBToolResponseTypeText,
		AdditionalDetails: map[string]any{
			"discovered_tools": discovered,
		},
	}, nil
}

// collectCandidates flattens the account's enabled agents and tools into a
// deduplicated candidate list. Agents come first (richer descriptions +
// aliases); leaf tools not already covered by an agent of the same name are
// appended with a compact input-schema summary.
func (t *searchToolsTool) collectCandidates(ctx toolcore.NbToolContext) []searchToolCandidate {
	return collectSearchToolCandidates(
		core.ListAgents(ctx.Ctx, t.accountId, true),
		// Only the tools this caller may use (a person with custom roles only
		// sees what their grants allow); dispatch still checks each call.
		core.ToolsForPrompt(ctx.Ctx, t.accountId, toolcore.GetEnabledNBTools(ctx.Ctx, t.accountId)),
	)
}

// collectSearchToolCandidates joins the agent catalog to the account-filtered
// tool catalog. A system agent's "enabled" status only means its factory could
// construct an implementation; it does not mean the account has the integration
// its leaf tools require. Requiring the same-name wrapper to survive
// GetEnabledNBTools keeps unconfigured specialists out of discovery.
//
// Orchestrators are entry points, not delegatable specialist capabilities. Some
// also register tool wrappers, so exclude them from both halves of the join.
func collectSearchToolCandidates(agentDtos []core.AgentDto, enabledTools []toolcore.NBTool) []searchToolCandidate {
	seen := make(map[string]bool)
	enabledNames := make(map[string]bool, len(enabledTools))
	orchestratorNames := make(map[string]bool)
	var candidates []searchToolCandidate

	for _, tool := range enabledTools {
		if tool != nil && tool.Name() != "" {
			enabledNames[strings.ToLower(tool.Name())] = true
		}
	}
	for _, a := range agentDtos {
		if a.Name != "" && a.ExecutorType == core.AgentPlannerTypeOrchestrating {
			orchestratorNames[strings.ToLower(a.Name)] = true
		}
	}

	for _, a := range agentDtos {
		if a.Name == "" || a.Status != core.AgentStatusEnabled {
			continue
		}
		lower := strings.ToLower(a.Name)
		if a.ExecutorType == core.AgentPlannerTypeOrchestrating || isInternalObservabilityProvider(lower) || !enabledNames[lower] || seen[lower] {
			continue
		}
		seen[lower] = true
		kind := "agent"
		if a.ExecutorType == core.AgentPlannerTypeTool {
			kind = "tool"
		}
		candidates = append(candidates, searchToolCandidate{
			name:        a.Name,
			kind:        kind,
			description: a.Description,
			aliases:     a.Aliases,
		})
	}

	for _, tool := range enabledTools {
		if tool == nil || tool.Name() == "" {
			continue
		}
		lower := strings.ToLower(tool.Name())
		if seen[lower] || orchestratorNames[lower] || isInternalObservabilityProvider(lower) {
			continue
		}
		// Don't advertise discovery of the discovery tool itself.
		if lower == SearchToolsToolName {
			continue
		}
		seen[lower] = true
		c := searchToolCandidate{
			name:        tool.Name(),
			kind:        "tool",
			description: tool.Description(),
			inputUsage:  summarizeToolInputSchema(toolcore.ModelInputSchema(tool)),
		}
		if config.Config.LlmServerMCPToolsOnDemandEnabled {
			if integration, instructions, desc, ok := toolcore.MCPToolParts(tool); ok {
				c.description, c.integration, c.instructions = desc, integration, instructions
			}
		}
		candidates = append(candidates, c)
	}

	return candidates
}

// Provider-specific observability agents are implementation details behind the
// public metrics/logs/traces dispatchers. They must never be advertised as
// directly callable capabilities: doing so bypasses the dispatcher's provider
// selection and can route an account to a cloud integration it cannot use.
//
// Keep this guard independent of the same-name-tool join above. Account-sourced
// tools may collide with a system-agent name, and such a collision must not make
// an internal provider agent discoverable.
func isInternalObservabilityProvider(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "aws_metrics", "aws_logs", "aws_traces",
		"gcp_metrics", "gcp_logs", "gcp_traces",
		"azure_metrics", "azure_logs", "azure_traces":
		return true
	default:
		return false
	}
}

// parseSearchToolsQuery extracts the query from structured Arguments or the raw
// Command, mirroring how the sibling search_skills tool is lenient about shape.
func parseSearchToolsQuery(input toolcore.NBToolCallRequest) string {
	if input.Arguments != nil {
		if q, ok := input.Arguments["query"].(string); ok && strings.TrimSpace(q) != "" {
			return strings.TrimSpace(q)
		}
	}
	return strings.TrimSpace(input.Command)
}

// scoreAndRankSearchTools ranks candidates by token overlap between the query
// and each candidate's name/aliases/description. A candidate matches if it
// shares at least one query token; name/alias hits are weighted above
// description hits so "postgres" surfaces the postgres capability before a tool
// that merely mentions postgres in prose. Ordering is deterministic (score
// desc, then name asc) so repeated calls are stable.
//
// Related word forms match too, at reduced weight. Plain substring matching
// cannot bridge a plural query and a singular name, and that gap was
// load-bearing: a model asking for "automations" got back only the generic
// workflow tools, whose descriptions happen to say "automations", while every
// per-account automation tool — whose name and description say "automation" —
// scored zero and did not appear at all. So searching by category sent the model
// back down the path the per-automation tools exist to replace. This is the same
// exact-match weakness fixed in workflow_search's own ranking, one layer up, and
// it takes the same fix.
func scoreAndRankSearchTools(query string, candidates []searchToolCandidate, limit int) []searchToolCandidate {
	out := rankSearchTools(query, candidates)
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out
}

// rankSearchTools is scoreAndRankSearchTools without the limit: every match,
// best first.
func rankSearchTools(query string, candidates []searchToolCandidate) []searchToolCandidate {
	tokens := knowledge.TokenizeForSkillSelection(query)
	if len(tokens) == 0 {
		return nil
	}

	type scored struct {
		cand  searchToolCandidate
		score int
	}
	var hits []scored
	for _, c := range candidates {
		nameHay := strings.ToLower(c.name + " " + strings.Join(c.aliases, " "))
		// An MCP tool's integration name and instructions are searched as part of
		// its description, as they were when they prefixed it, so the same
		// queries find it.
		descHay := strings.ToLower(strings.TrimSpace(c.integration + " " + c.instructions + " " + c.description))
		nameTokens := knowledge.TokenizeForSkillSelection(nameHay)
		descTokens := knowledge.TokenizeForSkillSelection(descHay)
		score := 0
		for _, tok := range tokens {
			score += searchToolsFieldScore(nameHay, nameTokens, tok, searchToolsWeightName)
			score += searchToolsFieldScore(descHay, descTokens, tok, searchToolsWeightDescription)
		}
		if score > 0 {
			hits = append(hits, scored{cand: c, score: score})
		}
	}

	sort.SliceStable(hits, func(i, j int) bool {
		if hits[i].score != hits[j].score {
			return hits[i].score > hits[j].score
		}
		return strings.ToLower(hits[i].cand.name) < strings.ToLower(hits[j].cand.name)
	})

	out := make([]searchToolCandidate, 0, len(hits))
	for _, h := range hits {
		out = append(out, h.cand)
	}
	return out
}

// searchToolsFieldScore is what one query token earns against one field: the full
// weight for a substring hit anywhere in the field, a reduced one for a prefix
// match against one of the field's tokens.
//
// The substring pass is kept exactly as it was and checked first, so this is
// purely additive — no query that matched before can score lower now. The prefix
// pass only runs when the substring pass found nothing, and is scored below it
// because it is a weaker signal: a prefix hit can lift a capability into the
// results but never above one that genuinely matched.
func searchToolsFieldScore(haystack string, haystackTokens []string, token string, weight int) int {
	if strings.Contains(haystack, token) {
		return weight * searchToolsExactMatchFactor
	}
	for _, candidate := range haystackTokens {
		if searchToolsSharesPrefix(token, candidate) {
			return weight
		}
	}
	return 0
}

// searchToolsSharesPrefix reports whether the shorter of two tokens is a prefix
// of the longer, once it is long enough to be worth something. Deliberately
// bidirectional: a query token can be the longer side ("automations" against the
// name token "automation") as easily as the shorter one.
//
// The floor counts bytes, so a short non-ASCII token clears it on fewer
// characters than an ASCII one would. That only ever makes the weaker tier
// slightly easier to reach; it cannot produce an invalid string, since
// HasPrefix either matches every byte of a whole token or none.
func searchToolsSharesPrefix(a, b string) bool {
	shorter, longer := a, b
	if len(longer) < len(shorter) {
		shorter, longer = longer, shorter
	}
	if len(shorter) < searchToolsMinPrefixMatch || shorter == longer {
		return false
	}
	return strings.HasPrefix(longer, shorter)
}

// renderSearchToolsOutput formats matches into a compact, injection-safe block.
// A single leading instruction tells the planner these capabilities are reached
// via delegate_agent (they are not in its own tool list), so it never emits a
// discovered name as a direct action the executor would reject.
func renderSearchToolsOutput(matched []searchToolCandidate) string {
	var b strings.Builder
	b.WriteString("Matching capabilities. These are now callable even though they were not preloaded: for a single quick call, invoke one directly by its name; for multi-step or noisy work, run it via `delegate_agent` with {\"prompt\": <what to do>, \"tools\": [\"<name>\"]} to keep your context clean.\n")
	headed := map[string]bool{}
	for _, c := range matched {
		if c.integration != "" && !headed[c.integration] {
			headed[c.integration] = true
			if c.instructions != "" {
				fmt.Fprintf(&b, "\n<integration name=%q>\n  <instructions>%s</instructions>\n</integration>",
					c.integration, html.EscapeString(c.instructions))
			}
		}
		if c.integration != "" {
			fmt.Fprintf(&b, "\n<capability name=%q kind=%q integration=%q>\n  <description>%s</description>",
				c.name, c.kind, c.integration, html.EscapeString(strings.TrimSpace(c.description)))
		} else {
			fmt.Fprintf(&b, "\n<capability name=%q kind=%q>\n  <description>%s</description>",
				c.name, c.kind, html.EscapeString(strings.TrimSpace(c.description)))
		}
		if c.inputUsage != "" {
			fmt.Fprintf(&b, "\n  <input>%s</input>", html.EscapeString(c.inputUsage))
		}
		b.WriteString("\n</capability>")
	}
	return b.String()
}

// renderSearchToolsOverflow says how many more capabilities matched than the
// result cap let through — per MCP integration, and in total for built-in tools
// and agents — so the model can narrow its query instead of concluding the
// capability does not exist. Empty when none were cut. Integrations are sorted
// for stable output.
func renderSearchToolsOverflow(cut []searchToolCandidate) string {
	counts := map[string]int{}
	other := 0
	for _, c := range cut {
		if c.integration != "" {
			counts[c.integration]++
		} else {
			other++
		}
	}
	names := make([]string, 0, len(counts))
	for n := range counts {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, "\n%d more %s tools matched but are not shown — refine the query, e.g. `%s <what you need>`.", counts[n], n, n)
	}
	if other > 0 {
		fmt.Fprintf(&b, "\n%d more built-in tools and agents matched but are not shown (the result keeps the top %d) — refine the query with more specific terms.", other, searchToolsMaxResults)
	}
	return b.String()
}

// summarizeToolInputSchema renders a leaf tool's parameters as a compact,
// deterministic one-liner (e.g. "command (required), namespace"). Required
// params are ordered first; within each group, alphabetical for stable output.
func summarizeToolInputSchema(schema toolcore.ToolSchema) string {
	if len(schema.Properties) == 0 {
		return ""
	}
	required := make(map[string]bool, len(schema.Required))
	for _, r := range schema.Required {
		required[r] = true
	}
	var req, opt []string
	for name := range schema.Properties {
		if required[name] {
			req = append(req, name)
		} else {
			opt = append(opt, name)
		}
	}
	sort.Strings(req)
	sort.Strings(opt)

	parts := make([]string, 0, len(req)+len(opt))
	for _, name := range req {
		parts = append(parts, name+" (required)")
	}
	parts = append(parts, opt...)
	return strings.Join(parts, ", ")
}

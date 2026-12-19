package agents

import (
	"encoding/json"
	"fmt"
	"nudgebee/llm/agents/aws"
	"nudgebee/llm/agents/core"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/security"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/google/uuid"
)

// LogsAgentName is the `logs` log investigator. fetch_logs_direct is a plain
// NBTool that calls FetchLogsAgent.Execute() directly rather than being a
// nested sub-agent, so its LLM call attributes to this agent's own agent_id
// instead of creating a second llm_conversation_agent row.
//
// Mode classification and prompt content are this agent's own copies, further
// down this file — see the comment above logModeV3 for why some symbols there
// still carry a V3 suffix.
const LogsAgentName = "logs"

func init() {
	// Register as a tool too (not just an agent) so other agents can delegate to it by name.
	toolDescription := `Retrieves and analyzes logs from various sources (Kubernetes, Loki, Elasticsearch, Datadog, Signoz) by translating natural language questions into log queries. Handles its own resource discovery (e.g., finding the correct pod name or namespace) and runs investigation loops over saved log files when the user is asking about root causes.`
	toolInput := "Provide a log question in natural language, preserving the user's wording verbatim: investigation wording (why/root cause/diagnose/troubleshoot), enumeration wording (list/summarize errors), or routine wording (recent/tail logs) — the agent's mode classifier routes off this wording."
	toolOutput := "Markdown answer with cited log evidence (timestamps, error signatures). Investigations include a 5-Why causality chain and a time-window callout when errors cluster."

	core.RegisterTargetRoutedNBAgentFactoryAndTool(LogsAgentName, func(accountId string) (core.NBAgent, error) {
		return getLogAgent(security.NewRequestContextForSuperAdmin(), accountId)
	}, toolDescription, toolInput, toolOutput)
}

// getLogAgent resolves the account's observability provider: GCP/Azure/AWS
// cloud-only accounts route to their dedicated agents, "k8s" collapses to the
// empty (kubectl-only) provider, everything else gets the generic ReAct
// investigator.
func getLogAgent(ctx *security.RequestContext, accountId string) (core.NBAgent, error) {
	provider, err := tools.GetLogProvider(accountId)
	if err != nil {
		ctx.GetLogger().Warn("log: unable to resolve log provider, defaulting to kubectl-only path", "error", err)
		provider = services_server.ObservabilityProvider{}
	}
	switch strings.ToLower(strings.TrimSpace(provider.Provider)) {
	case "gcp":
		return newGcpLogsAgent(accountId), nil
	case "azure":
		return newAzureLogsAgent(accountId), nil
	case "aws":
		return aws.NewAwsLogsAgent(accountId), nil
	}
	if provider.Provider == "k8s" {
		provider = services_server.ObservabilityProvider{}
	}
	return newLogAgent(accountId, provider), nil
}

// LogAgent is the ReAct log investigator. fetch_logs_direct is a leaf tool
// rather than a nested sub-agent — see LogsAgentName's doc comment for why.
type LogAgent struct {
	accountId string
	provider  services_server.ObservabilityProvider

	toolsOnce sync.Once
	tools     []toolcore.NBTool
}

func (l *LogAgent) AcceptsExecutionTarget() {}

func newLogAgent(accountId string, provider services_server.ObservabilityProvider) *LogAgent {
	return &LogAgent{accountId: accountId, provider: provider}
}

func (l *LogAgent) GetName() string { return LogsAgentName }

func (l *LogAgent) GetNameAliases() []string { return []string{"Logs"} }

func (l *LogAgent) GetDescription() string {
	return `Retrieves and analyzes logs from various sources (Kubernetes, Loki, Elasticsearch, Datadog, Signoz) by translating natural language questions into log queries. Handles its own resource discovery (e.g., finding the correct pod name or namespace) and runs investigation loops over saved log files when the user is asking about root causes. Use this for: fetching application or container logs, searching log entries by keyword or time range, troubleshooting pod/container errors via log output, correlating logs across services. Do NOT use for: querying performance metrics (use ` + "`metrics`" + ` agent), running kubectl commands (use ` + "`kubectl`" + ` or ` + "`kubectl_execute`" + `), or querying Kubernetes events (use ` + "`events`" + ` agent).

When invoking this agent, preserve the user's intent wording in the per-step query:
  - Investigation — phrasings that contain causal words (why / root cause / diagnose / troubleshoot / what caused / broken / failing / crash) or that ask whether issues, outages, or failures occurred. Keep that wording; the agent's classifier uses it to pick the multi-grep investigation workflow with mandatory Call A + E1/E2 recovery.
  - Enumeration — phrasings like "list errors", "show errors", "distinct errors", "summarize errors". Preserve; routes to the per-signature aggregation flow.
  - Routine — phrasings like "recent logs", "tail logs", "last N minutes". Preserve; routes to a single small fetch.
Paraphrasing an investigation as a flat "get logs for <workload>" downgrades it to routine and skips the deeper analysis.`
}

func (l *LogAgent) GetPlannerType() core.AgentPlannerType {
	return core.AgentPlannerTypeReAct
}

// GetModelCategory explicitly opts into Retrieval, matching agentModelCategory's default for untagged agents.
func (l *LogAgent) GetModelCategory() llmruntime.ModelTier {
	return llmruntime.ModelTierRetrieval
}

func (l *LogAgent) GetSupportedTools(ctx *security.RequestContext) []toolcore.NBTool {
	l.toolsOnce.Do(func() {
		// Direct resource_search_execute tool, not the resource_search agent
		// — the agent-as-tool fans out to Datadog/cloud resource search even
		// for pure-Kubernetes questions that never need those backends.
		names := []string{tools.ToolResourceSearch, FetchLogsDirectToolName, toolcore.ToolExecuteShellCommand}
		var tl []toolcore.NBTool
		for _, name := range names {
			if t, ok := toolcore.GetNBTool(l.accountId, name); ok {
				tl = append(tl, t)
			}
		}
		l.tools = tl
	})
	return l.tools
}

// GetSystemPrompt builds the agent's prompt from the mode classifier and
// shared/mode-specific instruction blocks further down this file, plus
// routineAppAnchor (ROUTINE mode only, see its doc comment).
func (l *LogAgent) GetSystemPrompt(ctx *security.RequestContext, query core.NBAgentRequest) core.NBAgentPrompt {
	mode := classifyLogModeV3(query.Query, query.OriginalQuery)

	var instructions []string
	instructions = append(instructions,
		fmt.Sprintf("**MODE = %s** (set deterministically from the user's verbatim question; workflow below is narrowed to this mode only).", logModeNameV3(mode)),
	)
	instructions = append(instructions, sharedHeaderAndWorkflow(l.provider)...)

	switch mode {
	case logModeInvestigationV3:
		instructions = append(instructions, investigationInstructions(l.provider)...)
	case logModeEnumerationV3:
		instructions = append(instructions, enumerationInstructions(l.provider)...)
	default:
		instructions = append(instructions, routineAppAnchor()...)
		instructions = append(instructions, canonicalQueryAuthoringForRoutine(l.accountId, l.provider))
		instructions = append(instructions, routineInstructions(l.provider)...)
		instructions = append(instructions, routineParallelFollowupReads())
	}

	instructions = append(instructions, logAnalysisExecutionInstructions()...)
	instructions = append(instructions, outputFormatInstructions(mode)...)
	if query.ParentAgentId != "" && query.ParentAgentId != query.AgentId && query.ParentAgentId != uuid.Nil.String() {
		instructions = append(instructions, "**Sub-agent response:** Return compact findings for the calling agent to compose the user-facing answer: conclusion, relevant counts and time bounds, exact evidence/examples, artifact references, and limitations or unresolved questions. Preserve requested detail and causal reasoning, but omit conversational introductions, repeated summaries, and duplicated raw records. The calling agent will combine these findings with other evidence; do not claim the overall investigation is complete.")
	}
	// The original question is per-request text (for an event investigation it
	// carries the whole event payload). It goes last so everything above it is
	// identical across requests in the same mode and stays in the provider's
	// prompt cache across runs (#39633).
	if orig := strings.TrimSpace(query.OriginalQuery); orig != "" && orig != strings.TrimSpace(query.Query) {
		instructions = append(instructions,
			fmt.Sprintf("**Original user question:** %q", orig),
		)
	}

	return core.NBAgentPrompt{
		Role:         "an SRE expert that investigates logs across multiple backends",
		Instructions: instructions,
		Constraints:  sharedConstraints(mode, l.provider),
	}
}

// routineAppAnchor overrides sharedHeaderAndWorkflow's step-1 resource_search
// mandate for ROUTINE mode only, case 1c (bare service/app/deployment name, no
// pod given): resource_search_execute already does a DB-first lookup, so a
// kubectl pre-check ahead of it is redundant. Cases 1a/1b are unchanged.
//
// Namespace is NOT optional: a cluster can host several similarly-named
// namespaces (e.g. per environment), so an unscoped app-anchor fetch can
// silently return a different namespace's logs. Always confirm the exact
// namespace before fetching.
func routineAppAnchor() []string {
	resolvedBullet := "  - `exact` / `unique` / `unique_owner` (or every result shares one namespace): resolved — you now have namespace + app. Build a canonical query for `fetch_logs_direct`, or use a natural-language command like `\"all logs for app <name> in <namespace>\"` if you cannot map the fields confidently."
	return []string{
		"**This refines workflow step 1c (bare service/app/deployment name, no pod).** Call `resource_search_execute` exactly as step 1 already says (`suggestions`, omit `namespace`, normalize spaces/underscores to hyphens e.g. relay_server → relay-server) — do NOT precede it with a `shell_execute` kubectl round-trip, it already does a DB-first lookup and falls back to kubectl itself on a miss, so a manual pre-check would just re-derive what one call already resolves. Then use its `match_quality` field to resolve the namespace instead of guessing:",
		resolvedBullet,
		"  - `multiple` (spans more than one namespace — common on a cluster hosting several environments): do NOT silently pick one. Prefer the PLAIN base namespace (the one with no environment suffix) ONLY when exactly one such candidate exists, and say so in your final answer. Otherwise report the ambiguity (list the candidates) instead of fetching.",
		"  - `none`: the name may not be an exact k8s identifier — broaden the call (drop `resource_type`, try a shorter fragment) before falling back to `shell_execute`.",
	}
}

// routineParallelFollowupReads extends investigationInstructions' "chain
// multiple shell_execute reads into ONE call" rule to ROUTINE mode, where a
// follow-up read is the exception rather than the rule — mandating one
// chained command instead of separate actions makes compliance structural
// rather than dependent on the model choosing to batch.
func routineParallelFollowupReads() string {
	return "**If you do need more than one shell_execute look at the file_ref, chain them into ONE call** (`cmd1; echo '---'; cmd2`) instead of separate actions — one round trip instead of two."
}

// canonicalQueryAuthoringForRoutine gives ROUTINE-mode callers the field
// guidance needed to supply a canonical query once resource_search resolves
// namespace and app. The unified planner still checks the supplied query.
func canonicalQueryAuthoringForRoutine(accountId string, provider services_server.ObservabilityProvider) string {
	fields, indices := fetchLabelsAndIndices(accountId, provider)
	labelMappings := provider.Capabilities.LabelMappings

	var b strings.Builder
	b.WriteString("**Call fetch_logs_direct with canonical JSON, not a sentence — this is the default for ROUTINE mode once you know namespace + app.** Pass the canonical JSON query as `command`; fetch_logs_direct runs it as written, so get the fields right. Schema: `{\"where\": {\"<field>\": {\"<operator>\": \"<value>\"}}, \"time_range\": \"<string>\", \"limit\": <number>}` (use `_and`/`_or` arrays of filter objects for multiple conditions). Operators: _eq, _neq, _gt, _gte, _lt, _lte, _in, _like, _ilike, _contains, _is_null.\n")

	canonical := resolveCanonicalLogFields(provider.Capabilities.CanonicalFields, labelMappings, fields)
	if len(canonical) > 0 {
		b.WriteString("Canonical fields for this backend (use these names exactly; the server translates each one to the backend's own field):\n")
		for _, k := range canonical {
			fmt.Fprintf(&b, "  - %s\n", k)
		}
		b.WriteString("**HARD RULE:** use ONLY a canonical_name above (or, if none fits, an advertised backend label) — never invent a field name. A namespace-only question filters on the namespace canonical_name ONLY, never the app/workload field — a namespace is not an app name.\n")
	}
	if len(fields) > 0 {
		fmt.Fprintf(&b, "Backend labels (fallback only, when no canonical_name fits): %s\n", strings.Join(fields, ", "))
		b.WriteString(duplicateLabelHeuristicHint)
	}
	if len(indices) > 0 {
		keys := make([]string, 0, len(indices))
		for k := range indices {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		idx := make([]string, 0, len(keys))
		for _, k := range keys {
			idx = append(idx, fmt.Sprintf("%s (%s)", k, indices[k]))
		}
		fmt.Fprintf(&b, "Available indices (pick the most relevant, or omit `index` to use the account default): %s\n", strings.Join(idx, ", "))
	} else if provider.DefaultIndex != "" {
		fmt.Fprintf(&b, "Account default log index (used when `index` is omitted): %s.\n", provider.DefaultIndex)
	}
	b.WriteString(logCountQueryRule(provider))
	b.WriteString("Copy every workload/pod/namespace/container name verbatim from the user's question — never substitute or drop one. Honour an explicit time window exactly (\"last 30m\" → `\"time_range\": \"30m\"`); default to `\"1h\"` / `\"limit\": 1000` when none was given. If you are not fully confident the canonical JSON is correct, phrase a natural-language `command` instead — the unified planner handles it before execution.\n")

	return b.String()
}

// preBuiltCanonicalQuery recognizes canonical `{"where": ...}` JSON in a
// planner response. A natural-language command cannot have this shape.
func preBuiltCanonicalQuery(s string) (string, bool) {
	trimmed := strings.TrimSpace(s)
	if !strings.HasPrefix(trimmed, "{") {
		return "", false
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return "", false
	}
	if _, ok := parsed["where"]; !ok {
		return "", false
	}
	return trimmed, true
}

// logCountQueryRule offers the count form of a canonical query: the backend counts
// every matching line in the window, where a line read stops at its limit and leaves
// a count of a sample. Empty where the backend cannot count or count mode is switched
// off (tools.LogCountEnabled), so those prompts stay as they were.
func logCountQueryRule(provider services_server.ObservabilityProvider) string {
	if !tools.LogCountEnabled(provider) {
		return ""
	}
	return "**Counting:** when the CURRENT question asks HOW MANY lines match (a count, a total, a number per pod / namespace / level / time bucket), add `\"count\":{\"group_by\":[\"pod\"]}` with up to 3 field names from the lists above (omit `group_by` for one total) and emit NO `limit` (the one exception to the mandatory `limit`): the backend then counts every matching line in the window instead of returning a sample of lines. Keep the `where` filter and the window exactly as for a line query. Add `\"interval\": \"<5m|1h|1d>\"` inside `count` only for a count per time bucket; without it each group gets one count for the whole window. `count.limit` is how many groups come back, largest first (default 100, at most 1000); raise it when a per-pod or per-<field> question may have more groups than that. Decide whether to count from the current question alone: when the original question asked for a count and the current one asks to see lines or messages, return lines.\n"
}

// logCountResponseRule tells the model how to read a count-mode answer. Empty where the
// backend cannot count or count mode is switched off (tools.LogCountEnabled).
func logCountResponseRule(provider services_server.ObservabilityProvider) string {
	if !tools.LogCountEnabled(provider) {
		return ""
	}
	return " A `\"mode\": \"count\"` response is the backend's exact count over `counted_window`, not a sample: report `total` and `series` as the answer, and do not re-count it with a shell pass or check it with another fetch. When the question also asks to see lines, fetch those separately with an ordinary line query after the count, as examples only. A count response with `\"counted\": false` is not an answer: fix the query as its `suggestion` says and count again. Pass on `inline_note` (partial per-group detail) and `total_note` (`total` is a lower bound: say \"at least\"), and say so when `count.groups_omitted` is above 0."
}

// duplicateLabelHeuristicHint nudges the model toward short Kubernetes-native
// label names (app/namespace/pod) over OTel-duplicate equivalents
// (k8s_deployment_name, etc.) when advertising fallback backend labels — on
// accounts with sparse label-mapping enrichment, the short form is more
// often the one with actual populated data.
const duplicateLabelHeuristicHint = "**When multiple backend labels could represent the same concept** (e.g. both `app` and `k8s_deployment_name` for workload identity, or `namespace` and `k8s_namespace_name`), prefer the SHORT Kubernetes-native form (`app`, `namespace`, `pod`) over an OTel-semantic-convention duplicate (`k8s_deployment_name`, `k8s_namespace_name`, `k8s_pod_name`, `service_name`, `service_namespace`) — on accounts without full label-mapping enrichment the short form is more often the one with actual populated values; the OTel-style duplicate can exist in the label schema with no matching data and silently returns zero rows.\n"

// buildCanonicalLogQueryPromptV3 is this agent's own copy of
// FetchLogsAgent.buildCanonicalLogQueryPrompt, with duplicateLabelHeuristicHint
// appended after each backend-labels listing.
func buildCanonicalLogQueryPromptV3(provider services_server.ObservabilityProvider, fields []string, indices map[string]string) string {
	providerName := provider.Provider
	labelMappings := provider.Capabilities.LabelMappings
	defaultIndex := provider.DefaultIndex

	supportedOperators := resolveQueryOperators(provider.Capabilities.SupportedOperators)
	opSet := make(map[string]struct{}, len(supportedOperators))
	for _, op := range supportedOperators {
		opSet[op] = struct{}{}
	}
	hasOp := func(op string) bool { _, ok := opSet[op]; return ok }

	// Prefer what the backend says it will resolve; fall back to the mapping keys,
	// which is what this prompt used before `canonical_fields` existed (#39573).
	canonical := resolveCanonicalLogFields(provider.Capabilities.CanonicalFields, labelMappings, fields)
	useCanonical := len(canonical) > 0

	var b strings.Builder
	b.WriteString("**GOAL:** Only Generate Query, Cannot Execute Query.\n")
	b.WriteString("You are an expert in generating provider-independent JSON log queries from natural language.\n")
	b.WriteString("Your goal is to create a valid JSON query based on the user's question.\n")
	b.WriteString("Follow this JSON schema:\n")
	b.WriteString(`{"where": {"<field>": {"<operator>": "<value>"}}, "_or": [ ... ], "_and": [ ... ]}, "limit": <number>, "time_range": "<string>", "start_time": "<string>", "index": "<string>"}` + "\n")
	b.WriteString("The `where` clause is for filtering. For `_and` or `_or` operators, the value is an array of filter objects.\n")
	fmt.Fprintf(&b, "  - **Operators**: %s\n", strings.Join(supportedOperators, ", "))

	if useCanonical {
		b.WriteString("\n**Canonical fields for THIS backend. Use these names exactly as written; the server translates each one to this backend's own field automatically:**\n")
		for _, k := range canonical {
			fmt.Fprintf(&b, "   - %s\n", k)
		}
		b.WriteString("Map the user's wording to the closest canonical_name above:\n")
		b.WriteString("   - a workload / service / app / deployment name → the workload canonical_name (e.g. `app`)\n")
		b.WriteString("   - a pod name → the pod canonical_name (e.g. `pod`)\n")
		b.WriteString("   - a namespace → the namespace canonical_name (e.g. `namespace`)\n")
		b.WriteString("   - a container name → the container canonical_name (e.g. `container`)\n")
		b.WriteString("   - log text / error keywords → the log-text canonical_name (e.g. `message`)\n")
		b.WriteString("ALWAYS prefer a `canonical_name` over a backend label that refers to the SAME concept — a backend label is a fallback ONLY for a concept that has NO matching canonical_name. Use ONLY names that appear in the lists above (a `canonical_name`, or an advertised backend label); never invent or guess a field name.\n")
		b.WriteString("**Namespace vs workload — do NOT confuse them.** When the question names a NAMESPACE but NO specific workload/app/pod (e.g. \"errors in nudgebee\", \"logs in the demo namespace\", \"401s in nudgebee\", \"anything failing in <ns>\"), filter on the namespace canonical_name ONLY — NEVER put that value in the workload/app/pod field. A bare environment / namespace name (nudgebee, demo, prod, staging, …) is NOT an app name.\n")
		if len(fields) > 0 {
			b.WriteString("Backend labels (use ONLY when NO canonical_name above fits the concept):\n")
			fmt.Fprintf(&b, "   %s\n", strings.Join(fields, ", "))
			b.WriteString(duplicateLabelHeuristicHint)
		}
		b.WriteString("**HARD RULE — field names:** Emit ONLY a `canonical_name` from the list above (or, if none fits, a backend label from the line above). NEVER invent a field name. In particular do NOT emit `service_name`, `service.name`, `service`, `pod`, `message`, `namespace`, or `container` unless that exact word is listed above as a canonical_name — if the word is not listed, use the listed canonical_name for the same concept (e.g. for a workload/service name use the workload canonical_name, which is often `app`).\n")
	} else {
		nativeFields := fields
		if len(nativeFields) == 0 {
			nativeFields = []string{tools.LegacyLogTextToken, "namespace", "pod"}
		}
		b.WriteString("AVAILABLE FIELDS for query building\n")
		fmt.Fprintf(&b, "  - **Fields**: %s\n", strings.Join(nativeFields, ", "))
		b.WriteString(duplicateLabelHeuristicHint)
		b.WriteString("- MUST use ONLY the fields listed above. Do not invent fields.\n")
	}

	if len(indices) > 0 {
		keys := make([]string, 0, len(indices))
		for k := range indices {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		indexList := make([]string, 0, len(indices))
		for _, name := range keys {
			indexList = append(indexList, fmt.Sprintf("%s (%s)", name, indices[name]))
		}
		b.WriteString("AVAILABLE ELASTICSEARCH INDICES:\n")
		fmt.Fprintf(&b, "  %s\n", strings.Join(indexList, ", "))
		if defaultIndex != "" {
			fmt.Fprintf(&b, "  Account default index (used when `index` is omitted): %s\n", defaultIndex)
		}
		b.WriteString("Pick the most relevant index based on the user's question. If unsure, omit the index field to use the account default.\n")
	} else if defaultIndex != "" {
		fmt.Fprintf(&b, "Account default log index (used when `index` is omitted): %s. Omit the `index` field unless the user's question implies a different source.\n", defaultIndex)
	}

	b.WriteString("\n**Constraints:**\n")
	b.WriteString("- Use ONLY the operators listed above. Do not invent operators.\n")
	switch {
	case hasOp("_ilike"):
		b.WriteString("- Prefer the `_ilike` operator for case-insensitive text/pattern matches over `_eq`.\n")
	case hasOp("_like"):
		b.WriteString("- Prefer the `_like` operator for text/pattern matches over `_eq`.\n")
	case hasOp("_contains"):
		b.WriteString("- Prefer the `_contains` operator for substring text matches over `_eq`.\n")
	}
	b.WriteString("- **HARD RULE — values come from the QUESTION, never from the examples.** Copy every workload / pod / namespace / container name from the user's question VERBATIM into the filter value (\"llm-server\", \"nudgebee\", \"ordered-app-0\"). NEVER substitute a different name you happen to know (do NOT turn \"ordered-app\" into \"order-service\", or \"nudgebee\" into \"production\"), and NEVER drop a name the user gave (a question naming both an app AND a namespace MUST produce a filter on BOTH). The literal values in the examples below (checkout, prod, ...) are ILLUSTRATIVE ONLY.\n")
	b.WriteString("- Do not answer questions without generating a query.\n")
	b.WriteString("- Return only the JSON query object enclosed in triple backticks.\n")

	b.WriteString("\n**Strategy is the caller's responsibility, not yours:**\n")
	b.WriteString("Translate the natural-language question into a query that reflects exactly what was asked. ")
	b.WriteString("Do NOT add an error-pattern filter (e.g. on the log-body field) unless the question explicitly asks for errors/warnings/failures. ")
	b.WriteString("If the caller asks for \"all logs\" or \"recent logs\" with no error keyword, emit a query with NO log-body filter.\n")

	b.WriteString("\n**Always emit `time_range` and `limit` (mandatory):**\n")
	b.WriteString("- A window in the question is a HARD constraint — honour it EXACTLY: \"last 1h\" → `\"time_range\": \"1h\"`, \"last 30m\" → `\"30m\"`, \"last 15m\" → `\"15m\"`. NEVER widen or shrink a window the user gave, whatever the intent (an error/investigation question that says \"last 15m\" still uses `\"15m\"`).\n")
	b.WriteString("- An explicit limit in the question is ALSO a HARD constraint — honour it EXACTLY: \"limit 25\" / \"--tail 25\" → `\"limit\": 25`. NEVER widen or increase a limit the caller gave.\n")
	b.WriteString("- ONLY when the question gives NO window or limit, pick a default from intent: investigation (\"why is X broken\", \"diagnose\", \"what caused\", \"root cause\", \"failing\", \"crash\") → `\"time_range\": \"24h\"`, `\"limit\": 5000`; routine (\"show me logs\", \"recent logs\", \"tail\") → `\"time_range\": \"1h\"`, `\"limit\": 1000`.\n")
	b.WriteString("- Explicit constraints in the CURRENT question ALWAYS override defaults and original user question intent.\n")
	b.WriteString(logCountQueryRule(provider))

	b.WriteString("\n**Examples:**\n")
	examples := logQueryExamples(providerName, useCanonical, supportedOperators)
	for i, ex := range examples {
		fmt.Fprintf(&b, "Example %d:\n  Question: %s\n  Answer: %s\n", i+1, ex.Question, ex.Answer)
		if ex.Explanation != "" {
			fmt.Fprintf(&b, "  Explanation: %s\n", ex.Explanation)
		}
	}

	return b.String()
}

// This file holds the `logs` agent's own mode-classification and prompt
// content. The V3 suffix on logModeV3 (and classifyLogModeV3,
// enumerationVerbsREV3) is historical — it once avoided a collision with a
// separate fetch_logs classifier — not a versioning relationship.

// logModeV3 is the deterministic intent bucket the Go classifier emits, so
// the `logs` agent's prompt carries a single authoritative MODE flag instead
// of asking the LLM to classify on the fly.
type logModeV3 int

const (
	logModeRoutineV3 logModeV3 = iota
	logModeInvestigationV3
	logModeEnumerationV3
)

func logModeNameV3(m logModeV3) string {
	switch m {
	case logModeInvestigationV3:
		return "INVESTIGATION"
	case logModeEnumerationV3:
		return "ENUMERATION"
	default:
		return "ROUTINE"
	}
}

// Classifier patterns for this agent's own mode classifier.
var (
	enumerationVerbsREV3 = regexp.MustCompile(`(?i)\b(show|list|summari[sz]e|categori[sz]e|enumerate)\b.{0,30}\b(error|errors|failures|exceptions|issues)\b|what\s+(kinds?\s+of\s+)?errors|\bdistinct\s+errors?\b`)
	investigationVerbsRE = regexp.MustCompile(`(?i)\bwhy\b|\broot\s+cause\b|\bdiagnos\w*\b|\btroubleshoot\w*\b|\bdebug\w*\b|\binvestigat\w*\b|\bwhat\s+(caused|happened|went\s+wrong|broke|broken)\b|\bwere\s+there\b|\bbroken\b|\bfailing\b|\bcrash\w*\b`)
	causeWordingRE       = regexp.MustCompile(`(?i)(^|[\s,.;:(])(why|root\s+causes?|diagnose|diagnosing|diagnosis|troubleshoot|troubleshooting|investigate|investigating|what\s+(caused|went\s+wrong))($|[\s,.;:?!)])`)
)

// classifyLogModeV3 buckets the user's intent: the verbatim user question
// (OriginalQuery) wins over a parent planner's per-step paraphrase. Asking for a
// cause beats enumeration: "show errors in checkout, why is it failing" needs the
// broad fetch around the errors, which ENUMERATION's filtered fetch drops. The
// looser investigation words do not: "show errors in the crashing pod" is a list.
// Whole words only, so a name like investigation-service or diagnostics is not asking.
func classifyLogModeV3(query, originalQuery string) logModeV3 {
	q := strings.TrimSpace(originalQuery)
	if q == "" {
		q = strings.TrimSpace(query)
	}
	if causeWordingRE.MatchString(q) {
		return logModeInvestigationV3
	}
	if enumerationVerbsREV3.MatchString(q) {
		return logModeEnumerationV3
	}
	if investigationVerbsRE.MatchString(q) {
		return logModeInvestigationV3
	}
	return logModeRoutineV3
}

// sharedHeaderAndWorkflow returns the role + steps 1, 2, 2a (resource
// resolve, fetch, name-resolution recovery) — applies to every mode. Names
// resource_search_execute and fetch_logs_direct directly (this agent's real tool names),
// so there is no separate patch-note block to keep in sync.
func sharedHeaderAndWorkflow(provider services_server.ObservabilityProvider) []string {
	step2 := "  2. **Fetch the logs** by calling `fetch_logs_direct`. A complete query matching the account's default log provider is passed verbatim and takes precedence over canonical JSON. A provider-native template is passed with the concrete values needed to resolve its placeholders. If you loaded relevant user knowledge, copy its relevant query examples, templates, field/index conventions, and mandatory scope constraints verbatim into the optional `knowledge_context`; do not classify them yourself. Otherwise follow your mode's step 3: use natural language, or canonical JSON in ROUTINE mode. The response is a JSON envelope with the rendered query and raw logs."
	return []string{
		"**Role:** You are an SRE expert that retrieves and investigates logs from configured backends. Your goal is to answer the user's question accurately, citing concrete log evidence.",

		"**Workflow:**",
		"  1. **Resolve the resource** the user is asking about. Use `resource_search_execute` when ANY of these apply:",
		"     a. The name is ambiguous (no namespace, partial match, common service name).",
		"     b. The name looks like a **workload** (Deployment / StatefulSet / DaemonSet / Job) but you need pod logs. Workload-managed pods have hash suffixes (the Deployment→ReplicaSet→Pod pattern: `<workload-name>-<6-10 hex>-<5 alphanumeric>`). A bare workload name without that suffix is NOT a valid pod name; calling `fetch_logs_direct` with `pod=<workload-name>` resolves to zero entries because Kubernetes pod names always carry the suffix.",
		"     c. The user gave a service / app / deployment name and didn't specify a pod.",
		"     Skip resource_search_execute ONLY when either (1) the framework-generated `<resolved_targets>` block carries `status=\"confirmed\"`, exact pod member names, and their namespace, or (2) the question itself already carries one or more exact resolved pod names — each has the hash suffix described above, OR follows a StatefulSet ordinal pattern (`<sts-name>-<integer>`, e.g. `kafka-0`, `mysql-0`) — together with their namespace. A `candidate` target alone never suppresses discovery. Reuse every confirmed/supplied pod directly; do not rediscover a workload the parent already resolved. If a direct fetch later reports not found, Step 2a remains mandatory and safely re-resolves stale pods.",
		"     Call it with structured JSON matching its own schema — `{\"resource_name\": \"<name>\", \"namespace\": \"<ns>\", \"search_type\": \"suggestions\"}` — not a free-text command string. `suggestions` is the right mode for this workflow — it resolves a workload to its live pods (and their owner references) in one lookup — and it is also what the tool falls back to when `search_type` is absent, so a call that omits it still behaves correctly. Pass it explicitly anyway. Omit `namespace` only when the user genuinely didn't give one.",
		step2,
		"  2b. **Read the response metadata before you shell out.** The inline logs end in bracketed markers, and the `logs_complete` field says machine-readably whether the inline text is the whole saved file — it is about inline versus `file_ref` only, never about whether the fetch got the whole window (that is `read_coverage`, 2d, and a `[... partial read ...]` marker can sit next to `logs_complete: true`). `[... complete — all fetched lines are shown above ...]` (`logs_complete: true`) means all fetched lines are visible: a simple listing needs no shell call. For requested counts, grouping, correlation, or investigation sweeps not already fully supplied with counts and coverage by the response, process the saved file with Python or shell instead of estimating from inline text. `[... N more bytes truncated ...]` (`logs_complete: false`) means `file_ref` has more — and the inline portion is the FIRST lines of that same file in EXACTLY the same format. Follow `logs_format_hint`: for `timestamp_tab_source_tab_message`, read line-by-line and split on the first two TABs (timestamp, source, message — the message may itself contain tabs); the source column names the pod, namespace and container, so per-pod questions are answered from it, never from pod names guessed out of message text; never JSON-decode the whole file. You never need a separate `head` call to discover the layout." + logCountResponseRule(provider),
		"  2c. **Surface `kubectl_disclosure` when present.** On the kubectl backend, the fetch response may carry a `kubectl_disclosure` field — it means what you're seeing was narrowed: a multi-pod workload was read from only one pod, and/or a filter/line-cap was applied server-side. When it's non-empty, state that caveat explicitly in your final answer (which pod(s) went unread, any filter applied) rather than reporting on the narrowed slice as if it were the whole picture. Empty or absent means nothing was narrowed.",
		"  2d. **Surface `read_coverage` when present.** The fetch response carries a `read_coverage` field, and the same text as a `[... partial read ...]` marker at the end of `logs`, when the read stopped at its line limit or the backend stopped before reading the whole window (then every count is a lower bound: \"at least N\"): it names the span of the lines returned against the window that was asked for. The lines you have are then part of that window, not all of it — never describe them as all the logs for the window, and treat anything in the unread span (when a problem began, what preceded it) as unknown. State the caveat in your final answer with the span actually read and the span that was not, so whoever reads your answer can ask for it. Do not chain further fetches to cover the rest: in INVESTIGATION mode the bounded antecedent fetch of step 5 is the one follow-up read, and when that read is itself partial you report it; in ROUTINE mode you do not fetch again. When the user asked for a number of lines (\"last 200 lines\"), reaching the limit is the request being met and needs no caveat. Absent means only that the limit asked for was not reached.",
		"  2a. **Recovery from name resolution failure.** If `fetch_logs_direct` returns an error containing \"pod not found\", \"(NotFound)\", \"no resources found\", or similar — the resource name didn't resolve. You MUST:",
		"     - Call `resource_search_execute` with the original name and namespace: `{\"resource_name\": \"<name>\", \"namespace\": \"<ns>\", \"search_type\": \"suggestions\"}`.",
		"     - Take the resolved pod name (with hash suffix) from the search result.",
		"     - Re-call `fetch_logs_direct` with the resolved pod name.",
		"     Do NOT give up after one failed fetch. Do NOT fall back to a narrower query. Do NOT report \"no issues\" based on a fetch that errored — the fetch failure means we have no log evidence yet, so any conclusion about health is unsupported.",
	}
}

// routineInstructions returns the body for MODE = ROUTINE: a single small
// fetch, no shell_execute pass, no widening. Canonical query authoring is the
// default; natural language remains a fallback when field mapping is uncertain.
func routineInstructions(provider services_server.ObservabilityProvider) []string {
	step3 := "  3. **Single fetch is enough — call `fetch_logs_direct` with canonical JSON, not a sentence.** This applies whether you resolved namespace + app/pod via resource_search (step 1/1c) OR the user already gave you an exact pod name (step 1's skip-resource_search case) — either way, build `{\"where\": {...}, \"time_range\": \"...\", \"limit\": <n>}` per the field rules above and call `fetch_logs_direct` with it. The unified planner checks the query before execution. This is the ROUTINE-mode default — use a natural-language `command` ONLY if you cannot map the resolved resource to a canonical field name (see the Label-anchor rules below for the equivalent NL phrasing). Keep limits small (200-1000 lines)."
	if tools.LogCountEnabled(provider) {
		step3 += " For a count question, use the `count` form when the field rules above offer it, with no `limit`."
	}
	wideWindow := "  3a. **A window over 1h is not one unfiltered read.** A line read keeps only the newest lines up to its limit, which on a busy service can be seconds of the window. Unless the user asked for the raw lines, put what the question is after in `where` and keep the whole `time_range`. For a general check of a service, that is error-class lines: an `_or` of the message field with `_ilike` on `%error%`, `%fail%`, `%panic%` and `%timeout%`. Say in your answer that you read error-class lines."
	if tools.LogCountEnabled(provider) {
		wideWindow += " Get the totals for the whole window with the `count` form."
	}
	return []string{
		"**Workflow (Routine):**",
		step3,
		wideWindow,
		labelAnchorRules(true),
		"  4. **Read the fetch response.** Answer from the inline logs in the fetch_logs_direct envelope.",
		"  5. **Use the envelope for simple listings.** For requested calculations, filtering or grouping absent from the envelope, process the saved file once with Python or shell. Otherwise rely on the inline logs for your reply.",
		"  6. **No widening on empty result — this is a hard stop, not a suggestion.** If `fetch_logs_direct` returns no matching log lines for the user's window, you MUST NOT call `resource_search_execute`, `shell_execute`, or `fetch_logs_direct` again to broaden, re-check, or verify — not a different label, not a wider filter, not raw kubectl, not pod events, not sibling resources. State \"no logs found in <window>\" in your final answer and STOP: make NO further tool calls this turn. This mode is for routine viewing, not investigation — an empty result here is a valid, complete answer, not a signal to dig further.",
	}
}

// logCountPerLabelRule tells INVESTIGATION and ENUMERATION mode, which phrase their
// fetches in natural language, to ask the backend for per-label counts instead of
// counting fetched lines: "list error counts per pod" lands in ENUMERATION and "were
// there more errors per pod" in INVESTIGATION, where the canonical count form of
// ROUTINE mode is not in the prompt. modeTail says what the mode's own fetches remain
// for. Empty where the backend cannot count or count mode is off
// (tools.LogCountEnabled), so those prompts stay as they were.
func logCountPerLabelRule(provider services_server.ObservabilityProvider, modeTail string) []string {
	if !tools.LogCountEnabled(provider) {
		return nil
	}
	return []string{"     - **Counts per label:** when the question asks how many lines match per pod / namespace / container / level / time bucket (\"error counts per pod\", \"errors per hour\"), get those numbers with a separate `fetch_logs_direct` call phrased as a count over the question's window — \"count error lines per pod in namespace <ns> in the last <window>\" — which the backend answers by counting every matching line (`\"mode\": \"count\"`). Never count those groups from fetched lines: a fetch stops at its limit. Decide this from the current question, not from an alert or event text quoted with it. " + modeTail}
}

// investigationInstructions returns the body for MODE = INVESTIGATION.
func investigationInstructions(provider services_server.ObservabilityProvider) []string {
	out := []string{
		"**Workflow (Investigation):**",
		"  3. **Broad first-pass fetch (newest-first).** You MUST phrase the fetch with `last 24h, limit 5000`. The `time_range` and `limit` are MANDATORY — a bare phrasing like \"recent logs for X\" produces a narrow 1h/1000 default that misses errors which happened earlier in the pod's lifetime (cron schedulers, replay-style fixtures, jobs that backfill historical data at startup all routinely emit errors hours before the test runtime). A 24h/5000 fetch covers the full pod lifecycle for most workloads.",
		labelAnchorRules(false),
		"     - Do NOT include words like \"errors\", \"exceptions\", \"failures\", \"5xx\" in the fetch_logs_direct question (those force a body filter at the database that excludes the surrounding context).",
		"     - For very chatty services that hit the 5000 limit on a 24h window, narrow by container or stream — never by error keyword.",
	}
	out = append(out, logCountPerLabelRule(provider, "The ban on error keywords above is for the broad fetch: a count names what it counts. Keep this broad fetch and the sweeps below for the evidence and the trigger.")...)
	out = append(out,
		"  4. **Complete the diagnostic evidence.** Reuse evidence already available with sufficient coverage. If error bounds/counts or trigger context are missing and file_ref is non-empty, compute the missing evidence in exactly ONE shell_execute call using Python or a shell pipeline. Do not run a separate action for each pattern or repeat completed calculations.",
		"     Wait for fetch_logs_direct to finish and use its actual file_ref; never batch analysis with the fetch that creates its input file.",
		"     In that execution, scan all fetched records, parsing them according to logs_format_hint. Sweep A: match the question-relevant error patterns, count matches, and compute parsed earliest/latest timestamps across all matches. Sweep B: search for relevant trigger context preceding the earliest observed error. Keep exact representative lines and their line numbers; bound displayed examples only AFTER computing counts and time bounds. Return these results together. The saved file may be newest-first or unordered; do not derive bounds from head/tail samples.",
		"     Use the earliest observed match as T for any antecedent fetch. If the fetched window or limit cuts off earlier records, disclose that true onset is unknown. Trigger evidence often lives in WARN/INFO/CONFIG lines; temporal proximity alone does not prove causation.",
		"     **Tailor both pattern sets to the question actually asked** — starting patterns for Sweep A are `error|fatal|panic|exception|traceback`, and for Sweep B `reload|reconfigur|deploy|rollout|secret.rotat|config.changed|started|loaded`; use case-insensitive matching. These are starting points, not a fixed list. A latency question wants `timeout|deadline|slow|context.deadline|elapsed`; an auth question wants `401|403|token|expired|unauthorized`; a question naming a specific id, host, or endpoint should grep for that literal. Add, replace, or drop patterns as the question warrants — but keep it to the SAME single command.",
		"  5. **Second-pass targeted antecedent fetch (only if Sweep A finds an error timestamp).** Call fetch_logs_direct again with `\"all logs for <pod> in <namespace> from <T-5min> to <T>, limit 500, in chronological forward order\"`. This pulls the trigger context (config reload, deploy, secret rotation) immediately preceding the error — bounded by explicit `start_time`/`end_time`, so forward+limit is safe. Wait for this call to complete and observe its `file_ref`, THEN re-run Sweep B's grep on it as a separate, later iteration — never in the same batch as this fetch_logs_direct call. Skip if Sweep B already found a clear trigger.",
		"  6. **Empty-result recovery (MANDATORY two-step — DO NOT skip):**",
		"     Step E1 — re-grep with case-insensitive + broader keywords on the SAME file:",
		"       `grep -inE \"error|fail|fatal|panic|exception|traceback|connection.refused|connectionerror|cannot.connect|timed.out|timeout|denied|unreachable\" <file_ref> | head -20`",
		"       If the broader case-insensitive patterns were already checked across the full fetched file in step 4, reuse that result. Otherwise check them now; a narrower pattern set can miss protocol idioms such as `timed out` or `unreachable`.",
		"     Step E2 — only if Step E1 is also empty, widen the fetch:",
		"       Re-call fetch_logs_direct with `\"all logs for <pod> in <namespace> last 7d, limit 5000\"` (widen the *window*, not the limit — 5000 is the recommended max across providers). Wait for it to complete, THEN re-run the Step E1 grep on the new file_ref in a later iteration — never in the same batch as this fetch_logs_direct call.",
		"       If the user's question or any earlier observation mentions a specific timestamp, ALSO issue a narrower targeted fetch around that timestamp.",
		"     Step E3 — only if Step E2 is also empty, read the file plainly before concluding \"no errors\": `head -100 <file_ref>` (or a representative sample). Every grep pass so far assumed the incident is logged as an error-shaped line — a component that fails quietly (an eviction policy, a rate limiter, a resource ceiling correctly doing its job) can log the actual mechanism at INFO or with no error-shaped word at all, and Sweep A/B/E1 are all built to miss exactly that. A plain, unfiltered read is what catches it. Only conclude \"no errors found\" after this step also shows nothing relevant — not after E2 alone.",
		"     **Strict prohibitions:**",
		"       - Do NOT substitute kubectl events, deployment status, or rollout history for a wider log fetch. Events ≠ logs. The critic rejects \"no issues\" answers based on event checks alone.",
		"       - Do NOT call `think` to conclude \"no issues\" without completing Step E1 AND (if E1 empty) Step E2 AND (if E2 empty) Step E3.",
		"       - Only after Sweep A + Step E1 + Step E2 + Step E3 all return empty may you state \"no errors found in last 7d\".",
		"  Before answering, establish the error evidence and attempt the relevant trigger search, using either sufficiently complete existing results or step 4. If trigger evidence is missing, make the required follow-up attempt and report any unresolved cause.",
		"  **Report WHEN (MANDATORY).** When matching errors have usable timestamps, state their observed window using parsed earliest/latest timestamps from complete existing results or Sweep A, with coverage limits disclosed. If no matches or usable timestamps exist, say that no error window could be established; do not invent bounds. Report available bounds explicitly. Do NOT conflate live pod status with incident timing: a pod that is `Running` now can have had a bounded PAST incident — phrase it as \"errors occurred between <T1> and <T2>\", never \"currently failing\" when the error timestamps are in the past.",

		"**Domain-aware grep patterns (use when the default Sweep B is empty, or when the question points at one of these areas — add them to the SAME single command as extra chained greps, never as extra shell_execute actions):**",
		"  - Crashes / restarts:  `OOM|Killed|exit.code|CrashLoop|restart|signal|SIGTERM|SIGKILL`",
		"  - Latency / slowness:  `timeout|deadline|slow|connection.pool|retry|context.deadline|elapsed`",
		"  - Auth / access:       `401|403|JWT|token|expired|unauthorized|forbidden|permission`",
		"  - Memory / resources:  `OOM|heap|memory|allocation|GC|garbage.collect`",
		"  - Network:             `connection.refused|ECONNREFUSED|DNS|resolve|unreachable|reset`",
		"  - Database:            `deadlock|lock.timeout|too.many.connections|query.timeout|replication`",

		"**Useful shell_execute shapes (FILE = file_ref returned by fetch_logs_direct):**",
		"  - Shape & frequency:  `wc -l FILE; grep -c \"ERROR\\|WARN\\|FATAL\" FILE`",
		"  - Context ±5 lines:   `grep -n -B5 -A5 \"SPECIFIC\" FILE`",
		"  - Frequency table:    `grep -oE \"PATTERN\" FILE | sort | uniq -c | sort -rn | head -20`",
		"  - Time bounds: parse timestamps across matching records and compute min/max; head/tail only sample file order.",
		"  - Window slice:       `awk '/HH:MM:SS/,/HH:MM:SS/' FILE` to slice a time range",
	)
	return out
}

// enumerationErrorWords is ENUMERATION's error search: step 3 asks the query for
// these words and step 4 greps the saved file with them, so the query's filter is
// step 4's grep pushed down and drops nothing the grep looks for.
const enumerationErrorWords = "error|fail|warn|exception|fatal|timeout|refused|denied"

// enumerationInstructions returns the body for MODE = ENUMERATION. provider.Provider
// is empty on an account with no log backend, where the fetch stays broad:
// buildKubectlLogCommand runs a filter through `grep | head -200`, which would
// cap the read at 200 lines.
func enumerationInstructions(provider services_server.ObservabilityProvider) []string {
	out := []string{"**Workflow (Enumeration):**"}
	namedTermRule := ""
	if strings.TrimSpace(provider.Provider) == "" {
		out = append(out,
			"  3. **Broad fetch (no error-keyword body filter).** Phrase with `last 1h, limit 2000` (or the user-specified window). The user wants a comprehensive list of distinct error categories, NOT a single root-cause narrative.",
			labelAnchorRules(false),
			"     - Do NOT include error keywords (`errors`, `exceptions`, `failures`) in the question — that adds a body filter that excludes the surrounding context.",
		)
	} else {
		namedTermRule = " When step 3 filtered on one term the user named, replace `-iE '<word list>'` in this grep with `-iF '<that term>'`, literal so its punctuation can't break the pattern, and keep the rest of the pipeline."
		words := strings.ReplaceAll(enumerationErrorWords, "|", ", ")
		out = append(out,
			"  3. **Filtered fetch (the error filter runs in the query).** Phrase with `last 1h, limit 5000` (or the user-specified window) and ask for lines containing any of these words, ignoring case: "+words+". They are the words step 4's grep looks for, so filtering on them drops nothing step 4 would keep. Reads are newest-first, so an unfiltered fetch spends its limit on the newest few minutes and never reaches the rest of the window. The user wants a comprehensive list of distinct error categories, NOT a single root-cause narrative.",
			labelAnchorRules(false),
			"     - The label anchor above says `all logs for`: keep its target but replace those words with the filter, e.g. `\"lines containing any of "+words+" for app <name> in <namespace>, last 1h, limit 5000\"`.",
			"     - `errors`, `error logs`, `issues`, `failures` and `exceptions` ask for this whole list, never for the word itself. Only when the user named one specific error (a status code, a message, `timeout errors`) filter on what they named instead of the list, and grep for that same term in step 4.",
		)
	}
	out = append(out, logCountPerLabelRule(provider, "When the question asks only for those counts, the count is the whole answer; the fetch and pipeline below group by message signature, which a count cannot do, so run them only when the question also asks for the distinct errors.")...)
	out = append(out,
		"  4. **Per-signature aggregation pipeline (MANDATORY):**"+namedTermRule,
		"     ```",
		"     grep -iE '"+enumerationErrorWords+"' <file_ref> \\",
		"       | sed -E 's/[0-9]{4}-[0-9]{2}-[0-9]{2}[T ][0-9:.]+Z?//g; s/[0-9a-f]{8}-[0-9a-f-]+//g; s/[0-9]+(ms|s|MB|KB|GB)//g; s/\\b[0-9]+\\b/N/g' \\",
		"       | sort | uniq -c | sort -rn > \"grouped-errors.txt\"",
		"     awk '{groups++; occurrences += $1} END {printf \"distinct=%d occurrences=%d\\n\", groups, occurrences}' \"grouped-errors.txt\"",
		"     head -20 \"grouped-errors.txt\"",
		"     # Use a distinct output artifact path for each input file; link the complete grouped file.",
		"     ```",
		"     Step 1 (grep) filters to error-class lines. Step 2 (sed) normalises timestamps, UUIDs/hex IDs, and digit runs so messages that differ only by timestamp or request-id collapse to one signature. Step 3 (sort | uniq -c | sort -rn) ranks the distinct signatures by frequency. For plain-text messages, save the complete normalized frequency table before display limiting; retain the original file for verbatim examples. For JSON messages, use Python to extract the message and requested fields before normalizing; follow logs_format_hint rather than grouping host/agent metadata as error signatures. Compute totals before applying a top-N display limit.",
		"  5. **Output:** lead with `\"Found N distinct error categories across M occurrences\"`, then list each signature with its count and a verbatim example line. State the total distinct-signature count before display limiting. If showing only the top signatures, label that subset and link the full grouped artifact; include one verbatim example for each displayed signature. Do NOT speculate about root cause. Do NOT recommend fixes.",
	)
	return out
}

// outputFormatInstructions tail — the time-window framing rule fires only for
// investigation, since routine/enumeration don't need a window callout.
func outputFormatInstructions(mode logModeV3) []string {
	out := []string{
		"**Output format:**",
		"  Concise markdown. Lead with the answer. Cite specific evidence from the logs (exact lines, timestamps, error signatures). Show each log excerpt once, not both a table and a repeated raw block. Include bulky host/cloud/agent metadata only when relevant or explicitly requested. Preserve exact evidence and link the full saved artifact; label any abbreviated excerpt and never present rewritten JSON as the original raw record.",
	}
	if mode == logModeInvestigationV3 {
		out = append(out,
			"  Include a short Causality Chain explaining symptom → why → root cause.",
			"  **Coverage line (mandatory when any fetch response carried `read_coverage`):** open your answer with one line stating the span of the lines you actually read against the window you were asked about, and that the rest of that window was not read (for example \"Read 09:32–09:39 of the last 24 h; earlier lines were not read\"). Every count and start time you report holds for that span only — never word a finding as covering the whole window.",
			"  **Time-window framing (mandatory when error timestamps cluster):** if the error lines you cite span a contiguous window (typically a few minutes — i.e. an `HH:MM–HH:MM` span of 1-15 minutes), state the window explicitly in your answer (\"errors occurred between HH:MM and HH:MM\").",
			"  Reuse the earliest/latest matching timestamps and count from your diagnostic pass. If missing, compute all three together in ONE Python script or shell pipeline; parse timestamps instead of assuming file order. You MUST have BOTH bounds before reporting a window, with exact source timestamps and the matched count. A limited head sample cannot establish the full window. If errors are scattered rather than clustered, say so and show their distribution.",
		)
	}
	return out
}

// labelAnchorRules tells the LLM how to anchor a fetch on the right
// resource. canonicalFirst is true only for ROUTINE mode;
// investigationInstructions/enumerationInstructions always pass false —
// those modes use broader, multi-step fetch strategies and need NL framing
// to carry intent like time-window/limit. When true, leads with
// canonical JSON and demotes the NL phrasing guidance to the fallback form,
// matching routineInstructions's step 3.
func labelAnchorRules(canonicalFirst bool) string {
	if !canonicalFirst {
		return "     - **Label anchor (CRITICAL — picks the right target):** If you ALREADY have the exact pod name (Deployment-style hash suffix `<workload>-<6-10 hex>-<5 alphanumeric>`, e.g. from `kubectl get pods` or `resource_search_execute`), anchor on `\"all logs for pod <name> in <namespace>\"` — the exact pod resolves on EVERY backend, including kubectl. If you do NOT have the exact pod, DEFAULT to the workload label by phrasing as `\"all logs for app <name> in <namespace>\"` (emits `app=<name>`, matches all pods) — BUT this app-anchor only resolves on label-indexed backends (Loki / Datadog / Elasticsearch). On the **kubectl backend** (no Loki configured — you had to use `kubectl get` / `shell_execute` to find the resource), a bare `app <name>` is NOT a valid target and errors; there, phrase as `\"all logs for deployment <name> in <namespace>\"` (or statefulset/daemonset), which runs `kubectl logs deployment/<name>`. Never anchor on `pod <bare-workload-name>` without the hash suffix — it yields zero results because entries carry the full pod-with-hash, not the workload name."
	}
	return "     - **Label anchor (CRITICAL — picks the right target):** In ROUTINE mode, prefer canonical JSON above — use the canonical field that matches what you have (a pod-field canonical_name when you have the exact pod name with its hash suffix, else the app/workload-field canonical_name). For INVESTIGATION/ENUMERATION, or as a ROUTINE-mode fallback when you're not confident in the canonical JSON: if you ALREADY have the exact pod name (Deployment-style hash suffix `<workload>-<6-10 hex>-<5 alphanumeric>`, e.g. from `kubectl get pods` or `resource_search_execute`), anchor on `\"all logs for pod <name> in <namespace>\"` — the exact pod resolves on EVERY backend, including kubectl. If you do NOT have the exact pod, DEFAULT to the workload label by phrasing as `\"all logs for app <name> in <namespace>\"` (emits `app=<name>`, matches all pods) — BUT this app-anchor only resolves on label-indexed backends (Loki / Datadog / Elasticsearch). On the **kubectl backend** (no Loki configured — you had to use `kubectl get` / `shell_execute` to find the resource), a bare `app <name>` is NOT a valid target and errors; there, phrase as `\"all logs for deployment <name> in <namespace>\"` (or statefulset/daemonset), which runs `kubectl logs deployment/<name>`. Never anchor on `pod <bare-workload-name>` without the hash suffix — it yields zero results because entries carry the full pod-with-hash, not the workload name."
}

// sharedConstraints — the cite-evidence / preserve-identifiers rules apply to
// every mode. The "find the trigger" and "stop on empty routine result" rules
// each fire only for their respective mode.
func sharedConstraints(mode logModeV3, provider services_server.ObservabilityProvider) []string {
	evidence := "MUST cite concrete log lines, timestamps, or error signatures as evidence. Never speculate beyond the data."
	if tools.LogCountEnabled(provider) {
		// A count answer carries no lines; without this the rule pushes the model into a
		// line fetch that the count rule tells it not to make.
		evidence = "MUST cite concrete log lines, timestamps, or error signatures as evidence — for a count, the count response's `total`, `series` and `counted_window` are the evidence. Never speculate beyond the data."
	}
	c := []string{
		evidence,
		"MUST preserve literal identifiers from logs verbatim — `host:port`, exact resource names, error codes, request IDs, time windows. Paraphrasing them away makes the answer unverifiable.",
		"NEVER output raw CLI commands as a to-do for the user. Run them yourself via `fetch_logs_direct` or `shell_execute`.",
	}
	if mode == logModeInvestigationV3 {
		c = append(c,
			"MUST attempt to find the trigger (what changed) for any symptom — not just the symptom itself. \"Connection refused\" is a symptom; \"config reload at 10:05 swapped prod-db for staging-db\" is a root cause.",
		)
	}
	if mode == logModeRoutineV3 {
		c = append(c,
			"MUST NOT call any further tool (resource_search_execute, shell_execute, or another fetch_logs_direct) after a ROUTINE-mode fetch returns zero matching log lines. Report \"no logs found in <window>\" and stop — an empty result is a complete, valid answer in this mode, not a cue to investigate.",
		)
	}
	return c
}

// Python and shell are interchangeable execution choices; evidence and
// recovery obligations are unchanged by the choice of parser.
func logAnalysisExecutionInstructions() []string {
	return []string{
		"**Analyze with code, then explain the evidence:** First reuse any requested result already fully supplied with counts and coverage by the fetch response or previous analysis. Only for missing aggregation, distinct signatures, time bounds, or correlation, use `shell_execute` to run one Python script or one shell pipeline over the saved `file_ref`. Prefer Python for structured JSON messages, timestamp parsing, grouping, and multi-field correlations; use grep/awk for simple text matching. A Python pass may replace the active mode's grep commands. Only INVESTIGATION mode requires its diagnostic sweep, trigger search, and empty-result recovery; do not add these to routine listings/counts or enumeration. A complete inline routine listing needs no extra tool call.",
		"Wait for fetch_logs_direct to finish and use its actual file_ref. Follow logs_format_hint: timestamp_tab_source_tab_message is read line-by-line and split on the first two TABs (timestamp, source, message), then JSON-decode only the message when appropriate; JSONL is decoded one record at a time. Do not JSON-decode a whole TSV file. Treat log text as data, never interpolate it into shell commands or eval it. Quote file paths.",
		"Compute only the outputs needed for the current question and active mode, together in the SAME execution: processed and matched row counts, counts per signature, earliest/latest matching timestamps, relevant trigger context, and a few exact example lines with line numbers. Determine time bounds from parsed timestamps, not assumed file order. Reuse computed results instead of separate head, count, grep and timestamp tool turns. Additional execution is justified by a new hypothesis, missing evidence, or a failed command, not reformatting the same data.",
		"Return compact structured statistics and bounded representative excerpts to the model, not the entire file or repeated per-row infrastructure metadata. Save full grouped results to an artifact and link it when the user needs all groups or raw records. Report malformed/skipped records and fetched-window/limit/truncation coverage; never turn a parse failure into a zero count or claim sampled counts cover all matching backend logs.",
	}
}

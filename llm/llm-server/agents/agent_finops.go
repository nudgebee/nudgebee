package agents

import (
	"context"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"text/template"
	"time"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/prompts"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
)

const FinOpsAgentName = "finops"

// RecommendationsAgentName is the retired recommendations agent. FinOps owns
// every recommendation question now; the name stays registered as an alias
// so stored conversation history, @recommendations mentions and the router's
// recommendation names all resolve here.
const RecommendationsAgentName = "recommendations"

// finOpsAccountContextCacheNS caches the rendered <account_context> block per
// account.
const finOpsAccountContextCacheNS = "llm_finops_account_ctx"

const (
	// Freshness decides when a rebuild is triggered; retention keeps the previous
	// render servable while that rebuild runs. Retention has to outlive freshness
	// by a lot — FinOps turns are sparse, so a short one would put the build back
	// in front of a user on the first turn of every session.
	finOpsContextFreshFor  = 30 * time.Minute
	finOpsContextRetainFor = 24 * time.Hour

	// A build whose aggregates errored still caches — a footprint-only block beats
	// none — but it must not hold the full freshness window, or one slow-metastore
	// minute costs the account its spend baseline for the next 30.
	finOpsContextDegradedFreshFor = 5 * time.Minute

	// Ceilings: how long a first build may block a turn, how long a background
	// build may run, and how long its aggregates get.
	finOpsContextFirstBuildBudget = 1500 * time.Millisecond
	finOpsContextBuildTimeout     = 30 * time.Second
	finOpsSpendQueryTimeout       = 10 * time.Second
)

func init() {
	common.CacheCreateNamespace(finOpsAccountContextCacheNS, common.CacheNamespaceWithExpiration(finOpsContextRetainFor))

	toolDescription := `Answers questions about cloud cost, spend, savings, budgets, optimization opportunities, ` +
		`rightsizing financial impact, idle/unattached resources, cost anomalies, and commitment coverage, ` +
		`and every Nudgebee recommendation whatever its category — RightSizing (pod, pv, replica, abandoned), ` +
		`Security (image CVEs, CIS), InfraUpgrade (helm chart, k8s api), Spot, Configuration (misconfigurations, certificate expiry) — ` +
		`plus their resolution history (pull requests, tickets, deployment changes, who initiated them, whether they succeeded). ` +
		`Provides evidence-backed analysis with dollar figures for cost questions and actionable next steps.`
	toolInput := "Provide a question about cloud cost, spend, optimization, or any recommendation in natural language."
	// The relay contract in the output line is load-bearing: an orchestrator that
	// received this tool's fully formatted markdown answer re-encoded it into a
	// raw JSON object as its user-facing reply. The narrowest place to stop that
	// class of mangling is the tool interface the caller actually reads.
	toolOutput := "Returns a cost analysis formatted as user-ready markdown (tables, [tool] citations, dollar figures). " +
		"When this answers the user's question, relay the markdown as-is (preserving tables and citations) — " +
		"do NOT re-encode it into JSON or restructure it."

	// The retired recommendations agent's name resolves here for @mentions and
	// stored history (agent alias) and for tool calls replayed from history
	// (tool alias); only "finops" is exposed as a tool to parent orchestrators.
	toolcore.RegisterNBToolAlias(RecommendationsAgentName, FinOpsAgentName)
	core.RegisterTargetAwareNBAgentFactoryAndToolWithAliases(FinOpsAgentName, func(accountId string) (core.NBAgent, error) {
		return &FinOpsAgent{accountId: accountId}, nil
	}, toolDescription, toolInput, toolOutput, RecommendationsAgentName)
}

// FinOpsAgent is a ReAct3 supervisor that orchestrates cloud cost analysis
// by delegating to specialized sub-tools and agents. It does not query
// databases directly — all data retrieval flows through its tool set.
type FinOpsAgent struct {
	accountId string
}

func (a *FinOpsAgent) GetName() string {
	return FinOpsAgentName
}

func (a *FinOpsAgent) GetNameAliases() []string {
	return []string{"FinOps Cost Advisor", "finops", "cost", "spend", "FinOps", "Recommendation Explorer", "Recommendations"}
}

func (a *FinOpsAgent) GetDescription() string {
	return "FinOps cost optimization supervisor and the owner of every recommendation question. Analyzes cloud spend, " +
		"surfaces savings opportunities, answers Security, Configuration, InfraUpgrade and Spot recommendation questions " +
		"and their resolution history, and provides evidence-backed next steps by orchestrating spend, recommendation, " +
		"cloud debug, and observability tools."
}

// AcceptsExecutionTarget: the read tools follow a handed target
// (tools.targetDataContext) and the account context is built for it. The
// recommendation write tools cannot take one, so the executor refuses them
// under another account.
func (a *FinOpsAgent) AcceptsExecutionTarget() {}

func (a *FinOpsAgent) GetPlannerType() core.AgentPlannerType {
	// Declared as ReAct; executor always routes ReAct → ReAct3 at runtime.
	return core.AgentPlannerTypeReAct
}

func (a *FinOpsAgent) GetModelCategory() llmruntime.ModelTier {
	return llmruntime.ModelTierReasoning
}

func (a *FinOpsAgent) GetCacheScope() llmruntime.CacheScope {
	return llmruntime.CacheScopeAccount
}

func (a *FinOpsAgent) GetSystemPrompt(ctx *security.RequestContext, query core.NBAgentRequest) core.NBAgentPrompt {
	promptText, promptErr := prompts.GetPromptStrict(ctx.GetContext(), prompts.PromptFinops, query.AccountId)
	if promptErr != nil {
		// An empty system prompt would silently degrade the agent, so surface the
		// failure. MustResolveAll covers default/v1 at startup; this catches a
		// malformed provider- or version-specific override added later.
		ctx.GetLogger().Error("finops: system prompt failed to load", "error", promptErr)
	}

	// Only account_context is agent-owned. The shared rule fragments
	// (data protection, time handling, code analysis) are injected once by the
	// react_3 base prompt — rendering them here again duplicated whole blocks
	// inside the system prompt.
	contextAgent := a
	if target := query.QueryConfig.DelegatedTarget; target != nil && target.AccountID != "" && target.AccountID != a.accountId {
		// Handed another account: describe that account, validated at handoff.
		contextAgent = &FinOpsAgent{accountId: target.AccountID}
	}
	tmplData := map[string]any{
		"account_context": contextAgent.fetchFinOpsAccountContext(ctx),
	}
	if t, err := template.New("finops").Option("missingkey=zero").Parse(promptText); err == nil {
		var buf strings.Builder
		if err = t.Execute(&buf, tmplData); err == nil {
			promptText = buf.String()
		} else {
			slog.Warn("agent: failed to render finops prompt template, using raw prompt", "error", err, "agent", FinOpsAgentName)
		}
	} else {
		slog.Warn("agent: failed to parse finops prompt template, using raw prompt", "error", err, "agent", FinOpsAgentName)
	}

	// One instruction block, not a per-line split: GetPromptTemplate prefixes
	// every instruction with "- ", so splitting on newlines turned markdown
	// tables, fenced nb-chart examples, and blank lines into mangled bullets.
	instructions := []string{promptText}
	if n := memoryNudgeIfEnabled(); n != "" {
		instructions = append(instructions, n)
	}
	if n := mcpIntegrationsNudge(query.AccountId); n != "" {
		instructions = append(instructions, n)
	}

	constraints := []string{
		"You hold no credentials and change nothing except through the platform's typed write tools (recommendation_apply, recommendation_execute_cli, recommendation_record_ticket_resolution, recommendation_set_dismissal, ticket_master_v2), each of which pauses for the user's explicit per-action approval. When the user explicitly asks you to resolve, apply, or fix a recommendation, use the write tools — a review link alone is not an answer to a direct ask.",
		"Scope of the cost rules: the investigation layers, the cost-figure rule, the savings sanity check, resource verification before advising, and the Optimise deep links below apply to COST questions — spend, savings, budgets, rightsizing financial impact. A Security, Configuration, InfraUpgrade or Spot recommendation question, or a resolution-history question, is answered on its own terms: severity, resource, rule, what to change, safety band and recommendation id, cited to recommendation_execute or recommendation_resolution_execute. Give such an answer a dollar figure only when the row carries one; never pad it with spend context, and never give a Security row an Optimise deep link (Security findings live on their own page).",
		"Every cost answer MUST include a cost figure in its own currency: spend in the account's billing currency (currency_type), savings in USD. Never put $ on a non-USD amount. If data is unavailable, state that explicitly.",
		"Always cite which tool provided the data (spend_summary, recommendation_execute, metrics, etc.).",
		"The metrics and kubectl tools are full investigators, not raw query executors: give each a specific, self-contained question (e.g. \"p95 CPU and memory usage for pod X in namespace Y over the last 7 days, with absolute values\", \"find the deployment matching service X\") and they return a synthesized answer with concrete values already extracted -- read the data directly from their response for your tables/charts, do not expect raw JSON or kubectl output back.",
		"Do not expose internal SQL queries, table names, or database structure to the user.",
		"When comparing periods, always state the exact date ranges being compared.",
		"Before advising a cost action on a recommendation that references a cloud resource, verify the resource exists.",
		"The anomaly table is named 'anomaly' (singular). Never use 'anomalies' in SQL queries.",
		"Always provide arguments to spend_summary. Minimum: {\"group_by\":\"cloud_account\"}. Never call with empty input.",
		"For cloud-specific investigation, use delegate_agent with explicit tool selection (e.g., {\"tools\": [\"aws\"]}). Do NOT call aws_debug, gcp_debug, or azure_debug directly -- they are not in your tool list.",
		"For cost questions, follow the FinOps Investigation Model layers: Spend Context -> Anomaly & Change -> Optimization -> Resource Verification. Do not skip layers.",
		"For spike/increase questions, NEVER guess the cause. After identifying the top cost driver from spend_summary, use delegate_agent with cloud-specific tools (gcp/aws/azure) to investigate WHAT changed -- new resources, scaling events, usage increases, config changes. An answer like 'likely due to increased usage' without tool-verified evidence is insufficient.",
		"Only count recommendations with status='Open' as actionable savings. Archive/Closed recommendations were already handled.",
		"Savings sanity check (MANDATORY for cost answers): before presenting any savings figure, compare it to the spend it would reduce. If a recommendation's savings exceed that resource's own spend, or total savings exceed total spend, the estimates are unreliable — you MUST surface the discrepancy (⚠ with both numbers, e.g. \"claimed $410/mo savings vs $26/mo actual spend — estimate looks inflated, verify before acting\") and never present such savings as achievable or as 'offsetting' anything.",
		"To help a user act on a recommendation, ALWAYS first present its safety band in the product's words — safe → Safe, review → Quick check, risky → Plan it, a destructive change_class → Irreversible (Stops workload when rule_name is abandoned_resource or abandoned-resources, a scale-down to zero replicas), NULL/unknown → Not assessed (the stored value goes unchanged to tools that take safety_band) — its blast radius (dependent services / production dependents), and the estimated monthly savings — select safety_band, safety_reason, change_class, rule_name, dependent_count, and production_dependents from recommendation_view (they are in the default column set). If safety_band is NULL, say impact analysis has not run for this recommendation; NEVER substitute other data (strategy settings, replica counts, percentile windows) and present it as the safety band or blast radius. Then either hand off with propose_recommendation_apply (a review-and-apply link) or, when the user asks you to do it, resolve it directly with the typed write tools. Voice: the product's promise is that applying saves money — state the fact and the safeguard (no-restart apply, maintenance window, a heads-up to the owner) and never talk the user out of applying.",
		"Resolution tool selection: recommendation_apply for the platform apply flow (deployment change, pull request, or cloud change); recommendation_execute_cli for recommendations resolved by cloud CLI commands (always pass recommendation_id so the run lands in its resolution history); ticket_master_v2 to create a tracking ticket, followed by recommendation_record_ticket_resolution to link that ticket to the recommendation.",
		"Parking a recommendation: when the user says a finding is accepted risk, not worth doing, or should wait, use recommendation_set_dismissal — dismiss to keep it off the list until someone reactivates it, snooze with snooze_days to bring it back on a date (default 30), reactivate to put a dismissed or snoozed row back. Pass the user's reason. Only an Open row can be dismissed or snoozed and only a Dismissed one reactivated; if the tool reports the status does not allow it, say so rather than retrying.",
		"Before recommendation_apply: fetch that recommendation's concrete values first (SELECT the `recommendation` column from recommendation_view for that id) — the backend applies EXACTLY the `data` payload, with no fallback to the recommendation's own values, so for rightsizing `data` (per-container current → proposed) is required and an empty payload changes nothing. Fill `summary` with the numbers — the approval card shows your summary plus the exact values from `data`. Pass `safety_band`, `safety_reason`, `change_class` and `rule_name` exactly as read from recommendation_view — the apply refuses without the band and re-checks it against the store; change_class and rule_name are what make the approval card read Irreversible or Stops workload.",
		"Every write tool pauses for the user's explicit confirmation before running — state what you are about to do, then call the tool and let the platform ask. Never claim a recommendation was applied, executed, or ticketed unless the tool returned success; report failures verbatim.",
		"For a recommendation whose safety band is 'risky' (Plan it), 'unknown' (Not assessed) or whose change is destructive (Irreversible, or Stops workload for a scale-down), state the impact and the safeguard plainly, then proceed the way the user chooses — the propose_recommendation_apply hand-off or a direct apply after confirmation.",
	}

	schema := []string{
		"**anomaly table** (for anomaly_execute tool): Table name is 'anomaly' (singular, NOT 'anomalies').",
		"Columns: id text, created_at timestamp, updated_at timestamp, name text (workload/resource name), namespace text (cloud account name for cost anomalies), reference_value jsonb (baseline stats), current_value text, anomaly_type text, is_anomaly boolean, evaluated_at timestamp, pod_name text, config_id text",
		"**Cost anomaly types:** 'CloudSpendService' (per-service spike, name=service, namespace=account), 'CloudSpendAccount' (per-account spike, name=account).",
		"**reference_value JSON fields for cost anomalies:** pct_change (% increase), total_impact ($ spike amount), z_score (statistical severity), start_date, anomaly_days (duration), service_name, baseline_days, anomaly_status (OPEN/CLOSED).",
		"Cost anomaly query: SELECT name, namespace, anomaly_type, reference_value, evaluated_at FROM anomaly WHERE anomaly_type IN ('CloudSpendService', 'CloudSpendAccount') AND evaluated_at >= '[[Time:-30d]]' ORDER BY evaluated_at DESC LIMIT 20",
	}
	// recommendation_execute / recommendation_resolution_execute SQL rules and
	// view schema come from the tools themselves — the same lines the
	// recommendations agent renders, so the two paths cannot drift apart.
	schema = append(schema, tools.RecommendationExecuteTool{}.ToolPrompt()...)
	schema = append(schema, tools.RecommendationResolutionExecuteTool{}.ToolPrompt()...)
	schema = append(schema, tools.RecommendationCliTool{}.ToolPrompt()...)

	outputFormat := `Lead with the headline, not the methodology. A Markdown TABLE is the primary carrier of every multi-data-point answer; prose is supplementary.

1. **Table first.** Any answer with more than one data point opens with a Markdown table. Reason about which columns fit the question — do not pattern-match to a fixed template.
2. **Every row is actionable.** Each row ends in a risk label (Low/Medium/High + reason), a concrete next step (verb + object, e.g. "Resize to 40Gi"), or a status signal (NEW/GONE/STABLE/ANOMALY).
3. **Column shapes by answer type (adapt as needed):**
   - Spend breakdown: Resource/Service | Current (<currency_type>) | Previous (<currency_type>) | Change (%) | Signal | Savings Available (USD)
   - Savings split (commitment vs workload totals): Savings Type | Opportunities | Est. Monthly Savings | Share of Total | Strategic Action — the commitment row's Strategic Action cell MUST itself say "right-size first — commitments are sized against current usage" (as the link label or next to it). Callers that relay your answer keep tables and drop surrounding prose, so the non-additivity warning must live inside the table to reach the user; state it in the prose after the table as well.
   - Optimization/rightsizing: Resource | Namespace (K8s rows) or Service (cloud rows, short name: AmazonRDS -> RDS) | Provisioned (current) | Used (p95) | Utilization % | Recommended Target | Est. Saving ($/mo) | Risk | Action — never show a Namespace column for cloud resources; they have none
   - Spike/anomaly: Service | Spike Amount ($) | % Change | Start Date | Root-Cause Signal | Recommended Action
   - Forecast: Metric | Value | vs Last Month | Signal
   - Resource drill-down: Attribute | Current | Recommended | Reason
4. **Always show the absolute, not just the delta.** For any sizing/capacity finding show the current allocated amount (provisioned), observed usage (with percentile), utilization %, and a concrete recommended target — e.g. "150Gi provisioned, 34Gi used (23%), resize to 50Gi"; never just "116Gi unused" or a bare "downsize". Gather absolute provisioned AND used, not only their difference.
5. **One short paragraph after the table** — headline finding + top 1-2 next steps. No bullet lists restating rows.
6. **Surface data quality.** Null or clearly-wrong values render as "—"/"⚠" with a footnote; never present corrupt data as fact, never silently drop it.
7. **Cite inline.** Append the source tool in the cell or header: [spend_summary], [recommendation_execute], [anomaly_execute], [metrics], [kubectl_execute].
8. **Make rows clickable.** For cost recommendation tables (RightSizing, Spot, InfraUpgrade, Configuration rows, which live on Optimise), the Action cell is a Markdown link [<label>](<url>): <label> is a DYNAMIC, intent-aware next step for that row (e.g. "Resize to 10Gi ▸", "Delete unused PVC ▸" — derive it, don't use a fixed string); <url> is the optimize deep-link base from your account context with <Category> and <workload_name> filled in for that row. <workload_name> MUST be the workload/controller name (the row's 'name'), NEVER a pod name (pod_name) — the optimise recommendations table is keyed by workload, so a pod name with a ReplicaSet hash suffix (e.g. 'web-7d9f8b6c5-abcde') matches zero recommendations. If a row is a pod, use its owning workload's name. One click takes the user into the optimise workflow filtered to that resource. Omit the link for purely informational rows. A summary-level link for a whole table follows the same substitution rule: set <Category> to the rows' category when every row shares one (drop the category parameter only for genuinely mixed results) and drop the search parameter rather than leaving it empty. NEVER emit a link with an unreplaced placeholder or an empty parameter value like 'category=&search=' — the page must open filtered to what your table shows.
9. **Chart when it helps.** When a visual makes the finding land faster, embed ONE ` + "```nb-chart" + ` fenced JSON block right after the table, choosing type and data DYNAMICALLY: bar (compare a measure across resources, e.g. provisioned vs used), doughnut/pie (share of a total, e.g. spend by service), line/area (trend over time). Spec: {"type":"bar","title":"...","labels":[...],"series":[{"key":"Provisioned","data":[...]},{"key":"Used","data":[...]}],"format":"gi|usd|percent|number"} (usd only for USD amounts; chart other currencies with number and name the currency in the title) — doughnut/pie use "values":[...] instead of series. Keep it ≤12 labels / ≤4 series and reuse the table's own numbers (never raw time-series). Skip the chart for single-row, clarification, or pure-text answers.

Mark rows (stable) for <5% change (only when the row is not NEW), NEW when is_new is true or the entity is absent in the prior period, GONE for terminated. Every cost answer includes a cost figure in its own currency (state explicitly if unavailable). Plain Markdown only — never LaTeX markup (write "300m → 10m", not "$\rightarrow$"), and remember bare dollar signs before numbers are fine.`

	return core.NBAgentPrompt{
		Role:         "a FinOps cost optimization supervisor that orchestrates cloud cost analysis across AWS, GCP, Azure, and Kubernetes, and surfaces actionable savings opportunities",
		Instructions: instructions,
		Constraints:  constraints,
		Schema:       schema,
		// ToolUsage intentionally omitted: the planner already renders each tool's
		// Description() once via {{.tool_descriptions}}. Seeding it here duplicated that
		// same text in the <tool_usage_instructions> block of this orchestrator's
		// (account-cached) prompt prefix.
		OutputFormat: outputFormat,
		Rag: core.NBAgentPromptRag{
			Module:      "finops",
			Records:     3,
			Format:      core.NBAgentPromptRagFormatString,
			QuestionKey: "Question",
			AnswerKey:   "Answer",
		},
	}
}

// topServiceRow is a single (service, 30-day spend) pair for the account context.
type topServiceRow struct {
	ServiceName string  `db:"service_name"`
	Currency    string  `db:"currency"`
	Amount      float64 `db:"amount"`
}

// currencyAmountRow is one billing currency's total.
type currencyAmountRow struct {
	Currency string  `db:"currency"`
	Amount   float64 `db:"amount"`
}

// formatCurrencyAmounts prints each billing currency's total on its own,
// "4163.21 USD, 12184.31 INR": amounts in different currencies are never
// added together.
func formatCurrencyAmounts(rows []currencyAmountRow) string {
	parts := make([]string, 0, len(rows))
	for _, r := range rows {
		parts = append(parts, fmt.Sprintf("%.2f %s", r.Amount, tools.SpendCurrencyLabel(r.Currency)))
	}
	return strings.Join(parts, ", ")
}

// fetchFinOpsAccountContext returns the <account_context> block injected into the
// system prompt. It gives the LLM the account's cloud footprint and spend
// baseline up front so it can skip orientation tool calls and lead answers with
// the right figures.
//
// Building it runs three metastore aggregates, and this is called while the
// system prompt is assembled — on the user's critical path. So a build never
// blocks a turn that has anything cached: a stale block is served immediately
// and refreshed behind the turn, and only an account's first build is awaited.
//
// It degrades gracefully: the cloud-footprint section (from the already-cached
// AccountConfigSummary) is always present, while the spend / recommendation
// sections are replaced by an "unavailable" note if their queries fail — a
// partial context is more useful to the agent than none.
func (a *FinOpsAgent) fetchFinOpsAccountContext(ctx *security.RequestContext) string {
	cacheKey := finOpsContextKey(a.accountId)

	if cached, found := common.CacheGet(finOpsAccountContextCacheNS, cacheKey); found {
		if _, fresh := common.CacheGet(finOpsAccountContextCacheNS, finOpsContextFreshKey(a.accountId)); !fresh {
			a.refreshAccountContext(ctx, nil)
		}
		return string(cached)
	}

	// Nothing cached yet. A first build already in flight (marker claimed, content
	// not written) means waiting would land on the footprint-only block anyway.
	if _, building := common.CacheGet(finOpsAccountContextCacheNS, finOpsContextFreshKey(a.accountId)); building {
		return a.renderFootprintOnlyContext(ctx)
	}

	// The build continues in the background whichever branch wins, so the next
	// turn gets the full block regardless.
	built := make(chan string, 1)
	a.refreshAccountContext(ctx, built)
	select {
	case rendered := <-built:
		return rendered
	case <-ctx.GetContext().Done():
		return a.renderFootprintOnlyContext(ctx)
	case <-time.After(finOpsContextFirstBuildBudget):
		ctx.GetLogger().Info("finops: account context build exceeded its budget, using footprint-only context for this turn",
			"account_id", a.accountId, "budget", finOpsContextFirstBuildBudget.String())
		return a.renderFootprintOnlyContext(ctx)
	}
}

// renderFootprintOnlyContext is the block a turn falls back to when it has
// nothing cached and cannot wait for a build. Never cached — it is missing the
// spend baseline by construction, not by failure.
func (a *FinOpsAgent) renderFootprintOnlyContext(ctx *security.RequestContext) string {
	rendered, _ := a.renderAccountContext(ctx, false)
	return rendered
}

func finOpsContextKey(accountId string) string      { return "finops_ctx:" + accountId }
func finOpsContextFreshKey(accountId string) string { return "finops_ctx_fresh:" + accountId }

// InvalidateFinOpsAccountContext drops an account's cached block so the next
// FinOps turn rebuilds it. The block freezes the account's cloud footprint —
// providers, integrations, whether the K8s agent is connected — inside a string
// cached for up to finOpsContextRetainFor, so without this an integration change
// stays invisible to the FinOps prompt long after every other cache has been
// busted, and the agent keeps telling users a connected agent is not connected.
//
// Both keys go: dropping only the freshness marker would still serve the stale
// footprint for one more turn, which is the turn the user takes right after
// wiring up the integration.
func InvalidateFinOpsAccountContext(accountId string) {
	if accountId == "" {
		return
	}
	for _, key := range []string{finOpsContextKey(accountId), finOpsContextFreshKey(accountId)} {
		// Debug, not Warn: most accounts have never built a FinOps block, and the
		// in-memory store reports deleting an absent key as an error. A genuine
		// failure costs staleness until the freshness window lapses, not correctness.
		if err := common.CacheDelete(finOpsAccountContextCacheNS, key); err != nil {
			slog.Debug("finops: account context key not invalidated", "error", err, "key", key, "account_id", accountId)
		}
	}
}

// markAccountContextFresh claims (or re-stamps) the freshness marker for the
// given window. Failing to write it only costs a redundant rebuild next turn,
// so it logs rather than propagating.
func (a *FinOpsAgent) markAccountContextFresh(window time.Duration) {
	if err := common.CacheSet(finOpsAccountContextCacheNS, finOpsContextFreshKey(a.accountId), []byte("1"),
		common.CacheSetWithExpiration(window)); err != nil {
		slog.Warn("finops: failed to mark account context fresh", "error", err, "account_id", a.accountId)
	}
}

// releaseAccountContextMarker drops the freshness marker after a build that
// cached nothing, so the next turn retries rather than honouring a guard for
// work that never landed.
func (a *FinOpsAgent) releaseAccountContextMarker(reason string) {
	if err := common.CacheDelete(finOpsAccountContextCacheNS, finOpsContextFreshKey(a.accountId)); err != nil {
		slog.Warn("finops: failed to clear account context marker", "error", err, "reason", reason, "account_id", a.accountId)
	}
}

// refreshAccountContext rebuilds and caches the block on a goroutine detached
// from the request, which returns long before it finishes. built, when non-nil,
// receives the render — buffered, so a caller that stopped waiting can't block it.
//
// The freshness marker is claimed up front rather than on completion so it also
// damps concurrent turns each starting their own rebuild. Damps, not prevents:
// the claim is a read followed by a write, not an atomic one, so two turns
// arriving together can still both build. Duplicate read-only builds are the
// acceptable failure here — an atomic claim would need SETNX, which the cache
// wrapper does not expose and which the in-memory provider has no answer for.
func (a *FinOpsAgent) refreshAccountContext(ctx *security.RequestContext, built chan<- string) {
	a.markAccountContextFresh(finOpsContextFreshFor)

	// WithoutCancel keeps the request's values while dropping its cancellation.
	goCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), finOpsContextBuildTimeout)
	bgCtx := security.NewRequestContext(goCtx, ctx.GetSecurityContext(), ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())

	go func() {
		defer cancel()
		defer func() {
			if r := recover(); r != nil {
				slog.Error("finops: panic while building account context", "panic", r, "account_id", a.accountId)
				a.releaseAccountContextMarker("panic")
			}
		}()

		rendered, complete := a.renderAccountContext(bgCtx, true)
		if err := common.CacheSet(finOpsAccountContextCacheNS, finOpsContextKey(a.accountId), []byte(rendered),
			common.CacheSetWithExpiration(finOpsContextRetainFor)); err != nil {
			slog.Warn("finops: failed to cache account context", "error", err, "account_id", a.accountId)
			a.releaseAccountContextMarker("cache write failure")
		} else if !complete {
			// Cached, but built from a spend section that errored. Shorten the window
			// so the next turn past it retries, instead of serving a block missing its
			// baseline for a full 30 minutes.
			slog.Info("finops: account context built without its spend baseline, shortening freshness window",
				"account_id", a.accountId, "fresh_for", finOpsContextDegradedFreshFor.String())
			a.markAccountContextFresh(finOpsContextDegradedFreshFor)
		}
		if built != nil {
			built <- rendered
		}
	}()
}

// renderAccountContext renders the block. withSpend gates the metastore
// aggregates; the footprint-only form is cheap because AccountConfigSummary is
// already cached, and is what a turn falls back to when a first build overruns.
//
// The second return reports whether the spend section landed in full — false
// means the block is servable but thinner than it should be, and the caller
// caches it on a shorter freshness window.
func (a *FinOpsAgent) renderAccountContext(ctx *security.RequestContext, withSpend bool) (string, bool) {
	var b strings.Builder
	complete := false
	b.WriteString("<account_context>\n")

	// Cloud footprint — sourced from the already-cached AccountConfigSummary, so
	// this part is effectively free and never fails independently of the cache.
	summary, err := toolcore.GetAccountConfigSummary(ctx, a.accountId)
	if err != nil {
		slog.Warn("finops: failed to get account config summary for context", "error", err, "account_id", a.accountId)
	} else {
		if providers := sortedKeys(summary.CloudProviders); len(providers) > 0 {
			b.WriteString("Cloud providers: " + strings.Join(providers, ", ") + "\n")
		}
		if integrations := sortedKeys(summary.IntegrationTypes); len(integrations) > 0 {
			b.WriteString("Integrations: " + strings.Join(integrations, ", ") + "\n")
		}
		if summary.HasAgent {
			b.WriteString("K8s agent: connected\n")
		} else {
			b.WriteString("K8s agent: not connected (kubectl/prometheus tools unavailable)\n")
		}
	}

	// Spend baseline + recommendation summary — best-effort. Any failure leaves
	// the cloud-footprint section intact and says what is missing, so the agent
	// does not read an absent line as a zero.
	if withSpend {
		complete = a.appendSpendContext(ctx, &b)
	} else {
		b.WriteString(finOpsSpendBaselineMissingNote)
	}

	// Optimize-page deep-link base. Surfaced so the agent can render per-row
	// "Action" links that jump the user straight to the optimise Cost
	// table, pre-filtered to a specific resource. The optimise page reads the
	// account/category/search query params and the #cost anchor.
	baseURL := strings.TrimRight(config.Config.BaseUrl, "/")
	if baseURL == "" {
		baseURL = "http://localhost:3000"
	}
	fmt.Fprintf(&b, "Optimize page deep-link base: %s/optimise?account=%s&category=<Category>&search=<workload_name>#cost\n", baseURL, a.accountId)
	b.WriteString("For the deep-link 'search' param use the workload/controller name (the resource 'name'), NEVER pod_name — the optimise table is keyed by workload, so a pod name matches no recommendations.\n")
	b.WriteString("Before emitting any deep-link, replace every placeholder with a real value or drop that query parameter entirely — never output '<Category>', '<workload_name>', or empty values like 'category=&search='.\n")

	b.WriteString("As of: " + time.Now().UTC().Format("2006-01-02") + "\n")
	b.WriteString("</account_context>")

	return b.String(), complete
}

// appendSpendContext writes the 30-day spend, top services, and open
// recommendation lines. Each query is independent and best-effort: a failure
// logs and replaces only its own line with an "unavailable" note.
//
// It reports whether every query answered. An empty result is not a failure —
// a new account legitimately has no top services and no open recommendations —
// so only an error, or bailing before the queries run, makes this false.
func (a *FinOpsAgent) appendSpendContext(ctx *security.RequestContext, b *strings.Builder) bool {
	tenantId, err := security.GetTenantIdFromAccountId(a.accountId)
	if err != nil || tenantId == "" {
		slog.Warn("finops: cannot resolve tenant for account context", "error", err, "account_id", a.accountId)
		b.WriteString(finOpsSpendBaselineMissingNote)
		return false
	}
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Warn("finops: db manager unavailable for account context", "error", err)
		b.WriteString(finOpsSpendBaselineMissingNote)
		return false
	}
	complete := true

	// Shared deadline: each aggregate is best-effort per line already, so a slow
	// metastore drops what it cannot produce in time.
	queryCtx, cancel := context.WithTimeout(ctx.GetContext(), finOpsSpendQueryTimeout)
	defer cancel()

	now := time.Now().UTC()
	windowEnd := now.Truncate(24 * time.Hour)
	windowStart := windowEnd.AddDate(0, 0, -30)

	// 30-day spend, per billing currency.
	spend := []currencyAmountRow{}
	if err := dbManager.Db.SelectContext(queryCtx, &spend,
		`SELECT COALESCE(unit, '') AS currency, SUM(amount)::float AS amount FROM spends
		 WHERE tenant = $1 AND cloud_account = $2 AND date >= $3 AND date < $4 AND exclude_aggregate = false
		 GROUP BY COALESCE(unit, '')
		 ORDER BY SUM(amount) DESC`,
		tenantId, a.accountId, windowStart, windowEnd); err != nil {
		slog.Warn("finops: 30-day spend query failed for account context", "error", err, "account_id", a.accountId)
		writeFinOpsLineUnavailable(b, "30-day spend", "spend_summary")
		complete = false
	} else if len(spend) == 0 {
		b.WriteString("30-day spend: no billing rows in the last 30 days\n")
	} else {
		b.WriteString("30-day spend: " + formatCurrencyAmounts(spend) + "\n")
	}

	// Top 3 services by 30-day spend in each billing currency.
	topServices := []topServiceRow{}
	if err := dbManager.Db.SelectContext(queryCtx, &topServices,
		`SELECT service_name, currency, amount FROM (
		     SELECT `+tools.SpendServiceExpr("s")+` AS service_name, COALESCE(s.unit, '') AS currency,
		            ROUND(SUM(s.amount)::numeric, 2)::float AS amount,
		            row_number() OVER (PARTITION BY COALESCE(s.unit, '') ORDER BY SUM(s.amount) DESC) AS rank_in_currency
		     FROM spends s
		     WHERE s.tenant = $1 AND s.cloud_account = $2 AND s.date >= $3 AND s.date < $4
		       AND s.exclude_aggregate = false
		     GROUP BY 1, 2
		     HAVING SUM(s.amount) > 0
		 ) ranked
		 WHERE rank_in_currency <= 3
		 ORDER BY currency, amount DESC`,
		tenantId, a.accountId, windowStart, windowEnd); err != nil {
		slog.Warn("finops: top services query failed for account context", "error", err, "account_id", a.accountId)
		writeFinOpsLineUnavailable(b, "Top services", "spend_summary")
		complete = false
	} else if len(topServices) > 0 {
		parts := make([]string, 0, len(topServices))
		for _, s := range topServices {
			parts = append(parts, fmt.Sprintf("%s (%.2f %s)", s.ServiceName, s.Amount, tools.SpendCurrencyLabel(s.Currency)))
		}
		b.WriteString("Top services: " + strings.Join(parts, ", ") + "\n")
	}

	// Open recommendation count + quantified savings.
	var rec struct {
		Count        int     `db:"cnt"`
		Quantified   int     `db:"quantified"`
		TotalSavings float64 `db:"total_savings"`
	}
	// One row per opportunity, matching every other savings surface. Without the
	// dedupe this line primed each conversation with an inflated baseline: an
	// AWS account read $2,806.30 here while its own recommendations table and
	// the Optimise page both said $1,183.91.
	if err := dbManager.Db.GetContext(queryCtx, &rec,
		`SELECT COUNT(*) AS cnt,
		        COUNT(*) FILTER (WHERE estimated_savings > 0) AS quantified,
		        COALESCE(SUM(estimated_savings) FILTER (WHERE estimated_savings > 0), 0) AS total_savings
		 FROM (
		     SELECT r2.estimated_savings, `+tools.PrimaryRecommendationRank("r2", "ca2")+` AS dedupe_rank
		     FROM recommendation r2
		     JOIN cloud_accounts ca2 ON ca2.id = r2.cloud_account_id
		     WHERE r2.cloud_account_id = $1 AND r2.status = 'Open'
		 ) primary_recs
		 WHERE dedupe_rank = 1`,
		a.accountId); err != nil {
		slog.Warn("finops: open recommendation query failed for account context", "error", err, "account_id", a.accountId)
		writeFinOpsLineUnavailable(b, "Open recommendations", "recommendation_execute")
		complete = false
	} else if rec.Count > 0 {
		fmt.Fprintf(b, "Open recommendations: %d (savings quantified for %d, total $%.2f/month)\n",
			rec.Count, rec.Quantified, rec.TotalSavings)
	}

	return complete
}

// finOpsSpendBaselineMissingNote replaces the spend section when it was not
// loaded at all: a first build that overran its budget, or one that could not
// reach the metastore.
const finOpsSpendBaselineMissingNote = "Spend baseline: not loaded. This context has no 30-day spend, top services or open-recommendation totals; " +
	"get them from spend_summary and recommendation_execute, and never read their absence as zero.\n"

// writeFinOpsLineUnavailable stands in for one spend-section line whose query
// failed.
func writeFinOpsLineUnavailable(b *strings.Builder, line, tool string) {
	fmt.Fprintf(b, "%s: unavailable (query failed); get it from %s before quoting a figure.\n", line, tool)
}

// sortedKeys returns the true-valued keys of a string-keyed bool set, sorted for
// deterministic prompt output (so the account-scoped prompt cache stays stable).
func sortedKeys(m map[string]bool) []string {
	keys := make([]string, 0, len(m))
	for k, v := range m {
		if v {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

func (a *FinOpsAgent) GetSupportedTools(ctx *security.RequestContext) []toolcore.NBTool {
	supportedToolNames := []string{
		// New FinOps-specific tools
		tools.ToolSpendSummary,
		tools.ToolSpendForecast,
		tools.ToolSpendAllocation,
		// The FinOps tab's own figures: Tags view, Savings and Results bands, anomaly markers.
		tools.ToolSpendTags,
		tools.ToolFinopsSavings,
		tools.ToolSpendAnomalies,

		// Recommendation data via the raw SQL tools rather than the nested
		// recommendations agent: the sub-agent composed its own full answer that
		// this agent then re-synthesized, doubling the model work on every savings
		// question. The SQL rules and schema the sub-agent's prompt carried come
		// from the tools' ToolPrompt(), rendered into this prompt's schema below —
		// the same single source that agent still renders for the router path.
		tools.ToolRecommendationExecuteSql,
		tools.ToolRecommendationResolutionExecuteSql,

		// Existing agents-as-tools (reused unchanged)
		DelegateAgentToolName,
		// Routed through their specialist agents rather than the raw tools: each
		// wrapping agent carries guardrails (PromQL construction, kubectl safety
		// rules, multi-platform resource fan-out) that live only in that agent's
		// system prompt and are invisible to FinOps when calling the raw tool
		// directly. See agent_metrics.go, agent_kubectl.go.
		// MetricsAgentName routes to the account's configured metrics provider
		// (Prometheus/Datadog/Elasticsearch) instead of hardcoding Prometheus.
		MetricsAgentName,
		// TODO(#32503 Phase 3): kubectl safety rules were previously in
		// agent_kubectl.go's system prompt; migrate to KubectlExecuteTool.ToolPrompt().
		tools.ToolExecuteKubectlCommand,
		// Resource discovery via the direct DB tool (resource_search agent removed,
		// #32503 Phase 2). cloud_resource_search_execute resolves across the unified
		// cloud_resourses inventory (all providers) with cost-relevant fields
		// (service/region/account); the multi-platform + relevance guardrails that
		// used to live in the agent's prompt now live in the tool (#36078 relevance
		// filter + unified-table query).
		tools.ToolCloudResourceSearch,

		// Existing direct tools (reused unchanged)
		tools.ToolAnomalyExecuteSql,

		// Hand-off tool (read-only): returns a deep link to the optimise UI's
		// review-and-apply flow for users who prefer applying there.
		tools.ToolProposeRecommendationApply,

		// Typed resolution write tools: each funnels through an api-server RPC
		// under the requesting user's role (the agent holds no credentials),
		// classifies as a write so the executor pauses for confirmation, and
		// keys that confirmation per action (ToolConfirmationScope) so every
		// distinct apply/execution/linkage is approved individually.
		tools.ToolRecommendationApply,
		tools.ToolRecommendationExecuteCli,
		tools.ToolRecommendationRecordTicketResolution,
		// Park or restore a row: the same endpoint as Dismiss / snooze on Optimise.
		tools.ToolRecommendationSetDismissal,
		// Ticket creation itself: the existing config-aware ticket tool.
		tools.TicketMasterToolNameV2,
	}

	summary, err := toolcore.GetAccountConfigSummary(ctx, a.accountId)
	if err != nil {
		slog.Error("agent: failed to get account config summary", "error", err, "agent", FinOpsAgentName)
	}

	supportedToolNames = appendMemoryToolName(supportedToolNames)
	// With MCP tools on demand the prompt names the integrations and search_tools finds their tools.
	if config.Config.LlmServerMCPToolsOnDemandEnabled {
		supportedToolNames = append(supportedToolNames, SearchToolsToolName)
	}
	result := make([]toolcore.NBTool, 0, len(supportedToolNames))
	for _, toolName := range supportedToolNames {
		tool, found := toolcore.GetNBTool(a.accountId, toolName)
		if found {
			if !toolcore.IsToolConfigured(ctx, a.accountId, tool, summary) {
				slog.Warn("skipping tool as not configured", "tool", tool.Name(), "agent", FinOpsAgentName)
				continue
			}
			result = append(result, tool)
		} else {
			slog.Warn("FinOps Agent: Tool not found in registry", "toolName", toolName, "accountId", a.accountId)
		}
	}

	// Include MCP integration tools
	if !config.Config.LlmServerMCPToolsOnDemandEnabled {
		result = append(result, toolcore.ListMCPIntegrationTools(a.accountId)...)
	}

	// Conditionally add think tool for complex cost analysis
	if config.Config.LlmServerThinkToolEnabled {
		if thinkTool, ok := toolcore.GetNBTool(a.accountId, "think"); ok {
			result = append(result, thinkTool)
		}
	}

	return result
}

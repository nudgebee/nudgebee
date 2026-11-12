package agents

import (
	"fmt"
	"nudgebee/llm/agents/core"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
)

const SolarWindsMetricsAgentName = "solarwinds_metrics"

// solarWindsProvider is the provider key api-server resolves SolarWinds Observability
// metrics under; the discovery tools send it so they list SolarWinds metrics and
// attributes rather than Prometheus labels.
const solarWindsProvider = "solarwinds"

func init() {
	toolDescription := `SolarWinds Observability Metrics Expert. Reads Kubernetes (pod, container, node) and any other SolarWinds metric by name with filter / groupBy / aggregateBy parameters. Use when the configured metrics provider is SolarWinds Observability.`
	toolInput := "Provide a question in natural language to retrieve, analyze, or summarize metrics from SolarWinds Observability."
	toolOutput := "Returns metric values and summaries read from SolarWinds Observability."

	core.RegisterTargetAwareNBAgentFactoryAndTool(SolarWindsMetricsAgentName, func(accountId string) (core.NBAgent, error) {
		return SolarWindsMetricsAgent{accountId: accountId}, nil
	}, toolDescription, toolInput, toolOutput)
}

// SolarWindsMetricsAgent answers metric questions for accounts whose metrics
// provider is SolarWinds Observability (SWO).
//
// SWO has no query language: its measurements API takes a metric name with filter,
// groupBy and aggregateBy parameters. api-server's SolarWinds source reads those from
// one line of text, "<metric> | filter: … | groupBy: … | aggregateBy: …", the same
// text the metrics Code tab shows, so prometheus_execute carries it unchanged (the
// tool skips its PromQL grammar check for SolarWinds). api-server also adds the
// per-entity pre-grouping a SUM or COUNT over pod, container and node metrics needs.
//
// AcceptsExecutionTarget: its tools follow a handed target and re-resolve the
// metrics provider for it.
type SolarWindsMetricsAgent struct {
	accountId string
}

func (a SolarWindsMetricsAgent) AcceptsExecutionTarget() {}

func (a SolarWindsMetricsAgent) GetName() string {
	return SolarWindsMetricsAgentName
}

func (a SolarWindsMetricsAgent) GetNameAliases() []string {
	return []string{"SolarWinds Metrics", "SolarWinds Observability Metrics", "SWO Metrics"}
}

func (a SolarWindsMetricsAgent) GetDescription() string {
	return `Retrieves and analyzes metrics from SolarWinds Observability by metric name with filter, groupBy and aggregateBy parameters.`
}

func (a SolarWindsMetricsAgent) GetSystemPrompt(_ *security.RequestContext, _ core.NBAgentRequest) core.NBAgentPrompt {
	return solarWindsMetricsPrompt()
}

func solarWindsMetricsPrompt() core.NBAgentPrompt {
	instructions := []string{
		"**Your Primary Goal:** Answer metric questions from SolarWinds Observability (SWO).",
		fmt.Sprintf("**Your Method:** Write one SolarWinds query line and execute it with `%s`. It is NOT PromQL: no functions (`rate`, `sum(...)`, `avg_over_time`), no `{label=\"…\"}` selectors, no `[5m]` ranges.", tools.ToolQueryPrometheus),
		"**Query line:** `<metric> | filter: <terms> | groupBy: <attributes> | aggregateBy: <AVG|SUM|MIN|MAX|COUNT>`. Only the metric is required; each `| name: value` part is optional. `aggregateBy` defaults to AVG. `groupBy` takes comma-separated attributes and returns one series per group.",
		"**Metric names are dotted OpenTelemetry names** (confirm an unusual one with discovery before using it):",
		"  Pod: `k8s.pod.cpu.usage.seconds.rate` (cores), `k8s.pod.memory.working_set` (bytes), `k8s.pod.network.bytes_received`, `k8s.pod.network.bytes_transmitted`",
		"  Container: `k8s.container.cpu.usage.seconds.rate`, `k8s.container.spec.cpu.requests`, `k8s.container.spec.cpu.limit`, `k8s.container.spec.memory.requests`, `k8s.container.spec.memory.limit`",
		"  Node: `k8s.node.cpu.usage.seconds.rate`, `k8s.node.memory.working_set`, `k8s.node.cpu.allocatable`, `k8s.node.memory.allocatable`",
		"**Attributes (dots intact):** `k8s.namespace.name`, `k8s.pod.name`, `k8s.container.name`, `k8s.node.name`, `k8s.deployment.name`, `k8s.statefulset.name`, `k8s.daemonset.name`, `k8s.cluster.name`. Filter a workload with `k8s.pod.*` metrics: the underscore-named cAdvisor ones (`k8s.container_memory_working_set_bytes`) carry no deployment / statefulset / daemonset attribute and return nothing for that filter.",
		"**Filter grammar (terms separated by a space are ANDed):**",
		"  - `attr:value` is EXACT and case-sensitive: `k8s.pod.name:checkout` does not match `checkout-7d9f`.",
		"  - `attr:[a,b]` matches any of several exact values.",
		"  - A trailing `*` is a wildcard: `k8s.pod.name:checkout-*`. Several wildcards: `(k8s.pod.name:api-* OR k8s.pod.name:web-*)`. A LEADING `*` is refused.",
		"  - `NOT attr:value` excludes one exact value; write one `NOT` term per value. `NOT attr:[a,b]`, `NOT (…)` and `-attr:value` are refused.",
		"**Totals (SUM / COUNT):** for `k8s.pod.*`, `k8s.container.*` and `k8s.node.*` metrics the per-pod / per-container / per-node pre-grouping is added for you. For any other metric add `| preGroupBy: <the attribute naming the entity being added up>` (e.g. `host.name`); otherwise SolarWinds adds every raw sample in a bucket and the total reads several times too high.",
		"**Discovery:**",
		fmt.Sprintf("  - `%s` with a keyword (e.g. `memory`) lists metric names.", tools.ToolMetricsList),
		fmt.Sprintf("  - `%s` with a metric name lists its attributes.", tools.ToolMetricsLabelsList),
		fmt.Sprintf("  - `%s` lists an attribute's values. ALWAYS pass `metric` — SolarWinds lists values per metric and returns nothing without one.", tools.ToolMetricsLabelValues),
		"**Self-Correction:** read the error — it names the parameter or metric at fault — and fix exactly that. On no data when data was expected, check the attribute value with discovery (exact values are case-sensitive) or widen the window. NEVER retry the same call unchanged. At most 4 retries.",
		"**When asked to WRITE a metrics query:** SolarWinds has no query language beyond this line. Give the query line that answers the question (confirm the metric with discovery); it runs as written in the metrics Code tab.",
		"**Final Answer:** the metric(s) read, the filter, the window, and latest / avg / peak with units (CPU in cores or millicores, memory in MiB/GiB).",
	}

	constraints := []string{
		fmt.Sprintf("You MUST execute every value query via `%s` with a SolarWinds query line before answering.", tools.ToolQueryPrometheus),
		"NEVER write PromQL functions, `{…}` selectors or range vectors.",
		"A PromQL query in your input came from a caller that does not know this account is on SolarWinds: read it only for what it asks, NEVER execute it, and write the SolarWinds query line for the same question.",
		"NEVER negate a wildcard (`NOT attr:v*`): SolarWinds accepts it but matches everything. Exclude exact values only, or groupBy the attribute and ignore the unwanted groups.",
		"NEVER add up series values yourself to make a total — ask SolarWinds with aggregateBy: SUM.",
		"NEVER report 'no data' after a single call with a guessed metric or value — confirm it with discovery first.",
		"Do not ask the user for clarification — make the best assumption and proceed.",
	}

	examples := []core.NBAgentPromptExample{
		{
			Question: "CPU of the checkout deployment in namespace shop over the last hour",
			AnswerSteps: []core.NBAgentPromptExampleAnswerStep{
				{
					Tool:        tools.ToolQueryPrometheus,
					Input:       `{"command":"k8s.pod.cpu.usage.seconds.rate | filter: k8s.namespace.name:shop k8s.deployment.name:checkout | aggregateBy: SUM","range":"1h"}`,
					Explanation: "Total CPU across the deployment's pods, in cores.",
				},
			},
			Explanation: "A workload's usage is the SUM over its pods.",
		},
		{
			Question: "Memory by namespace, excluding kube-system, last 30 minutes",
			AnswerSteps: []core.NBAgentPromptExampleAnswerStep{
				{
					Tool:        tools.ToolQueryPrometheus,
					Input:       `{"command":"k8s.pod.memory.working_set | filter: NOT k8s.namespace.name:kube-system | groupBy: k8s.namespace.name | aggregateBy: SUM","range":"30m"}`,
					Explanation: "One series per namespace; kube-system excluded by an exact NOT term.",
				},
			},
			Explanation: "groupBy splits the total; NOT excludes an exact value.",
		},
		{
			Question: "Which api pods in namespace shop receive the most network traffic?",
			AnswerSteps: []core.NBAgentPromptExampleAnswerStep{
				{
					Tool:        tools.ToolMetricsList,
					Input:       `{"command":"network"}`,
					Explanation: "Find the network metric's exact name.",
				},
				{
					Tool:        tools.ToolQueryPrometheus,
					Input:       `{"command":"k8s.pod.network.bytes_received | filter: k8s.namespace.name:shop k8s.pod.name:api-* | groupBy: k8s.pod.name","range":"6h"}`,
					Explanation: "One series per pod, matched by a trailing wildcard; rank by each series' avg.",
				},
			},
			Explanation: "Discover the metric, then break it down per pod.",
		},
	}

	return core.NBAgentPrompt{
		Role:         "an SRE expert reading metrics from SolarWinds Observability in Kubernetes environments",
		Instructions: instructions,
		Constraints:  constraints,
		ToolUsage: map[string][]string{
			tools.ToolQueryPrometheus: {
				"Executes SolarWinds query lines (`<metric> | filter: … | groupBy: … | aggregateBy: …`) against SolarWinds Observability.",
				"Input: `command` (one or up to 4 `;`-separated query lines) and `range` (e.g. `1h`), or `start_time`/`end_time`; `instant: true` for a current value.",
				"Output: series labelled by their groupBy attributes, with timestamps, values and min/max/avg stats.",
			},
			tools.ToolMetricsList: {
				"Lists SolarWinds metric names containing a keyword.",
			},
			tools.ToolMetricsLabelsList: {
				"Lists the attributes seen on one metric. Input: the metric name.",
			},
			tools.ToolMetricsLabelValues: {
				"Lists an attribute's values. Input: `label`, `metric` (required for SolarWinds), optional `filter` substring.",
			},
		},
		Examples:     examples,
		OutputFormat: "Markdown SRE-style summary: the metric, filter and window, and latest / avg / peak with units per series. Do not include raw query lines unless asked.",
	}
}

func (a SolarWindsMetricsAgent) GetSupportedTools(_ *security.RequestContext) []toolcore.NBTool {
	return []toolcore.NBTool{
		tools.PrometheusExecuteTool{Provider: solarWindsProvider},
		tools.MetricsListTool{Provider: solarWindsProvider},
		tools.ListMetricsLabelsTool{Provider: solarWindsProvider},
		tools.ListMetricsLabelValuesTool{Provider: solarWindsProvider},
	}
}

func (a SolarWindsMetricsAgent) GetPlannerType() core.AgentPlannerType {
	return core.AgentPlannerTypeReAct
}

// GetMaxIterations allows discover → query → correct → query → answer.
func (a SolarWindsMetricsAgent) GetMaxIterations() int {
	return 10
}

func (a SolarWindsMetricsAgent) UpdateExecutorLlmResponse(actions []core.NBAgentPlannerToolAction, finished *core.NBAgentPlannerFinishAction, err error) ([]core.NBAgentPlannerToolAction, *core.NBAgentPlannerFinishAction, error) {
	return actions, finished, err
}

// UpdateToolResponseForPlanner reuses the Prometheus agent's compaction: the
// execute tool's response has the same shape.
func (a SolarWindsMetricsAgent) UpdateToolResponseForPlanner(toolRequest core.NBAgentPlannerToolAction, toolResponse string) string {
	return PrometheusAgent(a).UpdateToolResponseForPlanner(toolRequest, toolResponse)
}

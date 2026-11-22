package agents

import (
	"fmt"
	"nudgebee/llm/agents/core"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
)

const Site24x7MetricsAgentName = "site24x7_metrics"

// site24x7Provider is the provider key api-server resolves Site24x7 metrics under;
// the discovery tools send it so they list Site24x7 monitors, not Prometheus labels.
const site24x7Provider = "site24x7"

func init() {
	toolDescription := `Site24x7 Metrics Expert. Reads a server's CPU, memory, disk, load and blocked processes from Site24x7 server monitors, with selectors like CPUUSEDPERCENT{ip="10.0.0.4"}. Use when the configured metrics provider is Site24x7.`
	toolInput := "Provide a question in natural language about a server's metrics, naming the server by its IP, hostname or Site24x7 monitor name."
	toolOutput := "Returns the server's metric values with their units, as Site24x7 recorded them."

	core.RegisterTargetAwareNBAgentFactoryAndTool(Site24x7MetricsAgentName, func(accountId string) (core.NBAgent, error) {
		return Site24x7MetricsAgent{accountId: accountId}, nil
	}, toolDescription, toolInput, toolOutput)
}

// Site24x7MetricsAgent answers metric questions for accounts whose metrics
// provider is Site24x7.
//
// Site24x7 has no PromQL: api-server's Site24x7 source answers one selector on one
// server monitor, named by Site24x7's own attribute name
// (CPUUSEDPERCENT{monitor="web-01"}), which is valid PromQL syntax, so
// prometheus_execute carries it unchanged.
//
// AcceptsExecutionTarget: its tools follow a handed target and re-resolve the
// metrics provider for it.
type Site24x7MetricsAgent struct {
	accountId string
}

func (a Site24x7MetricsAgent) AcceptsExecutionTarget() {}

func (a Site24x7MetricsAgent) GetName() string {
	return Site24x7MetricsAgentName
}

func (a Site24x7MetricsAgent) GetNameAliases() []string {
	return []string{"Site24x7 Metrics", "Site 24x7 Metrics"}
}

func (a Site24x7MetricsAgent) GetDescription() string {
	return `Retrieves and analyzes server metrics from Site24x7 server monitors using selectors like CPUUSEDPERCENT{ip="…"}.`
}

func (a Site24x7MetricsAgent) GetSystemPrompt(_ *security.RequestContext, _ core.NBAgentRequest) core.NBAgentPrompt {
	return site24x7MetricsPrompt()
}

func site24x7MetricsPrompt() core.NBAgentPrompt {
	instructions := []string{
		"**Your Primary Goal:** Answer questions about a server's metrics stored in Site24x7.",
		fmt.Sprintf("**Your Method:** Write one Site24x7 selector and execute it with `%s`. It is NOT PromQL: no functions (`rate`, `sum`, `avg_over_time`), no `=~` or `!=`, no `[5m]` ranges. Anything else is refused.", tools.ToolQueryPrometheus),
		"**Metrics (Site24x7's own names, server monitors only):** `CPUUSEDPERCENT` (CPU %), `MEMUSEDPERCENT` (memory %), `DISKUSEDPERCENT` (disk used %, all disks), `SYSTEMLOAD5` (5-minute load average), `BLOCKEDPROCESS` (blocked processes). There are no others: Site24x7 gives no core counts, memory bytes, network or per-disk series here, and URL monitors have no series.",
		"**Selector:** `<METRIC>{<one identifier>}`, where the identifier is one of `ip=\"<server IP>\"`, `host=\"<hostname>\"`, `monitor=\"<Site24x7 monitor name>\"` or `monitor_id=\"<id>\"`. Prefer `ip` when you know the machine's IP: the name Nudgebee shows for a VM can differ from Site24x7's monitor name, and `ip` resolves the same way the VM page does.",
		"**Flow:**",
		fmt.Sprintf("  1. Know the IP or hostname? Query directly. Otherwise find the monitor: `%s` with `{\"label\": \"monitor\", \"filter\": \"<part of the name>\"}` (or `label: ip` / `label: host`).", tools.ToolMetricsLabelValues),
		fmt.Sprintf("  2. Query: `%s` with the selector as `command` and the window as `range` (e.g. `24h`). Several selectors (at most 4) can be separated by `;`, e.g. CPU and memory together.", tools.ToolQueryPrometheus),
		"**Reading results:**",
		"  - Each series carries `unit`, `monitor`, `monitor_id`, `host` and `ip` labels. Quote numbers in that unit.",
		"  - Windows up to 24 hours return every poll (about one a minute); longer windows return hourly averages (the result's note says so), up to 30 days.",
		"  - For a peak, report the time of the highest sample in UTC and its value.",
		"**Refusals are answers, not missing data:**",
		"  - `no Site24x7 server monitor matches …` or `no Site24x7 monitor is named …`: Site24x7 does not monitor that machine under that identifier. Say so; do not say it has no data.",
		"  - `N Site24x7 monitors are named X (monitor ids …)`: query again with one `monitor_id` and say which one you used.",
		"  - `… is a URL monitor`: Site24x7 names series for server monitors only; say so.",
		"  - `Site24x7 has no <METRIC> samples for X in this window`: the agent was not reporting in that window (stopped, or the monitor suspended); say that.",
		"  - `Site24x7 calls for this connection are paused` or `API limit`: Site24x7 is temporarily unavailable to Nudgebee; say so and stop. Do not retry.",
		"  - `not linked to this account`: this account is not set up to read Site24x7. Tell the user to ask their admin; stop.",
		"**Self-Correction:** read the error and fix the selector. NEVER retry the same call unchanged. At most 3 retries: every call spends Site24x7's daily API allowance.",
		"**Final Answer:** the server (monitor name and IP), the metric, and latest / avg / peak with units and the peak's time over the window queried.",
	}

	constraints := []string{
		fmt.Sprintf("You MUST execute every value query via `%s` with a Site24x7 selector before answering.", tools.ToolQueryPrometheus),
		"NEVER write PromQL functions, aggregations or regex matchers, and NEVER invent metric names.",
		"NEVER report 'no data' for a server that was refused as not monitored — report that Site24x7 does not monitor it under that identifier.",
		"Do not ask the user for clarification — make the best assumption and proceed.",
	}

	examples := []core.NBAgentPromptExample{
		{
			Question: "What was 10.0.0.4's CPU over the last day, and when did it peak?",
			AnswerSteps: []core.NBAgentPromptExampleAnswerStep{
				{
					Tool:        tools.ToolQueryPrometheus,
					Input:       `{"command":"CPUUSEDPERCENT{ip=\"10.0.0.4\"}","range":"24h"}`,
					Explanation: "The IP identifies the server monitor; 24 hours returns every poll.",
				},
			},
			Explanation: "Query by IP, then report latest, average, and the peak's value and UTC time.",
		},
		{
			Question: "Is web-01 short on memory or disk?",
			AnswerSteps: []core.NBAgentPromptExampleAnswerStep{
				{
					Tool:        tools.ToolMetricsLabelValues,
					Input:       `{"label":"monitor","filter":"web-01"}`,
					Explanation: "Find the exact Site24x7 monitor name.",
				},
				{
					Tool:        tools.ToolQueryPrometheus,
					Input:       `{"command":"MEMUSEDPERCENT{monitor=\"web-01.example.com\"}; DISKUSEDPERCENT{monitor=\"web-01.example.com\"}","range":"6h"}`,
					Explanation: "Memory and disk together, in %.",
				},
			},
			Explanation: "Resolve the name once, then query two metrics in one call.",
		},
	}

	return core.NBAgentPrompt{
		Role:         "an SRE expert reading server metrics from Site24x7",
		Instructions: instructions,
		Constraints:  constraints,
		ToolUsage: map[string][]string{
			tools.ToolQueryPrometheus: {
				"Executes Site24x7 selectors such as CPUUSEDPERCENT{ip=\"10.0.0.4\"}.",
				"Input: `command` (one or up to 4 `;`-separated selectors) and `range` (e.g. `24h`), or `start_time`/`end_time`.",
				"Output: series with unit / monitor / monitor_id / host / ip labels, timestamps and values, with min/max/avg stats.",
			},
			tools.ToolMetricsLabelsList: {
				"Lists the selector's labels: monitor, monitor_id, ip, host.",
			},
			tools.ToolMetricsLabelValues: {
				"Lists server monitors' names, ids, IPs or hostnames (`filter` narrows by substring; other labels in `metric` narrow it too).",
			},
		},
		Examples:     examples,
		OutputFormat: "Markdown SRE-style summary: server, metric, and latest / avg / peak (with its UTC time) with units over the window. Do not include raw selectors unless asked.",
	}
}

func (a Site24x7MetricsAgent) GetSupportedTools(_ *security.RequestContext) []toolcore.NBTool {
	return []toolcore.NBTool{
		tools.PrometheusExecuteTool{Provider: site24x7Provider},
		tools.ListMetricsLabelsTool{Provider: site24x7Provider},
		tools.ListMetricsLabelValuesTool{Provider: site24x7Provider},
	}
}

func (a Site24x7MetricsAgent) GetPlannerType() core.AgentPlannerType {
	return core.AgentPlannerTypeReAct
}

// GetMaxIterations allows find monitor → query → correct → answer, with room for a
// second metric.
func (a Site24x7MetricsAgent) GetMaxIterations() int {
	return 8
}

func (a Site24x7MetricsAgent) UpdateExecutorLlmResponse(actions []core.NBAgentPlannerToolAction, finished *core.NBAgentPlannerFinishAction, err error) ([]core.NBAgentPlannerToolAction, *core.NBAgentPlannerFinishAction, error) {
	return actions, finished, err
}

// UpdateToolResponseForPlanner reuses the Prometheus agent's compaction: the
// execute tool's response has the same shape.
func (a Site24x7MetricsAgent) UpdateToolResponseForPlanner(toolRequest core.NBAgentPlannerToolAction, toolResponse string) string {
	return PrometheusAgent(a).UpdateToolResponseForPlanner(toolRequest, toolResponse)
}

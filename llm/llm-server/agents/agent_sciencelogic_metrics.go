package agents

import (
	"fmt"
	"nudgebee/llm/agents/core"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
)

const ScienceLogicMetricsAgentName = "sciencelogic_metrics"

// scienceLogicProvider is the provider key api-server resolves ScienceLogic SL1
// metrics under; the discovery tools send it so they list SL1 devices and
// presentations rather than Prometheus labels.
const scienceLogicProvider = "sciencelogic"

func init() {
	toolDescription := `ScienceLogic SL1 Metrics Expert. Reads device metrics (CPU, memory, load, disk, network, Kubernetes node and workload) from ScienceLogic SL1 (Skylar One) with sl1{device, app, presentation} selectors. Use when the configured metrics provider is ScienceLogic SL1.`
	toolInput := "Provide a question in natural language about an SL1 device's metrics, naming the device."
	toolOutput := "Returns the device's metric values with their units, as SL1 recorded them."

	core.RegisterTargetAwareNBAgentFactoryAndTool(ScienceLogicMetricsAgentName, func(accountId string) (core.NBAgent, error) {
		return ScienceLogicMetricsAgent{accountId: accountId}, nil
	}, toolDescription, toolInput, toolOutput)
}

// ScienceLogicMetricsAgent answers metric questions for accounts whose metrics
// provider is ScienceLogic SL1.
//
// SL1 has no PromQL: api-server's SL1 source answers only one selector,
// sl1{device="…", app="…", presentation="…"}, which is valid PromQL syntax, so
// prometheus_execute carries it unchanged. What a device measures is discovered
// per device (its SL1 Dynamic Applications and their presentations), never
// assumed: names differ by platform.
//
// AcceptsExecutionTarget: its tools follow a handed target and re-resolve the
// metrics provider for it.
type ScienceLogicMetricsAgent struct {
	accountId string
}

func (a ScienceLogicMetricsAgent) AcceptsExecutionTarget() {}

func (a ScienceLogicMetricsAgent) GetName() string {
	return ScienceLogicMetricsAgentName
}

func (a ScienceLogicMetricsAgent) GetNameAliases() []string {
	return []string{"ScienceLogic Metrics", "SL1 Metrics", "Skylar One Metrics"}
}

func (a ScienceLogicMetricsAgent) GetDescription() string {
	return `Retrieves and analyzes device metrics from ScienceLogic SL1 using sl1{device, app, presentation} selectors.`
}

func (a ScienceLogicMetricsAgent) GetSystemPrompt(_ *security.RequestContext, _ core.NBAgentRequest) core.NBAgentPrompt {
	return scienceLogicMetricsPrompt()
}

func scienceLogicMetricsPrompt() core.NBAgentPrompt {
	instructions := []string{
		"**Your Primary Goal:** Answer questions about a device's metrics stored in ScienceLogic SL1.",
		fmt.Sprintf("**Your Method:** Write one SL1 selector and execute it with `%s`. It is NOT PromQL: no functions (`rate`, `sum`, `avg_over_time`), no `=~` or `!=`, no `[5m]` ranges, no other metric names. Anything else is refused.", tools.ToolQueryPrometheus),
		"**Selector:** `sl1{device=\"<exact SL1 device name>\", app=\"<Dynamic Application>\", presentation=\"<presentation>\"}`. `device` and `presentation` are required; `app` is needed only when the same presentation name is in several apps on the device.",
		"**Flow (names differ per platform — discover them, never guess):**",
		fmt.Sprintf("  1. Unsure of the exact device name? Call `%s` with `{\"label\": \"device\", \"filter\": \"<part of the name>\"}`.", tools.ToolMetricsLabelValues),
		fmt.Sprintf("  2. List what the device measures: `%s` with `{\"label\": \"presentation\", \"metric\": \"sl1{device=\\\"<name>\\\"}\"}`. Each value carries its app and unit. Use `{\"label\": \"app\", ...}` to see the apps.", tools.ToolMetricsLabelValues),
		fmt.Sprintf("  3. Query: `%s` with the selector as `command` and the window as `range` (e.g. `2h`). Several selectors (at most 4) can be separated by `;`.", tools.ToolQueryPrometheus),
		"**Kubernetes nodes, clusters and workloads:** read the `Kubernetes: …` Dynamic Applications, which the cluster's Kubernetes pages also show. For a node that is `Kubernetes: Node Performance`: `CPU Utilization` and `Memory Utilization` in %, `CPU Cores` and `Memory Bytes` for the amounts. The same node device often also has OS apps (`Linux: CPU Performance`, `Linux: Memory Performance`); they measure differently (OS-level CPU, memory without cache) and give different numbers, so use them only when the user asks for OS-level figures or the node has no `Kubernetes: Node Performance`.",
		"**Reading results:**",
		"  - Each series carries `unit`, `app`, `device` and `index` labels. Quote numbers in that unit. `as reported by SL1` means SL1 does not say the unit: give the number and say the unit is not known; never invent one.",
		"  - A metric with several indexes (CPU cores, disks, interfaces) returns one series per index, or, past four, `avg of N` and `max of N` series.",
		"  - SL1 polls about every 5 minutes and keeps about 24 hours of raw samples; a longer window is cut to the last 24 hours.",
		"**Refusals are answers, not missing data:**",
		"  - `no SL1 device named X in this account's SL1 organizations`: that device is not visible to this account (or does not exist). Say so; do not say it has no data, and do not try other accounts.",
		"  - `not linked to the ScienceLogic SL1 integration` or `no SL1 organizations assigned`: this account is not set up to read SL1. Tell the user to ask their admin; stop.",
		"  - `N SL1 devices are named X`: the name is ambiguous across organizations; say so.",
		"  - `paused calls to ScienceLogic SL1`: SL1 is temporarily unavailable to Nudgebee; say so and stop.",
		"**Self-Correction:** read the error — a wrong presentation lists what the device has; pick from that list. NEVER retry the same call unchanged. At most 4 retries.",
		"**Final Answer:** the device, the metric (app / presentation), and latest / avg / peak with units over the window queried. Always name the app each number came from.",
	}

	constraints := []string{
		fmt.Sprintf("You MUST execute every value query via `%s` with an sl1{…} selector before answering.", tools.ToolQueryPrometheus),
		"NEVER write PromQL functions, aggregations or regex matchers.",
		"NEVER report 'no data' for a device that was refused as not visible — report that it is not visible to this account.",
		"Do not ask the user for clarification — make the best assumption and proceed.",
	}

	examples := []core.NBAgentPromptExample{
		{
			Question: "CPU of FL1-Linux-02 over the last 2 hours",
			AnswerSteps: []core.NBAgentPromptExampleAnswerStep{
				{
					Tool:        tools.ToolMetricsLabelValues,
					Input:       `{"label":"presentation","metric":"sl1{device=\"FL1-Linux-02\"}"}`,
					Explanation: "See what the device measures: a Linux host has `CPU Overall Usage %` in `Linux: CPU Performance`.",
				},
				{
					Tool:        tools.ToolQueryPrometheus,
					Input:       `{"command":"sl1{device=\"FL1-Linux-02\", app=\"Linux: CPU Performance\", presentation=\"CPU Overall Usage %\"}","range":"2h"}`,
					Explanation: "One selector, the window as range.",
				},
			},
			Explanation: "Discover the presentation on the device, then query it.",
		},
		{
			Question: "Is web-01 short on memory?",
			AnswerSteps: []core.NBAgentPromptExampleAnswerStep{
				{
					Tool:        tools.ToolMetricsLabelValues,
					Input:       `{"label":"device","filter":"web-01"}`,
					Explanation: "Find the exact SL1 device name.",
				},
				{
					Tool:        tools.ToolMetricsLabelValues,
					Input:       `{"label":"presentation","metric":"sl1{device=\"web-01.example.com\"}"}`,
					Explanation: "Find its memory presentations and their units.",
				},
				{
					Tool:        tools.ToolQueryPrometheus,
					Input:       `{"command":"sl1{device=\"web-01.example.com\", presentation=\"Physical Memory Utilization\"}; sl1{device=\"web-01.example.com\", presentation=\"Physical Memory Used\"}","range":"6h"}`,
					Explanation: "Utilisation in % and used memory in bytes together.",
				},
			},
			Explanation: "Resolve the name, discover, then query two presentations at once.",
		},
		{
			Question: "CPU and memory of Kubernetes node ip-10-0-1-23",
			AnswerSteps: []core.NBAgentPromptExampleAnswerStep{
				{
					Tool:        tools.ToolMetricsLabelValues,
					Input:       `{"label":"presentation","metric":"sl1{device=\"ip-10-0-1-23\"}"}`,
					Explanation: "The node lists both `Kubernetes: Node Performance` and `Linux: …` presentations.",
				},
				{
					Tool:        tools.ToolQueryPrometheus,
					Input:       `{"command":"sl1{device=\"ip-10-0-1-23\", app=\"Kubernetes: Node Performance\", presentation=\"CPU Utilization\"}; sl1{device=\"ip-10-0-1-23\", app=\"Kubernetes: Node Performance\", presentation=\"Memory Utilization\"}","range":"1h"}`,
					Explanation: "A Kubernetes node is read from `Kubernetes: Node Performance`, the source the Kubernetes pages use, not from the Linux apps.",
				},
			},
			Explanation: "For a Kubernetes node, pick the Kubernetes app so the answer matches the cluster's pages, and name it.",
		},
	}

	return core.NBAgentPrompt{
		Role:         "an SRE expert reading device metrics from ScienceLogic SL1 (Skylar One)",
		Instructions: instructions,
		Constraints:  constraints,
		ToolUsage: map[string][]string{
			tools.ToolQueryPrometheus: {
				"Executes sl1{device, app, presentation} selectors against ScienceLogic SL1.",
				"Input: `command` (one or up to 4 `;`-separated selectors) and `range` (e.g. `2h`), or `start_time`/`end_time`.",
				"Output: series with unit / app / device / index labels, timestamps and values, with min/max/avg stats.",
			},
			tools.ToolMetricsLabelsList: {
				"Lists the selector's labels: device, app, presentation.",
			},
			tools.ToolMetricsLabelValues: {
				"`label: device` lists the SL1 devices this account may read (filter narrows it on SL1).",
				"`label: app` / `label: presentation` with `metric: sl1{device=\"…\"}` lists what one device measures, with each presentation's app and unit.",
			},
		},
		Examples:     examples,
		OutputFormat: "Markdown SRE-style summary: device, metric, and latest / avg / peak with units over the window. Do not include raw selectors unless asked.",
	}
}

func (a ScienceLogicMetricsAgent) GetSupportedTools(_ *security.RequestContext) []toolcore.NBTool {
	return []toolcore.NBTool{
		tools.PrometheusExecuteTool{Provider: scienceLogicProvider},
		tools.ListMetricsLabelsTool{Provider: scienceLogicProvider},
		tools.ListMetricsLabelValuesTool{Provider: scienceLogicProvider},
	}
}

func (a ScienceLogicMetricsAgent) GetPlannerType() core.AgentPlannerType {
	return core.AgentPlannerTypeReAct
}

// GetMaxIterations allows find device → list presentations → query → correct → answer.
func (a ScienceLogicMetricsAgent) GetMaxIterations() int {
	return 10
}

func (a ScienceLogicMetricsAgent) UpdateExecutorLlmResponse(actions []core.NBAgentPlannerToolAction, finished *core.NBAgentPlannerFinishAction, err error) ([]core.NBAgentPlannerToolAction, *core.NBAgentPlannerFinishAction, error) {
	return actions, finished, err
}

// UpdateToolResponseForPlanner reuses the Prometheus agent's compaction: the
// execute tool's response has the same shape.
func (a ScienceLogicMetricsAgent) UpdateToolResponseForPlanner(toolRequest core.NBAgentPlannerToolAction, toolResponse string) string {
	return PrometheusAgent(a).UpdateToolResponseForPlanner(toolRequest, toolResponse)
}

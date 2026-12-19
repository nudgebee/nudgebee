package agents

import (
	"strings"
	"testing"

	"nudgebee/llm/security"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An account whose metrics provider is SolarWinds gets the agent that writes
// SolarWinds query lines; the generic PromQL agent's queries cannot run there.
func TestNewMetricsAgentRoutesSolarWinds(t *testing.T) {
	agent := newMetricsAgent(security.NewRequestContextForSuperAdmin(), "acct", services_server.ObservabilityProvider{Provider: "solarwinds"})
	wrapper, ok := agent.(*metricsAgent)
	require.True(t, ok)
	assert.Equal(t, SolarWindsMetricsAgentName, wrapper.agent.GetName())
}

// The PromQL writer must not hand the metrics editor a query for SolarWinds.
func TestNewMetricsQueryAgentRefusesSolarWinds(t *testing.T) {
	_, err := newMetricsQueryAgent(security.NewRequestContextForSuperAdmin(), "acct", "", services_server.ObservabilityProvider{Provider: "solarwinds"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not supported for SolarWinds")
}

// Every tool is pinned to the solarwinds provider: the execute tool so its answer
// is credited to SolarWinds, the discovery tools so they list SolarWinds metrics
// and attributes rather than Prometheus labels.
func TestSolarWindsMetricsAgent_Tools(t *testing.T) {
	agent := SolarWindsMetricsAgent{accountId: "acct"}
	var names []string
	for _, tool := range agent.GetSupportedTools(nil) {
		names = append(names, tool.Name())
		switch tl := tool.(type) {
		case tools.PrometheusExecuteTool:
			assert.Equal(t, solarWindsProvider, tl.Provider)
		case tools.MetricsListTool:
			assert.Equal(t, solarWindsProvider, tl.Provider)
		case tools.ListMetricsLabelsTool:
			assert.Equal(t, solarWindsProvider, tl.Provider)
		case tools.ListMetricsLabelValuesTool:
			assert.Equal(t, solarWindsProvider, tl.Provider)
		}
	}
	assert.ElementsMatch(t, []string{tools.ToolQueryPrometheus, tools.ToolMetricsList, tools.ToolMetricsLabelsList, tools.ToolMetricsLabelValues}, names)
	assert.Equal(t, 10, agent.GetMaxIterations())
}

func TestSolarWindsMetricsPrompt_TeachesTheQueryLineAndFilterRules(t *testing.T) {
	p := solarWindsMetricsPrompt()
	all := strings.Join(append(append([]string{}, p.Instructions...), p.Constraints...), "\n")
	assert.Contains(t, all, "`<metric> | filter: <terms> | groupBy: <attributes> | aggregateBy: <AVG|SUM|MIN|MAX|COUNT>`")
	assert.Contains(t, all, "NOT PromQL")
	assert.Contains(t, all, "NEVER negate a wildcard")
	assert.Contains(t, all, "preGroupBy")
	assert.Contains(t, all, "A PromQL query in your input came from a caller", "the orchestrator hands over PromQL hints; running them costs a 404 round-trip")
	require.NotEmpty(t, p.Examples)
	for _, ex := range p.Examples {
		for _, step := range ex.AnswerSteps {
			if step.Tool != tools.ToolQueryPrometheus {
				continue
			}
			// Every example query must be the text api-server parses, never PromQL.
			assert.Contains(t, step.Input, " | ", ex.Question)
			assert.NotContains(t, step.Input, "{k8s", ex.Question)
		}
	}
}

// "Write a metrics query for X" reached the chat orchestrator, which wrote PromQL from
// memory for a SolarWinds account and passed it as the metrics tool's query. The
// orchestrator must hand query writing to the metrics tool, whose provider agent knows
// the language.
func TestMetricsQueryWritingIsDelegatedToMetricsTool(t *testing.T) {
	assert.Contains(t, metricsQueryWritingRule, "Leave `query` empty unless the user supplied a query")
	assert.Contains(t, MetricsAgentTool{}.Description(), metricsQueryWritingRule,
		"every orchestrator holding the metrics tool sees the rule")
}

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

// An account whose metrics provider is Site24x7 gets the selector-speaking agent;
// the generic PromQL agent would write queries Site24x7 refuses.
func TestNewMetricsAgentRoutesSite24x7(t *testing.T) {
	agent := newMetricsAgent(security.NewRequestContextForSuperAdmin(), "acct", services_server.ObservabilityProvider{Provider: "site24x7"})
	wrapper, ok := agent.(*metricsAgent)
	require.True(t, ok)
	assert.Equal(t, Site24x7MetricsAgentName, wrapper.agent.GetName())
}

func TestNewMetricsQueryAgentRefusesSite24x7(t *testing.T) {
	_, err := newMetricsQueryAgent(security.NewRequestContextForSuperAdmin(), "acct", "", services_server.ObservabilityProvider{Provider: "site24x7"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not supported for Site24x7")
}

// The tools are pinned to the site24x7 provider so they list Site24x7 monitors and
// their answers are not credited to Prometheus.
func TestSite24x7MetricsAgent_Tools(t *testing.T) {
	agent := Site24x7MetricsAgent{accountId: "acct"}
	got := map[string]string{}
	for _, tool := range agent.GetSupportedTools(nil) {
		switch tl := tool.(type) {
		case tools.PrometheusExecuteTool:
			got[tl.Name()] = tl.Provider
		case tools.ListMetricsLabelsTool:
			got[tl.Name()] = tl.Provider
		case tools.ListMetricsLabelValuesTool:
			got[tl.Name()] = tl.Provider
		default:
			t.Fatalf("unexpected tool %T", tool)
		}
	}
	assert.Equal(t, map[string]string{
		tools.ToolQueryPrometheus:    "site24x7",
		tools.ToolMetricsLabelsList:  "site24x7",
		tools.ToolMetricsLabelValues: "site24x7",
	}, got)
}

// The prompt teaches the five native names, the identity labels with ip first, and
// how to read each refusal, and never a metric Site24x7 does not name.
func TestSite24x7MetricsPrompt(t *testing.T) {
	p := site24x7MetricsPrompt()
	all := strings.Join(append(append([]string{}, p.Instructions...), p.Constraints...), "\n")
	for _, name := range []string{"CPUUSEDPERCENT", "MEMUSEDPERCENT", "DISKUSEDPERCENT", "SYSTEMLOAD5", "BLOCKEDPROCESS"} {
		assert.Contains(t, all, "`"+name+"`")
	}
	assert.Contains(t, all, `Prefer `+"`ip`")
	assert.Contains(t, all, "no Site24x7 server monitor matches")
	assert.Contains(t, all, "monitor_id")
	assert.Contains(t, all, "paused")
	assert.NotContains(t, all, "RESPONSETIME")
	require.NotEmpty(t, p.Examples)
	assert.Contains(t, p.Examples[0].AnswerSteps[0].Input, `CPUUSEDPERCENT{ip=\"10.0.0.4\"}`)
}

// A VM account whose provider is Site24x7 gets the metrics sub-agent and the
// Site24x7 note; SL1's note and gate are unchanged.
func TestVMOrchestrator_Site24x7Gate(t *testing.T) {
	stubVMMetricsProvider(t, "Site24x7", nil)
	assert.True(t, vmMetricsAgentProviders[vmMetricsProvider("vm-acct")])
	assert.False(t, vmMetricsFromSL1("vm-acct"))
	assert.Empty(t, sl1MetricsBlock("vm-acct"))
	block := site24x7MetricsBlock("vm-acct")
	assert.Contains(t, block, "Site24x7")
	assert.Contains(t, block, "`"+MetricsAgentName+"`")
	assert.Contains(t, block, "IP address")

	stubVMMetricsProvider(t, "prometheus", nil)
	assert.False(t, vmMetricsAgentProviders[vmMetricsProvider("vm-acct")])
	assert.Empty(t, site24x7MetricsBlock("vm-acct"), "other VM accounts' prompts are unchanged")
}

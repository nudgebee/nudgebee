package agents

import (
	"errors"
	"strings"
	"testing"
	"time"

	"nudgebee/llm/security"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An account whose metrics provider is ScienceLogic SL1 gets the selector-speaking
// agent; the generic PromQL agent would write queries SL1 refuses.
func TestNewMetricsAgentRoutesScienceLogic(t *testing.T) {
	agent := newMetricsAgent(security.NewRequestContextForSuperAdmin(), "acct", services_server.ObservabilityProvider{Provider: "sciencelogic"})
	wrapper, ok := agent.(*metricsAgent)
	require.True(t, ok)
	assert.Equal(t, ScienceLogicMetricsAgentName, wrapper.agent.GetName())
}

// SL1 has no query language to generate: a selector names one device's
// presentation, which only discovery against the device can supply.
func TestNewMetricsQueryAgentRefusesScienceLogic(t *testing.T) {
	_, err := newMetricsQueryAgent(security.NewRequestContextForSuperAdmin(), "acct", "", services_server.ObservabilityProvider{Provider: "sciencelogic"})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not supported for ScienceLogic SL1")
}

// The execute tool carries the selector unchanged and is pinned only so its answer
// is not credited to Prometheus; the discovery tools are pinned to the sciencelogic
// provider so they list SL1 devices, not Prometheus labels.
func TestScienceLogicMetricsAgent_Tools(t *testing.T) {
	agent := ScienceLogicMetricsAgent{accountId: "acct"}
	var names []string
	for _, tool := range agent.GetSupportedTools(nil) {
		names = append(names, tool.Name())
		switch tl := tool.(type) {
		case tools.PrometheusExecuteTool:
			assert.Equal(t, scienceLogicProvider, tl.Provider)
		case tools.ListMetricsLabelsTool:
			assert.Equal(t, scienceLogicProvider, tl.Provider)
		case tools.ListMetricsLabelValuesTool:
			assert.Equal(t, scienceLogicProvider, tl.Provider)
		}
	}
	assert.ElementsMatch(t, []string{tools.ToolQueryPrometheus, tools.ToolMetricsLabelsList, tools.ToolMetricsLabelValues}, names)
	assert.Equal(t, 10, agent.GetMaxIterations())
}

func TestScienceLogicMetricsPrompt_TeachesTheSelectorAndRefusals(t *testing.T) {
	p := scienceLogicMetricsPrompt()
	all := strings.Join(append(append([]string{}, p.Instructions...), p.Constraints...), "\n")
	assert.Contains(t, all, `sl1{device="<exact SL1 device name>"`)
	assert.Contains(t, all, "NOT PromQL")
	assert.Contains(t, all, "as reported by SL1")
	assert.Contains(t, all, "no SL1 device named X in this account's SL1 organizations")
	assert.Contains(t, all, "NEVER report 'no data' for a device that was refused")
	require.NotEmpty(t, p.Examples)
	assert.Equal(t, "CPU of FL1-Linux-02 over the last 2 hours", p.Examples[0].Question)
	assert.Contains(t, p.Examples[0].AnswerSteps[1].Input, `sl1{device=\"FL1-Linux-02\"`)
}

func stubVMMetricsProvider(t *testing.T, provider string, err error) *int {
	t.Helper()
	calls := 0
	origLookup, origNow := vmMetricsProviderLookup, vmMetricsNow
	now := time.Unix(1793642200, 0)
	vmMetricsNow = func() time.Time { return now }
	vmMetricsProviderLookup = func(string) (string, error) { calls++; return provider, err }
	vmMetricsProviderCache.Range(func(k, _ any) bool { vmMetricsProviderCache.Delete(k); return true })
	t.Cleanup(func() {
		vmMetricsProviderLookup, vmMetricsNow = origLookup, origNow
		vmMetricsProviderCache.Range(func(k, _ any) bool { vmMetricsProviderCache.Delete(k); return true })
	})
	return &calls
}

// Only a VM account whose provider is SL1 gets the metrics sub-agent and the SL1
// note; the lookup is cached so the planner's steps do not repeat it.
func TestVMOrchestrator_SL1Gate(t *testing.T) {
	calls := stubVMMetricsProvider(t, "ScienceLogic", nil)
	for i := 0; i < 5; i++ {
		assert.True(t, vmMetricsFromSL1("vm-acct"))
	}
	assert.Equal(t, 1, *calls, "cached per account")
	assert.Contains(t, sl1MetricsBlock("vm-acct"), "ScienceLogic SL1")
	assert.Contains(t, sl1MetricsBlock("vm-acct"), "`"+MetricsAgentName+"`")

	vmMetricsNow = func() time.Time { return time.Unix(1793642200, 0).Add(vmMetricsProviderTTL) }
	vmMetricsFromSL1("vm-acct")
	assert.Equal(t, 2, *calls, "looked up again after a minute")

	stubVMMetricsProvider(t, "prometheus", nil)
	assert.False(t, vmMetricsFromSL1("vm-acct"))
	assert.Empty(t, sl1MetricsBlock("vm-acct"), "other VM accounts' prompts are unchanged")

	calls = stubVMMetricsProvider(t, "", errors.New("services-server down"))
	assert.False(t, vmMetricsFromSL1("vm-acct"))
	assert.False(t, vmMetricsFromSL1("vm-acct"))
	assert.Equal(t, 2, *calls, "a failed lookup is not cached")
	assert.False(t, vmMetricsFromSL1(""))
}

// A Kubernetes node device carries both Kubernetes and Linux apps, which disagree
// (QA #44411 item 8: 90% vs 73% CPU). The prompt points node questions at the
// Kubernetes app the cluster's pages read, and asks for the app in the answer.
func TestScienceLogicMetricsPrompt_KubernetesNodesUseTheKubernetesApp(t *testing.T) {
	p := scienceLogicMetricsPrompt()
	all := strings.Join(p.Instructions, "\n")
	assert.Contains(t, all, "`Kubernetes: Node Performance`")
	assert.Contains(t, all, "Always name the app each number came from")
	var example string
	for _, e := range p.Examples {
		if strings.Contains(e.Question, "Kubernetes node") {
			example = e.AnswerSteps[len(e.AnswerSteps)-1].Input
		}
	}
	assert.Contains(t, example, `app=\"Kubernetes: Node Performance\"`)
}

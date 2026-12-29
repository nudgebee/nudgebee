package tools

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/tools/core"
)

// A Datadog integration reached through the proxy agent has no route from
// llm-server: its tools refuse instead of dialling Datadog directly.
func TestGetDataDogConfigs_RefusesViaProxyAgent(t *testing.T) {
	ctx := core.NbToolContext{ToolConfig: core.ToolConfig{Values: []core.ToolConfigValue{
		{Name: "api_key", Value: "a"}, {Name: "app_key", Value: "b"}, {Name: "site", Value: "app.datadoghq.com"},
		{Name: "connection_mode", Value: "vm_agent"},
	}}}
	_, _, _, err := getDataDogConfigs(ctx)
	assert.True(t, errors.Is(err, errDatadogViaProxyAgent), "got %v", err)

	ctx.ToolConfig.Values[3].Value = "direct"
	apiKey, appKey, site, err := getDataDogConfigs(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b", "app.datadoghq.com"}, []string{apiKey, appKey, site})
}

// The metrics tool is one of the refused ones: its error must not say the
// keys are missing, and must not point the model back at the metrics tool.
func TestDatadogMetrics_ViaProxyAgentRefusalIsHonest(t *testing.T) {
	ctx := core.NbToolContext{ToolConfig: core.ToolConfig{Values: []core.ToolConfigValue{
		{Name: "api_key", Value: "a"}, {Name: "app_key", Value: "b"}, {Name: "site", Value: "app.datadoghq.com"},
		{Name: "connection_mode", Value: "vm_agent"},
	}}}
	_, err := DatadogMetricsExecuteTool{}.executeDatadogMetrics(ctx, "avg:system.cpu.user{*}", map[string]any{})
	require.Error(t, err)
	assert.True(t, errors.Is(err, errDatadogViaProxyAgent))
	assert.NotContains(t, err.Error(), "not configured")
	assert.NotContains(t, err.Error(), "metrics", "the metrics tool is refused too; do not send the model to it")
}

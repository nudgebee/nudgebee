package agents

import (
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"nudgebee/llm/services_server"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// orionCanonicalFields is what services-server advertises for a SolarWinds Platform
// (Orion) log source: the canonical vocabulary minus the Kubernetes fields it refuses.
var orionCanonicalFields = []string{"message", "node", "level", "severity", "timestamp"}

// An Orion account is in canonical mode (it advertises canonical fields), where the
// generic few-shots are about Kubernetes workloads, pods and namespaces — filters the
// Orion source refuses. Both prompt builders must teach Orion's own instead.
func TestOrionLogPromptsUseOrionExamples(t *testing.T) {
	provider := services_server.ObservabilityProvider{
		Provider:          "orion",
		IntegrationSource: "user",
		// As services-server sends it: OrionLogSource's mapping and labels.
		Capabilities: services_server.ProviderCapabilities{
			CanonicalFields:    orionCanonicalFields,
			SupportedOperators: []string{"_eq", "_neq", "_in", "_not_in", "_ilike", "_like", "_contains"},
			LabelMappings: map[string]string{
				"message": "Message", "level": "Level", "severity": "Level", "node": "Caption",
				"ip": "IPAddress", "log_type": "LogType", "node_id": "NodeID", "timestamp": "DateTime",
			},
		},
	}
	fields := []string{"Caption", "DateTime", "IPAddress", "Level", "LogType", "Message", "NodeID"}
	for name, prompt := range map[string]string{
		"fetch":    buildCanonicalLogQueryPrompt(provider, fields, nil),
		"generate": buildCanonicalLogQueryPromptV3(provider, fields, nil),
	} {
		t.Run(name, func(t *testing.T) {
			assert.Contains(t, prompt, `"node": {"_eq": "web01"}`)
			assert.Contains(t, prompt, "For errors filter `level`")
			assert.NotContains(t, prompt, `{"_eq": "checkout"}`, "no Kubernetes workload examples")
			assert.NotContains(t, prompt, "<WORKLOAD_FIELD>")
		})
	}
}

// Every other provider gets what it got before.
func TestLogQueryExamplesSelection(t *testing.T) {
	ops := []string{"_eq", "_ilike"}
	assert.Equal(t, canonicalProviderQueryExamples("orion"), logQueryExamples("Orion", true, ops))
	assert.Equal(t, canonicalQueryExamples(ops), logQueryExamples("loki", true, ops))
	assert.Equal(t, providerSpecificQueryExamples("loki"), logQueryExamples("loki", false, ops))
	assert.Equal(t, canonicalQueryExamples(ops), logQueryExamples("openobserve", false, ops))
}

// The Orion examples must be answers the Orion source accepts
// (api-server/services/observability/orion_logs.go): canonical names it serves, at
// most 1000 lines, at most 24h across every machine and 7d filtered to machines,
// and a message search over 6h only with a node, ip or level filter. An example that
// breaks these teaches the model a query that is refused.
func TestOrionLogQueryExamplesKeepTheSourceLimits(t *testing.T) {
	served := map[string]bool{"node": true, "ip": true, "level": true, "severity": true, "message": true, "timestamp": true, "node_id": true, "log_type": true}
	examples := canonicalProviderQueryExamples("orion")
	require.NotEmpty(t, examples)
	for _, ex := range examples {
		t.Run(ex.Question, func(t *testing.T) {
			var q struct {
				Where     map[string]any `json:"where"`
				TimeRange string         `json:"time_range"`
				Limit     int            `json:"limit"`
			}
			require.NoError(t, json.Unmarshal([]byte(ex.Answer), &q))
			for field := range q.Where {
				assert.True(t, served[field], "%q is not a field Orion serves", field)
			}
			assert.LessOrEqual(t, q.Limit, 1000)

			window := orionTestRange(t, q.TimeRange)
			byMachine := q.Where["node"] != nil || q.Where["ip"] != nil || q.Where["node_id"] != nil
			assert.LessOrEqual(t, window, 7*24*time.Hour)
			if !byMachine {
				assert.LessOrEqual(t, window, 24*time.Hour, "across every machine")
			}
			if q.Where["message"] != nil && !byMachine && q.Where["level"] == nil {
				assert.LessOrEqual(t, window, 6*time.Hour, "a message search needs a node or level filter")
			}
		})
	}
}

func orionTestRange(t *testing.T, r string) time.Duration {
	t.Helper()
	if days, ok := strings.CutSuffix(r, "d"); ok {
		n, err := strconv.Atoi(days)
		require.NoError(t, err, r)
		return time.Duration(n) * 24 * time.Hour
	}
	d, err := time.ParseDuration(r)
	require.NoError(t, err, r)
	return d
}

package observability

import (
	"encoding/json"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/relay"
)

// patchChronosphereInstantAgent answers relay.Execute with results packed the way
// prometheus_queries_enricher packs them, and returns the params the agent was sent.
func patchChronosphereInstantAgent(t *testing.T, results map[string]any) *map[string]any {
	t.Helper()
	inner, err := json.Marshal(results)
	require.NoError(t, err)
	evidence, err := json.Marshal([]map[string]any{{"data": string(inner)}})
	require.NoError(t, err)
	reply := map[string]any{"data": map[string]any{
		"success":  true,
		"findings": []any{map[string]any{"evidence": []any{map[string]any{"data": string(evidence)}}}},
	}}
	sent := &map[string]any{}
	patches := gomonkey.ApplyFunc(relay.Execute, func(req relay.RelayExecuteRequest) (map[string]any, error) {
		*sent = req.Body.ActionParams
		return reply, nil
	})
	t.Cleanup(patches.Reset)
	return sent
}

func TestChronosphereFetchMetricsQuery_InstantFieldReachesTheAgent(t *testing.T) {
	for name, tc := range map[string]struct {
		req  FetchMetricsRequest
		want bool
	}{
		"field set":        {FetchMetricsRequest{Instant: true}, true},
		"field unset":      {FetchMetricsRequest{}, false},
		"request map set":  {FetchMetricsRequest{Request: map[string]any{"instant": true}}, true},
		"request map wins": {FetchMetricsRequest{Instant: true, Request: map[string]any{"instant": false}}, false},
	} {
		t.Run(name, func(t *testing.T) {
			sent := patchChronosphereInstantAgent(t, map[string]any{"cpu": []any{}})
			tc.req.AccountId = "acct"
			tc.req.Queries = map[string]string{"cpu": "up"}

			_, err := (&ChronosphereMetricSource{}).FetchMetricsQuery(mockRequestContext(), tc.req)
			require.NoError(t, err)
			assert.Equal(t, tc.want, (*sent)["instant"])
		})
	}
}

// Both shapes are live: current agents send the bare array, earlier ones the envelope.
func TestChronosphereFetchMetricsQuery_InstantAnswerKeepsItsKey(t *testing.T) {
	bare := []any{map[string]any{
		"metric": map[string]any{"pod": "pod-a"},
		"value":  []any{1700000000.0, "1.5"},
	}}
	wrapped := map[string]any{
		"result_type": "vector",
		"vector_result": []any{map[string]any{
			"metric": map[string]any{"pod": "pod-a"},
			"value":  map[string]any{"timestamp": 1700000000.0, "value": "1.5"},
		}},
	}
	for name, answer := range map[string]any{"bare array": bare, "vector envelope": wrapped} {
		t.Run(name, func(t *testing.T) {
			patchChronosphereInstantAgent(t, map[string]any{"cpu": answer})

			out, err := (&ChronosphereMetricSource{}).FetchMetricsQuery(mockRequestContext(), FetchMetricsRequest{
				AccountId: "acct",
				Queries:   map[string]string{"cpu": "up"},
				Instant:   true,
			})
			require.NoError(t, err)
			require.Len(t, out.Results, 1, "a healthy instant answer must not lose its key")
			got := out.Results[0]
			assert.Equal(t, "cpu", got.QueryKey)
			assert.Equal(t, "up", got.Query)
			require.Len(t, got.Payload, 1)
			assert.Equal(t, map[string]string{"pod": "pod-a"}, got.Payload[0].Metric)
			assert.Equal(t, []int64{1700000000}, got.Payload[0].Timestamps)
			assert.Equal(t, []float64{1.5}, got.Payload[0].Values)
		})
	}
}

// The agent passes data.result through, so a scalar arrives as [ts, "v"]: an array whose
// entries are not series.
func TestChronosphereFetchMetricsQuery_InstantScalarDoesNotPanic(t *testing.T) {
	patchChronosphereInstantAgent(t, map[string]any{"one": []any{1700000000.0, "1"}})

	var out OutputMetricQuery
	var err error
	require.NotPanics(t, func() {
		out, err = (&ChronosphereMetricSource{}).FetchMetricsQuery(mockRequestContext(), FetchMetricsRequest{
			AccountId: "acct",
			Queries:   map[string]string{"one": "scalar(up)"},
			Instant:   true,
		})
	})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	assert.Equal(t, "one", out.Results[0].QueryKey)
	assert.Empty(t, out.Results[0].Payload)
}

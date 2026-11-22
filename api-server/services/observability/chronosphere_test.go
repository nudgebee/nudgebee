package observability

import (
	"encoding/json"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/relay"
	"nudgebee/services/security"
)

// TestCombineChronosphereResponses_MultiResponse exercises the multi-response
// combine path, which previously panicked on a chained, unchecked type
// assertion (agentData.(map[string]any)["data"]) when a response's "data"
// field was not a map.
func TestCombineChronosphereResponses_MultiResponse(t *testing.T) {
	c := &ChronosphereTraceSource{}

	t.Run("non-map data field does not panic and is skipped", func(t *testing.T) {
		responses := []map[string]any{
			{"data": "not-a-map"}, // previously panicked here
			{"data": map[string]any{"data": map[string]any{"traces": []any{"t1", "t2"}}}},
		}
		var got map[string]any
		assert.NotPanics(t, func() {
			got = c.combineChronosphereResponses(responses)
		})
		traces, ok := got["traces"].([]any)
		assert.True(t, ok)
		// only the well-formed response contributes traces
		assert.Equal(t, []any{"t1", "t2"}, traces)
	})

	t.Run("nil and missing-data responses are skipped", func(t *testing.T) {
		responses := []map[string]any{
			nil,
			{"other": "x"}, // no "data" key
			{"data": map[string]any{"data": map[string]any{"traces": []any{"only"}}}},
		}
		var got map[string]any
		assert.NotPanics(t, func() {
			got = c.combineChronosphereResponses(responses)
		})
		assert.Equal(t, []any{"only"}, got["traces"])
	})

	t.Run("combines traces across well-formed responses", func(t *testing.T) {
		responses := []map[string]any{
			{"data": map[string]any{"data": map[string]any{"traces": []any{"a"}}}},
			{"data": map[string]any{"data": map[string]any{"traces": []any{"b", "c"}}}},
		}
		got := c.combineChronosphereResponses(responses)
		assert.ElementsMatch(t, []any{"a", "b", "c"}, got["traces"].([]any))
	})
}

func TestCombineChronosphereResponses_Empty(t *testing.T) {
	c := &ChronosphereTraceSource{}
	got := c.combineChronosphereResponses([]map[string]any{})
	assert.Equal(t, map[string]any{"traces": []any{}}, got)
}

// TestChronosphereTraceLabelMapping_ExposesVocabulary guards the Phase-2 §0 change:
// both Chronosphere trace sources must expose the field vocabulary (via GetLabelMapping)
// so the integration-agnostic (v2) trace agent advertises Chronosphere's real fields
// through provider capabilities instead of falling back to the generic schema.
func TestChronosphereTraceLabelMapping_ExposesVocabulary(t *testing.T) {
	want := []string{
		"service_name", "trace_id", "span_id", "component", "controller",
		"controller.action", "deployment.environment", "k8s_cluster",
		"http.host", "http.method", "http.status_code", "http.url",
		"request.format", "process.command",
	}
	for _, m := range []map[string]string{
		(&ChronosphereTraceSource{}).GetLabelMapping(),
		(&ChronosphereTraceSaasSource{}).GetLabelMapping(),
	} {
		assert.NotEmpty(t, m, "chronosphere trace label mapping must not be empty")
		for _, k := range want {
			assert.Contains(t, m, k, "label mapping must expose %q", k)
		}
	}
}

// chronosphereAgentReply wraps per-key results the way prometheus_queries_enricher does:
// a JSON string of {key: result}, inside a JSON string of [{data}], inside the first
// finding's first evidence.
func chronosphereAgentReply(t *testing.T, results map[string]any) map[string]any {
	t.Helper()
	inner, err := json.Marshal(results)
	require.NoError(t, err)
	evidence, err := json.Marshal([]map[string]any{{"data": string(inner)}})
	require.NoError(t, err)
	return map[string]any{"data": map[string]any{
		"success":  true,
		"findings": []any{map[string]any{"evidence": []any{map[string]any{"data": string(evidence)}}}},
	}}
}

func patchChronosphereAgent(t *testing.T, results map[string]any) {
	t.Helper()
	reply := chronosphereAgentReply(t, results)
	patches := gomonkey.ApplyFunc(relay.Execute, func(relay.RelayExecuteRequest) (map[string]any, error) {
		return reply, nil
	})
	t.Cleanup(patches.Reset)
}

func chronosphereMatrix(pod string) map[string]any {
	return map[string]any{
		"result_type": "matrix",
		"series_list_result": []any{map[string]any{
			"metric":     map[string]any{"pod": pod},
			"timestamps": []any{1700000000.0, 1700000060.0},
			"values":     []any{"1.5", "2.5"},
		}},
	}
}

func chronosphereResultsByKey(t *testing.T, results []QueryResult) map[string]QueryResult {
	t.Helper()
	byKey := make(map[string]QueryResult, len(results))
	for _, r := range results {
		_, dup := byKey[r.QueryKey]
		require.False(t, dup, "key %s came back twice", r.QueryKey)
		byKey[r.QueryKey] = r
	}
	return byKey
}

func TestChronosphereFetchMetricsQuery_BackendFailureIsReportedOnTheKey(t *testing.T) {
	patchChronosphereAgent(t, map[string]any{
		"healthy": chronosphereMatrix("pod-a"),
		"failed":  map[string]any{"result_type": "error", "string_result": "upstream connect error"},
	})

	out, err := (&ChronosphereMetricSource{}).FetchMetricsQuery(mockRequestContext(), FetchMetricsRequest{
		AccountId: "acct",
		Queries:   map[string]string{"healthy": "up", "failed": "down"},
	})
	require.NoError(t, err)
	require.Len(t, out.Results, 2)
	byKey := chronosphereResultsByKey(t, out.Results)

	failed := byKey["failed"]
	require.NotNil(t, failed.Error, "a backend failure must not read as a key with no series")
	assert.Equal(t, "upstream connect error", *failed.Error)
	assert.Equal(t, "down", failed.Query, "the query is what lets a reader retry it")
	assert.Empty(t, failed.Payload)

	healthy := byKey["healthy"]
	assert.Nil(t, healthy.Error, "one key failing must not cost the other its answer")
	require.Len(t, healthy.Payload, 1)
	assert.Equal(t, []float64{1.5, 2.5}, healthy.Payload[0].Values)
}

// Callers read `Error != nil && *Error != ""`, so a failure with no message would pass
// for a healthy empty key.
func TestChronosphereFetchMetricsQuery_FailureWithNoMessageStillFails(t *testing.T) {
	for name, envelope := range map[string]map[string]any{
		"missing":   {"result_type": "error"},
		"empty":     {"result_type": "error", "string_result": ""},
		"not text":  {"result_type": "error", "string_result": 503.0},
		"null text": {"result_type": "error", "string_result": nil},
	} {
		t.Run(name, func(t *testing.T) {
			patchChronosphereAgent(t, map[string]any{"failed": envelope})

			out, err := (&ChronosphereMetricSource{}).FetchMetricsQuery(mockRequestContext(), FetchMetricsRequest{
				AccountId: "acct",
				Queries:   map[string]string{"failed": "down"},
			})
			require.NoError(t, err)
			require.Len(t, out.Results, 1)
			require.NotNil(t, out.Results[0].Error)
			assert.NotEmpty(t, *out.Results[0].Error)
		})
	}
}

// The path every utilisation caller takes. completeUtilisationResults re-adds a dropped
// key empty, with no Error and no Note, so a dropped failure and a quiet workload were the
// same answer here.
func TestChronosphereUtilisation_BackendFailureIsNotAQuietWorkload(t *testing.T) {
	const key = "network_receive_packet"
	patchChronosphereAgent(t, map[string]any{
		key: map[string]any{"result_type": "error", "string_result": "upstream connect error"},
	})

	origProvider, origSource := utilisationProviderForAccount, metricsSourceForAccount
	utilisationProviderForAccount = func(*security.RequestContext, string, string, string, string) (string, string, error) {
		return "chronosphere", "agent", nil
	}
	metricsSourceForAccount = func(*security.RequestContext, string, string, string) (MetricSource, error) {
		return &ChronosphereMetricSource{}, nil
	}
	t.Cleanup(func() { utilisationProviderForAccount, metricsSourceForAccount = origProvider, origSource })

	out, err := FetchMetricUtilisation(mockRequestContext(), GetUtilisationTrendRequest{
		AccountId: "acct",
		StartTime: 1700000000000,
		EndTime:   1700003600000,
		Request: map[string]any{
			"workload_namespace": "ns",
			"workload_name":      "wl",
			"kind":               "deployment",
			"metrics":            []any{key},
		},
	})
	require.NoError(t, err)
	require.Len(t, out.Results, 1)

	got := out.Results[0]
	assert.Equal(t, key, got.QueryKey)
	require.NotNil(t, got.Error)
	assert.Equal(t, "upstream connect error", *got.Error)
	assert.Contains(t, got.Note, "upstream connect error")
	assert.NotEmpty(t, got.Query)
	assert.Empty(t, got.Payload)
}

// requestOptions adds the token to its own copy: a nil map works, and the caller's
// map never carries the token afterwards.
func TestChronosphereRequestOptions_CopiesHeaders(t *testing.T) {
	cfg := ChronosphereConfig{Token: "tok"}
	opts, err := cfg.requestOptions(nil)
	require.NoError(t, err)
	assert.Len(t, opts, 1)

	headers := map[string]string{"Content-Type": "application/json"}
	_, err = cfg.requestOptions(headers)
	require.NoError(t, err)
	assert.NotContains(t, headers, "Authorization")
}

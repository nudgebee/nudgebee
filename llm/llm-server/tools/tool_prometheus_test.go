package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"nudgebee/llm/security"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools/core"
	"nudgebee/llm/workspace"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// sanitizeFloats
// ---------------------------------------------------------------------------

func TestSanitizeFloats_Float64(t *testing.T) {
	assert.Equal(t, float64(0), sanitizeFloats(math.Inf(1)))
	assert.Equal(t, float64(0), sanitizeFloats(math.Inf(-1)))
	assert.Equal(t, float64(0), sanitizeFloats(math.NaN()))
	assert.Equal(t, 3.14, sanitizeFloats(3.14))
	assert.Equal(t, float64(0), sanitizeFloats(float64(0)))
}

func TestSanitizeFloats_Slice(t *testing.T) {
	input := []any{math.Inf(1), 1.0, math.NaN(), "keep"}
	sanitizeFloats(input)
	assert.Equal(t, float64(0), input[0])
	assert.Equal(t, 1.0, input[1])
	assert.Equal(t, float64(0), input[2])
	assert.Equal(t, "keep", input[3])
}

func TestSanitizeFloats_Map(t *testing.T) {
	input := map[string]any{
		"inf":    math.Inf(1),
		"neginf": math.Inf(-1),
		"nan":    math.NaN(),
		"normal": 42.0,
		"str":    "hello",
	}
	sanitizeFloats(input)
	assert.Equal(t, float64(0), input["inf"])
	assert.Equal(t, float64(0), input["neginf"])
	assert.Equal(t, float64(0), input["nan"])
	assert.Equal(t, 42.0, input["normal"])
	assert.Equal(t, "hello", input["str"])
}

func TestSanitizeFloats_Float64Slice(t *testing.T) {
	input := []float64{math.Inf(1), math.NaN(), 5.5, math.Inf(-1), 0}
	sanitizeFloats(input)
	assert.Equal(t, []float64{0, 0, 5.5, 0, 0}, input)
}

func TestSanitizeFloats_NestedStructure(t *testing.T) {
	input := map[string]any{
		"series": []any{
			map[string]any{
				"metric": map[string]any{"name": "cpu"},
				"values": []any{math.Inf(1), 2.5, math.NaN()},
			},
		},
		"scalar": math.Inf(-1),
	}
	sanitizeFloats(input)

	series := input["series"].([]any)
	s0 := series[0].(map[string]any)
	vals := s0["values"].([]any)
	assert.Equal(t, float64(0), vals[0])
	assert.Equal(t, 2.5, vals[1])
	assert.Equal(t, float64(0), vals[2])
	assert.Equal(t, float64(0), input["scalar"])
	// nested map string should be untouched
	assert.Equal(t, "cpu", s0["metric"].(map[string]any)["name"])
}

func TestSanitizeFloats_MarshalableAfter(t *testing.T) {
	// Verify the whole point: JSON marshal succeeds after sanitization
	input := map[string]any{
		"a": math.Inf(1),
		"b": []any{math.NaN(), math.Inf(-1)},
	}
	sanitizeFloats(input)
	data, err := json.Marshal(input)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"a":0`)
}

// ---------------------------------------------------------------------------
// extractPromQLFromCommand — the double-serialization guard
// ---------------------------------------------------------------------------

// TestExtractPromQL_ExactErrorPayload reproduces the production 422 error.
// The LLM generated: {"query": "container_memory_working_set_bytes", "range": "1h"}
// as the command string, which Prometheus cannot parse.
func TestExtractPromQL_ExactErrorPayload(t *testing.T) {
	// This is the exact payload that caused the 422 in production.
	command := `{"query": "container_memory_working_set_bytes", "range": "1h"}`
	args := map[string]any{}

	promql, newArgs := extractPromQLFromCommand(command, args)

	assert.Equal(t, "container_memory_working_set_bytes", promql,
		"should extract raw PromQL from JSON-wrapped command")
	assert.Equal(t, "1h", newArgs["range"],
		"should preserve 'range' in arguments")
}

// TestExtractPromQL_WithoutFix_WouldSendJSONToPrometheus shows what happens
// if we skip the guard: the raw JSON becomes the PromQL query.
func TestExtractPromQL_WithoutFix_WouldSendJSONToPrometheus(t *testing.T) {
	command := `{"query": "container_memory_working_set_bytes", "range": "1h"}`

	// Simulate the old code path: no extraction, just backslash/backtick strip.
	queryWithoutFix := command
	queryWithoutFix = strings.ReplaceAll(queryWithoutFix, "\\", "")
	queryWithoutFix = strings.ReplaceAll(queryWithoutFix, "`", "")

	// The unfixed query is still JSON — Prometheus would choke on this.
	assert.True(t, strings.HasPrefix(strings.TrimSpace(queryWithoutFix), "{"),
		"without the fix the query is still a JSON blob")
	assert.Contains(t, queryWithoutFix, `"query"`,
		"without the fix Prometheus sees '\"query\"' instead of a metric name")

	// Now apply the fix.
	promql, _ := extractPromQLFromCommand(command, nil)
	queryWithFix := strings.ReplaceAll(promql, "\\", "")
	queryWithFix = strings.ReplaceAll(queryWithFix, "`", "")

	assert.Equal(t, "container_memory_working_set_bytes", queryWithFix,
		"with the fix Prometheus gets a clean PromQL expression")
}

func TestExtractPromQL_CommandKeyVariant(t *testing.T) {
	// Some LLM outputs use "command" instead of "query" inside the JSON.
	command := `{"command": "rate(http_requests_total[5m])", "start_time": "2024-01-01T00:00:00Z"}`
	args := map[string]any{"end_time": "2024-01-02T00:00:00Z"}

	promql, newArgs := extractPromQLFromCommand(command, args)

	assert.Equal(t, "rate(http_requests_total[5m])", promql)
	assert.Equal(t, "2024-01-01T00:00:00Z", newArgs["start_time"],
		"start_time from JSON should be merged into arguments")
	assert.Equal(t, "2024-01-02T00:00:00Z", newArgs["end_time"],
		"existing args should not be overwritten")
}

func TestExtractPromQL_RawPromQL_Passthrough(t *testing.T) {
	// Normal case: LLM sends a proper PromQL string, not JSON.
	command := "sum(rate(container_cpu_usage_seconds_total[5m])) by (pod)"
	args := map[string]any{"range": "2h"}

	promql, newArgs := extractPromQLFromCommand(command, args)

	assert.Equal(t, command, promql,
		"raw PromQL should be returned unchanged")
	assert.Equal(t, "2h", newArgs["range"],
		"existing arguments should be untouched")
}

func TestExtractPromQL_InvalidJSON_Passthrough(t *testing.T) {
	// Malformed JSON should not panic, just pass through.
	command := `{"query": "container_memory`
	args := map[string]any{}

	promql, newArgs := extractPromQLFromCommand(command, args)

	assert.Equal(t, command, promql,
		"malformed JSON should be returned as-is")
	assert.Empty(t, newArgs)
}

func TestExtractPromQL_NestedQueryObject_NoExtraction(t *testing.T) {
	// If "query" is not a string (e.g. nested object), don't extract.
	command := `{"query": {"metric": "cpu"}, "range": "1h"}`
	args := map[string]any{}

	promql, _ := extractPromQLFromCommand(command, args)

	assert.Equal(t, command, promql,
		"non-string query value should cause passthrough")
}

func TestExtractPromQL_NilArguments(t *testing.T) {
	command := `{"query": "up", "range": "30m"}`

	promql, newArgs := extractPromQLFromCommand(command, nil)

	assert.Equal(t, "up", promql)
	assert.NotNil(t, newArgs, "nil arguments should be initialized")
	assert.Equal(t, "30m", newArgs["range"])
}

func TestExtractPromQL_ExistingArgsNotOverwritten(t *testing.T) {
	command := `{"query": "up", "range": "30m", "start_time": "from-json"}`
	args := map[string]any{"range": "2h"}

	promql, newArgs := extractPromQLFromCommand(command, args)

	assert.Equal(t, "up", promql)
	assert.Equal(t, "2h", newArgs["range"],
		"pre-existing 'range' in args should NOT be overwritten by JSON value")
	assert.Equal(t, "from-json", newArgs["start_time"],
		"new keys from JSON should be added")
}

func TestExtractPromQL_EscapedJSONFromDoubleSerialization(t *testing.T) {
	// Simulates the exact double-serialization: executor_planner marshals
	// a map back to JSON string, then Call() receives it as input.Command.
	inner := map[string]any{
		"query": "container_memory_working_set_bytes",
		"range": "1h",
	}
	commandBytes, err := json.Marshal(inner)
	require.NoError(t, err)
	command := string(commandBytes) // `{"query":"container_memory_working_set_bytes","range":"1h"}`

	promql, newArgs := extractPromQLFromCommand(command, nil)

	assert.Equal(t, "container_memory_working_set_bytes", promql)
	assert.Equal(t, "1h", newArgs["range"])
}

func TestExtractPromQL_SemicolonSeparatedQueries_Passthrough(t *testing.T) {
	// Multiple queries separated by semicolon — not JSON.
	command := "container_cpu_usage_seconds_total;container_memory_working_set_bytes"

	promql, _ := extractPromQLFromCommand(command, nil)

	assert.Equal(t, command, promql,
		"semicolon-separated queries should pass through unchanged")
}

// TestValidatePromQLSyntax_UnexpectedIdentifierHint pins the tightened hint
// added 2026-07-02. Previously the `unexpected identifier` branch said
// "Check metric name spelling" — misleading because the dominant real cause
// (32 of 62 prometheus errors in the 7d sweep on a single account) was the
// model sending natural-language text ("the CPU utilization", "is memory
// pressure high?", "workloads with restarts"), not a misspelled metric.
// The tightened hint leads with the PromQL-vs-natural-language framing.
func TestValidatePromQLSyntax_UnexpectedIdentifierHint(t *testing.T) {
	// Natural-language input — the case the pre-fix hint mis-steered on.
	got := validatePromQLSyntax("the CPU utilization")
	assert.NotEmpty(t, got, "invalid PromQL must return a structured error")
	assert.Contains(t, got, "PromQL, not natural language",
		"hint must call out the dominant natural-language misuse pattern directly")
	assert.Contains(t, got, "metrics_list",
		"hint must point at metrics_list as the discovery path")
	// The old "check metric name spelling" framing is preserved as a fallback,
	// so real misspellings still get diagnosed.
	assert.Contains(t, got, "check metric name spelling",
		"real-misspelling framing must still surface as the secondary hint")
}

// TestValidatePromQLSyntax_ValidQueryReturnsEmpty locks the contract that a
// syntactically-valid PromQL query produces no error (empty string).
func TestValidatePromQLSyntax_ValidQueryReturnsEmpty(t *testing.T) {
	assert.Empty(t, validatePromQLSyntax(`kube_pod_container_status_restarts_total{namespace="default"}`))
	assert.Empty(t, validatePromQLSyntax(`rate(container_cpu_usage_seconds_total[5m])`))
	assert.Empty(t, validatePromQLSyntax("")) // empty is passthrough, not error
}

// ---------------------------------------------------------------------------
// metrics_label_values
// ---------------------------------------------------------------------------

// label_values() is a Grafana template-variable function, not PromQL. Observed in
// prod: the agent needed a label's values, reached for the Grafana idiom, and got
// back a generic "unknown PromQL function" list that named no way to get them —
// so it guessed another label name instead and the run ended in "no data".
func TestValidatePromQLSyntax_LabelValuesPointsAtLabelValuesTool(t *testing.T) {
	got := validatePromQLSyntax("label_values(node_cpu_seconds_total, instance)")
	require.NotEmpty(t, got, "label_values() is not PromQL and must produce an error")
	assert.Contains(t, got, ToolMetricsLabelValues,
		"hint must name the tool that actually returns label values")
	assert.Contains(t, got, "Grafana",
		"hint must explain why label_values() can never parse here")
	assert.NotContains(t, got, "histogram_quantile()",
		"must not fall through to the generic unknown-function list, which names no recovery path")
}

// The generic unknown-function hint must survive for every other bad function —
// the label_values branch is a narrow carve-out, not a replacement.
func TestValidatePromQLSyntax_OtherUnknownFunctionKeepsGenericHint(t *testing.T) {
	got := validatePromQLSyntax("bogus_function(node_cpu_seconds_total)")
	require.NotEmpty(t, got)
	assert.Contains(t, got, "histogram_quantile()", "generic unknown-function hint must still apply")
	assert.NotContains(t, got, ToolMetricsLabelValues,
		"unrelated unknown functions must not be steered to the label-values tool")
}

func TestFilterAndCapLabelValues_FiltersCaseInsensitivelyAndSorts(t *testing.T) {
	raw := []core.ObservabilityMetricsLabelValue{
		{Value: "10.0.0.2:9100"},
		{Value: "gke-node-b:9100"},
		{Value: ""}, // empty values are dropped, not surfaced as a blank choice
		{Value: "GKE-node-a:9100"},
	}

	values, _, matched, truncated := filterAndCapLabelValues(raw, "gke-NODE")

	assert.Equal(t, []string{"GKE-node-a:9100", "gke-node-b:9100"}, values)
	assert.Equal(t, 2, matched)
	assert.False(t, truncated)
}

func TestFilterAndCapLabelValues_NoFilterKeepsAllNonEmpty(t *testing.T) {
	raw := []core.ObservabilityMetricsLabelValue{{Value: "b"}, {Value: ""}, {Value: "a"}}

	values, _, matched, truncated := filterAndCapLabelValues(raw, "")

	assert.Equal(t, []string{"a", "b"}, values)
	assert.Equal(t, 2, matched)
	assert.False(t, truncated)
}

// The pre-cap count is what tells the agent its filter was too broad, so it must
// report the true match count rather than the length of the truncated slice.
func TestFilterAndCapLabelValues_ReportsPreCapCountWhenTruncated(t *testing.T) {
	raw := make([]core.ObservabilityMetricsLabelValue, 0, maxPrometheusLabelValuesInResponse+50)
	for i := 0; i < maxPrometheusLabelValuesInResponse+50; i++ {
		raw = append(raw, core.ObservabilityMetricsLabelValue{Value: fmt.Sprintf("pod-%04d", i)})
	}

	values, _, matched, truncated := filterAndCapLabelValues(raw, "")

	assert.Len(t, values, maxPrometheusLabelValuesInResponse)
	assert.Equal(t, maxPrometheusLabelValuesInResponse+50, matched, "matched must be the pre-cap total")
	assert.True(t, truncated)
}

func TestFilterAndCapLabelValues_NoMatchesReturnsZero(t *testing.T) {
	raw := []core.ObservabilityMetricsLabelValue{{Value: "10.0.0.2:9100"}}

	values, _, matched, truncated := filterAndCapLabelValues(raw, "nonexistent")

	assert.Empty(t, values)
	assert.Equal(t, 0, matched)
	assert.False(t, truncated)
}

// A delimited string key would make (filter "a:b", metric "c") and (filter "a",
// metric "b:c") the same cache entry, so one lookup would be served the other's
// values. Colons are not hypothetical here: Prometheus recording-rule metric
// names contain them (cluster:node_cpu:ratio) and the filter is free-form.
func TestLabelValuesCacheKey_ColonsDoNotCollide(t *testing.T) {
	base := labelValuesCacheKey{accountId: "acct", provider: "prometheus", label: "instance"}

	first := base
	first.filter, first.metric = "a:b", "c"
	second := base
	second.filter, second.metric = "a", "b:c"

	assert.NotEqual(t, first, second, "colon placement must remain distinguishable")

	// Struct keys are comparable, so sync.Map treats them as distinct entries.
	var cache sync.Map
	cache.Store(first, "first")
	cache.Store(second, "second")
	got, ok := cache.Load(first)
	require.True(t, ok)
	assert.Equal(t, "first", got, "second Store must not overwrite the first")
}

// Label-value results live in their own cache, so a metrics_list entry can never
// be read back as a label-value entry (or vice versa) even for a coincident key.
func TestLabelValuesCache_IsSeparateFromMetricsListCache(t *testing.T) {
	key := labelValuesCacheKey{accountId: "acct", provider: "prometheus", label: "instance"}
	metricsLabelValuesCache.Store(key, metricsListCacheEntry{
		response: core.NBToolResponse{Data: "label-values"},
		expiry:   time.Now().Add(time.Minute),
	})
	t.Cleanup(func() { metricsLabelValuesCache.Delete(key) })

	_, found := metricsListCache.Load(key)
	assert.False(t, found, "label-value entries must not land in the metrics_list cache")
}

// A missing label must be a self-explanatory error rather than a backend call,
// and it must name the tool that lists valid label names.
func TestListMetricsLabelValuesTool_RequiresLabel(t *testing.T) {
	tool := ListMetricsLabelValuesTool{Provider: "prometheus"}

	resp, err := tool.Call(core.NbToolContext{}, core.NBToolCallRequest{})

	require.NoError(t, err, "a missing argument is a recoverable LLM mistake, not a tool failure")
	assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
	assert.Contains(t, resp.Data, ToolMetricsLabelsList,
		"error must point at the tool that lists label names")
	assert.True(t, resp.IsBadInput, "a missing label is the caller's mistake, not the tool failing")
}

// A label that looks like query-string syntax is the caller's mistake: it must
// be flagged so it stays out of the tool-failure alert.
func TestListMetricsLabelValuesTool_MalformedLabelIsBadInput(t *testing.T) {
	tool := ListMetricsLabelValuesTool{Provider: "prometheus"}

	resp, err := tool.Call(core.NbToolContext{}, core.NBToolCallRequest{
		Arguments: map[string]any{"label": "kubernetes.pod.name&filter=api"},
	})

	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
	assert.True(t, resp.IsBadInput)
}

func TestListMetricsLabelValuesTool_SchemaContract(t *testing.T) {
	tool := ListMetricsLabelValuesTool{Provider: "prometheus"}

	assert.Equal(t, ToolMetricsLabelValues, tool.Name())
	schema := tool.InputSchema()
	assert.Equal(t, []string{"label"}, schema.Required)
	for _, key := range []string{"label", "filter", "metric", "match", "start_time", "end_time"} {
		assert.Contains(t, schema.Properties, key)
	}
	// The discovery the agent used to do through /api/v1/series must be named here.
	assert.Contains(t, tool.Description(), `{"label": "__name__", "match": ["namespace=demo"]}`)
	// metrics_labels_list returns names; this tool is the only source of values.
	// The descriptions must not blur that, or the planner picks the wrong one.
	assert.Contains(t, tool.Description(), "VALUES")
	assert.Contains(t, ListMetricsLabelsTool{}.Description(), "labels")
}

func TestParseLabelMatchers(t *testing.T) {
	got, err := parseLabelMatchers([]string{"namespace=demo", `pod=~"checkout-.*"`, "container!=POD", "msg=a!=b", " "})
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{
		{"label": "namespace", "operator": "_eq", "value": "demo"},
		{"label": "pod", "operator": "_regex", "value": "checkout-.*"},
		{"label": "container", "operator": "_neq", "value": "POD"},
		{"label": "msg", "operator": "_eq", "value": "a!=b"},
	}, got)

	// The shapes a model reaches for when it is thinking in raw PromQL. Each must come
	// back as an error that says how to pass it, not reach the backend as a bad matcher.
	for _, bad := range []string{`{namespace="demo"}`, `namespace="demo",pod="x"`, "namespace", "=demo", "namespace="} {
		_, err := parseLabelMatchers([]string{bad})
		assert.Error(t, err, bad)
	}
}

func TestListMetricsLabelValuesTool_BadMatchOrWindowIsBadInput(t *testing.T) {
	tool := ListMetricsLabelValuesTool{Provider: "prometheus"}
	for _, args := range []map[string]any{
		{"label": "__name__", "match": []any{`{namespace="demo"}`}},
		{"label": "__name__", "match": "namespace=demo", "start_time": "an hour ago"},
		{"label": "__name__", "start_time": "2026-11-03T11:00:00Z", "end_time": "2026-11-03T10:00:00Z"},
	} {
		resp, err := tool.Call(core.NbToolContext{}, core.NBToolCallRequest{Arguments: args})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusError, resp.Status, args)
		assert.True(t, resp.IsBadInput, args)
	}
}

// stubLabelValues stands in for the label-values backend and records each request.
func stubLabelValues(t *testing.T, answer func(req map[string]any) (core.ObservabilityMetricsLabelValuesResponse, error)) *[]map[string]any {
	t.Helper()
	var reqs []map[string]any
	orig := listMetricsLabelValues
	listMetricsLabelValues = func(_ security.RequestContext, _, _, _ string, request ...map[string]any) (core.ObservabilityMetricsLabelValuesResponse, error) {
		reqs = append(reqs, request[0])
		return answer(request[0])
	}
	t.Cleanup(func() { listMetricsLabelValues = orig })
	return &reqs
}

func callLabelValues(t *testing.T, tool ListMetricsLabelValuesTool, args map[string]any) map[string]any {
	t.Helper()
	t.Cleanup(func() {
		metricsLabelValuesCache.Range(func(k, _ any) bool { metricsLabelValuesCache.Delete(k); return true })
	})
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "a"}
	resp, err := tool.Call(ctx, core.NBToolCallRequest{Arguments: args})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &out), resp.Data)
	return out
}

func labelValues(values ...string) core.ObservabilityMetricsLabelValuesResponse {
	out := core.ObservabilityMetricsLabelValuesResponse{}
	for _, v := range values {
		out.Values = append(out.Values, core.ObservabilityMetricsLabelValue{Value: v})
	}
	return out
}

// A provider that cannot apply match is not offered it, so the model never
// spends a turn on a refusal.
func TestListMetricsLabelValuesTool_MatchOnlyWhereProviderScopes(t *testing.T) {
	for _, provider := range []string{"prometheus", ""} {
		tool := ListMetricsLabelValuesTool{Provider: provider}
		assert.Contains(t, tool.InputSchema().Properties, "match", provider)
		assert.Contains(t, tool.Description(), `"match"`, provider)
	}
	for _, provider := range []string{"ES", "datadog", "chronosphere"} {
		tool := ListMetricsLabelValuesTool{Provider: provider}
		assert.NotContains(t, tool.InputSchema().Properties, "match", provider)
		assert.NotContains(t, tool.InputSchema().Properties, "start_time", provider)
		assert.NotContains(t, tool.Description(), "match", provider)
	}
}

// match passed anyway on such a provider is answered in the same call: the values,
// marked as not scoped, instead of an error the model has to retry around.
func TestListMetricsLabelValuesTool_UnscopableProviderAnswersUnscoped(t *testing.T) {
	reqs := stubLabelValues(t, func(map[string]any) (core.ObservabilityMetricsLabelValuesResponse, error) {
		return labelValues("api", "web"), nil
	})

	out := callLabelValues(t, ListMetricsLabelValuesTool{Provider: "datadog"}, map[string]any{"label": "service", "match": []any{"namespace=demo"}})

	require.Len(t, *reqs, 1, "one backend call")
	assert.NotContains(t, fmt.Sprint((*reqs)[0]), "label_matchers")
	assert.Equal(t, false, out["scoped"])
	assert.Contains(t, out["note"], "cannot filter by 'match'")
	assert.Equal(t, []any{"api", "web"}, out["values"])
}

// A refusal the tool did not expect (the provider resolved differently than the one
// it was built for) is retried once without matchers, inside the same tool call.
func TestListMetricsLabelValuesTool_RefusalIsRetriedUnscoped(t *testing.T) {
	reqs := stubLabelValues(t, func(req map[string]any) (core.ObservabilityMetricsLabelValuesResponse, error) {
		if params, _ := req["request"].(map[string]any); params["label_matchers"] != nil {
			return core.ObservabilityMetricsLabelValuesResponse{}, errors.New("services: metrics_list_label_values failed with status 500: observability: label_matchers are not supported by this account's metrics provider; list the label's values without them")
		}
		return labelValues("up"), nil
	})

	out := callLabelValues(t, ListMetricsLabelValuesTool{Provider: "prometheus"}, map[string]any{"label": "__name__", "match": []any{"namespace=demo"}})

	require.Len(t, *reqs, 2)
	assert.Equal(t, false, out["scoped"])
	assert.Equal(t, []any{"up"}, out["values"])
}

// A scoped answer carries no "scoped" marker and its matchers reach the backend.
func TestListMetricsLabelValuesTool_ScopedLookupSendsMatchers(t *testing.T) {
	reqs := stubLabelValues(t, func(map[string]any) (core.ObservabilityMetricsLabelValuesResponse, error) {
		return labelValues("http_requests_total"), nil
	})

	out := callLabelValues(t, ListMetricsLabelValuesTool{Provider: "prometheus"}, map[string]any{
		"label": "__name__", "match": []any{"namespace=demo"}, "start_time": "2026-11-03T10:00:00Z", "end_time": "2026-11-03T11:00:00Z",
	})

	require.Len(t, *reqs, 1)
	params, _ := (*reqs)[0]["request"].(map[string]any)
	assert.Equal(t, []map[string]any{{"label": "namespace", "operator": "_eq", "value": "demo"}}, params["label_matchers"])
	assert.Equal(t, time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC).UnixMilli(), (*reqs)[0]["start_time"])
	assert.NotContains(t, out, "scoped")
}

// A list past the cap keeps its inline size and puts everything in a file. In a dev run
// the agent got 100 of 583 metric names and went to VictoriaMetrics over HTTP for the rest.
func TestListMetricsLabelValuesTool_TruncatedListIsSavedToWorkspace(t *testing.T) {
	saved := &esSaveCapture{}
	origWm := wm
	wm = saved
	t.Cleanup(func() { wm = origWm })

	names := make([]string, 0, 150)
	for i := 0; i < 150; i++ {
		names = append(names, fmt.Sprintf("metric_%03d", i))
	}
	reqs := stubLabelValues(t, func(map[string]any) (core.ObservabilityMetricsLabelValuesResponse, error) {
		return labelValues(names...), nil
	})

	tool := ListMetricsLabelValuesTool{Provider: "prometheus"}
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "a", ConversationId: "c"}
	args := map[string]any{"label": "__name__", "match": []any{"namespace=demo"}}
	t.Cleanup(func() {
		metricsLabelValuesCache.Range(func(k, _ any) bool { metricsLabelValuesCache.Delete(k); return true })
	})
	resp, err := tool.Call(ctx, core.NBToolCallRequest{Arguments: args})
	require.NoError(t, err)

	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &out), resp.Data)
	assert.Len(t, out["values"], maxPrometheusLabelValuesInResponse, "the inline cap stays")
	assert.Contains(t, out["note"], saved.path, "the note names the file")
	assert.Equal(t, strings.Join(names, "\n")+"\n", saved.body, "the file has every value")
	require.Len(t, resp.References, 1)
	assert.Equal(t, saved.path, resp.References[0].Url)

	// A file lives in one conversation's workspace, so the next call must not be
	// served a cached response that names it.
	_, err = tool.Call(ctx, core.NBToolCallRequest{Arguments: args})
	require.NoError(t, err)
	assert.Len(t, *reqs, 2)
}

// If the file can't be written the capped list still comes back, with the filter advice.
func TestListMetricsLabelValuesTool_SaveFailureKeepsCappedList(t *testing.T) {
	origWm := wm
	wm = failingSave{WorkspaceManager: origWm}
	t.Cleanup(func() { wm = origWm })

	names := make([]string, 0, 150)
	for i := 0; i < 150; i++ {
		names = append(names, fmt.Sprintf("metric_%03d", i))
	}
	stubLabelValues(t, func(map[string]any) (core.ObservabilityMetricsLabelValuesResponse, error) {
		return labelValues(names...), nil
	})

	out := callLabelValues(t, ListMetricsLabelValuesTool{Provider: "prometheus"}, map[string]any{"label": "__name__"})

	assert.Len(t, out["values"], maxPrometheusLabelValuesInResponse)
	assert.Contains(t, out["note"], "Pass a 'filter'")
	assert.NotContains(t, out["note"], "file_ref")
}

type failingSave struct{ workspace.WorkspaceManager }

func (failingSave) SaveFile(*security.RequestContext, string, string, string, string) error {
	return errors.New("workspace unavailable")
}

func TestLabelValuesCacheKey_MatchAndWindowAreDistinct(t *testing.T) {
	base := labelValuesCacheKey{accountId: "acct", provider: "prometheus", label: "__name__"}
	scoped := base
	scoped.match = "namespace=demo"
	windowed := scoped
	windowed.startTime = "2026-11-03T10:00:00Z"
	assert.NotEqual(t, base, scoped, "a namespace-scoped list must not be served the cluster-wide one")
	assert.NotEqual(t, scoped, windowed)
}

// The empty-result guidance is the agent's only cue at the exact moment it would
// otherwise start guessing label names, so it must route both named-resource
// shapes: workloads to series-match, everything else to label-values.
func TestPrometheusNoDataMessage_RoutesEachDiscoveryShape(t *testing.T) {
	msg := prometheusNoDataMessage(`node_cpu_seconds_total{kubernetes_node="worker-1"}`)

	assert.Contains(t, msg, `node_cpu_seconds_total{kubernetes_node="worker-1"}`,
		"the failing query must be echoed so the agent knows what to change")
	assert.Contains(t, msg, ToolMetricsSeriesMatch, "workload path")
	assert.Contains(t, msg, ToolMetricsLabelValues, "non-workload named-resource path")
	assert.Contains(t, msg, ToolMetricsList, "keyword-discovery path")
	assert.Contains(t, msg, "do NOT guess another label name",
		"must explicitly forbid the observed guess-loop")
}

// TestESNumericFieldTypes_DistinguishMetricsFromDimensions pins the type split that
// replaced the old identity-field guess. For Beats-family indices the metric identity is
// the numeric FIELD PATH — the same path the backend flattens into `__name__` on every
// series — so numeric types are metric candidates and everything else is a dimension.
func TestESNumericFieldTypes_DistinguishMetricsFromDimensions(t *testing.T) {
	for _, ty := range []string{"long", "integer", "double", "float", "scaled_float", "unsigned_long"} {
		assert.True(t, esNumericFieldTypes[ty], "%s is a metric value type", ty)
	}
	// Dimensions and metadata must never be offered as metric names.
	for _, ty := range []string{"keyword", "text", "date", "boolean", "ip", "object", ""} {
		assert.False(t, esNumericFieldTypes[ty], "%s is not a metric value type", ty)
	}
	// An unfamiliar type is treated as a dimension rather than guessed into a metric.
	assert.False(t, esNumericFieldTypes["some_future_type"])
	assert.Equal(t, "name", esMetricNameField, "the OTel metric-name field")
}

// TestMetricsListTool_DescriptionMatchesAcceptedInput guards the input-shape gap: the
// description promised a keyword only, while the implementation also accepts an index
// pattern, and silently ignored the keyword for ES. A caller told one contract and given
// another emits calls that look successful and return nothing (see #33876).
func TestMetricsListTool_DescriptionMatchesAcceptedInput(t *testing.T) {
	desc := MetricsListTool{}.Description()
	assert.Contains(t, desc, "keyword", "keyword form must stay documented")
	assert.Contains(t, desc, "wildcard", "the index-pattern form must be documented too")
	assert.Contains(t, desc, "index pattern")
}

// ---------------------------------------------------------------------------
// metrics_label_values — Elasticsearch argument contract.
//
// Every pre-existing test in this file builds the tool with Provider "prometheus".
// The ES branch had no coverage at all, which is how `metric_name` came to carry a
// metric name into the index position and stay there. Reproduced against dev account
// 25f42d26 on 2026-08-26:
//
//	metric_name = "kubernetes.pod.cpu.usage.nanocores" -> 404 no such index [...]
//	metric_name = "metricbeat-8.19.11"                 -> 200 + pod names
// ---------------------------------------------------------------------------

func TestSanitizeMetricsArg(t *testing.T) {
	// The quoted form is what produced `no such index [\"aws.rds.cpu.total.pct\"]`.
	assert.Equal(t, "aws.rds.cpu.total.pct", sanitizeMetricsArg(`"aws.rds.cpu.total.pct"`))
	assert.Equal(t, "aws.rds.cpu.total.pct", sanitizeMetricsArg("`aws.rds.cpu.total.pct`"))
	assert.Equal(t, "instance", sanitizeMetricsArg(`  'instance'  `))
	assert.Equal(t, "instance", sanitizeMetricsArg(`inst\\ance`))
	assert.Equal(t, "", sanitizeMetricsArg(`  `))
}

func TestValidateLabelArg_RejectsQueryStringSyntax(t *testing.T) {
	// The exact value the planner produced.
	err := validateLabelArg("kubernetes.pod.name&filter=api-preprod")
	require.Error(t, err)
	// The message must name the argument to use, or the agent reformulates the label
	// instead of fixing the call — which is the loop this guards against.
	assert.Contains(t, err.Error(), `"filter"`)
	assert.Contains(t, err.Error(), `"api-preprod"`)
	assert.Contains(t, err.Error(), `"kubernetes.pod.name"`)

	assert.Error(t, validateLabelArg("pod?x=1"))
	assert.Error(t, validateLabelArg("pod name"))

	// Ordinary field names, including dotted ES paths, must pass untouched.
	for _, ok := range []string{
		"instance", "kubernetes.pod.name", "metricset.dimensions.DBInstanceIdentifier",
	} {
		assert.NoError(t, validateLabelArg(ok), "label %q must be accepted", ok)
	}
}

func TestListMetricsLabelValuesTool_RejectsMangledLabel(t *testing.T) {
	tool := ListMetricsLabelValuesTool{Provider: "ES", DefaultIndex: "metricbeat-8.19.11"}
	resp, err := tool.Call(core.NbToolContext{}, core.NBToolCallRequest{
		Arguments: map[string]any{"label": "kubernetes.pod.name&filter=app-dev"},
	})
	require.NoError(t, err)
	// Must fail BEFORE any network call, and must fail loudly: this previously
	// reached Elasticsearch, matched no field and returned `200 []`.
	assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
	assert.Contains(t, resp.Data, `"filter"`)
}

func TestListMetricsLabelValuesTool_DescriptionStatesESIgnoresMetric(t *testing.T) {
	tool := ListMetricsLabelValuesTool{Provider: "ES"}
	// The old text said "providers that support it" without naming any, which is why
	// the planner kept supplying a metric on ES.
	assert.Contains(t, strings.ToLower(tool.Description()), "ignored on elasticsearch",
		"the description must say plainly that ES ignores `metric`")
	assert.Contains(t, strings.ToLower(tool.InputSchema().Properties["metric"].Description),
		"ignored on elasticsearch")
	// And it must not describe a JSON tool in function-call syntax.
	assert.NotContains(t, tool.Description(), `metrics_label_values(label=`)
}

// ---------------------------------------------------------------------------
// ES metric-name discovery.
//
// Reproduced on dev 2026-08-27, account 25f42d26, index pattern `metric*`:
//
//	metrics_list "metric*"  -> container.cpu.usage, container.memory.working_set
//	agent: "no RDS metrics found", zero queries issued
//
// Eight CloudWatch metrics were in that pattern and had been read successfully
// through the same account minutes earlier. Discovery returned on the first
// non-empty source, so whichever shape carried a `name` field hid the rest.
// ---------------------------------------------------------------------------

func TestESDiscoveryProvenance_SeparatesDataFromSchema(t *testing.T) {
	// Both sources contributed: the caller must be able to tell them apart, because
	// on dev the mapping supplies 4306 names of which 79 have ever held a value.
	both := esDiscoveryProvenance(2, 4306)
	assert.Contains(t, both, "2 read from documents")
	assert.Contains(t, both, "4306 declared in the index mapping")
	assert.Contains(t, both, "may have no data")

	// Mapping only: the warning has to be unmissable, since every name may be empty.
	mappingOnly := esDiscoveryProvenance(0, 4306)
	assert.Contains(t, mappingOnly, "may have no data")
	assert.Contains(t, mappingOnly, "confirm a metric exists before concluding")

	// Documents only: every name is a fact, so no caveat belongs on it.
	docsOnly := esDiscoveryProvenance(8, 0)
	assert.Contains(t, docsOnly, "8 read from documents")
	assert.NotContains(t, docsOnly, "may have no data")

	assert.Equal(t, "none found", esDiscoveryProvenance(0, 0))
}

// ---------------------------------------------------------------------------
// countSeriesPoints / statsOnlySeries / seriesSignificance
// ---------------------------------------------------------------------------

// seriesWithStats builds a series map matching what the stats pass in Call()
// produces: metric labels, full timestamps/values, and a stats.max used to
// rank significance.
func seriesWithStats(name string, max float64) map[string]any {
	return map[string]any{
		"metric":     map[string]any{"__name__": name},
		"timestamps": []any{1.0, 2.0},
		"values":     []float64{max / 2, max},
		"stats":      map[string]any{"min": 0.0, "max": max, "avg": max / 2, "p99": max},
	}
}

// seriesWithPoints builds a series with the given number of raw points.
func seriesWithPoints(name string, max float64, points int) map[string]any {
	s := seriesWithStats(name, max)
	ts := make([]any, points)
	vals := make([]float64, points)
	for i := range ts {
		ts[i] = float64(i)
		vals[i] = max
	}
	s["timestamps"] = ts
	s["values"] = vals
	return s
}

func byName(s any) string {
	return s.(map[string]any)["metric"].(map[string]any)["__name__"].(string)
}

func TestCountSeriesPoints(t *testing.T) {
	apiData := []any{seriesWithPoints("a", 1, 3), seriesWithPoints("b", 2, 4), "not a map", map[string]any{"metric": "no timestamps"}}
	assert.Equal(t, 7, countSeriesPoints(apiData))
}

func TestStatsOnlySeries_DropsRawDataKeepsStatsRankedBySignificance(t *testing.T) {
	apiData := []any{seriesWithStats("a", 1), seriesWithStats("b", 500), seriesWithStats("c", 50)}
	kept, shown := statsOnlySeries(apiData, 0)

	assert.Equal(t, 3, shown)
	require.Len(t, kept, 3)
	assert.Equal(t, []string{"b", "c", "a"}, []string{byName(kept[0]), byName(kept[1]), byName(kept[2])})
	for _, s := range kept {
		ss := s.(map[string]any)
		assert.NotNil(t, ss["stats"], "stats stay inline")
		assert.Nil(t, ss["values"])
		assert.Nil(t, ss["timestamps"])
	}
}

func TestStatsOnlySeries_CapsInlineSeriesAcrossBatch(t *testing.T) {
	apiData := make([]any, 0, maxInlineSeries+5)
	for i := 0; i < maxInlineSeries+5; i++ {
		apiData = append(apiData, seriesWithStats(fmt.Sprintf("s%d", i), float64(maxInlineSeries+5-i)))
	}
	kept, shown := statsOnlySeries(apiData, 0)
	assert.Equal(t, maxInlineSeries, shown)
	require.Len(t, kept, maxInlineSeries)
	assert.Equal(t, "s0", byName(kept[0]), "most significant series survives the inline cut")

	// A second query in the same call inherits the spend rather than getting a fresh allowance.
	kept2, shown2 := statsOnlySeries([]any{seriesWithStats("q2", 1)}, shown)
	assert.Equal(t, maxInlineSeries, shown2)
	assert.Empty(t, kept2)
}

func TestStatsOnlySeries_DeterministicAcrossRepeatedCalls(t *testing.T) {
	build := func() []any {
		return []any{seriesWithStats("a", 5), seriesWithStats("b", 500), seriesWithStats("c", 50)}
	}
	first, _ := statsOnlySeries(build(), 0)
	second, _ := statsOnlySeries(build(), 0)
	assert.Equal(t, first, second, "a retried query must not get a different inline subset")
}

func TestUniqueCleanedQueries_DropsRepeatsAfterCleanup(t *testing.T) {
	tool := PrometheusExecuteTool{}
	got := tool.uniqueCleanedQueries([]string{"up", " up ", "up{job=\"a\"}", "up"})
	assert.Equal(t, []string{"up", "up{job=\"a\"}"}, got, "a repeated query (even with different whitespace) must run once")
}

func TestSeriesFileNote(t *testing.T) {
	saved := seriesFileNote("metrics_prometheus_1.json", false, 6600, 90000, 150)
	assert.Contains(t, saved, "metrics_prometheus_1.json")
	assert.Contains(t, saved, "150 of 6600")
	assert.Contains(t, saved, "If you have shell_execute", "the file is only readable by callers with shell access")
	assert.Contains(t, saved, "sum by(", "callers without shell access must still get advice they can act on")

	failed := seriesFileNote("", true, 6600, 90000, 150)
	assert.Contains(t, failed, "could not be saved")
	assert.NotContains(t, failed, "file_ref")
}

func TestSeriesSignificance_MissingOrMalformedStatsSortsLast(t *testing.T) {
	assert.Equal(t, math.Inf(-1), seriesSignificance("not a map"))
	assert.Equal(t, math.Inf(-1), seriesSignificance(map[string]any{"metric": "no stats key"}))
	assert.Equal(t, math.Inf(-1), seriesSignificance(map[string]any{"stats": map[string]any{"max": "not a float"}}))
	assert.Equal(t, 5.0, seriesSignificance(map[string]any{"stats": map[string]any{"max": 5.0}}))
	assert.Equal(t, 5.0, seriesSignificance(map[string]any{"stats": map[string]any{"max": -5.0}}), "significance uses magnitude, so a negative-valued metric isn't always deprioritized")
	assert.Equal(t, math.Inf(-1), seriesSignificance(map[string]any{"stats": map[string]any{"max": math.NaN()}}), "NaN must sort last, not propagate — every comparison against NaN returns false and would break sort.SliceStable's ordering requirement")
}

// ---------------------------------------------------------------------------
// executePromQl — nil request context
// ---------------------------------------------------------------------------

// ---------------------------------------------------------------------------
// metrics provider routing
// ---------------------------------------------------------------------------

// Discovery uses the configured integration for external metrics backends.
// These decisions do not change EE execution through QueryMetrics.
func TestMetricsDiscoveryUsesConfiguredProvider(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider services_server.ObservabilityProvider
		want     bool
		why      string
	}{
		{
			name:     "user-configured CubeAPM",
			provider: services_server.ObservabilityProvider{Provider: "cubeapm", IntegrationSource: "user"},
			want:     true,
			why:      "the relay has no agent that can answer for CubeAPM",
		},
		{
			name:     "user-configured OpenObserve",
			provider: services_server.ObservabilityProvider{Provider: "openobserve", IntegrationSource: "user"},
			want:     true,
		},
		{
			name:     "in-cluster Prometheus behind the k8s agent",
			provider: services_server.ObservabilityProvider{Provider: "prometheus", IntegrationSource: "agent"},
			want:     false,
			why:      "this is exactly what the relay path exists for",
		},
		{
			name:     "cloud CLI fallback is labelled agent",
			provider: services_server.ObservabilityProvider{Provider: "aws", IntegrationSource: "agent"},
			want:     false,
			why:      "GetMetricsProvider labels the cloud fallbacks agent; they are not api-server metric sources",
		},
		{
			name:     "user-configured Prometheus discovers prometheus",
			provider: services_server.ObservabilityProvider{Provider: "prometheus", IntegrationSource: "user"},
			want:     false,
			why:      "its discovery provider is already prometheus",
		},
		{
			name:     "unresolved provider",
			provider: services_server.ObservabilityProvider{},
			want:     false,
			why:      "no provider resolved is not a reason to change where the query goes",
		},
		{
			name:     "casing and padding are not significant",
			provider: services_server.ObservabilityProvider{Provider: "  CubeAPM ", IntegrationSource: " USER "},
			want:     true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := metricsDiscoveryUsesConfiguredProvider(tc.provider)
			assert.Equal(t, tc.want, got, tc.why)
		})
	}
}

// Discovery has to enumerate the backend the account actually uses. Asking for
// Prometheus metrics on a CubeAPM account returns nothing, and the agent then
// guesses names from its Kubernetes priors — container_http_requests_total,
// istio_requests_total — which match nothing and read as "no metrics reported".
func TestMetricsDiscoveryProviderFor(t *testing.T) {
	for _, tc := range []struct {
		name     string
		provider services_server.ObservabilityProvider
		want     string
		why      string
	}{
		{
			name:     "user-configured CubeAPM enumerates CubeAPM",
			provider: services_server.ObservabilityProvider{Provider: "cubeapm", IntegrationSource: "user"},
			want:     "cubeapm",
			why:      "this is the case that silently returned nothing",
		},
		{
			name:     "user-configured OpenObserve enumerates OpenObserve",
			provider: services_server.ObservabilityProvider{Provider: "openobserve", IntegrationSource: "user"},
			want:     "openobserve",
		},
		{
			name:     "user-configured Splunk Enterprise enumerates Splunk Enterprise",
			provider: services_server.ObservabilityProvider{Provider: "splunk_enterprise", IntegrationSource: "user"},
			want:     "splunk_enterprise",
			why:      "series-match resolves through this, so a wrong provider routes to the agent relay",
		},
		{
			name:     "in-cluster Prometheus stays prometheus",
			provider: services_server.ObservabilityProvider{Provider: "prometheus", IntegrationSource: "agent"},
			want:     "prometheus",
		},
		{
			name:     "cloud CLI fallback stays prometheus",
			provider: services_server.ObservabilityProvider{Provider: "aws", IntegrationSource: "agent"},
			want:     "prometheus",
			why:      "the cloud agents own those metrics; discovery here must not claim them",
		},
		{
			name:     "unresolved provider stays prometheus",
			provider: services_server.ObservabilityProvider{},
			want:     "prometheus",
		},
		{
			name:     "surrounding whitespace is trimmed",
			provider: services_server.ObservabilityProvider{Provider: " cubeapm ", IntegrationSource: " user "},
			want:     "cubeapm",
			why:      "the value is sent to the api-server as a provider name",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, MetricsDiscoveryProviderFor(tc.provider), tc.why)
		})
	}
}

// seriesFromMetricsResponse — the services-server answer, flattened for the
// stats pass exactly as the relay's series_list_result used to be.

func TestSeriesFromMetricsResponse_FlattensSeriesWithNumericValues(t *testing.T) {
	tool := PrometheusExecuteTool{}
	got, err := tool.seriesFromMetricsResponse(core.ObservabilityMetricsQueryResponse{Results: []core.ObservabilityMetricsQueryResult{{
		QueryKey: "query",
		Payload: []core.ObservabilityMetricsQuerySeries{
			{Metric: map[string]string{"pod": "api-1"}, Timestamps: []int64{1700000000, 1700000060}, Values: []float64{1, 2.5}},
			{Metric: map[string]string{"pod": "api-2"}, Timestamps: []int64{1700000000}, Values: []float64{3}},
		},
	}}})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 series, got %d", len(got))
	}
	first := got[0].(map[string]any)
	if first["metric"].(map[string]any)["pod"] != "api-1" {
		t.Errorf("metric labels not carried: %v", first["metric"])
	}
	if vals := first["values"].([]any); len(vals) != 2 || vals[1] != 2.5 {
		t.Errorf("values not carried as numbers: %v", vals)
	}
	if ts := first["timestamps"].([]any); len(ts) != 2 || ts[0] != 1.7e9 {
		t.Errorf("timestamps not carried as seconds: %v", ts)
	}
}

func TestSeriesFromMetricsResponse_PerQueryErrorSurfaces(t *testing.T) {
	tool := PrometheusExecuteTool{}
	msg := "parse error at char 5: unexpected end of input"
	_, err := tool.seriesFromMetricsResponse(core.ObservabilityMetricsQueryResponse{Results: []core.ObservabilityMetricsQueryResult{{QueryKey: "query", Error: &msg}}})
	if err == nil || err.Error() != msg {
		t.Fatalf("expected the provider's error, got %v", err)
	}
}

func TestSeriesFromMetricsResponse_EmptyIsEmptyNotNil(t *testing.T) {
	tool := PrometheusExecuteTool{}
	got, err := tool.seriesFromMetricsResponse(core.ObservabilityMetricsQueryResponse{})
	if err != nil || got == nil || len(got) != 0 {
		t.Fatalf("expected an empty list, got %v (%v)", got, err)
	}
}

// ---------------------------------------------------------------------------
// executePromQl — nil request context
// ---------------------------------------------------------------------------

// TestExecutePromQl_NilRequestContextReturnsError guards the regression that
// broke promql_query entirely: executePromQl dereferences nbRequestContext.Ctx
// to reach services-server, so an internal caller that hand-builds an
// NbToolContext without one took the whole agent run down with a nil pointer
// dereference instead of failing a single tool call. A nil Ctx must surface as
// an error the caller can handle.
func TestExecutePromQl_NilRequestContextReturnsError(t *testing.T) {
	tool := PrometheusExecuteTool{}

	assert.NotPanics(t, func() {
		data, err := tool.executePromQl(core.NbToolContext{}, "up", "acct-1", map[string]any{})
		assert.Error(t, err)
		assert.Nil(t, data)
	})
}

func TestFilterLabelsByName(t *testing.T) {
	labels := []core.ObservabilityMetricsSeriesLabel{
		{Label: "aws.dimensions.DBInstanceIdentifier"}, {Label: "metricset.dimensions.DBInstanceIdentifier"}, {Label: "kubernetes.pod.name"},
	}
	got := filterLabelsByName(labels, "dbinstanceidentifier")
	require.Len(t, got, 2)
	assert.Len(t, filterLabelsByName(labels, ""), 3, "no filter keeps everything")
	assert.Empty(t, filterLabelsByName(labels, "nope"))
}

// TestStatsOnlySeriesWithin_StopsAtByteBudget pins #39201: wide series under the
// count limits still stop at promInlineBytes, most significant first, and later
// queries in the same call share the spend.
func TestStatsOnlySeriesWithin_StopsAtByteBudget(t *testing.T) {
	wide := func(name string, max float64) map[string]any {
		s := seriesWithStats(name, max)
		s["metric"].(map[string]any)["pad"] = strings.Repeat("x", 4*1024)
		return s
	}
	apiData := []any{}
	for i := 0; i < 10; i++ {
		apiData = append(apiData, wide(fmt.Sprintf("s%d", i), float64(i)))
	}
	kept, shown, used := statsOnlySeriesWithin(apiData, 0, 0)
	require.NotEmpty(t, kept)
	assert.Less(t, len(kept), 10, "the byte budget cuts before the count limit")
	assert.Equal(t, len(kept), shown)
	assert.LessOrEqual(t, used, promInlineBytes)
	assert.Equal(t, "s9", byName(kept[0]), "most significant series kept first")
	assert.Nil(t, kept[0].(map[string]any)["values"])

	kept2, shown2, used2 := statsOnlySeriesWithin([]any{wide("q2", 100)}, shown, used)
	assert.Empty(t, kept2, "a later query does not get a fresh budget")
	assert.Equal(t, shown, shown2)
	assert.Equal(t, used, used2)
}

func TestStatsOnlySeriesWithin_DropsUnmarshalableSeries(t *testing.T) {
	bad := seriesWithStats("bad", 1000)
	bad["stats"].(map[string]any)["avg"] = math.Inf(1)
	kept, shown, _ := statsOnlySeriesWithin([]any{bad, seriesWithStats("ok", 1)}, 0, 0)
	require.Len(t, kept, 1)
	assert.Equal(t, "ok", byName(kept[0]))
	assert.Equal(t, 1, shown)
}

// ---------------------------------------------------------------------------
// step argument and long-window file save (#41760)
// ---------------------------------------------------------------------------

func TestParsePromStep(t *testing.T) {
	ok := []struct {
		in   any
		want time.Duration
	}{
		{nil, 0},
		{"", 0},
		{"5m", 5 * time.Minute},
		{"30s", 30 * time.Second},
		{"1h", time.Hour},
		{"1d", 24 * time.Hour},
		{"1h30m", 90 * time.Minute},
		{"1.5h", 90 * time.Minute},
		{"300", 300 * time.Second},
		{float64(60), time.Minute},
		{120, 2 * time.Minute},
		{json.Number("45"), 45 * time.Second},
	}
	for _, tt := range ok {
		got, err := parsePromStep(tt.in)
		require.NoError(t, err, "%v", tt.in)
		assert.Equal(t, tt.want, got, "%v", tt.in)
	}
	for _, bad := range []any{"abc", "-5m", "0", float64(-1), math.NaN(), true} {
		_, err := parsePromStep(bad)
		assert.Error(t, err, "%v", bad)
	}
}

func TestResolvePromStep(t *testing.T) {
	week := 7 * 24 * time.Hour

	step, note := resolvePromStep(0, week)
	assert.Equal(t, 0, step, "absent step leaves the ~60-point default to executePromQl")
	assert.Empty(t, note)

	step, note = resolvePromStep(5*time.Minute, week)
	assert.Equal(t, 300, step)
	assert.Empty(t, note, "a step within the limits is used as asked")

	step, note = resolvePromStep(5*time.Second, time.Hour)
	assert.Equal(t, 15, step, "floored at 15s")
	assert.Contains(t, note, "15s minimum")

	step, note = resolvePromStep(15*time.Second, week)
	assert.Equal(t, 55, step, "7d / 10999 rounded up to whole seconds")
	assert.Contains(t, note, "11000 points per series")
	assert.LessOrEqual(t, int(week/(time.Duration(step)*time.Second))+1, promMaxPointsPerSeries)

	step, _ = resolvePromStep(1500*time.Millisecond, time.Hour)
	assert.Equal(t, 15, step)
	step, _ = resolvePromStep(90500*time.Millisecond, time.Hour)
	assert.Equal(t, 91, step, "sub-second steps round up to the whole seconds the backend takes")
}

// promCallFixture stubs the metrics backend and the workspace for a Call.
type promCallFixture struct {
	saved   *esSaveCapture
	request core.ObservabilityMetricsQueryRequest
}

func newPromCallFixture(t *testing.T, series, points int) *promCallFixture {
	t.Helper()
	f := &promCallFixture{saved: &esSaveCapture{}}
	origWm, origQuery := wm, promQueryMetrics
	wm = f.saved
	promQueryMetrics = func(_ security.RequestContext, req core.ObservabilityMetricsQueryRequest) (core.ObservabilityMetricsQueryResponse, error) {
		f.request = req
		payload := make([]core.ObservabilityMetricsQuerySeries, 0, series)
		for s := 0; s < series; s++ {
			ts := make([]int64, points)
			vals := make([]float64, points)
			for i := range ts {
				ts[i] = 1700000000 + int64(i*300)
				vals[i] = float64(s*1000 + i)
			}
			payload = append(payload, core.ObservabilityMetricsQuerySeries{Metric: map[string]string{"pod": fmt.Sprintf("p-%d", s)}, Timestamps: ts, Values: vals})
		}
		return core.ObservabilityMetricsQueryResponse{Results: []core.ObservabilityMetricsQueryResult{{QueryKey: "query", Payload: payload}}}, nil
	}
	t.Cleanup(func() { wm, promQueryMetrics = origWm, origQuery })
	return f
}

func promWindowArgs(window time.Duration) map[string]any {
	end := time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC)
	return map[string]any{"start_time": end.Add(-window).Format(time.RFC3339), "end_time": end.Format(time.RFC3339)}
}

func callPrometheus(t *testing.T, args map[string]any) (core.NBToolResponse, map[string]any) {
	t.Helper()
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "a", ConversationId: "c"}
	resp, err := PrometheusExecuteTool{}.Call(ctx, core.NBToolCallRequest{Command: `container_memory_working_set_bytes{pod="p"}`, Arguments: args})
	require.NoError(t, err)
	require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
	var out map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &out), resp.Data)
	return resp, out
}

func fileRefs(refs []core.NBToolResponseReference) []core.NBToolResponseReference {
	var out []core.NBToolResponseReference
	for _, r := range refs {
		if r.Type == "file" {
			out = append(out, r)
		}
	}
	return out
}

func TestPrometheusCall_LongWindowSmallResultSavedAndKeptInline(t *testing.T) {
	f := newPromCallFixture(t, 2, 20)
	resp, out := callPrometheus(t, promWindowArgs(7*24*time.Hour))

	files := fileRefs(resp.References)
	require.Len(t, files, 1, "a >24h result lands in a file")
	assert.Equal(t, f.saved.path, files[0].Url)
	assert.True(t, strings.HasPrefix(files[0].Url, "metrics_prometheus_"))
	note, _ := out["__data_note"].(string)
	assert.Contains(t, note, fmt.Sprintf("%q", files[0].Url), "the note names the exact file_ref")
	assert.Contains(t, note, "analyze_metric_series")
	assert.Contains(t, note, "shell_execute")
	assert.NotContains(t, note, "stats (min/max/avg/p99)", "not oversized: the stats-only note does not apply")

	inline, _ := out[`container_memory_working_set_bytes{pod="p"}`].(string)
	assert.Contains(t, inline, `"values"`, "inline data is kept as today")
	assert.Contains(t, inline, `"timestamps"`)

	var saved map[string][]map[string]any
	require.NoError(t, json.Unmarshal([]byte(f.saved.body), &saved))
	require.Len(t, saved[`container_memory_working_set_bytes{pod="p"}`], 2)
}

func TestPrometheusCall_DefaultDaySmallResultNotSaved(t *testing.T) {
	f := newPromCallFixture(t, 2, 20)
	resp, out := callPrometheus(t, promWindowArgs(24*time.Hour))
	assert.Empty(t, fileRefs(resp.References), "exactly the default 24h window: unchanged, no file")
	assert.Empty(t, f.saved.path)
	assert.NotContains(t, out, "__data_note")
	assert.Equal(t, 1440, f.request.StepInterval, "default step: 24h / 60")
}

func TestPrometheusCall_OversizedUnchanged(t *testing.T) {
	f := newPromCallFixture(t, 3, 1000) // 3,000 points: past maxInlinePoints
	resp, out := callPrometheus(t, promWindowArgs(7*24*time.Hour))
	files := fileRefs(resp.References)
	require.Len(t, files, 1, "saved once, by the oversized path")
	assert.Equal(t, "Full Prometheus query results", files[0].Description)
	assert.Equal(t, f.saved.path, files[0].Url)
	assert.Contains(t, out["__data_note"], "stats (min/max/avg/p99)")
	assert.NotContains(t, out["__data_note"], "analyze_metric_series", "the oversized note is as before")
	inline, _ := out[`container_memory_working_set_bytes{pod="p"}`].(string)
	assert.NotContains(t, inline, `"values"`, "oversized stays stats-only inline")
}

func TestPrometheusCall_StepPassedThroughAndClamped(t *testing.T) {
	f := newPromCallFixture(t, 1, 10)
	args := promWindowArgs(time.Hour)
	args["step"] = "5m"
	_, out := callPrometheus(t, args)
	assert.Equal(t, 300, f.request.StepInterval)
	assert.NotContains(t, out, "__data_note")

	args = promWindowArgs(14 * 24 * time.Hour)
	args["step"] = "30s"
	_, out = callPrometheus(t, args)
	assert.Equal(t, 110, f.request.StepInterval, "14d / 10999 rounded up")
	assert.Contains(t, out["__data_note"], "Step raised to 1m50s")
	assert.Contains(t, out["__data_note"], "analyze_metric_series", "the 14d window is saved too")
}

func TestPrometheusCall_InvalidStepIsAnActionableError(t *testing.T) {
	newPromCallFixture(t, 1, 10)
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "a", ConversationId: "c"}
	resp, err := PrometheusExecuteTool{}.Call(ctx, core.NBToolCallRequest{Command: "up", Arguments: map[string]any{"step": "fast"}})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
	assert.Contains(t, resp.Data, "invalid_step")
}

// promAccountCapture records which account's workspace a save went to.
type promAccountCapture struct {
	esSaveCapture
	account string
}

func (c *promAccountCapture) SaveFile(ctx *security.RequestContext, account, conversation, path, content string) error {
	c.account = account
	return c.esSaveCapture.SaveFile(ctx, account, conversation, path, content)
}

// A targeted call reads the target account's metrics, but the saved file must
// land in the conversation's workspace, where analyze_metric_series and
// shell_execute read it.
func TestPrometheusCall_TargetedCallSavesToConversationWorkspace(t *testing.T) {
	f := newPromCallFixture(t, 2, 20)
	capture := &promAccountCapture{}
	wm = capture
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin(), AccountId: "conversation-account", TargetAccountId: "target-account", ConversationId: "c"}
	resp, err := PrometheusExecuteTool{}.Call(ctx, core.NBToolCallRequest{Command: `container_memory_working_set_bytes{pod="p"}`, Arguments: promWindowArgs(7 * 24 * time.Hour)})
	require.NoError(t, err)
	require.Len(t, fileRefs(resp.References), 1)
	assert.Equal(t, "conversation-account", capture.account)
	assert.Equal(t, "target-account", f.request.AccountId, "the query itself still reads the target account")
}

// TestPromQLRejectsOnlyDots pins which queries the syntax gate is allowed to wave
// through on a non-Prometheus backend. An OTel-named backend reports names like
// k8s.pod.memory.working_set and answers that exact spelling, so the dots are the
// backend's own naming, not a mistake. Everything else the Prometheus grammar
// rejects must still be rejected.
func TestPromQLRejectsOnlyDots(t *testing.T) {
	for _, tc := range []struct {
		name  string
		query string
		want  bool
	}{
		{"bare otel metric name", `k8s.pod.memory.working_set`, true},
		{"segment starting with a digit", `composite.k8s.apiserver.request.5xx.rate`, true},
		{"segment that is a number and a letter", `kafka.request.time.99p`, true},
		{"otel name with otel labels", `k8s.container_memory_usage_bytes{k8s.namespace.name="demo"}`, true},
		{"otel name inside a function", `sum by (service) (http.server.request.duration_bucket)`, true},
		{"valid promql needs no help", `rate(container_cpu_usage_seconds_total[5m])`, false},
		{"float literal is not a dotted name", `node_load1 > 0.5`, false},
		{"natural language stays rejected", `the CPU utilization for pod X. Is it high?`, false},
		{"broken brackets stay rejected", `sum by (pod (k8s.pod.cpu.usage)`, false},
		{"comma-separated batch stays rejected", `k8s.pod.cpu.usage, k8s.pod.memory.usage`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, promQLRejectsOnlyDots(tc.query))
		})
	}
}

// TestBackendAcceptsDottedNames pins the allowlist. Only backends checked against
// dev are on it; everything else — including a backend that merely is not
// Prometheus — keeps the syntax gate, so an unverified one fails the way it does
// today rather than in a new way.
func TestBackendAcceptsDottedNames(t *testing.T) {
	for _, tc := range []struct {
		provider string
		want     bool
	}{
		{"solarwinds", true},
		{"SolarWinds", true},
		{" signoz ", true},
		{"prometheus", false},
		{"cubeapm", false},
		{"openobserve", false},
		{"datadog", false},
		{"", false},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			assert.Equal(t, tc.want, backendAcceptsDottedNames(tc.provider))
		})
	}
}

// TestMetricsBackendAcceptsDottedNamesWithoutAccount keeps the gate on when the
// account is unknown: the resolver falls back to "prometheus", which is not on
// the list.
func TestMetricsBackendAcceptsDottedNamesWithoutAccount(t *testing.T) {
	assert.False(t, metricsBackendAcceptsDottedNames(""))
}

// TestBackendReadsOwnQueryText pins the backends exempt from the PromQL grammar.
// SolarWinds' query text fails that grammar on its "|" every time, so without the
// exemption no SolarWinds query could reach api-server; every other backend,
// and an unknown account, keeps the gate.
func TestBackendReadsOwnQueryText(t *testing.T) {
	assert.NotEmpty(t, validatePromQLSyntax(`k8s.pod.cpu.usage.seconds.rate | filter: k8s.namespace.name:shop | aggregateBy: SUM`),
		"SolarWinds query text must be one the PromQL grammar refuses, or the exemption is moot")

	for _, tc := range []struct {
		provider string
		want     bool
	}{
		{"solarwinds", true},
		{" SolarWinds ", true},
		{"signoz", false},
		{"sciencelogic", false},
		{"prometheus", false},
		{"", false},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			assert.Equal(t, tc.want, backendReadsOwnQueryText(tc.provider))
		})
	}
	assert.False(t, metricsBackendReadsOwnQueryText(""))
}

func TestSearchMetricsHeader(t *testing.T) {
	assert.Equal(t, "Found 3 matching metrics:\n\n", searchMetricsHeader(3))

	full := searchMetricsHeader(searchMetricsLimit)
	assert.Contains(t, full, fmt.Sprintf("showing the top %d matching metrics; more may exist", searchMetricsLimit))
	assert.Contains(t, full, "metrics_list", "points to the keyword tool for the full list")
}

func TestPrometheusCall_InstantSetsBothFlags(t *testing.T) {
	f := newPromCallFixture(t, 1, 1)
	args := promWindowArgs(time.Hour)
	args["instant"] = true
	callPrometheus(t, args)
	assert.True(t, f.request.Instant, "top-level flag: CubeAPM, SigNoz, OpenObserve and the rest read this one")
	assert.Equal(t, map[string]any{"instant": true}, f.request.Request, "request.instant: Prometheus and Chronosphere read this one")
}

func TestPrometheusCall_RangeLeavesInstantUnset(t *testing.T) {
	f := newPromCallFixture(t, 1, 5)
	callPrometheus(t, promWindowArgs(time.Hour))
	assert.False(t, f.request.Instant)
	assert.Nil(t, f.request.Request)
}

// A range query's points sit on its step, so its last point can be a step old.
// The stats name that point and when it was taken, so a "current value" answer
// can say how old it is.
func TestPrometheusCall_StatsCarryLastPoint(t *testing.T) {
	newPromCallFixture(t, 2, 20)
	_, out := callPrometheus(t, promWindowArgs(24*time.Hour))

	inline, _ := out[`container_memory_working_set_bytes{pod="p"}`].(string)
	var series []map[string]any
	require.NoError(t, json.Unmarshal([]byte(inline), &series), inline)
	require.NotEmpty(t, series)
	for _, s := range series {
		stats, _ := s["stats"].(map[string]any)
		values, _ := s["values"].([]any)
		timestamps, _ := s["timestamps"].([]any)
		require.NotEmpty(t, values)
		assert.Equal(t, values[len(values)-1], stats["last"], "last is the final point, not the max")
		assert.Equal(t, timestamps[len(timestamps)-1], stats["last_timestamp"])
	}
}

// An instant query has no step and returns one point per series: a long window
// must not save a "long window" file or raise a step it never uses.
func TestPrometheusCall_InstantSkipsWindowNotes(t *testing.T) {
	f := newPromCallFixture(t, 1, 1)
	args := promWindowArgs(7 * 24 * time.Hour)
	args["instant"] = true
	args["step"] = "1s"
	resp, out := callPrometheus(t, args)
	assert.Empty(t, fileRefs(resp.References))
	assert.Empty(t, f.saved.path)
	assert.NotContains(t, out, "__data_note")
	assert.Zero(t, f.request.StepInterval)
}

// #42990: "connect" matched 87 families in alphabetical order and the old cap of 30
// dropped nudgebee_agent_relay_* before the agent saw it.
func TestCapMetricFamiliesKeepsLateAlphabeticalFamilies(t *testing.T) {
	var series []core.ObservabilityMetricsSeries
	for i := 0; i < 86; i++ {
		series = append(series, core.ObservabilityMetricsSeries{Metric: fmt.Sprintf("db_connection_%02d_total", i)})
	}
	series = append(series,
		core.ObservabilityMetricsSeries{Metric: "nudgebee_agent_relay_connected"},
		core.ObservabilityMetricsSeries{Metric: "nudgebee_agent_relay_connected_total"}, // same family
	)

	kept, total := capMetricFamilies(series)

	assert.Equal(t, 87, total)
	assert.Len(t, kept, 87)
	assert.Equal(t, "nudgebee_agent_relay_connected", kept[len(kept)-1].Metric)

	for i := 0; i < 50; i++ {
		series = append(series, core.ObservabilityMetricsSeries{Metric: fmt.Sprintf("zz_%02d", i)})
	}
	kept, total = capMetricFamilies(series)
	assert.Equal(t, 137, total)
	assert.Len(t, kept, maxPrometheusMetricsInResponse)
}

// ScienceLogic SL1 can hold more devices than the value cap: the filter is applied
// on SL1, so a device past the cap can still be found. Other providers keep
// filtering locally only.
func TestListMetricsLabelValuesTool_ScienceLogicFiltersOnTheServer(t *testing.T) {
	reqs := stubLabelValues(t, func(map[string]any) (core.ObservabilityMetricsLabelValuesResponse, error) {
		return labelValues("FL1-Linux-02"), nil
	})
	out := callLabelValues(t, ListMetricsLabelValuesTool{Provider: "sciencelogic"}, map[string]any{"label": "device", "filter": "Linux"})
	require.Len(t, *reqs, 1)
	params, _ := (*reqs)[0]["request"].(map[string]any)
	assert.Equal(t, "Linux", params["filter"])
	assert.Equal(t, []any{"FL1-Linux-02"}, out["values"])

	reqs = stubLabelValues(t, func(map[string]any) (core.ObservabilityMetricsLabelValuesResponse, error) {
		return labelValues("node-1"), nil
	})
	callLabelValues(t, ListMetricsLabelValuesTool{Provider: "prometheus"}, map[string]any{"label": "instance", "filter": "node"})
	params, _ = (*reqs)[0]["request"].(map[string]any)
	assert.NotContains(t, params, "filter")

	reqs = stubLabelValues(t, func(map[string]any) (core.ObservabilityMetricsLabelValuesResponse, error) {
		return labelValues("CPU Overall Usage %"), nil
	})
	callLabelValues(t, ListMetricsLabelValuesTool{Provider: "sciencelogic"}, map[string]any{"label": "presentation", "metric": `sl1{device="FL1-Linux-02"}`})
	params, _ = (*reqs)[0]["request"].(map[string]any)
	assert.Equal(t, `sl1{device="FL1-Linux-02"}`, params["metric_name"], "the device selector reaches SL1 intact")
}

// Every query gets a step source, which opens the query and what it returned for every
// provider. Only Prometheus on the conversation's own account also gets the Query Metrics
// link: that tab re-runs a linked query only for Prometheus, against that account.
func TestMetricsQueryReferences(t *testing.T) {
	ctx := core.NbToolContext{AccountId: "acct"}
	stepOnly := func(provider string, c core.NbToolContext) {
		refs := metricsQueryReferences(c, provider, "up")
		require.Len(t, refs, 1, provider)
		assert.Equal(t, core.ReferenceTypeStep, refs[0].Type, provider)
		assert.Equal(t, "up", refs[0].Query, provider)
		assert.Empty(t, refs[0].Url, provider)
	}
	for _, p := range []string{"", "prometheus", " Prometheus "} {
		refs := metricsQueryReferences(ctx, p, "up")
		require.Len(t, refs, 2, p)
		assert.Equal(t, core.ReferenceTypeStep, refs[0].Type, p)
		assert.Equal(t, "Query Prometheus", refs[1].Text, p)
		assert.Contains(t, refs[1].Url, "/kubernetes/details/acct", p)
	}
	for _, p := range []string{"cubeapm", "openobserve", "victoria-metrics", "datadog", "sciencelogic", "ES", "splunk_enterprise"} {
		stepOnly(p, ctx)
	}

	delegated := ctx
	delegated.QueryConfig.DelegatedTarget = &core.ExecutionTarget{AccountID: "other"}
	stepOnly("prometheus", delegated)
	sameAccount := ctx
	sameAccount.QueryConfig.DelegatedTarget = &core.ExecutionTarget{AccountID: "acct"}
	assert.Len(t, metricsQueryReferences(sameAccount, "prometheus", "up"), 2, "a target on the conversation's own account keeps the link")
}

// prometheus_execute records the store it queried, so the app names the step after it;
// not for a query that ran on another account's cluster.
func TestMetricsStepDetails(t *testing.T) {
	ctx := core.NbToolContext{AccountId: "acct"}
	assert.Equal(t, map[string]any{core.MetricsProviderMetadataKey: "sciencelogic"}, metricsStepDetails(ctx, " sciencelogic "))
	assert.Nil(t, metricsStepDetails(ctx, ""))
	delegated := ctx
	delegated.QueryConfig.DelegatedTarget = &core.ExecutionTarget{AccountID: "other"}
	assert.Nil(t, metricsStepDetails(delegated, "sciencelogic"))
}

// Through Call: prometheus_execute switches to the target's account before it builds
// its sources, so the own-account guard must read the context from before that switch.
func TestPrometheusExecuteTool_DelegatedQueryGetsOnlyTheStep(t *testing.T) {
	orig := promQueryMetrics
	promQueryMetrics = func(_ security.RequestContext, r core.ObservabilityMetricsQueryRequest) (core.ObservabilityMetricsQueryResponse, error) {
		series := core.ObservabilityMetricsQuerySeries{Metric: map[string]string{"pod": "web-1"}, Timestamps: []int64{1, 2}, Values: []float64{0.2, 0.3}}
		return core.ObservabilityMetricsQueryResponse{Results: []core.ObservabilityMetricsQueryResult{{QueryKey: "query", Payload: []core.ObservabilityMetricsQuerySeries{series}}}}, nil
	}
	t.Cleanup(func() { promQueryMetrics = orig })

	call := func(ctx core.NbToolContext) core.NBToolResponse {
		resp, err := PrometheusExecuteTool{Provider: "prometheus"}.Call(ctx, core.NBToolCallRequest{Command: "up"})
		require.NoError(t, err)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		return resp
	}
	links := func(resp core.NBToolResponse) (n int) {
		for _, r := range resp.References {
			if r.Url != "" && r.Type != core.ReferenceTypeStep {
				n++
			}
		}
		return n
	}

	own := call(newTriageToolContext("conv"))
	assert.Equal(t, "prometheus", own.AdditionalDetails[core.MetricsProviderMetadataKey])
	assert.Equal(t, 1, links(own), "own account keeps the Query Prometheus link")

	delegated := newTriageToolContext("conv")
	delegated.TargetAccountId = "target"
	delegated.QueryConfig.DelegatedTarget = &core.ExecutionTarget{AccountID: "target"}
	resp := call(delegated)
	assert.NotContains(t, resp.AdditionalDetails, core.MetricsProviderMetadataKey)
	assert.Zero(t, links(resp), "a query on another account gets only its step")
}

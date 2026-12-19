package observability

// OpenObserve returns an EMPTY result for a top-level `or` rather than evaluating it, so
// the Prometheus builders' fallback chains have to be unrolled and asked one at a time.
// These cover the unrolling and the round logic that consumes it.

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSplitTopLevelPromQLOr(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   string
		want []string
		why  string
	}{
		{
			name: "no or is a single alternative",
			in:   `sum(kube_pod_container_resource_requests{resource="cpu", node=~"node-1.*"})`,
			want: []string{`sum(kube_pod_container_resource_requests{resource="cpu", node=~"node-1.*"})`},
			why:  "a key without a fallback must still cost exactly one round",
		},
		{
			name: "uppercase OR, as cpu_usage writes it",
			in:   `sum(irate(node_cpu_seconds_total{mode!="idle"}[5m])) OR sum(irate(node_resources_cpu_usage_seconds_total{mode!="idle"}[5m]))`,
			want: []string{
				`sum(irate(node_cpu_seconds_total{mode!="idle"}[5m]))`,
				`sum(irate(node_resources_cpu_usage_seconds_total{mode!="idle"}[5m]))`,
			},
		},
		{
			name: "three alternatives, as disk_total writes it",
			in:   `sum(a{x="1"}) or sum(b{x="1"}) or sum(c{x="1"})`,
			want: []string{`sum(a{x="1"})`, `sum(b{x="1"})`, `sum(c{x="1"})`},
		},
		{
			name: "parenthesised arithmetic operands stay whole",
			in:   `(sum(a) - sum(b)) or (sum(c) - sum(d))`,
			want: []string{`(sum(a) - sum(b))`, `(sum(c) - sum(d))`},
			why:  "disk_used subtracts inside each alternative; splitting those apart would corrupt it",
		},
		{
			name: "or inside a label VALUE is not an operator",
			in:   `sum(up{job=~"a or b"})`,
			want: []string{`sum(up{job=~"a or b"})`},
			why:  "a quoted matcher value must never be treated as a fallback boundary",
		},
		{
			name: "or inside a metric NAME is not an operator",
			in:   `sum(order_total) or sum(fallback_or_total)`,
			want: []string{`sum(order_total)`, `sum(fallback_or_total)`},
			why:  "`or` is an operator only when it stands alone",
		},
		{
			name: "or nested inside parentheses is not top level",
			in:   `sum(a or b)`,
			want: []string{`sum(a or b)`},
			why:  "only the outermost chain is unrolled; OpenObserve still cannot evaluate a nested one, but splitting it would change the query's meaning",
		},
		{
			name: "by-clause alternatives, as cpu_usage_line writes them",
			in:   `sum by (instance) (rate(a[5m])) or (sum by (node) (rate(a[5m]))) or (sum by (instance) (rate(b[5m])))`,
			want: []string{
				`sum by (instance) (rate(a[5m]))`,
				`(sum by (node) (rate(a[5m])))`,
				`(sum by (instance) (rate(b[5m])))`,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, splitTopLevelPromQLOr(tc.in), tc.why)
		})
	}
}

// Every node key the Prometheus builder produces must survive the round trip: splitting
// it and rejoining with " or " has to reproduce the original, or the fallback is querying
// something other than what the builder intended.
func TestSplitTopLevelPromQLOr_CoversEveryNodeKey(t *testing.T) {
	meta := RequestMetadata{
		Kind: "node", NodeName: "node-1", NodeIP: "10.0.0.11", InternalIP: "10.0.0.11",
	}
	keys := []string{
		"cpu_usage", "memory_usage", "cpu_request", "memory_request", "cpu_limit",
		"memory_limit", "disk_total", "disk_used", "cpu_usage_line", "memory_usage_line",
		"pvc_usage", "active_nodes",
	}
	queries := buildPrometheusNodeQueries(meta, keys)
	require.NotEmpty(t, queries)

	withFallback := 0
	for key, q := range queries {
		parts := splitTopLevelPromQLOr(q)
		require.NotEmpty(t, parts, "%s split to nothing", key)
		for _, p := range parts {
			assert.NotContains(t, p, " or ", "%s alternative still holds a top-level or", key)
			assert.NotContains(t, p, " OR ", "%s alternative still holds a top-level OR", key)
		}
		if len(parts) > 1 {
			withFallback++
		}
	}
	assert.Positive(t, withFallback,
		"the node builder is expected to emit or-chains; if it no longer does, this workaround can go")
}

func TestQueryResultHasSamples(t *testing.T) {
	msg := "boom"
	assert.False(t, queryResultHasSamples(QueryResult{}), "no payload is not an answer")
	assert.False(t, queryResultHasSamples(QueryResult{Payload: []Result{{Values: []float64{}}}}),
		"a series with no points is not an answer")
	assert.False(t, queryResultHasSamples(QueryResult{Error: &msg, Payload: []Result{{Values: []float64{1}}}}),
		"an errored result must not stop the next alternative being tried")
	assert.True(t, queryResultHasSamples(QueryResult{Payload: []Result{{Values: []float64{1}}}}))
	assert.True(t, queryResultHasSamples(QueryResult{Payload: []Result{{}, {Values: []float64{2}}}}),
		"samples in any series count")
}

// How the stub answers one alternative.
func ooAnswerEmpty(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[]}}`))
}

func ooAnswerSamples(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{},"values":[[1700000000,"7"]]}]}}`))
}

func ooAnswerStatus(status int, body string) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// ooAnswerNothing drops the connection, leaving the source in the branch a timeout takes:
// HttpPost returns an error and there is no response to read.
func ooAnswerNothing(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		_ = conn.Close()
	}
}

// ooFallbackBackend answers each query by the first entry whose key it contains, and fails
// the test on anything else so a query the round logic should not have sent is caught.
func ooFallbackBackend(t *testing.T, answers map[string]func(http.ResponseWriter)) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
			return
		}
		q := r.Form.Get("query")
		for family, answer := range answers {
			if strings.Contains(q, family) {
				answer(w)
				return
			}
		}
		t.Errorf("unexpected query %q", q)
		w.WriteHeader(http.StatusTeapot)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func ooFetchRounds(t *testing.T, url string, queries map[string]string) map[string]QueryResult {
	t.Helper()
	patches := patchOpenObserve(t, url)
	t.Cleanup(patches.Reset)

	now := time.Now()
	out, err := fetchOpenObserveFallbackRounds(mockRequestContext(), GetUtilisationTrendRequest{
		AccountId: "test",
		StartTime: now.Add(-time.Hour).UnixMilli(),
		EndTime:   now.UnixMilli(),
	}, "user", queries, false)
	require.NoError(t, err)

	byKey := make(map[string]QueryResult, len(out))
	for _, r := range out {
		byKey[r.QueryKey] = r
	}
	require.Len(t, byKey, len(out), "a key must come back once")
	return byKey
}

// The engine's own failures arrive as 400: OpenObserve's search handler answers every
// error from the query engine with BAD_REQUEST, so status alone cannot tell a failed
// alternative from a rejected one.
func TestOpenObserveFallbackRounds_LaterRoundFailureIsNotAnEmptyAnswer(t *testing.T) {
	for name, tc := range map[string]struct {
		answer func(http.ResponseWriter)
		want   string
	}{
		"500":            {ooAnswerStatus(http.StatusInternalServerError, "boom"), "status 500"},
		"503":            {ooAnswerStatus(http.StatusServiceUnavailable, "no querier"), "status 503"},
		"429":            {ooAnswerStatus(http.StatusTooManyRequests, "slow down"), "status 429"},
		"engine failure": {ooAnswerStatus(http.StatusBadRequest, `{"status":"error","errorType":"bad_data","error":"task error: join"}`), "task error: join"},
		"no HTTP answer": {ooAnswerNothing, ""},
	} {
		t.Run(name, func(t *testing.T) {
			url := ooFallbackBackend(t, map[string]func(http.ResponseWriter){
				"first_family":  ooAnswerEmpty,
				"second_family": tc.answer,
			})

			got := ooFetchRounds(t, url, map[string]string{"k": `sum(first_family) or sum(second_family)`})["k"]

			require.NotNil(t, got.Error, "the second alternative failed, so empty is not an answer")
			assert.Contains(t, *got.Error, tc.want)
			assert.Contains(t, got.Note, *got.Error, "the wrapper's Note must survive with the Error")
			assert.Contains(t, got.Query, "first_family", "the first attempt's query text is kept")
			assert.Empty(t, got.Payload)
		})
	}
}

func TestOpenObserveFallbackRounds_KeyOutcomes(t *testing.T) {
	fail := ooAnswerStatus(http.StatusServiceUnavailable, "second failed")

	t.Run("a later empty round does not clear the failure", func(t *testing.T) {
		url := ooFallbackBackend(t, map[string]func(http.ResponseWriter){
			"first_family": ooAnswerEmpty, "second_family": fail, "third_family": ooAnswerEmpty,
		})
		got := ooFetchRounds(t, url, map[string]string{"k": `sum(first_family) or sum(second_family) or sum(third_family)`})["k"]
		require.NotNil(t, got.Error)
		assert.Contains(t, *got.Error, "second failed")
	})

	t.Run("samples from a later round beat an earlier failure", func(t *testing.T) {
		url := ooFallbackBackend(t, map[string]func(http.ResponseWriter){
			"first_family": ooAnswerEmpty, "second_family": fail, "third_family": ooAnswerSamples,
		})
		got := ooFetchRounds(t, url, map[string]string{"k": `sum(first_family) or sum(second_family) or sum(third_family)`})["k"]
		assert.Nil(t, got.Error)
		assert.Empty(t, got.Note)
		assert.Contains(t, got.Query, "third_family")
		require.Len(t, got.Payload, 1)
		assert.Equal(t, []float64{7}, got.Payload[0].Values)
	})

	t.Run("samples from a later round beat a first-round failure", func(t *testing.T) {
		url := ooFallbackBackend(t, map[string]func(http.ResponseWriter){
			"first_family": ooAnswerStatus(http.StatusBadGateway, "first failed"), "second_family": ooAnswerSamples,
		})
		got := ooFetchRounds(t, url, map[string]string{"k": `sum(first_family) or sum(second_family)`})["k"]
		assert.Nil(t, got.Error)
		assert.Empty(t, got.Note)
		assert.Contains(t, got.Query, "second_family")
		require.Len(t, got.Payload, 1)
	})

	t.Run("every alternative empty stays a healthy empty key", func(t *testing.T) {
		url := ooFallbackBackend(t, map[string]func(http.ResponseWriter){
			"first_family": ooAnswerEmpty, "second_family": ooAnswerEmpty,
		})
		got := ooFetchRounds(t, url, map[string]string{"k": `sum(first_family) or sum(second_family)`})["k"]
		assert.Nil(t, got.Error)
		assert.Empty(t, got.Note)
		assert.Contains(t, got.Query, "first_family")
	})

	t.Run("the first failure is the one reported", func(t *testing.T) {
		url := ooFallbackBackend(t, map[string]func(http.ResponseWriter){
			"first_family":  ooAnswerStatus(http.StatusBadGateway, "first failed"),
			"second_family": fail,
		})
		got := ooFetchRounds(t, url, map[string]string{"k": `sum(first_family) or sum(second_family)`})["k"]
		require.NotNil(t, got.Error)
		assert.Contains(t, *got.Error, "first failed")
	})

	t.Run("one key failing leaves another key's answer alone", func(t *testing.T) {
		url := ooFallbackBackend(t, map[string]func(http.ResponseWriter){
			"first_family": ooAnswerEmpty, "second_family": fail, "healthy_family": ooAnswerSamples,
		})
		got := ooFetchRounds(t, url, map[string]string{
			"failed":  `sum(first_family) or sum(second_family)`,
			"healthy": `sum(healthy_family) or sum(unasked_family)`,
		})
		require.NotNil(t, got["failed"].Error)
		assert.Nil(t, got["healthy"].Error)
		assert.Len(t, got["healthy"].Payload, 1)
	})
}

// A key the abandoned scan reads. The cAdvisor family is legitimately absent on an account
// that only has the agent's tcp family, so the failure lands on the fallback round.
func TestOpenObserveUtilisation_NetworkKeyFailureOnTheFallbackFamily(t *testing.T) {
	url := ooFallbackBackend(t, map[string]func(http.ResponseWriter){
		"container_network_receive_bytes_total":  ooAnswerEmpty,
		"container_net_tcp_bytes_received_total": ooAnswerStatus(http.StatusServiceUnavailable, "no querier"),
	})
	patches := patchOpenObserve(t, url)
	t.Cleanup(patches.Reset)

	now := time.Now()
	req := GetUtilisationTrendRequest{
		AccountId: "test",
		StartTime: now.Add(-time.Hour).UnixMilli(),
		EndTime:   now.UnixMilli(),
		Request: map[string]any{
			"workload_namespace": "ns",
			"workload_name":      "wl",
			"kind":               "deployment",
			"metrics":            []any{"network_receive_packet"},
		},
	}
	meta, err := parseRequestMetadata(req.Request)
	require.NoError(t, err)
	meta.RangeWindow, meta.Step, meta.RateWindow = promAggWindow(req.StartTime, req.EndTime)

	out, err := fetchOpenObserveUtilisation(mockRequestContext(), req, meta, "user", false)
	require.NoError(t, err)
	require.Len(t, out.Results, 1)
	require.NotNil(t, out.Results[0].Error, "a failed read must not look like a workload with no traffic")
	assert.Contains(t, *out.Results[0].Error, "status 503")
}

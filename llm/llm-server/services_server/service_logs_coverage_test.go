package services_server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// QueryLogs is where both log paths (canonical and native) reach the backend,
// so it is where a read that stopped at its limit is recognised. The agent's
// response reads the coverage from here; without it a full read looks whole.
func TestQueryLogs_Coverage(t *testing.T) {
	const returned = 3
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		logs := make([]map[string]any, 0, returned)
		for i := 0; i < returned; i++ {
			logs = append(logs, map[string]any{"timestamp": fmt.Sprintf("2026-01-15T05:3%d:00Z", i), "message": "line"})
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"logs": logs, "query": `{pod="api"}`, "provider": "loki"})
	}))
	t.Cleanup(server.Close)
	origEndpoint := config.Config.ServiceEndpoint
	t.Cleanup(func() { config.Config.ServiceEndpoint = origEndpoint })
	config.Config.ServiceEndpoint = server.URL

	// Tenant set on the context so the call does not look it up in the database.
	ctx := security.NewRequestContextForTenantAccountAdmin("test-tenant", "test-user", []string{"test-account"})
	start := time.Date(2026, 1, 15, 5, 19, 26, 0, time.UTC)
	end := time.Date(2026, 1, 15, 5, 36, 0, 0, time.UTC)
	request := LogQueryRequest{AccountId: "test-account", LogProvider: "loki", StartTime: start.UnixMilli(), EndTime: end.UnixMilli()}

	t.Run("as many lines as the limit: the read stopped there", func(t *testing.T) {
		request.Limit = returned
		resp, err := QueryLogs(*ctx, request)
		require.NoError(t, err)
		require.NotNil(t, resp.Coverage)
		assert.Equal(t, returned, resp.Coverage.Limit)
		assert.Equal(t, returned, resp.Coverage.Returned)
		assert.Equal(t, "2026-01-15T05:30:00Z", resp.Coverage.Oldest)
		assert.Equal(t, "2026-01-15T05:32:00Z", resp.Coverage.Newest)
		assert.Equal(t, "2026-01-15T05:19:26Z", resp.Coverage.RequestedStart)
		assert.Equal(t, "2026-01-15T05:36:00Z", resp.Coverage.RequestedEnd)

		encoded, err := json.Marshal(resp)
		require.NoError(t, err)
		assert.Contains(t, string(encoded), `"coverage":{"limit":3,"returned":3`, "the field the agent's response reads")
	})

	t.Run("fewer lines than the limit: nothing to say", func(t *testing.T) {
		request.Limit = returned + 1
		resp, err := QueryLogs(*ctx, request)
		require.NoError(t, err)
		assert.Len(t, resp.Logs, returned)
		assert.Nil(t, resp.Coverage)

		encoded, err := json.Marshal(resp)
		require.NoError(t, err)
		assert.NotContains(t, string(encoded), "coverage")
	})
}

// services-server sets `partial` when its backend stopped before the end of the window
// without reaching the limit (a SolarWinds search out of time). The lines are then the
// newest matches, not all of them, and the coverage must say so.
func TestQueryLogs_PartialFromServicesServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"logs":     []map[string]any{{"timestamp": "2026-01-15T05:30:00Z", "message": "line"}},
			"provider": "solarwinds",
			"partial":  true,
		})
	}))
	t.Cleanup(server.Close)
	origEndpoint := config.Config.ServiceEndpoint
	t.Cleanup(func() { config.Config.ServiceEndpoint = origEndpoint })
	config.Config.ServiceEndpoint = server.URL

	ctx := security.NewRequestContextForTenantAccountAdmin("test-tenant", "test-user", []string{"test-account"})
	resp, err := QueryLogs(*ctx, LogQueryRequest{AccountId: "test-account", LogProvider: "solarwinds", Limit: 2000})
	require.NoError(t, err)
	require.NotNil(t, resp.Coverage, "a partial read must not look whole because it is under the limit")
	assert.True(t, resp.Coverage.Partial)
	assert.Equal(t, 1, resp.Coverage.Returned)
	assert.Equal(t, 2000, resp.Coverage.Limit)
}

// services-server sends the backend's own match count (Elasticsearch `hits.total`) with the
// result. The coverage carries it so the agent can say "1,000 of 72,612", and a backend that
// returned fewer lines than the limit although more matched still gets coverage.
func TestQueryLogs_BackendTotal(t *testing.T) {
	var payload map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(payload)
	}))
	t.Cleanup(server.Close)
	origEndpoint := config.Config.ServiceEndpoint
	t.Cleanup(func() { config.Config.ServiceEndpoint = origEndpoint })
	config.Config.ServiceEndpoint = server.URL

	ctx := security.NewRequestContextForTenantAccountAdmin("test-tenant", "test-user", []string{"test-account"})
	lines := func(n int) []map[string]any {
		out := make([]map[string]any, n)
		for i := range out {
			out[i] = map[string]any{"timestamp": "2026-01-15T05:30:00Z", "message": "line"}
		}
		return out
	}

	t.Run("read at its limit: the total rides on the coverage", func(t *testing.T) {
		payload = map[string]any{"logs": lines(2), "provider": "ES", "truncated": true, "total": 72612, "total_relation": "eq"}
		resp, err := QueryLogs(*ctx, LogQueryRequest{AccountId: "test-account", Limit: 2})
		require.NoError(t, err)
		require.NotNil(t, resp.Coverage)
		require.NotNil(t, resp.Coverage.Total)
		assert.Equal(t, int64(72612), *resp.Coverage.Total)
		assert.Equal(t, "eq", resp.Coverage.TotalRelation)
	})

	t.Run("fewer lines than the limit although more matched: coverage anyway", func(t *testing.T) {
		payload = map[string]any{"logs": lines(2), "provider": "ES", "total": 10000, "total_relation": "gte"}
		resp, err := QueryLogs(*ctx, LogQueryRequest{AccountId: "test-account", Limit: 50})
		require.NoError(t, err)
		require.NotNil(t, resp.Coverage)
		assert.Equal(t, 2, resp.Coverage.Returned)
		assert.Equal(t, "gte", resp.Coverage.TotalRelation)
	})

	t.Run("everything that matched came back: nothing to say", func(t *testing.T) {
		payload = map[string]any{"logs": lines(2), "provider": "ES", "total": 2, "total_relation": "eq"}
		resp, err := QueryLogs(*ctx, LogQueryRequest{AccountId: "test-account", Limit: 50})
		require.NoError(t, err)
		assert.Nil(t, resp.Coverage)
	})

	t.Run("the read filled its limit and the exact count says that was everything", func(t *testing.T) {
		payload = map[string]any{"logs": lines(2), "provider": "ES", "total": 2, "total_relation": "eq"}
		resp, err := QueryLogs(*ctx, LogQueryRequest{AccountId: "test-account", Limit: 2})
		require.NoError(t, err)
		assert.Nil(t, resp.Coverage)
	})

	t.Run("a backend that reports no total: unchanged", func(t *testing.T) {
		payload = map[string]any{"logs": lines(2), "provider": "loki"}
		resp, err := QueryLogs(*ctx, LogQueryRequest{AccountId: "test-account", Limit: 2})
		require.NoError(t, err)
		require.NotNil(t, resp.Coverage)
		assert.Nil(t, resp.Coverage.Total)
	})
}

// A read the backend flagged partial keeps its note even when an exact total looks small:
// the backend stopped early, so its count is no proof the read was whole.
func TestWithBackendLogTotal_PartialKept(t *testing.T) {
	logs := []core.ObservabilityLog{{Timestamp: "2026-01-15T05:30:00Z"}}
	partial := core.NewPartialObservabilityLogCoverage(logs, 50, 0, 0)
	total := int64(1)
	got := core.WithBackendLogTotal(partial, logs, 50, 0, 0, &total, "eq")
	require.NotNil(t, got)
	assert.True(t, got.Partial)
	assert.Nil(t, got.Total)
}

// A count-mode answer (query_request.count) holds counts, not lines: its empty `logs` is
// not "nothing matched" and its total is not a line read that stopped short. QueryLogs
// must not send the 1000-line default (count mode refuses a limit), must carry the counts
// through, and must name the window services-server actually counted.
func TestQueryLogs_CountMode(t *testing.T) {
	var sent map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Input struct {
				Request map[string]any `json:"request"`
			} `json:"input"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
		sent = payload.Input.Request
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"mode":"count","logs":[],"query":"SELECT count()","provider":"otel_clickhouse","truncated":true,"total":412,"total_relation":"eq",
			"series":[{"metric":{"pod":"api-0"},"timestamps":[1768455600],"values":[400]},{"metric":{"pod":"api-1"},"timestamps":[1768455600],"values":[10]}],
			"series_note":"interval widened from 1m to 5m to stay within 1000 buckets per series",
			"count":{"ungrouped":2,"groups_total":3,"groups_omitted":1,"complete":true,"interval":"5m","start_time":1768452000000,"end_time":1768455600000}}`))
	}))
	t.Cleanup(server.Close)
	origEndpoint := config.Config.ServiceEndpoint
	t.Cleanup(func() { config.Config.ServiceEndpoint = origEndpoint })
	config.Config.ServiceEndpoint = server.URL

	ctx := security.NewRequestContextForTenantAccountAdmin("test-tenant", "test-user", []string{"test-account"})
	request := LogQueryRequest{
		AccountId: "test-account", LogProvider: "otel_clickhouse",
		StartTime: 1768452012345, EndTime: 1768455600000,
		QueryRequest: &LogsQueryBuilderRequest{Count: &core.LogCountRequest{GroupBy: []string{"pod"}, Interval: "1m", Limit: 2}},
	}
	resp, err := QueryLogs(*ctx, request)
	require.NoError(t, err)

	assert.EqualValues(t, 0, sent["limit"], "count mode refuses a line limit")
	queryRequest, ok := sent["query_request"].(map[string]any)
	require.True(t, ok, "the request carries no query_request: %v", sent)
	assert.Equal(t, map[string]any{"group_by": []any{"pod"}, "interval": "1m", "limit": float64(2)}, queryRequest["count"])

	assert.Equal(t, "count", resp.Mode)
	assert.Nil(t, resp.Coverage, "a count is not a line read that stopped at its limit")
	require.NotNil(t, resp.Total)
	assert.Equal(t, int64(412), *resp.Total)
	assert.Equal(t, "eq", resp.TotalRelation)
	assert.True(t, resp.Truncated)
	require.Len(t, resp.Series, 2)
	assert.Equal(t, map[string]string{"pod": "api-0"}, resp.Series[0].Metric)
	assert.Equal(t, []float64{400}, resp.Series[0].Values)
	assert.Contains(t, resp.SeriesNote, "interval widened")
	require.NotNil(t, resp.Count)
	assert.Equal(t, core.ObservabilityLogCountDetails{Ungrouped: 2, GroupsTotal: 3, GroupsOmitted: 1, Complete: true, Interval: "5m", StartTime: 1768452000000, EndTime: 1768455600000}, *resp.Count)
	assert.Equal(t, int64(1768452000000), resp.Metadata.StartTime, "the window counted, widened to whole buckets")
	assert.Equal(t, "SELECT count()", resp.Metadata.Query)
	assert.Equal(t, "otel_clickhouse", resp.Metadata.Provider)
}

// A count refused with a 200 diagnosis is a count-mode answer carrying the suggestion
// that says what to fix. The count branch returns early, so the suggestion has to be
// read before it.
func TestQueryLogs_RefusedCountKeepsItsSuggestion(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"mode":"count","logs":[],"series":[],"provider":"otel_clickhouse","suggestion":"unknown label \"team\"","count":{"complete":true}}`))
	}))
	t.Cleanup(server.Close)
	origEndpoint := config.Config.ServiceEndpoint
	t.Cleanup(func() { config.Config.ServiceEndpoint = origEndpoint })
	config.Config.ServiceEndpoint = server.URL

	ctx := security.NewRequestContextForTenantAccountAdmin("test-tenant", "test-user", []string{"test-account"})
	resp, err := QueryLogs(*ctx, LogQueryRequest{AccountId: "test-account", QueryRequest: &LogsQueryBuilderRequest{Count: &core.LogCountRequest{GroupBy: []string{"team"}}}})
	require.NoError(t, err)
	assert.Equal(t, core.LogResultModeCount, resp.Mode)
	assert.Equal(t, `unknown label "team"`, resp.Suggestion)
}

// services-server's empty-result fields reach the tool as structured data, and an older
// server that sends neither leaves them unset.
func TestQueryLogs_EmptyResultFields(t *testing.T) {
	for _, tt := range []struct {
		name          string
		body          map[string]any
		reason        string
		authoritative bool
	}{
		{"set by the source", map[string]any{"logs": []any{}, "empty_reason": "no_match", "empty_is_authoritative": true}, core.LogEmptyNoMatch, true},
		{"an older server", map[string]any{"logs": []any{}}, "", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(tt.body)
			}))
			t.Cleanup(server.Close)
			origEndpoint := config.Config.ServiceEndpoint
			t.Cleanup(func() { config.Config.ServiceEndpoint = origEndpoint })
			config.Config.ServiceEndpoint = server.URL

			ctx := security.NewRequestContextForTenantAccountAdmin("test-tenant", "test-user", []string{"test-account"})
			resp, err := QueryLogs(*ctx, LogQueryRequest{AccountId: "test-account", Limit: 100})
			require.NoError(t, err)
			assert.Equal(t, tt.reason, resp.EmptyReason)
			assert.Equal(t, tt.authoritative, resp.EmptyIsAuthoritative)
		})
	}
}

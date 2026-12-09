package agents

import (
	"encoding/json"
	"nudgebee/llm/agents/core"
	"nudgebee/llm/services_server"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #40197: what the log tools change before a read reaches the model.

func TestLogReadCoverageNote_CappedLimit(t *testing.T) {
	logs := `{"logs":[{"timestamp":"2026-01-15T05:30:48Z","message":"a"}],"coverage":{"limit":5000,"returned":5000,"requested_limit":10000}}`
	assert.True(t, strings.HasPrefix(logReadCoverageNote(logs),
		"partial read: the read stopped at its limit of 5000 lines, so the window may hold more lines than were read; 10000 lines were asked for, but the log backend caps a read at 5000;"))

	uncapped := `{"logs":[],"coverage":{"limit":1000,"returned":1000}}`
	assert.NotContains(t, logReadCoverageNote(uncapped), "were asked for")
}

func TestMakeFetchResponse_WindowNote(t *testing.T) {
	const note = "the window asked for, A to B, is shorter than 5 minutes, so the read ran over the wider window C to D around its midpoint; any data outside the window asked for comes from the widening"
	logs := `{"logs":[{"timestamp":"2026-01-15T05:30:48Z","message":"a"}],"metadata":{"limit":1000,"provider":"loki"},"window_note":"` + note + `"}`
	resp := makeFetchResponse("fetch_logs", "q", logs, flattenLogsToTabSeparated(logs), "logs_loki_1.txt", nil)
	var env map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Response[0]), &env))
	assert.Equal(t, note, env["window_note"])
	inline, _ := env["logs"].(string)
	assert.True(t, strings.HasSuffix(inline, "[... "+note+" ...]"), "the note closes the inline logs: %q", inline)

	plain := `{"logs":[{"timestamp":"2026-01-15T05:30:48Z","message":"a"}],"metadata":{"limit":1000}}`
	resp = makeFetchResponse("fetch_logs", "q", plain, flattenLogsToTabSeparated(plain), "logs_loki_2.txt", nil)
	env = nil
	require.NoError(t, json.Unmarshal([]byte(resp.Response[0]), &env))
	_, has := env["window_note"]
	assert.False(t, has, "a read over the window asked for carries no note")
}

func TestNativeQueryDefaults_OneDefaultSaidInTheResult(t *testing.T) {
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)

	// The plan no longer fills the defaults in; the execution does, once.
	plan, err := validateLogQueryPlan(core.NBAgentRequest{Query: "show checkout logs", OriginalQuery: "show checkout logs", OriginalQueryFromUser: true}, services_server.ObservabilityProvider{Provider: "loki"}, logQueryPlan{
		QueryType: "native",
		Native:    nativeLogQueryPlan{Query: `{app="checkout"}`},
	})
	require.NoError(t, err)
	start, end, limit, _, err := nativeQueryExecutionArgs(plan.Native, services_server.ObservabilityProvider{}, now)
	require.NoError(t, err)
	assert.Equal(t, now.Add(-time.Hour), start)
	assert.Equal(t, now, end)
	assert.Equal(t, 1000, limit)
	assert.Equal(t, "no start or time range was given, so the read covered the default 1h before the end: 2026-10-24T11:00:00Z to 2026-10-24T12:00:00Z; give a time range to read further back",
		nativeQueryDefaultWindowNote(plan.Native, start, end))

	assert.Empty(t, nativeQueryDefaultWindowNote(nativeLogQueryPlan{TimeRange: "30m"}, start, end))
	assert.Empty(t, nativeQueryDefaultWindowNote(nativeLogQueryPlan{StartTime: "2026-10-24T10:00:00Z"}, start, end))
}

// A read with no lines still falls back to kubectl when it carries a window
// note: the note follows the payload in the inline logs.
func TestFetchResponseIsEmpty_WithWindowNote(t *testing.T) {
	plain := `{"logs":[],"suggestion":"No logs found"}`
	assert.True(t, fetchResponseIsEmpty(makeFetchResponse("fetch_logs", "q", plain, "", "", nil)))

	noted := `{"logs":[],"suggestion":"No logs found","window_note":"the window asked for was widened"}`
	assert.True(t, fetchResponseIsEmpty(makeFetchResponse("fetch_logs", "q", noted, "", "", nil)))

	withLines := `{"logs":[{"timestamp":"2026-01-15T05:30:48Z","message":"a"}],"window_note":"the window asked for was widened"}`
	assert.False(t, fetchResponseIsEmpty(makeFetchResponse("fetch_logs", "q", withLines, "", "", nil)))
}

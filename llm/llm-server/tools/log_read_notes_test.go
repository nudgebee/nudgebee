package tools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"nudgebee/llm/config"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools/core"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #40197: what the log tools change before a read is said in the result.

func TestAnnotateLogRead_CappedLimit(t *testing.T) {
	t.Run("a read that reached the cap says the limit asked for", func(t *testing.T) {
		logs := core.ObservabilityLogResponse{Coverage: &core.ObservabilityLogCoverage{Limit: 5000, Returned: 5000}}
		annotateLogRead(&logs, fetchLogParams{}, 10000)
		assert.Equal(t, 10000, logs.Coverage.RequestedLimit)
	})
	t.Run("a read under the cap got every line, so the lowered limit is not news", func(t *testing.T) {
		logs := core.ObservabilityLogResponse{}
		annotateLogRead(&logs, fetchLogParams{}, 10000)
		assert.Nil(t, logs.Coverage)
		assert.Empty(t, logs.WindowNote)
	})
}

func TestParseFetchLogConfigs_ResetWindowIsSaid(t *testing.T) {
	end := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	p, err := parseFetchLogConfigs(map[string]any{"start_time": end.UnixMilli(), "end_time": end.UnixMilli()})
	require.NoError(t, err)
	assert.Equal(t, end.Add(-time.Hour).UnixMilli(), p.startTime)
	assert.Equal(t, "the start asked for (2026-10-24T12:00:00Z) was not before the end (2026-10-24T12:00:00Z), so the window was reset to the hour before the end: 2026-10-24T11:00:00Z to 2026-10-24T12:00:00Z", p.windowNote)

	logs := core.ObservabilityLogResponse{}
	annotateLogRead(&logs, p, 0)
	assert.Equal(t, p.windowNote, logs.WindowNote)

	p, err = parseFetchLogConfigs(map[string]any{"start_time": end.Add(-time.Hour).UnixMilli(), "end_time": end.UnixMilli()})
	require.NoError(t, err)
	assert.Empty(t, p.windowNote, "a valid window is read as asked")
}

func TestWidenedWindowNote(t *testing.T) {
	start := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	end := start.Add(time.Minute)
	wideStart, wideEnd := ExpandNarrowTimeWindow(nopDebugLogger{}, start, end)
	assert.Equal(t, "the window asked for, 2026-10-24T12:00:00Z to 2026-10-24T12:01:00Z, is shorter than 5 minutes, so the read ran over the wider window 2026-10-24T11:45:30Z to 2026-10-24T12:15:30Z around its midpoint; any data outside the window asked for comes from the widening",
		WidenedWindowNote(start, end, wideStart, wideEnd))

	sameStart, sameEnd := ExpandNarrowTimeWindow(nopDebugLogger{}, start, start.Add(time.Hour))
	assert.Empty(t, WidenedWindowNote(start, start.Add(time.Hour), sameStart, sameEnd))
}

type nopDebugLogger struct{}

func (nopDebugLogger) Debug(string, ...any) {}

func TestJoinWindowNotes(t *testing.T) {
	assert.Empty(t, JoinWindowNotes("", ""))
	assert.Equal(t, "a; b", JoinWindowNotes("a", "", "b"))
}

func TestResolveLogQueryWindow_DefaultedStartIsSaid(t *testing.T) {
	now := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	bound := func(op core.BinaryWhereClauseType, v string) core.QueryWhereClause {
		return core.QueryWhereClause{Binary: core.BinaryWhereClause{"timestamp": {op: v}}}
	}

	window, ok := ResolveLogQueryWindow(core.QueryBuilder{Where: bound(core.Lte, "2026-10-24T10:00:00Z")}, nil, now)
	require.True(t, ok)
	assert.Equal(t, "2026-10-24T09:00:00Z", window.Start.Format(time.RFC3339))
	assert.Equal(t, "the filter gave only an upper timestamp bound (2026-10-24T10:00:00Z), so the window was set to the hour before it: 2026-10-24T09:00:00Z to 2026-10-24T10:00:00Z; give a lower bound to read further back", window.Note)

	window, ok = ResolveLogQueryWindow(core.QueryBuilder{Where: core.QueryWhereClause{And: []core.QueryWhereClause{
		bound(core.Gte, "2026-10-24T08:00:00Z"), bound(core.Lte, "2026-10-24T10:00:00Z"),
	}}}, nil, now)
	require.True(t, ok)
	assert.Empty(t, window.Note, "both bounds given: nothing was defaulted")

	window, ok = ResolveLogQueryWindow(core.QueryBuilder{Where: bound(core.Gte, "2026-10-24T08:00:00Z")}, nil, now)
	require.True(t, ok)
	assert.Empty(t, window.Note, "a lone lower bound runs to now, which is what it asks for")
}

func TestReduceCILog(t *testing.T) {
	saved := config.Config.LLMServerAgentMaxLogLines
	config.Config.LLMServerAgentMaxLogLines = 100
	t.Cleanup(func() { config.Config.LLMServerAgentMaxLogLines = saved })

	var lines []string
	for i := 0; i < 50; i++ {
		lines = append(lines, "build step ok")
	}
	lines = append(lines, "ERROR: compile failed", "  at main.go:10")
	for i := 0; i < 50; i++ {
		lines = append(lines, "build step ok")
	}
	log := strings.Join(lines, "\n") + "\n"

	t.Run("error blocks kept, and the marker says of how many lines and how to read others", func(t *testing.T) {
		got := ReduceCILog(log, "gh")
		assert.True(t, strings.HasPrefix(got, "ERROR: compile failed\n  at main.go:10\nbuild step ok\n"), got)
		assert.True(t, strings.HasSuffix(got, "\n\n[... log reduced to 6 of its 102 lines (error lines with up to 5 lines after each, a repeated error once, keeping the latest errors up to 100 lines); to read other lines, pipe the gh command through grep, sed -n or tail, whose output is returned as is ...]"), got)
	})

	t.Run("no error lines: the tail is kept and the marker says so", func(t *testing.T) {
		quiet := strings.Repeat("build step ok\n", 150)
		got := ReduceCILog(quiet, "glab")
		assert.Contains(t, got, "[... log reduced to 99 of its 150 lines (no error lines were found, so the last 99 lines); to read other lines, pipe the glab command")
	})

	t.Run("nothing dropped: no marker", func(t *testing.T) {
		assert.Equal(t, "line one\nline two\n", ReduceCILog("line one\nline two\n", "gh"))
		assert.Equal(t, "", ReduceCILog("", "gh"))
	})
}

func TestNBLogToolV2_Call_SaysWhatItChangedBeforeTheRead(t *testing.T) {
	tool := &NBLogToolV2{accountId: "acc-1", logProvider: services_server.ObservabilityProvider{Provider: "loki"}}
	windowNoteOf := func(t *testing.T, data string) core.ObservabilityLogResponse {
		t.Helper()
		var doc core.ObservabilityLogResponse
		require.NoError(t, json.Unmarshal([]byte(data), &doc))
		return doc
	}

	t.Run("a widened read under its limit says it was widened", func(t *testing.T) {
		var windows [][2]time.Time
		cleanup := startLogsStubWindows(t, &windows, func(_, _ time.Time) string {
			return logsBody("2026-10-08T10:25:00Z")
		})
		defer cleanup()
		resp, err := tool.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{
			Command: `{"where":{"namespace":{"_eq":"loki"}},"start_time":"2026-10-08T10:30:00Z","end_time":"2026-10-08T10:32:00Z","limit":3}`,
		})
		require.NoError(t, err)
		assert.Equal(t, "the window asked for, 2026-10-08T10:30:00Z to 2026-10-08T10:32:00Z, is shorter than 5 minutes, so the read ran over the wider window 2026-10-08T10:16:00Z to 2026-10-08T10:46:00Z around its midpoint; any data outside the window asked for comes from the widening",
			windowNoteOf(t, resp.Data).WindowNote)
	})

	t.Run("a widened read whose coverage names the wider window says it once", func(t *testing.T) {
		var windows [][2]time.Time
		cleanup := startLogsStubWindows(t, &windows, func(_, _ time.Time) string {
			return logsBody("2026-10-08T10:20:00Z", "2026-10-08T10:31:00Z", "2026-10-08T10:45:59Z")
		})
		defer cleanup()
		resp, err := tool.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{
			Command: `{"where":{"namespace":{"_eq":"loki"}},"start_time":"2026-10-08T10:30:00Z","end_time":"2026-10-08T10:32:00Z","limit":3}`,
		})
		require.NoError(t, err)
		doc := windowNoteOf(t, resp.Data)
		require.NotNil(t, doc.Coverage)
		assert.NotEmpty(t, doc.Coverage.ReadStart)
		assert.Empty(t, doc.WindowNote)
	})

	t.Run("an end-only filter says its start was defaulted", func(t *testing.T) {
		var windows [][2]time.Time
		cleanup := startLogsStubWindows(t, &windows, func(_, _ time.Time) string { return logsBody("2026-10-08T09:30:00Z") })
		defer cleanup()
		resp, err := tool.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{
			Command: `{"where":{"_and":[{"namespace":{"_eq":"loki"}},{"timestamp":{"_lte":"2026-10-08T10:00:00Z"}}]}}`,
		})
		require.NoError(t, err)
		require.Equal(t, [][2]time.Time{{time.Date(2026, 10, 8, 9, 0, 0, 0, time.UTC), time.Date(2026, 10, 8, 10, 0, 0, 0, time.UTC)}}, windows)
		assert.Contains(t, windowNoteOf(t, resp.Data).WindowNote, "the filter gave only an upper timestamp bound (2026-10-08T10:00:00Z)")
	})

	t.Run("a limit over the Loki cap that the read reached says what was asked for", func(t *testing.T) {
		var limits []int
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var payload struct {
				Input struct {
					Request struct {
						Limit int `json:"limit"`
					} `json:"request"`
				} `json:"input"`
			}
			require.NoError(t, json.NewDecoder(r.Body).Decode(&payload))
			limits = append(limits, payload.Input.Request.Limit)
			ts := make([]string, payload.Input.Request.Limit)
			for i := range ts {
				ts[i] = "2026-10-08T10:31:00Z"
			}
			_, _ = w.Write([]byte(logsBody(ts...)))
		}))
		defer srv.Close()
		prev := config.Config.ServiceEndpoint
		config.Config.ServiceEndpoint = srv.URL
		defer func() { config.Config.ServiceEndpoint = prev }()

		resp, err := tool.Call(newTriageToolContext("acc-1"), core.NBToolCallRequest{
			Command: `{"where":{"namespace":{"_eq":"loki"}},"start_time":"2026-10-08T10:00:00Z","end_time":"2026-10-08T11:00:00Z","limit":8000}`,
		})
		require.NoError(t, err)
		assert.Equal(t, []int{lokiMaxLogLimit}, limits)
		doc := windowNoteOf(t, resp.Data)
		require.NotNil(t, doc.Coverage)
		assert.Equal(t, lokiMaxLogLimit, doc.Coverage.Limit)
		assert.Equal(t, 8000, doc.Coverage.RequestedLimit)
	})
}

func TestPipesToLineSelector(t *testing.T) {
	for cmd, want := range map[string]bool{
		`gh run view 1 --log | grep -C 15 "Error"`:          true,
		`gh run view 1 --log | grep x | head -n 40`:         true,
		`glab ci trace 9 | tail -n 200`:                     true,
		`gh run view 1 --log`:                               false,
		`gh run view 1 --log | cat`:                         false,
		`gh run view 1 --log || gh run view 1 --log-failed`: false,
		`gh run view 1 --log --jq '.jobs[] | .name'`:        false,
		`gh run view 1 --log | sort | uniq -c`:              false,
		`gh run view 1 --log | /usr/bin/grep -n "panic"`:    true,
	} {
		assert.Equal(t, want, pipesToLineSelector(cmd), cmd)
	}
}

func TestWidenedWindowNote_InvertedWindow(t *testing.T) {
	start := time.Date(2026, 10, 24, 12, 0, 0, 0, time.UTC)
	end := start.Add(-time.Hour)
	wideStart, wideEnd := ExpandNarrowTimeWindow(nopDebugLogger{}, start, end)
	assert.Equal(t, "the window asked for, 2026-10-24T12:00:00Z to 2026-10-24T11:00:00Z, ends before it starts, so the read ran over the 30 minutes around its midpoint instead: 2026-10-24T11:15:00Z to 2026-10-24T11:45:00Z",
		WidenedWindowNote(start, end, wideStart, wideEnd))
}

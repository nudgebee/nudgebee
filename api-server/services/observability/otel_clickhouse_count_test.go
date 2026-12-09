package observability

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/observability/logql2ch"
	"nudgebee/services/query"
)

// otel_clickhouse counts in ClickHouse, so its capabilities say count mode works and a
// caller (Nubi) can ask for counts instead of reading them off a page of lines.
func TestOtelClickhouseCount_AdvertisesCountMode(t *testing.T) {
	caps := getProviderCapabilities(newLogLabelCtx(), "", "otel_clickhouse", "agent", "logs")
	if !caps.SupportsLogCount {
		t.Fatal("otel_clickhouse does not report supports_log_count")
	}
}

// otelCountRequest is a count-mode request on otel_clickhouse over countTestStart–End,
// filtered to namespace demo.
func otelCountRequest(count LogCountRequest) FetchLogRequest {
	req := countTestRequest(count)
	req.LogProvider, req.LogProviderSource = "otel_clickhouse", "agent"
	req.QueryRequest.Where = query.QueryWhereClause{Binary: query.BinaryWhereClause{"namespace": {query.Eq: "demo"}}}
	return req
}

func countRows(cols []string, rows ...[]any) RawTraceResult {
	return RawTraceResult{Columns: cols, Rows: rows}
}

// isCount, isSummary and isTop tell the three count statements apart.
func isCount(sql string) bool {
	return !strings.Contains(sql, "uniqExact") && !strings.Contains(sql, "NOT u") && !strings.Contains(sql, "DISTINCT")
}
func isSummary(sql string) bool { return strings.Contains(sql, "uniqExactIf") }
func isTop(sql string) bool     { return strings.Contains(sql, "\n  AND NOT u") }

const otelCountSettings = " SETTINGS max_execution_time = 30 FORMAT JSONCompact"

func TestOtelClickhouseCount_TotalOnly(t *testing.T) {
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns, rows: countRows([]string{"v"}, []any{"42"})}
	withFakeOtelLogs(t, f)
	res, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, otelCountRequest(LogCountRequest{}))
	require.NoError(t, err)
	require.Len(t, f.sqls, 1)
	assert.True(t, strings.HasPrefix(f.sqls[0], "SELECT count() AS v\nFROM otel_logs\nWHERE "), f.sqls[0])
	assert.Contains(t, f.sqls[0], "\n  AND (namespace = 'demo')")
	require.NotNil(t, res.Total)
	assert.Equal(t, int64(42), *res.Total)
	assert.Equal(t, "eq", res.TotalRelation)
	// One series with no labels, at the window's end, as Elasticsearch and Loki answer.
	assert.Equal(t, []Result{{Metric: map[string]string{}, Timestamps: []int64{countTestEnd / 1000}, Values: []float64{42}}}, res.Series)
	assert.True(t, res.Count.Complete)
	assert.False(t, res.Truncated)
}

func TestOtelClickhouseCount_GroupedByPod(t *testing.T) {
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns, rows: countRows([]string{"g0", "v"},
		[]any{"api", "120"}, []any{"worker", float64(30)}, []any{"", "7"})}
	withFakeOtelLogs(t, f)
	res, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, otelCountRequest(LogCountRequest{GroupBy: []string{"pod"}}))
	require.NoError(t, err)
	assert.Equal(t, int64(157), *res.Total)
	assert.Equal(t, int64(7), res.Count.Ungrouped, "the row with no pod is ungrouped")
	require.Len(t, res.Series, 2)
	end := countTestEnd / 1000
	assert.Equal(t, Result{Metric: map[string]string{"pod": "api"}, Timestamps: []int64{end}, Values: []float64{120}}, res.Series[0])
	assert.Equal(t, "worker", res.Series[1].Metric["pod"])
	assert.Equal(t, 2, res.Count.GroupsTotal)
	assert.True(t, res.Count.Complete)
}

// With two labels the any-empty fold sends every line missing either one to a single
// row of empty values: it is Ungrouped and makes no group.
func TestOtelClickhouseCount_TwoLabelsFoldEmpty(t *testing.T) {
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns, rows: countRows([]string{"g0", "g1", "v"},
		[]any{"api", "c1", "10"}, []any{"", "", "4"}, []any{"api", "c2", "3"})}
	withFakeOtelLogs(t, f)
	res, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, otelCountRequest(LogCountRequest{GroupBy: []string{"pod", "container"}}))
	require.NoError(t, err)
	assert.Equal(t, int64(17), *res.Total)
	assert.Equal(t, int64(4), res.Count.Ungrouped)
	require.Len(t, res.Series, 2)
	assert.Equal(t, map[string]string{"pod": "api", "container": "c1"}, res.Series[0].Metric)
	assert.Equal(t, map[string]string{"pod": "api", "container": "c2"}, res.Series[1].Metric)
}

func TestOtelClickhouseCount_IntervalBuckets(t *testing.T) {
	at := func(h, m int) int64 { return time.Date(2026, 10, 22, h, m, 0, 0, time.UTC).Unix() }
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns, rows: countRows([]string{"g0", "t", "v"},
		[]any{"api", strconv.FormatInt(at(9, 0), 10), "5"},
		[]any{"api", strconv.FormatInt(at(9, 20), 10), "3"},
		[]any{"worker", strconv.FormatInt(at(10, 0), 10), "2"},
		[]any{"", strconv.FormatInt(at(9, 10), 10), "1"})}
	withFakeOtelLogs(t, f)
	res, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, otelCountRequest(LogCountRequest{GroupBy: []string{"pod"}, Interval: "10m"}))
	require.NoError(t, err)
	require.Len(t, f.sqls, 1)
	assert.Contains(t, f.sqls[0], "intDiv(toUnixTimestamp64Nano(Timestamp), 600000000000) * 600 AS t")
	// 09:07–10:03 widened to 09:00–10:10: seven buckets, each stamped at its start.
	assert.Contains(t, f.sqls[0], fmt.Sprintf("fromUnixTimestamp64Nano(toInt64(%d))", at(9, 0)*1_000_000_000))
	assert.Contains(t, f.sqls[0], fmt.Sprintf("fromUnixTimestamp64Nano(toInt64(%d))", at(10, 10)*1_000_000_000))
	stamps := []int64{at(9, 0), at(9, 10), at(9, 20), at(9, 30), at(9, 40), at(9, 50), at(10, 0)}
	require.Len(t, res.Series, 2)
	assert.Equal(t, Result{Metric: map[string]string{"pod": "api"}, Timestamps: stamps, Values: []float64{5, 0, 3, 0, 0, 0, 0}}, res.Series[0])
	assert.Equal(t, []float64{0, 0, 0, 0, 0, 0, 2}, res.Series[1].Values)
	assert.Equal(t, int64(11), *res.Total)
	assert.Equal(t, int64(1), res.Count.Ungrouped)
	assert.Equal(t, "10m", res.Count.Interval)
}

// The plan is the statement that runs: what the answer reports as its query is what
// ClickHouse was sent, with only the time limit and the output format added.
func TestOtelClickhouseCount_PlanIsWhatRuns(t *testing.T) {
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns, rows: countRows([]string{"g0", "g1", "t", "v"})}
	withFakeOtelLogs(t, f)
	s := &OtelClickhouseLogSource{}
	for _, interval := range []time.Duration{0, 10 * time.Minute} {
		for _, groupBy := range [][]string{nil, {"pod"}, {"pod", "namespace"}} {
			q := LogCountQuery{Request: otelCountRequest(LogCountRequest{}), GroupBy: groupBy, Interval: interval, Limit: 100}
			q.Request.StartTime = time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC).UnixMilli()
			plan, err := s.PlanLogCount(otelLogsCtx(), q)
			require.NoError(t, err)
			require.Len(t, plan.Queries, 1)
			f.sqls = nil
			_, err = s.RunLogCount(otelLogsCtx(), q, plan)
			require.NoError(t, err)
			require.Len(t, f.sqls, 1)
			assert.Equal(t, plan.Queries[0]+otelCountSettings, f.sqls[0], "interval %v, group_by %v", interval, groupBy)
		}
	}
}

func TestOtelClickhouseCount_RefusesAPlanOfTheWrongShape(t *testing.T) {
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns}
	withFakeOtelLogs(t, f)
	q := LogCountQuery{Request: otelCountRequest(LogCountRequest{}), Limit: 100}
	for _, plan := range []LogCountPlan{{}, {Queries: []string{"SELECT 1", "SELECT 2"}}} {
		_, err := (&OtelClickhouseLogSource{}).RunLogCount(otelLogsCtx(), q, plan)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "has 1 query")
	}
	assert.Empty(t, f.sqls)
}

// Count mode on the action path has no caller deadline and no Timeout, so each count
// statement asks ClickHouse to stop at the source's own 30s; a caller Timeout wins.
func TestOtelClickhouseCount_StopsInClickHouseAtTheBudget(t *testing.T) {
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns, rows: countRows([]string{"v"}, []any{"1"})}
	withFakeOtelLogs(t, f)
	_, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, otelCountRequest(LogCountRequest{}))
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(f.lastSQL(), otelCountSettings), f.lastSQL())

	req := otelCountRequest(LogCountRequest{})
	req.Timeout = 10 * time.Second
	_, err = fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, req)
	require.NoError(t, err)
	assert.True(t, strings.HasSuffix(f.lastSQL(), " SETTINGS max_execution_time = 10 FORMAT JSONCompact"), f.lastSQL())
}

// A statement ClickHouse stopped at max_execution_time is a backend failure, not a
// request the caller must fix: it is not a *logql2ch.Error, and ClickHouse's own words
// come through.
func TestOtelClickhouseCount_TimeoutIsABackendError(t *testing.T) {
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns,
		err: errors.New("clickhouse: HTTP 500: Code: 159. DB::Exception: Timeout exceeded: elapsed 30.000412 seconds, maximum: 30. (TIMEOUT_EXCEEDED)")}
	withFakeOtelLogs(t, f)
	_, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, otelCountRequest(LogCountRequest{GroupBy: []string{"pod"}}))
	require.Error(t, err)
	var te *logql2ch.Error
	assert.False(t, errors.As(err, &te), "a timeout is not a translator refusal: %v", err)
	assert.Contains(t, err.Error(), "TIMEOUT_EXCEEDED")
	assert.Len(t, f.sqls, 1, "no retry, no fallback")
}

func TestOtelClickhouseCount_ReadonlyUserRunsWithoutSettings(t *testing.T) {
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns}
	withFakeOtelLogs(t, f)
	f.answer = func(sql string) (RawTraceResult, error) {
		if strings.Contains(sql, " SETTINGS max_execution_time") {
			return RawTraceResult{}, errors.New("Code: 164. DB::Exception: Cannot modify 'max_execution_time' setting in readonly mode. (READONLY)")
		}
		return countRows([]string{"g0", "v"}, []any{"api", "3"}), nil
	}
	res, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, otelCountRequest(LogCountRequest{GroupBy: []string{"pod"}}))
	require.NoError(t, err)
	assert.Equal(t, int64(3), *res.Total)
	require.Len(t, f.sqls, 2, "refused once, then run without SETTINGS")
	assert.Equal(t, strings.TrimSuffix(f.sqls[0], otelCountSettings)+" FORMAT JSONCompact", f.sqls[1])
}

// Count mode on ClickHouse refuses a window past 30 days before any SQL runs, as every
// other ClickHouse path does. The bound has a bucket of slack at each edge, because the
// framework widens the requested window to whole buckets before the source sees it.
func TestOtelClickhouseCount_WindowCap(t *testing.T) {
	day0 := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)

	t.Run("30 days widened to 31 by 1d buckets is counted", func(t *testing.T) {
		f := &fakeOtelLogsExec{probeCols: runnerLabelColumns, rows: countRows([]string{"t", "v"})}
		withFakeOtelLogs(t, f)
		req := otelCountRequest(LogCountRequest{Interval: "1d"})
		req.StartTime = day0.Add(time.Second).UnixMilli()
		req.EndTime = day0.Add(30*24*time.Hour + time.Second).UnixMilli()
		res, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, req)
		require.NoError(t, err)
		assert.Equal(t, day0.UnixMilli(), res.Count.StartTime)
		assert.Equal(t, day0.Add(31*24*time.Hour).UnixMilli(), res.Count.EndTime)
		require.NotEmpty(t, f.sqls)
		assert.True(t, isCount(f.sqls[0]), f.sqls[0])
	})

	t.Run("31 days with no interval is refused before any SQL", func(t *testing.T) {
		f := &fakeOtelLogsExec{probeCols: runnerLabelColumns}
		withFakeOtelLogs(t, f)
		req := otelCountRequest(LogCountRequest{})
		req.StartTime = day0.UnixMilli()
		req.EndTime = day0.Add(31 * 24 * time.Hour).UnixMilli()
		_, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, req)
		var te *logql2ch.Error
		require.True(t, errors.As(err, &te), "err = %v", err)
		assert.Equal(t, logql2ch.KindBadRequest, te.Kind)
		assert.Contains(t, err.Error(), "longer than 30 days")
		assert.Empty(t, f.sqls, "only the schema probe may run")

		_, err = previewLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, req)
		assert.True(t, errors.As(err, &te), "logs_get_query refuses it too: %v", err)
	})
}

func TestOtelClickhouseCount_GroupByRefusals(t *testing.T) {
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns}
	withFakeOtelLogs(t, f)
	for name, kind := range map[string]logql2ch.ErrorKind{"cluster": logql2ch.KindUnknownLabel, "log": logql2ch.KindBadRequest} {
		_, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, otelCountRequest(LogCountRequest{GroupBy: []string{name}}))
		var te *logql2ch.Error
		require.True(t, errors.As(err, &te), "%s: err = %v", name, err)
		assert.Equal(t, kind, te.Kind, name)
	}
	assert.Empty(t, f.sqls)
}

// A zero count is diagnosed before it is returned. level's values come from the closed
// set without SQL, so the diagnosis costs the namespace listing over seven days and no
// Body-regex scan.
func TestOtelClickhouseCount_ZeroTotalIsDiagnosedCheaply(t *testing.T) {
	f := &fakeOtelLogsExec{} // no label columns: the expression schema, where level is a Body regex
	withFakeOtelLogs(t, f)
	f.answer = func(sql string) (RawTraceResult, error) {
		if strings.HasPrefix(sql, "SELECT DISTINCT") {
			return countRows([]string{"v"}, []any{"demo"}), nil
		}
		return countRows([]string{"v"}, []any{"0"}), nil
	}
	req := otelCountRequest(LogCountRequest{})
	req.QueryRequest.Where = query.QueryWhereClause{Binary: query.BinaryWhereClause{
		"namespace": {query.Eq: "demo"},
		"level":     {query.In: []any{"error", "critical"}},
	}}
	res, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, req)
	require.NoError(t, err)
	assert.Equal(t, int64(0), *res.Total)
	assert.Empty(t, res.Suggestion, "both values exist")

	require.Len(t, f.sqls, 2, "the count, then the namespace listing: %q", f.sqls)
	assert.True(t, isCount(f.sqls[0]), f.sqls[0])
	nsExpr, _ := logql2ch.LabelExpr("namespace", logql2ch.SchemaExpressions)
	assert.True(t, strings.HasPrefix(f.sqls[1], "SELECT DISTINCT "+nsExpr+" AS v FROM otel_logs WHERE "), f.sqls[1])
	weekBefore := (countTestEnd - valueValidationLookback*1000) * 1_000_000
	assert.Contains(t, f.sqls[1], fmt.Sprintf("Timestamp >= fromUnixTimestamp64Nano(toInt64(%d))", weekBefore), "seven days back")
	assert.Contains(t, f.sqls[1], "LIMIT 1000")
	assert.NotContains(t, f.sqls[1], "match(Body", "the listing does not read the line")
}

// overflowRows is a Count answer past the row budget: MaxCountRows+1 cells, largest
// first, with the ungrouped fold row third.
func overflowRows(interval bool) RawTraceResult {
	cols := []string{"g0", "v"}
	if interval {
		cols = []string{"g0", "t", "v"}
	}
	out := RawTraceResult{Columns: cols}
	for i := range logql2ch.MaxCountRows + 1 {
		pod := fmt.Sprintf("pod-%05d", i)
		if i == 2 {
			pod = ""
		}
		v := strconv.Itoa(100000 - i)
		if interval {
			out.Rows = append(out.Rows, []any{pod, strconv.FormatInt(countTestStart/1000, 10), v})
		} else {
			out.Rows = append(out.Rows, []any{pod, v})
		}
	}
	return out
}

var otelSummaryRow = countRows([]string{"total", "ungrouped", "groups"}, []any{"900000", "1234", "60000"})

// Past the row budget the answer is incomplete, as on ES and Loki: exact totals from
// CountSummary and the largest groups from CountTop, which run after the reported
// query and are not in the plan.
func TestOtelClickhouseCount_OverflowWithInterval(t *testing.T) {
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns}
	withFakeOtelLogs(t, f)
	start := time.Date(2026, 10, 22, 9, 0, 0, 0, time.UTC).Unix()
	f.answer = func(sql string) (RawTraceResult, error) {
		switch {
		case isSummary(sql):
			return otelSummaryRow, nil
		case isTop(sql):
			top := countRows([]string{"g0", "t", "v"})
			for i := range 5 {
				top.Rows = append(top.Rows, []any{fmt.Sprintf("top-%d", i), strconv.FormatInt(start, 10), strconv.Itoa(5000 - i)})
			}
			return top, nil
		}
		return overflowRows(true), nil
	}
	req := otelCountRequest(LogCountRequest{GroupBy: []string{"pod"}, Interval: "10m", Limit: 5})
	res, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, req)
	require.NoError(t, err)

	require.Len(t, f.sqls, 3, "Count, CountSummary, CountTop")
	assert.True(t, isCount(f.sqls[0]) && strings.Contains(f.sqls[0], "ORDER BY v DESC") && strings.Contains(f.sqls[0], "LIMIT 50001"), f.sqls[0])
	assert.True(t, isSummary(f.sqls[1]), f.sqls[1])
	assert.True(t, isTop(f.sqls[2]) && strings.Contains(f.sqls[2], "LIMIT 5)"), f.sqls[2])

	preview, err := previewLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, req)
	require.NoError(t, err)
	assert.Equal(t, preview.Query, res.Query, "the reported query is the plan")
	assert.Equal(t, res.Query+otelCountSettings, f.sqls[0], "and is what ran first")

	assert.Equal(t, int64(900000), *res.Total)
	assert.Equal(t, "eq", res.TotalRelation, "the total is CountSummary's exact count")
	assert.Equal(t, int64(1234), res.Count.Ungrouped)
	assert.Equal(t, 60000, res.Count.GroupsTotal)
	assert.Equal(t, 60000-5, res.Count.GroupsOmitted)
	assert.False(t, res.Count.Complete)
	assert.True(t, res.Truncated)
	assert.Empty(t, res.Suggestion)
	require.Len(t, res.Series, 5)
	assert.Equal(t, "top-0", res.Series[0].Metric["pod"])
}

// Without an interval the Count's own rows are one per group, largest first, so the
// top groups are read off them and only CountSummary runs.
func TestOtelClickhouseCount_OverflowWithoutInterval(t *testing.T) {
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns}
	withFakeOtelLogs(t, f)
	f.answer = func(sql string) (RawTraceResult, error) {
		if isSummary(sql) {
			return otelSummaryRow, nil
		}
		return overflowRows(false), nil
	}
	res, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, otelCountRequest(LogCountRequest{GroupBy: []string{"pod"}, Limit: 3}))
	require.NoError(t, err)
	require.Len(t, f.sqls, 2, "Count, CountSummary")
	assert.True(t, isCount(f.sqls[0]), f.sqls[0])
	assert.True(t, isSummary(f.sqls[1]), f.sqls[1])
	require.Len(t, res.Series, 3)
	var pods []string
	for _, s := range res.Series {
		pods = append(pods, s.Metric["pod"])
	}
	assert.Equal(t, []string{"pod-00000", "pod-00001", "pod-00003"}, pods, "the fold row is not a group")
	assert.Equal(t, int64(900000), *res.Total)
	assert.Equal(t, int64(1234), res.Count.Ungrouped)
	assert.Equal(t, 60000, res.Count.GroupsTotal)
	assert.False(t, res.Count.Complete)
}

// CountTop returns at most k groups × buckets rows, so k drops to MaxCountRows/buckets
// when the caller's limit times the buckets would pass the row budget: 1000 buckets
// keep 50 groups, and groups_omitted stays exact.
func TestOtelClickhouseCount_LimitLoweredToTheRowBudget(t *testing.T) {
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns}
	withFakeOtelLogs(t, f)
	start := time.Date(2026, 10, 22, 0, 0, 0, 0, time.UTC)
	f.answer = func(sql string) (RawTraceResult, error) {
		switch {
		case isSummary(sql):
			return countRows([]string{"total", "ungrouped", "groups"}, []any{"500000", "0", "80"}), nil
		case isTop(sql):
			top := countRows([]string{"g0", "t", "v"})
			for i := range 50 {
				top.Rows = append(top.Rows, []any{fmt.Sprintf("top-%02d", i), strconv.FormatInt(start.Unix(), 10), strconv.Itoa(1000 - i)})
			}
			return top, nil
		}
		return overflowRows(true), nil
	}
	req := otelCountRequest(LogCountRequest{GroupBy: []string{"pod"}, Interval: "1m", Limit: 100})
	req.StartTime = start.UnixMilli()
	req.EndTime = start.Add(1000 * time.Minute).UnixMilli()
	res, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, req)
	require.NoError(t, err)
	require.Len(t, f.sqls, 3)
	assert.Contains(t, f.sqls[2], "LIMIT 50)", "k = 50000 / 1000 buckets")
	assert.Len(t, res.Series, 50)
	assert.Equal(t, 80, res.Count.GroupsTotal)
	assert.Equal(t, 80-50, res.Count.GroupsOmitted)
}

// The fallback reads the window again, so when the Count alone used more than half a
// statement's budget it is refused instead of started: its scans would be stopped by
// max_execution_time after the caller gave up on them.
func TestOtelClickhouseCount_OverflowWithNoTimeLeftIsRefused(t *testing.T) {
	f := &fakeOtelLogsExec{probeCols: runnerLabelColumns}
	withFakeOtelLogs(t, f)
	now := time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC)
	prev := otelCountNow
	otelCountNow = func() time.Time { return now }
	t.Cleanup(func() { otelCountNow = prev })
	f.answer = func(string) (RawTraceResult, error) {
		now = now.Add(20 * time.Second)
		return overflowRows(true), nil
	}
	_, err := fetchLogCount(newLogLabelCtx(), &OtelClickhouseLogSource{}, otelCountRequest(LogCountRequest{GroupBy: []string{"pod"}, Interval: "10m"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "more than 50000 (group, bucket) cells and no time left to rank them; use a larger interval or a narrower where")
	assert.Len(t, f.sqls, 1, "no fallback statement was started")
}

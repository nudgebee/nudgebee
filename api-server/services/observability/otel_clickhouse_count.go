package observability

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"nudgebee/services/observability/logql2ch"
	"nudgebee/services/security"
)

// Count mode (log_count.go) on the agent's ClickHouse (LogCountSource). One statement,
// logql2ch.Count, counts every (group, bucket) cell of the where-clause over the window;
// lines with an empty group label fold into one ungrouped cell, so Total, Ungrouped and
// the groups all come from the same scan.
//
// Each statement runs through s.run, so it asks ClickHouse to stop at the statement's
// budget (max_execution_time). On the logs_list action path the context carries no
// deadline and the request no Timeout, so that budget is the source's otelLogsTimeout
// (30s) per statement: a count that needs longer fails as a backend error
// (TIMEOUT_EXCEEDED), not as a request to fix. On an agent whose reader user is
// readonly=1 the statement runs again without the setting and is bounded only by our
// wait.

var _ LogCountSource = (*OtelClickhouseLogSource)(nil)

// otelCountNow is the clock RunLogCount times the count with; a var so tests can move it.
var otelCountNow = time.Now

// ResolveGroupByFields implements LogCountSource: the translator's labels group as
// they are named; the log line and anything else are refused (logql2ch.CheckGroupBy).
func (s *OtelClickhouseLogSource) ResolveGroupByFields(_ *security.RequestContext, _ LogCountQuery, names []string) ([]string, error) {
	if err := logql2ch.CheckGroupBy(names); err != nil {
		return nil, fmt.Errorf("otel_clickhouse: %w", err)
	}
	return append([]string(nil), names...), nil
}

// PlanLogCount implements LogCountSource. A window past 30 days (plus the bucket
// edges) is refused here, before any SQL runs, so logs_get_query refuses it too.
func (s *OtelClickhouseLogSource) PlanLogCount(ctx *security.RequestContext, q LogCountQuery) (LogCountPlan, error) {
	in, err := otelCountInput(ctx, q)
	if err != nil {
		return LogCountPlan{}, err
	}
	sql, err := logql2ch.Count(in)
	if err != nil {
		return LogCountPlan{}, fmt.Errorf("otel_clickhouse: %w", err)
	}
	return LogCountPlan{Queries: []string{sql}}, nil
}

// RunLogCount implements LogCountSource. It runs the planned Count; when its rows fit
// (at most logql2ch.MaxCountRows cells) they are the whole answer.
//
// Past that, the answer is incomplete, as on Elasticsearch and Loki: exact Total,
// Ungrouped and GroupsTotal, and the largest groups. It no longer comes from the
// reported query (plan.Queries[0]) but from statements that run after it and are not
// in the plan, as with Loki's top-groups fallback:
//   - CountSummary gives the totals and the exact number of groups;
//   - without an interval, the Count's own rows are one per group, largest first, so
//     the top groups are read off them; with one, CountTop counts the buckets of the
//     k largest groups.
//
// Re-running the reported query returns, deterministically, the MaxCountRows+1
// largest (group, bucket) cells. With an interval those cells are not the groups
// shown, and their sum is neither Total nor the shown groups' sum.
//
// k is q.Limit, lowered to MaxCountRows/buckets when Limit × buckets would pass the
// row budget (1000 buckets keep 50 groups); groups_omitted stays exact because
// GroupsTotal is. The fallback reads the window again (CountTop with an interval
// twice), so when the Count alone took more than half a statement's budget the
// fallback is refused rather than started: its scans would be stopped by
// max_execution_time after the caller stopped waiting for them.
func (s *OtelClickhouseLogSource) RunLogCount(ctx *security.RequestContext, q LogCountQuery, plan LogCountPlan) (LogCountRows, error) {
	if len(plan.Queries) != 1 {
		return LogCountRows{}, fmt.Errorf("otel_clickhouse: a count plan has 1 query, got %d", len(plan.Queries))
	}
	in, err := otelCountInput(ctx, q)
	if err != nil {
		return LogCountRows{}, err
	}
	account, timeout := q.Request.AccountId, q.Request.Timeout
	started := otelCountNow()
	raw, err := s.run(ctx, account, plan.Queries[0], timeout)
	if err != nil {
		return LogCountRows{}, err
	}
	interval := q.Interval > 0
	if len(raw.Rows) <= logql2ch.MaxCountRows {
		rows, err := otelCountRows(raw, q.GroupBy, interval, q.Request.EndTime)
		if err != nil {
			return LogCountRows{}, err
		}
		rows.GroupsTotal, rows.Complete = len(rows.Groups), true
		return rows, nil
	}

	// More cells than the row budget: only a grouped count gets here, since an
	// ungrouped one has at most one row per bucket.
	if len(q.GroupBy) == 0 {
		return LogCountRows{}, fmt.Errorf("otel_clickhouse: the count returned more than %d rows", logql2ch.MaxCountRows)
	}
	if elapsed := otelCountNow().Sub(started); 2*elapsed > otelStatementBudget(ctx, timeout) {
		return LogCountRows{}, fmt.Errorf("otel_clickhouse: more than %d (group, bucket) cells and no time left to rank them; use a larger interval or a narrower where", logql2ch.MaxCountRows)
	}
	summarySQL, err := logql2ch.CountSummary(in)
	if err != nil {
		return LogCountRows{}, fmt.Errorf("otel_clickhouse: %w", err)
	}
	summary, err := s.run(ctx, account, summarySQL, timeout)
	if err != nil {
		return LogCountRows{}, err
	}
	rows, err := otelCountSummary(summary)
	if err != nil {
		return LogCountRows{}, err
	}

	if !interval {
		top, err := otelCountRows(raw, q.GroupBy, false, q.Request.EndTime)
		if err != nil {
			return LogCountRows{}, err
		}
		if q.Limit > 0 && len(top.Groups) > q.Limit {
			top.Groups = top.Groups[:q.Limit]
		}
		rows.Groups = top.Groups
		return rows, nil
	}
	buckets := max(int((q.Request.EndTime-q.Request.StartTime)/q.Interval.Milliseconds()), 1)
	k := max(min(q.Limit, logql2ch.MaxCountRows/buckets), 1)
	topSQL, err := logql2ch.CountTop(in, k)
	if err != nil {
		return LogCountRows{}, fmt.Errorf("otel_clickhouse: %w", err)
	}
	topRaw, err := s.run(ctx, account, topSQL, timeout)
	if err != nil {
		return LogCountRows{}, err
	}
	// k × buckets is within the row budget, so this cannot happen; it guards the
	// arithmetic above.
	if len(topRaw.Rows) > logql2ch.MaxCountRows {
		return LogCountRows{}, fmt.Errorf("otel_clickhouse: the largest %d groups returned more than %d rows", k, logql2ch.MaxCountRows)
	}
	top, err := otelCountRows(topRaw, q.GroupBy, true, q.Request.EndTime)
	if err != nil {
		return LogCountRows{}, err
	}
	rows.Groups = top.Groups
	return rows, nil
}

// otelCountInput is the count's statement input, shared by PlanLogCount and RunLogCount.
// The window is the request's, already aligned to the interval; q.Request.Query is only
// GetQuery's display form of the where-clause and is ignored (count mode refuses a
// hand-written query).
func otelCountInput(ctx *security.RequestContext, q LogCountQuery) (logql2ch.CountInput, error) {
	if q.Request.AccountId == "" {
		return logql2ch.CountInput{}, fmt.Errorf("otel_clickhouse: account ID is required")
	}
	table := otelLogsTableFor(q.Request.AccountId)
	schema := otelLogsSchema(ctx, q.Request.AccountId, table)
	in := logql2ch.CountInput{
		Table: table, Schema: schema,
		Start: time.UnixMilli(q.Request.StartTime), End: time.UnixMilli(q.Request.EndTime),
		GroupBy: q.GroupBy, Interval: q.Interval,
	}
	if hasWhereData(q.Request.QueryRequest.Where) {
		cond, err := logql2ch.WhereCond(q.Request.QueryRequest.Where, schema)
		if err != nil {
			return logql2ch.CountInput{}, fmt.Errorf("otel_clickhouse: %w", err)
		}
		in.Filters = []logql2ch.Cond{cond}
	}
	return in, nil
}

// otelStatementBudget is how long s.run lets the next statement take: the caller's
// timeout, or the context's remaining time when that is shorter, or otelLogsTimeout
// when neither is set.
func otelStatementBudget(ctx *security.RequestContext, timeout time.Duration) time.Duration {
	runCtx := ctx.GetContext()
	if runCtx == nil {
		runCtx = context.Background()
	}
	deadline, hasDeadline := runCtx.Deadline()
	if !hasDeadline {
		if timeout <= 0 {
			return otelLogsTimeout
		}
		return timeout
	}
	if left := time.Until(deadline); timeout <= 0 || left < timeout {
		return left
	}
	return timeout
}

// otelCountRows reads Count's (or CountTop's) rows: g0..gN, t when there is an
// interval, and v. A row whose group columns are all empty is the any-empty fold and
// is counted in Ungrouped; the others fold into one series per label tuple, each point
// stamped at its bucket's start, or at the window's end without an interval. With no
// group_by there is one series with no labels, as Elasticsearch and Loki return.
func otelCountRows(raw RawTraceResult, groupBy []string, interval bool, endMs int64) (LogCountRows, error) {
	col := map[string]int{}
	for i, c := range raw.Columns {
		col[c] = i
	}
	gIdx := make([]int, len(groupBy))
	for i := range groupBy {
		idx, ok := col["g"+strconv.Itoa(i)]
		if !ok {
			return LogCountRows{}, fmt.Errorf("otel_clickhouse: unexpected count columns %v", raw.Columns)
		}
		gIdx[i] = idx
	}
	vIdx, okV := col["v"]
	tIdx, okT := col["t"]
	if !okV || (interval && !okT) {
		return LogCountRows{}, fmt.Errorf("otel_clickhouse: unexpected count columns %v", raw.Columns)
	}

	var rows LogCountRows
	groups := map[string]*Result{}
	var order []string
	group := func(key string, labels map[string]string) *Result {
		g, ok := groups[key]
		if !ok {
			g = &Result{Metric: labels}
			groups[key] = g
			order = append(order, key)
		}
		return g
	}
	if len(groupBy) == 0 {
		group("", map[string]string{})
	}
	for _, r := range raw.Rows {
		v, err := strconv.ParseInt(cellString(r, vIdx), 10, 64)
		if err != nil {
			return LogCountRows{}, fmt.Errorf("otel_clickhouse: bad count %v", cellString(r, vIdx))
		}
		rows.Total += v
		values := make([]string, len(gIdx))
		labels := make(map[string]string, len(gIdx))
		for i, idx := range gIdx {
			values[i] = cellString(r, idx)
			if values[i] != "" {
				labels[groupBy[i]] = values[i]
			}
		}
		if len(groupBy) > 0 && len(labels) == 0 {
			rows.Ungrouped += v
			continue
		}
		ts := endMs / 1000
		if interval {
			if ts, err = strconv.ParseInt(cellString(r, tIdx), 10, 64); err != nil {
				return LogCountRows{}, fmt.Errorf("otel_clickhouse: bad bucket %v", cellString(r, tIdx))
			}
		}
		g := group(strings.Join(values, "\x00"), labels)
		g.Timestamps = append(g.Timestamps, ts)
		g.Values = append(g.Values, float64(v))
	}
	rows.Groups = make([]Result, 0, len(order))
	for _, key := range order {
		rows.Groups = append(rows.Groups, *groups[key])
	}
	return rows, nil
}

// otelCountSummary reads CountSummary's one row into an incomplete answer's totals.
func otelCountSummary(raw RawTraceResult) (LogCountRows, error) {
	col := map[string]int{}
	for i, c := range raw.Columns {
		col[c] = i
	}
	if len(raw.Rows) != 1 {
		return LogCountRows{}, fmt.Errorf("otel_clickhouse: the count summary returned %d rows, want 1", len(raw.Rows))
	}
	var n [3]int64
	for i, name := range []string{"total", "ungrouped", "groups"} {
		idx, ok := col[name]
		if !ok {
			return LogCountRows{}, fmt.Errorf("otel_clickhouse: unexpected count summary columns %v", raw.Columns)
		}
		v, err := strconv.ParseInt(cellString(raw.Rows[0], idx), 10, 64)
		if err != nil {
			return LogCountRows{}, fmt.Errorf("otel_clickhouse: bad %s %v", name, cellString(raw.Rows[0], idx))
		}
		n[i] = v
	}
	return LogCountRows{Total: n[0], Ungrouped: n[1], GroupsTotal: int(n[2]), Complete: false}, nil
}

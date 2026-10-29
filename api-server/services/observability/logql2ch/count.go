package logql2ch

import (
	"fmt"
	"strings"
	"time"
)

// Count mode (observability's LogCountSource): the number of lines matching a
// canonical where-clause, per group and per time bucket, counted by ClickHouse.
//
// It is a second counting renderer beside metricQuery, on purpose. metricQuery
// answers hand-written LogQL the way Loki would: right-closed (t-step, t]
// points on a step grid, with a Loki series string. Count answers the
// framework's count mode: the half-open window [start, end), epoch-aligned
// left-closed buckets stamped at their start, and one definition of "ungrouped"
// (some group label is empty) shared with Elasticsearch and Loki.

// MaxCountRows is the most (group, bucket) rows one count statement returns.
// Count asks for one more, so a caller that gets more knows the answer did not
// fit and falls back to CountSummary and CountTop. It is count mode's own row
// budget, separate from MaxMetricRows.
const MaxCountRows = 50000

// maxCountInterval is the largest bucket count mode takes (the framework's
// logCountMaxInterval).
const maxCountInterval = 24 * time.Hour

// CountInput is what count mode counts. It has no Limit, Forward or Step: a
// count is not a page of lines, and its buckets are not a LogQL step grid.
type CountInput struct {
	Table  string // default "otel_logs"
	Schema Schema
	// Start and End are the half-open window [Start, End), already widened to
	// whole buckets by the caller when Interval is set.
	Start, End time.Time
	// Filters are ANDed into every statement (WhereCond's output).
	Filters []Cond
	// GroupBy are translator labels (Labels()); empty for one count.
	GroupBy []string
	// Interval is the bucket size, a whole number of seconds up to a day; zero
	// means one count per group over the window.
	Interval time.Duration
}

// validateCountInput checks what every count statement needs. Each refusal is
// KindBadRequest unless CheckGroupBy says otherwise.
//
// The window is capped at 30 days, as on every other ClickHouse path, and the
// cap is refused here, before any SQL runs, because nothing later bounds the
// scan: on the logs_list action path the context carries no deadline and the
// request no Timeout, so each statement asks ClickHouse for the source's 30s
// max_execution_time, and on an agent whose reader user is readonly=1 the
// statement is run again without that setting and keeps running in the
// customer's cluster after we stop waiting. The framework passes the window
// already widened to whole buckets, so the bound is 30 days plus the edges of
// the first and last bucket: any requested window of 30 days or less passes,
// and one just over 30 days may be absorbed by the slack.
func validateCountInput(in *CountInput) error {
	if in.Table == "" {
		in.Table = "otel_logs"
	}
	if !tableName.MatchString(in.Table) {
		return badRequestf("bad table name %q", in.Table)
	}
	if in.Start.IsZero() || in.End.IsZero() || !in.End.After(in.Start) {
		return badRequestf("a query needs a start before its end")
	}
	if in.Interval != 0 && (in.Interval < time.Second || in.Interval > maxCountInterval || in.Interval%time.Second != 0) {
		return badRequestf("the interval %s must be a whole number of seconds from 1s to %s", in.Interval, formatDuration(maxCountInterval))
	}
	if in.End.Sub(in.Start) > maxRange+2*in.Interval {
		return badRequestf("the time window is longer than %d days", int(maxRange.Hours()/24))
	}
	return CheckGroupBy(in.GroupBy)
}

// CheckGroupBy refuses a label count mode cannot group on: the log line itself
// (a body field), and anything that is not a translator label (__error__,
// trace_id, timestamp, an unknown name), which gets the unknown-label error
// listing Labels().
func CheckGroupBy(labels []string) error {
	for _, l := range labels {
		if bodyFields[l] {
			return badRequestf("cannot group by the log line (%q); group by a label: %s", l, strings.Join(Labels(), ", "))
		}
		if _, ok := labelPieces(l, SchemaColumns); !ok {
			return unknownLabelError(l)
		}
	}
	return nil
}

// Count writes count mode's statement: one row per (group, bucket) cell, largest
// first, ties by the label values and then the bucket, so the same data always
// gives the same rows. It asks for MaxCountRows+1 rows; with no group_by and no
// interval it is a plain count, one row even when the count is 0.
//
// Each group column is the empty string on every line where some group label
// is empty, so those lines fold into a single ungrouped cell (per bucket) whose
// label values are all empty. A bucket is the epoch-aligned start of its
// interval, in unix seconds.
func Count(in CountInput) (string, error) {
	if err := validateCountInput(&in); err != nil {
		return "", err
	}
	cols, keys := countColumns(in)
	if len(keys) == 0 {
		sql := fmt.Sprintf("SELECT count() AS v\nFROM %s\nWHERE %s", in.Table, countWhere(in))
		return sql, checkSQLLen(sql)
	}
	sql := fmt.Sprintf("%sSELECT %s, count() AS v\nFROM %s\nWHERE %s\nGROUP BY %s\nORDER BY v DESC, %s\nLIMIT %d",
		countWith(in), strings.Join(cols, ", "), in.Table, countWhere(in),
		strings.Join(keys, ", "), strings.Join(keys, ", "), MaxCountRows+1)
	return sql, checkSQLLen(sql)
}

// CountSummary writes the totals of a count that did not fit in Count's rows,
// in one scan: every matching line (total), the ungrouped ones (ungrouped) and
// the exact number of groups (groups).
func CountSummary(in CountInput) (string, error) {
	if err := validateCountInput(&in); err != nil {
		return "", err
	}
	if len(in.GroupBy) == 0 {
		return "", badRequestf("a count summary needs a group_by")
	}
	sql := fmt.Sprintf("%sSELECT count() AS total, countIf(u) AS ungrouped, uniqExactIf(%s, NOT u) AS groups\nFROM %s\nWHERE %s",
		countWith(in), groupTuple(in), in.Table, countWhere(in))
	return sql, checkSQLLen(sql)
}

// CountTop writes the k largest groups of a count that did not fit in Count's
// rows, in Count's columns. With an interval it returns those groups' buckets:
// the groups are chosen by an IN subquery over the whole window, which keeps the
// SQL short and needs no escaping of label values.
func CountTop(in CountInput, k int) (string, error) {
	if err := validateCountInput(&in); err != nil {
		return "", err
	}
	if len(in.GroupBy) == 0 {
		return "", badRequestf("the largest groups need a group_by")
	}
	if k < 1 {
		return "", badRequestf("the number of groups must be at least 1, got %d", k)
	}
	cols, keys := countColumns(in)
	where := countWhere(in) + "\n  AND NOT u"
	limit := k
	if in.Interval > 0 {
		names := make([]string, len(in.GroupBy))
		for i := range in.GroupBy {
			names[i] = fmt.Sprintf("k%d", i)
		}
		// The subquery is on one line; its filters are the same conditions.
		innerWhere := strings.Join(append([]string{logWindow(in.Start, in.End)}, filterConds(in.Filters)...), " AND ")
		inner := make([]string, len(in.GroupBy))
		for i, e := range groupExprs(in) {
			inner[i] = "toString(" + e + ") AS " + names[i]
		}
		where += fmt.Sprintf("\n  AND %s IN (WITH (%s) AS u SELECT %s FROM %s WHERE %s AND NOT u GROUP BY %s ORDER BY count() DESC, %s LIMIT %d)",
			groupTuple(in), anyEmpty(in.GroupBy, in.Schema), strings.Join(inner, ", "), in.Table,
			innerWhere, strings.Join(names, ", "), strings.Join(names, ", "), k)
		limit = MaxCountRows + 1
	}
	sql := fmt.Sprintf("%sSELECT %s, count() AS v\nFROM %s\nWHERE %s\nGROUP BY %s\nORDER BY v DESC, %s\nLIMIT %d",
		countWith(in), strings.Join(cols, ", "), in.Table, where,
		strings.Join(keys, ", "), strings.Join(keys, ", "), limit)
	return sql, checkSQLLen(sql)
}

// countColumns returns the select columns g0..gN[, t] and their names.
func countColumns(in CountInput) ([]string, []string) {
	var cols, keys []string
	for i, e := range groupExprs(in) {
		g := fmt.Sprintf("g%d", i)
		cols = append(cols, "if(u, '', toString("+e+")) AS "+g)
		keys = append(keys, g)
	}
	if in.Interval > 0 {
		s := int64(in.Interval / time.Second)
		cols = append(cols, fmt.Sprintf("intDiv(toUnixTimestamp64Nano(Timestamp), %d) * %d AS t", s*1_000_000_000, s))
		keys = append(keys, "t")
	}
	return cols, keys
}

func groupExprs(in CountInput) []string {
	out := make([]string, len(in.GroupBy))
	for i, l := range in.GroupBy {
		p, _ := labelPieces(l, in.Schema)
		out[i] = joinPieces(p)
	}
	return out
}

// groupTuple is the group's label values as one value: toString(e0), or a tuple
// of them.
func groupTuple(in CountInput) string {
	exprs := groupExprs(in)
	for i, e := range exprs {
		exprs[i] = "toString(" + e + ")"
	}
	if len(exprs) == 1 {
		return exprs[0]
	}
	return "(" + strings.Join(exprs, ", ") + ")"
}

// countWith binds u, the any-empty check, for a grouped statement.
func countWith(in CountInput) string {
	if len(in.GroupBy) == 0 {
		return ""
	}
	return "WITH (" + anyEmpty(in.GroupBy, in.Schema) + ") AS u\n"
}

func countWhere(in CountInput) string {
	return logWindow(in.Start, in.End) + andFilters(in.Filters)
}

// anyEmpty is count mode's one definition of an ungrouped line: some group label
// is empty. A label is empty when every one of its column pieces is the empty
// string (job is empty only when both namespace and workload are; its "/" does
// not count).
func anyEmpty(groupBy []string, schema Schema) string {
	checks := make([]string, len(groupBy))
	for i, l := range groupBy {
		pieces, _ := labelPieces(l, schema)
		var empty []string
		for _, p := range pieces {
			if !strings.HasPrefix(p, "'") {
				empty = append(empty, p+" = ''")
			}
		}
		checks[i] = strings.Join(empty, " AND ")
	}
	if len(checks) == 1 {
		return checks[0]
	}
	for i, c := range checks {
		checks[i] = "(" + c + ")"
	}
	return strings.Join(checks, " OR ")
}

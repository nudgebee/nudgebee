package logql2ch

import (
	"slices"
	"strings"
	"testing"
	"time"

	"nudgebee/services/query"
)

var countStart = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

func countInput(groupBy []string, interval time.Duration) CountInput {
	return CountInput{Schema: SchemaColumns, Start: countStart, End: countStart.Add(time.Hour), GroupBy: groupBy, Interval: interval}
}

func mustCount(t *testing.T, in CountInput) string {
	t.Helper()
	sql, err := Count(in)
	if err != nil {
		t.Fatalf("Count(%+v): %v", in, err)
	}
	return sql
}

func TestCount_WindowIsHalfOpenAndFiltersAreANDed(t *testing.T) {
	cond, err := WhereCond(query.QueryWhereClause{Binary: query.BinaryWhereClause{"namespace": {query.Eq: "demo"}}}, SchemaColumns)
	if err != nil {
		t.Fatal(err)
	}
	in := countInput([]string{"pod"}, 0)
	in.Filters = []Cond{cond}
	sql := mustCount(t, in)
	want := "WHERE " + logWindow(in.Start, in.End) + "\n  AND (namespace = 'demo')"
	if !strings.Contains(sql, want) {
		t.Errorf("sql does not count [start, end) with the filter ANDed in\n%s", sql)
	}
	if !strings.Contains(sql, "Timestamp >= fromUnixTimestamp64Nano") || !strings.Contains(sql, "Timestamp < fromUnixTimestamp64Nano") {
		t.Errorf("window is not [start, end):\n%s", sql)
	}
	if !strings.Contains(sql, "FROM otel_logs\n") {
		t.Errorf("an empty table name is otel_logs:\n%s", sql)
	}
}

func TestCount_Shapes(t *testing.T) {
	bucket := "intDiv(toUnixTimestamp64Nano(Timestamp), 600000000000) * 600 AS t"
	for _, tc := range []struct {
		name     string
		groupBy  []string
		interval time.Duration
		has      []string
		suffix   string
		hasNot   []string
	}{
		{"total only", nil, 0, []string{"SELECT count() AS v\nFROM otel_logs\nWHERE "}, "", []string{"ORDER BY", "LIMIT", "WITH", "GROUP BY"}},
		{"buckets only", nil, 10 * time.Minute, []string{"SELECT " + bucket + ", count() AS v\n", "GROUP BY t\n"}, "ORDER BY v DESC, t\nLIMIT 50001", []string{"WITH"}},
		{"pod", []string{"pod"}, 0,
			[]string{"WITH (pod = '') AS u\nSELECT if(u, '', toString(pod)) AS g0, count() AS v\n", "GROUP BY g0\n"},
			"ORDER BY v DESC, g0\nLIMIT 50001", nil},
		{"pod per 10m", []string{"pod"}, 10 * time.Minute,
			[]string{"SELECT if(u, '', toString(pod)) AS g0, " + bucket + ", count() AS v\n", "GROUP BY g0, t\n"},
			"ORDER BY v DESC, g0, t\nLIMIT 50001", nil},
		{"two labels per 10m", []string{"pod", "namespace"}, 10 * time.Minute,
			[]string{"WITH ((pod = '') OR (namespace = '')) AS u\n", "if(u, '', toString(namespace)) AS g1", "GROUP BY g0, g1, t\n"},
			"ORDER BY v DESC, g0, g1, t\nLIMIT 50001", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sql := mustCount(t, countInput(tc.groupBy, tc.interval))
			for _, s := range tc.has {
				if !strings.Contains(sql, s) {
					t.Errorf("missing %q in\n%s", s, sql)
				}
			}
			if !strings.HasSuffix(sql, tc.suffix) {
				t.Errorf("want suffix %q in\n%s", tc.suffix, sql)
			}
			for _, s := range append(tc.hasNot, "series", "lv", "any(", "toFloat64") {
				if strings.Contains(sql, s) {
					t.Errorf("unexpected %q in\n%s", s, sql)
				}
			}
		})
	}
}

// Each label's expression is rendered where it is needed and nowhere else: the
// any-empty fold and its group column (and, in CountTop, the IN tuple).
func TestCount_LabelExpressionsAppearOnce(t *testing.T) {
	in := countInput([]string{"app"}, 10*time.Minute)
	in.Schema = SchemaExpressions
	expr, _ := LabelExpr("app", SchemaExpressions)
	sql := mustCount(t, in)
	if n := strings.Count(sql, expr); n != 2 {
		t.Errorf("workload expression appears %d times, want 2 (WITH and g0):\n%s", n, sql)
	}
	top, err := CountTop(in, 5)
	if err != nil {
		t.Fatal(err)
	}
	// Outer WITH, g0, the IN tuple, and the subquery's own WITH and key column.
	if n := strings.Count(top, expr); n != 5 {
		t.Errorf("workload expression appears %d times in CountTop, want 5:\n%s", n, top)
	}
}

// job is namespace/workload: it is empty only when both pieces are, never because
// the '/' between them is not.
func TestCount_JobIsEmptyPieceWise(t *testing.T) {
	sql := mustCount(t, countInput([]string{"job"}, 0))
	if !strings.Contains(sql, "WITH (namespace = '' AND workload = '') AS u\n") {
		t.Errorf("job's empty check is not piece-wise:\n%s", sql)
	}
	if !strings.Contains(sql, "if(u, '', toString(concat(namespace, '/', workload))) AS g0") {
		t.Errorf("job's group column:\n%s", sql)
	}
}

func TestCheckGroupBy(t *testing.T) {
	if err := CheckGroupBy([]string{"pod", "namespace", "job", "level", "app"}); err != nil {
		t.Fatalf("known labels refused: %v", err)
	}
	for _, tc := range []struct {
		label string
		kind  ErrorKind
		msg   string
	}{
		{"log", KindBadRequest, "cannot group by the log line"},
		{"content", KindBadRequest, "cannot group by the log line"},
		{"cluster", KindUnknownLabel, `unknown label "cluster"; supported labels: app, container`},
		{"__error__", KindUnknownLabel, `unknown label "__error__"`},
		{"trace_id", KindUnknownLabel, `unknown label "trace_id"`},
		{"timestamp", KindUnknownLabel, `unknown label "timestamp"`},
	} {
		err := CheckGroupBy([]string{"pod", tc.label})
		if kindOf(err) != tc.kind || err == nil || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%s: err = %v (kind %d), want kind %d with %q", tc.label, err, kindOf(err), tc.kind, tc.msg)
		}
		if _, err := Count(countInput([]string{tc.label}, 0)); kindOf(err) != tc.kind {
			t.Errorf("Count group_by %s: err = %v, want kind %d", tc.label, err, tc.kind)
		}
	}
}

// Count mode refuses a window past 30 days before any SQL runs. The framework passes
// the window already widened to whole buckets, so the bound allows one bucket of slack
// at each edge: any requested window of 30 days or less passes.
func TestCount_WindowCap(t *testing.T) {
	day := 24 * time.Hour
	for _, tc := range []struct {
		name     string
		window   time.Duration
		interval time.Duration
		ok       bool
	}{
		{"30d, no interval", 30 * day, 0, true},
		{"30d+1ms, no interval", 30*day + time.Millisecond, 0, false},
		{"32d in 1d buckets", 32 * day, day, true},
		{"33d in 1d buckets", 33 * day, day, false},
	} {
		in := countInput([]string{"pod"}, tc.interval)
		in.End = in.Start.Add(tc.window)
		builders := map[string]func(CountInput) (string, error){
			"Count":        Count,
			"CountSummary": CountSummary,
			"CountTop":     func(in CountInput) (string, error) { return CountTop(in, 5) },
		}
		for name, build := range builders {
			_, err := build(in)
			switch {
			case tc.ok && err != nil:
				t.Errorf("%s, %s: refused: %v", tc.name, name, err)
			case !tc.ok && (kindOf(err) != KindBadRequest || !strings.Contains(err.Error(), "longer than 30 days")):
				t.Errorf("%s, %s: err = %v, want KindBadRequest \"longer than 30 days\"", tc.name, name, err)
			}
		}
	}
}

func TestCount_RefusesBadInput(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*CountInput)
		msg  string
	}{
		{"interval over a day", func(in *CountInput) { in.Interval = 25 * time.Hour }, "interval"},
		{"interval under a second", func(in *CountInput) { in.Interval = 500 * time.Millisecond }, "interval"},
		{"interval not whole seconds", func(in *CountInput) { in.Interval = 1500 * time.Millisecond }, "interval"},
		{"no start", func(in *CountInput) { in.Start = time.Time{} }, "start before its end"},
		{"end before start", func(in *CountInput) { in.End = in.Start }, "start before its end"},
		{"bad table", func(in *CountInput) { in.Table = "otel_logs; DROP" }, "bad table name"},
	} {
		in := countInput([]string{"pod"}, 0)
		tc.edit(&in)
		_, err := Count(in)
		if kindOf(err) != KindBadRequest || !strings.Contains(err.Error(), tc.msg) {
			t.Errorf("%s: err = %v, want KindBadRequest with %q", tc.name, err, tc.msg)
		}
	}
}

func TestCountSummary(t *testing.T) {
	sql, err := CountSummary(countInput([]string{"pod", "namespace"}, 10*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{
		"WITH ((pod = '') OR (namespace = '')) AS u\n",
		"SELECT count() AS total, countIf(u) AS ungrouped, uniqExactIf((toString(pod), toString(namespace)), NOT u) AS groups\n",
	} {
		if !strings.Contains(sql, s) {
			t.Errorf("missing %q in\n%s", s, sql)
		}
	}
	for _, s := range []string{"GROUP BY", "ORDER BY", "LIMIT", "intDiv"} {
		if strings.Contains(sql, s) {
			t.Errorf("unexpected %q: the summary is one row over the whole window\n%s", s, sql)
		}
	}
	if _, err := CountSummary(countInput(nil, 0)); kindOf(err) != KindBadRequest {
		t.Errorf("a summary with no group_by: %v", err)
	}
}

func TestCountTop(t *testing.T) {
	t.Run("no interval: the k largest groups", func(t *testing.T) {
		sql, err := CountTop(countInput([]string{"pod"}, 0), 7)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(sql, "\n  AND NOT u\n") || !strings.HasSuffix(sql, "GROUP BY g0\nORDER BY v DESC, g0\nLIMIT 7") {
			t.Errorf("sql:\n%s", sql)
		}
		if strings.Contains(sql, " IN (") {
			t.Errorf("no subquery without an interval:\n%s", sql)
		}
	})
	t.Run("interval: the k largest groups' buckets", func(t *testing.T) {
		sql, err := CountTop(countInput([]string{"pod", "namespace"}, 10*time.Minute), 7)
		if err != nil {
			t.Fatal(err)
		}
		for _, s := range []string{
			"\n  AND NOT u\n  AND (toString(pod), toString(namespace)) IN (WITH ((pod = '') OR (namespace = '')) AS u SELECT toString(pod) AS k0, toString(namespace) AS k1 FROM otel_logs WHERE ",
			" AND NOT u GROUP BY k0, k1 ORDER BY count() DESC, k0, k1 LIMIT 7)\n",
		} {
			if !strings.Contains(sql, s) {
				t.Errorf("missing %q in\n%s", s, sql)
			}
		}
		if !strings.HasSuffix(sql, "GROUP BY g0, g1, t\nORDER BY v DESC, g0, g1, t\nLIMIT 50001") {
			t.Errorf("sql:\n%s", sql)
		}
	})
	for _, k := range []int{0, -1} {
		if _, err := CountTop(countInput([]string{"pod"}, 0), k); kindOf(err) != KindBadRequest {
			t.Errorf("k=%d: %v", k, err)
		}
	}
	if _, err := CountTop(countInput(nil, 0), 5); kindOf(err) != KindBadRequest {
		t.Errorf("top groups with no group_by: %v", err)
	}
}

func TestLevelValues(t *testing.T) {
	got := LevelValues()
	want := []string{"critical", "debug", "error", "info", "unknown", "warning"}
	if !slices.Equal(got, want) {
		t.Fatalf("LevelValues() = %v, want %v", got, want)
	}
	got[0] = "changed"
	if levelColumnValues[0] != "critical" || LevelValues()[0] != "critical" {
		t.Error("LevelValues returned the package's own slice")
	}
}

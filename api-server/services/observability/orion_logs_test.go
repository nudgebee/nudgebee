package observability

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/integrations/orionclient"
	"nudgebee/services/query"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeOrionLogs answers what OrionLogSource sends, from a node table shaped like
// the test bed's: node 5 is monitored without log monitoring, node 7 with it.
type fakeOrionLogs struct {
	mu          sync.Mutex
	hits        atomic.Int32
	statements  []string
	params      []map[string]any
	nodes       map[string]int
	logMonitors map[int]bool
	rows        []map[string]any
	noOLM       bool
	refuseAll   bool
	refuseDNS   bool // refuse the DNS probe only, as an Orion without that column would
	delay       time.Duration
}

func newFakeOrionLogs() *fakeOrionLogs {
	return &fakeOrionLogs{
		nodes:       map[string]int{"prd-web-portal01": 5, "nb-syslog-probe-sender": 7},
		logMonitors: map[int]bool{7: true},
		rows: []map[string]any{
			{"DateTime": "2026-11-12T19:16:46.3300000Z", "Level": "Warning", "Message": "warning-level line", "Caption": "nb-syslog-probe-sender", "NodeID": 7},
			{"DateTime": "2026-11-12T19:16:45.8300000Z", "Level": "Error", "Message": "error-level line", "Caption": "nb-syslog-probe-sender", "NodeID": 7},
		},
	}
}

func (f *fakeOrionLogs) serve(t *testing.T) string {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.hits.Add(1)
		time.Sleep(f.delay)
		if f.refuseAll {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req struct {
			Query      string         `json:"query"`
			Parameters map[string]any `json:"parameters"`
		}
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		if f.refuseDNS && strings.Contains(req.Query, "WHERE DNS =") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"Message":"Entity Orion.Nodes does not contain requested property DNS"}`))
			return
		}
		f.mu.Lock()
		f.statements = append(f.statements, req.Query)
		f.params = append(f.params, req.Parameters)
		f.mu.Unlock()
		write := func(rows []map[string]any) { _ = json.NewEncoder(w).Encode(map[string]any{"results": rows}) }
		switch {
		case strings.Contains(req.Query, "FROM Orion.Nodes WHERE"):
			if strings.Contains(req.Query, "IPAddress") {
				write(nil)
				return
			}
			v, _ := req.Parameters["value"].(string)
			if id, ok := f.nodes[strings.ToLower(v)]; ok {
				write([]map[string]any{{"instance": id}})
				return
			}
			write(nil)
		case strings.Contains(req.Query, "FROM Orion.OLM.Nodes WHERE"):
			node, _ := req.Parameters["node"].(float64)
			if f.logMonitors[int(node)] {
				write([]map[string]any{{"NodeID": node}})
				return
			}
			write(nil)
		case strings.Contains(req.Query, "Orion.OLM.LogEntry"):
			if f.noOLM {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(`{"Message":"Source entity [Orion.OLM.LogEntry] not found in catalog"}`))
				return
			}
			write(f.rows)
		case strings.Contains(req.Query, "Orion.OLM.Nodes"):
			write([]map[string]any{{"v": "nb-syslog-probe-sender"}})
		default:
			t.Errorf("unexpected statement: %s", req.Query)
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func useOrionLogServer(t *testing.T, url string) {
	t.Helper()
	orionLogsLimits = newOrionLogsLimiter()
	prev := orionLogsConfigFn
	orionLogsConfigFn = func(*security.RequestContext, string) (orionclient.Config, error) {
		return orionclient.Config{BaseURL: url}, nil
	}
	t.Cleanup(func() { orionLogsConfigFn = prev })
}

func orionTestCtx() *security.RequestContext {
	return security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
}

func orionLogsWindowReq(d time.Duration) FetchLogRequest {
	end := time.Date(2026, 11, 13, 0, 0, 0, 0, time.UTC)
	return FetchLogRequest{StartTime: end.Add(-d).UnixMilli(), EndTime: end.UnixMilli()}
}

func orionWhere(b query.BinaryWhereClause) query.QueryWhereClause {
	return query.QueryWhereClause{Binary: b}
}

// Every value is bound: a quote in a filter cannot reach the statement text.
func TestOrionLogQueryBindsEveryValue(t *testing.T) {
	req := orionLogsWindowReq(time.Hour)
	req.QueryRequest.Where = orionWhere(query.BinaryWhereClause{
		"Caption": {query.Eq: "web01' OR 1=1 --"},
		"Level":   {query.In: []any{"Error", "Warning"}},
		"NodeID":  {query.Nq: "3"},
	})
	stmt, params, err := buildOrionLogQuery(req)
	require.NoError(t, err)
	assert.NotContains(t, stmt, "OR 1=1")
	assert.Contains(t, stmt, "SELECT TOP 100 ")
	assert.Contains(t, stmt, "WHERE e.DateTime >= @start AND e.DateTime <= @end AND (n.Caption = @p0 AND e.Level IN (@p1, @p2) AND e.NodeID <> @p3)")
	assert.Equal(t, "web01' OR 1=1 --", params["p0"])
	assert.Equal(t, int64(3), params["p3"], "NodeID is bound as a number")
	assert.Equal(t, "2026-11-12T22:59:59.9995000Z", params["start"], "the window includes its first millisecond")

	shown := orionInlineValues(stmt, params)
	assert.Contains(t, shown, "n.Caption = 'web01'' OR 1=1 --'", "quotes doubled in the editor text")
	assert.Contains(t, shown, "e.NodeID <> 3")
	assert.Contains(t, shown, "@start", "the window stays bound")
}

// A value that reads like a placeholder is written in as text, not rewritten.
func TestOrionInlineValuesIsOnePass(t *testing.T) {
	assert.Equal(t, "a = '@p1' AND b = ''' OR 1=1 --'",
		orionInlineValues("a = @p0 AND b = @p1", map[string]any{"p0": "@p1", "p1": "' OR 1=1 --"}))
}

func TestOrionInlineValuesDoesNotConfuseP1AndP10(t *testing.T) {
	params := map[string]any{"start": "s"}
	parts := []string{}
	for i := 0; i < 11; i++ {
		name := "p" + string(rune('0'+i%10))
		if i == 10 {
			name = "p10"
		}
		params[name] = name
		parts = append(parts, "@"+name)
	}
	assert.Equal(t, "'p0' 'p1' 'p2' 'p3' 'p4' 'p5' 'p6' 'p7' 'p8' 'p9' 'p10' @start",
		orionInlineValues(strings.Join(parts, " ")+" @start", params))
}

func TestOrionLogQueryPagesAndSorts(t *testing.T) {
	req := orionLogsWindowReq(time.Hour)
	req.Limit, req.Offset = 50, 100
	req.SortFields = []SortField{{ColumnName: "timestamp", Order: "asc"}}
	stmt, _, err := buildOrionLogQuery(req)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(stmt, "SELECT e.DateTime"), stmt)
	assert.True(t, strings.HasSuffix(stmt, "ORDER BY e.DateTime ASC WITH ROWS 101 TO 150"), stmt)

	req.Limit, req.Offset = 50000, 0
	stmt, _, err = buildOrionLogQuery(req)
	require.NoError(t, err)
	assert.Contains(t, stmt, "SELECT TOP 1000 ")
}

// Fields Log Analyzer has no column for are refused, never stripped: a stripped
// `pod = x` would return every machine's lines.
func TestOrionLogQueryRefusesKubernetesFields(t *testing.T) {
	req := orionLogsWindowReq(time.Hour)
	req.QueryRequest.Where = orionWhere(query.BinaryWhereClause{"pod": {query.Eq: "web-7d9"}})
	_, _, err := buildOrionLogQuery(req)
	require.ErrorContains(t, err, `cannot filter on "pod"`)
	assert.Contains(t, (&OrionLogSource{}).RefusedLogFields(), "pod")
	_, isStripper := any(&OrionLogSource{}).(QueryRequestKeyFilter)
	assert.False(t, isStripper, "nothing is declared ignored, so nothing is stripped")
}

// After an empty result the `logs` action retries with a workload query; on Orion
// that is refused, never run as an unfiltered read of every machine's lines.
func TestOrionLogQueryRefusesTheWorkloadFallback(t *testing.T) {
	req := orionLogsWindowReq(time.Hour)
	req.QueryRequest.Where = buildWorkloadLogWhereClause("PRD-WEB-PORTAL01", "")
	_, _, err := buildOrionLogQuery(req)
	require.ErrorContains(t, err, "cannot filter on")
}

// The statement runs on the customer's SolarWinds SQL Server, which our timeout
// does not stop, so what would scan it without bound is refused before sending.
func TestOrionLogQueryCostLimits(t *testing.T) {
	node := query.BinaryWhereClause{"Caption": {query.Eq: "web01"}}
	contains := query.BinaryWhereClause{"Message": {query.Contains: "timeout"}}
	cases := []struct {
		name   string
		window time.Duration
		where  query.QueryWhereClause
		err    string
	}{
		{"a day, every machine", 24 * time.Hour, query.QueryWhereClause{}, ""},
		{"two days, every machine", 48 * time.Hour, query.QueryWhereClause{}, "across every machine"},
		{"a week, one machine", 7 * 24 * time.Hour, orionWhere(node), ""},
		{"eight days, one machine", 8 * 24 * time.Hour, orionWhere(node), "at most 7 days"},
		{"search, six hours", 6 * time.Hour, orionWhere(contains), ""},
		{"search, seven hours", 7 * time.Hour, orionWhere(contains), "needs a node, ip, node_id or level"},
		{"an exact message match is a search too", 7 * time.Hour, orionWhere(query.BinaryWhereClause{"Message": {query.Eq: "disk full"}}), "needs a node, ip, node_id or level"},
		{"message is-null is not a search", 12 * time.Hour, orionWhere(query.BinaryWhereClause{"Message": {query.IsNull: "false"}}), ""},
		{"search with a level", 12 * time.Hour, orionWhere(query.BinaryWhereClause{"Message": {query.Contains: "timeout"}, "Level": {query.Eq: "Error"}}), ""},
		{"search with a machine", 3 * 24 * time.Hour, orionWhere(query.BinaryWhereClause{"Message": {query.ILike: "%timeout%"}, "NodeID": {query.In: []any{"7"}}}), ""},
		{"a machine only under OR does not narrow", 48 * time.Hour,
			query.QueryWhereClause{Or: []query.QueryWhereClause{orionWhere(node), orionWhere(query.BinaryWhereClause{"Level": {query.Eq: "Error"}})}}, "across every machine"},
		{"a machine under AND narrows", 48 * time.Hour, query.QueryWhereClause{And: []query.QueryWhereClause{orionWhere(node)}}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := orionLogsWindowReq(tc.window)
			req.QueryRequest.Where = tc.where
			_, _, err := buildOrionLogQuery(req)
			if tc.err == "" {
				assert.NoError(t, err)
			} else {
				assert.ErrorContains(t, err, tc.err)
			}
		})
	}
}

// A statement typed in Code mode runs as written, within the same window and row
// limits a built one keeps.
func TestOrionTypedStatementRules(t *testing.T) {
	base := "SELECT %s e.DateTime, e.Message FROM Orion.OLM.LogEntry e WHERE e.DateTime >= @start AND e.DateTime <= @end"
	ok := []string{
		strings.Replace(base, "%s", "TOP 10", 1),
		strings.Replace(base, "%s", "", 1) + " ORDER BY e.DateTime WITH ROWS 1 TO 1000",
	}
	for _, stmt := range ok {
		assert.NoError(t, orionCheckTypedStatement(stmt, time.Hour), stmt)
	}
	refused := map[string]string{
		"SELECT TOP 10 e.DateTime, e.Message FROM Orion.OLM.LogEntry e": "@start and @end",
		// Words inside comments and strings do not count.
		"SELECT e.DateTime, e.Message FROM Orion.OLM.LogEntry e -- @start @end select top 5":                       "@start and @end",
		"SELECT e.DateTime, e.Message FROM Orion.OLM.LogEntry e /* @start @end */ WHERE e.Message = '@start @end'": "@start and @end",
		strings.Replace(base, "%s", "", 1) + " AND e.Message LIKE '%select top 1%'":                                "at most 1000 rows",
		strings.Replace(base, "%s", "", 1):         "at most 1000 rows",
		strings.Replace(base, "%s", "TOP 5000", 1): "at most 1000 rows",
	}
	for stmt, msg := range refused {
		assert.ErrorContains(t, orionCheckTypedStatement(stmt, time.Hour), msg, stmt)
	}
	assert.ErrorContains(t, orionCheckTypedStatement(ok[0], 8*24*time.Hour), "at most 7 days")
}

// The editor's seed comes back unedited and runs with its values bound; edited,
// it runs as typed with only the window bound.
func TestOrionLogsRunsTheEditorSeedBoundAndAnEditAsTyped(t *testing.T) {
	f := newFakeOrionLogs()
	useOrionLogServer(t, f.serve(t))
	src := &OrionLogSource{}

	req := orionLogsWindowReq(time.Hour)
	req.QueryRequest.Where = orionWhere(query.BinaryWhereClause{"Caption": {query.Eq: "nb-syslog-probe-sender"}})
	shown, err := src.GetQuery(orionTestCtx(), req)
	require.NoError(t, err)
	req.Query = shown
	_, err = src.QueryLogs(orionTestCtx(), req)
	require.NoError(t, err)
	assert.Contains(t, f.statements[0], "n.Caption = @p0")
	assert.Equal(t, "nb-syslog-probe-sender", f.params[0]["p0"])

	req.Query = strings.Replace(shown, "TOP 100", "TOP 5", 1)
	_, err = src.QueryLogs(orionTestCtx(), req)
	require.NoError(t, err)
	assert.Contains(t, f.statements[1], "n.Caption = 'nb-syslog-probe-sender'")
	assert.Len(t, f.params[1], 2, "only @start and @end")
}

func TestOrionLogsMapsRows(t *testing.T) {
	f := newFakeOrionLogs()
	useOrionLogServer(t, f.serve(t))

	logs, err := (&OrionLogSource{}).QueryLogs(orionTestCtx(), orionLogsWindowReq(time.Hour))
	require.NoError(t, err)
	require.Len(t, logs, 2)
	assert.Equal(t, "2026-11-12T19:16:46.33Z", logs[0].Timestamp)
	assert.Equal(t, "warning", logs[0].Severity)
	assert.Equal(t, "error", logs[1].Severity)
	assert.Equal(t, time.Date(2026, 11, 12, 19, 16, 46, 330000000, time.UTC).UnixNano(), logs[0].Labels["timestamp"], "epoch nanoseconds")
	assert.Equal(t, "nb-syslog-probe-sender", logs[0].Labels["Caption"])
	assert.Equal(t, "nb-syslog-probe-sender", logs[0].Labels["host"], "the logs agent names a line's source from host")

	f.rows = []map[string]any{{"Caption": "web01"}}
	_, err = (&OrionLogSource{}).QueryLogs(orionTestCtx(), orionLogsWindowReq(time.Hour))
	require.ErrorContains(t, err, "must select DateTime")
}

func TestOrionLogsSaysWhenLogAnalyzerIsMissing(t *testing.T) {
	f := newFakeOrionLogs()
	f.noOLM = true
	useOrionLogServer(t, f.serve(t))
	_, err := (&OrionLogSource{}).QueryLogs(orionTestCtx(), orionLogsWindowReq(time.Hour))
	require.ErrorContains(t, err, "Log Analyzer is not installed")
}

func TestOrionLogsLabelValuesReadOnlySmallTables(t *testing.T) {
	f := newFakeOrionLogs()
	useOrionLogServer(t, f.serve(t))
	src := &OrionLogSource{}

	values, err := src.QueryLabelValues(orionTestCtx(), FetchLogLabelValuesRequest{LabelName: "node"})
	require.NoError(t, err)
	assert.Equal(t, []OutputLogLabelValue{{Value: "nb-syslog-probe-sender"}}, values)
	levels, err := src.QueryLabelValues(orionTestCtx(), FetchLogLabelValuesRequest{LabelName: "severity"})
	require.NoError(t, err)
	assert.Contains(t, levels, OutputLogLabelValue{Value: "Error"})
	none, err := src.QueryLabelValues(orionTestCtx(), FetchLogLabelValuesRequest{LabelName: "Message"})
	require.NoError(t, err)
	assert.Empty(t, none)
	for _, stmt := range f.statements {
		assert.NotContains(t, stmt, "LogEntry e", "no value list is read from the log table")
	}
}

// ---- Alerts ------------------------------------------------------------------

func orionAlert(labels map[string]string, subjectType string, deadline time.Time) playbooks.PlaybookActionContext {
	return playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), playbooks.PlaybookEvent{
		EventId: "ev-1", Labels: labels, SubjectType: subjectType, Deadline: deadline,
	})
}

func TestOrionLogsAlertQueryForALogMonitoredMachine(t *testing.T) {
	f := newFakeOrionLogs()
	useOrionLogServer(t, f.serve(t))
	src := &OrionLogSource{}

	ctx := orionAlert(map[string]string{"instance": "NB-SYSLOG-PROBE-SENDER"}, "", time.Time{})
	require.True(t, src.CanGenerateQuery(ctx))
	stmt, _, err := src.GenerateQuery(ctx)
	require.NoError(t, err)
	assert.Contains(t, stmt, "AND e.NodeID = 7 ORDER BY")
	require.NoError(t, orionCheckTypedStatement(stmt, time.Hour), "it keeps the typed-statement rules")

	// Generating reused the cached machine: no second lookup.
	hits := f.hits.Load()
	_, _, _ = src.GenerateQuery(ctx)
	assert.Equal(t, hits, f.hits.Load())
}

// Most monitored machines have no log monitoring; their alerts cost no log query.
func TestOrionLogsAlertSkipsMachinesWithoutLogMonitoring(t *testing.T) {
	f := newFakeOrionLogs()
	useOrionLogServer(t, f.serve(t))
	src := &OrionLogSource{}

	assert.False(t, src.CanGenerateQuery(orionAlert(map[string]string{"instance": "prd-web-portal01.corp.example"}, "", time.Time{})))
	hits := f.hits.Load()
	assert.False(t, src.CanGenerateQuery(orionAlert(map[string]string{"instance": "prd-web-portal01.corp.example"}, "", time.Time{})))
	assert.Equal(t, hits, f.hits.Load(), "the answer is cached")
	for _, stmt := range f.statements {
		assert.NotContains(t, stmt, "LogEntry", "no log query")
	}
}

func TestOrionLogsAlertIgnoresKubernetesSubjects(t *testing.T) {
	f := newFakeOrionLogs()
	useOrionLogServer(t, f.serve(t))
	src := &OrionLogSource{}

	assert.False(t, src.CanGenerateQuery(orionAlert(map[string]string{"instance": "10.4.2.9:8080"}, "pod", time.Time{})))
	assert.False(t, src.CanGenerateQuery(orionAlert(map[string]string{"instance": "10.4.2.9:8080", "namespace": "shop"}, "", time.Time{})))
	assert.False(t, src.CanGenerateQuery(orionAlert(map[string]string{}, "", time.Time{})), "nothing to look up")
	assert.Zero(t, f.hits.Load())
}

func TestOrionLogsAlertHoldsOffAServerThatDoesNotAnswer(t *testing.T) {
	down := httptest.NewServer(http.NotFoundHandler())
	url := down.URL
	down.Close()
	useOrionLogServer(t, url)
	src := &OrionLogSource{}

	assert.False(t, src.CanGenerateQuery(orionAlert(map[string]string{"instance": "db-07"}, "", time.Time{})))
	notice, held := orionLogsLimits.held("account-1", time.Now())
	require.True(t, held)
	assert.Contains(t, notice, "did not answer")
}

func TestOrionLogsAlertHoldsOffAServerThatRefusesEveryLookup(t *testing.T) {
	f := newFakeOrionLogs()
	f.refuseAll = true
	useOrionLogServer(t, f.serve(t))
	src := &OrionLogSource{}

	assert.False(t, src.CanGenerateQuery(orionAlert(map[string]string{"instance": "db-07"}, "", time.Time{})))
	hits := f.hits.Load()
	assert.False(t, src.CanGenerateQuery(orionAlert(map[string]string{"instance": "db-08"}, "", time.Time{})))
	assert.Equal(t, hits, f.hits.Load(), "held off: another host asks nothing")
	notice, _ := orionLogsLimits.held("account-1", time.Now())
	assert.Contains(t, notice, "refused the lookup")
	assert.Regexp(t, `refused the lookup at `+presentationTimeRE+` \(.*\); it is asked again after `+presentationTimeRE+`$`, notice)
}

// Running out of the alert's own budget says nothing about the server.
func TestOrionLogsAlertBudgetExpiryHoldsNothingOff(t *testing.T) {
	f := newFakeOrionLogs()
	f.delay = 4 * time.Second
	useOrionLogServer(t, f.serve(t))

	assert.False(t, (&OrionLogSource{}).CanGenerateQuery(
		orionAlert(map[string]string{"instance": "db-07"}, "", time.Now().Add(orionLogsMinBudget+200*time.Millisecond))))
	_, held := orionLogsLimits.held("account-1", time.Now())
	assert.False(t, held)
}

func TestOrionLogsIdentity(t *testing.T) {
	id := orionLogsIdentityFrom(playbooks.PlaybookEvent{
		Labels:      map[string]string{"instance": "10.0.0.5:9100", "host": "Web01.corp.example", "entity": "web01.CORP.example"},
		SubjectName: "azure-vm-web01",
	})
	assert.Equal(t, "10.0.0.5", id.ip, "host:port is an IP")
	assert.Equal(t, []string{"Web01.corp.example", "azure-vm-web01"}, id.hosts, "deduplicated case-insensitively, instance before subject")

	id = orionLogsIdentityFromValues([]string{"web01:9100", "a b", "x/y", "h1", "h2", "h3", "h4"})
	assert.Equal(t, []string{"web01", "h1", "h2"}, id.hosts, "port dropped, unsafe values skipped, capped")
}

func TestOrionShortHostname(t *testing.T) {
	assert.Equal(t, "web01", orionShortHostname("web01.corp.example"))
	assert.Equal(t, "", orionShortHostname("web01"))
	assert.Equal(t, "", orionShortHostname("10.0.0.5"))
	assert.Equal(t, "", orionShortHostname(".corp"))

	probes := orionNodeProbes(RequestMetadata{VMHostname: "web01.corp.example"})
	var using []string
	for _, p := range probes {
		using = append(using, p.Using+"="+p.Params["value"].(string))
	}
	assert.Equal(t, []string{
		"SysName=web01.corp.example", "DNS=web01.corp.example", "Caption=web01.corp.example",
		"SysName (short name)=web01", "Caption (short name)=web01",
	}, using, "the short name is tried last")
	assert.Equal(t, "web01.corp.example", probes[3].Params["fqdn"])
}

// One probe refused (a column an older Orion lacks) while the others answered is
// not a server to hold off: the host is simply not there.
func TestOrionLogsAlertDoesNotHoldOffWhenOtherLookupsAnswered(t *testing.T) {
	f := newFakeOrionLogs()
	f.refuseDNS = true
	useOrionLogServer(t, f.serve(t))

	ctx := orionAlert(map[string]string{"instance": "db-07"}, "", time.Time{})
	assert.False(t, (&OrionLogSource{}).CanGenerateQuery(ctx))
	_, held := orionLogsLimits.held("account-1", time.Now())
	assert.False(t, held)
	r, ok := orionLogsLimits.node("account-1|"+orionLogsIdentityFrom(ctx.GetEvent()).key(), time.Now())
	require.True(t, ok)
	assert.Equal(t, "no node matches db-07", r.reason)

	// And a host that is there is still found past the refused probe.
	assert.True(t, (&OrionLogSource{}).CanGenerateQuery(orionAlert(map[string]string{"instance": "nb-syslog-probe-sender"}, "", time.Time{})))
}

// Alerts on one machine arriving together share one lookup.
func TestOrionLogsAlertCoalescesConcurrentLookups(t *testing.T) {
	f := newFakeOrionLogs()
	f.delay = 200 * time.Millisecond
	useOrionLogServer(t, f.serve(t))
	src := &OrionLogSource{}

	var wg sync.WaitGroup
	results := make([]bool, 8)
	for i := range results {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results[i] = src.CanGenerateQuery(orionAlert(map[string]string{"instance": "nb-syslog-probe-sender"}, "", time.Time{}))
		}()
	}
	wg.Wait()
	for _, ok := range results {
		assert.True(t, ok)
	}
	// One lookup: the SysName probe that matches, then the log-monitoring check.
	assert.Equal(t, int32(2), f.hits.Load())
}

// The logs agent and the builder send the canonical names. Through the same
// preparation FetchLogs does, they reach Orion's columns, and the refused ones
// are refused rather than dropped.
func TestOrionLogsCanonicalNamesReachTheColumns(t *testing.T) {
	src := &OrionLogSource{}
	req := orionLogsWindowReq(time.Hour)
	req.QueryRequest.Where = orionWhere(query.BinaryWhereClause{
		"node":      {query.Eq: "nb-syslog-probe-sender"},
		"level":     {query.Eq: "error"},
		"message":   {query.ILike: "%timeout%"},
		"timestamp": {query.Gte: "2026-11-12T23:30:00Z"},
	})
	_, _, err := prepareLogRequestWhere(orionTestCtx(), src, &req)
	require.NoError(t, err)
	stmt, params, err := buildOrionLogQuery(req)
	require.NoError(t, err)
	assert.Contains(t, stmt, "n.Caption = @")
	assert.Contains(t, stmt, "e.Level = @")
	assert.Contains(t, stmt, "e.Message LIKE @")
	assert.Contains(t, stmt, "e.DateTime >= @")
	assert.Contains(t, params, "p3")

	refused := orionLogsWindowReq(time.Hour)
	refused.QueryRequest.Where = orionWhere(query.BinaryWhereClause{"namespace": {query.Eq: "shop"}})
	_, _, err = prepareLogRequestWhere(orionTestCtx(), src, &refused)
	require.NoError(t, err)
	_, _, err = buildOrionLogQuery(refused)
	require.ErrorContains(t, err, `cannot filter on "namespace"`, "refused, not stripped on the way in")
}

// A contains filter's value is text: its % and _ match themselves. A _like
// pattern keeps its wildcards.
func TestOrionLogQueryContainsIsLiteral(t *testing.T) {
	req := orionLogsWindowReq(time.Hour)
	req.QueryRequest.Where = orionWhere(query.BinaryWhereClause{
		"Message": {query.Contains: "100%_[x]"},
		"Caption": {query.Like: "web_%"},
	})
	stmt, params, err := buildOrionLogQuery(req)
	require.NoError(t, err)
	assert.Equal(t, "web_%", params["p0"], "Caption's _like pattern is unchanged")
	assert.Equal(t, "%100[%][_][[]x]%", params["p1"])
	assert.NotContains(t, stmt, "ESCAPE", "SWQL has no ESCAPE clause")
}

// Lines often share a second: a time filter and the window keep the fraction.
func TestOrionLogQueryKeepsSubSecondTimes(t *testing.T) {
	req := FetchLogRequest{
		StartTime: time.Date(2026, 11, 12, 19, 0, 0, 250_000_000, time.UTC).UnixMilli(),
		EndTime:   time.Date(2026, 11, 12, 19, 16, 46, 900_000_000, time.UTC).UnixMilli(),
	}
	req.QueryRequest.Where = orionWhere(query.BinaryWhereClause{"DateTime": {query.Gte: "2026-11-12T19:16:46.5Z"}})
	_, params, err := buildOrionLogQuery(req)
	require.NoError(t, err)
	assert.Equal(t, "2026-11-12T19:16:46.4995000Z", params["p0"])
	assert.Equal(t, "2026-11-12T19:00:00.2495000Z", params["start"])
	assert.Equal(t, "2026-11-12T19:16:46.9005000Z", params["end"])
}

// Log Analyzer stores a line's time just below the value it shows, so times are
// compared to the millisecond: a line shown at X is ">= X" and "<= X", not "< X"
// or "> X", and "= X".
func TestOrionLogQueryComparesTimesToTheMillisecond(t *testing.T) {
	cases := map[query.BinaryWhereClauseType]string{
		query.Gte: "e.DateTime >= @p0",
		query.Lt:  "e.DateTime < @p0",
		query.Gt:  "e.DateTime > @p0",
		query.Lte: "e.DateTime <= @p0",
		query.Eq:  "(e.DateTime >= @p0 AND e.DateTime < @p1)",
		query.Nq:  "(e.DateTime < @p0 OR e.DateTime >= @p1)",
	}
	low, high := "2026-11-12T19:16:45.8295000Z", "2026-11-12T19:16:45.8305000Z"
	for op, clause := range cases {
		req := orionLogsWindowReq(time.Hour)
		req.QueryRequest.Where = orionWhere(query.BinaryWhereClause{"DateTime": {op: "2026-11-12T19:16:45.83Z"}})
		stmt, params, err := buildOrionLogQuery(req)
		require.NoError(t, err, op)
		assert.Contains(t, stmt, clause, op)
		switch op {
		case query.Gte, query.Lt:
			assert.Equal(t, low, params["p0"], op)
		case query.Gt, query.Lte:
			assert.Equal(t, high, params["p0"], op)
		default:
			assert.Equal(t, low, params["p0"], op)
			assert.Equal(t, high, params["p1"], op)
		}
	}
}

func TestOrionDuration(t *testing.T) {
	for d, want := range map[time.Duration]string{
		24 * time.Hour:                 "24 hours",
		48 * time.Hour:                 "2 days",
		7 * 24 * time.Hour:             "7 days",
		100*time.Hour + 19*time.Minute: "4 days 4 hours",
		25 * time.Hour:                 "1 day 1 hour",
		6*time.Hour + 30*time.Minute:   "6h30m",
		6 * time.Hour:                  "6h",
	} {
		assert.Equal(t, want, orionDuration(d), d.String())
	}
}

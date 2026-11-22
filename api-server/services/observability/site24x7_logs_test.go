package observability

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations/site24x7client"
	"nudgebee/services/query"
)

var (
	s247Syslog = site24x7client.LogType{DisplayName: "NB Syslog", Name: "nbsyslog", Fields: []string{"host", "process", "message"}, Usage: 900}
	s247Auth   = site24x7client.LogType{DisplayName: "NB Auth Log", Name: "nbauthlog", Fields: []string{"host", "process", "message"}, Usage: 50}
	s247Infra  = site24x7client.LogType{DisplayName: site24x7client.InfrastructureEvents, Name: "s247oneindex", BuiltIn: true,
		Fields: []string{"message", "severity", "sourcename", "ipaddress", "monitorid", "eventtype", "layer"}}
	s247Types = []site24x7client.LogType{s247Syslog, s247Auth, s247Infra}
)

func s247Where(b query.BinaryWhereClause) query.QueryWhereClause {
	return query.QueryWhereClause{Binary: b}
}

func s247PlanText(t *testing.T, w query.QueryWhereClause) []string {
	t.Helper()
	plan, err := s247Plan(s247Types, w)
	require.NoError(t, err)
	out := make([]string, len(plan))
	for i, p := range plan {
		out[i] = p.Query
	}
	return out
}

func TestS247Plan_FoldsEachTypeAndNeverSendsAMissingField(t *testing.T) {
	assert.Equal(t, []string{`logtype="NB Syslog"`, `logtype="NB Auth Log"`, `logtype="Infrastructure Events"`},
		s247PlanText(t, query.QueryWhereClause{}), "no filter reads every type")

	assert.Equal(t, []string{
		`logtype="NB Syslog" and host="web-01"`,
		`logtype="NB Auth Log" and host="web-01"`,
		`logtype="Infrastructure Events" and sourcename="web-01"`,
	}, s247PlanText(t, s247Where(query.BinaryWhereClause{"host": {query.Eq: "web-01"}})), "Infrastructure Events name the machine sourcename")

	assert.Equal(t, []string{`logtype="Infrastructure Events" and severity="Down"`},
		s247PlanText(t, s247Where(query.BinaryWhereClause{"severity": {query.Eq: "Down"}})), "a positive condition on a missing field skips the type")

	assert.Equal(t, []string{`logtype="NB Syslog"`, `logtype="NB Auth Log"`, `logtype="Infrastructure Events" and severity!="Down"`},
		s247PlanText(t, s247Where(query.BinaryWhereClause{"severity": {query.Nq: "Down"}})), "a negative one is true where the field is missing")

	// An _or over a field only one type has still reads the others by the other branch.
	or := query.QueryWhereClause{Or: []query.QueryWhereClause{
		s247Where(query.BinaryWhereClause{"host": {query.Eq: "web-01"}}),
		s247Where(query.BinaryWhereClause{"severity": {query.Eq: "Down"}}),
	}}
	assert.Equal(t, []string{
		`logtype="NB Syslog" and host="web-01"`,
		`logtype="NB Auth Log" and host="web-01"`,
		`logtype="Infrastructure Events" and (sourcename="web-01" or severity="Down")`,
	}, s247PlanText(t, or))

	assert.Equal(t, []string{`logtype="NB Syslog" and message CONTAINS "error"`},
		s247PlanText(t, s247Where(query.BinaryWhereClause{"log_type": {query.Eq: "NB Syslog"}, "message": {query.IContains: "error"}})))
}

func TestS247Plan_Operators(t *testing.T) {
	one := func(field string, op query.BinaryWhereClauseType, v any) string {
		plan, err := s247Plan([]site24x7client.LogType{s247Syslog}, s247Where(query.BinaryWhereClause{field: {op: v}}))
		require.NoError(t, err, "%s %s", field, op)
		return strings.TrimPrefix(plan[0].Query, `logtype="NB Syslog" and `)
	}
	assert.Equal(t, `process!="cron"`, one("app", query.Nq, "cron"))
	assert.Equal(t, `process in("nbapp","nbcron")`, one("app", query.In, []any{"nbapp", "nbcron"}))
	assert.Equal(t, `process notin("nbapp")`, one("app", query.NotIn, []any{"nbapp"}))
	assert.Equal(t, `message NOTCONTAINS "alpha"`, one("message", query.NIContains, "alpha"))
	assert.Equal(t, `message LIKE "*disk full*"`, one("message", query.Contains, "disk full"))
	assert.Equal(t, `message LIKE "NB-E2E*alpha*"`, one("message", query.Like, "NB-E2E%alpha%"))
	assert.Equal(t, `message NOTCONTAINS "alpha"`, one("message", query.NLike, "alpha"), "the Builder's not-icontains chip")
	assert.Equal(t, `message="a.b"`, one("content", query.Eq, "a.b"), "an alias reaches the source already mapped, but the canonical name works too")

	refused := []struct {
		field string
		op    query.BinaryWhereClauseType
		v     any
		want  string
	}{
		{"message", query.ILike, "%error%", "no case-insensitive substring"},
		{"message", query.NLike, "%alpha%", "no NOT LIKE"},
		{"message", query.Eq, `a"b`, "quote or backslash"},
		{"message", query.Regex, "a.*", "does not support"},
		{"pod", query.Eq, "x", `no field "pod"`},
	}
	for _, r := range refused {
		_, err := s247Plan([]site24x7client.LogType{s247Syslog}, s247Where(query.BinaryWhereClause{r.field: {r.op: r.v}}))
		assert.ErrorContains(t, err, r.want, "%s %s", r.field, r.op)
	}
}

func TestS247Plan_NotIsPushedDownOrRefused(t *testing.T) {
	not := func(inner query.QueryWhereClause) query.QueryWhereClause { return query.QueryWhereClause{Not: &inner} }
	assert.Equal(t, []string{`logtype="NB Syslog" and process!="nbapp"`},
		s247PlanTextFor(t, []site24x7client.LogType{s247Syslog}, not(s247Where(query.BinaryWhereClause{"app": {query.Eq: "nbapp"}}))))
	assert.Equal(t, []string{`logtype="NB Syslog" and message NOTCONTAINS "alpha"`},
		s247PlanTextFor(t, []site24x7client.LogType{s247Syslog}, not(s247Where(query.BinaryWhereClause{"message": {query.IContains: "alpha"}}))))

	_, err := s247Plan(s247Types, not(query.QueryWhereClause{And: []query.QueryWhereClause{s247Where(query.BinaryWhereClause{"host": {query.Eq: "a"}})}}))
	assert.ErrorContains(t, err, "cannot negate a group")
	_, err = s247Plan(s247Types, not(s247Where(query.BinaryWhereClause{"message": {query.Contains: "x"}})))
	assert.ErrorContains(t, err, "cannot negate _contains")
}

func s247PlanTextFor(t *testing.T, types []site24x7client.LogType, w query.QueryWhereClause) []string {
	t.Helper()
	plan, err := s247Plan(types, w)
	require.NoError(t, err)
	out := make([]string, len(plan))
	for i, p := range plan {
		out[i] = p.Query
	}
	return out
}

func TestS247Plan_RefusesRatherThanReadingASubset(t *testing.T) {
	var many []site24x7client.LogType
	for i := 0; i < 5; i++ {
		many = append(many, site24x7client.LogType{DisplayName: fmt.Sprintf("T%d", i), Fields: []string{"message"}})
	}
	_, err := s247Plan(many, query.QueryWhereClause{})
	assert.ErrorContains(t, err, "would read 5 Site24x7 log types (T0, T1, T2, T3, T4)")

	_, err = s247Plan(s247Types, s247Where(query.BinaryWhereClause{"log_type": {query.Eq: "No Such"}}))
	assert.ErrorContains(t, err, "no log type of this Site24x7 connection can match")
}

func TestS247CodeQueries(t *testing.T) {
	ok := []string{
		`logtype="NB Syslog" and process notin("a")`,
		`logtype="NB Syslog" and message NOTCONTAINS "x"`,
		`logtype="NB Syslog" and message CONTAINS "cannot not"`,
		"logtype=\"NB Syslog\"\nlogtype=\"NB Auth Log\" and host=\"web-01\"",
	}
	for _, q := range ok {
		_, err := s247CodeQueries(q)
		assert.NoError(t, err, q)
	}
	bad := map[string]string{
		`logtype="NB Syslog" and not (message CONTAINS "x")`: "not ( … )",
		`logtype="NB Syslog" or logtype="NB Auth Log"`:       "exactly one logtype",
		`host="web-01"`: "exactly one logtype",
		"logtype=\"a\"\nlogtype=\"b\"\nlogtype=\"c\"\nlogtype=\"d\"\nlogtype=\"e\"": "at most 4",
	}
	for q, want := range bad {
		_, err := s247CodeQueries(q)
		assert.ErrorContains(t, err, want, q)
	}
}

func s247Row(at time.Time, fields map[string]string) site24x7client.LogRow {
	return site24x7client.LogRow{At: at, Fields: fields}
}

func useS247Logs(t *testing.T) *s247MetricsHarness {
	t.Helper()
	h := useS247Metrics(t)
	h.api.logTypes = s247Types
	h.api.zone = "Asia/Kolkata"
	base := h.now.Add(-30 * time.Minute)
	h.api.logRows = map[string][]site24x7client.LogRow{
		"NB Syslog": {
			s247Row(base.Add(1*time.Minute), map[string]string{"host": "web-01", "process": "nbapp", "message": "s1"}),
			s247Row(base.Add(3*time.Minute), map[string]string{"host": "web-01", "process": "nbapp", "message": "s3"}),
			s247Row(base.Add(5*time.Minute), map[string]string{"host": "web-02", "process": "cron", "message": "s5"}),
			s247Row(h.now.Add(-3*time.Hour), map[string]string{"host": "web-01", "message": "outside the window"}),
		},
		"NB Auth Log": {
			s247Row(base.Add(2*time.Minute), map[string]string{"host": "web-01", "process": "sshd", "message": "a2"}),
			s247Row(base.Add(4*time.Minute), map[string]string{"host": "web-01", "process": "sshd", "message": "a4"}),
		},
		site24x7client.InfrastructureEvents: {
			s247Row(base.Add(6*time.Minute), map[string]string{"sourcename": "web-01", "severity": "Down", "message": "i6"}),
		},
	}
	return h
}

func TestSite24x7Logs_MergesTypesInTimeOrderAndPages(t *testing.T) {
	h := useS247Logs(t)
	src := &Site24x7LogSource{}
	req := FetchLogRequest{AccountId: "acc-1", StartTime: h.now.Add(-time.Hour).UnixMilli(), EndTime: h.now.UnixMilli(), Limit: 3}

	page1, details, err := src.QueryLogsDetailed(s247TestCtx(), req)
	require.NoError(t, err)
	assert.Equal(t, []string{"i6", "s5", "a4"}, s247Messages(page1), "newest first across the three types")
	require.NotNil(t, details.Total)
	assert.Equal(t, int64(7), *details.Total, "the sum of each type's matches")

	req.Offset = 3
	page2, _, err := src.QueryLogsDetailed(s247TestCtx(), req)
	require.NoError(t, err)
	assert.Equal(t, []string{"s3", "a2", "s1"}, s247Messages(page2), "page 2 repeats nothing from page 1")

	infra := page1[0]
	assert.Equal(t, "web-01", infra.Labels["host"], "sourcename is also host")
	assert.Equal(t, site24x7client.InfrastructureEvents, infra.Labels["log_type"])
	assert.Equal(t, "down", infra.Severity)
	assert.IsType(t, int64(0), infra.Labels["timestamp"], "labels.timestamp is epoch nanoseconds")
	assert.Equal(t, "nbapp", page2[0].Labels["app"])

	// Every search ran in the account's zone, for offset+limit rows.
	searches := h.api.searchLog()
	zoneProbe := searches[0]
	assert.Equal(t, `logtype="Infrastructure Events"`, zoneProbe.query)
	assert.Equal(t, h.now.UTC().Add(-40*time.Hour).Format(site24x7client.AppLogTime), zoneProbe.start, "the zone is learned from a window in the past for every zone")
	ist := time.FixedZone("IST", 5*3600+1800)
	for _, s := range searches[1:] {
		assert.Equal(t, h.now.In(ist).Format(site24x7client.AppLogTime), s.end)
	}
	assert.Equal(t, 6, searches[len(searches)-1].to, "offset+limit rows per type")

	req.Offset, req.Limit = 0, 10
	req.SortFields = []SortField{{ColumnName: "timestamp", Order: "asc"}}
	asc, _, err := src.QueryLogsDetailed(s247TestCtx(), req)
	require.NoError(t, err)
	assert.Equal(t, []string{"s1", "a2", "s3", "a4", "s5", "i6"}, s247Messages(asc), "oldest first; the row outside the window is dropped")
}

func s247Messages(logs []OutputLog) []string {
	out := make([]string, len(logs))
	for i, l := range logs {
		out[i] = l.Message
	}
	return out
}

func TestSite24x7Logs_Refusals(t *testing.T) {
	h := useS247Logs(t)
	src := &Site24x7LogSource{}
	_, _, err := src.QueryLogsDetailed(s247TestCtx(), FetchLogRequest{AccountId: "acc-1", StartTime: h.now.Add(-8 * 24 * time.Hour).UnixMilli(), EndTime: h.now.UnixMilli()})
	assert.ErrorContains(t, err, "at most 7 days")
	_, _, err = src.QueryLogsDetailed(s247TestCtx(), FetchLogRequest{AccountId: "acc-1", Offset: 900, Limit: 200})
	assert.ErrorContains(t, err, "at most 1000 rows")
	_, _, err = src.QueryLogsDetailed(s247TestCtx(), FetchLogRequest{AccountId: "acc-1", Query: `logtype="NB Syslog" and not (message CONTAINS "x")`})
	assert.ErrorContains(t, err, "not ( … )")
}

func TestSite24x7Logs_ZoneMustBeLearned(t *testing.T) {
	h := useS247Logs(t)
	h.api.zone = ""
	_, _, err := (&Site24x7LogSource{}).QueryLogsDetailed(s247TestCtx(), FetchLogRequest{AccountId: "acc-1"})
	assert.ErrorContains(t, err, "could not learn the Site24x7 account's time zone")
}

func TestSite24x7Logs_ZoneIsCachedADay(t *testing.T) {
	h := useS247Logs(t)
	src := &Site24x7LogSource{}
	for i := 0; i < 2; i++ {
		_, _, err := src.QueryLogsDetailed(s247TestCtx(), FetchLogRequest{AccountId: "acc-1", Query: `logtype="NB Syslog"`})
		require.NoError(t, err)
	}
	probes := 0
	for _, s := range h.api.searchLog() {
		if s.query == `logtype="Infrastructure Events"` && s.to == 1 {
			probes++
		}
	}
	assert.Equal(t, 1, probes)
}

func TestSite24x7Logs_LabelsAndValues(t *testing.T) {
	h := useS247Logs(t)
	src := &Site24x7LogSource{}
	labels, err := src.QueryLabels(s247TestCtx(), FetchLogLabelRequest{AccountId: "acc-1"})
	require.NoError(t, err)
	var names []string
	for _, l := range labels {
		names = append(names, l.Label)
	}
	assert.Equal(t, []string{"log_type", "app", "host", "ip", "message", "severity"}, names)

	vals := func(label string) []string {
		out, err := src.QueryLabelValues(s247TestCtx(), FetchLogLabelValuesRequest{AccountId: "acc-1", LabelName: label})
		require.NoError(t, err)
		var vs []string
		for _, v := range out {
			vs = append(vs, v.Value)
		}
		return vs
	}
	assert.Equal(t, []string{"NB Syslog", "NB Auth Log", "Infrastructure Events"}, vals("log_type"))
	assert.Equal(t, []string{"web-01", "web-02"}, vals("host"), "from the logs themselves, Infrastructure Events' sourcename included")
	before := len(h.api.searchLog())
	vals("host")
	assert.Equal(t, before, len(h.api.searchLog()), "cached")
	assert.Empty(t, vals("message"))
}

func TestSite24x7Logs_PresenceIgnoresInfrastructureEvents(t *testing.T) {
	h := useS247Logs(t)
	src := &Site24x7LogSource{}
	since, until := h.now.Add(-10*time.Minute), h.now
	has, err := src.HasRecentLogs(s247TestCtx(), "acc-1", since, until)
	require.NoError(t, err)
	assert.False(t, has, "only Infrastructure Events in the last 10 minutes: AppLogs is not shipping")

	h.now = h.now.Add(s247PresenceTTL + time.Second)
	h.api.logRows["NB Auth Log"] = append(h.api.logRows["NB Auth Log"], s247Row(h.now.Add(-time.Minute), map[string]string{"message": "fresh"}))
	has, err = src.HasRecentLogs(s247TestCtx(), "acc-1", h.now.Add(-10*time.Minute), h.now)
	require.NoError(t, err)
	assert.True(t, has)
	var _ LogPresenceSource = src
}

func TestSite24x7Logs_OptInAndCardGate(t *testing.T) {
	assert.True(t, servesOnlyAsExplicitDefault("site24x7", "logs"), "a linked but unmarked connection never serves logs")
	assert.False(t, vmHostLogsCardSupported("site24x7"))
	assert.True(t, vmHostLogsCardSupported("orion"))
	src, err := getLogSource("site24x7", "user")
	require.NoError(t, err)
	assert.IsType(t, &Site24x7LogSource{}, src)
	var _ DetailedLogSource = &Site24x7LogSource{}
}

func TestSite24x7Logs_QuotaHoldsInteractiveReadsOnly(t *testing.T) {
	h := useS247Logs(t)
	h.api.zone = "Asia/Kolkata"
	_, _, err := (&Site24x7LogSource{}).QueryLogsDetailed(s247TestCtx(), FetchLogRequest{AccountId: "acc-1", Query: `logtype="NB Syslog"`})
	require.NoError(t, err)
	h.api.searchErr = fmt.Errorf("limit: %w", site24x7client.ErrQuota)
	_, _, err = (&Site24x7LogSource{}).QueryLogsDetailed(s247TestCtx(), FetchLogRequest{AccountId: "acc-1", Query: `logtype="NB Syslog"`})
	require.Error(t, err)
	assert.True(t, s247Interactive.open("int-1"))
	assert.False(t, s247Shared.open("int-1"), "alert cards keep reading")
}

// Fresh-context review findings 1, 3 and 4: Code mode accepts only one
// logtype="<name>" head, labels rows with that name, and single quotes are quotes.
func TestS247CodeQueries_OnlyOneQuotedLogTypeHead(t *testing.T) {
	refused := []string{
		`logtype in ("A","B")`,
		`logtype notin ("A")`,
		`logtype!="A"`,
		`logtype LIKE "*"`,
		`logtype=Foo and message="x"`,
		`logtype="A" and logtype="B"`,
	}
	for _, q := range refused {
		_, err := s247CodeQueries(q)
		assert.Error(t, err, q)
	}
	_, err := s247CodeQueries(`logtype="A" and message CONTAINS 'x not y'`)
	assert.NoError(t, err, "not inside a single-quoted value is a word, not an operator")
	assert.Equal(t, "NB Syslog", s247QueryLogType(`logtype="NB Syslog" and message="x"`))
	assert.Equal(t, "", s247QueryLogType(`logtype=Foo and message="x"`))
}

// Finding 5: the path's end is rounded up to the next second, so the last
// second's rows come back; the row filter keeps the exact window.
func TestSite24x7Logs_LastSecondOfTheWindowIsRead(t *testing.T) {
	h := useS247Logs(t)
	end := h.now.Add(900 * time.Millisecond)
	h.api.logRows["NB Syslog"] = append(h.api.logRows["NB Syslog"], s247Row(h.now.Add(500*time.Millisecond), map[string]string{"message": "last second"}))
	logs, _, err := (&Site24x7LogSource{}).QueryLogsDetailed(s247TestCtx(), FetchLogRequest{AccountId: "acc-1", Query: `logtype="NB Syslog"`, StartTime: h.now.Add(-time.Minute).UnixMilli(), EndTime: end.UnixMilli()})
	require.NoError(t, err)
	require.NotEmpty(t, logs)
	assert.Equal(t, "last second", logs[0].Message)
	ist := time.FixedZone("IST", 5*3600+1800)
	searches := h.api.searchLog()
	assert.Equal(t, h.now.Add(time.Second).In(ist).Format(site24x7client.AppLogTime), searches[len(searches)-1].end)
}

// AppLogs need Operations.Read, which the metrics and card token does not carry.
// A refusal on a logs read pauses logs only, with advice; cards keep reading.
func TestSite24x7Logs_ScopeRefusalPausesLogsOnly(t *testing.T) {
	h := useS247Logs(t)
	var gotScopes []string
	origAPI := s247NewAPI
	s247NewAPI = func(cfg site24x7client.Config) (s247API, error) {
		gotScopes = append(gotScopes, cfg.Scopes)
		return origAPI(cfg)
	}
	h.api.searchErr = fmt.Errorf("refused: %w", site24x7client.ErrCredentials)
	h.api.logTypes = nil
	_, _, err := (&Site24x7LogSource{}).QueryLogsDetailed(s247TestCtx(), FetchLogRequest{AccountId: "acc-1", Query: `logtype="NB Syslog"`})
	require.Error(t, err)
	assert.ErrorContains(t, err, "Site24x7.Operations.Read")
	assert.Contains(t, gotScopes, site24x7client.LogsScopes)
	assert.False(t, s247Shared.open("int-1", "int-1|acc-1"), "alert cards are not paused by a logs refusal")
	assert.False(t, s247Interactive.open("int-1"), "metrics reads are not paused either")

	_, err = openS247LogsSession(s247TestCtx(), "acc-1")
	assert.ErrorIs(t, err, errS247LogsScope, "logs stay paused with the advice")
	_, err = openS247Session(s247TestCtx(), "acc-1")
	assert.NoError(t, err)
}

func TestS247LogsScopes_SeparateTokenKey(t *testing.T) {
	base := site24x7client.Config{IntegrationID: "i", DataCenter: "in", ClientID: "1000.x", ClientSecret: "s"}
	logs := base
	logs.Scopes = site24x7client.LogsScopes
	assert.NotEqual(t, base.CacheKey(), logs.CacheKey())
	same := base
	same.Scopes = site24x7client.Scopes
	assert.Equal(t, base.CacheKey(), same.CacheKey(), "the default scopes keep the existing keys")
}

package observability

import (
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/integrations/orionclient"
	"nudgebee/services/query"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Live end-to-end checks against a real SolarWinds Platform (Orion) server,
// running the statements buildOrionVMQueries actually produces and converting the
// rows with the real converter. Everything else in this file's package is tested
// against hand-built payloads, so this is the only check that proves the SWQL is
// valid, the column aliases survive, and the units land where the keys expect.
//
// Skipped unless explicitly enabled, so it never runs in CI:
//
//	LIVE_ORION_URL=https://localhost:27774 \
//	LIVE_ORION_USER=admin LIVE_ORION_PASSWORD=... \
//	LIVE_ORION_NODE_ID=1 \
//	go test ./observability/ -run TestLiveOrion -v
//
// Unlike the other live tests here it needs no database or encryption key: the
// connection details are passed in, because this exercises the query layer rather
// than integration storage.
//
// Read-only: issues SELECTs only.
func liveOrionConfig(t *testing.T) (orionclient.Config, string) {
	t.Helper()
	url, user, pass := os.Getenv("LIVE_ORION_URL"), os.Getenv("LIVE_ORION_USER"), os.Getenv("LIVE_ORION_PASSWORD")
	nodeID := os.Getenv("LIVE_ORION_NODE_ID")
	if url == "" || user == "" || pass == "" || nodeID == "" {
		t.Skip("set LIVE_ORION_URL, LIVE_ORION_USER, LIVE_ORION_PASSWORD and LIVE_ORION_NODE_ID to run")
	}
	require.True(t, orionNodeIDValid(nodeID), "LIVE_ORION_NODE_ID must be an Orion NodeID")
	return orionclient.Config{
		BaseURL:       url,
		Username:      user,
		Password:      pass,
		TLSSkipVerify: true, // the test bed serves SWIS with its self-signed certificate
	}, nodeID
}

// runLiveOrion executes one built statement the way FetchMetricsQuery does.
func runLiveOrion(t *testing.T, cfg orionclient.Config, swql string) []Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	end := time.Now().UTC()
	start := end.Add(-6 * time.Hour)
	params := orionParamsFor(swql, map[string]any{
		"start": start.Format(orionTimeLayout),
		"end":   end.Format(orionTimeLayout),
	})

	rows, err := cfg.Query(ctx, swql, params)
	require.NoError(t, err, "SWQL rejected by the server:\n%s", swql)
	return orionRowsToSeries(rows, end)
}

func TestLiveOrion_VMQueriesRunAndCarryOrionsNumbers(t *testing.T) {
	cfg, nodeID := liveOrionConfig(t)
	meta := RequestMetadata{VMInstance: nodeID}

	queries := buildOrionVMQueries(meta, orionVMKeyList())
	require.NotEmpty(t, queries)

	// What the node itself reports, to check the rendered numbers against.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	nodeRows, err := cfg.Query(ctx, "SELECT CPUCount, TotalMemory FROM Orion.Nodes WHERE NodeID = @id", map[string]any{"id": nodeID})
	require.NoError(t, err)
	require.Len(t, nodeRows, 1)
	cores, _ := orionFloat(nodeRows[0]["CPUCount"])
	totalMemory, _ := orionFloat(nodeRows[0]["TotalMemory"])

	for key, swql := range queries {
		t.Run(key, func(t *testing.T) {
			series := runLiveOrion(t, cfg, swql)
			if len(series) == 0 {
				// A volume key is empty on a node whose volumes Orion does not
				// monitor. That is the integration behaving correctly, so it is
				// reported rather than failed.
				t.Skipf("%s returned no rows; Orion is not collecting it for node %s", key, nodeID)
			}
			values := series[0].Values
			require.NotEmpty(t, values)

			for _, v := range values {
				assert.GreaterOrEqual(t, v, 0.0, "%s must not be negative", key)
			}

			switch UtilisationKey(key) {
			case KeyCPUUsage, KeyCPUUsageLine:
				// Cores, not the percentage Orion stores: a fully busy machine
				// cannot exceed its core count.
				if cores > 0 {
					for _, v := range values {
						assert.LessOrEqual(t, v, cores*1.05, "cpu_usage is cores; %v exceeds the node's %v", v, cores)
					}
				}
			case KeyCPUTotal:
				assert.Equal(t, cores, values[0])
			case KeyMemoryUsage, KeyMemoryUsageLine:
				// Bytes, and never more than the machine has.
				if totalMemory > 0 {
					for _, v := range values {
						assert.LessOrEqual(t, v, totalMemory*1.05, "memory_usage is bytes; %v exceeds the node's %v", v, totalMemory)
					}
				}
			case KeyMemTotal:
				assert.InDelta(t, totalMemory, values[0], totalMemory*0.01)
			}
		})
	}
}

func TestLiveOrion_FleetQueriesCarryTheMatchingLabels(t *testing.T) {
	cfg, _ := liveOrionConfig(t)

	queries := buildOrionVMFleetQueries(orionVMFleetKeyList())
	require.Len(t, queries, len(orionVMFleetKeyList()))

	for key, swql := range queries {
		t.Run(key, func(t *testing.T) {
			series := runLiveOrion(t, cfg, swql)
			require.NotEmpty(t, series, "no polled node answered %s", key)

			for _, s := range series {
				assert.NotEmpty(t, s.Metric["instance"], "every fleet series needs an instance to match on")
				assert.True(t, orionNodeIDValid(s.Metric["instance"]))
			}
			switch UtilisationKey(key) {
			case KeyVMFleetIdentity:
				assert.NotEmpty(t, series[0].Metric["local_ipv4"], "the VM list matches on local_ipv4")
			case KeyVMFleetHostname:
				assert.NotEmpty(t, series[0].Metric["hostname"], "the VM list matches on hostname")
			}
		})
	}
}

// The resolver's ambiguity rule is not theoretical: on the test bed two nodes share
// one IP address, so a lookup by IP must resolve to nothing rather than pick one.
func TestLiveOrion_ProbeStatementsAreValid(t *testing.T) {
	cfg, _ := liveOrionConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	for _, probe := range orionNodeProbes(RequestMetadata{VMIP: "10.0.0.1", VMHostname: "nonexistent-host"}) {
		rows, err := cfg.Query(ctx, probe.Query, probe.Params)
		require.NoError(t, err, "probe by %s was rejected:\n%s", probe.Using, probe.Query)
		assert.Empty(t, rows, "a hostname that does not exist must match no node")
	}
}

func TestLiveOrion_KubernetesIsNotAvailable(t *testing.T) {
	cfg, _ := liveOrionConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	// The reason Kubernetes is out of scope, asserted against the server rather
	// than left as a claim in a comment: nothing in Orion's container tables names
	// a namespace, pod, workload, request or limit.
	rows, err := cfg.Query(ctx, `SELECT EntityName, Name FROM Metadata.Property `+
		`WHERE EntityName LIKE 'Orion.Cman%' AND (Name LIKE '%Limit%' OR Name LIKE '%Request%' `+
		`OR Name LIKE '%Namespace%' OR Name LIKE '%Pod%' OR Name LIKE '%Workload%')`, nil)
	require.NoError(t, err)
	if len(rows) > 0 {
		var found []string
		for _, r := range rows {
			found = append(found, orionLabel(r["EntityName"])+"."+orionLabel(r["Name"]))
		}
		t.Fatalf("this Orion version exposes Kubernetes columns we assumed absent (%s); revisit the Kubernetes scope decision in nb-orion-observability-spec.md",
			strings.Join(found, ", "))
	}
}

// The metadata methods back the Code tab's entity and column pickers. They were
// written from the SWIS schema; these run them against a real server.
func TestLiveOrion_MetadataMethodsAnswer(t *testing.T) {
	cfg, _ := liveOrionConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	entities, err := cfg.Query(ctx, "SELECT FullName FROM Metadata.Entity WHERE FullName LIKE 'Orion.%' ORDER BY FullName", nil)
	require.NoError(t, err)
	require.NotEmpty(t, entities, "an Orion server must publish its entities")

	var names []string
	for _, row := range entities {
		names = append(names, orionLabel(row["FullName"]))
	}
	assert.Contains(t, names, "Orion.Nodes")
	assert.Contains(t, names, "Orion.CPULoad")

	// Columns of one entity, the query FetchMetricsLabels issues.
	cols, err := cfg.Query(ctx,
		"SELECT Name FROM Metadata.Property WHERE EntityName = @entity AND IsNavigable = false ORDER BY Name",
		map[string]any{"entity": "Orion.CPULoad"})
	require.NoError(t, err)
	var colNames []string
	for _, row := range cols {
		colNames = append(colNames, orionLabel(row["Name"]))
	}
	for _, want := range []string{"AvgLoad", "AvgMemoryUsed", "NodeID", "ObservationTimestamp"} {
		assert.Contains(t, colNames, want, "the VM queries depend on this column")
	}

	// Distinct values of one column, the query FetchMetricLabelValues issues once
	// it has checked the column against the schema above.
	values, err := cfg.Query(ctx, "SELECT DISTINCT NodeID AS v FROM Orion.Nodes", nil)
	require.NoError(t, err)
	assert.NotEmpty(t, values)
}

// SupportsRawQuery is true for this provider, so a person can type SWQL in the
// Code tab. This proves an arbitrary statement runs and converts, and that a bad
// one comes back with Orion's own complaint rather than a generic failure.
func TestLiveOrion_RawQueryPath(t *testing.T) {
	cfg, _ := liveOrionConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	rows, err := cfg.Query(ctx,
		"SELECT TOP 5 ObservationTimestamp AS nb_time, AvgLoad AS nb_value, NodeID AS node FROM Orion.CPULoad ORDER BY ObservationTimestamp DESC", nil)
	require.NoError(t, err)
	series := orionRowsToSeries(rows, time.Now().UTC())
	require.NotEmpty(t, series)
	assert.NotEmpty(t, series[0].Metric["node"], "a non-reserved column becomes a label")
	assert.Equal(t, len(series[0].Timestamps), len(series[0].Values), "timestamps and values stay aligned")

	_, err = cfg.Query(ctx, "SELECT Nope FROM Orion.NotAnEntity", nil)
	require.Error(t, err)
	assert.Contains(t, strings.ToLower(err.Error()), "swis", "the server's own message should survive")
}

// #44106. Users can write their own SWQL, and the integration's login can read the
// credentials SolarWinds stores. Each form a statement could name one in must be
// refused by the client before anything is sent — the error is ours, not the
// server's.
func TestLiveOrion_CredentialReadsNeverReachTheServer(t *testing.T) {
	cfg, _ := liveOrionConfig(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	for _, swql := range []string{
		"SELECT TOP 1 NodeID, RWCommunity FROM Orion.Nodes",
		"SELECT TOP 1 n.Community FROM Orion.Nodes n",
		"SELECT TOP 1 [WebCommunityString] FROM Orion.Nodes",
		"SELECT TOP 1 c.Node.RWCommunity FROM Orion.CPULoad c",
		"SELECT TOP 1 RWPrivacyKey FROM Orion.SNMPv3Credentials",
		"SELECT TOP 1 SNMPAuthPass FROM Cirrus.Nodes",
		"SELECT PropertyName, PropertyValue FROM Orion.ActionsProperties",
		"SELECT TOP 1 a.Properties.PropertyValue FROM Orion.Actions a",
	} {
		_, err := cfg.Query(ctx, swql, nil)
		require.Error(t, err, swql)
		assert.Contains(t, err.Error(), "refusing", "refused by the client, never sent: %s", swql)
		assert.NotContains(t, strings.ToLower(err.Error()), "swis returned", "the server must not have seen it: %s", swql)
	}

	// An ordinary user-written statement still runs.
	rows, err := cfg.Query(ctx, "SELECT TOP 1 NodeID, Caption, IPAddress FROM Orion.Nodes", nil)
	require.NoError(t, err)
	assert.NotEmpty(t, rows)
}

// An aggregate cannot be expressed in SWQL here, so it must be refused rather
// than answered with a full series the caller will read as one collapsed point.
func TestLiveOrion_AggregateIsRefusedNotSilentlyIgnored(t *testing.T) {
	liveOrionConfig(t) // skip unless the live env is configured
	src := &OrionMetricSource{}
	_, err := src.WrapAggregate("SELECT 1", "max")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "not supported")
}

// TestLiveOrion_LogSource runs the log source's own statements on the real
// server: the builder, a typed statement, label values, and the alert query. Needs
// the test bed's node 7 (nb-syslog-probe-sender, log monitoring on, lines
// received) and node 5 (PRD-WEB-PORTAL01, no log monitoring).
func TestLiveOrion_LogSource(t *testing.T) {
	cfg, _ := liveOrionConfig(t)
	prev := orionLogsConfigFn
	orionLogsConfigFn = func(*security.RequestContext, string) (orionclient.Config, error) { return cfg, nil }
	t.Cleanup(func() { orionLogsConfigFn = prev })
	orionLogsLimits = newOrionLogsLimiter()
	sc := security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
	src := &OrionLogSource{}
	end := time.Now()
	week := FetchLogRequest{StartTime: end.Add(-7 * 24 * time.Hour).UnixMilli(), EndTime: end.UnixMilli(), Limit: 50}

	byNode := week
	byNode.QueryRequest.Where = query.QueryWhereClause{Binary: query.BinaryWhereClause{"Caption": {query.Eq: "NB-SYSLOG-PROBE-SENDER"}}}
	logs, err := src.QueryLogs(sc, byNode)
	require.NoError(t, err)
	require.NotEmpty(t, logs)
	severities := map[string]bool{}
	for _, l := range logs {
		severities[l.Severity] = true
		t.Logf("%s %-7s %s %v", l.Timestamp, l.Severity, l.Message, l.Labels["Caption"])
	}
	assert.True(t, severities["error"] && severities["warning"] && severities["info"], "%v", severities)

	// The statement the Code editor is seeded with runs as typed.
	shown, err := src.GetQuery(sc, byNode)
	require.NoError(t, err)
	t.Log(shown)
	edited := week
	edited.Query = strings.Replace(shown, "e.DateTime DESC", "e.DateTime ASC", 1)
	asc, err := src.QueryLogs(sc, edited)
	require.NoError(t, err)
	require.Len(t, asc, len(logs))
	assert.Equal(t, logs[len(logs)-1].Timestamp, asc[0].Timestamp)

	// A message search on one machine over the week; across every machine, the
	// same week is refused before anything is sent.
	search := week
	search.QueryRequest.Where = query.QueryWhereClause{Binary: query.BinaryWhereClause{
		"Message": {query.Contains: "error-level"}, "Caption": {query.In: []any{"nb-syslog-probe-sender"}}}}
	found, err := src.QueryLogs(sc, search)
	require.NoError(t, err)
	require.Len(t, found, 1)
	wide := week
	wide.QueryRequest.Where = query.QueryWhereClause{Binary: query.BinaryWhereClause{"Message": {query.Contains: "error-level"}}}
	_, err = src.QueryLogs(sc, wide)
	require.ErrorContains(t, err, "across every machine")
	values, err := src.QueryLabelValues(sc, FetchLogLabelValuesRequest{LabelName: "node"})
	require.NoError(t, err)
	assert.Contains(t, values, OutputLogLabelValue{Value: "nb-syslog-probe-sender"})

	// The alert path: a machine with log monitoring, one without.
	alert := func(instance string) playbooks.PlaybookActionContext {
		return playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), playbooks.PlaybookEvent{
			Labels: map[string]string{"instance": instance}, Deadline: time.Now().Add(time.Minute)})
	}
	require.True(t, src.CanGenerateQuery(alert("NB-SYSLOG-PROBE-SENDER")))
	stmt, _, err := src.GenerateQuery(alert("NB-SYSLOG-PROBE-SENDER"))
	require.NoError(t, err)
	generated := week
	generated.Query = stmt
	lines, err := src.QueryLogs(sc, generated)
	require.NoError(t, err)
	assert.Len(t, lines, len(logs))
	assert.False(t, src.CanGenerateQuery(alert("prd-web-portal01.corp.example")), "node 5 has no log monitoring")
}

// TestLiveOrion_AgentShapedQueries sends the queries the logs agent is taught for
// Orion (llm/llm-server/agents canonicalProviderQueryExamples) — canonical names,
// its time ranges and its limits — through FetchLogs' preparation to the real
// server. Each must run; the ones naming the test bed's node 7 must find its lines.
func TestLiveOrion_AgentShapedQueries(t *testing.T) {
	cfg, _ := liveOrionConfig(t)
	prev := orionLogsConfigFn
	orionLogsConfigFn = func(*security.RequestContext, string) (orionclient.Config, error) { return cfg, nil }
	t.Cleanup(func() { orionLogsConfigFn = prev })
	sc := security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
	src := &OrionLogSource{}
	errorLevels := []any{"Emergency", "Alert", "Critical", "Error"}

	cases := []struct {
		name      string
		where     query.BinaryWhereClause
		rangeDur  time.Duration
		wantLines bool
		wantNone  bool
	}{
		{"recent logs for a node", query.BinaryWhereClause{"node": {query.Eq: "nb-syslog-probe-sender"}}, 7 * 24 * time.Hour, true, false},
		{"errors on a node", query.BinaryWhereClause{"node": {query.Eq: "nb-syslog-probe-sender"}, "level": {query.In: errorLevels}}, 7 * 24 * time.Hour, true, false},
		{"errors anywhere, last day", query.BinaryWhereClause{"level": {query.In: errorLevels}}, 24 * time.Hour, false, false},
		{"a phrase on a node this week", query.BinaryWhereClause{"node": {query.Eq: "nb-syslog-probe-sender"}, "message": {query.ILike: "%error-level%"}}, 7 * 24 * time.Hour, true, false},
		{"a contains with _ matches it literally", query.BinaryWhereClause{"node": {query.Eq: "nb-syslog-probe-sender"}, "message": {query.Contains: "error_level"}}, 7 * 24 * time.Hour, false, true},
		{"warnings from an IP", query.BinaryWhereClause{"ip": {query.Eq: "10.128.0.65"}, "level": {query.Eq: "warning"}}, 7 * 24 * time.Hour, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			end := time.Now()
			req := FetchLogRequest{StartTime: end.Add(-tc.rangeDur).UnixMilli(), EndTime: end.UnixMilli(), Limit: 5000}
			req.QueryRequest.Where = query.QueryWhereClause{Binary: tc.where}
			_, _, err := prepareLogRequestWhere(sc, src, &req)
			require.NoError(t, err)
			logs, err := src.QueryLogs(sc, req)
			require.NoError(t, err)
			t.Logf("%d lines", len(logs))
			if tc.wantLines {
				assert.NotEmpty(t, logs)
			}
			if tc.wantNone {
				assert.Empty(t, logs, "the _ is not a wildcard: error_level must not match error-level")
			}
		})
	}
}

// TestLiveOrion_LogsActionOnAlerts runs the registered `logs` action — the alert
// log card — on alerts about the test bed's machines, with the provider resolved
// from the database as in production. Needs an account whose default log provider
// is the Orion integration, and the api-server's environment (database + key):
//
//	LIVE_ORION_TENANT_ID=<tenant> LIVE_ORION_ACCOUNT_ID=<account> \
//	  go test ./observability/ -run TestLiveOrion_LogsActionOnAlerts -v
//
// Read-only.
func TestLiveOrion_LogsActionOnAlerts(t *testing.T) {
	tenantID, accountID := os.Getenv("LIVE_ORION_TENANT_ID"), os.Getenv("LIVE_ORION_ACCOUNT_ID")
	if tenantID == "" || accountID == "" {
		t.Skip("set LIVE_ORION_TENANT_ID and LIVE_ORION_ACCOUNT_ID (an account whose default log provider is Orion)")
	}
	orionLogsLimits = newOrionLogsLimiter()
	action, ok := playbooks.GetAction("logs")
	require.True(t, ok)
	auto := action.(playbooks.PlaybookAutoAction)

	// The test bed's lines arrived 2026-11-12 19:16Z; the alert window covers them.
	start := time.Date(2026, 11, 12, 19, 0, 0, 0, time.UTC)
	end := time.Date(2026, 11, 12, 19, 30, 0, 0, time.UTC)
	alert := func(instance string) playbooks.PlaybookActionContext {
		return playbooks.NewPlaybookActionContext(tenantID, accountID, slog.Default(), playbooks.PlaybookEvent{
			EventId: "live-orion", Source: "automation", Status: "RESOLVED",
			Labels:    map[string]string{"instance": instance, "source_tool": "SolarWinds"},
			StartedAt: &start, EndedAt: &end, Deadline: time.Now().Add(2 * time.Minute),
		})
	}

	withLogs := alert("NB-SYSLOG-PROBE-SENDER")
	require.True(t, auto.CanAutoExecute(withLogs), "a log-monitored machine gets the card")
	resp, err := auto.AutoExecute(withLogs)
	require.NoError(t, err)
	require.NotNil(t, resp, "the card has lines")
	var body struct {
		Data []OutputLog `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(resp.GetData().(string)), &body))
	require.NotEmpty(t, body.Data)
	for _, l := range body.Data {
		t.Logf("%s %-7s host=%v %s", l.Timestamp, l.Severity, l.Labels["host"], l.Message)
	}
	t.Logf("card additional_info: title=%v query=%v", resp.GetAdditionalInfo()["title"], resp.GetAdditionalInfo()["executed_query"])

	assert.False(t, auto.CanAutoExecute(alert("prd-web-portal01.corp.example")), "no log monitoring: no card, no log query")
}

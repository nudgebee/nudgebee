package flow_sources

import (
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"nudgebee/services/cloud"
	"nudgebee/services/knowledge_graph/core"
)

const postgresIPLoopback = "postgres_" + ipLoopback

const postgresServerPrefix = "/subscriptions/s/resourcegroups/rg/providers/microsoft.dbforpostgresql/flexibleservers/"

func newPostgresHarness() *cosmosHarness {
	return newCallerHarness(NewAzurePostgresDataPlaneSource(slog.Default()).azureCallerSource)
}

func postgresNode(account, name string, props map[string]interface{}) *core.DbNode {
	return azNode(core.NodeTypeDatabase, "AzureSQLDatabase", account, postgresServerPrefix+name, props)
}

func postgresRow(ip string, n int, kind string) cloud.LogMessage {
	return cloud.LogMessage{Labels: []cloud.LogLabel{
		{Label: "rid", Value: ""}, {Label: "ip", Value: ip},
		{Label: "request_count", Value: strconv.Itoa(n)}, {Label: "failed_request_count", Value: "0"},
		{Label: "last_seen", Value: "2026-11-10T09:28:25Z"}, {Label: "user_agent", Value: "checkout"},
		{Label: "count_kind", Value: kind},
	}}
}

// Lines captured from the test-bed server (PostgreSQL 16, default
// log_line_prefix %t-%c-), as both table modes carry them in Message.
var capturedPostgresLines = []struct {
	line, sid, host, app string
}{
	{"2026-11-10 09:13:59 UTC-6af2e057.918b-LOG:  connection received: host=10.30.1.4 port=59394", "6af2e057.918b", "10.30.1.4", ""},
	{"2026-11-10 09:13:59 UTC-6af2e057.918b-LOG:  connection authorized: user=nbadmin database=orders application_name=nb-43479-fresh SSL enabled (protocol=TLSv1.3)", "6af2e057.918b", "", "nb-43479-fresh"},
	{"2026-11-10 09:22:30 UTC-6af2e254.953e-FATAL:  password authentication failed for user \"nbadmin\"", "6af2e254.953e", "", ""},
	{"2026-11-10 09:14:00 UTC-6af2e058.9194-LOG:  connection received: host=127.0.0.1 port=45666", "6af2e058.9194", "127.0.0.1", ""},
	{"2026-11-10 09:14:00 UTC-6af2e058.9195-LOG:  connection received: host=[local]", "6af2e058.9195", "[local]", ""},
	// A customer log_line_prefix without %c: no session id, the host still parses.
	{"2026-11-10 09:14:00 UTC [1234]: LOG:  connection received: host=10.30.1.5 port=40000", "", "10.30.1.5", ""},
}

// The query's extraction patterns, run over real Azure lines.
func TestPostgresCallerPatterns_CapturedLines(t *testing.T) {
	sid, host, app := regexp.MustCompile(pgSessionIDPattern), regexp.MustCompile(pgReceivedHostPattern), regexp.MustCompile(pgAppNamePattern)
	group := func(re *regexp.Regexp, s string) string {
		if m := re.FindStringSubmatch(s); len(m) > 1 {
			return m[1]
		}
		return ""
	}
	for _, c := range capturedPostgresLines {
		if got := group(sid, c.line); got != c.sid {
			t.Errorf("session id of %q = %q, want %q", c.line, got, c.sid)
		}
		if got := group(host, c.line); got != c.host {
			t.Errorf("host of %q = %q, want %q", c.line, got, c.host)
		}
		if got := group(app, c.line); got != c.app {
			t.Errorf("application_name of %q = %q, want %q", c.line, got, c.app)
		}
	}
}

// A private-access server: the caller in its VNet gets a delegated_vnet edge.
func TestPostgresCallers_PrivateAccess(t *testing.T) {
	delegated := subnetID("s", "rg", "vnet-db", "snet-postgres")
	appSubnet := subnetID("s", "rg", "vnet-db", "snet-app")
	app := siteNode(acctProd, "checkout", appSubnet, "plan")
	server := postgresNode(acctProd, "shopdb", map[string]interface{}{"delegated_subnet_id": delegated})
	h := newPostgresHarness()
	h.rows[lowerResourceID(server)] = []cloud.LogMessage{postgresRow("10.30.1.4", 11859, "connections")}

	edges := h.build(t, []*core.DbNode{subnetNode(acctProd, delegated, "10.30.3.0/24"), subnetNode(acctProd, appSubnet, "10.30.1.0/24"), app, server})
	e := edgeFrom(edges, app)
	if e == nil || e.Source != azurePostgresDataPlaneSourceName || e.Properties["reach"] != reachDelegatedVNet ||
		e.Properties["connection_type"] != "postgres_data_plane" || e.Properties["count_kind"] != "connections" {
		t.Fatalf("edges = %v", edges)
	}
}

// PgBouncer connects from loopback: one near-miss saying "pooled", typed
// loopback, never an edge or a public near-miss.
func TestPostgresCallers_PgBouncerLoopback(t *testing.T) {
	server := postgresNode(acctProd, "shopdb", map[string]interface{}{"delegated_subnet_id": subnetID("s", "rg", "vnet-db", "snet-postgres")})
	h := newPostgresHarness()
	h.rows[lowerResourceID(server)] = []cloud.LogMessage{postgresRow("127.0.0.1", 36, "connections")}
	edges := h.build(t, []*core.DbNode{subnetNode(acctProd, subnetID("s", "rg", "vnet-db", "snet-postgres"), "10.30.3.0/24"), server})
	if len(edges) != 0 {
		t.Fatalf("edges = %v, want none", edges)
	}
	m := h.missFor("127.0.0.1")
	if m == nil || m.ReasonCode != postgresIPLoopback || m.CandidateType != "loopback" || m.Evidence["request_count"] != int64(36) {
		t.Errorf("near-miss = %+v", m)
	}
}

// When one caller's IPs report different count kinds, the weakest wins.
func TestDataPlaneCallers_CountKindWeakestWins(t *testing.T) {
	delegated := subnetID("s", "rg", "vnet-db", "snet-postgres")
	appSubnet := subnetID("s", "rg", "vnet-db", "snet-app")
	app := siteNode(acctProd, "checkout", appSubnet, "plan")
	server := postgresNode(acctProd, "shopdb", map[string]interface{}{"delegated_subnet_id": delegated})
	h := newPostgresHarness()
	h.rows[lowerResourceID(server)] = []cloud.LogMessage{postgresRow("10.30.1.4", 10, "connections"), postgresRow("10.30.1.5", 2, "connection_attempts")}
	edges := h.build(t, []*core.DbNode{subnetNode(acctProd, delegated, "10.30.3.0/24"), subnetNode(acctProd, appSubnet, "10.30.1.0/24"), app, server})
	if e := edgeFrom(edges, app); e == nil || e.Properties["count_kind"] != "connection_attempts" || e.Properties["request_count"] != int64(12) {
		t.Errorf("edges = %v, want one edge with count_kind connection_attempts", edges)
	}
}

// Targets are PostgreSQL flexible servers by id; MySQL servers and databases aren't.
func TestPostgresCallers_Targets(t *testing.T) {
	server := postgresNode(acctProd, "shopdb", nil)
	db := azNode(core.NodeTypeDatabase, "AzureSQLDatabase", acctProd, postgresServerPrefix+"shopdb/databases/orders", nil)
	units := postgresCallerService.resources(&core.FlowSourceBuildRequest{ExistingNodes: []*core.DbNode{server, db, mysqlNode(acctProd, "mydb", nil)}})
	if len(units) != 1 || units[0].ID != lowerResourceID(server) {
		t.Errorf("units = %+v, want only the PostgreSQL server", units)
	}
}

func TestPostgresCallers_WindowDefault(t *testing.T) {
	if w := NewAzurePostgresDataPlaneSource(slog.Default()).window; w != defaultPostgresWindow {
		t.Errorf("window = %s, want %s", w, defaultPostgresWindow)
	}
}

// The query's load-bearing parts, each from the test-bed measurement.
func TestPostgresCallerQueryShape(t *testing.T) {
	for _, want := range []string{
		"PGSQLServerLogs", `Category == "PostgreSQLLogs"`, `column_ifexists("Message", "")`, `print probe=1 | where false`,
		`not(msg has "replication connection")`, `(lvl == "FATAL" and msg has "authentication failed")`,
		`strcat("line:", tostring(new_guid()))`, `by tbl, grp`, `by tbl, ip`, `request_count=max(request_count)`,
		`ip != "[local]" and not(ip startswith "169.254.")`, `where request_count > 0`,
		`count_kind=iff(attempts > 0, "connection_attempts", "connections")`, `top 50 by request_count desc`,
	} {
		if !strings.Contains(postgresCallerQuery, want) {
			t.Errorf("query lacks %q", want)
		}
	}
	// Reserved words in KQL (each failed a live query in this epic).
	for _, reserved := range []string{" first=", " last=", " queries=", " kind="} {
		if strings.Contains(postgresCallerQuery, reserved) {
			t.Errorf("query uses reserved alias %q", reserved)
		}
	}
}

func TestPostgresCallers_Priority(t *testing.T) {
	if GetEdgeSourcePriority(azurePostgresDataPlaneSourceName, core.RelationshipCalls) != EdgePriority9 {
		t.Errorf("CALLS priority = %d, want 9", GetEdgeSourcePriority(azurePostgresDataPlaneSourceName, core.RelationshipCalls))
	}
}

// Loopback as "pooler" is PostgreSQL's opt-in: a Cosmos row from 127.0.0.1
// stays a public near-miss, as before.
func TestDataPlaneCallers_LoopbackPoolerIsPostgresOnly(t *testing.T) {
	cosmos := cosmosNode(acctProd, "cosmos1", nil)
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("127.0.0.1", 5)}
	h.build(t, []*core.DbNode{cosmos})
	if m := h.missFor("127.0.0.1"); m == nil || m.ReasonCode != cosmosIPPublic || m.CandidateType != "public_ip" {
		t.Errorf("cosmos loopback near-miss = %+v, want cosmos_ip_public / public_ip", m)
	}
}

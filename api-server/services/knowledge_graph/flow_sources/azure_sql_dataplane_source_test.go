package flow_sources

import (
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"testing"

	"nudgebee/services/cloud"
	"nudgebee/services/knowledge_graph/core"
)

// The near-miss reason codes the SQL source writes.
const (
	sqlIPPublic               = "sql_" + ipPublic
	sqlIPUnreachableCandidate = "sql_" + ipUnreachableCandidate
	sqlIPOutsideKnownPaths    = "sql_" + ipOutsideKnownPaths
)

const sqlServerPrefix = "/subscriptions/s/resourcegroups/rg/providers/microsoft.sql/servers/"

func newSQLHarness() *cosmosHarness {
	return newCallerHarness(NewAzureSQLDataPlaneSource(slog.Default()).azureCallerSource)
}

// sqlDBNode is a database row the collector stamped with its server's network
// settings (sql_server_id and the reach keys).
func sqlDBNode(account, server, db string, props map[string]interface{}) *core.DbNode {
	p := map[string]interface{}{"sql_server_id": sqlServerPrefix + server, "region": "westus3"}
	for k, v := range props {
		p[k] = v
	}
	return azNode(core.NodeTypeDatabase, "AzureSQLDatabase", account, sqlServerPrefix+server+"/databases/"+db, p)
}

func sqlRow(server, db, ip string, n int) cloud.LogMessage {
	return cloud.LogMessage{Labels: []cloud.LogLabel{
		{Label: "rid", Value: sqlServerPrefix + server + "/databases/" + db}, {Label: "ip", Value: ip},
		{Label: "request_count", Value: strconv.Itoa(n)}, {Label: "failed_request_count", Value: "0"},
		{Label: "last_seen", Value: "2026-11-06T09:30:00Z"}, {Label: "user_agent", Value: "app"},
	}}
}

// One query per server feeds every database on it; master and databases outside
// the build are dropped; the claim is the server's.
func TestSQLCallers_OneQueryPerServerRoutesToDatabases(t *testing.T) {
	sn := subnetID("s", "rg", "vnet-w3", "snet-app")
	app := siteNode(acctProd, "checkout", sn, "plan")
	rule := map[string]interface{}{"allowed_subnet_ids": []string{sn}}
	orders := sqlDBNode(acctProd, "shop", "orders", rule)
	users := sqlDBNode(acctProd, "shop", "users", rule)
	master := sqlDBNode(acctProd, "shop", "master", rule)
	h := newSQLHarness()
	h.rows[sqlServerPrefix+"shop"] = []cloud.LogMessage{
		sqlRow("shop", "orders", "10.20.2.254", 30), sqlRow("shop", "users", "10.20.2.254", 5),
		sqlRow("shop", "master", "10.20.2.254", 3), sqlRow("shop", "ghost", "10.20.2.254", 1),
	}

	edges := h.build(t, []*core.DbNode{subnetNode(acctProd, sn, "10.20.2.0/24", "Microsoft.Sql"), app, orders, users, master})

	if h.queries != 1 {
		t.Fatalf("queries = %d, want 1 per server", h.queries)
	}
	got := map[string]int64{}
	for _, e := range edges {
		if e.SourceNodeID != app.ID || e.Source != azureSQLDataPlaneSourceName || e.Properties["connection_type"] != "sql_data_plane" ||
			e.Properties["reach"] != reachAllowedSubnet {
			t.Errorf("edge %s -> %s props %v", e.SourceNodeID, e.DestinationNodeID, e.Properties)
		}
		got[e.DestinationNodeID] = e.Properties["request_count"].(int64)
	}
	if len(got) != 2 || got[orders.ID] != 30 || got[users.ID] != 5 {
		t.Errorf("edges by database = %v, want orders 30, users 5, nothing to master", got)
	}
	if _, ok := h.store.rows[fakeKey(cosmosTestTenant, azureSQLDataPlaneSourceName, sqlServerPrefix+"shop")]; !ok {
		t.Error("no claim row keyed by the server id")
	}
}

// A public IP that reached two databases of one server is one near-miss row,
// filed under the server, listing both databases.
func TestSQLCallers_OneNearMissPerServerAndIP(t *testing.T) {
	orders := sqlDBNode(acctProd, "shop", "orders", nil)
	users := sqlDBNode(acctProd, "shop", "users", nil)
	h := newSQLHarness()
	h.rows[sqlServerPrefix+"shop"] = []cloud.LogMessage{sqlRow("shop", "orders", "104.28.217.158", 4), sqlRow("shop", "users", "104.28.217.158", 2)}

	h.build(t, []*core.DbNode{orders, users})

	if len(h.misses) != 1 {
		t.Fatalf("near-misses = %d, want 1", len(h.misses))
	}
	m := h.misses[0]
	targets, _ := m.Evidence["targets"].([]string)
	sort.Strings(targets)
	if m.ReasonCode != sqlIPPublic || m.CandidateNamespace != sqlServerPrefix+"shop" ||
		len(targets) != 2 || targets[0] != orders.Properties["resource_id"] || targets[1] != users.Properties["resource_id"] {
		t.Errorf("near-miss = %s ns=%s targets=%v", m.ReasonCode, m.CandidateNamespace, targets)
	}
}

// Reach: a service endpoint alone admits nothing (a VNet rule is required);
// public access disabled closes the rule path; a failed rules listing never
// vetoes. Each is its own reason code.
func TestSQLCallers_Reach(t *testing.T) {
	sn := subnetID("s", "rg", "vnet-w3", "snet-app")
	cases := []struct {
		name      string
		props     map[string]interface{}
		wantEdge  string // reach value, "" for none
		wantCode  string
		wantNoRow bool
	}{
		{"service endpoint, no rule", nil, "", sqlIPUnreachableCandidate, false},
		{"rule", map[string]interface{}{"allowed_subnet_ids": []string{sn}}, reachAllowedSubnet, "", true},
		{"rule but public access disabled", map[string]interface{}{"allowed_subnet_ids": []string{sn}, "public_network_access": "Disabled"}, "", sqlIPUnreachableCandidate, false},
		{"rules listing failed", map[string]interface{}{"server_network_incomplete": true}, reachOutsideKnownPaths, sqlIPOutsideKnownPaths, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			app := siteNode(acctProd, "checkout", sn, "plan")
			orders := sqlDBNode(acctProd, "shop", "orders", tc.props)
			h := newSQLHarness()
			h.rows[sqlServerPrefix+"shop"] = []cloud.LogMessage{sqlRow("shop", "orders", "10.20.2.254", 7)}
			edges := h.build(t, []*core.DbNode{subnetNode(acctProd, sn, "10.20.2.0/24", "Microsoft.Sql"), app, orders})
			e := edgeFrom(edges, app)
			switch {
			case tc.wantEdge == "" && e != nil:
				t.Errorf("edge with reach %v, want none", e.Properties["reach"])
			case tc.wantEdge != "" && (e == nil || e.Properties["reach"] != tc.wantEdge):
				t.Errorf("edges = %v, want reach %s", edges, tc.wantEdge)
			}
			m := h.missFor("10.20.2.254")
			if tc.wantNoRow && m != nil {
				t.Errorf("near-miss %s, want none", m.ReasonCode)
			}
			if !tc.wantNoRow && (m == nil || m.ReasonCode != tc.wantCode) {
				t.Errorf("near-miss = %+v, want %s", m, tc.wantCode)
			}
		})
	}
}

// Targets are SQL databases the collector stamped, minus master. A row without
// the key (older collector, billing row) and a MySQL database labelled
// AzureSQLDatabase are not targets, and the server is the unit.
func TestSQLCallers_Targets(t *testing.T) {
	orders := sqlDBNode(acctProd, "shop", "orders", nil)
	master := sqlDBNode(acctProd, "shop", "master", nil)
	unstamped := azNode(core.NodeTypeDatabase, "AzureSQLDatabase", acctProd, sqlServerPrefix+"old/databases/legacy", nil)
	mysql := azNode(core.NodeTypeDatabase, "AzureSQLDatabase", acctProd,
		"/subscriptions/s/resourcegroups/rg/providers/microsoft.dbformysql/flexibleservers/my/databases/app", nil)
	got := sqlCallerService.resources(&core.FlowSourceBuildRequest{ExistingNodes: []*core.DbNode{orders, master, unstamped, mysql}})
	if len(got) != 1 || got[0].ID != sqlServerPrefix+"shop" {
		t.Errorf("units = %+v, want only the stamped server", got)
	}
}

// Cosmos and Storage keep one unit per target, keyed by the target's own id, so
// their claims and edges don't move.
func TestDataPlaneCallers_DefaultUnitIsTarget(t *testing.T) {
	cosmos := cosmosNode(acctProd, "cosmos1", nil)
	storage := storageNode(acctProd, "stapp", "westus2", nil)
	req := &core.FlowSourceBuildRequest{ExistingNodes: []*core.DbNode{cosmos, storage}}
	for _, tc := range []struct {
		svc    callerService
		target *core.DbNode
	}{{cosmosCallerService, cosmos}, {storageCallerService, storage}} {
		if tc.svc.unitOf != nil {
			t.Errorf("%s has a unitOf", tc.svc.source)
		}
		units := tc.svc.resources(req)
		if len(units) != 1 || units[0].ID != lowerResourceID(tc.target) {
			t.Errorf("%s units = %+v, want the target's own id", tc.svc.source, units)
		}
	}
}

func TestSQLCallers_WindowDefault(t *testing.T) {
	if w := NewAzureSQLDataPlaneSource(slog.Default()).window; w != defaultSQLWindow {
		t.Errorf("window = %s, want %s", w, defaultSQLWindow)
	}
}

// The query's load-bearing parts, each measured on the test bed.
func TestSQLCallerQueryShape(t *testing.T) {
	for _, want := range []string{
		`Category == "SQLSecurityAuditEvents"`,
		`column_ifexists("client_ip_s", "")`, `column_ifexists("database_name_s", "")`,
		`print probe=1 | where false`,
		`ok == "true"`, `"BATCH COMPLETED"`, `"RPC COMPLETED"`, `"DATABASE AUTHENTICATION SUCCEEDED"`,
		`split(res, "/databases/")[0]`, `res endswith "/databases/master"`,
		`by copy, rid, ip`, `request_count=max(n)`, `where rk <= 50`,
	} {
		if !strings.Contains(sqlCallerQuery, want) {
			t.Errorf("query lacks %q", want)
		}
	}
	if strings.Contains(sqlCallerQuery, "dcount(") {
		t.Error("query uses dcount: the per-copy max is exact")
	}
	for _, reserved := range []string{" first=", " last="} {
		if strings.Contains(sqlCallerQuery, reserved) {
			t.Errorf("query uses reserved alias %q", reserved)
		}
	}
}

func TestSQLCallers_Priority(t *testing.T) {
	if GetEdgeSourcePriority(azureSQLDataPlaneSourceName, core.RelationshipCalls) != EdgePriority9 {
		t.Errorf("CALLS priority = %d, want 9", GetEdgeSourcePriority(azureSQLDataPlaneSourceName, core.RelationshipCalls))
	}
}

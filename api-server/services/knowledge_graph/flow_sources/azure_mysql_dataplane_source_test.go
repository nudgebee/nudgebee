package flow_sources

import (
	"log/slog"
	"strconv"
	"strings"
	"testing"

	"nudgebee/services/cloud"
	"nudgebee/services/knowledge_graph/core"
)

// The near-miss reason codes the MySQL source writes.
const (
	mysqlIPOutsideKnownPaths = "mysql_" + ipOutsideKnownPaths
	mysqlIPForeignAccount    = "mysql_" + ipForeignAccount
)

const mysqlServerPrefix = "/subscriptions/s/resourcegroups/rg/providers/microsoft.dbformysql/flexibleservers/"

func newMySQLHarness() *cosmosHarness {
	return newCallerHarness(NewAzureMySQLDataPlaneSource(slog.Default()).azureCallerSource)
}

// mysqlNode is a MySQL flexible server, labelled AzureSQLDatabase as today.
func mysqlNode(account, name string, props map[string]interface{}) *core.DbNode {
	return azNode(core.NodeTypeDatabase, "AzureSQLDatabase", account, mysqlServerPrefix+name, props)
}

func mysqlRow(ip string, n int, kind string) cloud.LogMessage {
	return cloud.LogMessage{Labels: []cloud.LogLabel{
		{Label: "rid", Value: ""}, {Label: "ip", Value: ip},
		{Label: "request_count", Value: strconv.Itoa(n)}, {Label: "failed_request_count", Value: "0"},
		{Label: "last_seen", Value: "2026-11-10T04:20:00Z"}, {Label: "user_agent", Value: "appuser"},
		{Label: "count_kind", Value: kind},
	}}
}

func peNode(account, name, subnet string, targets ...string) *core.DbNode {
	return azNode(core.NodeTypePrivateEndpoint, "AzurePrivateEndpoint", account,
		"/subscriptions/s/resourcegroups/rg/providers/microsoft.network/privateendpoints/"+name,
		map[string]interface{}{"subnet_id": subnet, "private_link_target_ids": targets})
}

// A private-access server: callers in its own VNet reach it (delegated_vnet);
// count_kind travels to the edge.
func TestMySQLCallers_PrivateAccess(t *testing.T) {
	delegated := subnetID("s", "rg", "vnet-db", "snet-mysql")
	appSubnet := subnetID("s", "rg", "vnet-db", "snet-app")
	app := siteNode(acctProd, "checkout", appSubnet, "plan")
	server := mysqlNode(acctProd, "shopdb", map[string]interface{}{"delegated_subnet_id": delegated})
	h := newMySQLHarness()
	h.rows[lowerResourceID(server)] = []cloud.LogMessage{mysqlRow("10.30.1.4", 31, "audit_events")}

	edges := h.build(t, []*core.DbNode{subnetNode(acctProd, delegated, "10.30.2.0/24"), subnetNode(acctProd, appSubnet, "10.30.1.0/24"), app, server})

	e := edgeFrom(edges, app)
	if e == nil || e.Source != azureMySQLDataPlaneSourceName || e.Properties["reach"] != reachDelegatedVNet ||
		e.Properties["connection_type"] != "mysql_data_plane" || e.Properties["count_kind"] != "audit_events" ||
		e.Properties["request_count"] != int64(31) {
		t.Fatalf("edges = %v", edges)
	}
	if len(h.misses) != 0 {
		t.Errorf("near-misses = %v, want none", h.misses)
	}
}

// Hub/spoke: the server's VNet belongs to a network account; a caller from that
// account inside the VNet is accepted across accounts.
func TestMySQLCallers_HubAccountCallerInServerVNet(t *testing.T) {
	delegated := subnetID("hub", "rg", "vnet-hub", "snet-mysql")
	appSubnet := subnetID("hub", "rg", "vnet-hub", "snet-app")
	app := siteNode(acctDev, "checkout", appSubnet, "plan")
	server := mysqlNode(acctProd, "shopdb", map[string]interface{}{"delegated_subnet_id": delegated})
	h := newMySQLHarness()
	h.rows[lowerResourceID(server)] = []cloud.LogMessage{mysqlRow("10.30.1.4", 5, "connections")}

	edges := h.build(t, []*core.DbNode{subnetNode(acctDev, delegated, "10.30.2.0/24"), subnetNode(acctDev, appSubnet, "10.30.1.0/24"), app, server})
	if e := edgeFrom(edges, app); e == nil || e.Properties["reach"] != reachDelegatedVNet {
		t.Fatalf("edges = %v, want a delegated_vnet edge across accounts", edges)
	}
}

// A caller outside the server's VNet: never vetoed. Same account → edge with an
// audit row; another account with no private path of its own → foreign account.
func TestMySQLCallers_OutsideServerVNet(t *testing.T) {
	delegated := subnetID("s", "rg", "vnet-db", "snet-mysql")
	other := subnetID("s", "rg", "vnet-other", "snet-app")
	for _, tc := range []struct {
		name, account, wantCode string
		wantEdge                bool
	}{
		{"same account", acctProd, mysqlIPOutsideKnownPaths, true},
		{"other account", acctDev, mysqlIPForeignAccount, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := siteNode(tc.account, "batch", other, "plan")
			server := mysqlNode(acctProd, "shopdb", map[string]interface{}{"delegated_subnet_id": delegated})
			h := newMySQLHarness()
			h.rows[lowerResourceID(server)] = []cloud.LogMessage{mysqlRow("10.40.1.4", 2, "connections")}
			edges := h.build(t, []*core.DbNode{subnetNode(acctProd, delegated, "10.30.2.0/24"), subnetNode(tc.account, other, "10.40.1.0/24"), app, server})
			e := edgeFrom(edges, app)
			if tc.wantEdge != (e != nil) || (e != nil && e.Properties["reach"] != reachOutsideKnownPaths) {
				t.Errorf("edges = %v, want edge %v", edges, tc.wantEdge)
			}
			if m := h.missFor("10.40.1.4"); m == nil || m.ReasonCode != tc.wantCode || m.Evidence["reach_mode"] != reachModePrivateAccess {
				t.Errorf("near-miss = %+v, want %s in mode %s", m, tc.wantCode, reachModePrivateAccess)
			}
		})
	}
}

// No private path in the build (delegated subnet outside the build, or a
// public-access server with no endpoint found): incomplete, a lone caller gets
// an audited edge, never "unreachable".
func TestMySQLCallers_NoKnownPathIsIncomplete(t *testing.T) {
	appSubnet := subnetID("s", "rg", "vnet-app", "snet-app")
	for _, tc := range []struct {
		name  string
		props map[string]interface{}
	}{
		{"delegated subnet not in build", map[string]interface{}{"delegated_subnet_id": subnetID("x", "rg", "vnet-x", "snet-mysql")}},
		{"public access, no endpoint", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			app := siteNode(acctProd, "checkout", appSubnet, "plan")
			server := mysqlNode(acctProd, "shopdb", tc.props)
			h := newMySQLHarness()
			h.rows[lowerResourceID(server)] = []cloud.LogMessage{mysqlRow("10.50.1.4", 9, "connections")}
			edges := h.build(t, []*core.DbNode{subnetNode(acctProd, appSubnet, "10.50.1.0/24"), app, server})
			if e := edgeFrom(edges, app); e == nil || e.Properties["reach"] != reachOutsideKnownPaths {
				t.Fatalf("edges = %v, want an audited edge", edges)
			}
			m := h.missFor("10.50.1.4")
			if m == nil || m.ReasonCode != mysqlIPOutsideKnownPaths || m.Evidence["reach_mode"] != reachModeIncomplete {
				t.Errorf("near-miss = %+v", m)
			}
		})
	}
}

// A public-access server's private endpoint is found from the endpoint side.
func TestMySQLCallers_PrivateEndpointFromEndpointSide(t *testing.T) {
	peSubnet := subnetID("s", "rg", "vnet-spoke", "snet-pe")
	appSubnet := subnetID("s", "rg", "vnet-spoke", "snet-app")
	server := mysqlNode(acctProd, "shopdb", nil)
	app := siteNode(acctProd, "checkout", appSubnet, "plan")
	h := newMySQLHarness()
	h.rows[lowerResourceID(server)] = []cloud.LogMessage{mysqlRow("10.60.1.4", 4, "connections")}
	edges := h.build(t, []*core.DbNode{
		subnetNode(acctProd, peSubnet, "10.60.9.0/24"), subnetNode(acctProd, appSubnet, "10.60.1.0/24"),
		peNode(acctProd, "pe-mysql", peSubnet, lowerResourceID(server)), app, server,
	})
	if e := edgeFrom(edges, app); e == nil || e.Properties["reach"] != reachPrivateEndpointVNet {
		t.Fatalf("edges = %v, want reach private_endpoint_vnet", edges)
	}
}

// The endpoint-side lookup is opt-in (MySQL and PostgreSQL flexible servers): a Cosmos account doesn't pick up an
// endpoint its own meta doesn't list, and its edges carry no count_kind.
func TestDataPlaneCallers_EndpointSideLookupIsFlexibleServersOnly(t *testing.T) {
	peSubnet := subnetID("s", "rg", "vnet-spoke", "snet-pe")
	appSubnet := subnetID("s", "rg", "vnet-spoke", "snet-app")
	cosmos := cosmosNode(acctProd, "cosmos1", nil)
	app := siteNode(acctProd, "checkout", appSubnet, "plan")
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.60.1.4", 4)}
	edges := h.build(t, []*core.DbNode{
		subnetNode(acctProd, peSubnet, "10.60.9.0/24"), subnetNode(acctProd, appSubnet, "10.60.1.0/24"),
		peNode(acctProd, "pe-cosmos", peSubnet, lowerResourceID(cosmos)), app, cosmos,
	})
	if len(edges) != 0 {
		t.Fatalf("cosmos edges = %v: the endpoint-side lookup leaked into Cosmos", edges)
	}
	if m := h.missFor("10.60.1.4"); m == nil || m.ReasonCode != cosmosIPUnreachableCandidate || m.Evidence["count_kind"] != nil {
		t.Errorf("cosmos near-miss = %+v", m)
	}
}

// Targets are flexible servers by id, whatever their label; databases under a
// server are not targets.
func TestMySQLCallers_Targets(t *testing.T) {
	server := mysqlNode(acctProd, "shopdb", nil)
	db := azNode(core.NodeTypeDatabase, "AzureSQLDatabase", acctProd, mysqlServerPrefix+"shopdb/databases/orders", nil)
	sql := sqlDBNode(acctProd, "shop", "orders", nil)
	units := mysqlCallerService.resources(&core.FlowSourceBuildRequest{ExistingNodes: []*core.DbNode{server, db, sql}})
	if len(units) != 1 || units[0].ID != lowerResourceID(server) {
		t.Errorf("units = %+v, want only the flexible server", units)
	}
}

// The query's load-bearing parts, each from the test-bed measurement.
func TestMySQLCallerQueryShape(t *testing.T) {
	for _, want := range []string{
		`Category == "MySqlAuditLogs"`, `column_ifexists("ip_s", "")`, `column_ifexists("status_d", real(null))`,
		`print probe=1 | where false`, `let has_v2 = toscalar(`,
		`(has_v2 and isnotnull(status)) or (not(has_v2) and isnull(status))`,
		`iff(tolower(ip0) startswith "::ffff:", substring(ip0, 7), ip0)`, `where ip != ""`,
		`coalesce(status, 0.0) > 0`, `coalesce(err, 0.0) > 0`, `where request_count > 0`,
		`count_kind=iff(query_rows > 0, "audit_events", "connections")`, `top 50 by request_count desc`,
	} {
		if !strings.Contains(mysqlCallerQuery, want) {
			t.Errorf("query lacks %q", want)
		}
	}
	// first/last and queries are reserved in KQL (queries= failed to parse live).
	for _, reserved := range []string{" first=", " last=", " queries=", "queries)", " failed="} {
		if strings.Contains(mysqlCallerQuery, reserved) {
			t.Errorf("query uses reserved alias %q", reserved)
		}
	}
}

func TestMySQLCallers_Priority(t *testing.T) {
	if GetEdgeSourcePriority(azureMySQLDataPlaneSourceName, core.RelationshipCalls) != EdgePriority9 {
		t.Errorf("CALLS priority = %d, want 9", GetEdgeSourcePriority(azureMySQLDataPlaneSourceName, core.RelationshipCalls))
	}
}

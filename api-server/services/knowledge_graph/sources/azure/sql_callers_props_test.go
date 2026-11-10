package azure

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
)

// withServerNetwork adds the collector's top-level nb_server_network key to a row.
func withServerNetwork(t *testing.T, row sources.CloudResourceRow, network map[string]interface{}) sources.CloudResourceRow {
	t.Helper()
	var meta map[string]interface{}
	if err := json.Unmarshal(row.Meta, &meta); err != nil {
		t.Fatal(err)
	}
	meta[nbServerNetworkKey] = network
	b, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	row.Meta = b
	return row
}

func sqlNodesByName(t *testing.T, rows []sources.CloudResourceRow) map[string]*core.DbNode {
	t.Helper()
	helper := NewAzureSourceTestHelper(newTestSource(t))
	nodes, _ := helper.ConvertResourcesToGraph(nil, rows, &core.SourceBuildRequest{TenantID: "tenant-1", CloudAccountID: "acc-1"})
	out := map[string]*core.DbNode{}
	for _, n := range nodes {
		name, _ := n.Properties["name"].(string)
		out[name] = n
	}
	return out
}

// The node properties the azure-sql-dataplane flow source resolves callers
// with, built from SQL database rows carrying their server's network settings.
func TestAzureSQLCallerProperties(t *testing.T) {
	serverID := testSubPrefix + "/Microsoft.Sql/servers/sql-app"
	readySubnet := testSubPrefix + "/Microsoft.Network/virtualNetworks/vnet/subnets/snet-app"
	pendingSubnet := testSubPrefix + "/Microsoft.Network/virtualNetworks/vnet/subnets/snet-new"
	peID := testSubPrefix + "/Microsoft.Network/privateEndpoints/pe-sql"
	network := map[string]interface{}{
		"server_id":             serverID,
		"public_network_access": "Disabled",
		"virtual_network_rules": []interface{}{
			map[string]interface{}{"subnet_id": strings.ToLower(readySubnet), "state": "Ready"},
			map[string]interface{}{"subnet_id": strings.ToLower(pendingSubnet), "state": "InProgress"},
		},
		"virtual_network_rules_error": false,
		"private_endpoint_connections": []interface{}{
			peConnection(peID, "Approved"),
			peConnection(testSubPrefix+"/Microsoft.Network/privateEndpoints/pe-pending", "Pending"),
		},
	}
	rows := []sources.CloudResourceRow{
		withServerNetwork(t, armRow(t, serverID+"/databases/orders", "Microsoft.Sql/servers/databases", "orders", map[string]interface{}{}), network),
		withServerNetwork(t, armRow(t, serverID+"/databases/master", "Microsoft.Sql/servers/databases", "master", map[string]interface{}{}), network),
	}
	byName := sqlNodesByName(t, rows)

	orders := byName["orders"]
	if orders == nil || orders.SpecificType != "AzureSQLDatabase" {
		t.Fatalf("orders node = %+v", orders)
	}
	want := map[string]interface{}{
		"sql_server_id":         strings.ToLower(serverID),
		"public_network_access": "Disabled",
		"allowed_subnet_ids":    []string{strings.ToLower(readySubnet)}, // InProgress doesn't count
		"private_endpoint_ids":  []string{strings.ToLower(peID)},        // only the approved one
	}
	for key, w := range want {
		if got := orders.Properties[key]; !reflect.DeepEqual(got, w) {
			t.Errorf("%s = %v, want %v", key, got, w)
		}
	}
	if _, ok := orders.Properties["server_network_incomplete"]; ok {
		t.Error("server_network_incomplete set without a rules error")
	}
	// master carries the props too; the flow source is what excludes it.
	if byName["master"].Properties["sql_server_id"] != strings.ToLower(serverID) {
		t.Errorf("master sql_server_id = %v", byName["master"].Properties["sql_server_id"])
	}
}

// A failed rules listing marks reach incomplete; a row without the key (an
// older collector, a billing row) gets nothing.
func TestAzureSQLCallerProperties_ErrorAndAbsent(t *testing.T) {
	serverID := testSubPrefix + "/Microsoft.Sql/servers/sql-app"
	rows := []sources.CloudResourceRow{
		withServerNetwork(t, armRow(t, serverID+"/databases/orders", "Microsoft.Sql/servers/databases", "orders", map[string]interface{}{}),
			map[string]interface{}{"server_id": serverID, "virtual_network_rules": []interface{}{}, "virtual_network_rules_error": true}),
		armRow(t, serverID+"/databases/legacy", "Microsoft.Sql/servers/databases", "legacy", map[string]interface{}{}),
	}
	byName := sqlNodesByName(t, rows)

	if byName["orders"].Properties["server_network_incomplete"] != true {
		t.Errorf("orders server_network_incomplete = %v", byName["orders"].Properties["server_network_incomplete"])
	}
	if _, ok := byName["orders"].Properties["allowed_subnet_ids"]; ok {
		t.Error("allowed_subnet_ids set from a failed listing")
	}
	if _, ok := byName["legacy"].Properties["sql_server_id"]; ok {
		t.Error("a row without nb_server_network got sql_server_id")
	}
}

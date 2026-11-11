package azure

import (
	"reflect"
	"strings"
	"testing"

	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
)

// The node properties the azure-mysql-dataplane and azure-postgres-dataplane
// flow sources resolve callers with: a private-access server's delegated subnet, and the targets of private
// endpoints (read from the endpoint side, approved connections only).
func TestAzureMySQLCallerProperties(t *testing.T) {
	delegated := testSubPrefix + "/Microsoft.Network/virtualNetworks/vnet-db/subnets/snet-mysql"
	serverID := testSubPrefix + "/Microsoft.DBforMySQL/flexibleServers/shopdb"
	publicID := testSubPrefix + "/Microsoft.DBforMySQL/flexibleServers/publicdb"
	peID := testSubPrefix + "/Microsoft.Network/privateEndpoints/pe-mysql"
	plsConn := func(target, status string) map[string]interface{} {
		return map[string]interface{}{"properties": map[string]interface{}{
			"privateLinkServiceId":              target,
			"privateLinkServiceConnectionState": map[string]interface{}{"status": status},
		}}
	}
	pgDelegated := testSubPrefix + "/Microsoft.Network/virtualNetworks/vnet-db/subnets/snet-postgres"
	rows := []sources.CloudResourceRow{
		armRow(t, testSubPrefix+"/Microsoft.DBforPostgreSQL/flexibleServers/pgdb", "Microsoft.DBforPostgreSQL/flexibleServers", "pgdb", map[string]interface{}{
			"network": map[string]interface{}{"delegatedSubnetResourceId": pgDelegated},
		}),
		armRow(t, serverID, "Microsoft.DBforMySQL/flexibleServers", "shopdb", map[string]interface{}{
			"network": map[string]interface{}{"delegatedSubnetResourceId": delegated, "publicNetworkAccess": "Disabled"},
		}),
		armRow(t, publicID, "Microsoft.DBforMySQL/flexibleServers", "publicdb", map[string]interface{}{
			"network": map[string]interface{}{"publicNetworkAccess": "Enabled"},
		}),
		armRow(t, peID, "Microsoft.Network/privateEndpoints", "pe-mysql", map[string]interface{}{
			"privateLinkServiceConnections":       []interface{}{plsConn(publicID, "Approved")},
			"manualPrivateLinkServiceConnections": []interface{}{plsConn(serverID, "Approved"), plsConn(testSubPrefix+"/x/pending", "Pending")},
		}),
	}
	helper := NewAzureSourceTestHelper(newTestSource(t))
	nodes, _ := helper.ConvertResourcesToGraph(nil, rows, &core.SourceBuildRequest{TenantID: "tenant-1", CloudAccountID: "acc-1"})
	byName := map[string]*core.DbNode{}
	for _, n := range nodes {
		name, _ := n.Properties["name"].(string)
		byName[name] = n
	}

	if got := byName["shopdb"].Properties["delegated_subnet_id"]; got != strings.ToLower(delegated) {
		t.Errorf("shopdb delegated_subnet_id = %v", got)
	}
	if got := byName["pgdb"].Properties["delegated_subnet_id"]; got != strings.ToLower(pgDelegated) {
		t.Errorf("pgdb (PostgreSQL) delegated_subnet_id = %v", got)
	}
	if _, ok := byName["publicdb"].Properties["delegated_subnet_id"]; ok {
		t.Error("a public-access server got delegated_subnet_id")
	}
	want := []string{strings.ToLower(publicID), strings.ToLower(serverID)} // automatic then manual; pending dropped
	if got := byName["pe-mysql"].Properties["private_link_target_ids"]; !reflect.DeepEqual(got, want) {
		t.Errorf("private_link_target_ids = %v, want %v", got, want)
	}
}

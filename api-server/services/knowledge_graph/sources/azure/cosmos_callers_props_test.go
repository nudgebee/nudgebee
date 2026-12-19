package azure

import (
	"reflect"
	"strings"
	"testing"

	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
)

// The node properties the azure-cosmos-dataplane flow source resolves callers
// with (flow sources see nodes, not edges), built from ARM-shaped rows.
func TestAzureCosmosCallerProperties(t *testing.T) {
	vnetID := testSubPrefix + "/Microsoft.Network/virtualNetworks/vnet-app"
	subnetID := vnetID + "/subnets/snet-appservice"
	peSubnetID := vnetID + "/subnets/snet-pe"
	siteID := testSubPrefix + "/Microsoft.Web/sites/app-private"
	planID := testSubPrefix + "/Microsoft.Web/serverFarms/plan-private"
	cosmosID := testSubPrefix + "/Microsoft.DocumentDB/databaseAccounts/cosmos-app"
	peID := testSubPrefix + "/Microsoft.Network/privateEndpoints/pe-cosmos"
	pendingPEID := testSubPrefix + "/Microsoft.Network/privateEndpoints/pe-pending"

	rows := []sources.CloudResourceRow{
		armRow(t, vnetID, "Microsoft.Network/virtualNetworks", "vnet-app", map[string]interface{}{
			"addressSpace": map[string]interface{}{"addressPrefixes": []interface{}{"10.20.0.0/16"}},
			"subnets": []interface{}{
				map[string]interface{}{"id": subnetID, "name": "snet-appservice", "properties": map[string]interface{}{
					"addressPrefixes":  []interface{}{"10.20.2.0/24", "10.20.3.0/24"},
					"serviceEndpoints": []interface{}{map[string]interface{}{"service": "Microsoft.AzureCosmosDB", "locations": []interface{}{"*"}}},
				}},
				map[string]interface{}{"id": peSubnetID, "name": "snet-pe", "properties": map[string]interface{}{"addressPrefix": "10.20.9.0/24"}},
			},
		}),
		armRow(t, siteID, "Microsoft.Web/sites", "app-private", map[string]interface{}{
			"virtualNetworkSubnetId": subnetID, "serverFarmId": planID,
		}),
		armRow(t, peID, "Microsoft.Network/privateEndpoints", "pe-cosmos", map[string]interface{}{
			"subnet": map[string]interface{}{"id": peSubnetID},
		}),
		armRow(t, cosmosID, "Microsoft.DocumentDB/databaseAccounts", "cosmos-app", map[string]interface{}{
			"isVirtualNetworkFilterEnabled": true,
			"virtualNetworkRules":           []interface{}{map[string]interface{}{"id": subnetID}},
			"privateEndpointConnections": []interface{}{
				peConnection(peID, "Approved"),
				peConnection(pendingPEID, "Pending"), // carries no traffic
			},
		}),
	}
	helper := NewAzureSourceTestHelper(newTestSource(t))
	nodes, _ := helper.ConvertResourcesToGraph(nil, rows, &core.SourceBuildRequest{TenantID: "tenant-1", CloudAccountID: "acc-1"})
	byName := map[string]*core.DbNode{}
	for _, n := range nodes {
		name, _ := n.Properties["name"].(string)
		byName[name] = n
	}

	subnet := byName["snet-appservice"]
	if subnet == nil {
		t.Fatal("no subnet node")
	}
	if got := subnet.Properties["cidr_blocks"]; !reflect.DeepEqual(got, []string{"10.20.2.0/24", "10.20.3.0/24"}) {
		t.Errorf("subnet cidr_blocks = %v", got)
	}
	if got := subnet.Properties["service_endpoints"]; !reflect.DeepEqual(got, []string{"Microsoft.AzureCosmosDB"}) {
		t.Errorf("subnet service_endpoints = %v", got)
	}

	site := byName["app-private"]
	if site.Properties["subnet_id"] != strings.ToLower(subnetID) || site.Properties["server_farm_id"] != strings.ToLower(planID) {
		t.Errorf("site props = subnet %v, plan %v", site.Properties["subnet_id"], site.Properties["server_farm_id"])
	}

	if pe := byName["pe-cosmos"]; pe.Properties["subnet_id"] != strings.ToLower(peSubnetID) {
		t.Errorf("private endpoint subnet_id = %v", pe.Properties["subnet_id"])
	}

	cosmos := byName["cosmos-app"]
	if cosmos.SpecificType != "AzureCosmosDB" {
		t.Fatalf("cosmos specific type = %s", cosmos.SpecificType)
	}
	if cosmos.Properties["is_virtual_network_filter_enabled"] != true {
		t.Errorf("is_virtual_network_filter_enabled = %v", cosmos.Properties["is_virtual_network_filter_enabled"])
	}
	if got := cosmos.Properties["allowed_subnet_ids"]; !reflect.DeepEqual(got, []string{strings.ToLower(subnetID)}) {
		t.Errorf("allowed_subnet_ids = %v", got)
	}
	if got := cosmos.Properties["private_endpoint_ids"]; !reflect.DeepEqual(got, []string{strings.ToLower(peID)}) {
		t.Errorf("private_endpoint_ids = %v, want only the approved endpoint", got)
	}
}

// A SQL server row also carries privateEndpointConnections; only Cosmos nodes
// get the Cosmos network properties.
func TestAzureCosmosNetworkPropsCosmosOnly(t *testing.T) {
	sqlID := testSubPrefix + "/Microsoft.Sql/servers/sql-app"
	rows := []sources.CloudResourceRow{armRow(t, sqlID, "Microsoft.Sql/servers", "sql-app", map[string]interface{}{
		"privateEndpointConnections": []interface{}{peConnection(testSubPrefix+"/Microsoft.Network/privateEndpoints/pe-sql", "Approved")},
	})}
	helper := NewAzureSourceTestHelper(newTestSource(t))
	nodes, _ := helper.ConvertResourcesToGraph(nil, rows, &core.SourceBuildRequest{TenantID: "tenant-1", CloudAccountID: "acc-1"})
	for _, n := range nodes {
		if _, ok := n.Properties["private_endpoint_ids"]; ok {
			t.Errorf("%s (%s) got private_endpoint_ids", n.Properties["name"], n.SpecificType)
		}
	}
}

func peConnection(peID, status string) map[string]interface{} {
	return map[string]interface{}{"properties": map[string]interface{}{
		"privateEndpoint":                   map[string]interface{}{"id": peID},
		"privateLinkServiceConnectionState": map[string]interface{}{"status": status},
	}}
}

package azure

import (
	"reflect"
	"strings"
	"testing"

	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
)

// The node properties the azure-storage-dataplane flow source resolves callers
// with, built from ARM-shaped rows (armstorage.Account serialises its VNet rules
// flat: id, action, state).
func TestAzureStorageCallerProperties(t *testing.T) {
	vnetID := testSubPrefix + "/Microsoft.Network/virtualNetworks/vnet-app"
	subnetID := vnetID + "/subnets/snet-appservice"
	failedRuleSubnetID := vnetID + "/subnets/snet-deleted"
	accountID := testSubPrefix + "/Microsoft.Storage/storageAccounts/stapp"
	shareID := accountID + "/fileServices/default/shares/share1"
	peID := testSubPrefix + "/Microsoft.Network/privateEndpoints/pe-blob"

	rows := []sources.CloudResourceRow{
		armRow(t, vnetID, "Microsoft.Network/virtualNetworks", "vnet-app", map[string]interface{}{
			"addressSpace": map[string]interface{}{"addressPrefixes": []interface{}{"10.20.0.0/16"}},
			"subnets": []interface{}{
				map[string]interface{}{"id": subnetID, "name": "snet-appservice", "properties": map[string]interface{}{
					"addressPrefix":    "10.20.2.0/24",
					"serviceEndpoints": []interface{}{map[string]interface{}{"service": "Microsoft.Storage", "locations": []interface{}{"eastus", "westus"}}},
				}},
			},
		}),
		armRow(t, accountID, "Microsoft.Storage/storageAccounts", "stapp", map[string]interface{}{
			"publicNetworkAccess": "Disabled",
			"networkAcls": map[string]interface{}{
				"defaultAction": "Deny",
				"virtualNetworkRules": []interface{}{
					map[string]interface{}{"id": subnetID, "action": "Allow", "state": "Succeeded"},
					map[string]interface{}{"id": failedRuleSubnetID, "action": "Allow", "state": "NetworkSourceDeleted"},
				},
			},
			"privateEndpointConnections": []interface{}{
				peConnection(peID, "Approved"),
				peConnection(testSubPrefix+"/Microsoft.Network/privateEndpoints/pe-pending", "Pending"),
			},
		}),
		armRow(t, shareID, "Microsoft.Storage/storageAccounts/fileServices/shares", "share1", map[string]interface{}{}),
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
	if got := subnet.Properties["service_endpoints"]; !reflect.DeepEqual(got, []string{"Microsoft.Storage"}) {
		t.Errorf("subnet service_endpoints = %v", got)
	}
	if subnet.Properties["region"] != "eastus" {
		t.Errorf("subnet region = %v, want the VNet's", subnet.Properties["region"])
	}

	account := byName["stapp"]
	if account == nil || account.SpecificType != "AzureStorageAccount" {
		t.Fatalf("storage account node = %+v", account)
	}
	want := map[string]interface{}{
		"network_default_action": "Deny",
		"public_network_access":  "Disabled",
		"allowed_subnet_ids":     []string{strings.ToLower(subnetID)}, // the deleted-subnet rule doesn't count
		"private_endpoint_ids":   []string{strings.ToLower(peID)},     // only the approved one
		"region":                 "eastus",
	}
	for key, w := range want {
		if got := account.Properties[key]; !reflect.DeepEqual(got, w) {
			t.Errorf("%s = %v, want %v", key, got, w)
		}
	}

	// A file share row is a storage node too, without network keys.
	shares := 0
	for _, n := range nodes {
		if !strings.Contains(strings.ToLower(stringPropOf(n, "resource_id")), "/fileservices/") {
			continue
		}
		shares++
		if n.SpecificType != "AzureStorageAccount" {
			t.Errorf("file share specific type = %s", n.SpecificType)
		}
		for _, key := range []string{"network_default_action", "allowed_subnet_ids", "private_endpoint_ids"} {
			if _, ok := n.Properties[key]; ok {
				t.Errorf("file share node got %s", key)
			}
		}
	}
	if shares != 1 {
		t.Errorf("file share nodes = %d, want 1", shares)
	}
}

func stringPropOf(n *core.DbNode, key string) string {
	s, _ := n.Properties[key].(string)
	return s
}

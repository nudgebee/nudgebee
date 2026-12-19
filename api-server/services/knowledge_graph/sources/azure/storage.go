package azure

import (
	"strings"

	"nudgebee/services/knowledge_graph/core"
)

// azureStorageAccountSchema is the concrete per-specific_type property schema for
// the AzureStorageAccount specific_type. Beyond the universal base keys
// (name/region/subtype/...) and resource_group (the shared Azure metadata
// step), the storage extractor fills the network keys the
// azure-storage-dataplane flow source resolves callers with.
// encryption/versioning/size are not extracted (declare-but-don't-fake).
var azureStorageAccountSchema = core.SpecificTypeSchema{
	SpecificType: "AzureStorageAccount",
	NodeType:     core.NodeTypeStorage,
	Properties: []core.PropertyDef{
		{Name: "resource_group", Indexed: true},
		// Network access (extractStorageNetworkMetadata).
		{Name: "network_default_action"},
		{Name: "public_network_access"},
		{Name: "allowed_subnet_ids"},
		{Name: "private_endpoint_ids"},
		// Additional provider fields (not yet emitted by our extractor):
		{Name: "kind"},
		{Name: "creation_time"},
		{Name: "is_hns_enabled"},
		{Name: "primary_location"},
		{Name: "secondary_location"},
		{Name: "provisioning_state"},
		{Name: "status_of_primary"},
		{Name: "status_of_secondary"},
		{Name: "enable_https_traffic_only"},
	},
}

func init() { core.RegisterSpecificTypeSchema(azureStorageAccountSchema) }

// extractStorageNetworkMetadata reads a storage account's network access
// (propsMap is its `properties`): the firewall's default action, whether public
// network access is on, the subnets its VNet rules allow, and its approved
// private endpoints. A VNet rule counts when its action is Allow and its state
// Succeeded (either may be absent); IDs are lowercased to match node resource
// ids. Sub-resource rows (file shares) carry none of these keys.
func (s *AzureSource) extractStorageNetworkMetadata(properties, propsMap map[string]interface{}) {
	acls, _ := propsMap["networkAcls"].(map[string]interface{})
	if action, _ := acls["defaultAction"].(string); action != "" {
		properties["network_default_action"] = action
	}
	if access, _ := propsMap["publicNetworkAccess"].(string); access != "" {
		properties["public_network_access"] = access
	}
	var subnets []string
	rules, _ := acls["virtualNetworkRules"].([]interface{})
	for _, raw := range rules {
		rule, _ := raw.(map[string]interface{})
		if action, _ := rule["action"].(string); action != "" && !strings.EqualFold(action, "Allow") {
			continue
		}
		if state, _ := rule["state"].(string); state != "" && !strings.EqualFold(state, "Succeeded") {
			continue
		}
		if id, _ := rule["id"].(string); id != "" {
			subnets = append(subnets, strings.ToLower(id))
		}
	}
	if len(subnets) > 0 {
		properties["allowed_subnet_ids"] = subnets
	}
	if endpoints := approvedPrivateEndpointIDs(propsMap); len(endpoints) > 0 {
		properties["private_endpoint_ids"] = endpoints
	}
}

// The inventory rows this file's resources claim: what each row's node
// type, concrete label and metadata extraction are (see kinds.go).
func init() {
	registerKind(resourceKind{
		Types:        []string{"storageaccount", "storageaccounts"},
		NodeType:     core.NodeTypeStorage,
		SpecificType: "AzureStorageAccount",
		Extract:      (*AzureSource).extractStorageNetworkMetadata,
	})
	registerKind(resourceKind{
		Service:      "microsoft.storage",
		NodeType:     core.NodeTypeStorage,
		SpecificType: "AzureStorageAccount",
		Extract:      (*AzureSource).extractStorageNetworkMetadata,
	})
}

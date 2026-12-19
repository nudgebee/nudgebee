package azure

import (
	"encoding/json"
	"testing"

	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
)

// The collector stores some Azure rows under the region's display name: a Cosmos
// DB account arrives as region "East US" with meta.location "East US". The key has
// always folded that to "eastus"; the stored region must say the same, in every
// map the node is saved with, so the region filter lists one value (#42853).
func TestCreateNodeFromResource_StoresRegionCode(t *testing.T) {
	src, _ := NewAzureSource(AzureSourceConfig{}, nil)
	meta, _ := json.Marshal(map[string]interface{}{"location": "East US", "resourceGroup": "orders-rg"})
	row := &sources.CloudResourceRow{
		ID:            "uuid-1",
		ResourceID:    "orders-db",
		Name:          "orders-db",
		Type:          "databaseaccounts",
		ServiceName:   "microsoft.documentdb/databaseaccounts",
		Status:        "Active",
		Account:       "acc-1",
		Tenant:        "tenant-1",
		CloudProvider: "Azure",
		Region:        "East US",
		ARN:           "/subscriptions/sub-1/resourceGroups/orders-rg/providers/Microsoft.DocumentDB/databaseAccounts/orders-db",
		Meta:          meta,
		IsActive:      true,
		AccountNumber: "sub-1",
	}

	node := src.createNodeFromResource(row, &core.SourceBuildRequest{TenantID: "tenant-1", CloudAccountID: "acc-1"})

	if node.SpecificType != "AzureCosmosDB" {
		t.Fatalf("SpecificType = %q, want AzureCosmosDB", node.SpecificType)
	}
	if got := core.GetLocation(node.UniqueKey); got != "eastus" {
		t.Errorf("key location = %q, want eastus (unchanged)", got)
	}
	if got := node.Properties["region"]; got != "eastus" {
		t.Errorf("properties.region = %v, want eastus", got)
	}
	if got, ok := node.QueryAttributes["region"]; ok && got != "eastus" {
		t.Errorf("query_attributes.region = %v, want eastus", got)
	}
	for _, field := range []string{"region", "location"} {
		if got, ok := node.OntologyAttributes[field]; ok && got != "eastus" {
			t.Errorf("ontology_attributes.%s = %v, want eastus", field, got)
		}
	}
}

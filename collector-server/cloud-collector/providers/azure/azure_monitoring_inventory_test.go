package azure

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"nudgebee/collector/cloud/config"
	"nudgebee/collector/cloud/providers"
)

var monitoringInventoryServiceNames = []string{
	"microsoft.network/networkwatchers/flowlogs",
	"microsoft.insights/datacollectionrules",
	"microsoft.insights/components",
	"microsoft.monitor/accounts",
}

func withMonitoringInventory(t *testing.T, enabled bool) {
	t.Helper()
	old := config.Config.AzureMonitoringInventoryEnabled
	config.Config.AzureMonitoringInventoryEnabled = enabled
	t.Cleanup(func() { config.Config.AzureMonitoringInventoryEnabled = old })
}

// Off, every monitoring service reports ErrUnsupported (StoreResources then
// neither upserts nor archives), before touching credentials or Azure.
func TestMonitoringInventory_FlagOffIsUnsupported(t *testing.T) {
	withMonitoringInventory(t, false)
	ctx := providers.NewCloudProviderContext(context.Background())
	for _, name := range monitoringInventoryServiceNames {
		svc, ok := azureServiceMap[name]
		if !ok {
			t.Fatalf("%s is not registered", name)
		}
		_, err := svc.GetResources(ctx, providers.Account{}, "")
		if !errors.Is(err, errors.ErrUnsupported) {
			t.Errorf("%s with the flag off: err = %v, want ErrUnsupported", name, err)
		}
		if svc.Scope() != ServiceScopeGlobal {
			t.Errorf("%s scope = %v, want Global (one subscription-wide pass)", name, svc.Scope())
		}
	}
}

// A service-map request that includes an App Insights resource keeps today's
// result with the flag off: no map for it, and no error.
func TestQueryServiceMap_SkipsGatedOffMonitoringServices(t *testing.T) {
	withMonitoringInventory(t, false)
	ctx := providers.NewCloudProviderContext(context.Background())
	resp, err := defaultAzureProvider.QueryServiceMap(ctx, providers.Account{}, providers.QueryServiceMapRequest{
		Resources: []providers.QueryServiceMapResourceRequest{{ServiceName: "microsoft.insights/components", Resource: "/subscriptions/s/resourcegroups/rg/providers/microsoft.insights/components/appi"}},
	})
	if err != nil {
		t.Fatalf("QueryServiceMap error = %v, want none", err)
	}
	if len(resp.Applications) != 0 {
		t.Errorf("applications = %v, want none", resp.Applications)
	}
}

// The exact-name services shadow the parent GetAzureService used to fall back
// to; per-resource operations still reach that parent.
func TestMonitoringInventory_DelegatesToShadowedParent(t *testing.T) {
	ctx := providers.NewCloudProviderContext(context.Background())
	for name, parent := range map[string]azureService{
		"microsoft.insights/components":              &monitorService{},
		"microsoft.insights/datacollectionrules":     &monitorService{},
		"microsoft.network/networkwatchers/flowlogs": &networkWatcherService{},
	} {
		svc, ok := GetAzureService(name)
		if !ok {
			t.Fatalf("GetAzureService(%q) found nothing", name)
		}
		account := providers.Account{CloudProvider: "azure"} // no credentials: both fail the same way
		gotName, gotErr := svc.GetLogGroupName(ctx, account, "eastus", "/subscriptions/s/x")
		wantName, wantErr := parent.GetLogGroupName(ctx, account, "eastus", "/subscriptions/s/x")
		if gotName != wantName || (gotErr == nil) != (wantErr == nil) {
			t.Errorf("%s GetLogGroupName = (%q, %v), parent gives (%q, %v)", name, gotName, gotErr, wantName, wantErr)
		}
		if _, err := svc.GetServiceMap(ctx, account, providers.Resource{Name: "r"}); err != nil {
			t.Errorf("%s GetServiceMap error = %v, want none", name, err)
		}
	}
}

// Contract with the Knowledge Graph: a rule row's meta carries nb_associations,
// a sorted, de-duplicated []string of lowercased monitored-resource ids. The KG
// Tier A fixture (api-server/services/knowledge_graph/test/testdata/e2e/
// azure_monitoring/input/azure.json) uses this exact shape.
func TestDataCollectionRuleMeta_AssociationsContract(t *testing.T) {
	aks := "/subscriptions/S/resourceGroups/RG/providers/Microsoft.ContainerService/managedClusters/AKS-poc"
	vm := "/subscriptions/S/resourceGroups/RG/providers/Microsoft.Compute/virtualMachines/vm-1"
	meta := dataCollectionRuleMeta(map[string]any{"name": "MSCI-eastus-aks-poc", "properties": map[string]any{}}, []string{
		vm + "/providers/Microsoft.Insights/dataCollectionRuleAssociations/configurationAccessEndpoint",
		aks + "/providers/Microsoft.Insights/dataCollectionRuleAssociations/ContainerInsightsExtension",
		aks + "/providers/Microsoft.Insights/dataCollectionRuleAssociations/second",
		"not-an-association-id",
	})
	got, ok := meta["nb_associations"].([]string)
	if !ok {
		t.Fatalf("nb_associations is %T, want []string", meta["nb_associations"])
	}
	want := []string{
		"/subscriptions/s/resourcegroups/rg/providers/microsoft.compute/virtualmachines/vm-1",
		"/subscriptions/s/resourcegroups/rg/providers/microsoft.containerservice/managedclusters/aks-poc",
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("nb_associations = %v, want %v", got, want)
	}
	if meta["name"] != "MSCI-eastus-aks-poc" {
		t.Errorf("rule fields lost: %v", meta)
	}
}

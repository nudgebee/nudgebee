package azure

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"

	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
)

const (
	testLAWID      = testSubPrefix + "/Microsoft.OperationalInsights/workspaces/law-app"
	testMonAcctID  = testSubPrefix + "/Microsoft.Monitor/accounts/prom-app"
	testDCRLogsID  = testSubPrefix + "/Microsoft.Insights/dataCollectionRules/dcr-logs-and-prom"
	testDCRPromID  = testSubPrefix + "/Microsoft.Insights/dataCollectionRules/dcr-prom"
	testDCRPlatID  = testSubPrefix + "/Microsoft.Insights/dataCollectionRules/dcr-platform"
	testAppInsID   = testSubPrefix + "/Microsoft.Insights/components/appi-app"
	testFlowLogID  = "/subscriptions/00000000-0000-0000-0000-000000000001/resourceGroups/NetworkWatcherRG/providers/Microsoft.Network/networkWatchers/NetworkWatcher_eastus/flowLogs/vnet-flowlog"
	testStorageID  = testSubPrefix + "/Microsoft.Storage/storageAccounts/stflowlogs"
	otherSubLAWID  = "/subscriptions/00000000-0000-0000-0000-000000000099/resourceGroups/rg-central/providers/Microsoft.OperationalInsights/workspaces/law-central"
	testCogAcctID  = testSubPrefix + "/Microsoft.CognitiveServices/accounts/openai-app"
	monitoringTest = "acc-1"
)

// dcrRow is a data collection rule row as the collector stores it: the rule's
// ARM object as meta, plus the resources it is associated with under the
// top-level key nb_associations (a list of resource ids). The collector's
// contract test must produce this exact shape.
func dcrRow(t *testing.T, id, name string, destinations map[string]interface{}, associations ...string) sources.CloudResourceRow {
	t.Helper()
	row := armRow(t, id, "Microsoft.Insights/dataCollectionRules", name, map[string]interface{}{"destinations": destinations})
	var meta map[string]interface{}
	if err := json.Unmarshal(row.Meta, &meta); err != nil {
		t.Fatal(err)
	}
	assoc := make([]interface{}, 0, len(associations))
	for _, a := range associations {
		assoc = append(assoc, a)
	}
	meta["nb_associations"] = assoc
	raw, err := json.Marshal(meta)
	if err != nil {
		t.Fatal(err)
	}
	row.Meta = raw
	return row
}

type edgeSet map[string]string // "src -REL-> dst" → destinations property (if any)

func buildMonitoring(t *testing.T, rows []sources.CloudResourceRow) (map[string]*core.DbNode, edgeSet) {
	t.Helper()
	helper := NewAzureSourceTestHelper(newTestSource(t))
	nodes, edges := helper.ConvertResourcesToGraph(nil, rows, &core.SourceBuildRequest{TenantID: "tenant-1", CloudAccountID: monitoringTest})
	byID := map[string]*core.DbNode{}
	byName := map[string]*core.DbNode{}
	for _, n := range nodes {
		byID[n.ID] = n
		name, _ := n.Properties["name"].(string)
		byName[name] = n
	}
	got := edgeSet{}
	for _, e := range edges {
		src, _ := byID[e.SourceNodeID].Properties["name"].(string)
		dst, _ := byID[e.DestinationNodeID].Properties["name"].(string)
		dests := ""
		if d, ok := e.Properties["destinations"].([]string); ok {
			dests = strings.Join(d, ",")
		}
		got[src+" -"+string(e.RelationshipType)+"-> "+dst] = dests
	}
	return byName, got
}

func wantEdges(t *testing.T, got edgeSet, want ...string) {
	t.Helper()
	for _, w := range want {
		if _, ok := got[w]; !ok {
			keys := make([]string, 0, len(got))
			for k := range got {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			t.Errorf("missing edge %q; have %v", w, keys)
		}
	}
}

func TestAzureDataCollectionRuleEdges(t *testing.T) {
	nodes, got := buildMonitoring(t, []sources.CloudResourceRow{
		armRow(t, testAKSID, "Microsoft.ContainerService/managedClusters", "aks-app", aksProps(containerInsights(false, ""))),
		armRow(t, testLAWID, "Microsoft.OperationalInsights/workspaces", "law-app", map[string]interface{}{}),
		armRow(t, testMonAcctID, "Microsoft.Monitor/accounts", "prom-app", map[string]interface{}{}),
		// Logs and managed Prometheus in one rule.
		dcrRow(t, testDCRLogsID, "dcr-logs-and-prom", map[string]interface{}{
			"logAnalytics":       []interface{}{map[string]interface{}{"name": "la", "workspaceResourceId": testLAWID}},
			"monitoringAccounts": []interface{}{map[string]interface{}{"name": "prom", "accountResourceId": testMonAcctID}},
		}, testAKSID),
		// Metrics only.
		dcrRow(t, testDCRPromID, "dcr-prom", map[string]interface{}{
			"monitoringAccounts": []interface{}{map[string]interface{}{"name": "prom", "accountResourceId": testMonAcctID}},
		}, testAKSID),
		// Platform metrics only: no destination resource.
		dcrRow(t, testDCRPlatID, "dcr-platform", map[string]interface{}{
			"azureMonitorMetrics": map[string]interface{}{"name": "metrics"},
		}, testAKSID),
	})

	wantEdges(t, got,
		"aks-app -EMITS_LOGS_TO-> dcr-logs-and-prom",
		"dcr-logs-and-prom -EMITS_LOGS_TO-> law-app",
		"dcr-logs-and-prom -EMITS_METRICS_TO-> prom-app",
		"aks-app -EMITS_METRICS_TO-> dcr-prom",
		"dcr-prom -EMITS_METRICS_TO-> prom-app",
		"aks-app -EMITS_METRICS_TO-> dcr-platform",
	)
	if d := got["aks-app -EMITS_LOGS_TO-> dcr-logs-and-prom"]; d != "log_analytics,monitoring_accounts" {
		t.Errorf("two-destination rule edge destinations = %q, want log_analytics,monitoring_accounts", d)
	}
	if d := got["aks-app -EMITS_METRICS_TO-> dcr-platform"]; d != "azure_monitor_metrics" {
		t.Errorf("platform-metrics rule edge destinations = %q, want azure_monitor_metrics", d)
	}
	for name, want := range map[string]string{
		"dcr-logs-and-prom": "AzureDataCollectionRule", "prom-app": "AzureMonitorWorkspace", "law-app": "AzureLogAnalytics",
	} {
		if n := nodes[name]; n == nil || n.SpecificType != want {
			t.Errorf("%s specific_type = %v, want %s", name, n, want)
		}
	}
	for edge := range got {
		if strings.Contains(edge, "PUBLISHES_TO") {
			t.Errorf("config-derived edge uses the behavioral PUBLISHES_TO: %s", edge)
		}
	}
}

// A destination in another subscription is kept as a property and not linked.
func TestAzureMonitoringDestinationOutsideAccount(t *testing.T) {
	nodes, got := buildMonitoring(t, []sources.CloudResourceRow{
		armRow(t, testAKSID, "Microsoft.ContainerService/managedClusters", "aks-app", aksProps(containerInsights(false, ""))),
		dcrRow(t, testDCRLogsID, "dcr-central", map[string]interface{}{
			"logAnalytics": []interface{}{map[string]interface{}{"name": "la", "workspaceResourceId": otherSubLAWID}},
		}, testAKSID),
		armRow(t, testAppInsID, "Microsoft.Insights/components", "appi-app", map[string]interface{}{
			"WorkspaceResourceId": otherSubLAWID, "Application_Type": "web",
		}),
	})
	wantEdges(t, got, "aks-app -EMITS_LOGS_TO-> dcr-central")
	for edge := range got {
		if strings.Contains(edge, "-> law-central") {
			t.Errorf("linked a workspace outside the account: %s", edge)
		}
	}
	ids := stringList(nodes["dcr-central"].Properties, "log_analytics_workspace_ids")
	if len(ids) != 1 || ids[0] != strings.ToLower(otherSubLAWID) {
		t.Errorf("rule log_analytics_workspace_ids = %v, want the other subscription's workspace", ids)
	}
	if got := nodes["appi-app"].Properties["workspace_id"]; got != strings.ToLower(otherSubLAWID) {
		t.Errorf("App Insights workspace_id = %v", got)
	}
}

func TestAzureAppInsightsAndFlowLogEdges(t *testing.T) {
	_, got := buildMonitoring(t, []sources.CloudResourceRow{
		armRow(t, testVNetID, "Microsoft.Network/virtualNetworks", "vnet-app", map[string]interface{}{}),
		armRow(t, testLAWID, "Microsoft.OperationalInsights/workspaces", "law-app", map[string]interface{}{}),
		armRow(t, testStorageID, "Microsoft.Storage/storageAccounts", "stflowlogs", map[string]interface{}{}),
		armRow(t, testAppInsID, "Microsoft.Insights/components", "appi-app", map[string]interface{}{
			"WorkspaceResourceId": testLAWID, "Application_Type": "web",
		}),
		armRow(t, testFlowLogID, "Microsoft.Network/networkWatchers/flowLogs", "vnet-flowlog", map[string]interface{}{
			"targetResourceId": testVNetID,
			"storageId":        testStorageID,
			"enabled":          true,
			"flowAnalyticsConfiguration": map[string]interface{}{
				"networkWatcherFlowAnalyticsConfiguration": map[string]interface{}{"enabled": true, "workspaceResourceId": testLAWID},
			},
		}),
	})
	wantEdges(t, got,
		"appi-app -EMITS_LOGS_TO-> law-app",
		"vnet-app -EMITS_LOGS_TO-> vnet-flowlog",
		"vnet-flowlog -EMITS_LOGS_TO-> law-app",
		"vnet-flowlog -EMITS_LOGS_TO-> stflowlogs",
	)
	for edge := range got {
		if strings.HasPrefix(edge, "law-app ") {
			t.Errorf("a workspace got an outgoing edge from the flow-log step: %s", edge)
		}
	}
}

// Azure Monitor workspaces are claimed by provider: Cognitive Services rows,
// also typed "accounts", keep their own kind.
func TestAzureMonitorAccountsKeepCognitiveServices(t *testing.T) {
	nodes, _ := buildMonitoring(t, []sources.CloudResourceRow{
		armRow(t, testMonAcctID, "Microsoft.Monitor/accounts", "prom-app", map[string]interface{}{}),
		armRow(t, testCogAcctID, "Microsoft.CognitiveServices/accounts", "openai-app", map[string]interface{}{}),
	})
	if n := nodes["openai-app"]; n == nil || n.NodeType != core.NodeTypeAIService {
		t.Errorf("Cognitive Services account = %v, want AIService", n)
	}
	if n := nodes["prom-app"]; n == nil || n.SpecificType != "AzureMonitorWorkspace" {
		t.Errorf("Monitor account = %v, want AzureMonitorWorkspace", n)
	}
}

// Every monitoring service name the cloud collector registers (or will, under
// azure_monitoring_inventory_enabled) must have a kind or a filter entry, so a
// collected row never lands as CloudResource noise. A literal list: this module
// cannot import collector-server/cloud-collector/providers/azure/main.go's
// registry — update it with that file.
func TestAzureMonitoringServiceNamesAreClaimed(t *testing.T) {
	source, _ := NewAzureSource(AzureSourceConfig{ServiceTypeFilter: DefaultAzureServiceTypeFilter}, nil)
	for _, serviceName := range []string{
		"microsoft.insights",
		"microsoft.insights/activitylogalerts",
		"microsoft.insights/metricalerts",
		"microsoft.insights/scheduledqueryrules",
		"microsoft.insights/components",
		"microsoft.insights/datacollectionrules",
		"microsoft.network/networkwatchers",
		"microsoft.network/networkwatchers/flowlogs",
		"microsoft.operationalinsights/workspaces",
		"microsoft.monitor/accounts",
	} {
		rowType := serviceName[strings.LastIndex(serviceName, "/")+1:]
		row := &sources.CloudResourceRow{ServiceName: serviceName, Type: rowType}
		if !source.shouldIncludeResource(row) {
			continue // filtered: never a node
		}
		if kindFor(rowType, serviceName).NodeType == core.NodeTypeCloudResource {
			t.Errorf("%s is neither filtered nor claimed by a kind; its rows would be CloudResource nodes", serviceName)
		}
	}
}

// A rule that only writes to storage or an Event Hub sends logs: the hop into
// the rule and the hop out of it agree.
func TestAzureDataCollectionRuleLogOnlyDestinations(t *testing.T) {
	ehNamespace := testSubPrefix + "/Microsoft.EventHub/namespaces/eh-app"
	_, got := buildMonitoring(t, []sources.CloudResourceRow{
		armRow(t, testAKSID, "Microsoft.ContainerService/managedClusters", "aks-app", aksProps(containerInsights(false, ""))),
		armRow(t, testStorageID, "Microsoft.Storage/storageAccounts", "stflowlogs", map[string]interface{}{}),
		armRow(t, ehNamespace, "Microsoft.EventHub/namespaces", "eh-app", map[string]interface{}{}),
		dcrRow(t, testDCRLogsID, "dcr-storage", map[string]interface{}{
			"storageBlobsDirect": []interface{}{map[string]interface{}{"name": "blob", "storageAccountResourceId": testStorageID, "containerName": "logs"}},
		}, testAKSID),
		dcrRow(t, testDCRPromID, "dcr-eventhub", map[string]interface{}{
			"eventHubs": []interface{}{map[string]interface{}{"name": "eh", "eventHubResourceId": ehNamespace + "/eventhubs/logs"}},
		}, testAKSID),
	})
	wantEdges(t, got,
		"aks-app -EMITS_LOGS_TO-> dcr-storage",
		"dcr-storage -EMITS_LOGS_TO-> stflowlogs",
		"aks-app -EMITS_LOGS_TO-> dcr-eventhub",
		"dcr-eventhub -EMITS_LOGS_TO-> eh-app",
	)
	for edge := range got {
		if strings.Contains(edge, "EMITS_METRICS_TO") {
			t.Errorf("log-only rule produced a metrics edge: %s", edge)
		}
	}
}

// Only data collection rules take the associations list.
func TestAzureAssociationsOnlyOnRules(t *testing.T) {
	row := armRow(t, testVNetID, "Microsoft.Network/virtualNetworks", "vnet-app", map[string]interface{}{})
	var meta map[string]interface{}
	_ = json.Unmarshal(row.Meta, &meta)
	meta["nb_associations"] = []interface{}{testAKSID}
	row.Meta, _ = json.Marshal(meta)
	nodes, _ := buildMonitoring(t, []sources.CloudResourceRow{row})
	if _, ok := nodes["vnet-app"].Properties["associated_resource_ids"]; ok {
		t.Error("a non-rule row took associated_resource_ids")
	}
}

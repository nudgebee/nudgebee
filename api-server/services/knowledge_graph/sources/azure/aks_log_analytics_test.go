package azure

import (
	"strings"
	"testing"

	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
)

const (
	testAKSID       = testSubPrefix + "/Microsoft.ContainerService/managedClusters/aks-app"
	testWorkspaceID = testSubPrefix + "/Microsoft.OperationalInsights/workspaces/law-app"
)

func aksProps(addon map[string]interface{}) map[string]interface{} {
	return map[string]interface{}{
		"kubernetesVersion": "1.30.4",
		"addonProfiles":     map[string]interface{}{"omsagent": addon},
	}
}

func containerInsights(enabled bool, workspaceID string) map[string]interface{} {
	return map[string]interface{}{
		"enabled": enabled,
		"config":  map[string]interface{}{"logAnalyticsWorkspaceResourceID": workspaceID},
	}
}

func emitsLogsEdges(t *testing.T, rows []sources.CloudResourceRow) (map[string]*core.DbNode, []string) {
	t.Helper()
	helper := NewAzureSourceTestHelper(newTestSource(t))
	nodes, edges := helper.ConvertResourcesToGraph(nil, rows, &core.SourceBuildRequest{TenantID: "tenant-1", CloudAccountID: "acc-1"})
	byID := map[string]*core.DbNode{}
	byName := map[string]*core.DbNode{}
	for _, n := range nodes {
		byID[n.ID] = n
		name, _ := n.Properties["name"].(string)
		byName[name] = n
	}
	var got []string
	for _, e := range edges {
		if e.RelationshipType != core.RelationshipEmitsLogsTo {
			continue
		}
		src, _ := byID[e.SourceNodeID].Properties["name"].(string)
		dst, _ := byID[e.DestinationNodeID].Properties["name"].(string)
		got = append(got, src+" -> "+dst)
	}
	return byName, got
}

// The cluster's Container Insights add-on names the workspace its logs go to:
// that becomes AKS → workspace EMITS_LOGS_TO, and the workspace a node.
func TestAzureAKSEmitsLogsToLogAnalytics(t *testing.T) {
	nodes, edges := emitsLogsEdges(t, []sources.CloudResourceRow{
		armRow(t, testAKSID, "Microsoft.ContainerService/managedClusters", "aks-app", aksProps(containerInsights(true, testWorkspaceID))),
		armRow(t, testWorkspaceID, "Microsoft.OperationalInsights/workspaces", "law-app", map[string]interface{}{"retentionInDays": 30}),
	})

	if len(edges) != 1 || edges[0] != "aks-app -> law-app" {
		t.Errorf("EMITS_LOGS_TO edges = %v, want [aks-app -> law-app]", edges)
	}
	ws := nodes["law-app"]
	if ws == nil {
		t.Fatal("no node for the Log Analytics workspace")
	}
	if ws.NodeType != core.NodeTypeLogAggregator || ws.SpecificType != "AzureLogAnalytics" {
		t.Errorf("workspace = %s/%s, want LogAggregator/AzureLogAnalytics", ws.NodeType, ws.SpecificType)
	}
	if got := nodes["aks-app"].Properties["log_analytics_workspace_id"]; got != strings.ToLower(testWorkspaceID) {
		t.Errorf("log_analytics_workspace_id = %v, want the lowercased workspace id", got)
	}
}

func TestAzureAKSEmitsLogsTo_NoEdgeWhenAddonDisabledOrWorkspaceAbsent(t *testing.T) {
	workspace := armRow(t, testWorkspaceID, "Microsoft.OperationalInsights/workspaces", "law-app", map[string]interface{}{})
	for name, rows := range map[string][]sources.CloudResourceRow{
		"add-on disabled": {
			armRow(t, testAKSID, "Microsoft.ContainerService/managedClusters", "aks-app", aksProps(containerInsights(false, testWorkspaceID))),
			workspace,
		},
		"workspace not in the account": {
			armRow(t, testAKSID, "Microsoft.ContainerService/managedClusters", "aks-app", aksProps(containerInsights(true, testWorkspaceID))),
		},
	} {
		t.Run(name, func(t *testing.T) {
			if _, edges := emitsLogsEdges(t, rows); len(edges) != 0 {
				t.Errorf("EMITS_LOGS_TO edges = %v, want none", edges)
			}
		})
	}
}

// Log Analytics rows are claimed by provider: other providers' rows that are
// also typed "workspaces" keep their own kinds.
func TestAzureWorkspacesTypeKeepsItsProvider(t *testing.T) {
	nodes, _ := emitsLogsEdges(t, []sources.CloudResourceRow{
		armRow(t, testSubPrefix+"/Microsoft.Databricks/workspaces/dbx-app", "Microsoft.Databricks/workspaces", "dbx-app", map[string]interface{}{}),
		armRow(t, testWorkspaceID, "Microsoft.OperationalInsights/workspaces", "law-app", map[string]interface{}{}),
	})
	if got := nodes["dbx-app"].NodeType; got != core.NodeTypeAIService {
		t.Errorf("Databricks workspace node type = %s, want AIService", got)
	}
	if got := nodes["law-app"].NodeType; got != core.NodeTypeLogAggregator {
		t.Errorf("Log Analytics workspace node type = %s, want LogAggregator", got)
	}
}

func TestAzureDefaultFilterKeepsLogAnalyticsWorkspaces(t *testing.T) {
	source, _ := NewAzureSource(AzureSourceConfig{ServiceTypeFilter: DefaultAzureServiceTypeFilter}, nil)
	row := &sources.CloudResourceRow{ServiceName: "microsoft.operationalinsights/workspaces", Type: "workspaces"}
	if !source.shouldIncludeResource(row) {
		t.Error("the default filter drops Log Analytics workspaces; AKS → workspace edges need the node")
	}
}

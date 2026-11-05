package azure

import (
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
)

// azureMonitorSchema / azureLogAnalyticsSchema are the concrete per-specific_type
// property schemas for the AzureMonitor and AzureLogAnalytics specific_types.
// Monitor (microsoft.insights) rows are filtered out before ingest. Log Analytics
// workspaces are nodes, because resources send their logs to them (AKS →
// workspace EMITS_LOGS_TO, aks.go). The Azure source runs no dedicated extractor
// for either, so beyond the universal base keys only resource_group is populated;
// retention_days is not extracted (declare-but-don't-fake).
var azureMonitorSchema = core.SpecificTypeSchema{
	SpecificType: "AzureMonitor",
	NodeType:     core.NodeTypeMonitoringService,
	Properties: []core.PropertyDef{
		{Name: "resource_group", Indexed: true},
		// Additional provider fields (not yet emitted by our extractor):
		{Name: "description"},
		{Name: "severity"},
		{Name: "enabled"},
		{Name: "window_size"},
		{Name: "evaluation_frequency"},
		{Name: "last_updated_time"},
	},
}

var azureLogAnalyticsSchema = core.SpecificTypeSchema{
	SpecificType: "AzureLogAnalytics",
	NodeType:     core.NodeTypeLogAggregator,
	Properties: []core.PropertyDef{
		{Name: "resource_group", Indexed: true},
	},
}

func init() {
	core.RegisterSpecificTypeSchema(azureMonitorSchema)
	core.RegisterSpecificTypeSchema(azureLogAnalyticsSchema)
}

// Log Analytics rows are claimed by provider, not by type: their bare type
// "workspaces" is shared with Databricks, Machine Learning, Synapse and Virtual
// Desktop workspaces, which other kinds own. The collector's only
// operationalinsights service is workspaces; another type under this provider
// (dedicated clusters, query packs) would also become a LogAggregator node.
func init() {
	registerKind(resourceKind{
		Service:      "microsoft.operationalinsights",
		NodeType:     core.NodeTypeLogAggregator,
		SpecificType: "AzureLogAnalytics",
	})
	// A workspace has no outgoing edges: the resources that send logs to it emit
	// EMITS_LOGS_TO, so it must not get the default VNet attachment either.
	registerEdgeStep(edgeStep{NodeType: core.NodeTypeLogAggregator, Name: "log_analytics",
		Build: func(s *AzureSource, nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
			return nil
		}})
}

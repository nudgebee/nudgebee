package azure

import (
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
	"strings"
)

// azureMonitorSchema / azureLogAnalyticsSchema are the concrete per-specific_type
// property schemas for the AzureMonitor and AzureLogAnalytics specific_types.
// Monitor (microsoft.insights) alert rows are filtered out before ingest. Log Analytics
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

// Monitoring resources whose telemetry the graph follows. One rule for Azure:
// EMITS_LOGS_TO / EMITS_METRICS_TO always point from sender to receiver, hop by
// hop (resource → rule → workspace). PUBLISHES_TO is not used: it is a behavioral
// edge type (core.DefaultBehavioralEdgeTypes) with a staleness grace period, and
// these links come from configuration, so they must retire as soon as a build
// stops emitting them. Destination ids are
// kept as indexed properties whether or not the destination is in the account;
// an edge is drawn only when it is (a workspace in a central management
// subscription is not linked yet).

var azureDataCollectionRuleSchema = core.SpecificTypeSchema{
	SpecificType: "AzureDataCollectionRule",
	NodeType:     core.NodeTypeMonitoringService,
	Properties: []core.PropertyDef{
		{Name: "resource_group", Indexed: true},
		{Name: "associated_resource_ids", Indexed: true},
		{Name: "log_analytics_workspace_ids", Indexed: true},
		{Name: "monitoring_account_ids", Indexed: true},
		{Name: "storage_account_ids", Indexed: true},
		{Name: "event_hub_ids", Indexed: true},
		{Name: "destinations"},
		{Name: "dcr_kind"},
	},
}

var azureAppInsightsSchema = core.SpecificTypeSchema{
	SpecificType: "AzureAppInsights",
	NodeType:     core.NodeTypeMonitoringService,
	Properties: []core.PropertyDef{
		{Name: "resource_group", Indexed: true},
		{Name: "workspace_id", Indexed: true},
		{Name: "application_type"},
	},
}

var azureMonitorWorkspaceSchema = core.SpecificTypeSchema{
	SpecificType: "AzureMonitorWorkspace",
	NodeType:     core.NodeTypeMonitoringService,
	Properties: []core.PropertyDef{
		{Name: "resource_group", Indexed: true},
	},
}

func init() {
	core.RegisterSpecificTypeSchema(azureDataCollectionRuleSchema)
	core.RegisterSpecificTypeSchema(azureAppInsightsSchema)
	core.RegisterSpecificTypeSchema(azureMonitorWorkspaceSchema)
}

// extractDataCollectionRuleMetadata reads where a data collection rule sends its
// data (metaMap is the rule's `properties`).
func (s *AzureSource) extractDataCollectionRuleMetadata(properties map[string]interface{}, metaMap map[string]interface{}) {
	if kind, ok := metaMap["kind"].(string); ok && kind != "" {
		properties["dcr_kind"] = kind
	}
	destinations, _ := metaMap["destinations"].(map[string]interface{})
	var present []string
	setIDs := func(property, label string, ids []string) {
		if len(ids) > 0 {
			properties[property] = ids
			present = append(present, label)
		}
	}
	setIDs("log_analytics_workspace_ids", "log_analytics", idsIn(destinations["logAnalytics"], "workspaceResourceId"))
	setIDs("monitoring_account_ids", "monitoring_accounts", idsIn(destinations["monitoringAccounts"], "accountResourceId"))
	setIDs("storage_account_ids", "storage", append(
		idsIn(destinations["storageBlobsDirect"], "storageAccountResourceId"),
		idsIn(destinations["storageTablesDirect"], "storageAccountResourceId")...))
	setIDs("event_hub_ids", "event_hubs", append(
		idsIn(destinations["eventHubs"], "eventHubResourceId"),
		idsIn(destinations["eventHubsDirect"], "eventHubResourceId")...))
	// Platform metrics have no resource of their own: recorded, never linked.
	if _, ok := destinations["azureMonitorMetrics"].(map[string]interface{}); ok {
		present = append(present, "azure_monitor_metrics")
	}
	if len(present) > 0 {
		properties["destinations"] = present
	}
}

// extractAppInsightsMetadata reads the workspace an App Insights component stores
// its telemetry in (metaMap is the component's `properties`).
func (s *AzureSource) extractAppInsightsMetadata(properties map[string]interface{}, metaMap map[string]interface{}) {
	if id, _ := metaMap["WorkspaceResourceId"].(string); id != "" {
		properties["workspace_id"] = strings.ToLower(id)
	}
	if appType, _ := metaMap["Application_Type"].(string); appType != "" {
		properties["application_type"] = appType
	}
}

// idsIn returns the lowercased values of key from a list of ARM destination
// objects such as [{"workspaceResourceId": "..."}].
func idsIn(list interface{}, key string) []string {
	items, _ := list.([]interface{})
	var ids []string
	for _, item := range items {
		obj, _ := item.(map[string]interface{})
		if id, _ := obj[key].(string); id != "" {
			ids = append(ids, strings.ToLower(id))
		}
	}
	return ids
}

// lowercasedIDs returns a JSON list of resource ids as lowercased strings.
func lowercasedIDs(list interface{}) []string {
	items, _ := list.([]interface{})
	var ids []string
	for _, item := range items {
		if id, _ := item.(string); id != "" {
			ids = append(ids, strings.ToLower(id))
		}
	}
	return ids
}

// stringList reads a []string property, also accepting the []interface{} a node
// carries after a JSON round trip.
func stringList(properties map[string]interface{}, key string) []string {
	switch v := properties[key].(type) {
	case []string:
		return v
	case []interface{}:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

// eventHubNamespaceID maps an Event Hub id to its namespace's id, the resource
// the graph has a node for.
func eventHubNamespaceID(id string) string {
	if namespace, _, found := strings.Cut(id, "/eventhubs/"); found {
		return namespace
	}
	return id
}

// createMonitoringEdges links data collection rules and App Insights components.
// It receives every MonitoringService node, so it acts by specific type.
func (s *AzureSource) createMonitoringEdges(nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
	edges := make([]*core.DbEdge, 0)
	send := func(from *core.DbNode, ids []string, mapID func(string) string, relationship core.RelationshipType, destination string) {
		for _, id := range ids {
			if mapID != nil {
				id = mapID(id)
			}
			if to := lookup.ByResourceID[id]; to != nil {
				edges = append(edges, s.createEdge(from, to, relationship,
					map[string]interface{}{"connection_type": "telemetry_destination", "destination": destination}, req))
			}
		}
	}
	for _, node := range nodes {
		switch node.SpecificType {
		case "AzureDataCollectionRule":
			// One edge per (resource, rule): the graph keeps one edge per node pair.
			// Logs when any log-type destination is present, so this hop agrees
			// with the rule's own outgoing edges.
			relationship := core.RelationshipEmitsMetricsTo
			for _, key := range []string{"log_analytics_workspace_ids", "storage_account_ids", "event_hub_ids"} {
				if len(stringList(node.Properties, key)) > 0 {
					relationship = core.RelationshipEmitsLogsTo
				}
			}
			destinations := stringList(node.Properties, "destinations")
			for _, id := range stringList(node.Properties, "associated_resource_ids") {
				if monitored := lookup.ByResourceID[id]; monitored != nil {
					edges = append(edges, s.createEdge(monitored, node, relationship,
						map[string]interface{}{"connection_type": "data_collection_rule",
							"destinations": destinations}, req))
				}
			}
			send(node, stringList(node.Properties, "log_analytics_workspace_ids"), nil, core.RelationshipEmitsLogsTo, "log_analytics")
			send(node, stringList(node.Properties, "monitoring_account_ids"), nil, core.RelationshipEmitsMetricsTo, "monitoring_account")
			send(node, stringList(node.Properties, "storage_account_ids"), nil, core.RelationshipEmitsLogsTo, "storage")
			send(node, stringList(node.Properties, "event_hub_ids"), eventHubNamespaceID, core.RelationshipEmitsLogsTo, "event_hub")
		case "AzureAppInsights":
			if id, _ := node.Properties["workspace_id"].(string); id != "" {
				send(node, []string{id}, nil, core.RelationshipEmitsLogsTo, "log_analytics")
			}
		}
	}
	return edges
}

// Data collection rules and App Insights components are claimed by their own
// types ("components" is App Insights' alone); Azure Monitor workspaces by
// provider, because their bare type "accounts" is shared with Cognitive Services.
func init() {
	registerKind(resourceKind{
		Types:        []string{"datacollectionrules"},
		NodeType:     core.NodeTypeMonitoringService,
		SpecificType: "AzureDataCollectionRule",
		Extract:      (*AzureSource).extractDataCollectionRuleMetadata,
	})
	registerKind(resourceKind{
		Types:        []string{"components"},
		NodeType:     core.NodeTypeMonitoringService,
		SpecificType: "AzureAppInsights",
		Extract:      (*AzureSource).extractAppInsightsMetadata,
	})
	registerKind(resourceKind{
		Service:      "microsoft.monitor",
		NodeType:     core.NodeTypeMonitoringService,
		SpecificType: "AzureMonitorWorkspace",
	})
	// Edges are built by the account build. No Azure type declares a patch
	// signature, so a single-resource patch refreshes properties only.
	registerEdgeStep(edgeStep{NodeType: core.NodeTypeMonitoringService, Name: "monitoring",
		Build: func(s *AzureSource, nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
			return s.createMonitoringEdges(nodes, lookup, req)
		}})
}

package azure

import (
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
	"strings"
)

// azureFlowLogSchema is the concrete schema for Network Watcher flow logs
// (microsoft.network/networkwatchers/flowlogs), the Azure counterpart of AWS
// VPCFlowLog. The resource it watches and where it writes are kept as indexed
// ids whether or not they are in the account (monitor.go explains the edge rule).
var azureFlowLogSchema = core.SpecificTypeSchema{
	SpecificType: "AzureFlowLog",
	NodeType:     core.NodeTypeLogAggregator,
	Properties: []core.PropertyDef{
		{Name: "resource_group", Indexed: true},
		{Name: "target_resource_id", Indexed: true},
		{Name: "workspace_id", Indexed: true},
		{Name: "storage_account_id", Indexed: true},
		{Name: "enabled"},
		{Name: "traffic_analytics_enabled"},
	},
}

func init() { core.RegisterSpecificTypeSchema(azureFlowLogSchema) }

// extractFlowLogMetadata reads what a flow log watches and where it writes
// (metaMap is the flow log's `properties`).
func (s *AzureSource) extractFlowLogMetadata(properties map[string]interface{}, metaMap map[string]interface{}) {
	if id, _ := metaMap["targetResourceId"].(string); id != "" {
		properties["target_resource_id"] = strings.ToLower(id)
	}
	if id, _ := metaMap["storageId"].(string); id != "" {
		properties["storage_account_id"] = strings.ToLower(id)
	}
	if enabled, ok := metaMap["enabled"].(bool); ok {
		properties["enabled"] = enabled
	}
	analytics, _ := metaMap["flowAnalyticsConfiguration"].(map[string]interface{})
	config, _ := analytics["networkWatcherFlowAnalyticsConfiguration"].(map[string]interface{})
	if id, _ := config["workspaceResourceId"].(string); id != "" {
		properties["workspace_id"] = strings.ToLower(id)
	}
	if enabled, ok := config["enabled"].(bool); ok {
		properties["traffic_analytics_enabled"] = enabled
	}
}

// createFlowLogEdges links each flow log to the NSG or VNet it watches and to
// where it writes. It receives every LogAggregator node, so it acts on flow logs
// only.
func (s *AzureSource) createFlowLogEdges(nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
	edges := make([]*core.DbEdge, 0)
	for _, flowLog := range nodes {
		if flowLog.SpecificType != "AzureFlowLog" {
			continue
		}
		if target := referencedNode(flowLog, "target_resource_id", lookup); target != nil {
			edges = append(edges, s.createEdge(target, flowLog, core.RelationshipEmitsLogsTo,
				map[string]interface{}{"connection_type": "flow_log"}, req))
		}
		if workspace := referencedNode(flowLog, "workspace_id", lookup); workspace != nil {
			edges = append(edges, s.createEdge(flowLog, workspace, core.RelationshipEmitsLogsTo,
				map[string]interface{}{"connection_type": "telemetry_destination", "destination": "log_analytics"}, req))
		}
		if storage := referencedNode(flowLog, "storage_account_id", lookup); storage != nil {
			edges = append(edges, s.createEdge(flowLog, storage, core.RelationshipEmitsLogsTo,
				map[string]interface{}{"connection_type": "telemetry_destination", "destination": "storage"}, req))
		}
	}
	return edges
}

// Flow logs are claimed by their own type ("flowlogs" is Network Watcher's
// alone), ahead of the microsoft.network provider fallback.
func init() {
	registerKind(resourceKind{
		Types:        []string{"flowlogs"},
		NodeType:     core.NodeTypeLogAggregator,
		SpecificType: "AzureFlowLog",
		Extract:      (*AzureSource).extractFlowLogMetadata,
	})
	registerEdgeStep(edgeStep{NodeType: core.NodeTypeLogAggregator, Name: "flow_log",
		Build: func(s *AzureSource, nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
			return s.createFlowLogEdges(nodes, lookup, req)
		}})
}

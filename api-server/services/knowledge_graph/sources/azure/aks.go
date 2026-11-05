package azure

import (
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
	"strings"
)

// aksClusterSchema is the fixed concrete-property schema for the AKSCluster
// specific_type. Names are the node.Properties keys written by
// extractAKSMetadata + extractCommonNetworkIDs; universal base keys are implicit.
var aksClusterSchema = core.SpecificTypeSchema{
	SpecificType: "AKSCluster",
	NodeType:     core.NodeTypeManagedCluster,
	Properties: []core.PropertyDef{
		{Name: "kubernetes_version", Indexed: true}, // ~ version
		{Name: "dns_name", Indexed: true},           // ~ endpoint (fqdn)
		{Name: "node_pool_count", Indexed: true},
		{Name: "vnet_id", Indexed: true},
		{Name: "subnet_id", Indexed: true},
		{Name: "nsg_id"},
		{Name: "resource_group", Indexed: true},
		{Name: "vnet_name_hierarchy"},
		{Name: "log_analytics_workspace_id"}, // Container Insights destination → EMITS_LOGS_TO
		// Additional provider fields (not yet emitted by our extractor):
		// (fqdn is represented by the declared dns_name field)
		{Name: "provisioning_state"},
		{Name: "api_server_public_access"},
	},
}

func init() { core.RegisterSpecificTypeSchema(aksClusterSchema) }

func (s *AzureSource) extractAKSMetadata(properties map[string]interface{}, metaMap map[string]interface{}) {
	if kubeVersion, ok := metaMap["kubernetesVersion"].(string); ok && kubeVersion != "" {
		properties["kubernetes_version"] = kubeVersion
	}
	if fqdn, ok := metaMap["fqdn"].(string); ok && fqdn != "" {
		properties["dns_name"] = fqdn
	}
	if nodePoolCount, ok := metaMap["nodePoolCount"]; ok {
		properties["node_pool_count"] = nodePoolCount
	}
	if workspaceID := containerInsightsWorkspaceID(metaMap); workspaceID != "" {
		properties["log_analytics_workspace_id"] = workspaceID
	}
}

// containerInsightsWorkspaceID returns the lowercased Log Analytics workspace the
// cluster's Container Insights add-on sends its logs to, or "". The add-on key is
// "omsagent" in ARM responses; matched case-insensitively.
func containerInsightsWorkspaceID(metaMap map[string]interface{}) string {
	addons, _ := metaMap["addonProfiles"].(map[string]interface{})
	for name, raw := range addons {
		if !strings.EqualFold(name, "omsagent") {
			continue
		}
		addon, _ := raw.(map[string]interface{})
		if enabled, ok := addon["enabled"].(bool); ok && !enabled {
			return ""
		}
		config, _ := addon["config"].(map[string]interface{})
		id, _ := config["logAnalyticsWorkspaceResourceID"].(string)
		return strings.ToLower(id)
	}
	return ""
}

// createAKSEdges creates edges for AKS → VNet/Subnet and AKS → Log Analytics
func (s *AzureSource) createAKSEdges(aksNodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
	edges := make([]*core.DbEdge, 0)

	for _, aksNode := range aksNodes {
		// AKS → Subnet
		if subnetNode := referencedNode(aksNode, "subnet_id", lookup); subnetNode != nil {
			edges = append(edges, s.createEdge(aksNode, subnetNode, core.RelationshipHostedOn,
				map[string]interface{}{"connection_type": "subnet"}, req))
		}

		// AKS → VNet
		if vnetNode := referencedNode(aksNode, "vnet_id", lookup); vnetNode != nil {
			edges = append(edges, s.createEdge(aksNode, vnetNode, core.RelationshipHostedOn,
				map[string]interface{}{"connection_type": "vnet"}, req))
		}

		// AKS → Log Analytics workspace (Container Insights), the direction AWS
		// uses for resource → CloudWatch log group. Only a workspace in the same
		// account is linked; the workspace id stays on the node either way. The
		// edge comes from the account build: a single-resource AKS patch refreshes
		// the property but leaves the edge to the next build.
		if workspaceNode := referencedNode(aksNode, "log_analytics_workspace_id", lookup); workspaceNode != nil {
			edges = append(edges, s.createEdge(aksNode, workspaceNode, core.RelationshipEmitsLogsTo,
				map[string]interface{}{"connection_type": "container_insights", "log_type": "container"}, req))
		}
	}

	return edges
}

// referencedNode returns the account's node whose resource id is stored in the
// node's property key, or nil when the property is empty or the resource is not
// in the account.
func referencedNode(node *core.DbNode, key string, lookup *sources.NodeLookup) *core.DbNode {
	id, _ := node.Properties[key].(string)
	if id == "" {
		return nil
	}
	return lookup.ByResourceID[strings.ToLower(id)]
}

// The inventory rows this file's resources claim: what each row's node
// type, concrete label and metadata extraction are (see kinds.go).
func init() {
	registerKind(resourceKind{
		Types:        []string{"managedcluster", "managedclusters"},
		NodeType:     core.NodeTypeManagedCluster,
		SpecificType: "AKSCluster",
		Extract:      (*AzureSource).extractAKSMetadata,
	})
	registerKind(resourceKind{
		Service:      "microsoft.containerservice",
		NodeType:     core.NodeTypeManagedCluster,
		SpecificType: "AKSCluster",
		Extract:      (*AzureSource).extractAKSMetadata,
	})
}

// The edges the account build asks this file's resources for (see dispatch.go).
func init() {
	// AKS clusters attach to their node resource group's network.
	registerEdgeStep(edgeStep{NodeType: core.NodeTypeManagedCluster, Name: "aks",
		Build: func(s *AzureSource, nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
			return s.createAKSEdges(nodes, lookup, req)
		}})
}

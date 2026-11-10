package azure

import (
	"encoding/json"
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
	"slices"
	"sort"
	"strings"
)

// extractNSGMetadata derives internet-exposure signals from an NSG's inbound
// securityRules (metaMap is the `properties` sub-object): open_to_internet (any
// Inbound+Allow rule whose source is *, 0.0.0.0/0, or the "Internet" service tag),
// exposed_ports (its destination port ranges), and ingress_cidrs (all inbound source
// prefixes). Runs at node-build time so open_to_internet/exposed_ports are Indexed —
// mirrors the AWS SG-exposure. Only runs when the NSG carries rules.
func (s *AzureSource) extractNSGMetadata(properties map[string]interface{}, metaMap map[string]interface{}) {
	rules, ok := metaMap["securityRules"].([]interface{})
	if !ok {
		return
	}

	internetSrc := func(v string) bool { return v == "*" || v == "0.0.0.0/0" || v == "Internet" }

	openToInternet := false
	exposedPorts := map[string]struct{}{}
	cidrs := map[string]struct{}{}

	for _, r := range rules {
		rm, ok := r.(map[string]interface{})
		if !ok {
			continue
		}
		rp, ok := rm["properties"].(map[string]interface{})
		if !ok || rp["direction"] != "Inbound" {
			continue
		}

		var srcs []string
		if v, ok := rp["sourceAddressPrefix"].(string); ok && v != "" {
			srcs = append(srcs, v)
		}
		if arr, ok := rp["sourceAddressPrefixes"].([]interface{}); ok {
			for _, a := range arr {
				if v, ok := a.(string); ok && v != "" {
					srcs = append(srcs, v)
				}
			}
		}
		for _, v := range srcs {
			cidrs[v] = struct{}{}
		}

		if rp["access"] != "Allow" {
			continue
		}
		ruleOpen := false
		for _, v := range srcs {
			if internetSrc(v) {
				ruleOpen = true
			}
		}
		if !ruleOpen {
			continue
		}
		openToInternet = true

		if p, ok := rp["destinationPortRange"].(string); ok && p != "" {
			exposedPorts[p] = struct{}{}
		}
		if arr, ok := rp["destinationPortRanges"].([]interface{}); ok {
			for _, a := range arr {
				if p, ok := a.(string); ok && p != "" {
					exposedPorts[p] = struct{}{}
				}
			}
		}
	}

	properties["open_to_internet"] = openToInternet
	if len(exposedPorts) > 0 {
		ports := make([]string, 0, len(exposedPorts))
		for p := range exposedPorts {
			ports = append(ports, p)
		}
		sort.Strings(ports)
		properties["exposed_ports"] = ports
	}
	if len(cidrs) > 0 {
		list := make([]string, 0, len(cidrs))
		for c := range cidrs {
			list = append(list, c)
		}
		sort.Strings(list)
		properties["ingress_cidrs"] = list
	}
}

// Concrete per-specific_type property schemas for the Azure networking
// specific_types. Names are
// the node.Properties keys written by the extractors in this file (extractVNet/
// Subnet/NIC-Metadata, extractCommonNetworkIDs, ensureSubnetNodes) plus the base
// keys stamped by classify.go; universal base keys are implicit.
var azureVirtualNetworkSchema = core.SpecificTypeSchema{
	SpecificType: "AzureVirtualNetwork",
	NodeType:     core.NodeTypeVPC,
	Properties: []core.PropertyDef{
		{Name: "vnet_id", Indexed: true},
		{Name: "cidr_blocks"}, // ~ cidr (addressPrefixes list)
		{Name: "resource_group", Indexed: true},
		{Name: "peered_vnet_ids"}, // remote VNet ARM IDs → VNet↔VNet peering edges
		// Additional provider fields (not yet emitted by our extractor):
		{Name: "provisioning_state"},
	},
}

var azureSubnetSchema = core.SpecificTypeSchema{
	SpecificType: "AzureSubnet",
	NodeType:     core.NodeTypeSubnet,
	Properties: []core.PropertyDef{
		{Name: "subnet_id", Indexed: true},
		{Name: "cidr_block", Indexed: true},
		{Name: "vnet_id", Indexed: true},
		{Name: "nsg_id"},
		{Name: "vnet_name"},
		{Name: "vnet_name_hierarchy"},
		{Name: "inferred"},
		{Name: "resource_group", Indexed: true},
		// Every address prefix (cidr_block keeps the first) and the services the
		// subnet has service endpoints for; the Cosmos caller flow source reads both.
		{Name: "cidr_blocks"},
		{Name: "service_endpoints"},
	},
}

var azureNetworkInterfaceSchema = core.SpecificTypeSchema{
	SpecificType: "AzureNetworkInterface",
	NodeType:     core.NodeTypeNetworkInterface,
	Properties: []core.PropertyDef{
		{Name: "private_ip", Indexed: true},
		{Name: "resource_group", Indexed: true},
		// Read from the NIC's own ARM metadata by extractNICMetadata.
		{Name: "subnet_id"},
		{Name: "vnet_id"},
		{Name: "nsg_id"},
		{Name: "public_ip_id"},
		{Name: "attached_vm_id"},
		// Additional provider fields (not yet emitted by our extractor):
		// (private_ip_addresses is the full list; private_ip above is the primary)
		{Name: "mac_address"},
		{Name: "private_ip_addresses"},
	},
}

var azureNetworkSecurityGroupSchema = core.SpecificTypeSchema{
	SpecificType: "AzureNetworkSecurityGroup",
	NodeType:     core.NodeTypeSecurityGroup,
	Properties: []core.PropertyDef{
		{Name: "vnet_id", Indexed: true},
		{Name: "nsg_id"},
		{Name: "resource_group", Indexed: true},
		// Internet-exposure signals from inbound securityRules (extractNSGMetadata,
		// node-build time → Indexed, like the AWS SG-exposure).
		{Name: "open_to_internet", Indexed: true},
		{Name: "exposed_ports", Indexed: true},
		{Name: "ingress_cidrs"},
	},
}

var azureRouteTableSchema = core.SpecificTypeSchema{
	SpecificType: "AzureRouteTable",
	NodeType:     core.NodeTypeRouteTable,
	Properties: []core.PropertyDef{
		{Name: "vnet_id", Indexed: true},
		{Name: "resource_group", Indexed: true},
	},
}

var azureNATGatewaySchema = core.SpecificTypeSchema{
	SpecificType: "AzureNATGateway",
	NodeType:     core.NodeTypeNetworkGateway,
	Properties: []core.PropertyDef{
		{Name: "vnet_id", Indexed: true},
		{Name: "resource_group", Indexed: true},
	},
}

var azurePrivateEndpointSchema = core.SpecificTypeSchema{
	SpecificType: "AzurePrivateEndpoint",
	NodeType:     core.NodeTypePrivateEndpoint,
	Properties: []core.PropertyDef{
		{Name: "vnet_id", Indexed: true},
		{Name: "resource_group", Indexed: true},
		{Name: "subnet_id"},
		// The resources the endpoint's approved connections point at
		// (extractPrivateEndpointMetadata), for caller sources whose target's
		// own meta doesn't list its private endpoints.
		{Name: "private_link_target_ids"},
	},
}

// azurePublicIPSchema is minimal — the source captures no IP-address value on the
// public-IP node itself; registered to satisfy specific_type coverage.
var azurePublicIPSchema = core.SpecificTypeSchema{
	SpecificType: "AzurePublicIP",
	NodeType:     core.NodeTypePublicIP,
	Properties: []core.PropertyDef{
		{Name: "resource_group", Indexed: true},
		// Additional provider fields (not yet emitted by our extractor):
		{Name: "ip_address"},
		{Name: "public_ip_allocation_method"},
	},
}

func init() {
	core.RegisterSpecificTypeSchema(azureVirtualNetworkSchema)
	core.RegisterSpecificTypeSchema(azureSubnetSchema)
	core.RegisterSpecificTypeSchema(azureNetworkInterfaceSchema)
	core.RegisterSpecificTypeSchema(azureNetworkSecurityGroupSchema)
	core.RegisterSpecificTypeSchema(azureRouteTableSchema)
	core.RegisterSpecificTypeSchema(azureNATGatewaySchema)
	core.RegisterSpecificTypeSchema(azurePrivateEndpointSchema)
	core.RegisterSpecificTypeSchema(azurePublicIPSchema)
}

// extractCommonNetworkIDs extracts vnet_id, subnet_id, nsg_id from metadata.
// Checks both flat keys (vnetId) and nested Azure Resource Graph structures (networkProfile.networkInterfaces).
func (s *AzureSource) extractCommonNetworkIDs(properties map[string]interface{}, metaMap, propsMap map[string]interface{}) {
	// Flat keys (used in simplified/mock data)
	if vnetID, ok := metaMap["vnetId"].(string); ok && vnetID != "" {
		properties["vnet_id"] = vnetID
	}
	if subnetID, ok := metaMap["subnetId"].(string); ok && subnetID != "" {
		properties["subnet_id"] = subnetID
	}
	if nsgID, ok := metaMap["nsgId"].(string); ok && nsgID != "" {
		properties["nsg_id"] = nsgID
	}
	if rg, ok := metaMap["resourceGroup"].(string); ok && rg != "" {
		properties["resource_group"] = rg
	}

	// Also check propsMap (nested properties)
	if vnetID, ok := propsMap["vnetId"].(string); ok && vnetID != "" {
		properties["vnet_id"] = vnetID
	}
	if subnetID, ok := propsMap["subnetId"].(string); ok && subnetID != "" {
		properties["subnet_id"] = subnetID
	}
	if nsgID, ok := propsMap["nsgId"].(string); ok && nsgID != "" {
		properties["nsg_id"] = nsgID
	}
}

func (s *AzureSource) extractVNetMetadata(properties map[string]interface{}, metaMap map[string]interface{}) {
	if addressSpace, ok := metaMap["addressSpace"].(map[string]interface{}); ok {
		if prefixes, ok := addressSpace["addressPrefixes"].([]interface{}); ok {
			properties["cidr_blocks"] = prefixes
		}
	}
	if vnetID, ok := metaMap["vnetId"].(string); ok && vnetID != "" {
		properties["vnet_id"] = vnetID
	}
	// Also use resource_id as vnet_id for VNet nodes
	if resourceID, ok := properties["resource_id"].(string); ok && resourceID != "" {
		properties["vnet_id"] = resourceID
	}

	// Peered VNet ARM IDs (for VNet↔VNet peering edges). Azure Resource Graph nests
	// these under properties.virtualNetworkPeerings[].properties.remoteVirtualNetwork.id
	// (metaMap here is already the `properties` sub-object).
	if peerings, ok := metaMap["virtualNetworkPeerings"].([]interface{}); ok && len(peerings) > 0 {
		peeredIDs := make([]string, 0, len(peerings))
		for _, p := range peerings {
			pm, ok := p.(map[string]interface{})
			if !ok {
				continue
			}
			pp, ok := pm["properties"].(map[string]interface{})
			if !ok {
				continue
			}
			remote, ok := pp["remoteVirtualNetwork"].(map[string]interface{})
			if !ok {
				continue
			}
			if id, ok := remote["id"].(string); ok && id != "" {
				peeredIDs = append(peeredIDs, id)
			}
		}
		if len(peeredIDs) > 0 {
			properties["peered_vnet_ids"] = peeredIDs
		}
	}
}

// createVNetPeeringEdges builds VNet↔VNet peering edges from peered_vnet_ids (the
// remote VNet ARM IDs extracted from properties.virtualNetworkPeerings). The remote
// ID is matched to the target VNet node by resource_id (case-insensitive). Emitted as
// ASSOCIATED_WITH(connection_type="vnet_peering"), directional per peering — a mutual
// peering yields one edge in each direction.
func (s *AzureSource) createVNetPeeringEdges(vnetNodes []*core.DbNode, req *core.SourceBuildRequest) []*core.DbEdge {
	edges := make([]*core.DbEdge, 0)

	vnetByResourceID := make(map[string]*core.DbNode)
	for _, vnetNode := range vnetNodes {
		if resourceID, ok := vnetNode.Properties["resource_id"].(string); ok && resourceID != "" {
			vnetByResourceID[strings.ToLower(resourceID)] = vnetNode
		}
	}

	for _, vnetNode := range vnetNodes {
		var peered []string
		switch v := vnetNode.Properties["peered_vnet_ids"].(type) {
		case []string:
			peered = v
		case []interface{}:
			for _, r := range v {
				if id, ok := r.(string); ok {
					peered = append(peered, id)
				}
			}
		}
		for _, remoteID := range peered {
			if remoteID == "" {
				continue
			}
			if target, exists := vnetByResourceID[strings.ToLower(remoteID)]; exists && target.ID != vnetNode.ID {
				edges = append(edges, s.createEdge(vnetNode, target, core.RelationshipAssociatedWith,
					map[string]interface{}{"connection_type": "vnet_peering"}, req))
			}
		}
	}

	return edges
}

func (s *AzureSource) extractSubnetMetadata(properties map[string]interface{}, metaMap map[string]interface{}) {
	if addressPrefix, ok := metaMap["addressPrefix"].(string); ok && addressPrefix != "" {
		properties["cidr_block"] = addressPrefix
	}
	if subnetID, ok := metaMap["subnetId"].(string); ok && subnetID != "" {
		properties["subnet_id"] = subnetID
	}
	if resourceID, ok := properties["resource_id"].(string); ok && resourceID != "" {
		properties["subnet_id"] = resourceID
	}
	setSubnetPrefixesAndEndpoints(properties, metaMap)
}

// setSubnetPrefixesAndEndpoints copies a subnet's address prefixes (all of them;
// a subnet may have several) and its service endpoints (e.g.
// "Microsoft.AzureCosmosDB") from its ARM properties.
func setSubnetPrefixesAndEndpoints(properties map[string]interface{}, subProps map[string]interface{}) {
	var prefixes []string
	if prefix, ok := subProps["addressPrefix"].(string); ok && prefix != "" {
		prefixes = append(prefixes, prefix)
	}
	if list, ok := subProps["addressPrefixes"].([]interface{}); ok {
		for _, raw := range list {
			if prefix, ok := raw.(string); ok && prefix != "" && !slices.Contains(prefixes, prefix) {
				prefixes = append(prefixes, prefix)
			}
		}
	}
	if len(prefixes) > 0 {
		properties["cidr_blocks"] = prefixes
	}

	var services []string
	if list, ok := subProps["serviceEndpoints"].([]interface{}); ok {
		for _, raw := range list {
			endpoint, _ := raw.(map[string]interface{})
			if service, ok := endpoint["service"].(string); ok && service != "" {
				services = append(services, service)
			}
		}
	}
	if len(services) > 0 {
		properties["service_endpoints"] = services
	}
}

// extractPrivateEndpointMetadata records the subnet a private endpoint sits in
// (metaMap is its `properties`), so a Cosmos account's private endpoints can be
// traced to the VNet its private callers come from.
func (s *AzureSource) extractPrivateEndpointMetadata(properties map[string]interface{}, metaMap map[string]interface{}) {
	subnet, _ := metaMap["subnet"].(map[string]interface{})
	if id, _ := subnet["id"].(string); id != "" {
		properties["subnet_id"] = strings.ToLower(id)
	}
	if targets := approvedPrivateLinkTargets(metaMap); len(targets) > 0 {
		properties["private_link_target_ids"] = targets
	}
}

// approvedPrivateLinkTargets lists the resources a private endpoint's approved
// connections (automatic and manual) point at, lowercased. A pending or rejected
// connection carries no traffic.
func approvedPrivateLinkTargets(metaMap map[string]interface{}) []string {
	var out []string
	seen := map[string]bool{}
	for _, key := range []string{"privateLinkServiceConnections", "manualPrivateLinkServiceConnections"} {
		conns, _ := metaMap[key].([]interface{})
		for _, raw := range conns {
			conn, _ := raw.(map[string]interface{})
			props, _ := conn["properties"].(map[string]interface{})
			state, _ := props["privateLinkServiceConnectionState"].(map[string]interface{})
			if status, _ := state["status"].(string); !strings.EqualFold(status, "Approved") {
				continue
			}
			id, _ := props["privateLinkServiceId"].(string)
			if id = strings.ToLower(id); id != "" && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

// extractNICMetadata reads a NIC's network placement from its ARM properties
// (metaMap is the `properties` sub-object): the primary ipConfiguration's private
// IP, subnet (and from it the VNet) and public IP, plus the NSG and VM the NIC is
// attached to. These feed NIC→Subnet edges and, via resolveVMNetworkRelationships,
// the VM's subnet/VNet/NSG edges. IDs are lowercased to match the node lookups.
func (s *AzureSource) extractNICMetadata(properties map[string]interface{}, metaMap map[string]interface{}) {
	// Flat keys (used in simplified/mock data)
	if privateIP, ok := metaMap["privateIpAddress"].(string); ok && privateIP != "" {
		properties["private_ip"] = privateIP
	}
	if vmID, ok := metaMap["virtualMachineId"].(string); ok && vmID != "" {
		properties["attached_vm_id"] = vmID
	}

	if ipConfig := primaryIPConfiguration(metaMap); ipConfig != nil {
		if privateIP, ok := ipConfig["privateIPAddress"].(string); ok && privateIP != "" {
			properties["private_ip"] = privateIP
		}
		if subnetID := nestedID(ipConfig, "subnet"); subnetID != "" {
			properties["subnet_id"] = subnetID
			if vnetID := extractVNetIDFromSubnetID(subnetID); vnetID != "" {
				properties["vnet_id"] = vnetID
			}
		}
		if publicIPID := nestedID(ipConfig, "publicIPAddress"); publicIPID != "" {
			properties["public_ip_id"] = publicIPID
		}
	}
	if nsgID := nestedID(metaMap, "networkSecurityGroup"); nsgID != "" {
		properties["nsg_id"] = nsgID
	}
	if vmID := nestedID(metaMap, "virtualMachine"); vmID != "" {
		properties["attached_vm_id"] = vmID
	}
}

// primaryIPConfiguration returns the `properties` of the NIC's primary
// ipConfiguration, or of the first one when none is marked primary.
func primaryIPConfiguration(metaMap map[string]interface{}) map[string]interface{} {
	configs, _ := metaMap["ipConfigurations"].([]interface{})
	var first map[string]interface{}
	for _, c := range configs {
		cfg, ok := c.(map[string]interface{})
		if !ok {
			continue
		}
		props, ok := cfg["properties"].(map[string]interface{})
		if !ok {
			continue
		}
		if primary, _ := props["primary"].(bool); primary {
			return props
		}
		if first == nil {
			first = props
		}
	}
	return first
}

// nestedID returns the lowercased `id` of a sub-resource reference such as
// {"subnet": {"id": "..."}}, or "" when absent.
func nestedID(m map[string]interface{}, key string) string {
	ref, ok := m[key].(map[string]interface{})
	if !ok {
		return ""
	}
	id, _ := ref["id"].(string)
	return strings.ToLower(id)
}

// propagateVNetNamesToResources updates resources with VNet names for hierarchy
func (s *AzureSource) propagateVNetNamesToResources(nodes []*core.DbNode, lookup *sources.NodeLookup) {
	// Build VNet ID → name map
	vnetNameMap := make(map[string]string)
	if vnetNodes, ok := lookup.ByNodeType[core.NodeTypeVPC]; ok {
		for _, vnetNode := range vnetNodes {
			if vnetID, ok := vnetNode.Properties["vnet_id"].(string); ok && vnetID != "" {
				if name, ok := vnetNode.Properties["name"].(string); ok && name != "" {
					vnetNameMap[vnetID] = name
				}
			}
			// Also map by resource_id
			if resourceID, ok := vnetNode.Properties["resource_id"].(string); ok && resourceID != "" {
				if name, ok := vnetNode.Properties["name"].(string); ok && name != "" {
					vnetNameMap[resourceID] = name
				}
			}
		}
	}

	// Propagate VNet names
	for _, node := range nodes {
		if node.NodeType == core.NodeTypeVPC {
			continue
		}
		if vnetID, ok := node.Properties["vnet_id"].(string); ok && vnetID != "" {
			if vnetName, found := vnetNameMap[vnetID]; found {
				node.Properties["vnet_name_hierarchy"] = vnetName
			}
		}
	}
}

// createVNetEdges creates edges for VNet → Subnet relationships
func (s *AzureSource) createVNetEdges(vnetNodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
	edges := make([]*core.DbEdge, 0)

	subnetNodes, hasSubnets := lookup.ByNodeType[core.NodeTypeSubnet]
	if !hasSubnets {
		return edges
	}

	// Build VNet resource_id lookup (case-insensitive)
	vnetByResourceID := make(map[string]*core.DbNode)
	for _, vnetNode := range vnetNodes {
		if resourceID, ok := vnetNode.Properties["resource_id"].(string); ok && resourceID != "" {
			vnetByResourceID[strings.ToLower(resourceID)] = vnetNode
		}
	}

	for _, subnetNode := range subnetNodes {
		// Try to find parent VNet via vnet_id in subnet metadata
		if vnetID, ok := subnetNode.Properties["vnet_id"].(string); ok && vnetID != "" {
			vnetIDLower := strings.ToLower(vnetID)
			if vnetNode, exists := vnetByResourceID[vnetIDLower]; exists {
				edges = append(edges, s.createEdge(subnetNode, vnetNode, core.RelationshipBelongsTo,
					map[string]interface{}{"connection_type": "vnet_subnet"}, req))
			} else if vnetNode, exists := lookup.ByResourceID[vnetIDLower]; exists {
				edges = append(edges, s.createEdge(subnetNode, vnetNode, core.RelationshipBelongsTo,
					map[string]interface{}{"connection_type": "vnet_subnet"}, req))
			}
		}
	}

	return edges
}

// createDefaultVNetEdges creates basic VNet relationship for resources with vnet_id
func (s *AzureSource) createDefaultVNetEdges(nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
	edges := make([]*core.DbEdge, 0)

	for _, node := range nodes {
		if vnetID, ok := node.Properties["vnet_id"].(string); ok && vnetID != "" {
			if vnetNode, exists := lookup.ByResourceID[strings.ToLower(vnetID)]; exists {
				edges = append(edges, s.createEdge(node, vnetNode, core.RelationshipHostedOn,
					map[string]interface{}{"connection_type": "vnet"}, req))
			}
		}
	}

	return edges
}

// createSubnetEdges creates edges for Subnet → VNet and Subnet → NSG relationships
func (s *AzureSource) createSubnetEdges(subnetNodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
	edges := make([]*core.DbEdge, 0)

	for _, subnetNode := range subnetNodes {
		// Subnet → VNet (belongs_to)
		if vnetID, ok := subnetNode.Properties["vnet_id"].(string); ok && vnetID != "" {
			if vnetNode, exists := lookup.ByResourceID[strings.ToLower(vnetID)]; exists {
				edges = append(edges, s.createEdge(subnetNode, vnetNode, core.RelationshipBelongsTo,
					map[string]interface{}{"connection_type": "vnet_subnet"}, req))
			}
		}

		// Subnet → NSG (protects)
		if nsgID, ok := subnetNode.Properties["nsg_id"].(string); ok && nsgID != "" {
			if nsgNode, exists := lookup.ByResourceID[strings.ToLower(nsgID)]; exists {
				edges = append(edges, s.createEdge(nsgNode, subnetNode, core.RelationshipProtects,
					map[string]interface{}{"connection_type": "nsg"}, req))
			}
		}
	}

	return edges
}

// createNICEdges creates edges for NIC → VM, NIC → Subnet, NIC → NSG relationships
func (s *AzureSource) createNICEdges(nicNodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
	edges := make([]*core.DbEdge, 0)

	// Build VM lookup by resource_id (case-insensitive)
	vmByID := make(map[string]*core.DbNode)
	if vmNodes, ok := lookup.ByNodeType[core.NodeTypeComputeInstance]; ok {
		for _, vm := range vmNodes {
			if rid, ok := vm.Properties["resource_id"].(string); ok && rid != "" {
				vmByID[strings.ToLower(rid)] = vm
			}
			if arn, ok := vm.Properties["arn"].(string); ok && arn != "" {
				vmByID[strings.ToLower(arn)] = vm
			}
		}
	}

	for _, nicNode := range nicNodes {
		// NIC → Subnet (hosted_on)
		if subnetID, ok := nicNode.Properties["subnet_id"].(string); ok && subnetID != "" {
			if subnetNode, exists := lookup.ByResourceID[strings.ToLower(subnetID)]; exists {
				edges = append(edges, s.createEdge(nicNode, subnetNode, core.RelationshipHostedOn,
					map[string]interface{}{"connection_type": "subnet"}, req))
			}
		}

		// NIC → NSG (protects)
		if nsgID, ok := nicNode.Properties["nsg_id"].(string); ok && nsgID != "" {
			if nsgNode, exists := lookup.ByResourceID[strings.ToLower(nsgID)]; exists {
				edges = append(edges, s.createEdge(nsgNode, nicNode, core.RelationshipProtects,
					map[string]interface{}{"connection_type": "nsg"}, req))
			}
		}

		// VM → NIC (associated_with)
		if vmID, ok := nicNode.Properties["attached_vm_id"].(string); ok && vmID != "" {
			if vmNode, exists := vmByID[strings.ToLower(vmID)]; exists {
				edges = append(edges, s.createEdge(vmNode, nicNode, core.RelationshipAssociatedWith,
					map[string]interface{}{"connection_type": "network_interface"}, req))
			}
		}
	}

	return edges
}

// ensureSubnetNodes extracts subnets embedded in VNet metadata and creates synthetic subnet nodes.
// Azure Resource Graph stores subnets inside VNet's properties.subnets[], not as separate resources.
func (s *AzureSource) ensureSubnetNodes(nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbNode {
	vnetNodes, hasVNets := lookup.ByNodeType[core.NodeTypeVPC]
	if !hasVNets {
		return nodes
	}

	for _, vnetNode := range vnetNodes {
		vnetResourceID, _ := vnetNode.Properties["resource_id"].(string)
		vnetName, _ := vnetNode.Properties["name"].(string)
		region, _ := vnetNode.Properties["region"].(string)

		// Parse subnets from the raw metadata stored during node creation.
		// _raw_meta is stored as json.RawMessage; accept either that or []byte.
		var metaJSON []byte
		switch v := vnetNode.Properties["_raw_meta"].(type) {
		case json.RawMessage:
			metaJSON = []byte(v)
		case []byte:
			metaJSON = v
		}
		if len(metaJSON) == 0 {
			continue
		}

		var metaMap map[string]interface{}
		if err := json.Unmarshal(metaJSON, &metaMap); err != nil {
			continue
		}

		propsMap, _ := metaMap["properties"].(map[string]interface{})
		if propsMap == nil {
			propsMap = metaMap
		}

		subnets, ok := propsMap["subnets"].([]interface{})
		if !ok {
			continue
		}

		for _, subnetRaw := range subnets {
			subnetMap, ok := subnetRaw.(map[string]interface{})
			if !ok {
				continue
			}

			subnetID, _ := subnetMap["id"].(string)
			subnetName, _ := subnetMap["name"].(string)
			if subnetID == "" {
				continue
			}

			// Skip if already exists
			subnetIDLower := strings.ToLower(subnetID)
			if _, exists := lookup.ByResourceID[subnetIDLower]; exists {
				continue
			}

			// Extract CIDR from subnet properties
			cidr := ""
			if subProps, ok := subnetMap["properties"].(map[string]interface{}); ok {
				if prefix, ok := subProps["addressPrefix"].(string); ok {
					cidr = prefix
				} else if prefixes, ok := subProps["addressPrefixes"].([]interface{}); ok && len(prefixes) > 0 {
					if p, ok := prefixes[0].(string); ok {
						cidr = p
					}
				}
			}

			// Extract NSG ID from subnet properties
			nsgID := ""
			if subProps, ok := subnetMap["properties"].(map[string]interface{}); ok {
				if nsgMap, ok := subProps["networkSecurityGroup"].(map[string]interface{}); ok {
					if id, ok := nsgMap["id"].(string); ok {
						nsgID = strings.ToLower(id)
					}
				}
			}

			properties := map[string]interface{}{
				"name":           subnetName,
				"resource_id":    subnetIDLower,
				"subnet_id":      subnetIDLower,
				"vnet_id":        strings.ToLower(vnetResourceID),
				"vnet_name":      vnetName,
				"region":         region,
				"cloud_provider": "Azure",
				"service_name":   "microsoft.network/virtualnetworks/subnets",
				"type":           "subnets",
				"subtype":        "subnets",
				"inferred":       true,
			}
			if cidr != "" {
				properties["cidr_block"] = cidr
			}
			if nsgID != "" {
				properties["nsg_id"] = nsgID
			}
			if subProps, ok := subnetMap["properties"].(map[string]interface{}); ok {
				setSubnetPrefixesAndEndpoints(properties, subProps)
			}

			tempNode := &core.DbNode{
				NodeType:       core.NodeTypeSubnet,
				Properties:     properties,
				CloudAccountID: req.CloudAccountID,
			}
			uniqueKey := s.GenerateUniqueKey(tempNode)

			subnetNode := core.NewNode(core.NodeTypeSubnet, uniqueKey, properties, req.TenantID, req.CloudAccountID, "azure")
			nodes = append(nodes, subnetNode)
			lookup.ByResourceID[subnetIDLower] = subnetNode
			lookup.ByNodeType[core.NodeTypeSubnet] = append(lookup.ByNodeType[core.NodeTypeSubnet], subnetNode)

			s.logger.Debug("created inferred subnet node from VNet metadata",
				"subnet_name", subnetName,
				"subnet_id", subnetIDLower,
				"vnet_name", vnetName)
		}
	}

	s.logger.Info("ensureSubnetNodes completed",
		"total_subnets", len(lookup.ByNodeType[core.NodeTypeSubnet]))

	return nodes
}

// resolveVMNetworkRelationships uses NIC data to set vnet_id, subnet_id, nsg_id on VMs.
// In Azure, the chain is: VM → NIC → IP Config → Subnet → VNet.
// This method back-propagates network info from NICs to their attached VMs.
func (s *AzureSource) resolveVMNetworkRelationships(nodes []*core.DbNode, lookup *sources.NodeLookup) {
	nicNodes, hasNICs := lookup.ByNodeType[core.NodeTypeNetworkInterface]
	if !hasNICs {
		return
	}

	// Build VM resource_id → node map (case-insensitive)
	vmByResourceID := make(map[string]*core.DbNode)
	if vmNodes, ok := lookup.ByNodeType[core.NodeTypeComputeInstance]; ok {
		for _, vm := range vmNodes {
			if rid, ok := vm.Properties["resource_id"].(string); ok && rid != "" {
				vmByResourceID[strings.ToLower(rid)] = vm
			}
			// Also index by arn (Azure resource ID stored in arn column)
			if arn, ok := vm.Properties["arn"].(string); ok && arn != "" {
				vmByResourceID[strings.ToLower(arn)] = vm
			}
		}
	}

	resolved := 0
	for _, nicNode := range nicNodes {
		attachedVMID, _ := nicNode.Properties["attached_vm_id"].(string)
		if attachedVMID == "" {
			continue
		}

		vmNode, exists := vmByResourceID[strings.ToLower(attachedVMID)]
		if !exists {
			continue
		}

		// Propagate subnet_id from NIC to VM
		if subnetID, ok := nicNode.Properties["subnet_id"].(string); ok && subnetID != "" {
			if _, alreadySet := vmNode.Properties["subnet_id"].(string); !alreadySet {
				vmNode.Properties["subnet_id"] = subnetID
			}
		}

		// Propagate vnet_id from NIC to VM
		if vnetID, ok := nicNode.Properties["vnet_id"].(string); ok && vnetID != "" {
			if _, alreadySet := vmNode.Properties["vnet_id"].(string); !alreadySet {
				vmNode.Properties["vnet_id"] = vnetID
			}
		}

		// Propagate nsg_id from NIC to VM
		if nsgID, ok := nicNode.Properties["nsg_id"].(string); ok && nsgID != "" {
			if _, alreadySet := vmNode.Properties["nsg_id"].(string); !alreadySet {
				vmNode.Properties["nsg_id"] = nsgID
			}
		}

		// Propagate private_ip from NIC to VM
		if privateIP, ok := nicNode.Properties["private_ip"].(string); ok && privateIP != "" {
			if _, alreadySet := vmNode.Properties["private_ip"].(string); !alreadySet {
				vmNode.Properties["private_ip"] = privateIP
			}
		}

		resolved++
	}

	s.logger.Info("resolved VM network relationships via NICs",
		"vms_resolved", resolved)
}

// extractVNetIDFromSubnetID extracts the VNet resource ID from a subnet resource ID.
// Subnet ID format: /subscriptions/.../virtualNetworks/<vnet>/subnets/<subnet>
// VNet ID format:   /subscriptions/.../virtualNetworks/<vnet>
func extractVNetIDFromSubnetID(subnetID string) string {
	lower := strings.ToLower(subnetID)
	idx := strings.Index(lower, "/subnets/")
	if idx > 0 {
		return subnetID[:idx]
	}
	return ""
}

// The inventory rows this file's resources claim: what each row's node
// type, concrete label and metadata extraction are (see kinds.go).
func init() {
	registerKind(resourceKind{
		Service:  "microsoft.network",
		NodeType: core.NodeTypeCloudResource,
	})
	registerKind(resourceKind{
		Types:        []string{"natgateway", "natgateways"},
		NodeType:     core.NodeTypeNetworkGateway,
		SpecificType: "AzureNATGateway",
	})
	registerKind(resourceKind{
		Types:        []string{"networkinterface", "networkinterfaces"},
		NodeType:     core.NodeTypeNetworkInterface,
		SpecificType: "AzureNetworkInterface",
		Extract:      (*AzureSource).extractNICMetadata,
	})
	registerKind(resourceKind{
		Types:        []string{"privateendpoint", "privateendpoints"},
		NodeType:     core.NodeTypePrivateEndpoint,
		SpecificType: "AzurePrivateEndpoint",
		Extract:      (*AzureSource).extractPrivateEndpointMetadata,
	})
	registerKind(resourceKind{
		Types:        []string{"publicipaddress", "publicipaddresses"},
		NodeType:     core.NodeTypePublicIP,
		SpecificType: "AzurePublicIP",
	})
	registerKind(resourceKind{
		Types:        []string{"routetable", "routetables"},
		NodeType:     core.NodeTypeRouteTable,
		SpecificType: "AzureRouteTable",
	})
	registerKind(resourceKind{
		Types:        []string{"networksecuritygroup", "networksecuritygroups"},
		NodeType:     core.NodeTypeSecurityGroup,
		SpecificType: "AzureNetworkSecurityGroup",
		Extract:      (*AzureSource).extractNSGMetadata,
	})
	registerKind(resourceKind{
		Types:        []string{"subnet", "subnets"},
		NodeType:     core.NodeTypeSubnet,
		SpecificType: "AzureSubnet",
		Extract:      (*AzureSource).extractSubnetMetadata,
	})
	registerKind(resourceKind{
		Types:        []string{"virtualnetwork", "virtualnetworks"},
		NodeType:     core.NodeTypeVPC,
		SpecificType: "AzureVirtualNetwork",
		Extract:      (*AzureSource).extractVNetMetadata,
		KeepRawMeta:  true,
	})
}

// The edges the account build asks this file's resources for (see dispatch.go).
func init() {
	// VNets own their subnets and peer with each other.
	registerEdgeStep(edgeStep{NodeType: core.NodeTypeVPC, Name: "vnet",
		Build: func(s *AzureSource, nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
			return s.createVNetEdges(nodes, lookup, req)
		}})
	registerEdgeStep(edgeStep{NodeType: core.NodeTypeVPC, Name: "vnet_peering",
		Build: func(s *AzureSource, nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
			return s.createVNetPeeringEdges(nodes, req)
		}})
	registerEdgeStep(edgeStep{NodeType: core.NodeTypeSubnet, Name: "subnet",
		Build: func(s *AzureSource, nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
			return s.createSubnetEdges(nodes, lookup, req)
		}})
	registerEdgeStep(edgeStep{NodeType: core.NodeTypeNetworkInterface, Name: "nic",
		Build: func(s *AzureSource, nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
			return s.createNICEdges(nodes, lookup, req)
		}})
	// Network security groups have no outgoing edges: the resources that
	// reference an NSG are the ones that emit the PROTECTS edge, so an NSG must
	// not get the default VNet attachment either.
	registerEdgeStep(edgeStep{NodeType: core.NodeTypeSecurityGroup, Name: "nsg",
		Build: func(s *AzureSource, nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
			return nil
		}})
}

// Per-resource updates (see patch.go). VNets, subnets, network interfaces and
// network security groups are created or reshaped by account-wide passes:
// ensureSubnetNodes, propagateVNetNamesToResources, and the reference-edge pass
// that emits NSG PROTECTS edges from the NSG's own row.
func init() {
	registerPatchSpec(sources.PatchSpec{
		SpecificTypes: []string{
			"AzureVirtualNetwork", string(core.NodeTypeVPC),
			"AzureSubnet", string(core.NodeTypeSubnet),
			"AzureNetworkInterface", string(core.NodeTypeNetworkInterface),
			"AzureNetworkSecurityGroup", string(core.NodeTypeSecurityGroup),
		},
		AccountLevel: true,
	}, nil)
}

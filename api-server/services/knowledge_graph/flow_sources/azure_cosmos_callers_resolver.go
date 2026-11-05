package flow_sources

import (
	"net/netip"
	"sort"
	"strings"

	"nudgebee/services/knowledge_graph/core"
)

// Resolving a Cosmos DB client IP to the app or VM that sent it.
//
// Cosmos logs a private client IP only when the request came through a
// service endpoint or a private endpoint, so the account's own network
// settings say where a private caller can be. Those settings bound the search
// (issue #43099, spec v3–v7):
//
//   - No private endpoint: the caller must be in a subnet the firewall allows
//     (VNet rules, when the VNet filter is on) or, with the filter off, in a
//     subnet with a Microsoft.AzureCosmosDB service endpoint. Azure enforces
//     this, so a candidate anywhere else is vetoed.
//   - Private endpoints: anything that routes to the endpoint can call it (hub
//     and spoke, Virtual WAN, on-prem), so the endpoint's VNet and its peers
//     only break ties. A lone candidate outside them is accepted only in the
//     Cosmos account's own cloud account, or that of a resolved endpoint VNet.
//   - A private endpoint id with no node in the build (another subscription,
//     outside the tenant's KG filter) makes reach incomplete: never a veto.
//
// Every subnet that contains the IP counts, hosted or not, so an unmodelled
// caller (an AKS pod, a container app) in one subnet can't let a same-range
// subnet elsewhere win. Several apps on one integration subnet share its
// egress address, so they are ambiguous, never guessed.

// cosmosCallerNodeProperties are the node properties this source reads from
// FlowSourceBuildRequest.ExistingNodes: the projection contract for any build
// that hands flow sources a partial node set (#41123). A test fails if the
// source reads a property not listed here.
var cosmosCallerNodeProperties = []string{
	"resource_id", "arn", "name", // every node
	"cidr_blocks", "cidr_block", "service_endpoints", "vnet_id", // subnets
	"peered_vnet_ids",             // VNets (cidr_blocks too)
	"subnet_id", "server_farm_id", // sites, NICs, private endpoints
	"private_ip", "attached_vm_id", // NICs
	"is_virtual_network_filter_enabled", "allowed_subnet_ids", "private_endpoint_ids", // Cosmos
}

// Reach modes and edge reach values.
const (
	cosmosReachModeServiceEndpoint = "service_endpoint"
	cosmosReachModePrivateEndpoint = "private_endpoint"
	cosmosReachModeIncomplete      = "reach_incomplete"

	cosmosReachAllowedSubnet         = "allowed_subnet"
	cosmosReachServiceEndpointSubnet = "service_endpoint_subnet"
	cosmosReachPrivateEndpointVNet   = "private_endpoint_vnet"
	cosmosReachOutsideKnownPaths     = "outside_known_paths"

	cosmosServiceEndpointName = "microsoft.azurecosmosdb"
)

// Near-miss reason codes, one per guard.
const (
	cosmosIPUnresolved           = "cosmos_ip_unresolved"
	cosmosIPAmbiguous            = "cosmos_ip_ambiguous"
	cosmosIPPublic               = "cosmos_ip_public"
	cosmosIPUnreachableCandidate = "cosmos_ip_unreachable_candidate"
	cosmosIPForeignAccount       = "cosmos_ip_foreign_account"
	cosmosIPOutsideKnownPaths    = "cosmos_ip_outside_known_paths"
)

type cosmosSubnet struct {
	node            *core.DbNode
	id              string
	vnetID          string
	prefixes        []netip.Prefix
	cosmosEndpoint  bool
	sites           []*core.DbNode
	nicsByIP        map[netip.Addr][]*core.DbNode
	cloudAccountIDs map[string]bool
}

// cosmosCallerIndex is built once per build from the tenant's nodes.
type cosmosCallerIndex struct {
	subnets      []*cosmosSubnet
	subnetByID   map[string]*cosmosSubnet
	nodeByID     map[string]*core.DbNode // lowercased resource id → node
	vnetPeers    map[string][]string
	vnetPrefixes []netip.Prefix
	cosmos       []*core.DbNode
}

// cosmosResolution is the outcome for one (Cosmos account, client IP).
type cosmosResolution struct {
	caller     *core.DbNode
	reach      string
	reasonCode string // set whenever there is no edge, and for outside_known_paths audit rows
	candidates []*core.DbNode
	reachMode  string
}

// azureNode reports whether a node came from the Azure source; declared
// (manual) nodes never stand in for a caller.
func azureNode(n *core.DbNode) bool {
	return n != nil && strings.EqualFold(n.Source, "azure")
}

func lowerResourceID(n *core.DbNode) string {
	id := stringProp(n, "resource_id")
	if id == "" {
		id = stringProp(n, "arn")
	}
	return strings.ToLower(id)
}

func parsePrefixes(values []string) []netip.Prefix {
	var out []netip.Prefix
	for _, v := range values {
		if p, err := netip.ParsePrefix(strings.TrimSpace(v)); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

func newCosmosCallerIndex(nodes []*core.DbNode) *cosmosCallerIndex {
	idx := &cosmosCallerIndex{
		subnetByID: make(map[string]*cosmosSubnet),
		nodeByID:   make(map[string]*core.DbNode),
		vnetPeers:  make(map[string][]string),
	}
	for _, n := range nodes {
		if !azureNode(n) {
			continue
		}
		if id := lowerResourceID(n); id != "" {
			idx.nodeByID[id] = n
		}
		switch {
		case n.NodeType == core.NodeTypeSubnet:
			id := lowerResourceID(n)
			if id == "" {
				continue
			}
			sn := &cosmosSubnet{
				node:            n,
				id:              id,
				vnetID:          strings.ToLower(stringProp(n, "vnet_id")),
				nicsByIP:        make(map[netip.Addr][]*core.DbNode),
				cloudAccountIDs: map[string]bool{n.CloudAccountID: true},
			}
			blocks := stringSliceProp(n, "cidr_blocks")
			if len(blocks) == 0 {
				blocks = []string{stringProp(n, "cidr_block")}
			}
			sn.prefixes = parsePrefixes(blocks)
			for _, svc := range stringSliceProp(n, "service_endpoints") {
				if strings.EqualFold(svc, cosmosServiceEndpointName) {
					sn.cosmosEndpoint = true
				}
			}
			if sn.vnetID == "" {
				if i := strings.Index(id, "/subnets/"); i > 0 {
					sn.vnetID = id[:i]
				}
			}
			idx.subnets = append(idx.subnets, sn)
			idx.subnetByID[id] = sn
		case n.NodeType == core.NodeTypeVPC:
			id := lowerResourceID(n)
			for _, peer := range stringSliceProp(n, "peered_vnet_ids") {
				idx.vnetPeers[id] = append(idx.vnetPeers[id], strings.ToLower(peer))
			}
			idx.vnetPrefixes = append(idx.vnetPrefixes, parsePrefixes(stringSliceProp(n, "cidr_blocks"))...)
		case n.SpecificType == "AzureCosmosDB":
			idx.cosmos = append(idx.cosmos, n)
		}
	}
	// Hosted callers: sites by integration subnet, NICs by private IP.
	for _, n := range nodes {
		if !azureNode(n) {
			continue
		}
		switch n.NodeType {
		case core.NodeTypeServerlessFunction:
			if sn := idx.subnetByID[strings.ToLower(stringProp(n, "subnet_id"))]; sn != nil {
				sn.sites = append(sn.sites, n)
			}
		case core.NodeTypeNetworkInterface:
			sn := idx.subnetByID[strings.ToLower(stringProp(n, "subnet_id"))]
			addr, err := netip.ParseAddr(stringProp(n, "private_ip"))
			if sn == nil || err != nil {
				continue
			}
			sn.nicsByIP[addr] = append(sn.nicsByIP[addr], n)
		}
	}
	return idx
}

// cgnatPrefix is the shared address space Azure VNets may use; netip's
// IsPrivate doesn't include it.
var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

// inKnownRange reports whether ip falls in any inventoried VNet or subnet
// range. That, not RFC 1918, is what "private" means here: Azure VNets may use
// 100.64.0.0/10, which netip.Addr.IsPrivate excludes.
func (idx *cosmosCallerIndex) inKnownRange(addr netip.Addr) bool {
	for _, p := range idx.vnetPrefixes {
		if p.Contains(addr) {
			return true
		}
	}
	for _, sn := range idx.subnets {
		for _, p := range sn.prefixes {
			if p.Contains(addr) {
				return true
			}
		}
	}
	return false
}

// cosmosReach is the reachable set of one Cosmos account.
type cosmosReach struct {
	mode            string
	filterOn        bool
	allowed         map[string]bool
	peVNets         map[string]bool // endpoint VNets and their peers
	peAccounts      map[string]bool
	unresolvedPEs   int
	cosmosAccountID string
}

func (idx *cosmosCallerIndex) reachFor(cosmos *core.DbNode) cosmosReach {
	r := cosmosReach{
		mode:            cosmosReachModeServiceEndpoint,
		allowed:         make(map[string]bool),
		peVNets:         make(map[string]bool),
		peAccounts:      make(map[string]bool),
		cosmosAccountID: cosmos.CloudAccountID,
	}
	r.filterOn, _ = cosmos.Properties["is_virtual_network_filter_enabled"].(bool)
	for _, id := range stringSliceProp(cosmos, "allowed_subnet_ids") {
		r.allowed[strings.ToLower(id)] = true
	}
	peIDs := stringSliceProp(cosmos, "private_endpoint_ids")
	if len(peIDs) == 0 {
		return r
	}
	r.mode = cosmosReachModePrivateEndpoint
	for _, peID := range peIDs {
		pe := idx.nodeByID[strings.ToLower(peID)]
		subnetID := strings.ToLower(stringProp(pe, "subnet_id"))
		sn := idx.subnetByID[subnetID]
		if pe == nil || sn == nil || sn.vnetID == "" {
			r.unresolvedPEs++
			continue
		}
		r.peAccounts[pe.CloudAccountID] = true
		r.peVNets[sn.vnetID] = true
		for _, peer := range idx.vnetPeers[sn.vnetID] {
			r.peVNets[peer] = true
		}
	}
	if r.unresolvedPEs > 0 {
		r.mode = cosmosReachModeIncomplete
	}
	return r
}

// subnetReach says whether a subnet is in the account's reachable set, and how.
func (r cosmosReach) subnetReach(sn *cosmosSubnet) string {
	if r.filterOn && r.allowed[sn.id] {
		return cosmosReachAllowedSubnet
	}
	if !r.filterOn && sn.cosmosEndpoint {
		return cosmosReachServiceEndpointSubnet
	}
	if r.peVNets[sn.vnetID] {
		return cosmosReachPrivateEndpointVNet
	}
	return ""
}

// subnetCallers returns the callers a subnet offers for ip: the VMs (else
// NICs) holding it exactly, otherwise every site integrated with the subnet.
func (idx *cosmosCallerIndex) subnetCallers(sn *cosmosSubnet, addr netip.Addr) []*core.DbNode {
	if nics := sn.nicsByIP[addr]; len(nics) > 0 {
		out := make([]*core.DbNode, 0, len(nics))
		for _, nic := range nics {
			if vm := idx.nodeByID[strings.ToLower(stringProp(nic, "attached_vm_id"))]; vm != nil {
				out = append(out, vm)
			} else {
				out = append(out, nic)
			}
		}
		return out
	}
	return sn.sites
}

func (idx *cosmosCallerIndex) subnetsContaining(addr netip.Addr) []*cosmosSubnet {
	var out []*cosmosSubnet
	for _, sn := range idx.subnets {
		for _, p := range sn.prefixes {
			if p.Contains(addr) {
				out = append(out, sn)
				break
			}
		}
	}
	return out
}

// resolve decides the caller for one client IP of one Cosmos account.
func (idx *cosmosCallerIndex) resolve(cosmos *core.DbNode, reach cosmosReach, ip string) cosmosResolution {
	res := cosmosResolution{reachMode: reach.mode}
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		res.reasonCode = cosmosIPUnresolved
		return res
	}
	addr = addr.Unmap()
	if !idx.inKnownRange(addr) {
		if addr.IsPrivate() || cgnatPrefix.Contains(addr) {
			res.reasonCode = cosmosIPUnresolved
		} else {
			res.reasonCode = cosmosIPPublic
		}
		return res
	}

	var inR, outR []*cosmosSubnet
	reachOf := make(map[*cosmosSubnet]string)
	for _, sn := range idx.subnetsContaining(addr) {
		if how := reach.subnetReach(sn); how != "" {
			inR = append(inR, sn)
			reachOf[sn] = how
		} else {
			outR = append(outR, sn)
		}
	}

	switch {
	case len(inR) > 1:
		res.reasonCode = cosmosIPAmbiguous
		for _, sn := range inR {
			res.candidates = append(res.candidates, idx.subnetCallers(sn, addr)...)
		}
		return res
	case len(inR) == 1:
		return idx.singleSubnet(cosmos, reach, inR[0], reachOf[inR[0]], addr, res)
	}

	// Nothing reachable contains the IP.
	if reach.mode == cosmosReachModeServiceEndpoint {
		for _, sn := range outR {
			res.candidates = append(res.candidates, idx.subnetCallers(sn, addr)...)
		}
		if len(res.candidates) > 0 {
			res.reasonCode = cosmosIPUnreachableCandidate
		} else {
			res.reasonCode = cosmosIPUnresolved
		}
		return res
	}
	if len(outR) != 1 {
		res.reasonCode = cosmosIPAmbiguous
		if len(outR) == 0 {
			res.reasonCode = cosmosIPUnresolved
		}
		for _, sn := range outR {
			res.candidates = append(res.candidates, idx.subnetCallers(sn, addr)...)
		}
		return res
	}
	res = idx.singleSubnet(cosmos, reach, outR[0], cosmosReachOutsideKnownPaths, addr, res)
	if res.caller != nil {
		res.reasonCode = cosmosIPOutsideKnownPaths
	}
	return res
}

// singleSubnet turns the one subnet that holds ip into a caller, applying the
// one-caller and account-binding rules.
func (idx *cosmosCallerIndex) singleSubnet(cosmos *core.DbNode, reach cosmosReach, sn *cosmosSubnet, how string, addr netip.Addr, res cosmosResolution) cosmosResolution {
	callers := idx.subnetCallers(sn, addr)
	res.candidates = callers
	if len(callers) != 1 {
		res.reasonCode = cosmosIPAmbiguous
		if len(callers) == 0 {
			res.reasonCode = cosmosIPUnresolved
		}
		return res
	}
	caller := callers[0]
	// Cross-account callers need explicit evidence: a VNet rule naming the
	// subnet, or a resolved private endpoint VNet. A service endpoint alone says
	// "can reach some Cosmos", not this one.
	if caller.CloudAccountID != cosmos.CloudAccountID {
		explicit := how == cosmosReachAllowedSubnet ||
			(how == cosmosReachPrivateEndpointVNet && reach.peAccounts[caller.CloudAccountID])
		if how == cosmosReachOutsideKnownPaths {
			explicit = reach.peAccounts[caller.CloudAccountID]
		}
		if !explicit {
			res.reasonCode = cosmosIPForeignAccount
			return res
		}
	}
	res.caller = caller
	res.reach = how
	return res
}

// candidateIDs lists candidate node ids, sorted, for near-miss evidence.
func candidateIDs(nodes []*core.DbNode) []string {
	out := make([]string, 0, len(nodes))
	for _, n := range nodes {
		out = append(out, lowerResourceID(n))
	}
	sort.Strings(out)
	return out
}

// serverFarmIDs lists the distinct App Service plans of candidate sites, so a
// shared-plan near-miss names the plan whose apps can't be told apart.
func serverFarmIDs(nodes []*core.DbNode) []string {
	seen := make(map[string]bool)
	var out []string
	for _, n := range nodes {
		if id := stringProp(n, "server_farm_id"); id != "" && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

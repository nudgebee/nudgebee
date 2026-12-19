package flow_sources

import (
	"net/netip"
	"sort"
	"strings"

	"nudgebee/services/knowledge_graph/core"
)

// Resolving an Azure data-plane client IP to the app or VM that sent it.
//
// A service (Cosmos DB, Storage, …) logs a private client IP only when the
// request came through a service endpoint or a private endpoint, so the
// target's own network settings say where a private caller can be. Those
// settings bound the search (Cosmos DB: issue #43099, spec v3–v7; Storage:
// #43474):
//
//   - No private endpoint: the caller must be in a subnet the firewall allows
//     (VNet rules, when the VNet filter is on) or, with the filter off, in a
//     subnet with the service's service endpoint. Azure enforces this, so a
//     candidate anywhere else is vetoed.
//   - Private endpoints: anything that routes to the endpoint can call it (hub
//     and spoke, Virtual WAN, on-prem), so the endpoint's VNet and its peers
//     only break ties. A lone candidate outside them is accepted only in the
//     target's own cloud account, or that of a resolved endpoint VNet.
//   - A private endpoint id with no node in the build (another subscription,
//     outside the tenant's KG filter) makes reach incomplete: never a veto.
//   - Public network access disabled: only private endpoints reach the target.
//   - Service endpoints are per service (callerTarget). Cosmos DB's reaches an
//     account in any region; Storage's regional Microsoft.Storage reaches its
//     own region and that region's pair, Microsoft.Storage.Global any region.
//     Region pairs aren't modelled, so a regional endpoint in another region is
//     its own reach state: a lone candidate there gets an edge with an audit
//     row; next to any other candidate it is just another unreachable subnet.
//
// Every subnet that contains the IP counts, hosted or not, so an unmodelled
// caller (an AKS pod, a container app) in one subnet can't let a same-range
// subnet elsewhere win. Several apps on one integration subnet share its
// egress address, so they are ambiguous, never guessed.

// dataPlaneCallerNodeProperties are the node properties the data-plane caller
// sources read from FlowSourceBuildRequest.ExistingNodes: the projection
// contract for any build that hands flow sources a partial node set (#41123).
// A test fails if a source reads a property not listed here.
var dataPlaneCallerNodeProperties = []string{
	"resource_id", "arn", "name", "region", // every node
	"cidr_blocks", "cidr_block", "service_endpoints", "vnet_id", // subnets
	"peered_vnet_ids",             // VNets (cidr_blocks too)
	"subnet_id", "server_farm_id", // sites, NICs, private endpoints
	"private_ip", "attached_vm_id", // NICs
	"allowed_subnet_ids", "private_endpoint_ids", // targets
	"is_virtual_network_filter_enabled",               // Cosmos
	"network_default_action", "public_network_access", // Storage (and SQL)
	"sql_server_id", "server_network_incomplete", // SQL
	"delegated_subnet_id",     // MySQL
	"private_link_target_ids", // private endpoints (reverse lookup)
}

// Reach modes and edge reach values.
const (
	reachModeServiceEndpoint = "service_endpoint"
	reachModePrivateEndpoint = "private_endpoint"
	reachModeIncomplete      = "reach_incomplete"
	reachModePrivateAccess   = "private_access"

	reachAllowedSubnet              = "allowed_subnet"
	reachServiceEndpointSubnet      = "service_endpoint_subnet"
	reachServiceEndpointCrossRegion = "service_endpoint_cross_region"
	reachPrivateEndpointVNet        = "private_endpoint_vnet"
	reachDelegatedVNet              = "delegated_vnet"
	reachOutsideKnownPaths          = "outside_known_paths"
)

// Near-miss reasons, one per guard. Each source prefixes its own
// (cosmos_ip_public, storage_ip_public, …).
const (
	ipUnresolved           = "ip_unresolved"
	ipAmbiguous            = "ip_ambiguous"
	ipPublic               = "ip_public"
	ipUnreachableCandidate = "ip_unreachable_candidate"
	ipForeignAccount       = "ip_foreign_account"
	ipOutsideKnownPaths    = "ip_outside_known_paths"
	ipCrossRegion          = "ip_service_endpoint_cross_region"
	// ipLoopback: a loopback client is a pooler on the target itself (PostgreSQL's
	// built-in PgBouncer), which hides the real caller.
	ipLoopback = "ip_loopback"
)

// callerTarget is what differs per service in resolving its callers.
type callerTarget struct {
	prefix string // near-miss reasons, evidence and log keys: <prefix>_ip_public, <prefix>_account
	// Lowercased service-endpoint names: global ones reach the service in any
	// region, regional ones only in the target's own region.
	globalEndpoints   []string
	regionalEndpoints []string
	// loopbackIsPooler: a loopback client is a connection pooler on the target
	// itself (PostgreSQL's built-in PgBouncer), reported as ip_loopback. Other
	// services keep treating loopback like any non-VNet address.
	loopbackIsPooler bool
}

// reachSpec is one target's network settings, read by its source from the
// target node's own keys.
type reachSpec struct {
	filterOn           bool // service endpoints reach it only from allowedSubnetIDs
	allowedSubnetIDs   []string
	privateEndpointIDs []string
	publicDisabled     bool   // public network access off: private endpoints only
	region             string // normalised (core.NormalizeRegion)
	// incomplete: the target's network settings couldn't be read in full (SQL:
	// the server's VNet rules listing failed). Reach is unknown, so nothing is
	// vetoed: a lone candidate gets an edge with an audit row, like an
	// unresolved private endpoint.
	incomplete bool
	// injectedSubnetIDs: subnets the target itself lives in (MySQL private
	// access). Their VNets and peers reach it (delegated_vnet); a caller in
	// another cloud account is accepted when the subnet's own account is
	// it, the hub/spoke shape. A subnet with no node in the build makes reach
	// incomplete.
	injectedSubnetIDs []string
	// privateLinkTargetID opts a service into finding its private endpoints
	// from the endpoint side: PE nodes whose private_link_target_ids name it.
	// For targets whose own meta doesn't list them (MySQL flexible).
	privateLinkTargetID string
	// noPathIsUnknown: the service has no service endpoints, so a private client
	// IP proves a private path exists. With none found in the build, reach is
	// incomplete (never a veto) rather than "nothing reaches it".
	noPathIsUnknown bool
}

type callerSubnet struct {
	node            *core.DbNode
	id              string
	vnetID          string
	region          string          // normalised
	endpoints       map[string]bool // lowercased service-endpoint names
	prefixes        []netip.Prefix
	sites           []*core.DbNode
	nicsByIP        map[netip.Addr][]*core.DbNode
	cloudAccountIDs map[string]bool
}

// callerIndex is built once per build from the tenant's nodes.
type callerIndex struct {
	subnets      []*callerSubnet
	subnetByID   map[string]*callerSubnet
	nodeByID     map[string]*core.DbNode // lowercased resource id → node
	vnetPeers    map[string][]string
	vnetPrefixes []netip.Prefix
	peByTarget   map[string][]string // lowercased target id → ids of PEs approved for it
}

// callerResolution is the outcome for one (target, client IP).
type callerResolution struct {
	caller     *core.DbNode
	reach      string
	reason     string // ip_*: set whenever there is no edge, and for audit rows on an edge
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

func newCallerIndex(nodes []*core.DbNode) *callerIndex {
	idx := &callerIndex{
		subnetByID: make(map[string]*callerSubnet),
		nodeByID:   make(map[string]*core.DbNode),
		vnetPeers:  make(map[string][]string),
		peByTarget: make(map[string][]string),
	}
	for _, n := range nodes {
		if !azureNode(n) {
			continue
		}
		if id := lowerResourceID(n); id != "" {
			idx.nodeByID[id] = n
		}
		switch n.NodeType {
		case core.NodeTypeSubnet:
			id := lowerResourceID(n)
			if id == "" {
				continue
			}
			sn := &callerSubnet{
				node:            n,
				id:              id,
				vnetID:          strings.ToLower(stringProp(n, "vnet_id")),
				region:          core.NormalizeRegion(stringProp(n, "region")),
				endpoints:       make(map[string]bool),
				nicsByIP:        make(map[netip.Addr][]*core.DbNode),
				cloudAccountIDs: map[string]bool{n.CloudAccountID: true},
			}
			blocks := stringSliceProp(n, "cidr_blocks")
			if len(blocks) == 0 {
				blocks = []string{stringProp(n, "cidr_block")}
			}
			sn.prefixes = parsePrefixes(blocks)
			for _, svc := range stringSliceProp(n, "service_endpoints") {
				sn.endpoints[strings.ToLower(svc)] = true
			}
			if sn.vnetID == "" {
				if i := strings.Index(id, "/subnets/"); i > 0 {
					sn.vnetID = id[:i]
				}
			}
			idx.subnets = append(idx.subnets, sn)
			idx.subnetByID[id] = sn
		case core.NodeTypePrivateEndpoint:
			id := lowerResourceID(n)
			for _, target := range stringSliceProp(n, "private_link_target_ids") {
				lowerTarget := strings.ToLower(target)
				idx.peByTarget[lowerTarget] = append(idx.peByTarget[lowerTarget], id)
			}
		case core.NodeTypeVPC:
			id := lowerResourceID(n)
			for _, peer := range stringSliceProp(n, "peered_vnet_ids") {
				idx.vnetPeers[id] = append(idx.vnetPeers[id], strings.ToLower(peer))
			}
			idx.vnetPrefixes = append(idx.vnetPrefixes, parsePrefixes(stringSliceProp(n, "cidr_blocks"))...)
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
func (idx *callerIndex) inKnownRange(addr netip.Addr) bool {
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

// callerReach is the reachable set of one target.
type callerReach struct {
	target         callerTarget
	mode           string
	filterOn       bool
	publicDisabled bool
	region         string
	allowed        map[string]bool
	peVNets        map[string]bool // endpoint VNets and their peers
	peAccounts     map[string]bool
	unresolvedPEs  int
	// The target's own VNets (injectedSubnetIDs) and their peers, and the cloud
	// accounts whose callers they admit across accounts.
	privateVNets           map[string]bool
	privateAccounts        map[string]bool
	unresolvedPrivateVNets int
}

func (idx *callerIndex) reachFor(target callerTarget, spec reachSpec) callerReach {
	r := callerReach{
		target:          target,
		mode:            reachModeServiceEndpoint,
		filterOn:        spec.filterOn,
		publicDisabled:  spec.publicDisabled,
		region:          spec.region,
		allowed:         make(map[string]bool),
		peVNets:         make(map[string]bool),
		peAccounts:      make(map[string]bool),
		privateVNets:    make(map[string]bool),
		privateAccounts: make(map[string]bool),
	}
	for _, id := range spec.allowedSubnetIDs {
		r.allowed[strings.ToLower(id)] = true
	}
	for _, id := range spec.injectedSubnetIDs {
		sn := idx.subnetByID[strings.ToLower(id)]
		if sn == nil || sn.vnetID == "" {
			r.unresolvedPrivateVNets++
			continue
		}
		r.privateVNets[sn.vnetID] = true
		for _, peer := range idx.vnetPeers[sn.vnetID] {
			r.privateVNets[peer] = true
		}
		for account := range sn.cloudAccountIDs {
			r.privateAccounts[account] = true
		}
	}
	peIDs := spec.privateEndpointIDs
	if spec.privateLinkTargetID != "" {
		peIDs = mergeIDs(peIDs, idx.peByTarget[strings.ToLower(spec.privateLinkTargetID)])
	}
	if len(peIDs) == 0 {
		if len(r.privateVNets) > 0 {
			r.mode = reachModePrivateAccess
		}
		noPath := spec.noPathIsUnknown && len(r.privateVNets) == 0
		if spec.incomplete || r.unresolvedPrivateVNets > 0 || noPath {
			r.mode = reachModeIncomplete
		}
		return r
	}
	r.mode = reachModePrivateEndpoint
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
	if r.unresolvedPEs > 0 || r.unresolvedPrivateVNets > 0 || spec.incomplete {
		r.mode = reachModeIncomplete
	}
	return r
}

// mergeIDs appends the ids of b not already in a (case-insensitive).
func mergeIDs(a, b []string) []string {
	seen := make(map[string]bool, len(a))
	out := make([]string, 0, len(a)+len(b))
	for _, id := range a {
		seen[strings.ToLower(id)] = true
		out = append(out, id)
	}
	for _, id := range b {
		lowerID := strings.ToLower(id)
		if !seen[lowerID] {
			seen[lowerID] = true
			out = append(out, id)
		}
	}
	return out
}

// serviceEndpoint says whether a subnet's service endpoints reach the target:
// reaches for a global one, or a regional one in the target's region;
// otherRegion for a regional one in another region, or where either region is
// unknown.
func (r callerReach) serviceEndpoint(sn *callerSubnet) (reaches, otherRegion bool) {
	for _, name := range r.target.globalEndpoints {
		if sn.endpoints[name] {
			return true, false
		}
	}
	for _, name := range r.target.regionalEndpoints {
		if !sn.endpoints[name] {
			continue
		}
		if r.region != "" && sn.region == r.region {
			return true, false
		}
		otherRegion = true
	}
	return false, otherRegion
}

// subnetReach says whether a subnet is in the target's reachable set, and how.
func (r callerReach) subnetReach(sn *callerSubnet) string {
	if !r.publicDisabled {
		if r.filterOn && r.allowed[sn.id] {
			return reachAllowedSubnet
		}
		if reaches, _ := r.serviceEndpoint(sn); !r.filterOn && reaches {
			return reachServiceEndpointSubnet
		}
	}
	if r.peVNets[sn.vnetID] {
		return reachPrivateEndpointVNet
	}
	if r.privateVNets[sn.vnetID] {
		return reachDelegatedVNet
	}
	return ""
}

// crossRegion reports a subnet whose regional service endpoint may reach the
// target only through the region pair.
func (r callerReach) crossRegion(sn *callerSubnet) bool {
	if r.publicDisabled || r.filterOn {
		return false
	}
	_, other := r.serviceEndpoint(sn)
	return other
}

// subnetCallers returns the callers a subnet offers for ip: the VMs (else
// NICs) holding it exactly, otherwise every site integrated with the subnet.
func (idx *callerIndex) subnetCallers(sn *callerSubnet, addr netip.Addr) []*core.DbNode {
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

func (idx *callerIndex) subnetsContaining(addr netip.Addr) []*callerSubnet {
	var out []*callerSubnet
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

// resolve decides the caller for one client IP of one target.
func (idx *callerIndex) resolve(target *core.DbNode, reach callerReach, ip string) callerResolution {
	res := callerResolution{reachMode: reach.mode}
	addr, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil {
		res.reason = ipUnresolved
		return res
	}
	addr = addr.Unmap()
	if reach.target.loopbackIsPooler && addr.IsLoopback() {
		res.reason = ipLoopback
		return res
	}
	if !idx.inKnownRange(addr) {
		if addr.IsPrivate() || cgnatPrefix.Contains(addr) {
			res.reason = ipUnresolved
		} else {
			res.reason = ipPublic
		}
		return res
	}

	var inR, crossR, outR []*callerSubnet
	reachOf := make(map[*callerSubnet]string)
	for _, sn := range idx.subnetsContaining(addr) {
		switch how := reach.subnetReach(sn); {
		case how != "":
			inR = append(inR, sn)
			reachOf[sn] = how
		case reach.crossRegion(sn):
			crossR = append(crossR, sn)
		default:
			outR = append(outR, sn)
		}
	}

	switch {
	case len(inR) > 1:
		res.reason = ipAmbiguous
		for _, sn := range inR {
			res.candidates = append(res.candidates, idx.subnetCallers(sn, addr)...)
		}
		return res
	case len(inR) == 1:
		return idx.singleSubnet(target, reach, inR[0], reachOf[inR[0]], addr, res)
	}

	// A regional service endpoint in another region: the only subnet holding
	// the IP gives an edge, with an audit row. Considered before the veto below,
	// which would otherwise reject it.
	if len(crossR) == 1 && len(outR) == 0 {
		res = idx.singleSubnet(target, reach, crossR[0], reachServiceEndpointCrossRegion, addr, res)
		if res.caller != nil {
			res.reason = ipCrossRegion
		}
		return res
	}
	outR = append(outR, crossR...)

	// Nothing reachable contains the IP.
	if reach.mode == reachModeServiceEndpoint {
		for _, sn := range outR {
			res.candidates = append(res.candidates, idx.subnetCallers(sn, addr)...)
		}
		if len(res.candidates) > 0 {
			res.reason = ipUnreachableCandidate
		} else {
			res.reason = ipUnresolved
		}
		return res
	}
	if len(outR) != 1 {
		res.reason = ipAmbiguous
		if len(outR) == 0 {
			res.reason = ipUnresolved
		}
		for _, sn := range outR {
			res.candidates = append(res.candidates, idx.subnetCallers(sn, addr)...)
		}
		return res
	}
	res = idx.singleSubnet(target, reach, outR[0], reachOutsideKnownPaths, addr, res)
	if res.caller != nil {
		res.reason = ipOutsideKnownPaths
	}
	return res
}

// singleSubnet turns the one subnet that holds ip into a caller, applying the
// one-caller and account-binding rules.
func (idx *callerIndex) singleSubnet(target *core.DbNode, reach callerReach, sn *callerSubnet, how string, addr netip.Addr, res callerResolution) callerResolution {
	callers := idx.subnetCallers(sn, addr)
	res.candidates = callers
	if len(callers) != 1 {
		res.reason = ipAmbiguous
		if len(callers) == 0 {
			res.reason = ipUnresolved
		}
		return res
	}
	caller := callers[0]
	// Cross-account callers need explicit evidence: a VNet rule naming the
	// subnet, or a resolved private endpoint VNet. A service endpoint alone says
	// "can reach some account of this service", not this one.
	if caller.CloudAccountID != target.CloudAccountID {
		explicit := how == reachAllowedSubnet ||
			(how == reachPrivateEndpointVNet && reach.peAccounts[caller.CloudAccountID]) ||
			(how == reachDelegatedVNet && reach.privateAccounts[caller.CloudAccountID])
		if how == reachOutsideKnownPaths {
			// A lone caller outside every known path is accepted across accounts
			// only from an account that owns one of the target's private paths:
			// a resolved endpoint's, or the subnet the target lives in.
			explicit = reach.peAccounts[caller.CloudAccountID] || reach.privateAccounts[caller.CloudAccountID]
		}
		if !explicit {
			res.reason = ipForeignAccount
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

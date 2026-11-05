package flow_sources

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"nudgebee/services/cloud"
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/security"
)

// Azure VNet flow logs → CALLS / CONNECTION_REJECTED edges (edges mode).
//
// Read from Traffic Analytics (NTANetAnalytics) — one query per Log Analytics
// workspace the account's VNet flow logs report to, filtered to those flow logs,
// so other accounts and subscriptions sharing the workspace are excluded.
//
// Traffic Analytics keeps one row per NIC sighting: a flow between two VMs is
// seen Outbound at the sender's NIC and Inbound at the receiver's, often in two
// flow logs (peered VNets) or two workspaces. The query therefore returns one
// row per connection tuple with both sightings as columns (max per direction, so
// two flow logs covering the same NIC are not double-counted), and the decision
// is made here, across every workspace: the Inbound sighting decides when there
// is one, because the destination NSG's verdict is final. Otherwise a flow the
// destination denies would become both a CALLS and a CONNECTION_REJECTED edge.
// When the build did not read everything (a failed query, the time budget, a
// partial flow-log listing, a cut denied quota), a missing Inbound sighting may
// be a deny we did not read, so allowed flows without one are dropped.
//
// An account can span subscriptions whose VNets reuse the same addresses, so a
// tuple also carries the VMs Traffic Analytics names for each end: rows naming
// different VMs stay separate connections, and an address more than one machine
// claims is placed only through its row's VM name, never by guessing.
//
// Design and review history: #43098.

const (
	// azureFlowQueryChunk bounds the flow logs per query, so a hub workspace is
	// read in several bounded calls rather than one.
	azureFlowQueryChunk = 50
	// azureFlowQuota is the per-class row quota: denied and allowed tuples are
	// capped separately so neither class can crowd out the other.
	azureFlowQuota = 2500
	// The window trails now by azureFlowWindowLag because Traffic Analytics
	// processes flows 5–25 min after they happen (measured on the test bed).
	azureFlowWindowLag = 30 * time.Minute

	reasonVNetIPNICOnly   = "vnet_ip_nic_only"
	reasonVNetIPAmbiguous = "vnet_ip_ambiguous"

	azureVMProviderType = "microsoft.compute/virtualmachines"
	azureLBProviderType = "microsoft.network/loadbalancers"
)

var azureFlowLogShortIDRegex = regexp.MustCompile(`^[0-9a-f-]{36}/[a-z0-9._()-]{1,90}/[a-z0-9._-]{1,80}/[a-z0-9._-]{1,80}$`)

// azureFlowLogShortID turns a flow log's ARM id into the form Traffic Analytics
// stores in FlowLogResourceId: <subscription>/<watcher-rg>/<watcher>/<flow-log>,
// lower-cased. "" when the id is not a flow log.
func azureFlowLogShortID(armID string) string {
	id := strings.ToLower(armID)
	sub := armIDSegment(id, "subscriptions")
	rg := armIDSegment(id, "resourcegroups")
	watcher := armIDSegment(id, "networkwatchers")
	flowLog := armIDSegment(id, "flowlogs")
	if sub == "" || rg == "" || watcher == "" || flowLog == "" {
		return ""
	}
	short := sub + "/" + rg + "/" + watcher + "/" + flowLog
	if !azureFlowLogShortIDRegex.MatchString(short) {
		return ""
	}
	return short
}

// armIDSegment returns the value after key in a lower-cased ARM id, or "".
func armIDSegment(id, key string) string {
	parts := strings.Split(id, "/")
	for i := 0; i+1 < len(parts); i++ {
		if parts[i] == key {
			return parts[i+1]
		}
	}
	return ""
}

// buildAzureFlowTupleKQL builds the per-workspace query for a chunk of flow-log
// short ids (already validated by azureFlowLogShortID).
func buildAzureFlowTupleKQL(shortIDs []string, start, end time.Time, quota int) string {
	quoted := make([]string, len(shortIDs))
	for i, id := range shortIDs {
		quoted[i] = "'" + id + "'"
	}
	// One flow log covers one VNet, so within it an address names one machine;
	// the second stage keeps the VM names in its key so the same addresses in
	// two VNets stay two rows.
	vmHints := `SrcVm = take_anyif(SrcVm, isnotempty(SrcVm)), DestVm = take_anyif(DestVm, isnotempty(DestVm)),
    SrcSub = take_anyif(SrcSub, isnotempty(SrcSub)), DestSub = take_anyif(DestSub, isnotempty(DestSub)),`
	targetHints := `DestLB = take_anyif(DestLB, isnotempty(DestLB)), DestPL = take_anyif(DestPL, isnotempty(DestPL))`
	return fmt.Sprintf(`let tuples = NTANetAnalytics
| where SubType == 'FlowLog' and TimeGenerated >= datetime(%s) and TimeGenerated < datetime(%s)
| where FlowLogResourceId in~ (%s)
| where ipv4_is_private(SrcIp) and ipv4_is_private(DestIp)
| extend Flows = AllowedInFlows + AllowedOutFlows + DeniedInFlows + DeniedOutFlows,
    Bytes = BytesSrcToDest + BytesDestToSrc, Packets = PacketsSrcToDest + PacketsDestToSrc,
    Denied = FlowStatus == 'Denied', SrcSub = SrcSubscription, DestSub = DestSubscription,
    DestLB = DestLoadBalancer, DestPL = PrivateLinkResourceId
| summarize Allowed = sumif(Flows, not(Denied)), DeniedN = sumif(Flows, Denied), Bytes = sum(Bytes), Packets = sum(Packets),
    %s %s
  by SrcIp, DestIp, DestPort, L4Protocol, FlowLog = tolower(FlowLogResourceId), IsIn = FlowDirection == 'Inbound'
| summarize InAllowed = max(iff(IsIn, Allowed, 0)), InDenied = max(iff(IsIn, DeniedN, 0)),
    OutAllowed = max(iff(IsIn, 0, Allowed)), OutDenied = max(iff(IsIn, 0, DeniedN)),
    InBytes = max(iff(IsIn, Bytes, 0)), OutBytes = max(iff(IsIn, 0, Bytes)),
    InPackets = max(iff(IsIn, Packets, 0)), OutPackets = max(iff(IsIn, 0, Packets)),
    InFlowLog = take_anyif(FlowLog, IsIn), OutFlowLog = take_anyif(FlowLog, not(IsIn)),
    %s
  by SrcIp, DestIp, DestPort, L4Protocol, SrcSub, SrcVm, DestSub, DestVm
| extend HasDenied = toint(InDenied + OutDenied > 0), Rank = max_of(InBytes, OutBytes);
union (tuples | where HasDenied == 1 | top %d by Rank), (tuples | where HasDenied == 0 | top %d by Rank)`,
		start.UTC().Format(time.RFC3339), end.UTC().Format(time.RFC3339),
		strings.Join(quoted, ", "), vmHints, targetHints, targetHints, quota, quota)
}

// azureFlowTupleKey is a connection's addresses, as Traffic Analytics keys it.
type azureFlowTupleKey struct {
	SrcIP    string
	DstIP    string
	DstPort  int
	Protocol string
}

// azureFlowTuple is one connection with both NIC sightings as counters, and the
// VMs (<rg>/<vm> in a subscription) Traffic Analytics names for each end.
type azureFlowTuple struct {
	azureFlowTupleKey
	InAllowed, InDenied, OutAllowed, OutDenied int64
	InBytes, OutBytes, InPackets, OutPackets   int64
	InFlowLog, OutFlowLog                      string
	SrcVm, DestVm, SrcSub, DestSub             string
	DestLB, DestPL                             string
	HasDenied                                  bool
	// Uncertain: these addresses carry more than one connection (they are
	// reused in another VNet), so a missing Inbound sighting proves nothing.
	Uncertain bool
}

// azureVMHint is the VM Traffic Analytics names for one end of a flow; zero
// when it names none.
type azureVMHint struct{ Sub, VM string }

func (t azureFlowTuple) srcHint() azureVMHint {
	if t.SrcVm == "" {
		return azureVMHint{}
	}
	return azureVMHint{t.SrcSub, t.SrcVm}
}

func (t azureFlowTuple) dstHint() azureVMHint {
	if t.DestVm == "" {
		return azureVMHint{}
	}
	return azureVMHint{t.DestSub, t.DestVm}
}

func parseAzureFlowTuples(rows []cloud.LogMessage) []azureFlowTuple {
	out := make([]azureFlowTuple, 0, len(rows))
	for _, row := range rows {
		m := make(map[string]string, len(row.Labels))
		for _, l := range row.Labels {
			m[l.Label] = strings.TrimSpace(l.Value)
		}
		t := azureFlowTuple{
			azureFlowTupleKey: azureFlowTupleKey{
				SrcIP: m["SrcIp"], DstIP: m["DestIp"], DstPort: atoiSafe(m["DestPort"]), Protocol: strings.ToUpper(m["L4Protocol"]),
			},
			InAllowed: atoi64Safe(m["InAllowed"]), InDenied: atoi64Safe(m["InDenied"]),
			OutAllowed: atoi64Safe(m["OutAllowed"]), OutDenied: atoi64Safe(m["OutDenied"]),
			InBytes: atoi64Safe(m["InBytes"]), OutBytes: atoi64Safe(m["OutBytes"]),
			InPackets: atoi64Safe(m["InPackets"]), OutPackets: atoi64Safe(m["OutPackets"]),
			InFlowLog: strings.ToLower(m["InFlowLog"]), OutFlowLog: strings.ToLower(m["OutFlowLog"]),
			SrcVm: strings.ToLower(m["SrcVm"]), DestVm: strings.ToLower(m["DestVm"]),
			SrcSub: strings.ToLower(m["SrcSub"]), DestSub: strings.ToLower(m["DestSub"]),
			DestLB: strings.ToLower(m["DestLB"]), DestPL: strings.ToLower(m["DestPL"]),
			HasDenied: atoiSafe(m["HasDenied"]) > 0,
		}
		if t.SrcIP == "" || t.DstIP == "" {
			continue
		}
		out = append(out, t)
	}
	return out
}

// mergeAzureFlowTuples merges each connection's rows from every workspace and
// chunk: max per direction (each direction is one NIC's sighting), first
// non-empty hint. Rows of the same addresses that name different VMs are
// different connections (the addresses are reused in another VNet) and stay
// apart, all marked Uncertain. A row naming no VM fills in from the only VM
// named; when there are several it can't be placed and is dropped. Returns the
// rows dropped.
func mergeAzureFlowTuples(rows []azureFlowTuple) ([]azureFlowTuple, int) {
	byAddr := make(map[azureFlowTupleKey][]azureFlowTuple)
	order := make([]azureFlowTupleKey, 0)
	for _, r := range rows {
		if _, ok := byAddr[r.azureFlowTupleKey]; !ok {
			order = append(order, r.azureFlowTupleKey)
		}
		byAddr[r.azureFlowTupleKey] = append(byAddr[r.azureFlowTupleKey], r)
	}

	type conv struct{ src, dst azureVMHint }
	out := make([]azureFlowTuple, 0, len(order))
	dropped := 0
	for _, k := range order {
		group := byAddr[k]
		srcVMs, dstVMs := distinctHints(group, azureFlowTuple.srcHint), distinctHints(group, azureFlowTuple.dstHint)
		merged := make(map[conv]*azureFlowTuple)
		convs := make([]conv, 0, 1)
		uncertain := len(srcVMs) > 1 || len(dstVMs) > 1
		for _, r := range group {
			if !fillHint(&r.SrcSub, &r.SrcVm, srcVMs) || !fillHint(&r.DestSub, &r.DestVm, dstVMs) {
				dropped++
				continue
			}
			c := conv{r.srcHint(), r.dstHint()}
			if t, ok := merged[c]; ok {
				mergeAzureFlowTuple(t, r)
				continue
			}
			cp := r
			merged[c] = &cp
			convs = append(convs, c)
		}
		for _, c := range convs {
			t := merged[c]
			t.Uncertain = uncertain
			out = append(out, *t)
		}
	}
	return out, dropped
}

func distinctHints(rows []azureFlowTuple, hint func(azureFlowTuple) azureVMHint) []azureVMHint {
	var out []azureVMHint
	for _, r := range rows {
		if h := hint(r); h.VM != "" && !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

// fillHint gives a row that names no VM the only VM its addresses are seen
// with; false when several are, so the row can't be placed.
func fillHint(sub, vm *string, hints []azureVMHint) bool {
	if *vm != "" || len(hints) == 0 {
		return true
	}
	if len(hints) > 1 {
		return false
	}
	*sub, *vm = hints[0].Sub, hints[0].VM
	return true
}

// mergeAzureFlowTuple folds r into t: max per direction, first non-empty hint.
func mergeAzureFlowTuple(t *azureFlowTuple, r azureFlowTuple) {
	maxI := func(a *int64, b int64) {
		if b > *a {
			*a = b
		}
	}
	first := func(a *string, b string) {
		if *a == "" {
			*a = b
		}
	}
	maxI(&t.InAllowed, r.InAllowed)
	maxI(&t.InDenied, r.InDenied)
	maxI(&t.OutAllowed, r.OutAllowed)
	maxI(&t.OutDenied, r.OutDenied)
	maxI(&t.InBytes, r.InBytes)
	maxI(&t.OutBytes, r.OutBytes)
	maxI(&t.InPackets, r.InPackets)
	maxI(&t.OutPackets, r.OutPackets)
	first(&t.InFlowLog, r.InFlowLog)
	first(&t.OutFlowLog, r.OutFlowLog)
	first(&t.SrcSub, r.SrcSub)
	first(&t.DestSub, r.DestSub)
	first(&t.DestLB, r.DestLB)
	first(&t.DestPL, r.DestPL)
	t.HasDenied = t.HasDenied || r.HasDenied
}

func azureProtocolNumber(p string) int {
	switch strings.ToUpper(p) {
	case "TCP", "T":
		return 6
	case "UDP", "U":
		return 17
	case "ICMP":
		return 1
	}
	return 0
}

// decideAzureFlowConns turns merged tuples into flowConns. The Inbound sighting
// decides when it exists; scopeFor maps the deciding flow log to its VNet, and
// place (nil for none) sets the endpoints a tuple's own row identifies.
//
// Without an Inbound sighting the sender's Outbound one decides. That is only
// safe when everything was read: with incomplete set (or an Uncertain tuple),
// the missing sighting may be a destination deny we did not read, so those
// allowed flows are dropped rather than become CALLS. Returns the number dropped.
func decideAzureFlowConns(tuples []azureFlowTuple, scopeFor func(flowLogShortID string) string, incomplete bool, place func(azureFlowTuple, *flowConn)) ([]flowConn, int) {
	conns := make([]flowConn, 0, len(tuples))
	dropped := 0
	for _, t := range tuples {
		inbound := t.InAllowed+t.InDenied > 0
		allowed, denied, bytes, packets, flowLog := t.OutAllowed, t.OutDenied, t.OutBytes, t.OutPackets, t.OutFlowLog
		if inbound {
			allowed, denied, bytes, packets, flowLog = t.InAllowed, t.InDenied, t.InBytes, t.InPackets, t.InFlowLog
		}
		if allowed > 0 && !inbound && (incomplete || t.Uncertain) {
			dropped++
			allowed = 0
		}
		base := flowConn{SrcIP: t.SrcIP, DstIP: t.DstIP, DstPort: t.DstPort, Protocol: azureProtocolNumber(t.Protocol), Scope: scopeFor(flowLog)}
		if place != nil {
			place(t, &base)
		}
		if allowed > 0 {
			c := base
			c.Action, c.Connections, c.Bytes, c.Packets = "ACCEPT", allowed, bytes, packets
			conns = append(conns, c)
		}
		if denied > 0 {
			c := base
			c.Action, c.Connections = "REJECT", denied
			if allowed == 0 {
				c.Bytes, c.Packets = bytes, packets
			}
			conns = append(conns, c)
		}
	}
	return conns, dropped
}

// azureVNetScope returns the VNet a flow log's target lives in: the VNet itself,
// a subnet's parent VNet, or a NIC's vnet_id. "" when unknown.
func azureVNetScope(targetResourceID string, byResourceID map[string]*core.DbNode) string {
	id := strings.ToLower(targetResourceID)
	if i := strings.Index(id, "/subnets/"); i > 0 {
		id = id[:i]
	}
	if strings.Contains(id, "/virtualnetworks/") {
		return id
	}
	if strings.Contains(id, "/networkinterfaces/") {
		if n := byResourceID[id]; n != nil {
			return strings.ToLower(stringProp(n, "vnet_id"))
		}
	}
	return ""
}

// azureARMID builds a lower-cased ARM id from Traffic Analytics' "<rg>/<name>"
// form plus a subscription; "" when either part is missing.
func azureARMID(subscription, rgSlashName, providerType string) string {
	rg, name, ok := strings.Cut(strings.ToLower(rgSlashName), "/")
	if !ok || rg == "" || name == "" || subscription == "" {
		return ""
	}
	return "/subscriptions/" + strings.ToLower(subscription) + "/resourcegroups/" + rg + "/providers/" + providerType + "/" + name
}

// azureNodesByResourceID indexes nodes of the member accounts by lower-cased resource_id.
func azureNodesByResourceID(nodes []*core.DbNode, members map[string]bool) map[string]*core.DbNode {
	out := make(map[string]*core.DbNode)
	for _, n := range nodes {
		if n == nil || !members[n.CloudAccountID] {
			continue
		}
		if id := strings.ToLower(stringProp(n, "resource_id")); id != "" {
			out[id] = n
		}
	}
	return out
}

// azureResolution is the Azure-specific part of IP resolution, applied around
// the shared IP index.
type azureResolution struct {
	ipIndex map[string]*core.DbNode
	byID    map[string]*core.DbNode
	reasons map[string]string
	// k8s is what the K8s lookups placed; a row's VM name yields to it.
	k8s map[string]flowIPResolution
}

// resolveAzureFlowIPs builds the IP index for Azure flows: addresses of the
// Azure account's machines and load-balancer frontends, with a NIC counted as
// its VM. An address left out of the index is placed per flow by place, or
// reported with a reason: vnet_ip_nic_only (a NIC with no VM), vnet_ip_ambiguous
// (more than one of the account's machines claims it, or a flow names another
// VM than the one indexed — the address is reused in another VNet). Nodes of
// the linked K8s accounts fill the addresses no Azure machine claims, as the
// shared index ranks them: a node's IP is also every host-network pod's, so
// those are not a collision.
func resolveAzureFlowIPs(tuples []azureFlowTuple, nodes []*core.DbNode, accountID string, members map[string]bool) azureResolution {
	byID := azureNodesByResourceID(nodes, members)
	// The highest-ranked machines of the Azure account claiming each address.
	claims := make(map[string][]*core.DbNode)
	claim := func(ip string, n *core.DbNode) {
		ip = strings.TrimSpace(ip)
		if ip == "" {
			return
		}
		if n.NodeType == core.NodeTypeNetworkInterface {
			if vm := byID[strings.ToLower(stringProp(n, "attached_vm_id"))]; vm != nil {
				n = vm
			}
		}
		cur := claims[ip]
		switch {
		case len(cur) == 0 || ipNodeRank(n.NodeType) > ipNodeRank(cur[0].NodeType):
			claims[ip] = []*core.DbNode{n}
		case ipNodeRank(n.NodeType) == ipNodeRank(cur[0].NodeType) &&
			!slices.ContainsFunc(cur, func(c *core.DbNode) bool { return c.ID == n.ID }):
			claims[ip] = append(cur, n)
		}
	}
	for _, n := range nodes {
		if n == nil || n.Properties == nil || n.CloudAccountID != accountID {
			continue
		}
		for _, ip := range nodePrivateIPs(n) {
			claim(ip, n)
		}
		if n.NodeType == core.NodeTypeLoadBalancer {
			for _, ip := range stringList(n.Properties["frontend_ip_addresses"]) {
				claim(ip, n)
			}
		}
	}

	idx := make(map[string]*core.DbNode, len(claims))
	reasons := make(map[string]string)
	for ip, c := range claims {
		switch {
		case len(c) > 1:
			reasons[ip] = reasonVNetIPAmbiguous
		case c[0].NodeType == core.NodeTypeNetworkInterface:
			reasons[ip] = reasonVNetIPNICOnly
		default:
			idx[ip] = c[0]
		}
	}
	// A row contradicts the indexed VM when it names another VM the graph
	// holds, or a VM in another subscription. A name the graph doesn't know
	// (a scale-set instance, say) is no evidence either way.
	for _, t := range tuples {
		for _, end := range [][3]string{{t.SrcIP, t.SrcSub, t.SrcVm}, {t.DstIP, t.DestSub, t.DestVm}} {
			n := idx[end[0]]
			vmID := azureARMID(end[1], end[2], azureVMProviderType)
			if n == nil || vmID == "" || n.NodeType != core.NodeTypeComputeInstance {
				continue
			}
			named := byID[vmID]
			otherSub := armIDSegment(strings.ToLower(stringProp(n, "resource_id")), "subscriptions") != end[1]
			if (named != nil && named != n) || otherSub {
				delete(idx, end[0])
				reasons[end[0]] = reasonVNetIPAmbiguous
			}
		}
	}

	others := make(map[string]bool, len(members))
	for m := range members {
		others[m] = m != accountID
	}
	for ip, n := range buildPrivateIPIndex(nodes, others) {
		c := claims[ip]
		if len(c) == 0 || (len(c) == 1 && c[0].NodeType == core.NodeTypeNetworkInterface && ipNodeRank(n.NodeType) > ipNodeRank(c[0].NodeType)) {
			idx[ip] = n
			delete(reasons, ip)
		}
	}
	return azureResolution{ipIndex: idx, byID: byID, reasons: reasons}
}

// place sets, for one tuple's flows, the endpoints its own row identifies where
// the index has no node for the address: the destination's private-link target
// or load balancer, else (when the K8s lookups placed nothing) the VM Traffic
// Analytics names. Per flow, so neither a load balancer nor a VM name ever
// moves the address's other flows.
func (r azureResolution) place(t azureFlowTuple, c *flowConn) {
	if r.ipIndex[c.SrcIP] == nil && r.k8s[c.SrcIP].node == nil {
		if n := r.byID[azureARMID(t.SrcSub, t.SrcVm, azureVMProviderType)]; n != nil {
			c.SrcNode, c.SrcRes = n, "ta-vm-name"
		}
	}
	if r.ipIndex[c.DstIP] != nil {
		return
	}
	if n := r.byID[t.DestPL]; n != nil {
		c.DstNode, c.DstRes = n, "ta-private-link"
	} else if n := r.byID[azureARMID(t.DestSub, t.DestLB, azureLBProviderType)]; n != nil {
		c.DstNode, c.DstRes = n, "ta-load-balancer"
	} else if n := r.byID[azureARMID(t.DestSub, t.DestVm, azureVMProviderType)]; n != nil && r.k8s[c.DstIP].node == nil {
		c.DstNode, c.DstRes = n, "ta-vm-name"
	}
}

func stringList(v any) []string {
	switch arr := v.(type) {
	case []string:
		return arr
	case []any:
		out := make([]string, 0, len(arr))
		for _, e := range arr {
			if s, ok := e.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func azureVNetFlowEdgeOptions(res azureResolution) flowEdgeOptions {
	return flowEdgeOptions{
		sourceName:            azureVNetFlowSourceName,
		discoveredFrom:        "azure_vnet_flow_logs",
		unresolvedDescription: "Azure flow-log address matched no VM, load balancer, private-link target or AKS node in the graph",
		// Traffic Analytics rows are already oriented initiator → responder, and
		// Windows RPC (49152–65535) is most Active Directory traffic.
		dropEphemeralDstPorts: false,
		scopeProps: func(scope string) map[string]any {
			if strings.Contains(scope, "/virtualnetworks/") {
				return map[string]any{"vnet_id": scope}
			}
			return map[string]any{"region": scope}
		},
		scopeName: func(scope string) string {
			// "<rg>/<vnet>" reads better on a node than the full ARM id, which
			// stays on the node as vnet_id.
			if rg, vnet := armIDSegment(scope, "resourcegroups"), armIDSegment(scope, "virtualnetworks"); rg != "" && vnet != "" {
				return rg + "/" + vnet
			}
			return scope
		},
		unresolvedReason: res.reasons,
	}
}

// azureFlowEdgeStats is what one account's edge build logs.
type azureFlowEdgeStats struct {
	FlowLogs          int
	Workspaces        int
	WorkspacesSkipped int
	Queries           int
	QueryFailures     int
	QueryTimeouts     int
	Rows              int
	TruncatedDenied   int
	TruncatedAllowed  int
	Tuples            int
	RowsUnplaced      int // rows of reused addresses naming no VM
	Incomplete        bool
	AcceptsDropped    int // allowed flows with no Inbound sighting, dropped on an incomplete read
	Conns             int
	Edges             int
	Unresolved        int
	BudgetExhausted   bool
}

// buildAccountEdges builds one Azure account's edges from Traffic Analytics.
func (s *AzureVNetFlowSource) buildAccountEdges(reqCtx *security.RequestContext, req *core.FlowSourceBuildRequest, accountID string) ([]*core.DbEdge, []*core.DbNode) {
	var st azureFlowEdgeStats
	deadline := s.now().Add(s.budget)
	withinBudget := func() bool {
		if s.now().After(deadline) {
			st.BudgetExhausted = true
			return false
		}
		return true
	}
	defer func() { s.logEdgeStats(req.TenantID, accountID, st) }()

	configs, ok, listingComplete := s.flowLogListing(reqCtx, req.TenantID, accountID, withinBudget)
	if !ok {
		return nil, nil
	}

	// Enabled VNet flow logs with Traffic Analytics, grouped by workspace.
	targetByShortID := make(map[string]string)
	byWorkspace := make(map[string][]string)
	for _, c := range configs {
		if !c.Enabled || !c.TAEnabled || c.TargetKind == "nsg" || c.TargetKind == "other" || c.WorkspaceResourceID == "" {
			continue
		}
		short := azureFlowLogShortID(c.ID)
		if short == "" {
			continue
		}
		targetByShortID[short] = c.TargetResourceID
		byWorkspace[c.WorkspaceResourceID] = append(byWorkspace[c.WorkspaceResourceID], short)
	}
	st.FlowLogs = len(targetByShortID)
	st.Workspaces = len(byWorkspace)
	if st.FlowLogs == 0 {
		return nil, nil
	}

	end := s.now().Add(-azureFlowWindowLag)
	start := end.Add(-defaultFlowTimeRange)

	workspaces := make([]string, 0, len(byWorkspace))
	for ws := range byWorkspace {
		workspaces = append(workspaces, ws)
	}
	sort.Strings(workspaces)

	rows := make([]azureFlowTuple, 0)
query:
	for wi, ws := range workspaces {
		ids := byWorkspace[ws]
		sort.Strings(ids)
		for i := 0; i < len(ids); i += azureFlowQueryChunk {
			if !withinBudget() {
				// Workspaces with nothing queried; one cut part-way through is
				// still read, just not fully (budget_exhausted says so).
				st.WorkspacesSkipped = len(workspaces) - wi
				if i > 0 {
					st.WorkspacesSkipped--
				}
				break query
			}
			chunk := ids[i:min(i+azureFlowQueryChunk, len(ids))]
			st.Queries++
			res, err := s.queryTA(reqCtx, accountID, ws, buildAzureFlowTupleKQL(chunk, start, end, azureFlowQuota), start, end, 2*azureFlowQuota)
			if err != nil {
				timeout := isTimeoutError(err)
				st.QueryFailures++
				if timeout {
					st.QueryTimeouts++
				}
				s.IncrementErrorCount()
				s.logger.Warn("azure vnet flow query failed",
					"cloud_account_id", accountID, "workspace", ws, "flow_logs", len(chunk), "timeout", timeout, "error", err)
				continue
			}
			parsed := parseAzureFlowTuples(res)
			denied := 0
			for _, t := range parsed {
				if t.HasDenied {
					denied++
				}
			}
			if denied >= azureFlowQuota {
				st.TruncatedDenied++
			}
			if len(parsed)-denied >= azureFlowQuota {
				st.TruncatedAllowed++
			}
			st.Rows += len(parsed)
			rows = append(rows, parsed...)
		}
	}

	tuples, unplaced := mergeAzureFlowTuples(rows)
	st.Tuples, st.RowsUnplaced = len(tuples), unplaced
	if len(tuples) == 0 {
		return nil, nil
	}
	// Anything not read may hold the destination's verdict on a flow.
	st.Incomplete = !listingComplete || st.QueryFailures > 0 || st.BudgetExhausted || st.WorkspacesSkipped > 0 || st.TruncatedDenied > 0

	members := map[string]bool{accountID: true}
	azureToK8s := invertK8sCloudAccountMapping(reqCtx, req.TenantID, "Azure")
	for _, k := range azureToK8s[accountID] {
		members[k] = true
	}
	res := resolveAzureFlowIPs(tuples, req.ExistingNodes, accountID, members)
	addrs := make([]flowConn, len(tuples))
	for i, t := range tuples {
		addrs[i] = flowConn{SrcIP: t.SrcIP, DstIP: t.DstIP}
	}
	k8sAccounts := azureToK8s[accountID]
	resolved, errs := resolveFlowIPsViaK8s(
		ipsMissingFromIndex(addrs, res.ipIndex), k8sAccounts, req.ExistingNodes,
		NewK8sNodeIPResolver(req.ExistingNodes), fetchK8sIPInfo(reqCtx), start, end)
	for _, err := range errs {
		if isAgentNotConnected(err) {
			s.logger.Debug("K8s IP resolution skipped for Azure flow logs", "cloud_account_id", accountID, "error", err)
		} else {
			s.logger.Warn("K8s IP resolution failed for Azure flow logs", "cloud_account_id", accountID, "error", err)
		}
	}

	res.k8s = resolved
	conns, dropped := decideAzureFlowConns(tuples, func(flowLog string) string {
		return azureVNetScope(targetByShortID[flowLog], res.byID)
	}, st.Incomplete, res.place)
	st.Conns, st.AcceptsDropped = len(conns), dropped

	opts := azureVNetFlowEdgeOptions(res)
	edges, nodes, unresolved, err := buildFlowLogEdges(s.BaseFlowSource, opts, conns, res.ipIndex, resolved, req.TenantID, accountID, start, end)
	if err != nil {
		s.IncrementErrorCount()
		s.logger.Warn("failed to build Azure flow edges", "cloud_account_id", accountID, "error", err)
		return nil, nil
	}
	st.Edges = len(edges)
	st.Unresolved = len(unresolved)
	recordFlowLogUnresolvedIPs(s.BaseFlowSource, opts, req.TenantID, accountID, unresolved, resolved, len(k8sAccounts) > 0, start, end)
	return edges, nodes
}

func (s *AzureVNetFlowSource) logEdgeStats(tenantID, accountID string, st azureFlowEdgeStats) {
	s.logger.Info("azure vnet flow edges",
		"source", s.GetName(),
		"tenant_id", tenantID,
		"cloud_account_id", accountID,
		"flow_logs", st.FlowLogs,
		"workspaces", st.Workspaces,
		"workspaces_skipped", st.WorkspacesSkipped,
		"queries", st.Queries,
		"query_failures", st.QueryFailures,
		"query_timeouts", st.QueryTimeouts,
		"rows", st.Rows,
		"truncated_denied", st.TruncatedDenied,
		"truncated_allowed", st.TruncatedAllowed,
		"tuples", st.Tuples,
		"rows_unplaced", st.RowsUnplaced,
		"incomplete", st.Incomplete,
		"accepts_dropped", st.AcceptsDropped,
		"conns", st.Conns,
		"edges", st.Edges,
		"unresolved", st.Unresolved,
		"budget_exhausted", st.BudgetExhausted)
}

func isTimeoutError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "timeout") || strings.Contains(msg, "deadline exceeded")
}

// queryAzureTrafficAnalytics runs one KQL query against a Log Analytics workspace
// through the cloud collector.
func queryAzureTrafficAnalytics(reqCtx *security.RequestContext, accountID, workspaceResourceID, kql string, start, end time.Time, limit int64) ([]cloud.LogMessage, error) {
	resp, err := cloud.QueryLogs(reqCtx, cloud.QueryLogsRequest{
		AccountId: accountID,
		Query: cloud.LogQuery{
			ResourceId:  workspaceResourceID,
			QueryString: kql,
			StartTime:   &start,
			EndTime:     &end,
			Limit:       &limit,
		},
	})
	if err != nil {
		return nil, err
	}
	return resp.Results, nil
}

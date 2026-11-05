package flow_sources

import (
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"nudgebee/services/cloud"
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/security"
)

const (
	testFlowLogARM   = "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/NetworkWatcherRG/providers/Microsoft.Network/networkWatchers/NetworkWatcher_eastus/flowLogs/vnet-ta"
	testFlowLogShort = "00000000-0000-0000-0000-00000000000a/networkwatcherrg/networkwatcher_eastus/vnet-ta"
	testVNetARM      = "/subscriptions/00000000-0000-0000-0000-00000000000a/resourcegroups/rg1/providers/microsoft.network/virtualnetworks/vnet-1"
	testVMARM1       = "/subscriptions/00000000-0000-0000-0000-00000000000a/resourcegroups/rg1/providers/microsoft.compute/virtualmachines/vm-1"
	testVMARM2       = "/subscriptions/00000000-0000-0000-0000-00000000000a/resourcegroups/rg1/providers/microsoft.compute/virtualmachines/vm-2"
)

func TestAzureFlowLogShortID(t *testing.T) {
	if got := azureFlowLogShortID(testFlowLogARM); got != testFlowLogShort {
		t.Errorf("short id = %q, want %q", got, testFlowLogShort)
	}
	for _, bad := range []string{"", testVNetARM, "/subscriptions/x/resourcegroups/r/providers/microsoft.network/networkwatchers/w/flowlogs/f'; drop"} {
		if got := azureFlowLogShortID(bad); got != "" {
			t.Errorf("azureFlowLogShortID(%q) = %q, want empty", bad, got)
		}
	}
}

func TestBuildAzureFlowTupleKQL(t *testing.T) {
	start := time.Date(2026, 11, 4, 9, 0, 0, 0, time.UTC)
	q := buildAzureFlowTupleKQL([]string{testFlowLogShort, "b/c/d/e"}, start, start.Add(time.Hour), 2500)
	for _, want := range []string{
		"FlowLogResourceId in~ ('" + testFlowLogShort + "', 'b/c/d/e')",
		"TimeGenerated >= datetime(2026-11-04T09:00:00Z) and TimeGenerated < datetime(2026-11-04T10:00:00Z)",     // half-open
		"InAllowed = max(iff(IsIn, Allowed, 0))",                                                                 // max per direction, not sum; 0 rather than null when one-sided
		"(tuples | where HasDenied == 1 | top 2500 by Rank), (tuples | where HasDenied == 0 | top 2500 by Rank)", // separate quotas
		"by SrcIp, DestIp, DestPort, L4Protocol, SrcSub, SrcVm, DestSub, DestVm",                                 // reused addresses stay apart
	} {
		if !strings.Contains(q, want) {
			t.Errorf("query missing %q\n%s", want, q)
		}
	}
}

func labels(kv map[string]string) cloud.LogMessage {
	m := cloud.LogMessage{}
	for k, v := range kv {
		m.Labels = append(m.Labels, cloud.LogLabel{Label: k, Value: v})
	}
	return m
}

func TestParseAzureFlowTuples(t *testing.T) {
	rows := parseAzureFlowTuples([]cloud.LogMessage{
		labels(map[string]string{"SrcIp": "10.0.0.5", "DestIp": "10.0.0.4", "DestPort": "80", "L4Protocol": "TCP",
			"InAllowed": "1594", "OutAllowed": "1593", "InFlowLog": strings.ToUpper(testFlowLogShort), "SrcVm": "RG1/vm-2", "HasDenied": "0"}),
		labels(map[string]string{"SrcIp": "", "DestIp": "10.0.0.4"}), // dropped
	})
	if len(rows) != 1 {
		t.Fatalf("rows = %d, want 1", len(rows))
	}
	r := rows[0]
	if r.InAllowed != 1594 || r.OutAllowed != 1593 || r.DstPort != 80 || r.Protocol != "TCP" || r.InFlowLog != testFlowLogShort || r.SrcVm != "rg1/vm-2" {
		t.Errorf("parsed row = %+v", r)
	}
}

func tuple(src, dst string, port int) azureFlowTuple {
	return azureFlowTuple{azureFlowTupleKey: azureFlowTupleKey{SrcIP: src, DstIP: dst, DstPort: port, Protocol: "TCP"}}
}

func TestDecideAzureFlowConns(t *testing.T) {
	scope := func(fl string) string { return "scope:" + fl }

	// The sender allowed it, the destination NSG denied it: one REJECT, no CALLS.
	denied := tuple("10.0.0.5", "10.0.0.4", 22)
	denied.OutAllowed, denied.InDenied, denied.InFlowLog, denied.OutFlowLog = 40, 40, "b", "a"
	// Both allowed: one ACCEPT, counted once (Inbound), not doubled.
	allowed := tuple("10.0.0.5", "10.0.0.4", 80)
	allowed.OutAllowed, allowed.InAllowed, allowed.InBytes, allowed.OutBytes, allowed.InFlowLog = 1593, 1594, 900, 950, "b"
	// Only the sender's NIC is logged: Outbound decides.
	outOnly := tuple("10.0.0.5", "10.1.0.9", 443)
	outOnly.OutAllowed, outOnly.OutFlowLog = 7, "a"

	conns, dropped := decideAzureFlowConns([]azureFlowTuple{denied, allowed, outOnly}, scope, false, nil)
	if len(conns) != 3 || dropped != 0 {
		t.Fatalf("conns = %+v (dropped %d), want 3", conns, dropped)
	}
	if c := conns[0]; c.Action != "REJECT" || c.Connections != 40 || c.Scope != "scope:b" {
		t.Errorf("denied tuple → %+v, want one REJECT of 40 scoped to the destination flow log", c)
	}
	if c := conns[1]; c.Action != "ACCEPT" || c.Connections != 1594 || c.Bytes != 900 || c.Protocol != 6 {
		t.Errorf("allowed tuple → %+v, want ACCEPT 1594 with the Inbound bytes", c)
	}
	if c := conns[2]; c.Action != "ACCEPT" || c.Connections != 7 || c.Scope != "scope:a" {
		t.Errorf("outbound-only tuple → %+v", c)
	}

	// After an incomplete read the missing Inbound sighting may be an unread
	// deny: the Outbound-only ACCEPT is dropped, the decided tuples are kept.
	conns, dropped = decideAzureFlowConns([]azureFlowTuple{denied, allowed, outOnly}, scope, true, nil)
	if len(conns) != 2 || dropped != 1 || conns[0].Action != "REJECT" || conns[1].Connections != 1594 {
		t.Errorf("incomplete read → %+v (dropped %d), want the REJECT and the Inbound ACCEPT only", conns, dropped)
	}
	// So is one on reused addresses, whatever the read.
	outOnly.Uncertain = true
	outOnly.OutDenied = 2
	conns, dropped = decideAzureFlowConns([]azureFlowTuple{outOnly}, scope, false, nil)
	if len(conns) != 1 || dropped != 1 || conns[0].Action != "REJECT" || conns[0].Bytes != outOnly.OutBytes {
		t.Errorf("uncertain outbound-only → %+v (dropped %d), want its REJECT only", conns, dropped)
	}
}

func TestMergeAzureFlowTuples(t *testing.T) {
	// Peered VNets reporting to two workspaces: A has the Outbound sighting, B the Inbound.
	a := tuple("10.0.0.5", "10.1.0.4", 22)
	a.OutAllowed, a.OutFlowLog, a.SrcVm = 30, "a", "rg1/vm-2"
	b := tuple("10.0.0.5", "10.1.0.4", 22)
	b.InDenied, b.InFlowLog, b.DestVm, b.HasDenied = 30, "b", "rg2/vm-9", true
	// Two flow logs covering the same NIC (VNet- and NIC-scoped): same direction twice.
	c1 := tuple("10.0.0.5", "10.0.0.4", 80)
	c1.InAllowed = 100
	c2 := tuple("10.0.0.5", "10.0.0.4", 80)
	c2.InAllowed = 100

	merged, unplaced := mergeAzureFlowTuples([]azureFlowTuple{a, b, c1, c2})
	if len(merged) != 2 || unplaced != 0 {
		t.Fatalf("merged = %d tuples (%d unplaced), want 2", len(merged), unplaced)
	}
	m := merged[0]
	if m.OutAllowed != 30 || m.InDenied != 30 || m.InFlowLog != "b" || m.OutFlowLog != "a" || m.SrcVm != "rg1/vm-2" || m.DestVm != "rg2/vm-9" || !m.HasDenied {
		t.Errorf("cross-workspace merge = %+v", m)
	}
	if merged[1].InAllowed != 100 {
		t.Errorf("same-direction merge InAllowed = %d, want 100 (max, not sum)", merged[1].InAllowed)
	}
	if conns, _ := decideAzureFlowConns(merged[:1], func(string) string { return "" }, false, nil); len(conns) != 1 || conns[0].Action != "REJECT" {
		t.Errorf("peered deny → %+v, want one REJECT", conns)
	}
	if merged[0].Uncertain || merged[1].Uncertain {
		t.Error("addresses seen with one VM each must not be uncertain")
	}
}

func TestMergeAzureFlowTuplesKeepsReusedAddressesApart(t *testing.T) {
	// 10.0.0.5 → 10.0.0.4:80 in two VNets of different subscriptions.
	inA := tuple("10.0.0.5", "10.0.0.4", 80)
	inA.InAllowed, inA.SrcSub, inA.SrcVm, inA.DestSub, inA.DestVm = 50, "sub-a", "rg/vm-a2", "sub-a", "rg/vm-a1"
	outB := tuple("10.0.0.5", "10.0.0.4", 80)
	outB.OutAllowed, outB.SrcSub, outB.SrcVm, outB.DestSub, outB.DestVm = 9, "sub-b", "rg/vm-b2", "sub-b", "rg/vm-b1"
	noName := tuple("10.0.0.5", "10.0.0.4", 80)
	noName.InDenied, noName.HasDenied = 9, true // whose deny? can't tell

	merged, unplaced := mergeAzureFlowTuples([]azureFlowTuple{inA, outB, noName})
	if len(merged) != 2 || unplaced != 1 {
		t.Fatalf("merged = %+v (%d unplaced), want 2 connections and the nameless row unplaced", merged, unplaced)
	}
	if merged[0].InAllowed != 50 || merged[0].OutAllowed != 0 || merged[1].OutAllowed != 9 || merged[1].InAllowed != 0 {
		t.Errorf("counters crossed between VNets: %+v", merged)
	}
	if !merged[0].Uncertain || !merged[1].Uncertain {
		t.Error("connections on reused addresses must be uncertain")
	}
	// The unplaced row may have been B's deny, so B's Outbound-only ACCEPT is dropped.
	conns, dropped := decideAzureFlowConns(merged, func(string) string { return "" }, false, nil)
	if len(conns) != 1 || conns[0].Connections != 50 || dropped != 1 {
		t.Errorf("conns = %+v (dropped %d), want only A's Inbound-decided ACCEPT", conns, dropped)
	}
}

func TestAzureVNetScope(t *testing.T) {
	nic := "/subscriptions/x/resourcegroups/rg1/providers/microsoft.network/networkinterfaces/nic-1"
	byID := map[string]*core.DbNode{nic: {Properties: map[string]any{"vnet_id": strings.ToUpper(testVNetARM)}}}
	cases := map[string]string{
		testVNetARM:                    testVNetARM,
		testVNetARM + "/subnets/app":   testVNetARM,
		strings.ToUpper(testVNetARM):   testVNetARM,
		nic:                            testVNetARM,
		"/subscriptions/x/other/thing": "",
	}
	for in, want := range cases {
		if got := azureVNetScope(in, byID); got != want {
			t.Errorf("azureVNetScope(%q) = %q, want %q", in, got, want)
		}
	}
}

func vnetNode(id string, nt core.NodeType, account, resourceID string, props map[string]any) *core.DbNode {
	if props == nil {
		props = map[string]any{}
	}
	props["name"] = id
	props["resource_id"] = resourceID
	return &core.DbNode{ID: id, NodeType: nt, CloudAccountID: account, UniqueKey: string(nt) + ":" + id, Properties: props}
}

func TestResolveAzureFlowIPs(t *testing.T) {
	members := map[string]bool{"acct": true}
	vm1 := vnetNode("vm-1", core.NodeTypeComputeInstance, "acct", strings.ToUpper(testVMARM1), nil)
	vm2 := vnetNode("vm-2", core.NodeTypeComputeInstance, "acct", testVMARM2, nil)
	nicVM := vnetNode("nic-1", core.NodeTypeNetworkInterface, "acct", "/x/nic-1", map[string]any{"private_ip": "10.0.0.4", "attached_vm_id": testVMARM1})
	nicBare := vnetNode("nic-pe", core.NodeTypeNetworkInterface, "acct", "/x/nic-pe", map[string]any{"private_ip": "10.0.0.9"})
	lb := vnetNode("lb-1", core.NodeTypeLoadBalancer, "acct", "/subscriptions/00000000-0000-0000-0000-00000000000a/resourcegroups/rg1/providers/microsoft.network/loadbalancers/lb-1", map[string]any{"frontend_ip_addresses": []any{"10.0.0.100"}})
	sql := vnetNode("sql-1", core.NodeTypeDatabase, "acct", "/subscriptions/00000000-0000-0000-0000-00000000000a/resourcegroups/rg1/providers/microsoft.sql/servers/sql-1", nil)
	other := vnetNode("vm-x", core.NodeTypeComputeInstance, "other-acct", "/x/vm-x", map[string]any{"private_ip": "10.0.0.7"})

	res := resolveAzureFlowIPs(nil, []*core.DbNode{vm1, vm2, nicVM, nicBare, lb, sql, other}, "acct", members)

	if res.ipIndex["10.0.0.4"] != vm1 {
		t.Errorf("NIC IP → %v, want the attached VM", res.ipIndex["10.0.0.4"])
	}
	if _, ok := res.ipIndex["10.0.0.9"]; ok || res.reasons["10.0.0.9"] != reasonVNetIPNICOnly {
		t.Errorf("bare NIC IP: index=%v reason=%q, want removed with %q", res.ipIndex["10.0.0.9"], res.reasons["10.0.0.9"], reasonVNetIPNICOnly)
	}
	if res.ipIndex["10.0.0.100"] != lb {
		t.Errorf("LB frontend → %v, want the load balancer", res.ipIndex["10.0.0.100"])
	}
	if _, ok := res.ipIndex["10.0.0.7"]; ok {
		t.Error("another account's node must not be indexed")
	}

	place := func(t azureFlowTuple) flowConn {
		c := flowConn{SrcIP: t.SrcIP, DstIP: t.DstIP}
		res.place(t, &c)
		return c
	}
	// Private link: the endpoint NIC has no VM, the row names the target.
	pe := tuple("10.0.0.5", "10.0.0.9", 1433)
	pe.DestPL = strings.ToLower(stringProp(sql, "resource_id"))
	if c := place(pe); c.DstNode != sql || c.DstRes != "ta-private-link" {
		t.Errorf("private-link dest → %v (%s), want the target resource", c.DstNode, c.DstRes)
	}
	// The row's load balancer places an unindexed destination only, never
	// an indexed backend, and never the address as a source.
	viaLB := tuple("10.0.0.4", "10.0.0.101", 443)
	viaLB.DestSub, viaLB.DestLB = "00000000-0000-0000-0000-00000000000a", "rg1/lb-1"
	if c := place(viaLB); c.DstNode != lb || c.SrcNode != nil {
		t.Errorf("unindexed LB dest → src=%v dst=%v, want dst = the load balancer only", c.SrcNode, c.DstNode)
	}
	backend := viaLB
	backend.DstIP = "10.0.0.4"
	if c := place(backend); c.DstNode != nil {
		t.Errorf("indexed backend with a DestLB hint → %v, want left to the index (vm-1)", c.DstNode)
	}
	// An address nothing indexes: the VM Traffic Analytics names.
	byName := tuple("10.0.0.6", "10.0.0.4", 80)
	byName.SrcVm, byName.SrcSub = "rg1/vm-2", "00000000-0000-0000-0000-00000000000a"
	if c := place(byName); c.SrcNode != vm2 || c.SrcRes != "ta-vm-name" {
		t.Errorf("TA VM name → %v (%s), want vm-2", c.SrcNode, c.SrcRes)
	}
	// ...unless the K8s lookups placed the address.
	k8sNode := vnetNode("aks-node-1", core.NodeTypeNode, "k8s-acct", "", nil)
	res.k8s = map[string]flowIPResolution{"10.0.0.6": {node: k8sNode, tag: resolutionK8sNodeIP}}
	if c := place(byName); c.SrcNode != nil {
		t.Errorf("VM name over a K8s hit → %v, want left to the K8s lookup", c.SrcNode)
	}
}

func TestResolveAzureFlowIPsK8sNodesDoNotCollide(t *testing.T) {
	members := map[string]bool{"acct": true, "k8s-acct": true}
	vm := vnetNode("vm-1", core.NodeTypeComputeInstance, "acct", testVMARM1, map[string]any{"private_ip": "10.0.0.4"})
	// Host-network pods carry their node's IP.
	kubeProxy := vnetNode("kube-proxy-a", core.NodeTypePod, "k8s-acct", "", map[string]any{"pod_ip": "10.0.0.4"})
	agentA := vnetNode("agent-a", core.NodeTypePod, "k8s-acct", "", map[string]any{"pod_ip": "10.0.1.7"})
	agentB := vnetNode("agent-b", core.NodeTypePod, "k8s-acct", "", map[string]any{"pod_ip": "10.0.1.7"})
	// A scale-set name the graph has no VM for is no evidence against vm-1.
	vmss := tuple("10.0.0.4", "10.0.0.9", 80)
	vmss.SrcSub, vmss.SrcVm = "00000000-0000-0000-0000-00000000000a", "mc_rg/aks-pool-vmss_0"

	res := resolveAzureFlowIPs([]azureFlowTuple{vmss}, []*core.DbNode{vm, kubeProxy, agentA, agentB}, "acct", members)
	if res.ipIndex["10.0.0.4"] != vm || res.reasons["10.0.0.4"] != "" {
		t.Errorf("VM IP shared with a host-network pod → %v (%q), want the VM", res.ipIndex["10.0.0.4"], res.reasons["10.0.0.4"])
	}
	if res.ipIndex["10.0.1.7"] == nil || res.reasons["10.0.1.7"] != "" {
		t.Errorf("node IP of two host-network pods → %v (%q), want indexed as the shared index does", res.ipIndex["10.0.1.7"], res.reasons["10.0.1.7"])
	}
}

func TestResolveAzureFlowIPsReusedAddresses(t *testing.T) {
	members := map[string]bool{"acct": true}
	const subA, subB = "00000000-0000-0000-0000-00000000000a", "00000000-0000-0000-0000-00000000000b"
	vmA := vnetNode("vm-a", core.NodeTypeComputeInstance, "acct", "/subscriptions/"+subA+"/resourcegroups/rg/providers/microsoft.compute/virtualmachines/vm-a", map[string]any{"private_ip": "10.0.0.4"})
	vmB := vnetNode("vm-b", core.NodeTypeComputeInstance, "acct", "/subscriptions/"+subB+"/resourcegroups/rg/providers/microsoft.compute/virtualmachines/vm-b", map[string]any{"private_ip": "10.0.0.4"})
	vmC := vnetNode("vm-c", core.NodeTypeComputeInstance, "acct", "/subscriptions/"+subA+"/resourcegroups/rg/providers/microsoft.compute/virtualmachines/vm-c", map[string]any{"private_ip": "10.0.0.5"})

	toB := tuple("10.0.0.9", "10.0.0.4", 80)
	toB.DestSub, toB.DestVm = subB, "rg/vm-b"
	// 10.0.0.5 is vm-c's in the graph, but this row names a VM in another
	// subscription the graph doesn't hold: the address is reused.
	fromElsewhere := tuple("10.0.0.5", "10.0.0.8", 80)
	fromElsewhere.SrcSub, fromElsewhere.SrcVm = subB, "rg/vm-z"

	res := resolveAzureFlowIPs([]azureFlowTuple{toB, fromElsewhere}, []*core.DbNode{vmA, vmB, vmC}, "acct", members)
	for _, ip := range []string{"10.0.0.4", "10.0.0.5"} {
		if n := res.ipIndex[ip]; n != nil || res.reasons[ip] != reasonVNetIPAmbiguous {
			t.Errorf("%s: index=%v reason=%q, want unindexed with %q", ip, n, res.reasons[ip], reasonVNetIPAmbiguous)
		}
	}
	c := flowConn{SrcIP: toB.SrcIP, DstIP: toB.DstIP}
	res.place(toB, &c)
	if c.DstNode != vmB {
		t.Errorf("reused address with a VM name → %v, want vm-b", c.DstNode)
	}
	noName := tuple("10.0.0.9", "10.0.0.4", 80)
	c = flowConn{SrcIP: noName.SrcIP, DstIP: noName.DstIP}
	res.place(noName, &c)
	if c.DstNode != nil {
		t.Errorf("reused address without a VM name → %v, want left unresolved", c.DstNode)
	}
}

// fakeAzureEdgeSource wires an AzureVNetFlowSource in edges mode to canned
// listing and Traffic Analytics answers, counting the calls it makes.
type fakeAzureEdgeSource struct {
	*AzureVNetFlowSource
	mu          sync.Mutex
	listCalls   int
	probeCalls  int
	queries     []string
	queryResult []cloud.LogMessage
}

func newFakeAzureEdgeSource(t *testing.T) *fakeAzureEdgeSource {
	t.Helper()
	f := &fakeAzureEdgeSource{AzureVNetFlowSource: NewAzureVNetFlowSource(slog.Default())}
	f.mode = azureVNetFlowModeEdges
	f.listAccounts = func(string) ([]string, error) { return []string{"acct"}, nil }
	f.listVNets = func(_, _ string) ([]azureVNetRow, error) {
		return []azureVNetRow{{ResourceID: testVNetARM, Region: "eastus"}}, nil
	}
	f.runCli = func(_ *security.RequestContext, _, command string) (string, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		if strings.Contains(command, "flow-log list") {
			f.listCalls++
			return `[{"enabled": true, "id": "` + testFlowLogARM + `", "targetResourceId": "` + testVNetARM + `",
			  "storageId": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.Storage/storageAccounts/sa1",
			  "flowAnalyticsConfiguration": {"networkWatcherFlowAnalyticsConfiguration": {"enabled": true,
			  "workspaceResourceId": "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.OperationalInsights/workspaces/law-1"}}}]`, nil
		}
		f.probeCalls++
		return "[]", nil
	}
	f.probeQuery = func(*security.RequestContext, string, string) (int, error) {
		f.mu.Lock()
		f.probeCalls++
		f.mu.Unlock()
		return 1, nil
	}
	f.queryTA = func(_ *security.RequestContext, _, _ string, kql string, _, _ time.Time, limit int64) ([]cloud.LogMessage, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.queries = append(f.queries, kql)
		if limit != 2*azureFlowQuota {
			t.Errorf("limit = %d, want %d", limit, 2*azureFlowQuota)
		}
		return f.queryResult, nil
	}
	f.queryResult = []cloud.LogMessage{labels(map[string]string{
		"SrcIp": "10.0.0.5", "DestIp": "10.0.0.4", "DestPort": "80", "L4Protocol": "TCP",
		"InAllowed": "1594", "OutAllowed": "1593", "InBytes": "900", "InFlowLog": testFlowLogShort, "OutFlowLog": testFlowLogShort, "HasDenied": "0",
	})}
	return f
}

func TestBuildAccountEdgesFromTrafficAnalytics(t *testing.T) {
	f := newFakeAzureEdgeSource(t)
	vm1 := vnetNode("vm-1", core.NodeTypeComputeInstance, "acct", testVMARM1, map[string]any{"private_ip": "10.0.0.4"})
	vm2 := vnetNode("vm-2", core.NodeTypeComputeInstance, "acct", testVMARM2, map[string]any{"private_ip": "10.0.0.5"})
	req := &core.FlowSourceBuildRequest{TenantID: "tenant-1", ExistingNodes: []*core.DbNode{vm1, vm2}}

	edges, _, err := f.BuildFlowRelationships(nil, req)
	if err != nil {
		t.Fatal(err)
	}
	if len(edges) != 1 {
		t.Fatalf("edges = %d, want 1", len(edges))
	}
	e := edges[0]
	if e.SourceNodeID != vm2.ID || e.DestinationNodeID != vm1.ID || e.RelationshipType != core.RelationshipCalls {
		t.Errorf("edge = %s -%s-> %s, want vm-2 -CALLS-> vm-1", e.SourceNodeID, e.RelationshipType, e.DestinationNodeID)
	}
	if got := e.Properties["connection_count"]; got != int64(1594) {
		t.Errorf("connection_count = %v, want 1594 (the Inbound sighting, not doubled)", got)
	}
	if ports, _ := e.Properties["dst_ports"].([]int); len(ports) != 1 || ports[0] != 80 {
		t.Errorf("dst_ports = %v, want [80]", e.Properties["dst_ports"])
	}
	if got := e.Properties["discovered_from"]; got != "azure_vnet_flow_logs" {
		t.Errorf("discovered_from = %v", got)
	}
	if len(f.queries) != 1 || !strings.Contains(f.queries[0], "'"+testFlowLogShort+"'") {
		t.Errorf("queries = %v, want one query filtered to the account's flow log", f.queries)
	}

	// A second build within the day reuses the cached listing and runs no probes.
	listBefore, probeBefore := f.listCalls, f.probeCalls
	if _, _, err := f.BuildFlowRelationships(nil, req); err != nil {
		t.Fatal(err)
	}
	if f.listCalls != listBefore || f.probeCalls != probeBefore {
		t.Errorf("second build made %d listing and %d probe calls, want none", f.listCalls-listBefore, f.probeCalls-probeBefore)
	}
	if len(f.queries) != 2 {
		t.Errorf("queries after second build = %d, want 2 (edges every build)", len(f.queries))
	}
}

func TestBuildAccountEdgesDiscoverModeWritesNothing(t *testing.T) {
	f := newFakeAzureEdgeSource(t)
	f.mode = azureVNetFlowModeDiscover
	edges, nodes, err := f.BuildFlowRelationships(nil, &core.FlowSourceBuildRequest{TenantID: "tenant-1"})
	if err != nil || len(edges) != 0 || len(nodes) != 0 || len(f.queries) != 0 {
		t.Errorf("discover mode: edges=%d nodes=%d queries=%d err=%v, want nothing", len(edges), len(nodes), len(f.queries), err)
	}
}

func TestFlowLogListingIsNotCachedWhenPartial(t *testing.T) {
	f := newFakeAzureEdgeSource(t)
	f.runCli = func(_ *security.RequestContext, _, command string) (string, error) {
		f.listCalls++
		return "not json", nil // a failed listing
	}
	if _, ok, complete := f.flowLogListing(nil, "tenant-1", "acct", func() bool { return true }); ok || complete {
		t.Error("a listing whose every call failed must be neither ok nor complete")
	}
	f.mu.Lock()
	_, cached := f.listings["acct"]
	f.mu.Unlock()
	if cached {
		t.Error("a failed listing must not be cached")
	}
}

func TestFlowLogListingSingleFlightPerAccount(t *testing.T) {
	f := newFakeAzureEdgeSource(t)
	release := make(chan struct{})
	var started sync.WaitGroup
	started.Add(1)
	var once sync.Once
	f.listVNets = func(_, account string) ([]azureVNetRow, error) {
		if account == "slow" {
			once.Do(started.Done)
			<-release
		}
		return []azureVNetRow{{ResourceID: testVNetARM, Region: "eastus"}}, nil
	}
	always := func() bool { return true }

	done := make(chan struct{}, 2)
	go func() { f.flowLogListing(nil, "t", "slow", always); done <- struct{}{} }()
	started.Wait()
	go func() { f.flowLogListing(nil, "t", "slow", always); done <- struct{}{} }() // waits for the first fill

	// Another account is not blocked by the slow one.
	finished := make(chan struct{})
	go func() { f.flowLogListing(nil, "t", "fast", always); close(finished) }()
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("a slow account's listing blocked another account")
	}

	close(release)
	<-done
	<-done
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listCalls != 2 { // one fill for "slow", one for "fast"
		t.Errorf("listing calls = %d, want 2 (one per account)", f.listCalls)
	}
}

func TestAzureUnresolvedNodeNameIsShort(t *testing.T) {
	opts := azureVNetFlowEdgeOptions(azureResolution{})
	n := getOrCreateFlowLogUnresolvedNode(opts, map[string]*core.DbNode{}, testVNetARM, "tenant-1", "acct")
	if got := stringProp(n, "name"); got != "Unidentified addresses (rg1/vnet-1)" {
		t.Errorf("name = %q, want the short <rg>/<vnet> form", got)
	}
	if got := stringProp(n, "vnet_id"); got != testVNetARM {
		t.Errorf("vnet_id = %q, want the full ARM id", got)
	}
	if got := stringProp(n, "subtype"); got != "vpc-unresolved-ip" {
		t.Errorf("subtype = %q, want the shared vpc-unresolved-ip (core/impact.go keys on it)", got)
	}
}

// The review case: peered VNets in two workspaces, the sender's allowing the
// flow and the receiver's denying it. If the receiver's query fails, the
// sender's Outbound sighting alone must not become a CALLS edge.
func TestAzureBuildAccountEdgesIncompleteReadDropsUndecidedAccepts(t *testing.T) {
	const ws1, ws2 = "/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.OperationalInsights/workspaces/law-1",
		"/subscriptions/00000000-0000-0000-0000-00000000000a/resourceGroups/rg1/providers/Microsoft.OperationalInsights/workspaces/law-2"
	flowLog2 := strings.Replace(testFlowLogARM, "vnet-ta", "vnet-ta-2", 1)
	vnet2 := strings.Replace(testVNetARM, "vnet-1", "vnet-2", 1)
	listing := func(id, target, ws string) string {
		return `{"enabled": true, "id": "` + id + `", "targetResourceId": "` + target + `",
		  "flowAnalyticsConfiguration": {"networkWatcherFlowAnalyticsConfiguration": {"enabled": true, "workspaceResourceId": "` + ws + `"}}}`
	}
	vm1 := vnetNode("vm-1", core.NodeTypeComputeInstance, "acct", testVMARM1, map[string]any{"private_ip": "10.1.0.4"})
	vm2 := vnetNode("vm-2", core.NodeTypeComputeInstance, "acct", testVMARM2, map[string]any{"private_ip": "10.0.0.5"})
	req := &core.FlowSourceBuildRequest{TenantID: "tenant-1", ExistingNodes: []*core.DbNode{vm1, vm2}}

	for _, tc := range []struct {
		name      string
		ws2Err    error
		wantCalls bool
	}{
		{"receiver workspace read, nothing logged there", nil, true},
		{"receiver workspace query failed", errors.New("query failed"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeAzureEdgeSource(t)
			f.runCli = func(_ *security.RequestContext, _, command string) (string, error) {
				if strings.Contains(command, "flow-log list") {
					return "[" + listing(testFlowLogARM, testVNetARM, ws1) + "," + listing(flowLog2, vnet2, ws2) + "]", nil
				}
				return "[]", nil
			}
			f.queryTA = func(_ *security.RequestContext, _, ws, _ string, _, _ time.Time, _ int64) ([]cloud.LogMessage, error) {
				if strings.EqualFold(ws, ws2) {
					return nil, tc.ws2Err
				}
				return []cloud.LogMessage{labels(map[string]string{
					"SrcIp": "10.0.0.5", "DestIp": "10.1.0.4", "DestPort": "22", "L4Protocol": "TCP",
					"OutAllowed": "30", "OutFlowLog": testFlowLogShort, "HasDenied": "0",
				})}, nil
			}
			edges, _, err := f.BuildFlowRelationships(nil, req)
			if err != nil {
				t.Fatal(err)
			}
			gotCalls := len(edges) == 1 && edges[0].RelationshipType == core.RelationshipCalls
			if gotCalls != tc.wantCalls || len(edges) > 1 {
				t.Errorf("edges = %d (calls=%v), want calls=%v", len(edges), gotCalls, tc.wantCalls)
			}
		})
	}
}

package flow_sources

import (
	"errors"
	"log/slog"
	"os"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"nudgebee/services/cloud"
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/security"
)

// acctProd / acctDev are shared with resolver_account_scoping_test.go.
const cosmosTestTenant = "tenant-1"

// The near-miss reason codes the Cosmos source writes.
const (
	cosmosIPUnresolved           = "cosmos_" + ipUnresolved
	cosmosIPAmbiguous            = "cosmos_" + ipAmbiguous
	cosmosIPPublic               = "cosmos_" + ipPublic
	cosmosIPUnreachableCandidate = "cosmos_" + ipUnreachableCandidate
	cosmosIPForeignAccount       = "cosmos_" + ipForeignAccount
	cosmosIPOutsideKnownPaths    = "cosmos_" + ipOutsideKnownPaths
)

func azNode(t core.NodeType, specific, account, id string, props map[string]interface{}) *core.DbNode {
	p := map[string]interface{}{"resource_id": id, "name": id[strings.LastIndex(id, "/")+1:]}
	for k, v := range props {
		p[k] = v
	}
	return &core.DbNode{ID: "node:" + id, NodeType: t, SpecificType: specific, CloudAccountID: account, TenantID: cosmosTestTenant, Source: "azure", Properties: p}
}

func subnetID(sub, rg, vnet, subnet string) string {
	return "/subscriptions/" + sub + "/resourcegroups/" + rg + "/providers/microsoft.network/virtualnetworks/" + vnet + "/subnets/" + subnet
}

func subnetNode(account, id, cidr string, endpoints ...string) *core.DbNode {
	props := map[string]interface{}{"cidr_blocks": []string{cidr}, "vnet_id": id[:strings.Index(id, "/subnets/")]}
	if len(endpoints) > 0 {
		props["service_endpoints"] = endpoints
	}
	return azNode(core.NodeTypeSubnet, "Subnet", account, id, props)
}

func siteNode(account, name, subnet, plan string) *core.DbNode {
	return azNode(core.NodeTypeServerlessFunction, "AzureAppService", account,
		"/subscriptions/s/resourcegroups/rg/providers/microsoft.web/sites/"+name,
		map[string]interface{}{"subnet_id": subnet, "server_farm_id": plan})
}

func cosmosNode(account, name string, props map[string]interface{}) *core.DbNode {
	return azNode(core.NodeTypeDatabase, "AzureCosmosDB", account,
		"/subscriptions/s/resourcegroups/rg/providers/microsoft.documentdb/databaseaccounts/"+name, props)
}

func callerRow(ip string, n int) cloud.LogMessage {
	return cloud.LogMessage{Labels: []cloud.LogLabel{
		{Label: "rid", Value: "x"}, {Label: "ip", Value: ip},
		{Label: "request_count", Value: strconv.Itoa(n)},
		{Label: "failed_request_count", Value: "2"}, {Label: "last_seen", Value: "2026-11-05T09:03:59Z"},
		{Label: "user_agent", Value: "sdk"},
	}}
}

// cosmosHarness drives any caller source (Storage's tests use it too).
type cosmosHarness struct {
	src     *azureCallerSource
	misses  []core.UncertainClassificationCandidate
	queries int
	rows    map[string][]cloud.LogMessage
	err     error
	clock   time.Time
	store   *fakeClaimStore
}

func newCosmosHarness() *cosmosHarness {
	return newCallerHarness(NewAzureCosmosDataPlaneSource(slog.Default()).azureCallerSource)
}

func newCallerHarness(src *azureCallerSource) *cosmosHarness {
	h := &cosmosHarness{rows: map[string][]cloud.LogMessage{}, clock: time.Date(2026, 11, 5, 10, 0, 0, 0, time.UTC)}
	h.src = src
	h.src.now = func() time.Time { return h.clock }
	h.store = newFakeClaimStore()
	h.src.claims = func() (claimStore, error) { return h.store, nil }
	h.src.queryLogs = func(_ *security.RequestContext, _, resourceID, _ string, _, _ time.Time) ([]cloud.LogMessage, error) {
		h.queries++
		if h.err != nil {
			return nil, h.err
		}
		return h.rows[resourceID], nil
	}
	h.src.recordMiss = func(c core.UncertainClassificationCandidate) { h.misses = append(h.misses, c) }
	return h
}

func (h *cosmosHarness) build(t *testing.T, nodes []*core.DbNode) []*core.DbEdge {
	t.Helper()
	edges, _, err := h.src.BuildFlowRelationships(nil, &core.FlowSourceBuildRequest{TenantID: cosmosTestTenant, ExistingNodes: nodes})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return edges
}

func (h *cosmosHarness) missFor(ip string) *core.UncertainClassificationCandidate {
	for i := range h.misses {
		if h.misses[i].CandidateName == ip {
			return &h.misses[i]
		}
	}
	return nil
}

func edgeFrom(edges []*core.DbEdge, src *core.DbNode) *core.DbEdge {
	for _, e := range edges {
		if e.SourceNodeID == src.ID {
			return e
		}
	}
	return nil
}

// The test bed: one VNet-integrated app on a subnet with a Cosmos service
// endpoint, firewall open, no private endpoint; two non-VNet apps and a laptop
// calling from public IPs.
func TestCosmosCallers_TestBedShape(t *testing.T) {
	sn := subnetID("s", "rg", "vnet-w2", "snet-appservice")
	subnet := subnetNode(acctProd, sn, "10.20.2.0/24", "Microsoft.AzureCosmosDB")
	app := siteNode(acctProd, "app-private", sn, "plan-private")
	cosmos := cosmosNode(acctProd, "cosmos1", map[string]interface{}{"is_virtual_network_filter_enabled": false})
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.20.2.254", 249), callerRow("20.190.28.116", 451), callerRow("106.219.123.138", 6)}

	edges := h.build(t, []*core.DbNode{subnet, app, cosmos})

	if len(edges) != 1 {
		t.Fatalf("edges = %d, want 1", len(edges))
	}
	e := edges[0]
	if e.SourceNodeID != app.ID || e.DestinationNodeID != cosmos.ID || e.RelationshipType != core.RelationshipCalls {
		t.Fatalf("edge = %s -%s-> %s", e.SourceNodeID, e.RelationshipType, e.DestinationNodeID)
	}
	if e.Properties["reach"] != reachServiceEndpointSubnet || e.Properties["request_count"] != int64(249) ||
		e.Properties["failed_request_count"] != int64(2) || e.Properties["connection_type"] != "cosmos_data_plane" {
		t.Errorf("edge props = %v", e.Properties)
	}
	if e.CloudAccountID != acctProd || e.Source != azureCosmosDataPlaneSourceName {
		t.Errorf("edge account/source = %s/%s", e.CloudAccountID, e.Source)
	}
	for _, ip := range []string{"20.190.28.116", "106.219.123.138"} {
		if m := h.missFor(ip); m == nil || m.ReasonCode != cosmosIPPublic || m.CandidateType != "public_ip" {
			t.Errorf("%s near-miss = %+v, want cosmos_ip_public", ip, m)
		}
	}
}

// No private endpoint: Azure enforces the firewall, so a lone candidate in a
// subnet the account doesn't allow is vetoed.
func TestCosmosCallers_VetoOutsideAllowedSubnets(t *testing.T) {
	sn := subnetID("s", "rg", "vnet", "snet-app")
	other := subnetID("s", "rg", "vnet", "snet-other")
	subnet := subnetNode(acctProd, sn, "10.20.2.0/24", "Microsoft.AzureCosmosDB")
	app := siteNode(acctProd, "app", sn, "plan")
	cosmos := cosmosNode(acctProd, "cosmos1", map[string]interface{}{
		"is_virtual_network_filter_enabled": true, "allowed_subnet_ids": []string{other}})
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.20.2.254", 10)}

	if edges := h.build(t, []*core.DbNode{subnet, app, cosmos}); len(edges) != 0 {
		t.Fatalf("edges = %d, want 0 (vetoed)", len(edges))
	}
	if m := h.missFor("10.20.2.254"); m == nil || m.ReasonCode != cosmosIPUnreachableCandidate {
		t.Errorf("near-miss = %+v, want cosmos_ip_unreachable_candidate", m)
	}
}

// Firewall on, the app's subnet allowed: edge, reach allowed_subnet.
func TestCosmosCallers_AllowedSubnet(t *testing.T) {
	sn := subnetID("s", "rg", "vnet", "snet-app")
	subnet := subnetNode(acctProd, sn, "10.20.2.0/24")
	app := siteNode(acctProd, "app", sn, "plan")
	cosmos := cosmosNode(acctProd, "cosmos1", map[string]interface{}{
		"is_virtual_network_filter_enabled": true, "allowed_subnet_ids": []string{sn}})
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.20.2.254", 10)}

	e := edgeFrom(h.build(t, []*core.DbNode{subnet, app, cosmos}), app)
	if e == nil || e.Properties["reach"] != reachAllowedSubnet {
		t.Fatalf("edge = %+v, want allowed_subnet edge", e)
	}
}

// Prod and dev both use 10.0.0.0/16. A prod caller the graph doesn't model
// (an AKS pod) sits in prod's unhosted subnet, which is reachable through the
// private endpoint; dev's same-range subnet hosts one site. The unhosted
// subnet must win the IP, so the dev site gets no edge.
func TestCosmosCallers_UnhostedReachableSubnetBlocksSameRangeElsewhere(t *testing.T) {
	prodSub := subnetID("prod", "rg", "vnet-prod", "snet-aks")
	peSub := subnetID("prod", "rg", "vnet-prod", "snet-pe")
	devSub := subnetID("dev", "rg", "vnet-dev", "snet-app")
	pe := azNode(core.NodeTypePrivateEndpoint, "AzurePrivateEndpoint", acctProd,
		"/subscriptions/prod/resourcegroups/rg/providers/microsoft.network/privateendpoints/pe1",
		map[string]interface{}{"subnet_id": peSub})
	devSite := siteNode(acctDev, "dev-app", devSub, "plan-dev")
	cosmos := cosmosNode(acctProd, "cosmos-prod", map[string]interface{}{"private_endpoint_ids": []string{lowerResourceID(pe)}})
	nodes := []*core.DbNode{
		subnetNode(acctProd, prodSub, "10.0.1.0/24"), subnetNode(acctProd, peSub, "10.0.9.0/24"),
		subnetNode(acctDev, devSub, "10.0.1.0/24"), pe, devSite, cosmos,
	}
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.0.1.5", 40)}

	if edges := h.build(t, nodes); len(edges) != 0 {
		t.Fatalf("edges = %v, want none (dev site must not win prod's IP)", edges)
	}
	if m := h.missFor("10.0.1.5"); m == nil || m.ReasonCode != cosmosIPUnresolved {
		t.Errorf("near-miss = %+v, want cosmos_ip_unresolved", m)
	}
}

// Same prod/dev layout, but dev's subnet also has a Cosmos service endpoint and
// the firewall is open: both subnets can reach the account, so the IP is
// ambiguous, never the dev site.
func TestCosmosCallers_SameRangeBothReachableAmbiguous(t *testing.T) {
	prodSub := subnetID("prod", "rg", "vnet-prod", "snet-aks")
	peSub := subnetID("prod", "rg", "vnet-prod", "snet-pe")
	devSub := subnetID("dev", "rg", "vnet-dev", "snet-app")
	pe := azNode(core.NodeTypePrivateEndpoint, "AzurePrivateEndpoint", acctProd,
		"/subscriptions/prod/resourcegroups/rg/providers/microsoft.network/privateendpoints/pe1",
		map[string]interface{}{"subnet_id": peSub})
	cosmos := cosmosNode(acctProd, "cosmos-prod", map[string]interface{}{"private_endpoint_ids": []string{lowerResourceID(pe)}})
	nodes := []*core.DbNode{
		subnetNode(acctProd, prodSub, "10.0.1.0/24"), subnetNode(acctProd, peSub, "10.0.9.0/24"),
		subnetNode(acctDev, devSub, "10.0.1.0/24", "Microsoft.AzureCosmosDB"), pe, siteNode(acctDev, "dev-app", devSub, "plan-dev"), cosmos,
	}
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.0.1.5", 40)}
	if edges := h.build(t, nodes); len(edges) != 0 {
		t.Fatalf("edges = %d, want 0", len(edges))
	}
	if m := h.missFor("10.0.1.5"); m == nil || m.ReasonCode != cosmosIPAmbiguous {
		t.Errorf("near-miss = %+v, want cosmos_ip_ambiguous", m)
	}
}

// Service-endpoint path with the filter off: two subnets with the same range,
// both with a Cosmos service endpoint → ambiguous, never guessed.
func TestCosmosCallers_SameRangeTwoServiceEndpointSubnetsAmbiguous(t *testing.T) {
	a := subnetID("prod", "rg", "vnet-a", "snet")
	b := subnetID("prod", "rg", "vnet-b", "snet")
	nodes := []*core.DbNode{
		subnetNode(acctProd, a, "10.0.1.0/24", "Microsoft.AzureCosmosDB"),
		subnetNode(acctProd, b, "10.0.1.0/24", "Microsoft.AzureCosmosDB"),
		siteNode(acctProd, "app-a", a, "plan-a"),
	}
	cosmos := cosmosNode(acctProd, "cosmos1", nil)
	nodes = append(nodes, cosmos)
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.0.1.5", 5)}

	if edges := h.build(t, nodes); len(edges) != 0 {
		t.Fatalf("edges = %d, want 0", len(edges))
	}
	if m := h.missFor("10.0.1.5"); m == nil || m.ReasonCode != cosmosIPAmbiguous {
		t.Errorf("near-miss = %+v, want cosmos_ip_ambiguous", m)
	}
}

// Two apps on one integration subnet share its egress address: ambiguous, and
// the near-miss names the plan.
func TestCosmosCallers_SharedPlanAmbiguous(t *testing.T) {
	sn := subnetID("s", "rg", "vnet", "snet-app")
	plan := "/subscriptions/s/resourcegroups/rg/providers/microsoft.web/serverfarms/plan1"
	nodes := []*core.DbNode{
		subnetNode(acctProd, sn, "10.20.2.0/24", "Microsoft.AzureCosmosDB"),
		siteNode(acctProd, "app-a", sn, plan), siteNode(acctProd, "app-b", sn, plan),
	}
	cosmos := cosmosNode(acctProd, "cosmos1", nil)
	nodes = append(nodes, cosmos)
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.20.2.254", 5)}

	if edges := h.build(t, nodes); len(edges) != 0 {
		t.Fatalf("edges = %d, want 0", len(edges))
	}
	m := h.missFor("10.20.2.254")
	if m == nil || m.ReasonCode != cosmosIPAmbiguous {
		t.Fatalf("near-miss = %+v, want cosmos_ip_ambiguous", m)
	}
	plans, _ := m.Evidence["server_farm_ids"].([]string)
	if len(plans) != 1 || plans[0] != plan {
		t.Errorf("server_farm_ids = %v, want [%s]", m.Evidence["server_farm_ids"], plan)
	}
	if ids, _ := m.Evidence["candidate_ids"].([]string); len(ids) != 2 {
		t.Errorf("candidate_ids = %v, want two sites", m.Evidence["candidate_ids"])
	}
	if m.CandidateCluster != "" || m.CandidateNamespace != lowerResourceID(cosmos) {
		t.Errorf("identity = (%q, %q)", m.CandidateNamespace, m.CandidateCluster)
	}
}

// A NIC holding the exact IP resolves to its VM.
func TestCosmosCallers_NICToVM(t *testing.T) {
	sn := subnetID("s", "rg", "vnet", "snet-vm")
	vm := azNode(core.NodeTypeComputeInstance, "AzureVirtualMachine", acctProd,
		"/subscriptions/s/resourcegroups/rg/providers/microsoft.compute/virtualmachines/vm1", nil)
	nic := azNode(core.NodeTypeNetworkInterface, "AzureNetworkInterface", acctProd,
		"/subscriptions/s/resourcegroups/rg/providers/microsoft.network/networkinterfaces/nic1",
		map[string]interface{}{"subnet_id": sn, "private_ip": "10.1.0.4", "attached_vm_id": lowerResourceID(vm)})
	cosmos := cosmosNode(acctProd, "cosmos1", nil)
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.1.0.4", 3)}

	if e := edgeFrom(h.build(t, []*core.DbNode{subnetNode(acctProd, sn, "10.1.0.0/24", "Microsoft.AzureCosmosDB"), vm, nic, cosmos}), vm); e == nil {
		t.Fatal("no VM -> Cosmos edge")
	}
}

// Private endpoint path: a caller two hops away (transit through a hub) is
// outside the known paths. Same cloud account → edge marked
// outside_known_paths plus an audit row; another account → no edge.
func TestCosmosCallers_PrivateEndpointTransitCaller(t *testing.T) {
	peSub := subnetID("prod", "rg", "vnet-hub", "snet-pe")
	spoke := subnetID("prod", "rg", "vnet-spoke", "snet-app")
	pe := azNode(core.NodeTypePrivateEndpoint, "AzurePrivateEndpoint", acctProd,
		"/subscriptions/prod/resourcegroups/rg/providers/microsoft.network/privateendpoints/pe1",
		map[string]interface{}{"subnet_id": peSub})

	for _, tc := range []struct {
		account  string
		wantEdge bool
		wantCode string
	}{
		{acctProd, true, cosmosIPOutsideKnownPaths},
		{acctDev, false, cosmosIPForeignAccount},
	} {
		app := siteNode(tc.account, "spoke-app", spoke, "plan")
		cosmos := cosmosNode(acctProd, "cosmos1", map[string]interface{}{"private_endpoint_ids": []string{lowerResourceID(pe)}})
		nodes := []*core.DbNode{subnetNode(acctProd, peSub, "10.0.9.0/24"), subnetNode(tc.account, spoke, "10.2.0.0/24"), pe, app, cosmos}
		h := newCosmosHarness()
		h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.2.0.10", 7)}

		e := edgeFrom(h.build(t, nodes), app)
		if (e != nil) != tc.wantEdge {
			t.Fatalf("account %s: edge = %v, want %v", tc.account, e != nil, tc.wantEdge)
		}
		if e != nil && e.Properties["reach"] != reachOutsideKnownPaths {
			t.Errorf("reach = %v", e.Properties["reach"])
		}
		if m := h.missFor("10.2.0.10"); m == nil || m.ReasonCode != tc.wantCode {
			t.Errorf("account %s: near-miss = %+v, want %s", tc.account, m, tc.wantCode)
		}
	}
}

// A private endpoint id that resolves to no node makes reach incomplete: the
// account is never vetoed.
func TestCosmosCallers_UnresolvedPrivateEndpointNoVeto(t *testing.T) {
	sn := subnetID("s", "rg", "vnet", "snet-app")
	app := siteNode(acctProd, "app", sn, "plan")
	cosmos := cosmosNode(acctProd, "cosmos1", map[string]interface{}{
		"private_endpoint_ids": []string{"/subscriptions/other/resourcegroups/rg/providers/microsoft.network/privateendpoints/missing"}})
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.20.2.254", 7)}

	e := edgeFrom(h.build(t, []*core.DbNode{subnetNode(acctProd, sn, "10.20.2.0/24"), app, cosmos}), app)
	if e == nil {
		t.Fatal("no edge: an incomplete reach must not veto")
	}
	if m := h.missFor("10.20.2.254"); m == nil || m.Evidence["reach_mode"] != reachModeIncomplete {
		t.Errorf("near-miss = %+v, want reach_mode reach_incomplete", m)
	}
}

// Cross-account callers need explicit evidence: a service endpoint alone is
// not enough, a VNet rule naming the subnet is.
func TestCosmosCallers_CrossAccountNeedsExplicitEvidence(t *testing.T) {
	sn := subnetID("dev", "rg", "vnet", "snet-app")
	for _, tc := range []struct {
		name     string
		cosmos   map[string]interface{}
		wantEdge bool
	}{
		{"service endpoint only", map[string]interface{}{"is_virtual_network_filter_enabled": false}, false},
		{"vnet rule", map[string]interface{}{"is_virtual_network_filter_enabled": true, "allowed_subnet_ids": []string{sn}}, true},
	} {
		app := siteNode(acctDev, "app", sn, "plan")
		cosmos := cosmosNode(acctProd, "cosmos1", tc.cosmos)
		h := newCosmosHarness()
		h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.20.2.254", 7)}
		e := edgeFrom(h.build(t, []*core.DbNode{subnetNode(acctDev, sn, "10.20.2.0/24", "Microsoft.AzureCosmosDB"), app, cosmos}), app)
		if (e != nil) != tc.wantEdge {
			t.Errorf("%s: edge = %v, want %v", tc.name, e != nil, tc.wantEdge)
		}
		if e != nil && e.CloudAccountID != acctDev {
			t.Errorf("%s: edge account = %s, want the caller's", tc.name, e.CloudAccountID)
		}
		if !tc.wantEdge {
			if m := h.missFor("10.20.2.254"); m == nil || m.ReasonCode != cosmosIPForeignAccount {
				t.Errorf("%s: near-miss = %+v, want cosmos_ip_foreign_account", tc.name, m)
			}
		}
	}
}

// A VNet in 100.64.0.0/10 is private for Azure even though netip says it isn't.
func TestCosmosCallers_CGNATRangeIsPrivate(t *testing.T) {
	sn := subnetID("s", "rg", "vnet", "snet-app")
	app := siteNode(acctProd, "app", sn, "plan")
	cosmos := cosmosNode(acctProd, "cosmos1", nil)
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("100.64.1.20", 7)}
	if e := edgeFrom(h.build(t, []*core.DbNode{subnetNode(acctProd, sn, "100.64.1.0/24", "Microsoft.AzureCosmosDB"), app, cosmos}), app); e == nil {
		t.Fatal("no edge for a caller in a 100.64/10 VNet")
	}
}

// Declared (manual) nodes are never callers.
func TestCosmosCallers_IgnoresManualNodes(t *testing.T) {
	sn := subnetID("s", "rg", "vnet", "snet-app")
	app := siteNode(acctProd, "app", sn, "plan")
	app.Source = "manual"
	cosmos := cosmosNode(acctProd, "cosmos1", nil)
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.20.2.254", 7)}
	if edges := h.build(t, []*core.DbNode{subnetNode(acctProd, sn, "10.20.2.0/24", "Microsoft.AzureCosmosDB"), app, cosmos}); len(edges) != 0 {
		t.Fatalf("edges = %d, want 0", len(edges))
	}
}

// Public near-misses are capped per account so scanner noise stays bounded.
func TestCosmosCallers_PublicNearMissesCapped(t *testing.T) {
	cosmos := cosmosNode(acctProd, "cosmos1", nil)
	h := newCosmosHarness()
	var rows []cloud.LogMessage
	for i := 0; i < 30; i++ {
		rows = append(rows, callerRow("52.10.0."+strconv.Itoa(i+1), 30-i))
	}
	h.rows[lowerResourceID(cosmos)] = rows
	h.build(t, []*core.DbNode{cosmos})
	if len(h.misses) != publicNearMissLimit {
		t.Errorf("near-misses = %d, want %d", len(h.misses), publicNearMissLimit)
	}
}

// Claims (now persisted by the engine): one query per account per interval; a
// failure backs off 1 h, 2 h, …; a success resets the count.
func TestCosmosCallers_ClaimAndBackoff(t *testing.T) {
	cosmos := cosmosNode(acctProd, "cosmos1", nil)
	nodes := []*core.DbNode{cosmos}
	h := newCosmosHarness()
	// Rows, so the account runs on the normal interval (no rows → 23 h).
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("106.219.123.138", 3)}

	h.build(t, nodes)
	h.build(t, nodes)
	if h.queries != 1 {
		t.Fatalf("queries = %d, want 1 within the claim interval", h.queries)
	}
	h.clock = h.clock.Add(defaultDataPlaneRunPerHour)
	h.err = errors.New("timeout")
	h.build(t, nodes) // fails → next try in 1 h
	h.clock = h.clock.Add(59 * time.Minute)
	h.build(t, nodes)
	if h.queries != 2 {
		t.Fatalf("queries = %d, want 2 (backed off for 1 h)", h.queries)
	}
	h.clock = h.clock.Add(time.Minute)
	h.build(t, nodes) // second failure → 2 h
	h.clock = h.clock.Add(119 * time.Minute)
	h.build(t, nodes)
	if h.queries != 3 {
		t.Fatalf("queries = %d, want 3 (backed off for 2 h)", h.queries)
	}
	h.err = nil
	h.clock = h.clock.Add(time.Minute)
	h.build(t, nodes) // success resets
	if r := h.store.rows[fakeKey(cosmosTestTenant, azureCosmosDataPlaneSourceName, lowerResourceID(cosmos))]; r.Failures != 0 {
		t.Errorf("failures = %d after success, want 0", r.Failures)
	}
}

// The account filter of an account-scoped request is honoured.
func TestCosmosCallers_AccountFilter(t *testing.T) {
	h := newCosmosHarness()
	_, _, err := h.src.BuildFlowRelationships(nil, &core.FlowSourceBuildRequest{
		TenantID: cosmosTestTenant, CloudAccountIDs: []string{acctDev},
		ExistingNodes: []*core.DbNode{cosmosNode(acctProd, "cosmos1", nil)},
	})
	if err != nil || h.queries != 0 {
		t.Fatalf("queries = %d err = %v, want 0 for an account outside the filter", h.queries, err)
	}
}

func TestCosmosCallers_ParseRows(t *testing.T) {
	got := parseDataPlaneCallers([]cloud.LogMessage{
		{Labels: []cloud.LogLabel{{Label: "ip", Value: "10.0.0.1"}, {Label: "request_count", Value: "249"}, {Label: "failed_request_count", Value: "3"}}},
		{Labels: []cloud.LogLabel{{Label: "ip", Value: ""}}},
	})
	if len(got) != 1 || got[0].RequestCount != 249 || got[0].FailedRequestCount != 3 {
		t.Fatalf("parsed = %+v", got)
	}
}

// The query's contract, checked on the test bed on 2026-11-05.
func TestCosmosCallers_QueryShape(t *testing.T) {
	for _, want := range []string{
		"CDBDataPlaneRequests", "AzureDiagnostics", "_ResourceId", "print probe=1 | where false",
		`!in ("401", "403", "")`, "dcount(aid)", "where rk <= 50",
	} {
		if !strings.Contains(cosmosCallerQuery, want) {
			t.Errorf("query lacks %q", want)
		}
	}
	for _, reserved := range []string{" first=", " last="} {
		if strings.Contains(cosmosCallerQuery, reserved) {
			t.Errorf("query uses reserved alias %q", reserved)
		}
	}
}

// Both priority tables must agree for every CALLS source (they are separate
// maps; see the TODO in edge_priority.go).
func TestEdgePriorityTablesAgreeForCalls(t *testing.T) {
	for source := range EdgeTypePriorities[core.RelationshipCalls] {
		flow := int(GetEdgeSourcePriority(source, core.RelationshipCalls))
		central := int(core.GetEdgeSourcePriority(source, core.RelationshipCalls))
		if flow != central {
			t.Errorf("%s: flow_sources priority %d, core priority %d", source, flow, central)
		}
	}
	if GetEdgeSourcePriority(azureCosmosDataPlaneSourceName, core.RelationshipCalls) != EdgePriority9 {
		t.Errorf("%s CALLS priority = %d, want 9", azureCosmosDataPlaneSourceName,
			GetEdgeSourcePriority(azureCosmosDataPlaneSourceName, core.RelationshipCalls))
	}
}

// Every node property the caller sources read is in
// dataPlaneCallerNodeProperties, the projection contract named in the decision
// log.
func TestDataPlaneCallers_NodePropertyContract(t *testing.T) {
	declared := map[string]bool{}
	for _, p := range dataPlaneCallerNodeProperties {
		declared[p] = true
	}
	re := regexp.MustCompile(`(?:stringProp|stringSliceProp)\([a-zA-Z]+, "([a-z_]+)"\)|Properties\["([a-z_]+)"\]`)
	for _, file := range []string{"azure_dataplane_callers_resolver.go", "azure_dataplane_caller_source.go",
		"azure_cosmos_dataplane_source.go", "azure_storage_dataplane_source.go", "azure_sql_dataplane_source.go",
		"azure_mysql_dataplane_source.go", "azure_postgres_dataplane_source.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range re.FindAllStringSubmatch(string(src), -1) {
			key := m[1] + m[2]
			if !declared[key] {
				t.Errorf("%s reads node property %q, not in dataPlaneCallerNodeProperties", file, key)
			}
		}
	}
}

// An app scaled out to several instances calls from several IPs in its
// integration subnet: one edge, with the requests summed.
func TestCosmosCallers_SeveralIPsOneCallerSummed(t *testing.T) {
	sn := subnetID("s", "rg", "vnet", "snet-app")
	app := siteNode(acctProd, "app", sn, "plan")
	cosmos := cosmosNode(acctProd, "cosmos1", nil)
	h := newCosmosHarness()
	h.rows[lowerResourceID(cosmos)] = []cloud.LogMessage{callerRow("10.20.2.254", 300), callerRow("10.20.2.253", 40)}

	edges := h.build(t, []*core.DbNode{subnetNode(acctProd, sn, "10.20.2.0/24", "Microsoft.AzureCosmosDB"), app, cosmos})
	if len(edges) != 1 {
		t.Fatalf("edges = %d, want 1", len(edges))
	}
	p := edges[0].Properties
	if p["request_count"] != int64(340) || p["failed_request_count"] != int64(4) || p["client_ip"] != "10.20.2.254" {
		t.Errorf("props = %v", p)
	}
	if ips, _ := p["client_ips"].([]string); len(ips) != 2 {
		t.Errorf("client_ips = %v", p["client_ips"])
	}
}

// A Cosmos account whose query finds nothing (logs off) is queried again a day
// later, not every build.
func TestCosmosCallers_NoRowsQueriedDaily(t *testing.T) {
	cosmos := cosmosNode(acctProd, "cosmos-logs-off", nil)
	h := newCosmosHarness()
	h.build(t, []*core.DbNode{cosmos})
	h.clock = h.clock.Add(2 * time.Hour)
	h.build(t, []*core.DbNode{cosmos})
	if h.queries != 1 {
		t.Fatalf("queries = %d two hours later, want 1", h.queries)
	}
	h.clock = h.clock.Add(21 * time.Hour)
	h.build(t, []*core.DbNode{cosmos})
	if h.queries != 2 {
		t.Errorf("queries = %d after 23 h, want 2", h.queries)
	}
}

package flow_sources

import (
	"log/slog"
	"strings"
	"testing"

	"nudgebee/services/cloud"
	"nudgebee/services/knowledge_graph/core"
)

// The near-miss reason codes the Storage source writes.
const (
	storageIPPublic               = "storage_" + ipPublic
	storageIPUnreachableCandidate = "storage_" + ipUnreachableCandidate
	storageIPForeignAccount       = "storage_" + ipForeignAccount
	storageIPCrossRegion          = "storage_" + ipCrossRegion
)

func newStorageHarness() *cosmosHarness {
	return newCallerHarness(NewAzureStorageDataPlaneSource(slog.Default()).azureCallerSource)
}

const storagePrefix = "/subscriptions/s/resourcegroups/rg/providers/microsoft.storage/storageaccounts/"

func storageNode(account, name, region string, props map[string]interface{}) *core.DbNode {
	n := azNode(core.NodeTypeStorage, "AzureStorageAccount", account, storagePrefix+name, props)
	n.Properties["region"] = region
	return n
}

func regionSubnet(account, id, cidr, region string, endpoints ...string) *core.DbNode {
	n := subnetNode(account, id, cidr, endpoints...)
	n.Properties["region"] = region
	return n
}

// The test bed: a VNet-integrated app on a subnet with a same-region
// Microsoft.Storage endpoint, firewall open; a laptop and a non-VNet app
// calling from public IPs.
func TestStorageCallers_TestBedShape(t *testing.T) {
	sn := subnetID("s", "rg", "vnet-w2", "snet-appservice")
	app := siteNode(acctProd, "app-private", sn, "plan-private")
	account := storageNode(acctProd, "stcallers", "westus2", map[string]interface{}{"network_default_action": "Allow"})
	h := newStorageHarness()
	h.rows[lowerResourceID(account)] = []cloud.LogMessage{callerRow("10.20.2.254", 120), callerRow("20.190.28.116", 30)}

	edges := h.build(t, []*core.DbNode{regionSubnet(acctProd, sn, "10.20.2.0/24", "West US 2", "Microsoft.Storage"), app, account})

	e := edgeFrom(edges, app)
	if len(edges) != 1 || e == nil {
		t.Fatalf("edges = %d, want app-private CALLS stcallers", len(edges))
	}
	if e.DestinationNodeID != account.ID || e.Source != azureStorageDataPlaneSourceName ||
		e.Properties["connection_type"] != "storage_data_plane" || e.Properties["reach"] != reachServiceEndpointSubnet ||
		e.Properties["request_count"] != int64(120) {
		t.Errorf("edge = %s → %s, props %v", e.Source, e.DestinationNodeID, e.Properties)
	}
	m := h.missFor("20.190.28.116")
	if m == nil || m.ReasonCode != storageIPPublic || m.Evidence["storage_account"] != lowerResourceID(account) ||
		m.Source != azureStorageDataPlaneSourceName {
		t.Errorf("public near-miss = %+v", m)
	}
}

// Firewall on: only subnets its VNet rules name, whatever their endpoints.
func TestStorageCallers_FirewallVNetRule(t *testing.T) {
	sn := subnetID("s", "rg", "vnet-w2", "snet-appservice")
	app := siteNode(acctProd, "app-private", sn, "plan-private")
	account := storageNode(acctProd, "stcallers", "westus2", map[string]interface{}{
		"network_default_action": "Deny", "allowed_subnet_ids": []string{sn},
	})
	h := newStorageHarness()
	h.rows[lowerResourceID(account)] = []cloud.LogMessage{callerRow("10.20.2.254", 5)}

	edges := h.build(t, []*core.DbNode{regionSubnet(acctProd, sn, "10.20.2.0/24", "westus2", "Microsoft.Storage"), app, account})
	if e := edgeFrom(edges, app); e == nil || e.Properties["reach"] != reachAllowedSubnet {
		t.Fatalf("edges = %v, want reach allowed_subnet", edges)
	}
}

// Public network access disabled: service endpoints and VNet rules reach
// nothing, so a caller there is vetoed.
func TestStorageCallers_PublicAccessDisabled(t *testing.T) {
	sn := subnetID("s", "rg", "vnet-w2", "snet-appservice")
	app := siteNode(acctProd, "app-private", sn, "plan-private")
	account := storageNode(acctProd, "stcallers", "westus2", map[string]interface{}{
		"network_default_action": "Deny", "allowed_subnet_ids": []string{sn}, "public_network_access": "Disabled",
	})
	h := newStorageHarness()
	h.rows[lowerResourceID(account)] = []cloud.LogMessage{callerRow("10.20.2.254", 5)}

	edges := h.build(t, []*core.DbNode{regionSubnet(acctProd, sn, "10.20.2.0/24", "westus2", "Microsoft.Storage"), app, account})
	if len(edges) != 0 {
		t.Fatalf("edges = %d, want 0", len(edges))
	}
	if m := h.missFor("10.20.2.254"); m == nil || m.ReasonCode != storageIPUnreachableCandidate {
		t.Errorf("near-miss = %+v", m)
	}
}

// Microsoft.Storage.Global reaches an account in any region.
func TestStorageCallers_GlobalEndpointAnyRegion(t *testing.T) {
	sn := subnetID("s", "rg", "vnet-eu", "snet-app")
	app := siteNode(acctProd, "app-eu", sn, "plan")
	account := storageNode(acctProd, "stus", "eastus", nil)
	h := newStorageHarness()
	h.rows[lowerResourceID(account)] = []cloud.LogMessage{callerRow("10.30.1.4", 5)}

	edges := h.build(t, []*core.DbNode{regionSubnet(acctProd, sn, "10.30.1.0/24", "westeurope", "Microsoft.Storage.Global"), app, account})
	if e := edgeFrom(edges, app); e == nil || e.Properties["reach"] != reachServiceEndpointSubnet {
		t.Fatalf("edges = %v, want reach service_endpoint_subnet", edges)
	}
}

// A regional Microsoft.Storage endpoint in another region reaches the account
// only through the region pair, which isn't modelled: the lone candidate gets
// an edge with its own reach value and an audit row; next to any other subnet
// holding the IP it is vetoed like any unreachable one.
func TestStorageCallers_CrossRegionEndpoint(t *testing.T) {
	sn := subnetID("s", "rg", "vnet-west", "snet-app")
	other := subnetID("s", "rg", "vnet-other", "snet-same-range")
	app := siteNode(acctProd, "app-west", sn, "plan")

	t.Run("lone candidate", func(t *testing.T) {
		account := storageNode(acctProd, "steast", "eastus", nil)
		h := newStorageHarness()
		h.rows[lowerResourceID(account)] = []cloud.LogMessage{callerRow("10.40.1.4", 5)}
		edges := h.build(t, []*core.DbNode{regionSubnet(acctProd, sn, "10.40.1.0/24", "westus", "Microsoft.Storage"), app, account})
		if e := edgeFrom(edges, app); e == nil || e.Properties["reach"] != reachServiceEndpointCrossRegion {
			t.Fatalf("edges = %v, want reach service_endpoint_cross_region", edges)
		}
		if m := h.missFor("10.40.1.4"); m == nil || m.ReasonCode != storageIPCrossRegion || m.Evidence["edge_caller"] != lowerResourceID(app) {
			t.Errorf("audit row = %+v", m)
		}
	})
	t.Run("unknown subnet region", func(t *testing.T) {
		account := storageNode(acctProd, "steast", "eastus", nil)
		h := newStorageHarness()
		h.rows[lowerResourceID(account)] = []cloud.LogMessage{callerRow("10.40.1.4", 5)}
		edges := h.build(t, []*core.DbNode{subnetNode(acctProd, sn, "10.40.1.0/24", "Microsoft.Storage"), app, account})
		if e := edgeFrom(edges, app); e == nil || e.Properties["reach"] != reachServiceEndpointCrossRegion {
			t.Fatalf("edges = %v, want the cross-region state, not a same-region one", edges)
		}
	})
	t.Run("next to another subnet", func(t *testing.T) {
		account := storageNode(acctProd, "steast", "eastus", nil)
		h := newStorageHarness()
		h.rows[lowerResourceID(account)] = []cloud.LogMessage{callerRow("10.40.1.4", 5)}
		edges := h.build(t, []*core.DbNode{
			regionSubnet(acctProd, sn, "10.40.1.0/24", "westus", "Microsoft.Storage"), app,
			regionSubnet(acctProd, other, "10.40.1.0/24", "eastus"), siteNode(acctProd, "app-other", other, "plan2"),
			account,
		})
		if len(edges) != 0 {
			t.Fatalf("edges = %d, want 0", len(edges))
		}
		if m := h.missFor("10.40.1.4"); m == nil || m.ReasonCode != storageIPUnreachableCandidate {
			t.Errorf("near-miss = %+v", m)
		}
	})
	t.Run("foreign account", func(t *testing.T) {
		account := storageNode(acctDev, "steast", "eastus", nil)
		h := newStorageHarness()
		h.rows[lowerResourceID(account)] = []cloud.LogMessage{callerRow("10.40.1.4", 5)}
		edges := h.build(t, []*core.DbNode{regionSubnet(acctProd, sn, "10.40.1.0/24", "westus", "Microsoft.Storage"), app, account})
		if len(edges) != 0 {
			t.Fatalf("edges = %d, want 0", len(edges))
		}
		if m := h.missFor("10.40.1.4"); m == nil || m.ReasonCode != storageIPForeignAccount {
			t.Errorf("near-miss = %+v", m)
		}
	})
	t.Run("same region is plain service endpoint", func(t *testing.T) {
		account := storageNode(acctProd, "stwest", "West US", nil)
		h := newStorageHarness()
		h.rows[lowerResourceID(account)] = []cloud.LogMessage{callerRow("10.40.1.4", 5)}
		edges := h.build(t, []*core.DbNode{regionSubnet(acctProd, sn, "10.40.1.0/24", "westus", "Microsoft.Storage"), app, account})
		if e := edgeFrom(edges, app); e == nil || e.Properties["reach"] != reachServiceEndpointSubnet {
			t.Fatalf("edges = %v, want reach service_endpoint_subnet", edges)
		}
		if len(h.misses) != 0 {
			t.Errorf("near-misses = %v, want none", h.misses)
		}
	})
}

// Only account rows are targets: a file share node (also AzureStorageAccount)
// and Cosmos accounts aren't queried by the Storage source.
func TestStorageCallers_TargetsAccountRowsOnly(t *testing.T) {
	account := storageNode(acctProd, "stapp", "westus2", nil)
	share := azNode(core.NodeTypeStorage, "AzureStorageAccount", acctProd, storagePrefix+"stapp/fileservices/default/shares/share1", nil)
	h := newStorageHarness()
	h.build(t, []*core.DbNode{account, share, cosmosNode(acctProd, "cosmos1", nil)})
	if h.queries != 1 {
		t.Errorf("queries = %d, want 1 (the account)", h.queries)
	}
}

// The query's load-bearing parts: four tables, a probe leg that projects every
// referenced column, child rows folded to the account before summarize, IPv6
// kept whole, rejected and status-less requests dropped.
func TestStorageCallerQueryShape(t *testing.T) {
	for _, want := range []string{
		"StorageBlobLogs", "StorageQueueLogs", "StorageTableLogs", "StorageFileLogs",
		`project CallerIpAddress="", CorrelationId="", StatusCode="", UserAgentHeader="", TimeGenerated=now(), _ResourceId=""`,
		`!in ("401", "403", "", "Unknown")`,
		`replace_regex(tolower(_ResourceId), @"/(blob|queue|table|file)services/.*$", "")`,
		`CallerIpAddress startswith "["`, `countof(CallerIpAddress, ":") > 1`,
		"dcount(CorrelationId)", "where rk <= 50",
	} {
		if !strings.Contains(storageCallerQuery, want) {
			t.Errorf("query lacks %q", want)
		}
	}
	if strings.Index(storageCallerQuery, "replace_regex") > strings.Index(storageCallerQuery, "summarize") {
		t.Error("rid is folded to the account after summarize; top-N would be per child")
	}
	for _, reserved := range []string{" first=", " last="} {
		if strings.Contains(storageCallerQuery, reserved) {
			t.Errorf("query uses reserved alias %q", reserved)
		}
	}
}

func TestStorageCallers_PriorityAndToggle(t *testing.T) {
	if GetEdgeSourcePriority(azureStorageDataPlaneSourceName, core.RelationshipCalls) != EdgePriority9 {
		t.Errorf("CALLS priority = %d, want 9", GetEdgeSourcePriority(azureStorageDataPlaneSourceName, core.RelationshipCalls))
	}
}

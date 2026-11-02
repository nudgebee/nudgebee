package azure

import (
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"testing"

	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
)

// Resource ids in the mixed case Azure returns them in; inventory rows store
// them lowercased (see armRow).
const (
	testSubPrefix = "/subscriptions/00000000-0000-0000-0000-000000000001/resourceGroups/rg-app/providers"
	testVNetID    = testSubPrefix + "/Microsoft.Network/virtualNetworks/vnet-app"
	testSubnetID  = testVNetID + "/subnets/snet-app"
	testNICID     = testSubPrefix + "/Microsoft.Network/networkInterfaces/vm-01-nic"
	testNSGID     = testSubPrefix + "/Microsoft.Network/networkSecurityGroups/vm-01-nsg"
	testVMID      = testSubPrefix + "/Microsoft.Compute/virtualMachines/vm-01"
	testPIPID     = testSubPrefix + "/Microsoft.Network/publicIPAddresses/vm-01-ip"
)

// testNICProperties is a NIC's ARM `properties` object, trimmed from a real
// collector row: two ipConfigurations, the second one primary.
func testNICProperties() map[string]interface{} {
	return map[string]interface{}{
		"ipConfigurations": []interface{}{
			map[string]interface{}{
				"name": "ipconfig-secondary",
				"properties": map[string]interface{}{
					"primary":          false,
					"privateIPAddress": "10.0.0.9",
					"subnet":           map[string]interface{}{"id": testSubnetID},
				},
			},
			map[string]interface{}{
				"name": "ipconfig1",
				"properties": map[string]interface{}{
					"primary":          true,
					"privateIPAddress": "10.0.0.4",
					"subnet":           map[string]interface{}{"id": testSubnetID},
					"publicIPAddress":  map[string]interface{}{"id": testPIPID},
				},
			},
		},
		"networkSecurityGroup": map[string]interface{}{"id": testNSGID},
		"virtualMachine":       map[string]interface{}{"id": testVMID},
		"macAddress":           "00-0D-3A-00-00-01",
	}
}

func newTestSource(t *testing.T) *AzureSource {
	t.Helper()
	source, err := NewAzureSource(AzureSourceConfig{}, slog.New(slog.NewTextHandler(os.Stdout, nil)))
	if err != nil {
		t.Fatalf("NewAzureSource: %v", err)
	}
	return source
}

// armRow builds an inventory row the way the collector stores one: lowercased
// resource id and service name, the type cut to its last segment, and the full
// ARM object as meta.
func armRow(t *testing.T, id, armType, name string, props map[string]interface{}) sources.CloudResourceRow {
	t.Helper()
	meta, err := json.Marshal(map[string]interface{}{
		"id": id, "name": name, "type": armType, "location": "eastus", "properties": props,
	})
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	lowerID := strings.ToLower(id)
	return sources.CloudResourceRow{
		ID: name, ResourceID: lowerID, ARN: lowerID, Name: name,
		Type: strings.ToLower(armType[strings.LastIndex(armType, "/")+1:]), ServiceName: strings.ToLower(armType),
		CloudProvider: "Azure", Region: "eastus", Tenant: "tenant-1", Account: "acc-1", IsActive: true,
		Meta: meta, Tags: json.RawMessage(`{}`),
	}
}

func TestAzureExtractNICMetadata_ARMShape(t *testing.T) {
	source := newTestSource(t)
	properties := map[string]interface{}{}

	source.extractNICMetadata(properties, testNICProperties())

	want := map[string]string{
		"private_ip":     "10.0.0.4", // the primary ipConfiguration, not the first
		"subnet_id":      strings.ToLower(testSubnetID),
		"vnet_id":        strings.ToLower(testVNetID),
		"public_ip_id":   strings.ToLower(testPIPID),
		"nsg_id":         strings.ToLower(testNSGID),
		"attached_vm_id": strings.ToLower(testVMID),
	}
	for key, value := range want {
		if properties[key] != value {
			t.Errorf("%s = %v, want %q", key, properties[key], value)
		}
	}
}

func TestAzureExtractNICMetadata_FirstConfigWhenNoneIsPrimary(t *testing.T) {
	source := newTestSource(t)
	properties := map[string]interface{}{}
	meta := map[string]interface{}{
		"ipConfigurations": []interface{}{
			map[string]interface{}{"properties": map[string]interface{}{"privateIPAddress": "10.0.0.7"}},
			map[string]interface{}{"properties": map[string]interface{}{"privateIPAddress": "10.0.0.8"}},
		},
	}

	source.extractNICMetadata(properties, meta)

	if properties["private_ip"] != "10.0.0.7" {
		t.Errorf("private_ip = %v, want 10.0.0.7", properties["private_ip"])
	}
	if _, ok := properties["subnet_id"]; ok {
		t.Errorf("subnet_id set with no subnet reference: %v", properties["subnet_id"])
	}
}

// Reading the network placement must not move the NIC node: its id comes from
// the resource id alone.
func TestAzureNICNodeID_StableWithARMMeta(t *testing.T) {
	helper := NewAzureSourceTestHelper(newTestSource(t))
	req := &core.SourceBuildRequest{TenantID: "tenant-1", CloudAccountID: "acc-1"}
	nicType := "Microsoft.Network/networkInterfaces"

	withMeta, _ := helper.ConvertResourcesToGraph(nil, []sources.CloudResourceRow{
		armRow(t, testNICID, nicType, "vm-01-nic", testNICProperties()),
	}, req)
	withoutMeta, _ := helper.ConvertResourcesToGraph(nil, []sources.CloudResourceRow{
		armRow(t, testNICID, nicType, "vm-01-nic", map[string]interface{}{}),
	}, req)

	if len(withMeta) != 1 || len(withoutMeta) != 1 {
		t.Fatalf("nodes = %d / %d, want 1 / 1", len(withMeta), len(withoutMeta))
	}
	if withMeta[0].ID != withoutMeta[0].ID {
		t.Errorf("NIC node id changed with network metadata: %s vs %s", withMeta[0].ID, withoutMeta[0].ID)
	}
	if withMeta[0].NodeType != core.NodeTypeNetworkInterface {
		t.Errorf("node type = %s, want NetworkInterface", withMeta[0].NodeType)
	}
}

// The VM's and NIC's network edges come from the inventory rows alone; the
// build makes no cloud CLI call (reqCtx is nil, so any call would fail).
func TestAzureConvertResourcesToGraph_ARMNetworkWithoutCLI(t *testing.T) {
	helper := NewAzureSourceTestHelper(newTestSource(t))
	req := &core.SourceBuildRequest{TenantID: "tenant-1", CloudAccountID: "acc-1"}

	rows := []sources.CloudResourceRow{
		armRow(t, testVNetID, "Microsoft.Network/virtualNetworks", "vnet-app", map[string]interface{}{
			"addressSpace": map[string]interface{}{"addressPrefixes": []interface{}{"10.0.0.0/16"}},
			"subnets": []interface{}{map[string]interface{}{
				"id": testSubnetID, "name": "snet-app",
				"properties": map[string]interface{}{"addressPrefix": "10.0.0.0/24"},
			}},
		}),
		armRow(t, testNICID, "Microsoft.Network/networkInterfaces", "vm-01-nic", testNICProperties()),
		armRow(t, testNSGID, "Microsoft.Network/networkSecurityGroups", "vm-01-nsg", map[string]interface{}{
			"networkInterfaces": []interface{}{map[string]interface{}{"id": testNICID}},
			"securityRules":     []interface{}{},
		}),
		armRow(t, testVMID, "Microsoft.Compute/virtualMachines", "vm-01", map[string]interface{}{
			"hardwareProfile": map[string]interface{}{"vmSize": "Standard_B2s"},
			"networkProfile": map[string]interface{}{
				"networkInterfaces": []interface{}{map[string]interface{}{"id": testNICID}},
			},
		}),
		armRow(t, testPIPID, "Microsoft.Network/publicIPAddresses", "vm-01-ip", map[string]interface{}{
			"ipAddress":       "203.0.113.10",
			"ipConfiguration": map[string]interface{}{"id": testNICID + "/ipConfigurations/ipconfig1"},
		}),
	}

	nodes, edges := helper.ConvertResourcesToGraph(nil, rows, req)

	byID := map[string]*core.DbNode{}
	byName := map[string]*core.DbNode{}
	for _, n := range nodes {
		byID[n.ID] = n
		if name, _ := n.Properties["name"].(string); name != "" {
			byName[name] = n
		}
	}
	type triple struct{ src, rel, dst string }
	got := map[triple]bool{}
	for _, e := range edges {
		src, dst := byID[e.SourceNodeID], byID[e.DestinationNodeID]
		if src == nil || dst == nil {
			continue
		}
		srcName, _ := src.Properties["name"].(string)
		dstName, _ := dst.Properties["name"].(string)
		got[triple{srcName, string(e.RelationshipType), dstName}] = true
	}

	for _, want := range []triple{
		{"vm-01-nic", string(core.RelationshipHostedOn), "snet-app"},
		{"vm-01", string(core.RelationshipHostedOn), "snet-app"},
		{"vm-01", string(core.RelationshipHostedOn), "vnet-app"},
		{"vm-01-nsg", string(core.RelationshipProtects), "vm-01"},
		{"vm-01-nsg", string(core.RelationshipProtects), "vm-01-nic"},
		{"vm-01", string(core.RelationshipAssociatedWith), "vm-01-nic"},
		{"vm-01-ip", string(core.RelationshipAssociatedWith), "vm-01-nic"},
	} {
		if !got[want] {
			t.Errorf("missing edge %s -%s-> %s", want.src, want.rel, want.dst)
		}
	}

	vm := byName["vm-01"]
	if vm == nil {
		t.Fatal("no vm-01 node")
	}
	for key, value := range map[string]string{
		"subnet_id":  strings.ToLower(testSubnetID),
		"vnet_id":    strings.ToLower(testVNetID),
		"private_ip": "10.0.0.4",
	} {
		if vm.Properties[key] != value {
			t.Errorf("vm %s = %v, want %q", key, vm.Properties[key], value)
		}
	}
	for _, n := range nodes {
		if n.Properties["inferred"] == true && n.NodeType != core.NodeTypeSubnet {
			t.Errorf("unexpected inferred %s node %v", n.NodeType, n.Properties["name"])
		}
	}
}

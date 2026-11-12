package selfhosted

import (
	"testing"

	"nudgebee/services/knowledge_graph/core"
)

func declareVM(t *testing.T, in core.ManualNodeInput) *core.DbNode {
	t.Helper()
	b, ok := core.ManualNodeBuilderFor("SelfHosted")
	if !ok {
		t.Fatal("no manual node builder registered for SelfHosted accounts")
	}
	node, err := b.Build(in)
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	return node
}

func vmInput(name string) core.ManualNodeInput {
	return core.ManualNodeInput{TenantID: testTenant, CloudAccountID: testVMAccount, CloudProvider: "SelfHosted",
		SpecificType: SpecificTypeSelfHostedVM, Name: name}
}

// The declare form offers one kind, keyed by the host name, and only
// properties a person can know: every one must be in the type's schema, and
// none may be a scan result or a field the builder stamps.
func TestManualNode_SelfHostedKind(t *testing.T) {
	b, _ := core.ManualNodeBuilderFor("SelfHosted")
	kinds := b.Kinds()
	if len(kinds) != 1 || kinds[0].SpecificType != SpecificTypeSelfHostedVM || kinds[0].NodeType != core.NodeTypeComputeInstance {
		t.Fatalf("kinds = %+v, want the one SelfHostedVM ComputeInstance kind", kinds)
	}
	k := kinds[0]
	if len(k.KeyFields) != 1 || k.KeyFields[0].Name != core.ManualNodeFieldName || !k.KeyFields[0].Required {
		t.Errorf("key fields = %+v, want the host name only, required", k.KeyFields)
	}
	inSchema := map[string]bool{}
	for _, p := range core.SchemaProperties(SpecificTypeSelfHostedVM) {
		inSchema[p.Name] = true
	}
	scanOnly := map[string]bool{"nb_resource_id": true, "host_kind": true, "instance_provider": true, "instance_id": true,
		"package_count": true, "finding_count": true, "scan_status": true, "scanned_at": true}
	for _, p := range k.Properties {
		if !inSchema[p.Name] {
			t.Errorf("property %q is not a declarable SelfHostedVM schema property", p.Name)
		}
		if scanOnly[p.Name] {
			t.Errorf("property %q is a scan result and must not be declarable", p.Name)
		}
	}
}

// A declared VM is keyed by its name through the same key function as a
// scanned host, so a scan row whose resource id is that name would be the same
// node. A scanner's own vm-<ip> host is a different node: it is flagged as a
// possible duplicate and merged, never adopted (manual_node.go explains why).
func TestManualNode_SelfHostedKeyedByName(t *testing.T) {
	declared := declareVM(t, vmInput("  ad-vm-01 "))

	sameKey := ConvertHostRows([]HostRow{{ResourceID: "ad-vm-01", Name: "ad-vm-01", Region: "global", ScannedAt: testScannedAt}},
		testTenant, testVMAccount)
	if len(sameKey) != 1 || sameKey[0].UniqueKey != declared.UniqueKey || sameKey[0].ID != declared.ID {
		t.Fatalf("declared key %s (%s) differs from the source's for the same host", declared.UniqueKey, declared.ID)
	}
	scanned := ConvertHostRows([]HostRow{{ResourceID: "vm-10.0.0.4", Name: "10.0.0.4", Region: "global", ScannedAt: testScannedAt}},
		testTenant, testVMAccount)
	if scanned[0].ID == declared.ID {
		t.Error("a declared VM must not take the id of the scanner's vm-<ip> host")
	}

	if declared.NodeType != core.NodeTypeComputeInstance || declared.SpecificType != SpecificTypeSelfHostedVM ||
		declared.CloudAccountID != testVMAccount {
		t.Errorf("%s/%s in account %s, want ComputeInstance/SelfHostedVM in the VM account",
			declared.NodeType, declared.SpecificType, declared.CloudAccountID)
	}
	want := map[string]interface{}{"name": "ad-vm-01", "region": "global", "host_kind": HostKindOnPrem}
	for k, v := range want {
		if declared.Properties[k] != v {
			t.Errorf("%s = %v, want %v", k, declared.Properties[k], v)
		}
	}
	// No inventory row and no scan: nothing that claims one.
	for _, k := range []string{"nb_resource_id", "resource_id", "scanned_at", "scan_status"} {
		if _, ok := declared.Properties[k]; ok {
			t.Errorf("declared VM carries %s, which only a scanned host has", k)
		}
	}
}

func TestManualNode_SelfHostedRefusals(t *testing.T) {
	b, _ := core.ManualNodeBuilderFor("SelfHosted")
	for name, in := range map[string]core.ManualNodeInput{
		"no name": vmInput("  "),
		"wrong type": func() core.ManualNodeInput {
			in := vmInput("db-02")
			in.SpecificType = "AzureVirtualMachine"
			return in
		}(),
		"namespace": func() core.ManualNodeInput { in := vmInput("db-02"); in.Namespace = "prod"; return in }(),
		"region":    func() core.ManualNodeInput { in := vmInput("db-02"); in.Region = "eastus"; return in }(),
		"network": func() core.ManualNodeInput {
			in := vmInput("db-02")
			in.Network = &core.ManualNodeNetwork{ResourceID: "vnet-1", Name: "vnet-1"}
			return in
		}(),
	} {
		if _, err := b.Build(in); err == nil {
			t.Errorf("%s: expected a refusal", name)
		}
	}
	// The region a VM is keyed in may be sent explicitly.
	global := vmInput("db-02")
	global.Region = "global"
	if _, err := b.Build(global); err != nil {
		t.Errorf("region global refused: %v", err)
	}
}

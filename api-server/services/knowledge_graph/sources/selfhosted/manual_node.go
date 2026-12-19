package selfhosted

import (
	"fmt"
	"strings"

	"nudgebee/services/knowledge_graph/core"
)

// Declaring a VM in a self-hosted VM account by hand.
//
// For hosts no proxy agent scans (no agent installed, or out of its reach), so
// they and the links between them can still sit in the graph, inside the
// account their alerts arrive on, where the event lookups search.
//
// A declared VM is keyed by its NAME. That differs from the cloud builders on
// purpose: a host the scanner finds on its own is keyed vm-<ip> and named by
// its IP (vmpackage findOrCreateVMResource), while alerts and both event
// lookups name a host by its hostname. Keying a declaration vm-<ip> would let
// a later scan adopt it, renaming the node to its IP and losing every alert
// match. A same-named scanned host is flagged possible_duplicate instead, and
// Merge moves the declared links onto it (manual_node_repository.go).
//
// No nb_resource_id or scan fields: a declaration has no inventory row and no
// scan, and the change detector only proposes deletes for nodes whose
// nb_resource_id is a real inventory row.

// manualVMRegion is the region of a declared VM: the one vmpackage gives every
// host it sweeps (cloud_resourses.region 'global').
const manualVMRegion = "global"

// manualVMKind is the one declarable kind. Its properties are the ones a user
// can know about a host; the rest of the schema is written by a scan.
var manualVMKind = core.ManualNodeKind{
	SpecificType: SpecificTypeSelfHostedVM,
	NodeType:     core.NodeTypeComputeInstance,
	KeyFields: []core.ManualNodeField{{
		Name:     core.ManualNodeFieldName,
		Label:    "Host name",
		Hint:     "Exactly as your alert emails name the host, e.g. ad-vm-01: alerts are matched to it by this name",
		Required: true,
	}},
	Properties: []core.ManualNodeProperty{
		{Name: "os_family"}, {Name: "os_version"}, {Name: "private_ip"}, {Name: "public_ip"},
	},
}

type selfHostedManualNodeBuilder struct{}

// Kinds implements core.ManualNodeBuilder.
func (selfHostedManualNodeBuilder) Kinds() []core.ManualNodeKind {
	return []core.ManualNodeKind{manualVMKind}
}

// Build implements core.ManualNodeBuilder.
func (selfHostedManualNodeBuilder) Build(in core.ManualNodeInput) (*core.DbNode, error) {
	if in.SpecificType != SpecificTypeSelfHostedVM {
		return nil, fmt.Errorf("resources of type %q cannot be declared in a VM account", in.SpecificType)
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		return nil, fmt.Errorf("host name is required")
	}
	if in.Network != nil || strings.TrimSpace(in.Namespace) != "" {
		return nil, fmt.Errorf("a VM is keyed by its host name only; leave the network and namespace empty")
	}
	// The declaration row stores the region it was sent; anything but the one
	// the node is keyed in would make the two disagree.
	if r := strings.TrimSpace(in.Region); r != "" && !strings.EqualFold(r, manualVMRegion) {
		return nil, fmt.Errorf("a VM in a VM account has no region; leave it empty")
	}
	props := map[string]interface{}{
		"specific_type": SpecificTypeSelfHostedVM,
		"name":          name,
		"region":        manualVMRegion,
		"host_kind":     HostKindOnPrem,
	}
	return core.NewNode(core.NodeTypeComputeInstance, hostUniqueKey(in.CloudAccountID, manualVMRegion, name),
		props, in.TenantID, in.CloudAccountID, sourceName), nil
}

func init() {
	// The key is cloud_accounts.cloud_provider, which VM accounts carry as
	// "SelfHosted" (account.AccountProviderSelfHosted).
	core.RegisterManualNodeBuilder("SelfHosted", selfHostedManualNodeBuilder{})
}

package core

import (
	"reflect"
	"slices"
	"testing"

	kgmodels "nudgebee/services/knowledge_graph/models"
	"nudgebee/services/security"
)

// countingFlowSource records whether a build ran it.
type countingFlowSource struct {
	MockFlowSource
	runs int
}

func (c *countingFlowSource) BuildFlowRelationships(ctx *security.RequestContext, req *FlowSourceBuildRequest) ([]*DbEdge, []*DbNode, error) {
	c.runs++
	return nil, nil, nil
}

func newSwitchTestService(t *testing.T) (*Service, map[string]*countingFlowSource) {
	t.Helper()
	service := NewService(newTestRequestContext(), nil, nil)
	sources := map[string]*countingFlowSource{}
	for _, name := range []string{"aws-vpc-flow", "azure-vnet-flow", "ebpf", "manual"} {
		src := &countingFlowSource{MockFlowSource: MockFlowSource{name: name, enabled: true, category: FlowSourceCategoryNetworking}}
		if err := service.RegisterFlowSource(src); err != nil {
			t.Fatal(err)
		}
		sources[name] = src
	}
	return service, sources
}

func TestSwitchableFlowSourceDefaults(t *testing.T) {
	if !SwitchableFlowSourceDefault("aws-vpc-flow") || SwitchableFlowSourceDefault("azure-vnet-flow") {
		t.Error("defaults: want AWS VPC flow logs on and Azure VNet flow logs off")
	}
	// A tenant with no saved switch, or no filter row at all, gets the defaults.
	for _, f := range []*kgmodels.KnowledgeGraphTenantFilter{nil, {}, {Filters: map[string]interface{}{}}} {
		if got := FilterSwitchedOnFlowSources(f); !reflect.DeepEqual(got, []string{"aws-vpc-flow"}) {
			t.Errorf("FilterSwitchedOnFlowSources(%+v) = %v, want the defaults", f, got)
		}
	}
}

func TestFilterSwitchedOnFlowSourcesReadsSavedSwitches(t *testing.T) {
	f := &kgmodels.KnowledgeGraphTenantFilter{Filters: map[string]interface{}{
		// As read back from the JSONB. A non-bool value keeps the default.
		FilterKeyFlowSourceSwitches: map[string]interface{}{"aws-vpc-flow": false, "azure-vnet-flow": true, "ebpf": true},
	}}
	if got := FilterSwitchedOnFlowSources(f); !reflect.DeepEqual(got, []string{"azure-vnet-flow"}) {
		t.Errorf("switched on = %v, want azure only", got)
	}
	f.Filters[FilterKeyFlowSourceSwitches] = map[string]interface{}{"aws-vpc-flow": "no"}
	if got := FilterSwitchedOnFlowSources(f); !reflect.DeepEqual(got, []string{"aws-vpc-flow"}) {
		t.Errorf("non-bool switch → %v, want the default", got)
	}
	// What a save stores reads back as saved, defaults included.
	f.Filters[FilterKeyFlowSourceSwitches] = flowSourceSwitches(nil)
	if got := FilterSwitchedOnFlowSources(f); len(got) != 0 {
		t.Errorf("both switched off → %v, want none", got)
	}
}

func TestSwitchableFlowSourcesAreNotDefaults(t *testing.T) {
	service, _ := newSwitchTestService(t)
	if got := service.defaultEnabledFlowSources(); !reflect.DeepEqual(got, []string{"ebpf", "manual"}) {
		t.Errorf("defaults = %v, want the switchable sources left out", got)
	}
}

func TestSelectFlowSourcesHonoursSwitches(t *testing.T) {
	service, _ := newSwitchTestService(t)
	// What a build runs without any switchable source: the list plus the
	// always-on sources.
	base := func(names ...string) []string { return applyAlwaysOnFlowSources(names) }
	cases := []struct {
		name string
		req  BuildRequest
		want []string
	}{
		{"full build, nothing switched on", BuildRequest{}, base("ebpf", "manual")},
		{"full build, AWS switched on", BuildRequest{SwitchedOnFlowSources: []string{"aws-vpc-flow"}}, append(base("ebpf", "manual"), "aws-vpc-flow")},
		{"full build, coverage list naming a source not switched on",
			BuildRequest{FlowSources: []string{"ebpf", "azure-vnet-flow"}}, base("ebpf")},
		{"partial build asking for a source not switched on",
			BuildRequest{Partial: true, FlowSources: []string{"aws-vpc-flow"}}, base()},
		{"partial build asking for a switched-on source",
			BuildRequest{Partial: true, FlowSources: []string{"aws-vpc-flow"}, SwitchedOnFlowSources: []string{"aws-vpc-flow"}}, base("aws-vpc-flow")},
		{"partial build asking for nothing runs nothing", BuildRequest{Partial: true, SwitchedOnFlowSources: []string{"aws-vpc-flow"}}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := service.selectFlowSources(&tc.req); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("selectFlowSources = %v, want %v", got, tc.want)
			}
		})
	}
	for _, name := range SwitchableFlowSourceNames() {
		if slices.Contains(AlwaysOnFlowSources(), name) {
			t.Errorf("%q is switched per tenant, so it must not be always-on", name)
		}
	}
}

// buildFlowRelationships is reachable without selectFlowSources, so it must
// enforce the switches itself.
func TestBuildFlowRelationshipsSkipsSourcesNotSwitchedOn(t *testing.T) {
	service, sources := newSwitchTestService(t)
	_, _, _ = service.buildFlowRelationships(newTestRequestContext(), &BuildRequest{TenantID: "t",
		FlowSources: []string{"aws-vpc-flow", "azure-vnet-flow", "ebpf"}, SwitchedOnFlowSources: []string{"azure-vnet-flow"}}, nil)
	if sources["aws-vpc-flow"].runs != 0 {
		t.Error("aws-vpc-flow ran though switched off")
	}
	if sources["azure-vnet-flow"].runs != 1 || sources["ebpf"].runs != 1 {
		t.Errorf("runs: azure=%d ebpf=%d, want 1 each", sources["azure-vnet-flow"].runs, sources["ebpf"].runs)
	}
}

// Switchable sources must never be in the coverage universe: an empty (= all)
// coverage list would otherwise switch them on, and unticking coverage would
// be a second way to switch them off.
func TestToggleableFlowSourcesExcludesSwitchable(t *testing.T) {
	for _, name := range toggleableFlowSources {
		if IsSwitchableFlowSource(name) {
			t.Errorf("switchable flow source %q must not be in toggleableFlowSources", name)
		}
	}
}

func TestUpsertRejectsSwitchMixups(t *testing.T) {
	repo := NewFilterRepository(nil, nil)
	const tenant = "00000000-0000-0000-0000-000000000001"
	if _, err := repo.UpsertDefaultFilterForTenant(newTestRequestContext(), tenant, nil, []string{"ebpf", "aws-vpc-flow"}, nil); err == nil {
		t.Error("a switchable source in flow_sources must be refused")
	}
	if _, err := repo.UpsertDefaultFilterForTenant(newTestRequestContext(), tenant, nil, nil, []string{"ebpf"}); err == nil {
		t.Error("a non-switchable source in switched_on_flow_sources must be refused")
	}
}

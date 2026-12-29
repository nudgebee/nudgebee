package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestImpactSummaryRetainNodesRecounts(t *testing.T) {
	s := &ImpactSummary{
		Dependents: []ImpactedService{
			{NodeID: "a", NodeType: NodeTypeWorkload, Environment: "production"},
			{NodeID: "b", NodeType: NodeTypeWorkload, Environment: "production"},
		},
		DependentCount:           2,
		ProductionDependents:     2,
		DownstreamDependencies:   []ImpactedService{{NodeID: "c"}},
		DownstreamCount:          1,
		InfrastructureDependents: []ImpactedService{{NodeID: "d", NodeType: NodeTypeComputeInstance}},
		InfrastructureCount:      1,
		HostedWorkloads:          []ImpactedService{{NodeID: "e"}},
		HostedWorkloadCount:      1,
		Truncated:                true,
	}
	s.RetainNodes(func(id string) bool { return id != "b" && id != "c" })

	assert.Len(t, s.Dependents, 1)
	assert.Equal(t, 1, s.DependentCount)
	assert.Equal(t, 1, s.ProductionDependents)
	assert.Empty(t, s.DownstreamDependencies)
	assert.Equal(t, 0, s.DownstreamCount)
	assert.Equal(t, 1, s.InfrastructureCount)
	assert.Equal(t, 1, s.HostedWorkloadCount)
	assert.Equal(t, map[NodeType]int{NodeTypeWorkload: 1, NodeTypeComputeInstance: 1}, s.DependentsByType)
	assert.True(t, s.Truncated, "trimming a list cannot un-truncate the walk")
}

func TestImpactSummaryRetainNodesKeepsCountsWhenNothingDropped(t *testing.T) {
	s := &ImpactSummary{
		Dependents:     []ImpactedService{{NodeID: "a"}},
		DependentCount: 7,
	}
	s.RetainNodes(func(string) bool { return true })
	assert.Equal(t, 7, s.DependentCount)
}

func TestKeepAccountGraph(t *testing.T) {
	g := KnowledgeGraph{
		Nodes: []KgNode{
			{ID: "a1", CloudAccountID: "acct-a"},
			{ID: "b1", CloudAccountID: "acct-b"},
			{ID: "org", CloudAccountID: "tenant-1"},
			{ID: "none"},
			{ID: "integ", CloudAccountID: "integration-x"},
		},
		Edges: []KgEdge{
			{ID: "a1-b1", SourceNodeID: "a1", DestinationNodeID: "b1"},
			{ID: "a1-org", SourceNodeID: "a1", DestinationNodeID: "org"},
			{ID: "org-integ", SourceNodeID: "org", DestinationNodeID: "integ"},
		},
	}
	isAccount := func(id string) bool { return id == "acct-a" || id == "acct-b" }
	got := keepAccountGraph(g, "tenant-1", "acct-a", isAccount)

	var nodes, edges []string
	for _, n := range got.Nodes {
		nodes = append(nodes, n.ID)
	}
	for _, e := range got.Edges {
		edges = append(edges, e.ID)
	}
	assert.Equal(t, []string{"a1", "org", "none", "integ"}, nodes)
	assert.Equal(t, []string{"a1-org", "org-integ"}, edges)
}

package api

import (
	"testing"

	"nudgebee/services/knowledge_graph/core"

	"github.com/stretchr/testify/assert"
)

func kgTestGraph() core.KnowledgeGraphSlim {
	return core.KnowledgeGraphSlim{
		Nodes: []core.KgNodeSlim{
			{ID: "a1", AccountID: "acct-a"},
			{ID: "a2", AccountID: "acct-a"},
			{ID: "b1", AccountID: "acct-b"},
			{ID: "c1", AccountID: "acct-c"},
			{ID: "shared"},
		},
		Edges: []core.KgEdgeSlim{
			{ID: "a1-a2", SourceNodeID: "a1", DestinationNodeID: "a2"},
			{ID: "a1-b1", SourceNodeID: "a1", DestinationNodeID: "b1"},
			{ID: "a1-c1", SourceNodeID: "a1", DestinationNodeID: "c1"},
			{ID: "a2-shared", SourceNodeID: "a2", DestinationNodeID: "shared"},
			{ID: "shared-b1", SourceNodeID: "shared", DestinationNodeID: "b1"},
		},
	}
}

func kgIDs(g core.KnowledgeGraphSlim) ([]string, []string) {
	var nodes, edges []string
	for _, n := range g.Nodes {
		nodes = append(nodes, n.ID)
	}
	for _, e := range g.Edges {
		edges = append(edges, e.ID)
	}
	return nodes, edges
}

// kgFlag mirrors tenant.MayCross with the flag on or off.
func kgFlag(on bool) func(from, to string) bool {
	return func(from, to string) bool { return from == to || on }
}

// The reader can see accounts a and b, not c.
func readsAB(acc string) bool { return acc == "acct-a" || acc == "acct-b" }

func TestKGAccountScope_HidesUnreadableAccountsWithFlagOn(t *testing.T) {
	s := kgAccountScope{canRead: readsAB, mayCross: kgFlag(true)}
	nodes, edges := kgIDs(s.filterSlimGraph(kgTestGraph(), []string{"a1"}))
	assert.Equal(t, []string{"a1", "a2", "b1", "shared"}, nodes, "account c is not readable")
	assert.Equal(t, []string{"a1-a2", "a1-b1", "a2-shared", "shared-b1"}, edges)
}

func TestKGAccountScope_StopsAtSeedAccountWithFlagOff(t *testing.T) {
	s := kgAccountScope{canRead: readsAB, mayCross: kgFlag(false)}
	nodes, edges := kgIDs(s.filterSlimGraph(kgTestGraph(), []string{"a1"}))
	assert.Equal(t, []string{"a1", "a2", "shared"}, nodes, "only the seed's account and tenant-level nodes")
	assert.Equal(t, []string{"a1-a2", "a2-shared"}, edges)
}

func TestKGAccountScope_NoSeedsDropsCrossAccountEdgesWithFlagOff(t *testing.T) {
	s := kgAccountScope{canRead: readsAB, mayCross: kgFlag(false)}
	nodes, edges := kgIDs(s.filterSlimGraph(kgTestGraph(), nil))
	assert.Equal(t, []string{"a1", "a2", "b1", "shared"}, nodes)
	assert.Equal(t, []string{"a1-a2", "a2-shared", "shared-b1"}, edges, "no edge joins two accounts")
}

func TestKGAccountScope_FilterSearchNodes(t *testing.T) {
	s := kgAccountScope{canRead: readsAB, mayCross: kgFlag(true)}
	resp := &core.SearchNodesResponse{
		Nodes: []core.SearchNodeResult{
			{ID: "a1", CloudAccountID: "acct-a"},
			{ID: "c1", CloudAccountID: "acct-c"},
			{ID: "shared"},
		},
		TotalCount: 10,
	}
	s.filterSearchNodes(resp)
	var ids []string
	for _, n := range resp.Nodes {
		ids = append(ids, n.ID)
	}
	assert.Equal(t, []string{"a1", "shared"}, ids)
	assert.Equal(t, 9, resp.TotalCount)
}

func TestKGAccountScope_SingleAccountNeverReadsFlag(t *testing.T) {
	s := kgAccountScope{canRead: readsAB, mayCross: func(from, to string) bool {
		if from != to {
			t.Fatal("flag read for a one-account result")
		}
		return true
	}}
	g := core.KnowledgeGraphSlim{
		Nodes: []core.KgNodeSlim{{ID: "a1", AccountID: "acct-a"}, {ID: "a2", AccountID: "acct-a"}, {ID: "shared"}},
		Edges: []core.KgEdgeSlim{{ID: "a1-a2", SourceNodeID: "a1", DestinationNodeID: "a2"}},
	}
	nodes, edges := kgIDs(s.filterSlimGraph(g, []string{"a1"}))
	assert.Equal(t, []string{"a1", "a2", "shared"}, nodes)
	assert.Equal(t, []string{"a1-a2"}, edges)
}

func TestKGAccountScope_TenantLevelSeedKeepsNoAccountWithFlagOff(t *testing.T) {
	s := kgAccountScope{canRead: readsAB, mayCross: kgFlag(false)}
	nodes, edges := kgIDs(s.filterSlimGraph(kgTestGraph(), []string{"shared"}))
	assert.Equal(t, []string{"shared"}, nodes, "a seed in no account does not open every readable account")
	assert.Empty(t, edges)
}

// tenantLevelGraph has a node stored under the tenant id and one under an integration id.
func tenantLevelGraph() core.KnowledgeGraphSlim {
	return core.KnowledgeGraphSlim{
		Nodes: []core.KgNodeSlim{
			{ID: "a1", AccountID: "acct-a"},
			{ID: "b1", AccountID: "acct-b"},
			{ID: "db", AccountID: "tenant-1"},
			{ID: "repo", AccountID: "integration-gh"},
		},
		Edges: []core.KgEdgeSlim{
			{ID: "a1-db", SourceNodeID: "a1", DestinationNodeID: "db"},
			{ID: "repo-a1", SourceNodeID: "repo", DestinationNodeID: "a1"},
			{ID: "repo-b1", SourceNodeID: "repo", DestinationNodeID: "b1"},
		},
	}
}

func isCloudAccount(id string) bool { return id == "acct-a" || id == "acct-b" || id == "acct-c" }

// Even a tenant admin's canRead refuses ids that are not cloud accounts.
func readsAccountsOnly(acc string) bool { return isCloudAccount(acc) }

func TestKGAccountScope_TenantAndIntegrationNodesAreTenantLevelWithFlagOn(t *testing.T) {
	s := kgAccountScope{canRead: readsAccountsOnly, mayCross: kgFlag(true), isAccount: isCloudAccount}
	nodes, edges := kgIDs(s.filterSlimGraph(tenantLevelGraph(), []string{"a1"}))
	assert.Equal(t, []string{"a1", "b1", "db", "repo"}, nodes)
	assert.Equal(t, []string{"a1-db", "repo-a1", "repo-b1"}, edges)
}

func TestKGAccountScope_TenantAndIntegrationNodesStayWithFlagOff(t *testing.T) {
	s := kgAccountScope{canRead: readsAccountsOnly, mayCross: kgFlag(false), isAccount: isCloudAccount}
	nodes, edges := kgIDs(s.filterSlimGraph(tenantLevelGraph(), []string{"a1"}))
	assert.Equal(t, []string{"a1", "db", "repo"}, nodes, "tenant-level nodes stay; another account's node does not")
	assert.Equal(t, []string{"a1-db", "repo-a1"}, edges)
}

func TestKGAccountScope_TenantLevelNodeSeedWithFlagOff(t *testing.T) {
	s := kgAccountScope{canRead: readsAccountsOnly, mayCross: kgFlag(false), isAccount: isCloudAccount}
	nodes, edges := kgIDs(s.filterSlimGraph(tenantLevelGraph(), []string{"repo"}))
	assert.Equal(t, []string{"db", "repo"}, nodes, "a tenant-level seed does not open every account")
	assert.Empty(t, edges)
}

func TestKGAccountScope_SearchKeepsTenantAndIntegrationNodes(t *testing.T) {
	for _, flag := range []bool{true, false} {
		s := kgAccountScope{canRead: readsAccountsOnly, mayCross: kgFlag(flag), isAccount: isCloudAccount}
		resp := &core.SearchNodesResponse{
			Nodes: []core.SearchNodeResult{
				{ID: "db", CloudAccountID: "tenant-1"},
				{ID: "repo", CloudAccountID: "integration-gh"},
				{ID: "a1", CloudAccountID: "acct-a"},
			},
			TotalCount: 3,
		}
		s.filterSearchNodes(resp)
		var ids []string
		for _, n := range resp.Nodes {
			ids = append(ids, n.ID)
		}
		assert.Equal(t, []string{"db", "repo", "a1"}, ids, "flag=%v", flag)
		assert.Equal(t, 3, resp.TotalCount)
	}
}

func TestKGAccountScope_TenantLevelSeedIntoOneAccountReadsFlag(t *testing.T) {
	g := core.KnowledgeGraphSlim{
		Nodes: []core.KgNodeSlim{{ID: "repo", AccountID: "integration-gh"}, {ID: "a1", AccountID: "acct-a"}},
		Edges: []core.KgEdgeSlim{{ID: "repo-a1", SourceNodeID: "repo", DestinationNodeID: "a1"}},
	}
	off := kgAccountScope{canRead: readsAccountsOnly, mayCross: kgFlag(false), isAccount: isCloudAccount}
	nodes, edges := kgIDs(off.filterSlimGraph(g, []string{"repo"}))
	assert.Equal(t, []string{"repo"}, nodes, "same answer as with two accounts in the result")
	assert.Empty(t, edges)

	on := kgAccountScope{canRead: readsAccountsOnly, mayCross: kgFlag(true), isAccount: isCloudAccount}
	nodes, edges = kgIDs(on.filterSlimGraph(g, []string{"repo"}))
	assert.Equal(t, []string{"repo", "a1"}, nodes)
	assert.Equal(t, []string{"repo-a1"}, edges)
}

func TestKGAccountScope_SeedsReachOnlyAccountsMayCrossAllows(t *testing.T) {
	// a may reach b but not c: a pair-level answer, as a future account grouping would give.
	mayCross := func(from, to string) bool { return from == to || (from == "acct-a" && to == "acct-b") }
	s := kgAccountScope{canRead: isCloudAccount, mayCross: mayCross}
	nodes, edges := kgIDs(s.filterSlimGraph(kgTestGraph(), []string{"a1"}))
	assert.Equal(t, []string{"a1", "a2", "b1", "shared"}, nodes)
	assert.Equal(t, []string{"a1-a2", "a1-b1", "a2-shared", "shared-b1"}, edges)
}

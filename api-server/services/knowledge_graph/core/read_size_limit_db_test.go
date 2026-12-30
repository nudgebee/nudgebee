package core

// The node limit of kg_get_complete_graph against a real Postgres: the SQL LIMIT
// placeholders, the edge query between the returned nodes, and the neighbour walk's
// check before any node row is read (#44642). DB-gated: skips cleanly via
// testenv.RequireMetastore.

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/internal/testenv"
	"nudgebee/services/security"
)

const (
	readLimitDBTenant  = "b1a5e000-0000-4000-8000-000000044642"
	readLimitDBAccount = "b1a5e000-0000-4000-8000-000000044643"
)

// seedReadLimitGraph stores a hub with n pods around it (labels app=web on the
// first half, app=db on the rest) and returns the hub.
func seedReadLimitGraph(t *testing.T, svc *Service, pods int) *DbNode {
	t.Helper()
	hub := NewNode(NodeTypeNamespace, "ns:hub", map[string]interface{}{"name": "hub"}, readLimitDBTenant, readLimitDBAccount, "test")
	nodes := []*DbNode{hub}
	var edges []*DbEdge
	for i := 0; i < pods; i++ {
		app := "web"
		if i >= pods/2 {
			app = "db"
		}
		pod := NewNode(NodeTypePod, fmt.Sprintf("pod:%d", i), map[string]interface{}{"name": fmt.Sprintf("pod-%d", i)}, readLimitDBTenant, readLimitDBAccount, "test")
		pod.Labels = map[string]string{"app": app}
		nodes = append(nodes, pod)
		e := NewEdge(hub.ID, pod.ID, RelationshipRunsOn, map[string]interface{}{}, readLimitDBTenant, readLimitDBAccount, "test")
		e.IsActive = true
		e.LastSyncVersion = 1
		edges = append(edges, e)
	}
	require.NoError(t, svc.SaveNodes(nodes, 1))
	require.NoError(t, svc.SaveEdges(edges, nodes, 1))
	return hub
}

func TestReadLimitAgainstPostgres(t *testing.T) {
	dbm := testenv.RequireMetastore(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reqCtx := security.NewRequestContext(context.Background(), security.NewSecurityContextForTenantAdmin(readLimitDBTenant), logger, nil, nil)
	svc := NewService(reqCtx, logger, dbm)
	cleanup := func() {
		for _, tbl := range []string{"knowledge_graph_edge", "knowledge_graph_node"} {
			_, _ = dbm.Exec("DELETE FROM "+tbl+" WHERE tenant_id = $1::uuid", readLimitDBTenant)
		}
	}
	cleanup()
	t.Cleanup(cleanup)
	hub := seedReadLimitGraph(t, svc, 10) // 11 nodes, 10 edges

	t.Run("unfiltered: refused over the limit, whole graph at it", func(t *testing.T) {
		_, err := svc.GetCompleteGraphFromDatabaseWithFilters(reqCtx, readLimitDBTenant, nil, 10)
		require.ErrorIs(t, err, ErrNodeLimitExceeded)

		g, err := svc.GetCompleteGraphFromDatabaseWithFilters(reqCtx, readLimitDBTenant, nil, 11)
		require.NoError(t, err)
		assert.Len(t, g.Nodes, 11)
		assert.Len(t, g.Edges, 10)
	})

	t.Run("type and account filters: SQL LIMIT after the filter placeholders", func(t *testing.T) {
		f := &GraphFilters{AccountIDs: []string{readLimitDBAccount}, NodeTypes: []NodeType{NodeTypePod}}
		_, err := svc.GetCompleteGraphFromDatabaseWithFilters(reqCtx, readLimitDBTenant, f, 9)
		require.ErrorIs(t, err, ErrNodeLimitExceeded)

		g, err := svc.GetCompleteGraphFromDatabaseWithFilters(reqCtx, readLimitDBTenant, f, 10)
		require.NoError(t, err)
		assert.Len(t, g.Nodes, 10)
		assert.Empty(t, g.Edges, "the hub is filtered out, so no edge has both ends in the answer")
	})

	t.Run("label filter: the limit counts matches, not rows", func(t *testing.T) {
		f := &GraphFilters{Labels: map[string]string{"app": "web"}}
		g, err := svc.GetCompleteGraphFromDatabaseWithFilters(reqCtx, readLimitDBTenant, f, 5)
		require.NoError(t, err, "5 web pods among 11 nodes fit a limit of 5")
		assert.Len(t, g.Nodes, 5)

		_, err = svc.GetCompleteGraphFromDatabaseWithFilters(reqCtx, readLimitDBTenant, f, 4)
		require.ErrorIs(t, err, ErrNodeLimitExceeded)
	})

	t.Run("neighbours: the walk's ids are checked before node rows are read", func(t *testing.T) {
		_, err := svc.GetMultipleNodeNeighborsCapped(reqCtx, []string{hub.ID}, 1, nil, true, 10)
		require.ErrorIs(t, err, ErrNodeLimitExceeded)

		g, err := svc.GetMultipleNodeNeighborsCapped(reqCtx, []string{hub.ID}, 1, nil, true, 11)
		require.NoError(t, err)
		assert.Len(t, g.Nodes, 11)
		assert.Len(t, g.Edges, 10)

		g, err = svc.GetMultipleNodeNeighbors(reqCtx, []string{hub.ID}, 1, nil, true)
		require.NoError(t, err, "the uncapped variant (service map) is unchanged")
		assert.Len(t, g.Nodes, 11)
	})
}

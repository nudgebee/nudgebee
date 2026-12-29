package core

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// kg_get_complete_graph reads at most ReadMaxNodes nodes (#44642): over the limit
// it is refused before the rest of the nodes, or any edge, is read.

const readLimitTenant = "tenant-1"

var readLimitNodeColumns = []string{
	"id", "created_at", "updated_at", "properties", "labels", "query_attributes",
	"cloud_account_id", "tenant_id", "unique_key", "node_type", "level", "source", "specific_type", "ontology_attributes",
}

var readLimitEdgeColumns = []string{
	"id", "created_at", "updated_at", "relationship_type", "properties",
	"cloud_account_id", "tenant_id", "source_node_id", "destination_node_id", "level",
}

func newReadLimitService(t *testing.T) (*Service, sqlmock.Sqlmock) {
	t.Helper()
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"`+readLimitTenant+`","Roles":["tenant_admin"]}`), &sc))
	svc := NewService(security.NewRequestContext(context.Background(), &sc, logger, nil, nil), logger,
		&database.DatabaseManager{Db: sqlx.NewDb(rawDB, "postgresql")})
	// Account names are not under test: serve them from the cache.
	svc.accountMappingsCache.data[readLimitTenant] = map[string]string{}
	svc.accountMappingsCache.expiresAt[readLimitTenant] = time.Now().Add(time.Hour)
	return svc, mock
}

// nodeRows returns one node row per id; labels are applied to every row.
func nodeRows(labels string, ids ...string) *sqlmock.Rows {
	rows := sqlmock.NewRows(readLimitNodeColumns)
	now := time.Now()
	for _, id := range ids {
		rows.AddRow(id, now, now, []byte(`{}`), []byte(labels), []byte(`{}`),
			"acc-1", readLimitTenant, "key-"+id, string(NodeTypePod), "Tenant", "test", "", []byte(`{}`))
	}
	return rows
}

func TestCompleteGraphRefusesATenantOverTheNodeLimit(t *testing.T) {
	svc, mock := newReadLimitService(t)
	// LIMIT max+1: one row past the limit is enough to know, the rest is never read.
	mock.ExpectQuery(`FROM knowledge_graph_node[\s\S]+ORDER BY created_at DESC\s+LIMIT \$2`).
		WithArgs(readLimitTenant, 3).
		WillReturnRows(nodeRows(`{}`, "n1", "n2", "n3"))

	_, err := svc.GetCompleteGraphFromDatabaseWithFilters(svc.ctx, readLimitTenant, nil, 2)

	require.ErrorIs(t, err, ErrNodeLimitExceeded)
	require.NoError(t, mock.ExpectationsWereMet(), "no edge may be read for a refused graph")
}

func TestCompleteGraphAtTheLimitReadsOnlyEdgesBetweenItsNodes(t *testing.T) {
	svc, mock := newReadLimitService(t)
	mock.ExpectQuery(`FROM knowledge_graph_node[\s\S]+LIMIT \$2`).
		WithArgs(readLimitTenant, 3).
		WillReturnRows(nodeRows(`{}`, "n1", "n2"))
	now := time.Now()
	mock.ExpectQuery(`FROM knowledge_graph_edge\s+WHERE source_node_id = ANY\(\$1::uuid\[\]\)\s+AND destination_node_id = ANY\(\$1::uuid\[\]\)`).
		WillReturnRows(sqlmock.NewRows(readLimitEdgeColumns).
			AddRow("e1", now, now, "RUNS_ON", []byte(`{}`), "acc-1", readLimitTenant, "n1", "n2", "Tenant"))

	g, err := svc.GetCompleteGraphFromDatabase(svc.ctx, readLimitTenant, 2)

	require.NoError(t, err)
	assert.Len(t, g.Nodes, 2)
	assert.Len(t, g.Edges, 1)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestCompleteGraphWithoutALimitReadsEveryNode(t *testing.T) {
	svc, mock := newReadLimitService(t)
	// One argument only: no LIMIT placeholder.
	mock.ExpectQuery(`FROM knowledge_graph_node`).
		WithArgs(readLimitTenant).
		WillReturnRows(nodeRows(`{}`, "n1", "n2", "n3"))
	mock.ExpectQuery(`FROM knowledge_graph_edge`).
		WillReturnRows(sqlmock.NewRows(readLimitEdgeColumns))

	g, err := svc.GetCompleteGraphFromDatabase(svc.ctx, readLimitTenant, 0)

	require.NoError(t, err)
	assert.Len(t, g.Nodes, 3)
	require.NoError(t, mock.ExpectationsWereMet())
}

// Account and type filters run in SQL, so SQL can stop at max+1 rows. The LIMIT
// placeholder comes after the type filter's own placeholders.
func TestFilteredGraphLimitsInSQLWhenSQLAppliesEveryFilter(t *testing.T) {
	svc, mock := newReadLimitService(t)
	mock.ExpectQuery(`AND cloud_account_id IN \(\$2\) AND \(node_type = \$3\) ORDER BY created_at DESC LIMIT \$4`).
		WithArgs(readLimitTenant, "acc-1", string(NodeTypePod), 3).
		WillReturnRows(nodeRows(`{}`, "n1", "n2", "n3"))

	_, err := svc.GetCompleteGraphFromDatabaseWithFilters(svc.ctx, readLimitTenant,
		&GraphFilters{AccountIDs: []string{"acc-1"}, NodeTypes: []NodeType{NodeTypePod}}, 2)

	require.ErrorIs(t, err, ErrNodeLimitExceeded)
	require.NoError(t, mock.ExpectationsWereMet())
}

// A label filter is matched in Go after the read. A SQL LIMIT would cut the rows
// before matching and return part of the selection as if it were all of it, so
// the limit counts matched nodes instead.
func TestFilteredGraphCountsMatchedNodesWhenAFilterRunsInGo(t *testing.T) {
	filters := &GraphFilters{Labels: map[string]string{"app": "web"}}

	t.Run("rows that do not match do not count", func(t *testing.T) {
		svc, mock := newReadLimitService(t)
		rows := sqlmock.NewRows(readLimitNodeColumns)
		now := time.Now()
		for i, labels := range []string{`{"app":"db"}`, `{"app":"web"}`, `{"app":"db"}`, `{"app":"db"}`, `{"app":"web"}`} {
			id := string(rune('a' + i))
			rows.AddRow(id, now, now, []byte(`{}`), []byte(labels), []byte(`{}`),
				"acc-1", readLimitTenant, "key-"+id, string(NodeTypePod), "Tenant", "test", "", []byte(`{}`))
		}
		mock.ExpectQuery(`FROM knowledge_graph_node`).WithArgs(readLimitTenant).WillReturnRows(rows)
		mock.ExpectQuery(`FROM knowledge_graph_edge`).WillReturnRows(sqlmock.NewRows(readLimitEdgeColumns))

		g, err := svc.GetCompleteGraphFromDatabaseWithFilters(svc.ctx, readLimitTenant, filters, 2)

		require.NoError(t, err)
		assert.Len(t, g.Nodes, 2)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("one match past the limit refuses", func(t *testing.T) {
		svc, mock := newReadLimitService(t)
		mock.ExpectQuery(`FROM knowledge_graph_node`).WithArgs(readLimitTenant).
			WillReturnRows(nodeRows(`{"app":"web"}`, "a", "b", "c"))

		_, err := svc.GetCompleteGraphFromDatabaseWithFilters(svc.ctx, readLimitTenant, filters, 2)

		require.ErrorIs(t, err, ErrNodeLimitExceeded)
		require.NoError(t, mock.ExpectationsWereMet())
	})
}

func TestNeighboursRefuseMoreSeedsThanTheLimitBeforeAnyRead(t *testing.T) {
	svc, mock := newReadLimitService(t)

	_, err := svc.GetMultipleNodeNeighborsCapped(svc.ctx, []string{"a", "b", "c"}, 1, nil, true, 2)

	require.ErrorIs(t, err, ErrNodeLimitExceeded)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestReadMaxNodesFallsBackToTheDefault(t *testing.T) {
	assert.Equal(t, defaultReadMaxNodes, ReadMaxNodes(), "unset config must not mean unlimited")
	assert.True(t, errors.Is(errors.Join(errors.New("x"), ErrNodeLimitExceeded), ErrNodeLimitExceeded))
}

package api

import (
	"regexp"
	"testing"

	"nudgebee/services/knowledge_graph/core"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func impactFixture() *core.ImpactSummary {
	return &core.ImpactSummary{
		Dependents:             []core.ImpactedService{{NodeID: "a1"}, {NodeID: "b1"}, {NodeID: "c1"}, {NodeID: "org"}},
		DependentCount:         4,
		DownstreamDependencies: []core.ImpactedService{{NodeID: "c2"}},
		DownstreamCount:        1,
	}
}

func impactNodeIDs(list []core.ImpactedService) []string {
	var ids []string
	for _, d := range list {
		ids = append(ids, d.NodeID)
	}
	return ids
}

func runRetainReadableImpact(t *testing.T, crossOn bool) *core.ImpactSummary {
	t.Helper()
	mockDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = mockDB.Close() })
	mock.ExpectQuery(regexp.QuoteMeta(`FROM knowledge_graph_node WHERE id = ANY($1::uuid[]) AND tenant_id = $2::uuid`)).
		WillReturnRows(sqlmock.NewRows([]string{"id", "account_id"}).
			AddRow("a1", "acct-a").AddRow("b1", "acct-b").AddRow("c1", "acct-c").
			AddRow("c2", "acct-c").AddRow("org", "tenant-1"))

	scope := kgAccountScope{
		canRead:   readsAB,
		mayCross:  kgFlag(crossOn),
		isAccount: func(id string) bool { return id != "tenant-1" },
	}
	impact := impactFixture()
	require.NoError(t, retainReadableImpact(sqlx.NewDb(mockDB, "postgres"), "tenant-1", "acct-a", scope, impact))
	require.NoError(t, mock.ExpectationsWereMet())
	return impact
}

// The reader can see accounts a and b: account c's dependents are dropped and
// the counts follow the lists. Organisation-level nodes stay.
func TestRetainReadableImpact_HidesUnreadableAccounts(t *testing.T) {
	impact := runRetainReadableImpact(t, true)
	assert.Equal(t, []string{"a1", "b1", "org"}, impactNodeIDs(impact.Dependents))
	assert.Equal(t, 3, impact.DependentCount)
	assert.Empty(t, impact.DownstreamDependencies)
	assert.Equal(t, 0, impact.DownstreamCount)
}

// With Cross-account access off the view stays in the event's account.
func TestRetainReadableImpact_StaysInEventAccountWithFlagOff(t *testing.T) {
	impact := runRetainReadableImpact(t, false)
	assert.Equal(t, []string{"a1", "org"}, impactNodeIDs(impact.Dependents))
	assert.Equal(t, 2, impact.DependentCount)
}

// A dependent the node lookup does not return is not shown.
func TestRetainReadableImpact_UnknownNodeIsDropped(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = mockDB.Close() })
	mock.ExpectQuery(`FROM knowledge_graph_node`).
		WillReturnRows(sqlmock.NewRows([]string{"id", "account_id"}).AddRow("a1", "acct-a"))
	scope := kgAccountScope{canRead: readsAB, mayCross: kgFlag(true)}
	impact := &core.ImpactSummary{Dependents: []core.ImpactedService{{NodeID: "a1"}, {NodeID: "ghost"}}, DependentCount: 2}
	require.NoError(t, retainReadableImpact(sqlx.NewDb(mockDB, "postgres"), "tenant-1", "acct-a", scope, impact))
	assert.Equal(t, []string{"a1"}, impactNodeIDs(impact.Dependents))
}

// A hosted workload with no graph node has no id to look up: it is kept, and
// the lookup gets no empty id (Postgres rejects "" as a uuid).
func TestRetainReadableImpact_HostedWorkloadWithoutNodeIsKept(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = mockDB.Close() })
	mock.ExpectQuery(`FROM knowledge_graph_node`).
		WithArgs(`{"c1"}`, "tenant-1").
		WillReturnRows(sqlmock.NewRows([]string{"id", "account_id"}).AddRow("c1", "acct-c"))
	scope := kgAccountScope{canRead: readsAB, mayCross: kgFlag(true)}
	impact := &core.ImpactSummary{
		HostedWorkloads:     []core.ImpactedService{{Name: "orders"}, {NodeID: "c1"}},
		HostedWorkloadCount: 2,
	}
	require.NoError(t, retainReadableImpact(sqlx.NewDb(mockDB, "postgres"), "tenant-1", "acct-a", scope, impact))
	require.NoError(t, mock.ExpectationsWereMet())
	require.Len(t, impact.HostedWorkloads, 1)
	assert.Equal(t, "orders", impact.HostedWorkloads[0].Name)
	assert.Equal(t, 1, impact.HostedWorkloadCount)
}

// Nothing but node-less hosted workloads: no lookup at all.
func TestRetainReadableImpact_NoIDsSkipsTheLookup(t *testing.T) {
	mockDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = mockDB.Close() })
	scope := kgAccountScope{canRead: readsAB, mayCross: kgFlag(true)}
	impact := &core.ImpactSummary{HostedWorkloads: []core.ImpactedService{{Name: "orders"}}, HostedWorkloadCount: 1}
	require.NoError(t, retainReadableImpact(sqlx.NewDb(mockDB, "postgres"), "tenant-1", "acct-a", scope, impact))
	require.NoError(t, mock.ExpectationsWereMet())
	assert.Len(t, impact.HostedWorkloads, 1)
}

package query

import (
	"fmt"
	"testing"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// captureEventsSQL runs an events_v2 read as ctx against a mock database and
// returns the SQL the engine sent.
func captureEventsSQL(t *testing.T, ctx *security.RequestContext, where QueryWhereClause) string {
	t.Helper()
	var captured string
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(_ string, actual string) error {
		captured = actual
		return nil
	})))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	useMetastoreHook(t, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: sqlx.NewDb(db, "postgresql")}, nil
	})
	mock.ExpectQuery("").WillReturnRows(sqlmock.NewRows([]string{"account_id"}))
	resp, err := ExecuteQuery(ctx, QueryRequest{Table: "events_v2", Columns: fromStringColsToQueryCols([]string{"account_id"}), Where: where, Limit: 10})
	require.NoError(t, err)
	require.Empty(t, resp.Errors)
	return captured
}

// account_admin on A plus an events grant bound to B reads A and B — before
// #43860 the role branch won and B's rows were never returned.
func TestBoundGrantUnion_AccountRolePlusBoundGrantReadsBoth(t *testing.T) {
	ctx := scopedCtx(t, fmt.Sprintf(`{"TenantId":"t1","UserId":"u1","Roles":[%[1]q],"AccountIds":["acctA","acctB","acctC"],
		"ScopedEntityIds":{%[1]q:["acctA"]},
		"ScopedCustomPermissions":{"acctB":{"events:Read":true},"acctC":{"tickets:Read":true}}}`, security.AUTH_ACCOUNT_ADMIN_ROLE))

	sql := captureEventsSQL(t, ctx, QueryWhereClause{})

	assert.Contains(t, sql, "'acctA'")
	assert.Contains(t, sql, "'acctB'")
	assert.NotContains(t, sql, "acctC", "a grant for another module must not widen an events read")
}

// A namespace role on A plus an events grant bound to B: A stays limited to the
// role's namespaces, B is read whole.
func TestBoundGrantUnion_NamespaceRoleKeepsItsNamespacesAndReadsBoundAccountWhole(t *testing.T) {
	ctx := scopedCtx(t, fmt.Sprintf(`{"TenantId":"t1","UserId":"u1","Roles":[%[1]q],"AccountIds":["acctA","acctB"],
		"ScopedEntityIds":{%[1]q:["acctA"]},"K8sNamespaces":{"acctA":["payments"]},
		"ScopedCustomPermissions":{"acctB":{"events:Read":true}}}`, security.AUTH_K8S_NAMESPACE_ADMIN_ROLE))

	sql := captureEventsSQL(t, ctx, QueryWhereClause{})

	assert.Contains(t, sql, "'payments'")
	assert.Contains(t, sql, "'acctB'")
	assert.Regexp(t, `(?i)'payments'.*\)\s*OR\s*\(?.*'acctB'`, sql, "the namespace filter must be ORed with the bound account")
}

func TestBoundGrantUnion_NamespaceRoleAskingForTheBoundAccountIsNotNamespaceFiltered(t *testing.T) {
	ctx := scopedCtx(t, fmt.Sprintf(`{"TenantId":"t1","UserId":"u1","Roles":[%[1]q],"AccountIds":["acctA","acctB"],
		"ScopedEntityIds":{%[1]q:["acctA"]},"K8sNamespaces":{"acctA":["payments"]},
		"ScopedCustomPermissions":{"acctB":{"events:Read":true}}}`, security.AUTH_K8S_NAMESPACE_ADMIN_ROLE))

	sql := captureEventsSQL(t, ctx, QueryWhereClause{Binary: map[string]map[BinaryWhereClauseType]any{"account_id": {Eq: "acctB"}}})

	assert.NotContains(t, sql, "subject_namespace", "no namespace clause at all — the old code filtered B to no namespaces, so it read nothing")
}

func TestBoundGrantUnion_NamespaceRoleWithoutGrantsIsUnchanged(t *testing.T) {
	ctx := scopedCtx(t, fmt.Sprintf(`{"TenantId":"t1","UserId":"u1","Roles":[%[1]q],"AccountIds":["acctA","acctB"],
		"ScopedEntityIds":{%[1]q:["acctA"]},"K8sNamespaces":{"acctA":["payments"]}}`, security.AUTH_K8S_NAMESPACE_ADMIN_ROLE))

	sql := captureEventsSQL(t, ctx, QueryWhereClause{})

	assert.Contains(t, sql, "'payments'")
	assert.NotContains(t, sql, "acctB")
}

// An agent-warehouse read (traces_v2 via ClickHouse on the agent, BigQuery) has
// its account_id filter removed before the namespace check, so the check works
// from the account the request named: a grant for the table's module bound to
// that account lifts the namespace filter, and otherwise the filter is on
// namespaces alone, never ORed with the account column the source lacks.
func TestBoundGrantUnion_AgentWarehouseNamespaceFilter(t *testing.T) {
	traces := TableDefinition{Name: "traces_v2", PermissionModule: "traces", AccountIdColumnName: "account_id",
		NamespaceColumnName: "workload_namespace"}
	role := func(grants string) *security.RequestContext {
		return scopedCtx(t, fmt.Sprintf(`{"TenantId":"t1","UserId":"u1","Roles":[%[1]q],"AccountIds":["acctA","acctB"],
			"ScopedEntityIds":{%[1]q:["acctA"]},"K8sNamespaces":{"acctA":["payments"]},
			"ScopedCustomPermissions":{%[2]s}}`, security.AUTH_K8S_NAMESPACE_ADMIN_ROLE, grants))
	}
	clauses := func(t *testing.T, ctx *security.RequestContext) string {
		t.Helper()
		got, resp, err := agentWarehouseNamespaceQuery(ctx, traces, QueryRequest{Table: "traces_v2"}, time.Now(), "acctA")
		require.NoError(t, err)
		require.Empty(t, resp.Errors)
		return fmt.Sprintf("%+v", got.Where.And)
	}

	lifted := clauses(t, role(`"acctA":{"traces:Read":true}`))
	assert.Equal(t, "[]", lifted, "a traces grant bound to the account reads all of it")

	filtered := clauses(t, role(`"acctB":{"traces:Read":true}`))
	assert.Contains(t, filtered, "workload_namespace")
	assert.Contains(t, filtered, "payments")
	assert.NotContains(t, filtered, "account_id", "the agent's source has no account column")
	assert.NotContains(t, filtered, "acctB")

	other := clauses(t, role(`"acctA":{"events:Read":true}`))
	assert.Contains(t, other, "payments", "another module's grant does not lift the filter")
}

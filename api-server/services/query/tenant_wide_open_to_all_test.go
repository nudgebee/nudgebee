package query

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"testing"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestTenantWideOpenToAllTablesArePinned mirrors TestGlobalCatalogTablesArePinned:
// every row here is readable by ANY authenticated tenant member, no grant or
// role required. Add a table only when its NULL-account rows hold nothing
// sensitive or account-scoped -- see the field's doc comment in metadata.go.
func TestTenantWideOpenToAllTablesArePinned(t *testing.T) {
	got := []string{}
	for name, def := range table_metadata {
		if def.TenantWideOpenToAll {
			got = append(got, name)
		}
	}
	sort.Strings(got)
	assert.Equal(t, []string{"feature_flag_v2"}, got)
}

// noGrantsCtx builds a RequestContext for a caller with NO built-in role and NO
// custom-role grant of any kind — the "every signed-in user" persona
// TenantWideOpenToAll is for (e.g. hasFeatureAccess's bootstrap read).
func noGrantsCtx(t *testing.T) *security.RequestContext {
	t.Helper()
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"t1","UserId":"u1","Roles":[]}`), &sc))
	return security.NewRequestContext(context.Background(), &sc, slog.Default(), nil, nil)
}

// TestExecuteQuery_TenantWideOpenToAllAllowsNullAccountRead proves a caller with
// no role and no grant at all can still read feature_flag_v2 — the table
// hasFeatureAccess's GetTenantFeatureFlags reads — without being Access-Denied,
// and that the read is restricted to its tenant-wide (account_id IS NULL)
// rows regardless of what the caller's own request asked for.
func TestExecuteQuery_TenantWideOpenToAllAllowsNullAccountRead(t *testing.T) {
	var capturedSQL string
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(_ string, actual string) error {
		capturedSQL = actual
		return nil
	})))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	useMetastoreHook(t, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: sqlx.NewDb(db, "postgresql")}, nil
	})
	mock.ExpectQuery("").WillReturnRows(sqlmock.NewRows([]string{"feature_id"}))

	// No where clause at all -- same request shape GetTenantFeatureFlags sends.
	resp, err := ExecuteQuery(noGrantsCtx(t), QueryRequest{
		Table:   "feature_flag_v2",
		Columns: fromStringColsToQueryCols([]string{"feature_id"}),
		Limit:   10,
	})
	assert.NoError(t, err)
	assert.Empty(t, resp.Errors, "a caller with no role or grant must not be Access-Denied on the tenant-wide read")
	assert.Contains(t, capturedSQL, "t1", "the tenant filter must still apply")
	assert.Contains(t, capturedSQL, "account_id IS NULL", "an ungranted caller only ever gets the tenant-wide rows")
}

// TestExecuteQuery_TenantWideOpenToAllIgnoresRequestedAccount proves the same
// ungranted caller cannot widen that read by asking for a specific account:
// the engine still restricts them to the null-account rows rather than
// honoring (or denying outright on) their requested account_id.
func TestExecuteQuery_TenantWideOpenToAllIgnoresRequestedAccount(t *testing.T) {
	var capturedSQL string
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(_ string, actual string) error {
		capturedSQL = actual
		return nil
	})))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	useMetastoreHook(t, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: sqlx.NewDb(db, "postgresql")}, nil
	})
	mock.ExpectQuery("").WillReturnRows(sqlmock.NewRows([]string{"feature_id"}))

	resp, err := ExecuteQuery(noGrantsCtx(t), QueryRequest{
		Table:   "feature_flag_v2",
		Columns: fromStringColsToQueryCols([]string{"feature_id"}),
		Where: QueryWhereClause{
			Binary: map[string]map[BinaryWhereClauseType]any{
				"account_id": {Eq: "acctA"},
			},
		},
		Limit: 10,
	})
	assert.NoError(t, err)
	assert.Empty(t, resp.Errors)
	assert.Contains(t, capturedSQL, "account_id IS NULL", "the account_id the caller requested is not honored without a grant")
}

// TestExecuteQuery_TenantWideOpenToAllDoesNotOverrideAccountRole proves
// TenantWideOpenToAll is a fallback, not an override: a caller who already has
// real account access (a built-in account_admin role on acctA, no tenants
// grant) still reads acctA's own feature-flag rows, not just the null ones.
func TestExecuteQuery_TenantWideOpenToAllDoesNotOverrideAccountRole(t *testing.T) {
	var capturedSQL string
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(_ string, actual string) error {
		capturedSQL = actual
		return nil
	})))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	useMetastoreHook(t, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: sqlx.NewDb(db, "postgresql")}, nil
	})
	mock.ExpectQuery("").WillReturnRows(sqlmock.NewRows([]string{"feature_id"}))

	ctx := scopedCtx(t, fmt.Sprintf(`{"TenantId":"t1","UserId":"u1","Roles":[%[1]q],"AccountIds":["acctA"],"ScopedEntityIds":{%[1]q:["acctA"]}}`, security.AUTH_ACCOUNT_ADMIN_ROLE))

	resp, err := ExecuteQuery(ctx, QueryRequest{
		Table:   "feature_flag_v2",
		Columns: fromStringColsToQueryCols([]string{"feature_id"}),
		Where: QueryWhereClause{
			Binary: map[string]map[BinaryWhereClauseType]any{
				"account_id": {Eq: "acctA"},
			},
		},
		Limit: 10,
	})
	assert.NoError(t, err)
	assert.Empty(t, resp.Errors)
	assert.Contains(t, capturedSQL, "acctA", "an account_admin on acctA must still see acctA's own rows, not just the null ones")
}

package dashboard

import (
	"context"
	"strings"
	"testing"

	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/query"
	"nudgebee/services/security"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An entity-query panel chooses its own columns, so it carries the same response
// byte budget as a table query (#44642): wide rows are refused, not returned.
func TestExecuteEntityQueryAppliesTheResponseBudget(t *testing.T) {
	prev := config.Config.QueryMaxResponseBytes
	t.Cleanup(func() { config.Config.QueryMaxResponseBytes = prev })

	run := func(t *testing.T, budget int) (*QueryResult, error) {
		t.Helper()
		config.Config.QueryMaxResponseBytes = budget
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(string, string) error { return nil })))
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		hook := func() (*database.DatabaseManager, error) {
			return &database.DatabaseManager{Db: sqlx.NewDb(db, "postgresql")}, nil
		}
		for _, source := range []database.DatabaseManagerType{database.Metastore, database.MetastoreReadOnly} {
			database.RegisterDatabaseManagerHook(source, hook)
		}
		t.Cleanup(func() {
			database.RegisterDatabaseManagerHook(database.Metastore, nil)
			database.RegisterDatabaseManagerHook(database.MetastoreReadOnly, nil)
		})
		rows := sqlmock.NewRows([]string{"title"})
		for i := 0; i < 5; i++ {
			rows.AddRow(strings.Repeat("t", 1000))
		}
		mock.ExpectQuery("").WillReturnRows(rows)

		reqCtx := security.NewRequestContext(context.Background(), security.NewSecurityContextForSuperAdmin(), nil, nil, nil)
		q := map[string]any{"table": "events_v2", "columns": []any{map[string]any{"name": "title"}}, "limit": float64(10)}
		return ExecuteEntityQuery(reqCtx, EntityQueryRequest{Datasource: DatasourceNudgebee, Query: q, AccountIds: []string{"acc-1"}})
	}

	t.Run("over the budget", func(t *testing.T) {
		_, err := run(t, 2500)
		require.ErrorIs(t, err, query.ErrResponseTooLarge)
	})

	t.Run("within the budget", func(t *testing.T) {
		res, err := run(t, 10_000)
		require.NoError(t, err)
		assert.NotNil(t, res)
	})
}

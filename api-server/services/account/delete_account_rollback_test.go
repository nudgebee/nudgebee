package account

import (
	"errors"
	"testing"

	"nudgebee/services/internal/database"
	"nudgebee/services/internal/testenv"
	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"
)

// A failure after the transaction has started must roll it back. Before #43341
// the LLM-integration steps returned without one, leaving the connection idle
// in transaction, holding the DELETEs' row locks, until the pod restarted.
func TestDeleteAccountRollsBackWhenLLMIntegrationLookupFails(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}, nil
	})
	t.Cleanup(func() { database.RegisterDatabaseManagerHook(database.Metastore, nil) })

	mock.ExpectQuery("SELECT \\* FROM cloud_accounts WHERE id = \\$1").
		WithArgs(testenv.FakeAccountID).
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(testenv.FakeAccountID))
	mock.ExpectBegin()
	mock.ExpectExec(`set_config\('nudgebee\.audit_user_id'`).WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("UPDATE notification_rules").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectQuery("SELECT i.id::text FROM integrations").WillReturnError(errors.New("boom"))
	mock.ExpectRollback()

	// OnlyClean skips the deletable-account check, which reads other tables.
	_, err = DeleteAccount(security.NewRequestContextForSuperAdmin(nil, nil, nil),
		AccountDeleteRequest{Id: testenv.FakeAccountID, OnlyClean: true})
	require.ErrorContains(t, err, "boom")
	require.NoError(t, mock.ExpectationsWereMet())
}

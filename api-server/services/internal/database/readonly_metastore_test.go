package database

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"testing"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dsnConnector opens connections through a registered driver, so a sqlmock
// database can sit behind readOnlyConnector.
type dsnConnector struct {
	dsn    string
	driver driver.Driver
}

func (c dsnConnector) Connect(context.Context) (driver.Conn, error) { return c.driver.Open(c.dsn) }
func (c dsnConnector) Driver() driver.Driver                        { return c.driver }

// newMockReadOnlyDB is a read-only metastore pool whose connections are a mock.
// Real Postgres behaviour (one statement, refused writes) is tested through the
// query engine against a real database in query/sql_readonly_test.go.
func newMockReadOnlyDB(t *testing.T) (*sqlx.DB, sqlmock.Sqlmock) {
	t.Helper()
	dsn := "readonly_metastore_" + t.Name()
	mockDB, mock, err := sqlmock.NewWithDSN(dsn)
	require.NoError(t, err)
	db := openReadOnly(dsnConnector{dsn: dsn, driver: mockDB.Driver()})
	t.Cleanup(func() {
		_ = db.Close()
		_ = mockDB.Close()
	})
	return db, mock
}

// expectEnd sets up how the connector ends every query: roll back, then clear
// the session.
func expectEnd(mock sqlmock.Sqlmock) {
	mock.ExpectRollback()
	mock.ExpectExec("DISCARD ALL").WillReturnResult(sqlmock.NewResult(0, 0))
}

func TestReadOnlyMetastoreRunsAQueryAsOnePreparedStatementRolledBack(t *testing.T) {
	db, mock := newMockReadOnlyDB(t)
	mock.ExpectBegin()
	mock.ExpectPrepare("select n from t where n = ").WillBeClosed().
		ExpectQuery().WithArgs(7).
		WillReturnRows(sqlmock.NewRowsWithColumnDefinition(sqlmock.NewColumn("n").OfType("INT4", int64(0))).AddRow(7))
	expectEnd(mock)

	rows, err := db.QueryxContext(context.Background(), "select n from t where n = $1", 7)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	types, err := rows.ColumnTypes()
	require.NoError(t, err)
	assert.Equal(t, "INT4", types[0].DatabaseTypeName(), "column types pass through")
	var got []int
	for rows.Next() { // the last Next closes the rows, which ends the query
		var n int
		require.NoError(t, rows.Scan(&n))
		got = append(got, n)
	}
	require.NoError(t, rows.Err())

	assert.Equal(t, []int{7}, got)
	assert.NoError(t, mock.ExpectationsWereMet())
	assert.Equal(t, 1, db.Stats().OpenConnections, "a cleanly ended connection is kept for reuse")
}

func TestReadOnlyMetastoreRefusesEverythingButQueries(t *testing.T) {
	db, mock := newMockReadOnlyDB(t)
	ctx := context.Background()

	_, err := db.ExecContext(ctx, "insert into t values (1)")
	assert.ErrorIs(t, err, errReadOnlyMetastore, "Exec")
	_, err = db.BeginTxx(ctx, nil)
	assert.ErrorIs(t, err, errReadOnlyMetastore, "Begin")
	_, err = db.BeginTxx(ctx, &sql.TxOptions{ReadOnly: true})
	assert.ErrorIs(t, err, errReadOnlyMetastore, "Begin, even read-only")
	_, err = db.PreparexContext(ctx, "select 1") //nolint:sqlclosecheck // refused, so there is no statement to close
	assert.ErrorIs(t, err, errReadOnlyMetastore, "Prepare")

	assert.NoError(t, mock.ExpectationsWereMet(), "nothing may reach the database")
}

// A failed statement is ended like any other: it may have taken a session lock
// before it failed.
func TestReadOnlyMetastoreEndsAFailedQuery(t *testing.T) {
	refused := errors.New("cannot insert multiple commands into a prepared statement")
	failed := errors.New("relation does not exist")

	t.Run("Postgres refuses to prepare it", func(t *testing.T) {
		db, mock := newMockReadOnlyDB(t)
		mock.ExpectBegin()
		mock.ExpectPrepare("select 1").WillReturnError(refused)
		expectEnd(mock)

		var got []int
		err := db.SelectContext(context.Background(), &got, "select 1; insert into t values (1)")

		assert.ErrorIs(t, err, refused)
		assert.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("the prepared statement fails", func(t *testing.T) {
		db, mock := newMockReadOnlyDB(t)
		mock.ExpectBegin()
		mock.ExpectPrepare("select 1").WillBeClosed().ExpectQuery().WillReturnError(failed)
		expectEnd(mock)

		var got []int
		err := db.SelectContext(context.Background(), &got, "select 1")

		assert.ErrorIs(t, err, failed)
		assert.NoError(t, mock.ExpectationsWereMet())
	})
}

// A connection whose query could not be ended may still be inside its
// transaction or hold session state, so the pool must close it rather than hand
// it to the next query.
func TestReadOnlyMetastoreDropsAConnectionItCouldNotEnd(t *testing.T) {
	gone := errors.New("connection reset by peer")
	cases := map[string]func(sqlmock.Sqlmock){
		"rollback fails": func(mock sqlmock.Sqlmock) {
			mock.ExpectRollback().WillReturnError(gone)
		},
		"DISCARD ALL fails": func(mock sqlmock.Sqlmock) {
			mock.ExpectRollback()
			mock.ExpectExec("DISCARD ALL").WillReturnError(gone)
		},
	}
	for name, end := range cases {
		t.Run(name, func(t *testing.T) {
			db, mock := newMockReadOnlyDB(t)
			mock.ExpectBegin()
			mock.ExpectPrepare("select 1").ExpectQuery().WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))
			end(mock)
			mock.ExpectClose()

			rows, err := db.QueryxContext(context.Background(), "select 1")
			require.NoError(t, err)
			defer func() { _ = rows.Close() }()
			for rows.Next() {
			}

			assert.ErrorIs(t, rows.Err(), gone, "the failure is reported")
			assert.NoError(t, mock.ExpectationsWereMet(), "the pool must have closed the connection")
			assert.Zero(t, db.Stats().OpenConnections)
		})
	}
}

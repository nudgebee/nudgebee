package query

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"testing"

	"nudgebee/services/internal/database"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Metastore queries must run on the read-only metastore, never on the read-write
// one. A mock skips the read-only connector itself, so this pins the routing.
func TestExecuteSqlQueryRunsMetastoreQueriesOnTheReadOnlyMetastore(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return nil, errors.New("executeSqlQuery asked for the read-write metastore")
	})
	database.RegisterDatabaseManagerHook(database.MetastoreReadOnly, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}, nil
	})
	t.Cleanup(func() {
		database.RegisterDatabaseManagerHook(database.Metastore, nil)
		database.RegisterDatabaseManagerHook(database.MetastoreReadOnly, nil)
	})
	mock.ExpectQuery("select 1").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))

	rows, err := executeSqlQuery(context.Background(), database.Metastore, "select 1", nil, 1)

	require.NoError(t, err)
	assert.Len(t, rows, 1)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// The other sources (ClickHouse, BigQuery, Chronosphere) are used as they are.
func TestExecuteSqlQueryLeavesOtherSourcesAlone(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	database.RegisterDatabaseManagerHook(database.Warehouse, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: sqlx.NewDb(db, "clickhouse")}, nil
	})
	t.Cleanup(func() { database.RegisterDatabaseManagerHook(database.Warehouse, nil) })
	mock.ExpectQuery("select 1").WillReturnRows(sqlmock.NewRows([]string{"n"}).AddRow(1))

	rows, err := executeSqlQuery(context.Background(), database.Warehouse, "select 1", nil, 1)

	require.NoError(t, err)
	assert.Len(t, rows, 1)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// TestExecuteSqlQueryRefusesInjectedWrites_DB sends what a value that escaped its
// quotes would turn a metastore query into, and checks Postgres refuses every
// one. Before #43732 the first three wrote their row. The second is the reason a
// read-only transaction alone is not enough, the third the reason a read-only
// session default is not. DB-gated: skips when no database is reachable.
func TestExecuteSqlQueryRefusesInjectedWrites_DB(t *testing.T) {
	db := connectTestMetastore(t)
	table := "nb43732_" + uuid.NewString()[:8]
	db.MustExec(fmt.Sprintf("CREATE TABLE %s (id int)", table))
	t.Cleanup(func() { db.MustExec(fmt.Sprintf("DROP TABLE IF EXISTS %s", table)) })

	select1 := "SELECT 1 AS n WHERE 'x' = ''"
	attacks := []struct{ name, query string }{
		{"a second statement", fmt.Sprintf("%s; INSERT INTO %s VALUES (1); --'", select1, table)},
		{"commit, then a second statement", fmt.Sprintf("%s; COMMIT; INSERT INTO %s VALUES (2); --'", select1, table)},
		{"leave the read-only default, commit, then a second statement", fmt.Sprintf("%s; SET default_transaction_read_only = off; COMMIT; INSERT INTO %s VALUES (3); --'", select1, table)},
		{"leaving read-only from one SELECT", select1 + " OR set_config('transaction_read_only', 'off', true) IS NOT NULL --'"},
	}
	for _, attack := range attacks {
		t.Run(attack.name, func(t *testing.T) {
			db.MustExec(fmt.Sprintf("TRUNCATE %s", table))

			_, err := executeSqlQuery(context.Background(), database.Metastore, attack.query, nil, 10)
			require.Error(t, err, "Postgres must refuse it")

			var written int
			require.NoError(t, db.Get(&written, fmt.Sprintf("SELECT count(*) FROM %s", table)))
			assert.Zero(t, written, "the injected INSERT must not have written")
		})
	}
}

// Nothing a query does to its session may carry over to the next query on the
// same pooled connection: neither a setting changed with set_config, which the
// rollback undoes, nor a session advisory lock, which it does not.
func TestExecuteSqlQueryLeavesNothingOnTheConnection_DB(t *testing.T) {
	db := connectTestMetastore(t)
	readOnly, err := database.GetDatabaseManager(database.MetastoreReadOnly)
	require.NoError(t, err)
	readOnly.Db.SetMaxOpenConns(1) // every query below uses the same connection
	settings := func() QueryRow {
		rows, err := executeSqlQuery(context.Background(), database.Metastore,
			"SELECT current_setting('search_path') AS search_path, current_setting('statement_timeout') AS timeout", nil, 1)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		return rows[0]
	}
	before := settings()

	changed, err := executeSqlQuery(context.Background(), database.Metastore,
		"SELECT set_config('search_path', 'nb43732', false) AS search_path, set_config('statement_timeout', '4321', false) AS timeout", nil, 1)
	require.NoError(t, err)
	require.NotEqual(t, before, changed[0], "the query must have changed both settings")

	assert.Equal(t, before, settings())

	key := rand.Int64N(1 << 30)
	locks := func() int {
		var n int
		require.NoError(t, db.Get(&n, "SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND classid = 0 AND objid = $1", key))
		return n
	}
	_, err = executeSqlQuery(context.Background(), database.Metastore, fmt.Sprintf("SELECT 1 AS n FROM pg_advisory_lock(%d)", key), nil, 1)
	require.NoError(t, err)
	assert.Zero(t, locks(), "a session advisory lock must not outlive its query")

	// The lock is taken before the division fails at run time.
	_, err = executeSqlQuery(context.Background(), database.Metastore, fmt.Sprintf("SELECT 1 / (0 * random())::int AS n FROM pg_advisory_lock(%d)", key), nil, 1)
	require.Error(t, err)
	assert.Zero(t, locks(), "nor one a failed query took")
}

// Prepared statements let lib/pq ask for some columns (integers, uuid) in binary.
// The rows must still come back exactly as the plain query returned them.
func TestExecuteSqlQueryReturnsTheSameRowsAsAPlainQuery_DB(t *testing.T) {
	db := connectTestMetastore(t)
	query := `SELECT 7::int2 AS i2, 7::int4 AS i4, 7::int8 AS i8, 1.5::numeric AS num,
		'7d5c1a2e-9b0f-4c3d-8e6a-1f2b3c4d5e6f'::uuid AS id, 'x'::text AS s, true AS b,
		'2026-11-09 10:00:00+00'::timestamptz AS at, '{"k": 1}'::jsonb AS doc, NULL::text AS missing`

	plain := map[string]any{}
	require.NoError(t, db.QueryRowx(query).MapScan(plain))

	rows, err := executeSqlQuery(context.Background(), database.Metastore, query, nil, 1)

	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, QueryRow(plain), rows[0])
}

// connectTestMetastore opens APP_DATABASE_URL for one test: the read-only
// metastore as production opens it, and the returned plain pool as the read-write
// one, for setting up and checking. It skips, or fails under REQUIRE_DB_TESTS,
// when no database is reachable.
func connectTestMetastore(t *testing.T) *sqlx.DB {
	t.Helper()
	url := os.Getenv("APP_DATABASE_URL")
	if url == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}
	db, err := sqlx.Connect("postgres", url)
	if err != nil {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatalf("REQUIRE_DB_TESTS is set but the database is not accessible: %v", err)
		}
		t.Skipf("skipping: database not accessible: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	readOnly, err := database.OpenReadOnlyMetastore(url)
	require.NoError(t, err)
	t.Cleanup(func() { _ = readOnly.Db.Close() })

	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: db}, nil
	})
	database.RegisterDatabaseManagerHook(database.MetastoreReadOnly, func() (*database.DatabaseManager, error) {
		return readOnly, nil
	})
	t.Cleanup(func() {
		database.RegisterDatabaseManagerHook(database.Metastore, nil)
		database.RegisterDatabaseManagerHook(database.MetastoreReadOnly, nil)
	})
	return db
}

package audit

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"nudgebee/services/internal/database"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

const backfillStateMigration = "../../migrations/migrations/app/1794391673247_V1120_background_job_state.up.sql"

// scopedTestDB opens a throwaway schema, set per connection through the DSN
// because the backfill holds its lock on one connection and works on others.
// Skipped unless a database is configured.
func scopedTestDB(t *testing.T) *sqlx.DB {
	t.Helper()
	dsn := os.Getenv("APP_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("TEST_POSTGRES_DSN")
	}
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but neither APP_DATABASE_URL nor TEST_POSTGRES_DSN is")
		}
		t.Skip("no database configured; export APP_DATABASE_URL to run this suite")
	}
	schema := fmt.Sprintf("audit_backfill_%d_%d", os.Getpid(), time.Now().UnixNano())
	admin, err := sqlx.Open("postgres", dsn)
	require.NoError(t, err)
	_, err = admin.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec("DROP SCHEMA IF EXISTS " + schema + " CASCADE")
		_ = admin.Close()
	})

	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	scoped := dsn + sep + "search_path=" + schema
	if !strings.Contains(dsn, "://") {
		scoped = dsn + " search_path=" + schema
	}
	db, err := sqlx.Open("postgres", scoped)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// backfillTestDB is a scoped schema with the audit columns the backfill reads,
// upgrade_plan_audit, and background_job_state from its migration.
func backfillTestDB(t *testing.T) *sqlx.DB {
	t.Helper()
	db := scopedTestDB(t)
	ddl, err := os.ReadFile(backfillStateMigration)
	require.NoError(t, err)
	_, err = db.Exec(strings.ReplaceAll(string(ddl), "public.", ""))
	require.NoError(t, err)
	_, err = db.Exec(`
		CREATE TABLE audit (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			event_time timestamp NOT NULL DEFAULT (now() AT TIME ZONE 'UTC'),
			event_prev_state text NOT NULL DEFAULT '',
			event_state text NOT NULL DEFAULT '',
			event_target text NOT NULL DEFAULT '',
			event_attr text NOT NULL DEFAULT '');
		CREATE TABLE upgrade_plan_audit (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
			created_at timestamp NOT NULL DEFAULT (now() AT TIME ZONE 'UTC'),
			old_value text,
			new_value text NOT NULL)`)
	require.NoError(t, err)

	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: db}, nil
	})
	t.Cleanup(func() { database.RegisterDatabaseManagerHook(database.Metastore, nil) })

	origSize, origPause := redactionBatchSize, redactionBatchPause
	redactionBatchSize, redactionBatchPause = 2, 0
	t.Cleanup(func() { redactionBatchSize, redactionBatchPause = origSize, origPause })
	return db
}

func insertAudit(t *testing.T, db *sqlx.DB, id, state, prev, attr, target string) {
	t.Helper()
	_, err := db.Exec(`INSERT INTO audit (id, event_state, event_prev_state, event_attr, event_target) VALUES ($1, $2, $3, $4, $5)`,
		id, state, prev, attr, target)
	require.NoError(t, err)
}

func auditColumn(t *testing.T, db *sqlx.DB, id, column string) string {
	t.Helper()
	var v string
	require.NoError(t, db.Get(&v, fmt.Sprintf(`SELECT %s FROM audit WHERE id = $1`, column), id))
	return v
}

var quietLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

func TestBackfillRedaction_CleansHistoricalRows_DB(t *testing.T) {
	db := backfillTestDB(t)
	const (
		jiraID  = "00000000-0000-4000-8000-000000000001"
		cleanID = "00000000-0000-4000-8000-000000000002"
		attrID  = "00000000-0000-4000-8000-000000000003"
		emptyID = "00000000-0000-4000-8000-000000000004"
		cliID   = "00000000-0000-4000-8000-000000000005"
	)
	clean := `{"id": "x", "title": "Disk full", "priority": 2}`
	insertAudit(t, db, jiraID, jiraTriggerRow, jiraTriggerRow, `{"op": "UPDATE", "table": "jira_configurations", "source": "pg_trigger"}`, "8a1c2f00")
	insertAudit(t, db, cleanID, clean, "null", `{"source": "pg_trigger"}`, "x")
	insertAudit(t, db, attrID, `{"status":"STARTED"}`, "", `{"commands":[{"command":"mysql -uroot -pHunter2Db -h db"}]}`, "https://admin:Hunter2Tgt@hooks.example.com")
	insertAudit(t, db, emptyID, "", "", "", "")
	insertAudit(t, db, cliID, `"aws secretsmanager put-secret-value --secret-id app --secret-string Hunter2Str"`, "", "", "app")
	_, err := db.Exec(`INSERT INTO upgrade_plan_audit (id, old_value, new_value) VALUES
		('00000000-0000-4000-8000-0000000000a1', NULL, 'spec: {}\n- name: DB_PASSWORD\n  value: hunter2out'),
		('00000000-0000-4000-8000-0000000000a2', 'kubectl get pods --token tok3nvalue', 'ok')`)
	require.NoError(t, err)

	got, err := BackfillRedaction(context.Background(), quietLogger)
	require.NoError(t, err)
	require.Equal(t, 7, got.Scanned)
	require.Equal(t, 7, got.Rechecked, "every row was written since the job started")
	require.Equal(t, 5, got.Redacted)
	require.Equal(t, 0, got.Changed)

	var all string
	require.NoError(t, db.Get(&all, `SELECT string_agg(event_state || event_prev_state || event_attr || event_target, ' ') FROM audit`))
	var upgrades string
	require.NoError(t, db.Get(&upgrades, `SELECT string_agg(COALESCE(old_value, '<null>') || ' ' || new_value, ' ') FROM upgrade_plan_audit`))
	for _, secret := range []string{"jira-pass-1", "Hunter2Db", "Hunter2Tgt", "Hunter2Str", "hunter2out", "tok3nvalue"} {
		require.NotContains(t, all+upgrades, secret)
	}
	require.Contains(t, auditColumn(t, db, jiraID, "event_state"), "https://acme.atlassian.net")
	require.Equal(t, clean, auditColumn(t, db, cleanID, "event_state"), "a clean row must not be rewritten")
	require.Equal(t, "", auditColumn(t, db, emptyID, "event_state"))
	require.Contains(t, upgrades, "<null>", "a NULL old_value must stay NULL")

	var jobs []struct {
		Job  string         `db:"job"`
		Done sql.NullTime   `db:"done_at"`
		Stat sql.NullString `db:"stats"`
	}
	require.NoError(t, db.Select(&jobs, `SELECT job, done_at, stats::text AS stats FROM background_job_state ORDER BY job`))
	require.Len(t, jobs, 2)
	for _, j := range jobs {
		require.True(t, j.Done.Valid, "%s not marked done", j.Job)
	}

	// A finished table is not scanned again.
	again, err := BackfillRedaction(context.Background(), quietLogger)
	require.NoError(t, err)
	require.Equal(t, RedactionBackfillResult{}, again)
}

func TestBackfillRedaction_SkipsARowChangedMeanwhile_DB(t *testing.T) {
	db := backfillTestDB(t)
	const id = "00000000-0000-4000-8000-000000000010"
	insertAudit(t, db, id, jiraTriggerRow, "", "", "")
	redactionBeforeUpdate = func(table, rowID string) {
		if table == "audit" && rowID == id {
			_, err := db.Exec(`UPDATE audit SET event_state = '{"written":"meanwhile"}' WHERE id = $1`, id)
			require.NoError(t, err)
		}
	}
	t.Cleanup(func() { redactionBeforeUpdate = nil })

	got, err := BackfillRedaction(context.Background(), quietLogger)
	require.NoError(t, err)
	require.Equal(t, 1, got.Changed)
	require.Equal(t, 0, got.Redacted)
	require.Equal(t, `{"written":"meanwhile"}`, auditColumn(t, db, id, "event_state"), "the concurrent write must not be overwritten")
}

func TestBackfillRedaction_OneReplicaAtATime_DB(t *testing.T) {
	db := backfillTestDB(t)
	insertAudit(t, db, "00000000-0000-4000-8000-000000000020", jiraTriggerRow, "", "", "")
	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	_, err = conn.ExecContext(context.Background(), `SELECT pg_advisory_lock(hashtext($1))`, redactionBackfillLockKey)
	require.NoError(t, err)

	got, err := BackfillRedaction(context.Background(), quietLogger)
	require.NoError(t, err)
	require.Equal(t, RedactionBackfillResult{}, got, "a second runner must stand aside")
	require.Contains(t, auditColumn(t, db, "00000000-0000-4000-8000-000000000020", "event_state"), "jira-pass-1")
}

func TestBackfillRedaction_ResumesFromItsCursor_DB(t *testing.T) {
	db := backfillTestDB(t)
	for i := 1; i <= 5; i++ {
		insertAudit(t, db, fmt.Sprintf("00000000-0000-4000-8000-00000000003%d", i), jiraTriggerRow, "", "", "")
	}
	// Batches hold 2 rows. Stop the run inside its second batch, as a deploy
	// would: the first batch's cursor is saved, the second batch's is not.
	ctx, cancel := context.WithCancel(context.Background())
	redactionBeforeUpdate = func(_, rowID string) {
		if rowID == "00000000-0000-4000-8000-000000000033" {
			cancel()
		}
	}
	_, err := BackfillRedaction(ctx, quietLogger)
	require.Error(t, err)
	redactionBeforeUpdate = nil

	var cursor string
	require.NoError(t, db.Get(&cursor, `SELECT cursor FROM background_job_state WHERE job = $1`, redactionTables[0].job))
	require.Equal(t, "00000000-0000-4000-8000-000000000032", cursor)

	// The next boot starts after the saved cursor: rows 3 to 5 only.
	got, err := BackfillRedaction(context.Background(), quietLogger)
	require.NoError(t, err)
	require.Equal(t, 3, got.Scanned)
	require.Equal(t, 5, got.Rechecked)
	var leaked int
	require.NoError(t, db.Get(&leaked, `SELECT count(*) FROM audit WHERE event_state LIKE '%jira-pass-1%'`))
	require.Zero(t, leaked)
}

// During a rolling deploy a pod still on the old code writes audit rows
// unredacted. Their random ids can sort below the saved cursor, so the keyset
// pass never reads them; the catch-up sweep before done_at does.
func TestBackfillRedaction_CatchUpFindsRowsWrittenBehindTheCursor_DB(t *testing.T) {
	db := backfillTestDB(t)
	for i := 1; i <= 4; i++ {
		insertAudit(t, db, fmt.Sprintf("00000000-0000-4000-8000-00000000004%d", i), jiraTriggerRow, "", "", "")
	}
	const (
		lateID = "00000000-0000-4000-8000-000000000040" // below the cursor after batch 1
		oldID  = "00000000-0000-4000-8000-00000000003f" // also below, but stamped long before the job
	)
	inserted := false
	redactionBeforeUpdate = func(_, rowID string) {
		if rowID != "00000000-0000-4000-8000-000000000043" || inserted {
			return
		}
		inserted = true
		insertAudit(t, db, lateID, jiraTriggerRow, "", "", "")
		_, err := db.Exec(`INSERT INTO audit (id, event_time, event_state) VALUES ($1, (now() AT TIME ZONE 'UTC') - interval '3 hours', $2)`,
			oldID, jiraTriggerRow)
		require.NoError(t, err)
	}
	t.Cleanup(func() { redactionBeforeUpdate = nil })

	got, err := BackfillRedaction(context.Background(), quietLogger)
	require.NoError(t, err)
	require.Equal(t, 4, got.Scanned, "the keyset pass never sees rows behind its cursor")
	require.Equal(t, 5, got.Rechecked, "4 rows plus the late one; the old one is outside the window")
	require.NotContains(t, auditColumn(t, db, lateID, "event_state"), "jira-pass-1")
	// The window is started_at minus an hour: a row stamped earlier than that and
	// inserted behind the cursor is out of scope (see catchUpRedaction).
	require.Contains(t, auditColumn(t, db, oldID, "event_state"), "jira-pass-1")

	var done bool
	require.NoError(t, db.Get(&done, `SELECT done_at IS NOT NULL FROM background_job_state WHERE job = $1`, redactionTables[0].job))
	require.True(t, done)
}

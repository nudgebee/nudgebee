package recommendation

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scanAttemptsTestDB applies the shipped migration in a throwaway schema, with the two
// tables it references stubbed in that schema. The migration names public, so that
// qualifier is dropped to land it in the throwaway schema.
func scanAttemptsTestDB(t *testing.T) *sqlx.DB {
	t.Helper()

	dsn := os.Getenv("APP_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}

	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("scan_attempts_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	_, err = admin.Exec(fmt.Sprintf(`CREATE SCHEMA %s`, schema))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		_ = admin.Close()
	})

	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	query := parsed.Query()
	query.Set("search_path", schema)
	parsed.RawQuery = query.Encode()
	db, err := sqlx.Connect("postgres", parsed.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.Exec(`
		CREATE TABLE tenant (id uuid PRIMARY KEY);
		CREATE TABLE cloud_accounts (id uuid PRIMARY KEY, tenant uuid)`)
	require.NoError(t, err)

	files, err := filepath.Glob("../../migrations/migrations/app/*_add_rightsizing_scan_attempts.up.sql")
	require.NoError(t, err)
	require.Len(t, files, 1)
	migration, err := os.ReadFile(files[0])
	require.NoError(t, err)
	_, err = db.Exec(strings.ReplaceAll(string(migration), "public.", ""))
	require.NoError(t, err)
	return db
}

const (
	scanTestTenant  = "11111111-1111-1111-1111-111111111111"
	scanTestAccount = "22222222-2222-2222-2222-222222222222"
)

func addScanAttempt(t *testing.T, db *sqlx.DB, id, kind, scope, outcome string, startedAgo, progressAgo time.Duration) {
	t.Helper()
	now := time.Now()
	_, err := db.Exec(`INSERT INTO rightsizing_scan_attempts (attempt_id, tenant_id, account_id, kind, scope, outcome, started_at, progress_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`,
		id, scanTestTenant, scanTestAccount, kind, scope, outcome, now.Add(-startedAgo), now.Add(-progressAgo))
	require.NoError(t, err)
}

type sweptAttempt struct {
	AttemptId  string     `db:"attempt_id"`
	Outcome    string     `db:"outcome"`
	ReasonKind *string    `db:"reason_kind"`
	Reason     *string    `db:"reason"`
	EndedAt    *time.Time `db:"ended_at"`
}

func scanAttemptsById(t *testing.T, db *sqlx.DB) map[string]sweptAttempt {
	t.Helper()
	var rows []sweptAttempt
	require.NoError(t, db.Select(&rows, `SELECT attempt_id, outcome, reason_kind, reason, ended_at FROM rightsizing_scan_attempts`))
	byId := map[string]sweptAttempt{}
	for _, row := range rows {
		byId[row.AttemptId] = row
	}
	return byId
}

func scanTestDB(t *testing.T) *sqlx.DB {
	db := scanAttemptsTestDB(t)
	_, err := db.Exec(`INSERT INTO tenant (id) VALUES ($1)`, scanTestTenant)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO cloud_accounts (id, tenant) VALUES ($1, $2)`, scanTestAccount, scanTestTenant)
	require.NoError(t, err)
	return db
}

func TestSweepRightsizingScanAttemptsMarksSilentScansLost_DB(t *testing.T) {
	db := scanTestDB(t)
	const (
		silent   = "00000000-0000-0000-0000-000000000001"
		beating  = "00000000-0000-0000-0000-000000000002"
		finished = "00000000-0000-0000-0000-000000000003"
	)
	addScanAttempt(t, db, silent, "vertical", "", "running", 3*time.Hour, 20*time.Minute)
	addScanAttempt(t, db, beating, "vertical", "ns-1", "running", 3*time.Hour, 5*time.Minute)
	addScanAttempt(t, db, finished, "volume", "", "finished", 3*time.Hour, 3*time.Hour)

	lost, deleted, err := sweepRightsizingScanAttempts(db)
	require.NoError(t, err)
	assert.Equal(t, int64(1), lost)
	assert.Equal(t, int64(0), deleted)

	rows := scanAttemptsById(t, db)
	assert.Equal(t, "lost", rows[silent].Outcome, "no progress for 20 minutes")
	require.NotNil(t, rows[silent].ReasonKind)
	assert.Equal(t, "lost", *rows[silent].ReasonKind)
	require.NotNil(t, rows[silent].Reason)
	assert.Equal(t, "the scan stopped reporting progress", *rows[silent].Reason)
	assert.Nil(t, rows[silent].EndedAt, "when a lost scan ended is not known")
	assert.Equal(t, "running", rows[beating].Outcome, "a long scan that still reports progress is not lost")
	assert.Equal(t, "finished", rows[finished].Outcome, "only running attempts are swept")
}

func TestSweepRightsizingScanAttemptsKeepsTheLatestPerScope_DB(t *testing.T) {
	db := scanTestDB(t)
	const (
		oldest      = "00000000-0000-0000-0000-000000000011"
		older       = "00000000-0000-0000-0000-000000000012"
		recent      = "00000000-0000-0000-0000-000000000013"
		onlyInScope = "00000000-0000-0000-0000-000000000021"
		volumeOld   = "00000000-0000-0000-0000-000000000031"
		volumeNewer = "00000000-0000-0000-0000-000000000032"
	)
	day := 24 * time.Hour
	addScanAttempt(t, db, oldest, "vertical", "", "finished", 40*day, 40*day)
	addScanAttempt(t, db, older, "vertical", "", "stopped", 35*day, 35*day)
	addScanAttempt(t, db, recent, "vertical", "", "finished", day, day)
	addScanAttempt(t, db, onlyInScope, "vertical", "ns-1", "finished", 40*day, 40*day)
	addScanAttempt(t, db, volumeOld, "volume", "", "finished", 40*day, 40*day)
	addScanAttempt(t, db, volumeNewer, "volume", "", "finished", 31*day, 31*day)

	_, deleted, err := sweepRightsizingScanAttempts(db)
	require.NoError(t, err)
	assert.Equal(t, int64(3), deleted)

	rows := scanAttemptsById(t, db)
	assert.NotContains(t, rows, oldest)
	assert.NotContains(t, rows, older)
	assert.Contains(t, rows, recent)
	assert.Contains(t, rows, onlyInScope, "the latest attempt of a scope is kept however old, so the scope still has a status")
	assert.NotContains(t, rows, volumeOld)
	assert.Contains(t, rows, volumeNewer, "kinds are separate scopes")
}

func TestRightsizingScanAttemptsMigrationRollsBack_DB(t *testing.T) {
	db := scanTestDB(t)
	files, err := filepath.Glob("../../migrations/migrations/app/*_add_rightsizing_scan_attempts.down.sql")
	require.NoError(t, err)
	require.Len(t, files, 1)
	down, err := os.ReadFile(files[0])
	require.NoError(t, err)
	_, err = db.Exec(strings.ReplaceAll(string(down), "public.", ""))
	require.NoError(t, err)
	var exists bool
	require.NoError(t, db.Get(&exists, `SELECT to_regclass('rightsizing_scan_attempts') IS NOT NULL`))
	assert.False(t, exists)
}

func TestLatestRightsizingScansIsTheLatestAccountWideAttemptPerKind_DB(t *testing.T) {
	db := scanTestDB(t)
	const (
		otherAccount     = "33333333-3333-3333-3333-333333333333"
		verticalFinished = "00000000-0000-0000-0000-000000000041"
		verticalRunning  = "00000000-0000-0000-0000-000000000042"
		volumeStopped    = "00000000-0000-0000-0000-000000000051"
		namespaceScan    = "00000000-0000-0000-0000-000000000061"
		otherAccountScan = "00000000-0000-0000-0000-000000000071"
	)
	_, err := db.Exec(`INSERT INTO cloud_accounts (id, tenant) VALUES ($1, $2)`, otherAccount, scanTestTenant)
	require.NoError(t, err)
	addScanAttempt(t, db, verticalFinished, "vertical", "", "finished", 26*time.Hour, 25*time.Hour)
	_, err = db.Exec(`UPDATE rightsizing_scan_attempts SET ended_at = progress_at, workloads_total = 300, workloads_read = 288 WHERE attempt_id = $1`, verticalFinished)
	require.NoError(t, err)
	addScanAttempt(t, db, verticalRunning, "vertical", "", "running", 2*time.Minute, time.Minute)
	addScanAttempt(t, db, volumeStopped, "volume", "", "stopped", time.Hour, time.Hour)
	addScanAttempt(t, db, namespaceScan, "vertical", "ns-1", "finished", time.Minute, time.Minute)
	_, err = db.Exec(`INSERT INTO rightsizing_scan_attempts (attempt_id, tenant_id, account_id, kind, scope, outcome, started_at, progress_at)
		VALUES ($1, $2, $3, 'volume', '', 'running', now(), now())`, otherAccountScan, scanTestTenant, otherAccount)
	require.NoError(t, err)

	scans, err := latestRightsizingScans(db, scanTestAccount)
	require.NoError(t, err)
	require.Len(t, scans, 2)

	vertical, volume := scans[0], scans[1]
	assert.Equal(t, "vertical", vertical.Kind)
	assert.Equal(t, verticalRunning, vertical.AttemptId, "a namespace scan is not the account's scan, and the newer whole-account attempt wins")
	assert.Equal(t, "running", vertical.Outcome)
	require.NotNil(t, vertical.LastFinishedAt, "the age of the recommendations on screen")
	assert.WithinDuration(t, time.Now().Add(-25*time.Hour), *vertical.LastFinishedAt, time.Minute)

	assert.Equal(t, "volume", volume.Kind)
	assert.Equal(t, volumeStopped, volume.AttemptId)
	assert.Nil(t, volume.LastFinishedAt, "no volume scan has finished")

	_, err = latestRightsizingScans(db, "not-a-uuid")
	assert.Error(t, err)
}

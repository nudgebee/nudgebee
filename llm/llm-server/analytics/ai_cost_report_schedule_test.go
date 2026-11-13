package analytics

import (
	"database/sql"
	"os"
	"testing"
	"time"

	"nudgebee/llm/common"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveSendHour pins the fallback contract: a tenant that never set a
// custom hour, or whose stored value is malformed/out of range, must always
// resolve to defaultAiCostReportSendHourUTC rather than dropping out of the
// dispatch loop or panicking.
func TestResolveSendHour(t *testing.T) {
	cases := []struct {
		name  string
		value sql.NullString
		want  int
	}{
		{"unset (no configuration_store row)", sql.NullString{}, defaultAiCostReportSendHourUTC},
		{"midnight", sql.NullString{String: "0", Valid: true}, 0},
		{"last hour of the day", sql.NullString{String: "23", Valid: true}, 23},
		{"mid-day", sql.NullString{String: "14", Valid: true}, 14},
		{"out of range negative", sql.NullString{String: "-1", Valid: true}, defaultAiCostReportSendHourUTC},
		{"out of range high", sql.NullString{String: "24", Valid: true}, defaultAiCostReportSendHourUTC},
		{"non-numeric", sql.NullString{String: "not-an-hour", Valid: true}, defaultAiCostReportSendHourUTC},
		{"empty string", sql.NullString{String: "", Valid: true}, defaultAiCostReportSendHourUTC},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveSendHour(tc.value))
		})
	}
}

// TestTryClaimDispatch_SecondCallFindsExisting pins the idempotency contract
// RunAiCostReportDispatch depends on: a repeat claim for the same
// (tenant, report_date) — the ON CONFLICT DO NOTHING path — returns
// claimed=false, not an error, so a catch-up/retry fire skips silently
// instead of double-publishing.
func TestTryClaimDispatch_SecondCallFindsExisting(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	dbManager := &common.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}
	reportDate := time.Date(2026, 8, 10, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("INSERT INTO report_dispatch_log").
		WithArgs("tenant-1", aiCostReportName, "2026-08-10").
		WillReturnRows(sqlmock.NewRows([]string{"id"})) // ON CONFLICT DO NOTHING -> zero rows

	claimed, err := tryClaimDispatch(dbManager, "tenant-1", reportDate)
	require.NoError(t, err)
	assert.False(t, claimed)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestReleaseDispatchClaim_AllowsReclaim pins the fix for the bug where a
// compute/publish failure after a successful claim permanently blocked every
// later retry: releasing the claim must let a subsequent tryClaimDispatch
// for the same (tenant, report_date) succeed again.
func TestReleaseDispatchClaim_AllowsReclaim(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()

	dbManager := &common.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}
	reportDate := time.Date(2026, 8, 10, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery("INSERT INTO report_dispatch_log").
		WithArgs("tenant-1", aiCostReportName, "2026-08-10").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("claim-1"))
	claimed, err := tryClaimDispatch(dbManager, "tenant-1", reportDate)
	require.NoError(t, err)
	require.True(t, claimed, "first claim must succeed")

	mock.ExpectExec("DELETE FROM report_dispatch_log").
		WithArgs("tenant-1", aiCostReportName, "2026-08-10").
		WillReturnResult(sqlmock.NewResult(0, 1))
	require.NoError(t, releaseDispatchClaim(dbManager, "tenant-1", reportDate))

	mock.ExpectQuery("INSERT INTO report_dispatch_log").
		WithArgs("tenant-1", aiCostReportName, "2026-08-10").
		WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow("claim-2"))
	reclaimed, err := tryClaimDispatch(dbManager, "tenant-1", reportDate)
	require.NoError(t, err)
	assert.True(t, reclaimed, "claim released after a failed compute/publish must be reclaimable")

	require.NoError(t, mock.ExpectationsWereMet())
}

// TestAiCostDispatchClaim_DB runs the claim, release and mark-sent queries
// against a migrated database, the way CI's migrations-validate job does:
//
//	AI_COST_TEST_DATABASE_URL=postgres://... REQUIRE_DB_TESTS=true go test ./analytics/ -run '_DB$' -count=1
//
// It seeds and removes its own tenant.
func TestAiCostDispatchClaim_DB(t *testing.T) {
	dsn := os.Getenv("AI_COST_TEST_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but AI_COST_TEST_DATABASE_URL is not")
		}
		t.Skip("set AI_COST_TEST_DATABASE_URL to a migrated database to run the AI cost dispatch SQL tests")
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	dbManager := &common.DatabaseManager{Db: db}

	userID, tenantID := uuid.NewString(), uuid.NewString()
	_, err = db.Exec(`INSERT INTO users (id, username, display_name) VALUES ($1, $2, 'AI cost test user')`, userID, "ai-cost-test-"+userID)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO tenant (id, name, created_by, updated_by) VALUES ($1, $2, $3, $3)`, tenantID, "ai-cost-test-"+tenantID, userID)
	require.NoError(t, err)
	t.Cleanup(func() {
		// Both send records cascade with the tenant.
		if _, err := db.Exec(`DELETE FROM tenant WHERE id = $1`, tenantID); err != nil {
			t.Errorf("cleanup tenant: %v", err)
		}
		if _, err := db.Exec(`DELETE FROM users WHERE id = $1`, userID); err != nil {
			t.Errorf("cleanup user: %v", err)
		}
	})

	type sendRow struct {
		Report string         `db:"report"`
		Kind   string         `db:"kind"`
		SentAt sql.NullTime   `db:"sent_at"`
		Status sql.NullString `db:"outcome"`
	}
	rowsFor := func(day string) []sendRow {
		var rows []sendRow
		require.NoError(t, db.Select(&rows,
			`SELECT report, kind, sent_at, outcome FROM report_dispatch_log WHERE tenant_id = $1 AND report_date = $2`,
			tenantID, day))
		return rows
	}
	day := time.Date(2026, 8, 10, 0, 0, 0, 0, time.UTC)

	claimed, err := tryClaimDispatch(dbManager, tenantID, day)
	require.NoError(t, err)
	require.True(t, claimed, "first claim of the day must succeed")
	rows := rowsFor("2026-08-10")
	require.Len(t, rows, 1)
	assert.Equal(t, "ai_cost", rows[0].Report)
	assert.Equal(t, "scheduled", rows[0].Kind)
	assert.False(t, rows[0].SentAt.Valid, "a claim is not a send")
	var oldRows int
	require.NoError(t, db.Get(&oldRows, `SELECT count(*) FROM ai_cost_report_dispatch_log WHERE tenant_id = $1`, tenantID))
	assert.Zero(t, oldRows, "nothing is written to the old send record")

	again, err := tryClaimDispatch(dbManager, tenantID, day)
	require.NoError(t, err)
	assert.False(t, again, "a second claim for the same tenant and day must be refused")

	require.NoError(t, releaseDispatchClaim(dbManager, tenantID, day))
	assert.Empty(t, rowsFor("2026-08-10"), "release frees the day")
	reclaimed, err := tryClaimDispatch(dbManager, tenantID, day)
	require.NoError(t, err)
	require.True(t, reclaimed, "a released day can be claimed again")

	require.NoError(t, markDispatchSent(dbManager, tenantID, day, "queued"))
	rows = rowsFor("2026-08-10")
	require.Len(t, rows, 1)
	assert.True(t, rows[0].SentAt.Valid)
	assert.Equal(t, "queued", rows[0].Status.String)
	require.NoError(t, releaseDispatchClaim(dbManager, tenantID, day))
	assert.Len(t, rowsFor("2026-08-10"), 1, "release never removes a report that went out")

	// A report sent before the switch is recorded only in the old table, and
	// must not go out again.
	sentBefore := time.Date(2026, 8, 11, 0, 0, 0, 0, time.UTC)
	_, err = db.Exec(`INSERT INTO ai_cost_report_dispatch_log (tenant_id, report_date) VALUES ($1, $2)`, tenantID, "2026-08-11")
	require.NoError(t, err)
	claimedOld, err := tryClaimDispatch(dbManager, tenantID, sentBefore)
	require.NoError(t, err)
	assert.False(t, claimedOld, "a day already sent from the old send record must be refused")
	assert.Empty(t, rowsFor("2026-08-11"))
}

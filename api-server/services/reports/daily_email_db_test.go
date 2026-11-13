package reports

import (
	"fmt"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// dispatchLogDB gives a test its own schema holding report_dispatch_log as the
// migration creates it (without the foreign keys, which need tenant and users).
func dispatchLogDB(t *testing.T) *sqlx.DB {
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
	schema := fmt.Sprintf("daily_email_test_%d_%d", os.Getpid(), time.Now().UnixNano())
	_, err = admin.Exec(fmt.Sprintf(`CREATE SCHEMA %s`, schema))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = admin.Exec(fmt.Sprintf(`DROP SCHEMA IF EXISTS %s CASCADE`, schema))
		_ = admin.Close()
	})
	parsed, err := url.Parse(dsn)
	require.NoError(t, err)
	q := parsed.Query()
	q.Set("search_path", schema)
	parsed.RawQuery = q.Encode()
	db, err := sqlx.Connect("postgres", parsed.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.Exec(`
		CREATE TABLE report_dispatch_log (
			id          uuid NOT NULL DEFAULT gen_random_uuid() PRIMARY KEY,
			tenant_id   uuid NOT NULL,
			report      text NOT NULL,
			report_date date NOT NULL,
			kind        text NOT NULL CHECK (kind IN ('scheduled', 'manual')),
			created_at  timestamptz NOT NULL DEFAULT now(),
			sent_at     timestamptz,
			outcome     text,
			created_by  uuid
		);
		CREATE UNIQUE INDEX report_dispatch_log_scheduled_key
			ON report_dispatch_log (tenant_id, report, report_date) WHERE kind = 'scheduled';`)
	require.NoError(t, err)
	return db
}

const dispatchTenant = "11111111-1111-4111-8111-111111111111"

func TestClaimDailyEmail_DB(t *testing.T) {
	db := dispatchLogDB(t)
	day := time.Date(2026, 11, 11, 0, 0, 0, 0, time.UTC)

	first, ok, err := claimDailyEmail(db, dispatchTenant, ReportDailyHighlights, day)
	require.NoError(t, err)
	require.True(t, ok, "a new slot is claimed")

	_, ok, err = claimDailyEmail(db, dispatchTenant, ReportDailyHighlights, day)
	require.NoError(t, err)
	assert.False(t, ok, "a fresh claim is not taken twice")

	other, ok, err := claimDailyEmail(db, dispatchTenant, ReportDailyAgentStatus, day)
	require.NoError(t, err)
	assert.True(t, ok, "each email has its own claim")

	// A claim with no send after the stale window is taken over, with a new
	// created_at that fences the first run out.
	_, err = db.Exec(`UPDATE report_dispatch_log SET created_at = now() - interval '20 minutes' WHERE id = $1`, first.Id)
	require.NoError(t, err)
	var stale time.Time
	require.NoError(t, db.Get(&stale, `SELECT created_at FROM report_dispatch_log WHERE id = $1`, first.Id))
	staleClaim := dispatchClaim{Id: first.Id, CreatedAt: stale}

	second, ok, err := claimDailyEmail(db, dispatchTenant, ReportDailyHighlights, day)
	require.NoError(t, err)
	require.True(t, ok, "a stale claim is taken over")
	assert.Equal(t, first.Id, second.Id)
	assert.True(t, second.CreatedAt.After(stale))

	// The first run, finishing late, can neither release nor complete it.
	require.NoError(t, releaseDailyEmail(db, staleClaim))
	require.NoError(t, completeDailyEmail(db, staleClaim, queuedEmail(ReportDailyHighlights)))
	var sent *time.Time
	require.NoError(t, db.Get(&sent, `SELECT sent_at FROM report_dispatch_log WHERE id = $1`, first.Id))
	assert.Nil(t, sent, "the late run changed nothing")

	// The current run completes it; then even a stale-looking row stays sent.
	require.NoError(t, completeDailyEmail(db, second, queuedEmail(ReportDailyHighlights)))
	_, err = db.Exec(`UPDATE report_dispatch_log SET created_at = now() - interval '2 hours' WHERE id = $1`, first.Id)
	require.NoError(t, err)
	_, ok, err = claimDailyEmail(db, dispatchTenant, ReportDailyHighlights, day)
	require.NoError(t, err)
	assert.False(t, ok, "a sent email is never claimed again that day")

	// A released claim (failed send) is free for the next run.
	require.NoError(t, releaseDailyEmail(db, other))
	_, ok, err = claimDailyEmail(db, dispatchTenant, ReportDailyAgentStatus, day)
	require.NoError(t, err)
	assert.True(t, ok, "a failed send is retried")

	// The next day is a new slot.
	_, ok, err = claimDailyEmail(db, dispatchTenant, ReportDailyHighlights, day.AddDate(0, 0, 1))
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestReserveSendNow_DB(t *testing.T) {
	db := dispatchLogDB(t)
	// Postgres keeps microseconds and rounds the rest, so a nanosecond time can
	// be stored just after itself and the wait below read as over 4 minutes.
	now := time.Now().Truncate(time.Microsecond)

	rows, err := reserveSendNow(db, dispatchTenant, "", now)
	require.NoError(t, err)
	assert.Len(t, rows, len(dailyEmailSenders), "one manual row per email")

	_, err = reserveSendNow(db, dispatchTenant, "", now.Add(time.Minute))
	require.Error(t, err, "a second send within the cooldown is refused")
	assert.Equal(t, "The daily email was just sent. Try again in 4 minutes.", err.Error())

	_, err = reserveSendNow(db, "22222222-2222-4222-8222-222222222222", "", now.Add(time.Minute))
	assert.NoError(t, err, "the cooldown is per tenant")

	_, err = reserveSendNow(db, dispatchTenant, "", now.Add(DailyEmailSendNowCooldown+time.Second))
	assert.NoError(t, err, "allowed again after the cooldown")

	// Manual rows never block the scheduled send of the same day.
	_, ok, err := claimDailyEmail(db, dispatchTenant, ReportDailyHighlights, now.UTC())
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestSentDailyEmailDates_DB(t *testing.T) {
	db := dispatchLogDB(t)
	now := time.Date(2026, 11, 12, 9, 0, 0, 0, time.UTC)
	today, yesterday, older := now, now.AddDate(0, 0, -1), now.AddDate(0, 0, -3)

	sentClaim, _, err := claimDailyEmail(db, dispatchTenant, ReportDailyHighlights, today)
	require.NoError(t, err)
	require.NoError(t, completeDailyEmail(db, sentClaim, queuedEmail(ReportDailyHighlights)))
	_, _, err = claimDailyEmail(db, dispatchTenant, ReportDailyHighlights, yesterday) // claimed, never sent
	require.NoError(t, err)
	oldClaim, _, err := claimDailyEmail(db, dispatchTenant, ReportDailyHighlights, older)
	require.NoError(t, err)
	require.NoError(t, completeDailyEmail(db, oldClaim, queuedEmail(ReportDailyHighlights)))
	_, err = reserveSendNow(db, dispatchTenant, "", now) // manual rows never count
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO report_dispatch_log (tenant_id, report, report_date, kind, sent_at)
		VALUES ($1, 'ai_cost', $2, 'scheduled', now())`, dispatchTenant, yesterday.Format("2006-01-02")) // nor do other reports' sends
	require.NoError(t, err)

	sent, err := sentDailyEmailDates(db, dispatchTenant, now)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"2026-11-12": true}, sent)
	assert.True(t, time.Date(2026, 11, 13, 5, 0, 0, 0, time.UTC).Equal(nextDailyEmailSend(now, 5, sent)))
}

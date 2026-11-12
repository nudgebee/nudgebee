package nb

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// A playbook_fold row is one playbook update. Its JSON key is read with the
// guarded CASE (other rows' analysis is plain text), age alone removes it, and
// the newest rows per account and key are what survive the count bound.
func TestPlaybookFoldRetentionQuery(t *testing.T) {
	query := strings.Join(strings.Fields(playbookFoldRetentionQuery(90, 200, 10)), " ")
	assert.Contains(t, query, "PARTITION BY a.cloud_account_id, (CASE WHEN a.analysis_type = 'playbook_fold' THEN (a.analysis::jsonb) ->> 'key' END)")
	assert.Contains(t, query, "ORDER BY a.recorded_at DESC, a.id DESC")
	assert.Contains(t, query, "WHERE a.analysis_type = 'playbook_fold'")
	assert.Contains(t, query, "->> 'state' END) NOT IN ('queued', 'claimed')", "the backlog is not history")
	assert.Contains(t, query, "WHERE ts < now() - interval '90 days' OR rn > 200 LIMIT 10")
	assert.NotContains(t, query, "NOT EXISTS", "a recent sibling must not keep an old playbook update")
}

// The job runs before the event jobs, so an event freed by it goes in the same run.
func TestPlaybookFoldRetentionRunsBeforeEventRetention(t *testing.T) {
	src, err := os.ReadFile("service.go")
	require.NoError(t, err)
	fold := strings.Index(string(src), `Name:      "event_log_analysis_playbook_fold"`)
	events := strings.Index(string(src), `Name:      "events_normal"`)
	require.Positive(t, fold)
	require.Positive(t, events)
	assert.Less(t, fold, events)
}

// TestPlaybookFoldRetention_DB runs the playbook_fold job and the normal-event
// job against a real Postgres, in a throwaway schema holding just the tables
// they read (event_log_analysis keeps its RESTRICT key to events, which is why
// an event with analysis rows is skipped). It takes its own variable because
// it runs delete jobs; any Postgres will do:
//
//	cd api-server/services && RETENTION_TEST_DATABASE_URL='postgres://...' REQUIRE_DB_TESTS=true \
//	  go test ./nb/ -run 'TestPlaybookFoldRetention_DB' -v
func TestPlaybookFoldRetention_DB(t *testing.T) {
	dsn := os.Getenv("RETENTION_TEST_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but RETENTION_TEST_DATABASE_URL is not")
		}
		t.Skip("set RETENTION_TEST_DATABASE_URL to a Postgres database to run the retention SQL test")
	}
	const schema = "zz_playbook_fold_retention_test"
	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })
	drop := func() { _, _ = admin.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`) }
	drop()
	t.Cleanup(drop)
	_, err = admin.Exec(`CREATE SCHEMA ` + schema)
	require.NoError(t, err)

	// Every connection of this pool resolves unqualified names in the schema
	// only, so the jobs below cannot reach public tables.
	sep := "?"
	if strings.Contains(dsn, "?") {
		sep = "&"
	}
	db, err := sqlx.Connect("postgres", dsn+sep+"search_path="+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	var searchPath string
	require.NoError(t, db.Get(&searchPath, `SHOW search_path`))
	require.Equal(t, schema, searchPath, "refusing to run delete jobs outside the throwaway schema")

	mustExec := func(q string, args ...any) {
		t.Helper()
		_, err := db.Exec(q, args...)
		require.NoError(t, err, q)
	}
	mustExec(`CREATE TABLE events (id uuid PRIMARY KEY, created_at timestamp NOT NULL, priority text NOT NULL)`)
	mustExec(`CREATE TABLE event_log_analysis (
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(),
		event_id uuid NOT NULL REFERENCES events(id) ON DELETE RESTRICT,
		cloud_account_id uuid, event_fingerprint text, event_aggregation_key text,
		analysis_type text, status text, analysis text,
		recorded_at timestamp NOT NULL DEFAULT now(), updated_at timestamp)`)
	mustExec(`CREATE TABLE llm_conversation_feedback (session_id text, module text)`)
	mustExec(`CREATE TABLE event_classification (id uuid PRIMARY KEY, event_id uuid)`)
	mustExec(`CREATE TABLE event_bulk_operations (classification_id uuid)`)

	accountA, accountB := uuid.NewString(), uuid.NewString()
	event := func(ageDays int) string {
		id := uuid.NewString()
		mustExec(`INSERT INTO events (id, created_at, priority) VALUES ($1, now() - make_interval(days => $2), 'LOW')`, id, ageDays)
		return id
	}
	analysis := func(eventID, account, analysisType, body string, at time.Duration) string {
		id := uuid.NewString()
		mustExec(`INSERT INTO event_log_analysis
			(id, event_id, cloud_account_id, event_fingerprint, event_aggregation_key, analysis_type, status, analysis, recorded_at)
			VALUES ($1, $2, $3, 'fp-crashloop', 'PodCrashLooping', $4, 'COMPLETED', $5, now() - make_interval(secs => $6))`,
			id, eventID, account, analysisType, body, int(at.Seconds()))
		return id
	}
	fold := func(eventID, account, key string, at time.Duration) string {
		return analysis(eventID, account, "playbook_fold", fmt.Sprintf(`{"state":"done","key":%q,"source_id":%q}`, key, uuid.NewString()), at)
	}
	day := 24 * time.Hour

	// An old event whose only analysis is an old playbook update, while the
	// same alert keeps firing: the recent sibling must not keep it.
	oldEvent := event(100)
	oldFold := fold(oldEvent, accountA, "podcrashlooping", 95*day)
	newEvent := event(1)
	newFold := fold(newEvent, accountA, "podcrashlooping", time.Hour)
	// Other analysis types keep the recency rule: an old summary with a recent
	// sibling stays, and so does its event.
	summaryEvent := event(100)
	oldSummary := analysis(summaryEvent, accountA, "summary", "plain text, not JSON", 95*day)
	analysis(newEvent, accountA, "summary", "plain text, not JSON", time.Hour)
	// One key over the bound: the five oldest go. The same key in another
	// account is counted on its own.
	var bounded []string
	for i := 0; i < playbookFoldKeep+5; i++ {
		bounded = append(bounded, fold(newEvent, accountA, "highcpu", time.Duration(i+2)*time.Minute))
	}
	for i := 0; i < 3; i++ {
		fold(newEvent, accountB, "highcpu", time.Duration(i+2)*time.Minute)
	}
	// The queue's backlog is not history: newer queued and claimed rows neither count toward the bound nor go.
	var backlog []string
	for i, state := range []string{"queued", "claimed", "queued"} {
		backlog = append(backlog, analysis(newEvent, accountA, "playbook_fold",
			fmt.Sprintf(`{"state":%q,"key":"highcpu","source_id":%q}`, state, uuid.NewString()), time.Duration(i)*time.Second))
	}

	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: db}, nil
	})
	t.Cleanup(func() { database.RegisterDatabaseManagerHook(database.Metastore, nil) })
	oldAnalysisDays, oldNormalDays := config.Config.NBRetentionDaysEventAnalysis, config.Config.NBRetentionDaysEventsNormal
	config.Config.NBRetentionDaysEventAnalysis, config.Config.NBRetentionDaysEventsNormal = 90, 30
	t.Cleanup(func() {
		config.Config.NBRetentionDaysEventAnalysis, config.Config.NBRetentionDaysEventsNormal = oldAnalysisDays, oldNormalDays
	})

	CleanupData(security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil), "event_log_analysis_playbook_fold", "events_normal")

	exists := func(table, id string) bool {
		t.Helper()
		var n int
		require.NoError(t, db.Get(&n, `SELECT count(*) FROM `+table+` WHERE id = $1`, id))
		return n == 1
	}
	assert.False(t, exists("event_log_analysis", oldFold), "an old playbook update goes despite a recent one for the alert")
	assert.False(t, exists("events", oldEvent), "its event is no longer held past retention")
	assert.True(t, exists("event_log_analysis", newFold))
	assert.True(t, exists("events", newEvent))
	assert.True(t, exists("event_log_analysis", oldSummary), "other analysis types are unchanged")
	assert.True(t, exists("events", summaryEvent))

	countKey := func(account string) int {
		t.Helper()
		var n int
		require.NoError(t, db.Get(&n, `SELECT count(*) FROM event_log_analysis a
			WHERE a.analysis_type = 'playbook_fold' AND a.cloud_account_id = $1
			  AND (CASE WHEN a.analysis_type = 'playbook_fold' THEN (a.analysis::jsonb) ->> 'key' END) = 'highcpu'`, account))
		return n
	}
	assert.Equal(t, playbookFoldKeep+len(backlog), countKey(accountA))
	for _, id := range backlog {
		assert.True(t, exists("event_log_analysis", id), "a queued or claimed row is never removed")
	}
	assert.Equal(t, 3, countKey(accountB))
	for _, id := range bounded[:playbookFoldKeep] {
		require.True(t, exists("event_log_analysis", id), "the newest rows are kept")
	}
	for _, id := range bounded[playbookFoldKeep:] {
		assert.False(t, exists("event_log_analysis", id), "the oldest rows beyond the bound go")
	}
}

package analytics

import (
	"os"
	"testing"
	"time"

	"nudgebee/llm/common"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
)

// The columns the time-aggregates query may read, as this release's migrations create them. event_log_analysis has
// no started_at here: a query that reads it fails for every account.
const timeAggregatesSchema = `
CREATE TEMP TABLE llm_conversations (id uuid, account_id uuid, source text, title text, status text, created_at timestamp, updated_at timestamp);
CREATE TEMP TABLE llm_conversation_messages (id uuid, conversation_id uuid, role text, message_type text, status text, response text,
	metadata jsonb, created_at timestamp, responded_at timestamp);
CREATE TEMP TABLE llm_conversation_agent (id uuid, conversation_id uuid, parent_agent_id uuid, created_at timestamp, updated_at timestamp);
CREATE TEMP TABLE llm_conversation_tool_calls (id uuid, conversation_id uuid, tool_name varchar(100), tool_type text, parameters text,
	metadata jsonb, created_at timestamp, updated_at timestamp);
CREATE TEMP TABLE llm_conversation_references (id uuid, conversation_id text, message_id text, reference_type varchar(50), metadata jsonb, created_at timestamptz);
CREATE TEMP TABLE llm_conversation_feedback (id serial, module text, useful boolean, cloud_account_id uuid, updated_at timestamp);
CREATE TEMP TABLE events (id uuid, tenant uuid, cloud_account_id uuid, nb_status text, computed_priority text, created_at timestamp);
CREATE TEMP TABLE event_log_analysis (id uuid, event_id uuid, cloud_account_id uuid, analysis_type varchar, analysis text, status text, trigger text,
	recorded_at timestamp NOT NULL DEFAULT now(), updated_at timestamp);
CREATE TEMP TABLE event_analysis_mapping (event_id uuid, analysis_id uuid, analysis_type text);
CREATE TEMP TABLE event_resolution (id uuid, event_id uuid, type text, data jsonb, status text, resolver_type text, pr_lifecycle_state text, created_at timestamp);
CREATE TEMP TABLE incidents (id uuid, cloud_account_id uuid, status text, started_at timestamp, closed_at timestamp);
CREATE TEMP TABLE cloud_accounts (id uuid, tenant uuid);`

func TestConversationTimeAggregatesPostgres(t *testing.T) {
	dsn := os.Getenv("WORK_QUEUE_TEST_DB_URL")
	if dsn == "" {
		t.Skip("set WORK_QUEUE_TEST_DB_URL to a disposable PostgreSQL database")
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1) // temp tables live on one connection
	exec := func(query string, args ...any) {
		t.Helper()
		_, err := db.Exec(query, args...)
		require.NoError(t, err)
	}
	exec(timeAggregatesSchema)

	const (
		tenant  = "00000000-0000-4000-8000-000000000001"
		account = "00000000-0000-4000-8000-000000000002"
		event   = "00000000-0000-4000-8000-000000000003"
		conv    = "00000000-0000-4000-8000-000000000004"
		logRow  = "00000000-0000-4000-8000-000000000005"
		rcaRow  = "00000000-0000-4000-8000-000000000006"
		rerun   = "00000000-0000-4000-8000-000000000007"
		old     = "00000000-0000-4000-8000-000000000008"
	)
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	exec(`INSERT INTO events (id, tenant, cloud_account_id, created_at) VALUES ($1, $2, $3, $4)`, event, tenant, account, at)
	exec(`INSERT INTO llm_conversations VALUES ($1, $2, 'Investigation', $3, 'COMPLETED', $4, $5)`,
		conv, account, "Event details - "+event, at, at.Add(5*time.Minute))
	exec(`INSERT INTO llm_conversation_messages (id, conversation_id, role, message_type, status, created_at)
		VALUES ($1, $1, 'human', 'generation', 'COMPLETED', $2)`, conv, at)

	// The automatic run starts 30s after the alert and its root cause is ready at 5m. A person re-runs it an hour
	// later. The last run is outside the window.
	for _, row := range []struct {
		id, kind string
		trigger  any
		at       time.Time
	}{
		{logRow, "log_analysis", "automatic", at.Add(30 * time.Second)},
		{rcaRow, "investigation", nil, at.Add(5 * time.Minute)},
		{rerun, "log_analysis", "rerun", at.Add(time.Hour)},
		{old, "log_analysis", "automatic", at.Add(-48 * time.Hour)},
	} {
		exec(`INSERT INTO event_log_analysis (id, event_id, cloud_account_id, analysis_type, status, trigger, recorded_at, updated_at)
			VALUES ($1, $2, $3, $4, 'COMPLETED', $5, $6, $6)`, row.id, event, account, row.kind, row.trigger, row.at)
	}
	exec(`INSERT INTO event_analysis_mapping (event_id, analysis_type, analysis_id) VALUES ($1, 'log_analysis', $2), ($1, 'investigation', $3)`,
		event, logRow, rcaRow)

	store := &Store{dbManager: &common.DatabaseManager{Db: db}}
	got, err := store.GetConversationTimeAggregates(ConversationTimeAggregatesFilter{
		AccountIDs: []string{account}, TenantID: tenant, StartDate: at.Add(-time.Hour), EndDate: at.Add(2 * time.Hour),
		Sources: []string{"Investigation"}, EventScoped: true,
	})
	require.NoError(t, err)
	require.Equal(t, 1, got.CompletedCount)
	require.Equal(t, 1, got.PickupMeasuredCount)
	require.InDelta(t, 30, got.MedianPickupSeconds, 0.01)
	require.Equal(t, 1, got.RootCauseMeasuredCount)
	require.InDelta(t, 300, got.MedianRootCauseSeconds, 0.01)
	require.Equal(t, 1, got.RunsAutomatic)
	require.Equal(t, 1, got.RunsRerun)
	require.Equal(t, 2, got.RunsTotal)
}

package event

import (
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"testing"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An event resolution settled Failed because its agent task timed out must flip to
// Success when the agent reports COMPLETED later, and record the undo state a
// Success settle records; otherwise the applied action could not be undone.
func TestSettleLateEventAgentReports_DB(t *testing.T) {
	dsn := os.Getenv("APP_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}
	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("late_event_report_test_%d_%d", os.Getpid(), time.Now().UnixNano())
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
		CREATE TABLE agent_task (id uuid PRIMARY KEY, status text, response jsonb);
		CREATE TABLE event_resolution (id uuid PRIMARY KEY, type text, status text, type_reference_id text,
			status_message text, data jsonb, updated_at timestamp DEFAULT now());`)
	require.NoError(t, err)

	const (
		lateRes, lateTask     = "20000000-0000-4000-8000-0000000000e1", "30000000-0000-4000-8000-0000000000e1"
		silentRes, silentTask = "20000000-0000-4000-8000-0000000000e2", "30000000-0000-4000-8000-0000000000e2"
	)
	// One statement per Exec: Postgres refuses several commands in a parameterised statement.
	_, err = db.Exec(`INSERT INTO agent_task VALUES
			($1, 'COMPLETED', '{"success": true, "previous_replicas": 3}'),
			($2, 'TIMEOUT', '{"timed_out_after_pickup": true}')`, lateTask, silentTask)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO event_resolution (id, type, status, type_reference_id, status_message, updated_at) VALUES
			($1, 'DeploymentChange', 'Failed', $2, 'timed out', now() - interval '1 hour'),
			($3, 'DeploymentChange', 'Failed', $4, 'timed out', now() - interval '1 hour')`, lateRes, lateTask, silentRes, silentTask)
	require.NoError(t, err)

	ctx := security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
	require.NoError(t, settleLateAgentReports(ctx, &database.DatabaseManager{Db: db}))

	var late struct {
		Status   string `db:"status"`
		Replicas *int   `db:"replicas"`
	}
	require.NoError(t, db.Get(&late, `SELECT status, (data->'before'->>'replicas')::int AS replicas FROM event_resolution WHERE id = $1`, lateRes))
	assert.Equal(t, "Success", late.Status)
	require.NotNil(t, late.Replicas, "the late success must record the undo state")
	assert.Equal(t, 3, *late.Replicas)

	var silent string
	require.NoError(t, db.Get(&silent, `SELECT status FROM event_resolution WHERE id = $1`, silentRes))
	assert.Equal(t, "Failed", silent, "a task that never reported stays Failed")
}

package recommendation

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

// A picked-up agent task that timed out settles its resolution Failed and reopens
// the recommendation. If the agent then reports COMPLETED, the change was applied:
// the sweep must settle the resolution Success and close the recommendation. Only
// that case moves; other Failed resolutions stay as they are.
func TestSettleLateAgentReports_DB(t *testing.T) {
	dsn := os.Getenv("APP_DATABASE_URL")
	if dsn == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}
	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	schema := fmt.Sprintf("late_agent_report_test_%d_%d", os.Getpid(), time.Now().UnixNano())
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
		CREATE TABLE recommendation (id uuid PRIMARY KEY, status text, updated_at timestamp);
		CREATE TABLE recommendation_resolution (id uuid PRIMARY KEY, recommendation_id uuid, type text, status text,
			type_reference_id text, status_message text, created_at timestamp DEFAULT now(), updated_at timestamp DEFAULT now());`)
	require.NoError(t, err)
	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: db}, nil
	})

	const (
		lateRec, lateRes, lateTask       = "10000000-0000-4000-8000-000000000001", "20000000-0000-4000-8000-000000000001", "30000000-0000-4000-8000-000000000001"
		silentRec, silentRes, silentTask = "10000000-0000-4000-8000-000000000002", "20000000-0000-4000-8000-000000000002", "30000000-0000-4000-8000-000000000002"
		oldRec, oldRes, oldTask          = "10000000-0000-4000-8000-000000000003", "20000000-0000-4000-8000-000000000003", "30000000-0000-4000-8000-000000000003"
		prRec, prRes                     = "10000000-0000-4000-8000-000000000004", "20000000-0000-4000-8000-000000000004"
	)
	seed := func(rec, res, typ, ref, taskStatus string, failedAgo time.Duration) {
		_, err := db.Exec(`INSERT INTO recommendation (id, status, updated_at) VALUES ($1, 'Open', now())`, rec)
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO recommendation_resolution (id, recommendation_id, type, status, type_reference_id, status_message, updated_at)
			VALUES ($1, $2, $3, 'Failed', $4, 'timed out', $5)`, res, rec, typ, ref, time.Now().UTC().Add(-failedAgo))
		require.NoError(t, err)
		if taskStatus != "" {
			_, err = db.Exec(`INSERT INTO agent_task (id, status) VALUES ($1, $2)`, ref, taskStatus)
			require.NoError(t, err)
		}
	}
	seed(lateRec, lateRes, "DeploymentChange", lateTask, "COMPLETED", time.Hour)      // agent reported after the timeout
	seed(silentRec, silentRes, "DeploymentChange", silentTask, "TIMEOUT", time.Hour)  // agent never reported
	seed(oldRec, oldRes, "DeploymentChange", oldTask, "COMPLETED", 30*24*time.Hour)   // outside the window
	seed(prRec, prRes, "PullRequest", "https://github.com/o/r/pull/1", "", time.Hour) // not an agent task

	ctx := security.NewRequestContextForSuperAdmin(slog.Default(), nil, nil)
	require.NoError(t, settleLateAgentReports(ctx, &database.DatabaseManager{Db: db}))

	status := func(table, id string) string {
		var s string
		require.NoError(t, db.Get(&s, `SELECT status FROM `+table+` WHERE id = $1`, id))
		return s
	}
	assert.Equal(t, "Success", status("recommendation_resolution", lateRes))
	assert.Equal(t, "Closed", status("recommendation", lateRec), "the applied change closes its recommendation")
	for _, id := range []string{silentRes, oldRes, prRes} {
		assert.Equal(t, "Failed", status("recommendation_resolution", id), id)
	}
	for _, id := range []string{silentRec, oldRec, prRec} {
		assert.Equal(t, "Open", status("recommendation", id), id)
	}

	// Running again changes nothing.
	require.NoError(t, settleLateAgentReports(ctx, &database.DatabaseManager{Db: db}))
	assert.Equal(t, "Success", status("recommendation_resolution", lateRes))
}

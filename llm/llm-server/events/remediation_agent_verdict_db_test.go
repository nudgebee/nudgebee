package events

import (
	"context"
	"encoding/json"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// agentVerdictDB is an isolated schema with the run and event tables, on a disposable PostgreSQL database
// (REMEDIATION_RUN_TEST_DB_URL, as the other remediation database tests).
func agentVerdictDB(t *testing.T) *sqlx.DB {
	t.Helper()
	dsn := os.Getenv("REMEDIATION_RUN_TEST_DB_URL")
	if dsn == "" {
		t.Skip("set REMEDIATION_RUN_TEST_DB_URL to a disposable PostgreSQL database")
	}
	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	schema := "agent_verdict_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := sqlx.Connect("postgres", u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close(); _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE"); _ = admin.Close() })
	_, err = db.Exec(`CREATE TABLE events (id uuid PRIMARY KEY, cloud_account_id uuid NOT NULL);
		CREATE TABLE event_resolution (id uuid PRIMARY KEY, event_id uuid, type text, status text, data jsonb)`)
	require.NoError(t, err)
	return db
}

// The follow-up agent's verdict lives in data.followup.agent only: recording it never touches the code's verdict,
// a failed command is not_fixed whatever the agent said, an ended follow-up refuses it, and a follow-up that ends
// without one stores unclear with how it ended.
func TestAgentVerdictStore(t *testing.T) {
	db := agentVerdictDB(t)
	ctx := context.Background()
	event := uuid.NewString()
	_, err := db.Exec(`INSERT INTO events VALUES ($1, $2)`, event, uuid.NewString())
	require.NoError(t, err)
	run := func(status string) string {
		id := uuid.NewString()
		_, err := db.Exec(`INSERT INTO event_resolution VALUES ($1, $2, 'CommandExecution', $3,
			'{"plan_facts":{"risky":true},"followup":{"verdict":"not_fixed","claimed_at":"x"}}')`, id, event, status)
		require.NoError(t, err)
		return id
	}
	followup := func(id string) map[string]any {
		var raw []byte
		require.NoError(t, db.Get(&raw, `SELECT data->'followup' FROM event_resolution WHERE id = $1`, id))
		var f map[string]any
		require.NoError(t, json.Unmarshal(raw, &f))
		return f
	}
	agent := func(id string) map[string]any { a, _ := followup(id)["agent"].(map[string]any); return a }

	ok := run(RunStatusSuccess)
	n, err := RecordFollowupVerdict(ctx, db, ok, AgentVerdictUnclear, "too early")
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	n, err = RecordFollowupVerdict(ctx, db, ok, AgentVerdictFixed, "pods ready, alert closed")
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	assert.Equal(t, "fixed", agent(ok)["verdict"], "a later turn's verdict replaces the earlier one")
	assert.Equal(t, "pods ready, alert closed", agent(ok)["reason"])
	assert.Equal(t, "not_fixed", followup(ok)["verdict"], "the code's verdict is untouched")

	n, err = FinishFollowup(ctx, db, ok, `{"outcome":"reported"}`)
	require.NoError(t, err)
	assert.EqualValues(t, 1, n)
	assert.Equal(t, "fixed", agent(ok)["verdict"], "finishing keeps a recorded verdict")
	n, err = RecordFollowupVerdict(ctx, db, ok, AgentVerdictNotFixed, "late")
	require.NoError(t, err)
	assert.Zero(t, n, "an ended follow-up refuses a verdict")

	failed := run(RunStatusFailed)
	_, err = RecordFollowupVerdict(ctx, db, failed, AgentVerdictFixed, "looks fine")
	require.NoError(t, err)
	assert.Equal(t, "not_fixed", agent(failed)["verdict"])
	assert.Equal(t, "the command failed", agent(failed)["reason"])

	silent := run(RunStatusSuccess)
	_, err = FinishFollowup(ctx, db, silent, `{"outcome":"superseded"}`)
	require.NoError(t, err)
	assert.Equal(t, "unclear", agent(silent)["verdict"])
	assert.Equal(t, "no verdict recorded: superseded", agent(silent)["reason"])
	assert.NotEmpty(t, followup(silent)["done_at"])

	silentFailed := run(RunStatusFailed)
	_, err = FinishFollowup(ctx, db, silentFailed, `{"outcome":"failed"}`)
	require.NoError(t, err)
	assert.Equal(t, "not_fixed", agent(silentFailed)["verdict"])

}

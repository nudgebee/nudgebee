package event

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/security"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// postProcessStateTestDDL is the event_post_process_state table as the V1113
// migration creates it. Fixtures whose events table InsertEvent writes to need
// it, because the insert writes both in one statement.
const postProcessStateTestDDL = `CREATE TABLE event_post_process_state (
	event_id uuid PRIMARY KEY REFERENCES events (id) ON DELETE CASCADE,
	created_at timestamptz NOT NULL DEFAULT now(),
	ready_at timestamptz,
	claimed_at timestamptz,
	claim_count integer NOT NULL DEFAULT 0,
	redriven_at timestamptz,
	done_at timestamptz)`

type postProcessStateRow struct {
	Ready      bool `db:"ready"`
	Claimed    bool `db:"claimed"`
	Done       bool `db:"done"`
	Redriven   bool `db:"redriven"`
	ClaimCount int  `db:"claim_count"`
}

func readPostProcessState(t *testing.T, db *sqlx.DB, eventID string) (postProcessStateRow, bool) {
	t.Helper()
	var rows []postProcessStateRow
	require.NoError(t, db.Select(&rows, `SELECT ready_at IS NOT NULL AS ready, claimed_at IS NOT NULL AS claimed,
		done_at IS NOT NULL AS done, redriven_at IS NOT NULL AS redriven, claim_count
		FROM event_post_process_state WHERE event_id = $1`, eventID))
	if len(rows) == 0 {
		return postProcessStateRow{}, false
	}
	return rows[0], true
}

func firingTestEvent(findingID string) Event {
	start := time.Date(2026, 11, 1, 0, 0, 0, 0, time.UTC)
	return Event{
		Tenant: resolveTestTenant, AccountId: resolveTestAccount, FindingId: findingID,
		Title: "High error rate", Source: "prometheus", Priority: EventPriorityHigh,
		Status: EventStatusFiring, StartsAt: &start,
	}
}

// The state row is written by the insert statement itself, only for a genuine
// insert: a repeat firing updates the row and owes no post-processing. A
// deferred (asynchronously enriched) insert is not ready until enrichment says so.
func TestInsertEvent_WritesPostProcessStateOnInsertOnly_DB(t *testing.T) {
	db := insertEventTestDB(t)

	id, err := InsertEvent(firingTestEvent("pp-1"), "")
	require.NoError(t, err)
	row, ok := readPostProcessState(t, db, id)
	require.True(t, ok, "an inserted event must carry its post-process state")
	assert.True(t, row.Ready)

	_, err = InsertEvent(firingTestEvent("pp-1"), "")
	require.NoError(t, err)
	var n int
	require.NoError(t, db.Get(&n, `SELECT count(*) FROM event_post_process_state`))
	assert.Equal(t, 1, n, "a repeat firing must not add post-process state")

	var deferred []string
	deferredID, err := InsertEvent(firingTestEvent("pp-2"), "",
		WithDeferredPostProcess(func(id string) { deferred = append(deferred, id) }))
	require.NoError(t, err)
	assert.Equal(t, []string{deferredID}, deferred)
	row, ok = readPostProcessState(t, db, deferredID)
	require.True(t, ok)
	assert.False(t, row.Ready, "a deferred event belongs to enrichment until it is marked ready")

	require.NoError(t, MarkPostProcessReady(context.Background(), deferredID))
	row, _ = readPostProcessState(t, db, deferredID)
	assert.True(t, row.Ready)
}

func TestClaimPostProcess_DB(t *testing.T) {
	db := insertEventTestDB(t)
	ctx := context.Background()

	id, err := InsertEvent(firingTestEvent("pp-claim"), "")
	require.NoError(t, err)

	claim, err := ClaimPostProcess(ctx, id)
	require.NoError(t, err)
	assert.True(t, claim.Tracked && claim.Claimed)
	assert.Less(t, claim.Late, time.Minute)

	again, err := ClaimPostProcess(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, PostProcessClaim{Tracked: true}, again, "a live claim must not be taken twice")

	require.NoError(t, ReleasePostProcess(ctx, id))
	claim, err = ClaimPostProcess(ctx, id)
	require.NoError(t, err)
	assert.True(t, claim.Claimed, "a released claim can be taken again")

	require.NoError(t, MarkPostProcessDone(ctx, id))
	require.NoError(t, ReleasePostProcess(ctx, id))
	done, err := ClaimPostProcess(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, PostProcessClaim{Tracked: true}, done, "a done event is never run again")

	untracked, err := ClaimPostProcess(ctx, "11111111-1111-4111-8111-111111111111")
	require.NoError(t, err)
	assert.Equal(t, PostProcessClaim{}, untracked)

	t.Run("a stale claim is taken over and lateness counts from ready_at", func(t *testing.T) {
		id, err := InsertEvent(firingTestEvent("pp-stale"), "")
		require.NoError(t, err)
		_, err = db.Exec(`UPDATE event_post_process_state SET claimed_at = now() - interval '6 minutes',
			created_at = now() - interval '3 hours', ready_at = now() - interval '2 hours' WHERE event_id = $1`, id)
		require.NoError(t, err)

		claim, err := ClaimPostProcess(ctx, id)
		require.NoError(t, err)
		assert.True(t, claim.Claimed)
		assert.InDelta(t, (2 * time.Hour).Seconds(), claim.Late.Seconds(), 60)
	})

	t.Run("an event that keeps failing to load is given up and marked done", func(t *testing.T) {
		id, err := InsertEvent(firingTestEvent("pp-unloadable"), "")
		require.NoError(t, err)
		for i := 1; i <= postProcessMaxClaims; i++ {
			gaveUp, err := RecordPostProcessLoadFailure(ctx, id)
			require.NoError(t, err)
			require.False(t, gaveUp, "attempt %d", i)
		}
		gaveUp, err := RecordPostProcessLoadFailure(ctx, id)
		require.NoError(t, err)
		assert.True(t, gaveUp)
		row, _ := readPostProcessState(t, db, id)
		assert.True(t, row.Done)

		untracked, err := RecordPostProcessLoadFailure(ctx, "11111111-1111-4111-8111-111111111111")
		require.NoError(t, err)
		assert.False(t, untracked)
	})

	t.Run("an event claimed too often is given up and marked done", func(t *testing.T) {
		id, err := InsertEvent(firingTestEvent("pp-poison"), "")
		require.NoError(t, err)
		_, err = db.Exec(`UPDATE event_post_process_state SET claim_count = $2 WHERE event_id = $1`, id, postProcessMaxClaims)
		require.NoError(t, err)

		claim, err := ClaimPostProcess(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, PostProcessClaim{Tracked: true, GaveUp: true}, claim)
		row, _ := readPostProcessState(t, db, id)
		assert.True(t, row.Done)
	})
}

// The sweep re-publishes exactly the rows whose post-processing was lost, and
// leaves alone rows that are fresh, claimed, done, recently re-driven, or still
// owned by enrichment.
func TestRecoverPostProcess_DB(t *testing.T) {
	db := insertEventTestDB(t)
	origBudget, origAttempts := config.Config.EventEnrichBudgetSeconds, config.Config.RabbitMqEventEnrichMaxAttempts
	config.Config.EventEnrichBudgetSeconds, config.Config.RabbitMqEventEnrichMaxAttempts = 900, 3
	t.Cleanup(func() {
		config.Config.EventEnrichBudgetSeconds, config.Config.RabbitMqEventEnrichMaxAttempts = origBudget, origAttempts
	})

	var redriven []string
	orig := publishPostProcessRedrive
	publishPostProcessRedrive = func(_ context.Context, id string) error { redriven = append(redriven, id); return nil }
	t.Cleanup(func() { publishPostProcessRedrive = orig })

	seed := func(finding, set string) string {
		t.Helper()
		id, err := InsertEvent(firingTestEvent(finding), "")
		require.NoError(t, err)
		_, err = db.Exec(`UPDATE event_post_process_state SET `+set+` WHERE event_id = $1`, id)
		require.NoError(t, err)
		return id
	}
	lost := seed("lost", `created_at = now() - interval '20 minutes', ready_at = now() - interval '20 minutes'`)
	fresh := seed("fresh", `ready_at = now() - interval '2 minutes'`)
	claimed := seed("claimed", `ready_at = now() - interval '20 minutes', claimed_at = now() - interval '1 minute'`)
	crashed := seed("crashed", `ready_at = now() - interval '20 minutes', claimed_at = now() - interval '6 minutes'`)
	done := seed("done", `ready_at = now() - interval '20 minutes', done_at = now() - interval '15 minutes'`)
	oldDone := seed("old-done", `ready_at = now() - interval '8 days', done_at = now() - interval '8 days'`)
	recentlyRedriven := seed("redriven", `ready_at = now() - interval '40 minutes', redriven_at = now() - interval '10 minutes'`)
	enriching := seed("enriching", `ready_at = NULL, created_at = now() - interval '30 minutes'`)
	enrichmentStuck := seed("enrichment-stuck", `ready_at = NULL, created_at = now() - interval '2 hours'`)

	require.NoError(t, RecoverPostProcess(security.NewRequestContext(context.Background(),
		security.NewSecurityContextForSuperAdmin(), slog.Default(), nil, nil)))

	assert.ElementsMatch(t, []string{lost, crashed, enrichmentStuck}, redriven)
	for _, id := range []string{fresh, claimed, done, recentlyRedriven, enriching} {
		_, ok := readPostProcessState(t, db, id)
		assert.True(t, ok)
	}
	_, ok := readPostProcessState(t, db, oldDone)
	assert.False(t, ok, "done rows past retention are deleted")

	row, _ := readPostProcessState(t, db, enrichmentStuck)
	assert.True(t, row.Ready && row.Redriven, "abandoned enrichment is marked ready when re-driven, so lateness starts now")

	redriven = nil
	require.NoError(t, RecoverPostProcess(security.NewRequestContext(context.Background(),
		security.NewSecurityContextForSuperAdmin(), slog.Default(), nil, nil)))
	assert.Empty(t, redriven, "a re-driven row is not re-published again on the next run")
}

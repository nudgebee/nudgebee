package triage

import (
	"context"
	"testing"
	"time"

	"nudgebee/services/internal/database/models"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The duplicate chain and the timeline history used to be read whole, so a chronic alert's
// payload grew with every firing (#44642). The cuts are made in SQL, so they run against a
// real Postgres. Named _DB to match the package's other real-database tests; skipped
// locally unless a database is configured.

func TestGetDuplicateChainKeepsNewestEntries_DB(t *testing.T) {
	db := muteTestDB(t)
	ctx := context.Background()
	_, err := db.Exec(`
		CREATE TABLE events (id uuid PRIMARY KEY, starts_at timestamp, status text);
		CREATE TABLE event_duplicates (
			id uuid PRIMARY KEY DEFAULT gen_random_uuid(), event_id uuid NOT NULL,
			tenant_id uuid NOT NULL, first_event_id uuid NOT NULL,
			occurrence_number integer NOT NULL, created_at timestamp NOT NULL DEFAULT now()
		)`)
	require.NoError(t, err)

	tenant, otherTenant := uuid.New().String(), uuid.New().String()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	const chainLen = MaxDuplicateChainEntries + 20

	ids := make([]string, chainLen)
	for i := range ids {
		ids[i] = uuid.New().String()
		at := base.Add(time.Duration(i) * time.Minute)
		_, err := db.Exec(`INSERT INTO events (id, starts_at, status) VALUES ($1, $2, 'CLOSED')`, ids[i], at)
		require.NoError(t, err)
		_, err = db.Exec(`INSERT INTO event_duplicates (event_id, tenant_id, first_event_id, occurrence_number, created_at)
			VALUES ($1, $2, $3, $4, $5)`, ids[i], tenant, ids[0], i+1, at)
		require.NoError(t, err)
	}
	// Another tenant's row under the same first_event_id is not part of the chain.
	foreign := uuid.New().String()
	_, err = db.Exec(`INSERT INTO events (id, starts_at, status) VALUES ($1, $2, 'OPEN')`, foreign, base)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO event_duplicates (event_id, tenant_id, first_event_id, occurrence_number)
		VALUES ($1, $2, $3, 999999)`, foreign, otherTenant, ids[0])
	require.NoError(t, err)

	t.Run("long chain keeps its newest entries, oldest first, with the true total", func(t *testing.T) {
		// The viewed event is occurrence 3, older than every entry kept.
		chain, err := GetDuplicateChain(ctx, db, ids[2], tenant)
		require.NoError(t, err)
		require.Len(t, chain.Entries, MaxDuplicateChainEntries)
		assert.Equal(t, chainLen, chain.Total)
		assert.Equal(t, 3, chain.OwnOccurrence, "own occurrence is read from the event's own row, not the kept entries")
		assert.Equal(t, ids[0], chain.FirstEventID)
		assert.Equal(t, chainLen-MaxDuplicateChainEntries+1, chain.Entries[0].OccurrenceNumber)
		assert.Equal(t, chainLen, chain.Entries[len(chain.Entries)-1].OccurrenceNumber)
		for i := 1; i < len(chain.Entries); i++ {
			assert.Equal(t, chain.Entries[i-1].OccurrenceNumber+1, chain.Entries[i].OccurrenceNumber)
		}
	})

	t.Run("another tenant cannot read the chain", func(t *testing.T) {
		chain, err := GetDuplicateChain(ctx, db, ids[2], otherTenant)
		require.NoError(t, err)
		assert.Empty(t, chain.Entries)
		assert.Zero(t, chain.Total)
	})

	t.Run("event with no duplicate row has an empty chain", func(t *testing.T) {
		chain, err := GetDuplicateChain(ctx, db, uuid.New().String(), tenant)
		require.NoError(t, err)
		assert.NotNil(t, chain.Entries, "an empty chain is sent as [], not null")
		assert.Empty(t, chain.Entries)
		assert.Zero(t, chain.Total)
	})
}

func TestEventHistoryEntriesDropEndsAtAndCapTheRest_DB(t *testing.T) {
	db := muteTestDB(t)
	ctx := context.Background()
	_, err := db.Exec(`CREATE TABLE event_history (
		id uuid PRIMARY KEY DEFAULT gen_random_uuid(), event_id uuid NOT NULL, tenant_id uuid NOT NULL,
		changed_at timestamptz NOT NULL, change_type text NOT NULL, change_reason text,
		old_value jsonb, new_value jsonb, metadata jsonb
	)`)
	require.NoError(t, err)

	tenant := uuid.New().String()
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	insert := func(eventID string, at time.Time, changeType, reason, newValue string) {
		t.Helper()
		_, err := db.Exec(`INSERT INTO event_history (event_id, tenant_id, changed_at, change_type, change_reason, new_value)
			VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6::jsonb)`, eventID, tenant, at, changeType, reason, newValue)
		require.NoError(t, err)
	}

	t.Run("ends_at rows are not listed", func(t *testing.T) {
		ev := &models.Event{Id: uuid.New().String()}
		insert(ev.Id, base, "status", "checked the disk", `"CLOSED"`)
		for i := 1; i <= 600; i++ {
			insert(ev.Id, base.Add(time.Duration(i)*time.Minute), "ends_at", "", `"2026-01-02T00:00:00Z"`)
		}

		entries, closes := getEventHistoryEntries(ctx, db, ev, tenant)
		require.Len(t, entries, 1)
		assert.Equal(t, "status_changed", entries[0].Action)
		assert.Equal(t, []time.Time{base}, utc(closes))
	})

	t.Run("a history past the cap keeps its newest rows behind one hidden row", func(t *testing.T) {
		ev := &models.Event{Id: uuid.New().String()}
		const n = maxHistoryEntries + 3
		for i := 0; i < n; i++ {
			insert(ev.Id, base.Add(time.Duration(i)*time.Minute), "priority", "", `"P2"`)
		}
		closedAt := base.Add(time.Duration(n) * time.Minute)
		insert(ev.Id, closedAt, "status", "fixed", `"RESOLVED"`)

		entries, closes := getEventHistoryEntries(ctx, db, ev, tenant)
		require.Len(t, entries, maxHistoryEntries+1, "the newest rows plus the hidden row")

		hidden := entries[0]
		assert.Equal(t, "event_history", hidden.RefType)
		assert.Equal(t, "history_hidden", hidden.Action)
		assert.Equal(t, "Earlier changes not shown", hidden.Summary)
		assert.Empty(t, hidden.RefID)

		oldestShown := base.Add(4 * time.Minute) // rows 0..3 of n+1 are cut
		assert.True(t, entries[1].Timestamp.Equal(oldestShown), "got %s", entries[1].Timestamp)
		assert.True(t, hidden.Timestamp.Equal(oldestShown.Add(-time.Millisecond)))
		for i := 2; i < len(entries); i++ {
			assert.True(t, entries[i-1].Timestamp.Before(entries[i].Timestamp), "listed oldest first")
		}
		assert.Equal(t, "status_changed", entries[len(entries)-1].Action)
		assert.Equal(t, []time.Time{closedAt}, utc(closes), "the hidden row is not a close")

		// Dedupe keeps the hidden row: event_history rows are never collapsed.
		assert.Equal(t, "history_hidden", dedupeTimelineEntries(entries)[0].Action)
	})

	t.Run("a history of exactly the cap has no hidden row", func(t *testing.T) {
		ev := &models.Event{Id: uuid.New().String()}
		for i := 0; i < maxHistoryEntries; i++ {
			insert(ev.Id, base.Add(time.Duration(i)*time.Minute), "urgency", "", `"HIGH"`)
		}
		entries, _ := getEventHistoryEntries(ctx, db, ev, tenant)
		require.Len(t, entries, maxHistoryEntries)
		assert.Equal(t, "urgency_changed", entries[0].Action)
	})
}

func utc(ts []time.Time) []time.Time {
	out := make([]time.Time, len(ts))
	for i, t := range ts {
		out[i] = t.UTC()
	}
	return out
}

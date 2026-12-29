package event

import (
	"database/sql"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #44760: an alert keeps one row per firing, and created_at stays the firing's
// start. last_seen_at is what tells a date-ranged list the alert is still being
// delivered, so every delivery has to move it — the first one, a scheduled job's
// re-detection, an Alertmanager repeat — and nothing else may.

func storedLastSeen(t *testing.T, db *sqlx.DB, findingId string) sql.NullTime {
	t.Helper()
	var seen sql.NullTime
	require.NoError(t, db.Get(&seen, `SELECT last_seen_at FROM events WHERE finding_id = $1`, findingId))
	return seen
}

// backdateLastSeen moves last_seen_at to a fixed past time, so the next write can
// be told apart from the one before it.
func backdateLastSeen(t *testing.T, db *sqlx.DB, findingId string, at time.Time) {
	t.Helper()
	_, err := db.Exec(`UPDATE events SET last_seen_at = $1 WHERE finding_id = $2`, at, findingId)
	require.NoError(t, err)
}

func TestInsertEvent_StampsLastSeenOnEveryDeliveryButNotOnAMetadataEdit_DB(t *testing.T) {
	db := insertEventTestDB(t)

	start := time.Date(2026, 10, 23, 10, 34, 47, 0, time.UTC)
	firing := Event{
		Tenant: resolveTestTenant, AccountId: resolveTestAccount, FindingId: "vm-disk-low-1",
		Title: "Disk usage above 85%", Source: "anomaly", Priority: EventPriorityMedium,
		Status: EventStatusFiring, StartsAt: &start, CreatedAt: &start,
	}
	_, err := InsertEvent(firing, "")
	require.NoError(t, err)

	seen := storedLastSeen(t, db, firing.FindingId)
	require.True(t, seen.Valid, "the first delivery stamps last_seen_at")
	assert.WithinDuration(t, time.Now().UTC(), seen.Time, time.Minute)

	old := time.Date(2026, 10, 24, 0, 0, 0, 0, time.UTC)

	t.Run("a re-delivery moves it and keeps created_at at the start", func(t *testing.T) {
		backdateLastSeen(t, db, firing.FindingId, old)
		_, err := InsertEvent(firing, "", ScheduledDetection())
		require.NoError(t, err)

		seen := storedLastSeen(t, db, firing.FindingId)
		require.True(t, seen.Valid)
		assert.WithinDuration(t, time.Now().UTC(), seen.Time, time.Minute)

		var created time.Time
		require.NoError(t, db.Get(&created, `SELECT created_at FROM events WHERE finding_id = $1`, firing.FindingId))
		assert.True(t, start.Equal(created), "created_at is the firing's start, got %s", created)
	})

	t.Run("a metadata edit leaves it alone", func(t *testing.T) {
		backdateLastSeen(t, db, firing.FindingId, old)
		edited := firing
		edited.Urgency = "HIGH"
		_, err := InsertEvent(edited, "", WithoutWorkflowRefire())
		require.NoError(t, err)

		seen := storedLastSeen(t, db, firing.FindingId)
		require.True(t, seen.Valid)
		assert.True(t, old.Equal(seen.Time), "want %s, got %s", old, seen.Time)
	})
}

func TestRepeatDelivery_StampsLastSeen_DB(t *testing.T) {
	db := repeatDeliveryTestDB(t)
	const findingId = "VmDiskSpaceLow-repeat"
	seedRepeatEvent(t, db, findingId, repeatRow{
		Labels: `{"alertname": "VmDiskSpaceLow"}`, Priority: "MEDIUM", SubjectName: "i-018c6c62ae2e4490f",
	})
	require.False(t, storedLastSeen(t, db, findingId).Valid, "a row stored before the column has none")

	deliverRepeat(t, repeatEvent(findingId, map[string]string{"alertname": "VmDiskSpaceLow"}))

	seen := storedLastSeen(t, db, findingId)
	require.True(t, seen.Valid, "a repeat stamps last_seen_at")
	assert.WithinDuration(t, time.Now().UTC(), seen.Time, time.Minute)
}

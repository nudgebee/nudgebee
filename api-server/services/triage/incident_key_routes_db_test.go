package triage

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// incidentOf returns the open incident holding the key of ev, or "".
func (f incidentFixture) incidentOf(t *testing.T, alert, subject string) string {
	t.Helper()
	var id []string
	require.NoError(t, f.db.Select(&id, `SELECT incident_id::text FROM incident_members
		WHERE cloud_account_id = $1 AND is_open AND alert_name = $2 AND subject = $3`, f.account, alert, subject))
	if len(id) == 0 {
		return ""
	}
	require.Len(t, id, 1)
	return id[0]
}

// A queue alert open in an old incident is linked as a child of
// a new crashloop group. The crashloop gets its own incident; the queue alert stays.
func TestIncidentKeyRoutesSelf_HeldKeyDoesNotPullTheGroup(t *testing.T) {
	for _, tc := range []struct {
		flag      string
		sameAsOld bool
	}{{"", false}, {"false", true}} {
		t.Run("flag="+tc.flag, func(t *testing.T) {
			t.Setenv(incidentKeyRoutesSelfEnvFlag, tc.flag)
			f := newIncidentFixture(t)
			start := time.Now().UTC().Add(-5 * 24 * time.Hour).Truncate(time.Second)
			queue := f.event(t, "QueueReady", "queue-0", start)
			api := f.event(t, "LatencyHigh", "search-api", start.Add(time.Minute))
			f.record(t, api, queue.Id, "", nil)
			old := f.incidentOf(t, "QueueReady", "queue-0")
			require.NotEmpty(t, old)

			now := time.Now().UTC().Truncate(time.Second)
			crash := f.event(t, "CrashLooping", "billing-worker", now)
			queueAgain := f.event(t, "QueueReady", "queue-0", now.Add(time.Minute))
			f.record(t, queueAgain, crash.Id, "", nil)

			got := f.incidentOf(t, "CrashLooping", "billing-worker")
			require.NotEmpty(t, got)
			assert.Equal(t, old, f.incidentOf(t, "QueueReady", "queue-0"), "the held key stays where it is")
			if tc.sameAsOld {
				assert.Equal(t, old, got, "kill switch: the whole group is filed into the old incident")
				return
			}
			assert.NotEqual(t, old, got)
			assert.Equal(t, 2, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))
			var title, first string
			require.NoError(t, f.db.QueryRow(`SELECT title, first_alert_name FROM incidents WHERE id = $1`, got).Scan(&title, &first))
			assert.Equal(t, "CrashLooping", first)
		})
	}
}

// The other arrival order: the queue alert is placed in its own live group first, so
// the crashloop joins that group's head and lands in the old incident through the
// head. Kept as a stated limit (group liveness), not a key bridge.
func TestIncidentKeyRoutesSelf_HeadPathStillFilesIntoTheHeadsIncident(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	queue := f.event(t, "QueueReady", "queue-0", start)
	api := f.event(t, "LatencyHigh", "search-api", start.Add(time.Minute))
	f.record(t, api, queue.Id, "", nil)
	old := f.incidentOf(t, "QueueReady", "queue-0")

	crash := f.event(t, "CrashLooping", "billing-worker", start.Add(2*time.Minute))
	f.record(t, crash, queue.Id, "", nil)
	assert.Equal(t, old, f.incidentOf(t, "CrashLooping", "billing-worker"))
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))
}

// mergedPair opens two incidents and merges the second into the first.
func (f incidentFixture) mergedPair(t *testing.T, start time.Time) (survivor, source string, sourceHead string) {
	t.Helper()
	h1 := f.event(t, "DBDown", "orders-db", start)
	c1 := f.event(t, "ErrorsHigh", "orders-api", start.Add(time.Minute))
	f.record(t, c1, h1.Id, "", nil)
	h2 := f.event(t, "OOMKilled", "orders-worker", start.Add(2*time.Minute))
	c2 := f.event(t, "PodNotReady", "orders-worker", start.Add(3*time.Minute))
	f.record(t, c2, h2.Id, "", nil)
	survivor, source = f.incidentOf(t, "DBDown", "orders-db"), f.incidentOf(t, "OOMKilled", "orders-worker")
	require.NotEqual(t, survivor, source)
	require.NoError(t, mergeIncident(context.Background(), f.db, source, survivor, true, "same problem"))
	return survivor, source, h2.Id
}

func TestIncidentKeyRoutesSelf_MergedHeadReachesTheSurvivor(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	survivor, _, sourceHead := f.mergedPair(t, start)

	late := f.event(t, "LatencyHigh", "orders-web", start.Add(4*time.Minute))
	f.record(t, late, sourceHead, "", nil)
	assert.Equal(t, survivor, f.incidentOf(t, "LatencyHigh", "orders-web"))
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND status NOT IN ('closed', 'merged')`))
}

func TestIncidentKeyRoutesSelf_TakeOverAfterMergeKeepsReachingTheSurvivor(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	survivor, _, sourceHead := f.mergedPair(t, start)

	// A new alert takes over the merged source's group...
	leader := f.event(t, "NodeDown", "node-1", start.Add(-time.Minute))
	f.record(t, leader, leader.Id, sourceHead, nil, sourceHead)
	assert.Equal(t, survivor, f.incidentOf(t, "NodeDown", "node-1"))
	// ...and the next arrival under the new head, with no move in its decision.
	next := f.event(t, "DiskPressure", "node-1", start.Add(5*time.Minute))
	f.record(t, next, leader.Id, "", nil)
	assert.Equal(t, survivor, f.incidentOf(t, "DiskPressure", "node-1"))
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND status NOT IN ('closed', 'merged')`))
}

func TestIncidentKeyRoutesSelf_MergedIntoClosedOpensFromFreeKeysOnly(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	survivor, _, sourceHead := f.mergedPair(t, start)
	_, err := f.db.Exec(`UPDATE incidents SET status = 'closed', closed_at = now() WHERE id = $1`, survivor)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE incident_members SET is_open = false WHERE incident_id = $1`, survivor)
	require.NoError(t, err)

	late := f.event(t, "LatencyHigh", "orders-web", start.Add(4*time.Minute))
	f.record(t, late, sourceHead, "", nil)
	got := f.incidentOf(t, "LatencyHigh", "orders-web")
	require.NotEmpty(t, got)
	assert.NotEqual(t, survivor, got, "a closed incident never reopens")
}

func TestIncidentKeyRoutesSelf_LoneRefireOfHeldKeyOpensNothing(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Add(-10 * time.Minute).Truncate(time.Second)
	head := f.event(t, "DBDown", "orders-db", start)
	child := f.event(t, "ErrorsHigh", "orders-api", start.Add(time.Minute))
	f.record(t, child, head.Id, "", nil)

	again := f.firing(t, f.event(t, "DBDown", "orders-db", time.Now().UTC()))
	require.NoError(t, openLoneIncident(context.Background(), f.db, again, "P1"))
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))
	assert.Zero(t, f.count(t, `SELECT count(*) FROM incidents i WHERE cloud_account_id = $1
		AND NOT EXISTS (SELECT 1 FROM incident_members m WHERE m.incident_id = i.id)`))
}

func TestIncidentKeyRoutesSelf_HeldHeadNamesTheIncidentByAMember(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	q := f.event(t, "QueueReady", "queue-0", start)
	c := f.event(t, "LatencyHigh", "search-api", start.Add(time.Minute))
	f.record(t, c, q.Id, "", nil)

	now := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "QueueReady", "queue-0", now)
	crash := f.event(t, "CrashLooping", "billing-worker", now.Add(2*time.Minute))
	f.record(t, crash, head.Id, "", nil)

	got := f.incidentOf(t, "CrashLooping", "billing-worker")
	require.NotEmpty(t, got)
	var first string
	var started time.Time
	require.NoError(t, f.db.QueryRow(`SELECT first_alert_name, started_at FROM incidents WHERE id = $1`, got).Scan(&first, &started))
	assert.Equal(t, "CrashLooping", first)
	assert.WithinDuration(t, now.Add(2*time.Minute), started, time.Second)
}

func TestIncidentKeyRoutesSelf_ChronicHeadIsFiledChronic(t *testing.T) {
	f := newIncidentFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	for i := 1; i <= ChronicWeeklyThreshold; i++ {
		f.event(t, "QueueReady", "queue-0", now.Add(-time.Duration(i)*time.Hour))
	}
	head := f.event(t, "QueueReady", "queue-0", now)
	child := f.event(t, "CrashLooping", "billing-worker", now.Add(time.Minute))
	// noisy as grouping passes it: it covers the seed only.
	f.record(t, child, head.Id, "", map[string]bool{})

	var chronic bool
	require.NoError(t, f.db.QueryRow(`SELECT is_chronic FROM incident_members
		WHERE cloud_account_id = $1 AND alert_name = 'QueueReady'`, f.account).Scan(&chronic))
	assert.True(t, chronic)
}

// A head whose incident closed drops out of the decision. If the seed is all that is
// left and its key is held elsewhere, nothing opens: no incident without members.
func TestIncidentKeyRoutesSelf_ClosedHeadWithHeldSeedOpensNothing(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	queue := f.event(t, "QueueReady", "queue-0", start)
	api := f.event(t, "LatencyHigh", "search-api", start.Add(time.Minute))
	f.record(t, api, queue.Id, "", nil)
	held := f.incidentOf(t, "QueueReady", "queue-0")

	head := f.event(t, "DBDown", "orders-db", start.Add(time.Hour))
	child := f.event(t, "ErrorsHigh", "orders-api", start.Add(time.Hour+time.Minute))
	f.record(t, child, head.Id, "", nil)
	closed := f.incidentOf(t, "DBDown", "orders-db")
	_, err := f.db.Exec(`UPDATE incidents SET status = 'closed', closed_at = now() WHERE id = $1`, closed)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE incident_members SET is_open = false WHERE incident_id = $1`, closed)
	require.NoError(t, err)

	again := f.event(t, "QueueReady", "queue-0", time.Now().UTC().Truncate(time.Second))
	f.record(t, again, head.Id, "", nil)
	assert.Equal(t, held, f.incidentOf(t, "QueueReady", "queue-0"))
	assert.Equal(t, 2, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))
	assert.Zero(t, f.count(t, `SELECT count(*) FROM incidents i WHERE cloud_account_id = $1
		AND NOT EXISTS (SELECT 1 FROM incident_members m WHERE m.incident_id = i.id)`))
}

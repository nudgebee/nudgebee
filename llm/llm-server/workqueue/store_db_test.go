package workqueue

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The claim, reap and expiry SQL against a real PostgreSQL (WORK_QUEUE_TEST_DB_URL),
// in a schema of its own, with the table built by the migration itself.
func workQueueDB(t *testing.T, tenants int) *store {
	t.Helper()
	dsn := os.Getenv("WORK_QUEUE_TEST_DB_URL")
	if dsn == "" {
		t.Skip("set WORK_QUEUE_TEST_DB_URL to a disposable PostgreSQL database")
	}
	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	schema := "workqueue_" + strings.ReplaceAll(uuid.NewString(), "-", "")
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

	_, err = db.Exec(`CREATE TABLE tenant (id uuid PRIMARY KEY);
		CREATE TABLE nb_workers (worker_type text, worker_name text, is_leader boolean, updated_at timestamp,
			PRIMARY KEY (worker_type, worker_name))`)
	require.NoError(t, err)
	matches, err := filepath.Glob("../../../api-server/migrations/migrations/app/*_add_llm_work_queue.up.sql")
	require.NoError(t, err)
	require.Len(t, matches, 1)
	migration, err := os.ReadFile(matches[0])
	require.NoError(t, err)
	// The migration names public; build the table in this test's schema instead.
	_, err = db.Exec(strings.ReplaceAll(string(migration), "public.", ""))
	require.NoError(t, err)

	for range tenants {
		_, err = db.Exec(`INSERT INTO tenant (id) VALUES ($1)`, uuid.NewString())
		require.NoError(t, err)
	}
	return &store{db: db, serviceName: "llm-server", localPrefix: "local:", heartbeat: 30 * time.Second}
}

var testInvestigation = SourceType{Name: SourceInvestigation, Lane: LaneBackground, Priority: 1, NewestFirst: true}

// addPods registers live pods, each with slots in the background lane.
func addPods(t *testing.T, s *store, pods, slots int) {
	t.Helper()
	for i := range pods {
		_, err := s.db.Exec(`INSERT INTO nb_workers (worker_type, worker_name, updated_at, work_slots)
			VALUES ('llm-server', $1, timezone('utc', now()), jsonb_build_object('background', $2::int))`,
			"pod-"+uuid.NewString()[:8]+string(rune('a'+i)), slots)
		require.NoError(t, err)
	}
}

// enqueueAt adds a waiting row and backdates it by age.
func enqueueAt(t *testing.T, s *store, src SourceType, tenant, account, ref string, age time.Duration) {
	t.Helper()
	require.NoError(t, s.insert(context.Background(), src, NewItem{
		Source: src.Name, TenantID: tenant, AccountID: account, RefType: "event", RefID: ref, Request: []byte(`{"event_id":"` + ref + `"}`),
	}, 0))
	_, err := s.db.Exec(`UPDATE llm_work_queue SET enqueued_at = now() - make_interval(secs => $2::double precision),
		not_before = now() - interval '1 second' WHERE ref_id = $1`, ref, age.Seconds())
	require.NoError(t, err)
}

func claimRef(t *testing.T, s *store, overrides map[string]int) string {
	t.Helper()
	item, err := s.claim(context.Background(), LaneBackground, "pod-x", []string{SourceInvestigation}, 1, overrides)
	require.NoError(t, err)
	if item == nil {
		return ""
	}
	return item.RefID
}

func TestClaim_TenantsTakeTurnsNewestFirstAndKeepASlotFree(t *testing.T) {
	s := workQueueDB(t, 2)
	addPods(t, s, 2, 2) // capacity 4, one kept for other tenants
	a, b := uuid.NewString(), uuid.NewString()
	acct := uuid.NewString()
	for i, ref := range []string{"a1", "a2", "a3", "a4", "a5"} {
		enqueueAt(t, s, testInvestigation, a, acct, ref, time.Duration(10-i)*time.Minute)
	}
	enqueueAt(t, s, testInvestigation, b, uuid.NewString(), "b1", 9*time.Minute)

	// A is newest, so it goes first; then B, which has fewer running; then A newest first.
	assert.Equal(t, "a5", claimRef(t, s, nil))
	assert.Equal(t, "b1", claimRef(t, s, nil))
	assert.Equal(t, "a4", claimRef(t, s, nil))
	assert.Equal(t, "a3", claimRef(t, s, nil))
	// A now holds 3 of 4 slots: the last is kept for another tenant.
	assert.Equal(t, "", claimRef(t, s, nil))

	enqueueAt(t, s, testInvestigation, b, uuid.NewString(), "b2", 0)
	assert.Equal(t, "b2", claimRef(t, s, nil))
}

func TestClaim_SingleTenantUsesEverySlot(t *testing.T) {
	s := workQueueDB(t, 1)
	addPods(t, s, 2, 2)
	a, acct := uuid.NewString(), uuid.NewString()
	for i, ref := range []string{"a1", "a2", "a3", "a4", "a5"} {
		enqueueAt(t, s, testInvestigation, a, acct, ref, time.Duration(10-i)*time.Minute)
	}
	for _, want := range []string{"a5", "a4", "a3", "a2"} {
		assert.Equal(t, want, claimRef(t, s, nil))
	}
	assert.Equal(t, "", claimRef(t, s, nil), "every one of the 4 slots is taken")
}

func TestClaim_AccountsTakeTurnsInsideATenant(t *testing.T) {
	s := workQueueDB(t, 2)
	addPods(t, s, 2, 2)
	a, noisy, quiet := uuid.NewString(), uuid.NewString(), uuid.NewString()
	enqueueAt(t, s, testInvestigation, a, noisy, "n1", 5*time.Minute)
	enqueueAt(t, s, testInvestigation, a, noisy, "n2", 3*time.Minute)
	enqueueAt(t, s, testInvestigation, a, quiet, "q1", 8*time.Minute)

	assert.Equal(t, "n2", claimRef(t, s, nil))
	// The noisy account has one running, so the quiet account goes next even though its alert is older.
	assert.Equal(t, "q1", claimRef(t, s, nil))
	assert.Equal(t, "n1", claimRef(t, s, nil))
}

func TestClaim_TenantOverrideLimit(t *testing.T) {
	s := workQueueDB(t, 2)
	addPods(t, s, 2, 2)
	a, acct := uuid.NewString(), uuid.NewString()
	enqueueAt(t, s, testInvestigation, a, acct, "a1", 2*time.Minute)
	enqueueAt(t, s, testInvestigation, a, acct, "a2", time.Minute)
	overrides := map[string]int{a: 1}
	assert.Equal(t, "a2", claimRef(t, s, overrides))
	assert.Equal(t, "", claimRef(t, s, overrides))
}

func TestClaim_NoPodReportedMeansNoLimit(t *testing.T) {
	s := workQueueDB(t, 2)
	a, acct := uuid.NewString(), uuid.NewString()
	for i, ref := range []string{"a1", "a2", "a3"} {
		enqueueAt(t, s, testInvestigation, a, acct, ref, time.Duration(5-i)*time.Minute)
	}
	for _, want := range []string{"a3", "a2", "a1"} {
		assert.Equal(t, want, claimRef(t, s, nil))
	}
}

func TestClaim_NotBeforeAndOtherSources(t *testing.T) {
	s := workQueueDB(t, 1)
	a, acct := uuid.NewString(), uuid.NewString()
	enqueueAt(t, s, testInvestigation, a, acct, "later", time.Minute)
	_, err := s.db.Exec(`UPDATE llm_work_queue SET not_before = now() + interval '1 minute' WHERE ref_id = 'later'`)
	require.NoError(t, err)
	assert.Equal(t, "", claimRef(t, s, nil), "a row is not taken before not_before")

	item, err := s.claim(context.Background(), LaneBackground, "pod-x", nil, 1, nil)
	require.NoError(t, err)
	assert.Nil(t, item, "no source types, nothing to claim")
}

func TestRetryAndGiveUp(t *testing.T) {
	s := workQueueDB(t, 1)
	ctx := context.Background()
	a, acct := uuid.NewString(), uuid.NewString()
	enqueueAt(t, s, testInvestigation, a, acct, "r1", time.Minute)
	item, err := s.claim(ctx, LaneBackground, "pod-x", []string{SourceInvestigation}, 1, nil)
	require.NoError(t, err)
	require.NotNil(t, item)

	result, err := s.retry(ctx, item.ID, "pod-x", 0)
	require.NoError(t, err)
	assert.Equal(t, retryKept, result)
	var status string
	var attempts int
	require.NoError(t, s.db.QueryRow(`SELECT status, attempts FROM llm_work_queue WHERE id = $1`, item.ID).Scan(&status, &attempts))
	assert.Equal(t, "waiting", status)
	assert.Equal(t, 1, attempts)

	_, err = s.db.Exec(`UPDATE llm_work_queue SET attempts = $2 WHERE id = $1`, item.ID, maxAttempts-1)
	require.NoError(t, err)
	item, err = s.claim(ctx, LaneBackground, "pod-x", []string{SourceInvestigation}, 1, nil)
	require.NoError(t, err)
	require.NotNil(t, item)
	result, err = s.retry(ctx, item.ID, "pod-x", 0)
	require.NoError(t, err)
	assert.Equal(t, retryGaveUp, result, "the last attempt gives up")
	var n int
	require.NoError(t, s.db.Get(&n, `SELECT count(*) FROM llm_work_queue WHERE id = $1 AND status = 'running'`, item.ID))
	assert.Equal(t, 1, n, "the row stays until its give-up is published")
	require.NoError(t, s.finish(ctx, item.ID, "pod-x"))

	// A row another slot now owns is left alone, and nobody is told it failed.
	enqueueAt(t, s, testInvestigation, a, acct, "r2", time.Minute)
	item, err = s.claim(ctx, LaneBackground, "pod-new", []string{SourceInvestigation}, 1, nil)
	require.NoError(t, err)
	require.NotNil(t, item)
	result, err = s.retry(ctx, item.ID, "pod-old", 0)
	require.NoError(t, err)
	assert.Equal(t, retryNotOwned, result)
	var owner string
	require.NoError(t, s.db.Get(&owner, `SELECT claimed_by FROM llm_work_queue WHERE id = $1`, item.ID))
	assert.Equal(t, "pod-new", owner)
}

func TestReapStale_PutsBackAndLeavesGiveUpsForEnd(t *testing.T) {
	s := workQueueDB(t, 1)
	ctx := context.Background()
	a, acct := uuid.NewString(), uuid.NewString()
	enqueueAt(t, s, testInvestigation, a, acct, "s1", time.Minute)
	enqueueAt(t, s, testInvestigation, a, acct, "s2", 2*time.Minute)
	enqueueAt(t, s, testInvestigation, a, acct, "fresh", 3*time.Minute)
	for range 3 {
		item, err := s.claim(ctx, LaneBackground, "pod-dead", []string{SourceInvestigation}, 1, nil)
		require.NoError(t, err)
		require.NotNil(t, item)
	}
	_, err := s.db.Exec(`UPDATE llm_work_queue SET heartbeat_at = now() - interval '5 minutes' WHERE ref_id IN ('s1', 's2')`)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE llm_work_queue SET attempts = $1 WHERE ref_id = 's2'`, maxAttempts-1)
	require.NoError(t, err)

	sources, err := s.reapStale(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{SourceInvestigation}, sources)

	var status string
	require.NoError(t, s.db.Get(&status, `SELECT status FROM llm_work_queue WHERE ref_id = 's1'`))
	assert.Equal(t, "waiting", status)
	require.NoError(t, s.db.Get(&status, `SELECT status FROM llm_work_queue WHERE ref_id = 'fresh'`))
	assert.Equal(t, "running", status, "a row with a fresh heartbeat is left alone")

	// The row that used its attempts is ended only once its give-up is published.
	var seen []string
	_, failed, err := s.endGaveUp(ctx, 10, func(item Item) error {
		seen = append(seen, item.RefID)
		return errors.New("broker down")
	})
	require.NoError(t, err)
	assert.Equal(t, 1, failed)
	assert.Equal(t, []string{"s2"}, seen)
	require.NoError(t, s.db.Get(&status, `SELECT status FROM llm_work_queue WHERE ref_id = 's2'`))
	assert.Equal(t, "running", status, "kept for the next tick")

	ended, _, err := s.endGaveUp(ctx, 10, func(Item) error { return nil })
	require.NoError(t, err)
	assert.Len(t, ended, 1)
	var n int
	require.NoError(t, s.db.Get(&n, `SELECT count(*) FROM llm_work_queue WHERE ref_id = 's2'`))
	assert.Equal(t, 0, n)
}

func TestEndExpired_OnlyRowsThatNeverStartedAndKeepsUnpublished(t *testing.T) {
	s := workQueueDB(t, 1)
	ctx := context.Background()
	a, acct := uuid.NewString(), uuid.NewString()
	for _, ref := range []string{"late", "redelivered", "in-window", "ancient-redelivered"} {
		deadline := time.Minute
		if ref == "in-window" {
			deadline = time.Hour
		}
		require.NoError(t, s.insert(ctx, testInvestigation, NewItem{Source: SourceInvestigation, TenantID: a, AccountID: acct, RefType: "event", RefID: ref}, deadline))
	}
	_, err := s.db.Exec(`UPDATE llm_work_queue SET deadline_at = now() - interval '1 second' WHERE ref_id IN ('late', 'redelivered', 'ancient-redelivered')`)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE llm_work_queue SET claimed_at = now() - interval '1 minute' WHERE ref_id IN ('redelivered', 'ancient-redelivered')`)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE llm_work_queue SET enqueued_at = now() - interval '7 hours' WHERE ref_id = 'ancient-redelivered'`)
	require.NoError(t, err)

	// A failed publish keeps the rows.
	_, failed, err := s.endExpired(ctx, 10, func(Item) error { return errors.New("broker down") })
	require.NoError(t, err)
	assert.Equal(t, 2, failed)

	var ended []string
	done, _, err := s.endExpired(ctx, 10, func(item Item) error { ended = append(ended, item.RefID); return nil })
	require.NoError(t, err)
	assert.Len(t, done, 2)
	assert.ElementsMatch(t, []string{"late", "ancient-redelivered"}, ended,
		"a never-started row past its deadline, and any row past the maximum age")
	var left []string
	require.NoError(t, s.db.Select(&left, `SELECT ref_id FROM llm_work_queue ORDER BY ref_id`))
	assert.Equal(t, []string{"in-window", "redelivered"}, left)
}

func TestClaim_SkipsNeverStartedRowsPastDeadlineAndRunsRedeliveriesFirst(t *testing.T) {
	s := workQueueDB(t, 1)
	ctx := context.Background()
	a, acct := uuid.NewString(), uuid.NewString()
	enqueueAt(t, s, testInvestigation, a, acct, "too-late", 3*time.Minute)
	enqueueAt(t, s, testInvestigation, a, acct, "redelivered", 2*time.Minute)
	enqueueAt(t, s, testInvestigation, a, acct, "newest", 0)
	_, err := s.db.Exec(`UPDATE llm_work_queue SET deadline_at = now() - interval '1 second' WHERE ref_id IN ('too-late', 'redelivered')`)
	require.NoError(t, err)
	_, err = s.db.Exec(`UPDATE llm_work_queue SET claimed_at = now() - interval '2 minutes', attempts = 1 WHERE ref_id = 'redelivered'`)
	require.NoError(t, err)

	assert.Equal(t, "redelivered", claimRef(t, s, nil), "a row that started before goes ahead of newer ones")
	assert.Equal(t, "newest", claimRef(t, s, nil))
	assert.Equal(t, "", claimRef(t, s, nil), "a never-started row past its deadline is left for the leader to end")
	_ = ctx
}

func TestInsert_DedupKeyAndInvalidRequest(t *testing.T) {
	s := workQueueDB(t, 1)
	ctx := context.Background()
	a, acct := uuid.NewString(), uuid.NewString()
	n := NewItem{Source: SourceInvestigation, TenantID: a, AccountID: acct, RefType: "analysis", RefID: "x", DedupKey: "resume:x"}
	require.NoError(t, s.insert(ctx, testInvestigation, n, 0))
	assert.ErrorIs(t, s.insert(ctx, testInvestigation, n, 0), ErrAlreadyQueued, "a duplicate key adds nothing and says so")
	var count int
	require.NoError(t, s.db.Get(&count, `SELECT count(*) FROM llm_work_queue`))
	assert.Equal(t, 1, count)

	n.DedupKey, n.Request = "", []byte("not json")
	assert.Error(t, s.insert(ctx, testInvestigation, n, 0))
}

func TestLaneCapacitySkipsDeadAndLocalPods(t *testing.T) {
	s := workQueueDB(t, 2)
	ctx := context.Background()
	addPods(t, s, 1, 2)
	_, err := s.db.Exec(`INSERT INTO nb_workers (worker_type, worker_name, updated_at, work_slots) VALUES
		('llm-server', 'dead', timezone('utc', now()) - interval '10 minutes', '{"background": 2}'),
		('llm-server', 'local:laptop', timezone('utc', now()), '{"background": 2}'),
		('services-server', 'other', timezone('utc', now()), '{"background": 2}'),
		('llm-server', 'old-image', timezone('utc', now()), NULL)`)
	require.NoError(t, err)
	tx, err := s.db.BeginTxx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	capacity, err := s.laneCapacity(ctx, tx, LaneBackground)
	require.NoError(t, err)
	assert.Equal(t, 2, capacity)
}

// --- The slot loop and maintenance against the real table (CI Postgres) ---

var testSourceSeq atomic.Int64

// registerTestSource registers a source type in a lane of its own, so the claim in
// one test only ever sees that test's rows, and removes it when the test ends.
func registerTestSource(t *testing.T, src SourceType) SourceType {
	t.Helper()
	n := testSourceSeq.Add(1)
	src.Name = fmt.Sprintf("test_source_%d", n)
	src.Lane = fmt.Sprintf("test_lane_%d", n)
	Register(src)
	t.Cleanup(func() {
		registryMu.Lock()
		delete(registry, src.Name)
		registryMu.Unlock()
	})
	return src
}

func addRow(t *testing.T, s *store, src SourceType, ref string, deadline time.Duration) {
	t.Helper()
	require.NoError(t, s.insert(context.Background(), src, NewItem{
		Source: src.Name, TenantID: uuid.NewString(), AccountID: uuid.NewString(),
		RefType: "event", RefID: ref, Request: []byte(`{"event_id":"` + ref + `"}`),
	}, deadline))
}

func rowState(t *testing.T, s *store, ref string) (status string, attempts int, exists bool) {
	t.Helper()
	err := s.db.QueryRow(`SELECT status, attempts FROM llm_work_queue WHERE ref_id = $1`, ref).Scan(&status, &attempts)
	if errors.Is(err, sql.ErrNoRows) {
		return "", 0, false
	}
	require.NoError(t, err)
	return status, attempts, true
}

func TestSlot_DoneRunsTheStoredRequestAndDeletesTheRow(t *testing.T) {
	s := workQueueDB(t, 1)
	var got []Item
	src := registerTestSource(t, SourceType{Run: func(_ context.Context, item Item) Outcome {
		got = append(got, item)
		return Done
	}})
	addRow(t, s, src, "done-1", 0)

	assert.True(t, claimAndRun(s, src.Lane, "pod-a"))
	require.Len(t, got, 1)
	assert.JSONEq(t, `{"event_id":"done-1"}`, string(got[0].Request))
	assert.Equal(t, "running", got[0].Status)
	_, _, exists := rowState(t, s, "done-1")
	assert.False(t, exists, "a finished row is deleted")
	assert.False(t, claimAndRun(s, src.Lane, "pod-a"), "nothing left to claim")
}

func TestSlot_RetryBacksOffAndTheLastAttemptGivesUp(t *testing.T) {
	s := workQueueDB(t, 1)
	var gaveUp []string
	src := registerTestSource(t, SourceType{
		Run:    func(context.Context, Item) Outcome { return Retry },
		GiveUp: func(_ context.Context, item Item) error { gaveUp = append(gaveUp, item.RefID); return nil },
	})
	addRow(t, s, src, "retry-1", 0)

	assert.True(t, claimAndRun(s, src.Lane, "pod-a"))
	status, attempts, _ := rowState(t, s, "retry-1")
	assert.Equal(t, "waiting", status)
	assert.Equal(t, 1, attempts)
	var waitS float64
	require.NoError(t, s.db.Get(&waitS, `SELECT extract(epoch FROM not_before - now()) FROM llm_work_queue WHERE ref_id = 'retry-1'`))
	assert.InDelta(t, retryDelay(0).Seconds(), waitS, 5, "the first retry waits 30 s")
	assert.False(t, claimAndRun(s, src.Lane, "pod-a"), "not claimable before not_before")

	_, err := s.db.Exec(`UPDATE llm_work_queue SET attempts = $1, not_before = now() WHERE ref_id = 'retry-1'`, maxAttempts-1)
	require.NoError(t, err)
	assert.True(t, claimAndRun(s, src.Lane, "pod-a"))
	assert.Equal(t, []string{"retry-1"}, gaveUp)
	_, _, exists := rowState(t, s, "retry-1")
	assert.False(t, exists, "a row that gave up and was told is deleted")
}

func TestSlot_GiveUpThatCannotPublishIsEndedByMaintenance(t *testing.T) {
	s := workQueueDB(t, 1)
	broker := errors.New("broker down")
	var calls int
	src := registerTestSource(t, SourceType{
		Run: func(context.Context, Item) Outcome { return Retry },
		GiveUp: func(context.Context, Item) error {
			calls++
			return broker
		},
	})
	addRow(t, s, src, "giveup-1", 0)
	_, err := s.db.Exec(`UPDATE llm_work_queue SET attempts = $1 WHERE ref_id = 'giveup-1'`, maxAttempts-1)
	require.NoError(t, err)

	assert.True(t, claimAndRun(s, src.Lane, "pod-a"))
	status, _, exists := rowState(t, s, "giveup-1")
	require.True(t, exists, "kept: its callers were not told")
	assert.Equal(t, "running", status)

	// Its slot stopped heartbeating; once it is stale, maintenance tries the give-up again.
	_, err = s.db.Exec(`UPDATE llm_work_queue SET heartbeat_at = now() - interval '5 minutes' WHERE ref_id = 'giveup-1'`)
	require.NoError(t, err)
	maintain(s)
	_, _, exists = rowState(t, s, "giveup-1")
	assert.True(t, exists, "still kept while the publish fails")

	broker = nil
	maintain(s)
	_, _, exists = rowState(t, s, "giveup-1")
	assert.False(t, exists)
	assert.Equal(t, 3, calls)
}

func TestSlot_PanicIsRetriedLikeANack(t *testing.T) {
	s := workQueueDB(t, 1)
	src := registerTestSource(t, SourceType{Run: func(context.Context, Item) Outcome { panic("boom") }})
	addRow(t, s, src, "panic-1", 0)

	assert.True(t, claimAndRun(s, src.Lane, "pod-a"))
	status, attempts, _ := rowState(t, s, "panic-1")
	assert.Equal(t, "waiting", status)
	assert.Equal(t, 1, attempts)
}

func TestSlot_HeartbeatKeepsALongRunAlive(t *testing.T) {
	s := workQueueDB(t, 1)
	saved := heartbeatEvery
	heartbeatEvery = 50 * time.Millisecond
	t.Cleanup(func() { heartbeatEvery = saved })

	started := make(chan struct{})
	release := make(chan struct{})
	src := registerTestSource(t, SourceType{Run: func(context.Context, Item) Outcome {
		close(started)
		<-release
		return Done
	}})
	addRow(t, s, src, "long-1", 0)
	// Backdate the claim's heartbeat once the run starts, then see the slot refresh it.
	done := make(chan bool)
	go func() { done <- claimAndRun(s, src.Lane, "pod-a") }()
	<-started
	_, err := s.db.Exec(`UPDATE llm_work_queue SET heartbeat_at = now() - interval '10 minutes' WHERE ref_id = 'long-1'`)
	require.NoError(t, err)
	assert.Eventually(t, func() bool {
		var age float64
		if err := s.db.Get(&age, `SELECT extract(epoch FROM now() - heartbeat_at) FROM llm_work_queue WHERE ref_id = 'long-1'`); err != nil {
			return false
		}
		return age < 5
	}, 5*time.Second, 20*time.Millisecond, "the running slot refreshes its heartbeat")

	maintain(s)
	status, attempts, _ := rowState(t, s, "long-1")
	assert.Equal(t, "running", status, "a live run is not reaped")
	assert.Equal(t, 0, attempts)

	close(release)
	assert.True(t, <-done)
	_, _, exists := rowState(t, s, "long-1")
	assert.False(t, exists)
}

func TestMaintain_ReapsDeadPodsAndEndsLateRows(t *testing.T) {
	s := workQueueDB(t, 1)
	var expired []string
	var waited time.Duration
	expireErr := errors.New("broker down")
	src := registerTestSource(t, SourceType{
		Run: func(context.Context, Item) Outcome { return Done },
		Expire: func(_ context.Context, item Item, w time.Duration) error {
			if expireErr != nil {
				return expireErr
			}
			expired = append(expired, item.RefID)
			waited = w
			return nil
		},
	})
	// A row a dead pod was running.
	addRow(t, s, src, "dead-pod", 0)
	item, err := s.claim(context.Background(), src.Lane, "pod-dead", []string{src.Name}, 1, nil)
	require.NoError(t, err)
	require.NotNil(t, item)
	_, err = s.db.Exec(`UPDATE llm_work_queue SET heartbeat_at = now() - interval '5 minutes' WHERE ref_id = 'dead-pod'`)
	require.NoError(t, err)
	// A row that never started and is past its deadline.
	addRow(t, s, src, "late", time.Minute)
	_, err = s.db.Exec(`UPDATE llm_work_queue SET deadline_at = now() - interval '1 second',
		enqueued_at = now() - interval '31 minutes' WHERE ref_id = 'late'`)
	require.NoError(t, err)

	maintain(s)
	status, attempts, _ := rowState(t, s, "dead-pod")
	assert.Equal(t, "waiting", status, "redelivered like an unacked message")
	assert.Equal(t, 1, attempts)
	_, _, exists := rowState(t, s, "late")
	assert.True(t, exists, "kept while its completion can't be published")

	expireErr = nil
	maintain(s)
	assert.Equal(t, []string{"late"}, expired)
	assert.InDelta(t, 31, waited.Minutes(), 1)
	_, _, exists = rowState(t, s, "late")
	assert.False(t, exists)

	// The redelivered row runs next, ahead of anything newer.
	addRow(t, s, src, "newer", 0)
	var ran []string
	registryMu.Lock()
	entry := registry[src.Name]
	entry.Run = func(_ context.Context, item Item) Outcome { ran = append(ran, item.RefID); return Done }
	registry[src.Name] = entry
	registryMu.Unlock()
	assert.True(t, claimAndRun(s, src.Lane, "pod-b"))
	assert.Equal(t, []string{"dead-pod"}, ran)
}

func TestMaintain_ReportsZeroForEveryRegisteredSource(t *testing.T) {
	s := workQueueDB(t, 1)
	src := registerTestSource(t, SourceType{Run: func(context.Context, Item) Outcome { return Done }})
	got, err := s.stats(context.Background())
	require.NoError(t, err)
	counts := map[string]int64{}
	for _, st := range got {
		if st.Source == src.Name {
			counts[st.Status] = st.Count
		}
	}
	assert.Equal(t, map[string]int64{"waiting": 0, "running": 0}, counts, "an empty table still reports its series")
}

func TestClaim_ABurstingTenantsRetryDoesNotJumpAQuieterTenant(t *testing.T) {
	s := workQueueDB(t, 2)
	ctx := context.Background()
	busy, quiet := uuid.NewString(), uuid.NewString()
	busyAcct := uuid.NewString()
	enqueueAt(t, s, testInvestigation, busy, busyAcct, "busy-retry", 4*time.Minute)
	enqueueAt(t, s, testInvestigation, busy, busyAcct, "busy-running", time.Minute)
	require.Equal(t, "busy-running", claimRef(t, s, nil))
	// busy-retry started once and is waiting for its retry.
	_, err := s.db.Exec(`UPDATE llm_work_queue SET claimed_at = now() - interval '1 minute', attempts = 1 WHERE ref_id = 'busy-retry'`)
	require.NoError(t, err)
	enqueueAt(t, s, testInvestigation, quiet, uuid.NewString(), "quiet-first", 0)

	assert.Equal(t, "quiet-first", claimRef(t, s, nil), "the tenant with fewer running goes first")
	assert.Equal(t, "busy-retry", claimRef(t, s, nil))
	_ = ctx
}

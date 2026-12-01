package workqueue

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"nudgebee/llm/config"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseTenantOverrides(t *testing.T) {
	got, err := ParseTenantOverrides("")
	require.NoError(t, err)
	assert.Empty(t, got)

	got, err = ParseTenantOverrides(`{"t1": {"investigation_deadline_minutes": 5, "background_max_running": 1}}`)
	require.NoError(t, err)
	require.Contains(t, got, "t1")
	assert.Equal(t, 5, *got["t1"].InvestigationDeadlineMinutes)
	assert.Equal(t, 1, *got["t1"].BackgroundMaxRunning)

	got, err = ParseTenantOverrides(`{" 0A1B2C3D-0000-4000-8000-00000000000A ": {"background_max_running": 2}}`)
	require.NoError(t, err)
	assert.Contains(t, got, "0a1b2c3d-0000-4000-8000-00000000000a", "keys match how Postgres prints a uuid")

	for name, raw := range map[string]string{
		"same tenant twice": `{"T1": {"background_max_running": 1}, "t1": {"background_max_running": 2}}`,
		"not json":          `{`,
		"unknown field":     `{"t1": {"deadline": 5}}`,
		"blank tenant":      `{" ": {"background_max_running": 1}}`,
		"zero deadline":     `{"t1": {"investigation_deadline_minutes": 0}}`,
		"deadline too long": `{"t1": {"investigation_deadline_minutes": 1441}}`,
		"negative running":  `{"t1": {"background_max_running": -1}}`,
	} {
		_, err := ParseTenantOverrides(raw)
		assert.Error(t, err, name)
	}
}

func TestTenantLimit(t *testing.T) {
	// One slot stays free for other tenants on a multi-tenant install.
	assert.Equal(t, 3, tenantLimit(4, 1, true))
	// A single-tenant install uses every slot.
	assert.Equal(t, 4, tenantLimit(4, 1, false))
	// A tenant can always run at least one.
	assert.Equal(t, 1, tenantLimit(1, 1, true))
	// With no pod reporting slots yet, nothing is limited.
	assert.Equal(t, noFleetLimit, tenantLimit(0, 1, true))
}

func TestInvestigationDeadlineOverride(t *testing.T) {
	five := 5
	currentMu.Lock()
	saved := current
	current = settings{investWindow: 30 * 60 * 1e9, overrides: map[string]TenantOverride{"t1": {InvestigationDeadlineMinutes: &five}}}
	currentMu.Unlock()
	t.Cleanup(func() { currentMu.Lock(); current = saved; currentMu.Unlock() })

	assert.Equal(t, "5m0s", InvestigationDeadline("t1").String())
	assert.Equal(t, "30m0s", InvestigationDeadline("t2").String())
}

func TestRetryDelayBacksOff(t *testing.T) {
	assert.Equal(t, "30s", retryDelay(0).String())
	assert.Equal(t, "1m0s", retryDelay(1).String())
	assert.Equal(t, "4m0s", retryDelay(3).String())
	assert.Equal(t, "16m0s", retryDelay(9).String(), "capped")
}

func TestRunHandlerTurnsAPanicIntoARetry(t *testing.T) {
	src := SourceType{Run: func(context.Context, Item) Outcome { panic("boom") }}
	assert.Equal(t, Retry, runHandler(context.Background(), src, Item{}, slog.Default()))
}

func TestExpireAndGiveUpPanicsKeepTheRow(t *testing.T) {
	src := SourceType{
		Name:   "panicky_" + t.Name(),
		Lane:   "panicky_lane_" + t.Name(),
		Run:    func(context.Context, Item) Outcome { return Done },
		Expire: func(context.Context, Item, time.Duration) error { panic("boom") },
		GiveUp: func(context.Context, Item) error { panic("boom") },
	}
	Register(src)
	t.Cleanup(func() { registryMu.Lock(); delete(registry, src.Name); registryMu.Unlock() })

	item := Item{Source: src.Name, EnqueuedAt: time.Now()}
	assert.ErrorIs(t, callExpire(context.Background(), item), errPanicked, "a panic is an error, so the row is kept")
	assert.ErrorIs(t, callGiveUp(context.Background(), src, item), errPanicked)
	assert.NoError(t, callGiveUp(context.Background(), SourceType{}, item), "no GiveUp: nothing to tell")
}

func TestStopEndsTheLaneLoop(t *testing.T) {
	stopping.Store(true)
	t.Cleanup(func() { stopping.Store(false) })
	done := make(chan struct{})
	go func() {
		runLane(nil, "stop_lane", "pod", time.Hour, 4)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the lane kept claiming after Stop")
	}
}

// One claimer per lane: it runs at most `slots` rows at once, claims again as each
// ends, and when idle claims once per poll, not once per slot.
func TestLaneLoopFillsSlotsAndPollsOnce(t *testing.T) {
	origClaim, origRun := claimNextFn, runFn
	t.Cleanup(func() { claimNextFn, runFn = origClaim, origRun; stopping.Store(false) })

	var mu sync.Mutex
	claims, queued, running, maxRunning := 0, 7, 0, 0
	release := make(chan struct{})
	claimNextFn = func(_ *store, _, worker string) (*Item, string) {
		mu.Lock()
		defer mu.Unlock()
		claims++
		if queued == 0 {
			return nil, ""
		}
		queued--
		running++
		maxRunning = max(maxRunning, running)
		return &Item{ID: "row"}, worker
	}
	runFn = func(_ *store, _ Item, _ string) {
		<-release
		mu.Lock()
		running--
		mu.Unlock()
	}

	loopDone := make(chan struct{})
	go func() { runLane(nil, "loop_lane", "pod", 50*time.Millisecond, 3); close(loopDone) }()
	t.Cleanup(func() {
		stopping.Store(true)
		wake("loop_lane")
		<-loopDone
	})
	snapshot := func() (int, int, int) { mu.Lock(); defer mu.Unlock(); return claims, running, maxRunning }

	require.Eventually(t, func() bool { _, r, _ := snapshot(); return r == 3 }, time.Second, 5*time.Millisecond)
	c, _, _ := snapshot()
	time.Sleep(200 * time.Millisecond)
	c2, _, _ := snapshot()
	assert.Equal(t, c, c2, "no claims while every slot is busy")

	for range 7 {
		release <- struct{}{}
	}
	require.Eventually(t, func() bool { _, r, _ := snapshot(); return r == 0 }, time.Second, 5*time.Millisecond)
	_, _, m := snapshot()
	assert.Equal(t, 3, m, "never more rows running than slots")

	// Idle: one claim per poll (about 10 in 500 ms), not one per slot (30).
	before, _, _ := snapshot()
	time.Sleep(500 * time.Millisecond)
	after, _, _ := snapshot()
	assert.LessOrEqual(t, after-before, 16)
}

// A worker outside the cluster starts no lane and no maintenance, so it neither
// takes the lane's claim lock nor runs a shared environment's work, and it turns
// every source off, so it enqueues nothing that no one here would claim.
func TestStartClaimsNothingOutOfCluster(t *testing.T) {
	orig := claimsHere
	claimsHere = func() bool { return false }
	src := SourceType{Name: "offcluster_" + t.Name(), Lane: "offcluster_lane", Run: func(context.Context, Item) Outcome { return Done }}
	Register(src)
	origSources := config.Config.WorkQueueSources
	config.Config.WorkQueueSources = src.Name
	t.Cleanup(func() {
		claimsHere = orig
		config.Config.WorkQueueSources = origSources
		registryMu.Lock()
		delete(registry, src.Name)
		registryMu.Unlock()
	})

	require.NoError(t, Start())
	lanesMu.Lock()
	defer lanesMu.Unlock()
	assert.Empty(t, lanesStarted, "no lane runs out of cluster")
	assert.Empty(t, startedSlots(), "no slots are reported out of cluster")
	assert.Empty(t, getSettings().enabled, "every source takes its inline path")
}

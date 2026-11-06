package flow_sources

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"nudgebee/services/knowledge_graph/core"
)

// fakeClaimStore mirrors pgClaimStore's semantics in memory.
type fakeClaimStore struct {
	rows     map[string]claimRow
	loadErr  error
	writeErr error           // Succeed / Fail fail with this
	deny     map[string]bool // resource ids another replica holds
}

func newFakeClaimStore() *fakeClaimStore {
	return &fakeClaimStore{rows: map[string]claimRow{}, deny: map[string]bool{}}
}

func fakeKey(tenant, source, id string) string { return tenant + "|" + source + "|" + id }

func (f *fakeClaimStore) Load(_ context.Context, tenant, source string) (map[string]claimRow, error) {
	if f.loadErr != nil {
		return nil, f.loadErr
	}
	out := map[string]claimRow{}
	prefix := tenant + "|" + source + "|"
	for k, r := range f.rows {
		if len(k) > len(prefix) && k[:len(prefix)] == prefix {
			out[r.ResourceID] = r
		}
	}
	return out, nil
}

func (f *fakeClaimStore) Claim(_ context.Context, tenant, source, id string, now, next time.Time) (bool, error) {
	if f.deny[id] {
		return false, nil
	}
	k := fakeKey(tenant, source, id)
	r, ok := f.rows[k]
	if ok && r.NextRunAt.After(now) {
		return false, nil
	}
	r.ResourceID, r.NextRunAt = id, next
	f.rows[k] = r
	return true, nil
}

func (f *fakeClaimStore) Succeed(_ context.Context, tenant, source, id string, _, next time.Time) error {
	if f.writeErr != nil {
		return f.writeErr
	}
	f.rows[fakeKey(tenant, source, id)] = claimRow{ResourceID: id, NextRunAt: next}
	return nil
}

func (f *fakeClaimStore) Fail(_ context.Context, tenant, source, id string, now time.Time) (time.Duration, error) {
	if f.writeErr != nil {
		return 0, f.writeErr
	}
	k := fakeKey(tenant, source, id)
	r := f.rows[k]
	delay := time.Hour << r.Failures
	if delay > maxClaimBackoff || delay <= 0 {
		delay = maxClaimBackoff
	}
	f.rows[k] = claimRow{ResourceID: id, NextRunAt: now.Add(delay), Failures: r.Failures + 1}
	return delay, nil
}

// engineHarness drives the engine with a fake clock: each query advances it.
type engineHarness struct {
	store  *fakeClaimStore
	clock  time.Time
	engine *dataPlaneEngine
}

func newEngineHarness(budget time.Duration, maxPer int) *engineHarness {
	h := &engineHarness{store: newFakeClaimStore(), clock: time.Date(2026, 11, 6, 10, 0, 0, 0, time.UTC)}
	h.engine = newDataPlaneEngine(h.store, func() time.Time { return h.clock })
	h.engine.budget, h.engine.maxPer = budget, maxPer
	return h
}

func resourcesN(account string, n int) []dataPlaneResource {
	out := make([]dataPlaneResource, n)
	for i := range out {
		out[i] = dataPlaneResource{ID: fmt.Sprintf("/subscriptions/s/%s/r%03d", account, i), AccountID: account}
	}
	return out
}

// registerTestTarget registers a target for one test and removes it after.
func registerTestTarget(t *testing.T, source string, res []dataPlaneResource) {
	t.Helper()
	registerDataPlaneTarget(source, func(*core.FlowSourceBuildRequest) []dataPlaneResource { return res })
	t.Cleanup(func() {
		dataPlaneTargetsMu.Lock()
		delete(dataPlaneTargets, source)
		dataPlaneTargetsMu.Unlock()
	})
}

func testBuildReq(participating ...string) *core.FlowSourceBuildRequest {
	return &core.FlowSourceBuildRequest{TenantID: "tenant-1", Build: core.NewFlowBuildState(participating)}
}

// Never-queried resources run before the oldest-due ones.
func TestDataPlaneEngine_NeverQueriedFirst(t *testing.T) {
	h := newEngineHarness(time.Hour, 100)
	res := resourcesN("a", 3)
	registerTestTarget(t, "t-order", res)
	// r000 and r001 ran before (due now, r001 longer ago); r002 never ran.
	h.store.rows[fakeKey("tenant-1", "t-order", res[0].ID)] = claimRow{ResourceID: res[0].ID, NextRunAt: h.clock.Add(-time.Minute)}
	h.store.rows[fakeKey("tenant-1", "t-order", res[1].ID)] = claimRow{ResourceID: res[1].ID, NextRunAt: h.clock.Add(-time.Hour)}
	var got []string
	_, err := h.engine.run(context.Background(), testBuildReq("t-order"), "t-order", res, func(r dataPlaneResource) error {
		got = append(got, r.ID)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{res[2].ID, res[1].ID, res[0].ID}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("order = %v, want %v", got, want)
	}
}

// The budget stops a run; the first query always runs (the floor).
func TestDataPlaneEngine_BudgetAndFloor(t *testing.T) {
	h := newEngineHarness(5*time.Second, 1000)
	res := resourcesN("a", 20)
	registerTestTarget(t, "t-budget", res)
	stats, err := h.engine.run(context.Background(), testBuildReq("t-budget"), "t-budget", res, func(dataPlaneResource) error {
		h.clock = h.clock.Add(time.Second)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if stats.Queried != 5 || stats.SkippedBudget != 15 {
		t.Errorf("queried %d skipped %d, want 5 and 15", stats.Queried, stats.SkippedBudget)
	}

	h2 := newEngineHarness(time.Nanosecond, 1000)
	registerTestTarget(t, "t-floor", res)
	stats, _ = h2.engine.run(context.Background(), testBuildReq("t-floor"), "t-floor", res, func(dataPlaneResource) error {
		h2.clock = h2.clock.Add(30 * time.Second)
		return nil
	})
	if stats.Queried != 1 {
		t.Errorf("queried %d with a near-zero budget, want the floor of 1", stats.Queried)
	}
}

// Skipped resources are first in line next build; the cap stops a run too.
func TestDataPlaneEngine_CapAndRotation(t *testing.T) {
	h := newEngineHarness(time.Hour, 4)
	res := resourcesN("a", 10)
	registerTestTarget(t, "t-cap", res)
	var first, second []string
	stats, _ := h.engine.run(context.Background(), testBuildReq("t-cap"), "t-cap", res, func(r dataPlaneResource) error {
		first = append(first, r.ID)
		return nil
	})
	if stats.Queried != 4 || stats.SkippedCap != 6 {
		t.Fatalf("queried %d skipped %d, want 4 and 6", stats.Queried, stats.SkippedCap)
	}
	h.clock = h.clock.Add(time.Minute) // a new build, before the interval
	_, _ = h.engine.run(context.Background(), testBuildReq("t-cap"), "t-cap", res, func(r dataPlaneResource) error {
		second = append(second, r.ID)
		return nil
	})
	for _, id := range second {
		for _, done := range first {
			if id == done {
				t.Errorf("%s queried twice inside its interval", id)
			}
		}
	}
	if len(second) != 4 {
		t.Errorf("second build queried %d, want the next 4", len(second))
	}
}

// Three consecutive failures stop the account for the rest of the build, in
// this source and the next; its row backs it off; a success later clears it.
func TestDataPlaneEngine_AccountStop(t *testing.T) {
	h := newEngineHarness(time.Hour, 1000)
	bad := resourcesN("bad", 10)
	good := resourcesN("good", 2)
	registerTestTarget(t, "t-acct-1", append(append([]dataPlaneResource{}, bad...), good...))
	registerTestTarget(t, "t-acct-2", bad)
	req := testBuildReq("t-acct-1", "t-acct-2")
	failBad := func(r dataPlaneResource) error {
		if r.AccountID == "bad" {
			return errors.New("AuthorizationFailed")
		}
		return nil
	}
	s1, err := h.engine.run(context.Background(), req, "t-acct-1", append(append([]dataPlaneResource{}, bad...), good...), failBad)
	if err != nil {
		t.Fatal(err)
	}
	if s1.Failed != 3 || s1.SkippedAccount != 7 || s1.Queried != 5 {
		t.Errorf("source 1: failed %d skipped %d queried %d, want 3, 7, 5", s1.Failed, s1.SkippedAccount, s1.Queried)
	}
	s2, _ := h.engine.run(context.Background(), req, "t-acct-2", bad, failBad)
	if s2.Queried != 0 || s2.SkippedAccount != 10 {
		t.Errorf("source 2 in the same build: queried %d skipped %d, want 0 and 10", s2.Queried, s2.SkippedAccount)
	}
	if _, ok := h.store.rows[fakeKey("tenant-1", "t-acct-1", accountClaimPrefix+"bad")]; !ok {
		t.Fatal("no account backoff row")
	}

	// Next build, inside the account's backoff: none of its resources run.
	h.clock = h.clock.Add(30 * time.Minute)
	s3, _ := h.engine.run(context.Background(), testBuildReq("t-acct-1"), "t-acct-1", bad, failBad)
	if s3.Queried != 0 {
		t.Errorf("queried %d during the account's backoff, want 0", s3.Queried)
	}
	// After it, a success clears the account row.
	h.clock = h.clock.Add(2 * time.Hour)
	_, _ = h.engine.run(context.Background(), testBuildReq("t-acct-1"), "t-acct-1", bad, func(dataPlaneResource) error { return nil })
	if r := h.store.rows[fakeKey("tenant-1", "t-acct-1", accountClaimPrefix+"bad")]; r.Failures != 0 {
		t.Errorf("account failures = %d after a success, want 0", r.Failures)
	}
}

// Shares follow due counts over the sources that run in this build only; a
// non-participating target takes none, and leftovers flow to later targets.
func TestDataPlaneEngine_SharesAndPool(t *testing.T) {
	h := newEngineHarness(100*time.Second, 1000)
	small := resourcesN("a", 1)
	big := resourcesN("b", 399)
	registerTestTarget(t, "t-small", small)
	registerTestTarget(t, "t-big", big)
	registerTestTarget(t, "t-off", resourcesN("c", 600)) // registered, not participating
	req := testBuildReq("t-small", "t-big")

	sSmall, _ := h.engine.run(context.Background(), req, "t-small", small, func(dataPlaneResource) error {
		h.clock = h.clock.Add(time.Second)
		return nil
	})
	if sSmall.Queried != 1 {
		t.Errorf("small target queried %d, want 1 (floor)", sSmall.Queried)
	}
	sBig, _ := h.engine.run(context.Background(), req, "t-big", big, func(dataPlaneResource) error {
		h.clock = h.clock.Add(time.Second)
		return nil
	})
	// t-off took no share: the big target's allowance is its 399/400 share plus
	// the small one's unused remainder (0.25 s share − 1 s used → nothing left).
	if sBig.Allowance < 99*time.Second || sBig.Allowance > 100*time.Second {
		t.Errorf("big allowance = %s, want ~99.75 s", sBig.Allowance)
	}
}

// Another replica's claim is respected; a store failure is a source error.
func TestDataPlaneEngine_ClaimedElsewhereAndStoreError(t *testing.T) {
	h := newEngineHarness(time.Hour, 100)
	res := resourcesN("a", 2)
	registerTestTarget(t, "t-claim", res)
	h.store.deny[res[0].ID] = true
	stats, err := h.engine.run(context.Background(), testBuildReq("t-claim"), "t-claim", res, func(dataPlaneResource) error { return nil })
	if err != nil || stats.ClaimedElsewhere != 1 || stats.Queried != 1 {
		t.Errorf("stats %+v err %v, want 1 claimed elsewhere and 1 queried", stats, err)
	}
	h.store.loadErr = errors.New("relation does not exist")
	if _, err := h.engine.run(context.Background(), testBuildReq("t-claim"), "t-claim", res, func(dataPlaneResource) error { return nil }); err == nil {
		t.Error("missing table did not surface as an error")
	}
}

// An outcome write that fails after the query ran is counted, not fatal: the
// run goes on and the queries' results are kept.
func TestDataPlaneEngine_WriteErrorIsNotFatal(t *testing.T) {
	h := newEngineHarness(time.Hour, 100)
	res := resourcesN("a", 3)
	registerTestTarget(t, "t-write", res)
	h.store.writeErr = errors.New("connection reset")
	ran := 0
	stats, err := h.engine.run(context.Background(), testBuildReq("t-write"), "t-write", res, func(dataPlaneResource) error {
		ran++
		return nil
	})
	if err != nil {
		t.Fatalf("run returned %v, want nil", err)
	}
	if ran != 3 || stats.WriteErrors != 3 {
		t.Errorf("ran %d write errors %d, want 3 and 3", ran, stats.WriteErrors)
	}
}

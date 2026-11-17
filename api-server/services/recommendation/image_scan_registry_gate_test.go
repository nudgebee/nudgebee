package recommendation

import (
	"sync"
	"testing"
	"time"
)

func TestRegistryGateFromHistory(t *testing.T) {
	now := time.Date(2026, 11, 16, 12, 0, 0, 0, time.UTC)
	g := newRegistryGate(map[string]keyHistory{
		// Failed an hour ago, never succeeded since: paused.
		"paused@ns": {lastFail: now.Add(-time.Hour), failedImage: "r.example.com/a:1"},
		// Failed two days ago: one image may test the key.
		"stale@ns": {lastFail: now.Add(-48 * time.Hour), failedImage: "r.example.com/b:1"},
		// Succeeded after its last failure (credentials fixed): open.
		"recovered@ns": {lastFail: now.Add(-2 * time.Hour), lastOK: now.Add(-time.Hour)},
		// Only successes: open.
		"healthy@ns": {lastOK: now.Add(-time.Hour)},
	}, now)

	if ok, by := g.admit("paused@ns"); ok || by != "r.example.com/a:1" {
		t.Errorf("paused key: admit = %v, %q; want false, the failed image", ok, by)
	}
	if ok, _ := g.admit("stale@ns"); !ok {
		t.Error("stale key: first image should be admitted as the test")
	}
	if ok, _ := g.admit("stale@ns"); ok {
		t.Error("stale key: only one test image per pass")
	}
	for _, k := range []string{"recovered@ns", "healthy@ns", "unknown@ns"} {
		for i := 0; i < 3; i++ {
			if ok, _ := g.admit(k); !ok {
				t.Errorf("%s: admit #%d = false; want true", k, i+1)
			}
		}
	}
}

func TestRegistryGateTripPausesRestOfPass(t *testing.T) {
	g := newRegistryGate(nil, time.Now())
	if ok, _ := g.admit("r.example.com@ns"); !ok {
		t.Fatal("no history: admit should pass")
	}
	g.trip("r.example.com@ns", "r.example.com/a:1")
	if ok, by := g.admit("r.example.com@ns"); ok || by != "r.example.com/a:1" {
		t.Errorf("after trip: admit = %v, %q; want false, the tripping image", ok, by)
	}
	// Other keys are unaffected.
	if ok, _ := g.admit("ghcr.io/acme@ns"); !ok {
		t.Error("trip must not pause other keys")
	}
}

func TestRegistryGateRelease(t *testing.T) {
	now := time.Now()
	stale := map[string]keyHistory{"k@ns": {lastFail: now.Add(-48 * time.Hour)}}

	// A successful test opens the key for the rest of the pass.
	g := newRegistryGate(stale, now)
	g.admit("k@ns")
	g.release("k@ns", true)
	for i := 0; i < 3; i++ {
		if ok, _ := g.admit("k@ns"); !ok {
			t.Fatalf("after a successful test, admit #%d = false; want true", i+1)
		}
	}

	// A test that proved nothing (missing tag, scan error) lets one more image try.
	g = newRegistryGate(stale, now)
	g.admit("k@ns")
	g.release("k@ns", false)
	if ok, _ := g.admit("k@ns"); !ok {
		t.Fatal("after an inconclusive test, the next image should test the key")
	}
	if ok, _ := g.admit("k@ns"); ok {
		t.Fatal("still only one test image at a time")
	}
}

// The dispatch loop calls admit/trip from worker goroutines.
func TestRegistryGateConcurrentProbe(t *testing.T) {
	now := time.Now()
	g := newRegistryGate(map[string]keyHistory{"k@ns": {lastFail: now.Add(-48 * time.Hour)}}, now)
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted := 0
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if ok, _ := g.admit("k@ns"); ok {
				mu.Lock()
				admitted++
				mu.Unlock()
			}
		}()
	}
	wg.Wait()
	if admitted != 1 {
		t.Errorf("admitted %d test images; want exactly 1", admitted)
	}
}

package opencostengine

import (
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	promenv "github.com/opencost/opencost/modules/prometheus-source/pkg/env"
	"github.com/opencost/opencost/pkg/costmodel"
)

func finishesWithin(t *testing.T, what string, d time.Duration, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f()
	}()
	select {
	case <-done:
	case <-time.After(d):
		t.Fatalf("%s did not finish within %s", what, d)
	}
}

// holdCluster answers healthily, except that clusterID's requests wait until the
// returned release is called. entered closes on its first request.
func holdCluster(t *testing.T, clusterID string) (entered <-chan struct{}, release func()) {
	t.Helper()
	reached := make(chan struct{})
	gate := make(chan struct{})
	var reachedOnce, releaseOnce sync.Once
	release = func() { releaseOnce.Do(func() { close(gate) }) }

	healthy := respondWith(http.StatusOK, healthyUpResponse)
	startFakeShim(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Scope-OrgID") == clusterID {
			reachedOnce.Do(func() { close(reached) })
			<-gate
		}
		healthy(w, r)
	})
	t.Cleanup(release)
	return reached, release
}

func TestHungBuildDoesNotHoldUpOtherClusters(t *testing.T) {
	entered, release := holdCluster(t, "cluster-hung")
	dropAccess(t, "cluster-hung")
	dropAccess(t, "cluster-new")
	seedAccess(t, "cluster-cached", time.Now(), 0)

	built := make(chan error, 1)
	go func() {
		_, err := getOrCreateAccess("cluster-hung")
		built <- err
	}()
	<-entered

	finishesWithin(t, "a cached cluster", 5*time.Second, func() {
		if _, err := getOrCreateAccess("cluster-cached"); err != nil {
			t.Errorf("cached cluster: %v", err)
		}
		releaseAccess("cluster-cached")
	})
	finishesWithin(t, "another cluster's build", 5*time.Second, func() {
		if _, err := getOrCreateAccess("cluster-new"); err != nil {
			t.Errorf("new cluster: %v", err)
		}
		releaseAccess("cluster-new")
	})
	finishesWithin(t, "the sweeper", 5*time.Second, func() { evictIdleAccesses(time.Now()) })

	release()
	if err := <-built; err != nil {
		t.Fatalf("held build failed: %v", err)
	}
	releaseAccess("cluster-hung")
}

func TestConcurrentCallersShareOneBuild(t *testing.T) {
	const callers = 8
	entered, release := holdCluster(t, "cluster-shared")
	dropAccess(t, "cluster-shared")
	before := goroutinesRunning(clientWorkerFrame)

	results := make([]*costmodel.Accesses, callers)
	var wg sync.WaitGroup
	for i := range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			access, err := getOrCreateAccess("cluster-shared")
			if err != nil {
				t.Errorf("caller %d: %v", i, err)
			}
			results[i] = access
		}()
	}
	<-entered
	time.Sleep(100 * time.Millisecond)
	release()
	wg.Wait()

	for i, access := range results {
		if access == nil || access != results[0] {
			t.Fatalf("caller %d got a different engine", i)
		}
	}
	// Each build starts its own client workers, so this counts builds.
	if got, want := goroutinesRunning(clientWorkerFrame)-before, promenv.GetMaxQueryConcurrency(); got != want {
		t.Errorf("client workers started = %d, want %d (one build)", got, want)
	}

	accessMu.Lock()
	inFlight := accesses["cluster-shared"].inFlight
	accessMu.Unlock()
	if inFlight != callers {
		t.Errorf("inFlight = %d, want %d", inFlight, callers)
	}
	for range callers {
		releaseAccess("cluster-shared")
	}
	accessMu.Lock()
	inFlight = accesses["cluster-shared"].inFlight
	accessMu.Unlock()
	if inFlight != 0 {
		t.Errorf("inFlight after release = %d, want 0", inFlight)
	}
}

func TestFailedBuildIsRetriedByTheNextCaller(t *testing.T) {
	var healthy atomic.Bool
	up := respondWith(http.StatusOK, healthyUpResponse)
	down := respondWith(http.StatusServiceUnavailable, `{"error":"agent not connected"}`)
	startFakeShim(t, func(w http.ResponseWriter, r *http.Request) {
		if healthy.Load() {
			up(w, r)
			return
		}
		down(w, r)
	})
	dropAccess(t, "cluster-back")

	if _, err := getOrCreateAccess("cluster-back"); err == nil {
		t.Fatal("build against a failing cluster succeeded")
	}
	healthy.Store(true)
	if _, err := getOrCreateAccess("cluster-back"); err != nil {
		t.Fatalf("build after recovery: %v", err)
	}
	releaseAccess("cluster-back")
}

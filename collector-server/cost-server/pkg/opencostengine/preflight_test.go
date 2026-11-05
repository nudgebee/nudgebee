package opencostengine

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

const healthyUpResponse = `{"status":"success","data":{"resultType":"vector","result":[{"metric":{"job":"prometheus"},"value":[1,"1"]}]}}`

// fakeShim stands in for the in-process Prometheus shim that every build dials.
type fakeShim struct {
	mu      sync.Mutex
	handler http.HandlerFunc
	orgIDs  []string
	auths   []string
}

func (f *fakeShim) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.orgIDs = append(f.orgIDs, r.Header.Get("X-Scope-OrgID"))
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	handler := f.handler
	f.mu.Unlock()
	handler(w, r)
}

func respondWith(status int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}
}

// startFakeShim points builds at a fake shim. The unreachable database is fine:
// the agent label lookup and pricing download both tolerate it.
func startFakeShim(t *testing.T, h http.HandlerFunc) *fakeShim {
	t.Helper()
	shim := &fakeShim{handler: h}
	srv := httptest.NewServer(shim)
	t.Cleanup(srv.Close)
	t.Setenv("COST_PROM_SHIM_ADDR", strings.TrimPrefix(srv.URL, "http://"))
	t.Setenv("PROMETHEUS_SERVER_ENDPOINT", srv.URL)
	t.Setenv("RELAY_SERVER_SECRET_KEY", "relay-token")

	db, err := NewDB("postgres://u:p@127.0.0.1:1/x?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatal(err)
	}
	previous := sharedDB
	sharedDB = db
	t.Cleanup(func() {
		sharedDB = previous
		_ = db.Close()
	})
	return shim
}

// replaceClusterMap swaps a real engine's cluster map for a fake, because upstream's
// StopRefresh writes a field its refresh loop reads without a lock, which the race
// detector reports. The workers under test do not depend on the map.
func replaceClusterMap(t *testing.T, clusterID string) {
	t.Helper()
	accessMu.Lock()
	defer accessMu.Unlock()
	accesses[clusterID].access.ClusterMap = &fakeClusterMap{}
}

func dropAccess(t *testing.T, clusterID string) {
	t.Helper()
	t.Cleanup(func() {
		accessMu.Lock()
		defer accessMu.Unlock()
		delete(accesses, clusterID)
	})
}

func goroutinesRunning(frame string) int {
	buf := make([]byte, 1<<24)
	return strings.Count(string(buf[:runtime.Stack(buf, true)]), frame)
}

const clientWorkerFrame = "RateLimitedPrometheusClient).worker("

func TestFailedBuildsLeaveNoGoroutinesBehind(t *testing.T) {
	cases := map[string]http.HandlerFunc{
		"server error":              respondWith(http.StatusServiceUnavailable, ""),
		"no running jobs":           respondWith(http.StatusOK, `{"status":"success","data":{"resultType":"vector","result":[]}}`),
		"results with no job label": respondWith(http.StatusOK, `{"status":"success","data":{"resultType":"vector","result":[{"metric":{},"value":[1,"1"]}]}}`),
	}
	for name, handler := range cases {
		t.Run(name, func(t *testing.T) {
			startFakeShim(t, handler)
			workers := goroutinesRunning(clientWorkerFrame)
			connections := goroutinesRunning("persistConn).readLoop(")

			for i := 0; i < 10; i++ {
				if _, err := getOrCreateAccess(fmt.Sprintf("cluster-dead-%d", i)); err == nil {
					t.Fatal("build succeeded against a failing Prometheus")
				}
			}

			if got := goroutinesRunning(clientWorkerFrame); got != workers {
				t.Errorf("client workers went from %d to %d across failed builds", workers, got)
			}
			// All preflights share one transport, so a pool of one is the ceiling.
			if got := goroutinesRunning("persistConn).readLoop("); got > connections+1 {
				t.Errorf("connections went from %d to %d across failed builds", connections, got)
			}
			if got := accessCount(); got != 0 {
				t.Errorf("%d failed builds were cached", got)
			}
		})
	}
}

func TestPreflightIdentifiesTheClusterToTheShim(t *testing.T) {
	shim := startFakeShim(t, respondWith(http.StatusServiceUnavailable, ""))

	if _, err := getOrCreateAccess("cluster-a"); err == nil {
		t.Fatal("build succeeded against a failing Prometheus")
	}

	shim.mu.Lock()
	defer shim.mu.Unlock()
	if len(shim.orgIDs) != 1 || shim.orgIDs[0] != "cluster-a" {
		t.Errorf("X-Scope-OrgID = %v, want one request for cluster-a", shim.orgIDs)
	}
	if len(shim.auths) != 1 || shim.auths[0] != "Bearer relay-token" {
		t.Errorf("Authorization = %v, want one request with the relay token", shim.auths)
	}
}

func TestHealthyClusterStillBuilds(t *testing.T) {
	startFakeShim(t, respondWith(http.StatusOK, healthyUpResponse))
	dropAccess(t, "cluster-healthy")

	access, err := getOrCreateAccess("cluster-healthy")
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}
	defer releaseAccess("cluster-healthy")
	if access == nil || accessCount() != 1 {
		t.Errorf("healthy build was not cached")
	}
}

// Only upstream's client retries a rate-limited answer, so the preflight must not
// fail a build that upstream would have got through.
func TestRateLimitedPreflightDefersToUpstreamRetries(t *testing.T) {
	var mu sync.Mutex
	requests := 0
	startFakeShim(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests++
		first := requests == 1
		mu.Unlock()
		if first {
			w.Header().Set("Retry-After", "0")
			respondWith(http.StatusTooManyRequests, "")(w, r)
			return
		}
		respondWith(http.StatusOK, healthyUpResponse)(w, r)
	})
	dropAccess(t, "cluster-throttled")

	if _, err := getOrCreateAccess("cluster-throttled"); err != nil {
		t.Fatalf("build failed on a rate limit upstream would have retried: %v", err)
	}
	releaseAccess("cluster-throttled")
}

// Upstream has no way to stop these workers, so eviction cannot end them. If this
// fails after an upgrade, upstream has gained a way: use it in evictIdleAccesses
// and assert the count returns to zero.
func TestEvictionLeavesClientWorkersRunning(t *testing.T) {
	startFakeShim(t, respondWith(http.StatusOK, healthyUpResponse))
	before := goroutinesRunning(clientWorkerFrame)

	if _, err := getOrCreateAccess("cluster-evicted"); err != nil {
		t.Fatalf("build failed: %v", err)
	}
	releaseAccess("cluster-evicted")
	replaceClusterMap(t, "cluster-evicted")
	built := goroutinesRunning(clientWorkerFrame)
	if built <= before {
		t.Fatalf("workers went from %d to %d, want the build to start some", before, built)
	}

	if got := evictIdleAccesses(time.Now().Add(2 * accessIdleTTL)); got != 1 {
		t.Fatalf("evicted = %d, want 1", got)
	}
	if got := goroutinesRunning(clientWorkerFrame); got != built {
		t.Errorf("workers went from %d to %d after eviction", built, got)
	}
}

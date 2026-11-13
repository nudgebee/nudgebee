// Package opencostengine computes per-cluster OpenCost allocations in-process
// inside services-server, over UNMODIFIED upstream github.com/opencost/opencost.
//
// It is a thin adapter, not a fork: the nudgebee-specific pieces (cluster info,
// cluster cache over the relay, DB-backed pricing provider) implement upstream's
// public interfaces, and the one behavioural change OpenCost needs to run without
// an in-cluster exporter — querying standard kube-state-metrics instead of the
// exporter's own metrics — is injected via a custom MetricsQuerier wrapped in a
// DataSource (see querier.go / datasource.go). Per cluster we build an upstream
// costmodel.Accesses and query it in-process. The spend sync's request is
// computed an hour at a time and streamed (see allocation_stream.go); any other
// request goes through upstream's handler unchanged.
package opencostengine

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/julienschmidt/httprouter"
	"github.com/opencost/opencost/core/pkg/log"
	promenv "github.com/opencost/opencost/modules/prometheus-source/pkg/env"
	"github.com/opencost/opencost/modules/prometheus-source/pkg/prom"
	occonfig "github.com/opencost/opencost/pkg/config"
	"github.com/opencost/opencost/pkg/costmodel"
	gocache "github.com/patrickmn/go-cache"
	"golang.org/x/sync/singleflight"
)

var (
	initOnce sync.Once
	initErr  error
	sharedDB *DB

	accessMu sync.RWMutex
	accesses = map[string]*accessEntry{}

	// accessBuilds keeps a cluster to one build at a time. Builds run outside
	// accessMu because they call the cluster's Prometheus, and one that does not
	// answer must not hold up any other cluster.
	accessBuilds singleflight.Group
)

// How long a cluster's engine is kept after its last allocation request, and how
// often we look for expired ones. Rebuilding an entry costs a handful of DB reads
// plus DownloadPricingData, so this is long enough that a person clicking around
// a cost view never pays that twice, and short enough that a cluster nobody is
// looking at stops costing anything.
const (
	accessIdleTTL   = time.Hour
	accessSweepTick = 5 * time.Minute
)

// accessEntry tracks when a cluster's engine was last wanted, so an idle one can
// be torn down. inFlight keeps the sweeper off an engine that a request is still
// using -- eviction stops the cluster map's refresh loop, and doing that under a
// running ComputeAllocationHandler would leave it reading a map that has quietly
// stopped updating.
type accessEntry struct {
	access   *costmodel.Accesses
	lastUsed time.Time
	inFlight int
}

// clusterMapStopper is upstream's *prom.PrometheusClusterMap, which owns a
// goroutine refreshing the map every 5 minutes. The clusters.ClusterMap
// interface does not expose StopRefresh, so reaching it needs this assertion.
type clusterMapStopper interface {
	StopRefresh()
}

func init() {
	go sweepIdleAccesses()
}

// sweepIdleAccesses tears down engines nobody has asked about for accessIdleTTL.
//
// Without this, every cluster the pod has ever served keeps a goroutine polling
// that customer's Prometheus through the relay every 5 minutes, for the life of
// the pod, whether or not anyone looks at cost again.
func sweepIdleAccesses() {
	ticker := time.NewTicker(accessSweepTick)
	defer ticker.Stop()
	for range ticker.C {
		evictIdleAccesses(time.Now())
	}
}

func evictIdleAccesses(now time.Time) int {
	accessMu.Lock()
	defer accessMu.Unlock()

	evicted := 0
	for clusterID, entry := range accesses {
		if entry.inFlight > 0 || now.Sub(entry.lastUsed) < accessIdleTTL {
			continue
		}
		// Order matters: stop the refresh loop before dropping the last
		// reference, or the goroutine keeps the whole engine -- provider, DB
		// handle, cluster cache -- reachable and nothing is actually freed.
		//
		// The Prometheus client's workers outlive this: upstream cannot stop them
		// (see checkPrometheus). They are parked and hold only the client, not
		// the engine.
		if stopper, ok := entry.access.ClusterMap.(clusterMapStopper); ok {
			stopper.StopRefresh()
		}
		delete(accesses, clusterID)
		evicted++
		log.Infof("opencostengine: released idle engine for cluster %s", clusterID)
	}
	return evicted
}

// releaseAccess marks a request finished. Paired with the acquire inside
// getOrCreateAccess; the sweeper will not touch an entry between the two.
func releaseAccess(clusterID string) {
	accessMu.Lock()
	defer accessMu.Unlock()
	if entry, ok := accesses[clusterID]; ok {
		if entry.inFlight > 0 {
			entry.inFlight--
		}
		entry.lastUsed = time.Now()
	}
}

// Init configures the engine once. The ported nudgebee components read config
// straight from process env: NUDGEBEE_DB (the metastore holding cloud_accounts /
// cloud_resource_details the provider reads), RELAY_SERVER_ENDPOINT and
// RELAY_SERVER_SECRET_KEY (the relay this server reaches each cluster's Prometheus
// + K8s API through) — all supplied by the cost-server pod's shared `nudgebee`
// secret. The two nudgebee-mode constants below are defaulted here but left
// overridable by env.
func Init() error {
	initOnce.Do(func() {
		for _, kv := range [][2]string{
			{"CLOUD_COST_PROVIDER", "nudgebee"},
			{"PROM_CLUSTER_ID_LABEL", "cluster_id"},
		} {
			// Default only when the env doesn't already set it (ops override wins).
			if os.Getenv(kv[0]) != "" {
				continue
			}
			if err := os.Setenv(kv[0], kv[1]); err != nil {
				initErr = fmt.Errorf("opencostengine: setenv %s: %w", kv[0], err)
				return
			}
		}
		// The shim address is a per-process constant, so this belongs here rather
		// than in buildAccess: os.Setenv writes process-global state, and builds
		// for different clusters run concurrently.
		if err := os.Setenv(promenv.PrometheusServerEndpointEnvVar, "http://"+GetPrometheusShimAddr()); err != nil {
			initErr = fmt.Errorf("opencostengine: setenv %s: %w", promenv.PrometheusServerEndpointEnvVar, err)
			return
		}
		db, err := NewDB(GetNudgebeeDbConnectionString())
		if err != nil {
			initErr = fmt.Errorf("opencostengine: db: %w", err)
			return
		}
		sharedDB = db
	})
	return initErr
}

// AllocationHandler serves GET /allocation/compute for a single cluster, selected
// by the X-Scope-OrgID header (= cloud_accounts.id). The response is the native
// {code,data} envelope. The spend sync's request (window/step/aggregate only) is
// served by serveAllocationStreaming; anything else by upstream's
// ComputeAllocationHandler.
func AllocationHandler(w http.ResponseWriter, r *http.Request) {
	if err := Init(); err != nil {
		http.Error(w, fmt.Sprintf("init: %v", err), http.StatusInternalServerError)
		return
	}
	orgID := r.Header.Get("X-Scope-OrgID")
	if orgID == "" {
		http.Error(w, "missing X-Scope-OrgID header", http.StatusBadRequest)
		return
	}
	access, err := getOrCreateAccess(orgID)
	if err != nil {
		http.Error(w, fmt.Sprintf("cluster %s: %v", orgID, err), http.StatusInternalServerError)
		return
	}
	defer releaseAccess(orgID)
	if serveAllocationStreaming(access, w, r) {
		return
	}
	access.ComputeAllocationHandler(w, r, httprouter.Params{})
}

// getOrCreateAccess builds (and caches) the per-cluster upstream cost engine.
// Mirrors the fork's multitenant getOrCreateAccess, except the data source is our
// kube-state-metrics-backed wrapper. clusterID == cloud_accounts.id.
//
// The caller MUST call releaseAccess(clusterID) when it is done: the returned
// engine is held against eviction until it does.
func getOrCreateAccess(clusterID string) (*costmodel.Accesses, error) {
	if clusterID == "" {
		return nil, fmt.Errorf("clusterID cannot be empty")
	}
	if access, ok := acquireAccess(clusterID); ok {
		return access, nil
	}
	_, err, _ := accessBuilds.Do(clusterID, func() (any, error) {
		// A build can finish between the miss above and this call. Building again
		// would overwrite that engine and strand its refresh loop.
		if accessCached(clusterID) {
			return nil, nil
		}
		access, err := buildAccess(clusterID)
		if err != nil {
			return nil, err
		}
		accessMu.Lock()
		defer accessMu.Unlock()
		accesses[clusterID] = &accessEntry{access: access, lastUsed: time.Now()}
		return nil, nil
	})
	if err != nil {
		return nil, err
	}
	// Every caller takes its own hold, including the one that ran the build.
	access, ok := acquireAccess(clusterID)
	if !ok {
		return nil, fmt.Errorf("cluster %s: engine released before it could be used", clusterID)
	}
	return access, nil
}

// acquireAccess holds a cached engine against eviction. It takes the write lock
// because a hit bumps inFlight.
func acquireAccess(clusterID string) (*costmodel.Accesses, bool) {
	accessMu.Lock()
	defer accessMu.Unlock()
	entry, ok := accesses[clusterID]
	if !ok {
		return nil, false
	}
	entry.inFlight++
	entry.lastUsed = time.Now()
	return entry.access, true
}

func accessCached(clusterID string) bool {
	accessMu.RLock()
	defer accessMu.RUnlock()
	_, ok := accesses[clusterID]
	return ok
}

// buildAccess constructs a cluster's engine. It makes network calls, so it must
// not run under accessMu.
func buildAccess(clusterID string) (*costmodel.Accesses, error) {
	clusterInfoProvider := NewNudgebeeClusterInfoProvider(sharedDB, clusterID)
	clusterCache, err := NewNudgebeeClusterCache(sharedDB, clusterID, GetNudgebeeRelayEndpoint(), GetNudgebeeRelayAuthToken())
	if err != nil {
		return nil, fmt.Errorf("cluster cache: %w", err)
	}
	confManager := occonfig.NewConfigFileManager(nil)

	// OpenCost always talks to the in-process shim, which owns the difference
	// between the two relay facades and their two auth schemes (see promshim.go).
	// By default it proxies straight through to each cluster's Prometheus; with
	// observability-backed metrics enabled it answers queries from
	// services-server instead. The matching env var is set once in Init, which is
	// what NewOpenCostPrometheusConfigFromEnv reads.
	promEndpoint := "http://" + GetPrometheusShimAddr()
	prometheusConfig, err := prom.NewOpenCostPrometheusConfigFromEnv()
	if err != nil {
		return nil, fmt.Errorf("prometheus config: %w", err)
	}
	prometheusConfig.ServerEndpoint = promEndpoint
	prometheusConfig.ClientConfig.HeaderXScopeOrgId = clusterID
	prometheusConfig.ClientConfig.Auth.BearerToken = GetNudgebeeRelayAuthToken()
	// Reset cluster filter; set from the agent's reported prometheus labels if any.
	prometheusConfig.ClusterID = ""
	prometheusConfig.ClusterFilter = ""
	applyClusterLabel(clusterID, prometheusConfig)

	if err := checkPrometheus(prometheusConfig); err != nil {
		return nil, fmt.Errorf("prometheus data source: %w", err)
	}
	dataSource, err := prom.NewPrometheusDataSource(clusterInfoProvider, prometheusConfig)
	if err != nil {
		return nil, fmt.Errorf("prometheus data source: %w", err)
	}
	cloudProvider, err := NewNudgebeeProvider(sharedDB, clusterID)
	if err != nil {
		return nil, fmt.Errorf("provider: %w", err)
	}
	if err := cloudProvider.DownloadPricingData(); err != nil {
		// Non-fatal: matches the fork (pricing falls back to defaults).
		log.Warnf("opencostengine: pricing load failed for cluster %s, default prices apply where pricing is missing: %s", clusterID, err)
	}
	pricer := newInstancePricer(sharedDB, clusterID, cloudProvider, clusterCache.GetAllStorageClasses)
	nbDS := newNudgebeeDataSource(dataSource, pricer)

	clusterMap := dataSource.ClusterMap()
	// opencost 1.120 added clusterUID as the first parameter; our clusterID
	// (cloud_accounts.id) is the per-cluster identifier used everywhere here.
	costModel := costmodel.NewCostModel(clusterID, nbDS, cloudProvider, clusterCache, clusterMap, dataSource.BatchDuration())
	metricsEmitter := costmodel.NewCostModelMetricsEmitter(clusterCache, cloudProvider, clusterInfoProvider, costModel)
	settingsCache := gocache.New(gocache.NoExpiration, gocache.NoExpiration)

	a := &costmodel.Accesses{
		DataSource:          nbDS,
		ClusterCache:        clusterCache,
		ClusterMap:          clusterMap,
		CloudProvider:       cloudProvider,
		ConfigFileManager:   confManager,
		ClusterInfoProvider: clusterInfoProvider,
		Model:               costModel,
		MetricsEmitter:      metricsEmitter,
		SettingsCache:       settingsCache,
	}
	// Deliberately NOT calling a.InitializeSettingsPubSub().
	//
	// It starts two goroutines per cluster with no way to stop them, and the
	// first spins on a 500ms sleep calling customPricingHasChanged() /
	// discountHasChanged() forever. Both go through CloudProvider.GetConfig(),
	// which for NudgebeeProvider returns provider.DefaultPricing() — a
	// constant. The change it polls twice a second for cannot happen.
	//
	// It is also what made this map impossible to bound: those goroutines close
	// over `a`, so evicting the map entry would free nothing while they ran.
	// Nothing here subscribes (SubscribeToCustomPricingChanges has no callers),
	// settingsSubscribers is touched nowhere outside upstream's settings.go, and
	// ComputeAllocationHandler does not read it — so skipping this leaves the
	// nil map untouched rather than written to.

	return a, nil
}

// applyClusterLabel reads the agent's reported prometheusAdditionalLabels from
// connection_status and, if present, sets the cluster label + filter so the
// allocation queries are scoped to the right cluster's series.
func applyClusterLabel(clusterID string, cfg *prom.OpenCostPrometheusConfig) {
	if clusterID == "" {
		return
	}
	rows, err := sharedDB.Connection().Query("select connection_status::text from agent a where a.cloud_account_id = $1", clusterID)
	if err != nil {
		return
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var status string
		if err := rows.Scan(&status); err != nil {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(status), &m); err != nil {
			continue
		}
		labels, ok := m["prometheusAdditionalLabels"].(map[string]any)
		if !ok {
			continue
		}
		// Map iteration is randomized; sort keys so a cluster reporting multiple
		// additional labels yields a deterministic ClusterLabel/ClusterID pick.
		keys := make([]string, 0, len(labels))
		for k := range labels {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if s, ok := labels[k].(string); ok {
				cfg.ClusterLabel = k
				cfg.ClusterID = s
				break
			}
		}
	}
	// Fail open on a row-iteration error: leave the cluster filter unset rather
	// than apply a half-read label set. (Also satisfies rowserrcheck.)
	if err := rows.Err(); err != nil {
		return
	}
	if cfg.ClusterID == "" {
		cfg.ClusterFilter = ""
	} else {
		cfg.ClusterFilter = fmt.Sprintf("%s=\"%s\"", cfg.ClusterLabel, cfg.ClusterID)
	}
}

func truncate(b []byte, n int) string {
	runes := []rune(string(b))
	if len(runes) <= n {
		return string(runes)
	}
	return string(runes[:n]) + "…"
}

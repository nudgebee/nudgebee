package flow_sources

import (
	"context"
	"sort"
	"sync"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/knowledge_graph/core"
)

// The shared engine behind the Azure data-plane caller sources (#43473). Each
// service registers its own flow source (stable edge `source`, own Coverage
// checkbox, own priority and near-miss identity) and a target here; the engine
// owns what they share:
//
//   - the schedule: one query per resource per interval, persisted in
//     knowledge_graph_flow_source_claims, with backoff 1 h → 24 h on failure;
//   - one wall-clock budget and resource cap per build, split across the
//     data-plane sources running in that build by how many resources each has
//     due, so run order doesn't decide who gets time. Every participating source
//     may run at least one query (the floor); its time is charged to the budget,
//     so a build overruns by at most (sources − 1) × one query timeout (30 s);
//   - fairness at the unit that fails: three consecutive failures for one cloud
//     account stop that account for the rest of the build, across sources, and
//     back it off on its own row.
//
// Within a source, never-queried resources go first, then the oldest due.

const (
	dataPlaneBuildKey          = "azure-dataplane"
	defaultDataPlaneBudget     = 5 * time.Minute
	defaultDataPlaneMaxPerRun  = 200
	accountFailuresBeforeStop  = 3
	defaultDataPlaneRunPerHour = 45 * time.Minute // under the hourly build cadence
)

// dataPlaneResource is one queryable resource of a target.
type dataPlaneResource struct {
	ID        string // lowercased ARM id: the claim key and the query scope
	AccountID string // nudgebee cloud account
}

// dataPlaneTargets maps a flow-source name to how it lists its resources, so the
// first data-plane source of a build can count every participating source's due
// work before any query runs.
var (
	dataPlaneTargetsMu sync.RWMutex
	dataPlaneTargets   = map[string]func(req *core.FlowSourceBuildRequest) []dataPlaneResource{}
)

func registerDataPlaneTarget(source string, resources func(req *core.FlowSourceBuildRequest) []dataPlaneResource) {
	dataPlaneTargetsMu.Lock()
	defer dataPlaneTargetsMu.Unlock()
	dataPlaneTargets[source] = resources
}

// dataPlaneBuild is the per-build state shared by the data-plane sources,
// stored on the build's core.FlowBuildState.
type dataPlaneBuild struct {
	mu             sync.Mutex
	ready          bool
	shares         map[string]time.Duration
	caps           map[string]int
	pool           time.Duration
	stoppedAccount map[string]bool
}

func dataPlaneBuildFor(req *core.FlowSourceBuildRequest) *dataPlaneBuild {
	newBuild := func() any {
		return &dataPlaneBuild{shares: map[string]time.Duration{}, caps: map[string]int{}, stoppedAccount: map[string]bool{}}
	}
	if req.Build == nil { // invoked outside buildFlowRelationships
		return newBuild().(*dataPlaneBuild)
	}
	return req.Build.Shared(dataPlaneBuildKey, newBuild).(*dataPlaneBuild)
}

// dataPlaneEngine runs one target's share of a build.
type dataPlaneEngine struct {
	store    claimStore
	now      func() time.Time
	budget   time.Duration
	maxPer   int
	interval time.Duration
}

func newDataPlaneEngine(store claimStore, now func() time.Time) *dataPlaneEngine {
	budget := defaultDataPlaneBudget
	if s := config.Config.KGAzureDataplaneBudgetSeconds; s > 0 {
		budget = time.Duration(s) * time.Second
	}
	maxPer := defaultDataPlaneMaxPerRun
	if m := config.Config.KGAzureDataplaneMaxResourcesPerBuild; m > 0 {
		maxPer = m
	}
	return &dataPlaneEngine{store: store, now: now, budget: budget, maxPer: maxPer, interval: defaultDataPlaneRunPerHour}
}

// dataPlaneRunStats is what one target's run logs.
type dataPlaneRunStats struct {
	Resources        int
	Due              int
	Queried          int
	Failed           int
	SkippedBudget    int
	SkippedCap       int
	SkippedAccount   int
	ClaimedElsewhere int
	WriteErrors      int // outcome writes that failed after a query ran
	Allowance        time.Duration
	AccountsStopped  []string
}

// isDue reports whether a resource may run now, given its own row and its
// account's backoff row.
func isDue(rows map[string]claimRow, r dataPlaneResource, now time.Time) bool {
	if acct, ok := rows[accountClaimPrefix+r.AccountID]; ok && acct.NextRunAt.After(now) {
		return false
	}
	row, ok := rows[r.ID]
	return !ok || !row.NextRunAt.After(now)
}

// prepare splits the build's budget and cap over the participating data-plane
// sources by due count, once per build.
func (e *dataPlaneEngine) prepare(ctx context.Context, b *dataPlaneBuild, req *core.FlowSourceBuildRequest, self string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ready {
		return nil
	}
	dataPlaneTargetsMu.RLock()
	defer dataPlaneTargetsMu.RUnlock()
	now := e.now()
	due := map[string]int{}
	total := 0
	for source, list := range dataPlaneTargets {
		if source != self && (req.Build == nil || !req.Build.Participating[source]) {
			continue
		}
		rows, err := e.store.Load(ctx, req.TenantID, source)
		if err != nil {
			return err
		}
		n := 0
		for _, r := range list(req) {
			if isDue(rows, r, now) {
				n++
			}
		}
		due[source] = n
		total += n
	}
	for source, n := range due {
		if total == 0 {
			continue
		}
		b.shares[source] = time.Duration(int64(e.budget) * int64(n) / int64(total))
		b.caps[source] = e.maxPer * n / total
	}
	b.ready = true
	return nil
}

// run executes one target: every due resource in order, within the target's
// share (plus whatever earlier targets left unused), calling query for each.
func (e *dataPlaneEngine) run(ctx context.Context, req *core.FlowSourceBuildRequest, source string, resources []dataPlaneResource,
	query func(r dataPlaneResource) error) (dataPlaneRunStats, error) {
	stats := dataPlaneRunStats{Resources: len(resources)}
	b := dataPlaneBuildFor(req)
	if err := e.prepare(ctx, b, req, source); err != nil {
		return stats, err
	}
	rows, err := e.store.Load(ctx, req.TenantID, source)
	if err != nil {
		return stats, err
	}

	now := e.now()
	var ordered []dataPlaneResource
	for _, r := range resources {
		if isDue(rows, r, now) {
			ordered = append(ordered, r)
		}
	}
	sort.SliceStable(ordered, func(i, j int) bool {
		ri, iok := rows[ordered[i].ID]
		rj, jok := rows[ordered[j].ID]
		if iok != jok {
			return !iok // never queried first
		}
		return ri.NextRunAt.Before(rj.NextRunAt)
	})
	stats.Due = len(ordered)

	b.mu.Lock()
	allowance := b.shares[source] + b.pool
	b.pool = 0
	maxQueries := b.caps[source]
	b.mu.Unlock()
	stats.Allowance = allowance

	start := e.now()
	consecutive := map[string]int{}
	for i, r := range ordered {
		if stats.Queried > 0 { // the first query is the floor: always allowed
			if e.now().Sub(start) >= allowance {
				stats.SkippedBudget = len(ordered) - i
				break
			}
			if stats.Queried >= maxQueries {
				stats.SkippedCap = len(ordered) - i
				break
			}
		}
		b.mu.Lock()
		stopped := b.stoppedAccount[r.AccountID]
		b.mu.Unlock()
		if stopped {
			stats.SkippedAccount++
			continue
		}
		at := e.now()
		ok, err := e.store.Claim(ctx, req.TenantID, source, r.ID, at, at.Add(e.interval))
		if err != nil {
			return stats, err
		}
		if !ok {
			stats.ClaimedElsewhere++
			continue
		}
		stats.Queried++
		// From here on a write failure is recorded, not fatal: the query already
		// ran, and its edges are worth keeping. The claim already pushed the
		// resource's next run out, so nothing re-queries it in a loop.
		if qerr := query(r); qerr != nil {
			stats.Failed++
			if _, err := e.store.Fail(ctx, req.TenantID, source, r.ID, e.now()); err != nil {
				stats.WriteErrors++
			}
			consecutive[r.AccountID]++
			if consecutive[r.AccountID] >= accountFailuresBeforeStop {
				if _, err := e.store.Fail(ctx, req.TenantID, source, accountClaimPrefix+r.AccountID, e.now()); err != nil {
					stats.WriteErrors++
				}
				b.mu.Lock()
				b.stoppedAccount[r.AccountID] = true
				b.mu.Unlock()
				stats.AccountsStopped = append(stats.AccountsStopped, r.AccountID)
			}
			continue
		}
		consecutive[r.AccountID] = 0
		done := e.now()
		if err := e.store.Succeed(ctx, req.TenantID, source, r.ID, done, done.Add(e.interval)); err != nil {
			stats.WriteErrors++
		}
		if acct, ok := rows[accountClaimPrefix+r.AccountID]; ok && acct.Failures > 0 {
			// One success clears the account's backoff.
			if err := e.store.Succeed(ctx, req.TenantID, source, accountClaimPrefix+r.AccountID, done, done); err != nil {
				stats.WriteErrors++
			}
			delete(rows, accountClaimPrefix+r.AccountID)
		}
	}

	if left := allowance - e.now().Sub(start); left > 0 {
		b.mu.Lock()
		b.pool += left
		b.mu.Unlock()
	}
	return stats, nil
}

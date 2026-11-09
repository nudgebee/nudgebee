package anomoly

import (
	"math/rand"
	"nudgebee/services/application"
	"sort"
	"strings"
	"time"
)

// isAppEligibleForAnomaly reports whether the ML path would run for app at
// all. It is applied before the per-tenant share is worked out, so apps that
// would be skipped anyway don't use up a tenant's share.
func isAppEligibleForAnomaly(app application.Application) bool {
	if !strings.EqualFold(app.K8sKind, "Deployment") && !strings.EqualFold(app.K8sKind, "StatefulSet") {
		return false
	}
	return app.ReadyPods != nil && *app.ReadyPods > 0
}

// tenantShares splits budget across tenants by max-min fairness: a tenant
// that needs less than an equal share gets all of it, and what it leaves is
// shared out among the rest. budget <= 0 means no cap, so every tenant gets
// its full demand.
func tenantShares(demand map[string]int, budget int) map[string]int {
	shares := make(map[string]int, len(demand))
	if budget <= 0 {
		for t, d := range demand {
			shares[t] = d
		}
		return shares
	}

	tenants := make([]string, 0, len(demand))
	for t := range demand {
		tenants = append(tenants, t)
	}
	// Smallest demand first; tenant id breaks ties so the split is the same
	// on every run.
	sort.Slice(tenants, func(i, j int) bool {
		if demand[tenants[i]] != demand[tenants[j]] {
			return demand[tenants[i]] < demand[tenants[j]]
		}
		return tenants[i] < tenants[j]
	})

	remaining := budget
	for i, t := range tenants {
		left := len(tenants) - i
		equal := remaining / left
		if demand[t] <= equal {
			shares[t] = demand[t]
			remaining -= demand[t]
			continue
		}
		// Every tenant from here on wants more than an equal share (demand is
		// ascending), so split what's left evenly, the remainder going to the
		// first few.
		extra := remaining % left
		for j, rest := range tenants[i:] {
			shares[rest] = equal
			if j < extra {
				shares[rest]++
			}
		}
		break
	}
	return shares
}

// rotatingWindow picks share items from a tenant's work, starting at an
// offset that moves by share each run. While the tenant's work and share stay
// the same, every item is checked once every ceil(len/share) runs. When either
// changes (apps come and go, or another tenant's demand moves the share), the
// offset jumps and that bound no longer holds: an item is then picked about
// share/len of the time, with no hard limit on the gap. items is sorted in
// place into a stable order first, so the window means the same thing from
// one run to the next.
func rotatingWindow(items []processingWorkItem, share int, run int64) []processingWorkItem {
	n := len(items)
	if share >= n {
		return items
	}
	if share <= 0 {
		return nil
	}
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.AccountID != b.AccountID {
			return a.AccountID < b.AccountID
		}
		if a.Application.K8sNamespace != b.Application.K8sNamespace {
			return a.Application.K8sNamespace < b.Application.K8sNamespace
		}
		if a.Application.Name != b.Application.Name {
			return a.Application.Name < b.Application.Name
		}
		return a.AnomalyConfig.AnomalyType < b.AnomalyConfig.AnomalyType
	})
	start := int((run % int64(n)) * int64(share) % int64(n))
	if start < 0 { // Go's % keeps the sign of run
		start += n
	}
	out := make([]processingWorkItem, 0, share)
	for i := 0; i < share; i++ {
		out = append(out, items[(start+i)%n])
	}
	return out
}

// tenantRunStats is what one run did for one tenant, for the run's log.
type tenantRunStats struct {
	TenantID string
	Eligible int
	Enqueued int
	Deferred int
}

// fairShareWorkItems caps each tenant's share of the run's budget, rotating
// the rest into later runs, and interleaves tenants so that if the queue
// doesn't drain in time, the work that expires is spread across tenants
// instead of falling on whoever happened to be enqueued last.
func fairShareWorkItems(items []processingWorkItem, budget int, run int64, randomizer *rand.Rand) ([]processingWorkItem, []tenantRunStats) {
	byTenant := make(map[string][]processingWorkItem)
	var tenantOrder []string
	for _, item := range items {
		if _, ok := byTenant[item.TenantID]; !ok {
			tenantOrder = append(tenantOrder, item.TenantID)
		}
		byTenant[item.TenantID] = append(byTenant[item.TenantID], item)
	}

	demand := make(map[string]int, len(byTenant))
	for t, ti := range byTenant {
		demand[t] = len(ti)
	}
	shares := tenantShares(demand, budget)

	stats := make([]tenantRunStats, 0, len(tenantOrder))
	selected := make([][]processingWorkItem, 0, len(tenantOrder))
	total := 0
	sort.Strings(tenantOrder)
	for _, t := range tenantOrder {
		picked := rotatingWindow(byTenant[t], shares[t], run)
		randomizer.Shuffle(len(picked), func(i, j int) { picked[i], picked[j] = picked[j], picked[i] })
		selected = append(selected, picked)
		total += len(picked)
		stats = append(stats, tenantRunStats{TenantID: t, Eligible: demand[t], Enqueued: len(picked), Deferred: demand[t] - len(picked)})
	}

	// Random tenant order each run, so no tenant is always at the back.
	randomizer.Shuffle(len(selected), func(i, j int) { selected[i], selected[j] = selected[j], selected[i] })
	out := make([]processingWorkItem, 0, total)
	for round := 0; len(out) < total; round++ {
		for _, picked := range selected {
			if round < len(picked) {
				out = append(out, picked[round])
			}
		}
	}
	return out, stats
}

// isExpired reports whether a queued check is past its deadline. Messages
// without one (published before the field existed) never expire here; the
// broker TTL still bounds them.
func isExpired(msg AnomalyProcessingMessage, now time.Time) bool {
	return !msg.Deadline.IsZero() && now.After(msg.Deadline)
}

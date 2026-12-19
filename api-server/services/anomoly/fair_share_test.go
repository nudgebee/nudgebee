package anomoly

import (
	"fmt"
	"math/rand"
	"nudgebee/services/application"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func makeItems(tenant string, apps int) []processingWorkItem {
	types := []AnomalyType{MetricAnomolyTypeCPU, MetricAnomolyTypeMemory}
	var items []processingWorkItem
	for a := 0; a < apps; a++ {
		for _, ty := range types {
			items = append(items, processingWorkItem{
				TenantID:      tenant,
				AccountID:     tenant + "-acct",
				Application:   application.Application{Name: fmt.Sprintf("app-%03d", a), K8sNamespace: "ns"},
				AnomalyConfig: AnomalyTemplate{AnomalyType: ty},
			})
		}
	}
	return items
}

func itemKey(it processingWorkItem) string {
	return it.TenantID + "|" + it.Application.Name + "|" + string(it.AnomalyConfig.AnomalyType)
}

func TestTenantShares(t *testing.T) {
	t.Run("no cap gives full demand", func(t *testing.T) {
		got := tenantShares(map[string]int{"a": 10, "b": 5000}, 0)
		assert.Equal(t, map[string]int{"a": 10, "b": 5000}, got)
	})
	t.Run("under budget gives full demand", func(t *testing.T) {
		got := tenantShares(map[string]int{"a": 10, "b": 20}, 100)
		assert.Equal(t, map[string]int{"a": 10, "b": 20}, got)
	})
	t.Run("small tenants keep everything, large ones split the rest", func(t *testing.T) {
		got := tenantShares(map[string]int{"small": 10, "big1": 5000, "big2": 3000}, 1000)
		assert.Equal(t, 10, got["small"])
		assert.Equal(t, 495, got["big1"])
		assert.Equal(t, 495, got["big2"])
	})
	t.Run("remainder is handed out and the budget is used exactly", func(t *testing.T) {
		got := tenantShares(map[string]int{"a": 100, "b": 100, "c": 100}, 100)
		assert.Equal(t, 100, got["a"]+got["b"]+got["c"])
		for _, v := range got {
			assert.InDelta(t, 33, v, 1)
		}
	})
}

func TestRotatingWindowCoversEveryItem(t *testing.T) {
	items := makeItems("t", 37) // 74 items, share 10 -> 8 runs
	share := 10
	seen := map[string]bool{}
	runs := (len(items) + share - 1) / share
	for run := int64(1000); run < 1000+int64(runs); run++ {
		picked := rotatingWindow(append([]processingWorkItem(nil), items...), share, run)
		assert.Len(t, picked, share)
		for _, it := range picked {
			seen[itemKey(it)] = true
		}
	}
	assert.Len(t, seen, len(items), "every item should be checked within ceil(n/share) runs")
}

func TestRotatingWindowNegativeRun(t *testing.T) {
	items := makeItems("t", 5)
	assert.Len(t, rotatingWindow(items, 3, -7), 3)
}

func TestRotatingWindowIndependentOfInputOrder(t *testing.T) {
	items := makeItems("t", 20)
	shuffled := append([]processingWorkItem(nil), items...)
	rand.New(rand.NewSource(1)).Shuffle(len(shuffled), func(i, j int) { shuffled[i], shuffled[j] = shuffled[j], shuffled[i] })

	a := rotatingWindow(append([]processingWorkItem(nil), items...), 7, 42)
	b := rotatingWindow(shuffled, 7, 42)
	assert.Equal(t, a, b)
}

func TestFairShareWorkItems(t *testing.T) {
	var items []processingWorkItem
	items = append(items, makeItems("big", 1000)...) // 2000 items
	items = append(items, makeItems("small", 5)...)  // 10 items
	items = append(items, makeItems("mid", 100)...)  // 200 items

	out, stats := fairShareWorkItems(items, 300, 7, rand.New(rand.NewSource(1)))
	assert.Len(t, out, 300)

	byTenant := map[string]tenantRunStats{}
	for _, s := range stats {
		byTenant[s.TenantID] = s
	}
	assert.Equal(t, tenantRunStats{TenantID: "small", Eligible: 10, Enqueued: 10, Deferred: 0}, byTenant["small"])
	assert.Equal(t, 145, byTenant["mid"].Enqueued)
	assert.Equal(t, 145, byTenant["big"].Enqueued)
	assert.Equal(t, 1855, byTenant["big"].Deferred)

	// Interleaved: the small tenant's work is all in the first rounds, not
	// left behind the big tenant's.
	lastSmall := -1
	for i, it := range out {
		if it.TenantID == "small" {
			lastSmall = i
		}
	}
	assert.Less(t, lastSmall, 3*10, "small tenant's 10 items should be in the first 10 rounds")

	// No two adjacent items from the same tenant while all three still have work.
	for i := 1; i < 30; i++ {
		assert.NotEqual(t, out[i-1].TenantID, out[i].TenantID, "position %d", i)
	}
}

func TestFairShareNoCapKeepsEverything(t *testing.T) {
	items := append(makeItems("a", 50), makeItems("b", 3)...)
	out, _ := fairShareWorkItems(items, 0, 1, rand.New(rand.NewSource(1)))
	assert.Len(t, out, len(items))
}

func TestIsAppEligibleForAnomaly(t *testing.T) {
	one, zero := 1, 0
	assert.True(t, isAppEligibleForAnomaly(application.Application{K8sKind: "Deployment", ReadyPods: &one}))
	assert.True(t, isAppEligibleForAnomaly(application.Application{K8sKind: "statefulset", ReadyPods: &one}))
	assert.False(t, isAppEligibleForAnomaly(application.Application{K8sKind: "DaemonSet", ReadyPods: &one}))
	assert.False(t, isAppEligibleForAnomaly(application.Application{K8sKind: "Deployment", ReadyPods: &zero}))
	assert.False(t, isAppEligibleForAnomaly(application.Application{K8sKind: "Deployment"}))
}

func TestIsExpired(t *testing.T) {
	now := time.Now()
	assert.False(t, isExpired(AnomalyProcessingMessage{}, now), "messages without a deadline are processed")
	assert.False(t, isExpired(AnomalyProcessingMessage{Deadline: now.Add(time.Minute)}, now))
	assert.True(t, isExpired(AnomalyProcessingMessage{Deadline: now.Add(-time.Minute)}, now))
}

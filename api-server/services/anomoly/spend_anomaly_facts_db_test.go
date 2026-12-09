package anomoly

import (
	"fmt"
	"testing"
	"time"

	"nudgebee/services/internal/database"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func factsFor(t *testing.T, f *spendFixture, anomalyType AnomalyType, name string, start time.Time, normal float64) *spendFacts {
	t.Helper()
	dbms, err := database.GetDatabaseManager(database.Metastore)
	require.NoError(t, err)
	target := f.target
	cfg := spendAnomalyConfig{BaselineDays: 30, TargetDate: &target, CurrencySymbol: "₹"}
	return buildSpendFacts(dbms, &Anomaly{
		Id: "a1", AnomalyType: anomalyType, Name: name,
		OldValue: map[string]any{"start_date": start.Format("2006-01-02"), "frozen_mean": normal},
	}, f.account, cfg)
}

// The dev Networking case: about 240 a day, then one resource takes the
// service to thousands a day from a Monday, lower at weekends, for weeks.
func TestSpendFacts_StepChangeCarriedByOneResource_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	f.target = time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)
	start := time.Date(2026, 9, 14, 0, 0, 0, 0, time.UTC) // a Monday
	hot := f.resource("Networking", "edge-egress", time.Date(2026, 6, 2, 0, 0, 0, 0, time.UTC))
	quiet := f.resource("Networking", "nat-gateway", time.Date(2026, 3, 16, 0, 0, 0, 0, time.UTC))
	for d := start.AddDate(0, 0, -30); !d.After(f.target); d = d.AddDate(0, 0, 1) {
		back := int(f.target.Sub(d).Hours() / 24)
		f.spend(quiet, back, 25)
		amount := 215.0
		if !d.Before(start) {
			amount = 7000
			if d.Weekday() == time.Saturday || d.Weekday() == time.Sunday {
				amount = 3800
			}
		}
		f.spend(hot, back, amount)
	}

	facts := factsFor(t, f, MetricAnomolyTypeCloudSpendService, "Networking", start, 240)

	require.NotNil(t, facts)
	assert.Equal(t, spendKindNewNormal, facts.Kind)
	assert.Equal(t, 44, facts.Days)
	assert.Equal(t, "resource", facts.ContributorKind)
	require.NotEmpty(t, facts.Contributors)
	top := facts.Contributors[0]
	assert.Equal(t, "edge-egress", top.Name)
	assert.InDelta(t, 215, top.BeforeDaily, 0.01)
	require.NotNil(t, top.Share)
	assert.InDelta(t, 1.0, *top.Share, 0.001, "the one resource carries the whole rise")
	assert.Equal(t, "2026-06-02", top.FirstSeen)
	assert.Greater(t, facts.ExtraSoFar, 200000.0)

	checks := map[string]spendCheck{}
	for _, c := range facts.Checks {
		checks[c.Check] = c
	}
	assert.Equal(t, "found", checks["weekly_pattern"].Status)
	assert.InDelta(t, 7025, checks["weekly_pattern"].WeekdayDaily, 0.01)
	assert.Equal(t, "ruled_out", checks["top_contributor_age"].Status, "the resource is not new")
	assert.NotContains(t, checks, "billing_gap")
}

// A billing gap just before the start makes the jump a data problem first.
func TestSpendFacts_GapBeforeTheStartIsADataProblem_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	start := f.target.AddDate(0, 0, -10)
	r := f.service("Compute Engine")
	for back := 0; back <= 45; back++ {
		day := f.target.AddDate(0, 0, -back)
		if day.After(start.AddDate(0, 0, -3)) && day.Before(start) {
			continue // two days missing from billing
		}
		amount := 100.0
		if !day.Before(start) {
			amount = 400
		}
		f.spend(r, back, amount)
	}

	facts := factsFor(t, f, MetricAnomolyTypeCloudSpendService, "Compute Engine", start, 100)

	require.NotNil(t, facts)
	assert.Equal(t, spendKindDataProblem, facts.Kind)
	assert.Equal(t, "billing_gap", facts.Checks[0].Check)
	assert.Len(t, facts.Checks[0].Dates, 2)
}

// A burst of resources first seen right after days with none at all reads as
// inventory catching up, not as a cause.
func TestSpendFacts_NewResourceBurstAfterAGapIsCatchUp_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	start := f.target.AddDate(0, 0, -5)
	r := f.service("Compute Engine")
	for back := 0; back <= 40; back++ {
		f.spend(r, back, 100)
	}
	for d := start.AddDate(0, 0, -31); d.Before(start.AddDate(0, 0, -3)); d = d.AddDate(0, 0, 1) {
		for i := 0; i < 10; i++ {
			f.resource("Compute Engine", "vm", d)
		}
	}
	for i := 0; i < 60; i++ { // nothing on start-2, then 60 on start-1
		f.resource("Compute Engine", "vm", start.AddDate(0, 0, -1))
	}

	facts := factsFor(t, f, MetricAnomolyTypeCloudSpendService, "Compute Engine", start, 100)

	require.NotNil(t, facts)
	var burst *spendCheck
	for i := range facts.Checks {
		if facts.Checks[i].Check == "new_resource_burst" {
			burst = &facts.Checks[i]
		}
	}
	require.NotNil(t, burst)
	assert.Equal(t, 60, burst.Count)
	assert.InDelta(t, 10, burst.Usual, 0.01)
	assert.True(t, burst.AfterGap)
	assert.Equal(t, "ruled_out", burst.Status)
}

// A resolved anomaly's end_date is the first normal day: its window must end
// the day before, or a three-day spike reads as four days and too early to tell.
func TestSpendFacts_ResolvedSpikeEndsTheDayBeforeItsEndDate_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	start := f.target.AddDate(0, 0, -4)
	r := f.service("Compute Engine")
	for back := 0; back <= 40; back++ {
		day := f.target.AddDate(0, 0, -back)
		amount := 100.0
		if !day.Before(start) && day.Before(start.AddDate(0, 0, 3)) {
			amount = 500
		}
		f.spend(r, back, amount)
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	require.NoError(t, err)
	target := f.target
	facts := buildSpendFacts(dbms, &Anomaly{
		Id: "a1", AnomalyType: MetricAnomolyTypeCloudSpendService, Name: "Compute Engine",
		OldValue: map[string]any{"start_date": start.Format("2006-01-02"), "frozen_mean": 100.0,
			"end_date": start.AddDate(0, 0, 3).Format("2006-01-02")},
	}, f.account, spendAnomalyConfig{BaselineDays: 30, TargetDate: &target})

	require.NotNil(t, facts)
	assert.Equal(t, spendKindSpike, facts.Kind)
	assert.Equal(t, 3, facts.Days)
	assert.InDelta(t, 500, facts.SinceDaily, 0.01)
	assert.InDelta(t, 1200, facts.ExtraSoFar, 0.01)
}

// Only the top contributors leave the database; the rest come back as one
// "others" row, and the shares of all of them add up to the whole rise.
func TestSpendFacts_TopContributorsAndOthersAddUp_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	start := f.target.AddDate(0, 0, -10)
	big := f.resource("Networking", "big", f.target.AddDate(0, 0, -100))
	var small []string
	for i := 0; i < 12; i++ {
		small = append(small, f.resource("Networking", fmt.Sprintf("small-%02d", i), f.target.AddDate(0, 0, -100)))
	}
	for back := 0; back <= 40; back++ {
		day := f.target.AddDate(0, 0, -back)
		after := !day.Before(start)
		f.spend(big, back, map[bool]float64{false: 100, true: 200}[after])
		for _, r := range small {
			f.spend(r, back, map[bool]float64{false: 10, true: 15}[after])
		}
	}

	facts := factsFor(t, f, MetricAnomolyTypeCloudSpendService, "Networking", start, 220)

	require.NotNil(t, facts)
	require.Len(t, facts.Contributors, spendBreakdownRows)
	assert.Equal(t, "big", facts.Contributors[0].Name)
	assert.Equal(t, 3, facts.OtherCount)
	require.NotNil(t, facts.Others)
	assert.InDelta(t, 15, facts.Others.SinceDaily-facts.Others.BeforeDaily, 0.01)
	total := *facts.Others.Share
	for _, c := range facts.Contributors {
		total += *c.Share
	}
	assert.InDelta(t, 1.0, total, 0.0001)
	assert.InDelta(t, 100.0/160, *facts.Contributors[0].Share, 0.0001)
}

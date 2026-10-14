package ratelimit

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func costLimit(model string, usd float64) Limit {
	return Limit{TenantID: "t", Model: model, Metric: MetricCost, Period: PeriodHour, Value: usd, Enabled: true}
}

func costEstimate(usd float64) func() Estimate {
	return func() Estimate { return Estimate{CostUSD: usd} }
}

func counter(t *testing.T, l *Limiter, lim Limit, at time.Time) int64 {
	t.Helper()
	v, err := l.store.Get(context.Background(), key(lim.TenantID, lim.UserID, lim.APIKeyID, lim.Model, lim.Metric, lim.Period, at))
	require.NoError(t, err)
	return v
}

// #40668: parallel requests each read "under the cap" and all passed. Holds stop the burst.
func TestReserve_BurstStopsOnceHoldsFillTheCap(t *testing.T) {
	lim := costLimit("", 1.0)
	l := New(NewMemStore(), fakeSource{[]Limit{lim}})
	now := time.Date(2026, 10, 14, 10, 0, 0, 0, time.UTC)
	fixedNow(l, now)
	s := Scope{TenantID: "t"}

	var passed int
	for range 10 {
		if _, ex := l.Reserve(context.Background(), s, costEstimate(0.30)); ex == nil {
			passed++
		}
	}
	assert.Equal(t, 4, passed, "3 × $0.30 held, the 4th holds the last $0.10, the rest are refused")
	assert.Equal(t, int64(1_000_000), counter(t, l, lim, now))
}

func TestReserve_EstimateOverTheCapStillRunsWhenNothingIsSpent(t *testing.T) {
	lim := costLimit("", 2.0)
	l := New(NewMemStore(), fakeSource{[]Limit{lim}})
	h, ex := l.Reserve(context.Background(), Scope{TenantID: "t"}, costEstimate(2.40))
	require.Nil(t, ex, "a request is never refused while budget remains")
	require.NotNil(t, h)
	assert.Equal(t, int64(2_000_000), counter(t, l, lim, l.now()), "holds only what is left")
}

func TestSettle_SwapsTheHoldForTheActualCost(t *testing.T) {
	lim := costLimit("", 1.0)
	l := New(NewMemStore(), fakeSource{[]Limit{lim}})
	s := Scope{TenantID: "t"}
	h, _ := l.Reserve(context.Background(), s, costEstimate(0.30))
	l.Settle(context.Background(), h, s, 50, 0.10)
	assert.Equal(t, int64(100_000), counter(t, l, lim, l.now()))

	h.Release() // already settled: must not refund again
	assert.Equal(t, int64(100_000), counter(t, l, lim, l.now()))
}

func TestRelease_RefundsAndSettleAfterwardCountsOnlyTheActual(t *testing.T) {
	lim := costLimit("", 1.0)
	l := New(NewMemStore(), fakeSource{[]Limit{lim}})
	s := Scope{TenantID: "t"}
	h, _ := l.Reserve(context.Background(), s, costEstimate(0.30))
	h.Release()
	assert.Zero(t, counter(t, l, lim, l.now()), "a request that never ran gives its hold back")

	l.Settle(context.Background(), h, s, 50, 0.10)
	assert.Equal(t, int64(100_000), counter(t, l, lim, l.now()), "a released hold counts as none")
}

func TestSettle_FailoverRefundsThePrimaryAndChargesTheFallback(t *testing.T) {
	primary, fallback := costLimit("anthropic/claude-opus-4-8", 5), costLimit("openai/gpt-5", 5)
	l := New(NewMemStore(), fakeSource{[]Limit{primary, fallback}})
	h, ex := l.Reserve(context.Background(), Scope{TenantID: "t", Provider: "anthropic", Model: "claude-opus-4-8"}, costEstimate(0.50))
	require.Nil(t, ex)

	l.Settle(context.Background(), h, Scope{TenantID: "t", Provider: "openai", Model: "gpt-5"}, 100, 0.20)
	assert.Zero(t, counter(t, l, primary, l.now()), "the model that failed served nothing")
	assert.Equal(t, int64(200_000), counter(t, l, fallback, l.now()))
}

func TestSettle_UsesTheWindowTheHoldWasTakenIn(t *testing.T) {
	lim := costLimit("", 1.0)
	l := New(NewMemStore(), fakeSource{[]Limit{lim}})
	before := time.Date(2026, 10, 14, 10, 59, 0, 0, time.UTC)
	fixedNow(l, before)
	s := Scope{TenantID: "t"}
	h, _ := l.Reserve(context.Background(), s, costEstimate(0.30))

	after := before.Add(2 * time.Minute) // the reply lands in the next hour
	fixedNow(l, after)
	l.Settle(context.Background(), h, s, 50, 0.10)
	assert.Equal(t, int64(100_000), counter(t, l, lim, before))
	assert.Zero(t, counter(t, l, lim, after), "no stray refund lands in the new window")
}

func TestReserve_RefusalRefundsHoldsAlreadyTaken(t *testing.T) {
	cost := costLimit("", 1.0)
	full := Limit{TenantID: "t", Metric: MetricRequests, Period: PeriodHour, Value: 0, Enabled: true}
	l := New(NewMemStore(), fakeSource{[]Limit{cost, full}})
	_, ex := l.Reserve(context.Background(), Scope{TenantID: "t"}, costEstimate(0.30))
	require.NotNil(t, ex)
	assert.Zero(t, counter(t, l, cost, l.now()))
}

func TestReserve_NilEstimateKeepsTheOldCheck(t *testing.T) {
	lim := costLimit("", 1.0)
	l := New(NewMemStore(), fakeSource{[]Limit{lim}})
	s := Scope{TenantID: "t"}
	h, ex := l.Reserve(context.Background(), s, nil)
	assert.Nil(t, ex)
	assert.Nil(t, h, "nothing is held")
	l.Reconcile(context.Background(), s, 10, 1.0)
	assert.NotNil(t, l.Check(context.Background(), s), "refused once at cap")
}

func TestMemStore_RefundNeverGoesBelowZero(t *testing.T) {
	s := NewMemStore()
	ctx := context.Background()
	require.NoError(t, s.Add(ctx, "k", 5, time.Hour))
	require.NoError(t, s.Add(ctx, "k", -9, time.Hour))
	v, _ := s.Get(ctx, "k")
	assert.Zero(t, v)
}

func TestHold_DuplicateLimitRowsRefundBothHolds(t *testing.T) {
	a, b := costLimit("", 10), costLimit("", 20) // same scope and window: one counter key
	l := New(NewMemStore(), fakeSource{[]Limit{a, b}})
	s := Scope{TenantID: "t"}
	h, ex := l.Reserve(context.Background(), s, costEstimate(1.0))
	require.Nil(t, ex)
	assert.Equal(t, int64(2_000_000), counter(t, l, a, l.now()))

	h.Release()
	assert.Zero(t, counter(t, l, a, l.now()), "both rows' holds are given back")

	h2, _ := l.Reserve(context.Background(), s, costEstimate(1.0))
	l.Settle(context.Background(), h2, s, 0, 0)
	assert.Zero(t, counter(t, l, a, l.now()), "settling to nothing used leaves nothing")
}

func TestSettle_WritesEvenWhenTheCallersContextIsCancelled(t *testing.T) {
	lim := costLimit("", 1.0)
	l := New(NewMemStore(), fakeSource{[]Limit{lim}})
	s := Scope{TenantID: "t"}
	h, _ := l.Reserve(context.Background(), s, costEstimate(0.30))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	l.Settle(ctx, h, s, 50, 0.10)
	assert.Equal(t, int64(100_000), counter(t, l, lim, l.now()))
}

// The held counter tells a refusal caused by in-flight holds from one caused by settled spend.
func TestReserve_RefusalMarksHoldsInFlight(t *testing.T) {
	lim := costLimit("", 1.0)
	l := New(NewMemStore(), fakeSource{[]Limit{lim}})
	s := Scope{TenantID: "t"}

	h, ex := l.Reserve(context.Background(), s, costEstimate(1.0))
	require.Nil(t, ex)
	_, ex = l.Reserve(context.Background(), s, costEstimate(0.10))
	require.NotNil(t, ex)
	assert.True(t, ex.Held, "cap is full only of holds")

	l.Settle(context.Background(), h, s, 0, 1.0)
	_, ex = l.Reserve(context.Background(), s, costEstimate(0.10))
	require.NotNil(t, ex)
	assert.False(t, ex.Held, "settled spend fills the cap")
	k := key(lim.TenantID, lim.UserID, lim.APIKeyID, lim.Model, lim.Metric, lim.Period, l.now())
	held, err := l.store.Get(context.Background(), HeldKey(k))
	require.NoError(t, err)
	assert.Zero(t, held, "settling drops the hold from the held counter")
}

package ratelimit

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// downStore is a counter store whose backend (Redis) is unreachable.
type downStore struct{ CounterStore }

var errDown = errors.New("redis: connection refused")

func (downStore) CheckAndIncr(context.Context, string, int64, int64, time.Duration) (bool, int64, error) {
	return false, 0, errDown
}
func (downStore) Reserve(context.Context, string, int64, int64, time.Duration) (int64, bool, error) {
	return 0, false, errDown
}

// #43905: a Redis outage used to switch every cap off. A cost cap now refuses instead.
func TestReserve_UnreachableCostCounterRefuses(t *testing.T) {
	l := New(downStore{NewMemStore()}, fakeSource{[]Limit{costLimit("", 1.0)}})
	hold, ex := l.Reserve(context.Background(), Scope{TenantID: "t"}, costEstimate(0.01))
	assert.Nil(t, hold)
	require.NotNil(t, ex)
	assert.True(t, ex.Unavailable)
	assert.Equal(t, MetricCost, ex.Metric)
}

func TestReserve_UnreachableCounterStillAllowsRequestsAndTokens(t *testing.T) {
	l := New(downStore{NewMemStore()}, fakeSource{[]Limit{
		{TenantID: "t", Metric: MetricRequests, Period: PeriodMinute, Value: 1, Enabled: true},
		{TenantID: "t", Metric: MetricTokens, Period: PeriodMinute, Value: 1, Enabled: true},
	}})
	_, ex := l.Reserve(context.Background(), Scope{TenantID: "t"}, func() Estimate { return Estimate{Tokens: 10} })
	assert.Nil(t, ex)
}

func TestReserve_CostFailOpenFlagKeepsTheOldBehaviour(t *testing.T) {
	l := New(downStore{NewMemStore()}, fakeSource{[]Limit{costLimit("", 1.0)}}).WithCostFailOpen(true)
	_, ex := l.Reserve(context.Background(), Scope{TenantID: "t"}, costEstimate(0.01))
	assert.Nil(t, ex)
}

// A refusal on the cost cap refunds what an earlier limit in the same request held.
func TestReserve_UnreachableCostRefundsEarlierHolds(t *testing.T) {
	mem := NewMemStore()
	tok := Limit{TenantID: "t", Metric: MetricTokens, Period: PeriodHour, Value: 100, Enabled: true}
	l := New(&costDownStore{CounterStore: mem}, fakeSource{[]Limit{tok, costLimit("", 1.0)}})
	now := time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	fixedNow(l, now)
	_, ex := l.Reserve(context.Background(), Scope{TenantID: "t"}, func() Estimate { return Estimate{Tokens: 40, CostUSD: 0.01} })
	require.NotNil(t, ex)
	assert.True(t, ex.Unavailable)
	assert.Zero(t, counter(t, l, tok, now), "token hold refunded")
}

// costDownStore fails only cost counters, so a token limit can hold first.
type costDownStore struct{ CounterStore }

func (s *costDownStore) Reserve(ctx context.Context, k string, want, capVal int64, ttl time.Duration) (int64, bool, error) {
	if strings.Contains(k, string(MetricCost)) {
		return 0, false, errDown
	}
	return s.CounterStore.Reserve(ctx, k, want, capVal, ttl)
}

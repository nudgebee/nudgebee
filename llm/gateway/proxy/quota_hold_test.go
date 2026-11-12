package proxy

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm-gateway/auth"
	"nudgebee/llm-gateway/config"
	"nudgebee/llm-gateway/metering"
	"nudgebee/llm-gateway/ratelimit"
)

func withQuotaHolds(t *testing.T) { setQuotaHolds(t, true) }

func setQuotaHolds(t *testing.T, on bool) {
	t.Helper()
	prev := config.Config.QuotaHolds
	config.Config.QuotaHolds = on
	t.Cleanup(func() { config.Config.QuotaHolds = prev })
}

func tokenCapLimiter(capTokens float64) *ratelimit.Limiter {
	return ratelimit.New(ratelimit.NewMemStore(), fakeLimitSource{[]ratelimit.Limit{
		{TenantID: "t", Metric: ratelimit.MetricTokens, Period: ratelimit.PeriodMinute, Value: capTokens, Enabled: true},
	}})
}

// 4000-byte body (~1000 prompt tokens) asking for up to 3000 reply tokens: 4000 held.
func heldRequest(id auth.Identity) *RequestContext {
	rc := newRateLimitTestContext(id, "claude-haiku-4-5")
	rc.Body = []byte(`{"max_tokens":3000,"pad":"` + strings.Repeat("x", 4000-28) + `"}`)
	return rc
}

func passes(t *testing.T, s ratelimitStage, rc *RequestContext) bool {
	t.Helper()
	stop, err := s.Handle(rc)
	require.NoError(t, err)
	return !stop
}

// #40668: parallel requests no longer all pass a nearly-spent cap.
func TestRatelimitStage_HoldsEachRequestsEstimate(t *testing.T) {
	withQuotaHolds(t)
	s := ratelimitStage{limiter: tokenCapLimiter(10000)}
	id := auth.Identity{TenantID: "t"}
	assert.True(t, passes(t, s, heldRequest(id))) // 4000 held
	assert.True(t, passes(t, s, heldRequest(id))) // 8000
	assert.True(t, passes(t, s, heldRequest(id))) // the last 2000
	assert.False(t, passes(t, s, heldRequest(id)), "cap fully held by requests in flight")
}

func TestRatelimitStage_HoldsOffKeepsTheOldCheck(t *testing.T) {
	setQuotaHolds(t, false)
	s := ratelimitStage{limiter: tokenCapLimiter(10000)}
	for range 5 {
		assert.True(t, passes(t, s, heldRequest(auth.Identity{TenantID: "t"})))
	}
}

func TestReleaseHold_RefundsARequestThatNeverMetered(t *testing.T) {
	withQuotaHolds(t)
	s := ratelimitStage{limiter: tokenCapLimiter(4000)}
	id := auth.Identity{TenantID: "t"}
	first := heldRequest(id)
	require.True(t, passes(t, s, first))
	require.False(t, passes(t, s, heldRequest(id)))

	first.releaseHold() // e.g. the filter stage refused it after ratelimit passed
	assert.True(t, passes(t, s, heldRequest(id)), "the refunded hold is free again")
}

func TestMeter_SettlesTheHoldToActualUse(t *testing.T) {
	withQuotaHolds(t)
	limiter := tokenCapLimiter(4020)
	s := ratelimitStage{limiter: limiter}
	id := auth.Identity{TenantID: "t"}
	rc := heldRequest(id)
	require.True(t, passes(t, s, rc)) // 4000 held of 4020

	h := &handler{sink: &metering.CapturingSink{}, limiter: limiter}
	rm := &reqMeta{provider: schemas.Anthropic, model: "claude-haiku-4-5", path: "/v1/messages", identity: id, quotaHold: rc.quotaHold}
	h.meter(context.Background(), rm, 200, nil,
		&schemas.BifrostPassthroughUsage{LLMUsage: &schemas.BifrostLLMUsage{PromptTokens: 15, CompletionTokens: 5, TotalTokens: 20}}, nil)
	assert.True(t, passes(t, s, heldRequest(id)), "only the 20 used tokens still count")

	rc.releaseHold() // the handler's defer: a no-op once settled
	assert.False(t, passes(t, s, heldRequest(id)), "settling twice must not refund the hold again")
}

func TestRequestedMaxTokens(t *testing.T) {
	cases := map[string]int{
		`{"max_tokens":300}`:                          300,
		`{"max_completion_tokens":200}`:               200,
		`{"max_output_tokens":100}`:                   100,
		`{"generationConfig":{"maxOutputTokens":50}}`: 50,
		`{"messages":[]}`:                             maxHeldOutputTokens,
		`not json`:                                    maxHeldOutputTokens,
	}
	for body, want := range cases {
		assert.Equal(t, want, requestedMaxTokens([]byte(body)), body)
	}
}

func TestQuotaEstimate_CapsTheReplyAndSkipsItForEmbeddings(t *testing.T) {
	rc := newRateLimitTestContext(auth.Identity{TenantID: "t"}, "m")
	rc.Body = []byte(`{"max_tokens":32000,"p":"` + strings.Repeat("x", 400-26) + `"}`)
	assert.Equal(t, int64(100+maxHeldOutputTokens), quotaEstimate(nil, rc, "m").Tokens)

	rc.Endpoint = auth.EndpointEmbeddings
	assert.Equal(t, int64(100), quotaEstimate(nil, rc, "m").Tokens)
}

// fakePricer prices per million tokens: input 3, output 15, cached input 0.30 (cached 0 = no rate).
type fakePricer struct{ cached float64 }

func (f fakePricer) CostUSD(_, _ string, in, out, cacheRead, _ int) float64 {
	return (float64(in)*3 + float64(out)*15 + float64(cacheRead)*f.cached) / 1_000_000
}

// Review on #41294: a 100k-token cached prompt held ~6x its real cost at the full input rate.
func TestEstimateCostUSD_PricesThePromptAtTheCachedRate(t *testing.T) {
	p := fakePricer{cached: 0.30}
	assert.InDelta(t, 0.03+0.06144, estimateCostUSD(p, "t", "m", 100_000, 4096, false), 1e-9)
	assert.InDelta(t, 0.30, estimateCostUSD(p, "t", "m", 100_000, 0, true), 1e-9, "embeddings: full rate")
	assert.InDelta(t, 0.30, estimateCostUSD(fakePricer{}, "t", "m", 100_000, 0, false), 1e-9, "no cached rate: full rate")
}

// Review on #41294: a refusal caused only by in-flight holds must not send the client away
// until the window resets.
func TestRatelimitStage_HoldCausedRefusalAsksForAShortRetry(t *testing.T) {
	withQuotaHolds(t)
	limiter := ratelimit.New(ratelimit.NewMemStore(), fakeLimitSource{[]ratelimit.Limit{
		{TenantID: "t", Metric: ratelimit.MetricTokens, Period: ratelimit.PeriodMonth, Value: 4000, Enabled: true},
	}})
	s := ratelimitStage{limiter: limiter}
	id := auth.Identity{TenantID: "t"}
	first := heldRequest(id)
	require.True(t, passes(t, s, first)) // holds all 4000

	held := heldRequest(id)
	require.False(t, passes(t, s, held))
	assert.True(t, held.QuotaHeld)
	assert.Equal(t, "5", held.Gin.Writer.Header().Get("Retry-After"))
	sink := &metering.CapturingSink{}
	h := &handler{sink: sink, limiter: limiter}
	h.recordRejectPipeline(held, 429, time.Now())
	assert.Contains(t, sink.Events()[0].Attributes, `"quota_held":true`)

	// Settled spend now fills the cap: a real refusal, retry at reset.
	rm := &reqMeta{provider: schemas.Anthropic, model: "claude-haiku-4-5", path: "/v1/messages", identity: id, quotaHold: first.quotaHold}
	h.meter(context.Background(), rm, 200, nil,
		&schemas.BifrostPassthroughUsage{LLMUsage: &schemas.BifrostLLMUsage{PromptTokens: 4000, CompletionTokens: 100, TotalTokens: 4100}}, nil)
	capped := heldRequest(id)
	require.False(t, passes(t, s, capped))
	assert.False(t, capped.QuotaHeld)
	assert.NotEqual(t, "5", capped.Gin.Writer.Header().Get("Retry-After"))
}

// redisDown fails every counter call, as an unreachable Redis does.
type redisDown struct{ ratelimit.CounterStore }

func (redisDown) Reserve(context.Context, string, int64, int64, time.Duration) (int64, bool, error) {
	return 0, false, errors.New("redis: connection refused")
}

// #43905: with Redis down a cost cap refuses with 503 (not 429: nothing was exceeded).
func TestRatelimitStage_CostCapUnreachableIs503(t *testing.T) {
	withQuotaHolds(t)
	l := ratelimit.New(redisDown{ratelimit.NewMemStore()}, fakeLimitSource{[]ratelimit.Limit{
		{TenantID: "t", Metric: ratelimit.MetricCost, Period: ratelimit.PeriodDay, Value: 5, Enabled: true},
	}})
	rc := heldRequest(auth.Identity{TenantID: "t"})
	assert.False(t, passes(t, ratelimitStage{limiter: l}, rc))
	assert.Equal(t, http.StatusServiceUnavailable, rc.Gin.Writer.Status())
	assert.Equal(t, "quota_unavailable", rc.RejectReason)
	assert.NotEmpty(t, rc.Gin.Writer.Header().Get("Retry-After"))
}

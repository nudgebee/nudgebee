package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nudgebee/llm-gateway/auth"
	"nudgebee/llm-gateway/config"
	"nudgebee/llm-gateway/engine"
	"nudgebee/llm-gateway/metering"
	"nudgebee/llm-gateway/ratelimit"
	"nudgebee/llm-gateway/routing"

	"github.com/gin-gonic/gin"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #43913: model B is capped at 1 request/hour and model A fails over to B. With A returning
// 429, ten requests get one answer from B; the rest get A's 429, not ten answers from B.
func TestFailover_SkipsFallbackOverItsOwnModelQuota(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevPrivate, prevBody := config.Config.AllowPrivateEndpoints, config.Config.MaxRequestBodyBytes
	config.Config.AllowPrivateEndpoints, config.Config.MaxRequestBodyBytes = true, 1<<20
	t.Cleanup(func() { config.Config.AllowPrivateEndpoints, config.Config.MaxRequestBodyBytes = prevPrivate, prevBody })
	// No same-model retries: they make each request take ~3s, which let the window roll over.
	prevRetries := config.Config.UpstreamMaxRetries
	config.Config.UpstreamMaxRetries = 0
	t.Cleanup(func() { config.Config.UpstreamMaxRetries = prevRetries })

	primary := newRecordingUpstream(t, http.StatusTooManyRequests)
	fallback := newRecordingUpstream(t, http.StatusOK)
	keys := map[string]schemas.Key{
		"model-a": vllmKey("ka", primary.URL, "sk-a", "model-a"),
		"model-b": vllmKey("kb", fallback.URL, "sk-b", "model-b"),
	}
	prevHook := modelResolverHook
	RegisterModelResolver(func(_, model string) (schemas.ModelProvider, schemas.Key, string, string, bool) {
		k, ok := keys[model]
		return schemas.VLLM, k, model, "", ok
	})
	t.Cleanup(func() { modelResolverHook = prevHook })

	eng, err := engine.New(context.Background(), nil)
	require.NoError(t, err)
	t.Cleanup(eng.Shutdown)
	router := routing.NewEngine([]routing.Rule{{
		ID: "fb", Enabled: true, Priority: 1,
		Match:  routing.Match{Model: "model-a"},
		Target: routing.Target{Fallbacks: []routing.Endpoint{{Model: "model-b"}}},
	}})

	for _, stream := range []bool{false, true} {
		name := "unary"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			limiter := ratelimit.New(ratelimit.NewMemStore(), fakeLimitSource{[]ratelimit.Limit{
				{TenantID: "t", Model: "model-b", Metric: ratelimit.MetricRequests, Period: ratelimit.PeriodHour, Value: 1, Enabled: true},
			}})
			h := &handler{client: eng.Client, sink: &metering.CapturingSink{}, router: router, creds: noopCredResolver{}, limiter: limiter,
				pipeline: NewPipeline(routeStage{router: router}, policyStage{router: router}, resolverStage{creds: noopCredResolver{}})}
			body := `{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`
			if stream {
				body = `{"model":"model-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			before := len(fallback.seen())
			codes := map[int]int{}
			for range 10 {
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest("POST", chatCompletionsPath, strings.NewReader(body))
				c.Set("nb_identity", auth.Identity{TenantID: "t", UserID: "u", APIKeyID: "k"})
				h.handleChat(c)
				codes[rec.Code]++
			}
			assert.Equal(t, map[int]int{http.StatusOK: 1, http.StatusTooManyRequests: 9}, codes)
			assert.Len(t, fallback.seen()[before:], 1, "B is dialled only while within its own cap")
		})
	}
}

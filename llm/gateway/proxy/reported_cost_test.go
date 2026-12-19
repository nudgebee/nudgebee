package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nudgebee/llm-gateway/config"
	"nudgebee/llm-gateway/engine"
	"nudgebee/llm-gateway/metering"

	"github.com/gin-gonic/gin"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestV1_UnpricedModelUsesProviderReportedCost locks #43903: a custom-provider model with no
// price row is metered at the cost the provider billed (OpenRouter's usage.cost), not $0.
func TestV1_UnpricedModelUsesProviderReportedCost(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := config.Config.MaxRequestBodyBytes
	config.Config.MaxRequestBodyBytes = 1 << 20
	t.Cleanup(func() { config.Config.MaxRequestBodyBytes = prev })

	const model, cost = "inclusionai/ling-3.1-flash", 0.0123
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		usage := fmt.Sprintf(`"usage":{"prompt_tokens":21,"completion_tokens":16,"total_tokens":37,"cost":%v}`, cost)
		var req struct{ Stream bool }
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n", model)
			_, _ = fmt.Fprintf(w, "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"model\":%q,\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],%s}\n\n", model, usage)
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"id":"c1","object":"chat.completion","model":%q,"choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}],%s}`, model, usage)
	}))
	defer up.Close()

	prevHook := modelResolverHook
	RegisterModelResolver(func(_, m string) (schemas.ModelProvider, schemas.Key, string, string, bool) {
		if m != model {
			return "", schemas.Key{}, "", "", false
		}
		return schemas.VLLM, schemas.Key{ID: "k", Models: schemas.WhiteList{"*"},
			VLLMKeyConfig: &schemas.VLLMKeyConfig{URL: schemas.SecretVar{Val: up.URL}, ModelName: m}}, m, "", true
	})
	t.Cleanup(func() { modelResolverHook = prevHook })

	eng, err := engine.New(context.Background(), nil)
	require.NoError(t, err)
	defer eng.Shutdown()

	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			sink := &metering.CapturingSink{}
			h := &handler{client: eng.Client, sink: sink, pipeline: NewPipeline(resolverStage{})}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			body := fmt.Sprintf(`{"model":%q,"stream":%v,"messages":[{"role":"user","content":"hi"}]}`, model, stream)
			c.Request = httptest.NewRequest("POST", chatCompletionsPath, strings.NewReader(body))
			h.handleChat(c)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			events := sink.Events()
			require.Len(t, events, 1)
			assert.InDelta(t, cost, events[0].CostUsd, 1e-12)
		})
	}
}

func TestReportedCostUSD(t *testing.T) {
	llm := func(c *schemas.BifrostCost) *schemas.BifrostPassthroughUsage {
		return &schemas.BifrostPassthroughUsage{LLMUsage: &schemas.BifrostLLMUsage{Cost: c}}
	}
	assert.Zero(t, reportedCostUSD(nil))
	assert.Zero(t, reportedCostUSD(&schemas.BifrostPassthroughUsage{}))
	assert.Zero(t, reportedCostUSD(llm(nil)))
	assert.Equal(t, 0.5, reportedCostUSD(llm(&schemas.BifrostCost{TotalCost: 0.5, InputTokensCost: 9})))
	assert.InDelta(t, 0.3, reportedCostUSD(llm(&schemas.BifrostCost{InputTokensCost: 0.1, OutputTokensCost: 0.2})), 1e-12)
}

// TestResponsesUsage_CarriesProviderCost: substitution and Responses-shaped failover meter
// through responsesUsage, so it must keep the provider's cost for the unpriced fallback.
func TestResponsesUsage_CarriesProviderCost(t *testing.T) {
	u := responsesUsage(&schemas.BifrostResponsesResponse{Usage: &schemas.ResponsesResponseUsage{
		InputTokens: 3, OutputTokens: 4, TotalTokens: 7, Cost: &schemas.BifrostCost{TotalCost: 0.02},
	}})
	assert.InDelta(t, 0.02, reportedCostUSD(u), 1e-12)
}

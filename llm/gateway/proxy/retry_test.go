package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"nudgebee/llm-gateway/config"
	"nudgebee/llm-gateway/engine"
	"nudgebee/llm-gateway/metering"

	"github.com/gin-gonic/gin"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const retryModel = "qwen/qwen3-235b-a22b-instruct-2507-maas"

// flakyVertex mimics a Vertex MaaS endpoint over its concurrency cap: the first `fail`
// calls get Vertex's 503, later calls succeed (plain JSON, or SSE when the client streams).
func flakyVertex(t *testing.T, fail int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n <= fail {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"error":{"code":503,"message":"The service is temporarily unavailable due to no healthy backend servers.","status":"UNAVAILABLE"}}`))
			return
		}
		if r.Header.Get("Accept") == "text/event-stream" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte(`data: {"id":"c1","object":"chat.completion.chunk","model":"` + retryModel + `","choices":[{"index":0,"delta":{"role":"assistant","content":"ok"}}]}` + "\n\n"))
			_, _ = w.Write([]byte(`data: {"id":"c1","object":"chat.completion.chunk","model":"` + retryModel + `","choices":[{"index":0,"delta":{},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}` + "\n\n"))
			_, _ = w.Write([]byte("data: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","model":"` + retryModel + `","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// vertexChatHandler wires /v1 chat to a vertex_openai-style mapping (vLLM lane + path override)
// pointed at upstream, the way the EE resolver registers a tenant's Qwen-on-Vertex model.
func vertexChatHandler(t *testing.T, upstream string) (*handler, *metering.CapturingSink) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	prevBody, prevPrivate := config.Config.MaxRequestBodyBytes, config.Config.AllowPrivateEndpoints
	config.Config.MaxRequestBodyBytes, config.Config.AllowPrivateEndpoints = 1<<20, true
	prevHook := modelResolverHook
	RegisterModelResolver(func(_, model string) (schemas.ModelProvider, schemas.Key, string, string, bool) {
		if model != retryModel {
			return "", schemas.Key{}, "", "", false
		}
		return schemas.VLLM, schemas.Key{ID: "k", Models: schemas.WhiteList{"*"},
				VLLMKeyConfig: &schemas.VLLMKeyConfig{URL: schemas.SecretVar{Val: upstream}, ModelName: model}},
			model, "/v1/projects/p/locations/us-central1/endpoints/openapi/chat/completions", true
	})
	t.Cleanup(func() {
		modelResolverHook = prevHook
		config.Config.MaxRequestBodyBytes, config.Config.AllowPrivateEndpoints = prevBody, prevPrivate
	})
	eng, err := engine.New(context.Background(), nil)
	require.NoError(t, err)
	t.Cleanup(eng.Shutdown)
	sink := &metering.CapturingSink{}
	return &handler{client: eng.Client, sink: sink, pipeline: NewPipeline(resolverStage{})}, sink
}

func serveChat(h *handler, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", chatCompletionsPath, strings.NewReader(body))
	h.handleChat(c)
	return rec
}

// A Vertex 503 (concurrency cap) is retried with backoff by default, so the client gets the
// answer instead of the error — and the request is metered once, not once per attempt.
func TestHandleChat_RetriesTransientUpstream503(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"unary", `{"model":"` + retryModel + `","messages":[{"role":"user","content":"hi"}]}`},
		{"stream", `{"model":"` + retryModel + `","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream, hits := flakyVertex(t, 1)
			h, sink := vertexChatHandler(t, upstream.URL)

			rec := serveChat(h, tc.body)

			assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), "ok")
			assert.EqualValues(t, 2, hits.Load(), "one 503, then one successful retry")
			require.Len(t, sink.Events(), 1, "metered once despite the retry")
			assert.Equal(t, http.StatusOK, sink.Events()[0].StatusCode)
		})
	}
}

// GATEWAY_UPSTREAM_MAX_RETRIES=0 is the kill switch: the 503 goes straight back, one attempt.
func TestHandleChat_RetryDisabledPassesThrough503(t *testing.T) {
	prev := config.Config.UpstreamMaxRetries
	config.Config.UpstreamMaxRetries = 0
	t.Cleanup(func() { config.Config.UpstreamMaxRetries = prev })
	upstream, hits := flakyVertex(t, 1)
	h, sink := vertexChatHandler(t, upstream.URL)

	rec := serveChat(h, `{"model":"`+retryModel+`","messages":[{"role":"user","content":"hi"}]}`)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.EqualValues(t, 1, hits.Load())
	require.Len(t, sink.Events(), 1)
}

// Retries are bounded: an upstream that stays saturated is tried 1+N times, then its 503 is
// returned (and metered once).
func TestHandleChat_RetryIsBounded(t *testing.T) {
	prev := config.Config.UpstreamRetryBackoffInitialMs
	config.Config.UpstreamRetryBackoffInitialMs = 10
	t.Cleanup(func() { config.Config.UpstreamRetryBackoffInitialMs = prev })
	upstream, hits := flakyVertex(t, 100)
	h, sink := vertexChatHandler(t, upstream.URL)

	rec := serveChat(h, `{"model":"`+retryModel+`","messages":[{"role":"user","content":"hi"}]}`)

	assert.Equal(t, http.StatusServiceUnavailable, rec.Code)
	assert.EqualValues(t, 1+config.Config.UpstreamMaxRetries, hits.Load())
	require.Len(t, sink.Events(), 1)
}

// Once the stream has started, a mid-stream drop is never retried (the client already has bytes).
func TestHandleChat_NoRetryAfterFirstStreamByte(t *testing.T) {
	var hits atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte(`data: {"id":"c1","object":"chat.completion.chunk","model":"` + retryModel + `","choices":[{"index":0,"delta":{"content":"par"}}]}` + "\n\n"))
		w.(http.Flusher).Flush()
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_ = conn.Close()
	}))
	t.Cleanup(upstream.Close)
	h, _ := vertexChatHandler(t, upstream.URL)

	rec := serveChat(h, `{"model":"`+retryModel+`","stream":true,"messages":[{"role":"user","content":"hi"}]}`)

	assert.Contains(t, rec.Body.String(), "par")
	assert.EqualValues(t, 1, hits.Load())
}

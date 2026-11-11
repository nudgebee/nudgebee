package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"nudgebee/llm-gateway/auth"
	"nudgebee/llm-gateway/config"
	"nudgebee/llm-gateway/engine"
	"nudgebee/llm-gateway/metering"
	"nudgebee/llm-gateway/routing"

	"github.com/gin-gonic/gin"
	"github.com/maximhq/bifrost/core/schemas"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// recordingUpstream is an OpenAI-compatible server that records the bearer token and model
// of every chat call and answers with the given status.
type recordingUpstream struct {
	*httptest.Server
	mu     sync.Mutex
	auths  []string
	status int
}

func newRecordingUpstream(t *testing.T, status int) *recordingUpstream {
	u := &recordingUpstream{status: status}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.auths = append(u.auths, r.Header.Get("Authorization"))
		u.mu.Unlock()
		var req struct {
			Stream bool `json:"stream"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		if u.status != http.StatusOK {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(u.status)
			_, _ = w.Write([]byte(`{"error":{"message":"injected","type":"server_error"}}`))
			return
		}
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"created\":1,\"model\":\"m\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1,\"total_tokens\":2}}\n\ndata: [DONE]\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","created":1,"model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1,"total_tokens":2}}`))
	}))
	t.Cleanup(u.Close)
	return u
}

func (u *recordingUpstream) seen() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.auths...)
}

func vllmKey(id, url, secret, model string) schemas.Key {
	return schemas.Key{ID: id, Value: schemas.SecretVar{Val: secret}, Models: schemas.WhiteList{"*"},
		VLLMKeyConfig: &schemas.VLLMKeyConfig{URL: schemas.SecretVar{Val: url}, ModelName: model}}
}

// A fallback to another custom model must dial THAT model's endpoint with THAT model's key.
// The primary's credential, bound on the request by the resolver stage, must not ride along.
func TestFailover_FallbackUsesItsOwnCustomEndpointAndKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevPrivate, prevBody := config.Config.AllowPrivateEndpoints, config.Config.MaxRequestBodyBytes
	config.Config.AllowPrivateEndpoints, config.Config.MaxRequestBodyBytes = true, 1<<20
	t.Cleanup(func() { config.Config.AllowPrivateEndpoints, config.Config.MaxRequestBodyBytes = prevPrivate, prevBody })

	primary := newRecordingUpstream(t, http.StatusTooManyRequests)
	fallback := newRecordingUpstream(t, http.StatusOK)
	keys := map[string]schemas.Key{
		"model-a": vllmKey("ka", primary.URL, "sk-primary", "model-a"),
		"model-b": vllmKey("kb", fallback.URL, "sk-fallback", "model-b"),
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
	sink := &metering.CapturingSink{}
	h := &handler{client: eng.Client, sink: sink, router: router, creds: noopCredResolver{},
		pipeline: NewPipeline(routeStage{router: router}, policyStage{router: router}, resolverStage{creds: noopCredResolver{}})}

	for _, stream := range []bool{false, true} {
		name := "unary"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			before := len(fallback.seen())
			body := `{"model":"model-a","messages":[{"role":"user","content":"hi"}]}`
			if stream {
				body = `{"model":"model-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", chatCompletionsPath, strings.NewReader(body))
			c.Set("nb_identity", auth.Identity{TenantID: "t", UserID: "u", APIKeyID: "k"})

			h.handleChat(c)

			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			assert.Equal(t, "vllm->vllm", rec.Header().Get("x-nb-llm-failover"))
			got := fallback.seen()[before:]
			require.NotEmpty(t, got, "the fallback's own endpoint is dialled")
			for _, a := range got {
				assert.Equal(t, "Bearer sk-fallback", a, "the fallback carries its own key, never the primary's")
			}
			for _, a := range primary.seen() {
				assert.Equal(t, "Bearer sk-primary", a)
			}
		})
	}
	events := sink.Events()
	require.Len(t, events, 2)
	for _, ev := range events {
		assert.Equal(t, "fallback", ev.RoutingReason)
		assert.Equal(t, "model-b", ev.Model)
		assert.Equal(t, http.StatusOK, ev.StatusCode)
	}
}

// staticCreds resolves a fixed tenant key per provider.
type staticCreds map[schemas.ModelProvider]schemas.Key

func (s staticCreds) Resolve(_ context.Context, p schemas.ModelProvider, _ auth.Identity) (schemas.Key, bool) {
	k, ok := s[p]
	return k, ok
}

// A native cross-provider fallback must use the fallback provider's credential. Before the
// fix the primary's tenant key (bound for openai) was sent to the fallback provider.
func TestFailover_CrossProviderFallbackNeverCarriesPrimaryKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevPrivate := config.Config.AllowPrivateEndpoints
	config.Config.AllowPrivateEndpoints = true
	t.Cleanup(func() { config.Config.AllowPrivateEndpoints = prevPrivate })

	fallbackSrv := newRecordingUpstream(t, http.StatusOK)
	eng, err := engine.New(context.Background(), []engine.ProviderCredsConfig{
		{Provider: "openai", APIKey: "sk-operator-openai", Endpoint: fallbackSrv.URL},
		{Provider: "groq", APIKey: "sk-operator-groq", Endpoint: fallbackSrv.URL},
	})
	require.NoError(t, err)
	t.Cleanup(eng.Shutdown)

	sink := &metering.CapturingSink{}
	for _, tc := range []struct {
		name  string
		creds CredResolver
		want  string
	}{
		{"tenant key for the fallback provider", staticCreds{"groq": {ID: "tg", Value: schemas.SecretVar{Val: "sk-tenant-groq"}, Models: schemas.WhiteList{"*"}}}, "Bearer sk-tenant-groq"},
		{"no tenant key: operator default", noopCredResolver{}, "Bearer sk-operator-groq"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := &handler{client: eng.Client, sink: sink, creds: tc.creds}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", "/openai/v1/chat/completions", nil)
			bctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
			defer cancel()
			// What the resolver stage bound for the primary (openai): the tenant's openai key.
			bctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "to", Value: schemas.SecretVar{Val: "sk-tenant-openai"}, Models: schemas.WhiteList{"*"}})

			before := len(fallbackSrv.seen())
			rm := &reqMeta{
				body:     []byte(`{"model":"gpt-4o","messages":[{"role":"user","content":"hi"}]}`),
				start:    time.Now(),
				identity: auth.Identity{TenantID: "t", UserID: "u"},
				decision: routing.Decision{RequestedProvider: "openai", RequestedModel: "gpt-4o",
					Fallbacks: []routing.Endpoint{{Provider: "groq", Model: "llama-x"}}},
			}
			require.True(t, h.tryFailoverUnary(c, bctx, rm, schemas.OpenAI, http.StatusTooManyRequests))
			got := fallbackSrv.seen()[before:]
			require.Len(t, got, 1)
			assert.Equal(t, tc.want, got[0])
			assert.NotEqual(t, "Bearer sk-tenant-openai", got[0], "the primary's key must never reach the fallback provider")
		})
	}
}

// A fallback whose provider has no tenant key and no operator key is skipped, so it never
// runs keyless or with the primary's key; the caller then returns the primary's error.
func TestFailover_FallbackWithoutCredentialIsSkipped(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevHook := operatorCredsHook
	RegisterOperatorCreds(func(schemas.ModelProvider) bool { return false })
	t.Cleanup(func() { operatorCredsHook = prevHook })

	sink := &metering.CapturingSink{}
	h := &handler{sink: sink, creds: noopCredResolver{}} // no client: a dispatch would panic
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", chatCompletionsPath, nil)
	bctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	defer cancel()
	bctx.SetValue(schemas.BifrostContextKeyDirectKey, schemas.Key{ID: "primary"})

	rm := &reqMeta{body: []byte(`{"model":"gpt-4o","messages":[]}`), start: time.Now(),
		decision: routing.Decision{RequestedProvider: "openai", Fallbacks: []routing.Endpoint{{Provider: "groq", Model: "llama-x"}}}}
	assert.False(t, h.tryFailoverUnary(c, bctx, rm, schemas.OpenAI, http.StatusServiceUnavailable))
	assert.Empty(t, sink.Events())
	_, bound := bctx.Value(schemas.BifrostContextKeyDirectKey).(schemas.Key)
	assert.False(t, bound, "the primary's key is unbound, never left for a later attempt")
}

// On /v1 streaming, an upstream that fails before any content gets its real error status,
// not a 200 followed by an SSE error event.
func TestStreamChat_PreContentFailureKeepsStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevPrivate, prevBody := config.Config.AllowPrivateEndpoints, config.Config.MaxRequestBodyBytes
	config.Config.AllowPrivateEndpoints, config.Config.MaxRequestBodyBytes = true, 1<<20
	t.Cleanup(func() { config.Config.AllowPrivateEndpoints, config.Config.MaxRequestBodyBytes = prevPrivate, prevBody })

	up := newRecordingUpstream(t, http.StatusBadRequest)
	prevHook := modelResolverHook
	RegisterModelResolver(func(_, model string) (schemas.ModelProvider, schemas.Key, string, string, bool) {
		return schemas.VLLM, vllmKey("k", up.URL, "sk", model), model, "", model == "model-a"
	})
	t.Cleanup(func() { modelResolverHook = prevHook })
	eng, err := engine.New(context.Background(), nil)
	require.NoError(t, err)
	t.Cleanup(eng.Shutdown)
	sink := &metering.CapturingSink{}
	h := &handler{client: eng.Client, sink: sink, pipeline: NewPipeline(resolverStage{})}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", chatCompletionsPath, strings.NewReader(`{"model":"model-a","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	h.handleChat(c)

	assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	require.Len(t, sink.Events(), 1)
	assert.Equal(t, http.StatusBadRequest, sink.Events()[0].StatusCode)
}

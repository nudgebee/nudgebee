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

// TestHandleChat_UnresolvableModelIs400 locks the edge guard: a model name that
// maps to no provider is rejected with an OpenAI-shaped 400 before any dispatch.
func TestHandleChat_UnresolvableModelIs400(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := config.Config.MaxRequestBodyBytes
	config.Config.MaxRequestBodyBytes = 1 << 20
	defer func() { config.Config.MaxRequestBodyBytes = prev }()

	sink := &metering.CapturingSink{}
	h := &handler{sink: sink} // resolution fails before the pipeline/engine are touched

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", chatCompletionsPath, strings.NewReader(`{"model":"mystery-model-9000"}`))

	h.handleChat(c)

	require.Equal(t, 400, rec.Code)
	assert.Contains(t, rec.Body.String(), "invalid_request")
	// The rejection is recorded for the audit trail (status + reason).
	require.Len(t, sink.Events(), 1)
	assert.Equal(t, 400, sink.Events()[0].StatusCode)
	assert.Contains(t, sink.Events()[0].Attributes, "unknown_model")
	assert.Empty(t, sink.Events()[0].Provider, "no provider was resolved, so none is recorded")
}

func TestHandleModels_IncludesTenantMappingsBeforeAdvisoryCatalog(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previous := modelCatalogResolverHook
	RegisterModelCatalogResolver(func(tenantID string) []ModelCatalogEntry {
		assert.Equal(t, "tenant-1", tenantID)
		return []ModelCatalogEntry{
			{ID: "gemini-fast", Provider: schemas.Gemini, ServedModel: "gemini-2.5-flash", Integration: "team-gemini"},
			// A tenant mapping wins when its callable name overlaps the static catalog.
			{ID: "openai/gpt-5", Provider: schemas.OpenAI, ServedModel: "gpt-5", Integration: "team-openai"},
		}
	})
	t.Cleanup(func() { modelCatalogResolverHook = previous })

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("GET", "/v1/models", nil)
	c.Set("nb_identity", auth.Identity{TenantID: "tenant-1"})

	(&handler{}).handleModels(c)

	require.Equal(t, 200, rec.Code)
	var body struct {
		Data []struct {
			ID          string `json:"id"`
			OwnedBy     string `json:"owned_by"`
			ServedModel string `json:"served_model"`
			Integration string `json:"integration"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.GreaterOrEqual(t, len(body.Data), 2)
	assert.Equal(t, "gemini-fast", body.Data[0].ID)
	assert.Equal(t, "gemini-2.5-flash", body.Data[0].ServedModel)
	assert.Equal(t, "team-gemini", body.Data[0].Integration)
	var overlapCount int
	for _, m := range body.Data {
		if m.ID == "openai/gpt-5" {
			overlapCount++
		}
	}
	assert.Equal(t, 1, overlapCount)
}

// A restricted key's /v1/models lists only what its policy lets it call, judging each
// "provider/model" catalog id the way the /v1 request for that id is judged.
func TestHandleModels_RestrictedKeyListsOnlyAllowedModels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	previous := modelCatalogResolverHook
	RegisterModelCatalogResolver(func(string) []ModelCatalogEntry {
		return []ModelCatalogEntry{
			{ID: "google/gemma-3-27b-it-maas", Provider: schemas.VLLM},
			{ID: "team-fast", Provider: schemas.VLLM},
		}
	})
	t.Cleanup(func() { modelCatalogResolverHook = previous })

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("GET", "/v1/models", nil)
	c.Set("nb_identity", auth.Identity{TenantID: "tenant-1", Policy: auth.KeyPolicy{
		Models: []string{"anthropic/claude-opus-4-8", "claude-haiku-4-5", "google/gemma-3-27b-it-maas"},
	}})

	(&handler{}).handleModels(c)

	require.Equal(t, 200, rec.Code)
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	ids := make([]string, 0, len(body.Data))
	for _, m := range body.Data {
		ids = append(ids, m.ID)
	}
	assert.ElementsMatch(t, []string{"google/gemma-3-27b-it-maas", "anthropic/claude-opus-4-8", "anthropic/claude-haiku-4-5"}, ids)
}

// A user-wide restriction filters /v1/models even when the key itself is unrestricted.
func TestHandleModels_UserPolicyFiltersUnrestrictedKey(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("GET", "/v1/models", nil)
	c.Set("nb_identity", auth.Identity{TenantID: "tenant-1", UserPolicy: auth.KeyPolicy{Models: []string{"gpt-5-mini"}}})

	(&handler{}).handleModels(c)

	require.Equal(t, 200, rec.Code)
	var body struct {
		Data []struct {
			ID      string `json:"id"`
			OwnedBy string `json:"owned_by"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	var openai []string
	for _, m := range body.Data {
		if m.OwnedBy == "openai" {
			openai = append(openai, m.ID)
		}
	}
	assert.Equal(t, []string{"openai/gpt-5-mini"}, openai)
}

// A "fallbacks" list in the body used to ride the request converters into the engine, which
// tries it on any failure of the primary, past every policy check: a key limited to
// gpt-4o-mini reached gpt-5 by sending it as a fallback. Only the routing decision's
// fallbacks, which the policy prunes, may run.
func TestV1_ClientFallbacksNeverReachTheEngine(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevBody, prevPrivate := config.Config.MaxRequestBodyBytes, config.Config.AllowPrivateEndpoints
	config.Config.MaxRequestBodyBytes, config.Config.AllowPrivateEndpoints = 1<<20, true
	t.Cleanup(func() {
		config.Config.MaxRequestBodyBytes, config.Config.AllowPrivateEndpoints = prevBody, prevPrivate
	})

	var mu sync.Mutex
	var served []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		served = append(served, body.Model)
		mu.Unlock()
		// The allowed primary fails, which is when the engine would turn to fallbacks.
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"error":{"message":"primary failed","type":"server_error"}}`))
	}))
	t.Cleanup(upstream.Close)

	eng, err := engine.New(context.Background(), []engine.ProviderCredsConfig{{Provider: "openai", APIKey: "sk-test", Endpoint: upstream.URL}})
	require.NoError(t, err)
	t.Cleanup(eng.Shutdown)
	router := routing.NewEngine(nil)
	h := &handler{client: eng.Client, sink: &metering.CapturingSink{}, router: router,
		pipeline: NewPipeline(routeStage{router: router}, policyStage{router: router}, resolverStage{creds: noopCredResolver{}})}
	policy := auth.KeyPolicy{Models: []string{"gpt-4o-mini", "text-embedding-3-small"}}

	for _, tc := range []struct {
		name, path, body string
		serve            func(*gin.Context)
		allowed          string
	}{
		{"chat", chatCompletionsPath, `{"model":"gpt-4o-mini","messages":[{"role":"user","content":"hi"}],"fallbacks":["openai/gpt-5"]}`, h.handleChat, "gpt-4o-mini"},
		{"chat stream", chatCompletionsPath, `{"model":"gpt-4o-mini","stream":true,"messages":[{"role":"user","content":"hi"}],"fallbacks":["openai/gpt-5"]}`, h.handleChat, "gpt-4o-mini"},
		{"embeddings", embeddingsPath, `{"model":"openai/text-embedding-3-small","input":"hi","fallbacks":["openai/text-embedding-3-large"]}`, h.handleEmbeddings, "text-embedding-3-small"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			served = nil
			mu.Unlock()
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest("POST", tc.path, strings.NewReader(tc.body))
			c.Set("nb_identity", auth.Identity{TenantID: "t", UserID: "u", APIKeyID: "key-1", Policy: policy})

			tc.serve(c)

			mu.Lock()
			defer mu.Unlock()
			require.NotEmpty(t, served, "the allowed primary is sent")
			for _, m := range served {
				assert.Equal(t, tc.allowed, m, "only the allowed model reaches the provider")
			}
			assert.NotEqual(t, http.StatusOK, rec.Code, "the primary's failure is returned, not a fallback's answer")
		})
	}
}

// TestHandleChat_CustomUpstreamBeatsProviderAlias locks the resolution precedence: a model
// id that COLLIDES with a built-in provider alias ("google/…" → Gemini) but which a tenant
// configured as a custom upstream (e.g. vertex_openai) must route on the tenant's lane, NOT
// be hijacked by the alias and sent to Gemini generateContent. Regression for the MaaS id
// "google/gemma-…-maas" being stripped to a bare Gemini model.
func TestHandleChat_CustomUpstreamBeatsProviderAlias(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := config.Config.MaxRequestBodyBytes
	config.Config.MaxRequestBodyBytes = 1 << 20
	defer func() { config.Config.MaxRequestBodyBytes = prev }()

	const colliding = "google/gemma-3-27b-it-maas" // "google/" also matches the Gemini alias
	prevHook := modelResolverHook
	RegisterModelResolver(func(_, model string) (schemas.ModelProvider, schemas.Key, string, string, bool) {
		if model != colliding {
			return "", schemas.Key{}, "", "", false
		}
		// A refused-port URL so dispatch fails fast (no network) AFTER routing is decided.
		return schemas.VLLM, schemas.Key{ID: "k", Models: schemas.WhiteList{"*"},
				VLLMKeyConfig: &schemas.VLLMKeyConfig{URL: schemas.SecretVar{Val: "http://127.0.0.1:1"}, ModelName: model}},
			model, "/v1/projects/p/locations/global/endpoints/openapi/chat/completions", true
	})
	t.Cleanup(func() { modelResolverHook = prevHook })

	eng, err := engine.New(context.Background(), nil)
	require.NoError(t, err)
	defer eng.Shutdown()
	sink := &metering.CapturingSink{}
	h := &handler{client: eng.Client, sink: sink, pipeline: NewPipeline(resolverStage{})}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", chatCompletionsPath, strings.NewReader(`{"model":"`+colliding+`","messages":[{"role":"user","content":"hi"}]}`))
	h.handleChat(c)

	events := sink.Events()
	require.Len(t, events, 1)
	// Routed + metered on the vLLM (custom) lane — NOT Gemini, which the "google/" alias would
	// have chosen. The exact configured model id is preserved (not stripped to a bare name).
	assert.Equal(t, string(schemas.VLLM), events[0].Provider)
	assert.Equal(t, colliding, events[0].Model)
}

// TestMarshalOpenAIChat_StripsExtraFields locks that Bifrost's internal extra_fields
// annotation (operator provider org/project ids + raw provider headers) never leaks
// to the client on the generic endpoint.
func TestMarshalOpenAIChat_StripsExtraFields(t *testing.T) {
	resp := &schemas.BifrostChatResponse{
		ID:     "chatcmpl-x",
		Object: "chat.completion",
		Model:  "claude-opus-4-8",
		ExtraFields: schemas.BifrostResponseExtraFields{
			Provider:          schemas.Anthropic,
			ResolvedModelUsed: "claude-opus-4-8",
		},
	}
	out, err := marshalOpenAIChat(resp)
	require.NoError(t, err)
	assert.NotContains(t, string(out), "extra_fields")
	assert.NotContains(t, string(out), "resolved_model_used")
	assert.Contains(t, string(out), `"object":"chat.completion"`)
}

// TestHandleChat_HonorsSubstitution locks that a cross-provider substitution rule
// takes effect on the /v1 generic endpoint too (not just native mounts): the request
// dispatches to the resolved target, the swap is signalled, and the usage row is
// attributed to the target with reason=substitute on the generic surface.
func TestHandleChat_HonorsSubstitution(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := config.Config.MaxRequestBodyBytes
	config.Config.MaxRequestBodyBytes = 1 << 20
	defer func() { config.Config.MaxRequestBodyBytes = prev }()

	eng, err := engine.New(context.Background(), nil)
	require.NoError(t, err)
	defer eng.Shutdown()

	// A rule substituting openai/gpt-5 → an unconfigured provider (so dispatch fails
	// fast, but only AFTER the substitution has been applied and metered).
	router := routing.NewEngine([]routing.Rule{{
		ID: "sub", Enabled: true,
		Match:  routing.Match{Provider: "openai", Model: "gpt-5"},
		Target: routing.Target{Endpoint: routing.Endpoint{Provider: "bogus-unconfigured", Model: "x"}},
	}})
	sink := &metering.CapturingSink{}
	h := &handler{client: eng.Client, sink: sink, pipeline: NewPipeline(routeStage{router: router})}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", chatCompletionsPath, strings.NewReader(`{"model":"gpt-5","messages":[{"role":"user","content":"hi"}]}`))

	h.handleChat(c)

	assert.Equal(t, "openai->bogus-unconfigured", rec.Header().Get("x-nb-llm-substituted"))
	events := sink.Events()
	require.Len(t, events, 1)
	ev := events[0]
	assert.Equal(t, "bogus-unconfigured", ev.Provider, "dispatched + metered against the substitution target")
	assert.Equal(t, "openai", ev.RequestedProvider)
	assert.Equal(t, "substitute", ev.RoutingReason)
	assert.Contains(t, ev.Attributes, `"surface":"generic"`) // arrived on /v1, still substituted
}

// TestStreamChat_MetersOnPreHeaderFailure locks that a streaming chat request which
// fails before the first chunk still records exactly one metering row (all traffic
// is audited). Uses an unconfigured provider so the engine fails fast with no
// network call, mirroring the passthrough stream test.
func TestStreamChat_MetersOnPreHeaderFailure(t *testing.T) {
	gin.SetMode(gin.TestMode)

	eng, err := engine.New(context.Background(), nil) // no providers configured
	require.NoError(t, err)
	defer eng.Shutdown()

	sink := &metering.CapturingSink{}
	h := &handler{client: eng.Client, sink: sink}

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", chatCompletionsPath, strings.NewReader(`{"model":"x"}`))

	bctx, cancel := schemas.NewBifrostContextWithCancel(context.Background())
	rc := &RequestContext{
		Gin: c, Ctx: c.Request.Context(), Bctx: bctx,
		Provider: schemas.ModelProvider("bogus-unconfigured-provider"),
		Model:    "x", Path: chatCompletionsPath, Body: []byte(`{"model":"x"}`), Streaming: true,
	}
	rm := &reqMeta{provider: rc.Provider, model: rc.Model, method: "POST", path: chatCompletionsPath, streaming: true, start: time.Now()}
	h.streamChat(c, bctx, cancel, rc, rm)

	events := sink.Events()
	require.Len(t, events, 1, "pre-header failure must still emit exactly one metering row")
	ev := events[0]
	assert.True(t, ev.Streaming)
	assert.Equal(t, "bogus-unconfigured-provider", ev.Provider)
	assert.NotEqual(t, 200, ev.StatusCode, "failed stream must not record a 200")
	assert.Zero(t, ev.TotalTokens)
}

func TestHandleModels_SuspendedUserRefused(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("GET", "/v1/models", nil)
	c.Set("nb_identity", auth.Identity{TenantID: "tenant-1", Access: auth.UserAccess{Suspended: true}})

	(&handler{}).handleModels(c)

	require.Equal(t, 403, rec.Code)
	assert.Contains(t, rec.Body.String(), "access_suspended")
}

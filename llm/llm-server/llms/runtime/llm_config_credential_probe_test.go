package runtime

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The httptest servers below sit on 127.0.0.1, which the probe treats as a
// private target and withholds bodies for. Tests that assert on a body opt the
// loopback out, for their duration only.
func allowLoopbackBodies(t *testing.T) {
	t.Helper()
	credentialLoopbackIsPrivate = false
	t.Cleanup(func() { credentialLoopbackIsPrivate = true })
}

func TestProbeAddrClass(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8:443":           false,
		"[2606:4700::1111]:443": false,
		"10.0.0.5:8000":         true,
		"192.168.1.20:11434":    true,
		"172.16.3.4:80":         true,
		"127.0.0.1:8080":        true,
		"[::1]:8080":            true,
		"[fd00::1]:443":         true,
	} {
		private, err := probeAddrClass(addr)
		if assert.NoError(t, err, addr) {
			assert.Equal(t, want, private, addr)
		}
	}
	// Never dialled: the cloud metadata endpoint lives on link-local.
	for _, addr := range []string{"169.254.169.254:80", "[fe80::1]:80", "0.0.0.0:80", "[::]:80"} {
		_, err := probeAddrClass(addr)
		assert.Error(t, err, addr)
	}
	_, err := probeAddrClass("not-an-ip:80")
	assert.Error(t, err)
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Review: a transport the dial guard cannot be installed under must be an
// error, not a probe that reaches link-local through that transport.
func TestCredentialHTTPClient_FailsClosedOnUnknownTransport(t *testing.T) {
	_, _, err := credentialHTTPClient(&http.Client{Transport: roundTripperFunc(func(*http.Request) (*http.Response, error) { return nil, nil })})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "dial guard")

	for _, c := range []*http.Client{nil, {Transport: &llmAuthTransport{}}} {
		client, target, err := credentialHTTPClient(c)
		require.NoError(t, err)
		assert.NotNil(t, client)
		assert.NotNil(t, target)
	}
}

// Regression (review): the probe echoed 300 chars of any non-2xx body, so an
// admin could read an internal service's error page through it. For a private
// target the status line stays and the body is withheld.
func TestCredentialGET_WithholdsBodyForPrivateTargets(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`internal-admin: login required at /admin`))
	}))
	defer srv.Close()

	res := probeCredential(context.Background(), map[string]string{
		cfgKeyProvider: "openai", cfgKeyAPIKey: "sk-x", cfgKeyAPIEndpoint: srv.URL + "/v1",
	})
	assert.False(t, res.OK)
	assert.Contains(t, res.Error, "HTTP 401 Unauthorized")
	assert.Contains(t, res.Error, "withheld")
	assert.NotContains(t, res.Error, "internal-admin")
}

// A config that names a provider and credentials but no model is probed
// credential-only (a listing / identity call) instead of being rejected as
// "no probe targets". The v2 "Add credentials" form relies on this.
func TestLLMProviderConnectionAll_CredentialOnly(t *testing.T) {
	var gotAuth, gotPath string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotPath = r.Header.Get("Authorization"), r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer srv.Close()

	results, err := TestLLMProviderConnectionAll(context.Background(), map[string]string{
		cfgKeyProvider:    "openai",
		cfgKeyAPIKey:      "sk-test",
		cfgKeyAPIEndpoint: srv.URL + "/v1",
	}, nil, "")
	require.NoError(t, err)
	require.Len(t, results, 1)
	assert.True(t, results[0].OK)
	assert.Equal(t, credentialProbeSource, results[0].Source)
	assert.Empty(t, results[0].Model)
	assert.Equal(t, "Bearer sk-test", gotAuth)
	assert.Equal(t, "/v1/models", gotPath)

	_, err = TestLLMProviderConnectionAll(context.Background(), map[string]string{cfgKeyAPIKey: "sk-test"}, nil, "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "llm_provider is required")
}

// A tier / agent / fallback model with no global model must NOT turn into a
// credential pass — the per-model walk needs the global model, so those
// models would go untested behind a green result. It stays the error it was.
func TestLLMProviderConnectionAll_ModelsElsewhereStillNeedTheGlobalModel(t *testing.T) {
	for name, extra := range map[string]map[string]string{
		"tier model":      {"llm_tier_model_reasoning": "typo-model"},
		"agent model":     {"llm_model_name_k8s_debug": "typo-model"},
		"fallback slot":   {llmFallbackProviderKey: "openai", llmFallbackModelKey: "gpt-x"},
		"fallback ref":    {llmFallbackRefSourceKey: "db:1234"},
		"global fallback": {cfgKeyFallbacks: "gpt-x"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := map[string]string{cfgKeyProvider: "openai", cfgKeyAPIKey: "sk-test"}
			for k, v := range extra {
				cfg[k] = v
			}
			_, err := TestLLMProviderConnectionAll(context.Background(), cfg, nil, "")
			require.Error(t, err)
			assert.Contains(t, err.Error(), "llm_model_name is required")
		})
	}

	// Tuning keys are not models.
	assert.False(t, hasAnyModelConfigured(map[string]string{cfgKeyProvider: "openai", "llm_model_context_size": "200000", cfgKeyFallbacks: " "}))
}

func TestProbeCredential_RejectedKeyIsAFailureWithTheStatus(t *testing.T) {
	allowLoopbackBodies(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"message":"Incorrect API key provided","type":"invalid_request_error"}}`))
	}))
	defer srv.Close()

	res := probeCredential(context.Background(), map[string]string{
		cfgKeyProvider: "openai", cfgKeyAPIKey: "sk-bad", cfgKeyAPIEndpoint: srv.URL + "/v1",
	})
	assert.False(t, res.OK)
	assert.False(t, res.Untestable)
	assert.Contains(t, res.Error, "HTTP 401 Unauthorized")
	assert.Contains(t, res.Error, "Incorrect API key provided", "provider wording kept for api-server's humanizer")
}

func TestProbeCredential_ProviderWireShapes(t *testing.T) {
	type seen struct {
		path, query string
		headers     http.Header
	}
	var last seen
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		last = seen{r.URL.Path, r.URL.RawQuery, r.Header.Clone()}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	t.Run("anthropic sends x-api-key and anthropic-version to /models", func(t *testing.T) {
		res := probeCredential(context.Background(), map[string]string{
			cfgKeyProvider: "anthropic", cfgKeyAPIKey: "sk-ant", cfgKeyAPIEndpoint: srv.URL + "/v1",
		})
		assert.True(t, res.OK)
		assert.Equal(t, "/v1/models", last.path)
		assert.Equal(t, "sk-ant", last.headers.Get("x-api-key"))
		assert.Equal(t, anthropicModelsVersion, last.headers.Get("anthropic-version"))
	})

	t.Run("googleai sends the key in a header, not the query string", func(t *testing.T) {
		orig := googleAIBaseURL
		googleAIBaseURL = srv.URL
		t.Cleanup(func() { googleAIBaseURL = orig })
		res := probeCredential(context.Background(), map[string]string{cfgKeyProvider: "googleai", cfgKeyAPIKey: "AIza-test"})
		assert.True(t, res.OK)
		assert.Equal(t, "/v1beta/models", last.path)
		assert.Equal(t, "AIza-test", last.headers.Get("x-goog-api-key"))
		assert.NotContains(t, last.query, "AIza-test")
	})

	t.Run("azure lists the resource's models with api-key and api-version", func(t *testing.T) {
		res := probeCredential(context.Background(), map[string]string{
			cfgKeyProvider: "azure", cfgKeyAPIKey: "az-key", cfgKeyAPIEndpoint: srv.URL + "/openai/v1",
		})
		assert.True(t, res.OK)
		assert.Equal(t, "/openai/models", last.path, "endpoint normalised to the resource root")
		assert.Equal(t, "api-version="+azureModelsAPIVersion, last.query)
		assert.Equal(t, "az-key", last.headers.Get("api-key"))
	})

	t.Run("azure host without the listing is untestable, a rejected key still fails", func(t *testing.T) {
		status := http.StatusNotFound
		foundry := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		defer foundry.Close()
		cfg := map[string]string{cfgKeyProvider: "azure", cfgKeyAPIKey: "az-key", cfgKeyAPIEndpoint: foundry.URL}
		res := probeCredential(context.Background(), cfg)
		assert.True(t, res.OK)
		assert.True(t, res.Untestable)

		status = http.StatusUnauthorized
		res = probeCredential(context.Background(), cfg)
		assert.False(t, res.OK)
		assert.Contains(t, res.Error, "HTTP 401")
	})

	t.Run("huggingface checks the Hub token identity when no endpoint is set", func(t *testing.T) {
		orig := huggingFaceWhoAmIURL
		huggingFaceWhoAmIURL = srv.URL + "/api/whoami-v2"
		t.Cleanup(func() { huggingFaceWhoAmIURL = orig })
		res := probeCredential(context.Background(), map[string]string{cfgKeyProvider: "huggingface", cfgKeyAPIKey: "hf_test"})
		assert.True(t, res.OK)
		assert.Equal(t, "/api/whoami-v2", last.path)
		assert.Equal(t, "Bearer hf_test", last.headers.Get("Authorization"))
	})
}

// Google rejects a bad key with 400 (not 401); the body wording is what
// api-server's humanizer recognises, so it must survive into the error.
func TestProbeCredential_GoogleBadKeyKeepsTheProviderMessage(t *testing.T) {
	allowLoopbackBodies(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT"}}`))
	}))
	defer srv.Close()
	res := probeCredential(context.Background(), map[string]string{
		cfgKeyProvider: "googleai", cfgKeyAPIKey: "bad", cfgKeyAPIEndpoint: srv.URL,
	})
	assert.False(t, res.OK)
	assert.Contains(t, res.Error, "HTTP 400")
	assert.Contains(t, res.Error, "API key not valid")
}

func TestProbeCredential_CustomGateway(t *testing.T) {
	t.Run("a gateway without a model listing is untestable, not failed", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) }))
		defer srv.Close()
		res := probeCredential(context.Background(), map[string]string{
			cfgKeyProvider: ProviderCustom, cfgKeyAPIKey: "k", cfgKeyAPIEndpoint: srv.URL + "/v1",
		})
		assert.True(t, res.OK)
		assert.True(t, res.Untestable)
	})

	t.Run("a gateway that rejects the key fails", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusForbidden) }))
		defer srv.Close()
		res := probeCredential(context.Background(), map[string]string{
			cfgKeyProvider: ProviderCustom, cfgKeyAPIKey: "k", cfgKeyAPIEndpoint: srv.URL + "/v1",
		})
		assert.False(t, res.OK)
		assert.Contains(t, res.Error, "HTTP 403")
	})

	// Same guard as newCustomFromConfig: never default a custom provider to
	// api.openai.com, or a valid OpenAI key would pass against the wrong service.
	t.Run("requires an endpoint", func(t *testing.T) {
		res := probeCredential(context.Background(), map[string]string{cfgKeyProvider: ProviderCustom, cfgKeyAPIKey: "k"})
		assert.False(t, res.OK)
		assert.Contains(t, res.Error, "requires llm_provider_api_endpoint")
	})
}

func TestProbeCredential_UntestableProviders(t *testing.T) {
	for _, cfg := range []map[string]string{
		{cfgKeyProvider: "sagemaker", cfgKeyAPIEndpoint: "my-endpoint", cfgKeyRegion: "us-east-1"},
		{cfgKeyProvider: "vertexai"},
		// A Hugging Face endpoint may not be secured by a Hub token.
		{cfgKeyProvider: "huggingface", cfgKeyAPIKey: "hf_x", cfgKeyAPIEndpoint: "https://x.endpoints.huggingface.cloud"},
	} {
		res := probeCredential(context.Background(), cfg)
		assert.True(t, res.OK, cfg[cfgKeyProvider])
		assert.True(t, res.Untestable, cfg[cfgKeyProvider])
	}

	res := probeCredential(context.Background(), map[string]string{cfgKeyProvider: "bedrock", cfgKeyAccessKey: "AKIA", cfgKeySecretKey: "s"})
	assert.False(t, res.OK)
	assert.Contains(t, res.Error, "requires llm_provider_region")

	res = probeCredential(context.Background(), map[string]string{cfgKeyProvider: "nope"})
	assert.False(t, res.OK)
	assert.Contains(t, res.Error, "unknown llm_provider")
}

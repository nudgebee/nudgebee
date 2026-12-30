package integrations

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations/core"
)

// The header rules come from the table: Observe's API token is applied by the
// forager (Authorization dropped), Observe's login and App Insights' AAD token
// are short-lived and pass through. Every case keeps the host and path checks
// and never forwards Proxy-Authorization.
func TestForagerTransport_TableHeaderRules(t *testing.T) {
	cases := []struct {
		typ    string
		values []core.IntegrationConfigValue
		keep   bool
	}{
		{IntegrationObserve, []core.IntegrationConfigValue{{Name: core.AuthType, Value: observeAuthAPIToken}}, false},
		{IntegrationObserve, []core.IntegrationConfigValue{{Name: core.AuthType, Value: observeAuthEmailPassword}}, true},
		{IntegrationAzureAppInsights, nil, true},
	}
	for _, c := range cases {
		transport, err := ForagerTransportFor(c.typ, "int-1", c.values, "acc", "https://api.loganalytics.io")
		require.NoError(t, err)
		rt := transport.(foragerRoundTripper)
		f := &fakeForager{}
		rt.next = f
		req, _ := http.NewRequest(http.MethodPost, "https://api.loganalytics.io/v1/workspaces/ws/query", nil)
		req.Header.Set("Authorization", "Bearer short-lived")
		req.Header.Set("Proxy-Authorization", "Basic x")
		resp, err := rt.RoundTrip(req)
		require.NoError(t, err)
		_ = resp.Body.Close()
		if c.keep {
			assert.Equal(t, "Bearer short-lived", f.got.Header.Get("Authorization"), c.typ)
		} else {
			assert.Empty(t, f.got.Header.Get("Authorization"), c.typ)
		}
		assert.Empty(t, f.got.Header.Get("Proxy-Authorization"), "never forwarded")

		f.got = nil
		other, _ := http.NewRequest(http.MethodPost, "https://api.applicationinsights.io/v1/apps/a/query", nil)
		resp, err = rt.RoundTrip(other)
		if resp != nil {
			_ = resp.Body.Close()
		}
		assert.Error(t, err, "another host is refused")
		assert.Nil(t, f.got)
	}
	_, err := ForagerTransportFor(IntegrationObserve, "", nil, "acc", "https://h")
	assert.ErrorContains(t, err, "not saved yet")
}

func TestPhase4_ForagerConfigKeysMatchSchema(t *testing.T) {
	assertForagerKeysInSchema(t, IntegrationObserve, Observe{}.ConfigSchema())
	assertForagerKeysInSchema(t, IntegrationAzureAppInsights, AzureAppInsights{}.ConfigSchema())
	for name, schema := range map[string]core.IntegrationSchema{
		IntegrationObserve: Observe{}.ConfigSchema(), IntegrationAzureAppInsights: AzureAppInsights{}.ConfigSchema(),
	} {
		prop, ok := schema.Properties[ConnectionModeKey]
		require.True(t, ok, name)
		assert.Equal(t, ConnectionModeDirect, prop.Default, name)
		assert.Contains(t, prop.Enum, ConnectionModeVMAgent, name)
	}
	keys, ok := core.ForagerConfigKeys(IntegrationObserve)
	require.True(t, ok)
	assert.Equal(t, []string{"api_token", "auth_type", "customer_id", "domain", "log_dataset_id"}, keys,
		"the password and email are never read for the proxy agent")
}

func TestObserveForagerBaseURL(t *testing.T) {
	got, err := observeForagerBaseURL(map[string]string{ObserveConfigCustomerID: "1234", ObserveConfigDomain: "eu-1.observeinc"})
	require.NoError(t, err)
	assert.Equal(t, "https://1234.eu-1.observeinc.com", got)
	for _, v := range []map[string]string{
		{ObserveConfigCustomerID: "1234"},
		{ObserveConfigCustomerID: "evil.example/x?", ObserveConfigDomain: "observeinc"},
		{ObserveConfigCustomerID: "1234", ObserveConfigDomain: "observeinc/x"},
	} {
		_, err := observeForagerBaseURL(v)
		assert.Error(t, err, "%v", v)
	}
}

// observeFake plays Observe behind the proxy agent: /v1/login mints a new
// access key per call; every other request records its Authorization.
type observeFake struct {
	mu       sync.Mutex
	logins   int
	auths    []string
	reject   string // an access key answered with 401
	lastBody string
}

func (f *observeFake) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	body := ""
	if req.Body != nil {
		b, _ := io.ReadAll(req.Body)
		body = string(b)
	}
	if req.URL.Path == "/v1/login" {
		f.logins++
		f.lastBody = body
		out, _ := json.Marshal(TokenResponse{Token: fmt.Sprintf("ak-%d", f.logins), OK: true})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(out))), Header: http.Header{}, Request: req}, nil
	}
	auth := req.Header.Get("Authorization")
	f.auths = append(f.auths, auth)
	status := http.StatusOK
	if f.reject != "" && strings.HasSuffix(auth, " "+f.reject) {
		status = http.StatusUnauthorized
	}
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: req}, nil
}

func observeTestConfig(t *testing.T, authType string, next http.RoundTripper, keepAuth bool) ObserveConfig {
	t.Helper()
	cfg := ObserveConfig{CustomerID: "1234", Domain: "observeinc", LogDatasetID: "42", AuthType: authType,
		ApiToken: "api-secret", UserEmail: "nb@example.com", UserPassword: "pw", ViaForager: true}
	base, err := url.Parse(Observe{}.BaseURL(cfg))
	require.NoError(t, err)
	strip := []string{"Authorization", "Proxy-Authorization"}
	if keepAuth {
		strip = []string{"Proxy-Authorization"}
	}
	cfg.Transport = foragerRoundTripper{base: base, strip: strip, next: next}
	return cfg
}

func clearObserveAccessKeys(t *testing.T) {
	t.Cleanup(func() {
		observeAccessKeyMu.Lock()
		defer observeAccessKeyMu.Unlock()
		observeAccessKeyCache = map[string]observeAccessKey{}
	})
}

// Through the proxy agent with an API token, no Authorization of ours goes
// on the request: the agent holds the token and applies it.
func TestObserve_APITokenViaForagerSendsNoAuthorization(t *testing.T) {
	inner := &recordingObserveRT{}
	cfg := observeTestConfig(t, observeAuthAPIToken, inner, false)
	cfg.Transport = inner // before the stripping transport: what Do itself sets
	resp, err := Observe{}.Do(cfg, http.MethodPost, Observe{}.BaseURL(cfg)+"/v1/meta/export/query", map[string]string{"Accept": "application/x-ndjson"}, nil, map[string]string{"q": "1"})
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.NotNil(t, inner.got)
	assert.Empty(t, inner.got.Header.Get("Authorization"))
	assert.Equal(t, "application/x-ndjson", inner.got.Header.Get("Accept"))

	_, err = (&Observe{}).GetToken(cfg)
	assert.ErrorIs(t, err, errObserveTokenAppliedByAgent)

	cfg.Transport = nil
	resp, err = Observe{}.Do(cfg, http.MethodGet, Observe{}.BaseURL(cfg)+"/v1/dataset/42", nil, nil, nil)
	if resp != nil {
		_ = resp.Body.Close()
	}
	assert.True(t, errors.Is(err, ErrForagerTransportMissing), "no transport: refuse, never dial")

	// An empty auth_type with a token set is the token, as directly.
	cfg.AuthType = ""
	assert.True(t, cfg.usesAPIToken())
	cfg.ApiToken = ""
	assert.False(t, cfg.usesAPIToken())
}

type recordingObserveRT struct{ got *http.Request }

func (r *recordingObserveRT) RoundTrip(req *http.Request) (*http.Response, error) {
	r.got = req
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: req}, nil
}

// Through the proxy agent with email/password the server logs in through
// the agent once, reuses the access key, and sends it per request; the
// cache is per account and datasource.
func TestObserve_EmailPasswordViaForagerLogsInOnce(t *testing.T) {
	clearObserveAccessKeys(t)
	fake := &observeFake{}
	cfg := observeTestConfig(t, observeAuthEmailPassword, fake, true)
	cfg.TokenCacheScope = "acc-1|int-1"
	query := Observe{}.BaseURL(cfg) + "/v1/meta/export/query"

	for range 2 {
		resp, err := Observe{}.Do(cfg, http.MethodPost, query, nil, nil, map[string]string{"q": "1"})
		require.NoError(t, err)
		_ = resp.Body.Close()
	}
	assert.Equal(t, 1, fake.logins, "the access key is reused")
	assert.Equal(t, []string{"Bearer 1234 ak-1", "Bearer 1234 ak-1"}, fake.auths, "the access key travels per request, never the password")
	assert.Contains(t, fake.lastBody, `"user_password":"pw"`, "the login went through the agent")

	other := cfg
	other.TokenCacheScope = "acc-1|int-2"
	resp, err := Observe{}.Do(other, http.MethodPost, query, nil, nil, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, 2, fake.logins, "another datasource has its own access key")

	otherAccount := cfg
	otherAccount.TokenCacheScope = "acc-2|int-1"
	resp, err = Observe{}.Do(otherAccount, http.MethodPost, query, nil, nil, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, 3, fake.logins, "another account has its own access key")

	// A rejected key is dropped and the request retried once after a login.
	fake.reject = "ak-1"
	fake.auths = nil
	resp, err = Observe{}.Do(cfg, http.MethodPost, query, nil, nil, nil)
	require.NoError(t, err)
	_ = resp.Body.Close()
	assert.Equal(t, http.StatusOK, resp.StatusCode)
	assert.Equal(t, 4, fake.logins)
	assert.Equal(t, []string{"Bearer 1234 ak-1", "Bearer 1234 ak-4"}, fake.auths)
}

// Through the proxy agent, validation checks shape only: it must not dial.
func TestObserve_ValidateViaForager(t *testing.T) {
	values := func(kv ...string) []core.IntegrationConfigValue {
		var out []core.IntegrationConfigValue
		for i := 0; i < len(kv); i += 2 {
			out = append(out, core.IntegrationConfigValue{Name: kv[i], Value: kv[i+1]})
		}
		return vmAgent(out...)
	}
	assert.Empty(t, Observe{}.ValidateConfig(nil, values(ObserveConfigCustomerID, "1234", ObserveConfigDomain, "nb-test-unreachable",
		core.AuthType, observeAuthAPIToken, ObserveApiToken, "t", ObserveConfigLogDatasetID, "42"), "acc"))
	assert.Empty(t, Observe{}.ValidateConfig(nil, values(ObserveConfigCustomerID, "1234", ObserveConfigDomain, "nb-test-unreachable",
		core.AuthType, observeAuthEmailPassword, ObserveConfigUserEmail, "nb@example.com", ObserveConfigUserPassword, "pw"), "acc"))
	errs := Observe{}.ValidateConfig(nil, values(ObserveConfigCustomerID, "1234", ObserveConfigDomain, "nb-test-unreachable",
		core.AuthType, observeAuthEmailPassword, ObserveApiToken, "t"), "acc")
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "user_email and user_password are required")
}

// With an App ID the second host (api.applicationinsights.io) would be
// needed: refused through the proxy agent, at validation and at runtime.
func TestAzureAppInsights_RefusesAppIDViaForager(t *testing.T) {
	errs := AzureAppInsights{}.ValidateConfig(nil, vmAgent(azureConfigValues(map[string]string{
		AppClientID: "client", AppTenantID: "tenant", AzureAppInsightsAppID: "app",
	})...), "acc")
	joined := ""
	for _, e := range errs {
		joined += e.Error() + "\n"
	}
	assert.Contains(t, joined, "set no App ID: through the proxy agent only the Log Analytics workspace API is supported yet")

	_, err := AppInsightsQueryURL(AzureAppInsightsConfig{AzureAppInsightsAppID: "app", LogsWorkbookID: "ws", ViaForager: true})
	assert.ErrorIs(t, err, errAppInsightsAppIDViaForager)
	u, err := AppInsightsQueryURL(AzureAppInsightsConfig{LogsWorkbookID: "ws", ViaForager: true})
	require.NoError(t, err)
	assert.Equal(t, "https://api.loganalytics.io/v1/workspaces/ws/query", u)

	_, err = appInsightsForagerBaseURL(map[string]string{AzureAppInsightsAppID: "app"})
	assert.ErrorIs(t, err, errAppInsightsAppIDViaForager, "the seal refuses it too, even when validation is skipped")
	base, err := appInsightsForagerBaseURL(nil)
	require.NoError(t, err)
	assert.Equal(t, AzureAnalyticsURL, base)
}

// Through the proxy agent the Azure AD token (fetched directly) goes on each
// query, on the pass-through transport; the client secret never does.
func TestAzureAppInsights_PostQueryViaForagerSendsAADToken(t *testing.T) {
	cfg := AzureAppInsightsConfig{AppClientID: "nb-test-client-" + t.Name(), AppSecret: "client-secret", AppTenantID: "tenant",
		LogsWorkbookID: "ws", ViaForager: true}
	key := azureTokenCacheKey(cfg, AzureAnalyticsURL)
	mu.Lock()
	tokenCache[key] = &TokenCacheEntry{Token: &AzureTokenResponse{AccessToken: "aad-1"}, Expiry: time.Now().Add(time.Hour)}
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		delete(tokenCache, key)
		mu.Unlock()
	})

	transport, err := ForagerTransportFor(IntegrationAzureAppInsights, "int-1", nil, "acc", AzureAnalyticsURL)
	require.NoError(t, err)
	f := &fakeForager{}
	rt := transport.(foragerRoundTripper)
	rt.next = f
	cfg.Transport = rt

	queryURL, err := AppInsightsQueryURL(cfg)
	require.NoError(t, err)
	resp, err := AzureAppInsights{}.PostQuery(cfg, AzureAnalyticsURL, queryURL, map[string]string{"query": "AppTraces | take 1"})
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.NotNil(t, f.got)
	assert.Equal(t, "Bearer aad-1", f.got.Header.Get("Authorization"))
	assert.Equal(t, "/v1/workspaces/ws/query", f.got.URL.RequestURI())
	body, _ := io.ReadAll(f.got.Body)
	assert.NotContains(t, string(body), "client-secret")

	cfg.Transport = nil
	resp, err = AzureAppInsights{}.PostQuery(cfg, AzureAnalyticsURL, queryURL, nil)
	if resp != nil {
		_ = resp.Body.Close()
	}
	assert.True(t, errors.Is(err, ErrForagerTransportMissing), "no transport: refuse, never dial")

	invalidateAzureToken(cfg, AzureAnalyticsURL, "stale")
	mu.Lock()
	_, kept := tokenCache[key]
	mu.Unlock()
	assert.True(t, kept, "only the rejected token is dropped")
	invalidateAzureToken(cfg, AzureAnalyticsURL, "aad-1")
	mu.Lock()
	_, kept = tokenCache[key]
	mu.Unlock()
	assert.False(t, kept)
}

// A multi-tenant Azure app shares one client ID across customer tenants. The
// cached token must not cross tenants (or survive a rotated secret): in
// vm_agent mode it would travel through another customer's agent.
func TestAzureTokenCacheKey_ScopedByTenantAndSecret(t *testing.T) {
	a := AzureAppInsightsConfig{AppClientID: "shared-app", AppTenantID: "tenant-a", AppSecret: "secret-a"}
	b := a
	b.AppTenantID = "tenant-b"
	rotated := a
	rotated.AppSecret = "secret-a2"

	ka := azureTokenCacheKey(a, AzureAnalyticsURL)
	assert.NotEqual(t, ka, azureTokenCacheKey(b, AzureAnalyticsURL), "another tenant, same client id")
	assert.NotEqual(t, ka, azureTokenCacheKey(rotated, AzureAnalyticsURL), "a rotated secret")
	assert.NotEqual(t, ka, azureTokenCacheKey(a, AzureApplicationInsightURL), "another resource")
	assert.Equal(t, ka, azureTokenCacheKey(a, AzureAnalyticsURL))
	assert.NotContains(t, ka, "secret-a", "the key never holds the secret")

	mu.Lock()
	tokenCache[ka] = &TokenCacheEntry{Token: &AzureTokenResponse{AccessToken: "token-a"}, Expiry: time.Now().Add(time.Hour)}
	mu.Unlock()
	t.Cleanup(func() {
		mu.Lock()
		delete(tokenCache, ka)
		mu.Unlock()
	})
	got, err := AzureAppInsights{}.GetAzureToken(a, AzureAnalyticsURL)
	require.NoError(t, err)
	assert.Equal(t, "token-a", got.AccessToken)
	mu.Lock()
	_, crossed := tokenCache[azureTokenCacheKey(b, AzureAnalyticsURL)]
	mu.Unlock()
	assert.False(t, crossed, "tenant b has no cached token of its own")
}

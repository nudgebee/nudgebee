package integrations

import (
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations/core"
)

// cannedForager records every request that would reach the forager and
// answers each with the same body.
type cannedForager struct {
	body string
	got  []*http.Request
}

func (f *cannedForager) RoundTrip(req *http.Request) (*http.Response, error) {
	f.got = append(f.got, req)
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(f.body)), Header: http.Header{}, Request: req}, nil
}

// foragerTransportAt is the transport a saved vm_agent integration gets for
// base, with a canned forager behind it. It refuses any other host, so a
// runtime URL that does not start with the datasource's base fails here.
func foragerTransportAt(t *testing.T, base, body string) (http.RoundTripper, *cannedForager) {
	t.Helper()
	u, err := url.Parse(strings.TrimRight(base, "/"))
	require.NoError(t, err)
	f := &cannedForager{body: body}
	return foragerRoundTripper{base: u, next: f}, f
}

// credentialHeaders are every header any of these providers carries a
// credential in; none may travel through the proxy agent.
var credentialHeaders = []string{"Authorization", "API-Key", "X-SF-TOKEN"}

func assertNoCredential(t *testing.T, req *http.Request) {
	t.Helper()
	for _, h := range credentialHeaders {
		assert.Empty(t, req.Header.Values(h), "%s %s carried %s", req.Method, req.URL, h)
	}
}

func TestPhase3_ForagerConfigKeysMatchSchema(t *testing.T) {
	schemas := map[string]core.IntegrationSchema{
		IntegrationNewRelic: NewRelic{}.ConfigSchema(), IntegrationDynatrace: Dynatrace{}.ConfigSchema(),
		IntegrationSplunkO11y: SplunkO11y{}.ConfigSchema(),
	}
	for name, schema := range schemas {
		assertForagerKeysInSchema(t, name, schema)
		prop, ok := schema.Properties[ConnectionModeKey]
		require.True(t, ok, name)
		assert.Equal(t, ConnectionModeDirect, prop.Default, name)
		assert.Equal(t, []any{ConnectionModeDirect, ConnectionModeVMAgent}, prop.Enum, name)
	}
}

func TestNewRelic_ViaForager(t *testing.T) {
	values := vmAgent(
		core.IntegrationConfigValue{Name: NewRelicConfigApiKey, Value: "secret"},
		core.IntegrationConfigValue{Name: NewRelicConfigAccountId, Value: "123"},
		core.IntegrationConfigValue{Name: NewRelicConfigRegion, Value: NewRelicRegionEU},
	)
	cfg, err := newRelicConfigFromValues(values)
	require.NoError(t, err)
	require.True(t, cfg.ViaForager)
	assert.NotContains(t, cfg.Headers(), newRelicAPIKeyHeader)

	_, err = ExecuteNRQL(cfg, "SELECT 1")
	assert.True(t, errors.Is(err, ErrForagerTransportMissing), "no transport: refuse, never dial; got %v", err)

	// The datasource base (the table entry's BaseURL) is where every
	// NerdGraph request goes.
	var f *cannedForager
	cfg.Transport, f = foragerTransportAt(t, newRelicBaseURL(cfg.Region), `{"data":{}}`)
	_, err = ExecuteNRQL(cfg, "SELECT 1")
	require.NoError(t, err)
	_, err = getNewRelicEntityDetails(cfg, "guid-1")
	require.NoError(t, err)
	_, err = getNewRelicIssueDetails(cfg, "issue-1", nil)
	assert.ErrorContains(t, err, "issue not found", "the request went through; the canned reply has no issue")
	require.Len(t, f.got, 3)
	for _, req := range f.got {
		assert.Equal(t, http.MethodPost, req.Method)
		assert.Equal(t, "/graphql", req.URL.RequestURI())
		assertNoCredential(t, req)
	}

	direct, err := newRelicConfigFromValues(values[:3])
	require.NoError(t, err)
	assert.Equal(t, "secret", direct.Headers()[newRelicAPIKeyHeader])

	assert.Empty(t, NewRelic{}.ValidateConfig(nil, values, "acc"), "the agent-side test checks New Relic; validation must not dial it")
	bad := vmAgent(core.IntegrationConfigValue{Name: NewRelicConfigApiKey, Value: "secret"},
		core.IntegrationConfigValue{Name: NewRelicConfigAccountId, Value: "abc"})
	assert.NotEmpty(t, NewRelic{}.ValidateConfig(nil, bad, "acc"))
}

// Through the proxy agent the NerdGraph relationship fetch of the knowledge
// graph reuses the same config, so it is covered by the same transport.
func TestNewRelic_GraphQLPostViaForager(t *testing.T) {
	cfg := NewRelicConfig{APIKey: "secret", AccountID: "1", Region: NewRelicRegionUS, ViaForager: true}
	var f *cannedForager
	cfg.Transport, f = foragerTransportAt(t, newRelicBaseURL(cfg.Region), `{}`)
	resp, err := newRelicGraphQLPost(cfg, "{ actor { user { id } } }")
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.Len(t, f.got, 1)
	assert.Equal(t, "api.newrelic.com", cfg.Transport.(foragerRoundTripper).base.Host)
	assertNoCredential(t, f.got[0])
}

func TestDynatrace_ViaForager(t *testing.T) {
	values := vmAgent(
		core.IntegrationConfigValue{Name: DynatraceConfigApiToken, Value: "secret"},
		// A classic URL: every request must still go to the Grail host.
		core.IntegrationConfigValue{Name: DynatraceConfigBaseUrl, Value: "https://abc123.live.dynatrace.com/"},
	)
	cfg, err := dynatraceConfigFromValues(values)
	require.NoError(t, err)
	require.True(t, cfg.ViaForager)
	assert.NotContains(t, cfg.Headers(nil), "Authorization")

	_, err = ExecuteDQLQuery(cfg, "fetch logs | limit 1")
	assert.True(t, errors.Is(err, ErrForagerTransportMissing), "no transport: refuse, never dial; got %v", err)

	base := dynatraceForagerBaseURL(cfg.BaseURL)
	assert.Equal(t, "https://abc123.apps.dynatrace.com", base)
	assert.Equal(t, base, cfg.PlatformBaseURL())
	var f *cannedForager
	cfg.Transport, f = foragerTransportAt(t, base, `{"state":"SUCCEEDED","result":{"records":[]}}`)
	_, err = ExecuteDQLQuery(cfg, "fetch logs | limit 1")
	require.NoError(t, err)
	_, err = getDynatraceProblemDetails(nil, cfg, "P-1")
	require.NoError(t, err)
	require.Len(t, f.got, 2)
	assert.Equal(t, "/platform/storage/query/v1/query:execute", f.got[0].URL.RequestURI())
	assert.Equal(t, "/platform/classic/environment-api/v2/problems/P-1", f.got[1].URL.RequestURI())
	for _, req := range f.got {
		assertNoCredential(t, req)
	}

	direct, err := dynatraceConfigFromValues(values[:2])
	require.NoError(t, err)
	assert.Equal(t, "Bearer secret", direct.Headers(nil)["Authorization"])
	assert.Equal(t, "https://abc123.live.dynatrace.com", direct.PlatformBaseURL(), "direct mode keeps the configured URL")

	assert.Empty(t, Dynatrace{}.ValidateConfig(nil, values, "acc"), "the agent-side test checks Dynatrace; validation must not dial it")
	bad := vmAgent(core.IntegrationConfigValue{Name: DynatraceConfigApiToken, Value: "secret"},
		core.IntegrationConfigValue{Name: DynatraceConfigBaseUrl, Value: "abc123.apps.dynatrace.com"})
	assert.NotEmpty(t, Dynatrace{}.ValidateConfig(nil, bad, "acc"))
}

func TestSplunkO11y_ViaForager(t *testing.T) {
	cfg := SplunkO11yConnConfig{Realm: "us1", AccessToken: "secret", ViaForager: true}
	_, err := FetchO11yMetricList(cfg, "", 0)
	assert.True(t, errors.Is(err, ErrForagerTransportMissing), "no transport: refuse, never dial; got %v", err)

	var f *cannedForager
	cfg.Transport, f = foragerTransportAt(t, cfg.apiBase(), `{"results":[]}`)
	_, err = FetchO11yMetricList(cfg, "cpu", 10)
	require.NoError(t, err)
	_, err = FetchO11yDimensions(cfg, "", 10)
	require.NoError(t, err)
	_, err = ExecuteO11yTraceQuery(cfg, "", 1, 2, 10)
	require.NoError(t, err)
	_, err = ExecuteO11yLogSearch(cfg, "", 1, 2, 10)
	require.NoError(t, err)
	require.Len(t, f.got, 4)
	for i, path := range []string{SplunkO11yMetricListPath, SplunkO11yDimensionPath, SplunkO11yTracePath, SplunkO11yLogSearchPath} {
		assert.Equal(t, path, f.got[i].URL.Path)
		assertNoCredential(t, f.got[i])
	}

	// SignalFlow streams from stream.<realm>: refused, nothing sent.
	_, _, err = ExecuteSignalFlow(cfg, "data('x').publish()", 1, 2, 0)
	assert.True(t, errors.Is(err, ErrSplunkO11ySignalFlowViaForager))
	assert.Len(t, f.got, 4)

	values := vmAgent(
		core.IntegrationConfigValue{Name: SplunkO11yConfigRealm, Value: "us1"},
		core.IntegrationConfigValue{Name: SplunkO11yConfigAccessToken, Value: "secret"},
	)
	assert.Empty(t, SplunkO11y{}.ValidateConfig(nil, values, "acc"), "the agent-side probe checks the token; validation must not dial it")
	assert.True(t, errors.Is(validateSplunkO11yConnection(cfg), ErrForagerTransportMissing))
}

// The realm becomes part of the API host name, so only a realm name is
// accepted — in both modes, and when the seal is built without validation.
func TestSplunkO11yRealm_OnlyRealmNames(t *testing.T) {
	for _, ok := range []string{"us1", "eu0", "US1"} {
		assert.NoError(t, checkSplunkO11yRealm(ok), ok)
	}
	for _, bad := range []string{"", "x@internal.corp:8443#", "us1.evil.com", "us1/", "us 1"} {
		assert.Error(t, checkSplunkO11yRealm(bad), bad)
	}
	errs := SplunkO11y{}.ValidateConfig(nil, []core.IntegrationConfigValue{
		{Name: SplunkO11yConfigRealm, Value: "x@internal.corp:8443#"}, {Name: SplunkO11yConfigAccessToken, Value: "t"},
	}, "acc")
	require.NotEmpty(t, errs)
	assert.ErrorContains(t, errs[0], "not a realm name")
}

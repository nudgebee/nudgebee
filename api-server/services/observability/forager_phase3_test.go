package observability

import (
	"errors"
	"net/http"
	"testing"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations"
	"nudgebee/services/security"
)

// Through the proxy agent the DQL autocomplete calls go to the agent's one
// host, the Grail platform host, even for a classic .live. URL, and carry no
// token of ours.
func TestDynatraceAutocomplete_ViaForager(t *testing.T) {
	cfg := integrations.DynatraceConfig{APIToken: "secret", BaseURL: "https://abc123.live.dynatrace.com", ViaForager: true}
	_, err := fetchDynatraceMetricListViaAutocomplete(cfg, "")
	assert.True(t, errors.Is(err, integrations.ErrForagerTransportMissing), "no transport: refuse, never dial; got %v", err)

	rt := &recordingRT{}
	cfg.Transport = rt
	_, err = fetchDTMetricDimensionsViaAutocomplete(cfg, "dt.host.cpu.usage")
	require.NoError(t, err)
	require.NotNil(t, rt.got)
	assert.Equal(t, http.MethodPost, rt.got.Method)
	assert.Equal(t, "abc123.apps.dynatrace.com", rt.got.URL.Host)
	assert.Equal(t, "/platform/storage/query/v1/query:autocomplete", rt.got.URL.Path)
	assert.Empty(t, rt.got.Header.Get("Authorization"))
}

// SignalFlow streams from stream.<realm>, which the proxy agent does not
// reach: a metric query says so instead of dialling.
func TestSplunkMetricsQuery_RefusedViaForager(t *testing.T) {
	patches := gomonkey.ApplyFunc(integrations.GetSplunkO11yConfigs,
		func(*security.RequestContext, string) (integrations.SplunkO11yConnConfig, error) {
			return integrations.SplunkO11yConnConfig{Realm: "us1", ViaForager: true, Transport: &recordingRT{}}, nil
		})
	defer patches.Reset()

	_, err := (&SplunkMetricSource{}).FetchMetricsQuery(mockRequestContext(), FetchMetricsRequest{
		AccountId: "acc", Queries: map[string]string{"a": "cpu.utilization"},
	})
	assert.True(t, errors.Is(err, integrations.ErrSplunkO11ySignalFlowViaForager), "got %v", err)
}

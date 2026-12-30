package observability

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/common"
	"nudgebee/services/integrations"
)

// Through the proxy agent every request goes to the transport with no
// credential of ours (the agent applies its own), and a config with no
// transport refuses instead of dialling directly.

func TestOpenObserveRequest_ViaForager(t *testing.T) {
	cfg := integrations.OpenObserveConfig{URL: "https://oo.internal", OrgID: "default", Username: "nb", Password: "p", ViaForager: true}
	_, err := fetchOpenObserveStreamFields(cfg, "default", "logs")
	assert.True(t, errors.Is(err, integrations.ErrForagerTransportMissing), "no transport: refuse, never dial")

	rt := &recordingRT{}
	cfg.Transport = rt
	_, _ = fetchOpenObserveStreamFields(cfg, "default", "logs")
	require.NotNil(t, rt.got)
	assert.Empty(t, rt.got.Header.Get("Authorization"))
	assert.Equal(t, "/api/default/streams/default/schema", rt.got.URL.Path)
	assert.Equal(t, "logs", rt.got.URL.Query().Get("type"))
}

func TestPinotRequest_ViaForager(t *testing.T) {
	cfg := &PinotConfig{Url: "https://pinot.internal:9000", AuthType: "basic", Username: "nb", Password: "p", ViaForager: true}
	resp, err := pinotRequest("GET", cfg.Url+"/schemas/logs", "", cfg)
	if resp != nil {
		_ = resp.Body.Close()
	}
	assert.True(t, errors.Is(err, integrations.ErrForagerTransportMissing), "no transport: refuse, never dial")

	rt := &recordingRT{}
	cfg.Transport = rt
	resp, err = pinotRequest("POST", cfg.Url+"/sql", `{"sql":"select 1"}`, cfg)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.NotNil(t, rt.got)
	assert.Empty(t, rt.got.Header.Get("Authorization"))
	assert.Equal(t, "/sql", rt.got.URL.Path)
}

func TestCubeAPMRequest_ViaForager(t *testing.T) {
	cfg := integrations.CubeAPMConfig{URL: "http://cubeapm.internal:3140", Token: "secret", ViaForager: true}
	_, err := cubeAPMGet(cfg, cfg.URL+"/api/metrics/api/v1/labels", time.Second)
	assert.True(t, errors.Is(err, integrations.ErrForagerTransportMissing), "no transport: refuse, never dial")

	rt := &recordingRT{}
	cfg.Transport = rt
	_, err = cubeAPMPostForm(cfg, cfg.URL+"/api/metrics/api/v1/query", map[string][]string{"query": {"1"}}, time.Second)
	require.NoError(t, err)
	require.NotNil(t, rt.got)
	assert.Empty(t, rt.got.Header.Get("Authorization"))
	assert.Equal(t, "/api/metrics/api/v1/query", rt.got.URL.Path)
}

func TestChronosphereRequest_ViaForager(t *testing.T) {
	cfg := ChronosphereConfig{URL: "https://tenant.chronosphere.io", Token: "secret", ViaForager: true}
	_, err := cfg.requestOptions(map[string]string{})
	assert.True(t, errors.Is(err, integrations.ErrForagerTransportMissing), "no transport: refuse, never dial")

	rt := &recordingRT{}
	cfg.Transport = rt
	opts, err := cfg.requestOptions(map[string]string{"Content-Type": "application/json"})
	require.NoError(t, err)
	resp, err := common.HttpGet(chronosphereMetricsBase(cfg.URL)+"/api/v1/labels", opts...)
	require.NoError(t, err)
	_ = resp.Body.Close()
	require.NotNil(t, rt.got)
	assert.Empty(t, rt.got.Header.Get("Authorization"))
	assert.Equal(t, "/data/metrics/api/v1/labels", rt.got.URL.Path)
}

func TestLogglyRequest_ViaForager(t *testing.T) {
	cfg := integrations.LogglyConfig{Subdomain: "acme", ApiToken: "secret", ViaForager: true}
	url := integrations.Loggly{}.BaseURL(cfg) + "/apiv2/fields"
	_, err := (&LogglySource{}).fetchLogglyFields(mockRequestContext(), url, cfg, nil)
	assert.True(t, errors.Is(err, integrations.ErrForagerTransportMissing), "no transport: refuse, never dial")

	rt := &recordingRT{}
	cfg.Transport = rt
	_, err = (&LogglySource{}).fetchLogglyFields(mockRequestContext(), url, cfg, map[string]string{"from": "-7d"})
	require.NoError(t, err)
	require.NotNil(t, rt.got)
	assert.Empty(t, rt.got.Header.Get("Authorization"))
	assert.Equal(t, "/apiv2/fields", rt.got.URL.Path)
}

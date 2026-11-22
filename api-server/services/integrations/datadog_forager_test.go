package integrations

import (
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
)

func TestDatadog_ForagerConfigKeysMatchSchema(t *testing.T) {
	assertForagerKeysInSchema(t, IntegrationDatadog, Datadog{}.ConfigSchema())
	prop, ok := Datadog{}.ConfigSchema().Properties[ConnectionModeKey]
	require.True(t, ok)
	assert.Equal(t, ConnectionModeDirect, prop.Default)
	assert.Contains(t, prop.Enum, ConnectionModeVMAgent)
}

// The forager datasource's base URL is the one every request starts with.
func TestDatadogBaseURL(t *testing.T) {
	for site, want := range map[string]string{
		"app.datadoghq.com":          "https://app.datadoghq.com",
		"https://us5.datadoghq.com/": "https://us5.datadoghq.com",
		"datadoghq.eu":               "https://app.datadoghq.eu",
	} {
		got, err := datadogBaseURL(map[string]string{DatadogConfigSite: site})
		require.NoError(t, err, site)
		assert.Equal(t, want, got, site)
		cfg, err := datadogConfigFromValues([]core.IntegrationConfigValue{{Name: DatadogConfigSite, Value: site}})
		require.NoError(t, err)
		assert.Equal(t, want, cfg.BaseURL(), "runtime requests use the datasource's base URL")
	}
	_, err := datadogBaseURL(map[string]string{})
	assert.ErrorContains(t, err, "site is required")
	_, err = datadogBaseURL(map[string]string{DatadogConfigSite: "app.datadoghq.com/api"})
	assert.ErrorContains(t, err, "base host only")
}

func datadogVMAgentValues(site string) []core.IntegrationConfigValue {
	return vmAgent(
		core.IntegrationConfigValue{Name: DatadogConfigApiKey, Value: "api-secret"},
		core.IntegrationConfigValue{Name: DatadogConfigAppKey, Value: "app-secret"},
		core.IntegrationConfigValue{Name: DatadogConfigSite, Value: site},
	)
}

// Through the proxy agent no DD-* key is built, a config without its
// transport refuses, and validation does not dial Datadog.
func TestDatadog_ViaForager(t *testing.T) {
	cfg, err := datadogConfigFromValues(datadogVMAgentValues("app.datadoghq.com"))
	require.NoError(t, err)
	assert.True(t, cfg.ViaForager)
	assert.Empty(t, cfg.AuthHeaders())
	_, err = cfg.HTTPOptions()
	assert.True(t, errors.Is(err, ErrForagerTransportMissing))
	_, err = cfg.RequestOptions(nil)
	assert.True(t, errors.Is(err, ErrForagerTransportMissing))

	direct, err := datadogConfigFromValues([]core.IntegrationConfigValue{
		{Name: DatadogConfigApiKey, Value: "api-secret"}, {Name: DatadogConfigAppKey, Value: "app-secret"},
	})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"DD-API-KEY": "api-secret", "DD-APPLICATION-KEY": "app-secret"}, direct.AuthHeaders())

	// 127.0.0.1:1 refuses connections: a validation that dialled would fail.
	assert.Empty(t, Datadog{}.ValidateConfig(nil, datadogVMAgentValues("127.0.0.1:1"), "acc"))
	errs := Datadog{}.ValidateConfig(nil, vmAgent(core.IntegrationConfigValue{Name: DatadogConfigSite, Value: "127.0.0.1:1"}), "acc")
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "required")
}

// A request through the transport carries no credential of ours, and only
// the path under the base URL reaches the forager.
func TestDatadog_TransportSendsNoDDHeaders(t *testing.T) {
	cfg, err := datadogConfigFromValues(datadogVMAgentValues("app.datadoghq.com"))
	require.NoError(t, err)
	rt, f := newTestForagerRT(t, cfg.BaseURL())
	cfg.Transport = rt

	sc := security.NewRequestContextForTenantAdmin("tenant-1", slog.Default(), nil, nil)
	_, _, err = getDatadogMonitorDetails(sc, cfg, "42")
	require.NoError(t, err)
	require.NotNil(t, f.got)
	assert.Equal(t, "/api/v1/monitor/42", f.got.URL.RequestURI())
	assert.Empty(t, f.got.Header.Get("DD-API-KEY"))
	assert.Empty(t, f.got.Header.Get("DD-APPLICATION-KEY"))
	assert.Equal(t, "application/json", f.got.Header.Get("Content-Type"))
}

// A next-page link Datadog returns, on whatever host, is put back on the base URL.
func TestDatadogOnBase(t *testing.T) {
	cfg := DatadogConfig{Site: "app.datadoghq.com"}
	got, err := datadogOnBase(cfg, "https://api.datadoghq.com/api/v2/incidents?page%5Boffset%5D=100&page%5Bsize%5D=100")
	require.NoError(t, err)
	assert.Equal(t, "https://app.datadoghq.com/api/v2/incidents?page%5Boffset%5D=100&page%5Bsize%5D=100", got)
	got, err = datadogOnBase(cfg, "/api/v2/incidents?page%5Boffset%5D=200")
	require.NoError(t, err)
	assert.Equal(t, "https://app.datadoghq.com/api/v2/incidents?page%5Boffset%5D=200", got)
}

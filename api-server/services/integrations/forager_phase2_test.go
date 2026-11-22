package integrations

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations/core"
)

func TestPhase2_ForagerConfigKeysMatchSchema(t *testing.T) {
	for name, schema := range map[string]core.IntegrationSchema{
		"openobserve": OpenObserve{}.ConfigSchema(), "pinot": Pinot{}.ConfigSchema(), "cubeapm": CubeAPM{}.ConfigSchema(),
		"chronosphere": Chronosphere{}.ConfigSchema(), "loggly": Loggly{}.ConfigSchema(), "solarwinds": SolarWinds{}.ConfigSchema(),
	} {
		assertForagerKeysInSchema(t, name, schema)
		prop, ok := schema.Properties[ConnectionModeKey]
		require.True(t, ok, name)
		assert.Equal(t, ConnectionModeDirect, prop.Default, name)
		assert.Equal(t, []any{ConnectionModeDirect, ConnectionModeVMAgent}, prop.Enum, name)
	}
}

// The proxy agent's datasource base URL is the one the runtime builds its
// requests against; the forager transport refuses any other host.
func TestPhase2_ForagerBaseURLs(t *testing.T) {
	for _, tc := range []struct {
		name   string
		fn     func(map[string]string) (string, error)
		values map[string]string
		want   string
	}{
		{"openobserve: a pasted browser URL", openObserveForagerBaseURL,
			map[string]string{"openobserve_url": " https://oo.example.com/web/logs?org=a "}, "https://oo.example.com"},
		{"cubeapm: http without a port gets the query port", cubeAPMForagerBaseURL,
			map[string]string{"cubeapm_url": "http://cubeapm.observability.svc"}, "http://cubeapm.observability.svc:3140"},
		{"cubeapm: https is left alone", cubeAPMForagerBaseURL,
			map[string]string{"cubeapm_url": "https://cubeapm.example.com/"}, "https://cubeapm.example.com"},
		{"chronosphere: the tenant root", chronosphereForagerBaseURL,
			map[string]string{"chronosphere_url": "https://tenant.chronosphere.io/explorer"}, "https://tenant.chronosphere.io"},
		{"loggly: from the subdomain", logglyForagerBaseURL,
			map[string]string{"subdomain": "acme"}, "https://acme.loggly.com"},
		{"solarwinds: from the data center", solarWindsForagerBaseURL,
			map[string]string{"data_center": "eu-01"}, "https://api.eu-01.cloud.solarwinds.com"},
		{"solarwinds: the default data center", solarWindsForagerBaseURL, nil, "https://api.na-01.cloud.solarwinds.com"},
	} {
		got, err := tc.fn(tc.values)
		require.NoError(t, err, tc.name)
		assert.Equal(t, tc.want, got, tc.name)
	}

	for name, fn := range map[string]func(map[string]string) (string, error){
		"openobserve": openObserveForagerBaseURL, "cubeapm": cubeAPMForagerBaseURL, "chronosphere": chronosphereForagerBaseURL,
	} {
		_, err := fn(nil)
		assert.ErrorContains(t, err, "is required", name)
	}
	_, err := logglyForagerBaseURL(map[string]string{"subdomain": "acme.example.com/x"})
	assert.Error(t, err, "a subdomain cannot name another host")
	_, err = solarWindsForagerBaseURL(map[string]string{"data_center": "xx-99"})
	assert.ErrorContains(t, err, "invalid data center")
}

// Through the proxy agent: the connection test and the stream notes do not
// dial, no credential header is built, and a config with no transport
// refuses instead of dialling directly.
func TestOpenObserve_ViaForager(t *testing.T) {
	values := vmAgent(
		core.IntegrationConfigValue{Name: "openobserve_url", Value: unreachableURL},
		core.IntegrationConfigValue{Name: "openobserve_org_id", Value: "default"},
		core.IntegrationConfigValue{Name: "openobserve_username", Value: "nb"},
		core.IntegrationConfigValue{Name: "openobserve_password", Value: "p"},
	)
	assert.Empty(t, OpenObserve{}.ValidateConfig(nil, values, "acc"))
	assert.True(t, errors.Is(OpenObserve{}.TestConnection(nil, values, "acc"), ErrForagerTransportMissing))
	assert.Nil(t, OpenObserve{}.ConnectionNotes(nil, values, "acc"))

	cfg := OpenObserveConfig{Username: "nb", Password: "p", ViaForager: true}
	assert.NotContains(t, cfg.Headers("application/json"), "Authorization")
	assert.Equal(t, "application/json", cfg.Headers("application/json")["Content-Type"])
	_, err := cfg.HTTPOptions()
	assert.True(t, errors.Is(err, ErrForagerTransportMissing))

	assert.Equal(t, "Basic bmI6cA==", OpenObserveConfig{Username: "nb", Password: "p"}.Headers("")["Authorization"])
}

func TestPinot_ViaForager(t *testing.T) {
	values := vmAgent(
		core.IntegrationConfigValue{Name: "pinot_url", Value: unreachableURL},
		core.IntegrationConfigValue{Name: "pinot_table", Value: "logs"},
		core.IntegrationConfigValue{Name: "pinot_timestamp_col", Value: "ts"},
		core.IntegrationConfigValue{Name: "pinot_message_col", Value: "msg"},
		core.IntegrationConfigValue{Name: "auth_type", Value: "basic"},
		core.IntegrationConfigValue{Name: "username", Value: "nb"},
		core.IntegrationConfigValue{Name: "password", Value: "p"},
	)
	assert.Empty(t, Pinot{}.ValidateConfig(nil, values, "acc"), "the agent-side test fetches the schema; validation must not dial Pinot")
	errs := Pinot{}.ValidateConfig(nil, vmAgent(core.IntegrationConfigValue{Name: "pinot_url", Value: unreachableURL}), "acc")
	assert.NotEmpty(t, errs, "required fields are still checked")

	res, err := listPinotColumns(nil, map[string]any{
		"pinot_url": unreachableURL, "pinot_table": "logs", ConnectionModeKey: ConnectionModeVMAgent,
	})
	require.NoError(t, err)
	assert.Empty(t, res.Options)
	assert.Contains(t, res.Message, "proxy agent")
}

func TestCubeAPM_ViaForager(t *testing.T) {
	values := vmAgent(
		core.IntegrationConfigValue{Name: "cubeapm_url", Value: unreachableURL},
		core.IntegrationConfigValue{Name: "cubeapm_token", Value: "secret"},
	)
	assert.True(t, errors.Is(CubeAPM{}.TestConnection(nil, values, "acc"), ErrForagerTransportMissing))
	notes := CubeAPM{}.ConnectionNotes(nil, values, "acc")
	require.Len(t, notes, 1, "the admin API is not probed through the proxy agent")
	assert.Contains(t, notes[0], "not available through the proxy agent")

	cfg := CubeAPMConfig{Token: "secret", ViaForager: true}
	assert.NotContains(t, cfg.RequestHeaders("application/x-www-form-urlencoded"), "Authorization")
	_, err := cfg.HTTPOptions()
	assert.True(t, errors.Is(err, ErrForagerTransportMissing))

	assert.Equal(t, "Bearer secret", CubeAPMConfig{Token: "secret"}.RequestHeaders("")["Authorization"])
}

func TestChronosphere_ValidateViaForager(t *testing.T) {
	values := vmAgent(
		core.IntegrationConfigValue{Name: "chronosphere_url", Value: unreachableURL},
		core.IntegrationConfigValue{Name: "chronosphere_token", Value: "secret"},
	)
	assert.Empty(t, Chronosphere{}.ValidateConfig(nil, values, "acc"), "the agent-side test probes Chronosphere; validation must not dial it")
	errs := Chronosphere{}.ValidateConfig(nil, vmAgent(core.IntegrationConfigValue{Name: "chronosphere_url", Value: unreachableURL}), "acc")
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "chronosphere_token is required")
}

func TestLoggly_ViaForager(t *testing.T) {
	values := vmAgent(
		core.IntegrationConfigValue{Name: LogglySubdomain, Value: "acme"},
		core.IntegrationConfigValue{Name: LogglyApiToken, Value: "secret"},
	)
	assert.Empty(t, Loggly{}.ValidateConfig(nil, values, "acc"), "the agent-side test probes Loggly; validation must not dial it")
	bad := vmAgent(
		core.IntegrationConfigValue{Name: LogglySubdomain, Value: "acme.example.com"},
		core.IntegrationConfigValue{Name: LogglyApiToken, Value: "secret"},
	)
	assert.Len(t, Loggly{}.ValidateConfig(nil, bad, "acc"), 1, "the subdomain shape is still checked")

	cfg := LogglyConfig{Subdomain: "acme", ApiToken: "secret", ViaForager: true}
	assert.NotContains(t, cfg.Headers(), "Authorization")
	_, err := cfg.HTTPOptions()
	assert.True(t, errors.Is(err, ErrForagerTransportMissing))
	assert.Equal(t, "Bearer secret", LogglyConfig{ApiToken: "secret"}.Headers()["Authorization"])
}

func TestSolarWinds_ViaForager(t *testing.T) {
	values := vmAgent(
		core.IntegrationConfigValue{Name: SolarWindsConfigAPIToken, Value: "secret"},
		core.IntegrationConfigValue{Name: SolarWindsConfigDataCenter, Value: SolarWindsDataCenterEU01},
	)
	assert.Empty(t, SolarWinds{}.ValidateConfig(nil, values, "acc"), "the agent-side test probes SolarWinds; validation must not dial it")
	bad := vmAgent(
		core.IntegrationConfigValue{Name: SolarWindsConfigAPIToken, Value: "secret"},
		core.IntegrationConfigValue{Name: SolarWindsConfigDataCenter, Value: "xx-99"},
	)
	errs := SolarWinds{}.ValidateConfig(nil, bad, "acc")
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "invalid data center")

	base := SolarWindsAPIBaseURL(SolarWindsDataCenterEU01)
	_, _, err := DoSolarWindsGET(SolarWindsAuth{Token: "secret", ViaForager: true}, base, "/v1/metrics", nil)
	assert.True(t, errors.Is(err, ErrForagerTransportMissing), "no transport: refuse, never dial")

	rt, f := newTestForagerRT(t, base)
	_, status, err := DoSolarWindsGET(SolarWindsAuth{Token: "secret", ViaForager: true, Transport: rt}, base, "/v1/metrics", map[string]string{"pageSize": "1"})
	require.NoError(t, err)
	assert.Equal(t, 200, status)
	require.NotNil(t, f.got)
	assert.Equal(t, "/v1/metrics?pageSize=1", f.got.URL.RequestURI())
	assert.Empty(t, f.got.Header.Get("Authorization"), "the agent applies its own token")

	a := SolarWindsAuth{ViaForager: true, integrationID: "int-a"}
	assert.NotEqual(t, a.OrgKey(), SolarWindsAuth{ViaForager: true, integrationID: "int-b"}.OrgKey(),
		"per-organisation caches stay apart with no token to scope them")
	assert.Equal(t, "tok", SolarWindsAuth{Token: "tok"}.OrgKey())
}

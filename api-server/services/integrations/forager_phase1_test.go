package integrations

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations/core"
)

// An address nothing listens on: a config that wrongly dials directly fails
// with a connection error instead of passing.
const unreachableURL = "http://127.0.0.1:1"

func vmAgent(values ...core.IntegrationConfigValue) []core.IntegrationConfigValue {
	return append(values, core.IntegrationConfigValue{Name: ConnectionModeKey, Value: ConnectionModeVMAgent})
}

func TestIsViaForager(t *testing.T) {
	assert.True(t, IsViaForager(vmAgent()))
	assert.False(t, IsViaForager(nil), "rows saved before the mode existed are direct")
	assert.False(t, IsViaForager([]core.IntegrationConfigValue{{Name: ConnectionModeKey, Value: ConnectionModeDirect}}))
}

func TestForagerTransportFor(t *testing.T) {
	_, err := ForagerTransportFor("ES", "", nil, "acc", "https://es:9200")
	assert.ErrorContains(t, err, "not saved yet")
	_, err = ForagerTransportFor("ES", "int-1", nil, "", "https://es:9200")
	assert.ErrorContains(t, err, "account_id is required")
	rt, err := ForagerTransportFor("ES", "int-1", nil, "acc", "https://es:9200")
	require.NoError(t, err)
	assert.Equal(t, "es:9200", rt.(foragerRoundTripper).base.Host)
}

func TestPhase1_ForagerConfigKeysMatchSchema(t *testing.T) {
	assertForagerKeysInSchema(t, "jaeger", Jaeger{}.ConfigSchema())
	assertForagerKeysInSchema(t, "es", Elasticsearch{}.ConfigSchema())
	assertForagerKeysInSchema(t, "splunk_enterprise", SplunkEnterprise{}.ConfigSchema())
	for name, schema := range map[string]core.IntegrationSchema{
		"jaeger": Jaeger{}.ConfigSchema(), "es": Elasticsearch{}.ConfigSchema(), "splunk_enterprise": SplunkEnterprise{}.ConfigSchema(),
	} {
		prop, ok := schema.Properties[ConnectionModeKey]
		require.True(t, ok, name)
		assert.Equal(t, ConnectionModeDirect, prop.Default, name)
		assert.Contains(t, prop.Enum, ConnectionModeVMAgent, name)
	}
}

// Through the proxy agent: no credential header is built, and a config with
// no transport refuses instead of dialling directly.
func TestJaeger_ViaForager(t *testing.T) {
	cfg, err := jaegerConfigFromValues(vmAgent(
		core.IntegrationConfigValue{Name: "jaeger_query_url", Value: unreachableURL},
		core.IntegrationConfigValue{Name: "jaeger_api_token", Value: "secret"},
	))
	require.NoError(t, err)
	assert.True(t, cfg.ViaForager)
	assert.NotContains(t, cfg.Headers(), "Authorization")
	_, err = cfg.HTTPOptions()
	assert.True(t, errors.Is(err, ErrForagerTransportMissing))

	direct, err := jaegerConfigFromValues([]core.IntegrationConfigValue{{Name: "jaeger_api_token", Value: "secret"}})
	require.NoError(t, err)
	assert.Equal(t, "Bearer secret", direct.Headers()["Authorization"])

	assert.Empty(t, Jaeger{}.ValidateConfig(nil, vmAgent(core.IntegrationConfigValue{Name: "jaeger_query_url", Value: unreachableURL}), "acc"),
		"the agent-side test probes Jaeger; validation must not dial it")
}

func TestSplunkEnterprise_ViaForager(t *testing.T) {
	values := vmAgent(
		core.IntegrationConfigValue{Name: SplunkEnterpriseConfigURL, Value: unreachableURL},
		core.IntegrationConfigValue{Name: SplunkEnterpriseConfigToken, Value: "secret"},
	)
	cfg, err := splunkEnterpriseConfigFromValues(values)
	require.NoError(t, err)
	assert.True(t, cfg.ViaForager)
	assert.Empty(t, cfg.AuthHeaders())
	_, err = cfg.HTTPOptions()
	assert.True(t, errors.Is(err, ErrForagerTransportMissing))
	assert.True(t, errors.Is(SplunkEnterprise{}.TestConnection(nil, values, "acc"), ErrForagerTransportMissing))
}

func TestElasticsearch_ValidateViaForager(t *testing.T) {
	base := []core.IntegrationConfigValue{
		{Name: "url", Value: unreachableURL}, {Name: "username", Value: "nb"}, {Name: "password", Value: "p"},
	}
	assert.Empty(t, Elasticsearch{}.ValidateConfig(nil, vmAgent(base...), "acc"), "must not dial the cluster")
	cognito := vmAgent(
		core.IntegrationConfigValue{Name: "url", Value: unreachableURL}, core.IntegrationConfigValue{Name: "auth_type", Value: "cognito"},
		core.IntegrationConfigValue{Name: "username", Value: "u"}, core.IntegrationConfigValue{Name: "password", Value: "p"},
		core.IntegrationConfigValue{Name: "region", Value: "r"}, core.IntegrationConfigValue{Name: "user_pool_id", Value: "x"},
		core.IntegrationConfigValue{Name: "identity_pool_id", Value: "x"}, core.IntegrationConfigValue{Name: "app_client_id", Value: "x"},
	)
	errs := Elasticsearch{}.ValidateConfig(nil, cognito, "acc")
	require.Len(t, errs, 1)
	assert.Contains(t, errs[0].Error(), "cognito")
}

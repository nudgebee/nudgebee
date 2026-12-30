package alertrule

import (
	"testing"

	"nudgebee/services/security"

	"github.com/agiledragon/gomonkey/v2"
	"github.com/stretchr/testify/assert"
)

// An integration reached through the proxy agent (connection_mode=vm_agent)
// has no alert-rule path through it yet: these getters refuse instead of
// handing back a connection that would be dialled from this process.
func TestAlertRuleConfigs_RefuseViaForager(t *testing.T) {
	p := gomonkey.NewPatches()
	defer p.Reset()
	p.ApplyFunc(listIntegrationConfigValuesAndID,
		func(_ *security.RequestContext, _, integrationType, _ string) ([]integrationConfigValue, string, error) {
			return []integrationConfigValue{
				{Name: "cubeapm_url", Value: "http://cubeapm.internal:3140"},
				{Name: "chronosphere_url", Value: "https://tenant.chronosphere.io"},
				{Name: "chronosphere_token", Value: "secret"},
				{Name: "api_token", Value: "secret"},
				{Name: "data_center", Value: "na-01"},
				{Name: "connection_mode", Value: "vm_agent"},
			}, "int-1", nil
		})

	_, err := getCubeAPMConfigs(nil, "acc-1")
	assert.ErrorContains(t, err, "cubeapm alert rules are not available through the proxy agent")
	_, _, err = getChronosphereConfigs(nil, "acc-1")
	assert.ErrorContains(t, err, "chronosphere alert rules are not available through the proxy agent")
	_, err = getSolarWindsConfigs(nil, "acc-1")
	assert.ErrorContains(t, err, "solarwinds alert rules are not available through the proxy agent")
}

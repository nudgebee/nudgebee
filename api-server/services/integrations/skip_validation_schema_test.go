package integrations

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations/core"
)

// A save may skip validation only when it leaves every testable field as saved,
// so a field guarded by ValidateConfig must be testable, along with any field
// that decides whether the guard runs.
func TestGuardedFieldsAreTestable(t *testing.T) {
	guarded := map[string][]string{
		IntegrationSlackWebhook:      {SlackWebhookConfigURL},
		IntegrationGoogleChatWebhook: {GoogleChatWebhookConfigURL},
		IntegrationMsTeamsWebhook:    {MsTeamsWebhookConfigURL},
		IntegrationLLMGateway:        {"provider", "base_url", "endpoint"},
		IntegrationMCP:               {"url"},
	}
	for integrationType, fields := range guarded {
		integration, ok := core.GetIntegration(integrationType)
		require.True(t, ok, integrationType)
		props := integration.ConfigSchema().Properties
		for _, field := range fields {
			assert.True(t, props[field].IsTestable, "%s.%s must be testable", integrationType, field)
		}
	}
}

// Creates are always validated now, including the ones the UI and the Slack
// backfill send with skip_validation. Their payloads must still pass.
func TestSkipRequestingCreatesStillValidate(t *testing.T) {
	cases := map[string][]core.IntegrationConfigValue{
		IntegrationSlack: {
			{Name: "default_channel_id", Value: "C0123"},
			{Name: "default_channel_name", Value: "alerts"},
		},
		IntegrationMsTeams: {
			{Name: "default_team_id", Value: "team"},
			{Name: "default_channel_id", Value: "channel"},
		},
		IntegrationGoogleChatSpace: {
			{Name: "is_default", Value: "true"},
		},
	}
	for integrationType, values := range cases {
		integration, ok := core.GetIntegration(integrationType)
		require.True(t, ok, integrationType)
		assert.Empty(t, integration.ConfigSchema().Required, "%s: no required fields", integrationType)
		assert.Empty(t, integration.ValidateConfig(nil, values, ""), "%s: payload validates", integrationType)
	}
}

package alertrule

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestBuildSplunkDetector_CarriesNotifications(t *testing.T) {
	notifications := []map[string]any{{"type": "Webhook", "credentialId": "cred-1"}}
	d := buildSplunkDetector(AlertRuleConfig{Name: "CPU detector", Query: "detect(when(A > 1)).publish()", Enabled: true}, notifications)

	rules, ok := d["rules"].([]map[string]interface{})
	require.True(t, ok)
	require.Len(t, rules, 1)
	assert.Equal(t, notifications, rules[0]["notifications"])
	assert.Equal(t, "CPU detector", d["name"], "the detector name is the alert the webhook keys events on")
}

func TestParseSplunkWebhookIntegrations_MatchesOnToken(t *testing.T) {
	body := []byte(`{"count": 5, "results": [
		{"id": "mine", "type": "Webhook", "enabled": true, "url": "https://nb.example.com/api/webhooks/splunk-observability?token=tok-a"},
		{"id": "other-account", "type": "Webhook", "enabled": true, "url": "https://nb.example.com/api/webhooks/splunk-observability?token=tok-z"},
		{"id": "disabled", "type": "Webhook", "enabled": false, "url": "https://nb.example.com/api/webhooks/splunk-observability?token=tok-a"},
		{"id": "no-token", "type": "Webhook", "enabled": true, "url": "https://nb.example.com/api/webhooks/splunk-observability"},
		{"id": "slack", "type": "Slack", "enabled": true}
	]}`)

	page, err := parseSplunkWebhookIntegrations(body, []string{"tok-a", "tok-b"})
	require.NoError(t, err)
	assert.Equal(t, []string{"mine"}, page.ids)
	assert.Equal(t, 5, page.returned)
	assert.Equal(t, 5, page.count)
}

func TestParseSplunkWebhookIntegrations_RejectsNonJSON(t *testing.T) {
	_, err := parseSplunkWebhookIntegrations([]byte("<html>"), []string{"tok-a"})
	assert.Error(t, err)
}

func TestParseSplunkDetectorNotifications_KeepsTheRulesNotifications(t *testing.T) {
	body := []byte(`{"id": "DET-1", "rules": [
		{"detectLabel": "Nudgebee Alert", "notifications": [{"type": "Webhook", "credentialId": "cred-1"}, {"type": "Email", "email": "oncall@example.com"}]}
	]}`)
	got, err := parseSplunkDetectorNotifications(body)
	require.NoError(t, err)
	assert.Equal(t, []map[string]any{
		{"type": "Webhook", "credentialId": "cred-1"},
		{"type": "Email", "email": "oncall@example.com"},
	}, got)
}

func TestParseSplunkDetectorNotifications_NoRulesIsEmptyNotNull(t *testing.T) {
	got, err := parseSplunkDetectorNotifications([]byte(`{"id": "DET-1"}`))
	require.NoError(t, err)
	assert.NotNil(t, got, "an empty list serialises as [], not null")
	assert.Empty(t, got)

	_, err = parseSplunkDetectorNotifications([]byte("<html>"))
	assert.Error(t, err)
}

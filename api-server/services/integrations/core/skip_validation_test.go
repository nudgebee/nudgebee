package core

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestTestableFieldChanged(t *testing.T) {
	schema := IntegrationSchema{Properties: map[string]IntegrationSchemaProperty{
		"url":              {IsTestable: true},
		"default_provider": {},
	}}
	stored := []IntegrationConfigValue{{Name: "url", Value: "https://a.example"}}

	cases := []struct {
		name   string
		sent   []IntegrationConfigValue
		stored []IntegrationConfigValue
		want   bool
	}{
		{"nothing sent", nil, stored, false},
		{"testable field unchanged", []IntegrationConfigValue{{Name: "url", Value: "https://a.example"}}, stored, false},
		{"unchanged apart from whitespace", []IntegrationConfigValue{{Name: " url ", Value: " https://a.example "}}, stored, false},
		{"testable field changed", []IntegrationConfigValue{{Name: "url", Value: "http://10.0.0.1"}}, stored, true},
		{"testable field cleared", []IntegrationConfigValue{{Name: "url", Value: ""}}, stored, true},
		{"testable field set where none was saved", []IntegrationConfigValue{{Name: "url", Value: "https://a.example"}}, nil, true},
		{"empty value where none was saved", []IntegrationConfigValue{{Name: "url", Value: ""}}, nil, false},
		{"only a non-testable field changed", []IntegrationConfigValue{{Name: "default_provider", Value: "true"}}, stored, false},
		{"field not in schema", []IntegrationConfigValue{{Name: "llm_tier_fast", Value: "x"}}, stored, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, testableFieldChanged(schema, tc.sent, tc.stored))
		})
	}
}

func TestOverlayOnStored(t *testing.T) {
	stored := []IntegrationConfigValue{
		{Name: "provider", Value: "openai"},
		{Name: "base_url", Value: "http://169.254.169.254"},
	}
	sent := []IntegrationConfigValue{{Name: "provider", Value: "custom"}}

	got := overlayOnStored(stored, sent)

	assert.ElementsMatch(t, []IntegrationConfigValue{
		{Name: "provider", Value: "custom"},
		{Name: "base_url", Value: "http://169.254.169.254"},
	}, got)
	assert.Equal(t, []IntegrationConfigValue{{Name: "provider", Value: "custom"}}, sent, "sent must not be modified")
}

func TestMatchesSavedKind(t *testing.T) {
	cases := []struct {
		name                                    string
		integrationType, source, savedType, src string
		want                                    bool
	}{
		{"same type and source", "slack_webhook", "user", "slack_webhook", "user", true},
		{"type differs only in case", "es", "user", "ES", "user", true},
		{"blank source reads as user", "slack_webhook", "", "slack_webhook", "user", true},
		{"another type", "google_chat_webhook", "user", "slack_webhook", "user", false},
		{"another source", "ES", "agent", "ES", "user", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, matchesSavedKind(tc.integrationType, tc.source, tc.savedType, tc.src))
		})
	}
}

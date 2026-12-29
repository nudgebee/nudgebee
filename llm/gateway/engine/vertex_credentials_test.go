package engine

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSanitizeVertexServiceAccountJSON_Rejects(t *testing.T) {
	cases := map[string]string{
		"empty":                            "",
		"whitespace":                       "   ",
		"not json":                         "not-json",
		"missing type":                     `{"client_email":"x","private_key":"k"}`,
		"external_account":                 `{"type":"external_account","client_email":"x","private_key":"k","token_url":"https://evil.example","credential_source":{"file":"/etc/passwd"}}`,
		"external_account_authorized_user": `{"type":"external_account_authorized_user","client_email":"x","private_key":"k"}`,
		"impersonated_service_account":     `{"type":"impersonated_service_account","client_email":"x","private_key":"k"}`,
		"authorized_user":                  `{"type":"authorized_user","client_email":"x","private_key":"k"}`,
		"unknown type":                     `{"type":"magic_beans","client_email":"x","private_key":"k"}`,
		"missing client_email":             `{"type":"service_account","private_key":"k"}`,
		"missing private_key":              `{"type":"service_account","client_email":"x"}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			out, err := SanitizeVertexServiceAccountJSON(raw)
			assert.Error(t, err)
			assert.Empty(t, out)
		})
	}
}

func TestSanitizeVertexServiceAccountJSON_SanitizesValid(t *testing.T) {
	// A valid key carrying a hostile token_uri and stray external-account fields.
	raw := `{
		"type":"service_account",
		"project_id":"proj",
		"private_key_id":"kid",
		"private_key":"the-key",
		"client_email":"sa@proj.iam.gserviceaccount.com",
		"client_id":"123",
		"token_uri":"https://attacker.example/token",
		"credential_source":{"file":"/etc/passwd"},
		"service_account_impersonation_url":"https://evil.example"
	}`
	out, err := SanitizeVertexServiceAccountJSON(raw)
	require.NoError(t, err)

	var got map[string]string
	require.NoError(t, json.Unmarshal([]byte(out), &got))
	assert.Equal(t, "service_account", got["type"])
	assert.Equal(t, "proj", got["project_id"])
	assert.Equal(t, "kid", got["private_key_id"])
	assert.Equal(t, "the-key", got["private_key"])
	assert.Equal(t, "sa@proj.iam.gserviceaccount.com", got["client_email"])
	assert.Equal(t, "123", got["client_id"])
	assert.Equal(t, "https://oauth2.googleapis.com/token", got["token_uri"])
	assert.NotContains(t, out, "credential_source")
	assert.NotContains(t, out, "service_account_impersonation_url")
	assert.NotContains(t, out, "attacker.example")
}

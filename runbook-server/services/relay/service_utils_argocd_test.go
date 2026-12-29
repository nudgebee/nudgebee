package relay

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"nudgebee/runbook/services/integrations"
)

func TestBuildArgoCDFlags(t *testing.T) {
	const base = "--server $ARGOCD_SERVER --auth-token $ARGOCD_AUTH_TOKEN"
	tests := []struct {
		name   string
		values []integrations.IntegrationConfigValue
		want   string
	}{
		{name: "insecure unset skips verification", values: nil, want: base + " --insecure"},
		{name: "insecure false still skips verification", values: []integrations.IntegrationConfigValue{{Name: "insecure", Value: "false"}}, want: base + " --insecure"},
		{name: "insecure true skips verification", values: []integrations.IntegrationConfigValue{{Name: "insecure", Value: "true"}}, want: base + " --insecure"},
		{name: "timeout is not passed to the cli", values: []integrations.IntegrationConfigValue{{Name: "timeout", Value: "60"}}, want: base + " --insecure"},
		{name: "grpc web and config file", values: []integrations.IntegrationConfigValue{{Name: "grpc_web", Value: "true"}, {Name: "config_file_path", Value: "/tmp/argocd.yaml"}}, want: base + " --insecure --grpc-web --config /tmp/argocd.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := append([]integrations.IntegrationConfigValue{{Name: "auth_method", Value: "token"}}, tt.values...)
			assert.Equal(t, tt.want, buildArgoCDFlags(values))
		})
	}
}

// A password-auth integration (the default here) logs in to the configured
// server first and passes no --server or --auth-token of its own.
func TestArgoCDLoginPasswordAuth(t *testing.T) {
	values := []integrations.IntegrationConfigValue{{Name: "grpc_web", Value: "true"}, {Name: "password_key_in_secret", Value: "ARGO_PW"}}
	assert.Equal(t, "--insecure --grpc-web", buildArgoCDFlags(values))
	login, err := argoCDLogin(values)
	assert.NoError(t, err)
	assert.Equal(t, `argocd login "$ARGOCD_SERVER" --username "$ARGOCD_USERNAME" --password "$ARGO_PW" --insecure --grpc-web > /dev/null && `, login)

	login, err = argoCDLogin([]integrations.IntegrationConfigValue{{Name: "auth_method", Value: "token"}})
	assert.NoError(t, err)
	assert.Empty(t, login)

	_, err = argoCDLogin([]integrations.IntegrationConfigValue{{Name: "server_key_in_secret", Value: "X$(id)"}})
	assert.Error(t, err)
}

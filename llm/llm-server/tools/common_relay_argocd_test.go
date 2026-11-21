package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"nudgebee/llm/tools/core"
)

func TestBuildArgoCDFlags(t *testing.T) {
	const base = "--server $ARGOCD_SERVER --auth-token $ARGOCD_AUTH_TOKEN"
	tests := []struct {
		name   string
		values []core.ToolConfigValue
		want   string
	}{
		{name: "insecure unset skips verification", values: nil, want: base + " --insecure"},
		{name: "insecure false still skips verification", values: []core.ToolConfigValue{{Name: "insecure", Value: "false"}}, want: base + " --insecure"},
		{name: "insecure true skips verification", values: []core.ToolConfigValue{{Name: "insecure", Value: "true"}}, want: base + " --insecure"},
		{name: "timeout is not passed to the cli", values: []core.ToolConfigValue{{Name: "timeout", Value: "60"}}, want: base + " --insecure"},
		{name: "grpc web and config file", values: []core.ToolConfigValue{{Name: "grpc_web", Value: "true"}, {Name: "config_file_path", Value: "/tmp/argocd.yaml"}}, want: base + " --insecure --grpc-web --config /tmp/argocd.yaml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, buildArgoCDFlags(tt.values))
		})
	}
}

func TestArgoCDLoginPasswordAuth(t *testing.T) {
	values := []core.ToolConfigValue{{Name: "auth_method", Value: "password"}, {Name: "grpc_web", Value: "true"}, {Name: "server_key_in_secret", Value: "ARGO_URL"}}
	assert.Equal(t, "--insecure --grpc-web", buildArgoCDFlags(values))
	login, err := argoCDLogin(values)
	assert.NoError(t, err)
	assert.Equal(t, `argocd login "$ARGO_URL" --username "$ARGOCD_USERNAME" --password "$ARGOCD_PASSWORD" --insecure --grpc-web > /dev/null && `, login)

	login, err = argoCDLogin(nil)
	assert.NoError(t, err)
	assert.Empty(t, login, "token auth needs no login")

	_, err = argoCDLogin([]core.ToolConfigValue{{Name: "auth_method", Value: "password"}, {Name: "username_key_in_secret", Value: "U\"; id; \""}})
	assert.Error(t, err, "a key name must not reach the shell unless it is a plain variable name")
}

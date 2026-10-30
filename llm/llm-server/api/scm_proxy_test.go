package api

import (
	"context"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"
	"nudgebee/llm/workspace"
)

var (
	ghAcme = &workspace.ScmBinding{Tool: "github_execute", Config: "acme"}
	glAcme = &workspace.ScmBinding{Tool: "gitlab_execute", Config: "acme"}
)

// scmToken mints a real execution token and binds it to an integration, as
// commandEnv does for a gh/glab command.
func scmToken(t *testing.T, scm *workspace.ScmClaims) string {
	t.Helper()
	config.Config.LlmServerJwtSecret = "test-secret"
	security.SetTenantIdCacheForTest("scm-workspace", "scm-tenant")
	stubTenantAccounts(t, "scm-workspace")
	raw, err := workspace.ExecutionToken(security.NewRequestContextForTenantAccountAdmin("scm-tenant", "user", []string{"scm-workspace"}), "scm-workspace", "", "", time.Minute)
	require.NoError(t, err)
	if scm == nil {
		return raw
	}
	claims := &workspace.WorkspaceTokenClaims{}
	_, err = jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return []byte("test-secret"), nil })
	require.NoError(t, err)
	claims.Scm = scm
	signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte("test-secret"))
	require.NoError(t, err)
	return signed
}

func TestScmDialControlRefusesLocalAddresses(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:443", "[::1]:443", "169.254.169.254:80", "0.0.0.0:443", "[fe80::1]:443", "224.0.0.1:443"} {
		assert.Error(t, scmDialControl("tcp", addr, nil), addr)
	}
	for _, addr := range []string{"10.0.0.5:443", "192.168.1.10:443", "140.82.112.3:443"} {
		assert.NoError(t, scmDialControl("tcp", addr, nil), addr, "private ranges stay allowed for on-prem GitHub Enterprise and GitLab")
	}
}

func TestScmUpstreamKnowsSelfHostedServers(t *testing.T) {
	cfg := func(url string) toolcore.ToolConfig {
		return toolcore.ToolConfig{Values: []toolcore.ToolConfigValue{{Name: "url", Value: url}, {Name: "password", Value: "tok"}}}
	}
	for url, public := range map[string]bool{
		"": true, "https://api.github.com": true, "api.github.com": true, "https://github.com": true,
		"https://ghe.example.com": false, "ghe.example.com/api/v3": false,
	} {
		up, err := githubUpstream(context.Background(), cfg(url))
		require.NoError(t, err, url)
		assert.Equal(t, public, up.publicHost, url)
		assert.Equal(t, "tok", up.token)
	}
	for url, public := range map[string]bool{"": true, "https://gitlab.com": true, "gitlab.com": true, "https://gitlab.example.com": false} {
		up, err := gitlabUpstream(cfg(url))
		require.NoError(t, err, url)
		assert.Equal(t, public, up.publicHost, url)
	}
	_, err := gitlabUpstream(toolcore.ToolConfig{})
	assert.Error(t, err, "an integration without a token is not used")
}

package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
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

// A bee given Read on one of two GitHub integrations (G2) gets only G2's
// credential at the proxy: the token's binding names an entry by name and the
// proxy checks the bee's grant on it by id. A person's command is not checked
// here, and a token minted before it carried entry grants reaches no entry.
func TestResolveScmUpstreamHonoursAnEntryOnlyBeeToken(t *testing.T) {
	config.Config.LlmServerJwtSecret = "test-secret"
	security.SetTenantIdCacheForTest("scm-workspace", "scm-tenant")
	stubTenantAccounts(t, "scm-workspace")
	schema := toolcore.ToolConfigSchema{ConfigSource: toolcore.ToolConfigSourceTicket, ConfigType: "github"}
	data, err := json.Marshal([]toolcore.ToolConfig{
		{Id: "entry-g1", Name: "gh-one", Schema: schema, Values: []toolcore.ToolConfigValue{{Name: "password", Value: "tok-1"}}},
		{Id: "entry-g2", Name: "gh-two", Schema: schema, Values: []toolcore.ToolConfigValue{{Name: "password", Value: "tok-2"}}},
	})
	require.NoError(t, err)
	key := "list_tool_configs:scm-workspace:" + tools.ToolExecuteGithubCliCommand
	require.NoError(t, common.CacheSet(toolcore.CacheNamespaceLlmToolConfig, key, data))
	t.Cleanup(func() { _ = common.CacheDelete(toolcore.CacheNamespaceLlmToolConfig, key) })

	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"scm-tenant","UserId":"bee","AccountIds":["scm-workspace"],"ScopedIntegrationPermissions":{"entry-g2":{"integrations.github:Read":true}}}`), &sc))
	person := security.NewRequestContext(context.Background(), &sc, slog.Default(), nil, nil)
	bee := security.WithGrantScopedRun(person)

	resolve := func(ctx *security.RequestContext, name string, withoutEntryGrants bool) (*scmUpstream, error) {
		raw, err := workspace.ExecutionToken(ctx, "scm-workspace", "", "", time.Minute)
		require.NoError(t, err)
		claims := &workspace.WorkspaceTokenClaims{}
		_, err = jwt.ParseWithClaims(raw, claims, func(*jwt.Token) (any, error) { return []byte("test-secret"), nil })
		require.NoError(t, err)
		claims.Scm = &workspace.ScmClaims{Github: &workspace.ScmBinding{Tool: tools.ToolExecuteGithubCliCommand, Config: name}}
		if withoutEntryGrants {
			claims.Grants.ScopedIntegrationPermissions = nil
		}
		signed, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString([]byte("test-secret"))
		require.NoError(t, err)
		proxyCtx, verified, err := authorizeScmToken(httptest.NewRequest(http.MethodGet, "/", nil), signed)
		require.NoError(t, err)
		return resolveScmUpstream(proxyCtx, verified, workspace.ScmProviderGithub, verified.Scm.Github)
	}

	up, err := resolve(bee, "gh-two", false)
	require.NoError(t, err)
	assert.Equal(t, "tok-2", up.token)

	_, err = resolve(bee, "gh-one", false)
	require.ErrorContains(t, err, "permission denied")
	assert.ErrorContains(t, err, "integrations.github:Read")

	up, err = resolve(person, "gh-one", false)
	require.NoError(t, err, "a person's command is not checked at the proxy")
	assert.Equal(t, "tok-1", up.token)

	_, err = resolve(bee, "gh-two", true)
	assert.ErrorContains(t, err, "permission denied", "a token without entry grants reaches no entry")
}

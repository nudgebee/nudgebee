package tools

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
	"nudgebee/llm/workspace"
)

// TestMain turns the SCM proxy off for this package's tests: with it on (the
// default), every shell and remediation call looks up the account's
// GitHub/GitLab integrations in the database, which unit tests do not have.
// The SCM proxy tests turn it on themselves.
// TestMain runs the package with SCM workspace off and with cross-account access
// on, as a tenant with no flag row has it; tests of the turned-off path stub it
// themselves.
func TestMain(m *testing.M) {
	config.Config.LlmServerWorkspaceScmEnabled = false
	restore := common.StubCrossAccountReader(func(string) (bool, error) { return true, nil })
	code := m.Run()
	restore()
	os.Exit(code)
}

func TestScmProxyEnvGrantsWritesOnlyToApprovedWrites(t *testing.T) {
	gh := &core.ToolConfig{Name: "acme-github"}
	for requestType, want := range map[core.ToolRequestType]string{
		core.ToolRequestTypeCreate: "true",
		core.ToolRequestTypeUpdate: "true",
		core.ToolRequestTypeDelete: "true",
		core.ToolRequestTypeRead:   "false",
		"":                         "false", // called outside the planner's approval gate
		"unknown":                  "false",
	} {
		env := scmProxyEnv(core.NbToolContext{RequestType: requestType}, gh, nil)
		assert.Equal(t, map[string]string{
			workspace.ENV_NB_SCM_GITHUB_TOOL:   ToolExecuteGithubCliCommand,
			workspace.ENV_NB_SCM_GITHUB_CONFIG: "acme-github",
			workspace.ENV_NB_SCM_WRITE:         want,
		}, env, "no token is ever in the env (%s)", requestType)
	}
}

func withScmProxy(t *testing.T, enabled bool) {
	t.Helper()
	prev := config.Config.LlmServerWorkspaceScmEnabled
	config.Config.LlmServerWorkspaceScmEnabled = enabled
	t.Cleanup(func() { config.Config.LlmServerWorkspaceScmEnabled = prev })
}

// #41077: scripts that call gh (Python subprocess, f-strings, heredocs with an
// apostrophe) were missed by the command matcher and ran with no credentials.
// Through the proxy every shell command is bound, whatever it looks like, and
// only the command's own execution token ever enters the pod.
func TestShellBindsEveryCommandToTheScmProxy(t *testing.T) {
	const account = "scm-shell-every-command"
	cacheShellTargets(t, account, ToolExecuteGithubCliCommand, []core.ToolConfig{{Name: "acme-github", Values: []core.ToolConfigValue{{Name: "password", Value: "ghp_example"}}}})
	cacheShellTargets(t, account, ToolExecuteGitlabCliCommand, []core.ToolConfig{{Name: "acme-gitlab", Values: []core.ToolConfigValue{{Name: "password", Value: "glpat-example"}}}})
	commands := map[string]string{
		"direct gh":            "gh pr list --repo o/r",
		"python subprocess":    "python3 - <<'EOF'\nimport subprocess\nsubprocess.run([\"gh\", \"api\", \"repos/o/r/pulls\"])\nEOF",
		"python f-string":      "python3 -c \"import os; os.system(f'gh api repos/o/r/pulls?page={1}')\"",
		"heredoc + apostrophe": "cat > /tmp/x.sh <<EOF\n# Let's page through PRs\ngh api repos/o/r/pulls\nEOF\nsh /tmp/x.sh",
		"gh and glab":          "gh pr list --repo o/r && glab mr list",
		"no scm at all":        "ls -la",
	}
	sc := security.NewRequestContextForTenantAccountAdmin("tenant", "user", []string{account})

	withScmProxy(t, true)
	for name, command := range commands {
		capture := &targetWorkspaceCapture{}
		tool := ShellTool{AccountId: account, workspaceManager: capture}
		ctx := core.NewNbToolContext(sc, tool, account, "user", "conversation", "message", "agent", "", nil, "", core.NBQueryConfig{}, "call")
		_, err := tool.Call(ctx, core.NBToolCallRequest{Command: command})
		require.NoError(t, err, name)
		assert.Equal(t, "acme-github", capture.env[workspace.ENV_NB_SCM_GITHUB_CONFIG], name)
		assert.Equal(t, "acme-gitlab", capture.env[workspace.ENV_NB_SCM_GITLAB_CONFIG], name)
		assert.Equal(t, "false", capture.env[workspace.ENV_NB_SCM_WRITE], "%s: not an approved write", name)
		for _, k := range []string{"GITHUB_TOKEN", "GH_TOKEN", "GITLAB_TOKEN"} {
			assert.NotContains(t, capture.env, k, "%s: no real token in the env", name)
		}
	}

	withScmProxy(t, false)
	capture := &targetWorkspaceCapture{}
	tool := ShellTool{AccountId: account, workspaceManager: capture}
	ctx := core.NewNbToolContext(sc, tool, account, "user", "conversation", "message", "agent", "", nil, "", core.NBQueryConfig{}, "call")
	_, err := tool.Call(ctx, core.NBToolCallRequest{Command: "ls -la"})
	require.NoError(t, err)
	assert.NotContains(t, capture.env, workspace.ENV_NB_SCM_GITHUB_CONFIG, "with the proxy off nothing changes: commands without gh get nothing")
	assert.NotContains(t, capture.env, "GITHUB_TOKEN")
}

func TestScmProxiedOnlyForGithubComAndGitlabCom(t *testing.T) {
	prev := config.Config.LlmServerWorkspaceScmEnabled
	t.Cleanup(func() { config.Config.LlmServerWorkspaceScmEnabled = prev })
	cfg := func(url string) *core.ToolConfig {
		return &core.ToolConfig{Name: "acme", Values: []core.ToolConfigValue{{Name: "url", Value: url}, {Name: "password", Value: "tok"}}}
	}

	config.Config.LlmServerWorkspaceScmEnabled = true
	for url, want := range map[string]bool{"": true, "https://api.github.com": true, "api.github.com": true, "https://github.com/": true, "https://ghe.example.com/api/v3": false} {
		assert.Equal(t, want, scmProxied(cfg(url), ToolExecuteGithubCliCommand), "github "+url)
	}
	for url, want := range map[string]bool{"": true, "https://gitlab.com": true, "gitlab.com": true, "https://gitlab.example.com": false} {
		assert.Equal(t, want, scmProxied(cfg(url), ToolExecuteGitlabCliCommand), "gitlab "+url)
	}
	assert.False(t, scmProxied(nil, ToolExecuteGithubCliCommand))

	config.Config.LlmServerWorkspaceScmEnabled = false
	assert.False(t, scmProxied(cfg(""), ToolExecuteGithubCliCommand), "flag off: nothing goes through the proxy")

	config.Config.LlmServerWorkspaceScmEnabled = true
	prevRuntime := config.Config.LlmServerWorkspaceRuntime
	t.Cleanup(func() { config.Config.LlmServerWorkspaceRuntime = prevRuntime })
	config.Config.LlmServerWorkspaceRuntime = "docker"
	assert.False(t, scmProxied(cfg(""), ToolExecuteGithubCliCommand), "Docker workspaces have no proxy CA: the token is passed as before")
	assert.False(t, scmProxied(cfg(""), ToolExecuteGitlabCliCommand), "Docker workspaces have no proxy CA: the token is passed as before")
}

// beeContext is a bee's run in tenant t on account with the given
// SecurityContext wire fields.
func beeContext(t *testing.T, account string, fields map[string]any) *security.RequestContext {
	t.Helper()
	fields["TenantId"], fields["UserId"], fields["AccountIds"] = "t", "bee", []string{account}
	raw, err := json.Marshal(fields)
	require.NoError(t, err)
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal(raw, &sc))
	return security.WithGrantScopedRun(security.NewRequestContext(t.Context(), &sc, nil, nil, nil))
}

// A bee's command is bound to the GitHub entry it holds a grant for, never to
// one it may not use; a person with two entries and no pick gets none, as before.
func TestBeeCommandIsBoundOnlyToAGitHubEntryItMayUse(t *testing.T) {
	const account = "scm-bee-entries"
	schema := GithubCliTool{}.ConfigSchema(nil)
	cacheShellTargets(t, account, ToolExecuteGithubCliCommand, []core.ToolConfig{
		{Id: "entry-g1", Name: "gh-one", Schema: schema},
		{Id: "entry-g2", Name: "gh-two", Schema: schema},
	})
	entryOnG2 := map[string]any{"ScopedIntegrationPermissions": map[string]any{"entry-g2": map[string]bool{"integrations.github:Read": true}}}

	bee := beeContext(t, account, entryOnG2)
	got, err := resolveScmToolConfig(core.NbToolContext{Ctx: bee, AccountId: account}, account, ToolExecuteGithubCliCommand)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Equal(t, "entry-g2", got.Id)

	got, err = resolveScmToolConfig(core.NbToolContext{Ctx: beeContext(t, account, map[string]any{})}, account, ToolExecuteGithubCliCommand)
	require.NoError(t, err)
	assert.Nil(t, got, "a bee without a github grant is bound to nothing")

	person := security.NewRequestContext(t.Context(), bee.GetSecurityContext(), nil, nil, nil)
	got, err = resolveScmToolConfig(core.NbToolContext{Ctx: person}, account, ToolExecuteGithubCliCommand)
	require.NoError(t, err)
	assert.Nil(t, got, "two entries and no pick stay ambiguous for a person")
}

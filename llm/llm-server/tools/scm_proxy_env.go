package tools

import (
	"log/slog"
	"net/url"
	"strconv"
	"strings"

	"nudgebee/llm/config"
	"nudgebee/llm/tools/core"
	"nudgebee/llm/workspace"
)

// scmProxyEnabled reports whether gh/glab go through llm-server's SCM proxy
// instead of receiving the integration's token (#41852).
func scmProxyEnabled() bool {
	return config.Config.LlmServerWorkspaceScmEnabled
}

// scmProxied reports whether a GitHub/GitLab integration goes through the
// proxy: the flag is on and the integration is github.com or gitlab.com.
// A self-hosted server keeps receiving its token as before until the proxy
// can sign certificates for its name.
func scmProxied(cfg *core.ToolConfig, toolName string) bool {
	if !scmProxyEnabled() || cfg == nil {
		return false
	}
	var apiUrl string
	public := []string{"gitlab.com"}
	if toolName == ToolExecuteGithubCliCommand {
		_, apiUrl, _ = GithubConfigFields(*cfg)
		public = []string{"github.com", "api.github.com"}
	} else {
		apiUrl, _ = GitlabConfigFields(*cfg)
	}
	apiUrl = strings.TrimSpace(apiUrl)
	if apiUrl == "" {
		return true
	}
	if !strings.Contains(apiUrl, "://") {
		apiUrl = "https://" + apiUrl
	}
	u, err := url.Parse(apiUrl)
	if err != nil {
		return false
	}
	for _, host := range public {
		if strings.EqualFold(u.Hostname(), host) {
			return true
		}
	}
	return false
}

// scmProxyEnv marks a command's env so the workspace binds its execution token
// to these integrations (either may be nil) and points gh/glab at the SCM
// proxy. Over REST, the proxy lets the command change something only when the
// approval gate classified the call as a write and it passed the gate; GraphQL
// is passed through for now.
func scmProxyEnv(nbRequestContext core.NbToolContext, github, gitlab *core.ToolConfig) map[string]string {
	env := map[string]string{
		workspace.ENV_NB_SCM_WRITE: strconv.FormatBool(isApprovedWrite(nbRequestContext.RequestType)),
	}
	if github != nil {
		env[workspace.ENV_NB_SCM_GITHUB_TOOL] = ToolExecuteGithubCliCommand
		env[workspace.ENV_NB_SCM_GITHUB_CONFIG] = github.Name
	}
	if gitlab != nil {
		env[workspace.ENV_NB_SCM_GITLAB_TOOL] = ToolExecuteGitlabCliCommand
		env[workspace.ENV_NB_SCM_GITLAB_CONFIG] = gitlab.Name
	}
	return env
}

// scmProxyEnvForCommand binds every free-form workspace command (shell,
// remediation) to the account's GitHub and GitLab integrations that go
// through the proxy, whatever the command looks like: a script that calls gh
// gets the same access as a direct gh call (#41077). Only the command's
// short-lived execution token enters the pod, so binding commands that never
// call gh hands out nothing new. githubBound/gitlabBound say which provider
// was bound, so the caller can keep the old path for a self-hosted one.
func scmProxyEnvForCommand(nbRequestContext core.NbToolContext, accountId string) (env map[string]string, githubBound, gitlabBound bool) {
	github, err := resolveScmToolConfig(nbRequestContext, accountId, ToolExecuteGithubCliCommand)
	if err != nil {
		slog.Warn("scm proxy: github integration lookup failed", "account_id", accountId, "error", err)
	}
	gitlab, err := resolveScmToolConfig(nbRequestContext, accountId, ToolExecuteGitlabCliCommand)
	if err != nil {
		slog.Warn("scm proxy: gitlab integration lookup failed", "account_id", accountId, "error", err)
	}
	if !scmProxied(github, ToolExecuteGithubCliCommand) {
		github = nil
	}
	if !scmProxied(gitlab, ToolExecuteGitlabCliCommand) {
		gitlab = nil
	}
	if github == nil && gitlab == nil {
		return nil, false, false
	}
	return scmProxyEnv(nbRequestContext, github, gitlab), github != nil, gitlab != nil
}

func isApprovedWrite(t core.ToolRequestType) bool {
	switch t {
	case core.ToolRequestTypeCreate, core.ToolRequestTypeUpdate, core.ToolRequestTypeDelete:
		return true
	}
	return false
}

package workspace

import (
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"nudgebee/llm/config"
)

// gh and glab in a workspace command run against llm-server's SCM proxy
// instead of holding the integration's token (#41852). The tool marks its env
// with the integrations the command may use; commandEnv consumes the markers,
// binds the command's execution token to them and points gh/glab at the proxy
// with that token. The markers never reach the pod.
const (
	ENV_NB_SCM_GITHUB_TOOL   = "NB_SCM_GITHUB_TOOL"
	ENV_NB_SCM_GITHUB_CONFIG = "NB_SCM_GITHUB_CONFIG"
	ENV_NB_SCM_GITLAB_TOOL   = "NB_SCM_GITLAB_TOOL"
	ENV_NB_SCM_GITLAB_CONFIG = "NB_SCM_GITLAB_CONFIG"
	ENV_NB_SCM_WRITE         = "NB_SCM_WRITE"

	// Read by the workspace image's gh/glab/git wrappers: the proxy URL with
	// the command's token, the CA that signs the proxy's certificates, and
	// the hosts git sends through the proxy.
	ENV_NB_SCM_PROXY_URL = "NB_SCM_PROXY_URL"
	ENV_NB_SCM_CA        = "NB_SCM_CA"
	ENV_NB_SCM_GIT_HOSTS = "NB_SCM_GIT_HOSTS"

	ScmProviderGithub = "github"
	ScmProviderGitlab = "gitlab"

	// workspaceProxyCADir is where workspace pods mount the proxy's CA
	// certificate.
	workspaceProxyCADir = "/etc/nudgebee/workspace-proxy"
	workspaceProxyCAKey = "ca.crt"
)

// ScmBinding names one integration: the tool whose configs hold it, and the
// config's name.
type ScmBinding struct {
	Tool   string `json:"tool"`
	Config string `json:"config"`
}

// ScmClaims bind an execution token to the GitHub and/or GitLab integration a
// command may use. Write is true only for a call that passed the write
// approval gate.
type ScmClaims struct {
	Github *ScmBinding `json:"github,omitempty"`
	Gitlab *ScmBinding `json:"gitlab,omitempty"`
	Write  bool        `json:"write,omitempty"`
}

// Binding returns the integration bound for provider, or nil.
func (c *ScmClaims) Binding(provider string) *ScmBinding {
	if c == nil {
		return nil
	}
	switch provider {
	case ScmProviderGithub:
		return c.Github
	case ScmProviderGitlab:
		return c.Gitlab
	}
	return nil
}

// WorkspaceProxyTLSHost is the host[:port] gh and glab are pointed at: the configured
// host, else llm-server's own host with the proxy port. The proxy's
// certificate is issued for this name.
func WorkspaceProxyTLSHost() string {
	if h := strings.TrimSpace(config.Config.LlmServerWorkspaceProxyTLSHost); h != "" {
		return h
	}
	host := "llm-server"
	if u, err := url.Parse(config.Config.LlmServerUrl); err == nil && u.Hostname() != "" {
		host = u.Hostname()
	}
	return net.JoinHostPort(host, strconv.Itoa(config.Config.LlmServerWorkspaceProxyTLSPort))
}

// takeScmClaims removes the SCM markers from env and returns the claims they
// describe, or nil when the command is not bound to any integration.
func takeScmClaims(env map[string]string) (*ScmClaims, error) {
	binding := func(toolKey, configKey string) (*ScmBinding, error) {
		tool, hasTool := env[toolKey]
		cfg, hasConfig := env[configKey]
		delete(env, toolKey)
		delete(env, configKey)
		if !hasTool && !hasConfig {
			return nil, nil
		}
		if tool == "" || cfg == "" {
			return nil, fmt.Errorf("workspace: incomplete scm proxy binding")
		}
		return &ScmBinding{Tool: tool, Config: cfg}, nil
	}
	github, err := binding(ENV_NB_SCM_GITHUB_TOOL, ENV_NB_SCM_GITHUB_CONFIG)
	if err != nil {
		return nil, err
	}
	gitlab, err := binding(ENV_NB_SCM_GITLAB_TOOL, ENV_NB_SCM_GITLAB_CONFIG)
	if err != nil {
		return nil, err
	}
	write := env[ENV_NB_SCM_WRITE] == "true"
	delete(env, ENV_NB_SCM_WRITE)
	if github == nil && gitlab == nil {
		return nil, nil
	}
	return &ScmClaims{Github: github, Gitlab: gitlab, Write: write}, nil
}

// addScmEnv sends gh, glab and git through the workspace proxy, which adds
// the integration's credential (#41852). The workspace image's wrappers for
// those three tools read NB_SCM_PROXY_URL and route only their own traffic
// through it, trusting NB_SCM_CA for it; everything else in the command goes
// out directly. The wrapper, not this env, gives gh/glab the command's token as
// GH_TOKEN/GITLAB_TOKEN (so they run signed in; the proxy replaces it): a pod
// whose image has no wrapper yet then runs gh anonymously instead of sending
// the token to GitHub. A bound provider's own
// token is never set, and a stray one from the caller is removed; a provider
// that is not bound (a self-hosted server) keeps what the caller set.
func addScmEnv(env map[string]string, claims *ScmClaims, token string) {
	if claims == nil {
		return
	}
	if claims.Github != nil {
		for _, k := range []string{"GH_TOKEN", "GITHUB_TOKEN", "GH_ENTERPRISE_TOKEN", "GITHUB_ENTERPRISE_TOKEN", "GH_HOST"} {
			delete(env, k)
		}
	}
	if claims.Gitlab != nil {
		for _, k := range []string{"GITLAB_TOKEN", "GITLAB_HOST"} {
			delete(env, k)
		}
	}
	env[ENV_NB_SCM_PROXY_URL] = "https://nb:" + token + "@" + WorkspaceProxyTLSHost()
	env[ENV_NB_SCM_CA] = workspaceProxyCADir + "/" + workspaceProxyCAKey
	var gitHosts []string
	if claims.Github != nil {
		env["GH_NO_UPDATE_NOTIFIER"] = "1"
		env["GH_PROMPT_DISABLED"] = "1"
		gitHosts = append(gitHosts, "github.com")
	}
	if claims.Gitlab != nil {
		env["GLAB_SEND_TELEMETRY"] = "false"
		env["GLAB_CHECK_UPDATE"] = "false"
		gitHosts = append(gitHosts, "gitlab.com")
	}
	env[ENV_NB_SCM_GIT_HOSTS] = strings.Join(gitHosts, " ")
}

// scrubToken masks the command's execution token in its output: the token is
// in the command's env, so `env` or `printenv` would otherwise print it.
func scrubToken(output, token string) string {
	if len(token) < 16 {
		return output
	}
	return strings.ReplaceAll(output, token, "[REDACTED]")
}

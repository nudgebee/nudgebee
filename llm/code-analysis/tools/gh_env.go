package tools

import (
	"net/url"
	"os/exec"
	"strings"
)

// GHTokenEnv returns the environment entries that authenticate gh with token
// against the repository checked out in repoDir. gh reads GITHUB_TOKEN only
// for github.com; a GitHub Enterprise Server needs GH_ENTERPRISE_TOKEN, and
// GH_HOST points gh at it when a command runs outside the clone. An Enterprise
// token is never set as GITHUB_TOKEN, so gh cannot send it to github.com.
func GHTokenEnv(repoDir, token string) []string {
	if token == "" {
		return nil
	}
	host := githubRemoteHost(repoDir)
	if host == "github.com" {
		return []string{"GITHUB_TOKEN=" + token}
	}
	return []string{"GH_ENTERPRISE_TOKEN=" + token, "GH_HOST=" + host}
}

// githubRemoteHost is the GitHub server the clone in repoDir is on:
// "github.com" for a public remote, or when there is no clone or no origin.
func githubRemoteHost(repoDir string) string {
	switch host := gitRemoteHost(repoDir); host {
	case "", "www.github.com":
		return "github.com"
	default:
		return host
	}
}

// gitRemoteHost is the lower-case host of origin in repoDir, or "".
func gitRemoteHost(repoDir string) string {
	return remoteURLHost(gitOriginURL(repoDir))
}

// gitOriginURL is origin's URL in repoDir, or "".
func gitOriginURL(repoDir string) string {
	if repoDir == "" {
		return ""
	}
	out, err := exec.Command("git", "-C", repoDir, "remote", "get-url", "origin").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// remoteURLHost reads the host from an http(s), ssh:// or scp-like
// git@host:org/repo remote, dropping any credentials in it. An ssh port is
// dropped too: it is not the port the server's web and API answer on.
func remoteURLHost(remote string) string {
	if !strings.Contains(remote, "://") {
		if at := strings.LastIndex(remote, "@"); at >= 0 {
			remote = remote[at+1:]
		}
		host, _, ok := strings.Cut(remote, ":")
		if !ok {
			return ""
		}
		return strings.ToLower(host)
	}
	parsed, err := url.Parse(remote)
	if err != nil {
		return ""
	}
	if parsed.Scheme == "ssh" {
		return strings.ToLower(parsed.Hostname())
	}
	return strings.ToLower(parsed.Host)
}

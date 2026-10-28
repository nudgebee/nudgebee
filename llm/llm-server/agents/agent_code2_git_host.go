package agents

import (
	"net/url"
	"strings"
)

// gitRepoHost returns the lower-case hostname a repository URL points at, or ""
// for a bare "org/repo" or anything unparseable. It reads https/http/ssh URLs,
// scp-style "git@host:org/repo" and a scheme-less "host/org/repo". The port is
// dropped: a server's ssh and https ports differ but it is one integration.
func gitRepoHost(repoURL string) string {
	u := strings.TrimSpace(repoURL)
	if u == "" {
		return ""
	}
	if !strings.Contains(u, "://") {
		if i := strings.Index(u, ":"); i > 0 && !strings.Contains(u[:i], "/") {
			host := u[:i] // scp-style [user@]host:path
			if at := strings.LastIndex(host, "@"); at >= 0 {
				host = host[at+1:]
			}
			return canonicalGitHost(host)
		}
		// "api.github.com" (a stored url) and "github.com/acme/app" name a
		// host; "my.group/app" is a bare GitLab group path, since group
		// names may contain dots.
		parts := strings.Split(strings.Trim(u, "/"), "/")
		if len(parts) == 2 || !strings.Contains(parts[0], ".") {
			return "" // bare org/repo
		}
		u = "https://" + u
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return canonicalGitHost(parsed.Hostname())
}

// canonicalGitHost folds github.com's API and www aliases into github.com, the
// host repo URLs use, so a credential stored as "api.github.com" matches.
func canonicalGitHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	// GitHub Enterprise Cloud with data residency: API on api.<org>.ghe.com,
	// repositories on <org>.ghe.com.
	if strings.HasPrefix(host, "api.") && strings.HasSuffix(host, ".ghe.com") {
		return strings.TrimPrefix(host, "api.")
	}
	switch host {
	case "api.github.com", "www.github.com":
		return "github.com"
	case "www.gitlab.com":
		return "gitlab.com"
	}
	return host
}

// credentialHost is the server a git integration authenticates against. An
// integration saved before its form had a URL field stores none, which means
// the provider's public service.
func credentialHost(cred GitCredentials) string {
	if strings.TrimSpace(cred.Url) == "" {
		if cred.Provider == "gitlab" {
			return "gitlab.com"
		}
		return "github.com"
	}
	return gitRepoHost(cred.Url)
}

// credentialsOnHost keeps the credentials whose server is host.
func credentialsOnHost(creds []GitCredentials, host string) []GitCredentials {
	var out []GitCredentials
	for _, cred := range creds {
		if credentialHost(cred) == host {
			out = append(out, cred)
		}
	}
	return out
}

// providerForRepoHost is the provider of the integrations on repoURL's server,
// or "" when none is there, the repo has no host, or that server has both a
// GitHub and a GitLab integration (then the caller's URL heuristic decides).
func providerForRepoHost(creds []GitCredentials, repoURL string) string {
	host := gitRepoHost(repoURL)
	if host == "" {
		return ""
	}
	provider := ""
	for _, cred := range credentialsOnHost(creds, host) {
		if provider != "" && cred.Provider != provider {
			return ""
		}
		provider = cred.Provider
	}
	return provider
}

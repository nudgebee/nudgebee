package tools

import "strings"

// GLabTokenEnv returns the environment entries that authenticate glab with
// token against the repository checked out in repoDir. glab knows only
// gitlab.com unless GITLAB_HOST names the server, and refuses to act on a
// clone whose origin is a self-hosted GitLab without it (#42615).
func GLabTokenEnv(repoDir, token string) []string {
	if token == "" {
		return nil
	}
	env := []string{"GITLAB_TOKEN=" + token}
	origin := gitOriginURL(repoDir)
	switch host := remoteURLHost(origin); host {
	case "", "gitlab.com", "www.gitlab.com":
	default:
		// glab assumes https; a server cloned over plain http says so.
		scheme := "https://"
		if strings.HasPrefix(strings.ToLower(origin), "http://") {
			scheme = "http://"
		}
		env = append(env, "GITLAB_HOST="+scheme+host)
	}
	return env
}

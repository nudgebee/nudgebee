package agents

import (
	"testing"

	"nudgebee/llm/security"
)

// Stored integration urls in dev: bare "api.github.com" (38 GitHub rows),
// "https://gitlab.com", and "https://<host>" for self-hosted servers. GitHub
// integrations saved before the URL field existed store none (#42615).
func TestGitRepoHost(t *testing.T) {
	cases := map[string]string{
		"https://github.com/acme/app":               "github.com",
		"https://github.com/acme/app.git":           "github.com",
		"http://www.github.com/acme/app":            "github.com",
		"api.github.com":                            "github.com",
		"github.com/acme/app":                       "github.com",
		"git@github.com:acme/app.git":               "github.com",
		"https://gitlab.com":                        "gitlab.com",
		"https://code.acme.com":                     "code.acme.com",
		"https://Code.Acme.com:8443/team/app":       "code.acme.com",
		"ssh://git@code.acme.com:2222/team/app.git": "code.acme.com",
		"git@code.acme.com:team/sub/app.git":        "code.acme.com",
		"https://acme.com/gitlab/team/app":          "acme.com",
		"https://ghe.acme.com/api/v3":               "ghe.acme.com",
		"https://api.acme.ghe.com":                  "acme.ghe.com",
		"https://acme.ghe.com/org/app":              "acme.ghe.com",
		"my.group/app":                              "",
		"acme/app":                                  "",
		"not-a-url":                                 "",
		"":                                          "",
	}
	for in, want := range cases {
		if got := gitRepoHost(in); got != want {
			t.Errorf("gitRepoHost(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCredentialHostDefaultsToThePublicService(t *testing.T) {
	cases := []struct {
		cred GitCredentials
		want string
	}{
		{GitCredentials{Provider: "github"}, "github.com"},
		{GitCredentials{Provider: "gitlab"}, "gitlab.com"},
		{GitCredentials{Provider: "github", Url: "api.github.com"}, "github.com"},
		{GitCredentials{Provider: "gitlab", Url: "https://gitlab.com"}, "gitlab.com"},
		{GitCredentials{Provider: "gitlab", Url: "https://code.acme.com"}, "code.acme.com"},
	}
	for _, c := range cases {
		if got := credentialHost(c.cred); got != c.want {
			t.Errorf("credentialHost(%+v) = %q, want %q", c.cred, got, c.want)
		}
	}
}

func TestSelectGitCredentialStaysOnTheReposServer(t *testing.T) {
	githubListingTheRepo := GitCredentials{Username: "gh", Url: "api.github.com", Provider: "github", AuthType: "token",
		Projects: []map[string]string{{"key": "team/app"}}}
	selfHostedGitLab := GitCredentials{Username: "gl", Url: "https://code.acme.com", Provider: "gitlab", AuthType: "token"}

	// A github.com integration that happens to list the same org/repo must not
	// have its token sent to the GitLab server.
	got := selectGitCredential(nil, []GitCredentials{githubListingTheRepo, selfHostedGitLab}, "https://code.acme.com/team/app", "github")
	if got.Username != "gl" {
		t.Fatalf("got %q, want the GitLab integration on code.acme.com", got.Username)
	}

	// No integration on the repo's server: no credential at all, even a lone one.
	if got := selectGitCredential(nil, []GitCredentials{githubListingTheRepo}, "https://code.acme.com/team/app", "gitlab"); got.Username != "" {
		t.Fatalf("got %q, want no credential for a server with no integration", got.Username)
	}

	// A bare org/repo has no server to compare, so the name match still applies.
	if got := selectGitCredential(nil, []GitCredentials{selfHostedGitLab, githubListingTheRepo}, "team/app", "github"); got.Username != "gh" {
		t.Fatalf("got %q, want the credential listing team/app", got.Username)
	}
}

func TestProviderForRepoHost(t *testing.T) {
	creds := []GitCredentials{
		{Url: "api.github.com", Provider: "github"},
		{Url: "https://code.acme.com", Provider: "gitlab"},
		{Url: "https://both.acme.com", Provider: "gitlab"},
		{Url: "https://both.acme.com/api/v3", Provider: "github"},
	}
	cases := map[string]string{
		"https://code.acme.com/team/app":  "gitlab",
		"git@code.acme.com:team/app.git":  "gitlab",
		"https://github.com/acme/app":     "github",
		"https://other.acme.com/team/app": "",
		"https://both.acme.com/team/app":  "",
		"team/app":                        "",
	}
	for repo, want := range cases {
		if got := providerForRepoHost(creds, repo); got != want {
			t.Errorf("providerForRepoHost(%q) = %q, want %q", repo, got, want)
		}
	}
}

// The env-var fallback holds a github.com / gitlab.com token for local runs; a
// repo on any other server with no matching integration gets nothing (#42615).
func TestResolveGitTokenEnvFallbackStaysOnThePublicService(t *testing.T) {
	t.Setenv("GITHUB_TOKEN", "gh-env")
	t.Setenv("GITLAB_TOKEN", "gl-env")
	ctx := security.NewRequestContextForSuperAdmin()
	cases := []struct{ repo, provider, want string }{
		{"https://github.com/acme/app", "github", "gh-env"},
		{"https://gitlab.com/acme/app", "gitlab", "gl-env"},
		{"acme/app", "github", "gh-env"},
		{"https://code.acme.com/team/app", "gitlab", ""},
		{"https://ghe.acme.com/org/app", "github", ""},
	}
	for _, c := range cases {
		if got := resolveGitToken(ctx, nil, c.repo, c.provider); got != c.want {
			t.Errorf("resolveGitToken(%s, %s) = %q, want %q", c.repo, c.provider, got, c.want)
		}
	}
}

func TestBuildGitCredentialsPayload(t *testing.T) {
	none := buildGitCredentialsPayload("")
	if none["type"] != "none" {
		t.Fatalf("expected type=none when gitToken is empty, got %v", none)
	}
	if _, hasToken := none["token"]; hasToken {
		t.Fatalf("expected no token field when gitToken is empty, got %v", none)
	}

	withToken := buildGitCredentialsPayload("secret-token")
	if withToken["type"] != "token" || withToken["token"] != "secret-token" {
		t.Fatalf("unexpected token payload: %v", withToken)
	}
}

func TestResolveEffectiveGitProvider(t *testing.T) {
	creds := []GitCredentials{
		{Url: "https://136-116-194-129.sslip.io", Provider: "gitlab"},
	}
	// Self-hosted GitLab URL without "gitlab" in hostname resolves via host integration or MR URL
	if got := resolveEffectiveGitProvider(creds, "https://136-116-194-129.sslip.io/acme/widgets", "", "github"); got != "gitlab" {
		t.Fatalf("expected gitlab from host credential, got %q", got)
	}
	if got := resolveEffectiveGitProvider(nil, "https://136-116-194-129.sslip.io/acme/widgets", "https://136-116-194-129.sslip.io/acme/widgets/-/merge_requests/5", "github"); got != "gitlab" {
		t.Fatalf("expected gitlab from MR URL, got %q", got)
	}
}

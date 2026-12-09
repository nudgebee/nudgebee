package adapter

import (
	"testing"
)

func TestDetectGitProviderFromURL(t *testing.T) {
	tests := []struct {
		name     string
		url      string
		expected string
	}{
		// GitHub URLs
		{
			name:     "GitHub HTTPS URL",
			url:      "https://github.com/org/repo",
			expected: GitProviderGitHub,
		},
		{
			name:     "GitHub HTTPS URL with .git suffix",
			url:      "https://github.com/org/repo.git",
			expected: GitProviderGitHub,
		},
		{
			name:     "GitHub URL without scheme",
			url:      "github.com/org/repo",
			expected: GitProviderGitHub,
		},
		{
			name:     "GitHub Enterprise (github. prefix)",
			url:      "https://github.mycompany.com/org/repo",
			expected: GitProviderGitHub,
		},

		// GitLab URLs
		{
			name:     "GitLab HTTPS URL",
			url:      "https://gitlab.com/group/project",
			expected: GitProviderGitLab,
		},
		{
			name:     "GitLab HTTPS URL with subgroup",
			url:      "https://gitlab.com/group/subgroup/project",
			expected: GitProviderGitLab,
		},
		{
			name:     "GitLab URL with .git suffix",
			url:      "https://gitlab.com/group/project.git",
			expected: GitProviderGitLab,
		},
		{
			name:     "GitLab self-hosted (gitlab. prefix)",
			url:      "https://gitlab.mycompany.com/group/project",
			expected: GitProviderGitLab,
		},
		{
			name:     "GitLab self-hosted with custom domain",
			url:      "https://gitlab.example.org/team/repo",
			expected: GitProviderGitLab,
		},
		{
			name:     "GitLab self-hosted via /gitlab/ path",
			url:      "https://code.company.com/gitlab/team/repo",
			expected: GitProviderGitLab,
		},

		// Unknown/Unsupported providers
		{
			name:     "Bitbucket URL",
			url:      "https://bitbucket.org/org/repo",
			expected: "",
		},
		{
			name:     "Azure DevOps URL",
			url:      "https://dev.azure.com/org/project/_git/repo",
			expected: "",
		},
		{
			name:     "Empty URL",
			url:      "",
			expected: "",
		},
		{
			name:     "Whitespace only URL",
			url:      "   ",
			expected: "",
		},
		{
			name:     "Invalid URL",
			url:      "not-a-valid-url",
			expected: "",
		},

		// Edge cases
		{
			name:     "URL with trailing spaces",
			url:      "  https://github.com/org/repo  ",
			expected: GitProviderGitHub,
		},
		{
			name:     "HTTP instead of HTTPS",
			url:      "http://github.com/org/repo",
			expected: GitProviderGitHub,
		},
		{
			name:     "Mixed case URL",
			url:      "https://GitHub.COM/org/repo",
			expected: GitProviderGitHub,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := DetectGitProviderFromURL(tt.url)
			if result != tt.expected {
				t.Errorf("DetectGitProviderFromURL(%q) = %q, want %q", tt.url, result, tt.expected)
			}
		})
	}
}

// Same cases as llm-server's agents/agent_code2_git_host_test.go (#42615).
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

func TestProviderOnHostUsesTheIntegrationOnTheReposServer(t *testing.T) {
	servers := []gitIntegrationServer{
		{GitProviderGitHub, integrationServerHost(GitProviderGitHub, "api.github.com")},
		{GitProviderGitHub, integrationServerHost(GitProviderGitHub, "")},
		{GitProviderGitLab, integrationServerHost(GitProviderGitLab, "https://code.acme.com")},
		{GitProviderGitLab, integrationServerHost(GitProviderGitLab, "")},
		{GitProviderGitLab, integrationServerHost(GitProviderGitLab, "https://both.acme.com")},
		{GitProviderGitHub, integrationServerHost(GitProviderGitHub, "https://both.acme.com/api/v3")},
	}
	cases := map[string]string{
		"https://code.acme.com/team/app": GitProviderGitLab, // the URL heuristic returns ""
		"git@code.acme.com:team/app.git": GitProviderGitLab,
		"https://github.com/acme/app":    GitProviderGitHub,
		"https://gitlab.com/acme/app":    GitProviderGitLab,
		"https://other.acme.com/x/y":     "",
		"https://both.acme.com/x/y":      "",
	}
	for repo, want := range cases {
		if got := providerOnHost(gitRepoHost(repo), servers); got != want {
			t.Errorf("providerOnHost(%q) = %q, want %q", repo, got, want)
		}
	}
}

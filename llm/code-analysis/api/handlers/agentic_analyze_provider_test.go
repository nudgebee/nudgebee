package handlers

import "testing"

// TestCreateQueryConfigPassesTheCallersGitProvider pins #42615: the provider
// the caller resolved from its integration reaches the agent, which otherwise
// guesses from the URL and drives a self-hosted GitLab with gh.
func TestCreateQueryConfigPassesTheCallersGitProvider(t *testing.T) {
	ah := &AgenticAnalyzeHandler{}
	cases := []struct{ provider, want string }{
		{"gitlab", "gitlab"},
		{"github", "github"},
		{"", ""},
	}
	for _, c := range cases {
		req := AgenticAnalyzeRequest{GitRepository: GitRepository{URL: "https://code.acme.com/team/app", Provider: c.provider}}
		got, _ := ah.createQueryConfigWithPath(req, nil, "/tmp/ws")["git_provider"].(string)
		if got != c.want {
			t.Errorf("provider %q: git_provider = %q, want %q", c.provider, got, c.want)
		}
	}
}

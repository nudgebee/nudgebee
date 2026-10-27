package common

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGithubEndpointsFor(t *testing.T) {
	public := GithubEndpoints{Host: "github.com", API: "https://api.github.com", Web: "https://github.com/"}
	enterprise := GithubEndpoints{Host: "github.example.com", API: "https://github.example.com/api/v3", Web: "https://github.example.com/"}

	tests := []struct {
		stored string
		want   GithubEndpoints
	}{
		{"", public},
		{"api.github.com", public}, // what integrations on dev store today
		{"https://api.github.com", public},
		{"https://api.github.com/", public},
		{"https://github.com", public},
		{"github.com", public},
		{"https://www.github.com/", public},
		{"https://api.github.com:443", public},
		{"github.com:abc", public}, // unparseable: public, as before the url was read at all
		{"https://github.example.com", enterprise},
		{"https://github.example.com/", enterprise},
		{"https://github.example.com/api/v3", enterprise},
		{"https://github.example.com/api/v3/", enterprise},
		{"github.example.com", enterprise},
		{" HTTPS://GitHub.Example.com ", enterprise},
		{"http://127.0.0.1:8080", GithubEndpoints{Host: "127.0.0.1:8080", API: "http://127.0.0.1:8080/api/v3", Web: "http://127.0.0.1:8080/"}},
	}
	for _, tt := range tests {
		t.Run(tt.stored, func(t *testing.T) {
			got := GithubEndpointsFor(tt.stored)
			assert.Equal(t, tt.want, got)
			assert.Equal(t, tt.want.Host == "github.com", got.IsPublic())
		})
	}
}

func TestGithubRepoFromURL(t *testing.T) {
	tests := []struct {
		repoURL         string
		host, org, repo string
	}{
		{"https://github.com/acme/widgets", "github.com", "acme", "widgets"},
		{"https://github.com/acme/widgets.git", "github.com", "acme", "widgets"},
		{"http://github.com/acme/widgets/", "github.com", "acme", "widgets"},
		{"https://www.github.com/acme/widgets", "github.com", "acme", "widgets"},
		{"https://GitHub.Example.com/acme/widgets.git", "github.example.com", "acme", "widgets"},
		{"https://github.example.com/acme/widgets/tree/main", "github.example.com", "acme", "widgets"},
	}
	for _, tt := range tests {
		t.Run(tt.repoURL, func(t *testing.T) {
			host, org, repo, err := GithubRepoFromURL(tt.repoURL)
			require.NoError(t, err)
			assert.Equal(t, []string{tt.host, tt.org, tt.repo}, []string{host, org, repo})
		})
	}

	for _, bad := range []string{"", "not-a-url", "https://github.com/acme", "https://github.com/"} {
		t.Run("invalid "+bad, func(t *testing.T) {
			_, _, _, err := GithubRepoFromURL(bad)
			assert.Error(t, err)
		})
	}
}

// The repo's host and the integration's stored url must agree for every form
// the url is stored in, or host-based integration selection drops tenants.
func TestGithubRepoHostMatchesStoredURL(t *testing.T) {
	host, _, _, err := GithubRepoFromURL("https://github.com/acme/widgets")
	require.NoError(t, err)
	for _, stored := range []string{"", "api.github.com", "https://api.github.com", "https://github.com"} {
		assert.Equal(t, host, GithubEndpointsFor(stored).Host, stored)
	}
	host, _, _, err = GithubRepoFromURL("https://github.example.com/acme/widgets")
	require.NoError(t, err)
	assert.Equal(t, host, GithubEndpointsFor("https://github.example.com/api/v3").Host)
}

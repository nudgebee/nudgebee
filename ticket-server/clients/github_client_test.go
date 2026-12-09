package clients

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGithubEnterpriseAPI(t *testing.T) {
	for _, public := range []string{"", "api.github.com", "https://api.github.com", "https://api.github.com:443", "https://github.com", "github.com", "https://www.github.com/"} {
		assert.Empty(t, GithubEnterpriseAPI(public), public)
	}
	for _, stored := range []string{"https://github.example.com", "github.example.com", "https://GitHub.Example.com/", "https://github.example.com/api/v3"} {
		assert.Equal(t, "https://github.example.com/api/v3", GithubEnterpriseAPI(stored), stored)
	}
}

func TestGithubGraphQLURL(t *testing.T) {
	assert.Equal(t, "https://api.github.com/graphql", GithubGraphQLURL("api.github.com"))
	assert.Equal(t, "https://github.example.com/api/graphql", GithubGraphQLURL("https://github.example.com"))
}

// Repo/user metadata sync and every ticket call build their client here, so an
// Enterprise integration must point it at its own server.
func TestCreateGithubClientTargetsTheIntegrationServer(t *testing.T) {
	public, err := CreateGithubClient("tok", "api.github.com")
	require.NoError(t, err)
	assert.Equal(t, "https://api.github.com/", public.BaseURL.String())

	enterprise, err := CreateGithubClient("tok", "https://github.example.com")
	require.NoError(t, err)
	assert.Equal(t, "https://github.example.com/api/v3/", enterprise.BaseURL.String())
}

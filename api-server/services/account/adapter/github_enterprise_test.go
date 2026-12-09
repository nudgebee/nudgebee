package adapter

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/services/common"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// enterpriseServer is a fake GitHub Enterprise Server. A request that still
// goes to the public githubAPIBase lands on publicHits instead.
func enterpriseServer(t *testing.T, handler http.HandlerFunc) (cfgURL string, publicHits *int) {
	t.Helper()
	hits := 0
	withGitHubAPI(t, func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.NotFound(w, r)
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server.URL, &hits
}

func TestGitHubAPIRoot(t *testing.T) {
	assert.Equal(t, githubAPIBase, githubAPIRoot(map[string]string{}))
	assert.Equal(t, githubAPIBase, githubAPIRoot(map[string]string{"url": "api.github.com"}))
	assert.Equal(t, githubAPIBase, githubAPIRoot(map[string]string{"url": "https://github.com"}))
	assert.Equal(t, "https://github.example.com/api/v3", githubAPIRoot(map[string]string{"url": "https://github.example.com"}))
}

func TestFetchGitHubPRAddedLinesOnEnterprise(t *testing.T) {
	cfgURL, publicHits := enterpriseServer(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v3/repos/acme/infra/pulls/42/files", r.URL.Path)
		assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		_ = json.NewEncoder(w).Encode([]githubPRFile{{Filename: "deploy/values.yaml", Changes: 2, Patch: "+    cpu: 265m"}})
	})
	meta := prMetadata{PRURL: "https://github.example.com/acme/infra/pull/42", Provider: "github"}

	added, err := fetchGitHubPRAddedLines(security.NewRequestContextForSuperAdmin(nil, nil, nil), meta, map[string]string{"password": "tok", "url": cfgURL})
	require.NoError(t, err)
	assert.Equal(t, []string{"    cpu: 265m"}, added)
	assert.Zero(t, *publicHits, "nothing may go to public GitHub for an Enterprise integration")
}

func TestResolveGitHubPRStateOnEnterprise(t *testing.T) {
	cfgURL, publicHits := enterpriseServer(t, func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v3/repos/acme/infra/pulls/42", r.URL.Path)
		_, _ = w.Write([]byte(`{"state":"closed","merged_at":"2026-10-01T00:00:00Z"}`))
	})
	meta := prMetadata{PRURL: "https://github.example.com/acme/infra/pull/42"}

	state, known, cannotSee := resolveGitHubPRState(security.NewRequestContextForSuperAdmin(nil, nil, nil), meta, map[string]string{"password": "tok", "url": cfgURL})
	assert.True(t, known)
	assert.False(t, cannotSee)
	assert.Equal(t, observedPRState{closed: true, merged: true}, state)
	assert.Zero(t, *publicHits)
}

// Nudgebee's GitHub App lives on github.com; its JWT must not go to a
// customer's server, and the failure must let the next integration answer.
func TestGitHubAppTokenRefusedForEnterprise(t *testing.T) {
	_, err := githubAPIToken(t.Context(), map[string]string{"auth_type": "application", "password": "123", "url": "https://github.example.com"})
	require.Error(t, err)
	assert.True(t, errors.Is(err, common.ErrGithubAppOnEnterprise))
	assert.True(t, errCredentialCannotSee(err))
}

// The customer's own App signs with its own key against its own server.
func TestGitHubAppTokenFromTheCustomersOwnApp(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v3/app/installations/77/access_tokens", r.URL.Path)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_own_app"}`))
	}))
	defer server.Close()

	token, err := githubAPIToken(t.Context(), map[string]string{
		"auth_type": "application", "password": "77", "url": server.URL, "app_id": "4242", "private_key": keyPEM,
	})
	require.NoError(t, err)
	assert.Equal(t, "ghs_own_app", token)
}

func TestAgentRepoURL(t *testing.T) {
	t.Run("github.com keeps the URL dispatchCodeAgentPR builds", func(t *testing.T) {
		for _, stored := range []string{"", "api.github.com", "https://api.github.com"} {
			got, err := agentRepoURL(stored, "https://github.com/acme/infra", "acme", "infra")
			require.NoError(t, err)
			assert.Empty(t, got, stored)
		}
	})

	t.Run("an Enterprise repo is cloned from the integration's server", func(t *testing.T) {
		got, err := agentRepoURL("https://github.example.com/api/v3", "https://github.example.com/acme/infra.git", "acme", "infra")
		require.NoError(t, err)
		assert.Equal(t, "https://github.example.com/acme/infra", got)
	})

	t.Run("a repo on another server than the integration is refused", func(t *testing.T) {
		_, err := agentRepoURL("https://github.example.com", "https://github.com/acme/infra", "acme", "infra")
		assert.ErrorContains(t, err, "is on github.com, but the selected GitHub integration is for github.example.com")

		_, err = agentRepoURL("api.github.com", "https://elsewhere.example.com/acme/infra", "acme", "infra")
		assert.ErrorContains(t, err, "is on elsewhere.example.com")
	})
}

func TestEnterpriseRepoURLForHost(t *testing.T) {
	integrations := []gitIntegrationConfig{
		{Name: "public", Values: map[string]string{"url": "api.github.com"}},
		{Name: "enterprise", Values: map[string]string{"url": "https://github.example.com"}},
	}
	got, err := enterpriseRepoURLForHost(integrations, "github.example.com", "acme", "infra")
	require.NoError(t, err)
	assert.Equal(t, "https://github.example.com/acme/infra", got)

	_, err = enterpriseRepoURLForHost(integrations[:1], "github.example.com", "acme", "infra")
	assert.ErrorContains(t, err, "no enabled GitHub integration for github.example.com")
}

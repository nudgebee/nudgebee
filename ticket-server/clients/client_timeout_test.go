package clients

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	pagerduty "github.com/PagerDuty/go-pagerduty"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGithubClientsHaveHTTPTimeout(t *testing.T) {
	for _, url := range []string{"", "https://ghe.example.com"} {
		client, err := CreateGithubClient("token", url)
		require.NoError(t, err)
		assert.Equal(t, githubHTTPTimeout, client.Client().Timeout, "url %q", url)
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_own"}`))
	}))
	defer server.Close()
	app, _ := ownApp(t, server.URL)

	client, err := CreateGithubClientWithInstallationToken(context.Background(), app, 77)
	require.NoError(t, err)
	assert.Equal(t, githubHTTPTimeout, client.Client().Timeout)
}

func TestGitLabClientsHaveHTTPTimeout(t *testing.T) {
	for _, url := range []string{"", "https://gitlab.example.com"} {
		client, err := CreateGitLabClient("token", url)
		require.NoError(t, err)
		assert.Positive(t, client.HTTPClient().Timeout, "url %q", url)
	}
}

func TestPagerdutyClientsHaveHTTPTimeout(t *testing.T) {
	for _, client := range []*pagerduty.Client{
		CreatePagerdutyClient("token"),
		CreatePagerdutyClientWithURL("token", "https://api.eu.pagerduty.com"),
	} {
		httpClient, ok := client.HTTPClient.(*http.Client)
		require.True(t, ok)
		assert.Positive(t, httpClient.Timeout)
	}
}

package integrations

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/services/common"
	"nudgebee/services/integrations/core"

	"github.com/stretchr/testify/assert"
)

func githubConfig(url, authType, password string) []core.IntegrationConfigValue {
	return []core.IntegrationConfigValue{
		{Name: GithubConfigUrl, Value: url},
		{Name: GithubConfigUsername, Value: "ghes-admin"},
		{Name: GithubConfigPassword, Value: password},
		{Name: GithubConfigAuthType, Value: authType},
	}
}

// Saving an Enterprise integration checks its token against the Enterprise
// server, not api.github.com, where that token is unknown.
func TestGithubValidateConfigUsesEnterpriseServer(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v3/users/ghes-admin", r.URL.Path)
		assert.Equal(t, "Bearer tok", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`{"login":"ghes-admin"}`))
	}))
	defer server.Close()

	assert.Empty(t, GithubIssues{}.ValidateConfig(nil, githubConfig(server.URL, "token", "tok"), ""))
}

func TestGithubValidateConfigRefusesAppAuthOnEnterprise(t *testing.T) {
	errs := GithubIssues{}.ValidateConfig(nil, githubConfig("https://github.example.com", "application", "123"), "")
	assert.Len(t, errs, 1)
	assert.True(t, errors.Is(errs[0], common.ErrGithubAppOnEnterprise))

	assert.Empty(t, GithubIssues{}.ValidateConfig(nil, githubConfig("api.github.com", "application", "123"), ""))
}

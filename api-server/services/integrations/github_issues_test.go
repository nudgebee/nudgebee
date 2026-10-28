package integrations

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/services/common"
	"nudgebee/services/integrations/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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

// A customer's own App on its own server is accepted once it is installed for
// the integration's owner; no installation id needs to be typed in.
func TestGithubValidateConfigAcceptsTheCustomersOwnApp(t *testing.T) {
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	installed := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if installed && r.URL.Path == "/api/v3/orgs/ghes-admin/installation" {
			_, _ = w.Write([]byte(`{"id":7}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	values := append(githubConfig(server.URL, "application", ""),
		core.IntegrationConfigValue{Name: GithubConfigAppID, Value: "4242"},
		core.IntegrationConfigValue{Name: GithubConfigPrivateKey, Value: keyPEM})
	assert.Empty(t, GithubIssues{}.ValidateConfig(nil, values, ""))

	installed = false
	errs := GithubIssues{}.ValidateConfig(nil, values, "")
	require.Len(t, errs, 1)
	assert.ErrorContains(t, errs[0], "not installed on ghes-admin")
}

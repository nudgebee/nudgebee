package utils

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/golang-jwt/jwt/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ownTestApp(t *testing.T) (GithubApp, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return GithubApp{ID: "4242", PrivateKeyPEM: string(keyPEM)}, &key.PublicKey
}

func TestIsPublicGithub(t *testing.T) {
	for _, public := range []string{"", "api.github.com", "https://api.github.com", "https://github.com", "github.com", "https://www.github.com/", "https://api.github.com:443"} {
		assert.True(t, IsPublicGithub(public), public)
	}
	for _, enterprise := range []string{"https://github.example.com", "github.example.com/api/v3", "http://127.0.0.1:9876", "https://github.example.com:bad-port"} {
		assert.False(t, IsPublicGithub(enterprise), enterprise)
	}
}

func TestOwnGithubAppSignsAgainstTheIntegrationsServer(t *testing.T) {
	app, pub := ownTestApp(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v3/app/installations/77/access_tokens", r.URL.Path)
		claims := &jwt.RegisteredClaims{}
		_, err := jwt.ParseWithClaims(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), claims, func(*jwt.Token) (any, error) { return pub, nil })
		require.NoError(t, err, "signed with the integration's own key")
		assert.Equal(t, "4242", claims.Issuer)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_own"}`))
	}))
	defer server.Close()

	token, err := GetGithubAppInstallationToken(context.Background(), server.URL, app, 77)
	require.NoError(t, err)
	assert.Equal(t, "ghs_own", token)

	client, err := CreateGithubClient(context.Background(), server.URL, "application", "octo", "77", app)
	require.NoError(t, err)
	assert.Equal(t, server.URL+"/api/v3/", client.BaseURL.String())
}

// Nudgebee's App key must never be signed for, or sent to, another host.
func TestNudgebeeGithubAppRefusedOnEnterprise(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer server.Close()
	t.Setenv("GITHUB_APP_ID", "1")
	t.Setenv("GITHUB_PRIVATE_KEY", "not-used")

	_, err := GetGithubAppInstallationToken(context.Background(), server.URL, GithubApp{}, 77)
	assert.True(t, errors.Is(err, ErrGithubAppOnEnterprise))
	_, err = GetGithubAppInstallationToken(context.Background(), server.URL, GithubApp{ID: "4242"}, 77)
	assert.True(t, errors.Is(err, ErrGithubAppOnEnterprise), "an App id without its key is not the integration's own App")
	assert.Zero(t, hits)
}

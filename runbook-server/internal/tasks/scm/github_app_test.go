package scm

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

func ownGithubApp(t *testing.T) (GithubApp, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return GithubApp{ID: "4242", PrivateKeyPEM: string(keyPEM)}, &key.PublicKey
}

func TestOwnGithubAppMintsOnTheIntegrationsServer(t *testing.T) {
	app, pub := ownGithubApp(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v3/app/installations/77/access_tokens", r.URL.Path)
		raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		token, err := jwt.ParseWithClaims(raw, &jwt.RegisteredClaims{}, func(*jwt.Token) (any, error) { return pub, nil })
		require.NoError(t, err, "signed with the integration's own key")
		assert.Equal(t, "4242", token.Claims.(*jwt.RegisteredClaims).Issuer)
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
func TestNudgebeeGithubAppRefusedForAnotherHost(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer server.Close()

	_, err := GetGithubAppInstallationToken(context.Background(), server.URL, GithubApp{}, 77)
	assert.True(t, errors.Is(err, ErrGithubAppOnEnterprise))
	_, err = CreateGithubClientWithInstallationToken(context.Background(), server.URL, GithubApp{ID: "4242"}, 77)
	assert.True(t, errors.Is(err, ErrGithubAppOnEnterprise), "an App id without its key is not the integration's own App")
	assert.Zero(t, hits)
}

func TestIsPublicGithub(t *testing.T) {
	for _, public := range []string{"", "api.github.com", "https://api.github.com", "https://api.github.com:443", "https://github.com", "github.com", "https://www.github.com/"} {
		assert.True(t, isPublicGithub(public), public)
	}
	for _, other := range []string{"https://github.example.com", "github.example.com", "https://github.example.com/api/v3"} {
		assert.False(t, isPublicGithub(other), other)
	}
}

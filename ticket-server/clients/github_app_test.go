package clients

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

	"github.com/golang-jwt/jwt/v4"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func ownApp(t *testing.T, serverURL string) (GithubApp, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return GithubApp{URL: serverURL, ID: "4242", PrivateKeyPEM: string(keyPEM)}, &key.PublicKey
}

func signedBy(t *testing.T, r *http.Request, pub *rsa.PublicKey) string {
	t.Helper()
	token, err := jwt.ParseWithClaims(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), &jwt.RegisteredClaims{}, func(*jwt.Token) (any, error) { return pub, nil })
	require.NoError(t, err, "signed with the integration's own key")
	return token.Claims.(*jwt.RegisteredClaims).Issuer
}

func TestOwnGithubAppTokenAndClientUseTheIntegrationsServer(t *testing.T) {
	var app GithubApp
	var pub *rsa.PublicKey
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v3/app/installations/77/access_tokens", r.URL.Path)
		assert.Equal(t, "4242", signedBy(t, r, pub))
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_own"}`))
	}))
	defer server.Close()
	app, pub = ownApp(t, server.URL)

	token, err := GetGithubAppInstallationToken(context.Background(), app, 77)
	require.NoError(t, err)
	assert.Equal(t, "ghs_own", token)

	client, err := CreateGithubClientWithInstallationToken(context.Background(), app, 77)
	require.NoError(t, err)
	assert.Equal(t, server.URL+"/api/v3/", client.BaseURL.String())
}

func TestGithubAppInstallationIDFallsBackToUser(t *testing.T) {
	var app GithubApp
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v3/users/octo/installation" {
			_, _ = w.Write([]byte(`{"id":99}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()
	app, _ = ownApp(t, server.URL)

	id, err := GithubAppInstallationID(context.Background(), app, "octo")
	require.NoError(t, err)
	assert.EqualValues(t, 99, id)

	_, err = GithubAppInstallationID(context.Background(), app, "nobody")
	assert.ErrorContains(t, err, "not installed on nobody")
}

// Nudgebee's App key must never be signed for, or sent to, another host.
func TestNudgebeeGithubAppRefusedOnEnterprise(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer server.Close()

	_, err := GetGithubAppInstallationToken(context.Background(), GithubApp{URL: server.URL}, 77)
	assert.True(t, errors.Is(err, ErrGithubAppOnEnterprise))
	_, err = CreateGithubClientWithInstallationToken(context.Background(), GithubApp{URL: server.URL, ID: "4242"}, 77)
	assert.True(t, errors.Is(err, ErrGithubAppOnEnterprise), "an App id without its key is not the integration's own App")
	assert.Zero(t, hits)
}

package common

import (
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

func testGithubApp(t *testing.T) (GithubApp, *rsa.PublicKey) {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	return GithubApp{ID: "4242", PrivateKeyPEM: string(keyPEM)}, &key.PublicKey
}

// requireAppJWT asserts the request is signed by app (issuer = app id).
func requireAppJWT(t *testing.T, r *http.Request, pub *rsa.PublicKey, appID string) {
	t.Helper()
	raw := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	token, err := jwt.ParseWithClaims(raw, &jwt.RegisteredClaims{}, func(*jwt.Token) (any, error) { return pub, nil })
	require.NoError(t, err, "signed with the integration's own key")
	assert.Equal(t, appID, token.Claims.(*jwt.RegisteredClaims).Issuer)
}

func TestGithubAppInstallationTokenUsesTheIntegrationsOwnApp(t *testing.T) {
	app, pub := testGithubApp(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.Equal(t, "/api/v3/app/installations/77/access_tokens", r.URL.Path)
		requireAppJWT(t, r, pub, "4242")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"token":"ghs_installation"}`))
	}))
	defer server.Close()

	token, err := GithubAppInstallationToken(t.Context(), server.URL, app, "77")
	require.NoError(t, err)
	assert.Equal(t, "ghs_installation", token)
}

func TestGithubAppInstallationIDLooksUpOrgThenUser(t *testing.T) {
	app, pub := testGithubApp(t)
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		requireAppJWT(t, r, pub, "4242")
		if r.URL.Path == "/api/v3/users/octo/installation" {
			_, _ = w.Write([]byte(`{"id":99}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer server.Close()

	id, err := GithubAppInstallationID(t.Context(), server.URL, app, "octo")
	require.NoError(t, err)
	assert.EqualValues(t, 99, id)
	assert.Equal(t, []string{"/api/v3/orgs/octo/installation", "/api/v3/users/octo/installation"}, paths)

	_, err = GithubAppInstallationID(t.Context(), server.URL, app, "nobody")
	assert.ErrorContains(t, err, "not installed on nobody")
}

// Nudgebee's own App key must never be signed for, or sent to, another host.
func TestGithubAppInstallationTokenRefusesNudgebeesAppOnEnterprise(t *testing.T) {
	hits := 0
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { hits++ }))
	defer server.Close()

	_, err := GithubAppInstallationToken(t.Context(), server.URL, GithubApp{}, "77")
	assert.True(t, errors.Is(err, ErrGithubAppOnEnterprise))
	assert.Zero(t, hits)

	_, err = GithubAppInstallationToken(t.Context(), server.URL, GithubApp{ID: "4242"}, "77")
	assert.True(t, errors.Is(err, ErrGithubAppOnEnterprise), "an App id without its key is not the integration's own App")
}

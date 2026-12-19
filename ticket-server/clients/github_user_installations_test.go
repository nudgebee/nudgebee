package clients

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/tickets-server/common"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func stubUserInstallations(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	previousAPI, previousAppID := githubPublicAPI, common.Config.GithubAppID
	githubPublicAPI, common.Config.GithubAppID = server.URL, "100"
	t.Cleanup(func() { githubPublicAPI, common.Config.GithubAppID = previousAPI, previousAppID })
}

func TestGithubUserCanAccessInstallation(t *testing.T) {
	cases := map[string]struct {
		body string
		want bool
	}{
		"listed for our app":   {`{"installations":[{"id":7,"app_id":100}]}`, true},
		"not listed":           {`{"installations":[{"id":8,"app_id":100}]}`, false},
		"same id, another app": {`{"installations":[{"id":7,"app_id":555}]}`, false},
		"no installations":     {`{"installations":[]}`, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			stubUserInstallations(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "/user/installations", r.URL.Path)
				assert.Equal(t, "Bearer ghu_user", r.Header.Get("Authorization"))
				_, _ = w.Write([]byte(tc.body))
			})
			ok, err := GithubUserCanAccessInstallation(context.Background(), "ghu_user", 7)
			require.NoError(t, err)
			assert.Equal(t, tc.want, ok)
		})
	}
}

func TestGithubUserCanAccessInstallationWalksPages(t *testing.T) {
	stubUserInstallations(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "1" {
			_, _ = w.Write([]byte(`{"installations":[`))
			for i := 0; i < 100; i++ {
				if i > 0 {
					_, _ = w.Write([]byte(","))
				}
				_, _ = fmt.Fprintf(w, `{"id":%d,"app_id":100}`, 1000+i)
			}
			_, _ = w.Write([]byte(`]}`))
			return
		}
		_, _ = w.Write([]byte(`{"installations":[{"id":7,"app_id":100}]}`))
	})
	ok, err := GithubUserCanAccessInstallation(context.Background(), "ghu_user", 7)
	require.NoError(t, err)
	assert.True(t, ok)
}

func TestGithubUserCanAccessInstallationFailsClosed(t *testing.T) {
	stubUserInstallations(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"message":"Bad credentials"}`))
	})
	ok, err := GithubUserCanAccessInstallation(context.Background(), "ghu_user", 7)
	assert.Error(t, err)
	assert.False(t, ok)

	ok, err = GithubUserCanAccessInstallation(context.Background(), "", 7)
	assert.Error(t, err)
	assert.False(t, ok)
}

package tools

import (
	"os/exec"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func repoWithOrigin(t *testing.T, origin string) string {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, exec.Command("git", "-C", dir, "init", "-q").Run())
	if origin != "" {
		require.NoError(t, exec.Command("git", "-C", dir, "remote", "add", "origin", origin).Run())
	}
	return dir
}

func TestGHTokenEnv(t *testing.T) {
	t.Run("github.com keeps GITHUB_TOKEN", func(t *testing.T) {
		for _, origin := range []string{"https://github.com/acme/widgets.git", "git@github.com:acme/widgets.git", ""} {
			assert.Equal(t, []string{"GITHUB_TOKEN=tok"}, GHTokenEnv(repoWithOrigin(t, origin), "tok"), origin)
		}
		assert.Equal(t, []string{"GITHUB_TOKEN=tok"}, GHTokenEnv(t.TempDir(), "tok"), "not a clone")
	})

	// gh ignores GITHUB_TOKEN for an Enterprise host, and setting it would hand
	// the Enterprise token to any gh call that falls back to github.com.
	t.Run("an Enterprise remote gets GH_ENTERPRISE_TOKEN and GH_HOST, never GITHUB_TOKEN", func(t *testing.T) {
		for _, origin := range []string{
			"https://github.example.com/acme/widgets.git",
			"https://x-access-token:secret@GitHub.Example.com/acme/widgets.git",
			"git@github.example.com:acme/widgets.git",
		} {
			env := GHTokenEnv(repoWithOrigin(t, origin), "tok")
			assert.Equal(t, []string{"GH_ENTERPRISE_TOKEN=tok", "GH_HOST=github.example.com"}, env, origin)
		}
	})

	t.Run("no token, no env", func(t *testing.T) {
		assert.Nil(t, GHTokenEnv(repoWithOrigin(t, "https://github.example.com/a/b"), ""))
	})

	t.Run("an ssh port is not part of GH_HOST", func(t *testing.T) {
		env := GHTokenEnv(repoWithOrigin(t, "ssh://git@github.example.com:2222/acme/widgets.git"), "tok")
		assert.Equal(t, []string{"GH_ENTERPRISE_TOKEN=tok", "GH_HOST=github.example.com"}, env)
	})
}

// Raw git commands get the token only for the clone's own server.
func TestGitHTTPSAuthEnvFollowsTheCloneHost(t *testing.T) {
	enterprise := gitHTTPSAuthEnv(repoWithOrigin(t, "https://github.example.com/acme/widgets.git"), "tok")
	assert.Contains(t, enterprise, "GIT_CONFIG_KEY_0=url.https://x-access-token:tok@github.example.com/.insteadOf")
	assert.Contains(t, enterprise, "GIT_CONFIG_VALUE_0=https://github.example.com/")
	for _, kv := range enterprise {
		assert.NotContains(t, kv, "@github.com/", "an Enterprise token must not be rewritten onto github.com")
	}

	public := gitHTTPSAuthEnv(repoWithOrigin(t, "https://github.com/acme/widgets.git"), "tok")
	assert.Contains(t, public, "GIT_CONFIG_KEY_0=url.https://x-access-token:tok@github.com/.insteadOf")
	assert.Contains(t, public, "GIT_CONFIG_VALUE_0=https://github.com/")
}

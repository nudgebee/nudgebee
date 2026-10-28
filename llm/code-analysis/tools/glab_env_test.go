package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGLabTokenEnv(t *testing.T) {
	t.Run("gitlab.com needs only GITLAB_TOKEN", func(t *testing.T) {
		for _, origin := range []string{"https://gitlab.com/acme/widgets.git", "git@gitlab.com:acme/widgets.git", ""} {
			assert.Equal(t, []string{"GITLAB_TOKEN=tok"}, GLabTokenEnv(repoWithOrigin(t, origin), "tok"), origin)
		}
		assert.Equal(t, []string{"GITLAB_TOKEN=tok"}, GLabTokenEnv(t.TempDir(), "tok"), "not a clone")
	})

	// glab refuses a clone whose origin is not a host it knows (#42615).
	t.Run("a self-hosted remote also gets GITLAB_HOST", func(t *testing.T) {
		cases := map[string]string{
			"https://code.acme.com/team/widgets.git":               "https://code.acme.com",
			"https://oauth2:secret@Code.Acme.com/team/widgets.git": "https://code.acme.com",
			"https://code.acme.com:8443/team/widgets.git":          "https://code.acme.com:8443",
			"http://code.acme.com/team/widgets.git":                "http://code.acme.com",
			"git@code.acme.com:team/sub/widgets.git":               "https://code.acme.com",
			"ssh://git@code.acme.com:2222/team/widgets.git":        "https://code.acme.com",
		}
		for origin, host := range cases {
			env := GLabTokenEnv(repoWithOrigin(t, origin), "tok")
			assert.Equal(t, []string{"GITLAB_TOKEN=tok", "GITLAB_HOST=" + host}, env, origin)
		}
	})

	t.Run("no token, no env", func(t *testing.T) {
		assert.Nil(t, GLabTokenEnv(repoWithOrigin(t, "https://code.acme.com/a/b"), ""))
	})
}

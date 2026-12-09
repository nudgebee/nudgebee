package agents

import (
	"os/exec"
	"testing"

	"nudgebee/code-analysis-agent/internal/gitprovider"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPRFollowupCLIEnvByHost(t *testing.T) {
	clone := func(origin string) string {
		dir := t.TempDir()
		require.NoError(t, exec.Command("git", "-C", dir, "init", "-q").Run())
		require.NoError(t, exec.Command("git", "-C", dir, "remote", "add", "origin", origin).Run())
		return dir
	}
	// Only the entries buildCLIEnv appends after the inherited environment.
	appended := func(a *PRFollowupAgent) []string {
		t.Setenv("GITHUB_TOKEN", "")
		t.Setenv("GH_TOKEN", "")
		var out []string
		for _, kv := range a.buildCLIEnv() {
			switch kv {
			case "GITHUB_TOKEN=tok", "GH_TOKEN=tok", "GH_ENTERPRISE_TOKEN=tok", "GH_HOST=github.example.com":
				out = append(out, kv)
			}
		}
		return out
	}

	public := &PRFollowupAgent{workspaceDir: clone("https://github.com/acme/widgets.git"), gitToken: "tok", provider: gitprovider.GitProviderGitHub}
	assert.Equal(t, []string{"GITHUB_TOKEN=tok", "GH_TOKEN=tok"}, appended(public))

	enterprise := &PRFollowupAgent{workspaceDir: clone("https://github.example.com/acme/widgets.git"), gitToken: "tok", provider: gitprovider.GitProviderGitHub}
	assert.Equal(t, []string{"GH_ENTERPRISE_TOKEN=tok", "GH_HOST=github.example.com"}, appended(enterprise))
}

// gh pr create prints the PR URL of whichever server the clone is on; an
// Enterprise PR used to be reported as "GitHub CLI did not return PR URL".
func TestIsGitHubPRURL(t *testing.T) {
	for _, ok := range []string{
		"https://github.com/acme/widgets/pull/12",
		"https://github.example.com/acme/widgets/pull/12",
		"https://github.com/acme/widgets/pull/12/",
		"https://github.com/acme/widgets/pull/12?notification_referrer_id=x",
		"https://github.com/acme/widgets/pull/12#discussion_r1",
	} {
		assert.True(t, isGitHubPRURL(ok), ok)
	}
	for _, notPR := range []string{
		"",
		"Creating pull request for nb/fix into main in acme/widgets",
		"https://github.com/acme/widgets",
		"https://github.com/acme/widgets/pull/12 extra",
		"https://gitlab.example.com/group/project/-/merge_requests/3",
		"http://github.example.com/acme/widgets/pull/12",
	} {
		assert.False(t, isGitHubPRURL(notPR), notPR)
	}
}

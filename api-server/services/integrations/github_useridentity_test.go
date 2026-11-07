package integrations

import (
	"context"
	"testing"

	"nudgebee/services/integrations/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func githubUsersConfig(raw string) []core.IntegrationConfigValue {
	return []core.IntegrationConfigValue{{Name: GithubConfigUsers, Value: raw}}
}

func TestGithubIssues_ListUsers_DedupesAcrossRepositories(t *testing.T) {
	users, err := GithubIssues{}.ListUsers(context.Background(), githubUsersConfig(
		`[{"repository":"acme/one","users":["alice","bob"]},{"repository":"acme/two","users":["bob","carol"]}]`))
	require.NoError(t, err)
	logins := []string{}
	for _, u := range users {
		logins = append(logins, u.ID)
	}
	assert.Equal(t, []string{"alice", "bob", "carol"}, logins)
}

// ticket-server stores a repository whose collaborators the token was refused
// with no users and users_unreadable set. Its collaborators are unknown, not
// gone, so the list is flagged incomplete and identity sync prunes nobody. The
// users that were read are still returned.
func TestGithubIssues_ListUsers_UnreadableRepositoryIsIncomplete(t *testing.T) {
	users, err := GithubIssues{}.ListUsers(context.Background(), githubUsersConfig(
		`[{"repository":"acme/one","users":["alice"]},{"repository":"acme/secret","users":[],"users_unreadable":true}]`))
	require.ErrorIs(t, err, core.ErrIncompleteUserList)
	assert.Contains(t, err.Error(), "acme/secret")
	require.Len(t, users, 1)
	assert.Equal(t, "alice", users[0].ID)
}

// Config written before users_unreadable existed has no flag and is read as
// complete, as it was before.
func TestGithubIssues_ListUsers_ConfigWithoutFlagIsComplete(t *testing.T) {
	users, err := GithubIssues{}.ListUsers(context.Background(), githubUsersConfig(
		`[{"repository":"acme/one","users":["alice"]},{"repository":"acme/two","users":[]}]`))
	require.NoError(t, err)
	assert.Len(t, users, 1)
}

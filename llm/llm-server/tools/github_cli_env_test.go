package tools

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// gh ignores GITHUB_TOKEN for an Enterprise host, and would send it to
// github.com; an Enterprise token travels as GH_ENTERPRISE_TOKEN for its host.
func TestGithubCLIEnv(t *testing.T) {
	for _, public := range []string{"", "api.github.com", "https://github.com"} {
		assert.Equal(t, map[string]string{"GITHUB_TOKEN": "tok"}, githubCLIEnv(public, "tok"), public)
	}
	for _, enterprise := range []string{"https://github.example.com", "github.example.com", "https://github.example.com/api/v3"} {
		assert.Equal(t, map[string]string{"GH_ENTERPRISE_TOKEN": "tok", "GH_HOST": "github.example.com"}, githubCLIEnv(enterprise, "tok"), enterprise)
	}
}

package integrations

import (
	"context"
	"net/http"
	"net/http/httptest"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestGitlab_Name(t *testing.T) {
	integration := Gitlab{}
	assert.Equal(t, IntegrationGitlab, integration.Name())
	assert.Equal(t, "gitlab", integration.Name())
}

func TestGitlab_Category(t *testing.T) {
	integration := Gitlab{}
	assert.Equal(t, core.IntegrationCategoryTicketing, integration.Category())
}

func TestGitlab_ConfigSchema(t *testing.T) {
	integration := Gitlab{}
	schema := integration.ConfigSchema()

	// Test schema type
	assert.Equal(t, core.ToolSchemaTypeObject, schema.Type)

	// Test required fields
	assert.Contains(t, schema.Required, GitlabConfigUsername)
	assert.Contains(t, schema.Required, GitlabConfigPassword)
	assert.Len(t, schema.Required, 2)

	// Test all properties exist
	assert.Contains(t, schema.Properties, GitlabConfigUrl)
	assert.Contains(t, schema.Properties, GitlabConfigUsername)
	assert.Contains(t, schema.Properties, GitlabConfigPassword)
	assert.Contains(t, schema.Properties, GitlabConfigGroup)
	assert.Len(t, schema.Properties, 4)

	// Test default values
	assert.Equal(t, "https://gitlab.com", schema.Properties[GitlabConfigUrl].Default)

	// Test encryption flag for password
	assert.True(t, schema.Properties[GitlabConfigPassword].IsEncrypted)
	assert.False(t, schema.Properties[GitlabConfigUsername].IsEncrypted)
	assert.False(t, schema.Properties[GitlabConfigUrl].IsEncrypted)

	// Test property types
	assert.Equal(t, core.ToolSchemaTypeString, schema.Properties[GitlabConfigUrl].Type)
	assert.Equal(t, core.ToolSchemaTypeString, schema.Properties[GitlabConfigUsername].Type)
	assert.Equal(t, core.ToolSchemaTypeString, schema.Properties[GitlabConfigPassword].Type)

	// Test descriptions are not empty
	assert.NotEmpty(t, schema.Properties[GitlabConfigUrl].Description)
	assert.NotEmpty(t, schema.Properties[GitlabConfigUsername].Description)
	assert.NotEmpty(t, schema.Properties[GitlabConfigPassword].Description)
}

func TestGitlab_ValidateConfig_MissingUsername(t *testing.T) {
	integration := Gitlab{}
	securityContext := &security.SecurityContext{}

	configValues := []core.IntegrationConfigValue{
		{
			Name:  GitlabConfigPassword,
			Value: "test-token",
		},
	}

	errors := integration.ValidateConfig(securityContext, configValues, "")
	assert.Len(t, errors, 1)
	assert.Contains(t, errors[0].Error(), "gitlab username is required")
}

func TestGitlab_ValidateConfig_MissingPassword(t *testing.T) {
	integration := Gitlab{}
	securityContext := &security.SecurityContext{}

	configValues := []core.IntegrationConfigValue{
		{
			Name:  GitlabConfigUsername,
			Value: "testuser",
		},
	}

	errors := integration.ValidateConfig(securityContext, configValues, "")
	assert.Len(t, errors, 1)
	assert.Contains(t, errors[0].Error(), "gitlab personal access token is required")
}

func TestGitlab_ValidateConfig_EmptyValues(t *testing.T) {
	integration := Gitlab{}
	securityContext := &security.SecurityContext{}

	// Test with completely empty config
	errors := integration.ValidateConfig(securityContext, []core.IntegrationConfigValue{}, "")
	assert.Len(t, errors, 1)
	assert.Contains(t, errors[0].Error(), "gitlab username is required")
}

func TestGitlab_ValidateConfig_EmptyUsername(t *testing.T) {
	integration := Gitlab{}
	securityContext := &security.SecurityContext{}

	configValues := []core.IntegrationConfigValue{
		{
			Name:  GitlabConfigUsername,
			Value: "",
		},
		{
			Name:  GitlabConfigPassword,
			Value: "test-token",
		},
	}

	errors := integration.ValidateConfig(securityContext, configValues, "")
	assert.Len(t, errors, 1)
	assert.Contains(t, errors[0].Error(), "gitlab username is required")
}

func TestGitlab_ValidateConfig_EmptyPassword(t *testing.T) {
	integration := Gitlab{}
	securityContext := &security.SecurityContext{}

	configValues := []core.IntegrationConfigValue{
		{
			Name:  GitlabConfigUsername,
			Value: "testuser",
		},
		{
			Name:  GitlabConfigPassword,
			Value: "",
		},
	}

	errors := integration.ValidateConfig(securityContext, configValues, "")
	assert.Len(t, errors, 1)
	assert.Contains(t, errors[0].Error(), "gitlab personal access token is required")
}

// validateGitlabAgainst runs ValidateConfig for "testuser" against a fake GitLab.
func validateGitlabAgainst(t *testing.T, handler http.HandlerFunc) []error {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return Gitlab{}.ValidateConfig(&security.SecurityContext{}, []core.IntegrationConfigValue{
		{Name: GitlabConfigUrl, Value: server.URL},
		{Name: GitlabConfigUsername, Value: "testuser"},
		{Name: GitlabConfigPassword, Value: "test-token"},
	}, "")
}

func TestGitlab_ValidateConfig_InvalidToken(t *testing.T) {
	var path, token string
	errors := validateGitlabAgainst(t, func(w http.ResponseWriter, r *http.Request) {
		path, token = r.URL.Path, r.Header.Get("Private-Token")
		w.WriteHeader(http.StatusUnauthorized)
	})
	assert.Len(t, errors, 1)
	assert.Contains(t, errors[0].Error(), "gitlab authentication failed")
	// The configured URL and token are the ones used.
	assert.Equal(t, "/api/v4/user", path)
	assert.Equal(t, "test-token", token)
}

func TestGitlab_ValidateConfig_ValidToken(t *testing.T) {
	errors := validateGitlabAgainst(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":1,"username":"testuser"}`))
	})
	assert.Empty(t, errors)
}

// A rate-limited GitLab must not hold the check until its reset time.
func TestCheckGitlabToken_StopsWhenRateLimited(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Ratelimit-Reset", strconv.FormatInt(time.Now().Add(time.Minute).Unix(), 10))
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	start := time.Now()
	err := checkGitlabToken(ctx, server.URL, "testuser", "test-token")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Less(t, time.Since(start), 10*time.Second)
}

func TestGitlab_Integration_Registration(t *testing.T) {
	// Test that the integration is registered correctly
	integration, found := core.GetIntegration(IntegrationGitlab)
	assert.True(t, found)
	assert.NotNil(t, integration)
	assert.Equal(t, IntegrationGitlab, integration.Name())
	assert.Equal(t, core.IntegrationCategoryTicketing, integration.Category())
}

func TestGitlab_Integration_Registration_CaseInsensitive(t *testing.T) {
	// Test case-insensitive lookup
	integration1, found1 := core.GetIntegration("gitlab")
	integration2, found2 := core.GetIntegration("GITLAB")
	integration3, found3 := core.GetIntegration("GitLab")

	assert.True(t, found1)
	assert.True(t, found2)
	assert.True(t, found3)
	assert.Equal(t, integration1.Name(), integration2.Name())
	assert.Equal(t, integration2.Name(), integration3.Name())
}

// TestGitlab_ValidateConfig_RealCredentials tests with real GitLab credentials
// This test is skipped unless GITLAB_TEST_TOKEN and GITLAB_TEST_USERNAME env vars are set
func TestGitlab_ValidateConfig_RealCredentials(t *testing.T) {
	token := os.Getenv("GITLAB_TEST_TOKEN")
	username := os.Getenv("GITLAB_TEST_USERNAME")
	url := os.Getenv("GITLAB_TEST_URL")

	if token == "" || username == "" {
		t.Skip("Skipping real GitLab API test: GITLAB_TEST_TOKEN and GITLAB_TEST_USERNAME not set")
	}

	integration := Gitlab{}
	securityContext := &security.SecurityContext{}

	configValues := []core.IntegrationConfigValue{
		{
			Name:  GitlabConfigUsername,
			Value: username,
		},
		{
			Name:  GitlabConfigPassword,
			Value: token,
		},
	}

	if url != "" {
		configValues = append(configValues, core.IntegrationConfigValue{
			Name:  GitlabConfigUrl,
			Value: url,
		})
	}

	errors := integration.ValidateConfig(securityContext, configValues, "")
	assert.Empty(t, errors, "Expected no errors with valid credentials")
}

// TestGitlab_ValidateConfig_UsernameMismatch tests that username mismatch is detected
func TestGitlab_ValidateConfig_UsernameMismatch(t *testing.T) {
	token := os.Getenv("GITLAB_TEST_TOKEN")
	username := os.Getenv("GITLAB_TEST_USERNAME")
	if token == "" || username == "" {
		t.Skip("Skipping username mismatch test: GITLAB_TEST_TOKEN and GITLAB_TEST_USERNAME not set")
	}

	integration := Gitlab{}
	securityContext := &security.SecurityContext{}

	// Use a wrong username with valid token
	configValues := []core.IntegrationConfigValue{
		{
			Name:  GitlabConfigUsername,
			Value: "wrong-username-that-does-not-match",
		},
		{
			Name:  GitlabConfigPassword,
			Value: token,
		},
	}

	errors := integration.ValidateConfig(securityContext, configValues, "")
	assert.Len(t, errors, 1)
	assert.Contains(t, errors[0].Error(), "gitlab username mismatch")
}

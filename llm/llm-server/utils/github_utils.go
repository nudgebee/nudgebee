package utils

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/go-github/v66/github"
	"golang.org/x/oauth2"
)

// ErrGithubAppOnEnterprise: Nudgebee's GitHub App is registered on github.com,
// and its signed JWT must never be sent to another host.
var ErrGithubAppOnEnterprise = errors.New("the Nudgebee GitHub App works only with github.com; for GitHub Enterprise Server use your own GitHub App or a personal access token")

// GithubApp is a GitHub App an integration registered itself (its app_id and
// private_key). The zero value means Nudgebee's App, whose key comes from the
// environment and is only ever used on github.com.
type GithubApp struct {
	ID            string
	PrivateKeyPEM string
}

// Own reports whether the integration brings its own App.
func (a GithubApp) Own() bool { return a.ID != "" && a.PrivateKeyPEM != "" }

// IsPublicGithub reports whether an integration's stored url is github.com:
// empty, github.com, www.github.com or api.github.com, any port.
func IsPublicGithub(apiUrl string) bool {
	u := strings.TrimSpace(apiUrl)
	if u == "" {
		return true
	}
	if !strings.Contains(u, "://") {
		u = "https://" + u
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return false // unknown host: never treat it as github.com
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "", "github.com", "www.github.com", "api.github.com":
		return true
	}
	return false
}

// CreateGithubClient creates a GitHub client based on the authentication type.
// It supports both "token" authentication and "application" (GitHub App) authentication.
// For GitHub App authentication, the password field contains the installation_id
// and app is the integration's own App (zero for Nudgebee's).
// apiUrl parameter supports GitHub Enterprise installations (e.g., "https://github.mycompany.com/api/v3")
func CreateGithubClient(ctx context.Context, apiUrl, authType, username, password string, app GithubApp) (*github.Client, error) {
	var client *github.Client
	var err error

	switch authType {
	case "token":
		// Token-based authentication
		client = github.NewClient(nil).WithAuthToken(password)
	case "application":
		// GitHub App authentication - password contains installation_id
		installationID := int64(0)
		if _, err := fmt.Sscanf(password, "%d", &installationID); err != nil {
			return nil, fmt.Errorf("invalid installation_id in password field: %w", err)
		}
		if installationID == 0 {
			return nil, fmt.Errorf("installation_id is required for GitHub App authentication")
		}
		client, err = CreateGithubClientWithInstallationToken(ctx, apiUrl, app, installationID)
		if err != nil {
			return nil, err
		}
		return client, nil
	default:
		// Basic authentication (legacy)
		tp := github.BasicAuthTransport{
			Username: username,
			Password: password,
		}
		client = github.NewClient(tp.Client())
	}

	// Configure for GitHub Enterprise if apiUrl is provided and not github.com
	if client != nil && !IsPublicGithub(apiUrl) {
		client, err = configureEnterpriseURLs(client, apiUrl)
		if err != nil {
			return nil, err
		}
	}

	return client, nil
}

// CreateGithubClientWithInstallationToken creates a GitHub client using GitHub App installation token.
// apiUrl parameter supports GitHub Enterprise installations.
func CreateGithubClientWithInstallationToken(ctx context.Context, apiUrl string, app GithubApp, installationID int64) (*github.Client, error) {
	token, err := GetGithubAppInstallationToken(ctx, apiUrl, app, installationID)
	if err != nil {
		return nil, err
	}

	ts := oauth2.StaticTokenSource(
		&oauth2.Token{AccessToken: token},
	)
	tc := oauth2.NewClient(ctx, ts)

	client := github.NewClient(tc)

	// Configure for GitHub Enterprise if apiUrl is provided and not github.com
	if !IsPublicGithub(apiUrl) {
		client, err = configureEnterpriseURLs(client, apiUrl)
		if err != nil {
			return nil, err
		}
	}

	return client, nil
}

// GetGithubAppInstallationToken retrieves an installation access token for a
// GitHub App: the integration's own App on its own server, or Nudgebee's App
// on github.com only, so Nudgebee's signed JWT never reaches another host.
func GetGithubAppInstallationToken(ctx context.Context, apiUrl string, app GithubApp, installationID int64) (string, error) {
	if !app.Own() {
		if !IsPublicGithub(apiUrl) {
			return "", ErrGithubAppOnEnterprise
		}
		app = GithubApp{ID: os.Getenv("GITHUB_APP_ID"), PrivateKeyPEM: os.Getenv("GITHUB_PRIVATE_KEY")}
		if app.ID == "" {
			return "", fmt.Errorf("GITHUB_APP_ID environment variable is not set")
		}
		if app.PrivateKeyPEM == "" {
			return "", fmt.Errorf("GITHUB_PRIVATE_KEY environment variable is not set")
		}
	}

	privateKey, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(replaceEscapedNewlines(app.PrivateKeyPEM)))
	if err != nil {
		return "", fmt.Errorf("failed to parse GitHub App private key: %w", err)
	}

	// JWT for GitHub App
	now := time.Now()
	claims := jwt.RegisteredClaims{
		IssuedAt:  jwt.NewNumericDate(now.Add(-60 * time.Second)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)), // GitHub rejects exp > 10m; leave room for clock skew
		Issuer:    app.ID,
	}

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signedJWT, err := token.SignedString(privateKey)
	if err != nil {
		return "", fmt.Errorf("failed to sign JWT: %w", err)
	}

	// Build installation token URL (supports GitHub Enterprise)
	installationTokenURL := buildInstallationTokenURL(apiUrl, installationID)

	req, err := http.NewRequestWithContext(ctx, "POST", installationTokenURL, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+signedJWT)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	client := &http.Client{
		Timeout: 30 * time.Second,
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("failed to make request to GitHub API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusCreated {
		body, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("failed to create installation token, status: %s, body: %s", resp.Status, string(body))
	}

	var result struct {
		Token string `json:"token"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", fmt.Errorf("failed to decode token response: %w", err)
	}

	return result.Token, nil
}

// replaceEscapedNewlines replaces escaped newline characters with actual newlines.
func replaceEscapedNewlines(privateKeyPEM string) string {
	return strings.ReplaceAll(privateKeyPEM, `\n`, "\n")
}

// buildInstallationTokenURL constructs the installation token URL for GitHub or GitHub Enterprise.
func buildInstallationTokenURL(apiUrl string, installationID int64) string {
	// Default to GitHub.com
	if IsPublicGithub(apiUrl) {
		return fmt.Sprintf("https://api.github.com/app/installations/%d/access_tokens", installationID)
	}

	// For GitHub Enterprise, ensure we have the correct API endpoint
	baseURL := strings.TrimSuffix(apiUrl, "/")

	// If the URL doesn't end with /api/v3, append it
	if !strings.HasSuffix(baseURL, "/api/v3") {
		baseURL = baseURL + "/api/v3"
	}

	return fmt.Sprintf("%s/app/installations/%d/access_tokens", baseURL, installationID)
}

// configureEnterpriseURLs configures the GitHub client for Enterprise installations.
func configureEnterpriseURLs(client *github.Client, apiUrl string) (*github.Client, error) {
	baseURL := strings.TrimSuffix(apiUrl, "/")

	// Ensure it ends with /api/v3 for GitHub Enterprise
	if !strings.HasSuffix(baseURL, "/api/v3") {
		baseURL = baseURL + "/api/v3"
	}

	// Add trailing slash for go-github compatibility
	if !strings.HasSuffix(baseURL, "/") {
		baseURL += "/"
	}

	// Upload URL is typically the same for GitHub Enterprise
	uploadURL := baseURL

	var err error
	client, err = client.WithEnterpriseURLs(baseURL, uploadURL)
	if err != nil {
		return nil, fmt.Errorf("failed to configure GitHub Enterprise URLs: %w", err)
	}

	return client, nil
}

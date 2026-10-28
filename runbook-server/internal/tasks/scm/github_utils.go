package scm

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/tasks/safehttp"
	"os"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/go-github/v66/github"
	"golang.org/x/oauth2"
)

// CreateGithubClient creates a GitHub client based on the authentication type.
// It supports both "token" authentication and "application" (GitHub App) authentication.
// For GitHub App authentication, the password field contains the installation_id.
// apiUrl parameter supports GitHub Enterprise installations (e.g., "https://github.mycompany.com/api/v3")
func CreateGithubClient(ctx context.Context, apiUrl, authType, username, password string, app GithubApp) (*github.Client, error) {
	// SSRF defense: apiUrl is workflow-supplied (for GitHub Enterprise). Empty
	// is fine — go-github defaults to api.github.com. Non-empty must resolve to
	// a public IP. The direct HTTP call in GetGithubAppInstallationToken below
	// also wires a safe transport for DNS-rebinding defense; calls made via the
	// go-github library still inherit the validation here (URL-shape only).
	if apiUrl != "" {
		if err := safehttp.ValidateURL(apiUrl); err != nil {
			return nil, fmt.Errorf("github apiUrl failed safety validation: %w", err)
		}
	}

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
	default:
		// Basic authentication (legacy)
		tp := github.BasicAuthTransport{
			Username: username,
			Password: password,
		}
		client = github.NewClient(tp.Client())
	}

	// Configure for GitHub Enterprise if apiUrl is provided and not github.com
	if client != nil && !isPublicGithub(apiUrl) {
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
	// SSRF defense — also enforced in GetGithubAppInstallationToken below; this
	// is a second gate for callers that bypass CreateGithubClient.
	if apiUrl != "" {
		if err := safehttp.ValidateURL(apiUrl); err != nil {
			return nil, fmt.Errorf("github apiUrl failed safety validation: %w", err)
		}
	}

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
	if !isPublicGithub(apiUrl) {
		client, err = configureEnterpriseURLs(client, apiUrl)
		if err != nil {
			return nil, err
		}
	}

	return client, nil
}

// ErrGithubAppOnEnterprise: Nudgebee's GitHub App is registered on github.com,
// and its signed JWT must never be sent to another host.
var ErrGithubAppOnEnterprise = errors.New("the Nudgebee GitHub App works only with github.com; for GitHub Enterprise Server use your own GitHub App or a personal access token")

// GithubApp is a GitHub App an integration registered on its own server. The
// zero value means Nudgebee's App, whose key is configured globally and is
// only ever used on github.com.
type GithubApp struct {
	ID            string
	PrivateKeyPEM string
}

// Own reports whether the integration brings its own App.
func (a GithubApp) Own() bool { return a.ID != "" && a.PrivateKeyPEM != "" }

// IsPublicGithub reports whether an integration's url is github.com (see
// isPublicGithub).
func IsPublicGithub(apiUrl string) bool { return isPublicGithub(apiUrl) }

// isPublicGithub reports whether apiUrl is github.com (empty, github.com,
// www.github.com or api.github.com, any port), by hostname.
func isPublicGithub(apiUrl string) bool {
	u := strings.TrimSpace(apiUrl)
	if u == "" {
		return true
	}
	if !strings.Contains(u, "://") {
		u = "https://" + u
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return false
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "github.com", "www.github.com", "api.github.com":
		return true
	}
	return false
}

// githubCLIEnv authenticates the gh CLI against the integration's server. gh
// reads GITHUB_TOKEN only for github.com; an Enterprise Server needs
// GH_ENTERPRISE_TOKEN and GH_HOST, and its token must never be set as
// GITHUB_TOKEN, which gh would send to github.com.
func githubCLIEnv(apiUrl, token string) map[string]string {
	if isPublicGithub(apiUrl) {
		return map[string]string{"GITHUB_TOKEN": token}
	}
	u := strings.TrimSpace(apiUrl)
	if !strings.Contains(u, "://") {
		u = "https://" + u
	}
	host := strings.ToLower(u)
	if parsed, err := url.Parse(u); err == nil {
		host = strings.ToLower(parsed.Host)
	}
	return map[string]string{"GH_ENTERPRISE_TOKEN": token, "GH_HOST": host}
}

// GetGithubAppInstallationToken retrieves an installation access token for a GitHub App.
// An integration with its own App signs with that App's key against its own
// server; otherwise Nudgebee's App is used, and only on github.com.
func GetGithubAppInstallationToken(ctx context.Context, apiUrl string, app GithubApp, installationID int64) (string, error) {
	appID, privateKeyPEM := app.ID, app.PrivateKeyPEM
	if !app.Own() {
		if !isPublicGithub(apiUrl) {
			return "", ErrGithubAppOnEnterprise
		}
		appID = os.Getenv("GITHUB_APP_ID")
		if appID == "" {
			return "", fmt.Errorf("GITHUB_APP_ID environment variable is not set")
		}

		privateKeyPEM = os.Getenv("GITHUB_PRIVATE_KEY")
		if privateKeyPEM == "" {
			if base64Key := os.Getenv("GITHUB_PRIVATE_KEY_BASE64"); base64Key != "" {
				if decodedData, err := base64.StdEncoding.DecodeString(base64Key); err == nil {
					privateKeyPEM = string(decodedData)
				}
			}
			if privateKeyPEM == "" {
				return "", fmt.Errorf("GITHUB_PRIVATE_KEY or GITHUB_PRIVATE_KEY_BASE64 environment variable is not set")
			}
		}
	}

	privateKeyPEM = replaceEscapedNewlines(privateKeyPEM)
	privateKey, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(privateKeyPEM))
	if err != nil {
		return "", fmt.Errorf("failed to parse private key: %w", err)
	}

	// JWT for GitHub App
	now := time.Now()
	claims := jwt.RegisteredClaims{
		IssuedAt:  jwt.NewNumericDate(now.Add(-60 * time.Second)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)), // GitHub rejects exp > 10m; leave room for clock skew
		Issuer:    appID,
	}

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signedJWT, err := token.SignedString(privateKey)
	if err != nil {
		return "", fmt.Errorf("failed to sign JWT: %w", err)
	}

	// Build installation token URL (supports GitHub Enterprise).
	// SSRF defense: validate the constructed URL so even callers that skipped
	// the entry-point checks are gated, and DNS-rebinding is closed via the
	// transport DialContext below.
	installationTokenURL := buildInstallationTokenURL(apiUrl, installationID)
	if err := safehttp.ValidateURL(installationTokenURL); err != nil {
		return "", fmt.Errorf("github installation token url failed safety validation: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, "POST", installationTokenURL, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+signedJWT)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	client := &http.Client{
		Timeout: 30 * time.Second,
		Transport: &http.Transport{
			DialContext: safehttp.NewSafeDialContext(30 * time.Second),
		},
		CheckRedirect: safehttp.SafeCheckRedirect,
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
	body, err := io.ReadAll(resp.Body) // Read the body first
	if err != nil {
		return "", fmt.Errorf("failed to read token response body: %w", err)
	}
	if err := common.UnmarshalJson(body, &result); err != nil { // Use common.UnmarshalJson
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
	if isPublicGithub(apiUrl) {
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

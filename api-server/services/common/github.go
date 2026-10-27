package common

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"nudgebee/services/config"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v4"
)

const githubPublicHost = "github.com"

// ErrGithubAppOnEnterprise: Nudgebee's GitHub App is registered on github.com,
// and its signed JWT must never be sent to another host.
var ErrGithubAppOnEnterprise = errors.New("GitHub App authentication works only with github.com; use a personal access token for GitHub Enterprise Server")

// GithubEndpoints is where one GitHub integration's server answers.
type GithubEndpoints struct {
	Host string // lower-case host[:port]; "github.com" for public GitHub
	API  string // REST root, no trailing slash
	Web  string // web root with a trailing slash; clone URLs start with it
}

func (e GithubEndpoints) IsPublic() bool { return e.Host == githubPublicHost }

// GithubEndpointsFor reads a GitHub integration's stored url. Stored values
// vary: empty, a bare "api.github.com", "https://github.com", or an Enterprise
// host with or without its /api/v3 suffix.
func GithubEndpointsFor(configuredURL string) GithubEndpoints {
	scheme, host, _ := splitGithubURL(configuredURL)
	if host == githubPublicHost {
		return GithubEndpoints{Host: githubPublicHost, API: "https://api.github.com", Web: "https://github.com/"}
	}
	root := scheme + "://" + host
	return GithubEndpoints{Host: host, API: root + "/api/v3", Web: root + "/"}
}

// GithubRepoFromURL splits an http(s) repository URL such as
// https://github.example.com/org/repo.git into its host, org and repo.
func GithubRepoFromURL(repoURL string) (host, org, repo string, err error) {
	_, host, path := splitGithubURL(repoURL)
	parts := strings.Split(strings.TrimSuffix(strings.Trim(path, "/"), ".git"), "/")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", "", fmt.Errorf("invalid GitHub repo URL: %s (expected format: https://<host>/org/repo)", repoURL)
	}
	return host, parts[0], parts[1], nil
}

// splitGithubURL returns the scheme, canonical host and path of u. An empty
// or public-GitHub host (github.com, www.github.com, api.github.com) is
// "github.com".
func splitGithubURL(u string) (scheme, host, path string) {
	u = strings.TrimSpace(u)
	if u != "" && !strings.Contains(u, "://") {
		u = "https://" + u
	}
	scheme = "https"
	hostname := ""
	if parsed, err := url.Parse(u); err == nil {
		host = strings.ToLower(parsed.Host)
		hostname = strings.ToLower(parsed.Hostname())
		path = parsed.Path
		if parsed.Scheme == "http" {
			scheme = "http"
		}
	}
	switch hostname {
	case "", githubPublicHost, "www.github.com", "api.github.com":
		host = githubPublicHost
	}
	return scheme, host, path
}

// GetGithubAppInstallationToken generates an installation access token for a GitHub App
// installationID can be either int64, int, or string (will be converted)
func GetGithubAppInstallationToken(ctx context.Context, installationID any) (string, error) {
	// Convert installationID to int64
	var instID int64
	var err error
	switch v := installationID.(type) {
	case int64:
		instID = v
	case string:
		instID, err = strconv.ParseInt(v, 10, 64)
		if err != nil {
			return "", fmt.Errorf("invalid installation ID: %w", err)
		}
	case int:
		instID = int64(v)
	default:
		return "", fmt.Errorf("installation ID must be int64, int, or string, got %T", installationID)
	}

	appID := config.Config.GithubAppId
	if appID == "" {
		return "", fmt.Errorf("GITHUB_APP_ID is not configured")
	}

	privateKeyPEM := config.Config.GithubPrivateKey
	if privateKeyPEM == "" {
		return "", fmt.Errorf("GITHUB_PRIVATE_KEY is not configured")
	}

	// Replace escaped newlines (\\n) with actual newlines
	privateKeyPEM = strings.ReplaceAll(privateKeyPEM, `\n`, "\n")
	privateKey, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(privateKeyPEM))
	if err != nil {
		return "", fmt.Errorf("failed to parse private key: %w", err)
	}

	// Create JWT for GitHub App authentication
	now := time.Now()
	claims := jwt.RegisteredClaims{
		IssuedAt:  jwt.NewNumericDate(now.Add(-60 * time.Second)), // Issued 60 seconds in the past to account for clock drift
		ExpiresAt: jwt.NewNumericDate(now.Add(10 * time.Minute)),
		Issuer:    appID,
	}

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signedJWT, err := token.SignedString(privateKey)
	if err != nil {
		return "", fmt.Errorf("failed to sign JWT: %w", err)
	}

	// Request installation access token from GitHub
	url := fmt.Sprintf("https://api.github.com/app/installations/%d/access_tokens", instID)
	req, err := http.NewRequestWithContext(ctx, "POST", url, nil)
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
	defer func() {
		_ = resp.Body.Close()
	}()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response body: %w", err)
	}

	if resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("failed to create installation token, status: %s, body: %s", resp.Status, string(body))
	}

	var result struct {
		Token string `json:"token"`
	}
	if err := UnmarshalJson(body, &result); err != nil {
		return "", fmt.Errorf("failed to decode token response: %w", err)
	}

	return result.Token, nil
}

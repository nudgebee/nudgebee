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
var ErrGithubAppOnEnterprise = errors.New("the Nudgebee GitHub App works only with github.com; for GitHub Enterprise Server use your own GitHub App or a personal access token")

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

// GithubApp is a GitHub App that an integration registered on its own server.
// The zero value means Nudgebee's App, whose key is configured globally.
type GithubApp struct {
	ID            string
	PrivateKeyPEM string
}

// Own reports whether the integration brings its own App.
func (a GithubApp) Own() bool { return a.ID != "" && a.PrivateKeyPEM != "" }

// GetGithubAppInstallationToken mints an installation token for Nudgebee's
// own App on github.com. installationID can be int64, int, or string.
func GetGithubAppInstallationToken(ctx context.Context, installationID any) (string, error) {
	return GithubAppInstallationToken(ctx, "", GithubApp{}, installationID)
}

// GithubAppInstallationToken mints an installation token for the integration
// stored with configuredURL. An integration with its own App signs with that
// App's key against its own server; otherwise Nudgebee's App is used, and only
// on github.com, so its signed JWT never reaches another host.
func GithubAppInstallationToken(ctx context.Context, configuredURL string, app GithubApp, installationID any) (string, error) {
	instID, err := githubInstallationIDOf(installationID)
	if err != nil {
		return "", err
	}
	endpoints, signedJWT, err := githubAppJWT(configuredURL, app)
	if err != nil {
		return "", err
	}
	body, status, err := githubAppRequest(ctx, http.MethodPost, fmt.Sprintf("%s/app/installations/%d/access_tokens", endpoints.API, instID), signedJWT)
	if err != nil {
		return "", err
	}
	if status != http.StatusCreated {
		return "", fmt.Errorf("failed to create installation token, status: %d, body: %s", status, string(body))
	}
	var result struct {
		Token string `json:"token"`
	}
	if err := UnmarshalJson(body, &result); err != nil {
		return "", fmt.Errorf("failed to decode token response: %w", err)
	}
	return result.Token, nil
}

// GithubAppInstallationID finds where the integration's own App is installed
// for owner (an org, else a user), so customers need not look the id up.
func GithubAppInstallationID(ctx context.Context, configuredURL string, app GithubApp, owner string) (int64, error) {
	if !app.Own() {
		return 0, errors.New("looking up an installation needs the integration's own GitHub App")
	}
	endpoints, signedJWT, err := githubAppJWT(configuredURL, app)
	if err != nil {
		return 0, err
	}
	for _, kind := range []string{"orgs", "users"} {
		body, status, err := githubAppRequest(ctx, http.MethodGet, fmt.Sprintf("%s/%s/%s/installation", endpoints.API, kind, url.PathEscape(owner)), signedJWT)
		if err != nil {
			return 0, err
		}
		if status == http.StatusNotFound {
			continue
		}
		if status != http.StatusOK {
			return 0, fmt.Errorf("GitHub App installation lookup for %s returned %d: %s", owner, status, string(body))
		}
		var result struct {
			ID int64 `json:"id"`
		}
		if err := UnmarshalJson(body, &result); err != nil {
			return 0, fmt.Errorf("failed to decode installation response: %w", err)
		}
		return result.ID, nil
	}
	return 0, fmt.Errorf("the GitHub App is not installed on %s", owner)
}

func githubInstallationIDOf(installationID any) (int64, error) {
	switch v := installationID.(type) {
	case int64:
		return v, nil
	case int:
		return int64(v), nil
	case string:
		id, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0, fmt.Errorf("invalid installation ID: %w", err)
		}
		return id, nil
	default:
		return 0, fmt.Errorf("installation ID must be int64, int, or string, got %T", installationID)
	}
}

// githubAppJWT signs the App JWT and returns the server it may be sent to.
func githubAppJWT(configuredURL string, app GithubApp) (GithubEndpoints, string, error) {
	endpoints := GithubEndpointsFor(configuredURL)
	if !app.Own() {
		if !endpoints.IsPublic() {
			return endpoints, "", ErrGithubAppOnEnterprise
		}
		app = GithubApp{ID: config.Config.GithubAppId, PrivateKeyPEM: config.Config.GithubPrivateKey}
		if app.ID == "" {
			return endpoints, "", fmt.Errorf("GITHUB_APP_ID is not configured")
		}
		if app.PrivateKeyPEM == "" {
			return endpoints, "", fmt.Errorf("GITHUB_PRIVATE_KEY is not configured")
		}
	}
	privateKey, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(strings.ReplaceAll(app.PrivateKeyPEM, `\n`, "\n")))
	if err != nil {
		return endpoints, "", fmt.Errorf("failed to parse GitHub App private key: %w", err)
	}
	now := time.Now()
	claims := jwt.RegisteredClaims{
		IssuedAt:  jwt.NewNumericDate(now.Add(-60 * time.Second)), // clock drift
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),   // GitHub rejects exp > 10m; leave room for clock skew
		Issuer:    app.ID,
	}
	signedJWT, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(privateKey)
	if err != nil {
		return endpoints, "", fmt.Errorf("failed to sign JWT: %w", err)
	}
	return endpoints, signedJWT, nil
}

func githubAppRequest(ctx context.Context, method, target, signedJWT string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+signedJWT)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to make request to GitHub API: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to read response body: %w", err)
	}
	return body, resp.StatusCode, nil
}

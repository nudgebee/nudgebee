package clients

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"nudgebee/tickets-server/common"
	"strconv"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/google/go-github/v67/github"
	"golang.org/x/oauth2"
)

// githubHTTPTimeout bounds every GitHub HTTP request, so an unresponsive
// Enterprise Server cannot hang the caller.
const githubHTTPTimeout = 30 * time.Second

// githubHTTPClient is a package-level client reused across GitHub requests
// so connections (keep-alive) are pooled and we avoid per-call client overhead
// and socket exhaustion.
var githubHTTPClient = &http.Client{
	Timeout: githubHTTPTimeout,
}

// GithubEnterpriseAPI is the REST root (no trailing slash) of a GitHub
// Enterprise Server named by an integration's stored url, or "" for public
// GitHub (empty, bare "api.github.com", "github.com", "www.github.com", any
// port). Same rule as api-server's common.GithubEndpointsFor.
func GithubEnterpriseAPI(configuredURL string) string {
	u := strings.TrimSpace(configuredURL)
	if u == "" {
		return ""
	}
	if !strings.Contains(u, "://") {
		u = "https://" + u
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return ""
	}
	switch strings.ToLower(parsed.Hostname()) {
	case "", "github.com", "www.github.com", "api.github.com":
		return ""
	}
	scheme := "https"
	if parsed.Scheme == "http" {
		scheme = "http"
	}
	return scheme + "://" + strings.ToLower(parsed.Host) + "/api/v3"
}

// GithubGraphQLURL is the GraphQL endpoint of the integration's server.
func GithubGraphQLURL(configuredURL string) string {
	if api := GithubEnterpriseAPI(configuredURL); api != "" {
		return strings.TrimSuffix(api, "/v3") + "/graphql"
	}
	return "https://api.github.com/graphql"
}

// CreateGithubClient returns a token-authenticated client for the integration's
// server: its Enterprise Server when configuredURL names one, else github.com.
func CreateGithubClient(password, configuredURL string) (*github.Client, error) {
	client := github.NewClient(githubHTTPClient).WithAuthToken(password)
	if api := GithubEnterpriseAPI(configuredURL); api != "" {
		return client.WithEnterpriseURLs(api+"/", api+"/")
	}
	return client, nil
}

// ErrGithubAppOnEnterprise: Nudgebee's GitHub App is registered on github.com,
// and its signed JWT must never be sent to another host.
var ErrGithubAppOnEnterprise = errors.New("the Nudgebee GitHub App works only with github.com; for GitHub Enterprise Server use your own GitHub App or a personal access token")

// ErrGithubInstallationNotFound means GitHub itself answered the token exchange
// with a 404: the App has no such installation, because it was uninstalled or the
// integration now signs as a different App.
var ErrGithubInstallationNotFound = errors.New("github app installation not found")

// GithubApp is the GitHub App an integration authenticates as. ID and
// PrivateKeyPEM are the integration's own App; empty means Nudgebee's App,
// whose key is configured globally and is only ever used on github.com.
type GithubApp struct {
	URL           string // the integration's stored url
	ID            string
	PrivateKeyPEM string
}

// Own reports whether the integration brings its own App.
func (a GithubApp) Own() bool { return a.ID != "" && a.PrivateKeyPEM != "" }

func CreateGithubClientWithInstallationToken(ctx context.Context, app GithubApp, installationID int64) (*github.Client, error) {
	token, err := GetGithubAppInstallationToken(ctx, app, installationID)
	if err != nil {
		return nil, err
	}
	httpClient := oauth2.NewClient(ctx, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: token}))
	httpClient.Timeout = githubHTTPTimeout
	client := github.NewClient(httpClient)
	if api := GithubEnterpriseAPI(app.URL); api != "" {
		return client.WithEnterpriseURLs(api+"/", api+"/")
	}
	return client, nil
}

// GetGithubAppInstallationToken mints an installation token on the App's own
// server (github.com for Nudgebee's App).
func GetGithubAppInstallationToken(ctx context.Context, app GithubApp, installationID int64) (string, error) {
	api, signedJWT, err := githubAppJWT(app)
	if err != nil {
		return "", err
	}
	body, status, err := githubAppRequest(ctx, http.MethodPost, fmt.Sprintf("%s/app/installations/%d/access_tokens", api, installationID), signedJWT)
	if err != nil {
		return "", err
	}
	if status != http.StatusCreated {
		err := fmt.Errorf("failed to create installation token, status: %d, body: %s", status, string(body))
		if status == http.StatusNotFound && isGithubNotFoundBody(body) {
			return "", fmt.Errorf("%w: %w", ErrGithubInstallationNotFound, err)
		}
		return "", err
	}
	var result struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return "", fmt.Errorf("failed to decode token response: %w", err)
	}
	return result.Token, nil
}

// isGithubNotFoundBody tells GitHub's own 404 from one served by a proxy in front
// of an Enterprise Server, which says nothing about the installation.
func isGithubNotFoundBody(body []byte) bool {
	var reply struct {
		Message string `json:"message"`
	}
	return json.Unmarshal(body, &reply) == nil && reply.Message == "Not Found"
}

// githubPublicAPI is public GitHub's REST root, where Nudgebee's App lives.
var githubPublicAPI = "https://api.github.com"

// maxUserInstallationPages bounds the walk over a user's installations.
const maxUserInstallationPages = 10

// GithubUserCanAccessInstallation reports whether the GitHub user behind
// userToken, a user access token of Nudgebee's App, has access to that App's
// installationID. This is GitHub's check for an installation_id that arrived
// through a browser redirect.
func GithubUserCanAccessInstallation(ctx context.Context, userToken string, installationID int64) (bool, error) {
	if userToken == "" {
		return false, errors.New("a GitHub user access token is required")
	}
	if common.Config.GithubAppID == "" {
		return false, errors.New("GITHUB_APP_ID environment variable is not set")
	}
	appID, err := strconv.ParseInt(common.Config.GithubAppID, 10, 64)
	if err != nil {
		return false, fmt.Errorf("invalid GITHUB_APP_ID: %w", err)
	}
	for page := 1; page <= maxUserInstallationPages; page++ {
		body, status, err := githubAppRequest(ctx, http.MethodGet, fmt.Sprintf("%s/user/installations?per_page=100&page=%d", githubPublicAPI, page), userToken)
		if err != nil {
			return false, err
		}
		if status != http.StatusOK {
			return false, fmt.Errorf("GitHub user installations lookup returned %d", status)
		}
		var reply struct {
			Installations []struct {
				ID    int64 `json:"id"`
				AppID int64 `json:"app_id"`
			} `json:"installations"`
		}
		if err := json.Unmarshal(body, &reply); err != nil {
			return false, fmt.Errorf("failed to decode user installations: %w", err)
		}
		for _, installation := range reply.Installations {
			if installation.ID == installationID && installation.AppID == appID {
				return true, nil
			}
		}
		if len(reply.Installations) < 100 {
			return false, nil
		}
	}
	return false, nil
}

// GithubAppInstallationID finds where the integration's own App is installed
// for owner (an org, else a user), so customers need not look the id up.
func GithubAppInstallationID(ctx context.Context, app GithubApp, owner string) (int64, error) {
	if !app.Own() {
		return 0, errors.New("looking up an installation needs the integration's own GitHub App")
	}
	api, signedJWT, err := githubAppJWT(app)
	if err != nil {
		return 0, err
	}
	for _, kind := range []string{"orgs", "users"} {
		body, status, err := githubAppRequest(ctx, http.MethodGet, fmt.Sprintf("%s/%s/%s/installation", api, kind, url.PathEscape(owner)), signedJWT)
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
		if err := json.Unmarshal(body, &result); err != nil {
			return 0, fmt.Errorf("failed to decode installation response: %w", err)
		}
		return result.ID, nil
	}
	return 0, fmt.Errorf("the GitHub App is not installed on %s", owner)
}

// githubAppJWT signs the App JWT and returns the REST root it may be sent to.
func githubAppJWT(app GithubApp) (string, string, error) {
	api := GithubEnterpriseAPI(app.URL)
	if !app.Own() {
		if api != "" {
			return "", "", ErrGithubAppOnEnterprise
		}
		app = GithubApp{ID: common.Config.GithubAppID, PrivateKeyPEM: common.Config.GithubPvtKey}
		if app.ID == "" {
			return "", "", fmt.Errorf("GITHUB_APP_ID environment variable is not set")
		}
		if app.PrivateKeyPEM == "" {
			return "", "", fmt.Errorf("GITHUB_PRIVATE_KEY environment variable is not set")
		}
	}
	if api == "" {
		api = "https://api.github.com"
	}
	privateKey, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(replaceEscapedNewlines(app.PrivateKeyPEM)))
	if err != nil {
		return "", "", fmt.Errorf("failed to parse GitHub App private key: %w", err)
	}
	// GitHub rejects exp more than 10 minutes out; 9 leaves room for clock skew.
	now := time.Now()
	claims := jwt.RegisteredClaims{
		IssuedAt:  jwt.NewNumericDate(now.Add(-60 * time.Second)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
		Issuer:    app.ID,
	}
	signedJWT, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(privateKey)
	if err != nil {
		return "", "", fmt.Errorf("failed to sign JWT: %w", err)
	}
	return api, signedJWT, nil
}

func githubAppRequest(ctx context.Context, method, target, signedJWT string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, method, target, nil)
	if err != nil {
		return nil, 0, fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+signedJWT)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := githubHTTPClient.Do(req)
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

func replaceEscapedNewlines(privateKeyPEM string) string {
	return strings.ReplaceAll(privateKeyPEM, `\n`, "\n")
}

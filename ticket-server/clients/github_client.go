package clients

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"nudgebee/tickets-server/common"
	"strings"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"github.com/google/go-github/v67/github"
	"golang.org/x/oauth2"
)

// githubHTTPTimeout is the timeout for ad-hoc GitHub App HTTP requests.
const githubHTTPTimeout = 30 * time.Second

// githubHTTPClient is a package-level client reused across GitHub App requests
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
	client := github.NewClient(nil).WithAuthToken(password)
	if api := GithubEnterpriseAPI(configuredURL); api != "" {
		return client.WithEnterpriseURLs(api+"/", api+"/")
	}
	return client, nil
}

func CreateGithubClientWithInstallationToken(ctx context.Context, installationID int64) (*github.Client, error) {
	token, err := GetGithubAppInstallationToken(ctx, installationID)
	if err != nil {
		return nil, err
	}

	ts := oauth2.StaticTokenSource(
		&oauth2.Token{AccessToken: token},
	)
	tc := oauth2.NewClient(ctx, ts)

	client := github.NewClient(tc)
	return client, nil
}

func GetGithubAppInstallationToken(ctx context.Context, installationID int64) (string, error) {
	appID := common.Config.GithubAppID
	if appID == "" {
		return "", fmt.Errorf("GITHUB_APP_ID environment variable is not set")
	}

	privateKeyPEM := common.Config.GithubPvtKey
	if privateKeyPEM == "" {
		return "", fmt.Errorf("GITHUB_PRIVATE_KEY environment variable is not set")
	}

	privateKeyPEM = replaceEscapedNewlines(privateKeyPEM)
	privateKey, err := jwt.ParseRSAPrivateKeyFromPEM([]byte(privateKeyPEM))
	if err != nil {
		return "", fmt.Errorf("failed to parse private key: %w", err)
	}

	// JWT for GitHub App. GitHub requires exp to be no more than 10 minutes
	// out; using exactly 10 leaves zero margin for clock skew or request
	// latency between signing here and GitHub validating it, and GitHub
	// rejects the token outright if it tips over ("'Expiration time' claim
	// ('exp') is too far in the future") - 9 minutes leaves headroom.
	now := time.Now()
	claims := jwt.RegisteredClaims{
		IssuedAt:  jwt.NewNumericDate(now.Add(-60 * time.Second)),
		ExpiresAt: jwt.NewNumericDate(now.Add(9 * time.Minute)),
		Issuer:    appID,
	}

	token := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	signedJWT, err := token.SignedString(privateKey)
	if err != nil {
		return "", fmt.Errorf("failed to sign JWT: %w", err)
	}

	// Create installation token
	url := fmt.Sprintf("https://api.github.com/app/installations/%d/access_tokens", installationID)
	req, err := http.NewRequestWithContext(ctx, "POST", url, nil)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+signedJWT)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")

	resp, err := githubHTTPClient.Do(req)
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

func replaceEscapedNewlines(privateKeyPEM string) string {
	return strings.ReplaceAll(privateKeyPEM, `\n`, "\n")
}

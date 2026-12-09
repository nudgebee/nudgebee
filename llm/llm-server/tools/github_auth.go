package tools

import (
	"context"
	"fmt"
	"net/url"
	"nudgebee/llm/common"
	"nudgebee/llm/tools/core"
	"nudgebee/llm/utils"
	"os"
	"strings"
)

// extractGithubConfigFields pulls auth_type, url, and password from a github
// integration's ToolConfig values. Password is already decrypted by
// ListToolConfigs for ToolConfigSourceTicket integrations.
func extractGithubConfigFields(values []core.ToolConfigValue) (authType, apiUrl, password string) {
	for _, v := range values {
		switch v.Name {
		case "auth_type":
			authType = v.Value
		case "url":
			apiUrl = v.Value
		case "password":
			password = v.Value
		}
	}
	return
}

// extractGithubApp returns the integration's own GitHub App (app_id and the
// decrypted private_key), or the zero value for Nudgebee's App.
func extractGithubApp(values []core.ToolConfigValue) (app utils.GithubApp) {
	for _, v := range values {
		switch v.Name {
		case "app_id":
			app.ID = v.Value
		case "private_key":
			app.PrivateKeyPEM = v.Value
		}
	}
	return app
}

// resolveGithubToken returns the token to inject as GITHUB_TOKEN. For
// auth_type=="application", password holds the installation_id and is
// exchanged for a short-lived installation token, signed by the integration's
// own App when it has one.
func resolveGithubToken(ctx context.Context, authType, apiUrl, password string, app utils.GithubApp) (string, error) {
	if authType != "application" {
		return password, nil
	}
	// Local-dev escape hatch: see the matching one in tool_github.go — a local
	// llm-server has no GitHub App credentials provisioned, so this exchange
	// always fails there even though the tenant's DB config is correct.
	// GITHUB_TOKEN matches the existing local-testing fallback in
	// agent_code2.go's resolveGitToken.
	if localToken := strings.TrimSpace(os.Getenv("GITHUB_TOKEN")); localToken != "" && utils.IsPublicGithub(apiUrl) {
		return localToken, nil
	}
	var installationID int64
	if _, err := fmt.Sscanf(password, "%d", &installationID); err != nil {
		return "", fmt.Errorf("github: invalid installation_id in password field: %w", err)
	}
	token, err := utils.GetGithubAppInstallationToken(ctx, apiUrl, app, installationID)
	if err != nil {
		return "", fmt.Errorf("github: failed to get installation token: %w", err)
	}
	return token, nil
}

// BuildGithubAuth builds the env needed to authenticate `gh` CLI commands in a
// workspace. Returns a CloudAuthResult (the generic auth-carrier type, despite
// the "Cloud" name) so the shell tool can merge it alongside cloud auth.
func BuildGithubAuth(ctx context.Context, cfg core.ToolConfig) (*CloudAuthResult, error) {
	authType, apiUrl, password := extractGithubConfigFields(cfg.Values)
	token, err := resolveGithubToken(ctx, authType, apiUrl, password, extractGithubApp(cfg.Values))
	if err != nil {
		return nil, err
	}
	if token == "" {
		return nil, fmt.Errorf("github: empty token after resolution")
	}
	return &CloudAuthResult{
		Env: githubCLIEnv(apiUrl, token),
	}, nil
}

// githubCLIEnv authenticates the gh CLI against the integration's server. gh
// reads GITHUB_TOKEN only for github.com; an Enterprise Server needs
// GH_ENTERPRISE_TOKEN and GH_HOST, and its token must never be set as
// GITHUB_TOKEN, which gh would send to github.com.
func githubCLIEnv(apiUrl, token string) map[string]string {
	if utils.IsPublicGithub(apiUrl) {
		return map[string]string{"GITHUB_TOKEN": token}
	}
	return map[string]string{"GH_ENTERPRISE_TOKEN": token, "GH_HOST": githubHost(apiUrl)}
}

// githubHost is the host[:port] of an Enterprise integration's stored url.
func githubHost(apiUrl string) string {
	u := strings.TrimSpace(apiUrl)
	if !strings.Contains(u, "://") {
		u = "https://" + u
	}
	if parsed, err := url.Parse(u); err == nil {
		return strings.ToLower(parsed.Host)
	}
	return strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(apiUrl, "https://"), "/"))
}

// ResolveTenantGithubToken returns the API URL and a token from the tenant's
// first enabled github.com integration, or empty strings when it has none
// (public repos are then read anonymously). Used to sync skill sources, which
// are github.com repositories: a GitHub Enterprise integration's token would
// read a same-named repository on the Enterprise host instead, or nothing.
func ResolveTenantGithubToken(ctx context.Context, tenantId string) (string, string, error) {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return "", "", err
	}
	var rows []struct {
		URL        *string `db:"url"`
		Password   *string `db:"password"`
		AuthType   *string `db:"auth_type"`
		AppID      *string `db:"app_id"`
		PrivateKey *string `db:"private_key"`
	}
	err = dbms.Db.Select(&rows, `
		SELECT
			MAX(CASE WHEN icv.name = 'url' THEN icv.value END) AS url,
			MAX(CASE WHEN icv.name = 'password' THEN icv.value END) AS password,
			MAX(CASE WHEN icv.name = 'auth_type' THEN icv.value END) AS auth_type,
			MAX(CASE WHEN icv.name = 'app_id' THEN icv.value END) AS app_id,
			MAX(CASE WHEN icv.name = 'private_key' THEN icv.value END) AS private_key
		FROM integrations i
		JOIN integration_config_values icv ON i.id = icv.integration_id
		WHERE i.tenant_id = $1 AND i.status = 'enabled' AND i.type = 'github'
		GROUP BY i.id, i.created_at
		ORDER BY i.created_at`, tenantId)
	if err != nil {
		return "", "", fmt.Errorf("github: read integration: %w", err)
	}
	deref := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	for _, row := range rows {
		apiURL := githubAPIBase(deref(row.URL))
		if apiURL != githubDotComAPI {
			continue
		}
		password := deref(row.Password)
		if password != "" {
			if password, err = common.Decrypt(password); err != nil {
				return "", "", fmt.Errorf("github: decrypt token: %w", err)
			}
		}
		app := utils.GithubApp{ID: deref(row.AppID)}
		if key := deref(row.PrivateKey); key != "" {
			if app.PrivateKeyPEM, err = common.Decrypt(key); err != nil {
				return "", "", fmt.Errorf("github: decrypt app private key: %w", err)
			}
		}
		token, err := resolveGithubToken(ctx, deref(row.AuthType), deref(row.URL), password, app)
		if err != nil {
			return "", "", err
		}
		return apiURL, token, nil
	}
	return "", "", nil
}

// githubDotComAPI is the REST API base of github.com.
const githubDotComAPI = "https://api.github.com"

// githubAPIBase maps an integration's URL to the REST API base: github.com
// (or no URL) is api.github.com; a GitHub Enterprise host gets /api/v3, the
// same rule the installation-token exchange uses.
func githubAPIBase(u string) string {
	u = strings.TrimSuffix(strings.TrimSpace(u), "/")
	if u == "" || strings.Contains(u, "api.github.com") || strings.HasSuffix(u, "://github.com") {
		return githubDotComAPI
	}
	if !strings.HasSuffix(u, "/api/v3") {
		u += "/api/v3"
	}
	return u
}

// GithubConfigFields returns a github integration's auth type, API URL and
// password (a token, or the installation id for a GitHub App).
func GithubConfigFields(cfg core.ToolConfig) (authType, apiUrl, password string) {
	return extractGithubConfigFields(cfg.Values)
}

// GithubConfigApp returns a github integration's own GitHub App, or the zero
// value for Nudgebee's App.
func GithubConfigApp(cfg core.ToolConfig) utils.GithubApp {
	return extractGithubApp(cfg.Values)
}

// ResolveGithubToken returns the token for a github integration, minting a
// GitHub App installation token when authType is "application".
func ResolveGithubToken(ctx context.Context, authType, apiUrl, password string, app utils.GithubApp) (string, error) {
	return resolveGithubToken(ctx, authType, apiUrl, password, app)
}

package adapter

import (
	"database/sql"
	"errors"
	"net/url"
	"nudgebee/services/common"
	"nudgebee/services/internal/annotations"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"strings"
)

// GitProvider constants for supported git providers
const (
	GitProviderGitHub = "github"
	GitProviderGitLab = "gitlab"
)

// DetectGitProviderFromURL analyzes a git repository URL and returns the detected provider.
// Returns "github", "gitlab", or "" (unknown/unsupported).
func DetectGitProviderFromURL(repoURL string) string {
	if repoURL == "" {
		return ""
	}

	// Normalize URL
	repoURL = strings.TrimSpace(repoURL)
	if repoURL == "" {
		return ""
	}
	repoURL = strings.TrimSuffix(repoURL, ".git")

	// Parse URL - add scheme if missing for proper parsing
	urlToParse := repoURL
	if !strings.Contains(repoURL, "://") {
		urlToParse = "https://" + repoURL
	}

	parsedURL, err := url.Parse(urlToParse)
	if err != nil {
		return ""
	}

	host := strings.ToLower(parsedURL.Host)

	// GitHub detection
	if strings.Contains(host, "github.com") || strings.HasPrefix(host, "github.") {
		return GitProviderGitHub
	}

	// GitLab detection (including self-hosted instances)
	if strings.Contains(host, "gitlab.com") || strings.HasPrefix(host, "gitlab.") {
		return GitProviderGitLab
	}

	// Additional GitLab indicator for self-hosted instances with /gitlab/ path
	pathLower := strings.ToLower(parsedURL.Path)
	if strings.HasPrefix(pathLower, "/gitlab/") {
		return GitProviderGitLab
	}

	return "" // Unknown provider
}

// GetGitRepoURLFromWorkload extracts the ci.<domain>/git.repo annotation from workload metadata.
// This is a lightweight version that only retrieves the git repo URL without credentials.
// cloudAccountId is the account ID to query workloads for (from Recommendation.CloudAccountId or Event.CloudAccountId).
func GetGitRepoURLFromWorkload(ctx AccountAdapterContext, resource models.Resource, cloudAccountId string) (string, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return "", err
	}

	// Extract controller info from resource metadata
	metaData, ok := resource.Meta.Object().(map[string]any)
	if !ok {
		return "", common.ErrorNotFound("error: resource meta not found")
	}

	controllerKind, ok := metaData["controllerKind"].(string)
	if !ok {
		return "", common.ErrorNotFound("error: controller kind not found")
	}

	controllerName, ok := metaData["controller"].(string)
	if !ok {
		controllerName = *resource.Name
	}

	controllerNamespace, ok := metaData["namespace"].(string)
	if !ok {
		return "", common.ErrorNotFound("error: controller namespace not found")
	}

	// Query k8s_workloads for the workload metadata
	var meta string
	if err = dbms.Db.QueryRowx(
		"SELECT meta::varchar FROM k8s_workloads WHERE tenant_id = $1 AND cloud_account_id = $2 AND kind = $3 AND namespace = $4 AND name = $5 AND is_active = true",
		ctx.GetSecurityContext().GetTenantId(),
		cloudAccountId,
		controllerKind,
		controllerNamespace,
		controllerName,
	).Scan(&meta); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", common.ErrorNotFound("error: workload not found")
		}
		return "", err
	}

	if meta == "" {
		return "", common.ErrorNotFound("error: workload not found")
	}

	// Parse workload metadata
	workloadMetadata := make(map[string]any)
	if err := common.UnmarshalJson([]byte(meta), &workloadMetadata); err != nil {
		return "", err
	}

	workloadMetadataConfig, ok := workloadMetadata["config"]
	if !ok {
		return "", common.ErrorNotFound("error: workload metadata config not found")
	}

	configMap, ok := workloadMetadataConfig.(map[string]any)
	if !ok {
		return "", common.ErrorNotFound("error: workload metadata config format invalid")
	}

	workloadAnnotations, ok := configMap["annotations"]
	if !ok {
		return "", common.ErrorNotFound("error: workload metadata annotations not found")
	}

	annotationsMap, ok := workloadAnnotations.(map[string]any)
	if !ok {
		return "", common.ErrorNotFound("error: workload annotations format invalid")
	}

	// Extract git.repo annotation
	gitRepo, ok := annotationsMap[annotations.CIGitRepo]
	if !ok || gitRepo == nil {
		return "", nil // No git.repo annotation, not an error
	}

	gitRepoStr, ok := gitRepo.(string)
	if !ok {
		return "", nil
	}

	return gitRepoStr, nil
}

// DetectGitProvider returns the provider of the tenant's enabled integration
// connected to repoURL's server, and falls back to DetectGitProviderFromURL
// when no integration is on that server (or a GitHub and a GitLab both are).
// A self-hosted GitLab's host rarely says "gitlab" (#42615).
func DetectGitProvider(ctx AccountAdapterContext, repoURL string) string {
	if provider := providerOfIntegrationOnRepoHost(ctx, repoURL); provider != "" {
		return provider
	}
	return DetectGitProviderFromURL(repoURL)
}

func providerOfIntegrationOnRepoHost(ctx AccountAdapterContext, repoURL string) string {
	host := gitRepoHost(repoURL)
	if host == "" {
		return ""
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Warn("git provider: cannot read integrations, guessing from the URL", "error", err)
		return ""
	}
	var servers []gitIntegrationServer
	for _, provider := range []string{GitProviderGitHub, GitProviderGitLab} {
		configs, err := loadGitIntegrationConfigs(ctx.GetLogger(), dbms, ctx.GetSecurityContext().GetTenantId(), provider, "")
		if err != nil {
			continue // none of this type, or unreadable (already logged)
		}
		for _, cfg := range configs {
			servers = append(servers, gitIntegrationServer{Provider: provider, Host: integrationServerHost(provider, cfg.Values["url"])})
		}
	}
	return providerOnHost(host, servers)
}

// gitIntegrationServer is the server one enabled integration authenticates against.
type gitIntegrationServer struct {
	Provider string
	Host     string
}

// providerOnHost is the provider of the integrations on host, or "" when there
// are none or they disagree.
func providerOnHost(host string, servers []gitIntegrationServer) string {
	provider := ""
	for _, s := range servers {
		if s.Host != host {
			continue
		}
		if provider != "" && s.Provider != provider {
			return ""
		}
		provider = s.Provider
	}
	return provider
}

// integrationServerHost is the host of an integration's stored url. An
// integration saved before its form had a URL field stores none, which means
// the provider's public service.
func integrationServerHost(provider, configuredURL string) string {
	if strings.TrimSpace(configuredURL) == "" {
		if provider == GitProviderGitLab {
			return "gitlab.com"
		}
		return "github.com"
	}
	return gitRepoHost(configuredURL)
}

// gitRepoHost returns the lower-case hostname a repository URL points at, or ""
// for a bare "org/repo" or anything unparseable. It reads https/http/ssh URLs,
// scp-style "git@host:org/repo" and a scheme-less "host/org/repo". The port is
// dropped: a server's ssh and https ports differ but it is one integration.
// llm-server's agents/agent_code2_git_host.go has the same rules and test cases.
func gitRepoHost(repoURL string) string {
	u := strings.TrimSpace(repoURL)
	if u == "" {
		return ""
	}
	if !strings.Contains(u, "://") {
		if i := strings.Index(u, ":"); i > 0 && !strings.Contains(u[:i], "/") {
			host := u[:i] // scp-style [user@]host:path
			if at := strings.LastIndex(host, "@"); at >= 0 {
				host = host[at+1:]
			}
			return canonicalGitHost(host)
		}
		// "api.github.com" (a stored url) and "github.com/acme/app" name a
		// host; "my.group/app" is a bare GitLab group path, since group
		// names may contain dots.
		parts := strings.Split(strings.Trim(u, "/"), "/")
		if len(parts) == 2 || !strings.Contains(parts[0], ".") {
			return "" // bare org/repo
		}
		u = "https://" + u
	}
	parsed, err := url.Parse(u)
	if err != nil {
		return ""
	}
	return canonicalGitHost(parsed.Hostname())
}

// canonicalGitHost folds github.com's API and www aliases into github.com, the
// host repo URLs use, so an integration stored as "api.github.com" matches.
func canonicalGitHost(host string) string {
	host = strings.ToLower(strings.TrimSpace(host))
	// GitHub Enterprise Cloud with data residency: API on api.<org>.ghe.com,
	// repositories on <org>.ghe.com.
	if strings.HasPrefix(host, "api.") && strings.HasSuffix(host, ".ghe.com") {
		return strings.TrimPrefix(host, "api.")
	}
	switch host {
	case "api.github.com", "www.github.com":
		return "github.com"
	case "www.gitlab.com":
		return "gitlab.com"
	}
	return host
}

package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
	"nudgebee/llm/workspace"
)

// The SCM proxy keeps GitHub and GitLab tokens out of the workspace (#41852):
// see scm_forward_proxy.go for how gh, glab and git reach it. This file holds
// what it shares: the command token check, the integration lookup and the
// listener.

const scmAppTokenTTL = 50 * time.Minute

// scmUpstream is an integration's credential. publicHost is true when the
// integration is github.com or gitlab.com rather than a self-hosted server.
type scmUpstream struct {
	token      string
	publicHost bool
}

type scmProxy struct {
	transport http.RoundTripper
	// resolve returns the integration's credential for a verified token;
	// replaceable in tests.
	resolve func(ctx *security.RequestContext, claims *workspace.WorkspaceTokenClaims, provider string, binding *workspace.ScmBinding) (*scmUpstream, error)
}

// newScmProxy builds the transport the proxy forwards with.
func newScmProxy() *scmProxy {
	transport := &http.Transport{Proxy: http.ProxyFromEnvironment}
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = base.Clone()
	}
	transport.MaxIdleConns = 100
	transport.IdleConnTimeout = 90 * time.Second
	transport.TLSHandshakeTimeout = 10 * time.Second
	transport.ResponseHeaderTimeout = 2 * time.Minute
	// Nearly every call goes to api.github.com; Go's default of 2 idle
	// connections per host would churn them.
	transport.MaxIdleConnsPerHost = 32
	// Never connect to loopback or link-local addresses (llm-server itself,
	// cloud metadata), checked on the resolved address so DNS that points a
	// name at them is caught too.
	dialer := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second, Control: scmDialControl}
	transport.DialContext = dialer.DialContext
	return &scmProxy{transport: transport, resolve: resolveScmUpstream}
}

func scmDialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return fmt.Errorf("scm proxy: dial %s: %w", address, err)
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsUnspecified() || ip.IsMulticast() {
		return fmt.Errorf("scm proxy: refusing to connect to %s", host)
	}
	return nil
}

// authorizeScmToken checks the command's execution token sent with r and
// returns the caller's context. The token must be bound to an integration.
func authorizeScmToken(r *http.Request, raw string) (*security.RequestContext, *workspace.WorkspaceTokenClaims, error) {
	if raw == "" {
		return nil, nil, fmt.Errorf("missing token")
	}
	token, err := jwt.ParseWithClaims(raw, &workspace.WorkspaceTokenClaims{}, func(token *jwt.Token) (interface{}, error) {
		if _, ok := token.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("unexpected signing method: %v", token.Header["alg"])
		}
		return []byte(config.Config.LlmServerJwtSecret), nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("invalid or expired token")
	}
	claims, ok := token.Claims.(*workspace.WorkspaceTokenClaims)
	if !ok || !token.Valid || !slices.Contains(claims.Audience, workspace.AudienceWorkspaceExecute) ||
		claims.Scm == nil || claims.Grants == nil || claims.TenantId == "" || claims.AccountId == "" {
		return nil, nil, fmt.Errorf("token is not valid for this proxy")
	}
	tenantId, err := security.GetTenantIdFromAccountId(claims.AccountId)
	if err != nil || tenantId != claims.TenantId {
		return nil, nil, fmt.Errorf("token does not match tenant")
	}
	sc, err := security.NewSecurityContextFromWorkspaceGrants(tenantId, *claims.Grants)
	if err != nil {
		return nil, nil, fmt.Errorf("invalid token grants")
	}
	ctx := security.NewRequestContext(r.Context(), sc, slog.Default(), nil, nil)
	if claims.Grants.GrantScoped {
		ctx = security.WithGrantScopedRun(ctx)
	}
	return ctx, claims, nil
}

func scmProxyError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": message})
}

// resolveScmUpstream loads the integration the token names, as the user it
// was issued to, and returns where its calls go with its real token. A bee's
// command gets it only when the bee may use that entry.
func resolveScmUpstream(ctx *security.RequestContext, claims *workspace.WorkspaceTokenClaims, provider string, binding *workspace.ScmBinding) (*scmUpstream, error) {
	accountId := claims.AccountId
	tool, ok := toolcore.GetNBTool(accountId, binding.Tool)
	if !ok {
		return nil, fmt.Errorf("unknown tool %q", binding.Tool)
	}
	configs, err := toolcore.ListToolConfigs(ctx, accountId, tool)
	if err != nil {
		return nil, fmt.Errorf("list %s configs: %w", binding.Tool, err)
	}
	idx := slices.IndexFunc(configs, func(c toolcore.ToolConfig) bool { return c.Name == binding.Config })
	if idx < 0 {
		return nil, fmt.Errorf("integration %q not found", binding.Config)
	}
	cfg := configs[idx]
	if security.IsGrantScopedRun(ctx) {
		useAccount := claims.AccountId
		if claims.TargetAccountId != "" {
			useAccount = claims.TargetAccountId
		}
		if err := security.CheckIntegrationUse(ctx, useAccount, toolcore.BoundIntegrationType(tool, cfg), cfg.Id, claims.Scm.Write); err != nil {
			return nil, err
		}
	}
	switch provider {
	case workspace.ScmProviderGithub:
		return githubUpstream(ctx.GetContext(), cfg)
	case workspace.ScmProviderGitlab:
		return gitlabUpstream(cfg)
	}
	return nil, fmt.Errorf("unknown provider %q", provider)
}

func githubUpstream(ctx context.Context, cfg toolcore.ToolConfig) (*scmUpstream, error) {
	apiUrl, token, err := cachedGithubToken(ctx, cfg)
	if err != nil {
		return nil, err
	}
	root := strings.TrimSuffix(strings.TrimSpace(apiUrl), "/")
	public := root == "" || strings.Contains(root, "api.github.com") || strings.TrimPrefix(strings.TrimPrefix(root, "https://"), "http://") == "github.com"
	return &scmUpstream{token: token, publicHost: public}, nil
}

func gitlabUpstream(cfg toolcore.ToolConfig) (*scmUpstream, error) {
	base, token := tools.GitlabConfigFields(cfg)
	if token == "" {
		return nil, fmt.Errorf("gitlab integration has no token")
	}
	root := strings.TrimSuffix(strings.TrimSpace(base), "/")
	if root != "" && !strings.Contains(root, "://") {
		root = "https://" + root
	}
	return &scmUpstream{token: token, publicHost: root == "" || root == "https://gitlab.com"}, nil
}

// GitHub App installation tokens last an hour; minting one per proxied call
// would add a GitHub round trip to every gh request.
var (
	scmAppTokensMu sync.Mutex
	scmAppTokens   = map[string]scmCachedToken{}
)

type scmCachedToken struct {
	token   string
	expires time.Time
}

func cachedGithubToken(ctx context.Context, cfg toolcore.ToolConfig) (apiUrl, token string, err error) {
	authType, apiUrl, password := tools.GithubConfigFields(cfg)
	if authType != "application" {
		if password == "" {
			return "", "", fmt.Errorf("github integration has no token")
		}
		return apiUrl, password, nil
	}
	app := tools.GithubConfigApp(cfg)
	key := apiUrl + "|" + app.ID + "|" + password
	scmAppTokensMu.Lock()
	cached, ok := scmAppTokens[key]
	scmAppTokensMu.Unlock()
	if ok && time.Now().Before(cached.expires) {
		return apiUrl, cached.token, nil
	}
	token, err = tools.ResolveGithubToken(ctx, authType, apiUrl, password, app)
	if err != nil {
		return "", "", fmt.Errorf("github app token: %w", err)
	}
	scmAppTokensMu.Lock()
	now := time.Now()
	for k, v := range scmAppTokens { // drop expired tokens, so integrations that are gone do not linger
		if now.After(v.expires) {
			delete(scmAppTokens, k)
		}
	}
	scmAppTokens[key] = scmCachedToken{token: token, expires: now.Add(scmAppTokenTTL)}
	scmAppTokensMu.Unlock()
	return apiUrl, token, nil
}

// StartWorkspaceProxyTLS serves the workspace proxy's TLS port (the SCM
// forward proxy) when LlmServerWorkspaceScmEnabled is set, and returns the server so
// shutdown can stop it (nil when not started). A failure is logged, not fatal:
// gh and glab calls then fail, everything else works.
func StartWorkspaceProxyTLS(ctx context.Context) *http.Server {
	if !config.Config.LlmServerWorkspaceScmEnabled {
		return nil
	}
	getCert, err := workspace.WorkspaceProxyCertificates(ctx)
	if err != nil {
		slog.Error("workspace proxy tls: not started, no certificate", "error", err)
		return nil
	}
	srv := &http.Server{
		Addr:              fmt.Sprintf("0.0.0.0:%d", config.Config.LlmServerWorkspaceProxyTLSPort),
		Handler:           newScmForwardProxy(newScmProxy(), getCert),
		ReadHeaderTimeout: 10 * time.Second,
		TLSConfig: &tls.Config{
			GetCertificate: getCert,
			MinVersion:     tls.VersionTLS12,
			NextProtos:     []string{"http/1.1"},
		},
	}
	go func() {
		slog.Info("workspace proxy tls: listening", "addr", srv.Addr, "host", workspace.WorkspaceProxyTLSHost())
		if err := srv.ListenAndServeTLS("", ""); err != nil && err != http.ErrServerClosed {
			slog.Error("workspace proxy tls: listener stopped", "error", err)
		}
	}()
	return srv
}

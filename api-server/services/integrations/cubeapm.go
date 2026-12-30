package integrations

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"
)

func init() {
	core.RegisterIntegration(CubeAPM{})
	// The query API only, at the base URL the queries are built against (the
	// default port applied). The admin API is a second host the proxy agent
	// does not reach, so alert rules are refused in vm_agent mode.
	core.RegisterForagerAuthType(IntegrationCubeAPM, core.ForagerAuthEntry{
		BaseURL:     cubeAPMForagerBaseURL,
		BaseURLKeys: []string{"cubeapm_url"},
		// The query port is unauthenticated by default; a token is optional.
		AuthTypes: map[string]core.ForagerAuth{"": {Type: "bearer", TokenKey: "cubeapm_token", Optional: true}},
		Probe:     &core.ForagerProbe{Path: "/api/metrics/api/v1/labels"},
	})
}

const IntegrationCubeAPM = "cubeapm"

// cubeAPMForagerBaseURL is the proxy agent's datasource base URL: the query
// API base GetCubeAPMConfigs builds every query against.
func cubeAPMForagerBaseURL(values map[string]string) (string, error) {
	base := normalizeCubeAPMURL(values["cubeapm_url"], CubeAPMDefaultQueryPort)
	if base == "" {
		return "", fmt.Errorf("cubeapm_url is required")
	}
	return base, nil
}

// CubeAPM splits its HTTP surface across two ports on the same host: the query
// APIs (logs, metrics, traces) answer on 3140, while alert-rule management lives
// behind the admin server on 3199. Users configure the query URL; the admin URL
// is derived from it unless they override it, because a same-host deployment is
// overwhelmingly the common case and asking for both URLs up front is friction
// for the majority to serve the minority.
const (
	CubeAPMDefaultQueryPort = "3140"
	CubeAPMDefaultAdminPort = "3199"
)

type CubeAPM struct{}

func (m CubeAPM) Name() string {
	return IntegrationCubeAPM
}

func (m CubeAPM) Category() core.IntegrationCategory {
	return core.IntegrationCategoryObservabilityPlatform
}

func (m CubeAPM) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Required: []string{"cubeapm_url"},
		Testable: true,
		Description: "CubeAPM serves queries on port 3140 and alert-rule management on the admin " +
			"port 3199. Point the URL at the query port — the admin URL is derived from it unless " +
			"you override it below.",
		Properties: map[string]core.IntegrationSchemaProperty{
			"cubeapm_url": {
				Type: core.ToolSchemaTypeString,
				Description: "Base URL of the CubeAPM query API " +
					"(e.g. http://cubeapm.observability.svc:3140). An http:// URL without a port uses " +
					CubeAPMDefaultQueryPort + ".",
				Priority:   85,
				IsTestable: true,
			},
			"cubeapm_token": {
				Type: core.ToolSchemaTypeString,
				Description: "Bearer token for the query API. Leave empty when CubeAPM's query " +
					"port is unauthenticated (the default for in-cluster deployments).",
				IsEncrypted: true,
				Priority:    80,
				IsTestable:  true,
			},
			"cubeapm_admin_url": {
				Type: core.ToolSchemaTypeString,
				Description: "Base URL of the CubeAPM admin API, used to create and manage alert " +
					"rules (e.g. http://cubeapm.observability.svc:3199). Leave empty to derive it " +
					"from the query URL by swapping port " + CubeAPMDefaultQueryPort + " for " +
					CubeAPMDefaultAdminPort + ". An http:// URL without a port uses " + CubeAPMDefaultAdminPort + ".",
				Priority: 75,
			},
			"cubeapm_admin_token": {
				Type: core.ToolSchemaTypeString,
				Description: "Bearer token for the admin API, matching CubeAPM's http-token-admin " +
					"setting. Required only when that setting is configured.",
				IsEncrypted: true,
				Priority:    70,
			},
			"cubeapm_env": {
				Type: core.ToolSchemaTypeString,
				Description: "CubeAPM environment tag (env) to query. Traces REQUIRE one — the search " +
					"API rejects a request without it and accepts no wildcard — so leaving this empty " +
					"searches 'UNSET', which is where CubeAPM files telemetry that carries no explicit " +
					"env. Set it if your collectors tag a real environment, or traces will come back " +
					"empty. Logs are scoped by it too. Metrics are not — filter those with an env label " +
					"chip instead, since injecting the matcher would blank out any metric family that " +
					"does not carry the label.",
				Default:  "",
				Priority: 65,
			},
			core.IntegrationConfigName: {
				Type:        core.ToolSchemaTypeString,
				Description: "Custom name for this CubeAPM integration.",
				Default:     "",
				Priority:    100,
			},
			core.AccountId: {
				Type:             core.ToolSchemaTypeArray,
				Description:      "Associated account(s) for this integration.",
				Default:          "",
				AutoGenerateFunc: "listAccounts",
				Priority:         95,
			},
			core.DefaultLogProvider: {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "Make CubeAPM default Log Provider",
				Default:     false,
				Priority:    15,
			},
			core.DefaultTraceProvider: {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "Make CubeAPM default Trace Provider",
				Default:     false,
				Priority:    14,
			},
			core.DefaultMetricsProvider: {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "Make CubeAPM default Metrics Provider",
				Default:     false,
				Priority:    13,
			},
			ConnectionModeKey: connectionModeProperty("CubeAPM"),
		},
	}
}

func (m CubeAPM) ValidateConfig(sc *security.SecurityContext, config []core.IntegrationConfigValue, accountId string) []error {
	var rawURL, rawAdminURL string
	for _, c := range config {
		switch c.Name {
		case "cubeapm_url":
			rawURL = c.Value
		case "cubeapm_admin_url":
			rawAdminURL = c.Value
		}
	}

	var errs []error
	if err := validateCubeAPMBaseURL("cubeapm_url", rawURL, true); err != nil {
		errs = append(errs, err)
	}
	if err := validateCubeAPMBaseURL("cubeapm_admin_url", rawAdminURL, false); err != nil {
		errs = append(errs, err)
	}
	return errs
}

// validateCubeAPMBaseURL rejects the URL shapes that produce a silently broken
// integration: a missing scheme, and a pasted browser URL that carries a path.
// The path check matters more here than it looks — every CubeAPM endpoint is
// mounted under its own /api/<signal> prefix, so a stored base of
// ".../logs/explorer" builds requests that 404 rather than failing loudly.
func validateCubeAPMBaseURL(field, raw string, required bool) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		if required {
			return fmt.Errorf("%s is required", field)
		}
		return nil
	}
	if !strings.HasPrefix(raw, "http://") && !strings.HasPrefix(raw, "https://") {
		return fmt.Errorf("%s must start with http:// or https:// (got %q)", field, raw)
	}
	parsed, err := neturl.Parse(raw)
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("%s is not a valid URL: %q", field, raw)
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return fmt.Errorf("%s must be the base URL only — remove the path after the host (use %q, not %q)",
			field, normalizeCubeAPMURL(raw, ""), raw)
	}
	return nil
}

// TestConnection implements core.TestableIntegration. It runs an instant PromQL
// query for the scalar `1`: the metrics query API is documented and always
// present, and a scalar needs no metric to exist, so the probe reports on
// reachability and auth rather than on whether the install has data yet.
func (m CubeAPM) TestConnection(sc *security.RequestContext, config []core.IntegrationConfigValue, accountId string) error {
	var url, token string
	for _, c := range config {
		switch c.Name {
		case "cubeapm_url":
			url = c.Value
		case "cubeapm_token":
			token = c.Value
		}
	}

	url = normalizeCubeAPMURL(url, CubeAPMDefaultQueryPort)
	if url == "" {
		return fmt.Errorf("cubeapm_url is required")
	}
	if IsViaForager(config) {
		// The proxy agent runs this check (the save path's agent-side test);
		// this process must not dial CubeAPM.
		return ErrForagerTransportMissing
	}

	form := neturl.Values{}
	form.Set("query", "1")

	resp, err := common.HttpPost(
		url+"/api/metrics/api/v1/query",
		common.HttpWithHeaders(CubeAPMRequestHeaders(token, "application/x-www-form-urlencoded")),
		common.HttpWithBody(io.NopCloser(bytes.NewReader([]byte(form.Encode())))),
		common.HttpWithTimeout(15*time.Second),
	)
	if err != nil {
		if errors.Is(err, io.EOF) || strings.Contains(err.Error(), "connection refused") {
			return fmt.Errorf("failed to connect to CubeAPM at %s — the server may be down, or the "+
				"port may not be the query port (%s): %w", url, CubeAPMDefaultQueryPort, err)
		}
		return fmt.Errorf("failed to connect to CubeAPM at %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		return probeCubeAPMTraceQueryAPI(url, token)
	case http.StatusUnauthorized:
		// Two different mistakes arrive here, and only one of them is a credential.
		// CubeAPM's UI port answers this same path with 401 (not 404), so a
		// cubeapm_url pointing at the web interface lands here rather than at the
		// 404 branch below, which was written for exactly that mix-up. Naming only
		// the token sent those users to change a credential that was already fine.
		return fmt.Errorf("CubeAPM rejected the request at %s (HTTP 401) — check cubeapm_token; "+
			"if that URL is the web interface, point it at the query port (%s) instead",
			url, CubeAPMDefaultQueryPort)
	case http.StatusForbidden:
		return fmt.Errorf("insufficient permissions for CubeAPM (HTTP 403)")
	case http.StatusNotFound:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		if err, ok := CubeAPMUnreachableResponse(url, resp.StatusCode, body); ok {
			return err
		}
		return fmt.Errorf("CubeAPM /api/metrics/api/v1/query not found at %s — check that cubeapm_url "+
			"points at the query port (%s), not the UI port", url, CubeAPMDefaultQueryPort)
	default:
		return fmt.Errorf("CubeAPM API returned unexpected status: HTTP %d", resp.StatusCode)
	}
}

// ErrCubeAPMUnreachable marks a response that did not come from CubeAPM at all —
// a proxy or tunnel in front of it answering with its own error page, most often
// because the real server behind it is offline. errors.Is lets callers tell this
// apart from a CubeAPM-shaped failure (a missing endpoint, a rejected query, bad
// credentials), which the status code alone cannot do: an offline tunnel and a
// genuinely missing endpoint can both answer 404.
var ErrCubeAPMUnreachable = errors.New("response did not come from CubeAPM")

// CubeAPMUnreachableResponse reports whether body reads as something other than a
// CubeAPM response — CubeAPM's API answers in JSON or plain text, never HTML, so
// an HTML body is a proxy or tunnel's own page landing in its place. ok is false
// when body looks like it came from CubeAPM, and the caller should classify the
// status normally.
func CubeAPMUnreachableResponse(url string, status int, body []byte) (error, bool) {
	if !looksLikeProxyPage(body) {
		return nil, false
	}
	return fmt.Errorf("CubeAPM at %s could not be reached (HTTP %d) — %w: %s",
		url, status, ErrCubeAPMUnreachable, cubeAPMResponseExcerpt(body)), true
}

// looksLikeProxyPage reports whether body is HTML rather than a CubeAPM response.
func looksLikeProxyPage(body []byte) bool {
	trimmed := strings.TrimLeft(string(body), " \t\r\n")
	return strings.HasPrefix(trimmed, "<!") || strings.HasPrefix(strings.ToLower(trimmed), "<html")
}

// cubeAPMHTMLTag matches a single HTML tag for stripping one down to its text.
var cubeAPMHTMLTag = regexp.MustCompile(`<[^>]*>`)

// cubeAPMResponseExcerpt turns a response body into a short, readable summary for
// an error message: HTML is stripped to its text content, so a proxy or tunnel's
// error page reads as prose instead of raw markup, and the result is capped so
// one large page cannot dominate the message.
func cubeAPMResponseExcerpt(body []byte) string {
	text := string(body)
	if looksLikeProxyPage(body) {
		text = cubeAPMHTMLTag.ReplaceAllString(text, " ")
	}
	text = strings.Join(strings.Fields(text), " ")
	const maxLen = 200
	if len(text) > maxLen {
		// Byte-slicing at maxLen could split a multi-byte rune; cut at the nearest
		// rune boundary instead so the excerpt never carries invalid UTF-8.
		cut := maxLen
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = strings.TrimSpace(text[:cut]) + "…"
	}
	return text
}

// CubeAPMAlertRulesPath is the admin API's rule collection. The alertrule package
// carries the same path for the calls it makes; it is duplicated rather than shared
// because importing this package there would add a dependency edge for one string.
const CubeAPMAlertRulesPath = "/api/alerts/api/v1/rules"

// cubeAPMAdminProbeTimeout is deliberately shorter than the query probe's. The
// admin port is internal-only by default and is frequently not exposed at all, so
// this probe is the one most likely to sit waiting on a connect that never
// completes — and it is advisory, so it must never be what makes Test Connection
// feel broken.
const cubeAPMAdminProbeTimeout = 5 * time.Second

// ConnectionNotes implements core.ConnectionNoter. It reports on the ADMIN plane,
// which TestConnection deliberately does not probe: alert-rule management answers
// on a different port with a different credential, so a working query path says
// nothing about it. Every outcome here is a note rather than an error, because a
// CubeAPM used only for logs, metrics and traces is correctly configured — see the
// interface doc for what a failure here would do to the provider-status view.
//
// Unreachable is reported as "not verified" rather than as a fault: the admin port
// is internal by default and an operator who has not exposed it has not made a
// mistake.
func (m CubeAPM) ConnectionNotes(sc *security.RequestContext, config []core.IntegrationConfigValue, accountId string) []string {
	if IsViaForager(config) {
		// The admin API is a second host; the proxy agent reaches only the query API.
		return []string{"Alert-rule management is not available through the proxy agent yet."}
	}
	var queryURL, adminURL, adminToken string
	for _, c := range config {
		switch c.Name {
		case "cubeapm_url":
			queryURL = c.Value
		case "cubeapm_admin_url":
			adminURL = c.Value
		case "cubeapm_admin_token":
			adminToken = c.Value
		}
	}

	adminURL = normalizeCubeAPMURL(adminURL, CubeAPMDefaultAdminPort)
	if adminURL == "" {
		adminURL = deriveCubeAPMAdminURL(normalizeCubeAPMURL(queryURL, CubeAPMDefaultQueryPort))
	}
	if adminURL == "" {
		return []string{fmt.Sprintf("Alert-rule management not verified: the admin URL could not be derived "+
			"because cubeapm_url is not on the standard query port (%s). Set cubeapm_admin_url to manage "+
			"alert rules from Nudgebee.", CubeAPMDefaultQueryPort)}
	}

	resp, err := common.HttpGet(
		adminURL+CubeAPMAlertRulesPath,
		common.HttpWithHeaders(CubeAPMRequestHeaders(adminToken, "")),
		common.HttpWithTimeout(cubeAPMAdminProbeTimeout),
	)
	if err != nil {
		return []string{fmt.Sprintf("Alert-rule management not verified: the admin API at %s could not be "+
			"reached. That is expected when the admin port is not exposed; alert rules cannot be managed "+
			"from Nudgebee until it is.", adminURL)}
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return []string{"Queries work, but alert-rule management is unauthorised. Set cubeapm_admin_token " +
			"to match the CubeAPM server's http-token-admin setting, or alert rules will not sync."}
	case http.StatusNotFound:
		return []string{fmt.Sprintf("Alert-rule management is unavailable: no admin API at %s. CubeAPM "+
			"disables its admin server unless http-host-admin is set.", adminURL)}
	case http.StatusForbidden:
		return []string{"Queries work, but the CubeAPM admin API refused the request (HTTP 403). " +
			"Alert rules will not sync."}
	}
	// Any other non-2xx is still a plane that cannot manage rules. Falling through
	// to "no note" here would report a clean connection while a 500 or a 502 from
	// the admin API quietly kept alert rules from syncing — the exact silent
	// failure this function exists to end. The status is named rather than
	// interpreted, because anything beyond the cases above is a server or proxy
	// fault whose meaning we would only be guessing at.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return []string{fmt.Sprintf("Alert-rule management is not usable: the CubeAPM admin API at %s "+
			"answered HTTP %d. Alert rules will not sync until it responds normally.",
			adminURL, resp.StatusCode)}
	}
	return nil
}

// CubeAPMTracesQueryPath is the LogsQL trace query endpoint the trace source reads.
const CubeAPMTracesQueryPath = "/api/traces/select/logsql/query"

// probeCubeAPMTraceQueryAPI confirms the instance serves the LogsQL trace query
// API. It is not in CubeAPM's published API reference, so an instance that lacks it
// is caught when the integration is saved rather than surfacing later as an empty
// Traces page. Only a missing endpoint fails the check: CubeAPM answers an unknown
// path with 400 "unsupported path requested", a reverse proxy with 404. Any other
// outcome is left to the query itself, since reachability and auth were already
// proven by the metrics probe.
func probeCubeAPMTraceQueryAPI(url, token string) error {
	now := time.Now()
	form := neturl.Values{}
	form.Set("query", "* | limit 1")
	form.Set("start", fmt.Sprintf("%d", now.Add(-5*time.Minute).Unix()))
	form.Set("end", fmt.Sprintf("%d", now.Unix()))

	resp, err := common.HttpPost(
		url+CubeAPMTracesQueryPath,
		common.HttpWithHeaders(CubeAPMRequestHeaders(token, "application/x-www-form-urlencoded")),
		common.HttpWithBody(io.NopCloser(bytes.NewReader([]byte(form.Encode())))),
		common.HttpWithTimeout(15*time.Second),
	)
	if err != nil {
		return nil
	}
	defer func() { _ = resp.Body.Close() }()

	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusNotFound {
		if err, ok := CubeAPMUnreachableResponse(url, resp.StatusCode, body); ok {
			return err
		}
	}
	if resp.StatusCode == http.StatusNotFound ||
		(resp.StatusCode == http.StatusBadRequest && strings.Contains(string(body), "unsupported path requested")) {
		return fmt.Errorf("CubeAPM at %s does not serve the trace query API (%s) — traces from this "+
			"CubeAPM cannot be shown; upgrade CubeAPM to a version with LogsQL trace search", url, CubeAPMTracesQueryPath)
	}
	return nil
}

// normalizeCubeAPMURL trims whitespace and strips any path/query/fragment so a URL
// copied out of the browser still resolves. The port is deliberately preserved —
// unlike most integrations here, CubeAPM's port is load-bearing.
//
// An http:// URL with no port gets defaultPort, because CubeAPM serves plain HTTP
// on its own ports and never on 80: "http://cubeapm.cubeapm.svc.cluster.local"
// otherwise targets a port the Service does not expose. https:// is left alone —
// CubeAPM does not terminate TLS, so an https URL without a port is a reverse
// proxy on 443, and appending the CubeAPM port would break it.
func normalizeCubeAPMURL(raw, defaultPort string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := neturl.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return strings.TrimRight(raw, "/")
	}
	host := parsed.Host
	if parsed.Scheme == "http" && parsed.Port() == "" && defaultPort != "" {
		host = net.JoinHostPort(parsed.Hostname(), defaultPort)
	}
	return parsed.Scheme + "://" + host
}

// CubeAPMRequestHeaders builds the header set for a CubeAPM call. The Authorization
// header is omitted entirely when no token is configured: CubeAPM's query port
// is unauthenticated by default, and sending `Bearer ` with an empty value is a
// malformed credential rather than an absent one.
func CubeAPMRequestHeaders(token, contentType string) map[string]string {
	headers := map[string]string{}
	if contentType != "" {
		headers["Content-Type"] = contentType
	}
	if strings.TrimSpace(token) != "" {
		headers["Authorization"] = "Bearer " + strings.TrimSpace(token)
	}
	return headers
}

// deriveCubeAPMAdminURL turns a query URL into the admin URL by swapping the port.
// Returns "" when the query URL carries a port other than the standard query port,
// because guessing at that point would silently target the wrong service — the
// caller then reports that cubeapm_admin_url must be set explicitly.
func deriveCubeAPMAdminURL(queryURL string) string {
	parsed, err := neturl.Parse(queryURL)
	if err != nil || parsed.Host == "" {
		return ""
	}
	host, port, err := net.SplitHostPort(parsed.Host)
	if err != nil || port != CubeAPMDefaultQueryPort {
		return ""
	}
	return parsed.Scheme + "://" + net.JoinHostPort(host, CubeAPMDefaultAdminPort)
}

// CubeAPMConfig is the resolved per-account CubeAPM connection.
type CubeAPMConfig struct {
	// URL is the query API base (port 3140), without trailing slash.
	URL string
	// Token authenticates against URL. Empty when the query port is open.
	Token string
	// AdminURL is the admin API base (port 3199) used for alert-rule management.
	// Empty when it was neither configured nor derivable.
	AdminURL string
	// AdminToken authenticates against AdminURL.
	AdminToken string
	// Env is the CubeAPM environment tag to query. Empty is NOT "all environments":
	// the traces API requires the parameter and treats "*" as a literal that matches
	// nothing, so an empty value falls back to "UNSET" — where CubeAPM files
	// telemetry carrying no explicit env. Metrics deliberately ignore it (see the
	// schema description).
	Env string

	// ViaForager records connection_mode=vm_agent: the query API is reached
	// through the account's proxy agent, which applies the token. Transport
	// is that path; without one the config refuses to connect.
	ViaForager bool
	Transport  http.RoundTripper
}

// HTTPOptions are the client options every CubeAPM query request uses.
func (c CubeAPMConfig) HTTPOptions() ([]common.HttpOption, error) {
	return foragerHTTPOptions(c.ViaForager, c.Transport, false)
}

// RequestHeaders are the headers of a query API request. Through the proxy
// agent no token is added: the agent applies its own.
func (c CubeAPMConfig) RequestHeaders(contentType string) map[string]string {
	if c.ViaForager {
		return CubeAPMRequestHeaders("", contentType)
	}
	return CubeAPMRequestHeaders(c.Token, contentType)
}

// GetCubeAPMConfigs retrieves and decrypts CubeAPM configuration for an account.
func GetCubeAPMConfigs(sc *security.RequestContext, accountId string) (CubeAPMConfig, error) {
	var cfg CubeAPMConfig

	// ListIntegrationConfigs always scopes by tenant (and rejects an empty tenant
	// outright), so this is not a cross-tenant guard. It guards the ACCOUNT: that
	// query applies the cloud_account_id filter only when accountId is non-empty,
	// so an empty one silently returns whichever CubeAPM integration happens to
	// come first in the tenant — connecting to another account's CubeAPM with
	// another account's token, and reporting success.
	if accountId == "" {
		return cfg, fmt.Errorf("account_id is required to resolve a CubeAPM integration")
	}

	cubeIntegrations, err := core.ListIntegrationConfigs(sc, accountId, IntegrationCubeAPM)
	if err != nil {
		return cfg, fmt.Errorf("failed to list CubeAPM integration configs: %w", err)
	}
	if len(cubeIntegrations) == 0 {
		return cfg, fmt.Errorf("cubeapm integration not found for account: %s", accountId)
	}

	for _, config := range cubeIntegrations[0].Configs {
		switch config.Name {
		case "cubeapm_url":
			cfg.URL = config.Value
		case "cubeapm_admin_url":
			cfg.AdminURL = config.Value
		case "cubeapm_env":
			cfg.Env = strings.TrimSpace(config.Value)
		case "cubeapm_token":
			cfg.Token, err = decryptCubeAPMValue(config)
			if err != nil {
				return cfg, fmt.Errorf("failed to decrypt CubeAPM token: %w", err)
			}
		case "cubeapm_admin_token":
			cfg.AdminToken, err = decryptCubeAPMValue(config)
			if err != nil {
				return cfg, fmt.Errorf("failed to decrypt CubeAPM admin token: %w", err)
			}
		}
	}

	cfg.URL = normalizeCubeAPMURL(cfg.URL, CubeAPMDefaultQueryPort)
	if cfg.URL == "" {
		return cfg, fmt.Errorf("cubeapm integration for account %s has no cubeapm_url", accountId)
	}

	cfg.AdminURL = normalizeCubeAPMURL(cfg.AdminURL, CubeAPMDefaultAdminPort)
	if cfg.AdminURL == "" {
		cfg.AdminURL = deriveCubeAPMAdminURL(cfg.URL)
	}

	if cfg.ViaForager = IsViaForager(cubeIntegrations[0].Configs); cfg.ViaForager {
		if cfg.Transport, err = ForagerTransportFor("cubeapm", cubeIntegrations[0].Id, cubeIntegrations[0].Configs, accountId, cfg.URL); err != nil {
			return cfg, err
		}
	}
	return cfg, nil
}

func decryptCubeAPMValue(config core.IntegrationConfigValue) (string, error) {
	if !config.IsEncrypted || config.Value == "" {
		return config.Value, nil
	}
	return common.Decrypt(config.Value)
}

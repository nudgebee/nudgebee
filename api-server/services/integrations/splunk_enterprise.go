package integrations

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	neturl "net/url"
	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/security"
	"strings"
	"time"
)

func init() {
	core.RegisterIntegration(SplunkEnterprise{})
}

// IntegrationSplunkEnterprise is the internal name for the Splunk Enterprise /
// Splunk Cloud Platform integration.
//
// Deliberately distinct from IntegrationSplunkO11y ("splunk_observability_platform"):
// these are different products with different APIs. Observability Cloud is SignalFx
// (realm + X-SF-TOKEN + SignalFlow); this is the core platform (management port 8089 +
// SPL over the search REST API). eventrule.providerToIntegration already aliases the
// bare string "splunk" onto the Observability Cloud name, so reusing either string here
// would silently reroute provider resolution for alert rules.
const IntegrationSplunkEnterprise = "splunk_enterprise"

// Config key names stored in the database.
const (
	SplunkEnterpriseConfigURL         = "splunk_url"
	SplunkEnterpriseConfigAuthType    = "splunk_auth_type"
	SplunkEnterpriseConfigToken       = "splunk_token"
	SplunkEnterpriseConfigUsername    = "splunk_username"
	SplunkEnterpriseConfigPassword    = "splunk_password"
	SplunkEnterpriseConfigLogIndex    = "splunk_log_index"
	SplunkEnterpriseConfigMetricIndex = "splunk_metric_index"
	SplunkEnterpriseConfigTraceIndex  = "splunk_trace_index"
	SplunkEnterpriseConfigApp         = "splunk_app"
	SplunkEnterpriseConfigInsecure    = "splunk_insecure_skip_verify"
)

// Auth type values for SplunkEnterpriseConfigAuthType.
const (
	SplunkEnterpriseAuthToken = "token"
	SplunkEnterpriseAuthBasic = "basic"
)

// SplunkEnterpriseDefaultLogIndex is the index logs are read from unless configured
// otherwise. "main" is Splunk's out-of-the-box catch-all; a cluster fed by the Splunk
// OTel collector chart normally writes somewhere explicit instead.
const SplunkEnterpriseDefaultLogIndex = "main"

// SplunkEnterpriseDefaultMetricIndex is empty on purpose: unlike logs, there is no
// stock metrics index in Splunk. A metrics index has to be created explicitly with
// datatype=metric, so guessing a name would produce searches against an index that
// does not exist. Empty means "metrics not configured" and the metric source stays off.
const SplunkEnterpriseDefaultMetricIndex = ""

// SplunkEnterpriseDefaultTraceIndex is empty for the same reason as the metric index,
// and one more: Splunk Enterprise has no trace store at all. Spans only exist in an
// index if an OpenTelemetry Collector was pointed at it with the splunk_hec exporter,
// which is an explicit deployment choice. Empty means "traces not configured", and the
// trace source stays off rather than searching an index that holds no spans.
const SplunkEnterpriseDefaultTraceIndex = ""

// SplunkEnterpriseDefaultApp is the app namespace searches run in. Every stock install
// has "search"; the namespace only affects which knowledge objects (field extractions,
// macros, lookups) are in scope for the search.
const SplunkEnterpriseDefaultApp = "search"

// SplunkEnterpriseServerInfoPath is the cheapest authenticated endpoint that proves both
// reachability and credentials. It exists on every Splunk version and needs no
// capability beyond a valid session.
const SplunkEnterpriseServerInfoPath = "/services/server/info"

// SplunkEnterpriseIndexesPath lists index metadata, including each index's datatype
// (event or metric). TestConnection reads it to catch an index field pointed at an index
// of the wrong kind, which server/info cannot see.
const SplunkEnterpriseIndexesPath = "/services/data/indexes"

// splunkEnterpriseIndexCheckTimeout bounds the index-metadata request. It is a fixed
// budget of its own rather than whatever is left of the server/info timeout, so the
// verdict cannot depend on how slowly server/info happened to answer. A var so tests
// can shorten it.
var splunkEnterpriseIndexCheckTimeout = 5 * time.Second

// splunkEnterpriseIndexListingLimit caps how much of the index listing is read. Each
// entry is ~5KB and the search filter is substring-based, so a short index name like
// "main" can match many siblings; a listing past this cap fails to decode, which the
// check treats as "could not tell" and passes.
const splunkEnterpriseIndexListingLimit = 4 << 20

type SplunkEnterprise struct{}

func (m SplunkEnterprise) Name() string {
	return IntegrationSplunkEnterprise
}

func (m SplunkEnterprise) Category() core.IntegrationCategory {
	return core.IntegrationCategoryObservabilityPlatform
}

func (m SplunkEnterprise) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Required: []string{SplunkEnterpriseConfigURL, SplunkEnterpriseConfigAuthType},
		Testable: true,
		Description: "Connects to Splunk Enterprise or Splunk Cloud Platform over the search REST API. " +
			"For Splunk Observability Cloud (SignalFx) use the separate Splunk Observability Cloud integration instead.",
		Properties: map[string]core.IntegrationSchemaProperty{
			core.IntegrationConfigName: {
				Type:        core.ToolSchemaTypeString,
				Description: "Custom name for this Splunk Enterprise integration.",
				Default:     "",
				Priority:    100,
			},
			ConnectionModeKey: connectionModeProperty("Splunk"),
			core.AccountId: {
				Type:             core.ToolSchemaTypeArray,
				Description:      "Associated account(s) for this integration.",
				Default:          "",
				AutoGenerateFunc: "listAccounts",
				Priority:         95,
			},
			SplunkEnterpriseConfigURL: {
				Type: core.ToolSchemaTypeString,
				Description: "Base URL of the Splunk management endpoint, including the port " +
					"(e.g. https://splunk.example.com:8089). This is the management port (8089), " +
					"not the web UI port (8000).",
				Priority:   88,
				IsTestable: true,
			},
			SplunkEnterpriseConfigAuthType: {
				Type:        core.ToolSchemaTypeString,
				Description: "Authentication method. Prefer a bearer token; Basic auth is available for installs without token authentication enabled.",
				Enum:        []any{SplunkEnterpriseAuthToken, SplunkEnterpriseAuthBasic},
				Default:     SplunkEnterpriseAuthToken,
				Priority:    86,
				IsTestable:  true,
			},
			SplunkEnterpriseConfigToken: {
				Type:         core.ToolSchemaTypeString,
				Description:  "Splunk authentication token (Settings -> Tokens). Sent as an Authorization: Bearer header.",
				IsEncrypted:  true,
				ShowWhen:     map[string]any{SplunkEnterpriseConfigAuthType: SplunkEnterpriseAuthToken},
				RequiredWhen: map[string]any{SplunkEnterpriseConfigAuthType: SplunkEnterpriseAuthToken},
				Priority:     84,
				IsTestable:   true,
			},
			SplunkEnterpriseConfigUsername: {
				Type:         core.ToolSchemaTypeString,
				Description:  "Splunk username for Basic auth.",
				ShowWhen:     map[string]any{SplunkEnterpriseConfigAuthType: SplunkEnterpriseAuthBasic},
				RequiredWhen: map[string]any{SplunkEnterpriseConfigAuthType: SplunkEnterpriseAuthBasic},
				Priority:     82,
				IsTestable:   true,
			},
			SplunkEnterpriseConfigPassword: {
				Type:         core.ToolSchemaTypeString,
				Description:  "Splunk password for Basic auth.",
				IsEncrypted:  true,
				ShowWhen:     map[string]any{SplunkEnterpriseConfigAuthType: SplunkEnterpriseAuthBasic},
				RequiredWhen: map[string]any{SplunkEnterpriseConfigAuthType: SplunkEnterpriseAuthBasic},
				Priority:     80,
				IsTestable:   true,
			},
			SplunkEnterpriseConfigLogIndex: {
				Type: core.ToolSchemaTypeString,
				Description: "Index holding Kubernetes logs (e.g. otel_logs). Every generated search is " +
					"pinned to this index.",
				Default:  SplunkEnterpriseDefaultLogIndex,
				Priority: 78,
				// Testable because the probe reads this index's datatype and disabled
				// flag (checkSplunkEnterpriseIndexes). Without the flag the dynamic form
				// treats an index-only edit as "nothing testable changed" and sends
				// skip_validation=true, which skips BOTH the probe and ValidateConfig --
				// so a name that closes the SPL literal would save unvalidated.
				IsTestable: true,
			},
			SplunkEnterpriseConfigMetricIndex: {
				Type: core.ToolSchemaTypeString,
				Description: "Metrics index holding Kubernetes metrics (e.g. otel_metrics). Must be an " +
					"index created with datatype=metric. Leave empty if this Splunk holds no metrics — " +
					"metric queries stay disabled rather than searching an index that does not exist.",
				Default:    SplunkEnterpriseDefaultMetricIndex,
				Priority:   77,
				IsTestable: true,
			},
			SplunkEnterpriseConfigTraceIndex: {
				Type: core.ToolSchemaTypeString,
				Description: "Index holding OpenTelemetry spans (e.g. otel_traces), as written by the " +
					"OpenTelemetry Collector's splunk_hec exporter. Leave empty if this Splunk holds no " +
					"traces — trace queries stay disabled rather than searching an index with no spans.",
				Default:    SplunkEnterpriseDefaultTraceIndex,
				Priority:   76,
				IsTestable: true,
			},
			SplunkEnterpriseConfigApp: {
				Type: core.ToolSchemaTypeString,
				Description: "App namespace searches run in. Controls which field extractions and macros " +
					"are in scope. Leave as 'search' unless your field extractions live in another app.",
				Default:  SplunkEnterpriseDefaultApp,
				Priority: 40,
				// Testable for the validation gate rather than the probe: TestConnection
				// hits server/info and data/indexes, neither of which is app-scoped, but
				// the app name is interpolated into SPL exactly like an index name and is
				// validated by the same IsSafeSplunkIndexName call, so it must not be
				// editable without re-validating.
				IsTestable: true,
			},
			SplunkEnterpriseConfigInsecure: {
				Type: core.ToolSchemaTypeBoolean,
				Description: "Skip TLS certificate verification. Needed for the self-signed certificate the " +
					"Splunk Operator for Kubernetes issues by default. Leave off when Splunk presents a trusted certificate.",
				Default:  false,
				Priority: 30,
			},
			core.DefaultLogProvider: {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "Make Splunk Enterprise the default Log Provider",
				Default:     false,
				Priority:    15,
			},
			core.DefaultMetricsProvider: {
				Type: core.ToolSchemaTypeBoolean,
				Description: "Make Splunk Enterprise the default Metrics Provider. Requires " +
					"a metrics index above — without one there are no metrics to query.",
				Default:  false,
				Priority: 14,
			},
			core.DefaultTraceProvider: {
				Type: core.ToolSchemaTypeBoolean,
				Description: "Make Splunk Enterprise the default Trace Provider. Requires " +
					"a trace index above — without one there are no spans to query.",
				Default:  false,
				Priority: 13,
			},
		},
	}
}

// splunkEnterpriseReadConfig indexes a config list by name. Shared by ValidateConfig and
// TestConnection, which are handed not-yet-persisted form values, and by
// GetSplunkEnterpriseConfig, which is handed the stored row.
func splunkEnterpriseReadConfig(config []core.IntegrationConfigValue) map[string]core.IntegrationConfigValue {
	out := make(map[string]core.IntegrationConfigValue, len(config))
	for _, c := range config {
		out[c.Name] = c
	}
	return out
}

func (m SplunkEnterprise) ValidateConfig(sc *security.SecurityContext, config []core.IntegrationConfigValue, accountId string) []error {
	values := splunkEnterpriseReadConfig(config)

	rawURL := strings.TrimSpace(values[SplunkEnterpriseConfigURL].Value)
	normalized := NormalizeSplunkEnterpriseURL(rawURL)
	authType := splunkEnterpriseAuthType(values[SplunkEnterpriseConfigAuthType].Value)

	var errs []error
	if normalized == "" {
		errs = append(errs, fmt.Errorf("%s is required", SplunkEnterpriseConfigURL))
	} else if !strings.HasPrefix(normalized, "http://") && !strings.HasPrefix(normalized, "https://") {
		errs = append(errs, fmt.Errorf("%s must start with http:// or https:// (got %q)", SplunkEnterpriseConfigURL, normalized))
	} else if parsed, err := neturl.Parse(rawURL); err == nil && parsed.Path != "" && parsed.Path != "/" {
		errs = append(errs, fmt.Errorf("%s must be the base URL only - remove the path after the host (use %q, not %q)",
			SplunkEnterpriseConfigURL, normalized, rawURL))
	}

	switch authType {
	case SplunkEnterpriseAuthToken:
		if strings.TrimSpace(values[SplunkEnterpriseConfigToken].Value) == "" {
			errs = append(errs, fmt.Errorf("%s is required when %s is %q",
				SplunkEnterpriseConfigToken, SplunkEnterpriseConfigAuthType, SplunkEnterpriseAuthToken))
		}
	case SplunkEnterpriseAuthBasic:
		if strings.TrimSpace(values[SplunkEnterpriseConfigUsername].Value) == "" {
			errs = append(errs, fmt.Errorf("%s is required when %s is %q",
				SplunkEnterpriseConfigUsername, SplunkEnterpriseConfigAuthType, SplunkEnterpriseAuthBasic))
		}
		if values[SplunkEnterpriseConfigPassword].Value == "" {
			errs = append(errs, fmt.Errorf("%s is required when %s is %q",
				SplunkEnterpriseConfigPassword, SplunkEnterpriseConfigAuthType, SplunkEnterpriseAuthBasic))
		}
	default:
		errs = append(errs, fmt.Errorf("%s must be %q or %q (got %q)",
			SplunkEnterpriseConfigAuthType, SplunkEnterpriseAuthToken, SplunkEnterpriseAuthBasic, authType))
	}

	// Index and app names are interpolated into SPL as bare tokens and cannot be
	// parameterized, so they are validated at the boundary rather than at each query
	// site - the same reasoning as GetOpenObserveConfigs, and more load-bearing here
	// because the SPL pipeline reaches commands like `delete` and `outputlookup`.
	//
	// All three index fields are checked, not just the log one: each is interpolated into
	// SPL the same way, and rejecting a bad name only at query time turns a typo in the
	// form into an opaque failure on the Logs/Metrics/Traces tab instead of an error next
	// to the field that caused it.
	for _, key := range []string{
		SplunkEnterpriseConfigLogIndex,
		SplunkEnterpriseConfigMetricIndex,
		SplunkEnterpriseConfigTraceIndex,
	} {
		if index := strings.TrimSpace(values[key].Value); index != "" && !IsSafeSplunkIndexName(index) {
			errs = append(errs, fmt.Errorf("invalid %s %q: index names may only contain letters, digits, underscores and hyphens",
				key, index))
		}
	}
	if app := strings.TrimSpace(values[SplunkEnterpriseConfigApp].Value); app != "" && !IsSafeSplunkIndexName(app) {
		errs = append(errs, fmt.Errorf("invalid %s %q: app names may only contain letters, digits, underscores and hyphens",
			SplunkEnterpriseConfigApp, app))
	}

	return errs
}

// TestConnection implements core.TestableIntegration.
func (m SplunkEnterprise) TestConnection(sc *security.RequestContext, config []core.IntegrationConfigValue, accountId string) error {
	cfg, err := splunkEnterpriseConfigFromValues(config)
	if err != nil {
		return err
	}
	if cfg.ViaForager {
		// The proxy agent runs this check (the save path's agent-side test);
		// this process must not dial Splunk.
		return ErrForagerTransportMissing
	}

	resp, err := common.HttpGet(cfg.URL+SplunkEnterpriseServerInfoPath,
		splunkEnterpriseHTTPOptions(cfg, map[string]string{"output_mode": "json"}, 15*time.Second)...)
	if err != nil {
		connErr := fmt.Errorf("failed to connect to Splunk at %s: %w", cfg.URL, err)
		if errors.Is(err, io.EOF) || strings.Contains(err.Error(), "connection refused") {
			connErr = fmt.Errorf("failed to connect to Splunk at %s - the server may be down, or a tunnel/port-forward may have died: %w", cfg.URL, err)
		} else if strings.Contains(err.Error(), "x509") || strings.Contains(err.Error(), "certificate") {
			return fmt.Errorf("TLS verification failed for Splunk at %s - the Splunk Operator issues a self-signed certificate by default; enable %s if that is expected: %w",
				cfg.URL, SplunkEnterpriseConfigInsecure, err)
		}
		if hint := splunkEnterpriseMissingPortHint(cfg.URL, err); hint != "" {
			return fmt.Errorf("%w - %s", connErr, hint)
		}
		return connErr
	}
	defer func() { _ = resp.Body.Close() }()

	switch resp.StatusCode {
	case http.StatusOK:
		return checkSplunkEnterpriseIndexes(cfg)
	case http.StatusUnauthorized:
		if cfg.AuthType == SplunkEnterpriseAuthToken {
			return fmt.Errorf("splunk rejected the token (HTTP 401) - check %s, and that token authentication is enabled on this instance", SplunkEnterpriseConfigToken)
		}
		return fmt.Errorf("invalid Splunk credentials (HTTP 401) - check %s and %s", SplunkEnterpriseConfigUsername, SplunkEnterpriseConfigPassword)
	case http.StatusForbidden:
		return fmt.Errorf("insufficient Splunk permissions (HTTP 403) - the account needs at least the 'search' capability")
	case http.StatusNotFound:
		return fmt.Errorf("splunk %s not found at %s - check that %s points at the management port (usually 8089), not the web UI port (8000)",
			SplunkEnterpriseServerInfoPath, cfg.URL, SplunkEnterpriseConfigURL)
	default:
		return fmt.Errorf("splunk API returned unexpected status: HTTP %d", resp.StatusCode)
	}
}

// splunkEnterpriseHTTPOptions returns the auth, TLS and timeout options every
// TestConnection request shares, so the index check authenticates exactly as the
// server/info call it follows does.
func splunkEnterpriseHTTPOptions(cfg SplunkEnterpriseConfig, params map[string]string, timeout time.Duration) []common.HttpOption {
	opts := []common.HttpOption{
		common.HttpWithHeaders(cfg.AuthHeaders()),
		common.HttpWithQueryParams(params),
		common.HttpWithTimeout(timeout),
	}
	if cfg.InsecureSkipVerify {
		opts = append(opts, common.HttpWithInsecureSkipVerify())
	}
	return opts
}

// splunkEnterpriseMissingPortHint explains a failed connection that is most likely a
// missing port. With no port in the URL the client dials the scheme default (443 or
// 80), but Splunk's management API listens on 8089, so the symptom is a refused or
// hung connection that reads like an outage. The hint is limited to exactly those two
// symptoms: an EOF or TLS failure on the default port is a different listener
// answering, and naming the port there would send the user after the wrong fix.
//
// This hints rather than defaulting the port the way normalizeCubeAPMURL does for
// CubeAPM: 8089 is not the scheme default for either scheme, and a Splunk published
// behind an ingress on 443 is a legitimate setup that a default would break.
func splunkEnterpriseMissingPortHint(rawURL string, err error) string {
	parsed, parseErr := neturl.Parse(rawURL)
	if parseErr != nil || parsed.Host == "" || parsed.Port() != "" {
		return ""
	}
	msg := err.Error()
	refused := strings.Contains(msg, "connection refused")
	timedOut := strings.Contains(msg, "context deadline exceeded") ||
		strings.Contains(msg, "Client.Timeout") ||
		strings.Contains(msg, "i/o timeout")
	if !refused && !timedOut {
		return ""
	}
	defaultPort := "443"
	if parsed.Scheme == "http" {
		defaultPort = "80"
	}
	return fmt.Sprintf("the URL has no port, so port %s was used; Splunk's management API normally listens on 8089 — if yours does, use %s://%s:8089",
		defaultPort, parsed.Scheme, parsed.Host)
}

// splunkEnterpriseIndexListing is the subset of a /services/data/indexes response the
// index check reads.
type splunkEnterpriseIndexListing struct {
	Entry []struct {
		Name    string `json:"name"`
		Content struct {
			Datatype string `json:"datatype"`
			Disabled bool   `json:"disabled"`
		} `json:"content"`
	} `json:"entry"`
}

// checkSplunkEnterpriseIndexes fails the connection test when a configured index is
// the wrong kind for its field: a metric index that is an event index (every mstats
// search against it fails), a log or trace index that is a metrics index (every event
// search returns nothing), or any configured index that is disabled. server/info proves
// reachability and credentials but says nothing about indexes, so without this a
// mistyped index passed the test and only failed later on the tab that used it.
//
// It fails only on a definite contradiction: the listing answered 200 and names the
// configured index with the wrong datatype or as disabled. Anything else passes -
// a non-200, a timeout, an unreadable body, or the index simply being absent. That is
// deliberate: data/indexes reports the answering node's own indexes.conf, so on a
// distributed Splunk the custom indexes often exist only on the indexers while searches
// dispatched from the search head work fine, and a search-only role may not be allowed
// to read index metadata at all. For those installs the check is inert rather than
// wrong.
func checkSplunkEnterpriseIndexes(cfg SplunkEnterpriseConfig) error {
	type indexSetting struct {
		key    string
		name   string
		signal string
		metric bool
	}
	// LogIndex is always populated (it defaults to "main"); the other two are opt-in.
	settings := []indexSetting{{SplunkEnterpriseConfigLogIndex, cfg.LogIndex, "logs", false}}
	if cfg.MetricIndex != "" {
		settings = append(settings, indexSetting{SplunkEnterpriseConfigMetricIndex, cfg.MetricIndex, "metrics", true})
	}
	if cfg.TraceIndex != "" {
		settings = append(settings, indexSetting{SplunkEnterpriseConfigTraceIndex, cfg.TraceIndex, "traces", false})
	}

	// One request for all of them. Index names were validated by
	// splunkEnterpriseConfigFromValues, so they are safe as bare filter terms.
	var clauses []string
	seen := map[string]bool{}
	for _, s := range settings {
		if !seen[s.name] {
			seen[s.name] = true
			clauses = append(clauses, "name="+s.name)
		}
	}
	// datatype=all is required: without it the endpoint lists only event indexes, and
	// a metric index would look absent rather than correct.
	params := map[string]string{
		"output_mode": "json",
		"count":       "0",
		"datatype":    "all",
		"search":      strings.Join(clauses, " OR "),
	}

	resp, err := common.HttpGet(cfg.URL+SplunkEnterpriseIndexesPath,
		splunkEnterpriseHTTPOptions(cfg, params, splunkEnterpriseIndexCheckTimeout)...)
	if err != nil {
		slog.Debug("splunk_enterprise: index check skipped, listing request failed", "url", cfg.URL, "error", err)
		return nil
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		slog.Debug("splunk_enterprise: index check skipped, listing not readable", "url", cfg.URL, "status", resp.StatusCode)
		return nil
	}
	var listing splunkEnterpriseIndexListing
	if err := json.NewDecoder(io.LimitReader(resp.Body, splunkEnterpriseIndexListingLimit)).Decode(&listing); err != nil {
		slog.Debug("splunk_enterprise: index check skipped, listing not decodable", "url", cfg.URL, "error", err)
		return nil
	}

	for _, s := range settings {
		found := false
		for _, entry := range listing.Entry {
			// The search filter matches substrings (name=otel also returns
			// otel_metrics), so only an exact name is this setting's index.
			if entry.Name != s.name {
				continue
			}
			found = true
			datatype := strings.ToLower(entry.Content.Datatype)
			// An empty datatype is a Splunk that predates metric indexes; it
			// contradicts nothing.
			switch {
			case s.metric && datatype != "" && datatype != "metric":
				return fmt.Errorf("configuration: %s %q is an %s index — metrics need an index created with datatype=metric",
					s.key, s.name, datatype)
			case !s.metric && datatype == "metric":
				return fmt.Errorf("configuration: %s %q is a metrics index — %s need an event index", s.key, s.name, s.signal)
			case entry.Content.Disabled:
				return fmt.Errorf("configuration: %s %q is disabled in Splunk — enable it, or point %s at an enabled index",
					s.key, s.name, s.key)
			}
		}
		if !found {
			slog.Debug("splunk_enterprise: index not in listing, not failing", "key", s.key, "index", s.name)
		}
	}
	return nil
}

// NormalizeSplunkEnterpriseURL trims whitespace and strips any path/query/fragment so a
// URL pasted from the browser still works. The port is preserved - for Splunk it is
// load-bearing (8089 management vs 8000 web UI), so unlike a hostname-only service we
// must never drop it.
func NormalizeSplunkEnterpriseURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	parsed, err := neturl.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return strings.TrimRight(raw, "/")
	}
	return parsed.Scheme + "://" + parsed.Host
}

// IsSafeSplunkIndexName reports whether a name is safe to interpolate into SPL as a bare
// token. Splunk index names allow letters, digits, underscores and hyphens; internal
// indexes such as _internal and _audit legitimately lead with an underscore, so a leading
// underscore is permitted. The check exists to stop a hostile or malformed integration
// config from closing the quoted literal in index="<name>" and appending a pipeline
// command of its own.
func IsSafeSplunkIndexName(name string) bool {
	if name == "" || len(name) > 255 {
		return false
	}
	for _, r := range name {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func splunkEnterpriseAuthType(raw string) string {
	normalized := strings.ToLower(strings.TrimSpace(raw))
	switch normalized {
	case "", SplunkEnterpriseAuthToken:
		return SplunkEnterpriseAuthToken
	case SplunkEnterpriseAuthBasic:
		return SplunkEnterpriseAuthBasic
	default:
		return normalized
	}
}

// SplunkEnterpriseConfig is the resolved per-account Splunk connection.
type SplunkEnterpriseConfig struct {
	URL      string
	AuthType string
	Token    string
	Username string
	Password string
	// LogIndex is the index logs are read from. Always populated - it falls back to
	// SplunkEnterpriseDefaultLogIndex when unconfigured.
	LogIndex string
	// MetricIndex is the metrics index. Empty means metrics are not configured for this
	// Splunk, which is the normal case: a metrics index must be created explicitly with
	// datatype=metric, so there is no safe default to fall back to.
	MetricIndex string
	// TraceIndex is the span index. Empty means traces are not configured for this
	// account; see SplunkEnterpriseDefaultTraceIndex.
	TraceIndex string
	// App is the search app namespace. Always populated, defaulting to
	// SplunkEnterpriseDefaultApp.
	App                string
	InsecureSkipVerify bool

	// ViaForager records connection_mode=vm_agent: Splunk is reached through
	// the account's proxy agent, which applies the credentials. Transport is
	// that path; without one the config refuses to connect.
	ViaForager bool
	Transport  http.RoundTripper
}

// HTTPOptions are the client options every Splunk request uses: the proxy
// agent's transport, or TLS verification as configured.
func (c SplunkEnterpriseConfig) HTTPOptions() ([]common.HttpOption, error) {
	return foragerHTTPOptions(c.ViaForager, c.Transport, c.InsecureSkipVerify)
}

// AuthHeaders returns the headers every Splunk REST call needs.
func (c SplunkEnterpriseConfig) AuthHeaders() map[string]string {
	if c.ViaForager {
		// The proxy agent applies its own credentials.
		return map[string]string{}
	}
	if c.AuthType == SplunkEnterpriseAuthBasic {
		return map[string]string{
			"Authorization": "Basic " + base64.StdEncoding.EncodeToString([]byte(c.Username+":"+c.Password)),
		}
	}
	return map[string]string{"Authorization": "Bearer " + c.Token}
}

// SearchEndpoint returns the search-jobs URL for this connection, scoped to the
// configured app namespace so that app's field extractions and macros are in scope.
func (c SplunkEnterpriseConfig) SearchEndpoint() string {
	return fmt.Sprintf("%s/servicesNS/-/%s/search/jobs", c.URL, neturl.PathEscape(c.App))
}

// splunkEnterpriseConfigFromValues resolves a config list into a connection, decrypting
// secrets and applying defaults. Shared by TestConnection (unsaved form values) and
// GetSplunkEnterpriseConfig (stored row) so both paths normalize identically.
func splunkEnterpriseConfigFromValues(config []core.IntegrationConfigValue) (SplunkEnterpriseConfig, error) {
	values := splunkEnterpriseReadConfig(config)

	cfg := SplunkEnterpriseConfig{
		LogIndex: SplunkEnterpriseDefaultLogIndex,
		App:      SplunkEnterpriseDefaultApp,
	}

	cfg.URL = NormalizeSplunkEnterpriseURL(values[SplunkEnterpriseConfigURL].Value)
	cfg.AuthType = splunkEnterpriseAuthType(values[SplunkEnterpriseConfigAuthType].Value)
	cfg.Username = strings.TrimSpace(values[SplunkEnterpriseConfigUsername].Value)

	// An integration saved before a field existed has no value; keep the default.
	if index := strings.TrimSpace(values[SplunkEnterpriseConfigLogIndex].Value); index != "" {
		cfg.LogIndex = index
	}
	cfg.MetricIndex = strings.TrimSpace(values[SplunkEnterpriseConfigMetricIndex].Value)
	cfg.TraceIndex = strings.TrimSpace(values[SplunkEnterpriseConfigTraceIndex].Value)
	if app := strings.TrimSpace(values[SplunkEnterpriseConfigApp].Value); app != "" {
		cfg.App = app
	}
	cfg.InsecureSkipVerify = strings.EqualFold(strings.TrimSpace(values[SplunkEnterpriseConfigInsecure].Value), "true")
	cfg.ViaForager = IsViaForager(config)

	token, err := splunkEnterpriseSecret(values[SplunkEnterpriseConfigToken])
	if err != nil {
		return cfg, fmt.Errorf("failed to decrypt %s: %w", SplunkEnterpriseConfigToken, err)
	}
	cfg.Token = token

	password, err := splunkEnterpriseSecret(values[SplunkEnterpriseConfigPassword])
	if err != nil {
		return cfg, fmt.Errorf("failed to decrypt %s: %w", SplunkEnterpriseConfigPassword, err)
	}
	cfg.Password = password

	if !IsSafeSplunkIndexName(cfg.LogIndex) {
		return cfg, fmt.Errorf("invalid %s %q: index names may only contain letters, digits, underscores and hyphens",
			SplunkEnterpriseConfigLogIndex, cfg.LogIndex)
	}
	if cfg.TraceIndex != "" && !IsSafeSplunkIndexName(cfg.TraceIndex) {
		return cfg, fmt.Errorf("invalid %s %q: index names may only contain letters, digits, underscores and hyphens",
			SplunkEnterpriseConfigTraceIndex, cfg.TraceIndex)
	}
	if cfg.MetricIndex != "" && !IsSafeSplunkIndexName(cfg.MetricIndex) {
		return cfg, fmt.Errorf("invalid %s %q: index names may only contain letters, digits, underscores and hyphens",
			SplunkEnterpriseConfigMetricIndex, cfg.MetricIndex)
	}
	if !IsSafeSplunkIndexName(cfg.App) {
		return cfg, fmt.Errorf("invalid %s %q: app names may only contain letters, digits, underscores and hyphens",
			SplunkEnterpriseConfigApp, cfg.App)
	}

	return cfg, nil
}

func splunkEnterpriseSecret(value core.IntegrationConfigValue) (string, error) {
	if value.Value == "" {
		return "", nil
	}
	if !value.IsEncrypted {
		return strings.TrimSpace(value.Value), nil
	}
	decrypted, err := common.Decrypt(value.Value)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(decrypted), nil
}

// GetSplunkEnterpriseConfig retrieves and decrypts the Splunk Enterprise configuration
// for an account.
func GetSplunkEnterpriseConfig(sc *security.RequestContext, accountId string) (SplunkEnterpriseConfig, error) {
	// ListIntegrationConfigs always scopes by tenant (and rejects an empty tenant
	// outright), so this is not a cross-tenant guard. It guards the ACCOUNT: that
	// query applies the cloud_account_id filter only when accountId is non-empty,
	// so an empty one silently returns whichever Splunk Enterprise integration
	// happens to come first in the tenant — connecting to another account's Splunk
	// with another account's credentials, and reporting success.
	if accountId == "" {
		return SplunkEnterpriseConfig{}, fmt.Errorf("account_id is required to resolve a Splunk Enterprise integration")
	}

	integrationConfigs, err := core.ListIntegrationConfigs(sc, accountId, IntegrationSplunkEnterprise)
	if err != nil {
		return SplunkEnterpriseConfig{}, fmt.Errorf("failed to list Splunk Enterprise integration configs: %w", err)
	}
	if len(integrationConfigs) == 0 {
		return SplunkEnterpriseConfig{}, fmt.Errorf("splunk enterprise integration not found for account: %s", accountId)
	}
	cfg, err := splunkEnterpriseConfigFromValues(integrationConfigs[0].Configs)
	if err != nil || !cfg.ViaForager {
		return cfg, err
	}
	if cfg.Transport, err = ForagerTransportFor(IntegrationSplunkEnterprise, integrationConfigs[0].Id, integrationConfigs[0].Configs, accountId, cfg.URL); err != nil {
		return SplunkEnterpriseConfig{}, err
	}
	return cfg, nil
}

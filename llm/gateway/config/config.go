// Package config holds the gateway service configuration, loaded from
// environment variables (and an optional .env file) via viper. It mirrors the
// llm-server config convention: a flat Configuration struct with mapstructure
// tags, one global Config value, populated in init().
package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"

	"github.com/spf13/viper"
)

// SERVICE_NAME is the otel/telemetry service name for the gateway.
const SERVICE_NAME = "llm-gateway"

// MeteringSink backends.
const (
	SinkPostgres   = "postgres"
	SinkClickhouse = "clickhouse"
)

type Configuration struct {
	Port     string `mapstructure:"port"`
	LogLevel string `mapstructure:"log_level"`

	// MaxRequestBodyBytes caps the inbound request body the edge will read, to
	// bound memory. Generous by default (LLM payloads carry images/PDFs); a client
	// exceeding it gets 413. Streaming responses are not affected.
	MaxRequestBodyBytes int64 `mapstructure:"max_request_body_bytes"`
	// ReadHeaderTimeoutSeconds bounds how long the server waits for request
	// headers (Slowloris guard). Does not bound body upload or streaming.
	ReadHeaderTimeoutSeconds int `mapstructure:"read_header_timeout_seconds"`

	// Per-provider API keys for the key-based providers — set any subset to serve
	// them simultaneously (the passthrough routes by endpoint, so one key each).
	// HuggingFace is served only through the generic /v1 endpoint (Bifrost's HF
	// provider has no native passthrough), so it has no /huggingface mount.
	// For a cloud provider needing structured creds (Bedrock/Vertex/Azure) or a custom
	// OpenAI-compatible endpoint, configure it as a per-tenant (or platform-scoped) LLM
	// integration — the gateway resolves those. The gateway intentionally has NO shared
	// LLM_PROVIDER_* block: reusing llm-server's env coupled the two services' config
	// (and let a gateway-only change silently affect llm-server), so it was removed. The
	// gateway's operator credentials are these GATEWAY_*_API_KEY keys; everything else
	// (cloud, custom endpoints, per-tenant BYO) comes from integrations.
	AnthropicAPIKey   string `mapstructure:"gateway_anthropic_api_key"`
	OpenAIAPIKey      string `mapstructure:"gateway_openai_api_key"`
	GeminiAPIKey      string `mapstructure:"gateway_gemini_api_key"`
	HuggingFaceAPIKey string `mapstructure:"gateway_huggingface_api_key"`

	// AllowPrivateEndpoints, when true, lets endpoints resolve to RFC1918 PRIVATE IPs — for
	// a gateway deployed inside a private cluster reaching its own internal model servers
	// (self-hosted vLLM, k8s service DNS). Default FALSE: a public/multi-tenant gateway must
	// NOT egress to private networks (SSRF). Link-local/cloud-metadata (169.254.x) stays
	// blocked regardless of this flag, at both Test-Connection and request-dial time.
	AllowPrivateEndpoints bool `mapstructure:"gateway_allow_private_endpoints"`

	// Bounded retry (exponential backoff + jitter) of transient upstream failures — 5xx, 429,
	// network errors — inside the engine, before any byte reaches the client. 0 retries = off.
	UpstreamMaxRetries            int `mapstructure:"gateway_upstream_max_retries"`
	UpstreamRetryBackoffInitialMs int `mapstructure:"gateway_upstream_retry_backoff_initial_ms"`
	UpstreamRetryBackoffMaxMs     int `mapstructure:"gateway_upstream_retry_backoff_max_ms"`

	// Metastore (Postgres): virtual keys, identity, pricing catalog.
	GatewayDBURL        string `mapstructure:"gateway_db_url"`
	GatewayDBMaxConns   int    `mapstructure:"gateway_db_max_connections"`
	GatewayDBMinConns   int    `mapstructure:"gateway_db_min_connections"`
	GatewayDBIdleMinute int    `mapstructure:"gateway_db_idle_minutes"`

	// Shared NB key (hex). Same key/scheme as llm-server (NUDGEBEE_ENCRYPTION_KEY).
	NudgebeeEncryptionKey string `mapstructure:"nudgebee_encryption_key"`
	// Optional second key decrypt tries during key rotation (NUDGEBEE_ENCRYPTION_KEY_PREVIOUS).
	NudgebeeEncryptionKeyPrevious string `mapstructure:"nudgebee_encryption_key_previous"`

	// Service token for the read-only usage query plane (POST /rpc/usage/*), sent by
	// the app's RPC gateway as X-ACTION-TOKEN. Separate from the NB-PAT passthrough auth.
	// OPTIONAL: enforced when set; when unset the plane stays open (internal endpoint,
	// gated by the RPC permission layer + network isolation).
	GatewayActionToken string `mapstructure:"gateway_action_token"`

	// Outbound call to services-server (api-server) for audit ingestion — mirrors
	// llm-server's SERVICE_API_SERVER_URL + ACTION_API_SERVER_TOKEN. Used to record
	// admin config changes (e.g. data-capture toggles) into the central audit table
	// via POST {url}/v1/audit. When either is unset, audit emission is skipped (logged).
	ServiceApiServerURL  string `mapstructure:"service_api_server_url"`
	ActionApiServerToken string `mapstructure:"action_api_server_token"`

	// Budget alerts (EE, #41078): notifications-server (NOTIFICATION_SERVICE_URL /
	// NOTIFICATION_SERVER_TOKEN, shared with other services) and how often the gateway scans
	// quotas with a warn level. Unset URL or 0 seconds = alerts off.
	NotificationServiceURL     string `mapstructure:"notification_service_url"`
	NotificationServerToken    string `mapstructure:"notification_server_token"`
	BudgetAlertIntervalSeconds int    `mapstructure:"gateway_budget_alert_interval_seconds"`

	// GatewaySettingsRefreshSeconds is the poll interval for the per-tenant settings
	// store (llm_gateway_tenant_settings), mirroring the routing/ratelimit refresh.
	GatewaySettingsRefreshSeconds int `mapstructure:"gateway_settings_refresh_seconds"`

	// Metering sink — pluggable: "postgres" (default) or "clickhouse".
	MeteringSink  string `mapstructure:"gateway_metering_sink"`
	ClickhouseURL string `mapstructure:"clickhouse_url"`

	// Cache — mirrors llm-server's naming so common/cache.go lifts cleanly.
	// cache_provider selects "redis" (multi-replica) or "inmemory" (single-pod dev).
	CacheProvider           string `mapstructure:"cache_provider"`
	CacheExpirationMinutes  int    `mapstructure:"cache_expiration_minutes"`
	CacheInMemorySizeMb     int    `mapstructure:"cache_inmemory_size_mb"`
	CacheInMemoryMaxEntries int    `mapstructure:"cache_inmemory_max_entries"`
	CacheRedisUserName      string `mapstructure:"redis_user_name"`
	CacheRedisUserPassword  string `mapstructure:"redis_user_password"`
	CacheRedisServerHost    string `mapstructure:"redis_server_host"`
	CacheRedisServerPort    int    `mapstructure:"redis_server_port"`

	// Auth. Mode: "user_auths" (real NB PAT lookup via the sha256 column — the
	// SECURE DEFAULT), "static" (single configured token → the Static* identity, an
	// ASSUMPTION for controlled setups), or "none" (NO auth, identity empty — an
	// open proxy to the provider keys; permitted only for local dev and only when
	// AuthAllowInsecure is explicitly set). The gateway authenticates itself because
	// it receives requests directly from ingress (no Next.js in front).
	// Identity grain for now is tenant + user (account_id kept nullable in the
	// metering row for possible account-level attribution later).
	AuthMode       string `mapstructure:"gateway_auth_mode"`
	StaticToken    string `mapstructure:"gateway_static_token"`
	StaticTenantID string `mapstructure:"gateway_static_tenant_id"`
	StaticUserID   string `mapstructure:"gateway_static_user_id"`
	// AuthAllowInsecure must be true to boot with AuthMode="none". It exists so the
	// insecure open-proxy mode can only be entered by a conscious act, never by an
	// accidental/empty config on an internet-facing deploy.
	AuthAllowInsecure bool `mapstructure:"gateway_auth_allow_insecure"`

	// Body logging (DATA-CUSTODY SENSITIVE; OFF by default). When enabled, the full
	// request + response bodies are stored (capped at BodyMaxBytes) in
	// llm_gateway_request_log with a TTL, then periodically SOFT-deleted by a
	// background cleanup job. Per-tenant gating is a later refinement.
	CaptureBody             bool  `mapstructure:"gateway_capture_body"`
	BodyMaxBytes            int64 `mapstructure:"gateway_body_max_bytes"`
	BodyTTLHours            int   `mapstructure:"gateway_body_ttl_hours"`
	BodyCleanupIntervalMins int   `mapstructure:"gateway_body_cleanup_interval_minutes"`
	// BodyPurgeGraceHours is how long past a body's expiry the row is kept before it
	// is HARD-deleted (irreversible; this is the step that reclaims storage). The same
	// cleanup loop soft-deletes at expiry, then purges rows past expiry+grace. The grace
	// is a safety buffer on an irreversible delete. 0 = purge as soon as expired.
	BodyPurgeGraceHours int `mapstructure:"gateway_body_purge_grace_hours"`

	// Capture — session correlation + structure-only attributes.
	// SessionHeader: request header a client sets to group requests into a
	// session/round (fallback: body metadata.user_id). CaptureAttributes: extract
	// structure-only attributes (tool names, params, stop_reason) — NOT message
	// content. Full request/response BODY logging is a separate, off-by-default,
	// per-tenant feature (not this flag).
	SessionHeader     string `mapstructure:"gateway_session_header"`
	CaptureAttributes bool   `mapstructure:"gateway_capture_attributes"`

	// CaptureAdminCalls: when true, non-inference auxiliary calls (model caching,
	// countTokens, model listing) are recorded as usage rows too. Off by default —
	// these have no model and 0 tokens, so they only clutter the Requests tab and
	// inflate counts. They always count toward rate limits regardless (they hit the
	// provider); this flag only controls whether they appear in the usage dashboard.
	CaptureAdminCalls bool `mapstructure:"gateway_capture_admin_calls"`

	// EgressFilterMode enables outbound secret scanning of request bodies before they
	// leave to the provider: "" (off) | "detect" (record only, safe rollout default) |
	// "enforce" (block a request carrying a secret) | "redact" (replace the secret span
	// and forward). Off by default. The comprehensive rule corpus is EE (folder-removed
	// in OSS, which keeps only the baseline patterns).
	EgressFilterMode string `mapstructure:"gateway_egress_filter_mode"`

	// Default guardrail: a per-user cost cap (USD) applied as a backstop when a user
	// has no explicit user-scoped cost limit configured, so a runaway client can't
	// drain the org budget before an admin sets a limit. 0 = disabled (opt-in). Period
	// is one of minute|hour|day|month (default day).
	DefaultUserCostLimit  float64 `mapstructure:"gateway_default_user_cost_limit"`
	DefaultUserCostPeriod string  `mapstructure:"gateway_default_user_cost_period"`

	// QuotaHolds: hold each request's estimated tokens/cost against its limits before the
	// call, so parallel requests can't overrun a cap. Off = refuse only once at cap.
	QuotaHolds bool `mapstructure:"gateway_quota_holds"`

	// CostLimitFailOpen: allow requests through a cost limit while Redis is unreachable.
	// Off (default) refuses them with 503, so an outage can't bypass a spend cap.
	CostLimitFailOpen bool `mapstructure:"gateway_cost_limit_fail_open"`

	// Routing. Path to a JSON routing-rules config file (global/default rules);
	// empty = passthrough only. Per-tenant rules come from the metastore table
	// llm_gateway_routing_rules, refreshed every RoutingRefreshSeconds.
	RoutingConfig         string `mapstructure:"gateway_routing_config"`
	RoutingRefreshSeconds int    `mapstructure:"gateway_routing_refresh_seconds"`
	// TiersEnabled ships the platform tier aliases (nb-fast/cheap/smart). Default true;
	// set false to disable tiering deployment-wide — the defaults are not loaded and
	// nb-* names resolve to nothing (a clean "unknown model" 400 on the generic endpoint).
	TiersEnabled bool `mapstructure:"gateway_tiers_enabled"`

	// OpenTelemetry.
	OtelTracesExporter              string `mapstructure:"otel_traces_exporter"`
	OtelMetricsExporter             string `mapstructure:"otel_metrics_exporter"`
	OtelExporterOtlpTracesEndpoint  string `mapstructure:"otel_exporter_otlp_traces_endpoint"`
	OtelExporterOtlpMetricsEndpoint string `mapstructure:"otel_exporter_otlp_metrics_endpoint"`
	OtelGrpcTimeoutSeconds          int    `mapstructure:"otel_grpc_timeout_seconds"`
	OtelGrpcMaxMsgSize              int    `mapstructure:"otel_grpc_max_msg_size"`
}

// Config is the process-wide configuration, populated in init().
var Config Configuration

// keyDefaults lists every config key with its default. Every key is also
// BindEnv'd so environment variables override defaults even through Unmarshal
// (viper's AutomaticEnv alone does not feed Unmarshal reliably).
var keyDefaults = map[string]any{
	"port":                                  "8000",
	"log_level":                             "info",
	"max_request_body_bytes":                33554432, // 32 MiB
	"read_header_timeout_seconds":           15,
	"gateway_anthropic_api_key":             "",
	"gateway_openai_api_key":                "",
	"gateway_gemini_api_key":                "",
	"gateway_huggingface_api_key":           "",
	"gateway_allow_private_endpoints":       false,
	"gateway_db_url":                        "",
	"gateway_db_max_connections":            5, // per pod, HPA up to 20 pods; see "Postgres connection budget" in docs/sizing-and-tiers.md
	"gateway_db_min_connections":            2,
	"gateway_db_idle_minutes":               5,
	"gateway_metering_sink":                 SinkPostgres,
	"nudgebee_encryption_key":               "",
	"nudgebee_encryption_key_previous":      "",
	"gateway_action_token":                  "",
	"service_api_server_url":                "",
	"action_api_server_token":               "",
	"notification_service_url":              "",
	"notification_server_token":             "",
	"gateway_budget_alert_interval_seconds": 300,
	"gateway_settings_refresh_seconds":      30,
	"clickhouse_url":                        "",
	"cache_provider":                        "inmemory",
	"cache_expiration_minutes":              10,
	"cache_inmemory_size_mb":                100,
	"cache_inmemory_max_entries":            10000,
	"redis_user_name":                       "",
	"redis_user_password":                   "",
	"redis_server_host":                     "",
	"redis_server_port":                     6379,
	"gateway_virtual_key_header":            "Authorization",
	"gateway_auth_mode":                     "user_auths",
	"gateway_auth_allow_insecure":           false,
	"gateway_static_token":                  "",
	"gateway_static_tenant_id":              "",
	"gateway_static_user_id":                "",
	"gateway_session_header":                "x-nb-session-id",
	"gateway_capture_attributes":            true,
	"gateway_capture_admin_calls":           false,
	"gateway_routing_config":                "",
	"gateway_routing_refresh_seconds":       30,
	"gateway_tiers_enabled":                 true,
	"gateway_default_user_cost_limit":       0.0,   // per-user cost guardrail; 0 = disabled
	"gateway_default_user_cost_period":      "day", // minute|hour|day|month
	"gateway_quota_holds":                   true,
	"gateway_cost_limit_fail_open":          false,
	"gateway_egress_filter_mode":            "", // off|detect|enforce|redact (outbound secret scan)
	"gateway_capture_body":                  false,
	"gateway_body_max_bytes":                1048576, // 1 MiB per body
	"gateway_body_ttl_hours":                168,     // 7 days
	"gateway_body_cleanup_interval_minutes": 60,
	"gateway_body_purge_grace_hours":        24, // hard-delete this long after expiry
	"otel_traces_exporter":                  "",
	"otel_metrics_exporter":                 "",

	"otel_exporter_otlp_traces_endpoint":  "",
	"otel_exporter_otlp_metrics_endpoint": "",
	// Shared keys in every service's env secret; llm-server reads the same
	// pair. Used as the fallback for the per-signal keys above.
	"otel_exporter":               "",
	"otel_exporter_otlp_endpoint": "",
	"otel_grpc_timeout_seconds":   10,
	"otel_grpc_max_msg_size":      16777216,

	"gateway_upstream_max_retries":              2, // 0 = off; clamped 0..5
	"gateway_upstream_retry_backoff_initial_ms": 1000,
	"gateway_upstream_retry_backoff_max_ms":     5000,
}

func init() {
	// Load a .env from the working directory if present (dev convenience). An
	// explicit SetConfigFile bypasses AddConfigPath search, which is what we want:
	// deployed environments have no .env and rely on env vars + defaults below.
	viper.SetConfigFile(".env")
	viper.SetConfigType("dotenv")
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))
	viper.AutomaticEnv()

	for key, def := range keyDefaults {
		viper.SetDefault(key, def)
		// Bind the UPPERCASE env var explicitly so Unmarshal honors it.
		_ = viper.BindEnv(key, strings.ToUpper(key))
	}

	// init() runs before main() configures the slog default handler, so log the
	// optional-.env notice and any fatal straight to stderr to avoid inconsistent
	// formatting. A .env file is optional in deployed environments (env vars win).
	if err := viper.ReadInConfig(); err != nil {
		fmt.Fprintf(os.Stderr, "config: no .env file loaded (using env + defaults): %v\n", err)
	}

	if err := viper.Unmarshal(&Config); err != nil {
		fmt.Fprintf(os.Stderr, "config: failed to unmarshal configuration: %v\n", err)
		os.Exit(1)
	}
	applyOtelFallback(&Config, viper.GetString("otel_exporter"), viper.GetString("otel_exporter_otlp_endpoint"))
}

// applyOtelFallback fills the traces/metrics exporters and endpoints from the shared
// OTEL_EXPORTER / OTEL_EXPORTER_OTLP_ENDPOINT keys when the gateway-specific ones are
// unset, as llm-server does. The deployed env secret carries only the shared keys, so
// without this the gateway exported neither traces nor metrics (#43346).
func applyOtelFallback(c *Configuration, exporter, endpoint string) {
	if c.OtelTracesExporter == "" {
		c.OtelTracesExporter = exporter
	}
	if c.OtelMetricsExporter == "" {
		c.OtelMetricsExporter = exporter
	}
	if c.OtelExporterOtlpTracesEndpoint == "" {
		c.OtelExporterOtlpTracesEndpoint = endpoint
	}
	if c.OtelExporterOtlpMetricsEndpoint == "" {
		c.OtelExporterOtlpMetricsEndpoint = endpoint
	}
}

// CheckEncryptionKeys fails when NUDGEBEE_ENCRYPTION_KEY_PREVIOUS is set but is
// not 64 hex chars, and logs the fingerprints of the configured keys (never the
// keys). Call it once at startup.
func CheckEncryptionKeys() error {
	previous := Config.NudgebeeEncryptionKeyPrevious
	if previous != "" {
		if b, err := hex.DecodeString(previous); err != nil || len(b) != 32 {
			return errors.New("NUDGEBEE_ENCRYPTION_KEY_PREVIOUS must be 64 hex chars (32 bytes)")
		}
	}
	attrs := []any{"encryption_key_fp", keyFingerprint(Config.NudgebeeEncryptionKey)}
	if previous != "" {
		attrs = append(attrs, "encryption_key_previous_fp", keyFingerprint(previous))
	}
	slog.Info("encryption keys loaded", attrs...)
	return nil
}

// keyFingerprint is the first 8 hex chars of sha256 over the decoded key bytes.
func keyFingerprint(hexKey string) string {
	if hexKey == "" {
		return "unset"
	}
	key, err := hex.DecodeString(hexKey)
	if err != nil {
		return fmt.Sprintf("invalid(len=%d)", len(hexKey))
	}
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])[:8]
}

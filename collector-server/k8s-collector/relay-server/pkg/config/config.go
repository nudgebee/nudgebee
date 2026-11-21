package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/viper"
)

const SERVICE_NAME = "relay-server"

// DefaultWSMaxMessageBytes is the default for WS.MaxMessageBytes.
const DefaultWSMaxMessageBytes = 32 << 20

// Defaults for WS.PingInterval and WS.ReadTimeout. When an agent's connection
// is cut on the internet side (a reset that never reaches the relay), the
// session lives on, still taking the account's requests, until the read
// timeout. Frequent pings keep a live session's reads well inside a short
// timeout, so a dead one is found sooner.
const (
	DefaultWSPingInterval = 5 * time.Second
	DefaultWSReadTimeout  = 15 * time.Second
)

// DefaultRabbitMQMaxMessageBytes is the default for RabbitMQ.MaxMessageBytes:
// RabbitMQ 4's own default max_message_size.
const DefaultRabbitMQMaxMessageBytes = 16 << 20

// DefaultWSMaxMessageBytes is the default for WS.MaxMessageBytes.
const DefaultWSMaxMessageBytes = 32 << 20

// Config holds all configuration for the relay‐server service.
type Config struct {
	HTTP struct {
		Port         int           `mapstructure:"port"`
		ReadTimeout  time.Duration `mapstructure:"read_timeout"`
		WriteTimeout time.Duration `mapstructure:"write_timeout"`
	} `mapstructure:"http"`

	WS struct {
		// MaxMessageBytes caps one message read from an agent's /register
		// websocket. A larger reply is discarded and its request fails with
		// a 413 reply; the connection stays up. Env: RELAY_WS_MAX_MESSAGE_BYTES.
		// llm-server already refuses relay replies over 32 MiB, so a reply past
		// that is of no use to it.
		MaxMessageBytes int64 `mapstructure:"max_message_bytes"`

		// PingInterval is how often the relay pings each agent. The agent's
		// pong refreshes the read deadline. Env: RELAY_WS_PING_INTERVAL.
		PingInterval time.Duration `mapstructure:"ping_interval"`

		// ReadTimeout ends a session that has sent nothing (no frame, no
		// bytes of a message) for this long. Kept at least two ping
		// intervals. Agents older than 0.1.0 always get the old 40s.
		// Env: RELAY_WS_READ_TIMEOUT.
		ReadTimeout time.Duration `mapstructure:"read_timeout"`
	} `mapstructure:"ws"`

	Health struct {
		// ConsumeFailureRestartAfter is how long a tenant may have no consumer,
		// while the broker is reachable, before /healthz/live starts failing and
		// Kubernetes restarts the pod.
		//
		// Set to 0 to disable. That is the escape hatch: a false positive here
		// restarts every replica in a loop, so the check must be switchable off
		// without a rollback.
		ConsumeFailureRestartAfter time.Duration `mapstructure:"consume_failure_restart_after"`

		// SessionProbeInterval is how often each agent session sends its agent
		// a no-op and waits for the reply; a session whose agent misses three
		// in a row is ended so the agent reconnects. 0 disables the probe.
		// Env: RELAY_SESSION_PROBE_INTERVAL.
		SessionProbeInterval time.Duration `mapstructure:"session_probe_interval"`
	} `mapstructure:"health"`

	Postgres struct {
		// DSN is loaded from COLLECTOR_DB_URL if set, otherwise from file
		DSN             string        `mapstructure:"dsn"`
		Driver          string        `mapstructure:"driver"`
		MaxOpenConns    int           `mapstructure:"max_open_conns"`
		MaxIdleConns    int           `mapstructure:"max_idle_conns"`
		ConnMaxLifetime time.Duration `mapstructure:"conn_max_lifetime"`
	} `mapstructure:"postgres"`

	RabbitMQ struct {
		Host          string        `mapstructure:"host"`
		Port          int           `mapstructure:"port"`
		Username      string        `mapstructure:"username"`
		Password      string        `mapstructure:"password"`
		URL           string        `mapstructure:"url"`
		ExchangeName  string        `mapstructure:"exchange_name"`
		RequestQueue  string        `mapstructure:"request_queue"`
		PrefetchCount int           `mapstructure:"prefetch_count"`
		RetryDelay    time.Duration `mapstructure:"retry_delay"`
		MessageTTL    time.Duration `mapstructure:"message_ttl"`
		// MaxMessageBytes is the largest agent reply the relay publishes to
		// the broker; a bigger one is replaced by a 413 reply. Keep it at or
		// below the broker's max_message_size, which refuses anything larger.
		// Env: RABBITMQ_MAX_MESSAGE_BYTES.
		MaxMessageBytes int64 `mapstructure:"max_message_bytes"`
	} `mapstructure:"rabbitmq"`

	Security struct {
		// RELAY_SERVER_SECRET_KEY
		SecretKey string `mapstructure:"secret_key"`
		// RequireCallerScope refuses client requests that name neither a
		// tenant (X-TENANT-ID) nor a platform caller (X-NB-PLATFORM-CALLER).
		// Off until every caller sends one. Env: RELAY_REQUIRE_CALLER_SCOPE.
		RequireCallerScope bool `mapstructure:"require_caller_scope"`
		// NUDGEBEE_ENCRYPTION_KEY
		EncryptionKey string `mapstructure:"encryption_key"`
		// NUDGEBEE_ENCRYPTION_KEY_PREVIOUS - optional second key Decrypt tries
		// during key rotation.
		EncryptionKeyPrevious string `mapstructure:"encryption_key_previous"`
		// RELAY_WORKSPACE_JWT_SECRET - shared with llm-server's LLM_SERVER_JWT_SECRET
		WorkspaceJWTSecret string `mapstructure:"workspace_jwt_secret"`
		// RELAY_PROXY_BLOCK_PRIVATE_TARGETS - when true, the generic /api/proxy
		// also rejects RFC1918 / ULA private-range target IPs (loopback,
		// link-local, and cloud-metadata addresses are always rejected). Default
		// false to avoid breaking proxies to legitimate internal services.
		BlockPrivateProxyTargets bool `mapstructure:"block_private_proxy_targets"`
	} `mapstructure:"security"`

	Agent struct {
		// HTTPFallback lets an agent that reports agentWSEnabled=false be reached
		// over plain HTTP at the agentUrl it reports, instead of over RabbitMQ.
		// Both values come from the agent's own telemetry and the relay calls that
		// URL, so this is for self-hosted installs where the relay and the agent share
		// a network whose websockets are blocked. Internal addresses are refused
		// unless listed in HTTPFallbackAllowedCIDRs. Off by default and never on
		// for SaaS (#43927). Env: RELAY_AGENT_HTTP_FALLBACK.
		HTTPFallback bool `mapstructure:"http_fallback"`
		// HTTPFallbackAllowedCIDRs is a comma-separated list of networks the
		// fallback may call even though they are private, e.g. the agent's pod
		// or node network on a self-hosted install. Every other private,
		// loopback, link-local or in-cluster address is refused.
		// Env: RELAY_AGENT_HTTP_FALLBACK_ALLOWED_CIDRS.
		HTTPFallbackAllowedCIDRs string `mapstructure:"http_fallback_allowed_cidrs"`
	} `mapstructure:"agent"`

	Signing struct {
		// Ed25519 private key (base64) for signing messages sent to proxy agents.
		// If empty, signing is disabled (backward compatible).
		// Env: SIGNING_PRIVATE_KEY
		PrivateKey string `mapstructure:"private_key"`
		// Key identifier for key rotation tracking.
		// Env: SIGNING_KEY_ID
		KeyID string `mapstructure:"key_id"`
		// SignK8sEnabled controls Ed25519 signing of requests forwarded to
		// native (non-proxy) k8s agents: action requests, pod-shell messages
		// and Grafana / API-proxy / Prometheus messages. Agents with the
		// relay's public key need the signature for writes. Signing is additive
		// (old/unkeyed agents ignore the relay_* fields; reads pass without a
		// signature), so this defaults TRUE and acts as a kill-switch — turning
		// it off refuses writes on keyed agents. Env: SIGNING_SIGN_K8S_ENABLED
		SignK8sEnabled bool `mapstructure:"sign_k8s_enabled"`
	} `mapstructure:"signing"`

	Cache struct {
		// Provider selects the cache backend: "redis" or "in_memory" (default).
		Provider string `mapstructure:"provider"`
		Redis    struct {
			Host     string `mapstructure:"host"`
			Port     int    `mapstructure:"port"`
			Username string `mapstructure:"username"`
			Password string `mapstructure:"password"`
		} `mapstructure:"redis"`
	} `mapstructure:"cache"`

	MCP struct {
		// SessionStore selects where direct-mode MCP sessions are kept: "redis"
		// (the default; shared by all relay pods, so a chat keeps one session
		// whichever pod serves it) or "memory" (per pod; only for an install
		// without Redis, and only correct with one relay pod). Uses the
		// cache.redis connection settings. Env: MCP_SESSION_STORE. See
		// docs/mcp-sessions.md.
		SessionStore string `mapstructure:"session_store"`
	} `mapstructure:"mcp"`

	Workspace struct {
		// RELAY_WORKSPACE_SHELL_IMAGE - image used for pod_script_run_enricher jobs
		ShellImage string `mapstructure:"shell_image"`
	} `mapstructure:"workspace"`

	Audit struct {
		// APIServerURL is the base URL of api-server, whose /v1/audit endpoint
		// ingests relay-emitted audit events. Env: SERVICE_API_SERVER_URL.
		// When empty (along with ActionToken), audit emission is a no-op.
		APIServerURL string `mapstructure:"api_server_url"`
		// ActionToken is the shared X-ACTION-TOKEN secret api-server requires on
		// /v1/audit. Env: ACTION_API_SERVER_TOKEN. Empty disables audit emission.
		ActionToken string `mapstructure:"action_token"`
	} `mapstructure:"audit"`

	Otel struct {
		ServiceName string `mapstructure:"service_name"`

		ExporterOtlpEndpoint string `mapstructure:"exporter_otlp_endpoint"`
		Exporter             string `mapstructure:"exporter"`

		TracesExporter             string `mapstructure:"traces_exporter"`
		ExporterOtlpTracesEndpoint string `mapstructure:"exporter_otlp_traces_endpoint"`

		MetricesExporter            string `mapstructure:"metrics_exporter"`
		ExporterOtlpMetricsEndpoint string `mapstructure:"exporter_otlp_metrics_endpoint"`

		LogsExporter             string `mapstructure:"logs_exporter"`
		ExporterOtlpLogsEndpoint string `mapstructure:"exporter_otlp_logs_endpoint"`

		GrpcTimeoutSeconds int `mapstructure:"grpc_timeout_seconds"`
		GrpcMaxMsgSize     int `mapstructure:"grpc_max_msg_size"`
	} `mapstructure:"otel"`
}

func Load() (*Config, error) {
	v := viper.New()

	// 2) Env
	v.SetEnvPrefix("RELAY") // so REST from RELAY_HTTP_PORT etc if you choose
	v.AutomaticEnv()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))

	// 3) Bind our special env vars
	_ = v.BindEnv("postgres.dsn", "COLLECTOR_DB_URL")
	_ = v.BindEnv("security.encryption_key", "NUDGEBEE_ENCRYPTION_KEY")
	_ = v.BindEnv("security.encryption_key_previous", "NUDGEBEE_ENCRYPTION_KEY_PREVIOUS")
	_ = v.BindEnv("security.secret_key", "RELAY_SERVER_SECRET_KEY")
	_ = v.BindEnv("security.require_caller_scope", "RELAY_REQUIRE_CALLER_SCOPE")
	_ = v.BindEnv("security.workspace_jwt_secret", "RELAY_WORKSPACE_JWT_SECRET")
	_ = v.BindEnv("security.block_private_proxy_targets", "RELAY_PROXY_BLOCK_PRIVATE_TARGETS")
	_ = v.BindEnv("workspace.shell_image", "RELAY_WORKSPACE_SHELL_IMAGE")
	_ = v.BindEnv("audit.api_server_url", "SERVICE_API_SERVER_URL")
	_ = v.BindEnv("audit.action_token", "ACTION_API_SERVER_TOKEN")
	_ = v.BindEnv("rabbitmq.exchange_name", "RABBITMQ_EXCHANGE_NAME")
	_ = v.BindEnv("rabbitmq.request_queue", "RABBITMQ_REQUEST_QUEUE")

	_ = v.BindEnv("rabbitmq.host", "RABBIT_MQ_HOST")
	_ = v.BindEnv("rabbitmq.port", "RABBIT_MQ_PORT")
	_ = v.BindEnv("rabbitmq.username", "RABBIT_MQ_USERNAME")
	_ = v.BindEnv("rabbitmq.password", "RABBIT_MQ_PASSWORD")
	_ = v.BindEnv("rabbitmq.url", "RABBITMQ_URL")
	_ = v.BindEnv("rabbitmq.message_ttl", "RABBITMQ_MESSAGE_TTL")
	_ = v.BindEnv("rabbitmq.max_message_bytes", "RABBITMQ_MAX_MESSAGE_BYTES")

	//bind all otel env vars
	_ = v.BindEnv("otel.exporter_otlp_endpoint", "OTEL_EXPORTER_OTLP_ENDPOINT")
	_ = v.BindEnv("otel.exporter", "OTEL_EXPORTER")
	_ = v.BindEnv("otel.exporter_otlp_traces_endpoint", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT")
	_ = v.BindEnv("otel.traces_exporter", "OTEL_TRACES_EXPORTER")
	_ = v.BindEnv("otel.metrices_exporter", "OTEL_METRICS_EXPORTER")
	_ = v.BindEnv("otel.exporter_otlp_metrics_endpoint", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT")
	_ = v.BindEnv("otel.exporter_otlp_logs_endpoint", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT")
	_ = v.BindEnv("otel.logs_exporter", "OTEL_LOGS_EXPORTER")
	_ = v.BindEnv("otel.grpc_timeout_seconds", "OTEL_GRPC_TIMEOUT_SECONDS")
	_ = v.BindEnv("otel.grpc_max_msg_size", "OTEL_GRPC_MAX_MSG_SIZE")
	_ = v.BindEnv("http.read_timeout", "RELAY_HTTP_READ_TIMEOUT")
	_ = v.BindEnv("http.write_timeout", "RELAY_HTTP_WRITE_TIMEOUT")
	_ = v.BindEnv("ws.max_message_bytes", "RELAY_WS_MAX_MESSAGE_BYTES")
	_ = v.BindEnv("ws.ping_interval", "RELAY_WS_PING_INTERVAL")
	_ = v.BindEnv("ws.read_timeout", "RELAY_WS_READ_TIMEOUT")
	_ = v.BindEnv("health.session_probe_interval", "RELAY_SESSION_PROBE_INTERVAL")

	_ = v.BindEnv("agent.http_fallback", "RELAY_AGENT_HTTP_FALLBACK")
	_ = v.BindEnv("agent.http_fallback_allowed_cidrs", "RELAY_AGENT_HTTP_FALLBACK_ALLOWED_CIDRS")
	_ = v.BindEnv("signing.private_key", "SIGNING_PRIVATE_KEY")
	_ = v.BindEnv("signing.key_id", "SIGNING_KEY_ID")
	_ = v.BindEnv("signing.sign_k8s_enabled", "SIGNING_SIGN_K8S_ENABLED")
	v.SetDefault("signing.sign_k8s_enabled", true)

	_ = v.BindEnv("cache.provider", "CACHE_PROVIDER")
	_ = v.BindEnv("cache.redis.host", "REDIS_SERVER_HOST")
	_ = v.BindEnv("cache.redis.port", "REDIS_SERVER_PORT")
	_ = v.BindEnv("cache.redis.username", "REDIS_USER_NAME")
	_ = v.BindEnv("cache.redis.password", "REDIS_USER_PASSWORD")
	_ = v.BindEnv("mcp.session_store", "MCP_SESSION_STORE")
	// 4) Defaults
	v.SetDefault("security.secret_key", "")
	v.SetDefault("security.require_caller_scope", false)

	v.SetDefault("http.port", 8080)
	// Generous on purpose: well past any transient reconnect, so only a
	// genuinely stuck session trips it.
	v.SetDefault("health.consume_failure_restart_after", "5m")
	v.SetDefault("health.session_probe_interval", "60s")
	v.SetDefault("http.read_timeout", "180s")
	v.SetDefault("http.write_timeout", "180s")
	v.SetDefault("ws.max_message_bytes", DefaultWSMaxMessageBytes)
	v.SetDefault("ws.ping_interval", DefaultWSPingInterval)
	v.SetDefault("ws.read_timeout", DefaultWSReadTimeout)

	// Per pod. Counts against Postgres max_connections with every other pool
	// (docs/sizing-and-tiers.md, "Postgres connection budget").
	v.SetDefault("postgres.max_open_conns", 10)
	v.SetDefault("postgres.max_idle_conns", 10)
	v.SetDefault("postgres.conn_max_lifetime", "5m")
	v.SetDefault("postgres.driver", "postgres")

	// Per-agent-session prefetch: how many of a tenant's requests may be
	// in flight to its agent at once. 10 was hardcoded at the consumer and
	// production tenants pinned at it, after which the broker stopped
	// delivering and queued requests aged out against the 1m queue TTL.
	v.SetDefault("rabbitmq.prefetch_count", 32)
	v.SetDefault("rabbitmq.retry_delay", "1s")
	v.SetDefault("rabbitmq.exchange_name", "nudgebee-relay")
	v.SetDefault("rabbitmq.request_queue", "nudgebee_relay_request")
	v.SetDefault("rabbitmq.host", "")
	v.SetDefault("rabbitmq.port", 5672)
	v.SetDefault("rabbitmq.username", "")
	v.SetDefault("rabbitmq.password", "")
	v.SetDefault("rabbitmq.url", "")
	v.SetDefault("rabbitmq.exchange_name", "nudgebee-relay")
	v.SetDefault("rabbitmq.message_ttl", "1m")
	v.SetDefault("rabbitmq.max_message_bytes", DefaultRabbitMQMaxMessageBytes)

	v.SetDefault("signing.private_key", "")
	v.SetDefault("signing.key_id", "default")

	v.SetDefault("cache.provider", "in_memory")
	v.SetDefault("cache.redis.host", "localhost")
	v.SetDefault("cache.redis.port", 6379)
	v.SetDefault("cache.redis.username", "")
	v.SetDefault("cache.redis.password", "")
	v.SetDefault("mcp.session_store", "redis")

	v.SetDefault("otel_service_name", SERVICE_NAME)
	v.SetDefault("otel_exporter", "console")
	v.SetDefault("otel_exporter_otlp_endpoint", "127.0.0.1:4317")
	v.SetDefault("otel.grpc_timeout_seconds", 5)
	v.SetDefault("otel.grpc_max_msg_size", 8*1024*1024)

	// 6) Unmarshal
	var cfg Config
	if err := v.Unmarshal(&cfg); err != nil {
		return nil, err
	}

	if cfg.RabbitMQ.MaxMessageBytes <= 0 {
		cfg.RabbitMQ.MaxMessageBytes = DefaultRabbitMQMaxMessageBytes
	}

	// No way to turn the limit off: a zero or negative value is a mistake,
	// not a request for unbounded reads.
	if cfg.WS.MaxMessageBytes <= 0 {
		cfg.WS.MaxMessageBytes = DefaultWSMaxMessageBytes
	}
	if cfg.WS.PingInterval <= 0 {
		cfg.WS.PingInterval = DefaultWSPingInterval
	}
	// A timeout within two pings would end healthy sessions on one late pong.
	if cfg.WS.ReadTimeout < 2*cfg.WS.PingInterval {
		cfg.WS.ReadTimeout = max(DefaultWSReadTimeout, 3*cfg.WS.PingInterval)
	}
	if cfg.RabbitMQ.MaxMessageBytes <= 0 {
		cfg.RabbitMQ.MaxMessageBytes = DefaultRabbitMQMaxMessageBytes
	}

	if cfg.Otel.ExporterOtlpEndpoint == "" {
		cfg.Otel.ExporterOtlpEndpoint = "127.0.0.1:4317"
	}

	if cfg.Otel.ExporterOtlpTracesEndpoint == "" {
		cfg.Otel.ExporterOtlpTracesEndpoint = cfg.Otel.ExporterOtlpEndpoint
	}

	if cfg.Otel.ExporterOtlpMetricsEndpoint == "" {
		cfg.Otel.ExporterOtlpMetricsEndpoint = cfg.Otel.ExporterOtlpEndpoint
	}

	if cfg.Otel.Exporter == "" {
		cfg.Otel.Exporter = "noop"
	}
	if cfg.Otel.TracesExporter == "" {
		cfg.Otel.TracesExporter = cfg.Otel.Exporter
	}
	if cfg.Otel.MetricesExporter == "" {
		cfg.Otel.MetricesExporter = cfg.Otel.Exporter
	}
	if cfg.RabbitMQ.URL == "" {
		if cfg.RabbitMQ.Host != "" && cfg.RabbitMQ.Username != "" {
			cfg.RabbitMQ.URL = amqpURL(cfg.RabbitMQ.Username, cfg.RabbitMQ.Password, cfg.RabbitMQ.Host, cfg.RabbitMQ.Port)
		} else {
			// ultimate fallback
			cfg.RabbitMQ.URL = "amqp://guest:guest@localhost:5672/"
		}
	}

	// An unset or public secret key would let any request through
	// ClientAuthMiddleware, so the middleware refuses every client request
	// instead. Say so at startup: agents stay connected but nothing can call
	// them through the relay until the key is set.
	if InsecureSecretKey(cfg.Security.SecretKey) {
		slog.Error("config: SECURITY — RELAY_SERVER_SECRET_KEY is unset or the public default; every client request (/request, /ws, /grafana, /prometheus-v2, /api/proxy, /proxy/*) is refused until it is set to a strong random value (openssl rand -hex 32).")
	}

	if err := checkEncryptionKeys(cfg.Security.EncryptionKey, cfg.Security.EncryptionKeyPrevious); err != nil {
		return nil, err
	}

	return &cfg, nil
}

// InsecureSecretKey reports whether a relay secret key is one anyone can know:
// unset, or the "default" that llm-server and runbook-server fall back to.
func InsecureSecretKey(secretKey string) bool {
	k := strings.TrimSpace(secretKey)
	return k == "" || strings.EqualFold(k, "default")
}

// checkEncryptionKeys fails when NUDGEBEE_ENCRYPTION_KEY_PREVIOUS is set but is
// not 64 hex chars, and logs the fingerprints of the configured keys (never the
// keys).
func checkEncryptionKeys(primary, previous string) error {
	if previous != "" {
		if b, err := hex.DecodeString(previous); err != nil || len(b) != 32 {
			return errors.New("NUDGEBEE_ENCRYPTION_KEY_PREVIOUS must be 64 hex chars (32 bytes)")
		}
	}
	attrs := []any{"encryption_key_fp", keyFingerprint(primary)}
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

// amqpURL builds the broker URL with user and password escaped, so a password
// containing '/', '@', ':' or '%' still parses back to the same credentials.
func amqpURL(username, password, host string, port int) string {
	u := url.URL{
		Scheme: "amqp",
		User:   url.UserPassword(username, password),
		// Trim brackets so an IPv6 host given as "[::1]" isn't bracketed twice.
		Host: net.JoinHostPort(strings.Trim(host, "[]"), strconv.Itoa(port)),
		Path: "/",
	}
	return u.String()
}

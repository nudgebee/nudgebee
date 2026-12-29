package config

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/spf13/viper"
)

const SERVICE_NAME = "runbook-server"

// DefaultMlServiceUrl is the ML server URL used when ML_SERVICE_URL is unset or blank:
// the address the recommendation-refresh cron hardcoded before it was configurable.
const DefaultMlServiceUrl = "http://ml-k8s-server:9999"

var Config appConfig

type appConfig struct {
	APIPort string `mapstructure:"API_PORT"`

	RunbookServerDBUrl           string `mapstructure:"auto_pilot_database_url"`
	RunbookServerDBMaxConnection int    `mapstructure:"runbook_server_db_max_connection"`
	RunbookServerDBMinConnection int    `mapstructure:"runbook_server_db_min_connection"`
	RunbookServerDBIdleMinutes   int    `mapstructure:"runbook_server_db_idle_minutes"`

	TemporalGRPCAddress string `mapstructure:"TEMPORAL_GRPC_ENDPOINT"`
	RunIntegrationTests string `mapstructure:"RUN_INTEGRATION_TESTS"`

	NudgebeeEncryptionKey string `mapstructure:"nudgebee_encryption_key"`
	// NudgebeeEncryptionKeyPrevious is an optional second key that decryption
	// falls back to; encryption never uses it. It lets a key be rotated without
	// a window where stored values or in-flight workflows can't be read.
	NudgebeeEncryptionKeyPrevious string `mapstructure:"nudgebee_encryption_key_previous"`

	// Temporal payload encryption key rotation (optional). NudgebeeEncryptionKeys
	// maps a key id to a hex-encoded AES key; NudgebeeEncryptionPrimaryKeyID
	// selects which one seals new writes. All listed keys remain available for
	// decrypting existing history. When unset, the codec uses NudgebeeEncryptionKey
	// alone (legacy single-key mode).
	//
	// The env var NUDGEBEE_ENCRYPTION_KEYS holds the map as a JSON object
	// ({"k2026b": "<hex>"}); load() parses it, because viper cannot decode a map
	// from an env string.
	NudgebeeEncryptionKeysJSON     string            `mapstructure:"nudgebee_encryption_keys"`
	NudgebeeEncryptionKeys         map[string]string `mapstructure:"-"`
	NudgebeeEncryptionPrimaryKeyID string            `mapstructure:"nudgebee_encryption_primary_key_id"`

	ServiceApiServerToken          string `mapstructure:"action_api_server_token"`
	ServiceApiServerTokenHeader    string `mapstructure:"action_api_server_token_header"`
	ServiceEndpoint                string `mapstructure:"service_api_server_url"`
	ServiceApiServerTimeoutSeconds int    `mapstructure:"service_api_server_timeout_seconds"`

	// ServiceCronEndpoint, when set, replaces ServiceEndpoint for the scheduled
	// cron triggers only (internal/system/cron_triggers.yaml). It exists for a
	// split services-server: cron handlers run as goroutines on whichever pod
	// takes the call, so pointing this at the worker Service moves scheduled
	// jobs off the API pods while every other call keeps using ServiceEndpoint.
	// Empty means crons follow ServiceEndpoint, as they always have.
	ServiceCronEndpoint string `mapstructure:"service_api_server_cron_url"`

	BaseUrl string `mapstructure:"base_url"`

	ApprovalSigningKey string `mapstructure:"approval_signing_key"`

	RelayServerEndpoint  string `mapstructure:"relay_server_endpoint"`
	RelayServerSecretKey string `mapstructure:"relay_server_secret_key"`

	TicketServerEndpoint string `mapstructure:"ticket_service_url"`

	OtelServiceName          string `mapstructure:"otel_service_name"`
	OtelExporterOtlpEndpoint string `mapstructure:"otel_exporter_otlp_endpoint"`

	OtelExporter                   string `mapstructure:"otel_exporter"`
	OtelTracesExporter             string `mapstructure:"otel_traces_exporter"`
	OtelExporterOtlpTracesEndpoint string `mapstructure:"otel_exporter_otlp_traces_endpoint"`

	OtelMetricesExporter            string `mapstructure:"otel_metrics_exporter"`
	OtelExporterOtlpMetricsEndpoint string `mapstructure:"otel_exporter_otlp_metrics_endpoint"`
	OtelLogsExporter                string `mapstructure:"otel_logs_exporter"`

	OtelGrpcTimeoutSeconds int `mapstructure:"otel_grpc_timeout_seconds"`
	OtelGrpcMaxMsgSize     int `mapstructure:"otel_grpc_max_msg_size"`

	ServerHeartBeatFrequncySecond int `mapstructure:"server_heartbeat_frequency_second"`
	ServerHeartBeatTimeoutSecond  int `mapstructure:"server_heartbeat_timeout_second"`

	CloudCollectorServerUrl   string `mapstructure:"cloud_collector_server_url"`
	CloudCollectorServerToken string `mapstructure:"cloud_collector_server_token"`

	// MlServiceUrl is the ML server's base URL, for the recommendation-refresh cron.
	// The Service is ml-k8s-server:9999 on our clusters and ml-server on Helm installs.
	MlServiceUrl string `mapstructure:"ml_service_url"`

	RabbitMqUsername string `mapstructure:"rabbit_mq_username"`
	RabbitMqPassword string `mapstructure:"rabbit_mq_password"`
	RabbitMqHost     string `mapstructure:"rabbit_mq_host"`
	RabbitMqPort     int    `mapstructure:"rabbit_mq_port"`

	RabbitMqRunbookEventExchange   string `mapstructure:"rabbit_mq_runbook_event_exchange"`
	RabbitMqRunbookEventQueue      string `mapstructure:"rabbit_mq_runbook_event_queue"`
	RabbitMqRunbookEventRoutingKey string `mapstructure:"rabbit_mq_runbook_event_routing_key"`

	// Outbound: the llm.event_investigate task publishes here to kick off
	// an investigation in llm-server, attaching a Temporal task_token so
	// the result can be routed back to the suspended activity.
	RabbitMqTroubleshootExchange   string `mapstructure:"rabbit_mq_troubleshoot_exchange"`
	RabbitMqTroubleshootRoutingKey string `mapstructure:"rabbit_mq_troubleshoot_routing_key"`

	// Inbound: llm-server publishes here when an investigation that
	// originated from a workflow activity completes. The completion
	// consumer reads task_token + summary and resumes the suspended
	// activity via CompleteActivity.
	RabbitMqEventInvestigateCompletedExchange   string `mapstructure:"rabbit_mq_event_investigate_completed_exchange"`
	RabbitMqEventInvestigateCompletedQueue      string `mapstructure:"rabbit_mq_event_investigate_completed_queue"`
	RabbitMqEventInvestigateCompletedRoutingKey string `mapstructure:"rabbit_mq_event_investigate_completed_routing_key"`

	LlmServerUrl         string `mapstructure:"llm_server_url"`
	LlmServerToken       string `mapstructure:"llm_server_token"`
	LlmServerTokenHeader string `mapstructure:"llm_server_token_header"`

	NotificationServerUrl   string `mapstructure:"notification_service_url"`
	NotificationServerToken string `mapstructure:"notification_server_token"`
	// WorkflowServerToken is the X-ACTION-TOKEN every caller of this server
	// must send (except health, docs, approval links and webhooks, which carry
	// their own credential). The server refuses to start without it.
	WorkflowServerToken string `mapstructure:"workflow_server_token"`

	RunbookServerRelayCommandExecutionTimeoutSeconds int `mapstructure:"runbook_server_relay_command_execution_timeout_seconds"`
	RunbookServerRelayPodExecutionTimeoutSeconds     int `mapstructure:"runbook_server_relay_pod_execution_timeout_seconds"`

	RunbookServerLlmRetryAttempts         int `mapstructure:"runbook_server_llm_retry_attempts"`
	RunbookServerLlmInitialBackoffSeconds int `mapstructure:"runbook_server_llm_initial_backoff_seconds"`
	RunbookServerLlmMaxRetryDuration      time.Duration

	CacheProvider           string `mapstructure:"cache_provider"`
	CacheExpirationMinutes  int    `mapstructure:"cache_expiration_minutes"`
	CacheInMemorySizeMb     int    `mapstructure:"cache_inmemory_size_mb"`
	CacheInMemoryMaxEntries int    `mapstructure:"cache_inmemory_max_entries"`
	CacheRedisUserName      string `mapstructure:"redis_user_name"`
	CacheRedisUserPassword  string `mapstructure:"redis_user_password"`
	CacheRedisServerHost    string `mapstructure:"redis_server_host"`
	CacheRedisServerPort    int    `mapstructure:"redis_server_port"`

	LlmServerShellImage           string `mapstructure:"llm_server_tool_shell_image"`
	ScriptExecutorImage           string `mapstructure:"script_executor_image"`
	ScriptExecutorImagePullSecret string `mapstructure:"script_executor_image_pull_secret"`
	ScriptExecutorNodeImage       string `mapstructure:"script_executor_node_image"`
	ScriptExecutorPowerShellImage string `mapstructure:"script_executor_powershell_image"`

	ServerName string `mapstructure:"runbook_server_name"`

	TaskScriptExecutionModel              string `mapstructure:"runbook_server_task_scripting_mode"`
	RunbookServerEventSyncIntervalSeconds int    `mapstructure:"runbook_server_event_sync_interval_seconds"`
	RunbookServerTemporalQueue            string `mapstructure:"runbook_server_temporal_queue"`

	// How long an event-triggered start that failed transiently (database,
	// network, Temporal unavailable) is retried before it is dropped and counted.
	RunbookServerEventTriggerRetryWindowSeconds int `mapstructure:"runbook_server_event_trigger_retry_window_seconds"`

	// TemporalDeadlockDetectionTimeoutSeconds raises Temporal's per-workflow-task
	// deadlock detector threshold (SDK default 1s). Inline template rendering and
	// matrix expansion run on the workflow goroutine; large definitions can
	// legitimately exceed 1s. <= 0 keeps the SDK default.
	TemporalDeadlockDetectionTimeoutSeconds int `mapstructure:"runbook_server_temporal_deadlock_detection_timeout_seconds"`
	// TemporalStickyCacheSize caps how many workflow executions this process keeps
	// cached in memory between workflow tasks, across all of its workers. The SDK
	// default is 10,000, and each cached run holds its state: a burst of runs that
	// stay open (activities retrying against a dependency that is down) can hold
	// that memory until the cache evicts them. <= 0 keeps the SDK default.
	TemporalStickyCacheSize int `mapstructure:"runbook_server_temporal_sticky_cache_size"`
	// PprofAddress is where this process serves net/http/pprof. The default is
	// loopback-only: the application profiler reaches it from inside the pod's
	// network namespace, and nothing outside the pod can, so the heap (which
	// holds the secrets of runs in flight) is not readable across the cluster.
	// The API port cannot serve it: every route there takes the service token.
	// "off" disables it (an empty environment variable falls back to this
	// default, so it cannot).
	PprofAddress string `mapstructure:"runbook_server_pprof_address"`
	// MatrixMaxCombinations caps the cartesian product a single matrix task may
	// expand to before it is rejected. <= 0 disables the cap.
	MatrixMaxCombinations int `mapstructure:"runbook_server_matrix_max_combinations"`

	NudgebeeNamespace string `mapstructure:"nudgebee_namespace"`

	// TaskAllowedCIDRs is a comma-separated list of private CIDRs that network
	// tasks may reach despite the SSRF guard (on-prem installs). Empty = none.
	TaskAllowedCIDRs string `mapstructure:"runbook_server_task_allowed_cidrs"`

	OptimizationEnabled                           bool `mapstructure:"runbook_server_optimization_enabled"`
	OptimizationRecommendationPollIntervalSeconds int  `mapstructure:"runbook_server_optimization_poll_interval_seconds"`
	WebhookMaxBodySizeMB                          int  `mapstructure:"webhook_max_body_size_mb"`

	// How far back the first recommendation poll after startup looks, and how
	// long a failed optimization start is retried.
	OptimizationStartupLookbackSeconds int `mapstructure:"runbook_server_optimization_startup_lookback_seconds"`
	// BeeApprovalTimeoutMinutes is how long a Worker Bee's automation in ask
	// mode waits for a person to approve it; no answer by then stops the run.
	BeeApprovalTimeoutMinutes int `mapstructure:"runbook_server_bee_approval_timeout_minutes"`

	// Multi-source system template loading (see internal/templatesource).
	RunbookServerTemplateSyncEnabled           bool   `mapstructure:"runbook_server_template_sync_enabled"`
	RunbookServerTemplateSource                string `mapstructure:"runbook_server_template_source"`
	RunbookServerTemplateGitHubRepo            string `mapstructure:"runbook_server_template_github_repo"`
	RunbookServerTemplateGitHubRef             string `mapstructure:"runbook_server_template_github_ref"`
	RunbookServerTemplateGitHubToken           string `mapstructure:"runbook_server_template_github_token"`
	RunbookServerTemplateSourceURL             string `mapstructure:"runbook_server_template_source_url"`
	RunbookServerTemplateSyncCron              string `mapstructure:"runbook_server_template_sync_cron"`
	RunbookServerTemplateSyncDeactivateMissing bool   `mapstructure:"runbook_server_template_sync_deactivate_missing"`
}

func init() {
	viper.SetDefault("API_PORT", "8000")
	viper.SetDefault("TEMPORAL_GRPC_ENDPOINT", "localhost:7233")
	viper.SetDefault("RUN_INTEGRATION_TESTS", "false")
	viper.SetDefault("OTEL_TRACES_EXPORTER", "noop")
	// runbook/workflow tables (workflows, auto_pilot, users, cloud_accounts, …)
	// live in the shared app database, NOT Temporal's. Deployments override this
	// with APP_DATABASE_URL; the default points at the app DB, not temporal.
	viper.SetDefault("AUTO_PILOT_DATABASE_URL", "postgres://postgres:postgres@localhost:5432/nudgebee?sslmode=disable")
	viper.SetDefault("runbook_server_optimization_enabled", true)
	viper.SetDefault("runbook_server_optimization_poll_interval_seconds", 180)
	viper.SetDefault("runbook_server_optimization_startup_lookback_seconds", 3600)
	viper.SetDefault("webhook_max_body_size_mb", 5)
	viper.SetDefault("runbook_server_pprof_address", "127.0.0.1:6060")
	viper.SetDefault("runbook_server_bee_approval_timeout_minutes", 240)

	viper.SetDefault("nudgebee_encryption_key", "")
	viper.SetDefault("nudgebee_encryption_key_previous", "")
	viper.SetDefault("nudgebee_encryption_keys", "")
	viper.SetDefault("nudgebee_encryption_primary_key_id", "")

	viper.SetDefault("action_api_server_token_header", "X-ACTION-TOKEN")
	viper.SetDefault("llm_server_token_header", "X-ACTION-TOKEN")
	viper.SetDefault("llm_server_token", "")

	viper.SetDefault("env", "")
	viper.SetDefault("service_api_server_url", "http://services-server:8000")
	viper.SetDefault("service_api_server_cron_url", "")
	viper.SetDefault("service_api_server_timeout_seconds", "10")

	// viper requires default values or bind.. else Unmarshal skips fields with no default values
	viper.SetDefault("action_api_server_token", "")
	viper.SetDefault("base_url", "https://nudgebee.com")
	viper.SetDefault("approval_signing_key", "")

	viper.SetDefault("relay_server_endpoint", "http://localhost:52832")
	viper.SetDefault("relay_server_secret_key", "default")

	viper.SetDefault("otel_service_name", SERVICE_NAME)
	viper.SetDefault("otel_provider", "noop")

	viper.SetDefault("runbook_server_db_max_connection", 10)
	viper.SetDefault("runbook_server_db_min_connection", 1)
	viper.SetDefault("runbook_server_db_idle_minutes", 10)

	viper.SetDefault("otel_service_name", SERVICE_NAME)
	viper.SetDefault("otel_exporter", "noop")
	viper.SetDefault("otel_exporter_otlp_endpoint", "127.0.0.1:4317")
	viper.SetDefault("otel_grpc_timeout_seconds", 5)
	viper.SetDefault("otel_grpc_max_msg_size", 8*1024*1024)

	viper.SetDefault("server_heartbeat_frequency_second", 15)
	viper.SetDefault("server_heartbeat_timeout_second", 30)

	viper.SetDefault("CLOUD_COLLECTOR_SERVER_URL", "http://localhost:8000")
	viper.SetDefault("CLOUD_COLLECTOR_SERVER_TOKEN", "")

	viper.SetDefault("TICKET_SERVICE_URL", "http://localhost:9097")
	viper.SetDefault("LLM_SERVER_URL", "http://localhost:8000")

	viper.SetDefault("rabbit_mq_username", "user")
	viper.SetDefault("rabbit_mq_password", "password")
	viper.SetDefault("rabbit_mq_host", "localhost")
	viper.SetDefault("rabbit_mq_port", 5672)

	viper.SetDefault("rabbit_mq_runbook_event_exchange", "runbook_event_process")
	// Durable since #43339; the non-durable LegacyRunbookEventQueue it replaces
	// is retired at startup (see cmd/main.go).
	viper.SetDefault("rabbit_mq_runbook_event_queue", "runbook_event_process_durable")
	viper.SetDefault("rabbit_mq_runbook_event_routing_key", "troubleshooting")

	viper.SetDefault("rabbit_mq_troubleshoot_exchange", "llm_server_event_investigate")
	viper.SetDefault("rabbit_mq_troubleshoot_routing_key", "llm_server_event_investigate")

	viper.SetDefault("rabbit_mq_event_investigate_completed_exchange", "llm_server_event_investigate_completed")
	viper.SetDefault("rabbit_mq_event_investigate_completed_queue", "runbook_server_event_investigate_completed")
	viper.SetDefault("rabbit_mq_event_investigate_completed_routing_key", "llm_server_event_investigate_completed")

	viper.SetDefault("LLM_SERVER_TOOL_SHELL_IMAGE", "ghcr.io/nudgebee/nudgebee-debug:0.5.2")
	// SCRIPT_EXECUTOR_IMAGE is what the direct Kubernetes executor and the GitHub and
	// GitLab CLI steps run in, with the customer's tokens, so it must stay a first-party,
	// versioned image. Needs nudgebee-debug 0.5.0 or later (node, pwsh, entrypoint.sh).
	viper.SetDefault("SCRIPT_EXECUTOR_IMAGE", "ghcr.io/nudgebee/nudgebee-debug:0.5.2")
	viper.SetDefault("SCRIPT_EXECUTOR_IMAGE_PULL_SECRET", "")
	// SCRIPT_EXECUTOR_NODE_IMAGE / _POWERSHELL_IMAGE are only used by the agent
	// (relay) executor, which runs script pods in the customer's own cluster.
	viper.SetDefault("SCRIPT_EXECUTOR_NODE_IMAGE", "ghcr.io/nudgebee/nudgebee-debug:0.5.2")
	viper.SetDefault("SCRIPT_EXECUTOR_POWERSHELL_IMAGE", "ghcr.io/nudgebee/nudgebee-debug:0.5.2")

	viper.SetDefault("notification_service_url", "http://notifications:8080")
	viper.SetDefault("ml_service_url", DefaultMlServiceUrl)
	viper.SetDefault("notification_server_token", "")
	viper.SetDefault("workflow_server_token", "")

	viper.SetDefault("runbook_server_llm_retry_attempts", 180)
	viper.SetDefault("runbook_server_llm_initial_backoff_seconds", 5)
	viper.SetDefault("runbook_server_relay_command_execution_timeout_seconds", 120)
	viper.SetDefault("runbook_server_relay_pod_execution_timeout_seconds", 120)

	viper.SetDefault("cache_provider", "in_memory")
	viper.SetDefault("cache_expiration_minutes", 30)
	viper.SetDefault("cache_inmemory_size_mb", 20)
	viper.SetDefault("cache_inmemory_max_entries", 1000)

	viper.SetDefault("runbook_server_event_sync_interval_seconds", 30)
	viper.SetDefault("runbook_server_event_trigger_retry_window_seconds", 60)

	viper.SetDefault("runbook_server_task_scripting_mode", "agent")
	viper.SetDefault("runbook_server_temporal_queue", "runbook-tasks")
	viper.SetDefault("runbook_server_temporal_deadlock_detection_timeout_seconds", 5)
	viper.SetDefault("runbook_server_temporal_sticky_cache_size", 0)
	viper.SetDefault("runbook_server_matrix_max_combinations", 1000)

	// Template sync defaults preserve today's behavior: sync off, bundled source.
	viper.SetDefault("runbook_server_template_sync_enabled", false)
	viper.SetDefault("runbook_server_template_source", "bundled")
	viper.SetDefault("runbook_server_template_github_repo", "nudgebee/automation-templates")
	viper.SetDefault("runbook_server_template_github_ref", "main")
	viper.SetDefault("runbook_server_template_github_token", "")
	viper.SetDefault("runbook_server_template_source_url", "")
	viper.SetDefault("runbook_server_template_sync_cron", "*/30 * * * *")
	viper.SetDefault("runbook_server_template_sync_deactivate_missing", true)

	viper.SetConfigName("config")
	viper.SetConfigFile(".env")
	viper.SetConfigType("dotenv")
	viper.AddConfigPath(".")
	viper.AddConfigPath("./..")

	viper.AutomaticEnv()
	viper.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))

	viper.SetDefault("nudgebee_namespace", "nudgebee")
	viper.SetDefault("runbook_server_task_allowed_cidrs", "")

	err := viper.ReadInConfig()
	if err != nil {
		fmt.Println("Unable to read config file:", err)
	}

	if loadErr = load(); loadErr != nil {
		fmt.Println("Error loading config:", loadErr)
	}

	if data, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace"); err == nil {
		namespace := strings.TrimSpace(string(data))
		if namespace != "" {
			Config.NudgebeeNamespace = namespace
		}
	}
}

// loadErr holds an encryption-settings error from the config load in init, if
// any. main refuses to start on it: a bad key setting would otherwise silently
// mean "no keyring" or a missing previous key.
var loadErr error

// LoadError returns the error from loading config at startup, or nil.
func LoadError() error { return loadErr }

// load decodes viper's settings into Config and validates the encryption keys.
// Only the encryption settings are fatal: a decode error elsewhere is printed
// and startup continues, as before, so an install carrying an unrelated
// malformed value doesn't stop starting after an upgrade.
func load() error {
	if err := viper.Unmarshal(&Config); err != nil {
		fmt.Println("Error unmarshalling config:", err)
	}
	keys, err := parseEncryptionKeys(Config.NudgebeeEncryptionKeysJSON)
	if err != nil {
		return err
	}
	Config.NudgebeeEncryptionKeys = keys
	if prev := Config.NudgebeeEncryptionKeyPrevious; prev != "" {
		if !isAES256HexKey(prev) {
			return errors.New("nudgebee_encryption_key_previous must be 64 hex characters (a 32-byte key)")
		}
		if Config.NudgebeeEncryptionKey == "" {
			return errors.New("nudgebee_encryption_key_previous is set but nudgebee_encryption_key is not")
		}
	}
	return nil
}

// parseEncryptionKeys decodes NUDGEBEE_ENCRYPTION_KEYS, a JSON object of key
// id to hex key. Empty means no keyring.
func parseEncryptionKeys(raw string) (map[string]string, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var keys map[string]string
	if err := json.Unmarshal([]byte(raw), &keys); err != nil {
		// The error text never includes the value, so no key reaches the log.
		return nil, errors.New("nudgebee_encryption_keys must be a JSON object of key id to hex key")
	}
	return keys, nil
}

func isAES256HexKey(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32
}

const insecureRelaySecret = "default"

// LogSecurityWarnings emits warnings for insecure config defaults. Called once
// from main() at startup. Non-blocking — warnings only.
func LogSecurityWarnings() {
	if Config.RelayServerSecretKey == insecureRelaySecret {
		slog.Warn("config: SECURITY — relay_server_secret_key is set to the publicly known default value; " +
			"set RELAY_SERVER_SECRET_KEY to a strong random value before deploying.")
	}
}

// LegacyRunbookEventQueue is the non-durable queue the runbook event consumer
// used before #43339. RabbitMQ cannot make it durable in place, so the
// consumer moved to a new name and retires this one at startup. Remove the
// retirement (and this constant) once every install has run a release that
// carries it.
const LegacyRunbookEventQueue = "runbook_event_process"

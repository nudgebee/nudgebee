package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"

	"github.com/spf13/viper"
)

// compromisedEncryptionKeys lists NUDGEBEE_ENCRYPTION_KEY values that were
// previously published as samples in .env.example commits — they're now
// public secrets and must not be used. Add to this list when rotating
// out future leaked values; never remove entries.
var compromisedEncryptionKeys = []string{
	// Earlier .env.example default — ASCII "0" repeated 32 times.
	"3030303030303030303030303030303030303030303030303030303030303030",
}

var Config appConfig

const SERVICE_NAME = "services-server"

// Valid ServerRole values. See appConfig.ServerRole for what each one runs.
const (
	ServerRoleAll    = "all"
	ServerRoleAPI    = "api"
	ServerRoleWorker = "worker"
)

// RunsBackgroundJobs reports whether this process should start the RabbitMQ
// consumers and the long-running EE startup goroutines.
//
// Fails open: an unrecognised SERVER_ROLE runs background jobs. A typo that
// silently disabled every consumer would leave queues filling with nobody
// draining them and no error anywhere, which is far worse than a pod doing
// more work than intended.
func RunsBackgroundJobs() bool {
	return Config.ServerRole != ServerRoleAPI
}

type appConfig struct {
	NudgebeeLicense string `mapstructure:"nudgebee_license"`

	// ServerRole selects which halves of the process are active, so a single
	// image can be deployed twice: HTTP-serving pods and background-job pods.
	//
	//   all    (default) — HTTP server AND RabbitMQ consumers AND EE startup
	//                      goroutines. The historical, single-Deployment
	//                      behaviour; every single-replica, OSS and on-prem
	//                      install stays on this.
	//   api             — HTTP server only. common.MqConsume is inert (see
	//                      common/mq.go) and api.RunEEStartupHooks is skipped.
	//   worker          — HTTP server (for /health, pprof and the OTel metrics
	//                      endpoint) plus consumers and startup goroutines. Not
	//                      a member of the services-server Service.
	//
	// Handler-spawned background work (scan_orchestrator heartbeat evaluation,
	// application/profiler tickers, triage's rule-match batcher) is NOT gated
	// by this — it runs on whichever pod received the request, which for those
	// flows is always an API pod.
	ServerRole string `mapstructure:"server_role"`

	ServiceApiServerToken           string `mapstructure:"action_api_server_token"`
	ServiceApiServerTokenHeader     string `mapstructure:"action_api_server_token_header"`
	ServiceDBUrl                    string `mapstructure:"app_database_url"`
	ServiceDBMaxConnection          int    `mapstructure:"app_database_max_connection"`
	ServiceDBReadOnlyMaxConnection  int    `mapstructure:"app_database_readonly_max_connection"`
	ServiceDBMinConnection          int    `mapstructure:"app_database_min_connection"`
	ServiceDBIdleMinutes            int    `mapstructure:"app_database_idle_minutes"`
	ServiceDBConnMaxLifetimeMinutes int    `mapstructure:"app_database_conn_max_lifetime_minutes"`
	ServiceDBQueryTimeoutSeconds    int    `mapstructure:"app_database_query_timeout_seconds"`
	// ServiceDBQueryCancelOnDisconnect stops a table query when the caller that asked
	// for it goes away. Off by default; see sqlQueryParent in query/sql.go.
	ServiceDBQueryCancelOnDisconnect bool   `mapstructure:"app_database_query_cancel_on_disconnect"`
	ServiceEndpoint                  string `mapstructure:"service_api_server_url"`

	// QueryMaxResponseBytes caps the raw cell bytes one table-query RPC may read
	// before it is refused (#44642); see MaxResponseBytes in query/page_bounds.go.
	QueryMaxResponseBytes int `mapstructure:"query_max_response_bytes"`

	NudgebeeEncryptionKey string `mapstructure:"nudgebee_encryption_key"`
	// NudgebeeEncryptionKeyPrevious is an optional second key, 64 hex chars, used
	// only to decrypt. It lets a key rotation run without downtime: values written
	// under either key stay readable while they are re-encrypted under
	// NudgebeeEncryptionKey. Unset outside a rotation.
	NudgebeeEncryptionKeyPrevious string `mapstructure:"nudgebee_encryption_key_previous"`

	// Credential the server chart generates for the in-cluster agent it bundles
	// (agent.enabled). The same key/secret is handed to the agent itself, so
	// the server's only job is to create the matching account and agent rows.
	// Empty on every install that does not bundle the agent, which makes the
	// reconcile a no-op.
	// Admin address used to provision the first admin and their tenant at
	// install time, so a fresh deployment is complete before anyone signs in.
	// Optional: empty means skip, and setup falls back to first login.
	// Enterprise leaves it empty and the licence's own address is used.
	AdminEmail string `mapstructure:"admin_email"`

	LocalAgentAccessKey    string `mapstructure:"local_agent_access_key"`
	LocalAgentAccessSecret string `mapstructure:"local_agent_access_secret"`
	LocalAgentClusterName  string `mapstructure:"local_agent_cluster_name"`

	ClickhouseHost     string `mapstructure:"clickhouse_host"`
	ClickhouseUser     string `mapstructure:"clickhouse_user"`
	ClickhousePassword string `mapstructure:"clickhouse_password"`
	ClickhouseDatabase string `mapstructure:"clickhouse_database"`
	ClickhouseEnabled  bool   `mapstructure:"clickhouse_enabled"`

	// Pool bounds for the ClickHouse warehouse. Kept separate from the
	// app_database_* (Postgres) values because the two backends have different
	// server-side connection budgets.
	ClickhouseMaxConnection          int `mapstructure:"clickhouse_max_connection"`
	ClickhouseMinConnection          int `mapstructure:"clickhouse_min_connection"`
	ClickhouseIdleMinutes            int `mapstructure:"clickhouse_idle_minutes"`
	ClickhouseConnMaxLifetimeMinutes int `mapstructure:"clickhouse_conn_max_lifetime_minutes"`

	// Pool bounds for the relay-backed agent warehouse managers (ClickHouse,
	// BigQuery, Chronosphere).
	AgentWarehouseMaxConnection          int `mapstructure:"agent_warehouse_max_connection"`
	AgentWarehouseMinConnection          int `mapstructure:"agent_warehouse_min_connection"`
	AgentWarehouseIdleMinutes            int `mapstructure:"agent_warehouse_idle_minutes"`
	AgentWarehouseConnMaxLifetimeMinutes int `mapstructure:"agent_warehouse_conn_max_lifetime_minutes"`

	RabbitMqUsername string `mapstructure:"rabbit_mq_username"`
	RabbitMqPassword string `mapstructure:"rabbit_mq_password"`
	RabbitMqHost     string `mapstructure:"rabbit_mq_host"`
	RabbitMqPort     int    `mapstructure:"rabbit_mq_port"`
	// RabbitMqManagementPort is the broker's HTTP management API, read by the
	// diagnostics bundle for queue depths and alarms.
	RabbitMqManagementPort int `mapstructure:"rabbit_mq_management_port"`

	// Diagnostics bundle (Settings > Diagnostics).
	// DiagnosticsEnabled turns the feature on. Off by default: on a shared
	// multi-tenant deployment the bundle would export every tenant's logs, so
	// only self-hosted installs (the install chart sets it) enable it.
	DiagnosticsEnabled bool `mapstructure:"diagnostics_enabled"`
	// DiagnosticsMinAgentVersions is a per-agent-type minimum, e.g. "k8s=0.1.27,proxy=0.1.4".
	DiagnosticsMinAgentVersions string `mapstructure:"diagnostics_min_agent_versions"`
	// DiagnosticsSupportPublicKey is the age recipient the browser encrypts the
	// bundle to. Empty means the bundle downloads unencrypted, with a warning.
	DiagnosticsSupportPublicKey string `mapstructure:"diagnostics_support_public_key"`
	// DiagnosticsNamespace overrides the namespace read from the service account.
	DiagnosticsNamespace string `mapstructure:"diagnostics_namespace"`

	Env string `mapstructure:"env"`

	MlServiceUrl string `mapstructure:"ml_service_url"`

	RabbitMqNotificationsQueue    string `mapstructure:"rabbit_mq_notifications_queue"`
	RabbitMqNotificationsExchange string `mapstructure:"rabbit_mq_notifications_exchange"`
	RabbitMqUserOnboardQueue      string `mapstructure:"rabbit_mq_user_onboard_queue"`
	RabbitMqUserOnboardExchange   string `mapstructure:"rabbit_mq_user_onboard_exchange"`

	RabbitMqServicesExchange                     string `mapstructure:"rabbit_mq_services_exchange"`
	RabbitMqServicesCloudAccountOnboardingQueue  string `mapstructure:"rabbit_mq_services_cloudaccount_onboarding_queue"`
	RabbitMqServicesAnomalyProcessingQueue       string `mapstructure:"rabbit_mq_services_anomaly_processing_queue"`
	RabbitMqServicesAnomalyProcessingConcurrency int    `mapstructure:"rabbit_mq_services_anomaly_processing_concurrency"`
	BaseUrl                                      string `mapstructure:"base_url"`
	BrandingName                                 string `mapstructure:"branding_name"`

	// Same exchange/queue collector-server's ConsumeCloudAccountCostReportJobs
	// already consumes (cloud-collector/account/etl_usage_report.go) — the
	// daily cron publishes here instead of calling store_usage synchronously.
	// account.CreateAccount's first-sync-on-onboarding publishes here too
	// (#41116), rather than blocking on an HTTP call bound to the request's
	// own client timeout.
	RabbitMqCloudAccountCostReportExchange string `mapstructure:"rabbit_mq_cloud_account_cost_report_exchange"`
	RabbitMqCloudAccountCostReportQueue    string `mapstructure:"rabbit_mq_cloud_account_cost_report_queue"`

	RabbitMqTroubleshootExchange string `mapstructure:"rabbit_mq_troubleshoot_exchange"`
	RabbitMqTroubleshootQueue    string `mapstructure:"rabbit_mq_troubleshoot_queue"`
	// llm-server's task queue: work one llm-server replica does once
	// ({type, keys, sender}). Values must match llm-server's defaults for the
	// same keys.
	RabbitMqLlmServerTasksExchange string `mapstructure:"rabbit_mq_llm_server_tasks_exchange"`
	RabbitMqLlmServerTasksQueue    string `mapstructure:"rabbit_mq_llm_server_tasks_queue"`

	AuditPublishEnabled bool `mapstructure:"audit_publish_enabled"`

	AutoPilotUrl string `mapstructure:"auto_pilot_url"`

	RelayServerEndpoint  string `mapstructure:"relay_server_endpoint"`
	RelayServerSecretKey string `mapstructure:"relay_server_secret_key"`
	// RelayProxyAllowlistEnforced makes the user-facing cluster proxy
	// (/v1/relay/request) forward only the action_names the UI sends (#43748).
	// Off = refusals are logged but forwarded; a kill-switch, not a mode.
	RelayProxyAllowlistEnforced bool `mapstructure:"relay_proxy_allowlist_enforced"`
	// ForagerSealCredentials seals a forager-auth integration's credentials to
	// the account's forager key at save (#44486). Off (v1): they are stored
	// encrypted at rest like any secret and pushed over TLS, as Prometheus is.
	ForagerSealCredentials bool `mapstructure:"forager_seal_credentials"`
	// RelayMaxResponseBytes caps how much of one relay response is read. A response
	// is decoded into generic maps, which costs several times its size in memory, so
	// an oversized one is rejected instead of read. 0 or less disables the cap.
	RelayMaxResponseBytes int64 `mapstructure:"relay_max_response_bytes"`
	// ObservabilityProviderMaxResponseBytes caps how much of one observability provider response
	// (Elasticsearch, Loki, Prometheus, Datadog, ...) is read. Raw queries can ask
	// for far more than the regular screens do. 0 or less disables the cap.
	ObservabilityProviderMaxResponseBytes int64 `mapstructure:"observability_provider_max_response_bytes"`

	VulnMatcherServerEndpoint string `mapstructure:"vuln_matcher_server_endpoint"`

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

	// WebhookMaxBodyBytes caps inbound /api/webhooks/* request bodies to prevent
	// unbounded-payload OOM (see #26787). Override via WEBHOOK_MAX_BODY_BYTES.
	WebhookMaxBodyBytes int `mapstructure:"webhook_max_body_bytes"`

	GitCommitNudgebeeUser  string `mapstructure:"git_commit_nudgebee_user"`
	GitCommitNudgebeeEmail string `mapstructure:"git_commit_nudgebee_user_email"`

	AWS_TEMPLATE_URL       string `mapstructure:"aws_template_url"`
	NUDGEBEE_INSTANCE_ROLE string `mapstructure:"nudgebee_instance_role"`
	NUDGEBEE_URL           string `mapstructure:"nudgebee_url"`

	AwsOrgTemplateUrl string `mapstructure:"aws_org_template_url"`
	AwsOrgSnsTopicArn string `mapstructure:"aws_org_sns_topic_arn"`

	CloudCollectorAwsEventbridgeSqs string `mapstructure:"cloud_collector_aws_eventbridge_sqs"`
	AwsEventBridgeAddonTemplateURL  string `mapstructure:"aws_eventbridge_addon_template_url"`

	AzureARMTemplateURL string `mapstructure:"azure_arm_template_url"`

	CloudCollectorServerToken       string `mapstructure:"cloud_collector_server_token"`
	CloudCollectorServerUrl         string `mapstructure:"cloud_collector_server_url"`
	CloudCollectorServerTokenHeader string `mapstructure:"cloud_collector_server_token_header"`

	// K8s-collector (spend ingestion) + cost-server (allocation compute), used by
	// the OpenCost spend-sync cron. cost-server is the standalone nudgebee cost
	// engine (collector-server/cost-server) the cron HTTP-calls per cluster,
	// keyed by X-Scope-OrgID = cloud account id.
	K8sCollectorServerUrl string `mapstructure:"k8s_collector_server_url"`
	CostServerUrl         string `mapstructure:"cost_server_url"`

	LLMServerEndpoint    string `mapstructure:"llm_server_endpoint"`
	LLMServerToken       string `mapstructure:"llm_server_token"`
	LLMServerTokenHeader string `mapstructure:"llm_server_token_header"`

	// AI Gateway (llm-gateway): reuses the SAME env convention the app already uses to
	// reach the gateway (LLM_GATEWAY_URL / LLM_GATEWAY_ACTION_TOKEN), so ops configures one
	// gateway URL + token across services. Used to delegate LLM Gateway integration "Test
	// Connection" to the gateway (probe runs from its network); the token is sent as
	// X-ACTION-TOKEN and must match the gateway's gateway_action_token.
	LLMGatewayURL         string `mapstructure:"llm_gateway_url"`
	LLMGatewayActionToken string `mapstructure:"llm_gateway_action_token"`

	ServicesServerLLMRetryAttempts         int `mapstructure:"services_server_llm_retry_attempts"`
	ServicesServerLLMInitialBackoffSeconds int `mapstructure:"services_server_llm_initial_backoff_seconds"`

	WorkflowServerEndpoint string `mapstructure:"workflow_server_endpoint"`
	WorkflowServerToken    string `mapstructure:"workflow_server_token"`

	NotificationServiceUrl   string `mapstructure:"notification_service_url"`
	NotificationServiceToken string `mapstructure:"notification_server_token"`
	TicketServiceUrl         string `mapstructure:"ticket_service_url"`

	NBRetentionDaysCronEvents              int `mapstructure:"nb_retention_days_hasura_cron_events"`
	NBRetentionDaysCloudAccountUsageReport int `mapstructure:"nb_retention_days_cloud_account_usage_report"`

	NBRetentionDaysAgentConnectLogs int `mapstructure:"nb_retention_days_agent_connect_logs"`

	NBRetentionDaysEventsNormal   int `mapstructure:"nb_retention_days_events_normal"`
	NBRetentionDaysEventsCritical int `mapstructure:"nb_retention_days_events_critical"`

	NBRetentionDaysK8sResources int `mapstructure:"nb_retention_days_k8s_resources"`

	NBRetentionDaysRecommendationsArchive int `mapstructure:"nb_retention_days_recommendations_archive"`

	NBRetentionDaysAiCostReportDispatchLog int `mapstructure:"nb_retention_days_ai_cost_report_dispatch_log"`

	// event_incoming_webhooks keeps the raw body of every webhook delivery, one
	// row per event, for the integration Activity Log and replay. Nothing else
	// references it, and stuck-delivery recovery only looks back 30 minutes.
	NBRetentionDaysEventIncomingWebhooks int `mapstructure:"nb_retention_days_event_incoming_webhooks"`

	// Retention window for inactive/deleted cloud resources that have no active
	// references in spends, events, metrics, or application mappings.
	NBRetentionDaysInactiveCloudResources int `mapstructure:"nb_retention_days_inactive_cloud_resources"`

	// Retention window for telemetry metric points in cloud_resource_metrics.
	NBRetentionDaysCloudResourceMetrics int `mapstructure:"nb_retention_days_cloud_resource_metrics"`

	// Retention window for workload CPU/memory profile dumps in application_profile.
	NBRetentionDaysApplicationProfiles int `mapstructure:"nb_retention_days_application_profiles"`

	// Retention window for anomaly detection rows. Readers look back at most a month.
	NBRetentionDaysAnomalies int `mapstructure:"nb_retention_days_anomalies"`

	// Retention window for slo_report rows. The SLO views read the last 30 days.
	NBRetentionDaysSloReports int `mapstructure:"nb_retention_days_slo_reports"`

	// Oldest stuck webhook delivery the recovery cron will re-drive. Older ones
	// are marked skipped: replaying a stale alert re-runs analysis on today's data.
	StuckWebhookRecoveryMaxAgeMinutes int `mapstructure:"stuck_webhook_recovery_max_age_minutes"`

	// llm_retrieval_trace (formerly llm_rag_audit, still readable under that
	// name through a view) holds one row per knowledge-base or memory search,
	// with every candidate and the scores behind it. Written on every search by
	// rag-server, so it grows with question volume, not with data volume.
	NBRetentionDaysRagRetrievalTrace int `mapstructure:"nb_retention_days_rag_retrieval_trace"`

	// sent_notifications holds every attempt to send a notification: the
	// delivery history users read, and the rows threading and Teams buttons
	// act on.
	NBRetentionDaysSentNotifications int `mapstructure:"nb_retention_days_sent_notifications"`

	// NBRetentionDaysEventAnalysis ages out event_log_analysis by the recency of
	// the newest run for an event identity, not per row — see the
	// event_log_analysis cleanup job in services/nb. Defaults to the critical
	// event retention window so an event never outlives its own analysis.
	NBRetentionDaysEventAnalysis int `mapstructure:"nb_retention_days_event_analysis"`

	// KGSelfHostedScanFreshness is how many days a self-hosted VM may go
	// unscanned before the knowledge graph drops its node. vmpackage never
	// retires host rows, so the last scan time is the only sign a host is alive.
	KGSelfHostedScanFreshness int `mapstructure:"kg_selfhosted_scan_freshness"`

	// KGAzureCosmosCallersEnabled turns on the azure-cosmos-dataplane flow
	// source: Cosmos DB data-plane logs → CALLS edges from the app or VM that
	// made the requests. On by default; set false to switch it off. Read when
	// the source is created, so changing it needs a restart.
	// KGAzureCosmosCallersWindowHours is how far back each hourly query looks.
	KGAzureCosmosCallersEnabled     bool `mapstructure:"kg_azure_cosmos_callers_enabled"`
	KGAzureCosmosCallersWindowHours int  `mapstructure:"kg_azure_cosmos_callers_window_hours"`
	// KGAzureStorageCallersEnabled turns on the azure-storage-dataplane flow
	// source: Storage account request logs → CALLS edges (#43474). On by
	// default; read when the source is created.
	KGAzureStorageCallersEnabled bool `mapstructure:"kg_azure_storage_callers_enabled"`
	// KGAzureSQLCallersEnabled turns on the azure-sql-dataplane flow source:
	// Azure SQL auditing logs → CALLS edges (#43477). On by default; read when
	// the source is created. KGAzureSQLCallersWindowHours is how far back each
	// query looks (default 6: audit logs a row per statement). It wins over
	// kg_azure_dataplane_window_hours for SQL.
	KGAzureSQLCallersEnabled     bool `mapstructure:"kg_azure_sql_callers_enabled"`
	KGAzureSQLCallersWindowHours int  `mapstructure:"kg_azure_sql_callers_window_hours"`
	// KGAzureMySQLCallersEnabled turns on the azure-mysql-dataplane flow source:
	// MySQL flexible server audit logs → CALLS edges (#43478). On by default;
	// read when the source is created.
	KGAzureMySQLCallersEnabled bool `mapstructure:"kg_azure_mysql_callers_enabled"`
	// KGAzurePostgresCallersEnabled turns on the azure-postgres-dataplane flow
	// source: PostgreSQL flexible server connection logs → CALLS edges (#43479).
	// On by default. KGAzurePostgresCallersWindowHours is how far back each query
	// looks (default 6: a busy server logs a line per connection); it wins over
	// kg_azure_dataplane_window_hours for PostgreSQL.
	KGAzurePostgresCallersEnabled     bool `mapstructure:"kg_azure_postgres_callers_enabled"`
	KGAzurePostgresCallersWindowHours int  `mapstructure:"kg_azure_postgres_callers_window_hours"`

	// Shared by the Azure data-plane caller sources (#43473): how far back each
	// query looks (wins over the Cosmos key when set), the wall-clock budget per
	// build split across them, and the most resources they query per build.
	KGAzureDataplaneWindowHours          int `mapstructure:"kg_azure_dataplane_window_hours"`
	KGAzureDataplaneBudgetSeconds        int `mapstructure:"kg_azure_dataplane_budget_seconds"`
	KGAzureDataplaneMaxResourcesPerBuild int `mapstructure:"kg_azure_dataplane_max_resources_per_build"`

	KGEdgeStaleAfterDays           int `mapstructure:"kg_edge_stale_after_days"`
	NBRetentionDaysKGInactiveEdges int `mapstructure:"nb_retention_days_kg_inactive_edges"`
	// May be shorter than NBRetentionDaysKGInactiveEdges: an inactive edge can
	// briefly outlive the node it points at. Harmless because every read path
	// filters is_active = true, so a tombstoned edge is never traversed, and the
	// cleanup job refuses to delete a node that still has an *active* edge.
	NBRetentionDaysKGInactiveNodes int `mapstructure:"nb_retention_days_kg_inactive_nodes"`

	// LLM token-usage prompt/response cleanup (PII/storage retention). Two passes:
	// a frequent short-term pass that only cleans up "standard" successful calls, and a
	// daily catch-all that cleans up every successful call past the longer window.
	LLMTokenUsageCleanupShortTermHours    int     `mapstructure:"llm_token_usage_cleanup_short_term_hours"`
	LLMTokenUsageCleanupCatchAllDays      int     `mapstructure:"llm_token_usage_cleanup_catch_all_days"`
	LLMTokenUsageCleanupMaxLatencySeconds float64 `mapstructure:"llm_token_usage_cleanup_max_latency_seconds"`
	LLMTokenUsageCleanupMaxInputTokens    int     `mapstructure:"llm_token_usage_cleanup_max_input_tokens"`
	LLMTokenUsageCleanupMaxOutputTokens   int     `mapstructure:"llm_token_usage_cleanup_max_output_tokens"`

	KGBehavioralEdgeTypes string `mapstructure:"kg_behavioral_edge_types"` // comma-separated; empty falls back to DefaultBehavioralEdgeTypes

	NBAnomalyTrainingDays    int `mapstructure:"nb_anomaly_training_days"`
	NBAnomalyEvaluationHours int `mapstructure:"nb_anomaly_evaluation_hours"`
	// NBAnomalyHourlyBudget is how many anomaly checks one hourly run enqueues
	// in total. It is split fairly across tenants; a tenant with more work than
	// its share gets a window that moves each hour, so all of its apps are still
	// checked. Set it to what the consumers drain inside the deadline (pods x
	// concurrency x deadline / seconds per check). 0 (the default) means no
	// cap, so deploying this caps nothing until an environment sets it. A
	// manual trigger for one account is never capped.
	NBAnomalyHourlyBudget int `mapstructure:"nb_anomaly_hourly_budget"`
	// NBAnomalyWorkItemDeadlineMinutes is how long a queued anomaly check stays
	// worth running. Kept under the hourly run so one run's leftovers don't
	// overlap the next. A check consumed after it is skipped and logged as
	// expired; the broker's 1-hour TTL stays as the backstop. 0 means no deadline.
	NBAnomalyWorkItemDeadlineMinutes int `mapstructure:"nb_anomaly_work_item_deadline_minutes"`
	// When true, a Kubernetes anomaly is resolved only once its latest
	// anomalous detection is NBAnomalyCloseStableHours old and a later run
	// found it clean, so one that flaps hour to hour stays open instead of
	// resolving and reopening every hour. Default off: alerts then close at the
	// first clean run, as before.
	FeatureAnomalyStableCloseEnabled bool `mapstructure:"feature_anomaly_stable_close_enabled"`
	NBAnomalyCloseStableHours        int  `mapstructure:"nb_anomaly_close_stable_hours"`

	// FeatureConversationTargetVisibilityEnabled hides a Nubi conversation from
	// an account-scoped reader (not its owner) when it touched an account or
	// integration that reader cannot read (llm_conversation_targets). Tenant-wide
	// readers are unaffected. Default off: visibility is by home account only.
	FeatureConversationTargetVisibilityEnabled bool `mapstructure:"feature_conversation_target_visibility_enabled"`

	// CPU SLO breach forecasting (docs/cpu-throttling-forecast-spec.md). Providers is
	// the comma-separated list of metrics providers whose utilisation keys meet the
	// contract the forecast relies on (summed, honouring step, with pod_count); a
	// provider joins by fixing its keys, never by a branch in the forecast.
	NBForecastProviders            string  `mapstructure:"nb_forecast_providers"`
	NBForecastMinHours             int     `mapstructure:"nb_forecast_min_hours"`
	NBForecastMinRiseThrottlingPct float64 `mapstructure:"nb_forecast_min_rise_throttling_pct"`
	NBForecastMinRiseSaturationPct float64 `mapstructure:"nb_forecast_min_rise_saturation_pct"`
	NBForecastMaxETAHours          float64 `mapstructure:"nb_forecast_max_eta_hours"`
	NBForecastHighWithinHours      float64 `mapstructure:"nb_forecast_high_within_hours"`
	NBForecastRefireCooldownHours  int     `mapstructure:"nb_forecast_refire_cooldown_hours"`
	NBForecastFetchTimeoutSeconds  int     `mapstructure:"nb_forecast_fetch_timeout_seconds"`

	NBSpendAnomalyBaselineDays               int     `mapstructure:"nb_spend_anomaly_baseline_days"`
	NBSpendAnomalyZScoreThreshold            float64 `mapstructure:"nb_spend_anomaly_zscore_threshold"`
	NBSpendAnomalyMinAbsChange               float64 `mapstructure:"nb_spend_anomaly_min_abs_change"`
	NBSpendAnomalyMinPctChange               float64 `mapstructure:"nb_spend_anomaly_min_pct_change"`
	NBSpendAnomalyMinBaselineSpend           float64 `mapstructure:"nb_spend_anomaly_min_baseline_spend"`
	NBSpendAnomalyCooldownDays               int     `mapstructure:"nb_spend_anomaly_cooldown_days"`
	NBSpendAnomalyResolutionStddevMultiplier float64 `mapstructure:"nb_spend_anomaly_resolution_stddev_multiplier"`
	NBSpendAnomalyResolutionConsecutiveDays  int     `mapstructure:"nb_spend_anomaly_resolution_consecutive_days"`

	CacheProvider           string `mapstructure:"cache_provider"`
	CacheExpirationMinutes  int    `mapstructure:"cache_expiration_minutes"`
	CacheInMemorySizeMb     int    `mapstructure:"cache_inmemory_size_mb"`
	CacheInMemoryMaxEntries int    `mapstructure:"cache_inmemory_max_entries"`
	CacheRedisUserName      string `mapstructure:"redis_user_name"`
	CacheRedisUserPassword  string `mapstructure:"redis_user_password"`
	CacheRedisServerHost    string `mapstructure:"redis_server_host"`
	CacheRedisServerPort    int    `mapstructure:"redis_server_port"`

	ServerName string `mapstructure:"services_server_name"`

	// When true, events that describe a moment rather than a recoverable condition
	// (configuration_change) are stored already CLOSED at ingestion — no closer
	// will ever reach them otherwise (issue #36597). Default on: the current
	// always-open behavior is the bug.
	FeatureEventPointInTimeCloseEnabled bool `mapstructure:"feature_event_point_in_time_close_enabled"`

	// When true, each re-detection of a still-firing alert that a scheduled job
	// raises (Kubernetes and spend anomalies, SLO breaches) re-runs matching
	// event-trigger workflows, as often as the job runs (hourly for anomalies
	// and SLOs). Default off: a webhook alert's repeat delivery never re-runs
	// them, and these jobs never did either until #40181 fixed the event id
	// their re-fire message carried.
	FeatureScheduledAlertWorkflowRefireEnabled bool `mapstructure:"feature_scheduled_alert_workflow_refire_enabled"`

	// When true, a Kubernetes anomaly that fires again after it had cleared is
	// announced in the next anomaly digest, labelled "returned" (issue #40007).
	// The producer reads the stored status before its upsert to tell a return
	// from the hourly re-detection of an open anomaly, which stays silent.
	// Default off.
	FeatureAnomalyReturnedDigestEnabled bool `mapstructure:"feature_anomaly_returned_digest_enabled"`

	// When true, an SLO that recovers is published to notifications-server as a
	// RESOLVED item of the SLO digest, which lists it under "Resolved" (issue
	// #40006). Default off: turn it on only once notifications-server runs a
	// build that knows resolved digest items — an older one shows the item as
	// one more breaching SLO. That build lists the item when its
	// DIGEST_RESOLVED_ENABLED is on, and drops it when off.
	FeatureSLOResolvedDigestEnabled bool `mapstructure:"feature_slo_resolved_digest_enabled"`

	// When true, the provider status check (observability.RefreshProviderStatus)
	// notifies the tenant's channels when a default logs / metrics / traces
	// integration stays unreachable across two checks, and again when it
	// recovers. Default off: turn it on only once notifications-server runs a
	// build that knows the integration_health message type — an older one logs
	// it as an unknown type and delivers nothing.
	FeatureProviderHealthAlertsEnabled bool `mapstructure:"feature_provider_health_alerts_enabled"`

	// Triage scoring: when true, ComputeScore uses the LLM-verdict-per-class + deterministic
	// policy path instead of the legacy severity*env formula. Default off (legacy formula).
	FeatureLLMTriageScoringEnabled bool `mapstructure:"feature_llm_triage_scoring_enabled"`
	// When true (and scoring enabled), compute the new score in SHADOW: record it in
	// score_factors for comparison but keep the legacy score/priority authoritative.
	FeatureLLMTriageScoringShadow bool `mapstructure:"feature_llm_triage_scoring_shadow"`
	// When true, a served signal-class verdict minted under an older classificationPromptVersion is
	// lazily re-minted on serve (the stale verdict keeps serving until replaced; pinned classes are
	// never re-minted). Default off — enable per-tenant once a mint budget is in place.
	FeatureLLMTriageRemintEnabled bool `mapstructure:"feature_llm_triage_remint_enabled"`
	// When true, AI-scored alerts are calibrated against the inflation measured in #44723: global
	// Service Tier scoring rules don't add on top of the class verdict, and an escalating repeat
	// is scored as noise once the alert was already chronic before today (+6 at most outside prod).
	// On by default; set false to restore the previous scoring.
	FeatureTriageScoringCalibrationEnabled bool `mapstructure:"feature_triage_scoring_calibration_enabled"`

	// When true, the knowledge graph reads cloud topology (ENIs, Route 53 zones and
	// records, load-balancer target groups, GCP LB components) from the
	// cloud_resourses table, falling back to the cloud CLI only when the table
	// cannot answer. Default on; turn it off to force CLI-always as a kill switch.
	FeatureKGCloudTopologyFromDB bool `mapstructure:"feature_kg_cloud_topology_from_db"`

	// When true, the knowledge graph reads load-balancer target membership from the
	// target groups already stored on the load balancer's cloud_resourses row,
	// instead of running `aws elbv2 describe-target-health` once per target group
	// per build. Default on; turn it off to force the live calls back.
	//
	// Separate from FeatureKGCloudTopologyFromDB so reverting this cannot also
	// revert the ENI, Route 53 and load-balancer-tag paths that flag governs.
	FeatureKGLBTargetsFromRows bool `mapstructure:"feature_kg_lb_targets_from_rows"`

	// When true, the knowledge graph reads each CloudFormation stack's
	// managed-resource list from the stack's own cloud_resourses row, falling back
	// to `aws cloudformation list-stack-resources` only when the key is absent.
	// Default on; turn it off to force CLI-always as a kill switch.
	//
	// Separate from FeatureKGCloudTopologyFromDB on purpose: a kill switch is only
	// worth having if it reverts exactly the thing that broke, and folding these
	// together would mean a CloudFormation bug also reverts the ENI, Route 53 and
	// load-balancer paths.
	FeatureKGCFNStackResourcesFromDB bool `mapstructure:"feature_kg_cfn_stack_resources_from_db"`

	// ESMetricsZeroMatchSampleEnabled makes an Elasticsearch metrics query that matches
	// no documents also return a few real documents from the index, so the agent can
	// see the actual field paths. Costs at most two extra bounded searches per miss.
	ESMetricsZeroMatchSampleEnabled bool `mapstructure:"es_metrics_zero_match_sample_enabled"`

	// Webhook execution mode - true for async (default), false for sync (useful for tests)
	WebhookAsyncExecution bool `mapstructure:"webhook_async_execution"`

	LlmServerShellImage string `mapstructure:"llm_server_tool_shell_image"`

	ServicesServerRelayCommandExecutionTimeoutSeconds int `mapstructure:"services_server_relay_command_execution_timeout_seconds"`

	RabbitMqRunbookEventExchange   string `mapstructure:"rabbit_mq_runbook_event_exchange"`
	RabbitMqRunbookEventQueue      string `mapstructure:"rabbit_mq_runbook_event_queue"`
	RabbitMqRunbookEventRoutingKey string `mapstructure:"rabbit_mq_runbook_event_routing_key"`

	// GitHub App configuration for authentication
	GithubAppId         string `mapstructure:"github_app_id"`
	GithubPrivateKey    string `mapstructure:"github_private_key"`
	GithubWebhookSecret string `mapstructure:"github_webhook_secret"`

	// Knowledge Graph queue configuration
	RabbitMqKGUpdateExchange         string `mapstructure:"rabbit_mq_kg_update_exchange"`
	RabbitMqKGUpdateQueue            string `mapstructure:"rabbit_mq_kg_update_queue"`
	RabbitMqKGUpdateConcurrency      int    `mapstructure:"rabbit_mq_kg_update_concurrency"`
	KGUpdateDeduplicationMinutes     int    `mapstructure:"kg_update_deduplication_minutes"`
	KGUpdateProcessingTimeoutMinutes int    `mapstructure:"kg_update_processing_timeout_minutes"`
	// Inventory change detector (knowledge_graph/changedetect), run by the
	// kg_detect_inventory_changes cron.
	KGInventoryChangeDetectionEnabled bool `mapstructure:"kg_inventory_change_detection_enabled"`
	KGInventoryChangeCandidateCap     int  `mapstructure:"kg_inventory_change_candidate_cap"`
	KGInventoryChangeCreatesEnabled   bool `mapstructure:"kg_inventory_change_creates_enabled"`
	KGResourcePatchEnabled            bool `mapstructure:"kg_resource_patch_enabled"`
	// Size fuse for one knowledge-graph build (knowledge_graph/core/build_size_guard.go).
	// A build whose graph grows past either cap is aborted before it saves, so one
	// oversized tenant fails on its own instead of OOMKilling the pod (#40937).
	KGBuildMaxNodes int `mapstructure:"kg_build_max_nodes"`
	KGBuildMaxEdges int `mapstructure:"kg_build_max_edges"`
	// Most nodes one kg_get_complete_graph answer may hold
	// (knowledge_graph/core/read_size_limit.go). A larger answer is refused
	// with 400 (code kg_node_limit_exceeded) instead of being built in memory (#44642).
	KGReadMaxNodes int `mapstructure:"kg_read_max_nodes"`

	// Event post-process queue configuration
	RabbitMqEventPostProcessExchange    string `mapstructure:"rabbit_mq_event_post_process_exchange"`
	RabbitMqEventPostProcessQueue       string `mapstructure:"rabbit_mq_event_post_process_queue"`
	RabbitMqEventPostProcessConcurrency int    `mapstructure:"rabbit_mq_event_post_process_concurrency"`

	// Event enrichment queue configuration.
	//
	// When FeatureEventAsyncEnrichmentEnabled is true, InvestigateEvent commits the event
	// row and returns immediately, and the playbook (evidence collection) runs on this
	// queue instead of inside the caller's HTTP request. Measured on an anonymized production tenant: a single
	// trigger_investigation call carrying 408 events held cloud-collector's only MQ worker
	// for 4h24m, which is how a 10-minute cron builds a 3,000-job backlog overnight.
	//
	// Default on: the inline path is the bug, and it affects every install rather
	// than only the ones we operate. Kept as a flag so a single environment can
	// fall back without a release — set it false and restart, and anything already
	// queued still drains, because the consumer registers regardless.
	FeatureEventAsyncEnrichmentEnabled bool   `mapstructure:"feature_event_async_enrichment_enabled"`
	RabbitMqEventEnrichExchange        string `mapstructure:"rabbit_mq_event_enrich_exchange"`
	RabbitMqEventEnrichQueue           string `mapstructure:"rabbit_mq_event_enrich_queue"`
	RabbitMqEventEnrichConcurrency     int    `mapstructure:"rabbit_mq_event_enrich_concurrency"`
	RabbitMqEventEnrichMaxAttempts     int    `mapstructure:"rabbit_mq_event_enrich_max_attempts"`
	// MqShardingRaw is MQ_SHARDING: JSON that splits a queue by tenant. Parsed
	// into MqSharding at startup; an invalid value stops the pod.
	MqShardingRaw string `mapstructure:"mq_sharding"`
	// MqSharding is the parsed MqShardingRaw, keyed by logical queue name. Empty
	// means no queue is sharded.
	MqSharding map[string]MqShardSpec `mapstructure:"-"`
	// EventEnrichBudgetSeconds bounds one event's playbook run. It must stay well under the
	// broker's consumer_timeout (3600s on our installs): a message that outlives that gets
	// its channel force-closed and is redelivered, which would loop forever.
	EventEnrichBudgetSeconds int `mapstructure:"event_enrich_budget_seconds"`

	// VM discovery/vulnerability scan queue configuration
	RabbitMqVMScanExchange    string `mapstructure:"rabbit_mq_vm_scan_exchange"`
	RabbitMqVMScanQueue       string `mapstructure:"rabbit_mq_vm_scan_queue"`
	RabbitMqVMScanConcurrency int    `mapstructure:"rabbit_mq_vm_scan_concurrency"`

	// Webhook async processing queue configuration
	RabbitMqWebhookProcessExchange    string `mapstructure:"rabbit_mq_webhook_process_exchange"`
	RabbitMqWebhookProcessQueue       string `mapstructure:"rabbit_mq_webhook_process_queue"`
	RabbitMqWebhookProcessConcurrency int    `mapstructure:"rabbit_mq_webhook_process_concurrency"`

	// Agent first-connect queue: the initial recommendation scans and the
	// server-side OpenCost sync a K8s agent's first connect kicks off. Queued so
	// the work runs on the worker deployment and survives a pod restart instead
	// of running in a goroutine on whichever API pod took the /v1/audit call.
	// Turn the feature off to fall back to that in-process path without a release.
	FeatureAgentConnectQueueEnabled bool `mapstructure:"feature_agent_connect_queue_enabled"`
	RabbitMqAgentConnectConcurrency int  `mapstructure:"rabbit_mq_agent_connect_concurrency"`

	// Scanner heartbeat queue: the missed scans an agent heartbeat finds. Queued
	// so they run on the worker deployment instead of in a goroutine on whichever
	// API pod took the heartbeat. Turn the feature off to fall back to that
	// in-process path without a release.
	FeatureScannerHeartbeatQueueEnabled bool `mapstructure:"feature_scanner_heartbeat_queue_enabled"`
	RabbitMqScannerHeartbeatConcurrency int  `mapstructure:"rabbit_mq_scanner_heartbeat_concurrency"`

	// Manual image scan queue: the images a "Scan image" click asks for, one
	// message each. Queued so the scans run on the worker deployment instead of
	// in a goroutine on whichever API pod took the click. Turn the feature off to
	// fall back to that in-process path without a release.
	FeatureImageScanQueueEnabled bool `mapstructure:"feature_image_scan_queue_enabled"`
	RabbitMqImageScanConcurrency int  `mapstructure:"rabbit_mq_image_scan_concurrency"`

	// LLM investigation-completed callback consumer. llm-server publishes a
	// completion envelope here when an event investigation reaches a terminal
	// state; this consumer runs the downstream event processors that were
	// deferred at creation time. Exchange + routing key MUST match
	// llm-server's publisher; the queue name MUST differ from runbook-server's
	// so both services receive their own copy off the (direct) exchange.
	RabbitMqEventInvestigateCompletedExchange    string `mapstructure:"rabbit_mq_event_investigate_completed_exchange"`
	RabbitMqEventInvestigateCompletedQueue       string `mapstructure:"rabbit_mq_event_investigate_completed_queue"`
	RabbitMqEventInvestigateCompletedRoutingKey  string `mapstructure:"rabbit_mq_event_investigate_completed_routing_key"`
	RabbitMqEventInvestigateCompletedConcurrency int    `mapstructure:"rabbit_mq_event_investigate_completed_concurrency"`
}

// postInitHooks are callbacks fired after Config has been unmarshalled.
// EE packages register here to populate their own config structs (see
// ee/config) without OSS code having to know about EE-only fields.
var postInitHooks []func()

// RegisterPostInit registers a callback to be invoked after Config is
// populated. Callbacks run in registration order.
func RegisterPostInit(fn func()) {
	postInitHooks = append(postInitHooks, fn)
}

// initialize based on environment variables using viper
func init() {
	viper.SetConfigName("config")
	viper.SetConfigFile(".env")
	viper.SetConfigType("dotenv")
	viper.AddConfigPath(".")

	viper.SetDefault("server_role", ServerRoleAll)

	viper.SetDefault("action_api_server_token_header", "X-ACTION-TOKEN")

	viper.SetDefault("clickhouse_host", "http://localhost:8123")
	viper.SetDefault("clickhouse_user", "default")
	viper.SetDefault("clickhouse_database", "nudgebee")
	viper.SetDefault("clickhouse_password", "default")
	viper.SetDefault("clickhouse_enabled", false)
	viper.SetDefault("clickhouse_max_connection", "20")
	viper.SetDefault("clickhouse_min_connection", "2")
	viper.SetDefault("clickhouse_idle_minutes", "5")
	viper.SetDefault("clickhouse_conn_max_lifetime_minutes", "5")

	viper.SetDefault("agent_warehouse_max_connection", "20")
	viper.SetDefault("agent_warehouse_min_connection", "2")
	viper.SetDefault("agent_warehouse_idle_minutes", "5")
	viper.SetDefault("agent_warehouse_conn_max_lifetime_minutes", "5")

	viper.SetDefault("rabbit_mq_username", "user")
	viper.SetDefault("rabbit_mq_password", "")
	viper.SetDefault("rabbit_mq_host", "localhost")
	viper.SetDefault("rabbit_mq_port", 5672)
	viper.SetDefault("rabbit_mq_management_port", 15672)

	viper.SetDefault("diagnostics_enabled", false)
	viper.SetDefault("diagnostics_min_agent_versions", "")
	viper.SetDefault("diagnostics_support_public_key", "")
	viper.SetDefault("diagnostics_namespace", "")

	// Disabled by default: no consumer is bound to the nb_audits exchange yet,
	// so publishing produces unroutable-dropped messages and trips the
	// rabbitmq_channel_messages_unroutable_dropped_total alert. Flip to true
	// once a consumer exists.
	viper.SetDefault("audit_publish_enabled", false)
	viper.SetDefault("relay_proxy_allowlist_enforced", true)

	viper.SetDefault("ml_service_url", "http://localhost:9000")

	viper.SetDefault("env", "")
	viper.SetDefault("service_api_server_url", "http://services-server:8000")

	// Bundled in-cluster agent. Empty key/secret means the install does not
	// bundle an agent and the reconcile stays inert.
	viper.SetDefault("admin_email", "")
	viper.SetDefault("local_agent_access_key", "")
	viper.SetDefault("local_agent_access_secret", "")
	viper.SetDefault("local_agent_cluster_name", "nb-control-plane-k8s")

	// viper requires default values or bind.. else Unmarshal skips fields with no default values
	viper.SetDefault("action_api_server_token", "")
	viper.SetDefault("app_database_url", "")
	viper.SetDefault("nudgebee_license", "")
	viper.SetDefault("app_database_max_connection", "20")
	viper.SetDefault("app_database_readonly_max_connection", "10")
	viper.SetDefault("app_database_min_connection", "5")
	viper.SetDefault("app_database_idle_minutes", "5")
	viper.SetDefault("app_database_conn_max_lifetime_minutes", "15")
	viper.SetDefault("app_database_query_timeout_seconds", "120")
	viper.SetDefault("app_database_query_cancel_on_disconnect", "false")
	// Keep in step with DefaultMaxResponseBytes in query/page_bounds.go.
	viper.SetDefault("query_max_response_bytes", 50*1024*1024)
	viper.SetDefault("nudgebee_encryption_key", "")
	viper.SetDefault("nudgebee_encryption_key_previous", "")

	viper.SetDefault("rabbit_mq_notifications_queue", "notifications")
	viper.SetDefault("rabbit_mq_notifications_exchange", "notifications_exchange")

	viper.SetDefault("rabbit_mq_troubleshoot_exchange", "llm_server_event_investigate")
	viper.SetDefault("rabbit_mq_troubleshoot_queue", "llm_server_event_investigate")
	viper.SetDefault("rabbit_mq_llm_server_tasks_exchange", "llm_server_tasks")
	viper.SetDefault("rabbit_mq_llm_server_tasks_queue", "llm_server_tasks")

	viper.SetDefault("rabbit_mq_user_onboard_queue", "notifications")
	viper.SetDefault("rabbit_mq_user_onboard_exchange", "notifications_exchange")

	viper.SetDefault("rabbit_mq_services_exchange", "services_exchange")
	viper.SetDefault("rabbit_mq_services_cloudaccount_onboarding_queue", "cloudaccount_onboarding")
	viper.SetDefault("rabbit_mq_services_anomaly_processing_queue", "anomaly_processing")
	viper.SetDefault("rabbit_mq_services_anomaly_processing_concurrency", "1")

	// Must match collector-server's own defaults for the same two keys
	// (cloud-collector/config/config.go) — same physical queue, two services.
	viper.SetDefault("rabbit_mq_cloud_account_cost_report_exchange", "cloud_account_cost_report_exchange")
	viper.SetDefault("rabbit_mq_cloud_account_cost_report_queue", "cloud_account_cost_report")
	viper.SetDefault("base_url", "http://nudgebee")
	viper.SetDefault("branding_name", "Nudgebee")

	viper.SetDefault("auto_pilot_url", "http://auto-pilot-server:9988")

	viper.SetDefault("relay_server_endpoint", "http://localhost:52832")
	viper.SetDefault("forager_seal_credentials", false)
	viper.SetDefault("relay_server_secret_key", "")
	viper.SetDefault("relay_max_response_bytes", 64<<20)
	viper.SetDefault("observability_provider_max_response_bytes", 64<<20)

	viper.SetDefault("vuln_matcher_server_endpoint", "http://vulnerability-server:8080")

	viper.SetDefault("git_commit_nudgebee_user", "Nudgebee Bot")
	viper.SetDefault("git_commit_nudgebee_user_email", "")
	viper.SetDefault("aws_template_url", "")
	viper.SetDefault("aws_org_template_url", "")
	viper.SetDefault("aws_org_sns_topic_arn", "")
	viper.SetDefault("nudgebee_instance_role", "")
	viper.SetDefault("nudgebee_url", "http://localhost:3000")
	viper.SetDefault("cloud_collector_aws_eventbridge_sqs", "")
	viper.SetDefault("aws_eventbridge_addon_template_url", "")

	viper.SetDefault("azure_arm_template_url", "")

	viper.SetDefault("cloud_collector_server_url", "http://cloud-collector-servert:8000")
	viper.SetDefault("cloud_collector_server_token", "")
	viper.SetDefault("cloud_collector_server_token_header", "X-ACTION-TOKEN")

	viper.SetDefault("k8s_collector_server_url", "http://k8s-collector:80")
	viper.SetDefault("cost_server_url", "http://cost-server:9003")

	viper.SetDefault("llm_server_endpoint", "http://llm-server:8000")
	viper.SetDefault("llm_server_token", "")
	viper.SetDefault("llm_server_token_header", "X-ACTION-TOKEN")
	viper.SetDefault("llm_gateway_url", "http://llm-gateway:8000")
	viper.SetDefault("llm_gateway_action_token", "")
	viper.SetDefault("services_server_llm_retry_attempts", 180)
	viper.SetDefault("services_server_llm_initial_backoff_seconds", 5)

	viper.SetDefault("workflow_server_endpoint", "http://workflow-server:8000")
	viper.SetDefault("workflow_server_token", "")

	viper.SetDefault("notification_service_url", "http://notifications:8080")
	viper.SetDefault("notification_server_token", "")
	viper.SetDefault("ticket_service_url", "http://ticket-server:8080")

	viper.SetDefault("otel_service_name", SERVICE_NAME)
	viper.SetDefault("otel_exporter", "noop")
	viper.SetDefault("otel_exporter_otlp_endpoint", "127.0.0.1:4317")
	viper.SetDefault("otel_grpc_timeout_seconds", 5)
	viper.SetDefault("otel_grpc_max_msg_size", 8*1024*1024)

	viper.SetDefault("webhook_max_body_bytes", 5*1024*1024) // 5 MiB

	viper.SetDefault("nb_retention_days_hasura_cron_events", 1)
	viper.SetDefault("nb_retention_days_agent_connect_logs", 30)
	viper.SetDefault("nb_retention_days_events_normal", 30)
	viper.SetDefault("nb_retention_days_events_critical", 90)
	viper.SetDefault("nb_retention_days_cloud_account_usage_report", 90)
	viper.SetDefault("nb_retention_days_k8s_resources", 30)
	viper.SetDefault("nb_retention_days_recommendations_archive", 30)
	viper.SetDefault("nb_retention_days_ai_cost_report_dispatch_log", 7)
	viper.SetDefault("nb_retention_days_event_incoming_webhooks", 14)
	viper.SetDefault("nb_retention_days_inactive_cloud_resources", 30)
	viper.SetDefault("nb_retention_days_cloud_resource_metrics", 60)
	viper.SetDefault("nb_retention_days_application_profiles", 30)
	viper.SetDefault("nb_retention_days_anomalies", 90)
	viper.SetDefault("nb_retention_days_slo_reports", 90)
	viper.SetDefault("stuck_webhook_recovery_max_age_minutes", 60)
	viper.SetDefault("nb_retention_days_rag_retrieval_trace", 30)
	viper.SetDefault("nb_retention_days_sent_notifications", 7)
	viper.SetDefault("nb_retention_days_event_analysis", 90)
	viper.SetDefault("kg_edge_stale_after_days", 7)
	viper.SetDefault("kg_azure_cosmos_callers_enabled", true)
	viper.SetDefault("kg_azure_cosmos_callers_window_hours", 24)
	viper.SetDefault("kg_azure_storage_callers_enabled", true)
	viper.SetDefault("kg_azure_sql_callers_enabled", true)
	viper.SetDefault("kg_azure_sql_callers_window_hours", 6)
	viper.SetDefault("kg_azure_mysql_callers_enabled", true)
	viper.SetDefault("kg_azure_postgres_callers_enabled", true)
	viper.SetDefault("kg_azure_postgres_callers_window_hours", 6)
	viper.SetDefault("kg_azure_dataplane_window_hours", 0)
	viper.SetDefault("kg_azure_dataplane_budget_seconds", 300)
	viper.SetDefault("kg_azure_dataplane_max_resources_per_build", 200)
	viper.SetDefault("kg_selfhosted_scan_freshness", 7)
	viper.SetDefault("nb_retention_days_kg_inactive_edges", 14)
	viper.SetDefault("nb_retention_days_kg_inactive_nodes", 7)
	viper.SetDefault("llm_token_usage_cleanup_short_term_hours", 3)
	viper.SetDefault("llm_token_usage_cleanup_catch_all_days", 7)
	viper.SetDefault("llm_token_usage_cleanup_max_latency_seconds", 20.0)
	viper.SetDefault("llm_token_usage_cleanup_max_input_tokens", 50000)
	viper.SetDefault("llm_token_usage_cleanup_max_output_tokens", 500)
	viper.SetDefault("kg_behavioral_edge_types", "") // empty → use DefaultBehavioralEdgeTypes

	viper.SetDefault("cache_provider", "in_memory")
	viper.SetDefault("cache_expiration_minutes", 30)
	viper.SetDefault("cache_inmemory_size_mb", 20)
	viper.SetDefault("cache_inmemory_max_entries", 1000)

	viper.SetDefault("redis_user_name", "")
	viper.SetDefault("redis_user_password", "")
	viper.SetDefault("redis_server_host", "localhost")
	viper.SetDefault("redis_server_port", 6379)

	viper.SetDefault("nb_anomaly_training_days", 7)
	viper.SetDefault("nb_anomaly_evaluation_hours", 1)
	viper.SetDefault("nb_anomaly_hourly_budget", 0)
	viper.SetDefault("nb_anomaly_work_item_deadline_minutes", 55)
	viper.SetDefault("feature_anomaly_stable_close_enabled", false)
	viper.SetDefault("nb_anomaly_close_stable_hours", 3)
	viper.SetDefault("feature_conversation_target_visibility_enabled", false)
	viper.SetDefault("nb_forecast_providers", "prometheus")
	viper.SetDefault("nb_forecast_min_hours", 48)
	viper.SetDefault("nb_forecast_min_rise_throttling_pct", 5)
	viper.SetDefault("nb_forecast_min_rise_saturation_pct", 10)
	viper.SetDefault("nb_forecast_max_eta_hours", 0)
	viper.SetDefault("nb_forecast_high_within_hours", 48)
	viper.SetDefault("nb_forecast_refire_cooldown_hours", 24)
	viper.SetDefault("nb_forecast_fetch_timeout_seconds", 60)

	viper.SetDefault("feature_event_point_in_time_close_enabled", true)
	viper.SetDefault("feature_scheduled_alert_workflow_refire_enabled", false)
	// Off by default, but declared: Unmarshal skips a key with no default, so
	// without this line the environment variable could never turn it on.
	viper.SetDefault("feature_anomaly_returned_digest_enabled", false)
	viper.SetDefault("feature_slo_resolved_digest_enabled", false)
	viper.SetDefault("feature_provider_health_alerts_enabled", false)
	viper.SetDefault("feature_kg_cloud_topology_from_db", true)
	viper.SetDefault("feature_kg_lb_targets_from_rows", true)
	viper.SetDefault("feature_kg_cfn_stack_resources_from_db", true)
	viper.SetDefault("webhook_async_execution", true)
	viper.SetDefault("es_metrics_zero_match_sample_enabled", true)

	viper.SetDefault("LLM_SERVER_TOOL_SHELL_IMAGE", "ghcr.io/nudgebee/nudgebee-debug:0.5.2")

	viper.SetDefault("services_server_relay_command_execution_timeout_seconds", 60)

	viper.SetDefault("rabbit_mq_runbook_event_exchange", "runbook_event_process")
	viper.SetDefault("rabbit_mq_runbook_event_queue", "runbook_event_process")
	viper.SetDefault("rabbit_mq_runbook_event_routing_key", "troubleshooting")

	// GitHub App configuration
	viper.SetDefault("github_app_id", "")
	viper.SetDefault("github_private_key", "")
	viper.SetDefault("github_webhook_secret", "")

	// Knowledge Graph queue configuration
	viper.SetDefault("rabbit_mq_kg_update_exchange", "kg_update_exchange")
	viper.SetDefault("rabbit_mq_kg_update_queue", "kg_update")
	viper.SetDefault("rabbit_mq_kg_update_concurrency", 2)
	// Minimum gap between the end of one tenant-wide knowledge-graph build and the
	// start of the next for the same tenant. Collectors request tenant-wide
	// rebuilds several times an hour; requests inside the window stay queued and
	// run on the first trigger after it. Kept below the hourly cron period so the
	// cron, not this window, sets the cadence. Account-scoped and manual builds are
	// not deferred. 0 disables.
	viper.SetDefault("kg_update_deduplication_minutes", 45)
	viper.SetDefault("kg_update_processing_timeout_minutes", 30)
	// Every 10 minutes the detector compares each account's inventory with the
	// marks it saved and requests account rebuilds / per-resource updates. The cap
	// bounds how many new rows or rolled-out workloads one account may produce in
	// a run before the detector stops inspecting them and rebuilds the account.
	// Off by default, like the collectors' KG_UPDATE_NOTIFICATIONS_ENABLED: an
	// environment opts into event-driven graph updates by turning both on. With
	// both off nothing drives the graph but the hourly build_knowledge_graph cron.
	viper.SetDefault("kg_inventory_change_detection_enabled", false)
	viper.SetDefault("kg_inventory_change_candidate_cap", 5000)
	// When false, a new resource of a creatable type rebuilds its account like
	// any other new resource instead of being added on its own.
	viper.SetDefault("kg_inventory_change_creates_enabled", true)
	// The rollback switch for per-resource graph updates. When false, every
	// resource ref — from the detector, EventBridge/EventGrid or the Kubernetes
	// collector — rebuilds its account instead of being patched, which is how the
	// graph behaved before per-resource updates existed. On by default: shipping
	// it off meant the patch path never ran anywhere, so the comparison it was
	// waiting for could not happen. It stays a switch, so turning it off restores
	// account rebuilds without a deploy.
	viper.SetDefault("kg_resource_patch_enabled", true)
	// Keep in step with defaultBuildMaxNodes / defaultBuildMaxEdges in
	// knowledge_graph/core/build_size_guard.go, which is where the calibration lives.
	// Raise either per environment to let a legitimately large tenant through.
	viper.SetDefault("kg_build_max_nodes", 68000)
	viper.SetDefault("kg_build_max_edges", 340000)
	// Keep in step with defaultReadMaxNodes in knowledge_graph/core/read_size_limit.go.
	viper.SetDefault("kg_read_max_nodes", 10000)

	// Event post-process queue configuration
	viper.SetDefault("rabbit_mq_event_post_process_exchange", "event_post_process_exchange")
	viper.SetDefault("rabbit_mq_event_post_process_queue", "event_post_process")
	viper.SetDefault("rabbit_mq_event_post_process_concurrency", 5)

	// Event enrichment queue configuration
	// Default on: it only removes measured inflation (#44723). The switch is a kill switch —
	// FEATURE_TRIAGE_SCORING_CALIBRATION_ENABLED=false restores the previous scoring.
	viper.SetDefault("feature_triage_scoring_calibration_enabled", true)
	viper.SetDefault("feature_event_async_enrichment_enabled", true)
	viper.SetDefault("rabbit_mq_event_enrich_exchange", "event_enrich_exchange")
	viper.SetDefault("rabbit_mq_event_enrich_queue", "event_enrich")
	// 2, not 4. Every action a playbook runs calls back into cloud-collector, and
	// before this feature that traffic was serialised by the caller — one at a
	// time. Two workers per replica is still several times the old throughput
	// while keeping the fan-in modest on installs nobody is tuning. Raise it per
	// environment once that service is known to have the headroom.
	viper.SetDefault("rabbit_mq_event_enrich_concurrency", 2)
	viper.SetDefault("rabbit_mq_event_enrich_max_attempts", 3)
	// Bound so AutomaticEnv picks up MQ_SHARDING. Empty = no queue is sharded.
	viper.SetDefault("mq_sharding", "")
	viper.SetDefault("event_enrich_budget_seconds", 900)

	// VM discovery/vulnerability scan queue configuration
	viper.SetDefault("rabbit_mq_vm_scan_exchange", "vm_scan_exchange")
	viper.SetDefault("rabbit_mq_vm_scan_queue", "vm_scan")
	viper.SetDefault("rabbit_mq_vm_scan_concurrency", 4)

	// Webhook async processing queue configuration
	viper.SetDefault("rabbit_mq_webhook_process_exchange", "webhook_process_exchange")
	viper.SetDefault("rabbit_mq_webhook_process_queue", "webhook_process")
	viper.SetDefault("rabbit_mq_webhook_process_concurrency", 5)

	// Agent first-connect queue configuration. Concurrency stays above 1 on
	// purpose: a tenant onboarding several clusters at once must not have the
	// last one's scans wait behind everyone else's OpenCost sync.
	viper.SetDefault("feature_agent_connect_queue_enabled", true)
	viper.SetDefault("rabbit_mq_agent_connect_concurrency", 5)

	// Scanner heartbeat queue configuration. One message can run for up to 30
	// minutes, so concurrency stays above 1: a fleet of clusters that missed a
	// cron tick together must not wait behind one another's scans.
	viper.SetDefault("feature_scanner_heartbeat_queue_enabled", true)
	viper.SetDefault("rabbit_mq_scanner_heartbeat_concurrency", 5)

	// Manual image scan queue configuration. Each message is one trivy Job on a
	// customer cluster, and the agent runs at most a handful at once; 2 matches
	// the scheduled image pass's own per-account concurrency.
	viper.SetDefault("feature_image_scan_queue_enabled", true)
	viper.SetDefault("rabbit_mq_image_scan_concurrency", 2)

	// LLM investigation-completed callback consumer. Exchange + routing key
	// MUST match llm-server's publisher defaults; queue MUST differ from
	// runbook-server's ("runbook_server_event_investigate_completed").
	viper.SetDefault("rabbit_mq_event_investigate_completed_exchange", "llm_server_event_investigate_completed")
	viper.SetDefault("rabbit_mq_event_investigate_completed_routing_key", "llm_server_event_investigate_completed")
	viper.SetDefault("rabbit_mq_event_investigate_completed_queue", "services_event_investigate_completed")
	viper.SetDefault("rabbit_mq_event_investigate_completed_concurrency", 5)

	// Before Unmarshal: a default set later never reaches Config, so ServerName
	// stayed empty and SERVICES_SERVER_NAME was ignored.
	hostName, hostErr := os.Hostname()
	if hostErr != nil {
		slog.Error("Unable to get hostname", "error", hostErr)
		hostName = "localhost"
	}
	viper.SetDefault("services_server_name", hostName)

	err := viper.ReadInConfig()
	if err != nil {
		slog.Warn("reading config file failed, using .env file")
	}

	viper.AutomaticEnv()
	err = viper.Unmarshal(&Config)
	if err != nil {
		slog.Error("Error unmarshalling config", "error", err)
	}

	switch Config.ServerRole {
	case ServerRoleAll, ServerRoleAPI, ServerRoleWorker:
	default:
		// Fail open — see RunsBackgroundJobs. Loud, because the operator asked
		// for a split deployment and is not getting one.
		slog.Warn("unrecognised SERVER_ROLE; treating this pod as \"all\" (HTTP + background jobs)",
			"server_role", Config.ServerRole,
			"valid", []string{ServerRoleAll, ServerRoleAPI, ServerRoleWorker})
		Config.ServerRole = ServerRoleAll
	}

	// Two distinct startup checks on NUDGEBEE_ENCRYPTION_KEY:
	//
	//  1. __REPLACE__ placeholder → fatal. Indicates a fresh `cp .env.example .env`
	//     where the operator never filled the placeholder in. Encryption would
	//     fail anyway (the literal isn't valid hex), so refusing to boot just
	//     surfaces the real problem with an actionable message.
	//
	//  2. Previously-published sample (compromisedEncryptionKeys) → loud
	//     warning, NOT fatal. Existing deployments that adopted the sample
	//     value already have data encrypted under it; rotating requires a
	//     decrypt-then-reencrypt migration of every encrypted column.
	//     Refusing to boot here would strand them with no path forward.
	//     The warning is loud so operators see it in pod logs and alerts,
	//     but the deploy keeps running while they plan the rotation.
	if v := Config.NudgebeeEncryptionKey; v != "" {
		if strings.HasPrefix(v, "__REPLACE__") {
			slog.Error("FATAL: NUDGEBEE_ENCRYPTION_KEY is still the .env.example placeholder. " +
				"Generate a fresh key (openssl rand -hex 32) and set it in .env before starting services-server.")
			os.Exit(1)
		}
		if slices.Contains(compromisedEncryptionKeys, v) {
			slog.Warn("SECURITY: NUDGEBEE_ENCRYPTION_KEY matches a previously-published sample value and must be considered compromised. " +
				"Plan a key rotation: decrypt existing encrypted columns with the old key, generate a fresh key (openssl rand -hex 32), update api-server/services/.env and app/.env, then re-encrypt. " +
				"This warning fires on every boot until the key is rotated.")
		}
	}

	if err := validateEncryptionKeyPrevious(Config.NudgebeeEncryptionKeyPrevious); err != nil {
		slog.Error("FATAL: invalid NUDGEBEE_ENCRYPTION_KEY_PREVIOUS", "error", err)
		os.Exit(1)
	}
	// Fingerprints, never keys: they let an operator confirm which keys each pod
	// holds during a rotation.
	slog.Info("encryption keys loaded",
		"encryption_key_fp", EncryptionKeyFingerprint(Config.NudgebeeEncryptionKey),
		"encryption_key_previous_fp", EncryptionKeyFingerprint(Config.NudgebeeEncryptionKeyPrevious))

	mqShardDefaults := map[string]int{MqShardingEventEnrich: Config.RabbitMqEventEnrichConcurrency}
	mqSharding, err := ParseMqSharding(Config.MqShardingRaw, mqShardDefaults)
	if err == nil {
		err = CheckMqShardWorkers(mqSharding, mqShardDefaults, Config.ServiceDBMaxConnection)
	}
	if err != nil {
		slog.Error("FATAL: invalid MQ_SHARDING", "error", err)
		os.Exit(1)
	}
	Config.MqSharding = mqSharding

	for _, fn := range postInitHooks {
		fn()
	}

	if Config.OtelExporterOtlpEndpoint == "" {
		Config.OtelExporterOtlpEndpoint = "127.0.0.1:4317"
	}

	if Config.OtelExporterOtlpTracesEndpoint == "" {
		Config.OtelExporterOtlpTracesEndpoint = Config.OtelExporterOtlpEndpoint
	}

	if Config.OtelExporterOtlpMetricsEndpoint == "" {
		Config.OtelExporterOtlpMetricsEndpoint = Config.OtelExporterOtlpEndpoint
	}

	if Config.OtelExporter == "" {
		Config.OtelExporter = "noop"
	}
	if Config.OtelTracesExporter == "" {
		Config.OtelTracesExporter = Config.OtelExporter
	}
	if Config.OtelMetricesExporter == "" {
		Config.OtelMetricesExporter = Config.OtelExporter
	}

}

// validateEncryptionKeyPrevious accepts an unset value or exactly 64 hex chars
// (a 32-byte AES-256 key). Anything else is refused at startup: a malformed
// decrypt-only key would otherwise surface as every old row failing to decrypt.
func validateEncryptionKeyPrevious(v string) error {
	if v == "" {
		return nil
	}
	if len(v) != 64 {
		return fmt.Errorf("must be 64 hex characters, got %d", len(v))
	}
	if _, err := hex.DecodeString(v); err != nil {
		return errors.New("must be hex-encoded")
	}
	return nil
}

// EncryptionKeyFingerprint returns the first 8 hex chars of sha256 over the
// hex-decoded key bytes: the only form in which a key may be logged. It returns
// "" for an unset key and "invalid" for one that is not hex.
func EncryptionKeyFingerprint(hexKey string) string {
	if hexKey == "" {
		return ""
	}
	key, err := hex.DecodeString(hexKey)
	if err != nil {
		return "invalid"
	}
	sum := sha256.Sum256(key)
	return hex.EncodeToString(sum[:])[:8]
}

package config

import (
	"fmt"

	"github.com/spf13/viper"
)

var Config appConfig

const SERVICE_NAME = "cloud-collector-server"

type appConfig struct {
	ServiceApiServerToken       string `mapstructure:"action_api_server_token"`
	ServiceApiServerTokenHeader string `mapstructure:"action_api_server_token_header"`
	ServiceEndpoint             string `mapstructure:"service_api_server_url"`

	CloudCollectorServerTokenHeader              string `mapstructure:"cloud_collector_server_token_header"`
	CloudCollectorServerToken                    string `mapstructure:"cloud_collector_server_token"`
	CloudCollectorServerDBUrl                    string `mapstructure:"cloud_collector_server_db_url"`
	CloudCollectorServerDBMaxConnection          int    `mapstructure:"cloud_collector_server_db_max_connection"`
	CloudCollectorServerDBMinConnection          int    `mapstructure:"cloud_collector_server_db_min_connection"`
	CloudCollectorServerDBIdleMinutes            int    `mapstructure:"cloud_collector_server_db_idle_minutes"`
	CloudCollectorServerCostProcessingWorkersMax int    `mapstructure:"cloud_collector_server_cost_processing_workers_max"`
	CloudCollectorServerCostBackfillMonths       int    `mapstructure:"cloud_collector_server_cost_backfill_months"`
	CloudCollectorServerMetricsWorkersMax        int    `mapstructure:"cloud_collector_server_metrics_workers_max"`
	CloudCollectorServerEventsWorkersMax         int    `mapstructure:"cloud_collector_server_events_workers_max"`
	CloudCollectorCliMaxConcurrent               int    `mapstructure:"cloud_collector_cli_max_concurrent"`
	CloudCollectorCliMaxOutputBytes              int    `mapstructure:"cloud_collector_cli_max_output_bytes"`
	CloudCollectorCliTimeoutSeconds              int    `mapstructure:"cloud_collector_cli_timeout_seconds"`

	Env     string `mapstructure:"env"`
	BaseUrl string `mapstructure:"base_url"`

	NudgebeeEncryptionKey string `mapstructure:"nudgebee_encryption_key"`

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

	RabbitMqUsername string `mapstructure:"rabbit_mq_username"`
	RabbitMqPassword string `mapstructure:"rabbit_mq_password"`
	RabbitMqHost     string `mapstructure:"rabbit_mq_host"`
	RabbitMqPort     int    `mapstructure:"rabbit_mq_port"`

	RabbitMqNotificationsQueue    string `mapstructure:"rabbit_mq_notifications_queue"`
	RabbitMqNotificationsExchange string `mapstructure:"rabbit_mq_notifications_exchange"`

	RabbitMqCloudAccountCostReportQueue       string `mapstructure:"rabbit_mq_cloud_account_cost_report_queue"`
	RabbitMqCloudAccountCostReportExchange    string `mapstructure:"rabbit_mq_cloud_account_cost_report_exchange"`
	RabbitMqCloudAccountCostReportDLQQueue    string `mapstructure:"rabbit_mq_cloud_account_cost_report_dlq_queue"`
	RabbitMqCloudAccountCostReportDLQExchange string `mapstructure:"rabbit_mq_cloud_account_cost_report_dlq_exchange"`

	RabbitMqCloudAccountMetricsQueue       string `mapstructure:"rabbit_mq_cloud_account_metrics_queue"`
	RabbitMqCloudAccountMetricsExchange    string `mapstructure:"rabbit_mq_cloud_account_metrics_exchange"`
	RabbitMqCloudAccountMetricsDLQQueue    string `mapstructure:"rabbit_mq_cloud_account_metrics_dlq_queue"`
	RabbitMqCloudAccountMetricsDLQExchange string `mapstructure:"rabbit_mq_cloud_account_metrics_dlq_exchange"`

	RabbitMqCloudAccountEventsQueue       string `mapstructure:"rabbit_mq_cloud_account_events_queue"`
	RabbitMqCloudAccountEventsExchange    string `mapstructure:"rabbit_mq_cloud_account_events_exchange"`
	RabbitMqCloudAccountEventsDLQQueue    string `mapstructure:"rabbit_mq_cloud_account_events_dlq_queue"`
	RabbitMqCloudAccountEventsDLQExchange string `mapstructure:"rabbit_mq_cloud_account_events_dlq_exchange"`

	RabbitMqCloudAccountPostReportQueue       string `mapstructure:"rabbit_mq_cloud_account_post_report_queue"`
	RabbitMqCloudAccountPostReportExchange    string `mapstructure:"rabbit_mq_cloud_account_post_report_exchange"`
	RabbitMqCloudAccountPostReportDLQQueue    string `mapstructure:"rabbit_mq_cloud_account_post_report_dlq_queue"`
	RabbitMqCloudAccountPostReportDLQExchange string `mapstructure:"rabbit_mq_cloud_account_post_report_dlq_exchange"`

	RabbitMqKGUpdateExchange string `mapstructure:"rabbit_mq_kg_update_exchange"`
	// KGUpdateNotificationsEnabled gates every knowledge-graph update this
	// collector publishes: account updates from the usage report and the events
	// job, and per-resource refs from EventBridge and EventGrid. Off unless an
	// environment turns it on, so the graph falls back to its scheduled build.
	KGUpdateNotificationsEnabled bool   `mapstructure:"kg_update_notifications_enabled"`
	RabbitMqKGUpdateQueue        string `mapstructure:"rabbit_mq_kg_update_queue"`

	RabbitMqEventPostProcessExchange string `mapstructure:"rabbit_mq_event_post_process_exchange"`
	RabbitMqEventPostProcessQueue    string `mapstructure:"rabbit_mq_event_post_process_queue"`

	ClickhouseHost     string `mapstructure:"clickhouse_host"`
	ClickhouseUser     string `mapstructure:"clickhouse_user"`
	ClickhousePassword string `mapstructure:"clickhouse_password"`
	ClickhouseDatabase string `mapstructure:"clickhouse_database"`
	ClickhouseEnabled  bool   `mapstructure:"clickhouse_enabled"`

	CloudCollectorServerEventCloudTrailEnabled      bool   `mapstructure:"cloud_collector_server_event_cloudtrail_enabled"`
	CloudCollectorServerEventCloudWatchAlarmEnabled bool   `mapstructure:"cloud_collector_server_event_cloudwatchalarm_enabled"`
	CloudCollectorAwsEventbridgeSqs                 string `mapstructure:"cloud_collector_aws_eventbridge_sqs"`
	CloudCollectorNotificationSlackChannel          string `mapstructure:"cloud_collector_notifications_slack_channel"`

	// Azure Pricing API Configuration
	AzurePricingEnabled bool `mapstructure:"azure_pricing_enabled"`
	// AzureMonitoringInventoryEnabled turns on the flow log, data collection
	// rule, App Insights and Azure Monitor workspace collectors. Off, they report
	// ErrUnsupported and nothing of theirs is stored or archived.
	AzureMonitoringInventoryEnabled bool `mapstructure:"azure_monitoring_inventory_enabled"`
	AzurePricingCacheTTL            int  `mapstructure:"azure_pricing_cache_ttl_hours"`
	AzurePricingFallback            bool `mapstructure:"azure_pricing_fallback_enabled"`

	// Azure Event Grid Configuration
	// Event Grid events are delivered to the /process_azure_eventgrid_events webhook by api-server.
	CloudCollectorAzureEventRulesPath string `mapstructure:"cloud_collector_azure_event_rules_path"`

	// AWS Organization Onboarding - SQS queue for CF Custom Resource registration callbacks
	CloudCollectorOrgRegistrationSqs string `mapstructure:"cloud_collector_org_registration_sqs"`

	// GCP Pub/Sub Configuration for Cloud Monitoring alerts and events
	CloudCollectorGcpPubSubProjectID      string `mapstructure:"cloud_collector_gcp_pubsub_project_id"`
	CloudCollectorGcpPubSubSubscriptionID string `mapstructure:"cloud_collector_gcp_pubsub_subscription_id"`
	CloudCollectorGcpEventRulesPath       string `mapstructure:"cloud_collector_gcp_event_rules_path"`

	// CloudCollectorGcpBigqueryTableDiscoveryEnabled gates per-table BigQuery discovery. Disabled
	// by default: enumerating every table in a project (one Metadata() call each) is
	// the dominant cost of GCP resource discovery — a large project has tens of
	// thousands of tables and none of them carry any spend (BigQuery cost attributes
	// to a single service-level resource). Table resources feed only the BigQuery
	// table-level recommendations and knowledge-graph table nodes. Datasets are still
	// discovered when this is off. Re-enable once discovery is moved to a bulk
	// INFORMATION_SCHEMA query and/or a longer refresh cadence.
	CloudCollectorGcpBigqueryTableDiscoveryEnabled bool `mapstructure:"cloud_collector_gcp_bigquery_table_discovery_enabled"`

	// CloudCollectorAwsConfigRuleDiscoveryEnabled gates per-rule AWS Config discovery.
	// Disabled by default: enumerating every Config rule costs three sequential API
	// calls per rule (tags, compliance, evaluation status) in every region, which on
	// a Security Hub-enabled account means tens of thousands of calls and dominates
	// the post-report resource sync. In practice the rules are almost entirely
	// Security Hub-generated (`securityhub-*`) duplicates of standards we already
	// collect via AWSSecurityHub, and the large majority have never evaluated
	// (INSUFFICIENT_DATA). Config recorders, delivery channels, aggregators and
	// conformance packs are still discovered when this is off, so the
	// aws_config_not_enabled / recorder_not_recording / no_delivery_channel
	// recommendations are unaffected. Re-enable once rule discovery uses the bulk
	// (no ConfigRuleNames) DescribeComplianceByConfigRule and
	// DescribeConfigRuleEvaluationStatus sweeps instead of per-rule calls.
	CloudCollectorAwsConfigRuleDiscoveryEnabled bool `mapstructure:"cloud_collector_aws_config_rule_discovery_enabled"`

	// CloudCollectorCommitmentRecommendationsEnabled turns on the "commitments"
	// recommendation pass (under-used, expiring and poorly covered Savings Plans
	// and Reserved Instances). Off by default: the rows land in the shared
	// recommendation table, so the Optimize page lists them from the next sync,
	// and it has no catalog text or evidence view for these rules yet. While off
	// the pass reports nothing, which also archives any rows raised while it was
	// on.
	CloudCollectorCommitmentRecommendationsEnabled bool `mapstructure:"cloud_collector_commitment_recommendations_enabled"`

	// The disk performance rule flags disks whose provisioned IOPS or throughput is
	// far above the 30-day observed peak. It is on by default; each cloud has a
	// switch so the rule can be turned off for that cloud without a release, since
	// it reads usage history from the cloud's metrics API during the recommendation
	// sync. While a switch is off the rule reports nothing for that cloud, which
	// also archives any rows raised while it was on.
	CloudCollectorDiskPerformanceRuleAwsEnabled   bool `mapstructure:"cloud_collector_disk_performance_rule_aws_enabled"`
	CloudCollectorDiskPerformanceRuleAzureEnabled bool `mapstructure:"cloud_collector_disk_performance_rule_azure_enabled"`
	CloudCollectorDiskPerformanceRuleGcpEnabled   bool `mapstructure:"cloud_collector_disk_performance_rule_gcp_enabled"`
	// The Cosmos DB throughput rule sizes the RU/s of NoSQL databases and containers
	// against 14 days of usage read from Azure Monitor during the recommendation
	// sync. On by default; the switch turns it off without a release, and while it
	// is off the rule reports nothing, which archives rows raised while it was on.
	CloudCollectorCosmosThroughputRuleEnabled bool `mapstructure:"cloud_collector_cosmos_throughput_rule_enabled"`
	// Provisional thresholds of the disk performance rule: the headroom kept above
	// the observed peak (generous, because the peak is a one-minute or five-minute
	// figure while disks throttle per second), the peak utilization below which a setting counts as
	// over-provisioned, and the smallest estimated monthly saving worth reporting.
	CloudCollectorDiskPerformanceHeadroomPercent       float64 `mapstructure:"cloud_collector_disk_performance_headroom_percent"`
	CloudCollectorDiskPerformanceMaxUtilizationPercent float64 `mapstructure:"cloud_collector_disk_performance_max_utilization_percent"`
	CloudCollectorDiskPerformanceMinMonthlySavings     float64 `mapstructure:"cloud_collector_disk_performance_min_monthly_savings"`
	// Bounds on one run of the disk performance rule, which shares the
	// recommendation sync's time limit with every other rule of the account.
	CloudCollectorDiskPerformanceMaxDisks          int `mapstructure:"cloud_collector_disk_performance_max_disks"`
	CloudCollectorDiskPerformanceTimeBudgetSeconds int `mapstructure:"cloud_collector_disk_performance_time_budget_seconds"`

	// EnableMultiSourceServicemap is the rollout toggle for the multi-source AWS
	// service-map engine (VPC Flow Logs etc.) instead of the legacy AWS Config path.
	// Env: ENABLE_MULTI_SOURCE_SERVICEMAP
	EnableMultiSourceServicemap bool `mapstructure:"enable_multi_source_servicemap"`

	// Request timeout in seconds for API handler context and HTTP server read/write
	CloudCollectorRequestTimeoutSeconds int `mapstructure:"cloud_collector_request_timeout_seconds"`

	// Redis Configuration
	RedisServerHost   string `mapstructure:"redis_server_host"`
	RedisServerPort   int    `mapstructure:"redis_server_port"`
	RedisUserName     string `mapstructure:"redis_user_name"`
	RedisUserPassword string `mapstructure:"redis_user_password"`
}

// initialize based on environment variables using viper
func init() {
	viper.SetConfigName("config")
	viper.SetConfigFile(".env")
	viper.SetConfigType("dotenv")
	viper.AddConfigPath(".")

	viper.SetDefault("action_api_server_token_header", "X-ACTION-TOKEN")
	viper.SetDefault("cloud_collector_server_token_header", "X-ACTION-TOKEN")

	viper.SetDefault("env", "")
	viper.SetDefault("service_api_server_url", "http://services-server:8000")

	// viper requires default values or bind.. else Unmarshal skips fields with no default values
	viper.SetDefault("action_api_server_token", "")
	viper.SetDefault("base_url", "http://nudgebee")

	viper.SetDefault("otel_service_name", SERVICE_NAME)
	viper.SetDefault("otel_provider", "noop")

	viper.SetDefault("cloud_collector_server_token", "")
	viper.SetDefault("nudgebee_encryption_key", "")

	viper.SetDefault("cloud_collector_server_db_url", "postgresql://postgres:postgres@localhost:5432/nudgebee?sslmode=disable")
	// Per pod. Counts against Postgres max_connections with every other pool
	// (docs/sizing-and-tiers.md, "Postgres connection budget"). About 15 goroutines
	// hold a connection at once (4 MQ consumers, 10 EventBridge workers).
	viper.SetDefault("cloud_collector_server_db_max_connection", 15)
	viper.SetDefault("cloud_collector_server_db_min_connection", 1)
	viper.SetDefault("cloud_collector_server_db_idle_minutes", 10)

	// RabbitMQ defaults

	viper.SetDefault("rabbit_mq_username", "user")
	viper.SetDefault("rabbit_mq_password", "")
	viper.SetDefault("rabbit_mq_host", "localhost")
	viper.SetDefault("rabbit_mq_port", 5672)

	viper.SetDefault("rabbit_mq_notifications_queue", "notifications")
	viper.SetDefault("rabbit_mq_notifications_exchange", "notifications_exchange")

	viper.SetDefault("rabbit_mq_cloud_account_cost_report_queue", "cloud_account_cost_report")
	viper.SetDefault("rabbit_mq_cloud_account_cost_report_exchange", "cloud_account_cost_report_exchange")

	viper.SetDefault("rabbit_mq_cloud_account_metrics_queue", "cloud_account_metrics")
	viper.SetDefault("rabbit_mq_cloud_account_metrics_exchange", "cloud_account_metrics_exchange")
	viper.SetDefault("rabbit_mq_cloud_account_metrics_dlq_queue", "cloud_account_metrics_dlq")
	viper.SetDefault("rabbit_mq_cloud_account_metrics_dlq_exchange", "cloud_account_metrics_dlq_exchange")

	viper.SetDefault("rabbit_mq_cloud_account_events_queue", "cloud_account_events")
	viper.SetDefault("rabbit_mq_cloud_account_events_exchange", "cloud_account_events_exchange")
	viper.SetDefault("rabbit_mq_cloud_account_events_dlq_queue", "cloud_account_events.dlq")
	viper.SetDefault("rabbit_mq_cloud_account_events_dlq_exchange", "cloud_account_events_exchange_dlx")

	viper.SetDefault("rabbit_mq_cloud_account_post_report_queue", "cloud_account_post_report")
	viper.SetDefault("rabbit_mq_cloud_account_post_report_exchange", "cloud_account_post_report_exchange")
	viper.SetDefault("rabbit_mq_cloud_account_post_report_dlq_queue", "cloud_account_post_report.dlq")
	viper.SetDefault("rabbit_mq_cloud_account_post_report_dlq_exchange", "cloud_account_post_report_exchange_dlx")

	viper.SetDefault("rabbit_mq_kg_update_exchange", "kg_update_exchange")
	viper.SetDefault("kg_update_notifications_enabled", false)
	viper.SetDefault("rabbit_mq_kg_update_queue", "kg_update")

	viper.SetDefault("rabbit_mq_event_post_process_exchange", "event_post_process_exchange")
	viper.SetDefault("rabbit_mq_event_post_process_queue", "event_post_process")

	viper.SetDefault("clickhouse_host", "http://localhost:8123")
	viper.SetDefault("clickhouse_user", "default")
	viper.SetDefault("clickhouse_database", "nudgebee")
	viper.SetDefault("clickhouse_password", "default")
	viper.SetDefault("clickhouse_enabled", false)

	viper.SetDefault("otel_service_name", SERVICE_NAME)
	viper.SetDefault("otel_exporter", "noop")
	viper.SetDefault("otel_exporter_otlp_endpoint", "127.0.0.1:4317")
	viper.SetDefault("otel_grpc_timeout_seconds", 5)
	viper.SetDefault("otel_grpc_max_msg_size", 8*1024*1024)

	viper.SetDefault("cloud_collector_aws_eventbridge_sqs", "")
	viper.SetDefault("cloud_collector_org_registration_sqs", "")

	// GCP Pub/Sub defaults
	viper.SetDefault("cloud_collector_gcp_pubsub_project_id", "")
	viper.SetDefault("cloud_collector_gcp_pubsub_subscription_id", "")
	viper.SetDefault("cloud_collector_gcp_event_rules_path", "")

	// Per-table BigQuery discovery is off by default — see CloudCollectorGcpBigqueryTableDiscoveryEnabled.
	viper.SetDefault("cloud_collector_gcp_bigquery_table_discovery_enabled", false)

	// Per-rule AWS Config discovery is off by default — see CloudCollectorAwsConfigRuleDiscoveryEnabled.
	viper.SetDefault("cloud_collector_aws_config_rule_discovery_enabled", false)

	// Commitment recommendations are off by default — see CloudCollectorCommitmentRecommendationsEnabled.
	viper.SetDefault("cloud_collector_commitment_recommendations_enabled", false)
	// The disk performance rule is on by default — see CloudCollectorDiskPerformanceRuleAwsEnabled.
	viper.SetDefault("cloud_collector_disk_performance_rule_aws_enabled", true)
	viper.SetDefault("cloud_collector_disk_performance_rule_azure_enabled", true)
	viper.SetDefault("cloud_collector_cosmos_throughput_rule_enabled", true)
	viper.SetDefault("cloud_collector_disk_performance_rule_gcp_enabled", true)
	viper.SetDefault("cloud_collector_disk_performance_headroom_percent", 50)
	viper.SetDefault("cloud_collector_disk_performance_max_utilization_percent", 50)
	viper.SetDefault("cloud_collector_disk_performance_min_monthly_savings", 1)
	viper.SetDefault("cloud_collector_disk_performance_max_disks", 200)
	viper.SetDefault("cloud_collector_disk_performance_time_budget_seconds", 300)

	// Multi-source service-map engine is off by default — see EnableMultiSourceServicemap.
	viper.SetDefault("enable_multi_source_servicemap", false)

	viper.SetDefault("cloud_collector_server_cost_processing_workers_max", 1)
	// Max number of trailing months of historical CUR data to backfill at new-account onboarding (0 disables).
	viper.SetDefault("cloud_collector_server_cost_backfill_months", 6)
	viper.SetDefault("cloud_collector_server_metrics_workers_max", 1)
	viper.SetDefault("cloud_collector_server_events_workers_max", 1)
	viper.SetDefault("cloud_collector_cli_max_concurrent", 8)
	viper.SetDefault("cloud_collector_cli_max_output_bytes", 1024*1024)
	viper.SetDefault("cloud_collector_cli_timeout_seconds", 120)

	viper.SetDefault("cloud_collector_notifications_slack_channel", "")

	viper.SetDefault("cloud_collector_server_event_cloudtrail_enabled", false)
	viper.SetDefault("cloud_collector_server_event_cloudwatchalarm_enabled", true)

	viper.SetDefault("cloud_collector_request_timeout_seconds", 130)

	// Redis defaults
	viper.SetDefault("redis_server_host", "localhost")
	viper.SetDefault("redis_server_port", 6379)
	viper.SetDefault("redis_user_name", "")
	viper.SetDefault("redis_user_password", "")

	// Azure Pricing defaults
	viper.SetDefault("azure_pricing_enabled", true)
	viper.SetDefault("azure_monitoring_inventory_enabled", false)
	viper.SetDefault("azure_pricing_cache_ttl_hours", 24)
	viper.SetDefault("azure_pricing_fallback_enabled", true)

	err := viper.ReadInConfig()
	if err != nil {
		fmt.Println("unable to read config file:", err)
	}

	viper.AutomaticEnv()
	err = viper.Unmarshal(&Config)
	if err != nil {
		fmt.Println("Error unmarshalling config:", err)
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

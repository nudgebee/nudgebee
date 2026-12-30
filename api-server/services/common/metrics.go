package common

import (
	"context"
	"fmt"
	"log/slog"
	"nudgebee/services/config"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Metric attribute key constants
const (
	MetricKeyModule         = "module"
	MetricKeyReason         = "reason"
	MetricKeyEventSource    = "event_source"
	MetricKeyTenantID       = "tenant_id"
	MetricKeyAccountID      = "account_id"
	MetricKeyAggregationKey = "aggregation_key"
	MetricKeyActionName     = "action_name"
	MetricKeyStatus         = "status"
	MetricKeyDatabase       = "database"
	MetricKeyProvider       = "provider"
	MetricKeyNodeType       = "node_type"
	MetricKeyTable          = "table"
	MetricKeyTrigger        = "trigger"
	MetricKeyOutcome        = "outcome"
	MetricKeyUnresolved     = "unresolved"
	MetricKeyBaseSynced     = "base_synced"
	MetricKeyResult         = "result"
	MetricKeyStopReason     = "stop_reason"
	MetricKeySource         = "source"
	MetricKeyDisposition    = "disposition"
)

// Metric attribute value constants
const (
	// Status values
	MetricStatusCompleted = "completed"

	// Event processing failure reasons
	MetricReasonMissingAccountID               = "missing_account_id"
	MetricReasonMissingTenantID                = "missing_tenant_id"
	MetricReasonEventInsertionFailed           = "event_insertion_failed"
	MetricReasonLLMServerNotConfigured         = "llm_server_not_configured"
	MetricReasonAIAnalysisPayloadMarshalFailed = "ai_analysis_payload_marshal_failed"
	MetricReasonAIAnalysisQueuePublishFailed   = "ai_analysis_queue_publish_failed"
	// Not a failure as such — the event was deliberately dropped because its
	// cloud account is switched off. Shares the counter so the drop is visible
	// next to the reasons events otherwise go unprocessed.
	MetricReasonAccountDisabled = "account_disabled"

	// Playbook action failure reasons
	MetricReasonActionExecutionError  = "action_execution_error"
	MetricReasonEvidenceMarshalFailed = "evidence_marshal_failed"
)

var (
	meter                           metric.Meter
	metricsApiRequestsFailedTotal   metric.Int64Counter
	metricsApiRequestsTotal         metric.Int64Counter
	metricsEventProcessingDuration  metric.Float64Histogram
	metricsEventProcessingTotal     metric.Int64Counter
	metricsEventProcessingFailed    metric.Int64Counter
	metricsEventEnrichmentDuration  metric.Float64Histogram
	metricsEventEnrichQueueWait     metric.Float64Histogram
	metricsMqShardPublished         metric.Int64Counter
	metricsMqShardFallback          metric.Int64Counter
	metricsMqShardDeclareFailed     metric.Int64Counter
	metricsPlaybookBudgetExhausted  metric.Int64Counter
	metricsEventPostProcessState    metric.Int64Counter
	metricsPlaybookActionDuration   metric.Float64Histogram
	metricsPlaybookActionTotal      metric.Int64Counter
	metricsPlaybookActionFailed     metric.Int64Counter
	metricsSubjectResolutionTotal   metric.Int64Counter
	metricsKGEndpointCollision      metric.Int64Counter
	metricsKGBuildAborted           metric.Int64Counter
	metricsCronRuns                 metric.Int64Counter
	metricsKGRoute53Unmatched       metric.Int64Counter
	metricsPRFollowupDispatchTotal  metric.Int64Counter
	metricsPRFollowupOutcomeTotal   metric.Int64Counter
	metricsPRFollowupInputTotal     metric.Int64Counter
	metricsPRFollowupReclaimedTotal metric.Int64Counter
	metricsPRFollowupWebhookTotal   metric.Int64Counter
	metricsReplicaBroadcastTotal    metric.Int64Counter
	metricsDecryptFailed            metric.Int64Counter
)

// Histogram bucket boundaries for event and playbook processing.
var eventProcessingBuckets = metric.WithExplicitBucketBoundaries(
	0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 20, 30, 60, 120, 300, 600,
)

// Helper functions for fail-fast metric initialization
func mustCreateInt64Counter(meter metric.Meter, name, description string) metric.Int64Counter {
	counter, err := meter.Int64Counter(
		name,
		metric.WithDescription(description),
	)
	if err != nil {
		panic(fmt.Sprintf("failed to create %s metric: %v", name, err))
	}
	return counter
}

func mustCreateFloat64Histogram(meter metric.Meter, name, description, unit string, opts ...metric.Float64HistogramOption) metric.Float64Histogram {
	baseOpts := []metric.Float64HistogramOption{
		metric.WithDescription(description),
		metric.WithUnit(unit),
	}
	baseOpts = append(baseOpts, opts...)
	histogram, err := meter.Float64Histogram(
		name,
		baseOpts...,
	)
	if err != nil {
		panic(fmt.Sprintf("failed to create %s metric: %v", name, err))
	}
	return histogram
}

func InitMetrics() {
	meter = otel.Meter(config.SERVICE_NAME)

	// Counter names omit the _total suffix; the OTel-to-Prometheus
	// exporter appends it automatically. Including it in the OTel name
	// risks a double suffix (nb_services_…_total_total) on receivers that
	// do not deduplicate.

	metricsApiRequestsFailedTotal = mustCreateInt64Counter(
		meter,
		"nb_services_api_requests_failed",
		"Total number of API requests that failed",
	)

	metricsApiRequestsTotal = mustCreateInt64Counter(
		meter,
		"nb_services_api_requests",
		"Total number of API requests processed",
	)

	// Histogram names omit the unit suffix; the OTel SDK propagates
	// the unit via metadata and the Prometheus exporter appends _seconds.
	metricsEventProcessingDuration = mustCreateFloat64Histogram(
		meter,
		"nb_services_event_processing_duration",
		"Duration of event processing",
		"s",
		eventProcessingBuckets,
	)

	metricsEventProcessingTotal = mustCreateInt64Counter(
		meter,
		"nb_services_event_processing",
		"Total number of events processed",
	)

	// With async enrichment on, nb_services_event_processing_duration only covers the
	// synchronous phase, so on its own it would show a healthy few milliseconds while
	// the expensive playbook work merely moved elsewhere. This is where that work is
	// now visible.
	metricsEventEnrichmentDuration = mustCreateFloat64Histogram(
		meter,
		"nb_services_event_enrichment_duration",
		"Duration of asynchronous event playbook enrichment",
		"s",
		eventProcessingBuckets,
	)

	// Time a message spent in the enrichment queue before a worker took it. This,
	// not the run time above, is what shows one tenant's burst holding up others.
	metricsEventEnrichQueueWait = mustCreateFloat64Histogram(
		meter,
		"nb_services_event_enrich_queue_wait",
		"Time an event enrichment message waited in its queue before a worker picked it up",
		"s",
		eventProcessingBuckets,
	)

	metricsMqShardPublished = mustCreateInt64Counter(
		meter,
		"nb_services_mq_shard_published",
		"Publishes routed to a tenant shard queue, by queue and shard kind",
	)
	metricsMqShardFallback = mustCreateInt64Counter(
		meter,
		"nb_services_mq_shard_fallback",
		"Publishes sent to the legacy queue because the tenant's shard queue was not declared on this pod",
	)
	metricsMqShardDeclareFailed = mustCreateInt64Counter(
		meter,
		"nb_services_mq_shard_declare_failed",
		"Failed declares of a tenant shard queue",
	)

	metricsPlaybookBudgetExhausted = mustCreateInt64Counter(
		meter,
		"nb_services_playbook_budget_exhausted",
		"Playbook runs that hit their deadline and returned partial evidence",
	)
	metricsEventPostProcessState = mustCreateInt64Counter(
		meter,
		"nb_services_event_post_process_state",
		"Event post-processing outside the normal path, by outcome: redriven (re-published by the recovery sweep), late (run too late to investigate), gave_up (claim limit reached), untracked (no state row)",
	)

	metricsEventProcessingFailed = mustCreateInt64Counter(
		meter,
		"nb_services_event_processing_failed",
		"Total number of event processing failures",
	)

	metricsPlaybookActionDuration = mustCreateFloat64Histogram(
		meter,
		"nb_services_playbook_action_duration",
		"Duration of individual playbook actions",
		"s",
		eventProcessingBuckets,
	)

	metricsPlaybookActionTotal = mustCreateInt64Counter(
		meter,
		"nb_services_playbook_action",
		"Total number of playbook actions executed",
	)

	metricsPlaybookActionFailed = mustCreateInt64Counter(
		meter,
		"nb_services_playbook_action_failed",
		"Total number of playbook action failures",
	)

	metricsSubjectResolutionTotal = mustCreateInt64Counter(
		meter,
		"nb_services_subject_resolution",
		"Total number of webhook subject resolution attempts via LLM",
	)

	metricsReplicaBroadcastTotal = mustCreateInt64Counter(
		meter,
		"nb_services_replica_broadcast",
		"Replica broadcast messages published by or received on this pod, by type and direction",
	)

	metricsKGEndpointCollision = mustCreateInt64Counter(
		meter,
		"nb_services_kg_endpoint_collision",
		"Knowledge graph cloud-resource endpoint collisions during in-memory index build (first-write-wins)",
	)

	metricsCronRuns = mustCreateInt64Counter(
		meter,
		"nb_services_cron_runs",
		"Scheduled (rpc-cron) job runs by job and outcome: ok, error (the run logged at Error level) or panic",
	)

	metricsKGBuildAborted = mustCreateInt64Counter(
		meter,
		"nb_services_kg_build_aborted",
		"Knowledge graph builds aborted before saving, by tenant and reason (too_large: the graph exceeded kg_build_max_nodes or kg_build_max_edges)",
	)

	metricsDecryptFailed = mustCreateInt64Counter(
		meter,
		"nb_services_decrypt_failed",
		"Stored secrets that no configured encryption key could decrypt, by service and store, at sites that carry on without the value",
	)

	metricsKGRoute53Unmatched = mustCreateInt64Counter(
		meter,
		"nb_services_kg_route53_unmatched",
		"Knowledge graph external services where Route53 resolved an AWS endpoint but no matching cloud-resource node existed in the graph",
	)

	metricsPRFollowupDispatchTotal = mustCreateInt64Counter(
		meter,
		"nb_services_pr_followup_dispatch",
		"Total number of PR-followup runs dispatched (claimed row -> addressing), labelled by table and trigger (cron/webhook)",
	)

	metricsPRFollowupOutcomeTotal = mustCreateInt64Counter(
		meter,
		"nb_services_pr_followup_outcome",
		"Total number of PR-followup runs finalized, labelled by outcome (success/no_op/failed) and whether a no_op was actually unresolved (agent couldn't apply)",
	)

	metricsPRFollowupInputTotal = mustCreateInt64Counter(
		meter,
		"nb_services_pr_followup_input_outcome",
		"Total number of changes in a PR-followup input's disposition (one per input per change, not per run; a check re-run after a push is a new input), labelled by source (inline/issue_comment/review_body/check) and disposition (fixed/acknowledged/wont_fix/needs_human/attempted)",
	)

	metricsPRFollowupReclaimedTotal = mustCreateInt64Counter(
		meter,
		"nb_services_pr_followup_reclaimed",
		"Total number of PR-followup rows reclaimed from a stuck 'addressing' state (run died mid-flight without finalizing)",
	)

	metricsPRFollowupWebhookTotal = mustCreateInt64Counter(
		meter,
		"nb_services_pr_followup_webhook",
		"Total number of inbound GitHub PR webhook signals, labelled by result (dispatched/no_match/no_pr_url/ignored/terminal/pending)",
	)
}

// MetricsSubjectResolution records a subject resolution attempt.
// source: datadog/pagerduty/zenduty (or webhook source name)
// stage: live/sync (live webhook vs one-time sync)
// result: matched/not_found/error
func MetricsSubjectResolution(ctx context.Context, source, stage, result, tenantId string) {
	if metricsSubjectResolutionTotal == nil {
		return
	}
	metricsCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	metricsSubjectResolutionTotal.Add(metricsCtx, 1, metric.WithAttributes(
		attribute.String(MetricKeyEventSource, source),
		attribute.String("stage", stage),
		attribute.String("result", result),
		attribute.String(MetricKeyTenantID, tenantId),
	))
}

// DBStats holds connection pool statistics for a single database.
type DBStats struct {
	Open      int
	InUse     int
	Idle      int
	MaxOpen   int
	WaitCount int64
	Status    int64 // 1 = ok, 0 = down/uninitialized
}

// DependencyStats is the snapshot returned by a provider callback.
type DependencyStats struct {
	Postgres      DBStats
	Clickhouse    DBStats
	MqConsumers   int
	MqPublishers  int
	MqStatus      int64 // 1 = ok, 0 = down
	CacheProvider string
	CacheStatus   int64 // 1 = ok, 0 = down
}

// DependencyStatsFunc returns current dependency health stats.
type DependencyStatsFunc func(ctx context.Context) DependencyStats

// RegisterDependencyMetrics creates observable gauges for dependency health
// and registers a batch callback that invokes provider on each collection cycle.
// Must be called after InitMetrics().
func RegisterDependencyMetrics(provider DependencyStatsFunc) {
	dbConnsOpen, err := meter.Int64ObservableGauge("nb_services_db_connections_open",
		metric.WithDescription("Current open database connections"),
	)
	if err != nil {
		panic(fmt.Sprintf("failed to create nb_services_db_connections_open metric: %v", err))
	}

	dbConnsInUse, err := meter.Int64ObservableGauge("nb_services_db_connections_in_use",
		metric.WithDescription("Database connections currently in use"),
	)
	if err != nil {
		panic(fmt.Sprintf("failed to create nb_services_db_connections_in_use metric: %v", err))
	}

	dbConnsIdle, err := meter.Int64ObservableGauge("nb_services_db_connections_idle",
		metric.WithDescription("Idle database connections"),
	)
	if err != nil {
		panic(fmt.Sprintf("failed to create nb_services_db_connections_idle metric: %v", err))
	}

	dbConnsMaxOpen, err := meter.Int64ObservableGauge("nb_services_db_connections_max_open",
		metric.WithDescription("Max open database connections configured"),
	)
	if err != nil {
		panic(fmt.Sprintf("failed to create nb_services_db_connections_max_open metric: %v", err))
	}

	// WaitCount is monotonically increasing since pool creation.
	// Use rate() in Prometheus to derive wait rate from this gauge snapshot.
	dbConnsWaitCount, err := meter.Int64ObservableGauge("nb_services_db_connections_wait_count",
		metric.WithDescription("Cumulative number of connections waited for since pool creation"),
	)
	if err != nil {
		panic(fmt.Sprintf("failed to create nb_services_db_connections_wait_count metric: %v", err))
	}

	dbStatus, err := meter.Int64ObservableGauge("nb_services_db_status",
		metric.WithDescription("Database status (1=ok, 0=down)"),
	)
	if err != nil {
		panic(fmt.Sprintf("failed to create nb_services_db_status metric: %v", err))
	}

	mqConsumers, err := meter.Int64ObservableGauge("nb_services_mq_consumers",
		metric.WithDescription("Active RabbitMQ consumers"),
	)
	if err != nil {
		panic(fmt.Sprintf("failed to create nb_services_mq_consumers metric: %v", err))
	}

	mqPublishers, err := meter.Int64ObservableGauge("nb_services_mq_publishers",
		metric.WithDescription("Active RabbitMQ publishers"),
	)
	if err != nil {
		panic(fmt.Sprintf("failed to create nb_services_mq_publishers metric: %v", err))
	}

	mqStatus, err := meter.Int64ObservableGauge("nb_services_mq_status",
		metric.WithDescription("RabbitMQ status (1=ok, 0=down)"),
	)
	if err != nil {
		panic(fmt.Sprintf("failed to create nb_services_mq_status metric: %v", err))
	}

	cacheStatus, err := meter.Int64ObservableGauge("nb_services_cache_status",
		metric.WithDescription("Cache status (1=ok, 0=down)"),
	)
	if err != nil {
		panic(fmt.Sprintf("failed to create nb_services_cache_status metric: %v", err))
	}

	_, err = meter.RegisterCallback(
		func(ctx context.Context, o metric.Observer) error {
			s := provider(ctx)

			pgAttr := metric.WithAttributes(attribute.String(MetricKeyDatabase, "postgres"))
			o.ObserveInt64(dbConnsOpen, int64(s.Postgres.Open), pgAttr)
			o.ObserveInt64(dbConnsInUse, int64(s.Postgres.InUse), pgAttr)
			o.ObserveInt64(dbConnsIdle, int64(s.Postgres.Idle), pgAttr)
			o.ObserveInt64(dbConnsMaxOpen, int64(s.Postgres.MaxOpen), pgAttr)
			o.ObserveInt64(dbConnsWaitCount, s.Postgres.WaitCount, pgAttr)
			o.ObserveInt64(dbStatus, s.Postgres.Status, pgAttr)

			chAttr := metric.WithAttributes(attribute.String(MetricKeyDatabase, "clickhouse"))
			o.ObserveInt64(dbConnsOpen, int64(s.Clickhouse.Open), chAttr)
			o.ObserveInt64(dbConnsInUse, int64(s.Clickhouse.InUse), chAttr)
			o.ObserveInt64(dbConnsIdle, int64(s.Clickhouse.Idle), chAttr)
			o.ObserveInt64(dbConnsMaxOpen, int64(s.Clickhouse.MaxOpen), chAttr)
			o.ObserveInt64(dbConnsWaitCount, s.Clickhouse.WaitCount, chAttr)
			o.ObserveInt64(dbStatus, s.Clickhouse.Status, chAttr)

			o.ObserveInt64(mqConsumers, int64(s.MqConsumers))
			o.ObserveInt64(mqPublishers, int64(s.MqPublishers))
			o.ObserveInt64(mqStatus, s.MqStatus)

			providerAttr := metric.WithAttributes(attribute.String(MetricKeyProvider, s.CacheProvider))
			o.ObserveInt64(cacheStatus, s.CacheStatus, providerAttr)

			return nil
		},
		dbConnsOpen, dbConnsInUse, dbConnsIdle, dbConnsMaxOpen, dbConnsWaitCount, dbStatus,
		mqConsumers, mqPublishers, mqStatus,
		cacheStatus,
	)
	if err != nil {
		slog.Warn("failed to register dependency metrics callback", "error", err)
	}
}

func MetricsApiRequestsFailedTotal(ctx context.Context, apiModule string, reason string) {
	if metricsApiRequestsFailedTotal == nil {
		return
	}
	metricsCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	metricsApiRequestsFailedTotal.Add(metricsCtx, 1, metric.WithAttributes(attribute.String("reason", reason), attribute.String("module", apiModule)))
}

func MetricsApiRequestsTotal(ctx context.Context, apiModule string) {
	if metricsApiRequestsTotal == nil {
		return
	}
	metricsCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	metricsApiRequestsTotal.Add(metricsCtx, 1, metric.WithAttributes(attribute.String("module", apiModule)))
}

func MetricsEventProcessingDuration(ctx context.Context, duration float64, eventSource, tenantId, accountId, aggregationKey string) {
	if metricsEventProcessingDuration == nil {
		return
	}
	metricsEventProcessingDuration.Record(ctx, duration, metric.WithAttributes(
		attribute.String(MetricKeyEventSource, eventSource),
		attribute.String(MetricKeyTenantID, tenantId),
		attribute.String(MetricKeyAccountID, accountId),
		attribute.String(MetricKeyAggregationKey, aggregationKey),
	))
}

// MetricsEventEnrichmentDuration records how long asynchronous playbook enrichment
// took for one event. outcome is "success", "partial" (deadline hit) or "error".
func MetricsEventEnrichmentDuration(ctx context.Context, duration float64, eventSource, tenantId, accountId, outcome string) {
	if metricsEventEnrichmentDuration == nil {
		return
	}
	metricsEventEnrichmentDuration.Record(ctx, duration, metric.WithAttributes(
		attribute.String(MetricKeyEventSource, eventSource),
		attribute.String(MetricKeyTenantID, tenantId),
		attribute.String(MetricKeyAccountID, accountId),
		attribute.String("outcome", outcome),
	))
}

// MetricsEventEnrichQueueWait records how long one enrichment delivery waited in
// queue before a worker picked it up.
// queueKind is legacy, shared or dedicated (see MqShardKind).
func MetricsEventEnrichQueueWait(ctx context.Context, wait float64, queue, queueKind, tenantId, accountId string) {
	if metricsEventEnrichQueueWait == nil {
		return
	}
	metricsEventEnrichQueueWait.Record(ctx, wait, metric.WithAttributes(
		attribute.String("queue", queue),
		attribute.String("queue_kind", queueKind),
		attribute.String(MetricKeyTenantID, tenantId),
		attribute.String(MetricKeyAccountID, accountId),
	))
}

// MetricsPlaybookBudgetExhausted counts playbook runs stopped by their deadline.
// A rising rate means the enrichment budget is too small for the playbooks in use.
func MetricsPlaybookBudgetExhausted(ctx context.Context) {
	if metricsPlaybookBudgetExhausted == nil {
		return
	}
	metricsPlaybookBudgetExhausted.Add(ctx, 1)
}

// MetricsEventPostProcessState counts n events post-processed outside the
// normal path, by outcome (see the metric's description).
func MetricsEventPostProcessState(ctx context.Context, outcome string, n int64) {
	if metricsEventPostProcessState == nil || n == 0 {
		return
	}
	metricsEventPostProcessState.Add(ctx, n, metric.WithAttributes(attribute.String("outcome", outcome)))
}

func MetricsEventProcessingTotal(ctx context.Context, eventSource, tenantId, accountId, status string) {
	if metricsEventProcessingTotal == nil {
		return
	}
	metricsEventProcessingTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String(MetricKeyEventSource, eventSource),
		attribute.String(MetricKeyTenantID, tenantId),
		attribute.String(MetricKeyAccountID, accountId),
		attribute.String(MetricKeyStatus, status),
	))
}

func MetricsEventProcessingFailed(ctx context.Context, eventSource, tenantId, accountId, reason string) {
	if metricsEventProcessingFailed == nil {
		return
	}
	metricsEventProcessingFailed.Add(ctx, 1, metric.WithAttributes(
		attribute.String(MetricKeyEventSource, eventSource),
		attribute.String(MetricKeyTenantID, tenantId),
		attribute.String(MetricKeyAccountID, accountId),
		attribute.String(MetricKeyReason, reason),
	))
}

func MetricsPlaybookActionDuration(ctx context.Context, duration float64, actionName, eventSource, tenantId, accountId string) {
	if metricsPlaybookActionDuration == nil {
		return
	}
	metricsPlaybookActionDuration.Record(ctx, duration, metric.WithAttributes(
		attribute.String(MetricKeyActionName, actionName),
		attribute.String(MetricKeyEventSource, eventSource),
		attribute.String(MetricKeyTenantID, tenantId),
		attribute.String(MetricKeyAccountID, accountId),
	))
}

func MetricsPlaybookActionTotal(ctx context.Context, actionName, eventSource, tenantId, accountId, status string) {
	if metricsPlaybookActionTotal == nil {
		return
	}
	metricsPlaybookActionTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String(MetricKeyActionName, actionName),
		attribute.String(MetricKeyEventSource, eventSource),
		attribute.String(MetricKeyTenantID, tenantId),
		attribute.String(MetricKeyAccountID, accountId),
		attribute.String(MetricKeyStatus, status),
	))
}

func MetricsPlaybookActionFailed(ctx context.Context, actionName, eventSource, tenantId, accountId, reason string) {
	if metricsPlaybookActionFailed == nil {
		return
	}
	metricsPlaybookActionFailed.Add(ctx, 1, metric.WithAttributes(
		attribute.String(MetricKeyActionName, actionName),
		attribute.String(MetricKeyEventSource, eventSource),
		attribute.String(MetricKeyTenantID, tenantId),
		attribute.String(MetricKeyAccountID, accountId),
		attribute.String(MetricKeyReason, reason),
	))
}

func MetricsKGEndpointCollision(ctx context.Context, tenantId, nodeType string) {
	if metricsKGEndpointCollision == nil {
		return
	}
	metricsKGEndpointCollision.Add(ctx, 1, metric.WithAttributes(
		attribute.String(MetricKeyTenantID, tenantId),
		attribute.String(MetricKeyNodeType, nodeType),
	))
}

// MetricsKGBuildAborted counts a knowledge-graph build that was stopped before
// it saved. The tenant keeps its previous graph, so nothing looks wrong in the UI
// until behavioural edges age out (kg_edge_stale_after_days) — this counter is
// what makes a repeatedly-aborting tenant visible before then.
func MetricsKGBuildAborted(ctx context.Context, tenantId, reason string) {
	if metricsKGBuildAborted == nil {
		return
	}
	metricsKGBuildAborted.Add(ctx, 1, metric.WithAttributes(
		attribute.String(MetricKeyTenantID, tenantId),
		attribute.String(MetricKeyReason, reason),
	))
}

func MetricsKGRoute53Unmatched(ctx context.Context, tenantId, accountId string) {
	if metricsKGRoute53Unmatched == nil {
		return
	}
	metricsKGRoute53Unmatched.Add(ctx, 1, metric.WithAttributes(
		attribute.String(MetricKeyTenantID, tenantId),
		attribute.String(MetricKeyAccountID, accountId),
	))
}

// MetricsPRFollowupDispatch records a PR-followup run being dispatched (the row
// was claimed created/needs_followup -> addressing). trigger is "cron" or "webhook".
func MetricsPRFollowupDispatch(ctx context.Context, table, trigger string) {
	if metricsPRFollowupDispatchTotal == nil {
		return
	}
	metricsPRFollowupDispatchTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String(MetricKeyTable, table),
		attribute.String(MetricKeyTrigger, trigger),
	))
}

// MetricsPRFollowupOutcome records a finalized PR-followup run. outcome is
// "success", "no_op", or "failed". unresolved is true only for a no_op where the
// agent had actionable input (review comments / CI failure) but couldn't apply a
// change — the churn signal that is otherwise indistinguishable from "nothing to do".
// baseSynced is true when the run merged the PR's base branch into the PR branch
// and pushed it (#36864), which separates base syncs from real comment/CI fixes —
// most of them are "success" runs that never invoked the planner at all.
// stopReason is how the planner ended ("submitted", "step_cap", "stalled", ...),
// empty when it did not run or the agent is older.
func MetricsPRFollowupOutcome(ctx context.Context, outcome string, unresolved, baseSynced bool, stopReason string) {
	if metricsPRFollowupOutcomeTotal == nil {
		return
	}
	metricsPRFollowupOutcomeTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String(MetricKeyOutcome, outcome),
		attribute.Bool(MetricKeyUnresolved, unresolved),
		attribute.Bool(MetricKeyBaseSynced, baseSynced),
		attribute.String(MetricKeyStopReason, stopReason),
	))
}

// MetricsPRFollowupInputOutcome records one change in a PR-followup input's
// disposition, as the agent reported it. Share of fixed + wont_fix +
// needs_human among inline inputs is how often a review comment ends answered.
func MetricsPRFollowupInputOutcome(ctx context.Context, source, disposition string) {
	if metricsPRFollowupInputTotal == nil {
		return
	}
	metricsPRFollowupInputTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String(MetricKeySource, source),
		attribute.String(MetricKeyDisposition, disposition),
	))
}

// MetricsPRFollowupReclaimed records rows reclaimed from a stuck 'addressing' state.
func MetricsPRFollowupReclaimed(ctx context.Context, count int64) {
	if metricsPRFollowupReclaimedTotal == nil || count <= 0 {
		return
	}
	metricsPRFollowupReclaimedTotal.Add(ctx, count)
}

// MetricsPRFollowupWebhook records an inbound GitHub PR webhook signal by result:
// "dispatched", "no_match", "no_pr_url", "ignored", "terminal", or "pending".
func MetricsPRFollowupWebhook(ctx context.Context, result string) {
	if metricsPRFollowupWebhookTotal == nil {
		return
	}
	metricsPRFollowupWebhookTotal.Add(ctx, 1, metric.WithAttributes(
		attribute.String(MetricKeyResult, result),
	))
}

// metricsReplicaBroadcast counts one replica broadcast message (#40807).
// direction is "published", "publish_failed", "received" or "ignored".
func metricsReplicaBroadcast(changeType, direction string) {
	if metricsReplicaBroadcastTotal == nil {
		return
	}
	metricsCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	metricsReplicaBroadcastTotal.Add(metricsCtx, 1, metric.WithAttributes(
		attribute.String("type", changeType),
		attribute.String("direction", direction),
	))
}

// MetricsCronRun counts one finished run of a scheduled job. The scheduler only
// sees the immediate 200 from /rpc-cron, so this is where a failed run shows up.
func MetricsCronRun(ctx context.Context, job, outcome string) {
	if metricsCronRuns == nil {
		return
	}
	metricsCronRuns.Add(ctx, 1, metric.WithAttributes(
		attribute.String("cron_job", job),
		attribute.String(MetricKeyOutcome, outcome),
	))
}

// MetricsDecryptFailed counts one stored secret that neither
// NUDGEBEE_ENCRYPTION_KEY nor NUDGEBEE_ENCRYPTION_KEY_PREVIOUS could decrypt.
// store is the table the value came from. It should stay at zero through a key
// rotation; a rise means a pod is missing a key.
func MetricsDecryptFailed(ctx context.Context, store string) {
	if metricsDecryptFailed == nil {
		return
	}
	metricsDecryptFailed.Add(ctx, 1, metric.WithAttributes(
		attribute.String("service", config.SERVICE_NAME),
		attribute.String("store", store),
	))
}

// MetricsMqShardPublished counts a publish routed to a shard queue.
func MetricsMqShardPublished(ctx context.Context, queue, kind string) {
	if metricsMqShardPublished == nil {
		return
	}
	metricsMqShardPublished.Add(ctx, 1, metric.WithAttributes(
		attribute.String("queue", queue),
		attribute.String("kind", kind),
	))
}

// MetricsMqShardFallback counts a sharded publish that went to the legacy queue
// because its shard queue was not declared on this pod. Non-zero for more than a
// few seconds after startup means a declare is failing.
func MetricsMqShardFallback(ctx context.Context, queue string) {
	if metricsMqShardFallback == nil {
		return
	}
	metricsMqShardFallback.Add(ctx, 1, metric.WithAttributes(attribute.String("queue", queue)))
}

// MetricsMqShardDeclareFailed counts a failed shard queue declare.
func MetricsMqShardDeclareFailed(ctx context.Context, queue string) {
	if metricsMqShardDeclareFailed == nil {
		return
	}
	metricsMqShardDeclareFailed.Add(ctx, 1, metric.WithAttributes(attribute.String("queue", queue)))
}

package eventrule

import (
	stdctx "context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/services/common"
	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/gonjasafe"
	"nudgebee/services/observability/alertrule"
	"nudgebee/services/relay"
	"nudgebee/services/security"
	"path"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/noirbizarre/gonja"
)

// agentToServerActionMap maps agent-side enricher action names to their
// server-side equivalents. Used to skip server auto-actions when the agent
// already provided equivalent evidence.
var agentToServerActionMap = map[string][]string{
	"logs_enricher":             {"k8s_pod_log_enricher", "logs", "signoz_logs_enricher", "cloud_logs", "datadog_logs"},
	"pod_logs_enricher":         {"k8s_pod_log_enricher", "logs", "signoz_logs_enricher", "cloud_logs", "datadog_logs"},
	"prometheus_enricher":       {"prometheus_enricher"},
	"alert_graph_enricher":      {"prometheus_enricher"},
	"pod_node_metrics_enricher": {"k8s_pod_cpu_metric_enricher", "k8s_pod_memory_metric_enricher", "pod_node_metrics_enricher_memory"},
	// For tenants whose agent still ships these enricher blocks (legacy
	// in-cluster chain), skip the matching server-side auto-action so we
	// don't double-render evidence. Canary tenants whose agent emits only
	// the raw trigger payload won't have these action names in
	// ExistingEvidenceActions → server auto-action fires and produces the
	// full block.
	"oom_killer_enricher":                 {"oom_killer_enricher"},
	"noisy_neighbours_enricher":           {"noisy_neighbours_enricher"},
	"pod_enricher":                        {"pod_enricher"},
	"resource_events_enricher":            {"resource_events_enricher"},
	"impacted_services_enricher":          {"impacted_services_enricher"},
	"job_info_enricher":                   {"job_info_enricher"},
	"job_events_enricher":                 {"job_events_enricher"},
	"job_pod_enricher":                    {"job_pod_enricher"},
	"node_allocatable_resources_enricher": {"node_allocatable_resources_enricher"},
	"node_running_pods_enricher":          {"node_running_pods_enricher"},
	"node_status_enricher":                {"node_status_enricher"},
	"event_resource_events_enricher":      {"event_resource_events_enricher"},
}

// ActionImplKey identifies one *configured* action implementation for the
// auto-discovery dedup: the Go type, plus the variant key for types registered
// under several names with different configuration.
type ActionImplKey struct {
	Typ     reflect.Type
	Variant string
}

// actionRunsWithoutAgent reports whether a k8s_*-prefixed action has declared
// that it no longer depends on the cluster agent, so the auto-discovery
// pre-flight must not hide it from an account whose metrics come from a
// directly-connected backend.
func actionRunsWithoutAgent(actionName string) bool {
	action, found := playbooks.GetAction(actionName)
	if !found {
		return false
	}
	optional, ok := action.(playbooks.PlaybookActionAgentOptional)
	return ok && optional.AgentOptional()
}

// ImplKeyOf is exported for the dedup guard in the observability package: that
// is where actions registered from observability's own init()s are visible, and
// a test in this package would see only the ones playbooks registers itself.
func ImplKeyOf(action playbooks.PlaybookAction) ActionImplKey {
	key := ActionImplKey{Typ: reflect.TypeOf(action)}
	if v, ok := action.(playbooks.PlaybookActionVariant); ok {
		key.Variant = v.VariantKey()
	}
	return key
}

// IsLogAction reports whether an action name belongs to the mutually exclusive
// log-collection set. Callers outside this package need it to know that treating
// one of these as "already ran" suppresses the whole category, not just that action.
func IsLogAction(name string) bool {
	return logActions[name]
}

// logActions is the set of mutually exclusive log-collection actions.
// Once any one of these runs, the rest should be skipped to avoid
// duplicate log evidences.
var logActions = map[string]bool{
	"logs":                 true,
	"signoz_logs_enricher": true,
	"cloud_logs":           true,
	"datadog_logs":         true,
	"k8s_pod_log_enricher": true,
}

// upsertEventRule inserts or updates an event rule, returning the id and whether a row was affected.
// isDefinition says whether this write carries the rule's *definition* (its
// query, evaluation window and type) rather than one firing of it. It exists
// because `source` is not a reliable proxy for that distinction: a provider
// rule sync writes authoritative definitions under the provider's own
// `*_webhook` source (see syncableProviders.ruleSource), so keying the guard
// below on the source string alone silently discarded every synced expr.
func upsertEventRule(dbms *database.DatabaseManager, annotations any, labels any, alert, expr, duration, accountId, tenantId, source, category, severity string, enabled bool, alertType, metricProvider, metricProviderSource, externalRuleId string, providerConfig map[string]interface{}, isDefinition bool) (string, bool, error) {
	// alert is part of the ON CONFLICT key, so a blank one is not "a rule with no
	// name" — it is a single shared slot that every unnamed write for the account
	// overwrites. A webhook whose alert-name lookup failed (e.g. Datadog with no
	// API integration on the account) would otherwise keep rewriting one
	// nameless, query-less row for whichever monitor fired last.
	if strings.TrimSpace(alert) == "" {
		return "", false, ErrBlankAlertName
	}
	annotationsJSON, err := common.MarshalJson(annotations)
	if err != nil {
		return "", false, fmt.Errorf("failed to marshal annotations: %w", err)
	}
	labelsJSON, err := common.MarshalJson(labels)
	if err != nil {
		return "", false, fmt.Errorf("failed to marshal labels: %w", err)
	}
	// Every caller reaches the FK-constrained column through here, so narrow
	// once: webhooks hand over free-form provider severities ("high", "error").
	severity = NarrowSeverity(severity)
	labelsJSON = narrowLabelsSeverity(labelsJSON)

	if alertType == "" {
		alertType = "metric"
	}

	var providerConfigJSON *string
	if providerConfig != nil {
		pcJSON, err := common.MarshalJson(providerConfig)
		if err != nil {
			return "", false, fmt.Errorf("failed to marshal provider_config: %w", err)
		}
		s := string(pcJSON)
		providerConfigJSON = &s
	}

	var id string
	err = dbms.QueryRowAndScan(&id, `
		INSERT INTO event_rules (id, account_id, tenant_id, alert, annotations, expr, duration, labels, source, category, severity, enabled, alert_type, metric_provider, metric_provider_source, external_rule_id, provider_config, created_at, updated_at)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, now(), now())
		ON CONFLICT (account_id, tenant_id, source, alert)
		-- A firing-alert webhook (Alertmanager/PagerDuty, datadog_webhook, grafana_webhook, …) upserts on the
		-- same (account, tenant, alert) key as the authoritative rule definition (agent PrometheusRule sync,
		-- UI, or external-provider create), but carries only the firing instance's labels/annotations — no
		-- PromQL and no integration linkage. Updating definition/integration fields unconditionally let a
		-- firing blank the agent-synced expr (so prometheus_enricher skipped the alert's real query) and would
		-- likewise NULL external_rule_id/metric_provider/provider_config (breaking external rule management).
		-- So: volatile fields always update; definition + integration fields are overwritten only by a
		-- non-webhook write (EXCLUDED.source NOT LIKE '%_webhook', matching isWebhookSource), or when the
		-- existing row is itself webhook-sourced / unset so a pure-webhook alert can still populate them.
		--
		-- The isDefinition parameter below is the explicit form of "this write carries the definition,
		-- not a firing", for the caller the source heuristic gets wrong: SyncProviderRules pulls authoritative rule
		-- definitions from the provider and writes them under the provider's own *_webhook ruleSource
		-- (syncableProviders.ruleSource), so the heuristic classified them as firings and silently dropped
		-- every synced expr/duration/alert_type on any row that already existed. A definition write only
		-- ever *fills* those fields: COALESCE(NULLIF(...)) keeps the stored value when the provider returns
		-- nothing, so a partial or degraded listing can never blank a good definition.
		DO UPDATE SET updated_at = now(), annotations = EXCLUDED.annotations,
			labels = EXCLUDED.labels, severity = EXCLUDED.severity, enabled = EXCLUDED.enabled,
			expr = CASE WHEN $17 THEN COALESCE(NULLIF(EXCLUDED.expr, ''), event_rules.expr)
				WHEN EXCLUDED.source NOT LIKE '%\_webhook' THEN EXCLUDED.expr ELSE event_rules.expr END,
			duration = CASE WHEN $17 THEN COALESCE(NULLIF(EXCLUDED.duration, ''), event_rules.duration)
				WHEN EXCLUDED.source NOT LIKE '%\_webhook' THEN EXCLUDED.duration ELSE event_rules.duration END,
			alert_type = CASE WHEN $17 THEN COALESCE(NULLIF(EXCLUDED.alert_type, ''), event_rules.alert_type)
				WHEN EXCLUDED.source NOT LIKE '%\_webhook' THEN EXCLUDED.alert_type ELSE event_rules.alert_type END,
			source = CASE WHEN EXCLUDED.source NOT LIKE '%\_webhook' OR event_rules.source LIKE '%\_webhook' OR COALESCE(event_rules.source, '') = '' THEN EXCLUDED.source ELSE event_rules.source END,
			category = CASE WHEN EXCLUDED.source NOT LIKE '%\_webhook' OR event_rules.source LIKE '%\_webhook' OR COALESCE(event_rules.source, '') = '' THEN EXCLUDED.category ELSE event_rules.category END,
			-- A firing (a *_webhook write) carries no provider, and must not un-link a row
			-- the provider sync filled in, so it keeps the stored value as external_rule_id
			-- does below. A non-webhook write (UI edit, definition) still sets it outright.
			metric_provider = CASE WHEN EXCLUDED.source NOT LIKE '%\_webhook' THEN EXCLUDED.metric_provider
				WHEN event_rules.source LIKE '%\_webhook' OR COALESCE(event_rules.source, '') = '' THEN COALESCE(EXCLUDED.metric_provider, event_rules.metric_provider) ELSE event_rules.metric_provider END,
			metric_provider_source = CASE WHEN EXCLUDED.source NOT LIKE '%\_webhook' THEN EXCLUDED.metric_provider_source
				WHEN event_rules.source LIKE '%\_webhook' OR COALESCE(event_rules.source, '') = '' THEN COALESCE(EXCLUDED.metric_provider_source, event_rules.metric_provider_source) ELSE event_rules.metric_provider_source END,
			-- COALESCE so an incoming write that carries no id keeps the one already
			-- stored. Without it, any firing whose payload has no upstream id would
			-- NULL the column on a webhook-sourced row (nilIfEmpty makes it NULL) and
			-- silently un-manage a rule that an edit or disable could otherwise reach.
			external_rule_id = CASE WHEN EXCLUDED.source NOT LIKE '%\_webhook' OR event_rules.source LIKE '%\_webhook' OR COALESCE(event_rules.source, '') = '' THEN COALESCE(EXCLUDED.external_rule_id, event_rules.external_rule_id) ELSE event_rules.external_rule_id END,
			-- provider_config is merged, never replaced: other writers own keys in it (the
			-- k8s-collector sync stores managed_by, which decides whether a Prometheus rule
			-- may be changed), and a UI edit sends no provider_config at all.
			provider_config = CASE WHEN EXCLUDED.source NOT LIKE '%\_webhook' OR event_rules.source LIKE '%\_webhook' OR COALESCE(event_rules.source, '') = ''
				THEN CASE WHEN EXCLUDED.provider_config IS NULL THEN event_rules.provider_config
					ELSE COALESCE(event_rules.provider_config, '{}'::jsonb) || EXCLUDED.provider_config END
				ELSE event_rules.provider_config END
		RETURNING id`,
		accountId, tenantId, alert, annotationsJSON, expr, duration, labelsJSON, source, category, severity, enabled,
		alertType, nilIfEmpty(metricProvider), nilIfEmpty(metricProviderSource), nilIfEmpty(externalRuleId), providerConfigJSON,
		isDefinition,
	)
	if err != nil {
		return "", false, err
	}
	return id, id != "", nil
}

// ErrBlankAlertName is returned when an event rule write carries no alert
// name. Callers that can legitimately fail to resolve a name should skip the
// write instead of calling in with an empty one.
var ErrBlankAlertName = errors.New("event rule alert name is empty")

func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// isWebhookSource returns true if the source is a webhook-ingested event rule
// (no external creation needed — rule was auto-created from incoming webhook).
func isWebhookSource(source string) bool {
	return strings.HasSuffix(source, "_webhook")
}

// isExternalProviderSource returns true if the source represents an external
// observability provider that supports alert rule creation.
func isExternalProviderSource(source string) bool {
	externalSources := map[string]bool{
		"datadog": true, "newrelic": true, "dynatrace": true,
		"cloudwatch": true, "azure_monitor": true, "gcp_monitoring": true,
		"splunk": true, "elasticsearch": true, "loki": true,
		"signoz": true, "grafana": true, "chronosphere_user": true,
		"cubeapm":                true,
		prometheusUserSourceName: true,
	}
	return externalSources[source]
}

// resolveProviderFromSource maps event_rule_source values to (provider, providerSource) tuples.
func resolveProviderFromSource(source string) (string, string) {
	switch source {
	case "datadog":
		return "datadog", "user"
	case "newrelic":
		return "newrelic", "user"
	case "dynatrace":
		return "dynatrace", "user"
	case "splunk":
		return "splunk_observability_platform", "user"
	case "elasticsearch":
		return "ES", "user"
	case "signoz":
		return "signoz", "user"
	case "grafana":
		return "grafana", "user"
	case "chronosphere_user":
		return "chronosphere", "user"
	case "loki":
		return "loki", "agent"
	case prometheusUserSourceName:
		return "prometheus", "user"
	case "cloudwatch":
		return "aws_cloudwatch", "user"
	case "azure_monitor":
		return "azure_app_insights", "user"
	case "gcp_monitoring":
		return "gcp_monitoring", "user"
	default:
		return source, "user"
	}
}

// resolveSourceFromMetricProvider maps a metric_provider value to the corresponding event_rule_source.
// This is the reverse of resolveProviderFromSource, used as a safety net so the backend
// can auto-resolve the source even if the frontend sends a wrong/default source.
func resolveSourceFromMetricProvider(metricProvider string) string {
	switch metricProvider {
	case "datadog":
		return "datadog"
	case "newrelic":
		return "newrelic"
	case "dynatrace":
		return "dynatrace"
	case "splunk_observability_platform":
		return "splunk"
	case "ES":
		return "elasticsearch"
	case "signoz":
		return "signoz"
	case "grafana":
		return "grafana"
	case "chronosphere":
		return "chronosphere_user"
	case "cubeapm":
		return "cubeapm"
	case "loki":
		return "loki"
	case "aws_cloudwatch":
		return "cloudwatch"
	case "azure_app_insights":
		return "azure_monitor"
	case "gcp_monitoring":
		return "gcp_monitoring"
	default:
		return ""
	}
}

// upsertAgentPlaybook inserts or updates an agent playbook, returning the id.
// playbookSent reports whether an update carries the rule's playbook. Absent keys
// (nil) mean "not part of this update"; empty arrays mean "no actions".
func playbookSent(req EventConfig) bool {
	return req.TriggerParams != nil || req.ActionParams != nil
}

func upsertAgentPlaybook(dbms *database.DatabaseManager, cloudAccountId, tenantId string, triggerParams, actionParams any, alertName string, source *string) (string, error) {
	triggerParamsJSON, err := common.MarshalJson(triggerParams)
	if err != nil {
		return "", fmt.Errorf("failed to marshal trigger_params: %w", err)
	}
	actionParamsJSON, err := common.MarshalJson(actionParams)
	if err != nil {
		return "", fmt.Errorf("failed to marshal action_params: %w", err)
	}

	query := `
		INSERT INTO agent_playbook (id, cloud_account_id, tenant_id, alert_name, trigger_params, action_params`
	args := []any{cloudAccountId, tenantId, alertName, triggerParamsJSON, actionParamsJSON}

	if source != nil {
		query += `, source)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, $5, $6)
		ON CONFLICT (tenant_id, cloud_account_id, alert_name)
		DO UPDATE SET trigger_params = EXCLUDED.trigger_params, action_params = EXCLUDED.action_params
		RETURNING id`
		args = append(args, *source)
	} else {
		query += `)
		VALUES (gen_random_uuid(), $1, $2, $3, $4, $5)
		ON CONFLICT (tenant_id, cloud_account_id, alert_name)
		DO UPDATE SET trigger_params = EXCLUDED.trigger_params, action_params = EXCLUDED.action_params
		RETURNING id`
	}

	var id string
	err = dbms.QueryRowAndScan(&id, query, args...)
	if err != nil {
		return "", err
	}
	return id, nil
}

const agentEventSourceName = "prometheus"

// prometheusUserSourceName is the source of a metric rule an account writes to its
// OWN Prometheus-compatible ruler (Mimir / Cortex / Grafana Cloud) through the
// direct prometheus:user integration. Kept apart from agentEventSourceName — the
// relay / PrometheusRule path — the way chronosphere_user is kept apart from
// chronosphere.
const prometheusUserSourceName = "prometheus_user"

// errNoAgentForPrometheusRule is returned instead of letting the relay call time
// out: a rule on the agent path can only land as a PrometheusRule CR, and with no
// agent there is nothing to write it to. A hosted Prometheus is connected as
// prometheus:user and takes the ruler path instead.
var errNoAgentForPrometheusRule = errors.New("no k8s agent is connected for this account, so the alert rule cannot be written to its Prometheus — connect the Prometheus directly with a ruler (Mimir / Cortex / Grafana Cloud), or install the agent")

// normalizeEventSource resolves the canonical source for a metric rule from the
// available provider signals on the request. Order of precedence:
//  0. Webhook-ingested source (`*_webhook`) — keep as-is. A webhook rule describes an
//     alert that already exists in the external system, so its source must never be
//     reverse-mapped onto the provider's own source: that would route it into the
//     external-create branch in CreateEventRule and try to create a *second* rule there
//     (elasticsearch_webhook + metric_provider ES resolved to source `elasticsearch`,
//     and every ES-webhook alert died on a Watcher PUT instead of landing in the rule
//     table), and it would also defeat the `_webhook` guards on the upsert and on
//     playbook creation.
//  1. Explicit external provider (`source` already names a known external system) — keep as-is.
//  2. Explicit `metric_provider` — reverse-map to its source. `prometheus` maps only
//     together with `metric_provider_source: user` (the direct, agentless
//     integration → `prometheus_user`, the ruler path); a bare `prometheus` is left
//     unmapped on purpose so the agent path in step 3 stays the default.
//  3. Default / ambiguous (`source` is "" or "nudgebee") for a metric rule with no
//     external provider — treat as the in-cluster Prometheus, so the relay push branch fires.
//     Without this the rule lands in the metastore but is never created in the agent's
//     PrometheusRule CR, so it never evaluates.
//
// An empty AlertType is treated as "metric" to mirror the default applied in
// upsertEventRule — otherwise a request with no AlertType lands in the DB as
// alert_type=metric but skips this normalization.
func normalizeEventSource(req *EventConfig) {
	if isWebhookSource(req.Source) {
		return
	}
	if isExternalProviderSource(req.Source) {
		return
	}
	isMetricRule := req.AlertType == "" || req.AlertType == "metric"
	if isMetricRule && req.MetricProvider == agentEventSourceName && req.MetricProviderSource == "user" {
		req.Source = prometheusUserSourceName
		return
	}
	if req.MetricProvider != "" {
		if resolved := resolveSourceFromMetricProvider(req.MetricProvider); resolved != "" {
			req.Source = resolved
			return
		}
	}
	if isMetricRule && (req.Source == "" || req.Source == "nudgebee") {
		req.Source = agentEventSourceName
	}
}

// EnsureEventRuleSource inserts the given value into the event_rule_source FK
// lookup table if it is missing, so an event_rules row can carry it as its
// source. Idempotent.
func EnsureEventRuleSource(context *security.RequestContext, source string) error {
	if source == "" {
		return nil
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return fmt.Errorf("failed to get database manager: %w", err)
	}
	_, err = dbms.Db.ExecContext(stdctx.Background(),
		`INSERT INTO event_rule_source (value) VALUES ($1) ON CONFLICT (value) DO NOTHING`, source)
	return err
}

// EventRuleExists reports whether an event_rule already exists for the given
// account + alert in the caller's tenant. Callers that auto-register native
// event types use this before CreateEventRule so its ON CONFLICT DO UPDATE
// never clobbers an existing real (prometheus/webhook/user) rule for the alert.
func EventRuleExists(context *security.RequestContext, accountID, alert string) (bool, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return false, fmt.Errorf("failed to get database manager: %w", err)
	}
	var exists bool
	if err := dbms.QueryRowAndScan(&exists,
		`SELECT EXISTS(SELECT 1 FROM event_rules WHERE tenant_id = $1::uuid AND account_id = $2::uuid AND alert = $3)`,
		context.GetSecurityContext().GetTenantId(), accountID, alert); err != nil {
		return false, err
	}
	return exists, nil
}

// narrowRequestSeverity narrows a create or update request's severity and its
// severity label before any of it leaves: upsertEventRule narrows what it
// stores, so the external provider and the agent must be sent the same narrowed
// value, or the stored rule and the provider's rule disagree.
func narrowRequestSeverity(eventRequest *EventConfig) {
	eventRequest.Severity = NarrowSeverity(eventRequest.Severity)
	if eventRequest.Labels.Severity != "" {
		eventRequest.Labels.Severity = NarrowSeverity(eventRequest.Labels.Severity)
	}
}

func CreateEventRule(context *security.RequestContext, eventRequest EventConfig) (map[string]bool, error) {
	data := make(map[string]bool)
	narrowRequestSeverity(&eventRequest)

	// Creating a rule needs create access to the rule's account, as updating and
	// disabling one do: a tenant or account admin, or a custom role granted the
	// action on that account (or tenant-wide). Internal system calls (webhook
	// processing, event queue consumers) use a tenant-admin context and pass.
	if sc := context.GetSecurityContext(); sc == nil || (!sc.IsSuperAdmin() && sc.GetTenantId() == "") {
		return data, fmt.Errorf("unauthorized")
	}

	if !context.GetSecurityContext().CanAccessAccount(eventRequest.AccountID, security.SecurityAccessTypeCreate) {
		return data, fmt.Errorf("account unauthorized")
	}
	if err := checkActionParamAccess(context.GetSecurityContext(), eventRequest.AccountID, security.SecurityAccessTypeCreate, eventRequest.ActionParams); err != nil {
		return data, err
	}

	// Fail fast on a blank name: below, the relay and external-provider branches
	// create the rule in the other system before the local write, so letting
	// upsertEventRule reject it would leave an orphaned external rule behind.
	if strings.TrimSpace(eventRequest.Alert) == "" {
		return data, ErrBlankAlertName
	}

	context.GetLogger().Info("CreateEventRule", "data", eventRequest)

	normalizeEventSource(&eventRequest)

	// Seeded from the request so a parser that already knows the upstream id can
	// record it; the external-provider branch below overwrites it with whatever
	// the provider answers, so the providers that mint their own ids are unaffected.
	externalRuleId := eventRequest.ExternalRuleID

	// 1. Prometheus: sync via relay (existing path)
	if eventRequest.Source == agentEventSourceName {
		if !isK8sAgentConnected(eventRequest.AccountID) {
			return data, errNoAgentForPrometheusRule
		}
		relayRequest := relay.RelayExecuteRequest{
			NoSinks: true,
			Cache:   false,
			Body: relay.ActionExecuteBody{
				AccountID:  eventRequest.AccountID,
				ActionName: "create_or_replace_alert_rule",
				ActionParams: map[string]any{
					"alert":       eventRequest.Alert,
					"expr":        eventRequest.Expr,
					"duration":    eventRequest.Duration,
					"annotations": eventRequest.Annotations,
					"labels":      eventRequest.Labels,
				},
			},
		}
		if err := executeAgentAction(relayRequest); err != nil {
			return data, err
		}
	}

	// 2. External providers: create alert rule in external system first
	if isExternalProviderSource(eventRequest.Source) {
		provider, providerSource := resolveProviderFromSource(eventRequest.Source)
		result, err := alertrule.CreateAlertRule(context, provider, providerSource, alertrule.AlertRuleConfig{
			AccountId: eventRequest.AccountID,
			Name:      eventRequest.Alert,
			AlertType: eventRequest.AlertType,
			Query:     eventRequest.Expr,
			Severity:  eventRequest.Severity,
			Duration:  eventRequest.Duration,
			Annotations: map[string]string{
				"description": eventRequest.Annotations.Description,
				"summary":     eventRequest.Annotations.Summary,
			},
			Labels: map[string]string{
				"severity": eventRequest.Labels.Severity,
			},
			Enabled:        eventRequest.Enabled,
			ProviderConfig: eventRequest.ProviderConfig,
		})
		if err != nil {
			return data, fmt.Errorf("failed to create alert rule in %s: %w", provider, err)
		}
		externalRuleId = result.ExternalRuleId
		context.GetLogger().Info("CreateEventRule: external rule created", "provider", provider, "external_rule_id", externalRuleId)
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return data, fmt.Errorf("failed to get database manager: %w", err)
	}

	ruleId, ok, err := upsertEventRule(dbms, eventRequest.Annotations, eventRequest.Labels,
		eventRequest.Alert, eventRequest.Expr, eventRequest.Duration,
		eventRequest.AccountID, context.GetSecurityContext().GetTenantId(),
		eventRequest.Source, eventRequest.Category, eventRequest.Severity, eventRequest.Enabled,
		eventRequest.AlertType, eventRequest.MetricProvider, eventRequest.MetricProviderSource,
		externalRuleId, eventRequest.ProviderConfig,
		// A firing webhook reaches CreateEventRule/UpdateEventRule too, so this
		// path keeps the source-based guard rather than claiming to be a definition.
		false)
	if err != nil {
		return data, err
	}
	context.GetLogger().Info("CreateEventRule", "rule_id", ruleId)
	data["response"] = ok

	// Skip playbook creation for webhook-ingested rules and for auto-registered
	// native event-type rules (SkipPlaybook) — neither has a playbook to run.
	if isWebhookSource(eventRequest.Source) || eventRequest.SkipPlaybook {
		return data, nil
	}

	source := "user"
	playbookId, err := upsertAgentPlaybook(dbms,
		eventRequest.AccountID, context.GetSecurityContext().GetTenantId(),
		eventRequest.TriggerParams, eventRequest.ActionParams, eventRequest.Alert, &source)
	if err != nil {
		return data, err
	}
	data["response"] = playbookId != ""
	return data, nil
}

func UpdateEventRule(context *security.RequestContext, eventRequest EventConfig) (map[string]bool, error) {
	data := make(map[string]bool)
	narrowRequestSeverity(&eventRequest)

	if context.GetSecurityContext().GetUserId() == "" || context.GetSecurityContext().GetTenantId() == "" {
		return data, common.ErrorUnauthorized("unauthorized")
	}

	if !context.GetSecurityContext().CanAccessAccount(eventRequest.AccountID, security.SecurityAccessTypeUpdate) {
		return data, common.ErrorUnauthorized("unauthorized")
	}
	if err := checkActionParamAccess(context.GetSecurityContext(), eventRequest.AccountID, security.SecurityAccessTypeUpdate, eventRequest.ActionParams); err != nil {
		return data, err
	}

	// Fail fast on a blank name: below, the relay and external-provider branches
	// create the rule in the other system before the local write, so letting
	// upsertEventRule reject it would leave an orphaned external rule behind.
	if strings.TrimSpace(eventRequest.Alert) == "" {
		return data, ErrBlankAlertName
	}

	context.GetLogger().Info("UpdateEventRule", "data", slog.AnyValue(eventRequest))

	// Labels and annotations sent upstream and stored. The edit form carries only
	// severity and the three standard annotations, so for a known row the stored
	// maps are the base and the form's values are laid over them.
	var labels any = eventRequest.Labels
	var annotations any = eventRequest.Annotations
	externalRuleId := ""

	var target *RuleTarget
	if eventRequest.Id != "" {
		var err error
		target, err = ResolveRuleTarget(context, eventRequest.Id, ResolveOptions{})
		if err != nil {
			return data, err
		}
		if target.AccountID != eventRequest.AccountID {
			return data, ErrRuleNotFound
		}
		if err := requireOperation(target.Operations.EditDefinition, "edit"); err != nil {
			return data, err
		}
		if eventRequest.Alert != target.Rule.Alert {
			// The row is keyed by name: a "rename" would write a second rule.
			return data, fmt.Errorf("renaming an alert rule is not supported")
		}
		// The stored source decides the route; the form may send a stale or default one.
		eventRequest.Source = target.Rule.Source
		externalRuleId = derefString(target.Rule.ExternalRuleID)
		labels, annotations = mergeRuleMetadata(target.Rule, eventRequest)
	} else {
		normalizeEventSource(&eventRequest)
		if kind := targetKindForSource(eventRequest.Source, eventRequest.AlertType); kind != TargetPromCR &&
			kind != TargetPromRuler && kind != TargetExternal {
			return data, fmt.Errorf("%w: edit: source %q is not changed by Nudgebee", ErrOperationUnavailable, eventRequest.Source)
		}
	}
	kind := targetKindForSource(eventRequest.Source, eventRequest.AlertType)

	// 1. Agent Prometheus: write the PrometheusRule through the relay.
	if kind == TargetPromCR {
		if !isK8sAgentConnected(eventRequest.AccountID) {
			return data, errNoAgentForPrometheusRule
		}
		relayRequest := relay.RelayExecuteRequest{
			NoSinks: true,
			Cache:   false,
			Body: relay.ActionExecuteBody{
				AccountID:  eventRequest.AccountID,
				ActionName: "create_or_replace_alert_rule",
				ActionParams: map[string]any{
					"alert":       eventRequest.Alert,
					"expr":        eventRequest.Expr,
					"duration":    eventRequest.Duration,
					"annotations": annotations,
					"labels":      labels,
				},
			},
		}
		if target != nil {
			// Edit the rule where it is defined, not a copy in the agent's own CR.
			relayRequest.Body.ActionParams = target.AgentLocatorParams(relayRequest.Body.ActionParams)
		}
		if err := executeAgentAction(relayRequest); err != nil {
			return data, err
		}
	}

	// 2. External providers (and the account's own ruler): the provider write
	// must succeed before the local copy changes.
	if kind == TargetPromRuler || kind == TargetExternal {
		if externalRuleId == "" {
			dbmsLookup, err := database.GetDatabaseManager(database.Metastore)
			if err != nil {
				return data, fmt.Errorf("failed to get database manager: %w", err)
			}
			// Scoped by source: the same alert name can exist under both a
			// provider source and its *_webhook twin, and only the provider row
			// carries the external_rule_id.
			if err := dbmsLookup.QueryRowAndScan(&externalRuleId,
				"SELECT COALESCE(external_rule_id, '') FROM event_rules WHERE account_id = $1 AND tenant_id = $2 AND alert = $3 AND source = $4",
				eventRequest.AccountID, context.GetSecurityContext().GetTenantId(), eventRequest.Alert, eventRequest.Source); err != nil {
				return data, fmt.Errorf("UpdateEventRule: failed to look up the provider rule id: %w", err)
			}
		}
		if externalRuleId == "" {
			return data, fmt.Errorf("%w: edit: this rule has no id in the provider", ErrOperationUnavailable)
		}
		provider, providerSource := resolveProviderFromSource(eventRequest.Source)
		if _, err := alertrule.UpdateAlertRule(context, provider, providerSource, externalRuleId, alertrule.AlertRuleConfig{
			AccountId:      eventRequest.AccountID,
			Name:           eventRequest.Alert,
			AlertType:      eventRequest.AlertType,
			Query:          eventRequest.Expr,
			Severity:       eventRequest.Severity,
			Duration:       eventRequest.Duration,
			Annotations:    toStringMap(annotations),
			Labels:         toStringMap(labels),
			Enabled:        eventRequest.Enabled,
			ProviderConfig: eventRequest.ProviderConfig,
		}); err != nil {
			return data, fmt.Errorf("failed to update alert rule in %s: %w", provider, err)
		}
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return data, fmt.Errorf("failed to get database manager: %w", err)
	}

	ruleId, ok, err := upsertEventRule(dbms, annotations, labels,
		eventRequest.Alert, eventRequest.Expr, eventRequest.Duration,
		eventRequest.AccountID, context.GetSecurityContext().GetTenantId(),
		eventRequest.Source, eventRequest.Category, eventRequest.Severity, eventRequest.Enabled,
		eventRequest.AlertType, eventRequest.MetricProvider, eventRequest.MetricProviderSource,
		externalRuleId, eventRequest.ProviderConfig,
		// A firing webhook reaches CreateEventRule/UpdateEventRule too, so this
		// path keeps the source-based guard rather than claiming to be a definition.
		false)
	if err != nil {
		return data, err
	}
	context.GetLogger().Info("UpdateEventRule", "rule_id", ruleId)
	data["response"] = ok

	// A partial update (threshold apply, a rule fix from Nubi's plan) sends no
	// playbook fields and must keep the rule's playbook; writing its nil params
	// would store null and silently drop the rule's actions. Empty arrays are an
	// explicit "no actions" from the edit form and still clear it.
	if playbookSent(eventRequest) {
		playbookId, err := upsertAgentPlaybook(dbms,
			eventRequest.AccountID, context.GetSecurityContext().GetTenantId(),
			eventRequest.TriggerParams, eventRequest.ActionParams, eventRequest.Alert, nil)
		if err != nil {
			return data, err
		}
		data["response"] = playbookId != ""
	}

	if kind == TargetPromCR {
		// call async refresh of agent playbooks with a bounded context
		logger := context.GetLogger()
		go func() {
			defer func() {
				if r := recover(); r != nil {
					logger.Error("panic in refreshAgentPlaybooks", "recover", r)
				}
			}()
			ctx, cancel := stdctx.WithTimeout(stdctx.Background(), 30*time.Second)
			defer cancel()
			err := refreshAgentPlaybooks(ctx, logger, eventRequest.AccountID)
			if err != nil {
				logger.Error("failed to refresh agent playbooks", "error", err)
			}
		}()
	}
	return data, nil
}

// toggledRule is an event_rules row as DisableEventRule needs it: the source that
// decides where the rule lives, and enough of the definition to put it back when
// the rule is switched on again.
type toggledRule struct {
	Alert          string
	Source         string
	Expr           string
	Duration       string
	Severity       string
	AlertType      string
	ExternalRuleID *string
	Annotations    map[string]string
	Labels         map[string]string
	ProviderConfig map[string]any
}

// toAlertRuleConfig rebuilds the provider-facing rule definition from the stored
// row, so re-creating on enable produces the same rule the user last saved.
func (r toggledRule) toAlertRuleConfig(accountID string) alertrule.AlertRuleConfig {
	return alertrule.AlertRuleConfig{
		AccountId:      accountID,
		Name:           r.Alert,
		AlertType:      r.AlertType,
		Query:          r.Expr,
		Severity:       r.Severity,
		Duration:       r.Duration,
		Annotations:    r.Annotations,
		Labels:         r.Labels,
		Enabled:        true,
		ProviderConfig: r.ProviderConfig,
	}
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

// unmarshalStringMap reads a jsonb column of string values. Non-string members are
// dropped rather than failing the toggle: annotations and labels are written from
// typed structs, so anything else is data someone put there by hand.
func unmarshalStringMap(raw *string) map[string]string {
	out := map[string]string{}
	if raw == nil || *raw == "" {
		return out
	}
	var generic map[string]any
	if err := json.Unmarshal([]byte(*raw), &generic); err != nil {
		return out
	}
	for k, v := range generic {
		if str, ok := v.(string); ok {
			out[k] = str
		}
	}
	return out
}

func DisableEventRule(context *security.RequestContext, eventRequest DisableEventConfig) (map[string]bool, error) {
	data := make(map[string]bool)

	if context.GetSecurityContext().GetUserId() == "" || context.GetSecurityContext().GetTenantId() == "" {
		return data, fmt.Errorf("unauthorized")
	}

	if !context.GetSecurityContext().CanAccessAccount(eventRequest.AccountID, security.SecurityAccessTypeUpdate) {
		return data, common.ErrorUnauthorized("unauthorized")
	}

	context.GetLogger().Info("DisableEventRule", "data", eventRequest)

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return data, err
	}

	target, err := ResolveRuleTarget(context, eventRequest.Id, ResolveOptions{})
	if err != nil {
		context.GetLogger().Error("eventrule: unable to resolve event rule", "error", err, "id", eventRequest.Id)
		return data, err
	}
	if target.AccountID != eventRequest.AccountID {
		return data, ErrRuleNotFound
	}
	op := "disable"
	if eventRequest.Enable {
		op = "enable"
	}
	// Enabling is offered on the same terms as disabling: it re-creates the rule
	// where it is evaluated, so a source Nudgebee cannot write to gets neither.
	if err := requireOperation(target.Operations.DisableAtSource, op); err != nil {
		return data, err
	}
	rule := target.Rule
	eventSource := rule.Source
	externalRuleId := rule.ExternalRuleID

	// The rule has to exist again wherever it is evaluated, not just be flagged
	// enabled here. Disabling deletes it from that system, so enabling must put it
	// back — otherwise the rule reads as on and never fires.
	if target.Kind == TargetPromCR {
		relayRequest := relay.RelayExecuteRequest{
			NoSinks: true,
			Cache:   false,
			Body: relay.ActionExecuteBody{
				AccountID:  eventRequest.AccountID,
				ActionName: "delete_alert_rule",
				ActionParams: target.AgentLocatorParams(map[string]any{
					// The stored name, never the request's: an empty alert made older
					// agents delete the whole PrometheusRule.
					"alert":     rule.Alert,
					"group":     eventRequest.Group,
					"namespace": eventRequest.Namespace,
				}),
			},
		}
		if eventRequest.Enable {
			// Without this the enable branch fell through to delete_alert_rule and
			// removed the PrometheusRule a second time.
			relayRequest.Body.ActionName = "create_or_replace_alert_rule"
			// With a locator the agent adds the rule back to its own group.
			relayRequest.Body.ActionParams = target.AgentLocatorParams(map[string]any{
				"alert":       rule.Alert,
				"expr":        rule.Expr,
				"duration":    rule.Duration,
				"annotations": rule.Annotations,
				"labels":      rule.Labels,
			})
		}

		if err := executeAgentAction(relayRequest); err != nil {
			return data, err
		}
	}

	// External providers own the rule; keep their copy in step with the toggle.
	if target.Kind == TargetPromRuler || target.Kind == TargetExternal {
		provider, providerSource := resolveProviderFromSource(eventSource)
		switch {
		case eventRequest.Enable:
			result, createErr := alertrule.CreateAlertRule(context, provider, providerSource, rule.toAlertRuleConfig(eventRequest.AccountID))
			if createErr != nil {
				return data, fmt.Errorf("failed to re-create alert rule in %s: %w", provider, createErr)
			}
			// The id can legitimately change (the Cortex ruler keys on the group name,
			// Datadog mints a new monitor id), so store what the provider returned.
			newID := result.ExternalRuleId
			externalRuleId = &newID
			context.GetLogger().Info("DisableEventRule: external rule re-created", "provider", provider, "external_rule_id", newID)
		case externalRuleId != nil && *externalRuleId != "":
			if err := alertrule.DeleteAlertRule(context, provider, providerSource, eventRequest.AccountID, *externalRuleId); err != nil {
				return data, fmt.Errorf("failed to delete alert rule in %s: %w", provider, err)
			}
		}
	}

	// Cloud rules have a native switch (GCP policy enabled, Azure alert enabled);
	// the rule stays defined upstream and the next sync mirrors the new state.
	// SolarWinds has no sync to do that, so a switch that landed with a problem
	// (a result alongside the error) is still recorded before the error is returned.
	var landedErr error
	if provider, ref := target.CloudWriteRef(); provider != "" {
		enable := eventRequest.Enable
		result, err := updateAlertRuleAtSource(context, provider, "user", ref, alertrule.AlertRuleConfig{
			AccountId:  eventRequest.AccountID,
			Name:       rule.Alert,
			AlertType:  rule.AlertType,
			Severity:   rule.Severity,
			Enabled:    enable,
			SetEnabled: &enable,
		})
		if err != nil && result == nil {
			return data, fmt.Errorf("failed to %s alert rule in %s: %w", op, provider, err)
		}
		if err != nil {
			landedErr = fmt.Errorf("the alert rule was %sd in %s, but: %w", op, provider, err)
		}
	}

	var updatedId string
	err = dbms.QueryRowAndScan(&updatedId, `
		UPDATE event_rules SET enabled = $4, external_rule_id = COALESCE($5, external_rule_id), updated_at = now()
		WHERE tenant_id = $1 AND id = $2 AND account_id = $3
		RETURNING id`,
		context.GetSecurityContext().GetTenantId(), eventRequest.Id, eventRequest.AccountID, eventRequest.Enable, externalRuleId,
	)
	if err != nil {
		return data, err
	}
	context.GetLogger().Info("DisableEventRule", "rule_id", updatedId)
	data["response"] = updatedId != ""
	if landedErr != nil {
		return data, landedErr
	}
	return data, nil
}

// updateAlertRuleAtSource is alertrule.UpdateAlertRule, replaceable in tests.
var updateAlertRuleAtSource = alertrule.UpdateAlertRule

func refreshAgentPlaybooks(ctx stdctx.Context, logger *slog.Logger, accountId string) error {
	relayRequest := relay.RelayExecuteRequest{
		NoSinks: true,
		Cache:   false,
		Body: relay.ActionExecuteBody{
			AccountID:    accountId,
			ActionName:   "refresh_playbook",
			ActionParams: map[string]any{},
		},
	}

	// Check context before making the relay call
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}

	_, err := relay.Execute(relayRequest)
	if err != nil {
		return err
	}
	logger.Info("refreshed AgentPlaybooks", "accountId", accountId)
	return nil
}

func ListAlertAgentPlaybook(context *security.RequestContext, request ListAgentPlaybookRequest) ([]map[string]any, error) {
	if !context.GetSecurityContext().IsSuperAdmin() &&
		(context.GetSecurityContext().GetUserId() == "" ||
			context.GetSecurityContext().GetTenantId() == "" ||
			!context.GetSecurityContext().IsTenantAdmin()) {
		return nil, fmt.Errorf("unauthorized")
	}

	if !context.GetSecurityContext().HasAccountAccess(request.CloudAccountId, security.SecurityAccessTypeRead) {
		return nil, fmt.Errorf("account unauthorized")
	}

	context.GetLogger().Info("ListAgentPlaybook", "request", request)

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}

	type agentPlaybookRow struct {
		ActionParams   json.RawMessage `db:"action_params" json:"action_params"`
		AlertName      string          `db:"alert_name" json:"alert_name"`
		CloudAccountId string          `db:"cloud_account_id" json:"cloud_account_id"`
		Source         *string         `db:"source" json:"source"`
		TriggerParams  json.RawMessage `db:"trigger_params" json:"trigger_params"`
		Id             string          `db:"id" json:"id"`
	}

	var rows []agentPlaybookRow
	err = dbms.QueryAndScan(&rows, `
		SELECT action_params, alert_name, cloud_account_id, source, trigger_params, id
		FROM agent_playbook
		WHERE cloud_account_id = $1 AND alert_name = $2`,
		request.CloudAccountId, request.AlertName,
	)
	if err != nil {
		return nil, err
	}

	if len(rows) == 0 {
		return nil, fmt.Errorf("no agent playbook found")
	}

	converted := make([]map[string]any, len(rows))
	for i, row := range rows {
		item := map[string]any{
			"id":               row.Id,
			"alert_name":       row.AlertName,
			"cloud_account_id": row.CloudAccountId,
			"source":           row.Source,
		}
		// Parse JSON fields back to any for downstream compatibility
		var actionParams any
		if err := json.Unmarshal(row.ActionParams, &actionParams); err == nil {
			item["action_params"] = actionParams
		}
		var triggerParams any
		if err := json.Unmarshal(row.TriggerParams, &triggerParams); err == nil {
			item["trigger_params"] = triggerParams
		}
		converted[i] = item
	}
	return converted, nil
}

// isK8sAgentConnected reports whether the account's in-cluster k8s agent is
// currently registered with the relay. Callers use it as a hint to skip
// k8s-agent-dependent actions.
//
// It used to run its own `connection_status IS NOT NULL` query here — a column
// that is never cleared once an agent has connected even once, so clusters last
// seen a year ago still read as connected. relay.AgentConnected tests
// agent.status, the same column the relay routes on, and is the single
// definition shared with the transport that enforces it.
func isK8sAgentConnected(accountId string) bool {
	return relay.AgentConnected(accountId)
}

// IsK8sAgentConnected reports whether the account has a connected in-cluster k8s agent.
// Exported wrapper around isK8sAgentConnected so other packages (e.g. triage's threshold
// apply capability check) can gate agent-dependent writes without duplicating the query.
func IsK8sAgentConnected(accountId string) bool {
	return isK8sAgentConnected(accountId)
}

// Action defines the interface that all playbook actions must implement.
// playbookBudgetExpired reports whether the caller's deadline for this playbook
// run has passed. A zero deadline means unbounded, which is what the inline
// request path uses — only the asynchronous enrichment consumer sets one, so that
// a single event cannot outlive the broker's consumer_timeout.
func playbookBudgetExpired(event playbooks.PlaybookEvent) bool {
	return !event.Deadline.IsZero() && time.Now().After(event.Deadline)
}

func ExecutePlaybook(context *security.RequestContext, accountId string, event playbooks.PlaybookEvent) ([]PlaybookActionExecutionResponse, error) {
	context.GetLogger().Info("eventrule: executing playbook", "event_id", event.EventId, "account_id", accountId, "event_name", event.Name)

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		context.GetLogger().Error("eventrule: failed to get database manager", "error", err)
		return nil, err
	}
	rows := []string{}
	err = dbms.QueryAndScan(&rows, "select action_params::text from agent_playbook where cloud_account_id = $1 and alert_name = $2 and (source IS NULL OR source != 'agent')", accountId, event.AggregationKey)
	if err != nil {
		context.GetLogger().Error("eventrule: failed to query database", "error", err)
	}

	playbooksData := []map[string]map[string]any{}
	for _, row := range rows {
		err = json.Unmarshal([]byte(row), &playbooksData)
		if err != nil {
			return nil, err
		}
	}

	playbookEventContext := playbooks.NewPlaybookActionContext(context.GetSecurityContext().GetTenantId(), accountId, context.GetLogger(), event)

	// Execute each action found in the playbook.
	var executionResults []PlaybookActionExecutionResponse
	outputs := map[string]any{}
	extractedLabels := map[string]map[string]any{}
	executedAction := []string{}

	// Pre-seed extractedLabels with an empty map for every action's output key.
	// A later step's guard often references the extracted labels of an earlier step,
	// e.g. {{ 'service.name' in extracted_labels['signoz_logs_enricher_5'] }}. When the
	// earlier step is skipped (its own `if` is false) its key is never populated, so the
	// subscript resolves to nil and gonja's `in`/getattr panics with "Can't use getattr on
	// None" — failing the whole step before its `if` guard can short-circuit it. Seeding an
	// empty map makes such guards evaluate to false cleanly. Real execution overwrites these.
	for i, actionMap := range playbooksData {
		for actionName := range actionMap {
			extractedLabels[fmt.Sprintf("%s_%d", actionName, i)] = map[string]any{}
		}
	}

	for i, actionMap := range playbooksData {
		for actionName, rawParams := range actionMap {
			// Stop before starting another action once the caller's budget is spent.
			// Returning what we have beats abandoning the run: the caller writes the
			// partial evidence and moves on, instead of a goroutine continuing to
			// hammer cloud-collector and landing results after the event has already
			// been handed to triage.
			if playbookBudgetExpired(event) {
				context.GetLogger().Warn("eventrule: playbook budget exhausted, returning partial results",
					"event_id", event.EventId, "actions_executed", len(executedAction),
					"actions_total", len(playbooksData), "next_action", actionName,
					"deadline", event.Deadline.Format(time.RFC3339))
				common.MetricsPlaybookBudgetExhausted(context.GetContext())
				return executionResults, nil
			}

			action, found := playbooks.GetAction(actionName)
			if !found {
				context.GetLogger().Warn("eventrule: action not found in registry", "actionName", actionName)
				continue
			}
			executedAction = append(executedAction, actionName)
			response := PlaybookActionExecutionResponse{
				Response:        nil,
				Error:           nil,
				ActionCondition: "",
				ActionTitle:     "",
				ActionName:      actionName,
				ActionArgs:      rawParams,
				DurationSeconds: 0,
			}
			context.GetLogger().Info("executing action", "event_id", event.EventId, "actionName", actionName, "title", rawParams["title"])

			// Save original unevaluated rawParams for per-service template re-evaluation
			originalRawParams := make(map[string]any, len(rawParams))
			for k, v := range rawParams {
				originalRawParams[k] = v
			}

			// Check if this step has for_each - if yes, we need to defer template evaluation
			// for parameters that reference {{ item }}, which won't exist until inside the loop
			hasForEachParam := rawParams["for_each"] != nil

			var evaluatedParams map[string]any
			var err error

			if hasForEachParam {
				// Only evaluate control parameters initially
				// Other parameters will be evaluated inside the for_each loop with item context
				controlParams := map[string]any{}
				otherParams := map[string]any{}

				controlKeys := map[string]bool{
					"for_each":                   true,
					"for_each_limit":             true,
					"for_each_on_limit_exceeded": true,
					"if":                         true,
				}

				for k, v := range rawParams {
					if controlKeys[k] {
						controlParams[k] = v
					} else {
						otherParams[k] = v
					}
				}

				// Evaluate only control parameters
				evaluatedControlParams, err := evaluateRawParamsTemplates(controlParams, event, outputs, extractedLabels)
				if err != nil {
					context.GetLogger().Error("eventrule: failed to evaluate control parameters", "actionName", actionName, "error", err)
					response.Error = err
					executionResults = append(executionResults, response)
					continue
				}

				// Merge back: evaluated control params + unevaluated other params
				evaluatedParams = make(map[string]any)
				for k, v := range evaluatedControlParams {
					evaluatedParams[k] = v
				}
				for k, v := range otherParams {
					evaluatedParams[k] = v
				}
			} else {
				// No for_each: evaluate all parameters normally
				evaluatedParams, err = evaluateRawParamsTemplates(rawParams, event, outputs, extractedLabels)
				if err != nil {
					context.GetLogger().Error("eventrule: failed to execute action", "actionName", actionName, "title", rawParams["title"], "error", err)
					response.Error = err
					executionResults = append(executionResults, response)
					continue
				}
			}

			//at this point these are already evaluated using previous step
			if evaluatedParams["if"] != nil {
				switch val := evaluatedParams["if"].(type) {
				case string:
					if !strings.EqualFold(val, "true") {
						continue
					}
				case bool:
					if !val {
						continue
					}
				}
			}

			rawParams = evaluatedParams

			// Check for for_each support
			forEachArray := []any{}
			hasForEach := false
			if forEachExpr, ok := rawParams["for_each"]; ok && forEachExpr != nil {
				hasForEach = true
				// The for_each value could be:
				// 1. Already an array (if passed directly from playbook)
				// 2. A string that is a direct reference path (e.g., "extracted_labels['action_0']['_series']")
				//    In this case, we need to manually extract the value from the context
				switch v := forEachExpr.(type) {
				case []any:
					forEachArray = v
				case string:
					// The string might be:
					// 1. A Python-style list representation from template rendering: "[{'key': 'val'}, ...]"
					// 2. A direct reference that needs resolution

					// Check if it looks like a Python-style list
					if strings.HasPrefix(strings.TrimSpace(v), "[") {
						// Try to convert Python-style dict notation to JSON
						// Replace single quotes with double quotes for JSON compliance
						jsonStr := strings.ReplaceAll(v, "'", "\"")
						var tempArray []any
						if err := json.Unmarshal([]byte(jsonStr), &tempArray); err == nil {
							forEachArray = tempArray
						}
					}

					// If that didn't work, try extracting from extracted_labels directly
					if len(forEachArray) == 0 && strings.Contains(v, "extracted_labels") {
						// Parse simple path like: extracted_labels['action_0']['_series']
						parts := strings.Split(v, "'")
						if len(parts) >= 4 {
							actionKey := parts[1]
							fieldKey := parts[3] // usually '_series'
							if labels, exists := extractedLabels[actionKey]; exists {
								if seriesVal, hasField := labels[fieldKey]; hasField {
									if seriesArray, isArray := seriesVal.([]any); isArray {
										forEachArray = seriesArray
									} else if seriesMapArray, isMapArray := seriesVal.([]map[string]any); isMapArray {
										for _, item := range seriesMapArray {
											forEachArray = append(forEachArray, item)
										}
									}
								}
							}
						}
					}

					// If we still don't have an array, it's an error
					if len(forEachArray) == 0 {
						context.GetLogger().Error("eventrule: for_each template did not resolve to array", "actionName", actionName, "expression", v)
						response.Error = fmt.Errorf("for_each expression '%s' did not resolve to an array", v)
						executionResults = append(executionResults, response)
						continue
					}
				default:
					context.GetLogger().Error("eventrule: for_each must be array or template string", "actionName", actionName, "type", fmt.Sprintf("%T", v))
					response.Error = fmt.Errorf("for_each must be array or template string, got %T", v)
					executionResults = append(executionResults, response)
					continue
				}

				// Get and validate for_each_limit
				forEachLimit := 10 // default limit
				if limitVal, ok := rawParams["for_each_limit"]; ok {
					switch v := limitVal.(type) {
					case float64:
						forEachLimit = int(v)
					case int:
						forEachLimit = v
					}
				}

				// Hard cap at 20
				const maxForEachLimit = 20
				if forEachLimit > maxForEachLimit {
					context.GetLogger().Warn("eventrule: for_each_limit exceeds maximum, capping", "actionName", actionName, "requested", forEachLimit, "max", maxForEachLimit)
					forEachLimit = maxForEachLimit
				}

				// Check if we're truncating
				if len(forEachArray) > forEachLimit {
					onLimitExceeded := "warn" // default behavior
					if val, ok := rawParams["for_each_on_limit_exceeded"].(string); ok {
						onLimitExceeded = val
					}

					switch onLimitExceeded {
					case "error":
						response.Error = fmt.Errorf("for_each array has %d items but limit is %d", len(forEachArray), forEachLimit)
						executionResults = append(executionResults, response)
						continue
					case "warn":
						context.GetLogger().Warn("eventrule: truncating for_each array", "actionName", actionName, "arraySize", len(forEachArray), "limit", forEachLimit)
					}

					forEachArray = forEachArray[:forEachLimit]
				}

				// Remove for_each metadata from params before execution
				delete(rawParams, "for_each")
				delete(rawParams, "for_each_limit")
				delete(rawParams, "for_each_on_limit_exceeded")
			}

			// If no for_each, treat as single execution
			if !hasForEach {
				forEachArray = []any{nil}
			}

			// Execute action for each item in forEachArray
			for forEachIndex, forEachItem := range forEachArray {
				iterationResponse := response // copy base response
				iterationRawParams := make(map[string]any)
				for k, v := range rawParams {
					iterationRawParams[k] = v
				}

				// Re-evaluate templates with "item" context if this is a for_each loop
				if hasForEach {
					var err error
					iterationRawParams, err = evaluateRawParamsTemplatesWithExtraContext(
						iterationRawParams,
						event,
						outputs,
						extractedLabels,
						map[string]any{"item": forEachItem},
					)
					if err != nil {
						context.GetLogger().Error("eventrule: failed to evaluate templates with item context", "actionName", actionName, "error", err)
						iterationResponse.Error = err
						executionResults = append(executionResults, iterationResponse)
						continue
					}
				}

				// remove unnessary params
				if title, ok := iterationRawParams["title"].(string); ok {
					iterationResponse.ActionTitle = title
					delete(iterationRawParams, "title")
				} else if title, ok := iterationRawParams["action_name"].(string); ok {
					iterationResponse.ActionTitle = title
					delete(iterationRawParams, "action_name")
				}
				if condition, ok := iterationRawParams["if"].(string); ok {
					iterationResponse.ActionCondition = condition
					delete(iterationRawParams, "if")
				}

				// Split comma-separated services label for per-service execution
				svcValues := []string{event.Labels["service"]}
				if strings.Contains(event.Labels["service"], ",") {
					svcValues = strings.Split(event.Labels["service"], ",")
					for j := range svcValues {
						svcValues[j] = strings.TrimSpace(svcValues[j])
					}
				}

				pendingLabels := make(map[string]string)
				for svcIdx, svc := range svcValues {
					svcResponse := iterationResponse // copy for this service iteration
					svcParams := iterationRawParams
					execContext := playbookEventContext

					if len(svcValues) > 1 {
						// Build per-service event with cloned labels
						svcEvent := event
						svcLabels := make(map[string]string, len(event.Labels))
						for k, v := range event.Labels {
							svcLabels[k] = v
						}
						svcLabels["service"] = svc
						svcEvent.Labels = svcLabels
						execContext = playbooks.NewPlaybookActionContext(context.GetSecurityContext().GetTenantId(), accountId, context.GetLogger(), svcEvent)

						// Re-evaluate templates from original params with per-service event
						var evalErr error
						if hasForEach {
							svcParams, evalErr = evaluateRawParamsTemplatesWithExtraContext(
								originalRawParams, svcEvent, outputs, extractedLabels,
								map[string]any{"item": forEachItem},
							)
						} else {
							svcParams, evalErr = evaluateRawParamsTemplates(originalRawParams, svcEvent, outputs, extractedLabels)
						}
						if evalErr != nil {
							context.GetLogger().Error("eventrule: failed to evaluate templates for service", "actionName", actionName, "service", svc, "error", evalErr)
							svcResponse.Error = evalErr
							executionResults = append(executionResults, svcResponse)
							continue
						}

						// Check if condition for this service
						if svcParams["if"] != nil {
							skip := false
							switch val := svcParams["if"].(type) {
							case string:
								if !strings.EqualFold(val, "true") {
									skip = true
								}
							case bool:
								if !val {
									skip = true
								}
							}
							if skip {
								continue
							}
						}

						// Remove control/metadata params
						delete(svcParams, "for_each")
						delete(svcParams, "for_each_limit")
						delete(svcParams, "for_each_on_limit_exceeded")

						// Extract title and condition
						if title, ok := svcParams["title"].(string); ok {
							svcResponse.ActionTitle = title
							delete(svcParams, "title")
						} else if title, ok := svcParams["action_name"].(string); ok {
							svcResponse.ActionTitle = title
							delete(svcParams, "action_name")
						}
						if condition, ok := svcParams["if"].(string); ok {
							svcResponse.ActionCondition = condition
							delete(svcParams, "if")
						}
					}

					actionStart := time.Now()
					var result playbooks.PlaybookActionResponse
					err := checkActionScope(accountId, originalRawParams, svcParams)
					if err == nil {
						result, err = action.Execute(execContext, svcParams)
					}
					svcResponse.DurationSeconds = time.Since(actionStart).Seconds()
					if err != nil {
						if strings.Contains(err.Error(), "agent not connected") {
							context.GetLogger().Warn("eventrule: action skipped or failed due to disconnected agent", "event_id", event.EventId, "actionName", actionName, "forEachIndex", forEachIndex, "service", svc, "error", err)
						} else {
							context.GetLogger().Error("eventrule: failed to execute action", "event_id", event.EventId, "actionName", actionName, "forEachIndex", forEachIndex, "service", svc, "error", err)
						}
						svcResponse.Error = err
					} else {
						svcResponse.Response = result
					}

					// Generate output key with for_each index if applicable
					outputKey := svcResponse.ActionName + fmt.Sprintf("_%d", i)
					if hasForEach {
						outputKey = outputKey + fmt.Sprintf("_%d", forEachIndex)
					}
					if len(svcValues) > 1 {
						outputKey = outputKey + fmt.Sprintf("_%d", svcIdx)
					}

					outputs[outputKey] = result
					extractedLabels[outputKey] = map[string]any{}
					if result != nil {
						// add in default labels as well extractedLabels
						if k, ok := result.(playbooks.PlaybookActionResponseLabelExtractor); ok {
							extractedActionLabels := k.ExtractLabels()
							if extractedActionLabels == nil {
								extractedActionLabels = map[string]any{}
							}
							extractedLabels[outputKey] = extractedActionLabels
							for k, v := range extractedActionLabels {
								if v == nil {
									continue
								}
								if _, ok := event.Labels[k]; ok {
									continue
								}
								if k == "instance" {
									// special handling for instance label to extract last part after /
									if vStr, ok := v.(string); ok && strings.Contains(vStr, "/") {
										pendingLabels[k] = path.Base(vStr)
										continue
									}
								}
								// _series holds every matched Prometheus series — an internal structure used
								// only by playbook for_each templates (resolved from extractedLabels, not from
								// event.Labels). It must never be merged onto the event: stringified it is
								// hundreds of KB and rode into the RCA prompt on every planner iteration.
								if k == "_series" {
									continue
								}
								switch v := v.(type) {
								case string:
									pendingLabels[k] = v
								default:
									pendingLabels[k] = fmt.Sprintf("%v", v)
								}
							}
						}

					}

					if svcResponse.ActionTitle == "" && svcResponse.Response != nil && svcResponse.Response.GetAdditionalInfo() != nil {
						if title, ok := svcResponse.Response.GetAdditionalInfo()["title"]; ok && title != nil {
							if titleStr, ok := title.(string); ok && titleStr != "" {
								svcResponse.ActionTitle = titleStr
							}
						}
					}

					if svcResponse.ActionTitle != "" {
						outputs[svcResponse.ActionTitle] = outputs[outputKey]
						extractedLabels[svcResponse.ActionTitle] = extractedLabels[outputKey]
					}

					executionResults = append(executionResults, svcResponse)
				}
				// Merge pending labels into event.Labels after all services have executed
				for k, v := range pendingLabels {
					if _, ok := event.Labels[k]; !ok {
						event.Labels[k] = v
					}
				}
			}

			// After for_each loop completes, aggregate all extracted labels
			// This allows subsequent steps to reference all extracted values at once
			// Example: {{ extracted_labels['signoz_logs_enricher_6']['_all_extracted']['task_id'] }}
			if hasForEach && len(forEachArray) > 0 {
				baseOutputKey := response.ActionName + fmt.Sprintf("_%d", i)
				aggregatedLabels := make(map[string][]any)

				// Collect all extracted labels from all iterations
				for forEachIndex := range forEachArray {
					iterationKey := baseOutputKey + fmt.Sprintf("_%d", forEachIndex)
					if labels, exists := extractedLabels[iterationKey]; exists {
						for labelKey, labelValue := range labels {
							// Skip the _series key itself to avoid duplication
							if labelKey == "_series" {
								continue
							}
							if aggregatedLabels[labelKey] == nil {
								aggregatedLabels[labelKey] = make([]any, 0)
							}

							// Flatten arrays: if labelValue is an array, add each element individually
							// This handles the case where label extractors now return arrays of values
							if labelValueArray, ok := labelValue.([]any); ok {
								for _, v := range labelValueArray {
									if v != nil && v != "" {
										// Check for duplicates before adding using deep equality
										// This handles complex types like maps and slices
										isDuplicate := false
										for _, existing := range aggregatedLabels[labelKey] {
											if reflect.DeepEqual(existing, v) {
												isDuplicate = true
												break
											}
										}
										if !isDuplicate {
											aggregatedLabels[labelKey] = append(aggregatedLabels[labelKey], v)
										}
									}
								}
							} else if labelValue != nil && labelValue != "" {
								// For non-array values, add directly (backward compatibility)
								aggregatedLabels[labelKey] = append(aggregatedLabels[labelKey], labelValue)
							}
						}
					}
				}

				// Store aggregated labels in the base output key (without iteration index)
				// with a special _all_extracted field
				if extractedLabels[baseOutputKey] == nil {
					extractedLabels[baseOutputKey] = make(map[string]any)
				}
				extractedLabels[baseOutputKey]["_all_extracted"] = aggregatedLabels

				// Build detailed logging info showing value counts per key
				aggregatedDetails := make(map[string]int)
				for key, values := range aggregatedLabels {
					aggregatedDetails[key] = len(values)
				}

				context.GetLogger().Info("eventrule: aggregated for_each labels",
					"actionName", actionName,
					"iterations", len(forEachArray),
					"aggregatedKeys", len(aggregatedLabels),
					"valueCounts", aggregatedDetails)
			}
		}
	}

	// Check if any log-related action already ran in the playbook.
	hasLogAction := false
	for _, name := range executedAction {
		if logActions[name] {
			hasLogAction = true
			break
		}
	}

	// Build skip set from pre-existing evidence (e.g. agent-provided enrichment).
	// Maps agent action names to their server-side equivalents so we don't
	// re-run enrichment that the agent already performed.
	skipActions := map[string]bool{}
	for actionName := range event.ExistingEvidenceActions {
		skipActions[actionName] = true
		if serverActions, ok := agentToServerActionMap[actionName]; ok {
			for _, sa := range serverActions {
				skipActions[sa] = true
			}
		}
	}

	// Also mark log action as already executed if agent evidence covers it
	if !hasLogAction {
		for action := range skipActions {
			if logActions[action] {
				hasLogAction = true
				break
			}
		}
	}

	// Pre-flight: k8s_*-prefixed actions require a connected agent. For cloud-only
	// accounts (ECS, RDS, etc.) with no agent registered, these always fail with
	// "agent not connected" — skip them up-front to avoid per-action relay round-trips
	// and noisy error logs. (Cannot call account.GetAgentConnectionDetails here due to
	// an import cycle eventrule -> account -> adapter -> llm -> tenant -> eventrule.)
	k8sAgentAvailable := isK8sAgentConnected(accountId)

	// Some implementations are registered under more than one action name (e.g.
	// cloud_metrics is a legacy alias of cloud_list_metrics, kept because
	// playbooks and event rules in the DB still reference it). Auto-discovery
	// enumerates names, so without this both aliases pass CanAutoExecute, both
	// run, and the event ends up with byte-identical duplicate evidence.
	// AutoExecute never sees the action name, so one run per implementation is
	// equivalent — except where the same type is registered under several names
	// with different configuration, which PlaybookActionVariant reports.
	executedImpls := make(map[ActionImplKey]bool)
	for _, actionName := range executedAction {
		if action, found := playbooks.GetAction(actionName); found {
			executedImpls[ImplKeyOf(action)] = true
		}
	}

	//run auto discovery actions
	for _, actionName := range playbooks.ListActions() {
		// Same deadline as the configured actions above: the event is handed on
		// with what was collected so far rather than waiting on more cloud
		// round-trips (CanAutoExecute itself may look things up).
		if playbookBudgetExpired(event) {
			context.GetLogger().Warn("eventrule: playbook budget exhausted, skipping remaining auto actions",
				"event_id", event.EventId, "next_action", actionName,
				"deadline", event.Deadline.Format(time.RFC3339))
			common.MetricsPlaybookBudgetExhausted(context.GetContext())
			break
		}
		if slices.Contains(executedAction, actionName) {
			continue
		}
		// Skip k8s-agent-dependent actions when the account has no connected agent,
		// unless the action has opted out because it no longer needs one (see
		// playbooks.PlaybookActionAgentOptional).
		if !k8sAgentAvailable && strings.HasPrefix(actionName, "k8s_") && !actionRunsWithoutAgent(actionName) {
			continue
		}
		// Skip any log action if another log action already ran — avoids duplicate log collection
		if logActions[actionName] && hasLogAction {
			continue
		}
		// Skip actions where equivalent agent evidence already exists
		if skipActions[actionName] {
			context.GetLogger().Info("eventrule: skipping auto action (agent evidence exists)", "actionName", actionName)
			continue
		}
		action, found := playbooks.GetAction(actionName)
		if !found {
			continue
		}
		autoAction, ok := action.(playbooks.PlaybookAutoAction)
		if !ok {
			continue
		}
		implKey := ImplKeyOf(action)
		if executedImpls[implKey] {
			context.GetLogger().Info("eventrule: skipping auto action (same implementation already ran under another name)", "actionName", actionName)
			continue
		}
		if autoAction.CanAutoExecute(playbookEventContext) {
			executedImpls[implKey] = true
			result, err := autoAction.AutoExecute(playbookEventContext)
			if err != nil {
				context.GetLogger().Warn("eventrule: failed to execute auto action", "actionName", actionName, "error", err)
				continue
			}
			executionResults = append(executionResults, PlaybookActionExecutionResponse{
				Response:        result,
				Error:           nil,
				ActionCondition: "",
				ActionTitle:     "",
				ActionName:      actionName,
				ActionArgs:      map[string]any{},
			})

			// Mark log action as executed so subsequent log actions are skipped.
			// Only a response counts: these actions are mutually exclusive, so an
			// agent attempt that came back with nothing used to close the category
			// and the account's configured source (Loki, SigNoz, CloudWatch) was
			// never asked, leaving the event with no logs at all.
			if logActions[actionName] && result != nil {
				hasLogAction = true
			}

			if result != nil {
				// add in default labels as well extractedLabels
				if k, ok := result.(playbooks.PlaybookActionResponseLabelExtractor); ok {
					extractedActionLabels := k.ExtractLabels()
					if extractedActionLabels == nil {
						extractedActionLabels = map[string]any{}
					}
					for k, v := range extractedActionLabels {
						if v == nil {
							continue
						}
						if _, ok := event.Labels[k]; ok {
							continue
						}
						// _series holds every matched Prometheus series — an internal structure used
						// only by playbook for_each templates (resolved from extractedLabels, not from
						// event.Labels). It must never be merged onto the event: stringified it is
						// hundreds of KB and rode into the RCA prompt on every planner iteration.
						if k == "_series" {
							continue
						}
						switch v := v.(type) {
						case string:
							event.Labels[k] = v
						default:
							event.Labels[k] = fmt.Sprintf("%v", v)
						}
					}
				}

			}
		}
	}

	return executionResults, nil
}

func evaluateRawParamsTemplates(rawParams map[string]any, event playbooks.PlaybookEvent, outputs map[string]any, extractedLabels map[string]map[string]any) (map[string]any, error) {
	return evaluateRawParamsTemplatesWithExtraContext(rawParams, event, outputs, extractedLabels, nil)
}

// evaluateRawParamsTemplatesWithExtraContext renders each string in the
// params, at any depth, as a template of its own. Keys are never rendered, and
// what a template outputs stays inside its own value: it cannot add, rename or
// replace a parameter, so an alert label cannot set account_id.
func evaluateRawParamsTemplatesWithExtraContext(rawParams map[string]any, event playbooks.PlaybookEvent, outputs map[string]any, extractedLabels map[string]map[string]any, extraContext map[string]any) (map[string]any, error) {
	// Round-trip through JSON first so values reach the templates, and the
	// actions, as the same JSON types (numbers as float64, lists as []any) as
	// when the params were rendered as one JSON document.
	encoded, err := json.Marshal(rawParams)
	if err != nil {
		return nil, err
	}
	var params map[string]any
	if err := json.Unmarshal(encoded, &params); err != nil {
		return nil, err
	}

	templateCtx := gonja.Context{
		"alert": map[string]any{
			"labels":      event.Labels,
			"annotations": event.Annotations,
			"name":        event.Name,
		},
		"labels":           event.Labels,
		"extracted_labels": extractedLabels,
		"annotations":      event.Annotations,
		"outputs":          outputs,
	}

	// Add extra context variables (e.g., "item" for for_each loops)
	for k, v := range extraContext {
		templateCtx[k] = v
	}

	rendered, err := renderParamTemplates(params, templateCtx)
	if err != nil {
		return nil, err
	}
	updatedParams, _ := rendered.(map[string]any)

	// Post-process: automatically parse JSON strings back to their actual types
	// This handles values that were serialized with |tojson filter
	updatedParams = parseJSONStrings(updatedParams)

	return updatedParams, nil
}

// templateEnd follows each template while it renders. Gonja drops one trailing
// newline from its output; with the marker after it, nothing is dropped, as when
// a string's closing quote followed it in the JSON document.
const templateEnd = "\x00"

// renderParamTemplates renders the strings in v, walking maps and lists. A
// string with no template markup is returned as it is.
func renderParamTemplates(v any, ctx gonja.Context) (any, error) {
	switch t := v.(type) {
	case string:
		if !strings.Contains(t, "{{") && !strings.Contains(t, "{%") && !strings.Contains(t, "{#") {
			return t, nil
		}
		tpl, err := gonjasafe.FromString(t + templateEnd)
		if err != nil {
			return nil, err
		}
		out, err := tpl.Execute(ctx)
		if err != nil {
			return nil, err
		}
		return strings.TrimSuffix(out, templateEnd), nil
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, item := range t {
			r, err := renderParamTemplates(item, ctx)
			if err != nil {
				return nil, err
			}
			out[k] = r
		}
		return out, nil
	case []any:
		out := make([]any, len(t))
		for i, item := range t {
			r, err := renderParamTemplates(item, ctx)
			if err != nil {
				return nil, err
			}
			out[i] = r
		}
		return out, nil
	default:
		return v, nil
	}
}

// parseJSONStrings recursively parses string values that are valid JSON
// into their actual types (arrays, objects, etc.)
func parseJSONStrings(params map[string]any) map[string]any {
	result := make(map[string]any)
	for key, value := range params {
		switch v := value.(type) {
		case string:
			// Try to parse as JSON ONLY for arrays and objects (from |tojson filter)
			// Don't parse primitive values to avoid converting "404" -> 404 (number)
			if len(v) > 0 {
				firstChar := v[0]
				// Only parse JSON arrays and objects
				if firstChar == '[' || firstChar == '{' {
					var parsed any
					if err := json.Unmarshal([]byte(v), &parsed); err == nil {
						result[key] = parsed
					} else {
						result[key] = value
					}
				} else {
					result[key] = value
				}
			} else {
				result[key] = value
			}
		case map[string]any:
			// Recursively process nested maps
			result[key] = parseJSONStrings(v)
		case []any:
			// Recursively process arrays
			arr := make([]any, len(v))
			for i, item := range v {
				if itemMap, ok := item.(map[string]any); ok {
					arr[i] = parseJSONStrings(itemMap)
				} else if itemStr, ok := item.(string); ok {
					// Try to parse array items that are JSON strings (only arrays/objects)
					if len(itemStr) > 0 {
						firstChar := itemStr[0]
						if firstChar == '[' || firstChar == '{' {
							var parsed any
							if err := json.Unmarshal([]byte(itemStr), &parsed); err == nil {
								arr[i] = parsed
							} else {
								arr[i] = item
							}
						} else {
							arr[i] = item
						}
					} else {
						arr[i] = item
					}
				} else {
					arr[i] = item
				}
			}
			result[key] = arr
		default:
			result[key] = value
		}
	}
	return result
}

// NarrowSeverity maps a free-form severity onto the two values
// event_rule_severity holds. event_rules.severity is foreign-keyed to that
// table, so anything else fails the insert with 23503.
func NarrowSeverity(severity string) string {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "critical", "high":
		return "critical"
	default:
		return "warning"
	}
}

// narrowLabelsSeverity narrows labels["severity"] in a marshalled labels object,
// leaving the JSON untouched when it has no string severity.
func narrowLabelsSeverity(labelsJSON []byte) []byte {
	var m map[string]any
	if err := json.Unmarshal(labelsJSON, &m); err != nil {
		return labelsJSON
	}
	sev, ok := m["severity"].(string)
	if !ok {
		return labelsJSON
	}
	m["severity"] = NarrowSeverity(sev)
	out, err := json.Marshal(m)
	if err != nil {
		return labelsJSON
	}
	return out
}

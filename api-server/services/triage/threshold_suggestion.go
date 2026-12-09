package triage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"nudgebee/services/cloud"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/security"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jmoiron/sqlx"
	"github.com/prometheus/prometheus/promql/parser"
)

// Supported sources for threshold suggestions
var thresholdSuggestionSources = map[string]bool{
	"AWS_CloudWatch_Alarm":  true,
	"azure_monitor_webhook": true,
	"Azure_Monitor_Alert":   true,
	"prometheus":            true,
	// Alertmanager posting to the public webhook: how a Prometheus connected
	// without an agent delivers. Same labels (alertname, fingerprint) as the
	// agent-delivered events, so it shares every prometheus branch below.
	"prometheus_alertmanager_webhook": true,
	"GCP_Metric_Alert":                true,
	"pagerduty_webhook":               true,
}

// gcpMetricTypeRegex extracts metric.type from GCP monitoring filter strings
var gcpMetricTypeRegex = regexp.MustCompile(`metric\.type\s*=\s*"([^"]+)"`)

// promQLParser is a shared, stateless PromQL parser. ParseExpr builds a fresh
// internal parser per call, so one package-level instance is concurrency-safe
// and avoids per-call allocations.
var promQLParser = parser.NewParser(parser.Options{})

// GetThresholdSuggestion analyzes an alert event and suggests a threshold adjustment
func GetThresholdSuggestion(ctx context.Context, db *sqlx.DB, ev models.Event, tenantID string, fetchSeries PromQLRangeSeries) ThresholdSuggestionResponse {
	source := ""
	if ev.Source != nil {
		source = *ev.Source
	}

	if !thresholdSuggestionSources[source] {
		return ThresholdSuggestionResponse{
			Available: false,
			Source:    source,
			Error:     "threshold suggestions not supported for source: " + source,
		}
	}

	// Events-table-only quality analysis runs before the alert-definition extraction gate,
	// so rules whose definition can't be parsed (e.g. Azure activity-log / scheduled-query
	// rules with no fetchable metric) still get a health verdict on the response.
	accountID := ""
	if ev.CloudAccountId != nil {
		accountID = *ev.CloudAccountId
	}
	labels := GetLabelsMap(ev)
	alertRuleKey := ExtractAlertRuleKey(source, labels)
	var alertQuality *AlertQualityScore
	if alertRuleKey != "" {
		alertQuality = computeAlertQuality(ctx, db, source, alertRuleKey, accountID, tenantID)
	}
	firingAnalysis := getFiringAnalysisForEvent(ctx, db, ev, source, accountID, tenantID)

	// Extract alert definition based on source
	var alertDef *AlertDefinition
	var err error

	switch source {
	case "AWS_CloudWatch_Alarm":
		alertDef, err = extractAWSAlertDefinition(ctx, db, ev)
	case "azure_monitor_webhook", "Azure_Monitor_Alert":
		alertDef, err = extractAzureAlertDefinition(ctx, db, ev)
	case "prometheus", "prometheus_alertmanager_webhook":
		alertDef, err = extractPrometheusAlertDefinition(ctx, db, ev)
	case "GCP_Metric_Alert":
		alertDef, err = extractGCPAlertDefinition(ctx, db, ev)
	case "pagerduty_webhook":
		alertDef, err = extractPagerDutyAlertDefinition(ctx, db, ev)
	}

	if err != nil || alertDef == nil {
		errMsg := "failed to extract alert definition"
		if err != nil {
			errMsg = err.Error()
		}
		ruleWait, waitKnown := lookupRuleWait(ctx, db, source, labels, accountID)
		return ThresholdSuggestionResponse{
			Available:      false,
			Source:         source,
			FiringAnalysis: firingAnalysis,
			AlertQuality:   alertQuality,
			Error:          errMsg,
			cause:          err,
			wait:           suggestWait(alertQuality, ruleWait, waitKnown),
		}
	}

	// --- Eligibility gate ---
	// Check whether this alert type is eligible for threshold tuning at all,
	// before doing expensive metric queries and computation.
	if reason := checkThresholdEligibility(alertDef); reason != "" {
		notEligible := &ThresholdSuggestion{
			RecommendationType: "not_eligible",
			Reason:             reason,
			SuggestedThreshold: alertDef.CurrentThreshold,
			Confidence:         "low",
		}
		// A rule with no threshold to tune can still be made to wait longer.
		offerWait(notEligible, alertDef, alertQuality)
		notEligible.RecommendationLabel = recommendationLabel(notEligible.RecommendationType)
		return ThresholdSuggestionResponse{
			Available:       true,
			Source:          source,
			AlertDefinition: alertDef,
			FiringAnalysis:  firingAnalysis,
			AlertQuality:    alertQuality,
			Suggestion:      notEligible,
		}
	}

	// Fetch metric history from source API. A fetch that failed is not "no data": the store did
	// not answer, so nothing is known about the metric and no verdict is derived this run.
	metricHistory, fetchErr := fetchMetricHistory(ctx, ev, alertDef, tenantID, fetchSeries)
	if fetchErr != nil {
		// The fetcher has logged the technical error (it can carry the store's address); the
		// response, which reaches the browser, says only what happened. Wait-time advice needs no
		// metric, so it is still worked out.
		current, known := currentWait(alertDef)
		return ThresholdSuggestionResponse{
			Available:       true,
			Source:          source,
			AlertDefinition: alertDef,
			FiringAnalysis:  firingAnalysis,
			AlertQuality:    alertQuality,
			Error:           plainReason(fetchErr),
			cause:           fetchErr,
			wait:            suggestWait(alertQuality, current, known),
		}
	}

	// Compute suggestion. Prefer the baseline-fidelity path — segment the history into off-alert
	// vs firing windows and diagnose deterministically — and fall back to the legacy statistical
	// tuner only when it can't apply (no history, unknown operator, threshold 0).
	fingerprint := ""
	if ev.Fingerprint != nil {
		fingerprint = *ev.Fingerprint
	}
	intervals := fetchFiringIntervals(ctx, db, source, alertRuleKey, fingerprint, accountID, tenantID)
	suggestion, handledByBaseline := diagnoseWithBaseline(alertDef, metricHistory, intervals, alertQuality)
	if !handledByBaseline {
		suggestion = computeSuggestion(alertDef, metricHistory, firingAnalysis, alertQuality)
	}

	// If no suggestion could be computed, provide a specific error instead of the generic "no suggestion available"
	var computeError string
	var computeCause error
	if suggestion == nil {
		noMetricData := metricHistory == nil || len(metricHistory.Values) == 0
		noFiringData := firingAnalysis == nil || len(firingAnalysis.MetricValuesAtFiring) == 0
		if noMetricData && noFiringData {
			computeError = fmt.Sprintf("metric query returned no data for %q (service: %s, account: %s)", alertDef.MetricName, source, accountID)
			computeCause = errMetricUnavailable
		} else if noMetricData {
			computeError = fmt.Sprintf("metric query returned no data for %q but firing analysis available — insufficient data for suggestion", alertDef.MetricName)
			computeCause = errMetricUnavailable
		}
	}

	// Safety checks, and the rule for what a suggestion may carry (a new value only on a tuning).
	finalizeSuggestion(suggestion, alertDef, alertQuality, metricHistory)
	// Wait-time advice stands on firing history, so it is offered wherever the metric-based verdict
	// changes nothing.
	offerWait(suggestion, alertDef, alertQuality)
	var wait *waitAdvice
	if suggestion != nil {
		suggestion.RecommendationLabel = recommendationLabel(suggestion.RecommendationType)
		if metricHistory != nil {
			suggestion.MeasuredOn = describeSeries(metricHistory.Labels)
			suggestion.MeasuredOnOther = metricHistory.otherInstance
		}
	} else {
		current, known := currentWait(alertDef)
		wait = suggestWait(alertQuality, current, known)
	}

	queryMeta := buildQueryMetadata(source, labels, alertDef)

	return ThresholdSuggestionResponse{
		Available:       true,
		Source:          source,
		AlertDefinition: alertDef,
		FiringAnalysis:  firingAnalysis,
		MetricHistory:   metricHistory,
		Suggestion:      suggestion,
		AlertQuality:    alertQuality,
		QueryMetadata:   queryMeta,
		Error:           computeError,
		cause:           computeCause,
		wait:            wait,
	}
}

// extractAWSAlertDefinition extracts the alert definition from AWS CloudWatch alarm labels and evidences
func extractAWSAlertDefinition(ctx context.Context, db *sqlx.DB, ev models.Event) (*AlertDefinition, error) {
	labels := GetLabelsMap(ev)
	if labels == nil {
		return nil, fmt.Errorf("event has no labels")
	}

	metricName, _ := labels["aws_event_metric_name"].(string)
	if metricName == "" {
		return nil, fmt.Errorf("missing aws_event_metric_name label")
	}

	namespace, _ := labels["aws_event_metric_namespace"].(string)
	statistic, _ := labels["aws_event_metric_statistic"].(string)
	alarmName, _ := labels["aws_event_name"].(string)
	alarmARN, _ := labels["aws_event_arn"].(string)

	// Parse threshold from label
	thresholdStr, _ := labels["aws_event_threshold"].(string)
	threshold, err := strconv.ParseFloat(thresholdStr, 64)
	if err != nil {
		return nil, fmt.Errorf("%w: invalid or missing aws_event_threshold: %q", errThresholdUnreadable, thresholdStr)
	}

	alertDef := &AlertDefinition{
		MetricName:       metricName,
		MetricNamespace:  namespace,
		CurrentThreshold: threshold,
		Aggregation:      statistic,
		AlarmName:        alarmName,
		AlarmARN:         alarmARN,
	}

	// Extract ComparisonOperator, Period, EvaluationPeriods from evidences
	extractAWSEvidenceFields(ctx, db, ev.Id, alertDef)

	// A pushed alarm carries the threshold and period it fired with, but not its
	// operator or evaluation periods. Those come from the alarm's synced rule.
	if alertDef.Operator == "" && labels["aws_event_type"] == awsAlarmStateChangeType {
		if err := fillFromSyncedAlarm(ctx, db, ev, alertDef); err != nil {
			return nil, err
		}
	}

	return alertDef, nil
}

// awsAlarmStateChangeType is the aws_event_type label of an alarm the push
// delivered; a polled alarm has no such label.
const awsAlarmStateChangeType = "CloudWatch Alarm State Change"

// syncedAlarm is the part of a synced CloudWatch alarm (event_rules.expr, the
// alarm as DescribeAlarms returned it) that alert tuning reads.
type syncedAlarm struct {
	AlarmArn           string   `json:"AlarmArn"`
	ComparisonOperator string   `json:"ComparisonOperator"`
	Threshold          *float64 `json:"Threshold"`
	EvaluationPeriods  *int     `json:"EvaluationPeriods"`
	Period             *int     `json:"Period"`
}

// fillFromSyncedAlarm completes a pushed alarm's definition from its synced rule.
// Rules are keyed by alarm name and refreshed daily, so a rule can hold another
// region's alarm of the same name, or a definition changed since the sync. A
// suggestion computed from either would be applied to the wrong alarm, so the
// rule is used only when its stored alarm has the event's ARN and the threshold
// the alarm fired with.
func fillFromSyncedAlarm(ctx context.Context, db *sqlx.DB, ev models.Event, alertDef *AlertDefinition) error {
	if ev.CloudAccountId == nil || alertDef.AlarmName == "" || alertDef.AlarmARN == "" {
		return fmt.Errorf("%w: pushed alarm without account, name or ARN", errRuleNotFound)
	}
	var exprs []string
	if err := db.SelectContext(ctx, &exprs, `
		SELECT expr FROM event_rules
		WHERE account_id = $1 AND alert = $2 AND source = 'AWS_CloudWatch_Alarm' AND COALESCE(expr, '') <> ''`,
		*ev.CloudAccountId, alertDef.AlarmName); err != nil {
		return ruleLookupError("alarm "+alertDef.AlarmName, err)
	}
	return applySyncedAlarm(exprs, alertDef)
}

// applySyncedAlarm takes the operator and evaluation periods (and the period,
// when the event has none) from the stored alarm that is provably the event's.
func applySyncedAlarm(exprs []string, alertDef *AlertDefinition) error {
	for _, expr := range exprs {
		var alarm syncedAlarm
		if json.Unmarshal([]byte(expr), &alarm) != nil || alarm.AlarmArn != alertDef.AlarmARN {
			continue
		}
		if alarm.Threshold == nil || !sameThreshold(*alarm.Threshold, alertDef.CurrentThreshold) {
			return fmt.Errorf("%w: synced alarm %s has a different threshold than the firing", errThresholdUnreadable, alertDef.AlarmARN)
		}
		if alarm.ComparisonOperator == "" {
			return fmt.Errorf("%w: synced alarm %s has no comparison operator", errThresholdUnreadable, alertDef.AlarmARN)
		}
		alertDef.Operator = alarm.ComparisonOperator
		if alarm.EvaluationPeriods != nil {
			alertDef.EvaluationPeriods = *alarm.EvaluationPeriods
		}
		if alertDef.Period == 0 && alarm.Period != nil {
			alertDef.Period = *alarm.Period
		}
		return nil
	}
	return fmt.Errorf("%w: no synced alarm with ARN %s", errRuleNotFound, alertDef.AlarmARN)
}

// sameThreshold compares a stored threshold with a fired one. They reach us
// through different formats (the rule's label is "80.000000", the push sends 80),
// so equality is numeric with a relative tolerance.
func sameThreshold(a, b float64) bool {
	return math.Abs(a-b) <= 1e-9*math.Max(1, math.Max(math.Abs(a), math.Abs(b)))
}

// extractAWSEvidenceFields parses the raw CloudWatch alarm JSON from evidences[0].
// CloudWatch alarm payloads use camelCase keys (comparisonOperator/period/evaluationPeriods); some
// shapes use PascalCase — read both. Without this the operator was left blank, so every AWS alarm
// bypassed the baseline-fidelity engine and fell back to the legacy path.
func extractAWSEvidenceFields(ctx context.Context, db *sqlx.DB, eventID string, alertDef *AlertDefinition) {
	ev, ok := getEvidenceRawEvent(ctx, db, eventID)
	if !ok {
		return
	}
	if op := evString(ev, "comparisonOperator", "ComparisonOperator"); op != "" {
		alertDef.Operator = op // e.g. "GreaterThanThreshold" — isGreaterThanOperator handles the raw form
	}
	if p, ok := evInt(ev, "period", "Period"); ok {
		alertDef.Period = p
	}
	if e, ok := evInt(ev, "evaluationPeriods", "EvaluationPeriods"); ok {
		alertDef.EvaluationPeriods = e
	}
}

// evString returns the first key present as a non-empty string.
func evString(m map[string]interface{}, keys ...string) string {
	for _, k := range keys {
		if s, ok := m[k].(string); ok && s != "" {
			return s
		}
	}
	return ""
}

// evInt returns the first key present as an int, accepting either a JSON number or a numeric string.
func evInt(m map[string]interface{}, keys ...string) (int, bool) {
	for _, k := range keys {
		switch v := m[k].(type) {
		case float64:
			return int(v), true
		case string:
			if n, err := strconv.Atoi(v); err == nil {
				return n, true
			}
		}
	}
	return 0, false
}

// getEvidenceRawEvent fetches evidences for an event and returns the raw event data (evidences[0])
func getEvidenceRawEvent(ctx context.Context, db *sqlx.DB, eventID string) (map[string]interface{}, bool) {
	var evidencesJSON string
	err := db.GetContext(ctx, &evidencesJSON,
		"SELECT evidences FROM events WHERE id = $1", eventID)
	if err != nil {
		slog.WarnContext(ctx, "threshold_suggestion: failed to get evidences", "event_id", eventID, "error", err)
		return nil, false
	}

	var evidences []interface{}
	if err := json.Unmarshal([]byte(evidencesJSON), &evidences); err != nil {
		return nil, false
	}

	if len(evidences) == 0 {
		return nil, false
	}

	// evidences[0] is the Raw Event containing the full CloudWatch alarm definition
	firstEvidence, ok := evidences[0].(map[string]interface{})
	if !ok {
		return nil, false
	}

	// The raw event data is in the "data" field — may be an object or a JSON string
	switch data := firstEvidence["data"].(type) {
	case map[string]interface{}:
		return data, true
	case string:
		var parsed map[string]interface{}
		if err := json.Unmarshal([]byte(data), &parsed); err == nil {
			return parsed, true
		}
	}

	// Fallback: the evidence itself might be the data
	return firstEvidence, true
}

// extractAzureAlertDefinition extracts the alert definition from Azure Monitor labels.
// Handles two label formats:
//   - azure_alert_criteria (majority, 1130+ events): allOf at top level
//   - azure_alert_context (37 events, webhook format): condition.allOf nested
//
// Falls back to event_rules.expr if labels don't contain criteria data.
func extractAzureAlertDefinition(ctx context.Context, db *sqlx.DB, ev models.Event) (*AlertDefinition, error) {
	labels := GetLabelsMap(ev)
	if labels == nil {
		return nil, fmt.Errorf("event has no labels")
	}

	metricCond, err := extractAzureMetricCondition(labels)
	if err != nil {
		// Fallback: try event_rules.expr for criteria data
		metricCond, err = extractAzureMetricConditionFromRules(ctx, db, ev, labels)
		if err != nil {
			return nil, err
		}
	}

	// Detect Log Analytics / Scheduled Query Rules alerts — these use a KQL query
	// instead of a metric name and are not supported for threshold tuning.
	// Also detect metricMeasureColumn which is another Log Analytics indicator.
	if query, hasQuery := metricCond["query"].(string); hasQuery && query != "" {
		return nil, fmt.Errorf("azure Log Analytics (Scheduled Query Rules) alerts are not supported for threshold tuning — they use KQL queries, not metric thresholds")
	}
	if _, hasMeasureCol := metricCond["metricMeasureColumn"].(string); hasMeasureCol {
		if _, hasMetric := metricCond["metricName"].(string); !hasMetric {
			return nil, fmt.Errorf("azure Log Analytics alert detected (has metricMeasureColumn but no metricName) — not supported for threshold tuning")
		}
	}

	metricName, ok := metricCond["metricName"].(string)
	if !ok || metricName == "" {
		return nil, fmt.Errorf("metricName not found in alert criteria")
	}

	threshold, ok := metricCond["threshold"].(float64)
	if !ok {
		return nil, fmt.Errorf("%w: threshold not found or not a number in alert criteria", errThresholdUnreadable)
	}

	operator, _ := metricCond["operator"].(string)
	timeAggregation, _ := metricCond["timeAggregation"].(string)
	metricNamespace, _ := metricCond["metricNamespace"].(string)

	alertDef := &AlertDefinition{
		MetricName:       metricName,
		MetricNamespace:  metricNamespace,
		Operator:         operator,
		CurrentThreshold: threshold,
		Aggregation:      timeAggregation,
	}

	// Parse window size (e.g., "PT5M" -> 300 seconds)
	if windowSize, ok := labels["azure_alert_window_size"].(string); ok {
		alertDef.Period = parseISODurationToSeconds(windowSize)
	}

	// Try both label names for alert name
	if name, _ := labels["azure_alert_name"].(string); name != "" {
		alertDef.AlarmName = name
	} else if name, _ := labels["alertname"].(string); name != "" {
		alertDef.AlarmName = name
	}

	return alertDef, nil
}

// extractAzureMetricCondition gets the first metric condition from either
// azure_alert_criteria or azure_alert_context labels
func extractAzureMetricCondition(labels map[string]interface{}) (map[string]interface{}, error) {
	// Try azure_alert_criteria first (majority of events)
	// Structure: {"allOf": [{"metricName":..., "operator":..., "threshold":...}]}
	if criteriaStr, ok := labels["azure_alert_criteria"].(string); ok && criteriaStr != "" {
		var criteria map[string]interface{}
		if err := json.Unmarshal([]byte(criteriaStr), &criteria); err == nil {
			if allOf, ok := criteria["allOf"].([]interface{}); ok && len(allOf) > 0 {
				if cond, ok := allOf[0].(map[string]interface{}); ok {
					return cond, nil
				}
			}
		}
	}

	// Fallback: azure_alert_context (webhook format)
	// Structure: {"condition": {"allOf": [{"metricName":..., ...}]}}
	if contextStr, ok := labels["azure_alert_context"].(string); ok && contextStr != "" {
		var alertCtx map[string]interface{}
		if err := json.Unmarshal([]byte(contextStr), &alertCtx); err == nil {
			if condMap, ok := alertCtx["condition"].(map[string]interface{}); ok {
				if allOf, ok := condMap["allOf"].([]interface{}); ok && len(allOf) > 0 {
					if cond, ok := allOf[0].(map[string]interface{}); ok {
						return cond, nil
					}
				}
			}
		}
	}

	return nil, fmt.Errorf("no azure metric criteria found (checked azure_alert_criteria and azure_alert_context)")
}

// extractAzureMetricConditionFromRules looks up the event_rules table for Azure alert criteria
// when labels don't contain criteria data directly.
func extractAzureMetricConditionFromRules(ctx context.Context, db *sqlx.DB, ev models.Event, labels map[string]interface{}) (map[string]interface{}, error) {
	alertName, _ := labels["azure_alert_name"].(string)
	if alertName == "" {
		alertName, _ = labels["alertname"].(string)
	}
	if alertName == "" {
		return nil, fmt.Errorf("no azure alert name found for event_rules lookup")
	}

	accountID := ""
	if ev.CloudAccountId != nil {
		accountID = *ev.CloudAccountId
	}
	if accountID == "" {
		return nil, fmt.Errorf("missing cloud_account_id for event_rules lookup")
	}

	var expr string
	err := db.QueryRowContext(ctx,
		"SELECT expr FROM event_rules WHERE alert = $1 AND account_id = $2 AND enabled = true AND expr IS NOT NULL AND expr != '' ORDER BY (right(source, 8) = '_webhook'), updated_at DESC LIMIT 1",
		alertName, accountID).Scan(&expr)
	if err != nil {
		return nil, ruleLookupError(fmt.Sprintf("azure alert %q", alertName), err)
	}

	// event_rules.expr for Azure contains criteria JSON similar to azure_alert_criteria
	var criteria map[string]interface{}
	if err := json.Unmarshal([]byte(expr), &criteria); err != nil {
		return nil, fmt.Errorf("failed to parse event_rules expr as JSON: %w", err)
	}

	if allOf, ok := criteria["allOf"].([]interface{}); ok && len(allOf) > 0 {
		if cond, ok := allOf[0].(map[string]interface{}); ok {
			return cond, nil
		}
	}

	return nil, fmt.Errorf("event_rules expr does not contain valid allOf criteria")
}

// fetchMetricHistory queries the source API for 7-day metric history
// buildQueryMetadata constructs the metadata needed to re-query metrics from the frontend.
func buildQueryMetadata(source string, labels map[string]interface{}, alertDef *AlertDefinition) *MetricQueryMetadata {
	if alertDef == nil {
		return nil
	}

	statistics := []string{alertDef.Aggregation}
	if alertDef.Aggregation == "" {
		statistics = []string{"Average"}
	}

	switch source {
	case "AWS_CloudWatch_Alarm":
		region, _ := labels["aws_region"].(string)
		serviceName, _ := labels["aws_service_name"].(string)
		var dimensions []map[string]string
		if dimStr, ok := labels["aws_event_alarm_dimensions"].(string); ok && dimStr != "" {
			var dimArr []map[string]interface{}
			if err := json.Unmarshal([]byte(dimStr), &dimArr); err == nil {
				for _, dim := range dimArr {
					name, _ := dim["Name"].(string)
					value, _ := dim["Value"].(string)
					if name != "" && value != "" && !strings.HasPrefix(name, "@") {
						dimensions = append(dimensions, map[string]string{name: value})
					}
				}
			}
		}
		return &MetricQueryMetadata{
			MetricProvider:  "aws_cloudwatch",
			ServiceName:     serviceName,
			Region:          region,
			MetricNames:     []string{alertDef.MetricName},
			MetricNamespace: alertDef.MetricNamespace,
			Dimensions:      dimensions,
			Statistics:      statistics,
		}

	case "azure_monitor_webhook", "Azure_Monitor_Alert":
		region, _ := labels["azure_region"].(string)
		serviceName, _ := labels["azure_service_name"].(string)
		resourceIDs := extractAzureResourceIDs(labels)
		return &MetricQueryMetadata{
			MetricProvider:  "azure_monitor",
			ServiceName:     serviceName,
			Region:          region,
			MetricNames:     []string{alertDef.MetricName},
			MetricNamespace: alertDef.MetricNamespace,
			ResourceIds:     resourceIDs,
			Statistics:      statistics,
		}

	case "GCP_Metric_Alert":
		region, _ := labels["gcp_region"].(string)
		if region == "" {
			region, _ = labels["region"].(string)
		}
		serviceName, _ := labels["gcp_service_name"].(string)
		if serviceName == "" {
			serviceName = "Cloud Monitoring"
		}
		return &MetricQueryMetadata{
			MetricProvider: "gcp_monitoring",
			ServiceName:    serviceName,
			Region:         region,
			MetricNames:    []string{alertDef.MetricName},
			Statistics:     statistics,
		}

	case "prometheus", "prometheus_alertmanager_webhook", "pagerduty_webhook":
		return &MetricQueryMetadata{
			MetricProvider: "prometheus",
			PromQL:         alertDef.MetricName,
		}
	}

	return nil
}

func fetchMetricHistory(ctx context.Context, ev models.Event, alertDef *AlertDefinition, tenantID string, fetchSeries PromQLRangeSeries) (*MetricHistory, error) {
	labels := GetLabelsMap(ev)
	if labels == nil {
		return nil, nil
	}

	source := ""
	if ev.Source != nil {
		source = *ev.Source
	}

	now := time.Now()
	sevenDaysAgo := now.Add(-7 * 24 * time.Hour)

	cloudAccountID := ""
	if ev.CloudAccountId != nil {
		cloudAccountID = *ev.CloudAccountId
	}

	switch source {
	case "AWS_CloudWatch_Alarm":
		return fetchAWSMetricHistory(ctx, labels, alertDef, tenantID, cloudAccountID, sevenDaysAgo, now)
	case "azure_monitor_webhook", "Azure_Monitor_Alert":
		return fetchAzureMetricHistory(ctx, labels, alertDef, tenantID, cloudAccountID, sevenDaysAgo, now)
	case "prometheus", "prometheus_alertmanager_webhook":
		return fetchPrometheusMetricHistory(ctx, ev, alertDef, tenantID, fetchSeries, sevenDaysAgo, now)
	case "GCP_Metric_Alert":
		return fetchGCPMetricHistory(ctx, labels, alertDef, tenantID, cloudAccountID, sevenDaysAgo, now)
	case "pagerduty_webhook":
		// PagerDuty alerts originate from prometheus/alertmanager, reuse prometheus metric fetch
		return fetchPrometheusMetricHistory(ctx, ev, alertDef, tenantID, fetchSeries, sevenDaysAgo, now)
	}

	return nil, nil
}

// fetchAWSMetricHistory fetches metric data from AWS CloudWatch
func fetchAWSMetricHistory(ctx context.Context, labels map[string]interface{}, alertDef *AlertDefinition, tenantID string, accountID string, startTime, endTime time.Time) (*MetricHistory, error) {
	region, _ := labels["aws_region"].(string)
	serviceName, _ := labels["aws_service_name"].(string)

	if region == "" {
		slog.WarnContext(ctx, "threshold_suggestion: missing aws_region")
		return nil, nil
	}
	if accountID == "" {
		slog.WarnContext(ctx, "threshold_suggestion: missing cloud account ID for AWS alert")
		return nil, nil
	}

	reqCtx := security.NewRequestContextForTenantAdmin(tenantID, slog.Default(), nil, nil)

	// Parse dimensions from labels
	var dimensions []map[string]string
	if dimStr, ok := labels["aws_event_alarm_dimensions"].(string); ok && dimStr != "" {
		var dimArr []map[string]interface{}
		if err := json.Unmarshal([]byte(dimStr), &dimArr); err == nil {
			for _, dim := range dimArr {
				name, _ := dim["Name"].(string)
				value, _ := dim["Value"].(string)
				// Skip EventBridge metadata dimensions (e.g. @aws.account, @aws.region)
				if name == "" || value == "" || strings.HasPrefix(name, "@") {
					continue
				}
				dimensions = append(dimensions, map[string]string{name: value})
			}
		}
	}

	// For custom namespaces, use CLI approach
	if alertDef.MetricNamespace != "" && !strings.HasPrefix(alertDef.MetricNamespace, "AWS/") {
		return fetchAWSCustomNamespaceMetrics(ctx, reqCtx, accountID, alertDef, region, dimensions, startTime, endTime)
	}

	// Standard AWS namespace - use QueryMetrics
	statistics := []string{alertDef.Aggregation}
	if alertDef.Aggregation == "" {
		statistics = []string{"Average"}
	}

	step := calcStep(startTime, endTime)
	metricsResp, err := cloud.QueryMetrics(reqCtx, cloud.QueryMetricsRequest{
		AccountId: accountID,
		Query: cloud.MetricsQuery{
			StartDate:       &startTime,
			EndDate:         &endTime,
			ServiceName:     serviceName,
			Region:          region,
			MetricNames:     []string{alertDef.MetricName},
			MetricNamespace: alertDef.MetricNamespace,
			Dimensions:      dimensions,
			Statistics:      statistics,
			Step:            step,
		},
	})

	if err != nil {
		slog.WarnContext(ctx, "threshold_suggestion: failed to query AWS metrics", "error", err)
		return nil, fmt.Errorf("%w: %w", errMetricQueryFailed, err)
	}

	return metricsResponseToHistory(metricsResp, startTime, endTime, int(step.Seconds()), alertDef.CurrentThreshold, isGreaterThanOperator(alertDef.Operator)), nil
}

var (
	cloudWatchRegionPattern    = regexp.MustCompile(`^[a-z0-9-]+$`)
	cloudWatchStatisticPattern = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9.]*$`)
)

// quoteCliArg makes a value one literal argument of the command string. No shell runs
// it: the cloud-collector splits the string with shlex and executes the tool directly,
// so quoting, not a character allowlist, is what keeps a value whole. This is the
// collector's own common.QuoteCommandArg. CloudWatch names use characters an allowlist
// keeps missing (Windows agent counters are "LogicalDisk % Free Space"), and the
// allowlist this replaces dropped any value with one of them, sending AWS an empty
// --metric-name.
func quoteCliArg(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

// validCloudWatchName reports whether s can be a CloudWatch namespace, metric name or
// dimension name/value: not empty, at most maxLen bytes, no control characters.
func validCloudWatchName(s string, maxLen int) bool {
	if s == "" || len(s) > maxLen {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) {
			return false
		}
	}
	return true
}

// buildCloudWatchStatisticsCommand builds the get-metric-statistics call for a custom
// namespace. A value CloudWatch cannot take fails with errMetricNameUnsupported rather
// than being dropped: an empty name is rejected by AWS, and a dropped dimension would
// read a different series.
func buildCloudWatchStatisticsCommand(alertDef *AlertDefinition, statistic, region string, dimensions []map[string]string, startTime, endTime time.Time, periodSeconds int) (string, error) {
	switch {
	case !validCloudWatchName(alertDef.MetricNamespace, 255):
		return "", fmt.Errorf("%w: namespace %q", errMetricNameUnsupported, alertDef.MetricNamespace)
	case !validCloudWatchName(alertDef.MetricName, 255):
		return "", fmt.Errorf("%w: metric name %q", errMetricNameUnsupported, alertDef.MetricName)
	case !cloudWatchStatisticPattern.MatchString(statistic):
		return "", fmt.Errorf("%w: statistic %q", errMetricNameUnsupported, statistic)
	case !cloudWatchRegionPattern.MatchString(region):
		return "", fmt.Errorf("%w: region %q", errMetricNameUnsupported, region)
	}

	// JSON rather than the Name=..,Value=.. shorthand, which splits on commas and spaces.
	type dimension struct {
		Name  string `json:"Name"`
		Value string `json:"Value"`
	}
	var dims []dimension
	for _, dim := range dimensions {
		names := make([]string, 0, len(dim))
		for name := range dim {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			value := dim[name]
			if !validCloudWatchName(name, 255) || !validCloudWatchName(value, 1024) {
				return "", fmt.Errorf("%w: dimension %q=%q", errMetricNameUnsupported, name, value)
			}
			dims = append(dims, dimension{Name: name, Value: value})
		}
	}

	command := fmt.Sprintf(
		`aws cloudwatch get-metric-statistics --namespace %s --metric-name %s --statistics %s --start-time %s --end-time %s --period %d --region %s`,
		quoteCliArg(alertDef.MetricNamespace),
		quoteCliArg(alertDef.MetricName),
		quoteCliArg(statistic),
		quoteCliArg(startTime.Format(time.RFC3339)),
		quoteCliArg(endTime.Format(time.RFC3339)),
		periodSeconds,
		quoteCliArg(region),
	)
	if len(dims) > 0 {
		dimsJSON, err := json.Marshal(dims)
		if err != nil {
			return "", err
		}
		command += " --dimensions " + quoteCliArg(string(dimsJSON))
	}
	return command + " --output json", nil
}

// fetchAWSCustomNamespaceMetrics fetches metrics for custom (non-AWS/) namespaces via CLI
func fetchAWSCustomNamespaceMetrics(ctx context.Context, reqCtx *security.RequestContext, accountID string, alertDef *AlertDefinition, region string, dimensions []map[string]string, startTime, endTime time.Time) (*MetricHistory, error) {
	statistic := alertDef.Aggregation
	if statistic == "" {
		statistic = "Sum"
	}

	step := calcStep(startTime, endTime)
	periodSeconds := int(step.Seconds())

	command, err := buildCloudWatchStatisticsCommand(alertDef, statistic, region, dimensions, startTime, endTime, periodSeconds)
	if err != nil {
		slog.WarnContext(ctx, "threshold_suggestion: CloudWatch metric not supported, skipping the query", "error", err)
		return nil, err
	}

	cliResp, err := cloud.ExecuteCli(reqCtx, cloud.CloudExecuteCliCommandRequest{
		AccountID: accountID,
		Command:   command,
	})
	if err != nil {
		slog.WarnContext(ctx, "threshold_suggestion: failed to execute AWS CLI for custom metrics", "error", err)
		return nil, fmt.Errorf("%w: %w", errMetricQueryFailed, err)
	}

	dataStr, ok := cliResp["data"].(string)
	if !ok {
		return nil, nil
	}

	var awsResp map[string]interface{}
	if err := json.Unmarshal([]byte(dataStr), &awsResp); err != nil {
		return nil, nil
	}

	datapoints, ok := awsResp["Datapoints"].([]interface{})
	if !ok {
		return nil, nil
	}

	type dp struct {
		ts    time.Time
		value float64
	}
	var points []dp

	for _, raw := range datapoints {
		dpMap, ok := raw.(map[string]interface{})
		if !ok {
			continue
		}
		tsStr, _ := dpMap["Timestamp"].(string)
		value, _ := dpMap[statistic].(float64)
		if ts, err := time.Parse(time.RFC3339, tsStr); err == nil {
			points = append(points, dp{ts: ts, value: value})
		}
	}

	sort.Slice(points, func(i, j int) bool {
		return points[i].ts.Before(points[j].ts)
	})

	timestamps := make([]int64, len(points))
	values := make([]float64, len(points))
	for i, p := range points {
		timestamps[i] = p.ts.Unix()
		values[i] = p.value
	}

	return &MetricHistory{
		Timestamps: timestamps,
		Values:     values,
		StartTime:  startTime.Format(time.RFC3339),
		EndTime:    endTime.Format(time.RFC3339),
		Step:       periodSeconds,
	}, nil
}

// fetchAzureMetricHistory fetches metric data from Azure Monitor.
// Handles two label formats: azure_alert_target_resources / azure_alert_criteria (majority)
// and azure_essentials / azure_alert_context (webhook format).
func fetchAzureMetricHistory(ctx context.Context, labels map[string]interface{}, alertDef *AlertDefinition, tenantID string, accountID string, startTime, endTime time.Time) (*MetricHistory, error) {
	// Region: try azure_region first, then region
	region := ""
	for _, key := range []string{"azure_region", "region"} {
		if v, ok := labels[key].(string); ok && v != "" {
			region = v
			break
		}
	}

	// Service name: try azure_service_name first, then service_name
	serviceName := ""
	for _, key := range []string{"azure_service_name", "service_name"} {
		if v, ok := labels[key].(string); ok && v != "" {
			serviceName = v
			break
		}
	}

	// Extract target resource IDs from either label format
	resourceIDs := extractAzureResourceIDs(labels)
	if len(resourceIDs) == 0 {
		slog.WarnContext(ctx, "threshold_suggestion: no Azure target resource IDs found")
		return nil, nil
	}

	if accountID == "" {
		slog.WarnContext(ctx, "threshold_suggestion: missing cloud account ID for Azure alert")
		return nil, nil
	}

	reqCtx := security.NewRequestContextForTenantAdmin(tenantID, slog.Default(), nil, nil)

	// Parse dimensions from metric condition
	var dimensions []map[string]string
	if metricCond, err := extractAzureMetricCondition(labels); err == nil {
		if dimsRaw, ok := metricCond["dimensions"].([]interface{}); ok {
			dimMap := make(map[string]string)
			for _, dimItemRaw := range dimsRaw {
				if dimItem, ok := dimItemRaw.(map[string]interface{}); ok {
					name, _ := dimItem["name"].(string)
					value, _ := dimItem["value"].(string)
					if name != "" {
						dimMap[name] = value
					}
				}
			}
			if len(dimMap) > 0 {
				dimensions = append(dimensions, dimMap)
			}
		}
	}

	statistics := []string{alertDef.Aggregation}
	if alertDef.Aggregation == "" {
		statistics = []string{"Average"}
	}

	step := calcStep(startTime, endTime)
	if alertDef.Period > 0 {
		periodStep := time.Duration(alertDef.Period) * time.Second
		if periodStep > step {
			step = periodStep
		}
	}

	metricsResp, err := cloud.QueryMetrics(reqCtx, cloud.QueryMetricsRequest{
		AccountId: accountID,
		Query: cloud.MetricsQuery{
			StartDate:       &startTime,
			EndDate:         &endTime,
			ServiceName:     serviceName,
			Region:          region,
			MetricNames:     []string{alertDef.MetricName},
			MetricNamespace: alertDef.MetricNamespace,
			ResourceIds:     resourceIDs,
			Dimensions:      dimensions,
			Statistics:      statistics,
			Step:            step,
		},
	})

	if err != nil {
		slog.WarnContext(ctx, "threshold_suggestion: failed to query Azure metrics", "error", err)
		return nil, fmt.Errorf("%w: %w", errMetricQueryFailed, err)
	}

	return metricsResponseToHistory(metricsResp, startTime, endTime, int(step.Seconds()), alertDef.CurrentThreshold, isGreaterThanOperator(alertDef.Operator)), nil
}

// --- GCP support ---

// extractGCPAlertDefinition extracts alert definition from a GCP Metric Alert event
// by parsing the full alert policy JSON stored in event_rules.expr.
func extractGCPAlertDefinition(ctx context.Context, db *sqlx.DB, ev models.Event) (*AlertDefinition, error) {
	labels := GetLabelsMap(ev)
	if labels == nil {
		return nil, fmt.Errorf("event has no labels")
	}

	policyName, _ := labels["gcp_policy_name"].(string)
	if policyName == "" {
		return nil, fmt.Errorf("missing gcp_policy_name label")
	}

	accountID := ""
	if ev.CloudAccountId != nil {
		accountID = *ev.CloudAccountId
	}
	if accountID == "" {
		return nil, fmt.Errorf("missing cloud_account_id")
	}

	// Look up the full alert policy from event_rules
	var expr string
	err := db.QueryRowContext(ctx,
		"SELECT expr FROM event_rules WHERE alert = $1 AND account_id = $2 AND enabled = true AND expr IS NOT NULL AND expr != '' ORDER BY (right(source, 8) = '_webhook'), updated_at DESC LIMIT 1",
		policyName, accountID).Scan(&expr)
	if err != nil {
		return nil, ruleLookupError(fmt.Sprintf("GCP policy %q", policyName), err)
	}

	// Parse the policy JSON (protojson serialized AlertPolicy)
	var policy map[string]interface{}
	if err := json.Unmarshal([]byte(expr), &policy); err != nil {
		return nil, fmt.Errorf("failed to parse GCP policy JSON: %w", err)
	}

	// Extract condition threshold from conditions[0].conditionThreshold
	conditions, _ := policy["conditions"].([]interface{})
	if len(conditions) == 0 {
		return nil, fmt.Errorf("no conditions in GCP policy")
	}
	cond, _ := conditions[0].(map[string]interface{})
	if cond == nil {
		return nil, fmt.Errorf("invalid condition format in GCP policy")
	}

	condThreshold, _ := cond["conditionThreshold"].(map[string]interface{})
	if condThreshold == nil {
		return nil, fmt.Errorf("%w: no conditionThreshold in GCP policy condition", errThresholdUnreadable)
	}

	alertDef := &AlertDefinition{
		AlarmName: policyName,
	}

	// Extract threshold value
	if tv, ok := condThreshold["thresholdValue"].(float64); ok {
		alertDef.CurrentThreshold = tv
	}

	// Extract comparison operator
	if comp, ok := condThreshold["comparison"].(string); ok {
		alertDef.Operator = mapGCPComparison(comp)
	}

	// Extract metric type from filter
	if filter, ok := condThreshold["filter"].(string); ok {
		alertDef.MetricName = extractMetricTypeFromFilter(filter)
	}

	// Fallback metric name from labels
	if alertDef.MetricName == "" {
		if mt, ok := labels["gcp_metric_type"].(string); ok {
			alertDef.MetricName = mt
		}
	}

	// Extract aggregation
	if aggs, ok := condThreshold["aggregations"].([]interface{}); ok && len(aggs) > 0 {
		if agg, ok := aggs[0].(map[string]interface{}); ok {
			if aligner, ok := agg["perSeriesAligner"].(string); ok {
				alertDef.Aggregation = aligner
			}
		}
	}

	// Extract duration as period
	if durStr, ok := condThreshold["duration"].(string); ok {
		alertDef.Period = parseGCPDuration(durStr)
	}

	return alertDef, nil
}

// mapGCPComparison maps GCP comparison enum to operator string
func mapGCPComparison(comp string) string {
	switch comp {
	case "COMPARISON_GT":
		return ">"
	case "COMPARISON_GE":
		return ">="
	case "COMPARISON_LT":
		return "<"
	case "COMPARISON_LE":
		return "<="
	case "COMPARISON_EQ":
		return "=="
	case "COMPARISON_NE":
		return "!="
	default:
		return comp
	}
}

// extractMetricTypeFromFilter extracts metric.type value from a GCP monitoring filter string.
// Filter format: metric.type="compute.googleapis.com/instance/cpu/utilization" AND resource.type="gce_instance"
func extractMetricTypeFromFilter(filter string) string {
	matches := gcpMetricTypeRegex.FindStringSubmatch(filter)
	if len(matches) >= 2 {
		return matches[1]
	}
	return ""
}

// parseGCPDuration parses a GCP duration string like "60s", "300s" to seconds
func parseGCPDuration(durStr string) int {
	durStr = strings.TrimSpace(durStr)
	if strings.HasSuffix(durStr, "s") {
		if secs, err := strconv.Atoi(strings.TrimSuffix(durStr, "s")); err == nil {
			return secs
		}
	}
	return 0
}

// mapGCPAlignerToStatistic converts a GCP per-series aligner enum to the
// statistic name expected by the cloud-collector's QueryMetrics API.
func mapGCPAlignerToStatistic(aligner string) string {
	switch aligner {
	case "ALIGN_MEAN":
		return "Average"
	case "ALIGN_SUM":
		return "Sum"
	case "ALIGN_MAX":
		return "Maximum"
	case "ALIGN_MIN":
		return "Minimum"
	case "ALIGN_COUNT":
		return "Count"
	case "ALIGN_DELTA":
		return "Delta"
	default:
		return "Average"
	}
}

// fetchGCPMetricHistory fetches metric data from GCP Cloud Monitoring
func fetchGCPMetricHistory(ctx context.Context, labels map[string]interface{}, alertDef *AlertDefinition, tenantID string, accountID string, startTime, endTime time.Time) (*MetricHistory, error) {
	serviceName, _ := labels["gcp_service_name"].(string)
	// Don't pass region — event labels often have truncated values (e.g. "us-central" instead of
	// "us-central1") that cause empty results. The account ID already scopes to the right project.

	if accountID == "" {
		slog.WarnContext(ctx, "threshold_suggestion: missing cloud account ID for GCP alert")
		return nil, nil
	}

	reqCtx := security.NewRequestContextForTenantAdmin(tenantID, slog.Default(), nil, nil)

	metricName := alertDef.MetricName
	if metricName == "" {
		return nil, nil
	}

	// GCP alert policies use full metric type paths like "cloudsql.googleapis.com/database/cpu/utilization".
	// If gcp_service_name is empty or doesn't match a known service in the cloud-collector,
	// fall back to "Cloud Monitoring" which can query any metric by its full type path.
	if serviceName == "" {
		serviceName = "Cloud Monitoring"
		slog.InfoContext(ctx, "threshold_suggestion: gcp_service_name empty, using Cloud Monitoring service for metric query",
			"metric", metricName)
	}

	// Map GCP aligner enum (e.g. ALIGN_SUM) to cloud-collector statistic name (e.g. Sum)
	statistics := []string{mapGCPAlignerToStatistic(alertDef.Aggregation)}

	step := calcStep(startTime, endTime)

	metricsResp, err := cloud.QueryMetrics(reqCtx, cloud.QueryMetricsRequest{
		AccountId: accountID,
		Query: cloud.MetricsQuery{
			StartDate:   &startTime,
			EndDate:     &endTime,
			ServiceName: serviceName,
			MetricNames: []string{metricName},
			Statistics:  statistics,
			Step:        step,
		},
	})

	if err != nil {
		slog.WarnContext(ctx, "threshold_suggestion: failed to query GCP metrics",
			"error", err, "service", serviceName, "metric", metricName, "account", accountID)
		return nil, fmt.Errorf("%w: %w", errMetricQueryFailed, err)
	}

	history := metricsResponseToHistory(metricsResp, startTime, endTime, int(step.Seconds()), alertDef.CurrentThreshold, isGreaterThanOperator(alertDef.Operator))
	if history == nil || len(history.Values) == 0 {
		slog.WarnContext(ctx, "threshold_suggestion: GCP metric query returned no data",
			"service", serviceName, "metric", metricName, "account", accountID)
	}
	return history, nil
}

// --- PagerDuty support ---

// extractPagerDutyAlertDefinition extracts alert definition from a PagerDuty webhook event.
// PagerDuty alerts that originate from prometheus/alertmanager have nb_alert_name matching
// the prometheus alertname, so we reuse the prometheus extraction logic.
func extractPagerDutyAlertDefinition(ctx context.Context, db *sqlx.DB, ev models.Event) (*AlertDefinition, error) {
	labels := GetLabelsMap(ev)
	if labels == nil {
		return nil, fmt.Errorf("event has no labels")
	}

	alertName, _ := labels["nb_alert_name"].(string)
	if alertName == "" {
		// Fallback to standard alertname
		alertName, _ = labels["alertname"].(string)
	}
	if alertName == "" {
		return nil, fmt.Errorf("missing nb_alert_name/alertname label")
	}

	accountID := ""
	if ev.CloudAccountId != nil {
		accountID = *ev.CloudAccountId
	}
	if accountID == "" {
		return nil, fmt.Errorf("missing cloud_account_id")
	}

	// Look up PromQL expression from event_rules (same as prometheus)
	var expr, duration string
	err := db.QueryRowContext(ctx,
		"SELECT expr, COALESCE(duration, '') FROM event_rules WHERE alert = $1 AND account_id = $2 AND enabled = true AND expr IS NOT NULL AND expr != '' ORDER BY (right(source, 8) = '_webhook'), updated_at DESC LIMIT 1",
		alertName, accountID).Scan(&expr, &duration)
	if err != nil {
		return nil, ruleLookupError(fmt.Sprintf("pagerduty alert %q", alertName), err)
	}

	threshold, err := extractPromQLThreshold(expr)
	if err != nil {
		return nil, fmt.Errorf("cannot extract threshold from PromQL %q: %w", expr, err)
	}

	return &AlertDefinition{
		MetricName:       threshold.QueryExpr,
		Operator:         threshold.Operator,
		CurrentThreshold: threshold.Value,
		AlarmName:        alertName,
		ForSeconds:       parseDurationSeconds(duration),
		forKnown:         true,
	}, nil
}

// --- Prometheus support ---

// promQLThreshold holds the decomposed parts of a PromQL expression with a comparison
type promQLThreshold struct {
	QueryExpr      string  // PromQL expression without the comparison (directly queryable)
	Operator       string  // ">", ">=", "<", "<="
	Value          float64 // threshold number
	ExpressionType string  // "simple", "compound_and", "compound_or"
}

// extractPromQLThreshold parses a PromQL expression and extracts the comparison operator and threshold value.
// Supports patterns like "expr > N", "N < expr", "(expr) >= N".
// Returns an error for expressions without a clear threshold comparison (absent(), multi-condition, etc.).
func extractPromQLThreshold(exprStr string) (*promQLThreshold, error) {
	exprLower := strings.ToLower(exprStr)

	// Pre-check: absent() / absent_over_time() expressions detect missing metrics, not threshold violations.
	// There's no static threshold to tune.
	if strings.Contains(exprLower, "absent(") || strings.Contains(exprLower, "absent_over_time(") {
		return nil, fmt.Errorf("%w: expression uses absent() — detects missing metrics, not threshold violations", errNotComparison)
	}

	expr, err := promQLParser.ParseExpr(exprStr)
	if err != nil {
		return nil, fmt.Errorf("invalid PromQL: %w", err)
	}

	// Unwrap top-level parentheses
	for {
		if paren, ok := expr.(*parser.ParenExpr); ok {
			expr = paren.Expr
		} else {
			break
		}
	}

	binExpr, ok := expr.(*parser.BinaryExpr)
	if !ok {
		return nil, fmt.Errorf("%w: expression is not a binary comparison (may be a function call like absent() or vector())", errNotComparison)
	}

	// Handle set operators (AND/OR/UNLESS) at top level by decomposing
	if binExpr.Op.IsSetOperator() {
		return extractFromCompoundExpr(binExpr)
	}

	if !binExpr.Op.IsComparisonOperator() {
		return nil, fmt.Errorf("%w: top-level operator %q is not a comparison", errNotComparison, binExpr.Op.String())
	}

	// Determine which side is the number literal
	switch {
	case isPromQLNumberLiteral(binExpr.RHS):
		// Standard: expr > N
		return &promQLThreshold{
			QueryExpr: binExpr.LHS.String(),
			Operator:  binExpr.Op.String(),
			Value:     getPromQLNumberValue(binExpr.RHS),
		}, nil
	case isPromQLNumberLiteral(binExpr.LHS):
		// Reversed: N < expr → flip to expr > N
		return &promQLThreshold{
			QueryExpr: binExpr.RHS.String(),
			Operator:  flipComparisonOperator(binExpr.Op.String()),
			Value:     getPromQLNumberValue(binExpr.LHS),
		}, nil
	default:
		return nil, fmt.Errorf("%w — both sides of %q are expressions (e.g. expr > expr*N), not a static threshold comparison", errDynamicThreshold, binExpr.Op.String())
	}
}

// errMultiCondition marks a rule whose firing depends on more than one real threshold condition.
// Replaying a single leg against a new threshold would not predict when such a rule fires — its
// off-alert samples include every moment the other condition held the rule back — so there is
// no one threshold to tune.
var errMultiCondition = errors.New("this rule combines more than one threshold condition, so tuning one threshold on its own would not predict when it fires")

// extractFromCompoundExpr handles AND/OR/UNLESS at the top level of a PromQL expression.
// For AND: extracts the leg with a tunable threshold when the other only filters on state.
// For UNLESS: extracts the left leg (the right one is an exclusion).
// Two tunable legs joined by AND, or a tunable leg joined to another threshold by OR, return
// errMultiCondition.
func extractFromCompoundExpr(binExpr *parser.BinaryExpr) (*promQLThreshold, error) {
	lhsResult, lhsErr := extractPromQLThreshold(binExpr.LHS.String())
	rhsResult, rhsErr := extractPromQLThreshold(binExpr.RHS.String())

	// A multi-condition leg makes the whole rule multi-condition. Falling back to the other leg
	// would tune a guard or an exclusion as if it were the alerting threshold.
	if errors.Is(lhsErr, errMultiCondition) || errors.Is(rhsErr, errMultiCondition) {
		return nil, errMultiCondition
	}

	var exprType string
	switch binExpr.Op {
	case parser.LAND: // AND
		exprType = "compound_and"
	case parser.LOR: // OR
		exprType = "compound_or"
	case parser.LUNLESS: // UNLESS
		exprType = "compound_unless"
	default:
		return nil, fmt.Errorf("unsupported set operator: %s", binExpr.Op.String())
	}

	switch {
	case lhsErr == nil && rhsErr != nil:
		lhsResult.ExpressionType = exprType
		return lhsResult, nil
	case rhsErr == nil && lhsErr != nil:
		// The right leg of UNLESS is an exclusion, never the alerting threshold.
		if binExpr.Op == parser.LUNLESS {
			return nil, lhsErr
		}
		rhsResult.ExpressionType = exprType
		return rhsResult, nil
	case lhsErr == nil && rhsErr == nil:
		// Both sides have thresholds — for AND, one leg is typically a guard
		// condition (e.g., "requests > 0") and the other is the real alerting threshold.
		// Pick the tunable leg; two tunable legs leave no single threshold to tune.
		lhsTunable, rhsTunable := isTunableLeg(lhsResult), isTunableLeg(rhsResult)
		switch binExpr.Op {
		case parser.LAND:
			if lhsTunable && rhsTunable {
				return nil, errMultiCondition
			}
			// With no tunable leg, keep the non-guard one so the eligibility check can say why.
			if !lhsTunable && (rhsTunable || (isGuardCondition(lhsResult) && !isGuardCondition(rhsResult))) {
				rhsResult.ExpressionType = exprType
				return rhsResult, nil
			}
		case parser.LOR:
			if lhsTunable || rhsTunable {
				return nil, errMultiCondition
			}
		}
		lhsResult.ExpressionType = exprType
		return lhsResult, nil
	default:
		return nil, fmt.Errorf("compound %s: no extractable threshold in either leg: lhs: %w, rhs: %w",
			binExpr.Op.String(), lhsErr, rhsErr)
	}
}

// isTunableLeg reports whether an extracted comparison is a threshold worth tuning rather than
// a filter on state: an equality check or a "> 0" guard only decides whether the rule applies.
func isTunableLeg(t *promQLThreshold) bool {
	switch t.Operator {
	case ">", ">=", "<", "<=":
		return !isGuardCondition(t)
	}
	return false
}

// isGuardCondition returns true if a threshold leg looks like a guard condition
// (e.g., "> 0", ">= 0") rather than a real alerting threshold.
func isGuardCondition(t *promQLThreshold) bool {
	if t.Value == 0 && (t.Operator == ">" || t.Operator == ">=") {
		return true
	}
	return false
}

func isPromQLNumberLiteral(expr parser.Expr) bool {
	_, ok := evalPromQLConstant(expr)
	return ok
}

func getPromQLNumberValue(expr parser.Expr) float64 {
	val, _ := evalPromQLConstant(expr)
	return val
}

// evalPromQLConstant evaluates a PromQL expression that resolves to a constant number.
// Handles NumberLiteral, ParenExpr wrapping, and arithmetic between two constants (e.g. 25 / 100).
func evalPromQLConstant(expr parser.Expr) (float64, bool) {
	for {
		if p, ok := expr.(*parser.ParenExpr); ok {
			expr = p.Expr
		} else {
			break
		}
	}
	if n, ok := expr.(*parser.NumberLiteral); ok {
		return n.Val, true
	}
	if bin, ok := expr.(*parser.BinaryExpr); ok {
		lVal, lOK := evalPromQLConstant(bin.LHS)
		rVal, rOK := evalPromQLConstant(bin.RHS)
		if lOK && rOK {
			switch bin.Op.String() {
			case "+":
				return lVal + rVal, true
			case "-":
				return lVal - rVal, true
			case "*":
				return lVal * rVal, true
			case "/":
				if rVal != 0 {
					return lVal / rVal, true
				}
			}
		}
	}
	return 0, false
}

func flipComparisonOperator(op string) string {
	switch op {
	case ">":
		return "<"
	case ">=":
		return "<="
	case "<":
		return ">"
	case "<=":
		return ">="
	default:
		return op
	}
}

// extractPrometheusAlertDefinition extracts the alert definition from a Prometheus event
// by looking up the PromQL expression in the event_rules table and parsing its threshold.
func extractPrometheusAlertDefinition(ctx context.Context, db *sqlx.DB, ev models.Event) (*AlertDefinition, error) {
	labels := GetLabelsMap(ev)
	if labels == nil {
		return nil, fmt.Errorf("event has no labels")
	}

	alertName, _ := labels["alertname"].(string)
	if alertName == "" {
		return nil, fmt.Errorf("missing alertname label")
	}

	accountID := ""
	if ev.CloudAccountId != nil {
		accountID = *ev.CloudAccountId
	}
	if accountID == "" {
		return nil, fmt.Errorf("missing cloud_account_id")
	}

	// Look up PromQL expression from event_rules
	var expr, duration string
	err := db.QueryRowContext(ctx,
		"SELECT expr, COALESCE(duration, '') FROM event_rules WHERE alert = $1 AND account_id = $2 AND enabled = true AND expr IS NOT NULL AND expr != '' ORDER BY (right(source, 8) = '_webhook'), updated_at DESC LIMIT 1",
		alertName, accountID).Scan(&expr, &duration)
	if err != nil {
		return nil, ruleLookupError(fmt.Sprintf("alert %q", alertName), err)
	}

	threshold, err := extractPromQLThreshold(expr)
	if err != nil {
		return nil, fmt.Errorf("cannot extract threshold from PromQL %q: %w", expr, err)
	}

	return &AlertDefinition{
		MetricName:       threshold.QueryExpr,
		Operator:         threshold.Operator,
		CurrentThreshold: threshold.Value,
		AlarmName:        alertName,
		ForSeconds:       parseDurationSeconds(duration),
		forKnown:         true,
	}, nil
}

// PromQLRangeSeries runs one PromQL range query against the account's metrics
// backend and returns one MetricHistory per matched series, each sorted by
// timestamp. Timestamps are unix SECONDS, which is what the Prometheus sources
// emit and what the step arithmetic below assumes.
//
// It is supplied by the caller rather than called directly here because
// resolving the account's metrics provider lives in the observability package,
// which this package cannot import (observability reaches triage through
// event). Passing the capability down from the composition root keeps the
// provider decision in one place instead of giving triage a second one.
type PromQLRangeSeries func(sc *security.RequestContext, accountID, query string, start, end time.Time) ([]*MetricHistory, error)

// fetchPrometheusMetricHistory fetches 7-day metric data from the account's
// Prometheus. It used to go through relay-server, which reaches only the cluster
// agent's Prometheus -- so an account whose Prometheus is connected directly got
// no threshold suggestions at all.
func fetchPrometheusMetricHistory(ctx context.Context, ev models.Event, alertDef *AlertDefinition, tenantID string, fetchSeries PromQLRangeSeries, startTime, endTime time.Time) (*MetricHistory, error) {
	accountID := ""
	if ev.CloudAccountId != nil {
		accountID = *ev.CloudAccountId
	}
	if accountID == "" {
		slog.WarnContext(ctx, "threshold_suggestion: missing cloud_account_id for prometheus event")
		return nil, nil
	}

	queryExpr := alertDef.MetricName
	if queryExpr == "" {
		return nil, nil
	}

	if fetchSeries == nil {
		slog.WarnContext(ctx, "threshold_suggestion: no metrics fetcher wired for prometheus event")
		return nil, nil
	}

	reqCtx := security.NewRequestContextForTenantAdmin(tenantID, slog.Default(), nil, nil)
	seriesList, err := fetchSeries(reqCtx, accountID, queryExpr, startTime, endTime)
	if err != nil {
		slog.WarnContext(ctx, "threshold_suggestion: failed to query Prometheus", "error", err, "query", queryExpr)
		return nil, fmt.Errorf("%w: %w", errMetricQueryFailed, err)
	}

	// Phase B — analyze the series that actually fired, not a synthetic cross-series max-envelope
	// (which matches no real series and lets one bad pod poison the whole rule).
	for _, series := range seriesList {
		series.StartTime = startTime.Format(time.RFC3339)
		series.EndTime = endTime.Format(time.RFC3339)
	}
	if len(seriesList) == 0 {
		return nil, nil
	}
	// Analyze the series that actually fired — match on the firing event's labels so the metric
	// series aligns with the fingerprint's firing intervals; fall back to the top-violating series
	// when no series' labels match. The fallback is another instance of the rule, so it is
	// recorded on the history and disclosed with the verdict rather than passed off as the
	// alert's own.
	selected, matched := selectSeriesForEvent(seriesList, GetLabelsMap(ev), alertDef.CurrentThreshold, isGreaterThanOperator(alertDef.Operator))
	if selected != nil {
		selected.otherInstance = !matched && len(seriesList) > 1
	}
	return selected, nil
}

// parsePrometheusRangeResponse parses the relay ExecutePrometheus response into MetricHistory.
// Response format: map[queryKey] -> {"series_list_result": [{"timestamps": [...], "values": [...]}]}
// When multiple series are returned (e.g., one per pod/instance), aggregates by taking the
// max value at each timestamp. This captures worst-case metric behavior for threshold tuning.
func parsePrometheusRangeResponse(respMap map[string]any, queryKey string, startTime, endTime time.Time) *MetricHistory {
	queryResult, ok := respMap[queryKey]
	if !ok {
		return nil
	}

	qMap, ok := queryResult.(map[string]any)
	if !ok {
		return nil
	}

	seriesList, ok := qMap["series_list_result"].([]any)
	if !ok || len(seriesList) == 0 {
		return nil
	}

	// Aggregate across all series: take max value per timestamp
	tsValueMap := make(map[int64]float64)
	for _, seriesRaw := range seriesList {
		seriesMap, ok := seriesRaw.(map[string]any)
		if !ok {
			continue
		}

		tsRaw, tsOK := seriesMap["timestamps"].([]any)
		valRaw, valOK := seriesMap["values"].([]any)
		if !tsOK || !valOK || len(tsRaw) == 0 {
			continue
		}

		timestamps, values := parseSeriesData(tsRaw, valRaw)
		for i, ts := range timestamps {
			if existing, ok := tsValueMap[ts]; !ok || values[i] > existing {
				tsValueMap[ts] = values[i]
			}
		}
	}

	if len(tsValueMap) == 0 {
		return nil
	}

	// Sort timestamps and build output arrays
	sortedTs := make([]int64, 0, len(tsValueMap))
	for ts := range tsValueMap {
		sortedTs = append(sortedTs, ts)
	}
	sort.Slice(sortedTs, func(i, j int) bool { return sortedTs[i] < sortedTs[j] })

	values := make([]float64, len(sortedTs))
	for i, ts := range sortedTs {
		values[i] = tsValueMap[ts]
	}

	step := 60
	if len(sortedTs) > 1 {
		step = int(sortedTs[1] - sortedTs[0])
		if step < 1 {
			step = 60
		}
	}

	return &MetricHistory{
		Timestamps: sortedTs,
		Values:     values,
		StartTime:  startTime.Format(time.RFC3339),
		EndTime:    endTime.Format(time.RFC3339),
		Step:       step,
	}
}

// parseSeriesData extracts timestamps and values from raw Prometheus series data
func parseSeriesData(tsRaw, valRaw []any) ([]int64, []float64) {
	timestamps := make([]int64, 0, len(tsRaw))
	values := make([]float64, 0, len(valRaw))

	for i := 0; i < len(tsRaw) && i < len(valRaw); i++ {
		var ts int64
		switch t := tsRaw[i].(type) {
		case float64:
			ts = int64(t)
		case int64:
			ts = t
		default:
			continue
		}

		var val float64
		switch v := valRaw[i].(type) {
		case string:
			f, err := strconv.ParseFloat(v, 64)
			if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
				continue
			}
			val = f
		case float64:
			if math.IsNaN(v) || math.IsInf(v, 0) {
				continue
			}
			val = v
		default:
			continue
		}

		timestamps = append(timestamps, ts)
		values = append(values, val)
	}

	return timestamps, values
}

// extractAzureResourceIDs gets target resource IDs from either azure_alert_target_resources
// or azure_essentials.alertTargetIDs
func extractAzureResourceIDs(labels map[string]interface{}) []string {
	// Try azure_alert_target_resources (majority format)
	if targetStr, ok := labels["azure_alert_target_resources"].(string); ok && targetStr != "" {
		var ids []string
		if err := json.Unmarshal([]byte(targetStr), &ids); err == nil && len(ids) > 0 {
			return ids
		}
	}

	// Fallback: azure_essentials.alertTargetIDs (webhook format)
	if essStr, ok := labels["azure_essentials"].(string); ok && essStr != "" {
		var essentials map[string]interface{}
		if err := json.Unmarshal([]byte(essStr), &essentials); err == nil {
			if targetIDsRaw, ok := essentials["alertTargetIDs"].([]interface{}); ok {
				var ids []string
				for _, idRaw := range targetIDsRaw {
					if idStr, ok := idRaw.(string); ok {
						ids = append(ids, idStr)
					}
				}
				return ids
			}
		}
	}

	return nil
}

// getFiringAnalysisForEvent computes statistics about how often the alert fires.
// For Prometheus events, groups by fingerprint (stable hash of labels).
// For AWS/Azure events, groups by alarm identity (ARN or alert name) since
// their fingerprints include timestamps and are unique per event.
func getFiringAnalysisForEvent(ctx context.Context, db *sqlx.DB, ev models.Event, source, accountID, tenantID string) *FiringAnalysis {
	if accountID == "" {
		return nil
	}

	var query string
	var args []interface{}
	labels := GetLabelsMap(ev)

	switch source {
	case "AWS_CloudWatch_Alarm":
		alarmARN := ""
		if labels != nil {
			alarmARN, _ = labels["aws_event_arn"].(string)
		}
		if alarmARN == "" {
			return nil
		}
		query = `SELECT COUNT(*), COALESCE(MIN(starts_at), NOW()), COALESCE(MAX(starts_at), NOW())
			FROM events
			WHERE labels->>'aws_event_arn' = $1 AND cloud_account_id = $2 AND tenant = $3
			  AND starts_at > NOW() - INTERVAL '30 days'`
		args = []interface{}{alarmARN, accountID, tenantID}

	case "azure_monitor_webhook", "Azure_Monitor_Alert":
		alertName := ""
		if labels != nil {
			if name, _ := labels["azure_alert_name"].(string); name != "" {
				alertName = name
			} else if name, _ := labels["alertname"].(string); name != "" {
				alertName = name
			}
		}
		if alertName == "" {
			return nil
		}
		query = `SELECT COUNT(*), COALESCE(MIN(starts_at), NOW()), COALESCE(MAX(starts_at), NOW())
			FROM events
			WHERE COALESCE(labels->>'azure_alert_name', labels->>'alertname') = $1
			  AND cloud_account_id = $2 AND tenant = $3
			  AND starts_at > NOW() - INTERVAL '30 days'`
		args = []interface{}{alertName, accountID, tenantID}

	case "prometheus", "prometheus_alertmanager_webhook":
		alertName := ""
		if labels != nil {
			alertName, _ = labels["alertname"].(string)
		}
		if alertName == "" {
			return nil
		}
		query = `SELECT COUNT(*), COALESCE(MIN(starts_at), NOW()), COALESCE(MAX(starts_at), NOW())
			FROM events
			WHERE labels->>'alertname' = $1 AND cloud_account_id = $2 AND tenant = $3
			  AND source = $4
			  AND starts_at > NOW() - INTERVAL '30 days'`
		args = []interface{}{alertName, accountID, tenantID, source}

	case "GCP_Metric_Alert":
		policyID := ""
		if labels != nil {
			policyID, _ = labels["gcp_policy_id"].(string)
		}
		if policyID == "" {
			return nil
		}
		query = `SELECT COUNT(*), COALESCE(MIN(starts_at), NOW()), COALESCE(MAX(starts_at), NOW())
			FROM events
			WHERE labels->>'gcp_policy_id' = $1 AND cloud_account_id = $2 AND tenant = $3
			  AND starts_at > NOW() - INTERVAL '30 days'`
		args = []interface{}{policyID, accountID, tenantID}

	case "pagerduty_webhook":
		alertName := ""
		if labels != nil {
			alertName, _ = labels["nb_alert_name"].(string)
			if alertName == "" {
				alertName, _ = labels["alertname"].(string)
			}
		}
		if alertName == "" {
			return nil
		}
		// aggregation_key is the stored per-source alert identity and, for pagerduty,
		// equals COALESCE(nb_alert_name, alertname). Filtering it uses the
		// (tenant, cloud_account_id, aggregation_key) index instead of detoasting the
		// labels JSONB for every candidate row.
		query = `SELECT COUNT(*), COALESCE(MIN(starts_at), NOW()), COALESCE(MAX(starts_at), NOW())
			FROM events
			WHERE aggregation_key = $1 AND cloud_account_id = $2 AND tenant = $3
			  AND source = 'pagerduty_webhook'
			  AND starts_at > NOW() - INTERVAL '30 days'`
		args = []interface{}{alertName, accountID, tenantID}

	default:
		fingerprint := ""
		if ev.Fingerprint != nil {
			fingerprint = *ev.Fingerprint
		}
		if fingerprint == "" {
			return nil
		}
		query = `SELECT COUNT(*), COALESCE(MIN(starts_at), NOW()), COALESCE(MAX(starts_at), NOW())
			FROM events
			WHERE fingerprint = $1 AND cloud_account_id = $2 AND tenant = $3
			  AND starts_at > NOW() - INTERVAL '30 days'`
		args = []interface{}{fingerprint, accountID, tenantID}
	}

	var totalCount int
	var minStartsAt, maxStartsAt time.Time

	err := db.QueryRowContext(ctx, query, args...).Scan(&totalCount, &minStartsAt, &maxStartsAt)
	if err != nil {
		slog.WarnContext(ctx, "threshold_suggestion: failed to get firing analysis", "error", err)
		return nil
	}

	timeRangeDays := int(maxStartsAt.Sub(minStartsAt).Hours()/24) + 1
	if timeRangeDays < 1 {
		timeRangeDays = 1
	}

	avgPerDay := float64(totalCount) / float64(timeRangeDays)

	// Collect metric values at firing time — use fingerprint for Prometheus,
	// but for AWS/Azure this won't find much (unique fingerprints).
	fingerprint := ""
	if ev.Fingerprint != nil {
		fingerprint = *ev.Fingerprint
	}
	metricValues := collectStoredMetricValues(ctx, db, fingerprint, accountID, tenantID)

	return &FiringAnalysis{
		TotalOccurrences:     totalCount,
		TimeRangeDays:        timeRangeDays,
		AvgFiringsPerDay:     math.Round(avgPerDay*100) / 100,
		MetricValuesAtFiring: metricValues,
	}
}

// collectStoredMetricValues extracts metric values from stored events (from labels/evidences)
func collectStoredMetricValues(ctx context.Context, db *sqlx.DB, fingerprint, accountID, tenantID string) []float64 {
	rows, err := db.QueryContext(ctx,
		`SELECT labels FROM events
		 WHERE fingerprint = $1 AND cloud_account_id = $2 AND tenant = $3
		   AND starts_at > NOW() - INTERVAL '30 days'
		 ORDER BY starts_at DESC LIMIT 50`,
		fingerprint, accountID, tenantID)
	if err != nil {
		return nil
	}
	defer func() { _ = rows.Close() }()

	var values []float64
	for rows.Next() {
		var labelsJSON string
		if err := rows.Scan(&labelsJSON); err != nil {
			continue
		}

		var labelsMap map[string]interface{}
		if err := json.Unmarshal([]byte(labelsJSON), &labelsMap); err != nil {
			continue
		}

		// Try Azure metricValue from azure_alert_context
		if alertCtxStr, ok := labelsMap["azure_alert_context"].(string); ok {
			var alertCtx map[string]interface{}
			if err := json.Unmarshal([]byte(alertCtxStr), &alertCtx); err == nil {
				if cond, ok := alertCtx["condition"].(map[string]interface{}); ok {
					if allOf, ok := cond["allOf"].([]interface{}); ok && len(allOf) > 0 {
						if mc, ok := allOf[0].(map[string]interface{}); ok {
							if mv, ok := mc["metricValue"].(float64); ok {
								values = append(values, mv)
							}
						}
					}
				}
			}
		}

		// Try nb_metric_value label (future enhancement)
		if mvStr, ok := labelsMap["nb_metric_value"].(string); ok {
			if mv, err := strconv.ParseFloat(mvStr, 64); err == nil {
				values = append(values, mv)
			}
		}
	}
	if err := rows.Err(); err != nil {
		slog.WarnContext(ctx, "error iterating stored metric value rows", "error", err)
	}

	return values
}

// minThresholdSamples is the floor of metric-history points required to compute a
// distribution-based threshold suggestion. Below this, MAD/IQR/P95 are noise, so we
// abstain with "insufficient_data" rather than emit a confident-looking number.
const minThresholdSamples = 20

// computeSuggestion generates a threshold recommendation based on metric data
func computeSuggestion(alertDef *AlertDefinition, metricHistory *MetricHistory, firingAnalysis *FiringAnalysis, alertQuality *AlertQualityScore) *ThresholdSuggestion {
	if metricHistory == nil || len(metricHistory.Values) == 0 {
		if firingAnalysis != nil && len(firingAnalysis.MetricValuesAtFiring) > 0 {
			return computeSuggestionFromFiringValues(alertDef, firingAnalysis)
		}
		return nil
	}

	// Minimum-sample gate: distribution-based tuning on a handful of points is noise.
	if len(metricHistory.Values) < minThresholdSamples {
		return &ThresholdSuggestion{
			RecommendationType: "insufficient_data",
			Confidence:         "low",
			SuggestedThreshold: alertDef.CurrentThreshold,
			EstimatedReduction: 0,
			Reason: fmt.Sprintf("Only %d metric samples available (need at least %d) — insufficient data to tune reliably.",
				len(metricHistory.Values), minThresholdSamples),
		}
	}

	sorted := make([]float64, len(metricHistory.Values))
	copy(sorted, metricHistory.Values)
	sort.Float64s(sorted)

	// Measurability gate — the same rule diagnoseWithBaseline applies. A histogram_quantile() alert
	// whose values pile up on the largest finite bucket cannot be tuned: everything past that
	// boundary is clamped onto it. Without this the legacy tuner reads the clamp as a real
	// distribution — prod's HighP95Latency was handed 14.5 off a series that tops out at 10, a
	// threshold the metric can never reach, which would have silenced the alert permanently.
	if saturated, ceiling := isHistogramSaturated(alertDef, sorted); saturated {
		return &ThresholdSuggestion{
			RecommendationType: "insufficient_data",
			Confidence:         "low",
			SuggestedThreshold: alertDef.CurrentThreshold,
			EstimatedReduction: 0,
			Reason:             histogramSaturatedReason(ceiling),
		}
	}

	p50 := percentile(sorted, 50)
	p90 := percentile(sorted, 90)
	p95 := percentile(sorted, 95)
	p99 := percentile(sorted, 99)
	med := computeMedian(sorted)
	madVal := computeMAD(sorted)

	suggestion := &ThresholdSuggestion{
		MetricP50:    roundTo(p50, 2),
		MetricP90:    roundTo(p90, 2),
		MetricP95:    roundTo(p95, 2),
		MetricP99:    roundTo(p99, 2),
		MetricMedian: roundTo(med, 2),
		MetricMAD:    roundTo(madVal, 2),
	}

	operator := alertDef.Operator
	currentThreshold := alertDef.CurrentThreshold

	if isGreaterThanOperator(operator) {
		suggestedThreshold, method := computeUpperThreshold(sorted, med, madVal, p95)

		if suggestedThreshold <= currentThreshold {
			// Threshold above our suggestion — check for sparse metric pattern
			if firingAnalysis != nil && firingAnalysis.AvgFiringsPerDay >= 1 {
				aboveThreshold := filterAboveThreshold(sorted, currentThreshold)
				if len(aboveThreshold) > 0 {
					sort.Float64s(aboveThreshold)
					spikeMed := computeMedian(aboveThreshold)
					spikeMAD := computeMAD(aboveThreshold)
					var spikeSuggestion float64
					if spikeMAD > 0 {
						spikeSuggestion = spikeMed + 3.0*spikeMAD
					} else {
						spikeSuggestion = spikeMed * 1.20
					}
					spikeSuggestion = roundTo(spikeSuggestion, 2)
					if spikeSuggestion <= currentThreshold {
						// Previous fallback used global P99*1.10 which gets pulled up by extreme outliers.
						// Instead use the P95 of just the spike values — this captures most spike behavior
						// without being dominated by rare extreme values.
						spikeP95 := percentile(aboveThreshold, 95)
						spikeSuggestion = roundTo(spikeP95*1.10, 2)
					}
					if spikeSuggestion > currentThreshold {
						// Apply sanity cap
						spikeSuggestion = applySanityCap(spikeSuggestion, currentThreshold, p99)
						suggestion.SuggestedThreshold = spikeSuggestion
						suggestion.Method = "spike"
						suggestion.RecommendationType = "tune_threshold"
						reduction := estimateReduction(sorted, currentThreshold, spikeSuggestion, true)
						suggestion.EstimatedReduction = reduction
						suggestion.Reason = fmt.Sprintf(
							"Alert fires %.1f times/day. Raise threshold from %.2f to %.2f (spike analysis: %d values exceed threshold, spike median=%.2f, MAD=%.2f). Estimated %.0f%% reduction.",
							firingAnalysis.AvgFiringsPerDay, currentThreshold, spikeSuggestion, len(aboveThreshold), spikeMed, spikeMAD, reduction)
						suggestion.Confidence = computeConfidence(aboveThreshold, currentThreshold, spikeSuggestion, alertQuality)
						computeDurationRecommendation(suggestion, alertDef, alertQuality)
						return suggestion
					}
				}
			}
			suggestion.SuggestedThreshold = currentThreshold
			suggestion.Method = method
			suggestion.Reason = fmt.Sprintf("Current threshold (%.2f) is already above the suggested value (%.2f). The alert appears correctly tuned.", currentThreshold, suggestedThreshold)
			suggestion.Confidence = "low"
			suggestion.EstimatedReduction = 0
			// Threshold is already correct, but the alert may still be transient — let the
			// duration path recommend increasing the evaluation window instead of doing nothing.
			computeDurationRecommendation(suggestion, alertDef, alertQuality)
			return suggestion
		}

		// Apply sanity cap: never suggest more than max(current*10, P99)
		suggestedThreshold = applySanityCap(suggestedThreshold, currentThreshold, p99)
		suggestion.SuggestedThreshold = roundTo(suggestedThreshold, 2)
		suggestion.Method = method
		reduction := estimateReduction(sorted, currentThreshold, suggestedThreshold, true)
		suggestion.EstimatedReduction = reduction

		suggestion.Reason = fmt.Sprintf(
			"Raise threshold from %.2f to %.2f (%s: median=%.2f, MAD=%.2f). Metric values: p50=%.2f, p90=%.2f, p95=%.2f. Estimated %.0f%% reduction.",
			currentThreshold, suggestion.SuggestedThreshold, method, med, madVal, p50, p90, p95, reduction)

	} else if isLessThanOperator(operator) {
		suggestedThreshold, method := computeLowerThreshold(sorted, med, madVal)

		if suggestedThreshold >= currentThreshold {
			suggestion.SuggestedThreshold = currentThreshold
			suggestion.Method = method
			suggestion.Reason = fmt.Sprintf("Current threshold (%.2f) is already below the suggested value (%.2f). The alert appears correctly tuned.", currentThreshold, suggestedThreshold)
			suggestion.Confidence = "low"
			suggestion.EstimatedReduction = 0
			computeDurationRecommendation(suggestion, alertDef, alertQuality)
			return suggestion
		}

		// Sanity floor: never suggest less than min(current*0.1, P1)
		p1 := percentile(sorted, 1)
		sanityFloor := math.Min(currentThreshold*0.1, p1)
		if suggestedThreshold < sanityFloor {
			suggestedThreshold = sanityFloor
		}

		suggestion.SuggestedThreshold = roundTo(suggestedThreshold, 2)
		suggestion.Method = method
		reduction := estimateReduction(sorted, currentThreshold, suggestedThreshold, false)
		suggestion.EstimatedReduction = reduction

		suggestion.Reason = fmt.Sprintf(
			"Lower threshold from %.2f to %.2f (%s: median=%.2f, MAD=%.2f). Estimated %.0f%% reduction.",
			currentThreshold, suggestion.SuggestedThreshold, method, med, madVal, reduction)
	} else {
		// Unknown operator (e.g., AWS CloudWatch empty operator).
		// Try GT direction: if metric data suggests threshold should be higher, raise it.
		// If suggested <= current, that would increase noise — don't suggest it.
		suggestedThreshold, method := computeUpperThreshold(sorted, med, madVal, p95)

		if suggestedThreshold > currentThreshold {
			suggestedThreshold = applySanityCap(suggestedThreshold, currentThreshold, p99)
			suggestion.SuggestedThreshold = roundTo(suggestedThreshold, 2)
			suggestion.Method = method
			reduction := estimateReduction(sorted, currentThreshold, suggestedThreshold, true)
			suggestion.EstimatedReduction = reduction
			suggestion.Reason = fmt.Sprintf(
				"Raise threshold from %.2f to %.2f (%s: median=%.2f, MAD=%.2f). Estimated %.0f%% reduction.",
				currentThreshold, suggestion.SuggestedThreshold, method, med, madVal, reduction)
		} else {
			suggestion.SuggestedThreshold = currentThreshold
			suggestion.Method = method
			suggestion.Reason = fmt.Sprintf(
				"Current threshold (%.2f) appears correctly tuned. Metric stats: median=%.2f, MAD=%.2f, p95=%.2f.",
				currentThreshold, med, madVal, p95)
			suggestion.Confidence = "low"
			suggestion.EstimatedReduction = 0
		}
	}

	// Guard: warn on large ratio changes — these may be correct (e.g., CPU threshold=1→57)
	// but warrant manual review. The existing sanity cap (max(current*10, P99)) already
	// prevents truly absurd values; this adds a softer "review manually" signal.
	if currentThreshold > 0 && suggestion.SuggestedThreshold > currentThreshold*5 {
		suggestion.Reason += " [Large change (>5x) — review manually.]"
	}

	suggestion.Confidence = computeConfidence(sorted, currentThreshold, suggestion.SuggestedThreshold, alertQuality)
	computeDurationRecommendation(suggestion, alertDef, alertQuality)
	return suggestion
}

// computeUpperThreshold computes a suggested upper threshold using MAD > IQR > P95 fallback chain
func computeUpperThreshold(sorted []float64, med, madVal, p95 float64) (float64, string) {
	const k = 3.0
	if madVal > 0 {
		return roundTo(med+k*madVal, 2), "MAD"
	}
	iqrVal := computeIQR(sorted)
	if iqrVal > 0 {
		p75 := percentile(sorted, 75)
		return roundTo(p75+1.5*iqrVal, 2), "IQR"
	}
	return roundTo(p95*1.10, 2), "P95"
}

// computeLowerThreshold computes a suggested lower threshold using MAD > IQR > P5 fallback chain
func computeLowerThreshold(sorted []float64, med, madVal float64) (float64, string) {
	const k = 3.0
	if madVal > 0 {
		return roundTo(med-k*madVal, 2), "MAD"
	}
	iqrVal := computeIQR(sorted)
	if iqrVal > 0 {
		p25 := percentile(sorted, 25)
		return roundTo(p25-1.5*iqrVal, 2), "IQR"
	}
	p5 := percentile(sorted, 5)
	return roundTo(p5*0.90, 2), "P5"
}

// applySanityCap caps a suggested threshold to avoid absurd values (e.g., 393x increase).
// Returns the capped value. Cap = max(current*10, P99).
func applySanityCap(suggested, currentThreshold, p99 float64) float64 {
	if currentThreshold == 0 {
		return suggested
	}
	cap := math.Max(currentThreshold*10, p99)
	if suggested > cap {
		return roundTo(cap, 2)
	}
	return suggested
}

// filterAboveThreshold returns values that exceed the given threshold
func filterAboveThreshold(sorted []float64, threshold float64) []float64 {
	var above []float64
	for _, v := range sorted {
		if v > threshold {
			above = append(above, v)
		}
	}
	return above
}

// computeConfidence scores suggestion confidence using multiple factors:
// data coverage, data stability (CV), suggestion reasonableness, and alert quality.
func computeConfidence(values []float64, currentThreshold, suggestedThreshold float64, alertQuality *AlertQualityScore) string {
	score := 0.0

	// Data coverage (0-30 points)
	switch {
	case len(values) > 500:
		score += 30
	case len(values) > 100:
		score += 20
	default:
		score += 10
	}

	// Data stability via coefficient of variation (0-25 points)
	if len(values) > 1 {
		mean := 0.0
		for _, v := range values {
			mean += v
		}
		mean /= float64(len(values))
		if mean > 0 {
			variance := 0.0
			for _, v := range values {
				d := v - mean
				variance += d * d
			}
			cv := math.Sqrt(variance/float64(len(values))) / mean
			switch {
			case cv < 0.5:
				score += 25
			case cv < 1.0:
				score += 15
			default:
				score += 5
			}
		}
	}

	// Suggestion reasonableness — how far from current (0-25 points)
	if currentThreshold != 0 {
		ratio := suggestedThreshold / currentThreshold
		switch {
		case ratio > 0.5 && ratio < 2.0:
			score += 25
		case ratio > 0.1 && ratio < 10.0:
			score += 15
		}
	}

	// Alert quality alignment (0-20 points)
	if alertQuality != nil {
		switch alertQuality.Classification {
		case "noisy_but_real":
			score += 20
		case "healthy":
			score += 10
		}
	}

	switch {
	case score >= 70:
		return "high"
	case score >= 40:
		return "medium"
	default:
		return "low"
	}
}

// computeSuggestionFromFiringValues generates suggestion from only the firing values (no full history)
func computeSuggestionFromFiringValues(alertDef *AlertDefinition, firingAnalysis *FiringAnalysis) *ThresholdSuggestion {
	sorted := make([]float64, len(firingAnalysis.MetricValuesAtFiring))
	copy(sorted, firingAnalysis.MetricValuesAtFiring)
	sort.Float64s(sorted)

	p50 := percentile(sorted, 50)
	p90 := percentile(sorted, 90)
	p95 := percentile(sorted, 95)
	p99 := percentile(sorted, 99)
	med := computeMedian(sorted)
	madVal := computeMAD(sorted)

	suggestion := &ThresholdSuggestion{
		MetricP50:    roundTo(p50, 2),
		MetricP90:    roundTo(p90, 2),
		MetricP95:    roundTo(p95, 2),
		MetricP99:    roundTo(p99, 2),
		MetricMedian: roundTo(med, 2),
		MetricMAD:    roundTo(madVal, 2),
		Confidence:   "low", // Low confidence since we only have firing values, not full metric history
	}

	if isGreaterThanOperator(alertDef.Operator) {
		suggested, method := computeUpperThreshold(sorted, med, madVal, p95)
		suggested = applySanityCap(suggested, alertDef.CurrentThreshold, p99)
		suggestion.SuggestedThreshold = roundTo(suggested, 2)
		suggestion.Method = method
	} else {
		suggested, method := computeLowerThreshold(sorted, med, madVal)
		suggestion.SuggestedThreshold = roundTo(suggested, 2)
		suggestion.Method = method
	}

	suggestion.Reason = fmt.Sprintf(
		"Based on %d stored firing values (no full metric history). Method: %s, median=%.2f, MAD=%.2f. Consider fetching full metric history for higher confidence.",
		len(sorted), suggestion.Method, med, madVal)
	suggestion.RecommendationType = "tune_threshold"

	return suggestion
}

// computeDurationRecommendation sets the recommendation type and optional duration suggestion
// based on alert quality transient patterns.
func computeDurationRecommendation(suggestion *ThresholdSuggestion, alertDef *AlertDefinition, alertQuality *AlertQualityScore) {
	if alertQuality == nil {
		if suggestion.EstimatedReduction > 0 {
			suggestion.RecommendationType = "tune_threshold"
		} else {
			suggestion.RecommendationType = "none"
		}
		return
	}

	// A longer wait is advised when most firings clear within minutes and the rule's current
	// wait is known — see suggestWait.
	current, known := currentWait(alertDef)
	advice := suggestWait(alertQuality, current, known)
	isTransient := advice != nil
	hasThresholdSuggestion := suggestion.EstimatedReduction > 10

	switch {
	// Never resolving is a reason to look at the rule, not evidence that it is safe to turn off.
	case alertQuality.Classification == "broken":
		suggestion.RecommendationType = "review_alert"
		suggestion.DurationReason = "Alert never resolves — investigate the root cause."

	case isTransient && hasThresholdSuggestion:
		suggestion.RecommendationType = "tune_both"
		advice.applyTo(suggestion)

	case isTransient && !hasThresholdSuggestion:
		suggestion.RecommendationType = "increase_duration"
		advice.applyTo(suggestion)

	case hasThresholdSuggestion:
		suggestion.RecommendationType = "tune_threshold"

	default:
		suggestion.RecommendationType = "none"
	}
}

// alertRuleWhereClause returns the WHERE condition and first arg for querying events
// by alert rule identity for a given source. Returns empty string if key is missing.
func alertRuleWhereClause(source, alertRuleKey string) (whereCondition string, sourceFilter string) {
	switch source {
	case "AWS_CloudWatch_Alarm":
		return "labels->>'aws_event_arn' = $1", ""
	case "azure_monitor_webhook", "Azure_Monitor_Alert":
		return "COALESCE(labels->>'azure_alert_name', labels->>'alertname') = $1", ""
	case "prometheus", "prometheus_alertmanager_webhook":
		// source is one of this switch's own literals, never caller input.
		return "labels->>'alertname' = $1", fmt.Sprintf("AND source = '%s'", source)
	case "GCP_Metric_Alert":
		return "labels->>'gcp_policy_id' = $1", ""
	case "pagerduty_webhook":
		// aggregation_key equals COALESCE(nb_alert_name, alertname) for pagerduty events;
		// filtering it hits the (tenant, cloud_account_id, aggregation_key) index and
		// avoids detoasting the labels JSONB per row.
		return "aggregation_key = $1", "AND source = 'pagerduty_webhook'"
	default:
		return "", ""
	}
}

// minResolvedForTransient is how many firings must carry a real duration (a start and a later
// end) before the share of short ones is used as evidence.
const minResolvedForTransient = 5

// transientShare is the share of resolved firings that cleared within the transient cutoff. Below
// minResolvedForTransient it is 0: two short firings out of a hundred that carry no end time would
// otherwise read as "100% transient" and recommend a longer wait.
func transientShare(transientCount, resolvedCount int) float64 {
	if resolvedCount < minResolvedForTransient {
		return 0
	}
	return roundTo(float64(transientCount)/float64(resolvedCount), 4)
}

// computeAlertQuality classifies alert health based on firing patterns from the events table.
func computeAlertQuality(ctx context.Context, db *sqlx.DB, source, alertRuleKey, cloudAccountID, tenantID string) *AlertQualityScore {
	if alertRuleKey == "" || cloudAccountID == "" {
		return nil
	}

	whereCondition, sourceFilter := alertRuleWhereClause(source, alertRuleKey)
	if whereCondition == "" {
		return nil
	}

	var result struct {
		Total          int        `db:"total"`
		FlappingCount  int        `db:"flapping_count"`
		AvgDuration    *float64   `db:"avg_duration"`
		ResolvedCount  int        `db:"resolved_count"`
		EngagedCount   int        `db:"engaged_count"`
		TransientCount int        `db:"transient_count"`
		InstantCount   int        `db:"instant_count"`
		Short60        int        `db:"short_60"`
		Short120       int        `db:"short_120"`
		Short180       int        `db:"short_180"`
		Short330       int        `db:"short_330"`
		DurationP90    *float64   `db:"duration_p90"`
		FirstFire      *time.Time `db:"first_fire"`
		LastFire       *time.Time `db:"last_fire"`
	}

	query := fmt.Sprintf(`
		SELECT
			COUNT(*) as total,
			COUNT(*) FILTER (WHERE ends_at IS NOT NULL AND ends_at > starts_at
				AND EXTRACT(EPOCH FROM (ends_at - starts_at)) < 300) as flapping_count,
			AVG(EXTRACT(EPOCH FROM (ends_at - starts_at)))
				FILTER (WHERE ends_at IS NOT NULL AND ends_at > starts_at) as avg_duration,
			COUNT(*) FILTER (WHERE ends_at IS NOT NULL AND ends_at > starts_at) as resolved_count,
			COUNT(*) FILTER (WHERE nb_status_changed_by IS NOT NULL) as engaged_count,
			COUNT(*) FILTER (WHERE ends_at IS NOT NULL AND ends_at > starts_at
				AND EXTRACT(EPOCH FROM (ends_at - starts_at)) < 660) as transient_count,
			COUNT(*) FILTER (WHERE ends_at IS NOT NULL AND ends_at = starts_at) as instant_count,
			COUNT(*) FILTER (WHERE ends_at IS NOT NULL AND ends_at > starts_at
				AND EXTRACT(EPOCH FROM (ends_at - starts_at)) < 60) as short_60,
			COUNT(*) FILTER (WHERE ends_at IS NOT NULL AND ends_at > starts_at
				AND EXTRACT(EPOCH FROM (ends_at - starts_at)) < 120) as short_120,
			COUNT(*) FILTER (WHERE ends_at IS NOT NULL AND ends_at > starts_at
				AND EXTRACT(EPOCH FROM (ends_at - starts_at)) < 180) as short_180,
			COUNT(*) FILTER (WHERE ends_at IS NOT NULL AND ends_at > starts_at
				AND EXTRACT(EPOCH FROM (ends_at - starts_at)) < 330) as short_330,
			PERCENTILE_CONT(0.9) WITHIN GROUP (
				ORDER BY EXTRACT(EPOCH FROM (ends_at - starts_at))
			) FILTER (WHERE ends_at IS NOT NULL AND ends_at > starts_at) as duration_p90,
			MIN(starts_at) as first_fire,
			MAX(starts_at) as last_fire
		FROM events
		WHERE %s AND cloud_account_id = $2 AND tenant = $3
		  %s
		  AND starts_at > NOW() - INTERVAL '30 days'
	`, whereCondition, sourceFilter)

	err := db.GetContext(ctx, &result, query, alertRuleKey, cloudAccountID, tenantID)
	if err != nil || result.Total == 0 {
		return nil
	}

	total := float64(result.Total)
	score := &AlertQualityScore{
		FlappingRate:   roundTo(float64(result.FlappingCount)/total, 4),
		ResolutionRate: roundTo(float64(result.ResolvedCount)/total, 4),
		EngagementRate: roundTo(float64(result.EngagedCount)/total, 4),
		InstantRate:    roundTo(float64(result.InstantCount)/total, 4),
	}

	// Transient rate = events resolving within 10 min / total resolved (excludes instant events).
	// The cutoff carries a minute of slack: alert routers deliver resolves on a fixed interval, so a
	// firing that clears at the 10-minute mark is recorded a few seconds past it.
	score.TransientRate = transientShare(result.TransientCount, result.ResolvedCount)
	score.TotalCount = result.Total
	score.ResolvedCount = result.ResolvedCount
	// One count per waitLadder step, in ladder order; the last is the transient count.
	shortCounts := []int{result.Short60, result.Short120, result.Short180, result.Short330, result.TransientCount}
	for i, step := range waitLadder {
		score.ShortFirings = append(score.ShortFirings, ShortFiringCount{WithinSeconds: step.within, Count: shortCounts[i]})
	}

	if result.AvgDuration != nil {
		score.MeanTimeToClose = roundTo(*result.AvgDuration, 0)
	}
	if result.DurationP90 != nil {
		score.DurationP90 = roundTo(*result.DurationP90, 0)
	}

	// Compute firing frequency (events per day)
	if result.FirstFire != nil && result.LastFire != nil {
		days := result.LastFire.Sub(*result.FirstFire).Hours() / 24
		if days < 1 {
			days = 1
		}
		score.FiringFrequency = roundTo(total/days, 2)
	}

	classifyAlertQuality(score)
	return score
}

// classifyAlertQuality assigns classification and recommendation based on quality metrics.
// Priority order matters: false_positive > no-lifecycle spam > broken > noisy_but_real > noisy_ignored > healthy.
func classifyAlertQuality(score *AlertQualityScore) {
	// Fires regularly, clears on its own, and nobody acts on it here. That alone does not make an
	// alert false — most alerts are handled in the paging tool, so engagement is near zero for real
	// ones too. What separates noise from a real condition is how long the firings stay open.
	unattended := score.FiringFrequency > 0.5 && score.ResolutionRate > 0.5 && score.EngagementRate < 0.1

	switch {
	// 1. False positive: unattended, and most firings clear within minutes
	case unattended && score.TransientRate > 0.7:
		score.Classification = "false_positive"
		score.Recommendation = "increase_duration"

	// 2. No-lifecycle spam: fires many times a day as instant-closed events (ends_at == starts_at,
	// typical for activity-log style alerts with no resolution semantics) and nobody ever engages.
	// Without this case such rules fall through to "healthy" because the broken case below
	// deliberately excludes instant-dominated rules.
	case score.FiringFrequency > 5 && score.InstantRate >= 0.5 && score.EngagementRate < 0.1:
		score.Classification = "false_positive"
		score.Recommendation = "investigate"

	// 3. Broken: never resolves (but only if instant events aren't dominating)
	case score.ResolutionRate < 0.1 && score.InstantRate < 0.5:
		score.Classification = "broken"
		score.Recommendation = "investigate"

	// 4. Noisy but real: fires often, resolves, and humans act on it
	case score.FiringFrequency > 1 && score.ResolutionRate > 0.5 && score.EngagementRate > 0.1:
		score.Classification = "noisy_but_real"
		if score.TransientRate > 0.7 {
			score.Recommendation = "increase_duration"
		} else {
			score.Recommendation = "tune_threshold"
		}

	// 5. Noisy ignored: unattended, but the firings stay open, so the condition behind them is
	// real. Never recommend disabling on this evidence.
	case unattended:
		score.Classification = "noisy_ignored"
		score.Recommendation = "tune_threshold"

	// 6. Healthy: low frequency or well-engaged
	default:
		score.Classification = "healthy"
		score.Recommendation = "no_action"
	}
}

// qualityOnlyRecommendation maps an alert-quality recommendation onto the
// metric_stats.recommendation_type vocabulary the suggestions UI renders, for rules
// where no numeric threshold suggestion is possible (metric not fetchable). A numeric
// tune is off the table there, so tune_threshold degrades to review_alert. Firing history
// alone never maps to disable. An empty return means the verdict is not actionable and the
// rule keeps today's skipped status.
func qualityOnlyRecommendation(q *AlertQualityScore, wait *waitAdvice) string {
	if q == nil {
		return ""
	}
	switch q.Recommendation {
	case "increase_duration":
		// "Wait longer" is advice only with a wait to set. Without one (the rule's current wait
		// is unknown, or it already waits as long as advice may ask) the rule goes to review.
		if wait == nil {
			return "review_alert"
		}
		return "increase_duration"
	case "investigate", "tune_threshold":
		return "review_alert"
	default:
		return ""
	}
}

// --- Helpers ---

// calcStep computes a step/period that keeps datapoints under the CloudWatch 1440 limit.
// Returns at least 5 minutes, rounded up to the nearest minute.
func calcStep(start, end time.Time) time.Duration {
	totalSeconds := end.Sub(start).Seconds()
	minPeriod := totalSeconds / 1440
	stepSeconds := math.Ceil(minPeriod/60) * 60 // round up to nearest minute
	if stepSeconds < 300 {
		stepSeconds = 300
	}
	return time.Duration(stepSeconds) * time.Second
}

// GetLabelsMap extracts the labels map from a models.Event
func GetLabelsMap(ev models.Event) map[string]interface{} {
	if ev.Labels == nil {
		return nil
	}
	labelsMap, ok := ev.Labels.Object().(map[string]interface{})
	if !ok {
		return nil
	}
	return labelsMap
}

// metricsResponseToHistory converts QueryMetricsResponse to MetricHistory
func metricsResponseToHistory(resp cloud.QueryMetricsResponse, startTime, endTime time.Time, stepSeconds int, threshold float64, isGT bool) *MetricHistory {
	if len(resp.Items) == 0 {
		return nil
	}

	// Phase B — build a cleaned MetricHistory per item and select the one that fires the most, rather
	// than blindly taking Items[0] (multi-resource alerts were silently truncated). Zip timestamps+
	// values and drop NaN/±Inf points — a ratio metric (e.g. x/0) can emit +Inf, which otherwise
	// poisons every downstream statistic (p95/p99/MAD become Inf) and launders into a degenerate row.
	var histories []*MetricHistory
	for _, item := range resp.Items {
		timestamps := make([]int64, 0, len(item.Timestamps))
		values := make([]float64, 0, len(item.Values))
		for i := 0; i < len(item.Timestamps) && i < len(item.Values); i++ {
			v := item.Values[i]
			if math.IsNaN(v) || math.IsInf(v, 0) {
				continue
			}
			timestamps = append(timestamps, item.Timestamps[i].Unix())
			values = append(values, v)
		}
		if len(values) == 0 {
			continue
		}
		histories = append(histories, &MetricHistory{
			Timestamps: timestamps,
			Values:     values,
			StartTime:  startTime.Format(time.RFC3339),
			EndTime:    endTime.Format(time.RFC3339),
			Step:       stepSeconds,
		})
	}
	if len(histories) == 0 {
		return nil
	}
	return selectFiringSeries(histories, threshold, isGT)
}

// computeMedian returns the median of a sorted slice
func computeMedian(sorted []float64) float64 {
	return percentile(sorted, 50)
}

// computeMAD returns the Median Absolute Deviation: median(|xi - median(X)|)
// MAD is robust to outliers — a single spike won't distort it like standard deviation would.
func computeMAD(sorted []float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	med := computeMedian(sorted)
	deviations := make([]float64, len(sorted))
	for i, v := range sorted {
		deviations[i] = math.Abs(v - med)
	}
	sort.Float64s(deviations)
	return computeMedian(deviations)
}

// computeIQR returns the Interquartile Range: P75 - P25
func computeIQR(sorted []float64) float64 {
	return percentile(sorted, 75) - percentile(sorted, 25)
}

// percentile computes the p-th percentile of a sorted slice
func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	if len(sorted) == 1 {
		return sorted[0]
	}
	rank := p / 100 * float64(len(sorted)-1)
	lower := int(math.Floor(rank))
	upper := int(math.Ceil(rank))
	if lower == upper || upper >= len(sorted) {
		return sorted[lower]
	}
	frac := rank - float64(lower)
	return sorted[lower] + frac*(sorted[upper]-sorted[lower])
}

// estimateReduction estimates what % of firings would be eliminated by the new threshold
func estimateReduction(sorted []float64, currentThreshold, suggestedThreshold float64, isGreaterThan bool) float64 {
	if len(sorted) == 0 {
		return 0
	}

	currentFireCount := 0
	newFireCount := 0

	for _, v := range sorted {
		if isGreaterThan {
			if v > currentThreshold {
				currentFireCount++
			}
			if v > suggestedThreshold {
				newFireCount++
			}
		} else {
			if v < currentThreshold {
				currentFireCount++
			}
			if v < suggestedThreshold {
				newFireCount++
			}
		}
	}

	if currentFireCount == 0 {
		return 0
	}

	return math.Round(float64(currentFireCount-newFireCount) / float64(currentFireCount) * 100)
}

func isGreaterThanOperator(op string) bool {
	op = strings.ToLower(op)
	return strings.Contains(op, "greater") || op == ">" || op == ">="
}

func isLessThanOperator(op string) bool {
	op = strings.ToLower(op)
	return strings.Contains(op, "less") || op == "<" || op == "<="
}

func roundTo(val float64, decimals int) float64 {
	pow := math.Pow(10, float64(decimals))
	return math.Round(val*pow) / pow
}

// parseISODurationToSeconds parses ISO 8601 duration like "PT5M" to seconds
func parseISODurationToSeconds(duration string) int {
	duration = strings.ToUpper(strings.TrimSpace(duration))
	if !strings.HasPrefix(duration, "PT") {
		return 0
	}
	duration = strings.TrimPrefix(duration, "PT")

	totalSeconds := 0
	current := ""
	for _, c := range duration {
		if c >= '0' && c <= '9' {
			current += string(c)
		} else {
			val, err := strconv.Atoi(current)
			if err != nil {
				current = ""
				continue
			}
			switch c {
			case 'H':
				totalSeconds += val * 3600
			case 'M':
				totalSeconds += val * 60
			case 'S':
				totalSeconds += val
			}
			current = ""
		}
	}
	return totalSeconds
}

// ExtractAlertRuleKey returns the stable alert identity key for a given source and labels.
// This key is used to group events by alert rule (not by fingerprint).
func ExtractAlertRuleKey(source string, labels map[string]interface{}) string {
	switch source {
	case "prometheus", "prometheus_alertmanager_webhook":
		key, _ := labels["alertname"].(string)
		return key
	case "pagerduty_webhook":
		key, _ := labels["nb_alert_name"].(string)
		if key == "" {
			key, _ = labels["alertname"].(string)
		}
		return key
	case "AWS_CloudWatch_Alarm":
		key, _ := labels["aws_event_arn"].(string)
		return key
	case "azure_monitor_webhook", "Azure_Monitor_Alert":
		if key, _ := labels["azure_alert_name"].(string); key != "" {
			return key
		}
		key, _ := labels["alertname"].(string)
		return key
	case "GCP_Metric_Alert":
		key, _ := labels["gcp_policy_id"].(string)
		return key
	default:
		return ""
	}
}

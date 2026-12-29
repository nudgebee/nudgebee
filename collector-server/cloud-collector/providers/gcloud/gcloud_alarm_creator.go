package gcloud

import (
	"encoding/json"
	"fmt"
	"nudgebee/collector/cloud/providers"
	"regexp"
	"sort"
	"strings"
	"time"

	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/protobuf/types/known/durationpb"
	"google.golang.org/protobuf/types/known/wrapperspb"
)

// CreateGCPAlertPolicy creates a GCP alert policy using the provided configuration
func CreateGCPAlertPolicy(ctx providers.CloudProviderContext, account providers.Account, config providers.AlarmCreationConfig, projectID string) error {
	// Validate configuration before creating
	if err := ValidateGCPAlarmConfig(config); err != nil {
		return fmt.Errorf("invalid alarm configuration: %w", err)
	}

	// Get account-scoped session to use proper credentials
	session, err := getGcloudSessionFromAccount(ctx, account)
	if err != nil {
		return fmt.Errorf("failed to get gcloud session: %w", err)
	}

	client, err := monitoring.NewAlertPolicyClient(ctx.GetContext(), session.Opts...)
	if err != nil {
		return fmt.Errorf("failed to create alert policy client: %w", err)
	}
	defer func() {
		if cerr := client.Close(); cerr != nil {
			ctx.GetLogger().Warn("failed to close alert policy client", "error", cerr)
		}
	}()

	// Build condition based on whether it's a simple metric or metric math
	var conditions []*monitoringpb.AlertPolicy_Condition

	if len(config.Metrics) > 0 {
		// Metric math alarm with MQL
		condition, err := buildMQLCondition(config)
		if err != nil {
			return fmt.Errorf("failed to build MQL condition: %w", err)
		}
		conditions = append(conditions, condition)
	} else {
		// Simple metric alarm
		condition, err := buildSimpleCondition(config)
		if err != nil {
			return fmt.Errorf("failed to build simple condition: %w", err)
		}
		conditions = append(conditions, condition)
	}

	// Convert comparison operator
	comparisonType := convertComparisonOperator(config.ComparisonOperator)

	// Build alert policy
	policy := &monitoringpb.AlertPolicy{
		DisplayName:          config.AlarmName,
		Conditions:           conditions,
		Combiner:             monitoringpb.AlertPolicy_OR,
		Enabled:              wrapperspb.Bool(true),
		NotificationChannels: config.NotificationTargets,
	}

	// Set comparison in the first condition
	if len(conditions) > 0 && conditions[0].GetConditionThreshold() != nil {
		conditions[0].GetConditionThreshold().Comparison = comparisonType
	}

	// Create the alert policy
	req := &monitoringpb.CreateAlertPolicyRequest{
		Name:        fmt.Sprintf("projects/%s", projectID),
		AlertPolicy: policy,
	}

	_, err = client.CreateAlertPolicy(ctx.GetContext(), req)
	if err != nil {
		return fmt.Errorf("failed to create alert policy: %w", err)
	}

	return nil
}

// CreateGCPAlertPolicyFromRecommendation creates a GCP alert policy from a recommendation's data
func CreateGCPAlertPolicyFromRecommendation(ctx providers.CloudProviderContext, account providers.Account, recommendation providers.Recommendation) error {
	// Extract alarm config from recommendation data
	alarmConfigData, ok := recommendation.Data["alarm_config"]
	if !ok {
		return fmt.Errorf("alarm_config not found in recommendation data")
	}

	// Convert to AlarmCreationConfig
	var alarmConfig providers.AlarmCreationConfig
	configBytes, err := json.Marshal(alarmConfigData)
	if err != nil {
		return fmt.Errorf("failed to marshal alarm config: %w", err)
	}

	if err := json.Unmarshal(configBytes, &alarmConfig); err != nil {
		return fmt.Errorf("failed to unmarshal alarm config: %w", err)
	}

	// Extract project ID from recommendation data or resource ID
	projectID := extractProjectID(recommendation.ResourceId)
	if projectID == "" {
		if pid, ok := recommendation.Data["project_id"].(string); ok {
			projectID = pid
		}
	}
	if projectID == "" {
		return fmt.Errorf("project ID not found in recommendation data or resource ID")
	}

	// Create the alert policy
	return CreateGCPAlertPolicy(ctx, account, alarmConfig, projectID)
}

// buildGCPAlarmConfig builds an AlarmCreationConfig from a resource and alarm template.
// This is used to populate the alarm_config field in recommendation data so the frontend
// can show the "Create Alarm" button. Dimensions scope the alert to a specific resource.
func buildGCPAlarmConfig(resource providers.Resource, template providers.AlarmTemplate, threshold float64, dimensions []providers.AlarmDimension) providers.AlarmCreationConfig {
	return providers.AlarmCreationConfig{
		AlarmName:          fmt.Sprintf("%s-%s", template.Name, resource.Id),
		MetricName:         template.Configuration.MetricName,
		MetricTypeFilter:   template.Configuration.MetricTypeFilter,
		MetricLabelFilters: template.Configuration.MetricLabelFilters,
		ResourceType:       template.Configuration.ResourceType,
		Namespace:          template.Configuration.Namespace,
		Statistic:          template.Configuration.Statistic,
		Period:             template.Configuration.Period,
		EvaluationPeriods:  template.Configuration.EvaluationPeriods,
		DatapointsToAlarm:  template.Configuration.DatapointsToAlarm,
		Threshold:          threshold,
		ComparisonOperator: template.Configuration.ComparisonOperator,
		TreatMissingData:   template.Configuration.TreatMissingData,
		Dimensions:         dimensions,
	}
}

// ValidateGCPAlarmConfig validates a GCP alarm configuration
func ValidateGCPAlarmConfig(config providers.AlarmCreationConfig) error {
	if config.AlarmName == "" {
		return fmt.Errorf("alarm name is required")
	}
	if config.Period <= 0 {
		return fmt.Errorf("period must be greater than 0")
	}
	if config.EvaluationPeriods <= 0 {
		return fmt.Errorf("evaluation periods must be greater than 0")
	}
	if config.ComparisonOperator == "" {
		return fmt.Errorf("comparison operator is required")
	}

	// Validate based on alarm type
	if len(config.Metrics) > 0 {
		// Metric math alarm - validate metrics
		hasReturnData := false
		for _, metric := range config.Metrics {
			if metric.ReturnData {
				hasReturnData = true
				break
			}
		}
		if !hasReturnData {
			return fmt.Errorf("at least one metric must have return_data: true for metric math alarms")
		}
	} else {
		// Simple metric alarm - validate basic fields
		if config.MetricName == "" {
			return fmt.Errorf("metric name is required for simple metric alarms")
		}
	}

	return nil
}

// resolveGCPMetricFilter returns the monitored resource type and the fully-qualified
// Cloud Monitoring metric type used to build an alert policy filter for a simple-metric
// alarm. It prefers the authoritative values carried from the alarm template
// (ResourceType / MetricTypeFilter); for GCP, config.MetricName is only a short display
// label (e.g. "DiskUtilization") and is NOT a valid metric.type.
func resolveGCPMetricFilter(config providers.AlarmCreationConfig) (resourceType, metricType string, err error) {
	return resolveGCPMetricAndResource(config.Namespace, config.MetricName, config.MetricTypeFilter, config.ResourceType)
}

// resolveGCPMetricAndResource resolves the fully-qualified Cloud Monitoring metric type
// and monitored resource type from whatever a (possibly stale) alarm config carries.
//
// Fresh recommendations (see #32489) carry the authoritative metricTypeFilter/resourceType
// straight from the alarm template, so those are used verbatim. Recommendations stored
// before that fix carry only the short display label (metricName, e.g. "DiskUtilization")
// plus the namespace — neither of which is a valid metric.type. For those we recover the
// missing fields from the alarm template that owns this (namespace, metricName) pair, i.e.
// the exact values a freshly-generated recommendation would carry, so "Create Alarm" keeps
// working without regenerating the recommendation. getResourceTypeFromMetric remains as a
// last-resort fallback for metric types the templates don't describe.
func resolveGCPMetricAndResource(namespace, metricName, metricTypeFilter, resourceType string) (resType, metType string, err error) {
	metType = metricTypeFilter
	resType = resourceType

	// Recover authoritative fields for stale configs that lack them.
	if metType == "" || resType == "" {
		if tplMetricType, tplResourceType, ok := lookupGCPTemplateMetricFields(namespace, metricName); ok {
			if metType == "" {
				metType = tplMetricType
			}
			if resType == "" {
				resType = tplResourceType
			}
		}
	}

	if metType == "" {
		metType = metricName
	}

	if resType == "" {
		resType, err = getResourceTypeFromMetric(metType)
		if err != nil {
			return "", "", err
		}
	}

	return resType, metType, nil
}

// lookupGCPTemplateMetricFields recovers the fully-qualified metric type and monitored
// resource type for a metric identified by its namespace and short display label, by
// matching against the embedded alarm templates — the same source of truth used to
// generate recommendations. Returns ok=false when no template describes the pair.
func lookupGCPTemplateMetricFields(namespace, metricName string) (metricType, resourceType string, ok bool) {
	if namespace == "" || metricName == "" {
		return "", "", false
	}

	seen := make(map[string]struct{})
	for _, templates := range GetAllGCPTemplates() {
		for i := range templates {
			cfg := templates[i].Configuration
			if cfg.Namespace != namespace || cfg.MetricName != metricName {
				continue
			}
			if cfg.MetricTypeFilter == "" && cfg.ResourceType == "" {
				continue
			}
			// Guard against templates in different service files describing the
			// same (namespace, metricName) pair with conflicting fields.
			key := cfg.MetricTypeFilter + "|" + cfg.ResourceType
			if _, dup := seen[key]; !dup {
				seen[key] = struct{}{}
			}
			metricType = cfg.MetricTypeFilter
			resourceType = cfg.ResourceType
		}
	}

	if len(seen) != 1 {
		// No match, or ambiguous match across templates — let the caller fall back.
		return "", "", false
	}
	return metricType, resourceType, true
}

// buildSimpleCondition builds a condition for a simple metric alarm
func buildSimpleCondition(config providers.AlarmCreationConfig) (*monitoringpb.AlertPolicy_Condition, error) {
	// Determine the monitored resource type and fully-qualified metric type
	resourceType, metricType, err := resolveGCPMetricFilter(config)
	if err != nil {
		return nil, fmt.Errorf("failed to determine resource type: %w", err)
	}

	// Build filter for metric - MUST include resource.type for GCP
	filter := fmt.Sprintf(`resource.type="%s" AND metric.type="%s"`, escapeLogFilterValue(resourceType), escapeLogFilterValue(metricType))
	if len(config.Dimensions) > 0 {
		for _, dim := range config.Dimensions {
			// The label name is written bare, so it must be a plain label key.
			if !gcpLabelKeyRe.MatchString(dim.Name) {
				return nil, fmt.Errorf("invalid dimension name %q", dim.Name)
			}
			filter += fmt.Sprintf(` AND resource.labels.%s="%s"`, dim.Name, escapeLogFilterValue(dim.Value))
		}
	}

	// Metric-label filters are template constants (e.g. response_code_class="5xx"
	// on an error-rate alert). Append in sorted key order so identical configs
	// always build the identical filter string.
	if len(config.MetricLabelFilters) > 0 {
		keys := make([]string, 0, len(config.MetricLabelFilters))
		for k := range config.MetricLabelFilters {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			filter += " AND " + metricLabelClause(k, config.MetricLabelFilters[k])
		}
	}

	// Build aggregation
	aggregation := &monitoringpb.Aggregation{
		AlignmentPeriod:  durationpb.New(time.Duration(config.Period) * time.Second),
		PerSeriesAligner: convertStatisticToAligner(config.Statistic),
	}
	if config.CrossSeriesReducer != "" {
		reducer, ok := monitoringpb.Aggregation_Reducer_value[config.CrossSeriesReducer]
		if !ok {
			return nil, fmt.Errorf("unknown cross-series reducer %q", config.CrossSeriesReducer)
		}
		aggregation.CrossSeriesReducer = monitoringpb.Aggregation_Reducer(reducer)
		aggregation.GroupByFields = config.GroupByFields
	}

	return &monitoringpb.AlertPolicy_Condition{
		DisplayName: config.AlarmName,
		Condition: &monitoringpb.AlertPolicy_Condition_ConditionThreshold{
			ConditionThreshold: &monitoringpb.AlertPolicy_Condition_MetricThreshold{
				Filter:         filter,
				Aggregations:   []*monitoringpb.Aggregation{aggregation},
				Duration:       durationpb.New(time.Duration(config.Period*config.EvaluationPeriods) * time.Second),
				ThresholdValue: config.Threshold,
			},
		},
	}, nil
}

// metricLabelClause renders one pinned metric-label comparison for a Cloud
// Monitoring filter. INT64-typed labels (e.g. the HTTPS load balancer's
// response_code_class, whose values are 200/300/400/500) must be compared
// unquoted; string-typed labels stay quoted. The value's shape decides:
// all-digits renders numeric. A leading "!" marks negation (e.g. "!OK" for
// GCS request errors renders response_code!="OK") — safe as a convention
// because GCP label values never begin with "!". Shared by the creator and
// the checker so both always agree on the rendered form.
func metricLabelClause(key, value string) string {
	op := "="
	if strings.HasPrefix(value, "!") {
		op = "!="
		value = value[1:]
	}
	if isAllDigits(value) {
		return fmt.Sprintf(`metric.labels.%s%s%s`, key, op, value)
	}
	return fmt.Sprintf(`metric.labels.%s%s"%s"`, key, op, escapeLogFilterValue(value))
}

// gcpLabelKeyRe matches a Cloud Monitoring label key.
var gcpLabelKeyRe = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// buildMQLCondition builds a condition using Monitoring Query Language for metric math
func buildMQLCondition(config providers.AlarmCreationConfig) (*monitoringpb.AlertPolicy_Condition, error) {
	// Build MQL query from metrics with proper threshold and comparison
	var mqlQuery string
	var hasExpression bool

	// First, try to find an expression metric
	for _, metric := range config.Metrics {
		if metric.Expression != "" && metric.ReturnData {
			// This is a math expression - use it directly
			mqlQuery = metric.Expression
			hasExpression = true
			break
		}
	}

	// If no expression found, build from metric definitions
	if !hasExpression {
		// Build query from individual metrics
		var metricQuery string
		for _, metric := range config.Metrics {
			if metric.MetricStat != nil && metric.MetricStat.Metric.MetricName != "" && metric.ReturnData {
				// Resolve the fully-qualified metric type and resource type. Like the
				// simple-metric path, the per-metric MetricName may be only a short
				// display label on stale configs, so recover the real values from the
				// alarm templates before building the fetch clause.
				resourceType, resolvedMetricType, err := resolveGCPMetricAndResource(
					metric.MetricStat.Metric.Namespace, metric.MetricStat.Metric.MetricName, "", "")
				if err != nil {
					// Last resort: fetch by the metric name as given.
					resourceType = "gce_instance"
					resolvedMetricType = metric.MetricStat.Metric.MetricName
				}

				// Build fetch clause
				metricQuery = fmt.Sprintf("fetch %s | metric '%s'", resourceType, resolvedMetricType)

				// Add aggregation if statistic is specified
				if config.Statistic != "" {
					alignerFunc := convertStatisticToMQLFunction(config.Statistic)
					metricQuery += fmt.Sprintf(" | group_by [], [val: %s(val())]", alignerFunc)
				}
				break
			}
		}

		// If still no query built and we have a metric name in config, use that
		if metricQuery == "" && config.MetricName != "" {
			resourceType, metricType, err := resolveGCPMetricFilter(config)
			if err != nil {
				return nil, fmt.Errorf("failed to determine resource type for metric %s: %w", config.MetricName, err)
			}
			metricQuery = fmt.Sprintf("fetch %s | metric '%s'", resourceType, metricType)
		}

		if metricQuery == "" {
			return nil, fmt.Errorf("no valid metric or expression found for MQL condition")
		}

		mqlQuery = metricQuery
	}

	// Build the comparison condition part of the query
	comparisonOp := convertComparisonOperatorToMQL(config.ComparisonOperator)

	// Append threshold condition to the query
	mqlQuery += fmt.Sprintf(" | condition val() %s %.2f", comparisonOp, config.Threshold)

	return &monitoringpb.AlertPolicy_Condition{
		DisplayName: config.AlarmName,
		Condition: &monitoringpb.AlertPolicy_Condition_ConditionMonitoringQueryLanguage{
			ConditionMonitoringQueryLanguage: &monitoringpb.AlertPolicy_Condition_MonitoringQueryLanguageCondition{
				Query:    mqlQuery,
				Duration: durationpb.New(time.Duration(config.Period*config.EvaluationPeriods) * time.Second),
			},
		},
	}, nil
}

// convertComparisonOperatorToMQL converts alarm config comparison operator to MQL operator
func convertComparisonOperatorToMQL(operator string) string {
	switch operator {
	case "GreaterThanThreshold":
		return ">"
	case "GreaterThanOrEqualToThreshold":
		return ">="
	case "LessThanThreshold":
		return "<"
	case "LessThanOrEqualToThreshold":
		return "<="
	default:
		return ">"
	}
}

// convertStatisticToMQLFunction converts alarm config statistic to MQL aggregation function
func convertStatisticToMQLFunction(statistic string) string {
	switch strings.ToLower(statistic) {
	case "average", "avg":
		return "mean"
	case "sum":
		return "sum"
	case "minimum", "min":
		return "min"
	case "maximum", "max":
		return "max"
	case "samplecount", "count":
		return "count"
	default:
		return "mean"
	}
}

// convertComparisonOperator converts alarm config comparison operator to GCP comparison type
func convertComparisonOperator(operator string) monitoringpb.ComparisonType {
	// Alarm templates carry native comparison names ("COMPARISON_GT",
	// "COMPARISON_LT", ...). Map those verbatim onto the enum — the keyword
	// mapping below only knows the AWS-style names and silently degrades
	// everything else to COMPARISON_GT (wrong for less-than templates).
	if v, ok := monitoringpb.ComparisonType_value[strings.ToUpper(operator)]; ok {
		return monitoringpb.ComparisonType(v)
	}
	switch operator {
	case "GreaterThanThreshold":
		return monitoringpb.ComparisonType_COMPARISON_GT
	case "GreaterThanOrEqualToThreshold":
		return monitoringpb.ComparisonType_COMPARISON_GE
	case "LessThanThreshold":
		return monitoringpb.ComparisonType_COMPARISON_LT
	case "LessThanOrEqualToThreshold":
		return monitoringpb.ComparisonType_COMPARISON_LE
	default:
		return monitoringpb.ComparisonType_COMPARISON_GT
	}
}

// convertStatisticToAligner converts alarm config statistic to GCP aligner
func convertStatisticToAligner(statistic string) monitoringpb.Aggregation_Aligner {
	// Alarm templates carry native aligner names ("ALIGN_MAX",
	// "ALIGN_PERCENTILE_99", ...). Map those verbatim onto the enum — the keyword
	// mapping below only knows mean/sum/min/max/count and silently degrades
	// everything else to ALIGN_MEAN, which is invalid for distribution metrics.
	if v, ok := monitoringpb.Aggregation_Aligner_value[strings.ToUpper(statistic)]; ok {
		return monitoringpb.Aggregation_Aligner(v)
	}
	switch strings.ToLower(statistic) {
	case "average", "avg":
		return monitoringpb.Aggregation_ALIGN_MEAN
	case "sum":
		return monitoringpb.Aggregation_ALIGN_SUM
	case "minimum", "min":
		return monitoringpb.Aggregation_ALIGN_MIN
	case "maximum", "max":
		return monitoringpb.Aggregation_ALIGN_MAX
	case "samplecount", "count":
		return monitoringpb.Aggregation_ALIGN_COUNT
	default:
		return monitoringpb.Aggregation_ALIGN_MEAN
	}
}

// extractProjectID extracts project ID from a GCP resource ID
func extractProjectID(resourceID string) string {
	// Resource IDs typically contain projects/{project-id}
	parts := strings.Split(resourceID, "/")
	for i, part := range parts {
		if part == "projects" && i+1 < len(parts) {
			return parts[i+1]
		}
	}
	return ""
}

// getResourceTypeFromMetric maps GCP metric names to their resource types
func getResourceTypeFromMetric(metricName string) (string, error) {
	// Map common GCP metrics to their resource types
	metricToResourceType := map[string]string{
		// Compute Engine
		"compute.googleapis.com/instance/cpu/utilization":        "gce_instance",
		"compute.googleapis.com/instance/disk/read_bytes_count":  "gce_instance",
		"compute.googleapis.com/instance/disk/write_bytes_count": "gce_instance",
		"compute.googleapis.com/instance/network/received_bytes": "gce_instance",
		"compute.googleapis.com/instance/network/sent_bytes":     "gce_instance",
		"compute.googleapis.com/instance/uptime":                 "gce_instance",

		// Cloud SQL
		"cloudsql.googleapis.com/database/cpu/utilization":    "cloudsql_database",
		"cloudsql.googleapis.com/database/memory/utilization": "cloudsql_database",
		"cloudsql.googleapis.com/database/disk/utilization":   "cloudsql_database",

		// Cloud Storage
		"storage.googleapis.com/storage/total_bytes": "gcs_bucket",
		"storage.googleapis.com/api/request_count":   "gcs_bucket",

		// GKE
		"container.googleapis.com/container/cpu/usage_time":     "k8s_container",
		"container.googleapis.com/container/memory/usage_bytes": "k8s_container",

		// Cloud Functions
		"cloudfunctions.googleapis.com/function/execution_count": "cloud_function",
		"cloudfunctions.googleapis.com/function/execution_times": "cloud_function",

		// Load Balancer
		"loadbalancing.googleapis.com/https/request_count":     "https_lb_rule",
		"loadbalancing.googleapis.com/https/backend_latencies": "https_lb_rule",

		// BigQuery
		"bigquery.googleapis.com/storage/stored_bytes":  "bigquery_project",
		"bigquery.googleapis.com/storage/table_count":   "bigquery_project",
		"bigquery.googleapis.com/job/num_in_flight":     "bigquery_project",
		"bigquery.googleapis.com/slots/total_available": "bigquery_project",
		"bigquery.googleapis.com/slots/total_allocated": "bigquery_project",
	}

	if resourceType, ok := metricToResourceType[metricName]; ok {
		return resourceType, nil
	}

	// Try to infer from metric namespace
	if strings.HasPrefix(metricName, "compute.googleapis.com/") {
		return "gce_instance", nil
	} else if strings.HasPrefix(metricName, "cloudsql.googleapis.com/") {
		return "cloudsql_database", nil
	} else if strings.HasPrefix(metricName, "storage.googleapis.com/") {
		return "gcs_bucket", nil
	} else if strings.HasPrefix(metricName, "container.googleapis.com/") {
		return "k8s_container", nil
	} else if strings.HasPrefix(metricName, "cloudfunctions.googleapis.com/") {
		return "cloud_function", nil
	} else if strings.HasPrefix(metricName, "loadbalancing.googleapis.com/") {
		return "https_lb_rule", nil
	} else if strings.HasPrefix(metricName, "bigquery.googleapis.com/") {
		return "bigquery_project", nil
	}

	// Return error for unknown metrics instead of defaulting
	return "", fmt.Errorf("unknown resource type for metric: %s", metricName)
}

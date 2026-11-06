package gcloud

import (
	"errors"
	"fmt"
	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/providers"
	"regexp"
	"slices"
	"strings"
	"unicode"

	monitoring "cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/protobuf/encoding/protojson"
)

const ServiceNameLoadBalancing = "Cloud Load Balancing"

// validResourceID guards against filter-string injection; it admits the
// characters legal in GCP resource ids — including tilde/plus/percent, which
// Pub/Sub subscription and topic ids may contain.
var validResourceID = regexp.MustCompile(`^[a-zA-Z0-9._:/~+%-]+$`)

// AlarmCheckResult contains alarm check result
type AlarmCheckResult struct {
	AlarmExists bool
	AlarmName   string
	AlarmState  string
}

// ErrAlertPoliciesUnknown means the resource carries no alert policy listing:
// the sync that stored it could not list the project's policies, or predates
// the listing being stored for every resource. Whether the alarm exists is then
// unknown, not missing.
var ErrAlertPoliciesUnknown = errors.New("alert policies unknown")

// IsAlarmMissing checks if alarm matching template exists for resource. It
// returns ErrAlertPoliciesUnknown when the resource has no listing to check.
func IsAlarmMissing(resource providers.Resource, template providers.AlarmTemplate, resourceFilter string) (bool, error) {
	alertDetails, ok := resource.Meta["AlertPolicies"]
	if !ok || alertDetails == nil {
		return false, ErrAlertPoliciesUnknown
	}

	alertArray, ok := alertDetails.([]interface{})
	if !ok {
		return true, nil
	}

	if len(alertArray) == 0 {
		return true, nil
	}

	for _, alertInterface := range alertArray {
		exists, err := doesAlertMatchTemplate(alertInterface, template, resourceFilter)
		if err != nil {
			continue
		}
		if exists {
			return false, nil
		}
	}

	return true, nil
}

// doesAlertMatchTemplate checks if alert matches template
func doesAlertMatchTemplate(alertInterface interface{}, template providers.AlarmTemplate, resourceFilter string) (bool, error) {
	var alert monitoring.AlertPolicy

	alertBytes, err := common.MarshalJson(alertInterface)
	if err != nil {
		return false, fmt.Errorf("failed to marshal alert: %w", err)
	}

	if err := protojson.Unmarshal(alertBytes, &alert); err != nil {
		return false, fmt.Errorf("failed to unmarshal alert: %w", err)
	}

	// Check conditions
	for _, condition := range alert.Conditions {
		if matchCondition(condition, template, resourceFilter) {
			return true, nil
		}
	}

	return false, nil
}

// matchCondition checks if condition matches template
func matchCondition(condition *monitoring.AlertPolicy_Condition, template providers.AlarmTemplate, resourceFilter string) bool {
	metricThreshold := condition.GetConditionThreshold()
	if metricThreshold == nil {
		return false
	}

	policy, ok := parseMonitoringFilter(metricThreshold.Filter)
	if !ok {
		return false
	}

	// Check metric type. Prefer the template's authoritative metric_type_filter
	// (the creator side already resolves from it, see resolveGCPMetricAndResource);
	// the hardcoded getGCPMetricType mapping remains as fallback for templates
	// that predate the field.
	expectedMetric := template.Configuration.MetricTypeFilter
	if expectedMetric == "" {
		expectedMetric = getGCPMetricType(template.Configuration.Namespace, template.Configuration.MetricName)
	}
	expected := []monitoringFilterClause{{key: "metric.type", op: "=", value: expectedMetric}}

	// A template that pins metric labels (e.g. 5xx-only error rate) is not
	// satisfied by a broader alert on the same metric. metricLabelClause keeps
	// the expected form identical to what the creator emits.
	for k, v := range template.Configuration.MetricLabelFilters {
		pinned, ok := parseMonitoringFilter(metricLabelClause(k, v))
		if !ok {
			return false
		}
		expected = append(expected, pinned...)
	}
	for _, clause := range expected {
		if !slices.Contains(policy, clause) {
			return false
		}
	}

	if resourceFilter == "" {
		return true
	}
	resourceClauses, ok := parseMonitoringFilter(resourceFilter)
	if !ok {
		return false
	}

	// A policy without the resource's own clause applies project-wide, which
	// also covers the resource. Any other selector (a region, a system label, a
	// metric label such as instance_name) narrows it to less than the resource.
	// resource.type adds nothing: metric.type already implies it, and callers'
	// filters name the service's resource type, not the template's.
	for _, clause := range policy {
		if clause.key != "resource.type" && !slices.Contains(expected, clause) && !slices.Contains(resourceClauses, clause) {
			return false
		}
	}
	return true
}

// monitoringFilterClause is one `key op value` term of a Cloud Monitoring filter.
type monitoringFilterClause struct {
	key, op, value string
}

var monitoringFilterClausePattern = regexp.MustCompile(`^([A-Za-z0-9_."-]+)\s*(!=|=)\s*("(?:[^"\\]|\\.)*"|[A-Za-z0-9_.-]+)$`)

// parseMonitoringFilter reads a filter made only of AND-joined comparisons.
// Anything else (OR, NOT, parentheses, one_of, starts_with, regex) returns
// false: reporting a covered alarm as missing is visible, while treating an
// uncovered resource as covered silently hides the recommendation.
func parseMonitoringFilter(filter string) ([]monitoringFilterClause, bool) {
	terms := splitMonitoringFilterTerms(filter)
	clauses := make([]monitoringFilterClause, 0, len(terms))
	for _, term := range terms {
		match := monitoringFilterClausePattern.FindStringSubmatch(strings.TrimSpace(term))
		if match == nil {
			return nil, false
		}
		value := match[3]
		if strings.HasPrefix(value, `"`) {
			value = value[1 : len(value)-1]
		}
		clauses = append(clauses, monitoringFilterClause{key: normalizeFilterKey(match[1]), op: match[2], value: value})
	}
	return clauses, true
}

// splitMonitoringFilterTerms splits on AND outside quoted strings.
func splitMonitoringFilterTerms(filter string) []string {
	var terms []string
	start, quoted := 0, false
	for i := 0; i < len(filter); i++ {
		switch {
		case quoted && filter[i] == '\\':
			i++
		case filter[i] == '"':
			quoted = !quoted
		case !quoted && isFilterAndAt(filter, i):
			terms = append(terms, filter[start:i])
			start = i + len("AND")
			i = start - 1
		}
	}
	return append(terms, filter[start:])
}

func isFilterAndAt(filter string, i int) bool {
	end := i + len("AND")
	return i > 0 && end < len(filter) && filter[i:end] == "AND" &&
		unicode.IsSpace(rune(filter[i-1])) && unicode.IsSpace(rune(filter[end]))
}

// normalizeFilterKey folds the equivalent selector spellings Cloud Monitoring
// accepts: resource.label."x" and resource.labels.x name the same label.
func normalizeFilterKey(key string) string {
	key = strings.ReplaceAll(key, `"`, "")
	for _, prefix := range []string{"resource", "metric"} {
		if rest, ok := strings.CutPrefix(key, prefix+".label."); ok {
			return prefix + ".labels." + rest
		}
	}
	return key
}

// getGCPMetricType converts generic metric to GCP metric type
func getGCPMetricType(namespace, metricName string) string {
	switch namespace {
	case "compute.googleapis.com":
		switch metricName {
		case "CPUUtilization":
			return "compute.googleapis.com/instance/cpu/utilization"
		case "DiskReadBytes":
			return "compute.googleapis.com/instance/disk/read_bytes_count"
		case "DiskWriteBytes":
			return "compute.googleapis.com/instance/disk/write_bytes_count"
		}
	case "cloudsql.googleapis.com":
		switch metricName {
		case "CPUUtilization":
			return "cloudsql.googleapis.com/database/cpu/utilization"
		case "MemoryUtilization":
			return "cloudsql.googleapis.com/database/memory/utilization"
		case "DiskUtilization":
			return "cloudsql.googleapis.com/database/disk/utilization"
		}
	case "loadbalancing.googleapis.com":
		switch metricName {
		case "RequestCount":
			return "loadbalancing.googleapis.com/https/request_count"
		case "Latency":
			return "loadbalancing.googleapis.com/https/backend_latencies"
		}
	case "run.googleapis.com":
		switch metricName {
		case "CPUUtilization":
			return "run.googleapis.com/container/cpu/utilizations"
		case "MemoryUtilization":
			return "run.googleapis.com/container/memory/utilizations"
		}
	}

	return fmt.Sprintf("%s/%s", namespace, strings.ToLower(metricName))
}

// GetAlarmState returns alarm state from alert policy
func GetAlarmState(alertInterface interface{}) string {
	alertBytes, err := common.MarshalJson(alertInterface)
	if err != nil {
		return "UNKNOWN"
	}

	var alert monitoring.AlertPolicy
	if err := protojson.Unmarshal(alertBytes, &alert); err != nil {
		return "UNKNOWN"
	}

	// Check if enabled
	if !alert.GetEnabled().GetValue() {
		return "DISABLED"
	}

	// GCP doesn't expose real-time state in AlertPolicy
	// State is available through incidents API
	return "ENABLED"
}

// GetResourceFilterForService generates resource filter for service
func GetResourceFilterForService(serviceName, resourceID string) string {
	if !validResourceID.MatchString(resourceID) {
		return ""
	}

	switch serviceName {
	case ServiceNameCompute:
		return fmt.Sprintf(`resource.type="gce_instance" AND resource.labels.instance_id="%s"`, resourceID)
	case ServiceNameSQL:
		return fmt.Sprintf(`resource.type="cloudsql_database" AND resource.labels.database_id="%s"`, resourceID)
	case ServiceNameRun:
		return fmt.Sprintf(`resource.type="cloud_run_revision" AND resource.labels.service_name="%s"`, resourceID)
	case ServiceNameGKE:
		return fmt.Sprintf(`resource.type="k8s_cluster" AND resource.labels.cluster_name="%s"`, resourceID)
	case ServiceNameLoadBalancing:
		return fmt.Sprintf(`resource.type="https_lb_rule" AND resource.labels.forwarding_rule_name="%s"`, resourceID)
	case ServiceNamePubSub:
		return fmt.Sprintf(`resource.type="pubsub_subscription" AND resource.labels.subscription_id="%s"`, resourceID)
	case ServiceNameFunctions:
		return fmt.Sprintf(`resource.type="cloud_function" AND resource.labels.function_name="%s"`, resourceID)
	case ServiceNameStorage:
		return fmt.Sprintf(`resource.type="gcs_bucket" AND resource.labels.bucket_name="%s"`, resourceID)
	case ServiceNameMemorystore:
		// resourceID must be the full instance path (projects/.../instances/...) —
		// redis_instance's instance_id label carries the full resource name
		return fmt.Sprintf(`resource.type="redis_instance" AND resource.labels.instance_id="%s"`, resourceID)
	default:
		return fmt.Sprintf(`resource.labels.resource_id="%s"`, resourceID)
	}
}

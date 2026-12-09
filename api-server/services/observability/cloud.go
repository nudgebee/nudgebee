package observability

import (
	"encoding/json"
	"fmt"
	"nudgebee/services/cloud"
	"nudgebee/services/security"
	"sort"
	"strings"
	"time"

	"github.com/samber/lo"
)

// getStepDuration returns a step duration for cloud metrics queries.
// If stepInterval is provided (> 0), use it. Otherwise calculate from the time range.
func getStepDuration(stepInterval int, startTime, endTime *time.Time) time.Duration {
	if stepInterval > 0 {
		return time.Duration(stepInterval) * time.Second
	}
	// Default: ~60 data points across the range, minimum 60s
	if startTime != nil && endTime != nil {
		rangeSeconds := int(endTime.Sub(*startTime).Seconds())
		step := rangeSeconds / 60
		if step < 60 {
			step = 60
		}
		// Round up to a whole minute: CloudWatch rejects a Period that is not a
		// multiple of 60, and calendar ranges rarely divide evenly (#42350).
		if rem := step % 60; rem != 0 {
			step += 60 - rem
		}
		return time.Duration(step) * time.Second
	}
	return 60 * time.Second
}

type cloudLogs struct{}

// QueryLabelValues implements LogSource.
func (c *cloudLogs) QueryLabelValues(ctx *security.RequestContext, fetchLogRequest FetchLogLabelValuesRequest) ([]OutputLogLabelValue, error) {
	return []OutputLogLabelValue{}, nil
}

func (s *cloudLogs) GetLabelMapping() map[string]string {
	return map[string]string{}
}

func (s *cloudLogs) GetSupportedOperators() []string {
	return []string{"_eq", "_neq", "_contains", "_like"}
}
func (s *cloudLogs) GetQuery(ctx *security.RequestContext, fetchLogRequest FetchLogRequest) (string, error) {
	return "", nil
}

// QueryLabels implements LogSource.
func (c *cloudLogs) QueryLabels(ctx *security.RequestContext, fetchLogRequest FetchLogLabelRequest) ([]OutputLogLabel, error) {
	return []OutputLogLabel{}, nil
}

// QueryLogs implements LogSource.
func (c *cloudLogs) QueryLogs(ctx *security.RequestContext, fetchLogRequest FetchLogRequest) ([]OutputLog, error) {
	var startTime *time.Time
	var endTime *time.Time

	if fetchLogRequest.StartTime != 0 {
		startTime1 := time.UnixMilli(fetchLogRequest.StartTime)
		startTime = &startTime1
	}

	if fetchLogRequest.EndTime != 0 {
		endTime1 := time.UnixMilli(fetchLogRequest.EndTime)
		endTime = &endTime1
	}

	region := ""
	serviceName := ""
	resourceId := ""
	logGroupName := ""
	if fetchLogRequest.Request != nil {
		for k, v := range fetchLogRequest.Request {
			switch k {
			case "aws_region", "region":
				if val, ok := v.(string); ok {
					region = val
				}
			case "service_name":
				if val, ok := v.(string); ok {
					serviceName = val
				}
			case "resource_id":
				if val, ok := v.(string); ok {
					resourceId = val
				}
			case "log_group":
				if val, ok := v.(string); ok {
					logGroupName = val
				}
			}
		}
	}

	// Cap the limit to protect cloud-provider log handlers (AWS/GCP/Azure) from
	// pre-allocating large result slices when callers pass an unbounded Limit.
	// 50000 is well above any observed legitimate use (highest internal default
	// is 1000) but keeps per-request pre-allocation in single-digit MB.
	const maxCloudLogLimit = 50000
	limit := int64(100)
	if fetchLogRequest.Limit != 0 {
		limit = int64(fetchLogRequest.Limit)
	}
	if limit > maxCloudLogLimit {
		limit = maxCloudLogLimit
	}

	resp, err := cloud.QueryLogs(ctx, cloud.QueryLogsRequest{
		AccountId: fetchLogRequest.AccountId,
		Query: cloud.LogQuery{
			StartTime:    startTime,
			EndTime:      endTime,
			QueryString:  fetchLogRequest.Query,
			Region:       region,
			ServiceName:  serviceName,
			ResourceId:   resourceId,
			LogGroupName: logGroupName,
			Limit:        &limit,
		},
	})

	if err != nil {
		return []OutputLog{}, err
	}

	//convert cloud logs to o/p
	outputLogs := make([]OutputLog, len(resp.Results))
	for i, result := range resp.Results {
		labels := map[string]any{}
		for _, v := range result.Labels {
			labels[v.Label] = v.Value
		}
		// Merge the collector's structured attributes (httpRequest method/status/url,
		// trace.id, source location, …) into labels so the on-demand log viewer and
		// logs-by-trace can render request summaries instead of bare resource labels.
		// The collector emits OTel-style keys; an explicit label wins on collision so a
		// provider label is never clobbered by an attribute.
		for k, v := range result.Attributes {
			if _, exists := labels[k]; !exists {
				labels[k] = v
			}
		}
		timestamp := ""
		if result.Timestamp > 0 {
			timestamp = time.UnixMilli(result.Timestamp).Format(time.RFC3339Nano)
		}

		outputLogs[i] = OutputLog{
			Timestamp: timestamp,
			Message:   result.Message,
			Labels:    labels,
		}
	}

	return outputLogs, nil
}

type cloudMetrics struct{}

// FetchMetricLabelValues returns the distinct CloudWatch dimension values for
// the requested dimension (req.Label), discovered from the dimension sets the
// collector attaches to each metric. An optional "metric_name" in req.Request
// scopes the values to a single metric.
func (c *cloudMetrics) FetchMetricLabelValues(ctx *security.RequestContext, req FetchMetricsLabelValueRequest) ([]OutputMetricsLabelValues, error) {
	if req.Label == "" {
		return []OutputMetricsLabelValues{}, nil
	}
	serviceName, _ := requestString(req.Request, "service_name")
	metricFilter, _ := requestString(req.Request, "metric_name")

	resp, err := cloud.ListMetrics(ctx, req.AccountId, cloud.ListMetricsRequest{ServiceName: serviceName})
	if err != nil {
		return nil, err
	}

	values := dimensionValuesFromMetrics(resp.Metrics, req.Label, metricFilter)
	out := make([]OutputMetricsLabelValues, 0, len(values))
	for _, v := range values {
		out = append(out, OutputMetricsLabelValues{Value: v, Attributes: map[string]any{}})
	}
	return out, nil
}

// FetchMetricList implements MetricSource.
func (c *cloudMetrics) FetchMetricList(ctx *security.RequestContext, req FetchMetricsListRequest) ([]OutputMetrics, error) {
	serviceName := ""
	if req.Request != nil {
		if v, ok := req.Request["service_name"].(string); ok {
			serviceName = v
		}
	}

	resp, err := cloud.ListMetrics(ctx, req.AccountId, cloud.ListMetricsRequest{
		ServiceName: serviceName,
	})
	if err != nil {
		return nil, err
	}

	output := make([]OutputMetrics, 0, len(resp.Metrics))
	for _, m := range resp.Metrics {
		output = append(output, OutputMetrics{
			Metric: m.Name,
			Attributes: map[string]any{
				"namespace":  m.Namespace,
				"statistics": m.Statistics,
			},
		})
	}
	return output, nil
}

// FetchMetricsLabels returns the CloudWatch dimension keys available for a
// metric (req.MetricName), discovered from the dimension sets the collector
// attaches to each metric. With no MetricName it unions keys across all metrics
// in the service.
func (c *cloudMetrics) FetchMetricsLabels(ctx *security.RequestContext, req FetchMetricLabelsRequest) ([]OutputMetricLabels, error) {
	serviceName, _ := requestString(req.Request, "service_name")

	resp, err := cloud.ListMetrics(ctx, req.AccountId, cloud.ListMetricsRequest{ServiceName: serviceName})
	if err != nil {
		return nil, err
	}

	keys := dimensionLabelsFromMetrics(resp.Metrics, req.MetricName)
	out := make([]OutputMetricLabels, 0, len(keys))
	for _, k := range keys {
		out = append(out, OutputMetricLabels{Label: k, Attributes: map[string]any{}})
	}
	return out, nil
}

// requestString safely reads a string field from an optional request map.
func requestString(m map[string]any, key string) (string, bool) {
	if m == nil {
		return "", false
	}
	v, ok := m[key].(string)
	return v, ok
}

// dimensionLabelsFromMetrics returns the sorted, distinct dimension keys across
// the given metrics. If metricName is non-empty, only that metric contributes.
func dimensionLabelsFromMetrics(metrics []cloud.MetricListItem, metricName string) []string {
	keySet := map[string]struct{}{}
	for _, m := range metrics {
		if metricName != "" && m.Name != metricName {
			continue
		}
		for _, dimSet := range m.Dimensions {
			for k := range dimSet {
				keySet[k] = struct{}{}
			}
		}
	}
	return sortedSetKeys(keySet)
}

// dimensionValuesFromMetrics returns the sorted, distinct values for the given
// dimension key across the metrics. If metricName is non-empty, only that
// metric contributes.
func dimensionValuesFromMetrics(metrics []cloud.MetricListItem, label, metricName string) []string {
	valueSet := map[string]struct{}{}
	for _, m := range metrics {
		if metricName != "" && m.Name != metricName {
			continue
		}
		for _, dimSet := range m.Dimensions {
			if v, ok := dimSet[label]; ok && v != "" {
				valueSet[v] = struct{}{}
			}
		}
	}
	return sortedSetKeys(valueSet)
}

func sortedSetKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func (c *cloudMetrics) GetSupportedOperators() []string {
	return []string{"_eq", "_neq", "_contains", "_like"}
}

func (c *cloudMetrics) GetQuery(_ *security.RequestContext, _ FetchMetricsRequest) (string, error) {
	return "", nil
}

// cloudQueryMetrics is cloud.QueryMetrics, a variable so tests can stub the provider call.
var cloudQueryMetrics = cloud.QueryMetrics

// FetchMetricsQuery implements MetricSource.
func (c *cloudMetrics) FetchMetricsQuery(ctx *security.RequestContext, fetchMetricsRequest FetchMetricsRequest) (OutputMetricQuery, error) {

	var startTime *time.Time
	var endTime *time.Time

	if fetchMetricsRequest.StartTime != 0 {
		startTime1 := time.UnixMilli(fetchMetricsRequest.StartTime)
		startTime = &startTime1
	}

	if fetchMetricsRequest.EndTime != 0 {
		endTime1 := time.UnixMilli(fetchMetricsRequest.EndTime)
		endTime = &endTime1
	}

	region := ""
	serviceName := ""
	resourceIds := []string{}
	resourceType := ""
	metricsNames := []string{}
	metricNamespace := ""
	statistics := []string{}
	dimensions := []map[string]string{}

	if fetchMetricsRequest.Request != nil {
		for k, v := range fetchMetricsRequest.Request {
			switch k {
			case "aws_region", "azure_region", "gcp_region", "region":
				if val, ok := v.(string); ok {
					region = val
				}
			case "service_name":
				if val, ok := v.(string); ok {
					serviceName = val
				}
			case "resource_id":
				if val, ok := v.(string); ok {
					resourceIds = append(resourceIds, val)
				}
			case "resource_ids":
				switch vv := v.(type) {
				case []any:
					for _, id := range vv {
						if val, ok := id.(string); ok {
							resourceIds = append(resourceIds, val)
						}
					}
				case []string:
					resourceIds = append(resourceIds, vv...)
				}
			case "resource_type":
				if val, ok := v.(string); ok {
					resourceType = val
				}
			case "metric_name":
				if val, ok := v.(string); ok {
					metricsNames = append(metricsNames, val)
				}
			case "metric_names":
				switch vv := v.(type) {
				case []any:
					for _, id := range vv {
						if val, ok := id.(string); ok {
							metricsNames = append(metricsNames, val)
						}
					}
				case []string:
					metricsNames = append(metricsNames, vv...)
				}
			case "statistic":
				if val, ok := v.(string); ok {
					statistics = append(statistics, val)
				}
			case "statistics":
				switch vv := v.(type) {
				case []any:
					for _, id := range vv {
						if val, ok := id.(string); ok {
							statistics = append(statistics, val)
						}
					}
				case []string:
					statistics = append(statistics, vv...)
				}
			case "metric_namespace":
				if val, ok := v.(string); ok {
					metricNamespace = val
				}
			case "dimension":
				if val, ok := v.(map[string]string); ok {
					dimensions = append(dimensions, val)
				}
			case "dimensions":
				switch vv := v.(type) {
				case []any:
					for _, id := range vv {
						if val, ok := id.(map[string]string); ok {
							dimensions = append(dimensions, val)
						}
					}
				case []map[string]string:
					dimensions = append(dimensions, vv...)
				case string:
					err := json.Unmarshal([]byte(vv), &dimensions)
					if err != nil {
						ctx.GetLogger().Error("cloud: unable to parse dimensions data from alarms", "error", err, "dimensions", vv)
					}
				}
			}
		}
	}

	// One query per call: CloudWatch runs at most one Metrics Insights statement
	// per GetMetricData call, so each target gets its own call. They run in REF ID
	// order rather than map iteration order, which is randomised in Go, so a
	// multi-target panel lists its series in the same order on every refresh.
	keys := make([]string, 0, len(fetchMetricsRequest.Queries))
	for k := range fetchMetricsRequest.Queries {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	// Keys with a Metrics Insights statement each get their own call. Keys without
	// one make a call on the metric names and dimensions above, and only when no
	// key has a statement (a builder-mode request): next to statements, a blank
	// target would otherwise turn into a broad call nobody asked for. Every key
	// still gets a result.
	run := keys[:0:0]
	var empty []string
	for _, k := range keys {
		if strings.TrimSpace(fetchMetricsRequest.Queries[k]) != "" {
			run = append(run, k)
		} else {
			empty = append(empty, k)
		}
	}
	var skipped []QueryResult
	switch {
	case len(run) > 0:
		for _, k := range empty {
			skipped = append(skipped, QueryResult{QueryKey: k, Note: "Not run: this query has no Metrics Insights statement."})
		}
	case len(empty) > 0:
		run = empty[:1]
		for _, k := range empty[1:] {
			skipped = append(skipped, QueryResult{QueryKey: k, Note: fmt.Sprintf("Same request as query %s; see its result.", empty[0])})
		}
	default:
		run = []string{""} // no queries: one call on the metric names/dimensions above
	}
	keys = run

	result := []QueryResult{}
	// Calls run one after another; bound them so a panel with many targets
	// cannot multiply latency and GetMetricData cost without limit.
	var notRun []QueryResult
	if len(keys) > cloudMaxQueriesPerRequest {
		for _, k := range keys[cloudMaxQueriesPerRequest:] {
			msg := fmt.Sprintf("not run: a request runs at most %d CloudWatch queries", cloudMaxQueriesPerRequest)
			notRun = append(notRun, QueryResult{QueryKey: k, Query: fetchMetricsRequest.Queries[k], Error: &msg})
		}
		keys = keys[:cloudMaxQueriesPerRequest]
	}
	for _, queryKey := range keys {
		resp, err := cloudQueryMetrics(ctx, cloud.QueryMetricsRequest{
			AccountId: fetchMetricsRequest.AccountId,
			Query: cloud.MetricsQuery{
				ServiceName:     serviceName,
				Region:          region,
				StartDate:       startTime,
				EndDate:         endTime,
				ResourceIds:     resourceIds,
				ResourceType:    resourceType,
				MetricNames:     metricsNames,
				Step:            getStepDuration(fetchMetricsRequest.StepInterval, startTime, endTime),
				Dimensions:      dimensions,
				Statistics:      statistics,
				Query:           fetchMetricsRequest.Queries[queryKey],
				MetricNamespace: metricNamespace,
			},
		})
		if err != nil {
			if len(keys) == 1 {
				return OutputMetricQuery{}, err
			}
			// With several targets, one failing must not hide the others' series.
			errMsg := err.Error()
			result = append(result, QueryResult{QueryKey: queryKey, Query: fetchMetricsRequest.Queries[queryKey], Error: &errMsg})
			continue
		}

		//convert cloud metrics to o/p
		for _, item := range resp.Items {
			// Empty fields are left OUT rather than emitted blank: these labels name
			// the series in a chart legend, and a Metrics Insights query carries
			// neither a statistic nor a service — `statistics="", service_name=""` on
			// every series is noise in the one place the label has to be readable.
			metric := map[string]string{}
			for k, v := range map[string]string{
				"name":         item.Name,
				"statistics":   item.Statistics,
				"resource_id":  item.ResourceId,
				"region":       item.Region,
				"service_name": item.ServiceName,
			} {
				if v != "" {
					metric[k] = v
				}
			}

			values := make([]Result, 0, 1)
			values = append(values, Result{
				Metric: metric,
				Timestamps: lo.Map(item.Timestamps, func(t time.Time, _ int) int64 {
					return t.UnixMilli()
				}),
				Values: item.Values,
			})
			result = append(result, QueryResult{
				QueryKey: queryKey,
				Payload:  values,
			})
		}
	}

	result = append(result, skipped...)
	result = append(result, notRun...)
	return OutputMetricQuery{
		Results: result,
	}, nil
}

// cloudMaxQueriesPerRequest bounds the CloudWatch calls one metrics request makes.
const cloudMaxQueriesPerRequest = 10

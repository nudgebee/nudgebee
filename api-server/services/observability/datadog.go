package observability

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"net/url"
	"nudgebee/services/common"
	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/integrations"
	"nudgebee/services/query"
	"nudgebee/services/security"

	"golang.org/x/sync/errgroup"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	datadogTraceMaxRetries   = 4
	datadogTraceBaseBackoff  = 500 * time.Millisecond
	datadogTraceMaxBackoff   = 30 * time.Second
	datadogTraceBodyLogTrunc = 512
)

// fetchDatadogAPI issues a GET against the Datadog API and retries on 429
// (rate-limited) and 5xx responses. On 429 it honors the Retry-After response header
// (delta-seconds or HTTP-date), falling back to exponential backoff with jitter.
// Returns the response body bytes on 2xx.
//
// `deadline` is the wall-clock instant retrying may not pass. It exists because the
// same keys serve UI charts and background jobs, and those want opposite things: a
// chart would rather show an error than hang, while an hourly anomaly run can afford to
// wait out a rate limit. The caller decides how much to allow (see datadogRetryBudget);
// this function only enforces it. A deadline in the past means "no waiting" -- the first
// failure is returned.
//
// It is an instant rather than a duration so that a caller fetching several keys can
// compute it ONCE and share it. A per-call duration would restart the clock on every
// key, and N keys against a rate-limited Datadog would wait N times the budget --
// exactly the pinned connection the budget exists to prevent. Sharing one deadline also
// survives the keys being fetched concurrently, where decrementing a remaining budget
// would not.
func fetchDatadogAPI(ctx *security.RequestContext, requestURL string, headers map[string]string, deadline time.Time, clientOpts ...common.HttpOption) ([]byte, error) {
	var lastErr error
	var lastStatus int

	opts := append([]common.HttpOption{common.HttpWithHeaders(headers)}, clientOpts...)
	for attempt := 0; attempt <= datadogTraceMaxRetries; attempt++ {
		resp, err := common.HttpGet(requestURL, opts...)
		if err != nil {
			lastErr = err
			lastStatus = 0
			if attempt < datadogTraceMaxRetries {
				sleep := datadogBackoff(attempt)
				if !datadogCanWait(ctx, sleep, deadline, "network error", attempt) {
					return nil, fmt.Errorf("datadog request failed and the retry budget is spent: %w", err)
				}
				time.Sleep(sleep)
				continue
			}
			return nil, fmt.Errorf("failed to make request to datadog traces api after %d attempts: %w", attempt+1, err)
		}

		bodyBytes, readErr := readProviderBody(resp.Body)
		if cerr := resp.Body.Close(); cerr != nil {
			ctx.GetLogger().Warn("datadog: failed to close trace response body", "error", cerr)
		}
		if readErr != nil {
			lastErr = readErr
			lastStatus = resp.StatusCode
			if attempt < datadogTraceMaxRetries {
				sleep := datadogBackoff(attempt)
				ctx.GetLogger().Warn("datadog: trace response read error, retrying", "attempt", attempt+1, "sleep", sleep, "status", resp.StatusCode, "error", readErr)
				time.Sleep(sleep)
				continue
			}
			return nil, fmt.Errorf("failed to read datadog traces body after %d attempts (status %d): %w", attempt+1, resp.StatusCode, readErr)
		}

		switch {
		case resp.StatusCode == http.StatusTooManyRequests:
			lastStatus = resp.StatusCode
			lastErr = fmt.Errorf("datadog rate-limited (429): %s", truncateForLog(bodyBytes))
			if attempt >= datadogTraceMaxRetries {
				return nil, fmt.Errorf("datadog traces api rate-limited after %d attempts: %s", attempt+1, truncateForLog(bodyBytes))
			}
			sleep := retryAfterDelay(resp.Header.Get("Retry-After"), datadogBackoff(attempt))
			if !datadogCanWait(ctx, sleep, deadline, "rate-limited (429)", attempt) {
				return nil, fmt.Errorf("datadog rate-limited (429) and the retry budget is spent after %d attempt(s)", attempt+1)
			}
			ctx.GetLogger().Warn("datadog: trace request rate-limited, retrying",
				"attempt", attempt+1,
				"sleep", sleep,
				"retry_after_header", resp.Header.Get("Retry-After"),
			)
			time.Sleep(sleep)
			continue

		case resp.StatusCode >= 500:
			lastStatus = resp.StatusCode
			lastErr = fmt.Errorf("datadog server error %d: %s", resp.StatusCode, truncateForLog(bodyBytes))
			if attempt >= datadogTraceMaxRetries {
				return nil, fmt.Errorf("datadog traces api server error after %d attempts (status %d): %s", attempt+1, resp.StatusCode, truncateForLog(bodyBytes))
			}
			sleep := datadogBackoff(attempt)
			ctx.GetLogger().Warn("datadog: trace request server error, retrying", "attempt", attempt+1, "sleep", sleep, "status", resp.StatusCode)
			time.Sleep(sleep)
			continue

		case resp.StatusCode >= 400:
			return nil, fmt.Errorf("datadog traces api returned status %d: %s", resp.StatusCode, truncateForLog(bodyBytes))
		}

		return bodyBytes, nil
	}

	return nil, fmt.Errorf("datadog traces api exhausted retries (last status %d): %v", lastStatus, lastErr)
}

// Retry budgets. The caller picks one; these bound what it may pick.
//
// A UI chart would rather show an error than hang, so the default is deliberately
// small. A background job -- the hourly anomaly run, rightsizing -- can afford to wait
// a rate limit out, and asks for more. The ceiling exists because the budget arrives
// over the wire: without it a caller could pin a connection for as long as it liked.
const (
	datadogRetryBudgetDefault = 2 * time.Second
	datadogRetryBudgetMax     = 30 * time.Second
)

// datadogRetryBudget clamps what the caller asked for into what is allowed.
func datadogRetryBudget(seconds int) time.Duration {
	if seconds <= 0 {
		return datadogRetryBudgetDefault
	}
	if d := time.Duration(seconds) * time.Second; d < datadogRetryBudgetMax {
		return d
	}
	return datadogRetryBudgetMax
}

// datadogCanWait reports whether sleeping for `sleep` stays inside the budget, and logs
// the decision either way.
//
// The log line is the point as much as the decision: rate limiting is otherwise
// invisible -- it shows up as a slow page or a thin chart, with nothing to grep for.
// Every wait and every give-up names the reason and the delay.
func datadogCanWait(ctx *security.RequestContext, sleep time.Duration, deadline time.Time, reason string, attempt int) bool {
	if time.Now().Add(sleep).After(deadline) {
		ctx.GetLogger().Warn("datadog: giving up rather than exceeding the retry budget",
			"reason", reason, "attempt", attempt+1, "would_sleep", sleep,
			"budget_remaining", time.Until(deadline))
		return false
	}
	ctx.GetLogger().Warn("datadog: retrying after a delay",
		"reason", reason, "attempt", attempt+1, "sleep", sleep,
		"budget_remaining", time.Until(deadline))
	return true
}

// datadogBackoff returns an exponential backoff delay (capped) with ±25% jitter.
func datadogBackoff(attempt int) time.Duration {
	delay := datadogTraceBaseBackoff * time.Duration(1<<uint(attempt))
	if delay > datadogTraceMaxBackoff {
		delay = datadogTraceMaxBackoff
	}
	jitter := time.Duration(float64(delay) * 0.25 * (0.5 - float64(time.Now().UnixNano()%100)/100))
	return delay + jitter
}

// retryAfterDelay parses an HTTP Retry-After header (delta-seconds or HTTP-date).
// Returns fallback when the header is absent, malformed, or in the past.
// Result is clamped to datadogTraceMaxBackoff to avoid sleeping for hours when
// Datadog returns a long quota window.
func retryAfterDelay(header string, fallback time.Duration) time.Duration {
	header = strings.TrimSpace(header)
	if header == "" {
		return fallback
	}
	if secs, err := strconv.Atoi(header); err == nil && secs >= 0 {
		d := time.Duration(secs) * time.Second
		if d > datadogTraceMaxBackoff {
			return datadogTraceMaxBackoff
		}
		return d
	}
	if t, err := http.ParseTime(header); err == nil {
		d := time.Until(t)
		if d <= 0 {
			return fallback
		}
		if d > datadogTraceMaxBackoff {
			return datadogTraceMaxBackoff
		}
		return d
	}
	return fallback
}

func truncateForLog(b []byte) string {
	if len(b) <= datadogTraceBodyLogTrunc {
		return string(b)
	}
	return string(b[:datadogTraceBodyLogTrunc]) + "...(truncated)"
}

// DatadogSource is a LogSource implementation for Datadog.
type DatadogSource struct{}

type DatadogTraceSource struct{}

type DatadogMetricSource struct{}

func (s *DatadogMetricSource) FetchMetricsLabels(ctx *security.RequestContext, fetchMetricsRequest FetchMetricLabelsRequest) ([]OutputMetricLabels, error) {
	dd, err := integrations.GetDatadogConfigs(ctx, fetchMetricsRequest.AccountId)
	if err != nil {
		ctx.GetLogger().Error("FetchMetricList: failed to get datadog configs", "error", err)
		return nil, err
	}
	url := fmt.Sprintf("%s/api/v2/metrics/%s/tag-cardinalities", dd.BaseURL(), url.PathEscape(fetchMetricsRequest.MetricName))

	opts, err := dd.RequestOptions(map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return nil, err
	}

	body, err := common.HttpGet(url, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to make request to datadog metrics label api: %w", err)
	}

	defer func() {
		if cerr := body.Body.Close(); cerr != nil {
			ctx.GetLogger().Error("datadog metics label failed to close response body", "error", cerr)
		}
	}()
	bodyBytes, err := readProviderBody(body.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read datadog metrics label body: %w", err)
	}
	var datadogMetrics map[string]any
	if err := common.UnmarshalJson(bodyBytes, &datadogMetrics); err != nil {
		return nil, fmt.Errorf("failed to unmarshal datadog metrics label: %w", err)
	}
	var output []OutputMetricLabels
	if data, ok := datadogMetrics["data"].([]any); ok {
		for _, item := range data {
			if m, ok := item.(map[string]any); ok {
				metric := OutputMetricLabels{
					Label:      "",
					Attributes: make(map[string]any),
				}

				if id, ok := m["id"].(string); ok {
					metric.Label = id
				}
				for k, v := range m {
					if k != "id" {
						metric.Attributes[k] = v
					}
				}

				output = append(output, metric)
			}
		}
	}
	return output, nil
}

func (s *DatadogMetricSource) FetchMetricLabelValues(ctx *security.RequestContext, fetchMetricsLabelRequest FetchMetricsLabelValueRequest) ([]OutputMetricsLabelValues, error) {
	dd, err := integrations.GetDatadogConfigs(ctx, fetchMetricsLabelRequest.AccountId)
	if err != nil {
		ctx.GetLogger().Error("FetchMetricList: failed to get datadog configs", "error", err)
		return nil, err
	}
	metricName, ok := fetchMetricsLabelRequest.Request["metric_name"].(string)
	if !ok {
		return nil, fmt.Errorf("metric_name not found in request or is not a string")
	}
	escapedMetricName := url.PathEscape(metricName)
	url := fmt.Sprintf("%s/api/v2/metrics/%s/all-tags", dd.BaseURL(), escapedMetricName)

	opts, err := dd.RequestOptions(map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return nil, err
	}

	body, err := common.HttpGet(url, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to make request to datadog metrics label values api: %w", err)
	}
	defer func() {
		if cerr := body.Body.Close(); cerr != nil {
			ctx.GetLogger().Error("datadog metrics label values failed to close response body", "error", cerr)
		}
	}()
	bodyBytes, err := readProviderBody(body.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read body for datadog metrics label values %w", err)
	}
	var datadogMetrics map[string]any
	if err := common.UnmarshalJson(bodyBytes, &datadogMetrics); err != nil {
		return nil, fmt.Errorf("failed to unmarshal datadog metrics: %w", err)
	}
	var output []OutputMetricsLabelValues
	if data, ok := datadogMetrics["data"].(map[string]any); ok {
		if attributes, ok := data["attributes"].(map[string]any); ok {
			if tags, ok := attributes["tags"].([]any); ok {
				for _, t := range tags {
					if str, ok := t.(string); ok {
						if str != "" {
							parts := strings.SplitN(str, ":", 2)
							var value string
							if len(parts) == 2 {
								value = parts[1]
							}
							output = append(output, OutputMetricsLabelValues{
								Value:      value,
								Attributes: map[string]any{},
							})
						}
					}
				}
			}
		}
	}
	return output, nil
}

func (s *DatadogMetricSource) FetchMetricList(ctx *security.RequestContext, fetchMetricsListRequest FetchMetricsListRequest) ([]OutputMetrics, error) {
	dd, err := integrations.GetDatadogConfigs(ctx, fetchMetricsListRequest.AccountId)
	if err != nil {
		ctx.GetLogger().Error("FetchMetricList: failed to get datadog configs", "error", err)
		return nil, err
	}
	url := fmt.Sprintf("%s/api/v2/metrics", dd.BaseURL())

	opts, err := dd.RequestOptions(map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return nil, err
	}

	body, err := common.HttpGet(url, opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to make request to datadog metrics list: %w", err)
	}
	defer func() {
		if cerr := body.Body.Close(); cerr != nil {
			ctx.GetLogger().Error("datadog metrics list failed to close response body", "error", cerr)
		}
	}()
	bodyBytes, err := readProviderBody(body.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read datadog metrics list: %w", err)
	}
	var datadogMetrics map[string]any
	if err := common.UnmarshalJson(bodyBytes, &datadogMetrics); err != nil {
		return nil, fmt.Errorf("failed to unmarshal datadog metrics: %w", err)
	}
	var output []OutputMetrics
	if data, ok := datadogMetrics["data"].([]any); ok {
		for _, item := range data {
			if m, ok := item.(map[string]any); ok {
				metric := OutputMetrics{
					Metric:     "",
					Attributes: make(map[string]any),
				}

				if id, ok := m["id"].(string); ok {
					metric.Metric = id
				}

				if fetchMetricsListRequest.Metric != "" && !strings.Contains(strings.ToLower(metric.Metric), strings.ToLower(fetchMetricsListRequest.Metric)) {
					continue
				}

				for k, v := range m {
					if k != "id" {
						metric.Attributes[k] = v
					}
				}

				output = append(output, metric)
			}
		}
	}
	return output, nil
}

func (s *DatadogSource) GetQuery(sc *security.RequestContext, fetchLogRequest FetchLogRequest) (string, error) {
	return "", fmt.Errorf("Datadog.GetQuery unimplemented")
}

func (s *DatadogSource) QueryLogs(ctx *security.RequestContext, fetchLogRequest FetchLogRequest) ([]OutputLog, error) {
	dd, err := integrations.GetDatadogConfigs(ctx, fetchLogRequest.AccountId)
	if err != nil {
		// A zero config would otherwise query "https:///…" as if direct, and
		// hide a proxy-agent refusal behind a dial error.
		return nil, fmt.Errorf("datadog: %w", err)
	}
	if fetchLogRequest.Query == "" {
		fetchLogRequest.Query, err = ConvertToDatadogLogQuery(fetchLogRequest.QueryRequest)
		if err != nil {
			return nil, fmt.Errorf("failed to convert to datadog trace query: %w", err)
		}
	}
	limit := fetchLogRequest.Limit
	if limit <= 0 {
		limit = 1000
	}
	params := map[string]string{
		"filter[query]": fetchLogRequest.Query,
		"filter[from]":  fmt.Sprintf("%v", fetchLogRequest.StartTime),
		"filter[to]":    fmt.Sprintf("%v", fetchLogRequest.EndTime), "page[limit]": fmt.Sprintf("%v", limit)}
	ctx.GetLogger().Info("Datadog Log Query", "query", fetchLogRequest.Query)
	url := fmt.Sprintf(
		"%s/api/v2/logs/events", dd.BaseURL())

	opts, err := dd.RequestOptions(map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return nil, err
	}

	body, err := common.HttpGet(url, append(opts, common.HttpWithQueryParams(params))...)
	if err != nil {
		return nil, fmt.Errorf("failed to make request to datadog logs api: %w", err)
	}
	defer func() { _ = body.Body.Close() }()

	bodyBytes, err := readProviderBody(body.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read datadog logs body: %w", err)
	}

	var eventLogs map[string]any
	if err := common.UnmarshalJson(bodyBytes, &eventLogs); err != nil {
		return nil, fmt.Errorf("failed to unmarshal datadog logs: %w", err)
	}

	if errs, ok := eventLogs["errors"]; ok && errs != nil {
		stringJson, err := common.MarshalJson(errs)
		if err != nil {
			ctx.GetLogger().Error("failed to marshal datadog error logs", "marshal_error", err)
			return nil, fmt.Errorf("failed to marshal json at datadog logs")
		}
		ctx.GetLogger().Error("failed to get datadog logs", "error", stringJson)
		return nil, fmt.Errorf("failed to get datadog logs")
	}

	if raw, ok := eventLogs["data"]; ok {
		if logs, ok := raw.([]interface{}); ok && len(logs) > 0 {
			jsonData, err := common.MarshalJson(logs)
			if err != nil {
				return nil, fmt.Errorf("failed to marshal datadog logs: %w", err)
			}

			var datalogs []integrations.DatadogLog
			err = json.Unmarshal(jsonData, &datalogs)
			if err != nil {
				return nil, fmt.Errorf("failed to unmarshal datadog: %w", err)
			}
			return s.ConvertDatadogToOutputLogs(datalogs), nil
		}
	}
	return []OutputLog{}, nil
}

func (s *DatadogSource) QueryLabels(ctx *security.RequestContext, fetchLogRequest FetchLogLabelRequest) ([]OutputLogLabel, error) {
	return nil, fmt.Errorf("not implemented")
}

func (s *DatadogSource) QueryLabelValues(ctx *security.RequestContext, fetchLogRequest FetchLogLabelValuesRequest) ([]OutputLogLabelValue, error) {
	return nil, fmt.Errorf("not implemented")
}

func (s *DatadogSource) GetLabelMapping() map[string]string {
	// Empty string ("") means "no facet" → a Datadog free-text term over the whole log
	// line (see datadogTerm). `body`/`message` are aliases for full-text search; `app`/
	// `service` both resolve to Datadog's `service` facet. The canonical few-shots use
	// `service` and `message`, so both must be present or those queries hit a phantom facet.
	return map[string]string{
		"timestamp": "@timestamp",
		"body":      "",
		"message":   "",
		"namespace": "kube_namespace",
		"container": "container_name",
		"pod":       "pod_name",
		"node":      "kube_node",
		"app":       "service",
		"service":   "service",
	}
}

func (s *DatadogSource) GetSupportedOperators() []string {
	return []string{"_eq", "_neq", "_contains", "_like", "_ilike"}
}

func (s *DatadogSource) CanGenerateQuery(ctx playbooks.PlaybookActionContext) bool {
	return ctx.GetEvent().SubjectName != "" &&
		getEventNamespace(ctx.GetEvent()) != ""
}

func (s *DatadogSource) GenerateQuery(ctx playbooks.PlaybookActionContext) (string, map[string]any, error) {
	workloadName := escapeDatadogTagValue(ctx.GetEvent().SubjectName)
	namespace := escapeDatadogTagValue(getEventNamespace(ctx.GetEvent()))
	// Datadog log search syntax: tag:value pairs space-separated (AND)
	query := fmt.Sprintf("kube_deployment:%s kube_namespace:%s", workloadName, namespace)
	return query, map[string]any{}, nil
}

// escapeDatadogTagValue escapes special characters in Datadog tag values.
func escapeDatadogTagValue(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, ` `, `\ `)
	return r.Replace(s)
}

// Convert function
func (s *DatadogSource) ConvertDatadogToOutputLogs(datalogs []integrations.DatadogLog) []OutputLog {
	var out []OutputLog
	for _, d := range datalogs {
		labels := map[string]interface{}{
			"host":    d.Attributes.Host,
			"service": d.Attributes.Service,
			"type":    d.Type,
			"id":      d.ID,
		}

		// Convert tags (key:value) into map entries
		for _, tag := range d.Attributes.Tags {
			parts := strings.SplitN(tag, ":", 2)
			if len(parts) == 2 {
				labels[parts[0]] = parts[1]
			} else {
				// Handle case where tag has no colon
				labels[parts[0]] = true
			}
		}

		out = append(out, OutputLog{
			Timestamp: d.Attributes.Timestamp,
			Message:   d.Attributes.Message,
			Labels:    labels,
			Severity:  d.Attributes.Status,
		})
	}
	return out
}

func (s *DatadogTraceSource) QueryTracesHeatmap(ctx *security.RequestContext, fetchHeatMapRequest TracesHeatMapRequest) ([]common.OpenTelemetryTraceHeatMap, error) {
	dd, err := integrations.GetDatadogConfigs(ctx, fetchHeatMapRequest.AccountId)
	if err != nil {
		ctx.GetLogger().Error("QueryTracesHeatmap: failed to get datadog configs", "error", err)
		return nil, err
	}
	embededQuery := url.QueryEscape(fmt.Sprintf("trace_id:%s", fetchHeatMapRequest.TraceId))

	// Use a wide time range if not specified (last 30 days)
	// Traces are typically recent, so this should cover most cases
	endTime := time.Now().UnixMilli()
	startTime := endTime - (30 * 24 * 60 * 60 * 1000) // 30 days ago

	url := fmt.Sprintf(
		"%s/api/v2/spans/events?filter[query]=%s&filter[from]=%d&filter[to]=%d",
		dd.BaseURL(), embededQuery, startTime, endTime,
	)

	headers := dd.AuthHeaders()
	headers["Content-Type"] = "application/json"
	clientOpts, err := dd.HTTPOptions()
	if err != nil {
		return nil, err
	}

	bodyBytes, err := fetchDatadogAPI(ctx, url, headers, time.Now().Add(datadogRetryBudgetDefault), clientOpts...)
	if err != nil {
		return nil, err
	}

	var datadogTraces map[string]any
	otelTraces := []common.OpenTelemetryTraceHeatMap{}
	if err := common.UnmarshalJson(bodyBytes, &datadogTraces); err != nil {
		return nil, fmt.Errorf("failed to unmarshal datadog traces: %w", err)
	}

	if raw, ok := datadogTraces["data"]; ok {
		rawBytes, err := json.Marshal(raw)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal datadog traces: %w", err)
		}

		var ddTrace common.DatadogTrace
		err = json.Unmarshal(rawBytes, &ddTrace.Data)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal datadog traces: %w", err)
		}

		common.LogDatadogShapeDrift(ctx.GetLogger(), "QueryTracesHeatmap", ddTrace.Data)

		otelTraces = common.MapDatadogToOpenTelemetryHeatMap(ddTrace)
		return otelTraces, nil
	}

	return otelTraces, nil
}

func ConvertToDatadogTraceQuery(req TracesQueryBuilderRequest) (string, error) {
	whereQuery, err := buildWhereClause(req.Where)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	if whereQuery != "" {
		sb.WriteString(whereQuery)
	}

	return strings.TrimSpace(sb.String()), nil
}

func ConvertToDatadogLogQuery(req LogsQueryBuilderRequest) (string, error) {
	whereQuery, err := buildWhereClause(req.Where)
	if err != nil {
		return "", err
	}
	var sb strings.Builder
	if whereQuery != "" {
		sb.WriteString(whereQuery)
	}

	return strings.TrimSpace(sb.String()), nil
}

func (s *DatadogTraceSource) GetLabelMapping() map[string]string {
	return map[string]string{"workload_namespace": "kube_namespace",
		"workload_name":           "service",
		"http_status_code":        "@http.status_code",
		"span_name":               "operation_name",
		"resource":                "resource_name",
		"status_code":             "status",
		"duration_ns":             "@duration",
		"@k8s.namespace.name":     "kube_namespace",
		"@container.image.name":   "image_name",
		"@container.image.tag":    "image_tag",
		"@http.method":            "@http.method",
		"@http.route":             "@http.route",
		"@http.status_code":       "@http.status_code",
		"@k8s.container.name":     "container_name",
		"@k8s.deployment.name":    "kube_deployment",
		"@k8s.node.name":          "kube_node",
		"@k8s.pod.name":           "pod_name",
		"@net.peer.port":          "@http.url_details.port",
		"@ns":                     "kube_namespace",
		"@service.version":        "@version",
		"@telemetry.sdk.language": "@language",
	}

}

func (s *DatadogTraceSource) GetSupportedOperators() []string {
	return []string{"_eq", "_neq", "_contains", "_like", "_ilike"}
}

func buildWhereClause(where query.QueryWhereClause) (string, error) {
	// Combine every present part with AND. The old form returned on the first non-empty
	// branch, so a clause carrying both a binary map and a composite (e.g. `{service:...,
	// _not:...}`) silently dropped the composite. Empty sub-results are skipped.
	var parts []string

	if len(where.Binary) > 0 {
		s, err := buildBinaryClause(where.Binary)
		if err != nil {
			return "", err
		}
		if s != "" {
			parts = append(parts, s)
		}
	}

	if len(where.And) > 0 {
		s, err := joinDatadogSubClauses(where.And, " AND ")
		if err != nil {
			return "", err
		}
		if s != "" {
			parts = append(parts, s)
		}
	}

	if len(where.Or) > 0 {
		s, err := joinDatadogSubClauses(where.Or, " OR ")
		if err != nil {
			return "", err
		}
		if s != "" {
			parts = append(parts, s)
		}
	}

	if where.Not != nil {
		inner, err := buildWhereClause(*where.Not)
		if err != nil {
			return "", err
		}
		if inner != "" {
			// Datadog negation is a leading `-`. Parenthesize a multi-term inner clause
			// so the `-` covers all of it: `-(a AND b)`.
			if (!strings.HasPrefix(inner, "(") || !strings.HasSuffix(inner, ")")) &&
				(strings.Contains(inner, " AND ") || strings.Contains(inner, " OR ")) {
				inner = "(" + inner + ")"
			}
			parts = append(parts, "-"+inner)
		}
	}

	return strings.Join(parts, " AND "), nil
}

// joinDatadogSubClauses builds each sub-clause, drops empty results, and wraps the
// non-empty ones in a parenthesized group joined by sep (" AND " / " OR ").
func joinDatadogSubClauses(clauses []query.QueryWhereClause, sep string) (string, error) {
	var sub []string
	for _, c := range clauses {
		s, err := buildWhereClause(c)
		if err != nil {
			return "", err
		}
		if s != "" {
			sub = append(sub, s)
		}
	}
	if len(sub) == 0 {
		return "", nil
	}
	return "(" + strings.Join(sub, sep) + ")", nil
}

// datadogMatchValue converts a value with optional SQL-LIKE `%` wildcards into a Datadog
// match token: `%` → `*` (Datadog wildcards must be UNQUOTED to be treated as wildcards),
// and a value with no wildcard is double-quoted as an exact phrase. So `%error%` → `*error*`
// and `error` → `"error"`.
func datadogMatchValue(val any) string {
	s := strings.ReplaceAll(fmt.Sprintf("%v", val), "%", "*")
	if strings.Contains(s, "*") {
		return s
	}
	return fmt.Sprintf("%q", s)
}

// datadogTerm renders `field:token`, or a bare full-text `token` when field is empty. The
// canonical `body`/`message` entity maps to "" (DatadogSource.GetLabelMapping), so an
// empty field becomes a Datadog free-text search over the whole log line instead of an
// invalid leading-colon term.
func datadogTerm(field, token string) string {
	if field == "" {
		return token
	}
	return field + ":" + token
}

func buildBinaryClause(binary query.BinaryWhereClause) (string, error) {
	var parts []string
	for field, ops := range binary {
		for op, val := range ops {
			switch op {
			case Eq:
				parts = append(parts, datadogTerm(field, fmt.Sprintf("%q", fmt.Sprintf("%v", val))))
			case Nq:
				parts = append(parts, "-"+datadogTerm(field, fmt.Sprintf("%q", fmt.Sprintf("%v", val))))
			case Gt:
				switch val.(type) {
				case int, int8, int16, int32, int64,
					uint, uint8, uint16, uint32, uint64,
					float32, float64:
					// numeric → OK
					parts = append(parts, fmt.Sprintf("%s:>%v", field, val))
				default:
					return "", fmt.Errorf("GT operator requires numeric value for field '%s', got %T", field, val)
				}
			case Lt:
				switch val.(type) {
				case int, int8, int16, int32, int64,
					uint, uint8, uint16, uint32, uint64,
					float32, float64:
					// numeric → OK
					parts = append(parts, fmt.Sprintf("%s:<%v", field, val))
				default:
					return "", fmt.Errorf("GT operator requires numeric value for field '%s', got %T", field, val)
				}
			case Gte:
				switch val.(type) {
				case int, int8, int16, int32, int64,
					uint, uint8, uint16, uint32, uint64,
					float32, float64:
					// numeric → OK
					parts = append(parts, fmt.Sprintf("%s:>=%v", field, val))
				default:
					return "", fmt.Errorf("GT operator requires numeric value for field '%s', got %T", field, val)
				}
			case Lte:
				switch val.(type) {
				case int, int8, int16, int32, int64,
					uint, uint8, uint16, uint32, uint64,
					float32, float64:
					// numeric → OK
					parts = append(parts, fmt.Sprintf("%s:<=%v", field, val))
				default:
					return "", fmt.Errorf("GT operator requires numeric value for field '%s', got %T", field, val)
				}

			case Like, ILike:
				parts = append(parts, datadogTerm(field, datadogMatchValue(val)))
			case In:
				arr, ok := val.([]any)
				if ok {
					var strVals []string
					for _, v := range arr {
						strVals = append(strVals, strconv.Quote(fmt.Sprint(v)))
					}
					parts = append(parts, fmt.Sprintf("(%s:%s)", field, strings.Join(strVals, " OR "+field+":")))
				}
			// NotIn matches both the observability constant ("_not_in") and the v2
			// canonical wire string "_nin" (query_builder_model.go) that arrives
			// verbatim from llm-server — without the alias a real `_nin` exclusion
			// silently falls to the default branch and emits garbage.
			case NotIn, "_nin":
				arr, ok := val.([]any)
				if ok {
					for _, v := range arr {
						parts = append(parts, fmt.Sprintf("-%s:%s", field, strconv.Quote(fmt.Sprint(v))))
					}
				}
			case Contains:
				parts = append(parts, datadogTerm(field, fmt.Sprintf("*%v*", val)))
			case HasKey:
				parts = append(parts, fmt.Sprintf("has:%s", field))
			case IsNull:
				if isNull, ok := val.(bool); ok {
					if isNull {
						parts = append(parts, fmt.Sprintf("!has:%s", field))
					} else {
						parts = append(parts, fmt.Sprintf("has:%s", field))
					}
				} else {
					parts = append(parts, fmt.Sprintf("%s:*", field))
				}
			default:
				parts = append(parts, fmt.Sprintf("%s:%v", field, val))
			}
		}
	}
	// Map iteration order is non-deterministic in Go; sort the rendered parts so
	// the resulting query string is stable across calls (important for caching,
	// logging, and test assertions).
	sort.Strings(parts)
	return strings.Join(parts, " AND "), nil
}

func (s *DatadogTraceSource) GetQuery(sc *security.RequestContext, tracesRequest TracesV3Request) (string, error) {
	return "", fmt.Errorf("Datadog.GetQuery unimplemented")
}

func (s *DatadogTraceSource) GetTimeFilter(tracesRequest TracesV3Request) (int64, int64, error) {
	startTime := time.Now().Add(-1 * time.Hour).UnixMilli()
	endTime := time.Now().UnixMilli()

	// Explicit request times take precedence over anything in the Where clause.
	if tracesRequest.StartTime != 0 {
		startTime = tracesRequest.StartTime
	}
	if tracesRequest.EndTime != 0 {
		endTime = tracesRequest.EndTime
	}

	// Fall back to a "timestamp" filter in the Where clause when explicit
	// times were not provided.
	if tracesRequest.StartTime == 0 || tracesRequest.EndTime == 0 {
		if binaryStart, binaryEnd := extractDatadogTimestampRange(tracesRequest.QueryRequest.Where.Binary); binaryStart != 0 || binaryEnd != 0 {
			if tracesRequest.StartTime == 0 && binaryStart != 0 {
				startTime = binaryStart
			}
			if tracesRequest.EndTime == 0 && binaryEnd != 0 {
				endTime = binaryEnd
			}
		}
	}

	return startTime, endTime, nil
}

// extractDatadogTimestampRange pulls a start/end (in epoch millis) out of a
// "timestamp" binary Where clause. It supports both Gte/Lte operators and a
// Between operator carrying nested Gte/Lte bounds.
func extractDatadogTimestampRange(binary query.BinaryWhereClause) (startTime, endTime int64) {
	timestampOps, ok := binary["timestamp"]
	if !ok {
		return 0, 0
	}

	if gte, ok := timestampOps[query.Gte]; ok {
		if t, err := parseTimestamp(gte); err == nil {
			startTime = t
		}
	}
	if lte, ok := timestampOps[query.Lte]; ok {
		if t, err := parseTimestamp(lte); err == nil {
			endTime = t
		}
	}

	if between, ok := timestampOps[query.Between]; ok {
		bStart, bEnd := parseTimestampBetween(between)
		if bStart != 0 {
			startTime = bStart
		}
		if bEnd != 0 {
			endTime = bEnd
		}
	}

	return startTime, endTime
}

func (s *DatadogTraceSource) QueryTraces(sc *security.RequestContext, tracesRequest TracesV3Request) ([]common.OpenTelemetryTrace, error) {
	// temp handling to be removed in future. trace_source never reaches here: the
	// dispatch layer evaluates it (allProviderCaps TraceSource).
	if tracesRequest.QueryRequest.Where.Binary["destination_workload_name"] != nil {
		delete(tracesRequest.QueryRequest.Where.Binary, "destination_workload_name")
	}
	if tracesRequest.QueryRequest.Where.Binary["destination_workload_namespace"] != nil {
		delete(tracesRequest.QueryRequest.Where.Binary, "destination_workload_namespace")
	}

	spanAttri, ok := tracesRequest.QueryRequest.Where.Binary["spanattributes"]
	if ok {
		// Iterate over operators for spanattributes to correctly handle modifications.
		for op, val := range spanAttri {
			valueMap, ok := val.(map[string]interface{})
			if !ok {
				continue
			}

			// Handle service.name: move to top-level filter
			if _, hasServiceName := valueMap["service.name"]; hasServiceName {
				// This temporary logic removes `service.name` from the spanattributes filter.
				// The intention is likely to handle it as a top-level `service_name` filter instead.
				delete(valueMap, "service.name")

				// If the attribute map for an operator becomes empty, remove the operator.
				if len(valueMap) == 0 {
					delete(spanAttri, op)
				}
			}

			// Handle env: move to top-level filter for Datadog compatibility
			// In Datadog, 'env' is a root-level tag, not a span attribute
			var envValue interface{}
			if val, hasEnv := valueMap["env"]; hasEnv {
				envValue = val
				delete(valueMap, "env")
			} else if val, hasDeploymentEnv := valueMap["deployment.environment"]; hasDeploymentEnv {
				// Also check for deployment.environment (OTel semantic convention)
				envValue = val
				delete(valueMap, "deployment.environment")
			}

			// If we found an env value, add it as a top-level filter
			if envValue != nil {
				if tracesRequest.QueryRequest.Where.Binary["env"] == nil {
					tracesRequest.QueryRequest.Where.Binary["env"] = make(map[query.BinaryWhereClauseType]any)
				}
				tracesRequest.QueryRequest.Where.Binary["env"][op] = envValue
			}

			// If the attribute map for an operator becomes empty, remove the operator
			if len(valueMap) == 0 {
				delete(spanAttri, op)
			}

			for k, v := range valueMap {
				newKey := "@" + k
				tracesRequest.QueryRequest.Where.Binary[newKey] = map[query.BinaryWhereClauseType]any{op: v}
			}
		}
		delete(tracesRequest.QueryRequest.Where.Binary, "spanattributes")
	}
	tracesRequest.QueryRequest.Where = convertWhereClauseWithMApping(tracesRequest.QueryRequest.Where, s.GetLabelMapping())
	dd, err := integrations.GetDatadogConfigs(sc, tracesRequest.AccountId)
	if err != nil {
		sc.GetLogger().Error("QueryTraces: failed to get datadog configs", "error", err)
		return nil, err
	}
	startTime, endTime, err := s.GetTimeFilter(tracesRequest)
	if err != nil {
		return nil, fmt.Errorf("failed to get time filter: %w", err)
	}
	if tracesRequest.Query == "" {
		tracesRequest.Query, err = ConvertToDatadogTraceQuery(tracesRequest.QueryRequest)
		if err != nil {
			return nil, fmt.Errorf("failed to convert to datadog trace query: %w", err)
		}
	}
	sc.GetLogger().Info("Datadog Trace Query", "query", tracesRequest.Query)
	embededQuery := url.QueryEscape(tracesRequest.Query)
	limit := tracesRequest.QueryRequest.Limit
	if limit <= 0 {
		limit = 1000
	}
	url := fmt.Sprintf(
		"%s/api/v2/spans/events?filter[query]=%s&filter[from]=%d&filter[to]=%d&page[limit]=%d",
		dd.BaseURL(), embededQuery, startTime, endTime, limit,
	)

	headers := dd.AuthHeaders()
	headers["Content-Type"] = "application/json"
	clientOpts, err := dd.HTTPOptions()
	if err != nil {
		return nil, err
	}

	bodyBytes, err := fetchDatadogAPI(sc, url, headers, time.Now().Add(datadogRetryBudgetDefault), clientOpts...)
	if err != nil {
		return nil, err
	}

	var datadogTraces map[string]any
	otelTraces := []common.OpenTelemetryTrace{}
	if err := common.UnmarshalJson(bodyBytes, &datadogTraces); err != nil {
		return nil, fmt.Errorf("failed to unmarshal datadog traces: %w", err)
	}

	if raw, ok := datadogTraces["data"]; ok {
		rawBytes, err := json.Marshal(raw)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal datadog traces: %w", err)
		}

		var ddTrace common.DatadogTrace
		err = json.Unmarshal(rawBytes, &ddTrace.Data)
		if err != nil {
			return nil, fmt.Errorf("failed to unmarshal datadog traces: %w", err)
		}

		common.LogDatadogShapeDrift(sc.GetLogger(), "QueryTraces", ddTrace.Data)

		otelTraces = common.MapDatadogToOpenTelemetry(ddTrace)
		return otelTraces, nil
	}

	return otelTraces, nil
}

func (c *DatadogTraceSource) QueryGroupedTraces(ctx *security.RequestContext, fetchTraceRequest TracesV3Request) ([]TraceGroupingValues, error) {
	return nil, fmt.Errorf("not implemented")
}

func (s *DatadogTraceSource) CountTraces(sc *security.RequestContext, tracesRequest TracesV3Request) (common.OpenTelemetryTraceCount, error) {
	return common.OpenTelemetryTraceCount{Count: -1}, nil
}

func (s *DatadogTraceSource) GetLabelValues(sc *security.RequestContext, tracesRequest TracesV3LabelValuesRequest) (common.OpenTelemetryTraceLabelValues, error) {
	return common.OpenTelemetryTraceLabelValues{}, fmt.Errorf("not implemented")
}

func (s *DatadogTraceSource) QueryGroupedTracesCount(sc *security.RequestContext, tracesRequest TracesV3Request) (common.OpenTelemetryTraceGroupCount, error) {
	return common.OpenTelemetryTraceGroupCount{Count: -1}, nil
}

func (s *DatadogMetricSource) FetchMetricsQuery(
	ctx *security.RequestContext,
	fetchMetricsRequest FetchMetricsRequest,
) (OutputMetricQuery, error) {
	dd, err := integrations.GetDatadogConfigs(ctx, fetchMetricsRequest.AccountId)
	if err != nil {
		ctx.GetLogger().Error("FetchMetricList: failed to get datadog configs", "error", err)
		return OutputMetricQuery{}, err
	}
	clientOpts, err := dd.HTTPOptions()
	if err != nil {
		return OutputMetricQuery{}, err
	}

	from := fetchMetricsRequest.StartTime / 1000
	to := fetchMetricsRequest.EndTime / 1000

	finalOutput := OutputMetricQuery{
		Results: []QueryResult{},
	}
	// How long this caller will spend waiting out a rate limit, clamped to what the
	// layer allows -- and turned into a single deadline shared by every key below, so
	// the bound is on the whole request rather than on each key in it.
	retryDeadline := time.Now().Add(datadogRetryBudget(fetchMetricsRequest.RetryBudgetSeconds))

	// failKey turns one key's failure into that key's result, so the others keep theirs.
	//
	// Every other provider already works this way (newrelic_metrics.go is the clearest
	// example). Datadog alone returned an empty OutputMetricQuery, discarding the keys
	// that had already succeeded -- so one rate-limited response lost a whole rightsizing
	// run, which is why Datadog is excluded from the shared rightsizing path.
	failKey := func(queryKey, what string, cause error) []QueryResult {
		ctx.GetLogger().Warn("DatadogMetricSource.FetchMetricsQuery: "+what,
			"key", queryKey, "error", cause)
		msg := cause.Error()
		return []QueryResult{{QueryKey: queryKey, Error: &msg}}
	}

	// Datadog is asked one key at a time -- `aggregate` applies to a whole request, so
	// four CPU percentiles cannot share one. A default rightsizing strategy therefore
	// sends 7 requests per workload where the old per-provider service sent 2, and
	// serially that multiplier is the difference between "larger" and "too slow to use".
	// This is the measured reason the loop is concurrent rather than a guess that it
	// ought to be.
	//
	// Bounded, and deliberately below the key count: firing every key at once is exactly
	// the burst Datadog rate-limits, and the retry budget above is what absorbs the 429s
	// this makes more likely. Each goroutine writes its own slot and returns nil, so the
	// answer does not depend on which request finishes first -- the same shape
	// validateReferencedLabelValues uses.
	keys := make([]string, 0, len(fetchMetricsRequest.Queries))
	for k := range fetchMetricsRequest.Queries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	perKey := make([][]QueryResult, len(keys))
	eg := new(errgroup.Group)
	eg.SetLimit(datadogMaxConcurrentKeys)
	for i := range keys {
		i := i
		eg.Go(func() error {
			queryKey := keys[i]
			rawQuery := fetchMetricsRequest.Queries[queryKey]
			perKey[i] = datadogFetchOneKey(ctx, queryKey, rawQuery, fetchMetricsRequest,
				dd, clientOpts, from, to, retryDeadline, failKey)
			return nil
		})
	}
	_ = eg.Wait()
	for _, rs := range perKey {
		finalOutput.Results = append(finalOutput.Results, rs...)
	}

	return finalOutput, nil
}

// datadogMaxConcurrentKeys bounds how many of a request's keys are in flight at once.
const datadogMaxConcurrentKeys = 4

// datadogFetchOneKey answers a single key, returning that key's results -- or the one
// result describing why it could not be answered. It never returns an error: a key's
// failure belongs to that key, not to the batch.
func datadogFetchOneKey(
	ctx *security.RequestContext,
	queryKey, rawQuery string,
	fetchMetricsRequest FetchMetricsRequest,
	dd integrations.DatadogConfig,
	clientOpts []common.HttpOption,
	from, to int64,
	// One instant shared by every key in this request, so the bound is on the request
	// as a whole. Under this concurrent loop a remaining-budget counter would have to
	// be decremented from several goroutines at once; a deadline needs no coordination.
	retryDeadline time.Time,
	failKey func(string, string, error) []QueryResult,
) []QueryResult {
	{
		injected, injErr := injectDatadogLabels(rawQuery, fetchMetricsRequest.Labels, fetchMetricsRequest.LabelMatchers)
		if injErr != nil {
			return failKey(queryKey, "query build failed", injErr)
		}
		encodedQuery := url.QueryEscape(injected)
		url := fmt.Sprintf("%s/api/v1/query?from=%d&to=%d&query=%s", dd.BaseURL(), from, to, encodedQuery)

		headers := dd.AuthHeaders()
		headers["Content-Type"] = "application/json"

		bodyBytes, err := fetchDatadogAPI(ctx, url, headers, retryDeadline, clientOpts...)
		if err != nil {
			return failKey(queryKey, "request failed", err)
		}

		var data map[string]interface{}
		if err := json.Unmarshal(bodyBytes, &data); err != nil {
			return failKey(queryKey, "parsing the response failed", err)
		}

		if errMsg, ok := data["error"].(string); ok {
			return failKey(queryKey, "datadog reported an error", errors.New(errMsg))
		}
		queryOutput, err := datadogMapToOutputMetricWithKey(bodyBytes, queryKey)
		if err != nil {
			return failKey(queryKey, "mapping the response failed", err)
		}
		// Report the query that actually ran, as the other sources do. Without it a
		// caller showing "what was asked" (the executed-query tooltip, an evidence
		// card's metadata) had nothing to show for Datadog.
		for i := range queryOutput.Results {
			queryOutput.Results[i].Query = injected
		}
		return queryOutput.Results
	}
}

type DatadogResponse struct {
	Status  string          `json:"status"`
	ResType string          `json:"res_type"`
	Series  []SeriesItem    `json:"series"`
	Values  [][]interface{} `json:"values"`
	Times   []int64         `json:"times"`
	GroupBy []string        `json:"group_by"`
}

type SeriesItem struct {
	Unit       []*UnitItem `json:"unit"`
	QueryIdx   int         `json:"query_index"`
	Aggr       string      `json:"aggr"`
	Metric     string      `json:"metric"`
	TagSet     []string    `json:"tag_set"`
	Expression string      `json:"expression"`
	Scope      string      `json:"scope"`
	Interval   int         `json:"interval"`
	Start      int64       `json:"start"`
	End        int64       `json:"end"`
	// PointList is [[epoch_millis, value], ...]. The value is nullable: Datadog
	// emits [ts, null] for an interval the series has no data in, which is normal
	// on a per-pod query whose pods each lived for part of the window. Decoded as
	// []float64 those nulls became a measured 0 — see datadogMapToOutputMetricWithKey.
	PointList   [][]*float64 `json:"pointlist"`
	DisplayName string       `json:"display_name"`
}

type UnitItem struct {
	Family      string  `json:"family"`
	ID          int     `json:"id"`
	Name        string  `json:"name"`
	ShortName   string  `json:"short_name"`
	Plural      string  `json:"plural"`
	ScaleFactor float64 `json:"scale_factor"`
}

func datadogMapToOutputMetricWithKey(bodyBytes []byte, queryKey string) (OutputMetricQuery, error) {
	var ddResp DatadogResponse
	if err := json.Unmarshal(bodyBytes, &ddResp); err != nil {
		return OutputMetricQuery{}, fmt.Errorf("failed to unmarshal datadog response: %w", err)
	}

	qr := QueryResult{
		QueryKey: queryKey,
		Payload:  []Result{},
	}

	for _, s := range ddResp.Series {
		metricMap := make(map[string]string)
		metricMap["__name__"] = s.Metric

		for _, t := range s.TagSet {
			if kv := strings.SplitN(t, ":", 2); len(kv) == 2 {
				metricMap[kv[0]] = kv[1]
			}
		}

		if len(s.Unit) > 0 && s.Unit[0] != nil {
			metricMap["unit"] = s.Unit[0].Name
		}

		var timestamps []int64
		var values []float64
		gaps := 0
		for _, point := range s.PointList {
			if len(point) != 2 || point[0] == nil {
				continue
			}
			timestamps = append(timestamps, int64(*point[0]/1000)) // ms to sec
			if point[1] == nil {
				// A gap, not a zero. Carried as NaN so Result.MarshalJSON sends it as
				// null at the right position, and counted so the caller can tell an
				// interval with no data from one that measured zero.
				values = append(values, math.NaN())
				gaps++
				continue
			}
			values = append(values, *point[1])
		}

		result := Result{
			Metric:     metricMap,
			Timestamps: timestamps,
			Values:     values,
		}
		if gaps > 0 {
			result.NonFinite = map[string]int{nonFiniteGap: gaps}
		}
		qr.Payload = append(qr.Payload, result)
	}

	return OutputMetricQuery{Results: []QueryResult{qr}}, nil
}

// QueryLogGroup implements LogGroupSource for Datadog.
// Uses the Datadog Log Analytics Aggregate API to group error/critical logs.
func (s *DatadogSource) QueryLogGroup(ctx *security.RequestContext, req FetchLogGroupRequest) (LogGroupOutput, error) {
	dd, err := integrations.GetDatadogConfigs(ctx, req.AccountId)
	if err != nil {
		return LogGroupOutput{}, fmt.Errorf("datadog.QueryLogGroup: failed to get configs: %w", err)
	}

	// Build the filter query
	filterParts := []string{"status:(error OR critical OR emergency)"}

	selectedNamespace := common.GetString(req.Request, "selectedNamespace")
	selectedWorkload := common.GetString(req.Request, "selectedWorkload")

	if selectedNamespace != "" {
		filterParts = append(filterParts, fmt.Sprintf("kube_namespace:%s", escapeDatadogTagValue(selectedNamespace)))
	}
	if selectedWorkload != "" {
		filterParts = append(filterParts, fmt.Sprintf("kube_deployment:%s", escapeDatadogTagValue(selectedWorkload)))
	}

	// Convert timestamps: Datadog expects ISO8601 or epoch milliseconds as string
	startTime := req.StartTime
	endTime := req.EndTime
	// Convert to milliseconds if in seconds
	if startTime < 1e12 {
		startTime = startTime * 1000
	}
	if endTime < 1e12 {
		endTime = endTime * 1000
	}

	// Use the Datadog Log Analytics Aggregate API
	aggregateBody := map[string]any{
		"filter": map[string]any{
			"query": strings.Join(filterParts, " "),
			"from":  fmt.Sprintf("%d", startTime),
			"to":    fmt.Sprintf("%d", endTime),
		},
		"compute": []map[string]any{
			{"type": "total", "aggregation": "count"},
		},
		"group_by": []map[string]any{
			{"facet": "service", "limit": 100, "sort": map[string]string{"aggregation": "count", "order": "desc"}},
			{"facet": "kube_namespace", "limit": 100},
			{"facet": "status", "limit": 10},
		},
	}

	apiURL := fmt.Sprintf("%s/api/v2/logs/analytics/aggregate", dd.BaseURL())
	opts, err := dd.RequestOptions(map[string]string{"Content-Type": "application/json"})
	if err != nil {
		return LogGroupOutput{}, fmt.Errorf("datadog.QueryLogGroup: %w", err)
	}

	resp, err := common.HttpPost(apiURL, append(opts, common.HttpWithJsonBody(aggregateBody))...)
	if err != nil {
		return LogGroupOutput{}, fmt.Errorf("datadog.QueryLogGroup: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := readProviderBody(resp.Body)
	if err != nil {
		return LogGroupOutput{}, fmt.Errorf("datadog.QueryLogGroup: failed to read response: %w", err)
	}

	if resp.StatusCode >= 300 {
		return LogGroupOutput{}, fmt.Errorf("datadog.QueryLogGroup: request failed with status %d: %s", resp.StatusCode, string(bodyBytes))
	}

	var respData map[string]any
	if err := json.Unmarshal(bodyBytes, &respData); err != nil {
		return LogGroupOutput{}, fmt.Errorf("datadog.QueryLogGroup: failed to parse response: %w", err)
	}

	if errs, ok := respData["errors"]; ok && errs != nil {
		stringJson, marshalErr := common.MarshalJson(errs)
		if marshalErr != nil {
			ctx.GetLogger().Error("datadog.QueryLogGroup: failed to marshal error response", "marshal_error", marshalErr)
			return LogGroupOutput{}, fmt.Errorf("datadog.QueryLogGroup: API returned errors")
		}
		ctx.GetLogger().Error("datadog.QueryLogGroup: API returned errors", "error", stringJson)
		return LogGroupOutput{}, fmt.Errorf("datadog.QueryLogGroup: API returned errors")
	}

	// Convert endTime back to seconds for the response — other providers return
	// epoch-seconds and the frontend multiplies by 1000.
	endTimeSec := endTime
	if endTimeSec >= 1e12 {
		endTimeSec = endTimeSec / 1000
	}

	return s.parseDatadogLogGroupResponse(respData, endTimeSec)
}

// parseDatadogLogGroupResponse parses the Datadog analytics aggregate response.
func (s *DatadogSource) parseDatadogLogGroupResponse(respData map[string]any, endTimeSec int64) (LogGroupOutput, error) {
	data, ok := respData["data"].(map[string]any)
	if !ok {
		return LogGroupOutput{}, nil
	}

	buckets, ok := data["buckets"].([]any)
	if !ok || len(buckets) == 0 {
		return LogGroupOutput{}, nil
	}

	groups := make([]LogGroup, 0, len(buckets))
	for _, b := range buckets {
		bucket, ok := b.(map[string]any)
		if !ok {
			continue
		}

		group := LogGroup{}

		// Extract group-by values from "by" field
		var service string
		if by, ok := bucket["by"].(map[string]any); ok {
			if svc, ok := by["service"].(string); ok {
				service = svc
			}
			if ns, ok := by["kube_namespace"].(string); ok {
				group.Namespace = ns
			}
			if status, ok := by["status"].(string); ok {
				group.Level = status
			}
		}

		// Workload: use kube_deployment from the query filter context, not the
		// Datadog service tag.  The aggregate API groups by service, so we keep
		// it as a label but derive Workload separately when available.
		group.Workload = service

		// Sample should be a representative description, not the service name.
		// Since the aggregate API doesn't return log message content, build a
		// descriptive sample from the available dimensions.
		group.Sample = fmt.Sprintf("[%s] %s/%s", group.Level, group.Namespace, service)

		if group.Namespace != "" && group.Workload != "" {
			group.ContainerID = fmt.Sprintf("/k8s/%s/%s", group.Namespace, group.Workload)
		}

		// PatternHash from composite key so each (service, namespace, level)
		// combination gets a unique, stable hash.
		group.PatternHash = generatePatternHash(
			fmt.Sprintf("%s|%s|%s", service, group.Namespace, group.Level),
		)

		// Extract count from computes
		var count float64
		if computes, ok := bucket["computes"].(map[string]any); ok {
			if c0, ok := computes["c0"].(float64); ok {
				count = c0
			}
		}

		group.Timestamps = []int64{endTimeSec}
		group.Values = []float64{count}
		group.Count = int64(math.Round(count))

		groups = append(groups, group)
	}

	return LogGroupOutput{Groups: groups}, nil
}

func (s *DatadogMetricSource) GetSupportedOperators() []string {
	return []string{"_eq", "_neq", "_contains", "_like", "_ilike"}
}

// injectDatadogLabels appends legacy eq-only tag filters and operator-aware
// LabelMatchers to a Datadog metric query using {tag:value} syntax.
// Both inputs are merged into a single comma-separated selector and inserted
// inside the existing {} (or appended as a new {} if none is present).
//
// Datadog tag selector syntax:
//
//	tag:value     — eq
//	!tag:value    — neq
//	tag:val*      — glob (used for _like and _contains lowering)
//
// Operator coverage matches the conservative set advertised by other
// providers' metric builders. _ilike, _in, _not_in, and _regex are advertised
// by GetSupportedOperators but rejected here until a list-value editor and
// equivalent Datadog syntax mapping land — same convention as
// promqlMatcherOp.
func injectDatadogLabels(expr string, labels map[string]string, matchers []LabelMatcher) (string, error) {
	parts := make([]string, 0, len(labels)+len(matchers))
	for _, k := range sortedKeys(labels) {
		parts = append(parts, k+":"+labels[k])
	}
	sortedMatchers := make([]LabelMatcher, len(matchers))
	copy(sortedMatchers, matchers)
	sort.Slice(sortedMatchers, func(i, j int) bool { return matcherSortKey(sortedMatchers[i]) < matcherSortKey(sortedMatchers[j]) })
	for _, m := range sortedMatchers {
		clause, err := datadogMatcherClause(m)
		if err != nil {
			return "", err
		}
		parts = append(parts, clause)
	}
	if len(parts) == 0 {
		return expr, nil
	}
	selector := strings.Join(parts, ",")
	if idx := strings.Index(expr, "{"); idx != -1 {
		closeIdx := strings.Index(expr, "}")
		existing := expr[idx+1 : closeIdx]
		if existing == "" {
			return expr[:idx+1] + selector + expr[closeIdx:], nil
		}
		return expr[:idx+1] + existing + "," + selector + expr[closeIdx:], nil
	}
	return expr + "{" + selector + "}", nil
}

// datadogMatcherClause renders one LabelMatcher into a Datadog tag selector.
func datadogMatcherClause(m LabelMatcher) (string, error) {
	switch m.Operator {
	case "_eq":
		return m.Label + ":" + m.Value, nil
	case "_neq":
		return "!" + m.Label + ":" + m.Value, nil
	case "_like":
		return m.Label + ":" + m.Value, nil
	case "_contains":
		return m.Label + ":*" + m.Value + "*", nil
	case "_in", "_not_in":
		// Datadog's tag filter takes a list: `env IN (prod,staging)` matches either.
		values, err := matcherValues(m)
		if err != nil {
			return "", err
		}
		for _, v := range values {
			// Tag values go into the query unquoted, so one carrying the list's own
			// punctuation would change which values the list holds.
			if strings.ContainsAny(v, ",()") {
				return "", fmt.Errorf("datadog tag filter: value %q of %s cannot be listed; a listed value cannot contain ',', '(' or ')'", v, m.Label)
			}
		}
		op := " IN ("
		if m.Operator == "_not_in" {
			op = " NOT IN ("
		}
		return m.Label + op + strings.Join(values, ",") + ")", nil
	case "_ilike", "_regex":
		return "", fmt.Errorf("operator %q not yet supported in Datadog builder", m.Operator)
	default:
		return "", fmt.Errorf("unsupported operator %q for Datadog", m.Operator)
	}
}

func (s *DatadogMetricSource) GetQuery(_ *security.RequestContext, req FetchMetricsRequest) (string, error) {
	for _, q := range req.Queries {
		return injectDatadogLabels(q, req.Labels, req.LabelMatchers)
	}
	return "", nil
}

// QueryRootSpansByTrace returns one root span per trace for the "By Traces" view (see
// queryRootSpansViaSpans): spans are fetched via QueryTraces and reduced to one root per trace.
func (s *DatadogTraceSource) QueryRootSpansByTrace(ctx *security.RequestContext, req TracesV3Request) ([]common.OpenTelemetryTrace, error) {
	return queryRootSpansViaSpans(ctx, s, req)
}

// CountTracesByTrace returns -1 (estimate) for the "By Traces" view; distinct-trace counting is
// not available cheaply for this provider, so the frontend estimates pagination.
func (s *DatadogTraceSource) CountTracesByTrace(_ *security.RequestContext, _ TracesV3Request) (common.OpenTelemetryTraceCount, error) {
	return countTracesByTraceEstimate()
}

// QueryLabels returns backend-discovered trace label keys. DatadogTraceSource has no generic
// label-key discovery API, so it returns an empty list; FetchTraceLabels falls back to
// the derived canonical + mapping label set. Implements TraceSource.QueryLabels.
func (s *DatadogTraceSource) QueryLabels(_ *security.RequestContext, _ FetchTraceLabelRequest) ([]OutputTraceLabel, error) {
	return []OutputTraceLabel{}, nil
}

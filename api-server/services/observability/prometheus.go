package observability

import (
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"nudgebee/services/common"
	"nudgebee/services/relay"
	"nudgebee/services/security"
	"strconv"
	"strings"
	"time"
)

type PrometheusMetricSource struct{}

func (s *PrometheusMetricSource) GetSupportedOperators() []string {
	return []string{"_eq", "_neq", "_regex"}
}

func (s *PrometheusMetricSource) GetQuery(_ *security.RequestContext, req FetchMetricsRequest) (string, error) {
	for _, q := range req.Queries {
		return injectPromQLMatchers(q, req.LabelMatchers, req.Labels)
	}
	return "", nil
}

type PrometheusLogGroupSource struct{}

// QueryLogGroup implements LogGroupSource.
func (p *PrometheusLogGroupSource) QueryLogGroup(ctx *security.RequestContext, fetchLogGroupRequest FetchLogGroupRequest) (LogGroupOutput, error) {
	promQL := `increase(container_log_messages_total{ __CLUSTER__ level=~"critical|error", container_id!~".*(prometheus|grafana|kube-system|nudgebee-agent|containerd|kubelet).*"}[1h]) > 0`

	selectedNamespace := common.GetString(fetchLogGroupRequest.Request, "selectedNamespace")
	selectedWorkload := common.GetString(fetchLogGroupRequest.Request, "selectedWorkload")
	if selectedNamespace != "" && selectedWorkload != "" {
		promQL = fmt.Sprintf(
			`increase(container_log_messages_total{ __CLUSTER__ level=~"critical|error", container_id!~".*(prometheus|grafana|kube-system|nudgebee-agent|containerd|kubelet).*", container_id=~"/k8s/%s/%s.*"}[1h]) > 0`,
			selectedNamespace,
			selectedWorkload,
		)
	} else if selectedNamespace != "" {
		promQL = fmt.Sprintf(
			`increase(container_log_messages_total{ __CLUSTER__ level=~"critical|error", container_id!~".*(prometheus|grafana|kube-system|nudgebee-agent|containerd|kubelet).*", container_id=~"/k8s/%s/.*"}[1h]) > 0`,
			selectedNamespace,
		)
	} else if selectedWorkload != "" {
		promQL = fmt.Sprintf(
			`increase(container_log_messages_total{ __CLUSTER__ level=~"critical|error", container_id!~".*(prometheus|grafana|kube-system|nudgebee-agent|containerd|kubelet).*", container_id=~"/k8s/.*/%s.*"}[1h]) > 0`,
			selectedWorkload,
		)
	}
	response, err := FetchMetricsQuery(ctx, FetchMetricsRequest{
		AccountId: fetchLogGroupRequest.AccountId,
		Queries: map[string]string{
			"log_group": promQL,
		},
		StartTime: fetchLogGroupRequest.StartTime,
		EndTime:   fetchLogGroupRequest.EndTime,
		Instant:   false,
	})
	if err != nil {
		return LogGroupOutput{}, err
	}
	deduped := deduplicateLogGroups(response)
	for _, qr := range deduped.Results {
		if qr.Error != nil && *qr.Error != "" {
			return LogGroupOutput{}, fmt.Errorf("prometheus.QueryLogGroup: query %q failed: %s", qr.QueryKey, *qr.Error)
		}
	}
	return metricQueryToLogGroupOutput(deduped), nil
}

// metricQueryToLogGroupOutput converts the legacy OutputMetricQuery from Prometheus
// into the new LogGroupOutput format.
func metricQueryToLogGroupOutput(output OutputMetricQuery) LogGroupOutput {
	var groups []LogGroup
	for _, qr := range output.Results {
		for _, r := range qr.Payload {
			var total int64
			for _, v := range r.Values {
				total += int64(math.Round(v))
			}
			groups = append(groups, LogGroup{
				Sample:      r.Metric["sample"],
				Namespace:   r.Metric["namespace"],
				Workload:    r.Metric["workload"],
				Container:   r.Metric["container"],
				ContainerID: r.Metric["container_id"],
				PatternHash: r.Metric["pattern_hash"],
				Level:       r.Metric["level"],
				Count:       total,
				Timestamps:  r.Timestamps,
				Values:      r.Values,
			})
		}
	}
	return LogGroupOutput{Groups: groups}
}

// deduplicateLogGroups merges log group results that share the same
// app_id + pattern_hash + level but come from different pods. Values are
// summed element-wise across matching timestamps; the first sample text
// encountered is kept.
func deduplicateLogGroups(output OutputMetricQuery) OutputMetricQuery {
	for i, qr := range output.Results {
		type dedupKey struct{ appID, hash, level string }
		type entry struct {
			result Result
			tsIdx  map[int64]int // timestamp -> index in Timestamps/Values
		}

		merged := make(map[dedupKey]*entry)
		var order []dedupKey

		for _, r := range qr.Payload {
			key := dedupKey{
				appID: r.Metric["app_id"],
				hash:  r.Metric["pattern_hash"],
				level: r.Metric["level"],
			}

			existing, ok := merged[key]
			if !ok {
				metricCopy := make(map[string]string, len(r.Metric))
				for k, v := range r.Metric {
					if k == "container_id" || k == "pod" || k == "instance" {
						continue
					}
					metricCopy[k] = v
				}
				if appID := r.Metric["app_id"]; appID != "" {
					metricCopy["container_id"] = appID
				}
				tsIdx := make(map[int64]int, len(r.Timestamps))
				for j, ts := range r.Timestamps {
					tsIdx[ts] = j
				}
				tsCopy := make([]int64, len(r.Timestamps))
				copy(tsCopy, r.Timestamps)
				valsCopy := make([]float64, len(r.Values))
				copy(valsCopy, r.Values)
				merged[key] = &entry{
					result: Result{Metric: metricCopy, Timestamps: tsCopy, Values: valsCopy},
					tsIdx:  tsIdx,
				}
				order = append(order, key)
				continue
			}

			for j, ts := range r.Timestamps {
				if idx, found := existing.tsIdx[ts]; found {
					existing.result.Values[idx] += r.Values[j]
				} else {
					idx = len(existing.result.Timestamps)
					existing.result.Timestamps = append(existing.result.Timestamps, ts)
					existing.result.Values = append(existing.result.Values, r.Values[j])
					existing.tsIdx[ts] = idx
				}
			}
		}

		deduped := make([]Result, 0, len(order))
		for _, key := range order {
			deduped = append(deduped, merged[key].result)
		}
		output.Results[i].Payload = deduped
	}
	return output
}

func (s *PrometheusMetricSource) FetchMetricsLabels(ctx *security.RequestContext, fetchMetricsRequest FetchMetricLabelsRequest) ([]OutputMetricLabels, error) {
	resp, err := relayProxyRequest(ctx, fetchMetricsRequest.AccountId, nil, fmt.Sprintf(
		"prometheus-v2/api/v1/labels?&match[]=%s",
		url.QueryEscape(fmt.Sprintf("{__name__=\"%s\"}", fetchMetricsRequest.MetricName)),
	))
	if err != nil {
		return nil, err
	}
	rawData, ok := resp["data"].([]interface{})
	if !ok {
		ctx.GetLogger().Error("prometheus.FetchMetricsLabels unexpected type for data in response", "response_data", resp)
		return nil, fmt.Errorf("unexpected type for data in response")
	}

	output := make([]OutputMetricLabels, len(rawData))
	for i, v := range rawData {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("unexpected label type: %T", v)
		}
		output[i] = OutputMetricLabels{Label: s, Attributes: map[string]interface{}{}}
	}
	return output, nil
}

func relayRequest(ctx *security.RequestContext, accountID, actionName string, params map[string]any) (map[string]any, error) {
	resp, err := relay.Execute(relay.RelayExecuteRequest{
		NoSinks: true,
		Cache:   false,
		Body: relay.ActionExecuteBody{
			AccountID:    accountID,
			ActionName:   actionName,
			ActionParams: params,
			NoSinks:      true,
		},
	})
	if err != nil {
		return nil, err
	}

	switch resp["status_code"] {
	case 500:
		ctx.GetLogger().Error("Relay task failed", "error", resp["response"], "accountId", accountID)
		return nil, fmt.Errorf("relay execution failed (500): %s (accountId %s)", resp["response"], accountID)
	case 400:
		ctx.GetLogger().Error("Relay task failed", "error", resp["response"], "accountId", accountID)
		return nil, fmt.Errorf("relay execution failed (400): %s", resp["response"])
	}

	return resp, nil
}

func relayProxyRequest(ctx *security.RequestContext, accountID string, params map[string]any, apiPath string) (map[string]any, error) {
	resp, err := relay.ExecuteRelayProxyApi(accountID, params, apiPath)
	if err != nil {
		return nil, err
	}

	switch resp["status_code"] {
	case 500:
		ctx.GetLogger().Error("Relay task failed", "error", resp["response"], "accountId", accountID)
		return nil, fmt.Errorf("relay execution failed (500): %s (accountId %s)", resp["response"], accountID)
	case 400:
		ctx.GetLogger().Error("Relay task failed", "error", resp["response"], "accountId", accountID)
		return nil, fmt.Errorf("relay execution failed (400): %s", resp["response"])
	}

	return resp, nil
}

func parseRelayData(resp map[string]any) ([]map[string]any, error) {
	findingsData, ok := resp["data"].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("missing 'data' field in response")
	}

	findings, ok := findingsData["findings"].([]any)
	if !ok || len(findings) == 0 {
		return nil, fmt.Errorf("empty or invalid 'findings'")
	}

	firstFinding, ok := findings[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("invalid findings structure")
	}

	evidence, ok := firstFinding["evidence"].([]any)
	if !ok || len(evidence) == 0 {
		return nil, fmt.Errorf("empty or invalid 'evidence'")
	}

	firstEvidence, ok := evidence[0].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("invalid evidence structure")
	}

	rawData, ok := firstEvidence["data"].(string)
	if !ok {
		return nil, fmt.Errorf("missing or invalid evidence data")
	}

	var result []map[string]any
	if err := common.UnmarshalJson([]byte(rawData), &result); err != nil {
		return nil, fmt.Errorf("failed to unmarshal evidence data: %v", err)
	}
	if len(result) == 0 {
		return nil, fmt.Errorf("parsed evidence data is empty")
	}

	return result, nil
}

func decodeInnerData(result []map[string]any) ([]string, map[string]any, error) {
	marshaledData, err := common.MarshalJson(result[0]["data"])
	if err != nil {
		return nil, nil, fmt.Errorf("failed to marshal first result item: %v", err)
	}

	var inner string
	if err := json.Unmarshal(marshaledData, &inner); err != nil {
		return nil, nil, fmt.Errorf("failed to unmarshal outer layer: %v", err)
	}

	var raw map[string]any
	if err := json.Unmarshal([]byte(inner), &raw); err != nil {
		return nil, nil, fmt.Errorf("failed to unmarshal inner JSON: %v", err)
	}

	dataAny, ok := raw["data"]
	if !ok {
		return nil, nil, fmt.Errorf("missing 'data' field")
	}

	dataSlice, ok := dataAny.([]any)
	if !ok {
		return nil, nil, fmt.Errorf("'data' is not an array")
	}

	strs := make([]string, 0, len(dataSlice))
	for _, item := range dataSlice {
		if s, ok := item.(string); ok {
			strs = append(strs, s)
		} else {
			return nil, nil, fmt.Errorf("data item is not a string: %v", item)
		}
	}

	return strs, raw, nil
}

// labelValuesOutput wraps decoded label values for the metrics_list_label_values
// response. Attributes is deliberately empty: it used to carry the whole decoded
// provider reply, which made the response O(N^2) because every one of the N items
// embedded a copy of the full N-value payload (a 2362-value 'pod' lookup marshalled
// to 193MiB instead of 144KiB, OOM-killing both the API and llm-server pods).
// No caller reads it, and every other provider already returns an empty map.
func labelValuesOutput(values []string) []OutputMetricsLabelValues {
	output := make([]OutputMetricsLabelValues, len(values))
	for i, v := range values {
		output[i] = OutputMetricsLabelValues{Value: v, Attributes: map[string]any{}}
	}
	return output
}

// requestedMetricName reads the optional metric the caller wants label values
// scoped to. Both the query builder and the agent tools already send it; it was
// previously dropped, so every lookup ran cluster-wide.
func requestedMetricName(req FetchMetricsLabelValueRequest) string {
	m, _ := req.Request["metric_name"].(string)
	return strings.TrimSpace(m)
}

// requestedLabelMatchers reads the optional other label=value filters the query
// builder already has selected (Grafana-style chaining),
// so e.g. a `pod` value lookup made after `namespace=foo` only returns pods that
// exist in that namespace. Entries this account can't render as a PromQL matcher
// (missing label/value, or an operator injectPromQLMatchers doesn't support yet,
// like _in/_not_in) are skipped rather than failing the whole lookup.
func requestedLabelMatchers(req FetchMetricsLabelValueRequest) []LabelMatcher {
	raw, _ := req.Request["label_matchers"].([]any)
	matchers := make([]LabelMatcher, 0, len(raw))
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		label, _ := m["label"].(string)
		value, _ := m["value"].(string)
		if label == "" || value == "" {
			continue
		}
		operator, _ := m["operator"].(string)
		switch operator {
		case "_eq", "_neq", "_regex":
		default:
			continue
		}
		matchers = append(matchers, LabelMatcher{Label: label, Operator: operator, Value: value})
	}
	return matchers
}

func (s *PrometheusMetricSource) FetchMetricLabelValues(ctx *security.RequestContext, req FetchMetricsLabelValueRequest) ([]OutputMetricsLabelValues, error) {
	// Scope the lookup to the requested metric and label matchers when there are
	// any. The prometheus_labels action takes only a label name, so it returns the
	// label's values across the whole cluster; the proxy path accepts a match[]
	// selector, the same mechanism FetchMetricList already uses. Matchers alone
	// scope too: label __name__ with {namespace="demo"} lists the metric names
	// that namespace has, which agents otherwise fetched from /api/v1/series.
	metric := requestedMetricName(req)
	matchers := requestedLabelMatchers(req)
	if metric != "" || len(matchers) > 0 {
		selector := ""
		if metric != "" {
			selector = metricNameSelector(metric)
		}
		match, err := injectPromQLMatchers(selector, matchers, nil)
		if err != nil {
			return nil, err
		}
		params := url.Values{}
		params.Set("match[]", match)
		// Only a matcher lookup is windowed: the metric-only one keeps the
		// all-time answer the query builder's picker has always had.
		if len(matchers) > 0 {
			prometheusSaasTimeParams(params, req.StartTime, req.EndTime)
		}
		path := fmt.Sprintf("prometheus-v2/api/v1/label/%s/values?%s", url.PathEscape(req.Label), params.Encode())

		resp, err := relayProxyRequest(ctx, req.AccountId, nil, path)
		if err != nil {
			return nil, err
		}
		values, err := stringListFromProxyData(resp)
		if err != nil {
			return nil, err
		}
		return labelValuesOutput(values), nil
	}

	resp, err := relayRequest(ctx, req.AccountId, "prometheus_labels", map[string]any{"label_name": req.Label})
	if err != nil {
		return nil, err
	}

	result, err := parseRelayData(resp)
	if err != nil {
		return nil, err
	}

	values, _, err := decodeInnerData(result)
	if err != nil {
		return nil, err
	}

	return labelValuesOutput(values), nil
}

// metricNameSelector builds the match[] selector that scopes a label lookup to
// one metric. %q quotes and escapes on its own — escaping the metric first as
// well would double-escape an embedded quote.
func metricNameSelector(metric string) string {
	return fmt.Sprintf("{__name__=%q}", metric)
}

// stringListFromProxyData pulls the string array out of a Prometheus proxy
// reply ({"status":"success","data":[...]}). An error envelope arrives with
// HTTP 200 on some engines, so the status is inspected rather than trusted --
// the same reason PrometheusSaasMetricSource checks it.
func stringListFromProxyData(resp map[string]any) ([]string, error) {
	if status, _ := resp["status"].(string); status == "error" {
		if msg, _ := resp["error"].(string); msg != "" {
			return nil, fmt.Errorf("prometheus error: %s", msg)
		}
		return nil, fmt.Errorf("prometheus returned an error envelope")
	}
	data, ok := resp["data"]
	if !ok {
		return nil, fmt.Errorf("missing data field in response")
	}
	list, ok := data.([]interface{})
	if !ok {
		return nil, fmt.Errorf("data field is not a list")
	}
	out := make([]string, 0, len(list))
	for _, v := range list {
		if str, ok := v.(string); ok {
			out = append(out, str)
		}
	}
	return out, nil
}

func (s *PrometheusMetricSource) FetchMetricList(ctx *security.RequestContext, req FetchMetricsListRequest) ([]OutputMetrics, error) {
	if req.Metric != "" {
		sanitizedMetric := strings.ReplaceAll(req.Metric, "\"", "\\\"")
		match := fmt.Sprintf("{__name__=~\".*%s.*\"}", sanitizedMetric)
		path := fmt.Sprintf("prometheus-v2/api/v1/label/__name__/values?match[]=%s", url.QueryEscape(match))

		resp, err := relayProxyRequest(ctx, req.AccountId, nil, path)
		if err != nil {
			return nil, err
		}

		data, ok := resp["data"]
		if !ok {
			return nil, fmt.Errorf("missing data field in response")
		}

		metricsList, ok := data.([]interface{})
		if !ok {
			return nil, fmt.Errorf("data field is not a list")
		}

		output := make([]OutputMetrics, 0, len(metricsList))
		for _, v := range metricsList {
			m, ok := v.(string)
			if !ok {
				continue
			}
			output = append(output, OutputMetrics{Metric: m, Attributes: map[string]interface{}{}})
		}
		return output, nil
	}

	resp, err := relayRequest(ctx, req.AccountId, "prometheus_labels", map[string]any{"label_name": "__name__"})
	if err != nil {
		return nil, err
	}

	result, err := parseRelayData(resp)
	if err != nil {
		return nil, err
	}

	metrics, _, err := decodeInnerData(result)
	if err != nil {
		return nil, err
	}

	output := make([]OutputMetrics, len(metrics))
	for i, m := range metrics {
		output[i] = OutputMetrics{Metric: m, Attributes: map[string]interface{}{}}
	}
	return output, nil
}

func toStringMap(m map[string]any) map[string]string {
	res := make(map[string]string, len(m))
	for k, v := range m {
		if str, ok := v.(string); ok {
			res[k] = str
		}
	}
	return res
}

func toInt64Slice(arr []any) []int64 {
	res := make([]int64, 0, len(arr))
	for _, v := range arr {
		switch vv := v.(type) {
		case float64:
			res = append(res, int64(vv))
		case int64:
			res = append(res, vv)
		}
	}
	return res
}

// toFloat64Slice converts a provider's raw sample array, emitting exactly one
// entry per input entry so Values stays index-aligned with Timestamps. Anything it
// cannot read — a string that is not a number, an unexpected type — becomes NaN
// (which marshals as null) and is counted in the returned total. Skipping those
// silently, as this used to, shortened Values and shifted the entire series
// against its own timestamps.
//
// "NaN", "+Inf" and "-Inf" parse successfully and are NOT counted here: they are
// values the provider genuinely reported, and Result.MarshalJSON reports them
// under their own names.
func toFloat64Slice(arr []any) ([]float64, int) {
	res := make([]float64, 0, len(arr))
	unreadable := 0
	for _, v := range arr {
		switch vv := v.(type) {
		case string:
			f, err := strconv.ParseFloat(vv, 64)
			if err != nil {
				res = append(res, math.NaN())
				unreadable++
				continue
			}
			res = append(res, f)
		case float64:
			res = append(res, vv)
		default:
			res = append(res, math.NaN())
			unreadable++
		}
	}
	return res, unreadable
}

// unreadableSamples seeds Result.NonFinite for a series the parser could not fully
// read. Nil when everything parsed, so the field stays absent on healthy series.
func unreadableSamples(n int) map[string]int {
	if n == 0 {
		return nil
	}
	return map[string]int{nonFiniteUnparseable: n}
}

func (s *PrometheusMetricSource) FetchMetricsQuery(
	ctx *security.RequestContext,
	req FetchMetricsRequest,
) (OutputMetricQuery, error) {
	instant := req.Instant
	if v, ok := req.Request["instant"].(bool); ok {
		instant = v
	}

	// One key whose text will not parse must not cost the others their answer. The
	// build failure is recorded against that key and the rest of the batch goes on --
	// the same shape the per-key providers use, and what the relay response loop below
	// already does for a key the backend rejects.
	filteredQueries := make(map[string]string, len(req.Queries))
	buildFailures := make([]QueryResult, 0)
	for k, v := range req.Queries {
		injected, err := injectPromQLMatchers(v, nil, req.Labels)
		if err != nil {
			ctx.GetLogger().Warn("FetchMetricsQuery: query build failed", "key", k, "error", err)
			msg := err.Error()
			buildFailures = append(buildFailures, QueryResult{QueryKey: k, Error: &msg})
			continue
		}
		filteredQueries[k] = injected
	}
	// Nothing left to ask for. Returning here is not just saving a call: the fetch below
	// reports a transport failure by returning an error and an EMPTY result, which would
	// throw away the per-key reasons collected above and leave every key silent -- the
	// exact failure this build loop exists to prevent.
	if len(filteredQueries) == 0 {
		return OutputMetricQuery{Results: buildFailures}, nil
	}

	// The step travels with the request so a panel can size the answer to what
	// it can draw; zero keeps the agent's default, as before.
	externalAppMap, err := relay.ExecutePrometheusWithStep(
		req.AccountId,
		time.Unix(req.StartTime/1000, 0).UTC(),
		time.Unix(req.EndTime/1000, 0).UTC(),
		filteredQueries,
		instant,
		req.StepInterval,
	)
	if err != nil {
		return OutputMetricQuery{}, err
	}
	output := OutputMetricQuery{Results: make([]QueryResult, 0, len(externalAppMap)+len(buildFailures))}
	// Keys whose text would not parse are reported alongside the ones that ran, so the
	// caller sees every key it asked for rather than a short list it has to diff.
	output.Results = append(output.Results, buildFailures...)
	for queryKey, query := range externalAppMap {
		switch q := query.(type) {
		case map[string]any: // Range / instant / error — relay wraps every result as {result_type, *_result}
			// Check if this is an error response
			if resultType, ok := q["result_type"].(string); ok && resultType == "error" {
				errorMsg := ""
				if stringResult, ok := q["string_result"].(string); ok {
					errorMsg = stringResult
				}
				ctx.GetLogger().Error("Prometheus query error",
					"query_key", queryKey,
					"error", errorMsg,
					"account_id", req.AccountId)
				output.Results = append(output.Results, QueryResult{
					QueryKey: queryKey,
					Payload:  []Result{},
					Error:    &errorMsg,
					Query:    req.Queries[queryKey],
				})
			} else if seriesListResult, ok := q["series_list_result"].([]any); ok {
				results := make([]Result, 0, len(seriesListResult))
				for _, seriesAny := range seriesListResult {
					seriesMap := seriesAny.(map[string]any)
					values, unreadable := toFloat64Slice(seriesMap["values"].([]any))
					results = append(results, Result{
						Metric:     toStringMap(seriesMap["metric"].(map[string]any)),
						Timestamps: toInt64Slice(seriesMap["timestamps"].([]any)),
						Values:     values,
						NonFinite:  unreadableSamples(unreadable),
					})
				}
				output.Results = append(output.Results, QueryResult{
					QueryKey: queryKey,
					Payload:  results,
					Query:    req.Queries[queryKey],
				})
			} else if vectorResult, ok := q["vector_result"].([]any); ok {
				// Instant query: the agent's prometheus_queries_enricher
				// (enrichers/prometheus.go) wraps the response as
				// `{result_type:"vector", vector_result:[…]}`. Before this
				// branch existed the response fell through silently and
				// the UI's Validate-Query button reported "Failed to
				// execute prometheus query" even when the query returned
				// data — the only visible symptom of every instant query
				// from the api-server being dropped.
				output.Results = append(output.Results, QueryResult{
					QueryKey: queryKey,
					Payload:  parseInstantVectorEntries(vectorResult),
					Query:    req.Queries[queryKey],
				})
			}
		case []any: // Legacy unwrapped instant-vector array — kept for forward-compat
			output.Results = append(output.Results, QueryResult{
				QueryKey: queryKey,
				Payload:  parseInstantVectorEntries(q),
				Query:    req.Queries[queryKey],
			})
		}
	}
	return output, nil
}

// parseInstantVectorEntries walks an array of `{metric, value}` items from a
// Prometheus instant query and returns the flattened Result rows the UI
// consumes. The `value` field can be either:
//
//   - the object shape `{"timestamp": <float>, "value": "<str>"}` — the only
//     shape the agent emits today (enrichers/prom_result.go:99-118), or
//   - the standard Prometheus tuple `[ts, "v"]` — kept for forward-compat
//
// Both are handled — same dual-shape parsing as `parseInstantValue` in
// eventrule/playbooks (shipped for the Stage-2.2 enrichers, PR #30411).
func parseInstantVectorEntries(entries []any) []Result {
	results := make([]Result, 0, len(entries))
	for _, vecAny := range entries {
		vecMap, ok := vecAny.(map[string]any)
		if !ok {
			continue
		}
		metricMap, _ := vecMap["metric"].(map[string]any)
		var ts []int64
		var vals []float64
		switch v := vecMap["value"].(type) {
		case map[string]any:
			if t, ok := v["timestamp"].(float64); ok {
				ts = []int64{int64(t)}
			}
			if s, ok := v["value"].(string); ok {
				// NaN/±Inf parse fine here and are filtered by
				// dropNonFiniteSamples in FetchMetricsQuery, which drops the
				// sample instead of the 0 this used to coerce NaN to — a false
				// zero is indistinguishable from a real one on a chart.
				if f, err := strconv.ParseFloat(s, 64); err == nil {
					vals = []float64{f}
				}
			}
		case []any:
			if len(v) == 2 {
				if t, ok := v[0].(float64); ok {
					ts = []int64{int64(t)}
				}
				if s, ok := v[1].(string); ok {
					if f, err := strconv.ParseFloat(s, 64); err == nil {
						vals = []float64{f}
					}
				}
			}
		}
		results = append(results, Result{
			Metric:     toStringMap(metricMap),
			Timestamps: ts,
			Values:     vals,
		})
	}
	return results
}

func (s *PrometheusMetricSource) LabelValuesApplyLabelMatchers() {}

package observability

import (
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/integrations"
	"nudgebee/services/security"
)

// AzureAppInsightsMetricSource implements MetricSource for Azure Application
// Insights. Metric data is queried with KQL against the Application Insights
// Analytics endpoint (the same endpoint the trace source uses). By default it
// targets the `customMetrics` table — the canonical home for named metrics with
// a numeric `value` column and a `customDimensions` bag — but a caller may pass
// a full KQL statement in Queries for advanced cases (e.g. performanceCounters).
//
// getConfigs/execQuery are function-var seams so the KQL builders and the
// columnar-response parser can be unit-tested without a live Azure app.
type AzureAppInsightsMetricSource struct {
	getConfigs func(*security.RequestContext, string) (integrations.AzureAppInsightsConfig, error)
	execQuery  func(*security.RequestContext, integrations.AzureAppInsightsConfig, string) (AzureResponse, error)
}

// azureMetricSchema names the table and columns custom metrics live in. The
// App Insights API and a Log Analytics workspace hold the same data under
// different names, and the workspace stores pre-aggregated Sum/ItemCount rather
// than a single value, so its bucket average is weighted by ItemCount.
type azureMetricSchema struct {
	Table string
	Time  string
	Name  string
	Dims  string
	// Aggregation computes each time bucket's value.
	Aggregation string
}

var (
	// azureAppInsightsMetricSchema is the App Insights API customMetrics table.
	azureAppInsightsMetricSchema = azureMetricSchema{Table: "customMetrics", Time: "timestamp", Name: "name", Dims: "customDimensions", Aggregation: "avg(value)"}
	// azureWorkspaceMetricSchema is the Log Analytics workspace AppMetrics table.
	azureWorkspaceMetricSchema = azureMetricSchema{Table: "AppMetrics", Time: "TimeGenerated", Name: "Name", Dims: "Properties", Aggregation: "sum(Sum) / sum(ItemCount)"}
)

func azureMetricSchemaFor(conf integrations.AzureAppInsightsConfig) azureMetricSchema {
	if conf.UsesAppInsightsAPI() {
		return azureAppInsightsMetricSchema
	}
	return azureWorkspaceMetricSchema
}

func (s *AzureAppInsightsMetricSource) configs(ctx *security.RequestContext, accountId string) (integrations.AzureAppInsightsConfig, error) {
	if s.getConfigs != nil {
		return s.getConfigs(ctx, accountId)
	}
	return integrations.GetAzureAppInsightConfigs(ctx, accountId)
}

// exec runs a KQL query against the Application Insights Analytics endpoint and
// returns the decoded columnar response.
func (s *AzureAppInsightsMetricSource) exec(ctx *security.RequestContext, conf integrations.AzureAppInsightsConfig, kql string) (AzureResponse, error) {
	if s.execQuery != nil {
		return s.execQuery(ctx, conf, kql)
	}

	azureInsightsObj := integrations.AzureAppInsights{}
	url, err := integrations.AppInsightsQueryURL(conf)
	if err != nil {
		return AzureResponse{}, err
	}
	headers, err := azureInsightsObj.GetHeader(conf, map[string]string{"Content-Type": "application/json"}, integrations.AppInsightsTokenResource(conf))
	if err != nil {
		return AzureResponse{}, fmt.Errorf("failed to get azure headers: %w", err)
	}

	resp, err := common.HttpPost(url, common.HttpWithHeaders(headers), common.HttpWithJsonBody(map[string]string{"query": kql}))
	if err != nil {
		return AzureResponse{}, fmt.Errorf("failed to call azure metrics api: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	bodyBytes, err := readProviderBody(resp.Body)
	if err != nil {
		return AzureResponse{}, fmt.Errorf("failed to read azure metrics body: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return AzureResponse{}, fmt.Errorf("azure metric query failed: status=%d body=%s", resp.StatusCode, string(bodyBytes))
	}

	var out AzureResponse
	if err := common.UnmarshalJson(bodyBytes, &out); err != nil {
		return AzureResponse{}, fmt.Errorf("failed to unmarshal azure metrics: %w", err)
	}
	return out, nil
}

func (s *AzureAppInsightsMetricSource) GetSupportedOperators() []string {
	return []string{"_eq", "_neq", "_contains", "_like"}
}

func (s *AzureAppInsightsMetricSource) GetQuery(ctx *security.RequestContext, req FetchMetricsRequest) (string, error) {
	conf, err := s.configs(ctx, req.AccountId)
	if err != nil {
		return "", fmt.Errorf("failed to get azure app insights configs: %w", err)
	}
	startMs, endMs := azureMetricsTimeRangeMs(req.StartTime, req.EndTime)
	step := azureMetricsStepMinutes(req.StepInterval, startMs, endMs)
	for _, rawQuery := range req.Queries {
		return buildAzureMetricKql(azureMetricSchemaFor(conf), rawQuery, startMs, endMs, step, req.Labels, req.LabelMatchers)
	}
	return "", nil
}

// FetchMetricsQuery executes each metric query and returns unified time series.
func (s *AzureAppInsightsMetricSource) FetchMetricsQuery(ctx *security.RequestContext, req FetchMetricsRequest) (OutputMetricQuery, error) {
	conf, err := s.configs(ctx, req.AccountId)
	if err != nil {
		ctx.GetLogger().Error("AzureAppInsightsMetricSource.FetchMetricsQuery: failed to get configs", "error", err)
		return OutputMetricQuery{}, fmt.Errorf("failed to get azure app insights configs: %w", err)
	}

	startMs, endMs := azureMetricsTimeRangeMs(req.StartTime, req.EndTime)
	step := azureMetricsStepMinutes(req.StepInterval, startMs, endMs)

	results := OutputMetricQuery{Results: []QueryResult{}}
	for queryKey, rawQuery := range req.Queries {
		kql, buildErr := buildAzureMetricKql(azureMetricSchemaFor(conf), rawQuery, startMs, endMs, step, req.Labels, req.LabelMatchers)
		if buildErr != nil {
			msg := buildErr.Error()
			results.Results = append(results.Results, QueryResult{QueryKey: queryKey, Error: &msg})
			continue
		}
		ctx.GetLogger().Info("Azure App Insights Metric Query", "key", queryKey, "query", kql)

		resp, execErr := s.exec(ctx, conf, kql)
		if execErr != nil {
			ctx.GetLogger().Error("AzureAppInsightsMetricSource.FetchMetricsQuery: query failed", "key", queryKey, "error", execErr)
			msg := execErr.Error()
			results.Results = append(results.Results, QueryResult{QueryKey: queryKey, Error: &msg})
			continue
		}
		qr := azureMetricResponseToQueryResult(resp, queryKey, kql)
		qr.Note = azurePartialErrorNote(resp.Error)
		results.Results = append(results.Results, qr)
	}
	return results, nil
}

// azurePartialErrorNote says when Azure answered with tables and an error object
// together, so the series may be incomplete (#39201). Empty when there is no error.
func azurePartialErrorNote(e *AzureQueryError) string {
	if e == nil || (e.Code == "" && e.Message == "") {
		return ""
	}
	codeMessage := func(code, message string) string {
		if code == "" || message == "" {
			return code + message
		}
		return code + ": " + message
	}
	what := codeMessage(e.Code, e.Message)
	details := make([]string, 0, len(e.Details))
	for _, d := range e.Details {
		if d.Message != "" {
			details = append(details, codeMessage(d.Code, d.Message))
		}
	}
	if len(details) > 0 {
		what += " (" + strings.Join(details, "; ") + ")"
	}
	return "Azure reported a partial error: " + what + ". These results may be incomplete."
}

// FetchMetricList returns distinct metric names from the customMetrics table.
func (s *AzureAppInsightsMetricSource) FetchMetricList(ctx *security.RequestContext, req FetchMetricsListRequest) ([]OutputMetrics, error) {
	conf, err := s.configs(ctx, req.AccountId)
	if err != nil {
		return nil, fmt.Errorf("failed to get azure app insights configs: %w", err)
	}

	ms := azureMetricSchemaFor(conf)
	kql := fmt.Sprintf("%s\n| where %s > ago(1d)", ms.Table, ms.Time)
	if req.Metric != "" {
		kql += fmt.Sprintf("\n| where %s contains '%s'", ms.Name, escapeKqlValue(req.Metric))
	}
	kql += fmt.Sprintf("\n| distinct %s\n| limit 1000", ms.Name)

	resp, err := s.exec(ctx, conf, kql)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch azure metric list: %w", err)
	}
	out := []OutputMetrics{}
	for _, v := range azureLabelValuesFromResponse(resp) {
		out = append(out, OutputMetrics{Metric: v, Attributes: map[string]any{}})
	}
	return out, nil
}

// FetchMetricsLabels returns the dimension keys available for a metric.
func (s *AzureAppInsightsMetricSource) FetchMetricsLabels(ctx *security.RequestContext, req FetchMetricLabelsRequest) ([]OutputMetricLabels, error) {
	conf, err := s.configs(ctx, req.AccountId)
	if err != nil {
		return nil, fmt.Errorf("failed to get azure app insights configs: %w", err)
	}

	ms := azureMetricSchemaFor(conf)
	kql := fmt.Sprintf("%s\n| where %s > ago(1d)", ms.Table, ms.Time)
	if req.MetricName != "" {
		kql += fmt.Sprintf("\n| where %s == '%s'", ms.Name, escapeKqlValue(req.MetricName))
	}
	kql += fmt.Sprintf("\n| extend nb_dim_key = bag_keys(%s)\n| mv-expand nb_dim_key to typeof(string)\n| distinct nb_dim_key\n| limit 200", ms.Dims)

	resp, err := s.exec(ctx, conf, kql)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch azure metric labels: %w", err)
	}
	out := []OutputMetricLabels{}
	for _, v := range azureLabelValuesFromResponse(resp) {
		out = append(out, OutputMetricLabels{Label: v, Attributes: map[string]any{}})
	}
	return out, nil
}

// FetchMetricLabelValues returns distinct values for a given dimension.
func (s *AzureAppInsightsMetricSource) FetchMetricLabelValues(ctx *security.RequestContext, req FetchMetricsLabelValueRequest) ([]OutputMetricsLabelValues, error) {
	conf, err := s.configs(ctx, req.AccountId)
	if err != nil {
		return nil, fmt.Errorf("failed to get azure app insights configs: %w", err)
	}

	metricName := ""
	if req.Request != nil {
		if v, ok := req.Request["metric_name"].(string); ok {
			metricName = v
		}
	}
	ms := azureMetricSchemaFor(conf)
	kql := fmt.Sprintf("%s\n| where %s > ago(7d)", ms.Table, ms.Time)
	if metricName != "" {
		kql += fmt.Sprintf("\n| where %s == '%s'", ms.Name, escapeKqlValue(metricName))
	}
	// Project the dimension value into an explicitly named column rather than
	// relying on KQL's auto-generated `Column1`, which would break the
	// isnotempty() filter if the engine's naming changed.
	kql += fmt.Sprintf("\n| project nb_dim_val = tostring(%s['%s'])\n| distinct nb_dim_val\n| where isnotempty(nb_dim_val)\n| limit 200", ms.Dims, escapeKqlValue(req.Label))

	resp, err := s.exec(ctx, conf, kql)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch azure metric label values: %w", err)
	}
	out := []OutputMetricsLabelValues{}
	for _, v := range azureLabelValuesFromResponse(resp) {
		out = append(out, OutputMetricsLabelValues{Value: v, Attributes: map[string]any{}})
	}
	return out, nil
}

// --- KQL builders + response parsing (pure; unit-tested) ---

// buildAzureMetricKql builds a time-series KQL query. A rawQuery that already
// looks like KQL (contains a pipe or starts with a known verb) is passed
// through with only a time-range guard; otherwise it is treated as a metric
// name against the schema's table with the average value bucketed by time.
// The output columns are always `timestamp` and `value`.
func buildAzureMetricKql(ms azureMetricSchema, rawQuery string, startMs, endMs int64, stepMinutes int, labels map[string]string, matchers []LabelMatcher) (string, error) {
	timeFilter := fmt.Sprintf("| where %s between (datetime('%s') .. datetime('%s'))",
		ms.Time, azureMsToRFC3339(startMs), azureMsToRFC3339(endMs))

	if isAzureRawKql(rawQuery) {
		if strings.Contains(strings.ToLower(rawQuery), "where "+strings.ToLower(ms.Time)) {
			return rawQuery, nil
		}
		return injectAzureKqlAfterTable(rawQuery, timeFilter), nil
	}

	whereClauses, err := azureWhereClauses(ms.Dims, labels, matchers)
	if err != nil {
		return "", err
	}
	var b strings.Builder
	b.WriteString(ms.Table)
	b.WriteString("\n")
	b.WriteString(timeFilter)
	fmt.Fprintf(&b, "\n| where %s == '%s'", ms.Name, escapeKqlValue(rawQuery))
	for _, c := range whereClauses {
		b.WriteString("\n| where ")
		b.WriteString(c)
	}
	bucket := fmt.Sprintf("bin(%s, %dm)", ms.Time, stepMinutes)
	if ms.Time != "timestamp" {
		bucket = "timestamp = " + bucket
	}
	fmt.Fprintf(&b, "\n| summarize value = %s by %s\n| order by timestamp asc", ms.Aggregation, bucket)
	return b.String(), nil
}

// azureWhereClauses renders eq-only labels and operator-aware matchers into KQL
// predicates over the dimensions bag, sorted for deterministic output.
func azureWhereClauses(dims string, labels map[string]string, matchers []LabelMatcher) ([]string, error) {
	clauses := []string{}
	keys := make([]string, 0, len(labels))
	for k := range labels {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		clauses = append(clauses, fmt.Sprintf("tostring(%s['%s']) == '%s'", dims, escapeKqlValue(k), escapeKqlValue(labels[k])))
	}

	sorted := make([]LabelMatcher, len(matchers))
	copy(sorted, matchers)
	sort.Slice(sorted, func(i, j int) bool { return matcherSortKey(sorted[i]) < matcherSortKey(sorted[j]) })
	for _, m := range sorted {
		field := fmt.Sprintf("tostring(%s['%s'])", dims, escapeKqlValue(m.Label))
		val := escapeKqlValue(m.Value)
		switch m.Operator {
		case "_eq":
			clauses = append(clauses, fmt.Sprintf("%s == '%s'", field, val))
		case "_neq":
			clauses = append(clauses, fmt.Sprintf("%s != '%s'", field, val))
		case "_contains", "_like":
			clauses = append(clauses, fmt.Sprintf("%s contains '%s'", field, val))
		case "_in", "_not_in":
			values, err := matcherValues(m)
			if err != nil {
				return nil, err
			}
			quoted := make([]string, len(values))
			for i, v := range values {
				quoted[i] = "'" + escapeKqlValue(v) + "'"
			}
			op := "in"
			if m.Operator == "_not_in" {
				op = "!in"
			}
			clauses = append(clauses, fmt.Sprintf("%s %s (%s)", field, op, strings.Join(quoted, ", ")))
		default:
			return nil, fmt.Errorf("unsupported operator %q for azure app insights metrics", m.Operator)
		}
	}
	return clauses, nil
}

// azureMetricResponseToQueryResult converts the columnar Azure response into a
// QueryResult. The timestamp column becomes the series time axis, the numeric
// `value` column the values, and any remaining string columns are dimension
// labels that split the rows into separate series.
func azureMetricResponseToQueryResult(resp AzureResponse, queryKey, query string) QueryResult {
	qr := QueryResult{QueryKey: queryKey, Query: query, Payload: []Result{}}
	if len(resp.Tables) == 0 {
		return qr
	}
	table := resp.Tables[0]

	tsIdx, valIdx := -1, -1
	labelIdx := map[string]int{}
	for i, col := range table.Columns {
		switch {
		case strings.EqualFold(col.Name, "timestamp"):
			tsIdx = i
		case strings.EqualFold(col.Name, "value"):
			valIdx = i
		default:
			labelIdx[col.Name] = i
		}
	}
	if tsIdx == -1 || valIdx == -1 {
		return qr
	}

	type acc struct {
		labels     map[string]string
		timestamps []int64
		values     []float64
	}
	seriesMap := map[string]*acc{}
	order := []string{}

	for _, row := range table.Rows {
		if tsIdx >= len(row) || valIdx >= len(row) {
			continue
		}
		tsMs, ok := azureParseTimestampMs(row[tsIdx])
		if !ok {
			continue
		}
		val, ok := azureToFloat(row[valIdx])
		if !ok {
			continue
		}
		labels := map[string]string{}
		lkeys := make([]string, 0, len(labelIdx))
		for name := range labelIdx {
			lkeys = append(lkeys, name)
		}
		sort.Strings(lkeys)
		for _, name := range lkeys {
			idx := labelIdx[name]
			if idx < len(row) && row[idx] != nil {
				labels[name] = fmt.Sprintf("%v", row[idx])
			}
		}
		key := buildSeriesKey(labels)
		if _, exists := seriesMap[key]; !exists {
			seriesMap[key] = &acc{labels: labels}
			order = append(order, key)
		}
		seriesMap[key].timestamps = append(seriesMap[key].timestamps, tsMs)
		seriesMap[key].values = append(seriesMap[key].values, val)
	}

	for _, key := range order {
		a := seriesMap[key]
		qr.Payload = append(qr.Payload, Result{Metric: a.labels, Timestamps: a.timestamps, Values: a.values})
	}
	return qr
}

// --- small pure helpers ---

func isAzureRawKql(q string) bool {
	t := strings.TrimSpace(q)
	return strings.Contains(t, "|") || strings.HasPrefix(strings.ToLower(t), "let ")
}

// injectAzureKqlAfterTable inserts a clause right after the leading table
// expression of a raw KQL query, before its first pipe operator. It scans
// line-by-line and skips blank lines, `//` comments and `let` statements so a
// pipe inside a string literal or let binding doesn't cause a misplaced insert.
func injectAzureKqlAfterTable(query, clause string) string {
	lines := strings.Split(query, "\n")
	for i, line := range lines {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "//") || strings.HasPrefix(strings.ToLower(t), "let ") {
			continue
		}
		if idx := strings.Index(line, "|"); idx != -1 {
			lines[i] = strings.TrimRight(line[:idx], " ") + "\n" + clause + "\n" + strings.TrimLeft(line[idx:], " ")
			return strings.Join(lines, "\n")
		}
		// First meaningful line has no pipe: append the clause after it.
		lines[i] = strings.TrimRight(line, " ") + "\n" + clause
		return strings.Join(lines, "\n")
	}
	return strings.TrimRight(query, "\n") + "\n" + clause
}

// escapeKqlValue makes a value safe inside a single-quoted KQL string literal.
// A backslash is KQL's escape character, so it is escaped first; otherwise a
// trailing \ would escape the closing quote.
func escapeKqlValue(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "'", `\'`)
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\r", " ")
	return s
}

// azureMetricsTimeRangeMs normalizes to epoch ms, defaulting to the last hour.
func azureMetricsTimeRangeMs(startTime, endTime int64) (int64, int64) {
	toMs := func(t int64) int64 {
		if t > 0 && t < 1e12 { // seconds → ms
			return t * 1000
		}
		return t
	}
	start, end := toMs(startTime), toMs(endTime)
	if end <= 0 {
		end = time.Now().UnixMilli()
	}
	if start <= 0 {
		start = end - int64(time.Hour/time.Millisecond)
	}
	return start, end
}

// azureMetricsStepMinutes picks a bin width in minutes, honoring a requested
// step but keeping the bucket count bounded.
func azureMetricsStepMinutes(requestedSeconds int, startMs, endMs int64) int {
	const maxBuckets = 1000
	rangeMin := (endMs - startMs) / 60000
	if rangeMin <= 0 {
		return 1
	}
	minStep := int(rangeMin/maxBuckets) + 1
	step := requestedSeconds / 60
	if step < minStep {
		step = minStep
	}
	if step < 1 {
		step = 1
	}
	return step
}

func azureMsToRFC3339(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

// azureParseTimestampMs accepts the App Insights timestamp column, which is an
// ISO8601 string in JSON responses.
func azureParseTimestampMs(v any) (int64, bool) {
	switch t := v.(type) {
	case string:
		for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999Z"} {
			if parsed, err := time.Parse(layout, t); err == nil {
				return parsed.UTC().UnixMilli(), true
			}
		}
	case float64:
		if t > 1e12 {
			return int64(t), true
		}
		return int64(t) * 1000, true
	}
	return 0, false
}

func azureToFloat(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int64:
		return float64(n), true
	case int:
		return float64(n), true
	}
	return 0, false
}

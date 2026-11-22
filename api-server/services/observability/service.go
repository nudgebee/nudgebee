package observability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"nudgebee/services/account"
	"nudgebee/services/cloud"
	"nudgebee/services/common"
	"nudgebee/services/eventrule"
	"nudgebee/services/integrations"
	"nudgebee/services/integrations/core"
	"nudgebee/services/internal/database"
	"nudgebee/services/observability/alertrule"
	"nudgebee/services/observability/logql2ch"
	"nudgebee/services/query"
	"nudgebee/services/security"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"
)

// promqlLabelNameRe matches valid PromQL label names. Enforced on every
// LabelMatcher.Label so user-supplied strings cannot smuggle additional
// selectors via concatenation (e.g. `foo,bar=evil`).
var promqlLabelNameRe = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)

type LogSource interface {
	QueryLogs(ctx *security.RequestContext, fetchLogRequest FetchLogRequest) ([]OutputLog, error)
	QueryLabels(ctx *security.RequestContext, fetchLogRequest FetchLogLabelRequest) ([]OutputLogLabel, error)
	QueryLabelValues(ctx *security.RequestContext, fetchLogRequest FetchLogLabelValuesRequest) ([]OutputLogLabelValue, error)
	GetQuery(ctx *security.RequestContext, fetchLogRequest FetchLogRequest) (string, error)
	GetLabelMapping() map[string]string
	GetSupportedOperators() []string
	// ProviderRef names the integration this source reads from - the same
	// (provider, source) pair getLogSource dispatches on.
	//
	// Needed because the label mapping is no longer derivable from the type alone: the
	// integration-level tier lives on a specific integrations row, and one account can
	// carry several log integrations at once. Every source is a stateless empty struct,
	// so the pair is a constant per type; the dispatch is 1:1, which
	// TestProviderRef_MatchesGetLogSource pins so these constants cannot drift from the
	// switch that produces them.
	ProviderRef() providerRef
}

type LogGroupSource interface {
	QueryLogGroup(ctx *security.RequestContext, fetchLogGroupRequest FetchLogGroupRequest) (LogGroupOutput, error)
}

// QueryRequestKeyFilter is an optional interface that LogSource implementations can
// implement to declare keys that should be stripped from QueryRequest.Where before
// query execution. If an integration does not implement this interface, no keys are
// removed (full pass-through).
//
// Keys must be declared in provider space (i.e. the names after label-mapping has
// been applied), because key removal runs after convertWhereClauseWithMApping.
// Keys that have no mapping entry keep their original names, so those can be
// declared as-is.
//
// When all conditions in a sub-clause are removed, the sub-clause is pruned rather
// than left empty. If the entire top-level Where becomes empty, QueryLogs is called
// without a WHERE clause and returns all logs within the requested time window.
type QueryRequestKeyFilter interface {
	GetIgnoredQueryRequestKeys() []string
}

// QueryFieldAliasSource is an optional LogSource capability for backends whose query
// BUILDER accepts field names the backend's own field listing never reports, because
// the builder rewrites the name before the query is sent. Elasticsearch is the only
// one today: binaryClauseForField expands the canonical k8s names (namespace, pod,
// container, app and _body) across every shipper spelling, and falls back from a
// `<field>.keyword` the index does not define to its bare parent. Both work; neither
// is in `_mapping`, so validating against the mapping alone reports them unknown and
// tells the caller to remove a filter that is correct.
//
// `discovered` is the field set just resolved, so an implementation can derive aliases
// from it. Implementations return only the EXTRA names, and must be pure: this runs
// inside the empty-result diagnosis, which has already paid for one round trip and
// must not pay for another.
type QueryFieldAliasSource interface {
	GetQueryFieldAliases(discovered []string) []string
}

type TraceSource interface {
	QueryTraces(ctx *security.RequestContext, fetchTraceRequest TracesV3Request) ([]common.OpenTelemetryTrace, error)
	GetQuery(ctx *security.RequestContext, fetchTraceRequest TracesV3Request) (string, error)
	CountTraces(ctx *security.RequestContext, fetchTraceRequest TracesV3Request) (common.OpenTelemetryTraceCount, error)
	GetLabelValues(ctx *security.RequestContext, fetchTraceRequest TracesV3LabelValuesRequest) (common.OpenTelemetryTraceLabelValues, error)
	// QueryLabels enumerates the label KEYS actually present in the backend (e.g. span/
	// resource attribute names), analogous to LogSource.QueryLabels. Sources without a
	// backend label-key discovery API return an empty slice; FetchTraceLabels then falls
	// back to the derived canonical + mapping label set.
	QueryLabels(ctx *security.RequestContext, request FetchTraceLabelRequest) ([]OutputTraceLabel, error)
	QueryGroupedTraces(ctx *security.RequestContext, fetchTraceRequest TracesV3Request) ([]TraceGroupingValues, error)
	QueryGroupedTracesCount(ctx *security.RequestContext, fetchTraceRequest TracesV3Request) (common.OpenTelemetryTraceGroupCount, error)
	// QueryRootSpansByTrace backs the "By Traces" listing view: it returns one representative
	// row per trace (the root span, or the earliest span when no root is present in the
	// window). Filters apply to the chosen root span. Every TraceSource must implement it so
	// the toggle works for all providers; non-ClickHouse providers reduce their span result
	// to roots via the shared pickRootSpans helper.
	QueryRootSpansByTrace(ctx *security.RequestContext, fetchTraceRequest TracesV3Request) ([]common.OpenTelemetryTrace, error)
	// CountTracesByTrace returns the number of distinct traces matching the filters for the
	// "By Traces" view. Providers that cannot count distinct traces cheaply return Count = -1,
	// which the frontend already treats as an estimate for pagination.
	CountTracesByTrace(ctx *security.RequestContext, fetchTraceRequest TracesV3Request) (common.OpenTelemetryTraceCount, error)
	QueryTracesHeatmap(ctx *security.RequestContext, fetchHeatMapRequest TracesHeatMapRequest) ([]common.OpenTelemetryTraceHeatMap, error)
	GetLabelMapping() map[string]string
	GetSupportedOperators() []string
}

type MetricSource interface {
	FetchMetricsQuery(ctx *security.RequestContext, fetchMetricsRequest FetchMetricsRequest) (OutputMetricQuery, error)
	FetchMetricList(ctx *security.RequestContext, fetchMetricsListRequest FetchMetricsListRequest) ([]OutputMetrics, error)
	FetchMetricLabelValues(ctx *security.RequestContext, fetchMetricsLabelRequest FetchMetricsLabelValueRequest) ([]OutputMetricsLabelValues, error)
	FetchMetricsLabels(ctx *security.RequestContext, fetchMetricsRequest FetchMetricLabelsRequest) ([]OutputMetricLabels, error)
	GetSupportedOperators() []string
	GetQuery(ctx *security.RequestContext, fetchMetricsRequest FetchMetricsRequest) (string, error)
}

// MetricSeriesSource is an OPTIONAL capability a MetricSource may implement to answer
// "which metric families have series for workload W in namespace N" via a label-selector
// series lookup. It is intentionally separate from MetricSource so providers that have
// no series-match equivalent (datadog, cloudwatch, newrelic, …) are not forced to stub
// it; the orchestrator type-asserts and returns a clear "not supported" error otherwise.
// Implemented by Prometheus/VictoriaMetrics (and, in a follow-up, Elasticsearch).
type MetricSeriesSource interface {
	FetchMetricSeries(ctx *security.RequestContext, fetchMetricSeriesRequest FetchMetricSeriesRequest) (MetricSeriesResult, error)
}

// MetricAggregateWrapper is an OPTIONAL capability for sources whose GetQuery does
// not return a PromQL expression: the default wrap produces `sum(<expr>)`, which
// corrupts e.g. Elasticsearch's JSON _search body.
type MetricAggregateWrapper interface {
	WrapAggregate(expr string, aggregateOperator string) (string, error)
}

func escapePromQLString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", "")
	return s
}

// sortedKeys returns the keys of m in sorted order for deterministic output.
func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// wrapPromQLAggregator wraps a rendered PromQL expression in a non-parametric
// aggregator (sum/avg/min/max/count/stddev/stdvar/group). Empty op = pass
// through unchanged. Parametric aggregators (topk/bottomk/quantile) are
// rejected — they need a scalar parameter that the QueryItem shape doesn't
// carry today.
func wrapPromQLAggregator(expr string, op string) (string, error) {
	switch op {
	case "":
		return expr, nil
	case "sum", "avg", "min", "max", "count", "stddev", "stdvar", "group":
		return op + "(" + expr + ")", nil
	case "topk", "bottomk", "quantile":
		return "", fmt.Errorf("aggregate_operator %q requires a scalar parameter and is not yet supported", op)
	default:
		return "", fmt.Errorf("unsupported aggregate_operator %q", op)
	}
}

// promqlMatcherOp translates a wire-token operator (as advertised by
// Prometheus/Chronosphere GetSupportedOperators) into the PromQL matcher
// operator string. _in / _not_in become a regex alternation of their values
// (see promqlMatcherValue).
func promqlMatcherOp(token string) (string, error) {
	switch token {
	case "_eq":
		return "=", nil
	case "_neq":
		return "!=", nil
	case "_regex", "_in":
		return "=~", nil
	case "_not_in":
		return "!~", nil
	default:
		return "", fmt.Errorf("unsupported operator %q", token)
	}
}

// isListOperator reports whether op carries its values in LabelMatcher.Values.
func isListOperator(op string) bool {
	return op == "_in" || op == "_not_in"
}

// matcherValues returns the values of an _in / _not_in matcher: Values, or the lone
// Value of a matcher that names one. An empty result is an error for the caller: a
// list operator over nothing has no meaning a query can express.
func matcherValues(m LabelMatcher) ([]string, error) {
	if len(m.Values) > 0 {
		return m.Values, nil
	}
	if m.Value != "" {
		return []string{m.Value}, nil
	}
	return nil, fmt.Errorf("operator %q on label %q needs at least one value", m.Operator, m.Label)
}

// matcherSortKey orders matchers deterministically, including list matchers, whose
// Value is empty.
func matcherSortKey(m LabelMatcher) string {
	return m.Label + "\x00" + m.Operator + "\x00" + m.Value + "\x00" + strings.Join(m.Values, "\x00")
}

// promqlMatcherValue is the unescaped PromQL string a matcher compares against. A
// list becomes an anchored alternation of its values, each quoted for RE2, so
// `a.b` matches only itself; escapePromQLString then quotes it for the string.
func promqlMatcherValue(m LabelMatcher) (string, error) {
	if !isListOperator(m.Operator) {
		return m.Value, nil
	}
	values, err := matcherValues(m)
	if err != nil {
		return "", err
	}
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = regexp.QuoteMeta(v)
	}
	return strings.Join(quoted, "|"), nil
}

// clusterPlaceholder is the token the shared PromQL builders emit where a
// cluster-scoping label matcher belongs. It is substituted by relay-server on
// the agent path (see relay-server handlers/request.go), which is the only hop
// that knows the account's cluster label.
const clusterPlaceholder = "__CLUSTER__"

// stripClusterPlaceholder removes that token for providers reached by DIRECT
// API call rather than through the relay. Those integrations are already scoped
// to a single backend, so the correct substitution is the empty string — the
// same thing relay-server does when an account carries no cluster label.
//
// Without this the placeholder survives into the query and the backend rejects
// the whole expression as a parse error, which surfaces as an empty chart.
// Stripping leaves `{ namespace="x"}` or a bare `{}`, both of which are valid
// PromQL/MetricsQL selectors.
func stripClusterPlaceholder(expr string) string {
	return strings.ReplaceAll(expr, clusterPlaceholder, "")
}

// injectPromQLMatchers renders LabelMatchers (with operators) and the legacy
// Labels map (eq-only, used by internal callers) into the selector portion of
// a PromQL expression. Output is deterministic: matchers are sorted by
// (label, operator, value); legacy labels are appended after, sorted by name.
//
// If the expression already contains {}, the new selectors are appended
// inside. If it contains a range selector [Xm], a new {} is inserted before
// it. Otherwise selectors are appended at the end.
func injectPromQLMatchers(expr string, matchers []LabelMatcher, legacyLabels map[string]string) (string, error) {
	return injectPromQLMatchersWith(expr, matchers, legacyLabels, legacyPromQLLabelName)
}

// legacyPromQLLabelName accepts only classic Prometheus label names and writes
// them bare.
func legacyPromQLLabelName(name string) (string, error) {
	if !promqlLabelNameRe.MatchString(name) {
		return "", fmt.Errorf("invalid label name %q", name)
	}
	return name, nil
}

// injectPromQLMatchersWith is injectPromQLMatchers with the label-name rule
// supplied by the caller, for engines that accept more than classic names.
func injectPromQLMatchersWith(expr string, matchers []LabelMatcher, legacyLabels map[string]string, labelName func(string) (string, error)) (string, error) {
	if len(matchers) == 0 && len(legacyLabels) == 0 {
		return expr, nil
	}

	sorted := make([]LabelMatcher, len(matchers))
	copy(sorted, matchers)
	sort.Slice(sorted, func(i, j int) bool { return matcherSortKey(sorted[i]) < matcherSortKey(sorted[j]) })

	parts := make([]string, 0, len(sorted)+len(legacyLabels))
	for _, m := range sorted {
		name, err := labelName(m.Label)
		if err != nil {
			return "", err
		}
		op, err := promqlMatcherOp(m.Operator)
		if err != nil {
			return "", err
		}
		value, err := promqlMatcherValue(m)
		if err != nil {
			return "", err
		}
		parts = append(parts, fmt.Sprintf(`%s%s"%s"`, name, op, escapePromQLString(value)))
	}
	for _, k := range sortedKeys(legacyLabels) {
		name, err := labelName(k)
		if err != nil {
			return "", err
		}
		parts = append(parts, fmt.Sprintf(`%s="%s"`, name, escapePromQLString(legacyLabels[k])))
	}
	newSelector := strings.Join(parts, ",")

	if idx := strings.Index(expr, "{"); idx != -1 {
		closeOffset := strings.Index(expr[idx:], "}")
		if closeOffset == -1 {
			return expr + "{" + newSelector + "}", nil
		}
		closeIdx := idx + closeOffset
		existing := expr[idx+1 : closeIdx]
		if existing == "" {
			return expr[:idx+1] + newSelector + expr[closeIdx:], nil
		}
		return expr[:idx+1] + existing + "," + newSelector + expr[closeIdx:], nil
	}
	if idx := strings.Index(expr, "["); idx != -1 {
		return expr[:idx] + "{" + newSelector + "}" + expr[idx:], nil
	}
	return expr + "{" + newSelector + "}", nil
}

func getLogSource(provider, integrationSource string) (LogSource, error) {
	switch {
	case provider == "loki" && integrationSource == "agent":
		return &LokiSource{}, nil
	case provider == "loki" && integrationSource == "user":
		return &LokiSaasSource{}, nil
	case provider == "signoz" && integrationSource == "agent":
		return &SignozSource{}, nil
	case provider == "signoz" && integrationSource == "user":
		return &SignozSaasSource{}, nil
	case provider == "datadog" && integrationSource == "user":
		return &DatadogSource{}, nil
	case provider == "observe" && integrationSource == "user":
		return &ObserveSource{}, nil
	case provider == "loggly" && integrationSource == "user":
		return &LogglySource{}, nil
	case provider == "azure_app_insights" && integrationSource == "user":
		return &AzureAppInsightsSource{}, nil
	case provider == "aws_cloudwatch" && integrationSource == "user":
		return &cloudLogs{}, nil
	case provider == "ES" && integrationSource == "agent":
		return &ElasticSource{}, nil
	case provider == "ES" && integrationSource == "user":
		return &ElasticSaasSource{}, nil
	case provider == "newrelic" && integrationSource == "user":
		return &NewRelicLogSource{}, nil
	case provider == "splunk_observability_platform" && integrationSource == "user":
		return &SplunkLogSource{}, nil
	case provider == "dynatrace" && integrationSource == "user":
		return &DynatraceLogSource{}, nil
	case provider == "solarwinds" && integrationSource == "user":
		return &SolarWindsLogSource{}, nil
	case provider == "pinot" && integrationSource == "agent":
		return &PinotSource{}, nil
	case provider == "pinot" && integrationSource == "user":
		return &PinotSaasSource{}, nil
	case provider == "hive" && integrationSource == "user":
		return &HiveSaasSource{}, nil
	case provider == "openobserve" && integrationSource == "user":
		return &OpenObserveLogSource{}, nil
	case provider == "splunk_enterprise" && integrationSource == "user":
		return &SplunkEnterpriseLogSource{}, nil
	case provider == "cubeapm" && integrationSource == "user":
		return &CubeAPMLogSource{}, nil
	case provider == "otel_clickhouse" && integrationSource == "agent":
		return &OtelClickhouseLogSource{}, nil
	// Self-hosted SolarWinds Platform (Orion): Log Analyzer lines over SWIS.
	case provider == "orion" && integrationSource == "user":
		return &OrionLogSource{}, nil
	// Site24x7 AppLogs, one search per log type (site24x7_logs.go).
	case provider == "site24x7" && integrationSource == "user":
		return &Site24x7LogSource{}, nil
		// hive:agent is intentionally NOT wired here yet — the relay-mode
		// `HiveSource` is implemented but the matching `hive_query` /
		// `hive_schema` actions don't exist in nudgebee-agent yet. Returning
		// the unsupported-combination error from the default case is a clearer
		// signal at config time than routing to a source that errors on every
		// call. Re-add this case once the agent PR ships.
	default:
		return nil, fmt.Errorf(
			"unsupported log provider/source combination: provider=%s, integrationSource=%s",
			provider, integrationSource,
		)
	}
}

func getLogGroupSource(provider, integrationSource string) (LogGroupSource, error) {
	// First try to get the log source and check if it supports log grouping.
	logSource, err := getLogSource(provider, integrationSource)
	if err == nil {
		if grouper, ok := logSource.(LogGroupSource); ok {
			return grouper, nil
		}
	}

	// Fallback to dedicated log group sources (e.g. Prometheus metrics-based grouping).
	switch {
	case provider == "prometheus" && integrationSource == "agent":
		return &PrometheusLogGroupSource{}, nil
	case provider == "dynatrace" && integrationSource == "user":
		return &DynatraceLogGroupSource{}, nil
	default:
		return nil, fmt.Errorf(
			"unsupported log group provider/source combination: provider=%s, integrationSource=%s",
			provider, integrationSource,
		)
	}
}

func getLogSourceForAccount(ctx *security.RequestContext, accountId string, logProvider string, logProviderSource string) (LogSource, error) {
	if accountId == "" {
		return nil, fmt.Errorf("account_id is required")
	}

	logProvider, integrationSource, err := GetLogsMetricsTracesProvider(ctx, accountId, logProvider, "logs", logProviderSource)
	if err != nil {
		return nil, err
	}

	if logProvider == "" {
		return nil, fmt.Errorf("FetchLogs log provider (log_provider) is required")
	}

	source, err := getLogSource(logProvider, integrationSource)
	return source, err
}

func getLogGroupSourceForAccount(ctx *security.RequestContext, accountId string, logProvider string, logProviderSource string) (LogGroupSource, error) {
	if accountId == "" {
		return nil, fmt.Errorf("account_id is required")
	}

	// Try the logs provider first — each log source can implement its own grouping.
	logsProvider, logsIntegrationSource, err := GetLogsMetricsTracesProvider(ctx, accountId, logProvider, "logs", logProviderSource)
	if err != nil {
		return nil, err
	}
	if logsProvider != "" {
		source, err := getLogGroupSource(logsProvider, logsIntegrationSource)
		if err == nil {
			return source, nil
		}
		ctx.GetLogger().Debug("log provider does not support log grouping, falling back to metrics provider",
			"logs_provider", logsProvider, "error", err)
	}

	// Fallback: try the metrics provider (e.g. Prometheus-based log grouping).
	metricsProvider, metricsIntegrationSource, err := GetLogsMetricsTracesProvider(ctx, accountId, "", "metrics", "")
	if err != nil {
		return nil, err
	}
	if metricsProvider == "" {
		return nil, fmt.Errorf("no log or metrics provider configured for log grouping")
	}

	source, err := getLogGroupSource(metricsProvider, metricsIntegrationSource)
	return source, err
}

// getTraceSource maps a provider to its trace reader. Adding a provider here means adding
// it to traceProviders (trace_source_filter_test.go) and declaring its trace_source
// behaviour in allProviderCaps; TestEveryTraceProviderDeclaresTraceSource enforces both.
func getTraceSource(provider, integrationSource string) (TraceSource, error) {
	if integrationSource == "" {
		integrationSource = "agent"
	}
	switch {
	case provider == "datadog" && integrationSource == "user":
		return &DatadogTraceSource{}, nil
	case provider == "azure_app_insights" && integrationSource == "user":
		return &AzureAppInsightsTraceSource{}, nil
	case provider == "chronosphere" && integrationSource == "user":
		return &ChronosphereTraceSaasSource{}, nil
	case provider == "chronosphere" && integrationSource == "agent":
		return &ChronosphereTraceSource{}, nil
	case provider == "otel_clickhouse" && integrationSource == "agent":
		return &OtelClickhouseTraceSource{}, nil
	case provider == "jaeger" && integrationSource == "agent":
		return &JaegerTraceSource{}, nil
	case provider == "jaeger" && integrationSource == "user":
		return &JaegerSaasTraceSource{}, nil
	case provider == "newrelic" && integrationSource == "user":
		return &NewRelicTraceSource{}, nil
	case provider == "splunk_observability_platform" && integrationSource == "user":
		return &SplunkTraceSource{}, nil
	case provider == "splunk_enterprise" && integrationSource == "user":
		return &SplunkEnterpriseTraceSource{}, nil
	case provider == "grafana_tempo" && integrationSource == "user":
		return &GrafanaTempoTraceSource{}, nil
	case provider == "cubeapm" && integrationSource == "user":
		return &CubeAPMTraceSource{}, nil
	case provider == "ES" && integrationSource == "user":
		return &ElasticSaasTraceSource{}, nil
	case provider == "dynatrace" && integrationSource == "user":
		return &DynatraceTraceSource{}, nil
	case provider == "solarwinds" && integrationSource == "user":
		return &SolarWindsTraceSource{}, nil
	case provider == "gcp":
		// GCP cloud accounts have no agent/integration row; the provider is synthesized
		// by the resolver, so match on provider alone regardless of source.
		return &GcpTraceSource{}, nil
	case provider == "openobserve" && integrationSource == "user":
		return &OpenObserveTraceSource{}, nil
	default:
		return nil, fmt.Errorf(
			"unsupported traces provider/source combination: provider=%s, integrationSource=%s",
			provider, integrationSource,
		)
	}
}

// resolveTraceSource resolves the trace source for an account and, for ES, picks
// among the three ES readers by the layout the integration declares (see
// ESTraceSchema). Non-ES providers keep the source returned by getTraceSource.
//
// It no longer takes the per-request Traces-tab index override: that picker selects
// which index to read, not what shape that index is in. Dispatching on the declared
// schema rather than on the index name is what lets the four callers with no index to
// inspect — getProviderCapabilities, getTraceSourceForAccount, FetchTraceLabels and
// GetTraceLabelMapping — resolve the right reader at all. Each still passes its
// override on to the reader, which uses it to pick the index via esTraceIndexFor.
func resolveTraceSource(ctx *security.RequestContext, accountId, provider, integrationSource string) (TraceSource, error) {
	src, err := getTraceSource(provider, integrationSource)
	if err != nil {
		return nil, err
	}
	if provider == "ES" {
		return esTraceSourceFor(resolveESTraceSchema(ctx, accountId)), nil
	}
	return src, nil
}

func getMetricsSource(provider, integrationSource string) (MetricSource, error) {
	switch {
	case provider == "datadog" && integrationSource == "user":
		return &DatadogMetricSource{}, nil
	case provider == "prometheus" && integrationSource == "agent":
		return &PrometheusMetricSource{}, nil
	case provider == "prometheus" && integrationSource == "user":
		return &PrometheusSaasMetricSource{}, nil
	case provider == "chronosphere" && integrationSource == "user":
		return &ChronosphereMetricSaasSource{}, nil
	case provider == "chronosphere" && integrationSource == "agent":
		return &ChronosphereMetricSource{}, nil
	case provider == "aws_cloudwatch" && integrationSource == "user":
		return &cloudMetrics{}, nil
	case provider == "azure_app_insights" && integrationSource == "user":
		return &AzureAppInsightsMetricSource{}, nil
	case provider == "newrelic" && integrationSource == "user":
		return &NewRelicMetricSource{}, nil
	case provider == "splunk_observability_platform" && integrationSource == "user":
		return &SplunkMetricSource{}, nil
	case provider == "splunk_enterprise" && integrationSource == "user":
		return &SplunkEnterpriseMetricSource{}, nil
	case provider == "cubeapm" && integrationSource == "user":
		return &CubeAPMMetricSource{}, nil
	case provider == "ES" && integrationSource == "user":
		return &ElasticSaasMetricSource{}, nil
	case provider == "dynatrace" && integrationSource == "user":
		return &DynatraceMetricSource{}, nil
	case provider == "solarwinds" && integrationSource == "user":
		return &SolarWindsMetricSource{}, nil
	// Self-hosted SolarWinds Platform (Orion). A different product from
	// "solarwinds" above, which is the SaaS one: this speaks SWQL over SWIS.
	case provider == "orion" && integrationSource == "user":
		return &OrionMetricSource{}, nil
	case provider == "openobserve" && integrationSource == "user":
		return &OpenObserveMetricSource{}, nil
	case provider == "signoz" && integrationSource == "user":
		return &SignozMetricSource{}, nil
	case provider == "sciencelogic" && integrationSource == "user":
		return &SL1MetricSource{}, nil
	// Site24x7: server monitors' named series (site24x7_metrics.go).
	case provider == "site24x7" && integrationSource == "user":
		return &Site24x7MetricSource{}, nil
	default:
		return nil, fmt.Errorf(
			"unsupported metric provider/source combination: provider=%s, integrationSource=%s",
			provider, integrationSource,
		)
	}
}

// explicitDefaultOnly lists, per telemetry kind, providers that serve it only when
// their integration is marked as the account's default for it. SigNoz was
// connected for logs alone until it could serve metrics, so a SigNoz row says
// nothing about where an account's metrics live: picking it by elimination would
// move charts and new alert rules onto it for every account whose own Prometheus
// is down or absent.
//
// ScienceLogic SL1 is linked to every customer account of a service provider that
// opts in, and answers only sl1{…} selectors: picked by elimination it would move
// an account's pages onto a source that cannot run their queries.
//
// Site24x7 is linked to every account its webhook routes alerts to, and answers
// server monitors only.
var explicitDefaultOnly = map[string]map[string]bool{
	"metrics": {"signoz": true, "sciencelogic": true, "site24x7": true},
	// Site24x7 AppLogs serve an account only where marked its default log provider:
	// the connection is linked to every account its webhook routes to.
	"logs": {"site24x7": true},
}

// servesOnlyAsExplicitDefault reports whether provider must be the marked default
// to serve providerType.
func servesOnlyAsExplicitDefault(provider, providerType string) bool {
	return explicitDefaultOnly[providerType][provider]
}

// isSupportedTelemetryProvider checks if a provider and source pair is valid for the given telemetry kind.
func isSupportedTelemetryProvider(provider, source, providerType string) bool {
	switch providerType {
	case "metrics":
		_, err := getMetricsSource(provider, source)
		return err == nil
	case "logs":
		_, err := getLogSource(provider, source)
		return err == nil
	case "traces":
		_, err := getTraceSource(provider, source)
		return err == nil
	default:
		return false
	}
}

// ErrNoTenantContext is returned when a provider lookup is attempted with a
// request context that carries no security context. Background callers build
// theirs with security.NewRequestContextForTenantAdmin, which leaves the
// security context nil when the tenant lookup fails; the integration queries
// behind the resolver read the tenant from it. Every provider entry point
// (FetchMetricsQuery, FetchMetricUtilisation, GetLogsMetricsTracesProvider and
// the sources behind them) funnels through getLogsMetricsTracesProviderWithIntegration,
// so refusing there turns what would be a nil dereference — inside an
// evidence goroutine, with nothing to recover it — into a soft, loggable error.
var ErrNoTenantContext = errors.New("observability: request context carries no tenant; provider cannot be resolved")

func getMetricsSourceForAccount(ctx *security.RequestContext, accountId string, metricsProvider string, metricsProviderSource string) (MetricSource, error) {
	if accountId == "" {
		return nil, fmt.Errorf("account_id is required")
	}

	metricsProvider, integrationSource, err := GetLogsMetricsTracesProvider(ctx, accountId, metricsProvider, "metrics", metricsProviderSource)
	if err != nil {
		return nil, err
	}

	if metricsProvider == "" {
		return nil, fmt.Errorf("observability: metrics provider (metrics_provider) is required")
	}

	if integrationSource == "" {
		return nil, fmt.Errorf("observability: source provider (integration source) is required")
	}

	source, err := getMetricsSource(metricsProvider, integrationSource)
	return source, err
}

func GetLogsMetricsTracesProvider(ctx *security.RequestContext, accountId, logProviderFromRequest, providerType string, logSourceFromRequest string) (string, string, error) {
	provider, source, _, err := getLogsMetricsTracesProviderWithIntegration(ctx, accountId, logProviderFromRequest, providerType, logSourceFromRequest)
	return provider, source, err
}

// scopeToAccountTenant returns ctx re-scoped to the tenant that owns accountId,
// or ctx unchanged when it already carries a tenant.
//
// Service-to-service callers authenticate with an action token and a role-only
// session, so api-server builds them a super-admin context with no tenant —
// cost-server's Prometheus shim is the one in production. Almost every read
// behind a metrics request is tenant-scoped: provider resolution filters
// integrations on i.tenant_id (Postgres rejects the empty string as a uuid),
// and the user sources then read their connection config through
// ListIntegrationConfigs, which refuses an empty tenant outright. Resolving
// once here, rather than at each of those reads, is what makes the whole
// request work; a metrics request names exactly one account, so there is no
// cross-tenant scope to preserve.
//
// An account whose tenant cannot be read logs and returns ctx unchanged. That
// request then fails exactly as it does today, one layer lower down — which is
// the point: this widens what works, and must not narrow it. Refusing here
// instead would turn every caller whose account is not a cloud account into a
// new failure for the sake of a better error message.
func scopeToAccountTenant(ctx *security.RequestContext, accountId string) *security.RequestContext {
	if ctx == nil || ctx.GetSecurityContext() == nil || accountId == "" {
		return ctx
	}
	if ctx.GetSecurityContext().GetTenantId() != "" {
		return ctx
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("observability: cannot reach the database to resolve an account's tenant",
			"account_id", accountId, "error", err)
		return ctx
	}
	var tenantId string
	if err := dbms.Db.Get(&tenantId, `SELECT tenant::varchar FROM cloud_accounts WHERE id::varchar = $1`, accountId); err != nil {
		ctx.GetLogger().Error("observability: cannot resolve the tenant of an account",
			"account_id", accountId, "error", err)
		return ctx
	}
	securityContext := security.NewSecurityContextForTenantAdmin(tenantId)
	if securityContext == nil {
		ctx.GetLogger().Error("observability: cannot build a tenant context for an account",
			"account_id", accountId, "tenant_id", tenantId)
		return ctx
	}
	return security.NewRequestContext(ctx.GetContext(), securityContext, ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter())
}

// getLogsMetricsTracesProviderWithIntegration resolves the provider/source
// pair for an account and also returns the integration DTO that produced the
// match (when one exists), so callers that need additional config from the
// same integration can avoid a second lookup.
// logAgentLookupFailure logs a failed agent lookup at WARN when the account simply
// has no live agent (expected during capability discovery) and at ERROR otherwise.
func logAgentLookupFailure(logger *slog.Logger, accountId string, err error) {
	level := slog.LevelError
	if errors.Is(err, account.ErrAgentNotConnected) {
		level = slog.LevelWarn
	}
	logger.Log(context.Background(), level, fmt.Sprintf("unable to get agent details, for account %s", accountId), "error", err)
}

// noTraceStoreOnSelfHostedVM reports whether agentErr only means that a self-hosted
// VM account has no trace integration: such accounts have no agent, so the lookup
// that finds an agent's own provider fails with ErrAgentNotConnected. Restricted to
// traces and to self-hosted accounts; for a Kubernetes cluster that error is a real
// outage and is still returned.
func noTraceStoreOnSelfHostedVM(ctx *security.RequestContext, accountId, providerType string, agentErr error) bool {
	if providerType != "traces" || !errors.Is(agentErr, account.ErrAgentNotConnected) {
		return false
	}
	cp, err := cloud.GetCloudAccountProvider(accountId, ctx.GetSecurityContext().GetTenantId())
	return err == nil && isSelfHostedProvider(cp)
}

func isSelfHostedProvider(cloudProvider string) bool {
	return strings.EqualFold(cloudProvider, account.AccountProviderSelfHosted)
}

// isAgentOwnProvider tells the agent's own logs / metrics / traces provider, which
// the collector registers under the provider's name, from a datasource the relay
// registers with the same "agent" source under the datasource's own name. Only the
// former follows the agent's health flags.
func isAgentOwnProvider(dto *core.IntegrationDto) bool {
	return dto.Source == "agent" && dto.Name == dto.Type
}

// foragerRegisteredDatasource is core.IsForagerRegisteredDatasource, indirected so a
// test needs no database behind it.
var foragerRegisteredDatasource = core.IsForagerRegisteredDatasource

// servingSource is the source a provider row is served from. The relay files a datasource
// the account's forager registered under source=agent, but it is not the Kubernetes agent's
// provider: it is reached through the forager like a hand-added connection, so the same
// source that serves a user row serves it. Only Prometheus and Loki have a source that can
// connect that way, so no other provider type is retargeted. Every other row keeps its
// stored source.
func servingSource(dto *core.IntegrationDto) (string, error) {
	if dto.Source != "agent" || (dto.Type != "prometheus" && dto.Type != "loki") {
		return dto.Source, nil
	}
	registered, err := foragerRegisteredDatasource(*dto)
	if err != nil {
		return "", err
	}
	if registered {
		return "user", nil
	}
	return dto.Source, nil
}

// clickHouseLogsFlag is the agent's ClickHouse logs check: ClickHouse answers and
// the logs table is present. It does not say logs are arriving.
const clickHouseLogsFlag = "clickhouseLogsConnection"

// clickHouseLogsCollectedFlag says the cluster ships its container logs into the
// agent's ClickHouse: the agent chart's logs collection is on. Without it the logs
// table holds at most OTLP logs from instrumented apps, so ClickHouse is not
// offered, or used, as the cluster's logs provider.
const clickHouseLogsCollectedFlag = "clickhouseLogsCollected"

// clickHouseLogsCollected reports clickHouseLogsCollectedFlag for the account; a var
// so tests can answer without an agent row.
var clickHouseLogsCollected = func(ctx *security.RequestContext, accountId string) (bool, error) {
	return core.AgentStatusFlagOn(ctx, accountId, clickHouseLogsCollectedFlag)
}

// errClickHouseLogsNotCollected answers a caller that names the agent's ClickHouse as
// the logs provider on a cluster that does not collect its logs there.
var errClickHouseLogsNotCollected = errors.New("observability: this cluster does not collect its container logs into the agent's ClickHouse (otel_clickhouse); turn on logs collection in the agent chart, or read logs from another provider")

// BuiltInProviderDownError says the account's default for a signal is the agent's own
// provider and it cannot serve right now. It carries the provider so the status view
// can still name the source the user picked, not one it would fall back to.
type BuiltInProviderDownError struct {
	ProviderType string
	Provider     string
}

func (e *BuiltInProviderDownError) Error() string {
	return fmt.Sprintf("observability: the built-in %s provider (%s) is configured on this cluster but is not reachable right now", e.ProviderType, e.Provider)
}

// integrationKey identifies an integration by type and name, the way the relay's
// auto-registration does (it upserts on source, type, name).
func integrationKey(dto *core.IntegrationDto) string {
	return strings.ToLower(dto.Type) + "|" + strings.ToLower(dto.Name)
}

// userIntegrationKeys collects the type+name of every user-sourced integration.
func userIntegrationKeys(all []core.IntegrationDto) map[string]bool {
	keys := map[string]bool{}
	for i := range all {
		if all[i].Source == "user" {
			keys[integrationKey(&all[i])] = true
		}
	}
	return keys
}

// isForagerEcho reports whether an agent-sourced row is a forager reporting a
// user-sourced integration back. A forager lists every datasource it holds in its
// inventory, including one pushed from a vm_agent integration, and the relay
// registers each as an agent-sourced integration named after the datasource. The row
// is therefore the same log store as the user one, not a second provider, and counting
// it turns "one provider, use it" into the choose-a-default error.
func isForagerEcho(dto *core.IntegrationDto, userKeys map[string]bool) bool {
	return dto.Source == "agent" && userKeys[integrationKey(dto)]
}

// builtInHealthFlags lists the flags in an agent's connection_status that say its
// own provider for a signal is up. Chronosphere serves traces from the metrics
// backend and older agents report its traces as off, so either flag counts there.
func builtInHealthFlags(providerType, provider string) []string {
	switch providerType {
	case "logs":
		if provider == "otel_clickhouse" {
			return []string{clickHouseLogsFlag}
		}
		return []string{"logsConnection"}
	case "metrics":
		return []string{"prometheusConnection"}
	case "traces":
		if provider == "chronosphere" {
			return []string{"tracesEnabled", "prometheusConnection"}
		}
		return []string{"tracesEnabled"}
	}
	return nil
}

// normalizeProviderName maps a caller-supplied provider name onto the spelling the
// source switches and the integrations table use, so "Prometheus", "PROMETHEUS " and
// "prometheus" all resolve the same provider. Every provider name is lower-case except
// "ES", the stored type of the Elasticsearch integration. Whitespace-only becomes "",
// which means "use the account's default", the same as leaving the field empty.
func normalizeProviderName(provider string) string {
	provider = strings.TrimSpace(provider)
	if strings.EqualFold(provider, "ES") {
		return "ES"
	}
	return strings.ToLower(provider)
}

// normalizeProviderSource does the same for the integration source ("agent" / "user").
func normalizeProviderSource(source string) string {
	return strings.ToLower(strings.TrimSpace(source))
}

func getLogsMetricsTracesProviderWithIntegration(ctx *security.RequestContext, accountId, logProviderFromRequest, providerType string, logSourceFromRequest string) (string, string, *core.IntegrationDto, error) {
	if ctx == nil || ctx.GetSecurityContext() == nil {
		return "", "", nil, ErrNoTenantContext
	}
	// Provider and source often arrive as typed free text (automation task fields,
	// LLM tool calls), so match them regardless of letter case and surrounding spaces.
	defaultProvider := normalizeProviderName(logProviderFromRequest)
	defaultSource := normalizeProviderSource(logSourceFromRequest)
	var matchedIntegration *core.IntegrationDto
	valueProvider := ""
	switch providerType {
	case "logs":
		valueProvider = "default_log_provider"
	case "metrics":
		valueProvider = "default_metrics_provider"
	case "traces":
		valueProvider = "default_traces_provider"
	default:
		return "", "", nil, fmt.Errorf("unknown providerType: %q", providerType)
	}

	if defaultProvider == "" {
		integrationDto, err := core.GetIntegrationByConfigNameValues(ctx, accountId, valueProvider, "true")
		if err != nil {
			return "", "", nil, err
		}

		// The agent's own provider is one row shared by every cluster in the tenant.
		// A cluster keeps its link to it through outages, so the link says the
		// provider is configured here, not that it works. It is used only while this
		// account's own agent reports it up, and that holds wherever it would be
		// picked: as the account's default, or as the agent's provider below.
		// builtInDown remembers a provider that is configured here but down.
		builtInDown := ""
		builtInUsable := func(provider string) (bool, error) {
			configured, usable, sErr := core.AgentIntegrationState(ctx, accountId, provider, builtInHealthFlags(providerType, provider)...)
			if sErr != nil {
				ctx.GetLogger().Error("getLogsMetricsTracesProviderWithIntegration: failed to read the agent integration's state",
					"account_id", accountId, "provider", provider, "error", sErr)
				return false, sErr
			}
			if configured && !usable {
				builtInDown = provider
			}
			return usable, nil
		}

		// A ClickHouse logs pick counts only while the cluster collects its logs there.
		// Where collection is off, or was turned off after the pick, the pick is
		// passed over like no default, so logs come from where they did before.
		isClickHouseLogsPick := integrationDto != nil && providerType == "logs" &&
			integrationDto.Type == "otel_clickhouse" && isAgentOwnProvider(integrationDto)
		if isClickHouseLogsPick {
			collected, cErr := clickHouseLogsCollected(ctx, accountId)
			if cErr != nil {
				return "", "", nil, cErr
			}
			if !collected {
				integrationDto = nil
			}
		}

		if integrationDto != nil && isAgentOwnProvider(integrationDto) {
			usable, uErr := builtInUsable(integrationDto.Type)
			if uErr != nil {
				return "", "", nil, uErr
			}
			if !usable {
				// The agent never makes ClickHouse the logs default, so this one is the
				// user's pick, on a cluster that collects its logs there. Reading Loki or
				// another provider in its place would hide that the pick is broken: say
				// so instead.
				if isClickHouseLogsPick && builtInDown != "" {
					return "", "", nil, &BuiltInProviderDownError{ProviderType: "logs", Provider: "otel_clickhouse"}
				}
				integrationDto = nil
			}
		}

		if integrationDto != nil {
			source, sErr := servingSource(integrationDto)
			if sErr != nil {
				return "", "", nil, sErr
			}
			defaultProvider = integrationDto.Type
			defaultSource = source
			matchedIntegration = integrationDto
		} else {
			// 1. Try resolving to the agent's own provider.
			agentDetails, err := account.GetAgentConnectionDetails(accountId)
			if err == nil {
				candidateProvider := ""
				switch {
				case providerType == "logs" && agentDetails.Features.LogsConnectionProvider != nil:
					candidateProvider = *agentDetails.Features.LogsConnectionProvider
				case providerType == "traces" && agentDetails.Features.TraceProvider != nil:
					if agentDetails.Features.PrometheusUrl != nil && strings.Contains(*agentDetails.Features.PrometheusUrl, "chronosphere") {
						candidateProvider = "chronosphere"
					} else {
						candidateProvider = *agentDetails.Features.TraceProvider
					}
				case providerType == "metrics" && agentDetails.Features.PrometheusUrl != nil:
					if strings.Contains(*agentDetails.Features.PrometheusUrl, "chronosphere") {
						candidateProvider = "chronosphere"
					} else {
						candidateProvider = "prometheus"
					}
				}

				// Already found down as the account's default: no need to ask again.
				if candidateProvider != "" && candidateProvider != builtInDown {
					usable, uErr := builtInUsable(candidateProvider)
					if uErr != nil {
						return "", "", nil, uErr
					}
					if usable {
						defaultProvider = candidateProvider
						defaultSource = "agent"
					}
				}
			}

			// 2. Only if the agent's own provider was not resolved: check the other
			// integrations. The agent's own rows were decided above, and counting
			// one that is down here would turn "exactly one other provider, use it"
			// into the choose-a-default error.
			if defaultProvider == "" {
				var candidates []*core.IntegrationDto
				if activeIntegrations, aErr := core.ListActiveIntegrationsForAccount(ctx, accountId); aErr == nil {
					userNamed := userIntegrationKeys(activeIntegrations)
					for i := range activeIntegrations {
						dto := &activeIntegrations[i]
						if isAgentOwnProvider(dto) || isForagerEcho(dto, userNamed) {
							continue
						}
						if isSupportedTelemetryProvider(dto.Type, dto.Source, providerType) &&
							!servesOnlyAsExplicitDefault(dto.Type, providerType) {
							candidates = append(candidates, dto)
						}
					}
				}

				switch len(candidates) {
				case 1:
					source, sErr := servingSource(candidates[0])
					if sErr != nil {
						return "", "", nil, sErr
					}
					defaultProvider = candidates[0].Type
					defaultSource = source
					matchedIntegration = candidates[0]
				case 0:
					// GCP cloud accounts have no agent; their traces come from Cloud Trace.
					if providerType == "traces" {
						if cp, cErr := cloud.GetCloudAccountProvider(accountId, ctx.GetSecurityContext().GetTenantId()); cErr == nil && strings.EqualFold(cp, "gcp") {
							return "gcp", "user", nil, nil
						}
					}
					if err != nil {
						// A self-hosted VM account has no agent by design, so "no agent"
						// there means "no trace store connected", not a broken cluster.
						// Answer with no provider and let the caller say so.
						if noTraceStoreOnSelfHostedVM(ctx, accountId, providerType, err) {
							return "", "", nil, nil
						}
						logAgentLookupFailure(ctx.GetLogger(), accountId, err)
						return "", "", nil, err
					}
					// Nothing else serves this signal. Say that the agent's own provider
					// exists but is down, rather than leaving the caller to report that
					// no provider is configured.
					if builtInDown != "" {
						return "", "", nil, fmt.Errorf("observability: the built-in %s provider (%s) is configured on this cluster but is not reachable right now", providerType, builtInDown)
					}
				default:
					// Multiple enabled integrations without default -> prompt the user to choose.
					var names []string
					for _, c := range candidates {
						if c.Name != "" {
							names = append(names, c.Name)
						} else {
							names = append(names, c.Type)
						}
					}
					sort.Strings(names)
					// The agent's own provider is this cluster's source and only it is
					// down. Lead with that: "choose a default" alone sends the reader to
					// make one of the others the default, which do not monitor the cluster.
					if builtInDown != "" {
						return "", "", nil, fmt.Errorf("observability: the built-in %s provider (%s) is configured on this cluster but is not reachable right now; the other %s providers (%s) are not used because none is marked as default", providerType, builtInDown, providerType, strings.Join(names, ", "))
					}
					paramName := providerType
					switch providerType {
					case "logs":
						paramName = "log"
					case "traces":
						paramName = "trace"
					}
					return "", "", nil, fmt.Errorf("observability: multiple %s providers are configured (%s), but none is marked as default; please specify %s_provider or choose a default in Settings", providerType, strings.Join(names, ", "), paramName)
				}
			}
		}
	} else if defaultSource == "" {
		// The caller named a provider but no source. Prefer the integration the
		// account actually selected for this telemetry kind — an account can hold
		// both the agent's own row and a hand-added connection of the same type.
		integrationDto, err := core.GetIntegrationByTypePreferringDefault(ctx, accountId, defaultProvider, valueProvider)
		if err != nil {
			ctx.GetLogger().Error("failed to look up source for provider", "provider", defaultProvider, "error", err)
			return "", "", nil, err
		}

		if integrationDto != nil {
			source, sErr := servingSource(integrationDto)
			if sErr != nil {
				return "", "", nil, sErr
			}
			defaultSource = source
			matchedIntegration = integrationDto
		} else {
			defaultSource = "agent"
		}
	}
	// GCP cloud accounts register a type=GCP agent row (the cloud-collector
	// connection), so GetAgentConnectionDetails succeeds but carries no trace
	// provider — the err-path synthesis above is never reached. Fall back to the
	// Cloud Trace source for any GCP cloud account still left without a traces
	// provider, so the account's Traces tab resolves instead of returning empty.
	if providerType == "traces" && defaultProvider == "" {
		if cp, cErr := cloud.GetCloudAccountProvider(accountId, ctx.GetSecurityContext().GetTenantId()); cErr == nil && strings.EqualFold(cp, "gcp") {
			return "gcp", "user", nil, nil
		}
	}
	// A caller naming the agent's ClickHouse for logs (the default path checked this
	// already) gets an answer only where the cluster collects its logs there; an empty
	// table would read as "no errors".
	if logProviderFromRequest != "" && providerType == "logs" && defaultProvider == "otel_clickhouse" && defaultSource == "agent" {
		collected, cErr := clickHouseLogsCollected(ctx, accountId)
		if cErr != nil {
			return "", "", nil, cErr
		}
		if !collected {
			return "", "", nil, errClickHouseLogsNotCollected
		}
	}
	return defaultProvider, defaultSource, matchedIntegration, nil
}

// PartialLogSource is a LogSource that can say its answer stopped short: it returns the lines
// it found plus partial=true when it ran out of time before reading the whole window and
// before reaching the limit (FetchLogsResult.Partial).
type PartialLogSource interface {
	QueryLogsPartial(ctx *security.RequestContext, req FetchLogRequest) ([]OutputLog, bool, error)
}

// AuthoritativeEmptyLogSource is a LogSource that holds every workload's logs for the
// account (its collector ships every pod's output), so an empty result that matched
// nothing is the answer. A source without it makes no such claim.
type AuthoritativeEmptyLogSource interface {
	EmptyResultIsAuthoritative() bool
}

// setEmptyResultFields fills EmptyReason and EmptyIsAuthoritative on an empty
// lines-mode result: reason is the diagnosis' finding, or "" when none ran.
func setEmptyResultFields(result *FetchLogsResult, source LogSource, reason string) {
	if result.Mode != LogResultModeLines || len(result.Logs) > 0 || result.Partial {
		return
	}
	result.EmptyReason = reason
	if a, ok := source.(AuthoritativeEmptyLogSource); ok {
		result.EmptyIsAuthoritative = a.EmptyResultIsAuthoritative()
	}
}

func FetchLogs(ctx *security.RequestContext, fetchLogRequest FetchLogRequest) (_ FetchLogsResult, retErr error) {
	defer func() {
		retErr = providerCallError(ctx, "logs", fetchLogRequest.AccountId, fetchLogRequest.LogProvider, fetchLogRequest.LogProviderSource, retErr)
	}()
	source, err := getLogSourceForAccount(ctx, fetchLogRequest.AccountId, fetchLogRequest.LogProvider, fetchLogRequest.LogProviderSource)
	if err != nil {
		return FetchLogsResult{}, err
	}
	defer func() { logResponseTooLarge(ctx, "logs", fetchLogRequest.AccountId, source, retErr) }()

	// Count mode takes the request as the caller sent it: it must see, and refuse, a
	// query field the SigNoz rewrite below would otherwise fold into the filter.
	if fetchLogRequest.QueryRequest.Count != nil {
		return fetchLogCount(ctx, source, fetchLogRequest)
	}

	// SigNoz is the one provider whose GetQuery has nothing to preview, so the
	// log-query generator falls back to handing the UI its canonical JSON
	// (llm/llm-server/agents/agent_log_query.go:158) and it arrives here in
	// Query, which the SigNoz source forwards to the backend as filter items.
	// Move it into QueryRequest instead — before the label expansion and mapping
	// below, which only act on QueryRequest.Where, so the generator's canonical
	// names reach the backend resolved.
	//
	// Gated on the resolved provider rather than fetchLogRequest.LogProvider,
	// which the UI leaves empty whenever the account default is in use. Widening
	// this to another provider needs a guard for query shapes that are also JSON
	// objects (an ES `dsl` body is one).
	if source.ProviderRef().Provider == "signoz" {
		if err := shiftCanonicalQueryToWhere(&fetchLogRequest); err != nil {
			return FetchLogsResult{}, err
		}
	}

	filteringMap, expandedKeys, err := prepareLogRequestWhere(ctx, source, &fetchLogRequest)
	if err != nil {
		return FetchLogsResult{}, err
	}

	// Snapshot the label names AND equality values the caller referenced BEFORE the query
	// runs, so a time range or other filter the backend injects during execution is not
	// mistaken for a user-supplied label/value during validation below.
	var referencedLabels map[string]struct{}
	var referencedValues map[string][]whereFieldValue
	if fetchLogRequest.ValidateRequest {
		referencedLabels, referencedValues = snapshotReferencedWhere(source, fetchLogRequest.QueryRequest.Where, expandedKeys)
	}

	var logs []OutputLog
	var details LogQueryDetails
	partial := false
	if ps, ok := source.(PartialLogSource); ok {
		logs, partial, err = ps.QueryLogsPartial(ctx, fetchLogRequest)
	} else if ds, ok := source.(DetailedLogSource); ok {
		logs, details, err = ds.QueryLogsDetailed(ctx, fetchLogRequest)
	} else {
		logs, err = source.QueryLogs(ctx, fetchLogRequest)
	}

	// Resolve the query that was actually used so callers (UI, LLM, runbooks) can show
	// it — including on the empty-result diagnosis early-returns below, not just the
	// success path. fetchLogRequest.Query holds the raw query or the GetQuery result set
	// above. Providers that consume the where-clause natively emit no query string, so
	// fall back to the canonical where JSON.
	usedQuery := fetchLogRequest.Query
	if usedQuery == "" && hasWhereData(fetchLogRequest.QueryRequest.Where) {
		if b, mErr := json.Marshal(fetchLogRequest.QueryRequest.Where); mErr == nil {
			usedQuery = string(b)
		}
	}

	provider := resolveResultLogProvider(ctx, fetchLogRequest.AccountId, fetchLogRequest.LogProvider, fetchLogRequest.LogProviderSource)

	// A hand-written query that asked for counts and no lines (size 0 with aggregations)
	// holds counts, whatever request mode carried it.
	mode := LogResultModeLines
	if details.NoLines && details.HasCounts {
		mode = LogResultModeCount
	}

	// A query that matched nothing — or that failed with a backend error — is frequently
	// caused by a mistyped label NAME or VALUE; see diagnoseEmptyLogQuery. When the caller
	// opts in via ValidateRequest, a hit returns a 200 with empty Logs and the actionable
	// message in Suggestion rather than an error: the diagnosis successfully determined
	// what to fix, it didn't fail.
	countsOnly := countsQueryMatched(details)
	emptyReason := ""
	if fetchLogRequest.ValidateRequest && (err != nil || (len(logs) == 0 && !countsOnly)) {
		suggestion, reason := diagnoseEmptyLogQuery(ctx, source, fetchLogRequest, referencedLabels, referencedValues, filteringMap, err, len(logs) == 0)
		if suggestion != "" {
			result := FetchLogsResult{Mode: mode, Logs: []OutputLog{}, Query: usedQuery, Provider: provider, Suggestion: suggestion}
			setEmptyResultFields(&result, source, reason)
			return result, nil
		}
		// An expanded workload filter (app = redis across every kind) is never value
		// checked, and a read paged past the last match is not "nothing matched": in
		// either case the target is not confirmed.
		if len(expandedKeys) > 0 || fetchLogRequest.Offset > 0 {
			reason = ""
		}
		emptyReason = reason
	}
	if err != nil {
		// Carry the executed query and resolved provider even on failure: the
		// caller records a FAILED history row from them, and the client has no
		// other way to learn what actually ran (Builder mode sends a where
		// clause and no query string). Logs stays nil, so callers that inspect
		// the result after a non-nil error are unaffected.
		return FetchLogsResult{Query: usedQuery, Provider: provider}, err
	}
	normalizeOutputLogLabels(logs, filteringMap)

	result := FetchLogsResult{Mode: mode, Logs: logs, Query: usedQuery, Provider: provider, Partial: partial}
	applyLogQueryDetails(&result, details, fetchLogRequest.Limit, fetchLogRequest.Offset, partial, fetchLogRequest.IncludeRaw)
	setEmptyResultFields(&result, source, emptyReason)
	return result, nil
}

// prepareLogRequestWhere moves a request's where clause from canonical names into the
// source's provider space and builds the native query from it, the same way for every
// caller that queries a LogSource (FetchLogs and its count mode). It returns the merged
// canonical→provider label mapping and the keys label expansion produced, which the
// empty-result diagnosis needs.
func prepareLogRequestWhere(ctx *security.RequestContext, source LogSource, req *FetchLogRequest) (map[string]string, map[string]bool, error) {
	filteringMap := getMergedLabelMapping(ctx, req.AccountId, source)
	req.SortFields = convertOrderByWithMapping(req.SortFields, filteringMap)
	var expandedKeys map[string]bool
	req.QueryRequest.Where, expandedKeys = expandCanonicalLabelKeys(req.QueryRequest.Where, source, filteringMap)
	req.QueryRequest.Where = convertWhereClauseWithMApping(req.QueryRequest.Where, filteringMap)
	req.QueryRequest.Where = expandListOperators(req.QueryRequest.Where, source)

	// Let the integration strip keys it does not support from the where clause.
	// If the integration does not implement QueryRequestKeyFilter, nothing is removed.
	if filter, ok := source.(QueryRequestKeyFilter); ok {
		if ignoredKeys := filter.GetIgnoredQueryRequestKeys(); len(ignoredKeys) > 0 {
			req.QueryRequest.Where = removeKeysFromWhereClause(req.QueryRequest.Where, ignoredKeys)
		}
	}

	// Reconcile the clause with the labels' data types: reject an operator the type
	// cannot support (e.g. a regex on an INT column, which Pinot answers with a raw
	// backend error), and render each value as the column's native type — the UI sends
	// chip values as strings, so a numeric column would otherwise be compared against a
	// quoted string. Runs here because field
	// names are now in provider space — the space QueryLabels reports types in — and
	// because keys the integration strips above should not be validated. Placed before
	// GetQuery so the unsupported query is never built. The builder already hides these
	// operators per label; this guards the callers that bypass it (code mode, saved
	// URLs, the LLM agent, direct API). Fails open when the type cannot be established.
	if err := applyLabelDataTypes(ctx, source, req); err != nil {
		return nil, nil, err
	}

	// Always-apply per-account default filters (e.g. a central Pinot scoped to
	// cluster_id) configured on the log integration. AND them into the where clause
	// here — after label-mapping and key-strip — so the operator-entered
	// provider-native columns are used verbatim (not renamed, not stripped).
	ApplyDefaultLogFilters(ctx, req)

	// Auto-convert: if no raw query but where clause exists, generate query from where clause.
	// Some providers (e.g. Signoz, Datadog) handle where clauses natively in QueryLogs
	// and don't implement GetQuery, so a GetQuery error is logged but not fatal.
	if req.Query == "" && hasWhereData(req.QueryRequest.Where) {
		generatedQuery, err := source.GetQuery(ctx, *req)
		if err != nil {
			slog.Warn("FetchLogs: GetQuery failed, falling back to QueryLogs with where clause",
				"error", err, "account_id", req.AccountId)
		} else if generatedQuery != "" {
			req.Query = generatedQuery
		}
	}
	return filteringMap, expandedKeys, nil
}

// snapshotReferencedWhere records the label names and equality values a prepared where
// clause references, for diagnoseEmptyLogQuery. Take it before the query runs, so a time
// range or other filter the backend injects during execution is not mistaken for a
// user-supplied label/value.
func snapshotReferencedWhere(source LogSource, where query.QueryWhereClause, expandedKeys map[string]bool) (map[string]struct{}, map[string][]whereFieldValue) {
	referencedLabels := map[string]struct{}{}
	collectWhereFieldNames(where, referencedLabels)
	for k := range expandedSecondaryKeys(source) {
		delete(referencedLabels, k)
	}
	referencedValues := map[string][]whereFieldValue{}
	collectWhereFieldValues(where, referencedValues)
	// An expanded `app = redis` names redis under every workload kind; it is
	// a value of one of them, so checking each key alone would call a right
	// value unknown (e.g. "not a CronJob name").
	for k := range expandedKeys {
		delete(referencedValues, k)
	}
	return referencedLabels, referencedValues
}

// diagnoseEmptyLogQuery explains a query that matched nothing or failed, and returns the
// actionable message, or "" when it finds nothing to blame, with the FetchLogsResult
// EmptyReason the finding stands for: LogEmptyNoMatch only when the value check
// confirmed every referenced value present on an empty (non-errored) result, "" when
// there is no result to describe or a check failed open.
//
// Such a result is frequently caused by a mistyped label NAME (e.g. "service_nam") or a
// mistyped label VALUE (e.g. namespace="prodd"). Some backends silently return zero rows
// for an unknown label/value (Loki); others reject the query (ClickHouse). Either way the
// caller — notably an LLM agent — can't tell what to fix. The diagnosis is ordered: (1)
// unknown label names, then (2) unknown label values with closest-match suggestions.
// Best-effort: each check fails open when it can't establish the provider's label/value
// set, so a legitimately-empty query falls through unchanged.
func diagnoseEmptyLogQuery(ctx *security.RequestContext, source LogSource, req FetchLogRequest, referencedLabels map[string]struct{}, referencedValues map[string][]whereFieldValue, filteringMap map[string]string, backendErr error, empty bool) (string, string) {
	// One structured line per diagnosis run, so the trigger rate and hit rate are
	// queryable in Loki (filter on msg="log_query_empty_result_diagnosis"). "outcome"
	// distinguishes which check produced the hint the agent then rewrites against
	// (unknown_label_name / unknown_label_value) from a genuinely-empty result (none).
	logger := ctx.GetLogger()
	outcome := "none"
	defer func() {
		logger.Info("log_query_empty_result_diagnosis",
			"account_id", req.AccountId,
			"provider", req.LogProvider,
			"had_backend_error", backendErr != nil,
			"referenced_labels", len(referencedLabels),
			"referenced_value_fields", len(referencedValues),
			"outcome", outcome)
	}()

	if verr := validateReferencedLabels(ctx, source, req, referencedLabels, filteringMap); verr != nil {
		outcome = "unknown_label_name"
		return verr.Error(), LogEmptyUnknownLabel
	}
	// The otel_clickhouse translator refuses a value its column never holds before the
	// query runs (a level outside the six its level expression produces, such as "err"),
	// and its message already names the valid values. That is the diagnosis: pass it on
	// instead of the bare error, so the caller can fix the query. Only that kind: other
	// refusals (unsupported or invalid LogQL, an operator a label lacks) are our own
	// query's defect and stay errors, which the caller never replaces with kubectl.
	var refused *logql2ch.Error
	if errors.As(backendErr, &refused) && refused.Kind == logql2ch.KindUnknownValue {
		outcome = "translator_refused"
		return refused.Error(), LogEmptyUnknownLabel
	}
	// Value suggestions only apply to a query that ran cleanly but matched nothing.
	// On a backend error the empty result isn't a "wrong value" signal — the value-set
	// fetch would be unreliable and the real error is the more useful thing to surface —
	// so gate this specifically on an empty (non-errored) result.
	if backendErr == nil && empty {
		confirmed, verr := checkReferencedLabelValues(ctx, source, req, referencedValues)
		if verr != nil {
			outcome = "unknown_label_value"
			return verr.Error(), LogEmptyStreamUnknown
		}
		if confirmed {
			return "", LogEmptyNoMatch
		}
	}
	return "", ""
}

// resolveResultLogProvider names the provider a result came from. The canonical (v2)
// path sends an empty LogProvider and lets us resolve the account default, so fall back
// to the resolved default provider when the request didn't name one.
func resolveResultLogProvider(ctx *security.RequestContext, accountId, logProvider, logProviderSource string) string {
	if logProvider != "" {
		return logProvider
	}
	if resolved, _, _, err := getLogsMetricsTracesProviderWithIntegration(ctx, accountId, "", "logs", logProviderSource); err == nil {
		return resolved
	}
	return ""
}

// lineContentFields are where-clause fields that filter the log message body
// rather than a label. They are never returned by the backends' label-key APIs,
// so they must be excluded from label-name validation to avoid false positives.
//
// `_body` is llm-server's canonical body token, appended to the advertised label
// list unconditionally (tool_logs.go), so a reference to it is never a typo on any
// provider. It also must not be value-checked: no backend has a field by that name
// to aggregate. `_line` was listed here but is emitted by nothing in the repo.
var lineContentFields = []string{"content", "log", "message", "body", "_body", "line"}

// collectWhereFieldNames walks a canonical where-clause and records every field
// name referenced by a binary condition, across nested _and / _or / _not.
func collectWhereFieldNames(where query.QueryWhereClause, out map[string]struct{}) {
	for field := range where.Binary {
		out[field] = struct{}{}
	}
	for _, c := range where.And {
		collectWhereFieldNames(c, out)
	}
	for _, c := range where.Or {
		collectWhereFieldNames(c, out)
	}
	if where.Not != nil {
		collectWhereFieldNames(*where.Not, out)
	}
}

// collectWhereFieldValues walks a canonical where-clause and records, per field, the
// discrete equality values the caller filtered on. Only the equality operators _eq and
// _in carry a concrete value worth cross-checking against a label's real value set;
// pattern operators (_regex / _contains / _like / …) match substrings or expressions, so
// a "value not in the label's value list" check would false-positive on them and they are
// skipped. Values are coerced to strings, mirroring how the backends render them.
// whereFieldValue is one filter value the caller can be diagnosed against.
//
// Segments nil ⇒ Raw is an equality (_eq / _in) and is matched against the label's value
// set EXACTLY. Segments non-nil ⇒ Raw is a LIKE pattern, and a candidate is a possible
// match iff it contains every segment. That containment is a necessary condition of a
// match under real SQL LIKE and under every provider that degrades LIKE to a substring
// operator, so "no candidate satisfies it" is sound under all of them and can never
// produce a false accusation. It is deliberately looser than any backend's real
// semantics: the only way to be wrong here is to be too strict.
//
// Fold is set for the case-insensitive operators (_ilike, _icontains).
type whereFieldValue struct {
	Raw      string
	Segments []string
	Fold     bool
}

// collectWhereFieldValues records the values a where-clause pins each field to, so an
// empty result can be blamed on a value the backend has never emitted.
//
// Only operators whose failure EXPLAINS an empty result are collected. Negations are
// skipped because an absent value makes them trivially true; ordinal and key-existence
// operators are not set membership; _regex is skipped because dialect and anchoring
// differ per backend; and the field-vs-field family is skipped because its "value" is
// another field name, not a value at all.
func collectWhereFieldValues(where query.QueryWhereClause, out map[string][]whereFieldValue) {
	add := func(field string, v whereFieldValue) { out[field] = append(out[field], v) }
	for field, ops := range where.Binary {
		for op, val := range ops {
			switch op {
			case query.Eq:
				add(field, whereFieldValue{Raw: fmt.Sprintf("%v", val)})
			case query.In:
				if arr, err := toStringArray(val); err == nil {
					for _, a := range arr {
						add(field, whereFieldValue{Raw: a})
					}
				}
			case query.Like, query.ILike:
				raw := fmt.Sprintf("%v", val)
				segments := sqlLikeSegments(raw)
				if len(segments) == 0 {
					// "%", "%%", "%_%" — matches everything, so it can never be the
					// reason a query came back empty.
					continue
				}
				if sqlLikeIsAnchored(raw) {
					// No wildcards at all: LIKE is equality, so the exact path applies
					// and gives the better (closest-value) diagnosis. Fold still travels —
					// an anchored ILIKE is case-INSENSITIVE equality, and dropping that
					// made `_ilike "payments"` get checked case-sensitively against a
					// backend storing "Payments", i.e. a correct filter reported as wrong.
					add(field, whereFieldValue{Raw: raw, Fold: op == query.ILike})
					continue
				}
				add(field, whereFieldValue{Raw: raw, Segments: segments, Fold: op == query.ILike})
			case query.Contains, query.IContains:
				// Bare text, not a pattern — the providers wrap it in wildcards
				// themselves, so it is a single literal segment.
				raw := fmt.Sprintf("%v", val)
				if raw == "" {
					continue
				}
				add(field, whereFieldValue{Raw: raw, Segments: []string{raw}, Fold: op == query.IContains})
			}
		}
	}
	for _, c := range where.And {
		collectWhereFieldValues(c, out)
	}
	for _, c := range where.Or {
		collectWhereFieldValues(c, out)
	}
	if where.Not != nil {
		collectWhereFieldValues(*where.Not, out)
	}
}

// suggestLabels returns up to a few available labels that look related to an unknown
// one (case-insensitive substring, either direction), so a typo can be corrected
// without dumping the provider's full label list — which for trace backends can run to
// hundreds of attributes and waste caller (LLM) tokens.
func suggestLabels(unknown, available []string) []string {
	const maxSuggestions = 5
	seen := map[string]struct{}{}
	out := []string{}
	for _, u := range unknown {
		// Same matcher the value suggestions use (shared tokens OR typo distance OR
		// substring). Plain substring containment only caught truncations — a mid-word
		// deletion or transposition ("k8s_deploymnt_name") scored nothing and the caller
		// got an unknown-label error with no correction to act on.
		for _, a := range closestValues(u, available) {
			if _, ok := seen[a]; ok {
				continue
			}
			seen[a] = struct{}{}
			out = append(out, a)
			if len(out) >= maxSuggestions {
				return out
			}
		}
	}
	return out
}

// levenshtein returns the edit distance (insertions, deletions, substitutions) between a
// and b. Standard two-row dynamic-programming implementation; O(len(a)*len(b)) time,
// O(len(b)) space. Used to rank "did-you-mean" value suggestions for typos.
func levenshtein(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	curr := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		curr[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 1
			if ra[i-1] == rb[j-1] {
				cost = 0
			}
			curr[j] = min(prev[j]+1, min(curr[j-1]+1, prev[j-1]+cost))
		}
		prev, curr = curr, prev
	}
	return prev[len(rb)]
}

// tokenize splits a value on the delimiters common to observability identifiers
// (ml-k8s-server, k8s_namespace, foo.bar) into its lowercase parts, as a set. Used by
// closestValues so hyphenated names match on shared segments, not just whole-string distance.
func tokenize(s string) map[string]struct{} {
	out := map[string]struct{}{}
	for _, tok := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return strings.ContainsRune("-_./: ", r)
	}) {
		out[tok] = struct{}{}
	}
	return out
}

// sharedTokenCount returns how many tokens a and b have in common.
func sharedTokenCount(a, b map[string]struct{}) int {
	n := 0
	for t := range a {
		if _, ok := b[t]; ok {
			n++
		}
	}
	return n
}

// closestValues ranks candidates by closeness to target and returns up to maxValueSuggestions
// of them. A candidate is a plausible suggestion if it shares a delimiter-separated token with
// the target (e.g. "ml-server" ~ "ml-k8s-server" share "ml"+"server"), OR is within a typo
// edit-distance threshold (scaled to length, so "prodd"→"prod" matches but unrelated strings
// don't), OR is a bidirectional substring ("prod" ~ "production"). Ranking is shared-token
// count DESC, then edit distance ASC — so for a hyphenated-name typo the semantically closest
// value (most shared segments) wins over strings that merely share the common "-server" suffix.
// Comparison is case-insensitive. Empty slice when nothing is plausibly close — callers then
// point at the label-values listing action instead of dumping the full set.
func closestValues(target string, candidates []string) []string {
	const maxValueSuggestions = 5
	lt := strings.ToLower(target)
	threshold := len(lt) / 3
	if threshold < 2 {
		threshold = 2
	}
	targetTokens := tokenize(target)

	type scored struct {
		value  string
		shared int
		dist   int
	}
	var ranked []scored
	seen := map[string]struct{}{}
	for _, c := range candidates {
		lc := strings.ToLower(c)
		if _, ok := seen[lc]; ok {
			continue
		}
		seen[lc] = struct{}{}
		shared := sharedTokenCount(targetTokens, tokenize(lc))
		dist := levenshtein(lt, lc)
		substr := strings.Contains(lc, lt) || strings.Contains(lt, lc)
		if shared == 0 && dist > threshold && !substr {
			continue // not plausibly close by any signal
		}
		ranked = append(ranked, scored{value: c, shared: shared, dist: dist})
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].shared != ranked[j].shared {
			return ranked[i].shared > ranked[j].shared
		}
		return ranked[i].dist < ranked[j].dist
	})

	out := make([]string, 0, maxValueSuggestions)
	for _, s := range ranked {
		out = append(out, s.value)
		if len(out) >= maxValueSuggestions {
			break
		}
	}
	return out
}

// unknownLabelError builds the actionable, token-conscious error returned when a query
// references label names the provider doesn't expose. It names the unknown label(s) and
// either the closest valid matches or action-agnostic guidance (verify or drop the
// filter) — never the full label list, and never a listing tool the caller may not
// have (mirrors unknownValueError's fallback). noun is "logs"/"traces", providerNoun is
// "log"/"trace".
func unknownLabelError(noun, providerNoun string, unknown, available []string) error {
	if suggestions := suggestLabels(unknown, available); len(suggestions) > 0 {
		return fmt.Errorf("no %s matched: unknown label name(s) %v for this %s provider; closest valid label(s): %v", noun, unknown, providerNoun, suggestions)
	}
	return fmt.Errorf("no %s matched: unknown label name(s) %v for this %s provider; verify the name is correct or remove this filter", noun, unknown, providerNoun)
}

// unknownReferencedLabels partitions the referenced field names against the set the
// provider recognizes. A field is "known" if the backend exposes it as a label
// (availableLabels), it is an alias in the label mapping (either canonical or provider
// side), or it is a line-content filter. It returns the sorted unknown fields and the
// sorted available labels. Shared by the log and trace validators.
func unknownReferencedLabels(referenced map[string]struct{}, availableLabels []string, filteringMap map[string]string) (unknown, available []string) {
	known := make(map[string]struct{}, len(availableLabels)+len(filteringMap)*2+len(lineContentFields))
	available = make([]string, 0, len(availableLabels))
	for _, l := range availableLabels {
		known[l] = struct{}{}
		available = append(available, l)
	}
	for canonical, providerKey := range filteringMap {
		known[canonical] = struct{}{}
		known[providerKey] = struct{}{}
	}
	for _, f := range lineContentFields {
		known[f] = struct{}{}
	}
	for f := range referenced {
		if _, ok := known[f]; !ok {
			unknown = append(unknown, f)
		}
	}
	sort.Strings(unknown)
	sort.Strings(available)
	return unknown, available
}

// queryableFieldNames returns every field name a where-clause may legitimately
// reference for this source: the ones the backend reports, plus the aliases its query
// BUILDER accepts and rewrites (see QueryFieldAliasSource). Returns nil when the set
// cannot be established — callers must treat that as "cannot judge" and fail open.
func queryableFieldNames(ctx *security.RequestContext, source LogSource, req FetchLogLabelRequest) []string {
	names := discoveredFieldNames(ctx, source, req)
	if len(names) == 0 {
		// Cannot establish the real field set — fail open. Aliases alone are NEVER a
		// field set: returning only them would flip every genuinely-correct field to
		// "unknown", the exact false positive this path exists to prevent.
		return nil
	}
	if aliasSource, ok := source.(QueryFieldAliasSource); ok {
		// Evaluate before appending: the callee is handed `names`, and appending in
		// the same expression could reallocate it underneath.
		aliases := aliasSource.GetQueryFieldAliases(names)
		names = append(names, aliases...)
	}
	return names
}

// discoveredFieldNames returns only the field names the backend itself reports.
// Every source answers this through QueryLabels — Elasticsearch included, where it reads
// the resolved index's mapping. Returns nil when the set cannot be established.
func discoveredFieldNames(ctx *security.RequestContext, source LogSource, req FetchLogLabelRequest) []string {
	labels, err := source.QueryLabels(ctx, req)
	if err != nil {
		return nil
	}
	names := make([]string, 0, len(labels))
	for _, l := range labels {
		names = append(names, l.Label)
	}
	return names
}

// validateReferencedLabels checks, for a query that returned no logs (or failed),
// whether the caller's where-clause references label names the log provider does not
// expose. `referenced` is the set of field names snapshotted BEFORE the query ran, so
// filters the backend injects during execution (e.g. a time range) are excluded. It
// returns an actionable error naming the unknown label(s) and listing the available
// ones, or nil when every referenced field is recognized. Best-effort: if the
// available label set cannot be determined, it returns nil so the original error /
// empty result is preserved. The referenced fields are in provider label space
// (mapping was applied upstream in FetchLogs), matching the space queryableFieldNames
// returns — index _mapping fields for Elasticsearch, QueryLabels for everyone else.
func validateReferencedLabels(ctx *security.RequestContext, source LogSource, fetchLogRequest FetchLogRequest, referenced map[string]struct{}, filteringMap map[string]string) error {
	if len(referenced) == 0 {
		return nil
	}
	names := queryableFieldNames(ctx, source, FetchLogLabelRequest{
		AccountId:         fetchLogRequest.AccountId,
		LogProvider:       fetchLogRequest.LogProvider,
		LogProviderSource: fetchLogRequest.LogProviderSource,
		StartTime:         fetchLogRequest.StartTime,
		EndTime:           fetchLogRequest.EndTime,
		// Only the index travels: an index-field source needs it to read the same
		// _mapping the query ran against.
		Request: labelDiscoveryRequest(fetchLogRequest.Request),
	})
	if len(names) == 0 {
		// Cannot determine the available field set — don't block the query.
		return nil
	}
	unknown, available := unknownReferencedLabels(referenced, names, filteringMap)
	if len(unknown) == 0 {
		return nil
	}
	return unknownLabelError("logs", "log", unknown, available)
}

// valueValidationLookback bounds how far back the value validator looks when establishing a
// label's real value set. Label values are time-bounded, so checking them against the
// request's (possibly narrow) window would mislabel a value that merely has no data in that
// window as "wrong". A wider window establishes the true value universe; a value absent from
// it is genuinely unknown, while a value present in it (but not in the narrow request window)
// is a time-range problem handled separately.
const valueValidationLookback = 7 * 24 * 60 * 60 // seconds

// labelValuesPageSize is the page every LOG provider's QueryLabelValues asks its backend for —
// the ES terms-agg size, the SQL LIMIT the Pinot/Hive/OpenObserve listings carry, and the NRQL
// uniques() cap. One constant rather than a number repeated per provider, so the invariant on
// maxLabelValuesToScan below holds by construction instead of by comment: the log providers
// paged at 100 (Dynatrace at 50) while the guard stayed at 1000, so a truncated page never
// tripped it and was read as the label's complete value set.
//
// It is a PAGE size, not "every value the label has". No backend enumerates a high-cardinality
// label (pod names, request ids) cheaply, and none is asked to — what the diagnosis needs is a
// page that is either complete or DETECTABLY truncated.
const labelValuesPageSize = 1000

// maxLabelValuesToScan caps how many values we pull per label before giving up on value
// suggestion. High-cardinality labels (pod names, request ids) can have thousands of values;
// scanning them all wastes latency and tokens, and an equality filter on such a label is
// rarely a typo.
//
// INVARIANT: this must stay <= the smallest per-provider value-page cap, and the check
// must be >= (not >). A provider that truncates its own response returns exactly its page
// size; treating that truncated page as the complete value universe would report a REAL
// value as unknown — the precise false positive this cap exists to prevent. Pinned to
// labelValuesPageSize so the log providers cannot drift away from it again.
//
// The two validators read it differently, because they have different evidence available.
// The LOG path can confirm a value against the backend (labelValueExists), so a page at the
// cap only costs it the closest-match suggestions, not the verdict. The TRACE path has no
// such probe, so there a page at the cap still fails open outright — and its providers page
// far below this number, which is what CompleteTraceLabelValuesSource exists to handle.
const maxLabelValuesToScan = labelValuesPageSize

// labelValidationMaxConcurrency bounds how many labels validateReferencedLabelValues
// probes at once. Matches seriesMatchMaxConcurrency's cap (prometheus_series.go) for
// the same reason: enough to collapse a typical multi-field where-clause into one
// round trip's worth of wall-clock, without firing an unbounded burst of concurrent
// queries at the backend when a request references many labels.
const labelValidationMaxConcurrency = 6

// unknownValueError builds the actionable message returned when a query filters a label to a
// value the provider has never seen. It names the label and offending value plus the closest
// valid value(s); when nothing is close it gives action-agnostic guidance (verify or drop the
// filter) rather than naming a listing tool the caller may not have. Never dumps the full value
// list (token-conscious, mirroring unknownLabelError).
// anyCandidateContainsAll reports whether any known value could possibly match the
// pattern these segments came from.
func anyCandidateContainsAll(candidates, segments []string, fold bool) bool {
	for _, c := range candidates {
		if containsAllSegments(c, segments, fold) {
			return true
		}
	}
	return false
}

// unknownPatternValueError reports a LIKE/contains filter that no known value can
// satisfy. Suggestions are ranked against `core` — the pattern's literal text, e.g.
// "%auth%" → "auth" — because closestValues would otherwise score the `%` characters
// themselves. Ranking only: comparing `core` for equality is precisely the false
// positive the segment-containment rule exists to avoid.
// noun/providerNoun are parameterized the way unknownLabelError already is, so traces and logs
// produce the same message in their own vocabulary ("no traces matched … this trace provider").
func unknownPatternValueError(noun, providerNoun, label, pattern, core string, candidates []string) error {
	if suggestions := closestValues(core, candidates); len(suggestions) > 0 {
		return fmt.Errorf("no %s matched: pattern %q for label %q matched none of its known values; closest valid value(s): %v", noun, pattern, label, suggestions)
	}
	return fmt.Errorf("no %s matched: pattern %q for label %q matched no value this %s provider has emitted%s; widen or remove this filter", noun, pattern, label, providerNoun, knownValuesSample(candidates))
}

func unknownValueError(noun, providerNoun, label, value string, candidates []string) error {
	if suggestions := closestValues(value, candidates); len(suggestions) > 0 {
		return fmt.Errorf("no %s matched: value %q for label %q not found; closest valid value(s): %v", noun, value, label, suggestions)
	}
	return fmt.Errorf("no %s matched: value %q for label %q was not found for this %s provider%s; verify the value is correct or remove this filter", noun, value, label, providerNoun, knownValuesSample(candidates))
}

// maxKnownValuesInError caps the values an unknown-value error lists when none is
// close to what was asked for.
const maxKnownValuesInError = 20

// knownValuesSample names the values the label does take when nothing is close to
// the one asked for. Without them the caller's only way to see what exists was to
// query the backend's own API around the tool (kubectl exec … /loki/api/v1/series).
// The values are already in hand, so this costs nothing.
func knownValuesSample(candidates []string) string {
	if len(candidates) == 0 {
		return ""
	}
	sorted := append([]string(nil), candidates...)
	sort.Strings(sorted)
	if len(sorted) > maxKnownValuesInError {
		return fmt.Sprintf(" (%d values found, e.g. %s)", len(sorted), strings.Join(sorted[:maxKnownValuesInError], ", "))
	}
	return fmt.Sprintf(" (values found: %s)", strings.Join(sorted, ", "))
}

// labelValueExists reports whether a single label filter matches anything at all over the
// widened window — one query with that filter and nothing else, capped at one row.
//
// It exists because a value's absence from QueryLabelValues is weak evidence. Every log
// provider's listing is a page (labelValuesPageSize) or, for Splunk/Dynatrace/SolarWinds/
// Loggly, a sample of recent log lines, so "not in the page" and "not in the backend" are
// different claims — and acting on the first as if it were the second is what produced
// `value "x" for label "y" not found` for values that plainly exist. The listing stays the
// SUGGESTION source (a partial list ranks closest-matches perfectly well); this is what
// decides whether there is anything to suggest about.
//
// The trace side answers the same question with CompleteTraceLabelValuesSource, a marker that
// simply switches the diagnosis off for sources that cannot enumerate. That is the right
// trade there, where most sources cannot enumerate at all; it would be the wrong one here,
// where it would disable the diagnosis for every log provider except Elasticsearch.
//
// Fails OPEN — reports the value as existing — on every error: an unconfirmable value must
// never be blamed.
func labelValueExists(ctx *security.RequestContext, source LogSource, fetchLogRequest FetchLogRequest, label string, want whereFieldValue, startTime, endTime int64) bool {
	// Reconstruct the operator the caller actually used, or the probe answers a different
	// question than the one that was asked: an unanchored `%auth%` probed with _eq looks up
	// the literal string "%auth%" and always comes back empty, and a case-insensitive filter
	// probed case-sensitively misses the very value that makes it correct.
	op := query.Eq
	switch {
	case len(want.Segments) > 0 && want.Fold:
		op = query.ILike
	case len(want.Segments) > 0:
		op = query.Like
	case want.Fold:
		// Anchored ILIKE — no wildcards, so this is case-insensitive equality.
		op = query.ILike
	}

	probe := FetchLogRequest{
		AccountId:         fetchLogRequest.AccountId,
		LogProvider:       fetchLogRequest.LogProvider,
		LogProviderSource: fetchLogRequest.LogProviderSource,
		StartTime:         startTime,
		EndTime:           endTime,
		Limit:             1,
		// Same index the log query used — nil for every non-ES provider, matching what
		// the value listing is given.
		Request: labelDiscoveryRequest(fetchLogRequest.Request),
	}
	probe.QueryRequest.Where = query.QueryWhereClause{
		Binary: query.BinaryWhereClause{label: {op: want.Raw}},
	}

	// applyLabelDataTypes renders the value as its column's native type. This one is
	// load-bearing: a numeric column compared against a quoted string matches nothing, and an
	// unconfirmed value is exactly what gets blamed. Its own hot-path guard skips discovery
	// for the ordinary `namespace = "payments"` case, so it usually costs nothing. An error
	// means the operator cannot apply to that type at all — not something to blame a value for.
	//
	// The account's default log filters are deliberately NOT applied: leaving them off can
	// only widen the probe, and a wider probe only ever fails open. Applying them would add an
	// integration lookup per probe to narrow a query whose only job is to answer "does this
	// value appear anywhere".
	if err := applyLabelDataTypes(ctx, source, &probe); err != nil {
		return true
	}

	if generated, err := source.GetQuery(ctx, probe); err == nil && generated != "" {
		probe.Query = generated
	}

	logs, err := source.QueryLogs(ctx, probe)
	if err != nil {
		return true
	}
	return len(logs) > 0
}

// validateReferencedLabelValues checks, for a query that returned no logs, whether an equality
// filter targets a value the log provider has never emitted for that label — the classic
// "namespace=prodd" typo. For each referenced field it fetches the label's real values over a
// widened window (see valueValidationLookback) and, if the filtered value is absent, returns an
// actionable error naming the closest valid value(s). Best-effort throughout: unknown/high-
// cardinality labels, discovery errors, and empty value sets all fail open (return nil) so a
// legitimately-empty query is never blocked. `referencedValues` is in provider label space
// (mapping was applied upstream in FetchLogs), matching the space QueryLabelValues expects.
func validateReferencedLabelValues(ctx *security.RequestContext, source LogSource, fetchLogRequest FetchLogRequest, referencedValues map[string][]whereFieldValue) error {
	_, err := checkReferencedLabelValues(ctx, source, fetchLogRequest, referencedValues)
	return err
}

// checkReferencedLabelValues is validateReferencedLabelValues, also reporting whether
// every referenced label value was confirmed present: at least one label was checked,
// and every check got a listing and matched it. A check that failed open (a lookup
// error, an empty listing) or a query with nothing to check is not confirmed.
func checkReferencedLabelValues(ctx *security.RequestContext, source LogSource, fetchLogRequest FetchLogRequest, referencedValues map[string][]whereFieldValue) (bool, error) {
	if len(referencedValues) == 0 {
		return false, nil
	}

	lineContent := make(map[string]struct{}, len(lineContentFields))
	for _, f := range lineContentFields {
		lineContent[f] = struct{}{}
	}

	// Widen the window so we probe the label's full value universe, not just the request slice.
	// StartTime/EndTime are millisecond epoch; valueValidationLookback is in seconds, so scale it.
	startTime, endTime := fetchLogRequest.StartTime, fetchLogRequest.EndTime
	if endTime > 0 {
		if wideStart := endTime - valueValidationLookback*1000; wideStart < startTime {
			startTime = wideStart
		}
	}

	labels := make([]string, 0, len(referencedValues))
	for label := range referencedValues {
		// Line-body filters (content/message/…) aren't labels — never value-check them.
		if _, ok := lineContent[label]; ok {
			continue
		}
		labels = append(labels, label)
	}
	sort.Strings(labels)

	// Probe every label concurrently — each is an independent backend lookup. errgroup
	// here is used purely for bounded concurrency + wait: each goroutine writes its own
	// indexed slot and always returns nil, so the sequential scan below still returns the
	// same "first unmatched label in sorted order" result the original sequential loop
	// did, deterministically, regardless of which probe happens to finish first.
	_, scoped := source.(ScopedLogLabelValuesSource)
	errs := make([]error, len(labels))
	checked := make([]bool, len(labels))
	eg := new(errgroup.Group)
	eg.SetLimit(labelValidationMaxConcurrency)
	for i := range labels {
		i := i
		eg.Go(func() error {
			label := labels[i]
			valuesRequest := FetchLogLabelValuesRequest{
				LabelName:         label,
				AccountId:         fetchLogRequest.AccountId,
				LogProvider:       fetchLogRequest.LogProvider,
				LogProviderSource: fetchLogRequest.LogProviderSource,
				StartTime:         startTime,
				EndTime:           endTime,
				// Same index the log query used. nil for every non-ES provider, which is
				// what preserves their existing (window-driven) value discovery.
				Request: labelDiscoveryRequest(fetchLogRequest.Request),
			}
			// Where the source can, list only the values that occur alongside the query's
			// other exact filters: the pods of namespace demo, not every pod. If that comes
			// back empty, another filter may be the wrong one, so look again unscoped
			// rather than fail open on a label that may be wrong too.
			var labelValues []OutputLogLabelValue
			var err error
			scopedValues := false
			if scope := otherExactFilters(referencedValues, label, lineContent); len(scope) > 0 && scoped {
				scopedRequest := valuesRequest
				scopedRequest.CurrentFilters = scope
				labelValues, err = source.QueryLabelValues(ctx, scopedRequest)
				scopedValues = err == nil && len(labelValues) > 0
			}
			if !scopedValues {
				labelValues, err = source.QueryLabelValues(ctx, valuesRequest)
			}
			// Unknown label or discovery failure → fail open; an empty listing usually means the
			// lookup itself is broken, not that the label has no values.
			if err != nil || len(labelValues) == 0 {
				return nil
			}
			checked[i] = true
			// A page returned at exactly the cap is truncated. Its values are still real, so a
			// filter missing from it is still worth confirming — but the closest match to a wrong
			// value may be one of the ones we never saw, so it must not be offered as a suggestion.
			suggestable := len(labelValues) < maxLabelValuesToScan
			errs[i] = unmatchedValueError(ctx, source, fetchLogRequest, label, referencedValues[label], labelValues, suggestable, startTime, endTime)
			if errs[i] != nil && scopedValues {
				errs[i] = fmt.Errorf("%w (values listed are those found together with the query's other filters)", errs[i])
			}
			return nil
		})
	}
	_ = eg.Wait() // goroutines never return an error; per-label results live in errs.

	for _, err := range errs {
		if err != nil {
			return false, err
		}
	}
	confirmed := len(labels) > 0
	for _, c := range checked {
		confirmed = confirmed && c
	}
	return confirmed, nil
}

// otherExactFilters returns the labels other than label that the query pins to a
// single exact value, as CurrentFilters for a scoped value lookup.
func otherExactFilters(referencedValues map[string][]whereFieldValue, label string, lineContent map[string]struct{}) map[string]string {
	scope := map[string]string{}
	for other, wants := range referencedValues {
		if other == label || len(wants) != 1 || len(wants[0].Segments) > 0 || wants[0].Fold {
			continue
		}
		if _, ok := lineContent[other]; ok {
			continue
		}
		scope[other] = wants[0].Raw
	}
	return scope
}

// unmatchedValueError checks one label's filters against the values the provider listed for it
// and returns the actionable error for the first filter no listed value can satisfy — but only
// once labelValueExists has confirmed the backend really holds nothing for it. Split out of
// validateReferencedLabelValues so the "which filter is wrong" decision reads on its own,
// separate from the per-label window and listing setup.
//
// Matching always uses the full listing, so a value present on even a truncated page is
// confirmed for free with no probe. suggestable=false withholds only the closest-match list;
// both error builders already fall back to their action-agnostic wording on empty candidates.
func unmatchedValueError(ctx *security.RequestContext, source LogSource, fetchLogRequest FetchLogRequest, label string, wants []whereFieldValue, labelValues []OutputLogLabelValue, suggestable bool, startTime, endTime int64) error {
	valueSet := make(map[string]struct{}, len(labelValues))
	candidates := make([]string, len(labelValues))
	for i, v := range labelValues {
		valueSet[v.Value] = struct{}{}
		candidates[i] = v.Value
	}
	suggestions := candidates
	if !suggestable {
		suggestions = nil
	}

	for _, want := range wants {
		isPattern := len(want.Segments) > 0
		if isPattern {
			if anyCandidateContainsAll(candidates, want.Segments, want.Fold) {
				continue
			}
		} else if _, ok := valueSet[want.Raw]; ok {
			continue
		}
		// The listed values cannot satisfy this filter — but that listing is capped, and for
		// several providers sampled, so confirm against the backend before blaming it.
		if labelValueExists(ctx, source, fetchLogRequest, label, want, startTime, endTime) {
			continue
		}
		if isPattern {
			return unknownPatternValueError("logs", "log", label, want.Raw, strings.Join(want.Segments, ""), suggestions)
		}
		return unknownValueError("logs", "log", label, want.Raw, suggestions)
	}
	return nil
}

// validateReferencedTraceLabels is the trace counterpart of validateReferencedLabels.
// It validates against the same authoritative label set FetchTraceLabels exposes — the
// resolvable canonical trace fields unioned with the merged label mapping and any
// backend-discovered keys — because raw QueryLabels omits the canonical columns
// (service_name, span_name, …) and would false-positive on them. mergedMapping is the
// caller's merged trace label mapping. Fails open when live label discovery errors.
// CompleteTraceLabelValuesSource marks a TraceSource whose GetLabelValues enumerates a label's
// values COMPLETELY for the requested window, rather than sampling spans or truncating the page.
//
// Only such a source may be used to conclude that a value does NOT exist. A source that samples
// (Splunk and Dynatrace read a 500-span page then cap at 50 values; Dynatrace additionally probes
// only the last hour regardless of the request window; OpenObserve caps at 100; GCP samples a
// ListTraces scan) can legitimately omit a value that is really there, and telling a user their
// correct filter is wrong is a worse failure than the silent empty result this diagnosis exists to
// replace. Same reasoning as maxLabelValuesToScan's invariant, applied per source instead of by a
// single global number — the trace providers' page caps are far below that constant.
//
// Sources that return an error or an empty set (Chronosphere, Datadog, the Jaeger stubs) need no
// marker: the validator already fails open on both.
type CompleteTraceLabelValuesSource interface {
	TraceSource
	// TraceLabelValuesAreComplete is a marker; it is never called for its value.
	TraceLabelValuesAreComplete()
}

// validateReferencedTraceLabelValues checks, for a trace query that returned no spans, whether a
// filter targets a value the provider has never emitted for that field — the trace counterpart of
// validateReferencedLabelValues. For each referenced field it fetches the real value set over a
// widened window (see valueValidationLookback) and, if the filtered value is absent, returns an
// actionable error naming the closest valid value(s). Best-effort throughout: a source that cannot
// enumerate values completely, discovery errors, empty and truncated value sets all fail open, so a
// legitimately-empty query is never blocked.
func validateReferencedTraceLabelValues(ctx *security.RequestContext, source TraceSource, fetchTracesRequest TracesV3Request, referencedValues map[string][]whereFieldValue) error {
	if len(referencedValues) == 0 {
		return nil
	}
	// A sampling or truncating source cannot prove absence — see CompleteTraceLabelValuesSource.
	if _, ok := source.(CompleteTraceLabelValuesSource); !ok {
		return nil
	}

	lineContent := make(map[string]struct{}, len(lineContentFields))
	for _, f := range lineContentFields {
		lineContent[f] = struct{}{}
	}

	// Widen the window so we probe the field's full value universe, not just the request slice.
	// StartTime/EndTime are millisecond epoch; valueValidationLookback is in seconds, so scale it.
	// Floor at the epoch: a negative start is not a wider window but a broken one — ClickHouse's
	// DateTime is unsigned, so a negative timestamp wraps into the far future and the value set
	// comes back empty, which fails open and loses the diagnosis this function exists to produce.
	startTime, endTime := fetchTracesRequest.StartTime, fetchTracesRequest.EndTime
	if endTime > 0 {
		if wideStart := endTime - valueValidationLookback*1000; wideStart < startTime {
			if wideStart < 0 {
				wideStart = 0
			}
			startTime = wideStart
		}
	}

	labels := make([]string, 0, len(referencedValues))
	for label := range referencedValues {
		labels = append(labels, label)
	}
	sort.Strings(labels)

	for _, label := range labels {
		if _, ok := lineContent[label]; ok {
			continue
		}
		labelValues, err := source.GetLabelValues(ctx, TracesV3LabelValuesRequest{
			AccountId:      fetchTracesRequest.AccountId,
			ProviderType:   fetchTracesRequest.ProviderType,
			ProviderSource: fetchTracesRequest.ProviderSource,
			Label:          label,
			StartTime:      startTime,
			EndTime:        endTime,
			// Same free-form overrides the trace query used (e.g. the ES index).
			Request: fetchTracesRequest.Request,
		})
		// Unknown field, discovery failure, empty or truncated/high-cardinality value set → fail open.
		if err != nil || len(labelValues.Values) == 0 || len(labelValues.Values) >= maxLabelValuesToScan {
			continue
		}
		valueSet := make(map[string]struct{}, len(labelValues.Values))
		candidates := make([]string, len(labelValues.Values))
		for i, v := range labelValues.Values {
			valueSet[v] = struct{}{}
			candidates[i] = v
		}
		for _, want := range referencedValues[label] {
			if len(want.Segments) > 0 {
				if !anyCandidateContainsAll(candidates, want.Segments, want.Fold) {
					return unknownPatternValueError("traces", "trace", label, want.Raw, strings.Join(want.Segments, ""), candidates)
				}
				continue
			}
			if _, ok := valueSet[want.Raw]; !ok {
				return unknownValueError("traces", "trace", label, want.Raw, candidates)
			}
		}
	}
	return nil
}

func validateReferencedTraceLabels(ctx *security.RequestContext, source TraceSource, fetchTracesRequest TracesV3Request, referenced map[string]struct{}, mergedMapping map[string]string) error {
	if len(referenced) == 0 {
		return nil
	}
	discovered, err := source.QueryLabels(ctx, FetchTraceLabelRequest{
		AccountId:      fetchTracesRequest.AccountId,
		ProviderType:   fetchTracesRequest.ProviderType,
		ProviderSource: fetchTracesRequest.ProviderSource,
		StartTime:      fetchTracesRequest.StartTime,
		EndTime:        fetchTracesRequest.EndTime,
	})
	if err != nil {
		// Live discovery failed — can't confirm the backend label set; don't block.
		return nil
	}
	authoritative := buildTraceLabels(mergedMapping, providerDeclaresTraceFields(source), discovered)
	names := make([]string, len(authoritative))
	for i, l := range authoritative {
		names[i] = l.Label
	}
	unknown, available := unknownReferencedLabels(referenced, names, mergedMapping)
	if len(unknown) == 0 {
		return nil
	}
	return unknownLabelError("traces", "trace", unknown, available)
}

// normalizeOutputLogLabels adds canonical label names as aliases for provider-specific
// names in each log's Labels map. For example, Splunk stores the k8s namespace as
// "namespace_name" but the frontend expects "namespace". This ensures consistent label
// keys across all providers so features like +/- Logs can build drill-down queries.
func normalizeOutputLogLabels(logs []OutputLog, labelMapping map[string]string) {
	if len(labelMapping) == 0 {
		return
	}
	// Build reverse map: providerKey → every canonical key that reads it. Several
	// canonical names can share one provider key (app and workload both read
	// k8s.deployment.name); a single-valued reverse map kept whichever one the random
	// map iteration wrote last, so the alias a log carried changed between requests.
	reverseMap := make(map[string][]string, len(labelMapping))
	for canonical, providerKey := range labelMapping {
		reverseMap[providerKey] = append(reverseMap[providerKey], canonical)
	}
	for i := range logs {
		if logs[i].Labels == nil {
			continue
		}
		for providerKey, canonicals := range reverseMap {
			val, ok := logs[i].Labels[providerKey]
			if !ok {
				continue
			}
			for _, canonical := range canonicals {
				if _, exists := logs[i].Labels[canonical]; !exists {
					logs[i].Labels[canonical] = val
				}
			}
		}
	}
}

func hasWhereData(where query.QueryWhereClause) bool {
	return len(where.Binary) > 0 || len(where.And) > 0 || len(where.Or) > 0 || where.Not != nil
}

func FetchLogLabels(ctx *security.RequestContext, fetchLogRequest FetchLogLabelRequest) (_ []OutputLogLabel, retErr error) {
	defer func() {
		retErr = providerCallError(ctx, "logs", fetchLogRequest.AccountId, fetchLogRequest.LogProvider, fetchLogRequest.LogProviderSource, retErr)
	}()
	source, err := getLogSourceForAccount(ctx, fetchLogRequest.AccountId, fetchLogRequest.LogProvider, fetchLogRequest.LogProviderSource)
	if err != nil {
		return nil, err
	}
	// Discovery failure still propagates. Serving the canonical vocabulary on a broken
	// integration would turn "your ES config is wrong" into a successful response with
	// a short field list, hiding the misconfiguration from the caller — and
	// TestFetchLogLabels_WithoutOverrideDoesNotUseProbeValues pins that contract.
	discovered, err := source.QueryLabels(ctx, fetchLogRequest)
	if err != nil {
		return nil, err
	}
	// Normalize each provider's own type vocabulary (Pinot "INT", Signoz "int64",
	// Hive "bigint", ES "long", …) into DataType here, at the one place every
	// provider's labels pass through, so no provider has to implement anything.
	for i := range discovered {
		discovered[i].DataType = normalizeLabelDataType(discovered[i].Attributes)
	}

	// Union the canonical vocabulary in, so a caller is told what it may filter on
	// rather than only what this backend happens to report. Raw QueryLabels omits the
	// canonical names on every provider — Loki reports stream labels, SigNoz reports
	// attributes — which is why llm-server had to invent its own `_body` token.
	merged := getMergedLabelMapping(ctx, fetchLogRequest.AccountId, source)
	labels := buildLogLabels(resolvableCanonicalLogFields(source, merged), merged, discovered)
	annotateLogLabelKinds(labels, merged, discovered, source)
	if fetchLogRequest.FieldsOnly {
		labels = fieldLabelsOnly(labels)
	}
	return labels, nil
}

// fieldLabelsOnly keeps the labels a query in the provider's own language understands.
func fieldLabelsOnly(labels []OutputLogLabel) []OutputLogLabel {
	out := make([]OutputLogLabel, 0, len(labels))
	for _, l := range labels {
		if l.Kind == "field" {
			out = append(out, l)
		}
	}
	return out
}

// ScopedMetricLabelValuesSource marks a MetricSource whose FetchMetricLabelValues
// applies request.label_matchers, so it can answer "values of X where Y". Every
// other source would ignore them and return the label's values everywhere, which
// a caller would read as the scoped answer — so they are refused instead.
type ScopedMetricLabelValuesSource interface {
	MetricSource
	// LabelValuesApplyLabelMatchers is a marker; it is never called for its value.
	LabelValuesApplyLabelMatchers()
}

// ScopedLogLabelValuesSource is the logs counterpart: QueryLabelValues applies
// CurrentFilters.
type ScopedLogLabelValuesSource interface {
	LogSource
	// LabelValuesApplyCurrentFilters is a marker; it is never called for its value.
	LabelValuesApplyCurrentFilters()
}

func FetchLogLabelValues(ctx *security.RequestContext, fetchLogRequest FetchLogLabelValuesRequest) (_ []OutputLogLabelValue, retErr error) {
	defer func() {
		retErr = providerCallError(ctx, "logs", fetchLogRequest.AccountId, fetchLogRequest.LogProvider, fetchLogRequest.LogProviderSource, retErr)
	}()
	source, err := getLogSourceForAccount(ctx, fetchLogRequest.AccountId, fetchLogRequest.LogProvider, fetchLogRequest.LogProviderSource)
	if err != nil {
		return nil, err
	}
	if _, scoped := source.(ScopedLogLabelValuesSource); !scoped && len(fetchLogRequest.CurrentFilters) > 0 {
		return nil, errors.New("observability: current_filters are not supported by this account's log provider; list the label's values without them")
	}
	return source.QueryLabelValues(ctx, fetchLogRequest)
}

// esAllIndicesWildcard is the last-resort field-listing target, matching the
// fallback QueryLogGroup already uses when no log index is configured.
const esAllIndicesWildcard = "*"

// resolveLogFieldsIndex picks the index a field listing runs against:
// request.index, else the account default. Returns "" when neither resolves —
// deliberately NOT the wildcard, because the ES sources hold a second default
// (cfg.LogIndex, read straight off the integration record) that only they can
// see, and injecting "*" here would mask it. They own the last resort.
func resolveLogFieldsIndex(requestIndex, defaultIndex string) string {
	if idx := strings.TrimSpace(requestIndex); idx != "" {
		return idx
	}
	return strings.TrimSpace(defaultIndex)
}

// FetchLogLabelsOrIndexFields serves the logs_list_labels action.
//
//	fetch_index=true  index targets (ES only — rejected elsewhere, since a
//	                  provider with no index concept can only mean a confused caller)
//	absent/false      queryable fields: ES resolves an index and reads _mapping,
//	                  every other provider's QueryLabels already returns fields
//
// The flag used to mean the opposite, so the no-flag answer for ES was a list of
// index NAMES where callers — LLM agents especially — expected field names, and
// nothing errored to say so.
func FetchLogLabelsOrIndexFields(ctx *security.RequestContext, fetchLogRequest FetchLogLabelRequest) (_ []OutputLogLabel, retErr error) {
	defer func() {
		retErr = providerCallError(ctx, "logs", fetchLogRequest.AccountId, fetchLogRequest.LogProvider, fetchLogRequest.LogProviderSource, retErr)
	}()
	// LogProvider is forwarded so a pinned provider resolves against itself; the
	// old path passed "" and answered from the account default. WithIntegration
	// rather than GetDefaultProvider: it returns the integration the default
	// index is read from, without the capabilities work a listing never uses.
	provider, integrationSource, integrationDto, err := getLogsMetricsTracesProviderWithIntegration(ctx, fetchLogRequest.AccountId, fetchLogRequest.LogProvider, "logs", fetchLogRequest.LogProviderSource)
	if err != nil {
		return nil, err
	}

	// An unresolved provider falls through, so a missing integration reports
	// itself rather than being blamed on the flag.
	if provider != "ES" {
		if fetchLogRequest.FetchIndex && provider != "" {
			return nil, fmt.Errorf("fetch_index is only supported for the Elasticsearch log provider: %q has no index concept — omit fetch_index to list its queryable labels", provider)
		}
		return FetchLogLabels(ctx, fetchLogRequest)
	}

	logSource, err := getLogSource(provider, integrationSource)
	if err != nil {
		return nil, err
	}

	// Index TARGETS, not fields: QueryLabels answers the field question for ES now, so
	// the picker's listing has its own call rather than a differently-shaped QueryLabels.
	if fetchLogRequest.FetchIndex {
		names, err := listESIndexTargets(ctx, logSource, fetchLogRequest)
		if err != nil {
			return nil, err
		}
		return labelsFromIndexNames(names), nil
	}

	// Same default get_default_provider reports: per-account override → log_index.
	// Note this is nil whenever the caller supplied BOTH log_provider and
	// log_provider_source (llm-server does), so an unresolved index here is
	// normal, not exceptional — the source resolves it from its own config.
	defaultIndex := readIndexFromIntegration(ctx, integrationDto, "logs", fetchLogRequest.AccountId)
	if index := resolveLogFieldsIndex(common.GetString(fetchLogRequest.Request, "index"), defaultIndex); index != "" {
		// Both ES variants read Request["index"], so pass it there rather than
		// teaching each about default resolution. Copied, not mutated: Request is
		// the caller's and a resolved default must not leak back into it.
		request := make(map[string]any, len(fetchLogRequest.Request)+1)
		for k, v := range fetchLogRequest.Request {
			request[k] = v
		}
		request["index"] = index
		fetchLogRequest.Request = request
	}

	ctx.GetLogger().Info("logs_list_labels: listing index fields",
		"account_id", fetchLogRequest.AccountId, "provider", provider,
		"integration_source", integrationSource,
		"index", common.GetString(fetchLogRequest.Request, "index"))

	// Elasticsearch's QueryLabels reads the resolved index's mapping, so the field
	// listing is now the same call every other provider gets.
	return FetchLogLabels(ctx, fetchLogRequest)
}

// listESIndexTargets lists the index / data-stream names an account can query. It backs
// the logs_list_labels fetch_index branch, which FetchLogLabelsOrIndexFields has already
// restricted to Elasticsearch — so this is a plain function over the two ES sources
// rather than a LogSource capability every other provider would have to decline.
func listESIndexTargets(ctx *security.RequestContext, source LogSource, request FetchLogLabelRequest) ([]string, error) {
	switch s := source.(type) {
	case *ElasticSource:
		return s.queryIndexTargets(ctx, request)
	case *ElasticSaasSource:
		return s.queryIndexTargets(ctx, request)
	}
	return nil, fmt.Errorf("log source does not list index targets")
}

// labelsFromIndexNames renders index targets in the shape logs_list_labels returns. Index
// names carry no attributes and no data type — that difference from a real label is the
// point, and is why they travel as []string until this boundary.
func labelsFromIndexNames(names []string) []OutputLogLabel {
	labels := make([]OutputLogLabel, len(names))
	for i, n := range names {
		labels[i] = OutputLogLabel{Label: n, Attributes: map[string]any{}}
	}
	return labels
}

func FetchLogGroup(ctx *security.RequestContext, fetchLogGroupRequest FetchLogGroupRequest) (_ LogGroupOutput, retErr error) {
	defer func() {
		retErr = providerCallError(ctx, "logs", fetchLogGroupRequest.AccountId, fetchLogGroupRequest.LogProvider, fetchLogGroupRequest.LogProviderSource, retErr)
	}()
	source, err := getLogGroupSourceForAccount(ctx, fetchLogGroupRequest.AccountId, fetchLogGroupRequest.LogProvider, fetchLogGroupRequest.LogProviderSource)
	if err != nil {
		return LogGroupOutput{}, err
	}
	out, err := source.QueryLogGroup(ctx, fetchLogGroupRequest)
	if err != nil {
		return LogGroupOutput{}, err
	}
	normalizeLogGroupTimestamps(&out)
	return mergeLogGroupsByPattern(out), nil
}

// logGroupTimestampSeconds converts an epoch timestamp of any common precision to
// Unix seconds, the unit LogGroup.Timestamps promises and the Log Groups page relies
// on (it multiplies by 1000). Providers report seconds, milliseconds and nanoseconds,
// and a unit slip has rendered "Last Time" as 1970 more than once (76da350f13,
// 154fea1388, 4f3d8f4e77, SigNoz). Present-day seconds are ~1.8e9, so magnitude alone
// tells the units apart until the year 5138.
func logGroupTimestampSeconds(ts int64) int64 {
	switch {
	case ts > 1e17:
		return ts / 1e9 // nanoseconds
	case ts > 1e14:
		return ts / 1e6 // microseconds
	case ts > 1e11:
		return ts / 1e3 // milliseconds
	}
	return ts
}

// normalizeLogGroupTimestamps enforces the seconds contract on the one path every
// provider's groups take, so a parser that slips a unit cannot reach the page.
func normalizeLogGroupTimestamps(out *LogGroupOutput) {
	for i := range out.Groups {
		for j, ts := range out.Groups[i].Timestamps {
			out.Groups[i].Timestamps[j] = logGroupTimestampSeconds(ts)
		}
	}
}

// mergeLogGroupsByPattern collapses groups describing the same pattern in the same
// place, so that pattern_hash identifies exactly one row.
//
// Sources split into two camps. Some group in-process by pattern hash (Loki,
// SolarWinds, Loggly) and arrive already merged — for them this is a no-op. The
// rest push aggregation down to the provider and group by the *raw* message
// (Elasticsearch terms, Dynatrace summarize, Pinot GROUP BY, New Relic FACET), so
// one pattern arrives split across a row per message variant, every row carrying
// the same pattern_hash. The UI treats pattern_hash as a ticket reference id and
// resolves it with a findIndex, so duplicate hashes silently attach a ticket to
// whichever row happens to come first.
//
// Merging centrally lets each source keep the strategy that suits it while the
// invariant holds for all of them.
func mergeLogGroupsByPattern(out LogGroupOutput) LogGroupOutput {
	type mergeKey struct{ hash, namespace, workload, level string }

	type entry struct {
		group *LogGroup
		tsIdx map[int64]int // timestamp -> index into Timestamps/Values
	}

	merged := make(map[mergeKey]*entry, len(out.Groups))
	order := make([]mergeKey, 0, len(out.Groups))

	for i := range out.Groups {
		g := out.Groups[i]
		key := mergeKey{hash: g.PatternHash, namespace: g.Namespace, workload: g.Workload, level: g.Level}

		existing, ok := merged[key]
		if !ok {
			cp := g
			cp.Timestamps = append([]int64(nil), g.Timestamps...)
			cp.Values = append([]float64(nil), g.Values...)

			tsIdx := make(map[int64]int, len(cp.Timestamps))
			for j, ts := range cp.Timestamps {
				tsIdx[ts] = j
			}

			merged[key] = &entry{group: &cp, tsIdx: tsIdx}
			order = append(order, key)
			continue
		}

		existing.group.Count += g.Count

		// Series are summed per timestamp rather than concatenated: the Prometheus
		// source returns a real multi-point series, and the rest a single point.
		for j, ts := range g.Timestamps {
			var v float64
			if j < len(g.Values) {
				v = g.Values[j]
			}
			if idx, found := existing.tsIdx[ts]; found {
				existing.group.Values[idx] += v
				continue
			}
			existing.tsIdx[ts] = len(existing.group.Timestamps)
			existing.group.Timestamps = append(existing.group.Timestamps, ts)
			existing.group.Values = append(existing.group.Values, v)
		}
	}

	groups := make([]LogGroup, 0, len(order))
	for _, key := range order {
		g := merged[key].group
		sort.Sort(&timestampedValues{timestamps: g.Timestamps, values: g.Values})
		groups = append(groups, *g)
	}

	// Merging changes counts, so the by-count ordering the sources applied no
	// longer holds.
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].Count > groups[j].Count })

	// Merging regroups; it does not change how much of the window was read.
	return LogGroupOutput{Groups: groups, Sampled: out.Sampled, SampleStartTime: out.SampleStartTime}
}

// timestampedValues keeps a group's Values aligned with its Timestamps while
// sorting chronologically.
type timestampedValues struct {
	timestamps []int64
	values     []float64
}

func (t *timestampedValues) Len() int           { return len(t.timestamps) }
func (t *timestampedValues) Less(i, j int) bool { return t.timestamps[i] < t.timestamps[j] }
func (t *timestampedValues) Swap(i, j int) {
	t.timestamps[i], t.timestamps[j] = t.timestamps[j], t.timestamps[i]
	if i < len(t.values) && j < len(t.values) {
		t.values[i], t.values[j] = t.values[j], t.values[i]
	}
}

// providerStaticCaps holds all statically-declared boolean capabilities for a provider.
// All known providers are listed explicitly in allProviderCaps so omissions are intentional.
// SupportedOperators, SupportsAutoQuery, and SupportsLogGroups are runtime-detected
// via interface assertion on the resolved source (see getProviderCapabilities).
type providerStaticCaps struct {
	SupportsServiceMap             bool
	SupportsTraceGrouping          bool
	SupportsHeatmap                bool
	SupportsCrossZoneCommunication bool
	SupportsRawQuery               bool
	// TraceSource is the trace_source value every span from this trace provider carries
	// ("otel": none came from the nudgebee node agent). When set, the dispatch layer
	// evaluates a trace_source filter itself (resolveTraceSourceFilter) instead of
	// sending a field the provider does not have.
	TraceSource string
	// TraceSourcePassthrough hands a trace_source filter to the reader unchanged.
	// ClickHouse evaluates it in SQL. Chronosphere, Jaeger and GCP ignore it today — a
	// known gap: Chronosphere can hold eBPF spans, so no constant is true for it. Every
	// trace provider sets exactly one of TraceSource and TraceSourcePassthrough
	// (TestEveryTraceProviderDeclaresTraceSource).
	TraceSourcePassthrough bool
}

var allProviderCaps = map[string]providerStaticCaps{
	"datadog": {
		SupportsServiceMap:    true,
		SupportsTraceGrouping: true,
		SupportsHeatmap:       true,
		SupportsRawQuery:      true,
		TraceSource:           "otel",
	},
	"newrelic": {
		SupportsServiceMap:    true,
		SupportsTraceGrouping: true,
		SupportsHeatmap:       true,
		SupportsRawQuery:      true,
		TraceSource:           "otel",
	},
	"dynatrace": {
		SupportsServiceMap:    false,
		SupportsTraceGrouping: true,
		SupportsHeatmap:       true,
		SupportsRawQuery:      true,
		TraceSource:           "otel",
	},
	"splunk_observability_platform": {
		SupportsServiceMap:    true,
		SupportsTraceGrouping: true,
		SupportsHeatmap:       true,
		SupportsRawQuery:      true,
		TraceSource:           "otel",
	},
	"solarwinds": {
		SupportsServiceMap:    false,
		SupportsRawQuery:      false,
		SupportsTraceGrouping: true,
		SupportsHeatmap:       true,
		TraceSource:           "otel",
	},
	// Orion is a hosts-and-network-devices metrics provider: no traces at all in
	// the self-hosted product, and no service map or heatmap to draw from SWQL.
	// Raw query is on: SWQL is a language a person can write in the Code tab.
	"orion": {
		SupportsServiceMap:    false,
		SupportsRawQuery:      true,
		SupportsTraceGrouping: false,
		SupportsHeatmap:       false,
	},
	// ScienceLogic SL1: metrics only. Raw query is on: an sl1{…} selector is what a
	// person writes in the Code tab.
	"sciencelogic": {
		SupportsServiceMap:    false,
		SupportsRawQuery:      true,
		SupportsTraceGrouping: false,
		SupportsHeatmap:       false,
	},
	// Site24x7: server metrics only. Raw query is on: a CPUUSEDPERCENT{monitor=…}
	// selector is what a person writes in the Code tab.
	"site24x7": {
		SupportsServiceMap:    false,
		SupportsRawQuery:      true,
		SupportsTraceGrouping: false,
		SupportsHeatmap:       false,
	},
	"azure_app_insights": {
		SupportsServiceMap: true,
		// QueryTracesHeatmap and QueryGroupedTraces both return "not implemented"
		SupportsHeatmap:       false,
		SupportsTraceGrouping: false,
		SupportsRawQuery:      true,
		TraceSource:           "otel",
	},
	"jaeger": {
		SupportsServiceMap:     false,
		SupportsTraceGrouping:  true,
		SupportsHeatmap:        true,
		SupportsRawQuery:       false,
		TraceSourcePassthrough: true,
	},
	"signoz": {
		SupportsServiceMap:    true,
		SupportsTraceGrouping: true,
		SupportsHeatmap:       true,
		SupportsRawQuery:      true,
	},
	"loki": {
		SupportsServiceMap: true,
		SupportsRawQuery:   true,
	},
	"ES": {
		SupportsServiceMap:    true,
		SupportsTraceGrouping: true,
		SupportsRawQuery:      true,
		TraceSource:           "otel",
	},
	// SupportsCrossZoneCommunication is true only here, and this is the only provider it
	// can be true for. The Cross-Zone tab does not go through a TraceSource reader: it
	// reads traces_groupings_v2 over /rpc/query, grouping on workload_zone and
	// destination_workload_zone. Only this provider's definition of that table projects
	// those two columns -- from the node agent's materialized columns, or from
	// ResourceAttributes['cloud.availability_zone'] / query.DestinationZoneExpr where
	// they are absent. The bigquery definition has no zone columns at all, and every
	// other trace provider resolves the same table to the agent's ClickHouse by default
	// (getSourceByAccountId routes elsewhere only for a bigquery agent feature, a
	// chronosphere Prometheus URL or an azure_app_insights traces integration), so
	// advertising it there would answer the tab either out of a store that holds none of
	// that account's traces or out of a backend that cannot run the query at all.
	"otel_clickhouse": {
		SupportsServiceMap:             true,
		SupportsTraceGrouping:          true,
		SupportsHeatmap:                true,
		SupportsRawQuery:               true,
		SupportsCrossZoneCommunication: true,
		TraceSourcePassthrough:         true,
	},
	"observe": {
		SupportsServiceMap:    true,
		SupportsTraceGrouping: false,
		SupportsHeatmap:       true,
		SupportsRawQuery:      true,
	},
	"loggly": {
		SupportsServiceMap: true,
		SupportsRawQuery:   true,
	},
	"aws_cloudwatch": {
		SupportsServiceMap: true,
		// GetQuery returns "", nil — cannot produce a usable query
		SupportsRawQuery: false,
	},
	"chronosphere": {
		SupportsServiceMap: true,
		// QueryGroupedTraces returns "grouped traces not supported"
		SupportsTraceGrouping:  false,
		SupportsHeatmap:        true,
		SupportsRawQuery:       false,
		TraceSourcePassthrough: true,
	},
	"prometheus": {
		SupportsServiceMap: true,
		SupportsRawQuery:   true,
	},
	// Logs, metrics and traces are all implemented.
	//
	// SupportsRawQuery is true because QueryLogs, FetchMetricsQuery and QueryTraces all
	// honour a caller-supplied query directly. Grouping and the heatmap are true because
	// SplunkEnterpriseTraceSource implements QueryGroupedTraces and QueryTracesHeatmap
	// with real SPL aggregations rather than the "not implemented" stubs some providers
	// return.
	//
	// SupportsServiceMap stays false: the map needs caller-to-callee edges, and a Splunk
	// span carries only a bare peer NAME for its callee with no peer namespace anywhere
	// in the schema — the same reason destination_workload_namespace is unfilterable. An
	// edge list built from names alone would silently merge same-named services in
	// different namespaces, so the view is not advertised rather than drawn wrong.
	"splunk_enterprise": {
		SupportsServiceMap:    false,
		SupportsRawQuery:      true,
		SupportsHeatmap:       true,
		SupportsTraceGrouping: true,
		TraceSource:           "otel",
	},
	"cubeapm": {
		SupportsServiceMap: true,
		// Grouping and the trace waterfall are both implemented; CubeAPM has no
		// server-side trace aggregation, so QueryGroupedTraces rolls up the
		// fetched page (see aggregateCubeAPMTraceGroups).
		SupportsTraceGrouping: true,
		SupportsHeatmap:       true,
		// LogsQL for logs, PromQL for metrics — both are user-writable in Code mode.
		SupportsRawQuery: true,
		TraceSource:      "otel",
	},
	"openobserve": {
		SupportsServiceMap: true,
		SupportsRawQuery:   true,
		// The trace waterfall is backed by OpenObserveTraceSource.QueryTracesHeatmap,
		// which fetches a trace's spans by trace_id. Leaving this false hides the chart
		// even though the data is available.
		SupportsHeatmap:       true,
		SupportsTraceGrouping: false,
		TraceSource:           "otel",
	},
	// Traces only. Grouping is computed by Tempo itself (TraceQL metrics, ≤24h); the
	// waterfall is trace-by-id. ServiceMap is true because the map links each span to its
	// parent and every Tempo span carries its own service, namespace and parent id — so,
	// unlike Splunk Enterprise, both ends of an edge have a namespace.
	"grafana_tempo": {
		SupportsServiceMap:    true,
		SupportsTraceGrouping: true,
		SupportsHeatmap:       true,
		SupportsRawQuery:      true,
		TraceSource:           "otel",
	},
	// GCP Cloud Trace: no other capability is declared for it.
	"gcp": {
		TraceSourcePassthrough: true,
	},
}

func getProviderCapabilities(ctx *security.RequestContext, accountId, provider, integrationSource, providerType string) ProviderCapabilities {
	if provider == "" {
		return ProviderCapabilities{}
	}
	var caps ProviderCapabilities

	// Apply static per-provider capabilities.
	if s, ok := allProviderCaps[provider]; ok {
		caps.SupportsServiceMap = s.SupportsServiceMap
		caps.SupportsTraceGrouping = s.SupportsTraceGrouping
		caps.SupportsHeatmap = s.SupportsHeatmap
		caps.SupportsCrossZoneCommunication = s.SupportsCrossZoneCommunication
		caps.SupportsRawQuery = s.SupportsRawQuery
	}

	// Dynamic: log grouping is advertised iff the resolved source implements
	// LogGroupSource (covers LogSource impls and dedicated fallback sources
	// like PrometheusLogGroupSource / DynatraceLogGroupSource).
	if _, err := getLogGroupSource(provider, integrationSource); err == nil {
		caps.SupportsLogGroups = true
	}

	// Interface-derived capabilities: operator list, label mapping, optional interfaces.
	// resolvedSource carries the source out of the switch so the operator descriptors
	// below can pick up its operator↔data-type override, if it declares one.
	var resolvedSource any
	switch providerType {
	case "logs":
		source, err := getLogSource(provider, integrationSource)
		if err == nil {
			resolvedSource = source
			caps.SupportedOperators = source.GetSupportedOperators()
			_, caps.SupportsAutoQuery = source.(PlaybookQueryGenerator)
			_, caps.SupportsLogCount = source.(LogCountSource)
			// Full canonical to provider merge: provider default, then tenant, account,
			// provider config and finally the integration's own mapping. Skip the merge
			// when accountId is empty: with no account the lookup can only return the
			// provider defaults, so there's nothing to merge.
			if accountId != "" {
				merged := getMergedLabelMapping(ctx, accountId, source)
				caps.LabelMappings = merged
				caps.CanonicalFields = canonicalLogFieldNamesFor(source, merged)
			} else {
				// No account: the merge can only return provider defaults, but the
				// vocabulary does not depend on the account, so it is still honest.
				caps.CanonicalFields = canonicalLogFieldNamesFor(source, source.GetLabelMapping())
			}
		} else {
			slog.Warn("getProviderCapabilities: failed to get log source", "provider", provider, "error", err)
		}
	case "traces":
		source, err := resolveTraceSource(ctx, accountId, provider, integrationSource)
		if err == nil {
			resolvedSource = source
			caps.SupportedOperators = source.GetSupportedOperators()
			// Every trace provider runs a raw query (#41426), so this is true unless the
			// backend exposes no endpoint one could be sent to at all. Derived rather than
			// read from allProviderCaps, whose single bool spans logs, metrics AND traces
			// at once and for traces was wrong in both directions: ES and OpenObserve said
			// true while discarding the query, Jaeger and Chronosphere said false while
			// honouring it. Logs and metrics still read the static value — their own drift
			// is a separate sweep.
			caps.SupportsRawQuery = rawTraceQueryUnsupportedReason(source) == ""
			// Derived from the reader that enforces it, so the rule a client is told and
			// the rule a By Traces request is judged by are the same sentence (#41495).
			caps.ByTraceNaturalOrderOnly = byTraceNaturalOrderOnlyReason(source) != ""
			// Full canonical→provider merge (static ∪ tenant ∪ account ∪ dynamic).
			// Skip the merge when accountId is empty: with no account the lookup
			// can only return the static defaults, so there's nothing to merge.
			if accountId != "" {
				caps.LabelMappings = getMergedTraceLabelMapping(ctx, accountId,
					providerRef{Provider: provider, Source: integrationSource}, source)
			} else {
				caps.LabelMappings = source.GetLabelMapping()
			}
		} else {
			// The reader is the authority on raw-query support, so with no reader there is
			// no honest answer — and the static table's value is exactly the thing that was
			// unreliable. Withdraw the claim rather than inherit it.
			caps.SupportsRawQuery = false
			slog.Warn("getProviderCapabilities: failed to get trace source", "provider", provider, "error", err)
		}
	case "metrics":
		source, err := getMetricsSource(provider, integrationSource)
		if err == nil {
			resolvedSource = source
			caps.SupportedOperators = source.GetSupportedOperators()
			// No metric label mapping today — metric sources don't implement
			// GetLabelMapping; LabelMappings stays empty for metrics.
		} else {
			slog.Warn("getProviderCapabilities: failed to get metrics source", "provider", provider, "error", err)
		}
		caps.SupportsAlertRules, caps.AlertRulesReason = alertRuleCapability(ctx, accountId, provider, integrationSource)
	}

	// Descriptors carry the operator↔data-type matrix the UI filters its per-label
	// operator menu with. Apply the source's override here — the single point where
	// descriptors are built — so the menu the UI offers and the rule the log validator
	// enforces resolve identically and can never drift apart.
	caps.SupportedOperatorDescriptors = applyOperatorDataTypeOverrides(
		query.DescribeOperators(caps.SupportedOperators), resolvedSource)
	return caps
}

// alertRuleCapability says whether Create Alert can write a rule for this metrics
// provider. Only the two Prometheus transports are decided here, because they are
// the two that fail after the form is filled in: the in-cluster path lands a
// PrometheusRule CR through the agent, so it needs one connected; the direct path
// writes to the ruler API, so the integration must declare one. Other providers
// keep the answer the UI already assumes.
func alertRuleCapability(ctx *security.RequestContext, accountId, provider, integrationSource string) (bool, string) {
	if provider != "prometheus" || accountId == "" {
		return true, ""
	}
	if integrationSource == "user" {
		return alertrule.PrometheusRulerConfigured(ctx, accountId)
	}
	if !eventrule.IsK8sAgentConnected(accountId) {
		return false, "no k8s agent is connected for this account — alert rules for an in-cluster Prometheus are written by the agent"
	}
	return true, ""
}

func GetDefaultProvider(context *security.RequestContext, accountId, providerType, providerSource, requestedProvider string) (*DefaultProviderResponse, error) {
	// requestedProvider (empty for the default-provider case) pins resolution to a
	// specific provider so the logs tab can seed an overridden provider's index.
	defaultProvider, integrationSource, integrationDto, err := getLogsMetricsTracesProviderWithIntegration(context, accountId, requestedProvider, providerType, providerSource)
	if err != nil {
		return nil, err
	}
	caps := getProviderCapabilities(context, accountId, defaultProvider, integrationSource, providerType)
	integrationId := ""
	if integrationDto != nil {
		integrationId = integrationDto.Id
	}
	return &DefaultProviderResponse{
		Provider:           defaultProvider,
		IntegrationSource:  integrationSource,
		IntegrationId:      integrationId,
		DefaultIndex:       readIndexFromIntegration(context, integrationDto, providerType, accountId),
		Capabilities:       caps,
		AvailableProviders: listAvailableProviders(context, accountId, providerType),
	}, nil
}

// listAvailableProviders returns the active providers that can serve the
// requested provider_type for the account — the account's active (non-disabled)
// user-configured integrations plus the agent-detected provider (loki / ES /
// prometheus / signoz / chronosphere, source "agent") — each with its supported
// query operators for that type. Capability is derived from the same source
// factories used by getProviderCapabilities (pure switch statements, no side
// effects), so non-observability integrations (slack, jira, …) resolve no
// source and are naturally excluded. Returns an empty slice on lookup failure —
// the available list is auxiliary and must never fail default-provider resolution.
func listAvailableProviders(context *security.RequestContext, accountId, providerType string) []AvailableProvider {
	servesType := func(provider, source string) bool {
		switch providerType {
		case "logs":
			_, err := getLogSource(provider, source)
			return err == nil
		case "traces":
			_, err := getTraceSource(provider, source)
			return err == nil
		case "metrics":
			_, err := getMetricsSource(provider, source)
			return err == nil
		default:
			return false
		}
	}

	// The agent's ClickHouse is linked to nearly every cluster through traces, but it
	// serves logs only where the cluster collects them there.
	clickHouseLogsOffered := func() bool {
		collected, err := clickHouseLogsCollected(context, accountId)
		if err != nil {
			context.GetLogger().Warn("listAvailableProviders: failed to read whether ClickHouse collects logs",
				"account_id", accountId, "error", err)
			return false
		}
		return collected
	}

	seen := map[string]bool{}
	available := []AvailableProvider{}
	add := func(provider, source string) {
		if provider == "" || seen[provider] || !servesType(provider, source) {
			return
		}
		if providerType == "logs" && provider == "otel_clickhouse" && !clickHouseLogsOffered() {
			return
		}
		seen[provider] = true
		caps := getProviderCapabilities(context, accountId, provider, source, providerType)
		available = append(available, AvailableProvider{
			Provider:                     provider,
			SupportedOperators:           caps.SupportedOperators,
			SupportedOperatorDescriptors: caps.SupportedOperatorDescriptors,
		})
	}

	// User-configured integrations.
	integrations, err := core.ListActiveIntegrationsForAccount(context, accountId)
	if err != nil {
		context.GetLogger().Warn("listAvailableProviders: failed to list active integrations",
			"account_id", accountId, "error", err)
	}
	for _, integration := range integrations {
		add(integration.Type, integration.Source)
	}

	// Agent-detected provider (source "agent"). Mirrors the per-type resolution
	// in getLogsMetricsTracesProviderWithIntegration so the two paths can't drift.
	add(agentProviderForType(context, accountId, providerType), "agent")

	return available
}

// agentProviderForType resolves the provider name the connected agent exposes
// for the given provider_type, or "" when none is configured. Kept in sync with
// the agent branch of getLogsMetricsTracesProviderWithIntegration.
func agentProviderForType(context *security.RequestContext, accountId, providerType string) string {
	agentDetails, err := account.GetAgentConnectionDetails(accountId)
	if err != nil {
		// No connected agent (or lookup failure) — agent providers simply absent.
		context.GetLogger().Debug("agentProviderForType: no agent connection details",
			"account_id", accountId, "error", err)
		return ""
	}
	isChronosphere := agentDetails.Features.PrometheusUrl != nil &&
		strings.Contains(*agentDetails.Features.PrometheusUrl, "chronosphere")
	switch providerType {
	case "logs":
		if agentDetails.Features.LogsConnectionProvider != nil {
			return *agentDetails.Features.LogsConnectionProvider
		}
	case "traces":
		if agentDetails.Features.TraceProvider != nil {
			if isChronosphere {
				return "chronosphere"
			}
			return *agentDetails.Features.TraceProvider
		}
	case "metrics":
		if agentDetails.Features.PrometheusUrl != nil {
			if isChronosphere {
				return "chronosphere"
			}
			return "prometheus"
		}
	}
	return ""
}

// readIndexFromIntegration reads the log_index / metrics_index / trace_index
// config value from the supplied integration. When the integration carries a
// per-account index_account_mapping (ES "Advanced Settings"), a non-empty
// override for accountId wins over the top-level value. Returns an empty string
// when no integration was matched or the entry is unset.
func readIndexFromIntegration(ctx *security.RequestContext, integrationDto *core.IntegrationDto, providerType string, accountId string) string {
	if integrationDto == nil {
		return ""
	}
	var configName string
	switch providerType {
	case "logs":
		configName = "log_index"
	case "metrics":
		configName = "metrics_index"
	case "traces":
		configName = "trace_index"
	default:
		return ""
	}
	// Splunk Enterprise stores its indexes under its own keys, so the generic names above
	// read as unset and default_index came back empty for every Splunk account.
	if integrationDto.Type == integrations.IntegrationSplunkEnterprise {
		configName = map[string]string{
			"logs":    integrations.SplunkEnterpriseConfigLogIndex,
			"metrics": integrations.SplunkEnterpriseConfigMetricIndex,
			"traces":  integrations.SplunkEnterpriseConfigTraceIndex,
		}[providerType]
	}
	// Per-account override (ES Advanced Settings) takes precedence. The value is
	// absent on non-ES integrations, so this is a no-op there.
	if mapping, err := core.GetIntegrationConfigValueByName(ctx, integrationDto.Id, ElasticsearchIndexAccountMapping); err == nil {
		if override := resolveESIndexOverride(mapping, accountId, providerType); override != "" {
			return override
		}
	}
	value, err := core.GetIntegrationConfigValueByName(ctx, integrationDto.Id, configName)
	if err != nil {
		ctx.GetLogger().Warn("readIndexFromIntegration: failed to read config value",
			"integration_id", integrationDto.Id, "name", configName, "error", err)
		return ""
	}
	return value
}

// ListProviderCapabilities returns the default provider capabilities for logs, traces, and metrics.
// It reuses GetLogsMetricsTracesProvider (the same logic as get_default_provider) for each type,
// so only the account's configured default integration per type is returned.
func ListProviderCapabilities(ctx *security.RequestContext, accountId string) ([]ProviderCapabilityEntry, error) {
	result := []ProviderCapabilityEntry{}
	for _, providerType := range []string{"logs", "traces", "metrics"} {
		provider, source, integrationDto, err := getLogsMetricsTracesProviderWithIntegration(ctx, accountId, "", providerType, "")
		if err != nil || provider == "" {
			continue
		}
		caps := getProviderCapabilities(ctx, accountId, provider, source, providerType)
		// Surface the account's resolved default index (per-account ES Advanced Settings
		// mapping → top-level {trace,log,metrics}_index), matching get_default_provider.
		// Lets consumers that read the shared capabilities list (e.g. the Cross-Zone /
		// Group trace subtabs) scope queries to the same index without a second call.
		caps.DefaultIndex = readIndexFromIntegration(ctx, integrationDto, providerType, accountId)
		result = append(result, ProviderCapabilityEntry{
			Provider:     provider,
			ProviderType: providerType,
			Capabilities: caps,
		})
	}
	return result, nil
}

func getTraceSourceForAccount(ctx *security.RequestContext, accountId string, traceProviderStr string, traceProviderSource string) (TraceSource, error) {
	if accountId == "" {
		return nil, fmt.Errorf("account_id is required")
	}

	traceProvider, integrationSource, err := GetLogsMetricsTracesProvider(ctx, accountId, traceProviderStr, "traces", traceProviderSource)
	if err != nil {
		return nil, err
	}

	if traceProvider == "" {
		return nil, fmt.Errorf("observability: trace provider (trace_provider) is required")
	}

	source, err := resolveTraceSource(ctx, accountId, traceProvider, integrationSource)
	return source, err
}

func GetTracesLabelValues(context *security.RequestContext, labelValuesRequest TracesV3LabelValuesRequest) (_ common.OpenTelemetryTraceLabelValues, retErr error) {
	defer func() {
		retErr = providerCallError(context, "traces", labelValuesRequest.AccountId, labelValuesRequest.ProviderType, labelValuesRequest.ProviderSource, retErr)
	}()
	if labelValuesRequest.AccountId == "" {
		return common.OpenTelemetryTraceLabelValues{}, fmt.Errorf("account_id is required")
	}

	traceProvider, integrationSource, err := GetLogsMetricsTracesProvider(context, labelValuesRequest.AccountId, labelValuesRequest.ProviderType, "traces", labelValuesRequest.ProviderSource)
	if err != nil {
		return common.OpenTelemetryTraceLabelValues{}, err
	}

	if traceProvider == "" {
		return common.OpenTelemetryTraceLabelValues{}, fmt.Errorf("GetTracesLabelValues: trace provider (trace_provider) is required")
	}
	source, err := resolveTraceSource(context, labelValuesRequest.AccountId, traceProvider, integrationSource)
	if err != nil {
		return common.OpenTelemetryTraceLabelValues{}, err
	}
	filteringMap := getMergedTraceLabelMapping(context, labelValuesRequest.AccountId,
		providerRef{Provider: traceProvider, Source: integrationSource}, source)
	labelValuesRequest.QueryRequest.Where = convertWhereClauseWithMApping(labelValuesRequest.QueryRequest.Where, filteringMap)
	if msg, err := applyTraceSourceFilter(context, labelValuesRequest.AccountId, traceProvider, &labelValuesRequest.QueryRequest.Where); err != nil {
		return common.OpenTelemetryTraceLabelValues{}, err
	} else if msg != "" {
		return common.OpenTelemetryTraceLabelValues{}, nil
	}

	return source.GetLabelValues(context, labelValuesRequest)
}

// canonicalTraceField is a provider-independent trace field with its value type.
type canonicalTraceField struct {
	name string
	typ  string
}

// canonicalTraceFields is the provider-independent trace field vocabulary the
// query builder / trace agents can always filter on, regardless of the resolved
// backend. It is surfaced by FetchTraceLabels alongside any account/tenant
// trace_labels overrides.
var canonicalTraceFields = []canonicalTraceField{
	{"service_name", "string"},
	{"workload_name", "string"},
	// Source-side counterpart of destination_workload_namespace below. It was missing while its
	// destination twin was listed, so it was advertised by no provider — meaning the canonical
	// path could not filter traces by the namespace the span came FROM, and (once validation is
	// on) a query using it was told the field does not exist. It is a real column on every
	// backend that has one: the ClickHouse trace projection, Datadog (kube_namespace),
	// Dynatrace and New Relic (k8s.namespace.name).
	{"workload_namespace", "string"},
	{"span_name", "string"},
	{"trace_id", "string"},
	{"duration_ns", "integer"},
	{"http_status_code", "integer"},
	{"status_code", "string"},
	{"resource", "string"},
	{"destination_workload_name", "string"},
	{"destination_workload_namespace", "string"},
}

// TracePassthroughTraceSource is implemented by a source that consumes the canonical
// trace field names unchanged, so its GetLabelMapping carries convenience aliases only
// and says nothing about which canonical fields the backend resolves.
//
// The marker exists because "publishes a mapping" and "declares its resolvable field
// set" are different claims that happened to coincide until they did not: ClickHouse
// gained an alias mapping (`namespace` -> `workload_namespace`) to make those filters
// rewrite correctly, which silently collapsed its advertised vocabulary from the ten
// canonical fields to those three alias keys. A source that renames a few names must be
// able to say so without also claiming it can resolve nothing else.
type TracePassthroughTraceSource interface {
	// TraceFieldsArePassthrough reports that the backend accepts the canonical field
	// names directly, whatever aliases GetLabelMapping additionally defines.
	TraceFieldsArePassthrough() bool
}

// providerDeclaresTraceFields reports whether the source declares which canonical fields
// it resolves. A source that publishes no static mapping has declared nothing, so the
// full canonical set stays advertised for it; so has one that marks itself passthrough,
// whose mapping renames names rather than restricting them.
//
// Deliberately reads the STATIC mapping, never the merged one. getMergedTraceLabelMapping
// folds in tenant/account trace_labels overrides, which are additive everywhere else;
// testing the merged map would let a single override flip a passthrough provider into
// "declared" mode and collapse its advertised list to that one key.
func providerDeclaresTraceFields(source TraceSource) bool {
	if p, ok := source.(TracePassthroughTraceSource); ok && p.TraceFieldsArePassthrough() {
		return false
	}
	return len(source.GetLabelMapping()) > 0
}

// FetchTraceLabels returns the trace labels usable for the account's resolved trace
// provider: the canonical trace fields this provider can actually resolve (typed)
// unioned with the merged label mapping keys (static ∪ tenant ∪ account ∪ dynamic) and,
// when the source supports it (TraceLabelKeysSource, e.g. otel_clickhouse), the label
// keys actually present in the backend for the time window. Deduped, canonical-first.
// Live discovery failures degrade gracefully to the derived set.
func FetchTraceLabels(context *security.RequestContext, request FetchTraceLabelRequest) (_ TraceLabelsResponse, retErr error) {
	defer func() {
		retErr = providerCallError(context, "traces", request.AccountId, request.ProviderType, request.ProviderSource, retErr)
	}()
	if request.AccountId == "" {
		return TraceLabelsResponse{}, fmt.Errorf("account_id is required")
	}

	traceProvider, integrationSource, err := GetLogsMetricsTracesProvider(context, request.AccountId, request.ProviderType, "traces", request.ProviderSource)
	if err != nil {
		return TraceLabelsResponse{}, err
	}
	if traceProvider == "" {
		return TraceLabelsResponse{}, fmt.Errorf("FetchTraceLabels: trace provider (trace_provider) is required")
	}
	source, err := resolveTraceSource(context, request.AccountId, traceProvider, integrationSource)
	if err != nil {
		return TraceLabelsResponse{}, err
	}

	// Live per-provider label-key discovery; sources without a discovery API return an
	// empty slice. On error keep the derived set so the action never hard-fails on a
	// backend hiccup.
	discovered, keyErr := source.QueryLabels(context, request)
	if keyErr != nil {
		context.GetLogger().Warn("FetchTraceLabels: live label discovery failed, using derived labels", "provider", traceProvider, "error", keyErr)
		discovered = nil
	}

	merged := getMergedTraceLabelMapping(context, request.AccountId,
		providerRef{Provider: traceProvider, Source: integrationSource}, source)
	return TraceLabelsResponse{Labels: buildTraceLabels(merged, providerDeclaresTraceFields(source), discovered)}, nil
}

// buildTraceLabels returns the trace field set the caller may filter on for this
// provider: the canonical fields it can actually RESOLVE, unioned with the keys of the
// merged label mapping and any backend-discovered labels, deduped and canonical-first.
// Canonical fields carry their value type in attributes; mapping/discovered keys carry
// an empty (non-null) attributes object. Pure helper (no I/O) so the union/dedup
// behaviour is unit-testable.
//
// providerDeclares says whether this provider publishes a static label mapping (see
// providerDeclaresTraceFields). When it does, that mapping is taken as its statement of
// what it can resolve and a canonical field is advertised only if the merged mapping
// contains it or the backend reported it live. When it does not, the provider has said
// nothing and the full canonical set is advertised as before.
//
// Advertising the full vocabulary unconditionally told the trace agent it could filter on
// fields the backend has never heard of; those filters match nothing and return no error,
// so "this provider cannot answer that" was reported as "there are no such traces".
func buildTraceLabels(mergedMapping map[string]string, providerDeclares bool, discovered []OutputTraceLabel) []OutputTraceLabel {
	seen := make(map[string]struct{})
	// A provider that publishes no mapping has declared nothing, so every canonical field
	// stays advertised for it; one that does publish a mapping is taken at its word. The
	// lookup set is only built in the second case.
	advertiseCanonical := func(string) bool { return true }
	if providerDeclares {
		resolvable := make(map[string]struct{}, len(mergedMapping)+len(discovered))
		for key := range mergedMapping {
			resolvable[key] = struct{}{}
		}
		for _, d := range discovered {
			resolvable[d.Label] = struct{}{}
		}
		advertiseCanonical = func(name string) bool {
			_, ok := resolvable[name]
			return ok
		}
	}
	labels := make([]OutputTraceLabel, 0, len(canonicalTraceFields)+len(mergedMapping)+len(discovered))
	appendLabel := func(key, typ string) {
		if key == "" {
			return
		}
		if _, ok := seen[key]; ok {
			return
		}
		seen[key] = struct{}{}
		// Attributes always defaults to an empty object (never null); canonical
		// fields carry their value type, mapping/discovered keys stay {}.
		attrs := map[string]any{}
		if typ != "" {
			attrs["type"] = typ
		}
		labels = append(labels, OutputTraceLabel{Label: key, Attributes: attrs})
	}

	for _, field := range canonicalTraceFields {
		if !advertiseCanonical(field.name) {
			continue
		}
		appendLabel(field.name, field.typ)
	}
	// Mapping + discovered keys have no known type — attributes stay {}.
	for key := range mergedMapping {
		appendLabel(key, "")
	}
	for _, d := range discovered {
		appendLabel(d.Label, "")
	}

	return labels
}

// TraceRegexFilteringSource is implemented by a trace source whose query builder
// has a case for the regex operators it names.
//
// Support is opt-in because the default is unsafe. Most trace builders read the
// operators they know out of the where clause and skip the rest, so a regex sent
// to one of them runs as no filter at all: the request succeeds and answers with
// every span, which the caller reads as the matching ones. A source that does
// not name an operator here is never handed it.
type TraceRegexFilteringSource interface {
	TraceRegexOperators() []query.BinaryWhereClauseType
}

// traceRegexOperatorLabels names the regex operators the way a filter builder shows them.
var traceRegexOperatorLabels = map[query.BinaryWhereClauseType]string{
	query.Regex:  "matches regex",
	query.NRegex: "does not match regex",
}

// validateTraceWhere refuses a regex filter the resolved source cannot run. It is
// run on the CALLER's clause, before the account's standing trace filters are
// merged in, so it can only ever refuse what the caller asked for.
func validateTraceWhere(source TraceSource, where query.QueryWhereClause) error {
	var supported []query.BinaryWhereClauseType
	if s, ok := source.(TraceRegexFilteringSource); ok {
		supported = s.TraceRegexOperators()
	}
	for _, op := range []query.BinaryWhereClauseType{query.Regex, query.NRegex} {
		if whereUsesOperator(where, op) && !slices.Contains(supported, op) {
			return fmt.Errorf("a %q filter is not supported by this account's trace provider; filter with a pattern or a list of values instead", traceRegexOperatorLabels[op])
		}
	}
	return nil
}

// whereUsesOperator reports whether any condition in the clause, at any depth of
// _and / _or / _not, uses one of the given operators.
func whereUsesOperator(where query.QueryWhereClause, operators ...query.BinaryWhereClauseType) bool {
	for _, ops := range where.Binary {
		for op := range ops {
			if slices.Contains(operators, op) {
				return true
			}
		}
	}
	for _, sub := range where.And {
		if whereUsesOperator(sub, operators...) {
			return true
		}
	}
	for _, sub := range where.Or {
		if whereUsesOperator(sub, operators...) {
			return true
		}
	}
	return where.Not != nil && whereUsesOperator(*where.Not, operators...)
}

func GetGroupedTraces(context *security.RequestContext, TraceQuery TracesV3Request) (_ []TraceGroupingValues, retErr error) {
	defer func() {
		retErr = providerCallError(context, "traces", TraceQuery.AccountId, TraceQuery.ProviderType, TraceQuery.ProviderSource, retErr)
	}()
	if TraceQuery.AccountId == "" {
		return []TraceGroupingValues{}, fmt.Errorf("account_id is required")
	}

	traceProvider, integrationSource, err := GetLogsMetricsTracesProvider(context, TraceQuery.AccountId, TraceQuery.ProviderType, "traces", TraceQuery.ProviderSource)
	if err != nil {
		return []TraceGroupingValues{}, err
	}

	if traceProvider == "" {
		return []TraceGroupingValues{}, fmt.Errorf("GetTracesLabelValues: trace provider (trace_provider) is required")
	}
	source, err := resolveTraceSource(context, TraceQuery.AccountId, traceProvider, integrationSource)
	if err != nil {
		return []TraceGroupingValues{}, err
	}
	if err := validateTraceWhere(source, TraceQuery.QueryRequest.Where); err != nil {
		return []TraceGroupingValues{}, err
	}
	if err := ApplyDefaultTraceFilters(context, &TraceQuery); err != nil {
		return []TraceGroupingValues{}, err
	}
	// Resolved, not static — see the note in GetTraces.
	filteringMap := getMergedTraceLabelMapping(context, TraceQuery.AccountId,
		providerRef{Provider: traceProvider, Source: integrationSource}, source)
	TraceQuery.QueryRequest.Where = convertWhereClauseWithMApping(TraceQuery.QueryRequest.Where, filteringMap)
	if msg, err := applyTraceSourceFilter(context, TraceQuery.AccountId, traceProvider, &TraceQuery.QueryRequest.Where); err != nil {
		return []TraceGroupingValues{}, err
	} else if msg != "" {
		return []TraceGroupingValues{}, nil
	}

	return source.QueryGroupedTraces(context, TraceQuery)
}

func GetGroupedTracesCount(context *security.RequestContext, TraceQuery TracesV3Request) (_ common.OpenTelemetryTraceGroupCount, retErr error) {
	defer func() {
		retErr = providerCallError(context, "traces", TraceQuery.AccountId, TraceQuery.ProviderType, TraceQuery.ProviderSource, retErr)
	}()
	if TraceQuery.AccountId == "" {
		return common.OpenTelemetryTraceGroupCount{}, fmt.Errorf("account_id is required")
	}

	traceProvider, integrationSource, err := GetLogsMetricsTracesProvider(context, TraceQuery.AccountId, TraceQuery.ProviderType, "traces", TraceQuery.ProviderSource)
	if err != nil {
		return common.OpenTelemetryTraceGroupCount{}, err
	}

	if traceProvider == "" {
		return common.OpenTelemetryTraceGroupCount{}, fmt.Errorf("GetGroupedTracesCount: trace provider (trace_provider) is required")
	}
	source, err := resolveTraceSource(context, TraceQuery.AccountId, traceProvider, integrationSource)
	if err != nil {
		return common.OpenTelemetryTraceGroupCount{}, err
	}
	if err := validateTraceWhere(source, TraceQuery.QueryRequest.Where); err != nil {
		return common.OpenTelemetryTraceGroupCount{}, err
	}
	if err := ApplyDefaultTraceFilters(context, &TraceQuery); err != nil {
		return common.OpenTelemetryTraceGroupCount{}, err
	}
	// Resolved, not static — see the note in GetTraces.
	filteringMap := getMergedTraceLabelMapping(context, TraceQuery.AccountId,
		providerRef{Provider: traceProvider, Source: integrationSource}, source)
	TraceQuery.QueryRequest.Where = convertWhereClauseWithMApping(TraceQuery.QueryRequest.Where, filteringMap)
	if msg, err := applyTraceSourceFilter(context, TraceQuery.AccountId, traceProvider, &TraceQuery.QueryRequest.Where); err != nil {
		return common.OpenTelemetryTraceGroupCount{}, err
	} else if msg != "" {
		return common.OpenTelemetryTraceGroupCount{}, nil
	}

	return source.QueryGroupedTracesCount(context, TraceQuery)
}

func GetTraceHeatMap(context *security.RequestContext, TracesHeatMapRequest TracesHeatMapRequest) (_ []common.OpenTelemetryTraceHeatMap, retErr error) {
	defer func() {
		retErr = providerCallError(context, "traces", TracesHeatMapRequest.AccountId, TracesHeatMapRequest.ProviderType, TracesHeatMapRequest.ProviderSource, retErr)
	}()
	if TracesHeatMapRequest.AccountId == "" {
		return []common.OpenTelemetryTraceHeatMap{}, fmt.Errorf("account_id is required")
	}

	traceProvider, integrationSource, err := GetLogsMetricsTracesProvider(context, TracesHeatMapRequest.AccountId, TracesHeatMapRequest.ProviderType, "traces", TracesHeatMapRequest.ProviderSource)
	if err != nil {
		return []common.OpenTelemetryTraceHeatMap{}, err
	}

	if traceProvider == "" {
		return []common.OpenTelemetryTraceHeatMap{}, fmt.Errorf("GetGroupedTracesCount: trace provider (trace_provider) is required")
	}
	source, err := resolveTraceSource(context, TracesHeatMapRequest.AccountId, traceProvider, integrationSource)
	if err != nil {
		return []common.OpenTelemetryTraceHeatMap{}, err
	}

	return source.QueryTracesHeatmap(context, TracesHeatMapRequest)
}

func CountTraces(context *security.RequestContext, fetchTracesRequest TracesV3Request) (_ common.OpenTelemetryTraceCount, retErr error) {
	defer func() {
		retErr = providerCallError(context, "traces", fetchTracesRequest.AccountId, fetchTracesRequest.ProviderType, fetchTracesRequest.ProviderSource, retErr)
	}()
	if fetchTracesRequest.AccountId == "" {
		return common.OpenTelemetryTraceCount{}, fmt.Errorf("account_id is required")
	}

	traceProvider, integrationSource, err := GetLogsMetricsTracesProvider(context, fetchTracesRequest.AccountId, fetchTracesRequest.ProviderType, "traces", fetchTracesRequest.ProviderSource)
	if err != nil {
		return common.OpenTelemetryTraceCount{}, err
	}

	if traceProvider == "" {
		return common.OpenTelemetryTraceCount{}, fmt.Errorf("CountTraces trace provider (trace_provider) is required")
	}

	source, err := resolveTraceSource(context, fetchTracesRequest.AccountId, traceProvider, integrationSource)
	if err != nil {
		return common.OpenTelemetryTraceCount{}, err
	}
	// A raw query bypasses the clause pipeline — see the note in GetTraces.
	rawQuery := hasRawTraceQuery(fetchTracesRequest)
	if !rawQuery {
		if err := validateTraceWhere(source, fetchTracesRequest.QueryRequest.Where); err != nil {
			return common.OpenTelemetryTraceCount{}, err
		}
	}
	if err := ApplyDefaultTraceFilters(context, &fetchTracesRequest); err != nil {
		return common.OpenTelemetryTraceCount{}, err
	}
	if !rawQuery {
		// Resolved, not static — see the note in GetTraces.
		filteringMap := getMergedTraceLabelMapping(context, fetchTracesRequest.AccountId,
			providerRef{Provider: traceProvider, Source: integrationSource}, source)
		fetchTracesRequest.QueryRequest.Where = convertWhereClauseWithMApping(fetchTracesRequest.QueryRequest.Where, filteringMap)
		if msg, err := applyTraceSourceFilter(context, fetchTracesRequest.AccountId, traceProvider, &fetchTracesRequest.QueryRequest.Where); err != nil {
			return common.OpenTelemetryTraceCount{}, err
		} else if msg != "" {
			return common.OpenTelemetryTraceCount{}, nil
		}
	}

	return source.CountTraces(context, fetchTracesRequest)
}

var ErrTraceProviderNotConfigured = errors.New("GetTraces trace provider (trace_provider) is required")

func GetTraces(context *security.RequestContext, fetchTracesRequest TracesV3Request) (_ TracesResult, retErr error) {
	defer func() {
		retErr = providerCallError(context, "traces", fetchTracesRequest.AccountId, fetchTracesRequest.ProviderType, fetchTracesRequest.ProviderSource, retErr)
	}()
	if fetchTracesRequest.AccountId == "" {
		return TracesResult{}, fmt.Errorf("account_id is required")
	}

	traceProvider, integrationSource, err := GetLogsMetricsTracesProvider(context, fetchTracesRequest.AccountId, fetchTracesRequest.ProviderType, "traces", fetchTracesRequest.ProviderSource)
	if err != nil {
		return TracesResult{}, err
	}

	if traceProvider == "" {
		return TracesResult{}, ErrTraceProviderNotConfigured
	}
	source, err := resolveTraceSource(context, fetchTracesRequest.AccountId, traceProvider, integrationSource)
	if err != nil {
		return TracesResult{}, err
	}
	// A raw provider query (Code mode) replaces the canonical where clause rather than
	// adding to it, so the whole clause pipeline below is skipped for it. This is not an
	// optimisation: applyTraceSourceFilter returns an explained EMPTY RESULT for a
	// trace_source the provider cannot satisfy, which would short-circuit the request and
	// the raw query would never execute at all. Validation and label mapping would equally
	// be judging a clause that is never sent.
	rawQuery := hasRawTraceQuery(fetchTracesRequest)
	// Dropping the builder filter is reported, never silent: the raw query wins, and the
	// caller is told its where clause did not contribute.
	rawIgnoredWhere := rawQuery && hasWhereData(fetchTracesRequest.QueryRequest.Where)
	if !rawQuery {
		if err := validateTraceWhere(source, fetchTracesRequest.QueryRequest.Where); err != nil {
			return TracesResult{}, err
		}
	}
	// Scope the request to the account's standing trace filters BEFORE the label
	// mapping below: the filters are canonical field names, so they must be
	// translated by the same mapping every other clause goes through. This also
	// puts them inside the ValidateRequest snapshot and the executed-query
	// recording, so an empty result names the filter that caused it. Runs for a raw
	// query too — it fails closed there, refusing rather than dropping the operator's
	// standing scope.
	if err := ApplyDefaultTraceFilters(context, &fetchTracesRequest); err != nil {
		return TracesResult{}, err
	}
	if !rawQuery {
		// The RESOLVED mapping, not the provider's static one. Every trace query path used
		// source.GetLabelMapping() here, so a tenant or account trace_labels override reached
		// the label listing and the empty-result diagnosis (both of which already merged) but
		// never the query itself — the mapping was configurable and inert. It is also what
		// keeps the Advanced Settings panel honest: the panel renders a projection of this
		// same resolve, so a mapping it names as the winner is the one that runs.
		filteringMap := getMergedTraceLabelMapping(context, fetchTracesRequest.AccountId,
			providerRef{Provider: traceProvider, Source: integrationSource}, source)
		fetchTracesRequest.QueryRequest.Where = convertWhereClauseWithMApping(fetchTracesRequest.QueryRequest.Where, filteringMap)
		// A trace_source filter this provider can never satisfy (e.g. eBPF on a provider with
		// no eBPF spans) returns an explained empty result. Query stays empty: nothing ran.
		if msg, err := applyTraceSourceFilter(context, fetchTracesRequest.AccountId, traceProvider, &fetchTracesRequest.QueryRequest.Where); err != nil {
			return TracesResult{Provider: traceProvider}, err
		} else if msg != "" {
			return TracesResult{Traces: []common.OpenTelemetryTrace{}, Suggestion: msg, Provider: traceProvider}, nil
		}
	}

	var referencedLabels map[string]struct{}
	var referencedValues map[string][]whereFieldValue
	if fetchTracesRequest.ValidateRequest {
		referencedLabels = map[string]struct{}{}
		collectWhereFieldNames(fetchTracesRequest.QueryRequest.Where, referencedLabels)
		referencedValues = map[string][]whereFieldValue{}
		collectWhereFieldValues(fetchTracesRequest.QueryRequest.Where, referencedValues)
	}

	traces, err := source.QueryTraces(context, fetchTracesRequest)

	// Resolve the query that was actually used so callers (the enrichers, the LLM agent) can
	// record it — including on the empty-result diagnosis early-returns below and the error
	// return, not just the success path: an empty card is exactly where a reader needs to
	// know what ran. Resolved AFTER QueryTraces so sources that normalise the clause while
	// executing (ClickHouse injects the time filter) report the normalised query, and after
	// convertWhereClauseWithMApping above so the clause is in provider space either way.
	usedQuery := resolveExecutedTraceQuery(context, source, fetchTracesRequest)

	// A trace query that matched nothing — or failed outright — is frequently caused by a
	// mistyped field NAME (e.g. "namespace" where the provider has "workload_namespace") or a
	// mistyped VALUE (e.g. workload_name="services-serve"). The caller, notably an LLM agent,
	// cannot tell which. When the caller opts in via ValidateRequest, run the same ordered
	// diagnosis logs use and, on a hit, return a 200 with empty Traces and the actionable
	// message in Suggestion rather than an error: the diagnosis determined what to fix, it
	// didn't fail. Every check fails open, so a legitimately-empty query falls through.
	if fetchTracesRequest.ValidateRequest && (err != nil || len(traces) == 0) {
		logger := context.GetLogger()
		outcome := "none"
		defer func() {
			logger.Info("trace_query_empty_result_diagnosis",
				"account_id", fetchTracesRequest.AccountId,
				"provider", traceProvider,
				"had_backend_error", err != nil,
				"referenced_labels", len(referencedLabels),
				"referenced_value_fields", len(referencedValues),
				"outcome", outcome)
		}()

		mergedMap := getMergedTraceLabelMapping(context, fetchTracesRequest.AccountId,
			providerRef{Provider: traceProvider, Source: integrationSource}, source)
		if verr := validateReferencedTraceLabels(context, source, fetchTracesRequest, referencedLabels, mergedMap); verr != nil {
			outcome = "unknown_label_name"
			return TracesResult{Traces: []common.OpenTelemetryTrace{}, Suggestion: verr.Error(), Query: usedQuery, Provider: traceProvider}, nil
		}
		// Value suggestions only apply to a query that ran cleanly but matched nothing. On a
		// backend error the value-set fetch would be unreliable and the real error is more
		// useful, so gate this on an empty non-errored result.
		if err == nil && len(traces) == 0 {
			if verr := validateReferencedTraceLabelValues(context, source, fetchTracesRequest, referencedValues); verr != nil {
				outcome = "unknown_label_value"
				return TracesResult{Traces: []common.OpenTelemetryTrace{}, Suggestion: verr.Error(), Query: usedQuery, Provider: traceProvider}, nil
			}
		}
	}
	if err != nil {
		// Carry the executed query and resolved provider even on failure: the caller has no
		// other way to learn what actually ran, and Traces stays nil so callers that inspect
		// the result after a non-nil error are unaffected.
		return TracesResult{Query: usedQuery, Provider: traceProvider}, err
	}
	result := TracesResult{Traces: traces, Query: usedQuery, Provider: traceProvider}
	// Say so when a builder filter arrived alongside the raw query and lost. Silently
	// dropping a filter the caller supplied is the same class of dishonesty as silently
	// dropping the raw query was.
	if rawIgnoredWhere {
		result.Suggestion = "this result came from the raw provider query only — the filter-builder conditions sent with it were not applied; move them into the query text or clear the query to use the builder"
	}
	return result, nil
}

// resolveExecutedTraceQuery returns the provider query GetTraces just ran, for callers that
// asked for it via IncludeExecutedQuery. Mirrors the usedQuery block in FetchLogs: prefer the
// raw query when the caller supplied one, else the source's provider-native rendering, else
// the canonical where clause — which, already mapped into provider space, is exactly what a
// source that consumes the clause natively (Datadog, Jaeger, Chronosphere) was handed.
//
// Best-effort by design: a source whose GetQuery is unimplemented or fails is a reason to
// show the reader less, never to fail a query that already returned its traces.
func resolveExecutedTraceQuery(ctx *security.RequestContext, source TraceSource, req TracesV3Request) string {
	if !req.IncludeExecutedQuery {
		return ""
	}
	if req.Query != "" {
		return req.Query
	}
	if q, err := source.GetQuery(ctx, req); err != nil {
		ctx.GetLogger().Warn("GetTraces: GetQuery failed, falling back to the canonical where clause",
			"error", err, "account_id", req.AccountId)
	} else if q != "" {
		return q
	}
	if hasWhereData(req.QueryRequest.Where) {
		if b, mErr := json.Marshal(req.QueryRequest.Where); mErr == nil {
			return string(b)
		}
	}
	return ""
}

// GetRootSpansByTrace resolves the trace source and returns one root span per trace for the
// "By Traces" listing view. It mirrors GetTraces (provider resolution + label mapping) but
// dispatches to QueryRootSpansByTrace.
func GetRootSpansByTrace(context *security.RequestContext, fetchTracesRequest TracesV3Request) (_ []common.OpenTelemetryTrace, retErr error) {
	defer func() {
		retErr = providerCallError(context, "traces", fetchTracesRequest.AccountId, fetchTracesRequest.ProviderType, fetchTracesRequest.ProviderSource, retErr)
	}()
	if fetchTracesRequest.AccountId == "" {
		return nil, fmt.Errorf("account_id is required")
	}

	traceProvider, integrationSource, err := GetLogsMetricsTracesProvider(context, fetchTracesRequest.AccountId, fetchTracesRequest.ProviderType, "traces", fetchTracesRequest.ProviderSource)
	if err != nil {
		return nil, err
	}

	if traceProvider == "" {
		return nil, fmt.Errorf("GetRootSpansByTrace trace provider (trace_provider) is required")
	}
	source, err := resolveTraceSource(context, fetchTracesRequest.AccountId, traceProvider, integrationSource)
	if err != nil {
		return nil, err
	}
	// A raw query bypasses the clause pipeline — see the note in GetTraces. The root-span
	// narrowing itself lives in each reader (it is a where-clause condition for most of
	// them), so the reader refuses a raw query where that narrowing would be lost.
	rawQuery := hasRawTraceQuery(fetchTracesRequest)
	if !rawQuery {
		if err := validateTraceWhere(source, fetchTracesRequest.QueryRequest.Where); err != nil {
			return nil, err
		}
	}
	if err := ApplyDefaultTraceFilters(context, &fetchTracesRequest); err != nil {
		return nil, err
	}
	if !rawQuery {
		// Resolved, not static — see the note in GetTraces.
		filteringMap := getMergedTraceLabelMapping(context, fetchTracesRequest.AccountId,
			providerRef{Provider: traceProvider, Source: integrationSource}, source)
		fetchTracesRequest.QueryRequest.Where = convertWhereClauseWithMApping(fetchTracesRequest.QueryRequest.Where, filteringMap)
		if msg, err := applyTraceSourceFilter(context, fetchTracesRequest.AccountId, traceProvider, &fetchTracesRequest.QueryRequest.Where); err != nil {
			return []common.OpenTelemetryTrace{}, err
		} else if msg != "" {
			return []common.OpenTelemetryTrace{}, nil
		}
	}

	return source.QueryRootSpansByTrace(context, fetchTracesRequest)
}

// CountTracesByTrace resolves the trace source and returns the distinct-trace count for the
// "By Traces" listing view. It mirrors CountTraces but dispatches to CountTracesByTrace.
func CountTracesByTrace(context *security.RequestContext, fetchTracesRequest TracesV3Request) (_ common.OpenTelemetryTraceCount, retErr error) {
	defer func() {
		retErr = providerCallError(context, "traces", fetchTracesRequest.AccountId, fetchTracesRequest.ProviderType, fetchTracesRequest.ProviderSource, retErr)
	}()
	if fetchTracesRequest.AccountId == "" {
		return common.OpenTelemetryTraceCount{}, fmt.Errorf("account_id is required")
	}

	traceProvider, integrationSource, err := GetLogsMetricsTracesProvider(context, fetchTracesRequest.AccountId, fetchTracesRequest.ProviderType, "traces", fetchTracesRequest.ProviderSource)
	if err != nil {
		return common.OpenTelemetryTraceCount{}, err
	}

	if traceProvider == "" {
		return common.OpenTelemetryTraceCount{}, fmt.Errorf("CountTracesByTrace trace provider (trace_provider) is required")
	}

	source, err := resolveTraceSource(context, fetchTracesRequest.AccountId, traceProvider, integrationSource)
	if err != nil {
		return common.OpenTelemetryTraceCount{}, err
	}
	// A raw query bypasses the clause pipeline — see the note in GetTraces.
	rawQuery := hasRawTraceQuery(fetchTracesRequest)
	if !rawQuery {
		if err := validateTraceWhere(source, fetchTracesRequest.QueryRequest.Where); err != nil {
			return common.OpenTelemetryTraceCount{}, err
		}
	}
	if err := ApplyDefaultTraceFilters(context, &fetchTracesRequest); err != nil {
		return common.OpenTelemetryTraceCount{}, err
	}
	if !rawQuery {
		// Resolved, not static — see the note in GetTraces.
		filteringMap := getMergedTraceLabelMapping(context, fetchTracesRequest.AccountId,
			providerRef{Provider: traceProvider, Source: integrationSource}, source)
		fetchTracesRequest.QueryRequest.Where = convertWhereClauseWithMApping(fetchTracesRequest.QueryRequest.Where, filteringMap)
		if msg, err := applyTraceSourceFilter(context, fetchTracesRequest.AccountId, traceProvider, &fetchTracesRequest.QueryRequest.Where); err != nil {
			return common.OpenTelemetryTraceCount{}, err
		} else if msg != "" {
			return common.OpenTelemetryTraceCount{}, nil
		}
	}

	return source.CountTracesByTrace(context, fetchTracesRequest)
}

// GetTracesWithRawResult resolves the trace source and, when it is the otel ClickHouse source,
// returns the raw {columns, column_types, rows} result set instead of the typed span array. This
// backs the free-form agent trace path (IncludeRawResult) so aggregation / custom-projection
// queries return their real values rather than being zeroed by MapRowToOpenTelemetryTrace's
// fixed-schema coercion. A nil Result tells the caller to fall back to the typed GetTraces array
// (e.g. for a non-clickhouse provider). The underlying query executes exactly once.
func GetTracesWithRawResult(context *security.RequestContext, fetchTracesRequest TracesV3Request) (_ TracesQueryResult, retErr error) {
	defer func() {
		retErr = providerCallError(context, "traces", fetchTracesRequest.AccountId, fetchTracesRequest.ProviderType, fetchTracesRequest.ProviderSource, retErr)
	}()
	if fetchTracesRequest.AccountId == "" {
		return TracesQueryResult{}, fmt.Errorf("account_id is required")
	}

	traceProvider, integrationSource, err := GetLogsMetricsTracesProvider(context, fetchTracesRequest.AccountId, fetchTracesRequest.ProviderType, "traces", fetchTracesRequest.ProviderSource)
	if err != nil {
		return TracesQueryResult{}, err
	}
	if traceProvider == "" {
		return TracesQueryResult{}, fmt.Errorf("GetTracesWithRawResult trace provider (trace_provider) is required")
	}
	// resolveTraceSource, not getTraceSource: the raw type assertion below means an
	// unresolved ES source could never reach a query, so this was harmless — but it
	// was the one trace path that skipped resolution, and a future provider added to
	// the passthrough set would have inherited the wrong reader silently.
	source, err := resolveTraceSource(context, fetchTracesRequest.AccountId, traceProvider, integrationSource)
	if err != nil {
		return TracesQueryResult{}, err
	}

	// Only the otel ClickHouse source supports raw passthrough. Any other provider → nil Result,
	// caller falls back to the typed array.
	clickhouseSource, ok := source.(*OtelClickhouseTraceSource)
	if !ok {
		return TracesQueryResult{}, nil
	}

	// This path only ever runs with a raw ClickHouse SQL string (the handler sets
	// IncludeRawResult only then), so a standing filter cannot be AND-ed in and the
	// call is refused rather than run unscoped. Accounts with no filter are unaffected.
	if err := ApplyDefaultTraceFilters(context, &fetchTracesRequest); err != nil {
		return TracesQueryResult{}, err
	}
	// Resolved, not static — see the note in GetTraces.
	filteringMap := getMergedTraceLabelMapping(context, fetchTracesRequest.AccountId,
		providerRef{Provider: traceProvider, Source: integrationSource}, source)
	fetchTracesRequest.QueryRequest.Where = convertWhereClauseWithMApping(fetchTracesRequest.QueryRequest.Where, filteringMap)

	var referencedLabels map[string]struct{}
	if fetchTracesRequest.ValidateRequest {
		referencedLabels = map[string]struct{}{}
		collectWhereFieldNames(fetchTracesRequest.QueryRequest.Where, referencedLabels)
	}

	raw, err := clickhouseSource.QueryTracesRaw(context, fetchTracesRequest)
	if fetchTracesRequest.ValidateRequest && (err != nil || len(raw.Rows) == 0) {
		mergedMap := getMergedTraceLabelMapping(context, fetchTracesRequest.AccountId,
			providerRef{Provider: traceProvider, Source: integrationSource}, source)
		if verr := validateReferencedTraceLabels(context, source, fetchTracesRequest, referencedLabels, mergedMap); verr != nil {
			return TracesQueryResult{}, verr
		}
	}
	if err != nil {
		return TracesQueryResult{}, err
	}
	return TracesQueryResult{Result: &raw}, nil
}

// Sorting option
type SortBy string

const (
	SortByErrorCount SortBy = "error_count"
	SortByCount      SortBy = "count"
	SortByP95Latency SortBy = "p95_latency"
	SortByP99Latency SortBy = "p99_latency"
	SortByMaxLatency SortBy = "max_latency"
)

func GetTracesQuery(context *security.RequestContext, fetchTracesRequest TracesV3Request) (string, error) {
	if fetchTracesRequest.AccountId == "" {
		return "", fmt.Errorf("account_id is required")
	}

	traceProvider, integrationSource, err := GetLogsMetricsTracesProvider(context, fetchTracesRequest.AccountId, fetchTracesRequest.ProviderType, "traces", fetchTracesRequest.ProviderSource)
	if err != nil {
		return "", err
	}

	if traceProvider == "" {
		return "", fmt.Errorf("GetTraces trace provider (trace_provider) is required")
	}
	source, err := resolveTraceSource(context, fetchTracesRequest.AccountId, traceProvider, integrationSource)
	if err != nil {
		return "", err
	}
	if err := validateTraceWhere(source, fetchTracesRequest.QueryRequest.Where); err != nil {
		return "", err
	}
	// Same trace_source evaluation as execution. The preview applies no label mapping
	// (unchanged here), so a trace_source an account has mapped to a real field is
	// evaluated rather than shown as that field.
	if msg, err := applyTraceSourceFilter(context, fetchTracesRequest.AccountId, traceProvider, &fetchTracesRequest.QueryRequest.Where); err != nil {
		return "", err
	} else if msg != "" {
		return "", nil
	}

	return source.GetQuery(context, fetchTracesRequest)
}

func GetLogsQuery(ctx *security.RequestContext, fetchLogRequest FetchLogRequest) (OutputLogQuery, error) {
	if fetchLogRequest.AccountId == "" {
		return OutputLogQuery{}, fmt.Errorf("account_id is required")
	}

	logProvider, integrationSource, err := GetLogsMetricsTracesProvider(ctx, fetchLogRequest.AccountId, fetchLogRequest.LogProvider, "logs", fetchLogRequest.LogProviderSource)
	if err != nil {
		return OutputLogQuery{}, err
	}

	if logProvider == "" {
		return OutputLogQuery{}, fmt.Errorf("GetLogsQuery log provider (log_provider) is required")
	}
	source, err := getLogSource(logProvider, integrationSource)
	if err != nil {
		return OutputLogQuery{}, err
	}
	// A count-mode request runs counting queries, not the line query below; preview those.
	if fetchLogRequest.QueryRequest.Count != nil {
		return previewLogCount(ctx, source, fetchLogRequest)
	}
	// Apply label mapping before building query — mirror FetchLogs so the SQL-preview
	// endpoint translates both WHERE and ORDER BY identifiers consistently with execution.
	filteringMap := getMergedLabelMapping(ctx, fetchLogRequest.AccountId, source)
	fetchLogRequest.SortFields = convertOrderByWithMapping(fetchLogRequest.SortFields, filteringMap)
	fetchLogRequest.QueryRequest.Where, _ = expandCanonicalLabelKeys(fetchLogRequest.QueryRequest.Where, source, filteringMap)
	fetchLogRequest.QueryRequest.Where = convertWhereClauseWithMApping(fetchLogRequest.QueryRequest.Where, filteringMap)
	fetchLogRequest.QueryRequest.Where = expandListOperators(fetchLogRequest.QueryRequest.Where, source)
	// Mirror FetchLogs' data-type reconciliation: this endpoint is the preview that
	// seeds the builder's raw-query editor, so it must both fail on the same input and
	// emit the same literals, rather than handing back SQL that dies when submitted.
	if err := applyLabelDataTypes(ctx, source, &fetchLogRequest); err != nil {
		return OutputLogQuery{}, err
	}
	// Also mirror FetchLogs' always-apply default filters: this endpoint generates
	// the SQL text that seeds the log builder's raw-query editor (Pinot's default
	// mode), and once that text is submitted as a raw query, FetchLogs has no where
	// clause left to inject into — so the filter must already be baked in here.
	ApplyDefaultLogFilters(ctx, &fetchLogRequest)
	query, err := source.GetQuery(ctx, fetchLogRequest)
	if err != nil {
		return OutputLogQuery{}, err
	}
	return OutputLogQuery{
		Query: query,
	}, nil
}

// metricsSourceForAccount resolves the source FetchMetricsQuery dispatches to.
// Indirected so tests can hand a query to a source without the integration
// tables behind getMetricsSourceForAccount.
var metricsSourceForAccount = getMetricsSourceForAccount

// utilisationProviderForAccount resolves which provider FetchMetricUtilisation builds
// queries for. Indirected for the same reason as metricsSourceForAccount: so a test can
// choose the provider without the integration tables behind it.
var utilisationProviderForAccount = GetLogsMetricsTracesProvider

func FetchMetricsQuery(ctx *security.RequestContext, fetchMetricsRequest FetchMetricsRequest) (_ OutputMetricQuery, retErr error) {
	defer func() {
		retErr = providerCallError(ctx, "metrics", fetchMetricsRequest.AccountId, fetchMetricsRequest.MetricProvider, fetchMetricsRequest.MetricProviderSource, retErr)
	}()
	ctx = scopeToAccountTenant(ctx, fetchMetricsRequest.AccountId)
	source, err := metricsSourceForAccount(ctx, fetchMetricsRequest.AccountId, fetchMetricsRequest.MetricProvider, fetchMetricsRequest.MetricProviderSource)
	if err != nil {
		return OutputMetricQuery{}, err
	}
	out, err := source.FetchMetricsQuery(ctx, fetchMetricsRequest)
	resultErrs := make([]*string, 0, len(out.Results))
	for _, r := range out.Results {
		resultErrs = append(resultErrs, r.Error)
	}
	logResponseTooLarge(ctx, "metrics", fetchMetricsRequest.AccountId, source, err, resultErrs...)
	noteFailedKeys(&out)
	return out, err
}

// noteFailedKeys gives a key that failed a Note as well as an Error.
//
// An empty Payload has to say why, whatever the cause. The layer already guarantees
// that for a key a provider cannot answer; this extends it to a key whose query ran and
// failed, which until now set only Error.
//
// The distinction matters because Error is easy to miss and Payload is not: across
// api-server, 91 call sites read Payload and 62 check Error. A caller reading only
// Payload sees an empty list and concludes the workload used nothing -- which is how a
// failed memory query becomes a recommendation to shrink a limit, and a failed network
// query becomes "this workload is idle".
func noteFailedKeys(out *OutputMetricQuery) {
	for i := range out.Results {
		r := &out.Results[i]
		if r.Error == nil || *r.Error == "" || r.Note != "" {
			continue
		}
		r.Note = "Query failed, so this key returned no data: " + *r.Error
	}
}

// GetMetricsQuery renders BUILDER chips into provider-native query strings. Input
// carries a QueryItems map (key → {metric, label_matchers}); output is a Results map
// (same keys → rendered query). Each item is rendered independently so matchers from
// one block never leak into another. Returns the first per-item error to surface the
// offending key clearly.
//
// perItem keeps a single-entry QueryItems so a source can tell a BUILDER render from
// the legacy Queries path — ES needs it, since its Queries entry is a where-clause,
// not a metric name.
func GetMetricsQuery(ctx *security.RequestContext, req FetchMetricsRequest) (FetchMetricQueryOutput, error) {
	source, err := getMetricsSourceForAccount(ctx, req.AccountId, req.MetricProvider, req.MetricProviderSource)
	if err != nil {
		return FetchMetricQueryOutput{}, err
	}
	results := make(map[string]string, len(req.QueryItems))
	for key, item := range req.QueryItems {
		perItem := req
		perItem.Queries = map[string]string{key: item.Metric}
		perItem.LabelMatchers = item.LabelMatchers
		perItem.QueryItems = map[string]QueryItem{key: item}
		perItem.Labels = nil
		query, qerr := source.GetQuery(ctx, perItem)
		if qerr != nil {
			return FetchMetricQueryOutput{}, fmt.Errorf("query %q: %w", key, qerr)
		}
		wrapped, werr := wrapAggregator(source, query, item.AggregateOperator)
		if werr != nil {
			return FetchMetricQueryOutput{}, fmt.Errorf("query %q: %w", key, werr)
		}
		results[key] = wrapped
	}
	return FetchMetricQueryOutput{Results: results}, nil
}

// wrapAggregator defers to the source's own query language when it implements
// MetricAggregateWrapper, else falls back to the PromQL wrap.
func wrapAggregator(source MetricSource, expr string, aggregateOperator string) (string, error) {
	if wrapper, ok := source.(MetricAggregateWrapper); ok {
		return wrapper.WrapAggregate(expr, aggregateOperator)
	}
	return wrapPromQLAggregator(expr, aggregateOperator)
}

func FetchMetricsList(ctx *security.RequestContext, fetchMetricsListRequest FetchMetricsListRequest) (_ []OutputMetrics, retErr error) {
	defer func() {
		retErr = providerCallError(ctx, "metrics", fetchMetricsListRequest.AccountId, fetchMetricsListRequest.MetricProvider, fetchMetricsListRequest.MetricProviderSource, retErr)
	}()
	source, err := getMetricsSourceForAccount(ctx, fetchMetricsListRequest.AccountId, fetchMetricsListRequest.MetricProvider, fetchMetricsListRequest.MetricProviderSource)
	if err != nil {
		return []OutputMetrics{}, err
	}
	output, err1 := source.FetchMetricList(ctx, fetchMetricsListRequest)
	if err1 != nil {
		return nil, err1
	}

	if fetchMetricsListRequest.Metric != "" {
		var filtered []OutputMetrics
		for _, m := range output {
			if strings.Contains(strings.ToLower(m.Metric), strings.ToLower(fetchMetricsListRequest.Metric)) {
				filtered = append(filtered, m)
			}
		}
		output = filtered
	}

	sort.Slice(output, func(i, j int) bool {
		return output[i].Metric < output[j].Metric
	})
	return output, nil
}

// FetchMetricSeries resolves which metric families have series for (namespace, workload)
// on the account's metrics provider. It requires the provider to implement the optional
// MetricSeriesSource capability; providers without a series-match equivalent return a
// clear "not supported" error rather than a silent empty result.
func FetchMetricSeries(ctx *security.RequestContext, fetchMetricSeriesRequest FetchMetricSeriesRequest) (_ MetricSeriesResult, retErr error) {
	defer func() {
		retErr = providerCallError(ctx, "metrics", fetchMetricSeriesRequest.AccountId, fetchMetricSeriesRequest.MetricProvider, fetchMetricSeriesRequest.MetricProviderSource, retErr)
	}()
	if fetchMetricSeriesRequest.AccountId == "" {
		return MetricSeriesResult{}, fmt.Errorf("observability: account_id is required for series-match")
	}
	if fetchMetricSeriesRequest.Workload == "" {
		return MetricSeriesResult{}, fmt.Errorf("observability: workload is required for series-match")
	}
	source, err := getMetricsSourceForAccount(ctx, fetchMetricSeriesRequest.AccountId, fetchMetricSeriesRequest.MetricProvider, fetchMetricSeriesRequest.MetricProviderSource)
	if err != nil {
		return MetricSeriesResult{}, err
	}
	seriesSource, ok := source.(MetricSeriesSource)
	if !ok {
		return MetricSeriesResult{}, fmt.Errorf("observability: series-match is not supported for metrics provider %q", fetchMetricSeriesRequest.MetricProvider)
	}
	return seriesSource.FetchMetricSeries(ctx, fetchMetricSeriesRequest)
}

func FetchMetricLabelValues(ctx *security.RequestContext, fetchMetricsLabelValueRequest FetchMetricsLabelValueRequest) (_ []OutputMetricsLabelValues, retErr error) {
	defer func() {
		retErr = providerCallError(ctx, "metrics", fetchMetricsLabelValueRequest.AccountId, fetchMetricsLabelValueRequest.MetricProvider, fetchMetricsLabelValueRequest.MetricProviderSource, retErr)
	}()
	source, err := metricsSourceForAccount(ctx, fetchMetricsLabelValueRequest.AccountId, fetchMetricsLabelValueRequest.MetricProvider, fetchMetricsLabelValueRequest.MetricProviderSource)
	if err != nil {
		return []OutputMetricsLabelValues{}, err
	}
	if _, scoped := source.(ScopedMetricLabelValuesSource); !scoped && len(requestedLabelMatchers(fetchMetricsLabelValueRequest)) > 0 {
		return []OutputMetricsLabelValues{}, errors.New("observability: label_matchers are not supported by this account's metrics provider; list the label's values without them")
	}
	output, err1 := source.FetchMetricLabelValues(ctx, fetchMetricsLabelValueRequest)
	if err1 != nil {
		return []OutputMetricsLabelValues{}, err1
	}

	if output == nil {
		return []OutputMetricsLabelValues{}, nil
	}

	sort.Slice(output, func(i, j int) bool {
		return output[i].Value < output[j].Value
	})
	return output, nil
}

func FetchMetricLabelsList(ctx *security.RequestContext, fetchMetricLabelListRequest FetchMetricLabelsRequest) (_ []OutputMetricLabels, retErr error) {
	defer func() {
		retErr = providerCallError(ctx, "metrics", fetchMetricLabelListRequest.AccountId, fetchMetricLabelListRequest.MetricProvider, fetchMetricLabelListRequest.MetricProviderSource, retErr)
	}()
	source, err := getMetricsSourceForAccount(ctx, fetchMetricLabelListRequest.AccountId, fetchMetricLabelListRequest.MetricProvider, fetchMetricLabelListRequest.MetricProviderSource)
	if err != nil {
		return []OutputMetricLabels{}, err
	}
	output, err1 := source.FetchMetricsLabels(ctx, fetchMetricLabelListRequest)
	if err1 != nil {
		return nil, err1
	}

	sort.Slice(output, func(i, j int) bool {
		return output[i].Label < output[j].Label
	})
	return output, nil
}

func FetchMetricUtilisation(ctx *security.RequestContext, req GetUtilisationTrendRequest) (result OutputMetricQuery, retErr error) {
	// Fail fast rather than resolving a provider for nothing. Every caller already
	// checks this (the RPC handler 400s, both eventrule actions return early), and
	// the integration lookup filters on cloud_account_id unconditionally — so an
	// empty id yields a uuid syntax error from Postgres, not another account's
	// integration. Stating the requirement here makes the contract the function's
	// own instead of six callers', and matches getMetricsSourceForAccount and
	// FetchMetricSeries, which already guard it.
	if req.AccountId == "" {
		return OutputMetricQuery{}, fmt.Errorf("account_id is required")
	}

	ctx = scopeToAccountTenant(ctx, req.AccountId)

	metricsProvider, integrationSource, err := utilisationProviderForAccount(ctx, req.AccountId, req.MetricProvider, "metrics", req.MetricProviderSource)
	if err != nil {
		return OutputMetricQuery{}, err
	}
	if metricsProvider == "" {
		// Still answer every key with a reason, and log: this path returns before the
		// "utilisation served" line below is registered.
		meta, err := parseRequestMetadata(req.Request)
		if err != nil {
			return OutputMetricQuery{}, err
		}
		logUnknownUtilisationKeys(ctx, req.AccountId, meta.RequestedMetrics)
		ctx.GetLogger().Info("observability: utilisation has no metrics provider",
			"account_id", req.AccountId, "keys", len(meta.RequestedMetrics))
		return OutputMetricQuery{Results: completeUtilisationResults(nil, meta.RequestedMetrics, nil, "", esUtilisationScope(meta))}, nil
	}

	// One line per call naming the provider that served it and how long it took.
	// Without it a slow utilisation chart cannot be attributed: the gateway logs
	// only the operation name, and most providers log nothing on success.
	start := time.Now()
	defer func() {
		failedKeys := 0
		for _, r := range result.Results {
			if r.Error != nil && *r.Error != "" {
				failedKeys++
			}
		}
		ctx.GetLogger().Info("observability: utilisation served",
			"provider", metricsProvider, "source", integrationSource, "account_id", req.AccountId,
			"keys", len(result.Results), "failed_keys", failedKeys,
			"duration", time.Since(start), "error", retErr)
	}()

	// --- 1. Extract Metadata ---
	meta, err := parseRequestMetadata(req.Request)
	if err != nil {
		return OutputMetricQuery{}, err
	}
	logUnknownUtilisationKeys(ctx, req.AccountId, meta.RequestedMetrics)

	instant := false
	if v, ok := req.Request["instant"].(bool); ok {
		instant = v
	}

	if err := resolveRequestScope(&meta, req); err != nil {
		return OutputMetricQuery{}, err
	}

	// A collapse answers with one point per series, so the range/instant distinction
	// does not apply — and it cannot be honoured uniformly anyway: Elasticsearch's
	// utilisation path takes no instant parameter and Datadog's source reads neither
	// instant nor step.
	if meta.Aggregate.Name != "" {
		instant = true
	}

	// The helper functions return a fully initialized map, so we don't need to allocate one here.
	var queries map[string]string

	// A defer so it covers the early-return arms too; it runs before the logging defer.
	defer func() {
		if retErr != nil {
			return
		}
		result.Results = completeUtilisationResults(result.Results, meta.RequestedMetrics, queries, metricsProvider, esUtilisationScope(meta))
	}()

	// VM kinds are answered only by the PromQL stores that hold node-agent or
	// node_exporter series. Any other provider would fall through to its pod and
	// workload builders with an empty namespace and name.
	if (meta.Kind == "vm" || meta.Kind == "vm_fleet") && !vmMetricsSupported(metricsProvider) {
		return vmNotFoundResult(meta.RequestedMetrics, vmMetricsUnsupportedNote(metricsProvider)), nil
	}

	// --- 2. Build Queries based on Provider and Kind ---
	switch metricsProvider {
	case "datadog":
		if meta.Kind == "node" {
			queries = buildDatadogNodeQueries(meta, meta.RequestedMetrics)
		} else {
			if requestsDatadogHTTPKeys(meta.RequestedMetrics) {
				meta.APMOperation = probeDatadogAPMOperation(ctx, req, metricsProvider, integrationSource, meta)
			}
			queries = buildDatadogWorkloadQueries(meta, meta.RequestedMetrics)
		}

	// CubeAPM serves metrics through a VictoriaMetrics engine and stores whatever
	// its collector writes; on a Kubernetes install that is the cAdvisor /
	// node-exporter / kube-state-metrics families these builders already target
	// (CubeAPM's own Kubernetes infra chart scrapes them — see
	// CubeAPMWorkloadCPUCandidates). The builders emit the relay-only __CLUSTER__
	// placeholder, which CubeAPMMetricSource strips before querying, since a
	// direct-API integration is already scoped to one cluster.
	case "prometheus", "victoria_metrics", "chronosphere", "cubeapm":
		switch meta.Kind {
		case "vm":
			// A VM is not a Kubernetes node: its series carry node-agent labels, and
			// the `instance` they use is a hash we have to look up first.
			lookup := resolveVMInstance(ctx, req, metricsProvider, integrationSource, meta)
			if lookup.Instance == "" {
				// Say why instead of rendering nothing: every key gets the reason.
				return vmNotFoundResult(meta.RequestedMetrics, lookup.Reason), nil
			}
			meta.VMInstance = lookup.Instance
			queries = buildPrometheusVMQueries(meta, meta.RequestedMetrics)
		case "vm_fleet":
			// The VM list's gauges: every agent in the store, no single-VM lookup.
			queries = buildPrometheusVMFleetQueries(meta.RequestedMetrics, meta.RateWindow)
		case "node":
			queries = buildPrometheusNodeQueries(meta, meta.RequestedMetrics)
		default:
			queries = buildPrometheusWorkloadQueries(meta, meta.RequestedMetrics)
		}

	// Self-hosted SolarWinds Platform (Orion). Hosts and network devices only: its
	// container tables carry no namespace, pod, workload, request or limit column,
	// so a Kubernetes subject has nothing to render and every key falls through to
	// completeUtilisationResults with a note. See nb-orion-observability-spec.md.
	case "orion":
		// An aggregate is answered by fetching the range and collapsing it below.
		// Orion's statistics rows are per-observation averages, so an instant read
		// would return the newest sample rather than the window's max or avg.
		if meta.Aggregate.Name != "" {
			instant = false
		}
		switch meta.Kind {
		case "vm":
			lookup := resolveOrionNode(ctx, req, meta)
			if lookup.Instance == "" {
				return vmNotFoundResult(meta.RequestedMetrics, lookup.Reason), nil
			}
			meta.VMInstance = lookup.Instance
			queries = buildOrionVMQueries(meta, meta.RequestedMetrics)
		case "vm_fleet":
			queries = buildOrionVMFleetQueries(meta.RequestedMetrics)
		}

	// ScienceLogic SL1 answers the Kubernetes keys from the devices its Kubernetes
	// PowerPack creates (sciencelogic_queries.go); no PromQL builder ever runs
	// against it. Its VM keys are a later change.
	case "sciencelogic":
		return fetchSL1Utilisation(ctx, req, meta, instant), nil

	// Site24x7 answers the VM percent keys from its server monitors
	// (site24x7_vm.go); a Kubernetes subject gets a note.
	case "site24x7":
		return fetchS247Utilisation(ctx, req, meta, instant), nil

	case "newrelic":
		if meta.Kind == "node" {
			queries = buildNewRelicNodeQueries(meta, meta.RequestedMetrics)
		} else {
			queries = buildNewRelicWorkloadQueries(meta, meta.RequestedMetrics)
		}

	case "dynatrace":
		if meta.Kind == "node" {
			queries = buildDynatraceNodeQueries(meta, meta.RequestedMetrics)
		} else if meta.Namespace == "" && meta.Name == "" && meta.NodeName == "" {
			queries = buildDynatraceClusterQueries(meta.RequestedMetrics)
		} else {
			queries = buildDynatraceWorkloadQueries(meta, meta.RequestedMetrics)
		}

	case "solarwinds":
		// An aggregate is answered by fetching the range and collapsing it below, not
		// by an instant read: the last bucket is one point, not the window's max or avg.
		if meta.Aggregate.Name != "" {
			instant = false
		}
		var out OutputMetricQuery
		switch {
		case meta.Kind == "node":
			// Node queries use AVG: per-node utilization values are already singular series.
			queries = buildSolarWindsNodeQueries(meta.NodeName, meta.RequestedMetrics)
			out, err = FetchMetricsQuery(ctx, FetchMetricsRequest{
				AccountId:            req.AccountId,
				MetricProvider:       metricsProvider,
				MetricProviderSource: integrationSource,
				Queries:              queries,
				StartTime:            req.StartTime,
				EndTime:              req.EndTime,
				StepInterval:         req.StepInterval,
				Instant:              instant,
				Request:              buildSolarWindsRequestParams(meta, buildSolarWindsGroupBy(meta), "AVG", ""),
			})
			if err == nil {
				out, err = swMergePlans(ctx, req, metricsProvider, integrationSource, out, queries,
					buildSolarWindsNodePlans(meta, meta.RequestedMetrics), instant)
			}
		case meta.Namespace == "" && meta.Name == "" && meta.NodeName == "":
			// Cluster-level needs separate API calls (different groupBy per metric group).
			// The helper handles the calls, merges results, and post-processes percentiles.
			out, err = fetchSolarWindsClusterUtilisation(ctx, req, metricsProvider, integrationSource, meta, instant)
		default:
			// Workload queries SUM pod-level metrics across the workload's pods, one call
			// per entity the SUM must pre-group by.
			queries = buildSolarWindsWorkloadQueries(meta, meta.RequestedMetrics)
			out, err = fetchSolarWindsWorkloadUtilisation(ctx, req, metricsProvider, integrationSource, meta, queries, instant)
			if err == nil {
				out, err = swMergePlans(ctx, req, metricsProvider, integrationSource, out, queries,
					buildSolarWindsWorkloadPlans(meta, meta.RequestedMetrics), instant)
			}
		}
		if err != nil {
			return out, err
		}
		// After the cluster path's cross-node percentile, so p90_cpu with aggregate=max is
		// the peak of the cluster's p90, not a p90 of each node's peak.
		solarwindsCollapseOverTime(out.Results, meta)
		canonicaliseUtilisationLabels(out.Results, metricsProvider)
		return out, nil

	// OpenObserve speaks PromQL but its engine is a subset: no falling-back `or`, no
	// binary vector arithmetic, no quantile() aggregation. The cluster keys depend on
	// all three, so they are built and reduced in openobserve_queries.go; the workload
	// and node keys still come from the Prometheus builders there.
	case "openobserve":
		out, err := fetchOpenObserveUtilisation(ctx, req, meta, integrationSource, instant)
		canonicaliseUtilisationLabels(out.Results, metricsProvider)
		return out, err

	// Splunk cannot execute PromQL at all, so none of the Prometheus builders apply --
	// every utilisation key is rendered as SPL in splunk_enterprise_queries.go.
	case "splunk_enterprise":
		out, err := fetchSplunkEnterpriseUtilisation(ctx, req, meta, integrationSource, instant)
		canonicaliseUtilisationLabels(out.Results, metricsProvider)
		return out, err

	case "ES":
		out, err := fetchESMetricUtilisation(ctx, req, meta)
		canonicaliseUtilisationLabels(out.Results, metricsProvider)
		return out, err

	// SigNoz's Kubernetes collector publishes OTel names (container.cpu.usage, gauges in
	// cores and bytes), so none of the Prometheus builders apply.
	case "signoz":
		out, rendered, err := fetchSignozUtilisation(ctx, req, meta, integrationSource, instant)
		queries = rendered
		canonicaliseUtilisationLabels(out.Results, metricsProvider)
		return out, err

	default:
		return OutputMetricQuery{}, fmt.Errorf("not supporting this metrics provider: %v", metricsProvider)
	}

	// Ensure queries is not nil before passing it (though helper functions should return empty map, not nil)
	if queries == nil {
		queries = make(map[string]string)
	}

	output, err := FetchMetricsQuery(ctx, FetchMetricsRequest{
		AccountId:            req.AccountId,
		MetricProvider:       metricsProvider,
		MetricProviderSource: integrationSource,
		Queries:              queries,
		StartTime:            req.StartTime,
		EndTime:              req.EndTime,
		StepInterval:         req.StepInterval,
		Instant:              instant,
	})
	if err != nil {
		return output, err
	}

	// Orion cannot express an aggregate in SWQL (its tables hold per-observation
	// averages), so the collapse Aggregate promises is done here instead.
	if metricsProvider == "orion" {
		orionCollapseOverTime(output.Results, meta)
	}

	// Post-process Datadog percentile queries: collapse per-host series into a single percentile series
	if metricsProvider == "datadog" {
		datadogNanocoresToCores(output.Results, meta)
		datadogHTTPLabels(output.Results)
		// The collapse Aggregate promises is done here for the aggregates Datadog
		// cannot be asked for: it has no percentile over time, and its `count` is in
		// raw submissions rather than in the caller's steps.
		datadogCollapseOverTime(output.Results, meta)
		output.Results = datadogNoteUnanswerableKeys(output.Results, meta.RequestedMetrics)
		percentileKeys := make(map[string]float64)
		for _, m := range meta.RequestedMetrics {
			switch UtilisationKey(m) {
			case KeyP90Mem, KeyP90CPU:
				percentileKeys[m] = 0.90
			case KeyP50Mem, KeyP50CPU:
				percentileKeys[m] = 0.50
			}
		}
		if len(percentileKeys) > 0 {
			for i, qr := range output.Results {
				if pct, ok := percentileKeys[qr.QueryKey]; ok && len(qr.Payload) > 1 {
					output.Results[i].Payload = []Result{computePercentileFromSeries(qr.Payload, pct)}
				}
			}
		}
	}

	// Post-process Dynatrace cluster-wide metrics: collapse per-node series into a single series.
	// DQL queries for p90/p50/max use `by: {node}` to get entity-scoped data,
	// then we reduce across nodes here — same pattern as Datadog above.
	if metricsProvider == "dynatrace" {
		for i, qr := range output.Results {
			if len(qr.Payload) == 0 {
				continue
			}
			switch UtilisationKey(qr.QueryKey) {
			case KeyP90CPU, KeyP90Mem:
				output.Results[i].Payload = []Result{computePercentileFromSeries(qr.Payload, 0.90)}
			case KeyP50CPU, KeyP50Mem:
				output.Results[i].Payload = []Result{computePercentileFromSeries(qr.Payload, 0.50)}
			case KeyMaxUsageCPU, KeyMaxUsageMem:
				output.Results[i].Payload = []Result{computePercentileFromSeries(qr.Payload, 1.0)}
			}
		}
	}

	// Last, so every provider's series leave this function naming the same dimension
	// the same way. Deliberately not in FetchMetricsQuery: that path runs the user's
	// own query and must return their labels untouched.
	canonicaliseUtilisationLabels(output.Results, metricsProvider)

	return output, nil
}

// datadogNanocoresToCores converts CPU series Datadog reports in nanocores to cores.
//
// A utilisation key names a quantity in the product's unit: CPU is cores for every
// provider (Prometheus natively, Elasticsearch and New Relic by conversion). Datadog's
// kubernetes.cpu.usage.total is nanocores and was passed through as-is, so the same
// workload read 0.04 on one provider and 2,000,000 on another, and sat on a chart
// beside requests and limits that Datadog already reports in cores.
//
// Keyed on the unit Datadog attaches to each series, not on the metric key, so it
// covers every CPU key and nothing else. Done here rather than in the Datadog source
// because that source also runs users' own queries, which must come back unscaled.
//
// A COUNT is exempt, because it is not a quantity in the metric's unit -- it is how
// many readings there were. Datadog still labels those series `nanocore`, since that is
// the unit of the metric being counted, so without this a pod's 37 samples were divided
// by a billion and its coverage read 3.7e-8. Elasticsearch carries the same carve-out
// (see esPerPodScale) for the same reason.
func datadogNanocoresToCores(results []QueryResult, meta RequestMetadata) {
	if meta.Aggregate.Name == AggregateCount {
		return
	}
	const nanocoresPerCore = 1e9
	for i := range results {
		for j := range results[i].Payload {
			series := &results[i].Payload[j]
			if series.Metric["unit"] != "nanocore" {
				continue
			}
			for k := range series.Values {
				series.Values[k] /= nanocoresPerCore
			}
			series.Metric["unit"] = "core"
		}
	}
}

// computePercentileFromSeries computes a percentile across multiple host series at each timestamp.
// It collects all values at each timestamp, sorts them, and picks the value at the given percentile.
func computePercentileFromSeries(series []Result, percentile float64) Result {
	// Collect all values grouped by timestamp
	tsValues := make(map[int64][]float64)
	var allTimestamps []int64

	for _, s := range series {
		for i, ts := range s.Timestamps {
			if i < len(s.Values) {
				if _, exists := tsValues[ts]; !exists {
					allTimestamps = append(allTimestamps, ts)
				}
				tsValues[ts] = append(tsValues[ts], s.Values[i])
			}
		}
	}

	sort.Slice(allTimestamps, func(i, j int) bool { return allTimestamps[i] < allTimestamps[j] })

	result := Result{
		Metric:     map[string]string{},
		Timestamps: make([]int64, 0, len(allTimestamps)),
		Values:     make([]float64, 0, len(allTimestamps)),
	}

	for _, ts := range allTimestamps {
		vals := tsValues[ts]
		if len(vals) == 0 {
			continue
		}
		sort.Float64s(vals)
		idx := percentile * float64(len(vals)-1)
		lower := int(math.Floor(idx))
		upper := int(math.Ceil(idx))
		if lower == upper || upper >= len(vals) {
			result.Values = append(result.Values, vals[lower])
		} else {
			// Linear interpolation between the two nearest values
			frac := idx - float64(lower)
			result.Values = append(result.Values, vals[lower]*(1-frac)+vals[upper]*frac)
		}
		result.Timestamps = append(result.Timestamps, ts)
	}

	return result
}

// resolveRequestScope fills in what meta takes from the request itself rather than
// its map: the aggregation windows, the aggregate and the exact pod list.
func resolveRequestScope(meta *RequestMetadata, req GetUtilisationTrendRequest) error {
	// Cluster utilisation aggregations follow the picker range instead of a hardcoded
	// 24h window. Harmless for other providers/kinds, which ignore these fields.
	meta.RangeWindow, meta.Step, meta.RateWindow = resolveAggWindows(req.StartTime, req.EndTime, req.Step)
	meta.EndMs = req.EndTime

	// Validated once, at the door, so no builder has to interpret the string or guess
	// what an unknown value means.
	var err error
	meta.Aggregate, err = parseAggregate(req.Aggregate)
	if err != nil {
		return err
	}
	meta.PodNames, meta.PodNamesSupplied = req.PodNames, req.PodNames != nil
	return nil
}

// PrometheusWorkloadQueries is the PromQL FetchMetricUtilisation runs for a workload
// request on a Prometheus-compatible provider, keyed by utilisation key, with the
// __CLUSTER__ placeholder still in place. It is for tools that must query exactly
// what production does without an account behind them (the forecast backtest
// exporter); node and VM kinds are not covered.
func PrometheusWorkloadQueries(req GetUtilisationTrendRequest) (map[string]string, error) {
	meta, err := parseRequestMetadata(req.Request)
	if err != nil {
		return nil, err
	}
	if err := resolveRequestScope(&meta, req); err != nil {
		return nil, err
	}
	return buildPrometheusWorkloadQueries(meta, meta.RequestedMetrics), nil
}

// --- Helper Structs & Parsing ---

type RequestMetadata struct {
	Namespace        string
	Name             string
	PVCName          string
	ContainerName    string
	Kind             string
	NodeName         string
	NodeIP           string
	InternalIP       string
	RequestedMetrics []string
	Regex            bool
	// NodePods is the pod list resolved for NodeName, used to answer node-scoped
	// questions from metricsets that carry no node field. Filled in by the
	// Elasticsearch path just before querying; never parsed from the request.
	NodePods []string
	// Aggregation windows (Prometheus/MetricsQL duration literals) for cluster-level
	// utilisation queries, derived from the picker range so the time filter actually
	// adjusts the numbers. Empty for direct-constructed metadata (unit tests), where
	// the query builder falls back to a 24h window.
	RangeWindow string
	Step        string
	RateWindow  string
	// EndMs is the end of the requested window, in epoch milliseconds. Carried
	// because a collapsed answer has one point and no bucket to take its time from:
	// the value describes the whole window, so the window's end is its timestamp.
	EndMs int64
	// Aggregate is the validated collapse requested for every key in this request;
	// the zero value means "leave each key as it is". Parsed once in
	// parseRequestMetadata so no builder has to interpret the string.
	Aggregate ParsedAggregate
	// PodNames is the caller's exact pod list. Nil means "not supplied"; an empty
	// non-nil slice means "there are none", which is a different answer.
	PodNames []string
	// PodNamesSupplied distinguishes those two cases after the slice is copied.
	PodNamesSupplied bool
	// APMOperation is the Datadog trace operation the workload's HTTP spans are
	// recorded under (http.server.request, servlet.request, ...). Datadog names trace
	// metrics after it and it differs by tracer, so it is probed per request; empty
	// means none was found and the Datadog HTTP keys are not built.
	APMOperation string

	// VM fields (Kind == "vm"): how to find one self-hosted VM among the series a
	// customer-run Prometheus holds. Any of the three identifies it; the node-agent
	// labels its series with an opaque `instance` hash, so VMInstance is resolved
	// from them (resolveVMInstance) before the queries are built.
	VMInstanceID string // cloud instance id, matches node_cloud_info{instance_id}
	VMIP         string // private IP, matches node_net_interface_ip{ip}
	VMHostname   string // matches node_info{hostname}
	VMInstance   string // resolved `instance` label value; empty until resolved
}

func parseRequestMetadata(reqMap map[string]any) (RequestMetadata, error) {
	m := RequestMetadata{}

	// Standard Workload fields
	if v, ok := reqMap["workload_namespace"]; ok {
		m.Namespace, _ = v.(string)
	}
	if v, ok := reqMap["workload_name"]; ok {
		m.Name, _ = v.(string)
	}
	if v, ok := reqMap["container_name"]; ok {
		m.ContainerName, _ = v.(string)
	} // Capture Container Name

	// Node fields
	if v, ok := reqMap["node_name"]; ok {
		m.NodeName, _ = v.(string)
	}
	if v, ok := reqMap["node_ip"]; ok {
		m.NodeIP, _ = v.(string)
	}
	if v, ok := reqMap["internal_ip"]; ok {
		m.InternalIP, _ = v.(string)
	}

	if kindRaw, ok := reqMap["kind"]; ok {
		m.Kind, _ = kindRaw.(string)
	}
	if v, ok := reqMap["vm_instance_id"]; ok {
		m.VMInstanceID, _ = v.(string)
	}
	if v, ok := reqMap["vm_ip"]; ok {
		m.VMIP, _ = v.(string)
	}
	if v, ok := reqMap["vm_hostname"]; ok {
		m.VMHostname, _ = v.(string)
	}
	if v, ok := reqMap["pvc_name"]; ok {
		m.PVCName, _ = v.(string)
	}

	if v, ok := reqMap["regex"]; ok {
		m.Regex, _ = v.(bool)
	}

	if metricsRaw, ok := reqMap["metrics"]; ok {
		if slice, ok := metricsRaw.([]interface{}); ok {
			for _, v := range slice {
				if s, ok := v.(string); ok {
					m.RequestedMetrics = append(m.RequestedMetrics, s)
				}
			}
		} else if slice, ok := metricsRaw.([]string); ok {
			m.RequestedMetrics = slice
		}
	} else {
		return m, fmt.Errorf("request field 'metrics' is missing")
	}

	return m, nil
}

func SaveUserHistory(ctx *security.RequestContext, userHistoryRequest UserHistoryRequest) (map[string]string, error) {
	return SaveUserHistoryForUser(
		ctx,
		ctx.GetSecurityContext().GetUserId(),
		ctx.GetSecurityContext().GetTenantId(),
		userHistoryRequest,
	)
}

// SaveUserHistoryForUser is SaveUserHistory with the identity passed explicitly.
//
// Async callers snapshot user/tenant off the request context before spawning
// their goroutine, so the INSERT never reads context state that may have gone
// away once the handler returned.
func SaveUserHistoryForUser(ctx *security.RequestContext, userId, tenantId string, userHistoryRequest UserHistoryRequest) (map[string]string, error) {
	if userHistoryRequest.AccountId == "" {
		return nil, fmt.Errorf("account id is required")
	}
	if userHistoryRequest.Data == "" {
		return nil, fmt.Errorf("data is required")
	}
	if userHistoryRequest.Module == "" {
		return nil, fmt.Errorf("module is required")
	}
	// The row stores tenantId next to the request's account.
	if !ctx.GetSecurityContext().IsTenantAccount(userHistoryRequest.AccountId) {
		return nil, common.ErrorUnauthorized("Account not found in tenant")
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("observability.SaveUserHistory: failed to get database manager", "error", err)
		return nil, err
	}
	query := `INSERT INTO user_history (user_id, tenant_id, account_id, module, data, created_at, updated_at, meta, duration, status) VALUES ($1, $2, $3, $4, $5, $6, $7, '{}'::jsonb, $8, $9);`
	// user_history.created_at/updated_at are typed `timestamp` (no tz), so persist UTC
	// explicitly — time.Now() would store the process-local wall clock and read back
	// labeled as UTC (see issue #31312).
	now := time.Now().UTC()
	// ExecContext, not Exec: the async caller wraps this in a bounded context, and
	// that bound only reaches the driver if the context is propagated. database/sql
	// panics on a nil context, so fall back to Background.
	execCtx := ctx.GetContext()
	if execCtx == nil {
		execCtx = context.Background()
	}
	_, err = dbms.ExecContext(execCtx, query, userId, tenantId, userHistoryRequest.AccountId, userHistoryRequest.Module, userHistoryRequest.Data, now, now, userHistoryRequest.Duration, userHistoryRequest.Status)

	if err != nil {
		return nil, fmt.Errorf("failed to insert record in user_history: %w", err)
	}

	return map[string]string{
		"status": "done",
	}, nil
}

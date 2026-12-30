package observability

import (
	"encoding/json"
	"nudgebee/services/common"
	"nudgebee/services/integrations/core"
	"nudgebee/services/query"
	"strconv"
	"time"
)

type SortField struct {
	ColumnName string `json:"column_name"`
	Order      string `json:"order"`
}

type LogsQueryBuilderRequest struct {
	Where query.QueryWhereClause `json:"where,omitempty" mapstructure:"where,omitempty"`
	// Count, when present (an empty object included), asks logs_list / logs_query for the
	// number of lines matching Where instead of the lines: count mode (log_count.go). The
	// line-only request fields (query, limit, offset, sort_fields, step_interval,
	// include_raw) are then refused rather than ignored.
	Count *LogCountRequest `json:"count,omitempty" mapstructure:"count,omitempty"`
}

// LogCountRequest is count mode's own part of a request.
type LogCountRequest struct {
	// GroupBy names up to three labels to count by: canonical names (pod, namespace) or
	// provider fields. Empty counts all matching lines as one group.
	GroupBy []string `json:"group_by,omitempty" mapstructure:"group_by,omitempty"`
	// Interval is the bucket size (30s, 10m, 1h, 1d). Empty gives one count per group for
	// the whole window.
	Interval string `json:"interval,omitempty" mapstructure:"interval,omitempty"`
	// Limit is the most groups returned, largest first; default 100, at most 1000.
	Limit int `json:"limit,omitempty" mapstructure:"limit,omitempty"`
}

type FetchLogRequest struct {
	AccountId         string                  `json:"account_id"`
	LogProvider       string                  `json:"log_provider"`
	LogProviderSource string                  `json:"log_provider_source"`
	Query             string                  `json:"query"`
	StartTime         int64                   `json:"start_time"`
	EndTime           int64                   `json:"end_time"`
	Limit             int                     `json:"limit"`
	Offset            int                     `json:"offset"`
	SortFields        []SortField             `json:"sort_fields"`
	StepInterval      int                     `json:"step_interval"`
	Request           map[string]any          `json:"request"`
	QueryRequest      LogsQueryBuilderRequest `json:"query_request"`
	// ValidateRequest, when true, makes a query that returns no logs cross-check
	// the referenced label NAMES against the labels the provider exposes and fail
	// with an actionable error if any are unknown (e.g. a mistyped label name).
	// Off by default so existing callers keep the plain empty-result behavior;
	// opt-in callers (notably the LLM agent) enable it to self-correct.
	ValidateRequest bool `json:"validate_request"`
	// RecordHistory opts this call into a user_history row. Set ONLY by the
	// browser's Run button: /rpc/logs is shared by the UI, llm-server,
	// runbook-server and cost-server behind one X-ACTION-TOKEN, and polling,
	// dashboard panels and drilldowns all reach the same action, so recording is
	// opt-in rather than inferred. Deliberately a typed top-level field and not
	// a key in Request — that map is provider-parameter space that LLM tools
	// populate freely, which would make this flag agent-settable.
	RecordHistory bool `json:"record_history"`
	// IncludeRaw adds the provider's own fragments (aggregations_raw, total_raw) to the
	// result, alongside the normalized fields. Typed top-level for the same reason as
	// RecordHistory.
	IncludeRaw bool `json:"include_raw"`
	// Timeout, when set, bounds the provider call and turns off its retries: the caller
	// has a budget and would rather have no answer than a late one. Set in-process only
	// (never from a request body), by the log card's narrowed queries, and honoured by
	// the sources that serve them (lineFilterSource); others ignore it.
	Timeout time.Duration `json:"-"`
}

type OutputLog struct {
	Timestamp string         `json:"timestamp"`
	Message   string         `json:"message"`
	Labels    map[string]any `json:"labels"`
	Severity  string         `json:"severity"`
}

// FetchLogsResult is the result of FetchLogs: the matched logs plus the query
// that actually produced them. Query is the provider-native query string when
// the provider exposes one (e.g. LogQL, ES DSL); for providers that consume the
// where-clause natively and emit no query string (e.g. Signoz, Datadog), it
// falls back to the canonical where-clause JSON so callers always see what was
// run. Surfacing the query end-to-end lets the UI and LLM report exactly which
// query produced a given set of logs.
type FetchLogsResult struct {
	// Mode says what the result holds: LogResultModeLines, or LogResultModeCount when it
	// holds counts instead — a count-mode request, or a hand-written query that asked for
	// counts and no lines (size 0 with aggregations). A reader picks its decoding by it:
	// an empty Logs means "nothing matched" only in lines mode.
	Mode     string      `json:"mode"`
	Logs     []OutputLog `json:"logs"`
	Query    string      `json:"query"`
	Provider string      `json:"provider"`
	// Suggestion carries the actionable message from the ValidateRequest empty-result
	// diagnosis (unknown label name / unknown label value) when it fires. Populated
	// alongside an empty Logs and a nil error — a 200, not a 400 — so the diagnosis
	// reads as "successfully determined what to fix" rather than a request failure.
	Suggestion string `json:"suggestion,omitempty"`
	// Partial is set when the provider stopped before reading the whole window and before
	// reaching the limit (a time budget ran out), so Logs are the newest matches, not all
	// of them: a count of Logs is "at least N". See PartialLogSource.
	Partial bool `json:"partial,omitempty"`
	// Truncated is true when more lines matched than were returned. Exact when Total is
	// set; otherwise it means "as many lines came back as the limit allowed", which also
	// holds when exactly that many matched, so it reads as "may be cut off".
	Truncated bool `json:"truncated"`
	// Total is the provider's match count, when it reports one; TotalRelation says
	// whether it is exact ("eq") or a lower bound ("gte").
	Total         *int64 `json:"total,omitempty"`
	TotalRelation string `json:"total_relation,omitempty"`
	// Series carries counts the query asked the provider for, in the metrics shape.
	Series []Result `json:"series,omitempty"`
	// SeriesNote says when Series is incomplete or empty although the provider returned
	// counts. Kept apart from Suggestion, which existing callers read as the
	// ValidateRequest diagnosis.
	SeriesNote string `json:"series_note,omitempty"`
	// AggregationsRaw and TotalRaw are the provider's own fragments, verbatim; set only
	// when the request has IncludeRaw.
	AggregationsRaw json.RawMessage `json:"aggregations_raw,omitempty"`
	TotalRaw        json.RawMessage `json:"total_raw,omitempty"`
	// Count is what only a count-mode answer knows; nil for every other request. In
	// count mode Total is exact and set whenever the count ran (0 included; only a
	// backend error explained by a Suggestion leaves it out), Series has one entry per group labelled
	// with the group_by names as the caller wrote them (one point per bucket stamped at
	// its start, or one point at the window's end), and Truncated means groups were left
	// out.
	Count *LogCountDetails `json:"count,omitempty"`
	// EmptyReason says why a lines-mode result has no lines, when that was established:
	// LogEmptyNoMatch, LogEmptyStreamUnknown or LogEmptyUnknownLabel. Empty when the
	// result has lines, when it stopped short (Partial), when no diagnosis ran
	// (ValidateRequest unset) or a check could not confirm the target (a lookup failed,
	// nothing to check, an expanded workload filter, a paged read), so a caller must
	// read "" as "not known". A failed query
	// is an error, not a result, and carries no reason.
	EmptyReason string `json:"empty_reason,omitempty"`
	// EmptyIsAuthoritative says the source holds every workload's logs for the account,
	// so an empty LogEmptyNoMatch result is the answer rather than a gap a direct read
	// of the pod could fill. Set by the source (AuthoritativeEmptyLogSource), on empty
	// lines-mode results only.
	EmptyIsAuthoritative bool `json:"empty_is_authoritative,omitempty"`
}

// The values of FetchLogsResult.EmptyReason.
const (
	// LogEmptyNoMatch: the diagnosis found the query's labels and values in the
	// source, and nothing in the window matched the filter.
	LogEmptyNoMatch = "no_match"
	// LogEmptyStreamUnknown: a filter value never occurs in the source over the
	// lookback window: a pod or workload whose logs were never stored, or a mistyped
	// value. Suggestion says which value.
	LogEmptyStreamUnknown = "stream_unknown"
	// LogEmptyUnknownLabel: the query names a label the source does not have, or a
	// value its translator refuses. Suggestion says which.
	LogEmptyUnknownLabel = "unknown_label"
)

// The values of FetchLogsResult.Mode.
const (
	LogResultModeLines = "lines"
	LogResultModeCount = "count"
)

// LogCountDetails is the part of a count-mode answer lines have no equivalent for.
type LogCountDetails struct {
	// Ungrouped counts the matching lines that have no value for a group_by label; they
	// are in Total and in no series.
	Ungrouped int64 `json:"ungrouped"`
	// GroupsTotal is how many groups matched; GroupsOmitted how many of them the limit
	// left out. When Complete is false the backend could not list every group, and
	// GroupsTotal is a lower bound.
	GroupsTotal   int  `json:"groups_total"`
	GroupsOmitted int  `json:"groups_omitted"`
	Complete      bool `json:"complete"`
	// Interval is the bucket size actually used: the requested one, or a wider one when
	// the window would hold too many buckets. Empty without an interval.
	Interval string `json:"interval,omitempty"`
	// StartTime and EndTime (unix ms) are the window actually counted. With an interval
	// it is the requested window widened to whole buckets.
	StartTime int64 `json:"start_time"`
	EndTime   int64 `json:"end_time"`
}

type SearchResponse struct {
	Hits struct {
		Hits []struct {
			Source map[string]any `json:"_source"`
		} `json:"hits"`
	} `json:"hits"`
}

type FetchLogLabelRequest struct {
	AccountId         string         `json:"account_id"`
	LogProvider       string         `json:"log_provider"`
	LogProviderSource string         `json:"log_provider_source"`
	Request           map[string]any `json:"request"`
	StartTime         int64          `json:"start_time"`
	EndTime           int64          `json:"end_time"`
	// FetchIndex true asks for index targets (ES only), false/absent for
	// queryable fields. See FetchLogLabelsOrIndexFields — it used to mean the
	// opposite.
	FetchIndex bool `json:"fetch_index"`
	// FieldsOnly returns only labels with Kind "field": the names a query written in
	// the provider's own language understands. Ignored with FetchIndex.
	FieldsOnly bool `json:"fields_only"`
	// IntegrationConfigValues asks for the fields of the configuration DESCRIBED HERE
	// rather than the one saved for this account, so the integration form can list a
	// backend's fields before the integration exists. Optional: absent (the normal
	// case, and every in-process caller) behaves exactly as before.
	//
	// PRIVILEGED. Honouring it makes the server connect to a caller-supplied endpoint,
	// so handle_actions_logs accepts it only from a tenant admin — the same tier that
	// may create an integration — and rejects it otherwise. It is transport only: the
	// handler turns it into a scoped config override and never passes it further down.
	IntegrationConfigValues []core.IntegrationConfigValue `json:"integration_config_values,omitempty"`
	// IntegrationId names the saved integration being edited. Required when any of
	// IntegrationConfigValues is flagged is_encrypted (a secret the user left masked):
	// the saved value is looked up on this integration — see core.ResolveKeptSecrets.
	IntegrationId string `json:"integration_id,omitempty"`
}

type OutputLogLabel struct {
	Label string `json:"label"`
	// Attributes is the provider's raw label metadata, passed through verbatim.
	// Consumers still read provider-specific keys from it (e.g. the UI forwards
	// attributes.dataType to Signoz when fetching that label's values).
	Attributes map[string]any `json:"attributes"`
	// DataType is Attributes normalized onto a provider-independent vocabulary
	// (query.LabelType*): "string" | "number" | "bool" | "timestamp" | "unknown".
	// Populated centrally in FetchLogLabels, so every provider gets it without
	// implementing anything. Clients use it to offer only the operators the label's
	// type supports; "unknown" is permissive and narrows nothing.
	DataType string `json:"data_type"`
	// Kind says what the name is: "field" when the provider itself understands it, or
	// "alias" for a Nudgebee name that FetchLogs translates, with Field set to the
	// provider field it maps to when that is known. Set by annotateLogLabelKinds; empty on
	// listings that are not label listings (index targets, traces).
	Kind  string `json:"kind,omitempty"`
	Field string `json:"field,omitempty"`
}

type FieldsResponse struct {
	Indices []string       `json:"indices"`
	Fields  map[string]any `json:"fields"`
}

type OutputLogLabelFields struct {
	Field      string         `json:"field"`
	Attributes map[string]any `json:"attributes"`
}

type FetchLogLabelValuesRequest struct {
	LabelName         string            `json:"label_name"`
	AccountId         string            `json:"account_id"`
	LogProvider       string            `json:"log_provider"`
	LogProviderSource string            `json:"log_provider_source"`
	Request           map[string]any    `json:"request"`
	StartTime         int64             `json:"start_time"`
	EndTime           int64             `json:"end_time"`
	CurrentFilters    map[string]string `json:"current_filters"`
}

type OutputLogLabelValue struct {
	Value      string         `json:"value"`
	Attributes map[string]any `json:"attributes"`
}

// LabelMatcher carries a single label filter with its operator from the BUILDER UI.
// Operator is a wire token (_eq | _neq | _regex | _in | _not_in | …).
//
// _in and _not_in carry their list in Values, raw (each renderer escapes for its own
// language). The UI sends them when several chips name one label: chips on the same
// label mean OR (`=`) or "none of" (`!=`), for every provider. Each metrics renderer
// renders the list or returns an error; none may fall back to ANDing the values.
// Values is the contract: a renderer reads it through matcherValues, which also
// accepts a lone Value, and the older comma-separated Value only where a source
// already took one (SolarWinds, Splunk Enterprise).
type LabelMatcher struct {
	Label    string   `json:"label"`
	Operator string   `json:"operator"`
	Value    string   `json:"value"`
	Values   []string `json:"values,omitempty"`
}

// QueryItem is the per-key shape used by the metrics_get_query action: each
// item carries the metric name, its own label matchers (chips), and an
// optional aggregation operator. The service-level GetMetricsQuery
// orchestrator iterates QueryItems and produces a map of rendered PromQL
// keyed the same way.
type QueryItem struct {
	Metric            string         `json:"metric"`
	LabelMatchers     []LabelMatcher `json:"label_matchers,omitempty"`
	AggregateOperator string         `json:"aggregate_operator,omitempty"` // sum|avg|min|max|count|stddev|stdvar|group; empty = no aggregation
}

type FetchMetricsRequest struct {
	AccountId            string               `json:"account_id"`
	MetricProvider       string               `json:"metric_provider"`
	MetricProviderSource string               `json:"metric_provider_source"`
	Queries              map[string]string    `json:"queries"`
	StartTime            int64                `json:"start_time"`
	EndTime              int64                `json:"end_time"`
	StepInterval         int                  `json:"step_interval"`
	Instant              bool                 `json:"instant"`
	Request              map[string]any       `json:"request"`
	Labels               map[string]string    `json:"labels"`         // eq-only; used by internal callers
	LabelMatchers        []LabelMatcher       `json:"label_matchers"` // synthesized per-item by GetMetricsQuery; not sent from UI
	QueryItems           map[string]QueryItem `json:"query_items"`    // BUILDER per-key shape: {key: {metric, label_matchers}}
	// RecordHistory opts this call into a user_history row; see the identically
	// named field on FetchLogRequest for why this is opt-in and top-level.
	RecordHistory bool `json:"record_history"`

	// RetryBudgetSeconds is how long this caller will spend, in total, retrying a
	// rate-limited or failing provider. Zero means the short default.
	//
	// It belongs to the caller because the same keys serve opposite needs: a UI chart
	// would rather show an error than hang, while an hourly anomaly or rightsizing run
	// can afford to wait a rate limit out. The layer clamps it so a caller cannot pin a
	// connection indefinitely.
	RetryBudgetSeconds int `json:"retry_budget_seconds"`
}

type FetchMetricLabelsRequest struct {
	AccountId            string         `json:"account_id"`
	MetricProvider       string         `json:"metric_provider"`
	MetricProviderSource string         `json:"metric_provider_source"`
	MetricName           string         `json:"metric"`
	StartTime            int64          `json:"start_time"`
	EndTime              int64          `json:"end_time"`
	Request              map[string]any `json:"request"`
}

type FetchMetricsListRequest struct {
	AccountId            string         `json:"account_id"`
	MetricProvider       string         `json:"metric_provider"`
	MetricProviderSource string         `json:"metric_provider_source"`
	Metric               string         `json:"metric"`
	StartTime            int64          `json:"start_time"`
	EndTime              int64          `json:"end_time"`
	Request              map[string]any `json:"request"`
}

// FetchMetricSeriesRequest asks "which metric __name__ families have series for
// workload W in namespace N", independent of how W is instrumented. The provider
// resolves a set of candidate (namespace-label, workload-label) pairs to try, so
// the workload-identifying label is DISCOVERED, not assumed — see MetricSeriesResult.
// Used by the metrics_list_series action to make the prometheus agent's empty-result
// discovery deterministic instead of LLM catalog-guessing.
type FetchMetricSeriesRequest struct {
	AccountId            string         `json:"account_id"`
	MetricProvider       string         `json:"metric_provider"`
	MetricProviderSource string         `json:"metric_provider_source"`
	Namespace            string         `json:"namespace"`
	Workload             string         `json:"workload"`
	StartTime            int64          `json:"start_time"`
	EndTime              int64          `json:"end_time"`
	Limit                int            `json:"limit"` // cap on metric families returned per candidate lookup; 0 => provider default
	Request              map[string]any `json:"request"`
}

// MetricSeriesMatch is one resolved (namespace-label, workload-label) candidate that
// actually has series for the requested workload, with the metric __name__ families
// found under it. Families are always discovered from real series — never hardcoded.
// MatchType records how the workload value was matched ("exact" | "prefix") so a
// caller knows how to filter (e.g. pod names carry a replica-hash suffix → prefix).
type MetricSeriesMatch struct {
	NamespaceLabel string   `json:"namespace_label"`
	WorkloadLabel  string   `json:"workload_label"`
	MatchType      string   `json:"match_type"`
	Families       []string `json:"families"`
}

// MetricSeriesResult is the raw discovered set: families grouped by the labels that
// found them, so a caller knows which labels to filter by per family (querying an
// eBPF family with pod=, or a scraped family with destination_workload_name=, both
// return empty — the grouping prevents reproducing the N/A bug one layer down). No
// ranking is applied here by design: the caller picks the relevant family.
type MetricSeriesResult struct {
	Matches   []MetricSeriesMatch `json:"matches"`
	Truncated bool                `json:"truncated"`
}

type FetchMetricsLabelValueRequest struct {
	AccountId            string         `json:"account_id"`
	MetricProvider       string         `json:"metric_provider"`
	MetricProviderSource string         `json:"metric_provider_source"`
	Label                string         `json:"label"`
	StartTime            int64          `json:"start_time"`
	EndTime              int64          `json:"end_time"`
	Request              map[string]any `json:"request"`
}

type GetUtilisationTrendRequest struct {
	AccountId            string         `json:"account_id"`
	MetricProvider       string         `json:"metric_provider"`
	MetricProviderSource string         `json:"metric_provider_source"`
	StartTime            int64          `json:"start_time"`
	EndTime              int64          `json:"end_time"`
	Request              map[string]any `json:"request"`

	// StepInterval is the resolution in seconds. Zero leaves the choice to
	// getStepDuration, which spreads ~60 points across the range with a 60s floor
	// — right for a picker-driven chart, too coarse for an evidence card drawn
	// over a ten-minute incident window, where it halves the points.
	StepInterval int `json:"step_interval,omitempty"`

	// Aggregate collapses each series the requested keys define to ONE point over
	// the window: avg, sum, max, min, count, or p1..p99. Empty leaves every key
	// exactly as it behaves today, which is what keeps the UI byte-identical.
	// See metrics_aggregate_spec.go for why this is the only parameterised axis.
	Aggregate string `json:"aggregate,omitempty"`

	// PodNames scopes a query to an exact set of pods instead of the workload's name
	// prefix. Rightsizing needs it twice over: it resolves pods through the owner
	// chain so it knows pods that no longer exist, and the prefix form is wrong for
	// it — "services-server" renders as pod=~"services-server-.*", which also matches
	// services-server-worker, so a workload can be sized on another's pods.
	//
	// Absent (nil) means fall back to the prefix. Present but EMPTY means the caller
	// resolved the pod list and it is empty, so the honest answer is no data — not
	// every pod in the namespace.
	PodNames []string `json:"pod_names,omitempty"`

	// Step is the bucket width in seconds, overriding the one promAggWindow derives
	// from the range. The rightsizing strategy samples at 75s, and a percentile taken
	// over 5-minute averages is not the same number.
	Step int `json:"step,omitempty"`
}

// OutputMetricQuery represents the response structure for metric and log group queries.
// Used by:
// - FetchLogGroup: Returns aggregated log patterns grouped by message, namespace, workload, container
// - FetchMetricsQuery: Returns time-series metric data
//
// Both Prometheus and NewRelic providers return this structure.
// The GraphQL schema declares this as the return type for log_group queries.
type OutputMetricQuery struct {
	Results []QueryResult `json:"results"`
}

type OutputLogQuery struct {
	Query string `json:"query"`
}

// FetchMetricQueryOutput is keyed by query_item key → rendered PromQL string.
type FetchMetricQueryOutput struct {
	Results map[string]string `json:"results"`
}

// QueryResult represents a single query result with its metadata and data points.
type QueryResult struct {
	QueryKey string   `json:"query_key"`       // Identifies the query (e.g., "log_group")
	Payload  []Result `json:"payload"`         // Array of metric/log data points
	Query    string   `json:"query"`           // The actual query executed (PromQL or NRQL)
	Error    *string  `json:"error,omitempty"` // Error message if query failed

	// DocsMatched is how many documents the query matched, independent of how many
	// series could be extracted from them. An empty Payload has two very different
	// causes — nothing matched, or things matched but carried no numeric value path the
	// extractor recognised (typically a `_source` projection that kept only label
	// fields) — and they are indistinguishable from Payload alone. Nil when the backend
	// does not report it.
	DocsMatched *int64 `json:"docs_matched,omitempty"`

	// Note explains an empty Payload when the cause is known. Set only when it adds
	// something the caller cannot infer, so its presence is itself a signal.
	Note string `json:"note,omitempty"`

	// bucketSeconds is the bucket width a provider aggregated into, when it reports
	// one (SolarWinds). Internal only: the over-time collapse needs it to convert
	// `count` when a series has a single bucket and no neighbour to measure from.
	bucketSeconds int64

	// pagesCapped is set when a provider stopped paging at its page cap with more
	// pages left (SolarWinds), so the caller can say series are missing. Internal only.
	pagesCapped bool

	// Sample holds real documents, flattened to `path: value` lines, when a query
	// matched nothing. Note says which search produced them. Elasticsearch only.
	Sample string `json:"sample,omitempty"`
}

// Result represents a single metric or log group data point with labels, timestamps, and values.
// For log groups:
//   - Metric contains: sample (message), namespace, workload, container, pattern_hash
//   - Timestamps contains aggregation time points
//   - Values contains log counts at each timestamp
type Result struct {
	Metric     map[string]string `json:"metric"`     // Label key-value pairs
	Timestamps []int64           `json:"timestamps"` // Unix epoch milliseconds
	Values     []float64         `json:"values"`     // Metric/count values

	// NonFinite counts samples this series could not carry as a number, keyed by
	// what they actually were: "nan", "+inf", "-inf", "unparseable". Those samples
	// are sent as JSON `null` — the position is preserved, so Values and Timestamps
	// stay index-aligned and a chart shows a gap at the right point in time — and
	// this map is what lets a caller say *why* the gap is there instead of showing
	// an unexplained hole. Populated at marshal time (see Result.MarshalJSON in
	// metrics_sanitize.go); a parser may pre-set "unparseable" for values it could
	// not read at all. Omitted when the series is entirely finite.
	NonFinite map[string]int `json:"non_finite,omitempty"`
}

type DefaultProvider struct {
	AccountId      string `json:"account_id" mapstructure:"account_id" validate:"required"`
	ProviderType   string `json:"provider_type" mapstructure:"provider_type" validate:"required"`
	ProviderSource string `json:"provider_source"`
	// Provider optionally pins resolution to a specific provider (e.g. "ES") instead
	// of the account's default for this ProviderType. Used by the logs tab's provider
	// switcher to resolve an overridden provider's per-account/default index. Empty
	// keeps the existing default-provider behavior.
	Provider string `json:"provider" mapstructure:"provider"`
}

// ProviderCapabilities describes the features supported by a resolved provider.
type ProviderCapabilities struct {
	// Statically declared in allProviderCaps (service.go)
	SupportsServiceMap             bool `json:"supports_service_map"`
	SupportsTraceGrouping          bool `json:"supports_trace_grouping"`
	SupportsHeatmap                bool `json:"supports_heatmap"`
	SupportsCrossZoneCommunication bool `json:"supports_cross_zone_communication"` // traces only; true for otel_clickhouse, false for every other provider
	SupportsRawQuery               bool `json:"supports_raw_query"`
	SupportsLogGroups              bool `json:"supports_log_groups"`
	// Interface-derived at runtime (optional interface — not all providers implement it)
	SupportsAutoQuery bool `json:"supports_auto_query"`
	// SupportsLogCount says logs_list's count mode (query_request.count) works for this
	// source: it implements LogCountSource.
	SupportsLogCount bool `json:"supports_log_count"`
	// Whether Create Alert can write a rule for this provider + account. Decided
	// for the two Prometheus transports (the agent must be connected to land a
	// PrometheusRule CR; a direct Prometheus must declare a ruler); every other
	// provider answers true and fails, if at all, at its own API. AlertRulesReason
	// carries the operator-facing explanation when false.
	SupportsAlertRules bool   `json:"supports_alert_rules"`
	AlertRulesReason   string `json:"alert_rules_reason,omitempty"`
	// Runtime-detected from source. SupportedOperatorDescriptors carries the
	// backend-authoritative display metadata (chip/line labels, kinds); the UI
	// migrates from SupportedOperators to SupportedOperatorDescriptors and the
	// raw-token field is removed in a later PR.
	SupportedOperators           []string                   `json:"supported_operators"`
	SupportedOperatorDescriptors []query.OperatorDescriptor `json:"supported_operator_descriptors"`
	// LabelMappings is the canonical→provider field map for this provider+account
	// (e.g. `pod`→`kubernetes.pod_name.keyword`). Lets clients (LLM fetch_logs v2,
	// future query builders) build a provider-independent where clause using
	// canonical entity names that FetchLogs resolves server-side. Logs: full
	// static+tenant+account+dynamic merge. Traces: provider static map. Metrics:
	// not populated (metric sources have no label mapping). Omitted when empty.
	LabelMappings map[string]string `json:"label_mappings,omitempty"`
	// CanonicalFields is the provider-independent log vocabulary a caller may filter
	// on, minus anything this source declares it cannot resolve. Logs only today.
	//
	// Deliberately separate from LabelMappings rather than folded into it: that map is
	// rendered to the query generator as `canonical_name -> backend_field`, and a field
	// the backend consumes under its own name has no meaningful right-hand side. It is
	// also the list the prompt treats as authoritative, so a name belongs here exactly
	// when a caller may use it — see #39573.
	CanonicalFields []string `json:"canonical_fields,omitempty"`
	// DefaultIndex is the account's resolved default index for this provider+type
	// (ES per-account Advanced Settings mapping → top-level {trace,log,metrics}_index),
	// mirroring DefaultProviderResponse.DefaultIndex. Only populated by the
	// list_provider_capabilities path; empty for providers without an index concept.
	DefaultIndex string `json:"default_index,omitempty"`
	// ByTraceNaturalOrderOnly says this provider's "By Traces" listing can only be
	// returned in its index's natural order (newest first), so a client must not offer
	// or send any other order for that view — it is refused, not silently reordered.
	// Traces only; omitted (false) for every other provider and provider type, which a
	// client reads as "order it however you like".
	//
	// This is NOT a quality signal, and it expires. It is false elsewhere only because
	// every other reader reduces a page of spans to traces and sorts those (see
	// trace_by_trace_order.go): that accepts any order by never ranking traces at all.
	// Fix that paging so those readers rank traces and they become natural-order-only
	// too, making this field true everywhere — at which point delete it rather than keep
	// a constant in the contract.
	ByTraceNaturalOrderOnly bool `json:"by_trace_natural_order_only,omitempty"`
}

// AvailableProvider is one active observability provider that can serve the
// requested provider_type, with its supported query operators for that type.
type AvailableProvider struct {
	Provider                     string                     `json:"provider"`
	SupportedOperators           []string                   `json:"supported_operators"`
	SupportedOperatorDescriptors []query.OperatorDescriptor `json:"supported_operator_descriptors"`
}

// DefaultProviderResponse is the response for the get_default_provider action.
type DefaultProviderResponse struct {
	Provider          string `json:"provider"`
	IntegrationSource string `json:"integration_source"`
	// IntegrationId is the integrations.id resolved behind Provider+
	// IntegrationSource (the same row DefaultIndex reads from), empty only
	// when there is no integration row backing the resolved provider — the
	// agent's own backend, or a cloud provider's monitoring. Lets a caller
	// check an integration-scoped grant against the exact entry, not just its
	// type (llm-server's checkObservabilityUse, #43707).
	IntegrationId string               `json:"integration_id"`
	DefaultIndex  string               `json:"default_index"`
	Capabilities  ProviderCapabilities `json:"capabilities"`
	// AvailableProviders lists the account's active providers (user-configured
	// integrations plus the agent-detected provider) that can serve the
	// requested provider_type, each with its supported operators for that type.
	AvailableProviders []AvailableProvider `json:"available_providers"`
}

// ListProviderCapabilitiesRequest is the request for the observability_list_provider_capabilities action.
type ListProviderCapabilitiesRequest struct {
	AccountId string `json:"account_id" mapstructure:"account_id" validate:"required"`
}

// GetLabelMappingRequest is the request for observability_get_label_mapping.
type GetLabelMappingRequest struct {
	AccountId string `json:"account_id" mapstructure:"account_id" validate:"required"`
	// ProviderType is accepted (and today must be "logs" or empty) so the trace
	// mirror becomes an additive change rather than a contract break.
	ProviderType string `json:"provider_type" mapstructure:"provider_type"`
	// Provider / ProviderSource pin the resolution to one integration. Empty means
	// "the account's default log provider" — the Advanced Settings form always sends
	// them, so the panel describes the integration being edited rather than whichever
	// one happens to be the default.
	ProviderSource string `json:"provider_source" mapstructure:"provider_source"`
	Provider       string `json:"provider" mapstructure:"provider"`
	// DraftMappings carries the rows the operator has typed but not yet saved, and
	// DraftSet says whether to use them at all. They are resolved server-side, on
	// purpose: overlaying them in the browser would put a second copy of the merge in
	// the frontend, which no Go test can see and which would drift from execution.
	//
	// DraftSet with no rows means "every row was deleted, so the integration tier
	// contributes nothing" — different from omitting DraftSet, which reads what is
	// saved.
	DraftMappings map[string]string `json:"draft_mappings" mapstructure:"draft_mappings"`
	DraftSet      bool              `json:"draft_set" mapstructure:"draft_set"`
}

// LabelMappingResponse is the response for observability_get_label_mapping: the
// canonical → provider field mapping in effect for one account on one provider,
// with the tier each value came from.
type LabelMappingResponse struct {
	AccountId      string `json:"account_id"`
	Provider       string `json:"provider"`
	ProviderSource string `json:"provider_source"`
	ProviderType   string `json:"provider_type"`
	// IntegrationSaved is false while the integration is still being created. The
	// lower tiers are resolved and returned anyway — "what am I inheriting?" is the
	// useful answer at that point.
	IntegrationSaved bool `json:"integration_saved"`
	// DraftApplied reports whether the integration tier came from DraftMappings, so
	// the UI can label those rows as not yet live.
	DraftApplied bool `json:"draft_applied"`
	// TierOrder is the precedence, lowest → highest. Shipped so the UI derives its
	// column order instead of re-declaring it.
	TierOrder []LabelMappingTier  `json:"tier_order"`
	Fields    []LabelMappingField `json:"fields"`
	// Effective is the same map queries are rewritten with.
	Effective map[string]string `json:"effective"`
}

// ProviderCapabilityEntry is one flat entry in the list_provider_capabilities response.
type ProviderCapabilityEntry struct {
	Provider     string               `json:"provider"`
	ProviderType string               `json:"provider_type"`
	Capabilities ProviderCapabilities `json:"capabilities"`
}

type TracesQueryBuilderRequest struct {
	Where   query.QueryWhereClause `json:"where,omitempty" mapstructure:"where,omitempty"`
	Limit   int                    `json:"limit,omitempty" mapstructure:"limit,omitempty"`
	Offset  int                    `json:"offset,omitempty" mapstructure:"offset,omitempty"`
	OrderBy []query.QueryOrderBy   `json:"order_by,omitempty" mapstructure:"order_by,omitempty"`
}

type TracesV3Request struct {
	AccountId      string                    `json:"account_id" mapstructure:"account_id" validate:"required"`
	ProviderType   string                    `json:"provider_type" mapstructure:"provider_type"`
	ProviderSource string                    `json:"provider_source"`
	Query          string                    `json:"query" mapstructure:"query"`
	StartTime      int64                     `json:"start_time" mapstructure:"start_time"`
	EndTime        int64                     `json:"end_time" mapstructure:"end_time"`
	Request        map[string]any            `json:"request"`
	QueryRequest   TracesQueryBuilderRequest `json:"query_request" mapstructure:"query_request"`
	// IncludeRawResult, when true on a free-form ClickHouse query (Query != ""), makes the
	// traces_query/traces_list action return the raw {columns, column_types, rows} table
	// (TracesQueryResult) instead of the typed []OpenTelemetryTrace array. Only the llm-server
	// agent path sets this; every other caller keeps the bare-array response. The fixed-schema
	// coercion in MapRowToOpenTelemetryTrace silently zeroes aggregation / custom-projection
	// columns (e.g. avg(duration_ns), quantile(...)) — the raw table preserves them.
	IncludeRawResult bool `json:"include_raw_result" mapstructure:"include_raw_result"`
	// ValidateRequest mirrors FetchLogRequest.ValidateRequest for traces: when true,
	// a query that returns no traces cross-checks the referenced label NAMES against
	// the labels the trace provider exposes and fails with an actionable error if any
	// are unknown. Off by default; opt-in callers (notably the LLM agent) enable it.
	ValidateRequest bool `json:"validate_request" mapstructure:"validate_request"`
	// IncludeExecutedQuery asks GetTraces to resolve the provider query it ran and return
	// it on TracesResult, so the caller can record what was actually asked (the enrichers
	// stamp it onto evidence as `executed_query`). Off by default because resolving it
	// costs an extra GetQuery round trip on some providers, and the hot read paths — the
	// traces UI listing and the service map — have no use for it.
	IncludeExecutedQuery bool `json:"include_executed_query" mapstructure:"include_executed_query"`
}

// RawTraceResult carries an arbitrary ClickHouse result set with column order and types preserved.
// It is the response shape for the free-form agent trace query path (IncludeRawResult) so that
// aggregations, scalar counts, and custom projections return their real values instead of being
// coerced into the fixed OpenTelemetryTrace span schema.
type RawTraceResult struct {
	Columns     []string `json:"columns"`
	ColumnTypes []string `json:"column_types"`
	Rows        [][]any  `json:"rows"`
}

// TracesQueryResult is the object response returned by traces_query/traces_list ONLY when
// IncludeRawResult is set. A nil Result signals the caller should fall back to the typed array
// (e.g. a non-clickhouse provider, or a structured query).
type TracesQueryResult struct {
	Result *RawTraceResult `json:"result,omitempty"`
}

// TracesResult is the internal result of a trace query: the spans, plus the actionable
// diagnosis produced when ValidateRequest is set and the query came back empty. Mirrors
// FetchLogsResult.
//
// Suggestion is populated alongside an EMPTY Traces and a nil error — a 200, not a 400 — so
// the diagnosis reads as "successfully determined what to fix" rather than a request failure.
// The HTTP layer only serializes the envelope when the caller asked for validation; every
// other caller (the traces UI) keeps receiving the bare span array, exactly as the
// IncludeRawResult path already varies its shape by request flag.
type TracesResult struct {
	Traces     []common.OpenTelemetryTrace `json:"traces"`
	Suggestion string                      `json:"suggestion,omitempty"`
	// Query is the provider query that produced Traces, resolved only when the caller sets
	// IncludeExecutedQuery. It is the provider-native string when the source exposes one
	// (ClickHouse SQL, KQL, NRQL, ES DSL); for sources that consume the where clause
	// natively and emit no query string (Datadog, Jaeger, Chronosphere), it falls back to
	// the canonical where-clause JSON — already in provider space, so it is what the source
	// was handed. Mirrors FetchLogsResult.Query.
	Query string `json:"query,omitempty"`
	// Provider is the trace provider the query ran against, e.g. `clickhouse`. Resolved
	// whenever provider resolution succeeded, including on the empty and error paths.
	Provider string `json:"provider,omitempty"`
}

type TracesHeatMapRequest struct {
	AccountId      string         `json:"account_id" mapstructure:"account_id" validate:"required"`
	ProviderType   string         `json:"provider_type" mapstructure:"provider_type"`
	ProviderSource string         `json:"provider_source"`
	TraceId        string         `json:"trace_id" validate:"required"`
	StartTime      int64          `json:"start_time" mapstructure:"start_time"`
	EndTime        int64          `json:"end_time" mapstructure:"end_time"`
	Request        map[string]any `json:"request"` // free-form overrides (e.g. ES index picked in the Traces tab)
}

type TracesV3LabelValuesRequest struct {
	AccountId      string                    `json:"account_id" mapstructure:"account_id" validate:"required"`
	ProviderType   string                    `json:"provider_type" mapstructure:"provider_type"`
	ProviderSource string                    `json:"provider_source"`
	Label          string                    `json:"label" mapstructure:"label" validate:"required"`
	StartTime      int64                     `json:"start_time" mapstructure:"start_time"`
	EndTime        int64                     `json:"end_time" mapstructure:"end_time"`
	QueryRequest   TracesQueryBuilderRequest `json:"query_request" mapstructure:"query_request"`
	Request        map[string]any            `json:"request"` // free-form overrides (e.g. ES index picked in the Traces tab)
}

// FetchTraceLabelRequest is the input for the traces_list_labels action — it lists the
// canonical trace label KEYS usable for the account's resolved trace provider. Mirrors
// FetchLogLabelRequest.
type FetchTraceLabelRequest struct {
	AccountId      string `json:"account_id" mapstructure:"account_id" validate:"required"`
	ProviderType   string `json:"provider_type" mapstructure:"provider_type"`
	ProviderSource string `json:"provider_source"`
	StartTime      int64  `json:"start_time" mapstructure:"start_time"`
	EndTime        int64  `json:"end_time" mapstructure:"end_time"`
}

// OutputTraceLabel is a single trace label. Mirrors OutputLogLabel. Attributes
// always defaults to an empty object (never null): canonical trace fields carry
// {"type": "<value type>"} (e.g. "string", "integer"); account/tenant override keys
// carry {} since their type is unknown.
type OutputTraceLabel struct {
	Label      string         `json:"label"`
	Attributes map[string]any `json:"attributes"`
}

// TraceLabelsResponse is the traces_list_labels response. The label list is nested
// under `labels` (rather than returned as a bare array) so the response can grow
// additional top-level fields in future without a breaking change.
type TraceLabelsResponse struct {
	Labels []OutputTraceLabel `json:"labels"`
}

// OpenTelemetry trace structures
type OpenTelemetryTrace struct {
	Timestamp          string                 `json:"Timestamp"`
	TraceID            string                 `json:"TraceId"`
	SpanID             string                 `json:"SpanId"`
	ParentSpanID       string                 `json:"ParentSpanId"`
	TraceState         string                 `json:"TraceState"`
	SpanName           string                 `json:"SpanName"`
	SpanKind           string                 `json:"SpanKind"`
	ServiceName        string                 `json:"ServiceName"`
	ResourceAttributes OTelResourceAttributes `json:"ResourceAttributes"`
	SpanAttributes     map[string]string      `json:"SpanAttributes"`
	Duration           int64                  `json:"Duration"`
	StatusCode         string                 `json:"StatusCode"`
	StatusMessage      string                 `json:"StatusMessage"`
	EventsTimestamp    []string               `json:"Events.Timestamp"`
	EventsName         []string               `json:"Events.Name"`
	EventsAttributes   []map[string]string    `json:"Events.Attributes"`
	LinksTraceID       []string               `json:"Links.TraceId"`
	LinksSpanID        []string               `json:"Links.SpanId"`
	LinksTraceState    []string               `json:"Links.TraceState"`
	LinksAttributes    []map[string]string    `json:"Links.Attributes"`
}

// OTelResourceAttributes is now a type alias for map[string]string
// This allows preserving ALL OTEL resource attributes without data loss
type OTelResourceAttributes = map[string]string

type IntOrString int

func (i *IntOrString) UnmarshalJSON(b []byte) error {
	// Try to unmarshal as number first
	var intVal int
	if err := json.Unmarshal(b, &intVal); err == nil {
		*i = IntOrString(intVal)
		return nil
	}

	// Try as string
	var strVal string
	if err := json.Unmarshal(b, &strVal); err != nil {
		return err
	}
	intVal, err := strconv.Atoi(strVal)
	if err != nil {
		return err
	}

	*i = IntOrString(intVal)
	return nil
}

// Datadog trace structures
type DatadogTrace struct {
	Data []DatadogSpan `json:"data"`
}

type DatadogSpan struct {
	Attributes DatadogAttributes `json:"attributes"`
	ID         string            `json:"id"`
	Type       string            `json:"type"`
}

type DatadogAttributes struct {
	Custom         DatadogCustom `json:"custom"`
	EndTimestamp   string        `json:"end_timestamp"`
	Env            string        `json:"env"`
	Error          any           `json:"error"`
	Host           string        `json:"host"`
	OperationName  string        `json:"operation_name"`
	ParentID       string        `json:"parent_id"`
	ResourceHash   string        `json:"resource_hash"`
	ResourceName   string        `json:"resource_name"`
	Service        string        `json:"service"`
	SpanID         string        `json:"span_id"`
	StartTimestamp string        `json:"start_timestamp"`
	Status         string        `json:"status"`
	Tags           []string      `json:"tags"`
	TraceID        string        `json:"trace_id"`
	Type           string        `json:"type"`
}

type DatadogCustom struct {
	Component string          `json:"component"`
	DB        DatadogDBInfo   `json:"db,omitempty"`
	Duration  int64           `json:"duration"`
	HTTP      *DatadogHTTP    `json:"http,omitempty"`
	GRPC      *DatadogGRPC    `json:"grpc,omitempty"`
	RPC       *DatadogRPC     `json:"rpc,omitempty"`
	Language  string          `json:"language"`
	Version   string          `json:"version"`
	Span      DatadogSpanInfo `json:"span"`
	ProcessID string          `json:"process_id"`
	RuntimeID string          `json:"runtime-id"`
	Service   string          `json:"service"`
	Network   *DatadogNetwork `json:"network,omitempty"`
	Peer      *DatadogPeer    `json:"peer,omitempty"`
	Flask     *DatadogFlask   `json:"flask,omitempty"`
}

type DatadogHTTP struct {
	Host       string              `json:"host"`
	Method     string              `json:"method"`
	PathGroup  string              `json:"path_group"`
	StatusCode string              `json:"status_code"`
	URL        string              `json:"url"`
	URLDetails *DatadogURLDetails  `json:"url_details,omitempty"`
	UserAgent  string              `json:"useragent,omitempty"`
	Request    *DatadogHTTPRequest `json:"request,omitempty"`
	Route      string              `json:"route,omitempty"`
}

type DatadogURLDetails struct {
	Host   string `json:"host"`
	Path   string `json:"path"`
	Port   string `json:"port,omitempty"`
	Scheme string `json:"scheme"`
}

type DatadogHTTPRequest struct {
	Headers map[string]string `json:"headers"`
}

type DatadogGRPC struct {
	Method map[string]string `json:"method"`
}

type DatadogRPC struct {
	GRPC    *DatadogRPCGRPC `json:"grpc,omitempty"`
	Method  string          `json:"method"`
	Service string          `json:"service"`
}

type DatadogRPCGRPC struct {
	Kind       string      `json:"kind"`
	Package    string      `json:"package"`
	Path       string      `json:"path"`
	StatusCode IntOrString `json:"status_code"`
}

type DatadogSpanInfo struct {
	Kind string `json:"kind"`
}

type DatadogDBInfo struct {
	Application string `json:"application"`
	Instance    string `json:"instance"`
	Statement   string `json:"statement"`
	System      string `json:"system"`
	User        string `json:"user"`
}

type TraceGroupingValues struct {
	Count                        int     `json:"count"`
	ErrorCount                   int     `json:"error_count"`
	P99Latency                   int64   `json:"p99_latency"`
	P95Latency                   int64   `json:"p95_latency"`
	MaxLatency                   int64   `json:"max_latency"`
	WorkloadName                 string  `json:"workload_name"`
	WorkloadNamespace            string  `json:"workload_namespace"`
	DestinationWorkloadName      string  `json:"destination_workload_name"`
	DestinationWorkloadNamespace string  `json:"destination_workload_namespace"`
	DestinationWorkloadZone      *string `json:"destination_workload_zone"` // nullable
	Resource                     string  `json:"resource"`
	DurationNS                   int64   `json:"duration_ns"`
	HTTPStatusCode               string  `json:"http_status_code"`
	SpanName                     string  `json:"span_name"`
}

type DatadogNetwork struct {
	Destination *DatadogDestination `json:"destination,omitempty"`
}

type DatadogDestination struct {
	IP   string      `json:"ip"`
	Port IntOrString `json:"port,omitempty"`
}

type DatadogPeer struct {
	Hostname string      `json:"hostname"`
	RPC      *DatadogRPC `json:"rpc,omitempty"`
}

type DatadogFlask struct {
	Endpoint string `json:"endpoint,omitempty"`
	URLRule  string `json:"url_rule,omitempty"`
	Version  string `json:"version,omitempty"`
}

type OutputMetrics struct {
	Metric     string         `json:"metric"`
	Attributes map[string]any `json:"attributes"`
}

type OutputMetricsLabelValues struct {
	Value      string         `json:"value"`
	Attributes map[string]any `json:"attributes"`
}

type OutputMetricLabels struct {
	Label      string         `json:"label"`
	Attributes map[string]any `json:"attributes"`
}

type UserHistoryRequest struct {
	Data      string `json:"data"`
	AccountId string `json:"account_id"`
	Module    string `json:"module"`
	Duration  int64  `json:"duration"`
	Status    string `json:"status"`
}

type FetchLogGroupRequest struct {
	AccountId         string         `json:"account_id"`
	LogProvider       string         `json:"log_provider"`
	LogProviderSource string         `json:"log_provider_source"`
	Request           map[string]any `json:"request"`
	StartTime         int64          `json:"start_time"`
	EndTime           int64          `json:"end_time"`
}

// LogGroupOutput is the dedicated response type for the log_group API.
type LogGroupOutput struct {
	Groups []LogGroup `json:"groups"`
	// Sampled is set when the provider counted only part of the window (it reads raw
	// lines and stopped at its budget), so Count is a sample, not a total.
	Sampled bool `json:"sampled,omitempty"`
	// SampleStartTime is the oldest line the sample reached (ms epoch); the sample covers
	// SampleStartTime to the request's end time. Zero unless Sampled.
	SampleStartTime int64 `json:"sample_start_time,omitempty"`
}

// LogGroup represents a single aggregated log group (error pattern).
type LogGroup struct {
	Sample      string    `json:"sample"`       // Representative log message
	Namespace   string    `json:"namespace"`    // Kubernetes namespace
	Workload    string    `json:"workload"`     // Workload (deployment/statefulset) name
	Container   string    `json:"container"`    // Container name
	ContainerID string    `json:"container_id"` // Full container path (e.g. /k8s/ns/pod/container)
	PatternHash string    `json:"pattern_hash"` // Unique hash for pattern grouping & ticket linking
	Level       string    `json:"level"`        // Severity level (error, critical, fatal)
	Count       int64     `json:"count"`        // Total occurrences in the time window
	Timestamps  []int64   `json:"timestamps"`   // Time points for the aggregation
	Values      []float64 `json:"values"`       // Counts at each time point
}

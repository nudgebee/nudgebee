package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/knowledge"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools/core"

	"github.com/google/uuid"
	"github.com/prometheus/common/model"
	"github.com/prometheus/prometheus/promql/parser"
	"github.com/tmc/langchaingo/llms"
)

// metricsListCache caches metrics_list results by (accountId, keyword) for a short TTL.
// Repeated calls with the same keyword within a single agent session (or across
// child promql_query agents in the same prometheus run) hit the cache instead of
// the backend, saving ~8s per call.
type metricsListCacheEntry struct {
	response core.NBToolResponse
	expiry   time.Time
}

var metricsListCache sync.Map

// metricsLabelValuesCache caches metrics_label_values results. It is deliberately
// separate from metricsListCache: a struct key cannot collide the way a delimited
// string one can. Prometheus recording-rule metric names contain colons
// (`cluster:node_cpu:ratio`) and the filter is free-form, so joining the fields
// with ':' would make (filter "a:b", metric "c") and (filter "a", metric "b:c")
// the same key and serve one lookup's values for the other.
type labelValuesCacheKey struct {
	accountId string
	provider  string
	label     string
	filter    string
	metric    string
	match     string
	startTime string
	endTime   string
}

var metricsLabelValuesCache sync.Map

// metricsListCacheTTL returns the configured TTL for the metrics list cache.
// Configurable via llm_server_agent_promql_metrics_cache_ttl_minutes (default 5m).
func metricsListCacheTTL() time.Duration {
	if v := config.Config.LlmServerAgentPromqlCacheTTLMinutes; v > 0 {
		return time.Duration(v) * time.Minute
	}
	return 5 * time.Minute
}

const ToolMetricsList = "metrics_list"
const ToolMetricsLabelsList = "metrics_labels_list"
const ToolMetricsLabelValues = "metrics_label_values"
const ToolQueryPrometheus = "prometheus_execute"
const ToolSearchMetrics = "search_metrics"

// maxPrometheusMetricsInResponse caps the metrics the LLM filter keeps and the metric families metrics_list returns.
const maxPrometheusMetricsInResponse = 100

// maxPrometheusLabelValuesInResponse caps metrics_label_values output. Labels like
// `instance` or `pod` are high-cardinality; an uncapped list would blow the
// scratchpad budget for no benefit, since the agent only needs enough values to
// recognise the naming scheme and pick the one it is looking for.
const maxPrometheusLabelValuesInResponse = 100

func init() {
	// Execution resolves the provider itself; this only names the store in the answer's
	// source link (an agent taking the tool from the registry is not pinned).
	core.RegisterNBToolFactory(ToolQueryPrometheus, func(accountId string) (core.NBTool, error) {
		return PrometheusExecuteTool{Provider: MetricsDiscoveryProvider(accountId)}, nil
	})
	// Provider resolved the same way the agents resolve it. An agent that takes these
	// from the registry rather than through GetSupportedTools would otherwise fall back
	// to the literal "prometheus" below, which api-server honours verbatim and routes to
	// the agent relay — discovery then fails on every non-Prometheus backend.
	core.RegisterNBToolFactory(ToolMetricsList, func(accountId string) (core.NBTool, error) {
		return MetricsListTool{Provider: MetricsDiscoveryProvider(accountId)}, nil
	})
	core.RegisterNBToolFactory(ToolMetricsLabelsList, func(accountId string) (core.NBTool, error) {
		return ListMetricsLabelsTool{Provider: MetricsDiscoveryProvider(accountId)}, nil
	})
	core.RegisterNBToolFactory(ToolMetricsLabelValues, func(accountId string) (core.NBTool, error) {
		return ListMetricsLabelValuesTool{Provider: MetricsDiscoveryProvider(accountId)}, nil
	})
	core.RegisterNBToolFactory(ToolSearchMetrics, func(accountId string) (core.NBTool, error) {
		return SearchMetricsTool{}, nil
	})
}

// promQueryMetrics is the metrics backend call, a variable so tests can stand in for it.
var promQueryMetrics = services_server.QueryMetrics

// listMetricsLabelValues is the label-values backend call, a variable so tests can stand in for it.
var listMetricsLabelValues = services_server.ListMetricsSeriesLabelValues

// labelMatchersRefused is the part of services-server's refusal that names it:
// the account's metrics provider cannot apply label_matchers.
const labelMatchersRefused = "label_matchers are not supported"

const (
	// promMinStep is the finest step prometheus_execute accepts: a typical scrape interval.
	promMinStep = 15 * time.Second
	// promMaxPointsPerSeries is Prometheus' own limit on points per series in a range query.
	promMaxPointsPerSeries = 11000
)

// parsePromStep reads the optional step argument: a Prometheus duration ("30s",
// "5m", "1h30m", "1d"), a Go duration ("1.5h"), or a number of seconds given as a
// number or a numeric string. Absent or empty returns 0.
func parsePromStep(v any) (time.Duration, error) {
	seconds := func(f float64) (time.Duration, error) {
		// Bounded to a year so the conversion to Duration cannot overflow.
		if math.IsNaN(f) || f <= 0 || f > 365*24*3600 {
			return 0, fmt.Errorf("parsePromStep: step %v must be a positive number of seconds", f)
		}
		return time.Duration(f * float64(time.Second)), nil
	}
	var d time.Duration
	switch val := v.(type) {
	case nil:
		return 0, nil
	case float64:
		return seconds(val)
	case int:
		return seconds(float64(val))
	case int64:
		return seconds(float64(val))
	case json.Number:
		f, err := val.Float64()
		if err != nil {
			return 0, fmt.Errorf("parsePromStep: step %q is not a duration: %w", val.String(), err)
		}
		return seconds(f)
	case string:
		str := strings.TrimSpace(val)
		if str == "" {
			return 0, nil
		}
		if f, err := strconv.ParseFloat(str, 64); err == nil {
			return seconds(f)
		}
		if md, err := model.ParseDuration(str); err == nil {
			d = time.Duration(md)
		} else if gd, err := time.ParseDuration(str); err == nil {
			d = gd
		} else {
			return 0, fmt.Errorf("parsePromStep: step %q is not a duration", str)
		}
	default:
		return 0, fmt.Errorf("parsePromStep: step has unsupported type %T", v)
	}
	if d <= 0 {
		return 0, fmt.Errorf("parsePromStep: step %v must be positive", v)
	}
	return d, nil
}

// resolvePromStep turns a requested step into the whole-second step sent to the
// backend, with a note when it had to be raised. requested 0 returns 0 (the
// ~60-point default applies) and no note. The step is raised to promMinStep, and
// further so that a series over window stays within promMaxPointsPerSeries.
func resolvePromStep(requested, window time.Duration) (int, string) {
	if requested <= 0 {
		return 0, ""
	}
	ceilSeconds := func(d time.Duration) int { return int(math.Ceil(d.Seconds())) }
	step := ceilSeconds(requested)
	var notes []string
	if step < int(promMinStep.Seconds()) {
		step = int(promMinStep.Seconds())
		notes = append(notes, fmt.Sprintf("the requested step %s is below the %s minimum", requested, promMinStep))
	}
	if window > 0 {
		if floor := ceilSeconds(window / (promMaxPointsPerSeries - 1)); step < floor {
			step = floor
			notes = append(notes, fmt.Sprintf("a finer step would exceed Prometheus' %d points per series over the %s window", promMaxPointsPerSeries, window.Round(time.Second)))
		}
	}
	if len(notes) == 0 {
		return step, ""
	}
	return step, fmt.Sprintf("Step raised to %s: %s.", time.Duration(step)*time.Second, strings.Join(notes, "; "))
}

type PrometheusExecuteTool struct {
	core.ReadOnlyTool
	// Provider names the store an agent pinned this tool to, for the answer's source
	// link only (metricsQueryReferences). It does not route: execution resolves the
	// account's provider on the services-server.
	Provider string
}

func (m PrometheusExecuteTool) Name() string {
	return ToolQueryPrometheus
}

func (m PrometheusExecuteTool) GetType() core.NBToolType {
	return core.NBToolTypeTool
}

func (m PrometheusExecuteTool) Description() string {
	return `Executes a PromQL query against a Prometheus instance and retrieves the corresponding metric data.
		Usage:
		* Input: Provide a well-formatted PromQL query as input. To run multiple queries in one call, separate them with ';' (NOT ','). Optionally pass a time window via start_time/end_time (RFC3339 or Unix timestamp) or range (e.g. '1h', '2d').
		* Output: The tool will return the time series data retrieved from Prometheus based on your query.
		* Current values: for "now" / "current" questions pass instant: true. A range query's points are aligned to its step (about 24 minutes for the default 24h window), so its last point can be that old; each series' stats carry "last" and "last_timestamp" — quote the timestamp with the value.

		Purpose: This tool enables you to access and analyze Kubernetes monitoring data, such as CPU usage, memory consumption, network traffic, and other key metrics, allowing you to provide informed assistance and insights to users.

		Important Notes:
		* Ensure the PromQL query is syntactically correct and adheres to the PromQL specification.
		* The output may contain a large volume of data points. You should process and summarize the data appropriately before presenting it to the user.
		* For a large result (many series or many points), the full data is saved to a workspace file and the response carries only stats (min/max/avg/p99) for the most significant series. A "__data_note" key, present only then or when the query window is longer than 24h (then the full result is also saved, with the data still inline), gives the file name and totals; that file can be passed to analyze_metric_series as file_ref. If you have shell_execute, read that file with jq/python for per-point detail or for series not shown inline instead of re-running the query; if you do not, narrow the label selector or add aggregation (e.g. sum by(...)) to get detail on specific series.
	`
}

func (m PrometheusExecuteTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"command": {
				Type:        core.ToolSchemaTypeString,
				Description: "Prometheus Query to Execute",
			},
			"start_time": {
				Type:        core.ToolSchemaTypeString,
				Description: "Start Time for the query. Format: RFC3339 or Unix timestamp",
			},
			"end_time": {
				Type:        core.ToolSchemaTypeString,
				Description: "End Time for the query. Format: RFC3339 or Unix timestamp",
			},
			"range": {
				Type:        core.ToolSchemaTypeString,
				Description: "Time range for the query (e.g., '2d', '1w', '1h'). If provided, start_time is calculated relative to end_time.",
			},
			"step": {
				Type:        core.ToolSchemaTypeString,
				Description: "Optional resolution between points (e.g. '30s', '5m', '1h', or a number of seconds). Omit for ~60 points over the window. Minimum 15s; a step too fine for the window is raised so each series stays within 11,000 points, and the response says so.",
			},
			"instant": {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "Set true for a value right now (\"current\", \"right now\", \"at the moment\"): runs an instant query at end_time instead of a range. Leave unset for trends over a window.",
			},
		},
		Required: []string{"command"},
	}
}

// prometheusNoDataMessage is the guidance returned when every query in a batch
// comes back empty. This is the exact point where the agent would otherwise start
// guessing successive label names, so it must route each named-resource shape to
// the discovery tool that can actually resolve it.
func prometheusNoDataMessage(query string) string {
	return fmt.Sprintf("No data found for query: %s. The metric may not exist, labels may be incorrect, or there is no data in the selected time range."+
		" If this is for a named workload, call %s (workload + namespace) to get the families that actually have series for it, then rebuild the query."+
		" For any other named resource (a node, an instance, a device), do NOT guess another label name — call %s with the label you are filtering on to see the values it actually takes, then filter on a real value."+
		" Otherwise use %s/%s for keyword discovery.",
		query, ToolMetricsSeriesMatch, ToolMetricsLabelValues, ToolMetricsList, ToolSearchMetrics)
}

// promQLParser is a shared, stateless PromQL parser. ParseExpr builds a fresh
// internal parser per call from the (immutable) Options, so a single package-level
// instance is safe to reuse concurrently and avoids per-call allocations.
var promQLParser = parser.NewParser(parser.Options{})

// validatePromQLSyntax parses the query locally using the Prometheus parser.
// Returns a structured, LLM-actionable error string on failure, or empty string if valid.
// Common error types and suggested fixes are included so the LLM can self-correct
// without escalating to the promql_query sub-agent.
func validatePromQLSyntax(query string) string {
	q := strings.TrimSpace(query)
	if q == "" {
		return ""
	}
	if _, err := promQLParser.ParseExpr(q); err != nil {
		msg := err.Error()
		// Classify the error and add a fix hint for the LLM
		hint := ""
		switch {
		case strings.Contains(msg, "unexpected ','") || strings.Contains(msg, "unexpected end"):
			hint = "Hint: Multiple queries must use ';' as separator, not ','. Example: query1; query2"
		case strings.Contains(msg, "unexpected identifier") || strings.Contains(msg, "unexpected character"):
			// The dominant real cause of this error in prod is the model sending
			// natural-language text (e.g. "the CPU utilization for pod X",
			// "is memory pressure high?", "workloads with restarts") instead of
			// PromQL. Steer the model to a real query shape BEFORE the
			// original "check metric name" branch — a misspelled metric name
			// almost never lands as "unexpected identifier: the/is/me/etc."
			// (2026-07-02 sweep: 32 of 62 prometheus errors matched this
			// natural-language pattern on a single account).
			hint = "Hint: This tool executes PromQL, not natural language. " +
				"Rewrite as an actual PromQL query using metric names + label selectors — e.g. " +
				"`kube_pod_container_status_restarts_total{namespace=\"NS\"}` or " +
				"`rate(container_cpu_usage_seconds_total{pod=\"POD\"}[5m])`. " +
				"If unsure which metric to use, call metrics_list first. " +
				"If the query already IS PromQL, check metric name spelling and label syntax: labels must use '=', '!=', '=~', '!~' inside '{}'."
		case strings.Contains(msg, "parse error") && strings.Contains(msg, "["):
			hint = "Hint: Duration format is invalid. Use 's', 'm', 'h', 'd' suffixes (e.g., [5m], [1h])."
		case strings.Contains(msg, "unknown function") && strings.Contains(msg, "label_values"):
			// label_values() is a Grafana template-variable function, not PromQL. The
			// model reaches for it when it needs a label's values, so name the tool
			// that actually provides them rather than listing PromQL functions.
			hint = "Hint: `label_values()` is a Grafana template function, not PromQL — it will never parse here. " +
				"To list the values a label takes, call the " + ToolMetricsLabelValues + " tool instead (label, optional filter)."
		case strings.Contains(msg, "unknown function"):
			hint = "Hint: Unknown PromQL function. Common functions: rate(), irate(), increase(), sum(), avg(), max(), min(), histogram_quantile()."
		default:
			hint = "Hint: Validate the query structure. Ensure metric names exist and label selectors are correctly formatted."
		}
		return fmt.Sprintf(`{"error_type":"syntax_error","message":%q,"suggestion":%q}`, msg, hint)
	}
	return ""
}

// dottedIdentifier matches a bare `a.b` name. Only the first segment has to start
// with a letter or an underscore, which is what keeps a float or a duration out —
// those start with a digit. Later segments may: `composite.k8s.apiserver.request.5xx.rate`
// and `kafka.request.time.99p` are real names on these backends.
var dottedIdentifier = regexp.MustCompile(`[a-zA-Z_][a-zA-Z0-9_]*(?:\.[a-zA-Z0-9_]+)+`)

// promQLRejectsOnlyDots reports whether the only thing Prometheus's grammar
// objected to is the dots inside identifiers. It re-parses the query with every
// dotted name underscored and returns true only when that version is valid, so a
// query that is malformed for any other reason — natural language, a stray
// bracket — still fails the gate. The rewrite decides; it is never sent.
func promQLRejectsOnlyDots(query string) bool {
	underscored := dottedIdentifier.ReplaceAllStringFunc(query, func(s string) string {
		return strings.ReplaceAll(s, ".", "_")
	})
	if underscored == query {
		return false
	}
	_, err := promQLParser.ParseExpr(underscored)
	return err == nil
}

// dottedMetricBackends are the backends whose own catalogue is written in dotted
// OTel names and that answer a query carrying them. Verified per backend against
// dev rather than inferred from the provider being "not Prometheus": SolarWinds
// answers the dotted name and 404s every other spelling, and SigNoz is quoted
// into `{"k8s.pod.cpu.usage"}` by api-server before the query is sent.
//
// A backend that is not listed keeps the gate, so an unverified one fails the way
// it does today instead of in a new way. Add to this only with evidence that the
// backend's names carry dots and that it accepts them.
var dottedMetricBackends = map[string]bool{
	"solarwinds": true,
	"signoz":     true,
}

// backendAcceptsDottedNames is the membership test on its own, so every backend
// can be exercised without an environment wired up for it.
func backendAcceptsDottedNames(provider string) bool {
	return dottedMetricBackends[strings.ToLower(strings.TrimSpace(provider))]
}

// metricsBackendAcceptsDottedNames resolves the account's metrics backend through
// the same helper the discovery tools use, so the two cannot disagree about which
// one it is. An unknown account and a failed lookup both resolve to "prometheus",
// which is not on the list and so keeps the gate.
func metricsBackendAcceptsDottedNames(accountId string) bool {
	return backendAcceptsDottedNames(MetricsDiscoveryProvider(accountId))
}

// ownQueryTextBackends are the backends whose query is not PromQL but a text form
// api-server parses itself, refusing a malformed one with an error that names the
// fault. SolarWinds takes "<metric> | filter: … | groupBy: … | aggregateBy: …"
// (api-server swApplyQueryText); the Prometheus grammar refuses every such query
// for its "|", so it is not applied to these backends at all.
var ownQueryTextBackends = map[string]bool{
	"solarwinds": true,
}

func backendReadsOwnQueryText(provider string) bool {
	return ownQueryTextBackends[strings.ToLower(strings.TrimSpace(provider))]
}

// metricsBackendReadsOwnQueryText resolves the backend as
// metricsBackendAcceptsDottedNames does, so an unknown account keeps the gate.
func metricsBackendReadsOwnQueryText(accountId string) bool {
	return backendReadsOwnQueryText(MetricsDiscoveryProvider(accountId))
}

func (m PrometheusExecuteTool) cleanupQuery(query string) string {
	query = strings.TrimSpace(query)
	foundClusterMetrics := false
	for _, s := range []string{"node_", "kube_", "container_", "pod_"} {
		if strings.Contains(query, s) {
			foundClusterMetrics = true
			break
		}
	}
	if !foundClusterMetrics {
		query = strings.ReplaceAll(query, "__CLUSTER__", "")
	}
	return query
}

// uniqueCleanedQueries cleans each ';'-separated query and drops repeats, so a
// duplicate in a batch is run once and cannot collide on seriesByQuery/finalData.
func (m PrometheusExecuteTool) uniqueCleanedQueries(queries []string) []string {
	seen := make(map[string]struct{}, len(queries))
	out := make([]string, 0, len(queries))
	for _, q := range queries {
		q = m.cleanupQuery(q)
		if _, dup := seen[q]; dup {
			continue
		}
		seen[q] = struct{}{}
		out = append(out, q)
	}
	return out
}

// extractPromQLFromCommand checks whether the command string is a JSON object
// containing a "query" or "command" key (common when the LLM wraps the PromQL
// inside a structured payload instead of providing a raw expression). If so it
// extracts the actual PromQL and moves any extra keys (range, start_time, …)
// into the arguments map so they are not lost.
func extractPromQLFromCommand(command string, arguments map[string]any) (string, map[string]any) {
	trimmed := strings.TrimSpace(command)
	// Note: valid PromQL label selectors also start with '{' but use '='
	// (not ':') as the key-value separator, so they are never valid JSON.
	if !strings.HasPrefix(trimmed, "{") {
		return command, arguments
	}

	var parsed map[string]any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return command, arguments
	}

	// Try to find the actual PromQL string inside the JSON.
	promql := ""
	for _, key := range []string{"query", "command", "promql_query", "promql"} {
		if q, ok := parsed[key].(string); ok && q != "" {
			promql = q
			delete(parsed, key)
			break
		}
	}
	if promql == "" {
		return command, arguments
	}

	// Merge remaining keys into arguments so time params are preserved.
	if arguments == nil {
		arguments = map[string]any{}
	}
	for k, v := range parsed {
		if _, exists := arguments[k]; !exists {
			arguments[k] = v
		}
	}

	return promql, arguments
}

func (m PrometheusExecuteTool) Call(nbRequestContext core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	// A targeted child's call reads the target's account throughout (views,
	// provider, routing), exactly as inside the metrics/traces sub-agents.
	// Saved files belong to the conversation's workspace, so they are written
	// with the context as it was before ForTarget (see ForTarget's doc).
	convCtx := nbRequestContext
	nbRequestContext = nbRequestContext.ForTarget()
	nbRequestContext.Ctx.GetLogger().Info("prometheus: executing queryPrometheus tool call", "query", input.Command)

	// Guard: LLM may wrap PromQL inside a JSON object (double-serialization).
	origCmd := input.Command
	input.Command, input.Arguments = extractPromQLFromCommand(input.Command, input.Arguments)
	if input.Command != origCmd {
		nbRequestContext.Ctx.GetLogger().Warn("prometheus: detected JSON-wrapped PromQL (double-serialization), extracted query",
			"original", origCmd, "extracted", input.Command)
	}

	query := strings.ReplaceAll(input.Command, "\\", "")
	query = strings.ReplaceAll(query, "`", "")

	// split query by ;
	queries := m.uniqueCleanedQueries(strings.Split(query, ";"))
	finalData := make(map[string]any)
	// seriesByQuery holds every matched series (stats + raw timestamps/values)
	// per ';'-separated query, so an oversized result can be saved whole to the
	// workspace instead of being cut down.
	seriesByQuery := make(map[string][]any, len(queries))
	var totalSeries, totalPoints int
	endTime := time.Now()
	startTime := endTime.Add(-24 * time.Hour)

	// also check query in json format && start/end time on that. for future
	t1, t2, err := ExtractStartEndtimeFromLabels(nbRequestContext, input.Arguments)
	if err == nil {
		startTime = t1
		endTime = t2
	}
	requestedStep, err := parsePromStep(input.Arguments["step"])
	if err != nil {
		return core.NBToolResponse{
			Data:   fmt.Sprintf(`{"error_type":"invalid_step","message":%q,"suggestion":"Pass step as a duration such as '30s', '5m' or '1h', or as a number of seconds, or omit it."}`, err.Error()),
			Status: core.NBToolResponseStatusError,
		}, nil
	}
	// An instant query has no step and returns one point per series, so neither
	// the step note nor the long-window file below applies to it.
	instant := boolArg(input, "instant")
	stepSeconds, stepNote := 0, ""
	if !instant {
		stepSeconds, stepNote = resolvePromStep(requestedStep, endTime.Sub(startTime))
	}

	queryAccountId := nbRequestContext.AccountId
	if target := nbRequestContext.QueryConfig.DelegatedTarget; target != nil && target.AccountID != "" {
		queryAccountId = target.AccountID
	}

	for _, q := range queries {

		// Validate PromQL syntax locally before hitting the relay server.
		// This catches issues like comma-separated queries, missing brackets,
		// or invalid label matchers in ~0ms — no network round-trip needed.
		// Returns a structured, actionable error so the LLM can self-correct
		// without escalating to the promql_query sub-agent (saves ~565s/run).
		//
		// The grammar is Prometheus's, but the backend is whatever the account
		// configured. An OTel-named one reports metrics as
		// `k8s.pod.memory.working_set` through metrics_list and answers that exact
		// name, which this parser rejects for the dots. So when the dots are the
		// only objection and the backend is one of those, let it judge its own names.
		if parseErr := validatePromQLSyntax(q); parseErr != "" {
			if promQLRejectsOnlyDots(q) && metricsBackendAcceptsDottedNames(queryAccountId) {
				nbRequestContext.Ctx.GetLogger().Info("prometheus: dotted metric name kept for a backend that uses them", "query", q)
			} else if metricsBackendReadsOwnQueryText(queryAccountId) {
				nbRequestContext.Ctx.GetLogger().Info("prometheus: query left to a backend that parses its own query text", "query", q)
			} else {
				nbRequestContext.Ctx.GetLogger().Warn("prometheus: PromQL syntax error detected before relay call", "query", q, "error", parseErr)
				return core.NBToolResponse{
					Data:   parseErr,
					Status: core.NBToolResponseStatusError,
				}, nil
			}
		}

		apiDataAny, err := m.executePromQl(nbRequestContext, q, queryAccountId, map[string]any{
			"end_time":     endTime.UTC().Format("2006-01-02T15:04:05Z07:00"),
			"start_time":   startTime.UTC().Format("2006-01-02T15:04:05Z07:00"),
			"step_seconds": stepSeconds,
			"instant":      instant,
		})

		if err != nil {
			nbRequestContext.Ctx.GetLogger().Error("unable to execute tool query", "error", err.Error())
			return core.NBToolResponse{
				Data:   "",
				Status: core.NBToolResponseStatusError,
			}, err
		}
		apiData := apiDataAny
		for _, s := range apiData {
			if ss, ok1 := s.(map[string]any); ok1 && ss["values"] != nil {
				valuesAny, ok := ss["values"].([]any)
				if !ok {
					nbRequestContext.Ctx.GetLogger().Warn("prometheus: 'values' field is not a slice of expected type", "series", ss)
					continue
				}
				if len(valuesAny) == 0 {
					continue
				}
				valuesFloat := make([]float64, len(valuesAny))
				sum := 0.0
				minIdx, maxIdx := 0, 0

				for i, v := range valuesAny {
					var f float64
					var e error
					switch val := v.(type) {
					case string:
						f, e = strconv.ParseFloat(val, 64)
					case float64:
						f = val
					case json.Number:
						f, e = val.Float64()
					default:
						f = 0
						e = errors.New("unsupported value type in prometheus response")
					}

					if e != nil {
						f = 0
					}
					if math.IsInf(f, 0) || math.IsNaN(f) {
						f = 0
					}
					valuesFloat[i] = f
					sum += f

					if f < valuesFloat[minIdx] {
						minIdx = i
					}
					if f > valuesFloat[maxIdx] {
						maxIdx = i
					}
				}

				avgValue := sum / float64(len(valuesFloat))

				// Get timestamps for min/max, and for the last point: a range
				// query's points sit on its step, so the last one can be a step old
				// and a "current value" answer must say when it was taken.
				lastIdx := len(valuesFloat) - 1
				var minTimestamp, maxTimestamp, lastTimestamp any
				if tsAny, ok := ss["timestamps"].([]any); ok {
					if minIdx < len(tsAny) {
						minTimestamp = tsAny[minIdx]
					}
					if maxIdx < len(tsAny) {
						maxTimestamp = tsAny[maxIdx]
					}
					if lastIdx < len(tsAny) {
						lastTimestamp = tsAny[lastIdx]
					}
				}

				// Sort a copy for p99
				sortedValues := make([]float64, len(valuesFloat))
				copy(sortedValues, valuesFloat)
				slices.Sort(sortedValues)

				p99Index := 0
				if len(sortedValues) > 1 {
					p99Index = int(float64(len(sortedValues))*.99) - 1
				}

				statsMap := map[string]any{
					"min":            sortedValues[0],
					"max":            sortedValues[len(sortedValues)-1],
					"avg":            avgValue,
					"p99":            sortedValues[p99Index],
					"min_timestamp":  minTimestamp,
					"max_timestamp":  maxTimestamp,
					"last":           valuesFloat[lastIdx],
					"last_timestamp": lastTimestamp,
				}
				ss["stats"] = statsMap
				// Write sanitized values back to replace raw values (which may contain +Inf/NaN strings)
				ss["values"] = valuesFloat
			}
		}

		sanitizeFloats(apiData)
		seriesByQuery[q] = apiData
		totalSeries += len(apiData)
		totalPoints += countSeriesPoints(apiData)
	}
	// Before the stats-only pass below strips the points they are built from.
	chartNotes, charts := promChartNotes(nbRequestContext, queries, seriesByQuery)

	// Every series already has stats (min/max/avg/p99). When the raw
	// timestamps/values are too large to hand the planner inline, they are
	// saved in full to a workspace file and only the stats go inline, so no
	// data is lost.
	var (
		fileRef    string
		saveFailed bool
		refs       []core.NBToolResponseReference
	)
	oversized := totalPoints > maxInlinePoints || totalSeries > maxInlineSeries
	// Bytes too, not only counts: a node-CPU query returns one series per core and
	// mode, and under the count limits its 50–100 KB went inline whole, growing the
	// Prometheus agent's context 15–27k tokens per step (58–69 s to first token by step
	// 4 on dev, #39201). es_metrics_query bounds the same way.
	if !oversized {
		if b, err := common.MarshalJson(seriesByQuery); err == nil && len(b) > promInlineBytes {
			oversized = true
		}
	}
	if oversized {
		// Save before statsOnlySeries below: it strips timestamps/values from these same maps in place.
		fileRef, refs, err = saveSeriesToWorkspace(convCtx, seriesByQuery)
		saveFailed = err != nil
		if saveFailed {
			nbRequestContext.Ctx.GetLogger().Warn("prometheus: failed to save metrics to workspace", "error", err.Error())
		}
	}
	shown, used := 0, 0
	for _, q := range queries {
		apiData, ok := seriesByQuery[q]
		if !ok {
			continue
		}
		if oversized {
			n := len(apiData)
			apiData, shown, used = statsOnlySeriesWithin(apiData, shown, used)
			if n > 0 && len(apiData) == 0 {
				// Not "[]": that reads as no data when the series are only in the saved file.
				where := "see the saved file"
				if saveFailed {
					where = "narrow this query to see them"
				}
				finalData[q] = fmt.Sprintf("%d series, not shown inline (inline limit reached); %s", n, where)
				continue
			}
		}
		data, err := common.MarshalJson(apiData)
		if err != nil {
			nbRequestContext.Ctx.GetLogger().Error("prometheus: unable to marshal data", "error", err.Error())
			return core.NBToolResponse{
				Data:   err.Error(),
				Status: core.NBToolResponseStatusError,
			}, err
		}
		finalData[q] = string(data)
	}
	// Check if all queries returned empty results
	allEmpty := true
	for _, v := range finalData {
		if vStr, ok := v.(string); ok && vStr != "[]" && vStr != "null" {
			allEmpty = false
			break
		}
	}
	if allEmpty {
		slog.Info("prometheus: all queries returned empty data", "query", input.Command, "parentAgentId", nbRequestContext.ParentAgentId)
		return core.NBToolResponse{
			Data:              prometheusNoDataMessage(input.Command),
			Status:            core.NBToolResponseStatusSuccess,
			References:        metricsQueryReferences(convCtx, m.Provider, input.Command),
			AdditionalDetails: metricsStepDetails(convCtx, m.Provider),
		}, nil
	}

	// Every note rides in __data_note: the Prometheus agent keeps that key verbatim and
	// would render any other key as a query.
	var dataNotes []string
	if stepNote != "" {
		dataNotes = append(dataNotes, stepNote)
	}
	if oversized {
		dataNotes = append(dataNotes, seriesFileNote(fileRef, saveFailed, totalSeries, totalPoints, shown))
	} else if !instant && endTime.Sub(startTime) > 24*time.Hour {
		// A history longer than the default day is what a trend is computed from, so it
		// lands in a file even when it is small enough to stay inline as well.
		longRef, longRefs, err := saveSeriesToWorkspace(convCtx, seriesByQuery)
		if err != nil {
			nbRequestContext.Ctx.GetLogger().Warn("prometheus: failed to save long-window metrics to workspace", "error", err.Error())
		} else {
			refs = longRefs
			dataNotes = append(dataNotes, longWindowFileNote(longRef, totalSeries, totalPoints))
		}
	}
	if len(dataNotes) > 0 {
		finalData["__data_note"] = strings.Join(dataNotes, " ")
	}
	if len(chartNotes) > 0 {
		finalData["__chart_note"] = strings.Join(chartNotes, "\n")
	}

	dataResponse, err := common.MarshalJson(finalData)
	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("prometheus: unable to marshal final data", "error", err.Error())
		return core.NBToolResponse{
			Data:   "",
			Status: core.NBToolResponseStatusError,
		}, err
	}
	return core.NBToolResponse{
		Data:              string(dataResponse),
		Type:              core.NBToolResponseTypeJson,
		Status:            core.NBToolResponseStatusSuccess,
		References:        append(refs, metricsQueryReferences(convCtx, m.Provider, input.Command)...),
		AdditionalDetails: metricsStepDetails(convCtx, m.Provider),
		Metadata:          core.MetricChartMetadata(charts),
	}, nil
}

// metricsQueryReferences are the sources prometheus_execute adds for a query: the step
// itself, which opens the query and what it returned for every provider, and a link to
// the cluster's Query Metrics tab where that tab can re-run it. It only runs a linked
// query for Prometheus (QueryMetrics.tsx), and against the conversation's account, so
// the link is left out for every other store and for a query that ran on another
// account (a delegated target).
func metricsQueryReferences(ctx core.NbToolContext, provider, query string) []core.NBToolResponseReference {
	refs := []core.NBToolResponseReference{core.MetricsQueryStepReference(query)}
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "", "prometheus":
	default:
		return refs
	}
	if !ranOnOwnAccount(ctx) {
		return refs
	}
	return append(refs, core.GetNudgebeeUIReferenceForClusterDetails(ctx, []string{"monitoring", "query"}, "Query Prometheus", map[string]string{"tab": "4", "subtab": "2"}, query))
}

// ranOnOwnAccount reports whether the query ran on the account the tool context names,
// not on a delegated target in another account. It needs the context as it was before
// ForTarget: ForTarget moves AccountId to the target and drops DelegatedTarget, after
// which every query looks like it ran on its own account.
func ranOnOwnAccount(ctx core.NbToolContext) bool {
	if ctx.DataAccountID() != ctx.AccountId {
		return false
	}
	target := ctx.QueryConfig.DelegatedTarget
	return target == nil || target.AccountID == "" || target.AccountID == ctx.AccountId
}

// metricsStepDetails records on the step which store prometheus_execute queried, so
// the app names and badges the step after that store (ScienceLogic SL1, Dynatrace, ...)
// rather than after the shared tool. Left out when the provider is unknown or the
// query ran on another account, whose store this tool was not pinned to.
func metricsStepDetails(ctx core.NbToolContext, provider string) map[string]any {
	provider = strings.TrimSpace(provider)
	if provider == "" || !ranOnOwnAccount(ctx) {
		return nil
	}
	return map[string]any{core.MetricsProviderMetadataKey: provider}
}

func (m PrometheusExecuteTool) executePromQl(nbRequestContext core.NbToolContext, query string, accountId string, configs map[string]any) ([]any, error) {
	endTimeStr := time.Now().UTC().Format(time.RFC3339)
	if configs["end_time"] != nil && configs["end_time"] != "" {
		endTimeStr = configs["end_time"].(string)
	}
	endTime, err := time.Parse(time.RFC3339, endTimeStr)
	if err != nil {
		return nil, fmt.Errorf("executePromQl: parse end_time: %w", err)
	}
	startTime := endTime.Add(-24 * time.Hour)
	if configs["start_time"] != nil && configs["start_time"] != "" {
		startTimeStr := configs["start_time"].(string)
		startTime, err = time.Parse(time.RFC3339, startTimeStr)
		if err != nil {
			return nil, fmt.Errorf("executePromQl: parse start_time: %w", err)
		}
	}

	endTime = endTime.UTC()
	startTime = startTime.UTC()

	// A caller-resolved step (see resolvePromStep) wins; otherwise aim for ~60
	// data points over the window.
	stepSeconds, _ := configs["step_seconds"].(int)
	if stepSeconds <= 0 {
		duration := endTime.Sub(startTime)
		step := duration / 60
		if step < time.Minute {
			step = time.Minute
		}
		stepSeconds = int(step.Seconds())
	}

	// Ask the services-server rather than the relay: it resolves the account's
	// metrics provider, so a Prometheus connected without an agent (#37536) is
	// queried over HTTP and an agent-backed one still goes through the relay —
	// the same path the logs and traces tools already take.
	slog.Debug("prometheus query", "query", query, "start_time", startTime, "end_time", endTime, "step_seconds", stepSeconds)
	// A caller that builds an NbToolContext by hand can leave Ctx nil, and this
	// dereference then takes the whole request down rather than failing one tool
	// call — GetCurrentOtelHosts did exactly that, panicking every prompt build
	// that reached it. Fail as an error so the caller can carry on without it.
	if nbRequestContext.Ctx == nil {
		return nil, fmt.Errorf("executePromQl: nil request context")
	}
	req := core.ObservabilityMetricsQueryRequest{
		AccountId:    accountId,
		Queries:      map[string]string{"query": query},
		StartTime:    startTime.UnixMilli(),
		EndTime:      endTime.UnixMilli(),
		StepInterval: stepSeconds,
	}
	if instant, _ := configs["instant"].(bool); instant {
		// api-server's sources read the flag from two places: Prometheus and
		// Chronosphere from request.instant, CubeAPM, SigNoz, OpenObserve and the
		// rest from the top-level field. Set both so every provider runs it.
		req.Instant = true
		req.Request = map[string]any{"instant": true}
		req.StepInterval = 0
	}
	response, err := promQueryMetrics(*nbRequestContext.Ctx, req)
	if err != nil {
		return nil, fmt.Errorf("executePromQl: metrics query: %w", err)
	}
	seriesData, err := m.seriesFromMetricsResponse(response)
	if err != nil {
		return nil, fmt.Errorf("executePromQl: %w", err)
	}
	slog.Debug("prometheus response data", "data", seriesData)
	return seriesData, nil
}

// seriesFromMetricsResponse flattens the services-server answer into the
// `[{metric, timestamps, values}]` list the stats pass consumes — the shape the
// relay's series_list_result carried, with numeric values. A per-query failure
// arrives in results[].error rather than the HTTP status, so it is surfaced here
// the way the relay's result_type=error envelope was.
func (m PrometheusExecuteTool) seriesFromMetricsResponse(response core.ObservabilityMetricsQueryResponse) ([]any, error) {
	out := []any{}
	for _, result := range response.Results {
		if result.Error != nil && *result.Error != "" {
			return nil, errors.New(*result.Error)
		}
		for _, series := range result.Payload {
			metric := make(map[string]any, len(series.Metric))
			for k, v := range series.Metric {
				metric[k] = v
			}
			timestamps := make([]any, 0, len(series.Timestamps))
			for _, ts := range series.Timestamps {
				timestamps = append(timestamps, float64(ts))
			}
			values := make([]any, 0, len(series.Values))
			for _, v := range series.Values {
				values = append(values, v)
			}
			out = append(out, map[string]any{"metric": metric, "timestamps": timestamps, "values": values})
		}
	}
	return out, nil
}

// sanitizeFloats recursively walks a data structure and replaces any +Inf/NaN
// float64 values with 0, preventing JSON marshal failures.
func sanitizeFloats(v any) any {
	switch val := v.(type) {
	case float64:
		if math.IsInf(val, 0) || math.IsNaN(val) {
			return float64(0)
		}
		return val
	case []any:
		for i, item := range val {
			val[i] = sanitizeFloats(item)
		}
	case map[string]any:
		for k, item := range val {
			val[k] = sanitizeFloats(item)
		}
	case []float64:
		for i, f := range val {
			if math.IsInf(f, 0) || math.IsNaN(f) {
				val[i] = 0
			}
		}
	}
	return v
}

// maxInlinePoints and maxInlineSeries bound how much raw series data
// prometheus_execute puts inline; past either, the full result is saved to a
// workspace file and only per-series stats go inline. Grounded in a 30-day
// sample of real calls: p99 total points/call was 3,407 and p99 series/call
// was 51, so typical queries stay inline.
const (
	maxInlinePoints = 2000
	maxInlineSeries = 150
)

// countSeriesPoints sums the raw timestamps across series.
func countSeriesPoints(apiData []any) int {
	points := 0
	for _, s := range apiData {
		if ss, ok := s.(map[string]any); ok {
			if ts, ok := ss["timestamps"].([]any); ok {
				points += len(ts)
			}
		}
	}
	return points
}

// seriesSignificance ranks a series by the magnitude of its stats.max, for
// choosing which series' stats go inline. Series without stats sort last.
func seriesSignificance(s any) float64 {
	ss, ok := s.(map[string]any)
	if !ok {
		return math.Inf(-1)
	}
	stats, ok := ss["stats"].(map[string]any)
	if !ok {
		return math.Inf(-1)
	}
	max, ok := stats["max"].(float64)
	if !ok || math.IsNaN(max) {
		// NaN would break the strict weak ordering sort.SliceStable requires.
		return math.Inf(-1)
	}
	return math.Abs(max)
}

// statsOnlySeries returns apiData ranked by descending significance
// (deterministic, so retried calls see the same subset) with timestamps/values
// removed, stopping once shown reaches maxInlineSeries. shown is the running
// count across a ';'-batch so the cap bounds the whole call.
func statsOnlySeries(apiData []any, shown int) ([]any, int) {
	sort.SliceStable(apiData, func(i, j int) bool {
		return seriesSignificance(apiData[i]) > seriesSignificance(apiData[j])
	})
	kept := make([]any, 0, len(apiData))
	for _, s := range apiData {
		if shown >= maxInlineSeries {
			break
		}
		if ss, ok := s.(map[string]any); ok {
			delete(ss, "values")
			delete(ss, "timestamps")
		}
		kept = append(kept, s)
		shown++
	}
	return kept, shown
}

// saveSeriesToWorkspace writes the full per-query series (stats, timestamps,
// values) as JSON to the conversation workspace so shell_execute/jq can read it.
func saveSeriesToWorkspace(nbRequestContext core.NbToolContext, seriesByQuery map[string][]any) (string, []core.NBToolResponseReference, error) {
	body, err := common.MarshalJson(seriesByQuery)
	if err != nil {
		return "", nil, err
	}
	filename := fmt.Sprintf("metrics_prometheus_%d.json", time.Now().UnixNano())
	if err := wm.SaveFile(nbRequestContext.Ctx, nbRequestContext.AccountId, nbRequestContext.ConversationId, filename, string(body)); err != nil {
		return "", nil, err
	}
	return filename, []core.NBToolResponseReference{{
		Text:        filename,
		Url:         filename,
		Type:        "file",
		Description: "Full Prometheus query results",
	}}, nil
}

// promUnitBySuffix maps a metric name suffix to the unit of its raw values, and
// of their per-second rate. Order matters: the first matching suffix wins.
var promUnitBySuffix = []struct{ suffix, raw, perSecond string }{
	{"_bytes_total", "bytes", "bytes_per_second"},
	{"_bytes", "bytes", "bytes_per_second"},
	{"_seconds_total", "seconds", "number"}, // rate of CPU seconds is cores
	{"_seconds_bucket", "seconds", "number"},
	{"_seconds", "seconds", "number"},
}

// promUnitLosingFuncs return a count or a time, not the metric's unit.
var promUnitLosingFuncs = map[string]bool{
	"count_over_time": true, "changes": true, "resets": true, "absent": true,
	"absent_over_time": true, "timestamp": true, "time": true, "scalar": true,
}

// promChartFormat is the unit of a query's values, read from its metric name when the
// query is one metric under functions and aggregations only. Arithmetic, counts or
// several metrics change the unit, so those stay "number": no label beats a wrong one.
func promChartFormat(query string) string {
	expr, err := promQLParser.ParseExpr(query)
	if err != nil {
		return "number"
	}
	name, perSecond, quantile, known := "", false, false, true
	parser.Inspect(expr, func(node parser.Node, _ []parser.Node) error {
		switch n := node.(type) {
		case *parser.BinaryExpr:
			known = false
		case *parser.AggregateExpr:
			if n.Op == parser.COUNT || n.Op == parser.COUNT_VALUES || n.Op == parser.GROUP {
				known = false
			}
		case *parser.Call:
			switch {
			case n.Func.Name == "rate" || n.Func.Name == "irate" || n.Func.Name == "deriv":
				perSecond = true
			case n.Func.Name == "histogram_quantile":
				quantile = true // of rate(..._bucket): the bucket bound's unit, not per second
			case promUnitLosingFuncs[n.Func.Name]:
				known = false
			}
		case *parser.VectorSelector:
			if name != "" && n.Name != name {
				known = false
			}
			name = n.Name
		}
		return nil
	})
	if !known || name == "" {
		return "number"
	}
	if quantile {
		perSecond = false
	}
	for _, u := range promUnitBySuffix {
		if strings.HasSuffix(name, u.suffix) {
			if perSecond {
				return u.perSecond
			}
			return u.raw
		}
	}
	return "number"
}

// promChartNotes builds a chart of each query's full series (#40909) and returns the
// notes that tell the model its chart_ref, with the charts for the response metadata.
// A chart that cannot be built is skipped: the data is still inline or in the saved file.
func promChartNotes(nbRequestContext core.NbToolContext, queries []string, seriesByQuery map[string][]any) ([]string, map[string]json.RawMessage) {
	var notes []string
	charts := map[string]json.RawMessage{}
	for _, q := range queries {
		var series []core.MetricChartSeries
		for _, s := range seriesByQuery[q] {
			ss, ok := s.(map[string]any)
			if !ok {
				continue
			}
			cs := core.MetricChartSeries{Labels: map[string]string{}}
			if metric, ok := ss["metric"].(map[string]any); ok {
				for k, v := range metric {
					cs.Labels[k] = fmt.Sprint(v)
				}
			}
			if ts, ok := ss["timestamps"].([]any); ok {
				for _, t := range ts {
					f, _ := t.(float64)
					cs.Timestamps = append(cs.Timestamps, int64(f))
				}
			}
			switch vals := ss["values"].(type) {
			case []float64:
				cs.Values = vals
			case []any: // a series the stats pass above left unconverted
				for _, v := range vals {
					f, _ := v.(float64)
					cs.Values = append(cs.Values, f)
				}
			}
			series = append(series, cs)
		}
		title := q
		if r := []rune(title); len(r) > 80 {
			title = string(r[:79]) + "…"
		}
		chart, ok := core.BuildMetricChart(title, series)
		if !ok {
			continue
		}
		chart.Format = promChartFormat(q)
		ref, err := core.AddMetricChart(charts, chart)
		if err != nil {
			nbRequestContext.Ctx.GetLogger().Warn("prometheus: unable to build chart", "error", err.Error())
			continue
		}
		notes = append(notes, core.MetricChartNote(ref, chart.Title)+core.MetricChartCoverageNote(chart))
	}
	return notes, charts
}

// longWindowFileNote names the file a longer-than-a-day result was saved to, alongside
// the inline data, and the two ways to work with it.
func longWindowFileNote(fileRef string, totalSeries, totalPoints int) string {
	return fmt.Sprintf("The query window is longer than 24h, so the full results (%d series, %d points, with timestamps and values) are also saved to file_ref %q. Pass that exact file_ref to analyze_metric_series to compute a trend, or read the file with shell_execute.", totalSeries, totalPoints, fileRef)
}

// seriesFileNote tells the planner where the complete data went and what is
// (and is not) inline.
func seriesFileNote(fileRef string, saveFailed bool, totalSeries, totalPoints, shown int) string {
	inline := fmt.Sprintf("Inline results carry only stats (min/max/avg/p99) for the %d of %d matched series with the largest |max|.", shown, totalSeries)
	if saveFailed {
		return inline + " The full data could not be saved to the workspace; narrow the label selector or add aggregation (e.g. sum by(...)) for detail."
	}
	return fmt.Sprintf("%s The complete results (%d series, %d points, with timestamps and values) are saved to file_ref %q as JSON {query: [{labels..., timestamps, values, stats}]}. If you have shell_execute, use jq/python on that file for per-point detail instead of re-running the query; if you do not, narrow the label selector or add aggregation (e.g. sum by(...)) to get detail on specific series.", inline, totalSeries, totalPoints, fileRef)
}

type MetricsListTool struct {
	core.ReadOnlyTool
	Provider     string
	DefaultIndex string
}

func (m MetricsListTool) Name() string {
	return ToolMetricsList
}

func (m MetricsListTool) GetType() core.NBToolType {
	return core.NBToolTypeTool
}

func (m MetricsListTool) Description() string {
	return `Returns List of Available metrics.
		Usage:
		* Input: REQUIRED — a keyword to search metrics (e.g. 'cpu', 'memory').
		  For Elasticsearch/Opensearch you may instead pass an index pattern containing a
		  wildcard (e.g. 'metricbeat-*') to list every metric in that index; without a
		  wildcard the input is treated as a keyword and the account's configured metric
		  index is used.
		* Output: The tool will return the list of metrics.

		Purpose: Use this tool to search for available metrics.
		`
}

func (m MetricsListTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"command": {
				Type:        core.ToolSchemaTypeString,
				Description: "metrics name to search (required)",
			},
		},
		Required: []string{"command"},
	}
}

// esMetricNameField is the metric-name field used by the OTel / Data Prepper pipeline,
// where each document is one {name, value} pair. Beats-family indices have no such
// field: there, one document carries many numeric fields and the metric identity IS the
// field path. See esDiscoverMetricNames.
const esMetricNameField = "name"

// esNumericFieldTypes are the mapping types that denote a metric VALUE path, as opposed
// to a dimension. Kept explicit rather than "not keyword" so an unfamiliar type is
// treated as a dimension instead of being offered as a metric.
var esNumericFieldTypes = map[string]bool{
	"long": true, "integer": true, "short": true, "byte": true,
	"double": true, "float": true, "half_float": true, "scaled_float": true,
	"unsigned_long": true,
}

// esDiscoverMetricNames returns the metric names available in an ES index, and how they
// were derived.
//
// Two pipelines, two answers:
//
//   - OTel / Data Prepper writes {name, value} documents, so the distinct values of
//     `name` are the metric names.
//   - Beats / Elastic Agent writes one document per metricset with many numeric fields,
//     so the NUMERIC FIELD PATHS are the metric names. That is not a reinterpretation:
//     the api-server flattens exactly those paths into the `__name__` label it returns
//     on every series, so this list and what the caller sees in results agree by
//     construction.
//
// Querying only `name` — as this did — returned an empty list on every Beats index while
// the data sat there in plain sight.
func esDiscoverMetricNames(nbRequestContext core.NbToolContext, provider, indexPattern string) ([]core.ObservabilityMetricsSeries, string, error) {
	// Both sources are consulted and merged. Returning on the first non-empty answer
	// is what produced the 2026-08-27 dev failure: under a pattern spanning five
	// document shapes, one OTel-shaped index had two distinct `name` values in the
	// lookup window, that counted as success, and eight CloudWatch metrics sitting in
	// the same pattern were never looked for. The agent was told the environment had
	// two metrics and reported "no RDS metrics found" without issuing a single query.
	//
	// Whichever shape happens to carry a `name` field must not hide the others.
	seen := make(map[string]bool)
	series := make([]core.ObservabilityMetricsSeries, 0)
	// add reports whether the name was accepted, so a caller can count exactly what
	// the list contains. Counting separately let a name that add() rejected — an
	// empty or whitespace-only value — still increment a total, and those totals are
	// the whole point of this change.
	add := func(name string) bool {
		name = strings.TrimSpace(name)
		if name == "" || seen[name] {
			return false
		}
		seen[name] = true
		series = append(series, core.ObservabilityMetricsSeries{Metric: name})
		return true
	}

	// Source 1: distinct values of the metric-name field. These are read from
	// documents, so every name is one that actually exists.
	var fromDocuments int
	labelValuesResp, nameErr := services_server.ListMetricsSeriesLabelValues(
		*nbRequestContext.Ctx, nbRequestContext.AccountId, provider, esMetricNameField,
		map[string]any{"request": map[string]any{"metric_name": indexPattern}},
	)
	if nameErr == nil {
		for _, v := range labelValuesResp.Values {
			if add(v.Value) {
				fromDocuments++
			}
		}
	} else {
		nbRequestContext.Ctx.GetLogger().Info("metrics: ES name-field lookup failed, continuing with mapping field paths",
			"index", indexPattern, "error", nameErr.Error())
	}

	// Source 2: numeric field paths from the index MAPPING. For Beats-family
	// documents the metric's identity IS its field path, so these are real metric
	// names — but a mapping declares what an index may hold, not what it does.
	// Measured on dev: metricbeat-8.19.11 declares 4306 numeric fields and 79 have
	// ever held a value, so 98% of this source is names for data that does not
	// exist. That is where `activemq.broker.connections.count` came from on a
	// cluster running no ActiveMQ, and an agent chased it because we listed it.
	var fromMapping int
	fieldsResp, fieldsErr := services_server.ListMetricsSeriesLabels(
		*nbRequestContext.Ctx, nbRequestContext.AccountId, provider, indexPattern)
	if fieldsErr == nil {
		for _, l := range fieldsResp.Labels {
			t, _ := l.Attributes["type"].(string)
			if !esNumericFieldTypes[t] {
				continue
			}
			if add(l.Label) {
				fromMapping++
			}
		}
	} else {
		// Logged even when the name lookup succeeded: the result is then a partial
		// answer, and silence about the half that failed is how a partial answer gets
		// read as a complete one.
		nbRequestContext.Ctx.GetLogger().Info("metrics: ES mapping-field lookup failed, continuing with name-field results",
			"index", indexPattern, "error", fieldsErr.Error())
	}

	if len(series) == 0 {
		// Both sources empty. Surface whichever error explains it rather than an
		// empty list, which reads as "this environment has no metrics".
		if nameErr != nil {
			return nil, "", nameErr
		}
		if fieldsErr != nil {
			return nil, "", fieldsErr
		}
	}

	return series, esDiscoveryProvenance(fromDocuments, fromMapping), nil
}

// esDiscoveryProvenance describes where a metric-name list came from, so the caller
// can weigh it. Names read from documents are facts; names read from the index mapping
// are possibilities, and presenting the two as one list is what lets an agent spend an
// investigation on metrics that have never been collected.
func esDiscoveryProvenance(fromDocuments, fromMapping int) string {
	switch {
	case fromDocuments > 0 && fromMapping > 0:
		return fmt.Sprintf("%d read from documents, %d declared in the index mapping (those may have no data)",
			fromDocuments, fromMapping)
	case fromDocuments > 0:
		return fmt.Sprintf("%d read from documents", fromDocuments)
	case fromMapping > 0:
		return fmt.Sprintf("%d declared in the index mapping — these may have no data; "+
			"confirm a metric exists before concluding anything from its absence", fromMapping)
	default:
		return "none found"
	}
}

func (m MetricsListTool) Call(nbRequestContext core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	originAccountID := nbRequestContext.AccountId
	nbRequestContext = nbRequestContext.ForTarget()
	if nbRequestContext.AccountId != originAccountID {
		// The provider was resolved for the conversation's account when the
		// tool was built; the target may use a different metrics backend.
		m.Provider = MetricsDiscoveryProvider(nbRequestContext.AccountId)
		m.DefaultIndex = "" // resolved for the target below
	}
	nbRequestContext.Ctx.GetLogger().Info("metrics: executing metrics.metrics tool call", "query", input.Command)
	query := strings.ReplaceAll(input.Command, "\\", "")
	query = strings.ReplaceAll(query, "`", "")

	if query == "" {
		return core.NBToolResponse{
			Data:   "Error: 'command' (search term) is required. Please provide a keyword to search for metrics (e.g., 'cpu', 'memory').",
			Status: core.NBToolResponseStatusError,
		}, nil
	}

	provider := "prometheus"
	if m.Provider != "" {
		provider = m.Provider
	}

	// Check cache before hitting the backend (~8s saved per cache hit).
	cacheKey := nbRequestContext.AccountId + ":" + provider + ":" + query
	if cached, ok := metricsListCache.Load(cacheKey); ok {
		entry := cached.(metricsListCacheEntry)
		if time.Now().Before(entry.expiry) {
			nbRequestContext.Ctx.GetLogger().Info("metrics: cache hit for metrics_list", "query", query)
			return entry.response, nil
		}
		metricsListCache.Delete(cacheKey)
	}

	var metricsResponse core.ObservabilityMetricsSeriesResponse
	// esProvenance records whether the metric names below were read from documents or
	// from the index mapping. Empty for non-ES providers.
	var esProvenance string

	// esQueryIsIndexPattern records whether the caller's input was consumed as an index
	// pattern rather than as a search keyword, so the keyword filter below knows whether
	// there is a keyword left to apply.
	esQueryIsIndexPattern := false

	if strings.EqualFold(provider, "ES") {
		// ES has no metrics_list endpoint, so metric names are discovered as the distinct
		// values of whichever field carries metric identity in this index.
		indexPattern := m.DefaultIndex
		if strings.Contains(query, "*") || strings.Contains(query, "?") {
			indexPattern = query
			esQueryIsIndexPattern = true
		}
		if indexPattern == "" {
			if obsProvider, err := services_server.GetObservabilityProvider(*nbRequestContext.Ctx, nbRequestContext.AccountId, "metrics", ""); err == nil && obsProvider.DefaultIndex != "" {
				indexPattern = obsProvider.DefaultIndex
			}
		}

		series, identityField, err := esDiscoverMetricNames(nbRequestContext, provider, indexPattern)
		if err != nil {
			nbRequestContext.Ctx.GetLogger().Error("metrics: unable to fetch ES metric names", "index", indexPattern, "error", err.Error())
			return core.NBToolResponse{
				Data:   err.Error(),
				Status: core.NBToolResponseStatusError,
			}, err
		}
		if len(series) == 0 {
			// Do not return an empty list here. An empty list is indistinguishable from
			// "this environment has no metrics", which is how an introspection failure
			// gets reported to the user as absent data. Name what was tried instead.
			data := fmt.Sprintf(
				"Could not enumerate metrics in index %q: it exposes neither a %q field nor any numeric fields. "+
					"This is an introspection failure, NOT evidence that the environment has no metrics. "+
					"Fetch a sample document (`{\"index\":%q,\"query\":{\"query\":{\"match_all\":{}},\"size\":1}}`) "+
					"and read the field names from it before concluding anything.",
				indexPattern, esMetricNameField, indexPattern)
			return core.NBToolResponse{
				Data:   data,
				Status: core.NBToolResponseStatusError,
			}, nil
		}
		nbRequestContext.Ctx.GetLogger().Info("metrics: resolved ES metric names",
			"index", indexPattern, "provenance", identityField, "num_metrics", len(series))
		esProvenance = identityField
		metricsResponse = core.ObservabilityMetricsSeriesResponse{Series: series}
	} else {
		var err error
		metricsResponse, err = services_server.ListMetricsSeries(*nbRequestContext.Ctx, nbRequestContext.AccountId, provider, query)
		if err != nil {
			nbRequestContext.Ctx.GetLogger().Error("metrics: unable to fetch metrics", "error", err.Error())
			return core.NBToolResponse{
				Data:   err.Error(),
				Status: core.NBToolResponseStatusError,
			}, err
		}
	}

	// Filter by the caller's keyword. Previously skipped for ES on the assumption that
	// the input was always an index pattern — it is only an index pattern when it holds
	// a wildcard, so every other ES call silently discarded the keyword and returned the
	// same unfiltered list for `cpu` as for `memory`.
	if query != "" && !esQueryIsIndexPattern {
		// Choose filtering method based on config
		if config.Config.EnableLLMMetricsFiltering {
			// Use LLM to intelligently filter metrics based on user question
			nbRequestContext.Ctx.GetLogger().Info("metrics: using LLM-based filtering")
			filteredMetrics, err := filterMetricsWithLLM(nbRequestContext, query, metricsResponse.Series)
			if err != nil {
				nbRequestContext.Ctx.GetLogger().Error("metrics: LLM filtering failed, falling back to fuzzy matching", "error", err.Error())
				// Fallback to fuzzy matching if LLM fails
				metricsResponse.Series = filterMetricsWithFuzzyMatch(query, metricsResponse.Series)
			} else {
				metricsResponse.Series = filteredMetrics
			}
		} else {
			// Use traditional fuzzy matching
			nbRequestContext.Ctx.GetLogger().Info("metrics: using fuzzy matching filtering")
			metricsResponse.Series = filterMetricsWithFuzzyMatch(query, metricsResponse.Series)
		}
	}

	deduped, totalFamilies := capMetricFamilies(metricsResponse.Series)
	metricsResponse.Series = deduped

	dataResponse, err := common.MarshalJson(metricsResponse)
	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("metrics: unable to marshal final data", "error", err.Error())
		return core.NBToolResponse{
			Data:   "",
			Status: core.NBToolResponseStatusError,
		}, err
	}

	responseData := string(dataResponse)
	// State where these names came from. A list mixing names read from documents with
	// names read from an index mapping looks like one set of facts; on dev that
	// mapping contributes 98% names for data that has never been collected, and an
	// agent cannot tell which is which unless we say so.
	if esProvenance != "" {
		responseData = fmt.Sprintf("Metric names: %s.\n\n%s", esProvenance, responseData)
	}
	// Distinguish "nothing matched your keyword" from "we could not read this index".
	// The latter is handled above as an error; saying so here keeps the caller from
	// reading a legitimately-empty filter result as an absence of metrics.
	if len(deduped) == 0 && query != "" && !esQueryIsIndexPattern {
		responseData = fmt.Sprintf(
			"No metric name matched %q. The index was read successfully, so metrics do exist — "+
				"retry with a broader keyword, or pass the index pattern (with a wildcard) to list all metric names.",
			query)
	}
	if totalFamilies > maxPrometheusMetricsInResponse {
		responseData = fmt.Sprintf("Note: Showing %d of %d metric families. Use a more specific keyword to narrow results.\n\n%s", maxPrometheusMetricsInResponse, totalFamilies, responseData)
	}

	// No source: a list of metric names is not a query anyone can re-run, and its
	// search word made a link that ran nothing.
	result := core.NBToolResponse{
		Data:   responseData,
		Type:   core.NBToolResponseTypeJson,
		Status: core.NBToolResponseStatusSuccess,
	}
	metricsListCache.Store(cacheKey, metricsListCacheEntry{response: result, expiry: time.Now().Add(metricsListCacheTTL())})
	return result, nil
}

// prometheusMetricFilterAgent names the metric-filter LLM call in token usage,
// which otherwise records it with an empty agent name.
const prometheusMetricFilterAgent = "prometheus_metric_filter"

// conversationMessageExists reports whether the conversation and message rows
// exist; a var so tests can stub it.
var conversationMessageExists = func(conversationId, messageId string) (bool, error) {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return false, fmt.Errorf("conversationMessageExists: %w", err)
	}
	var exists bool
	err = dbms.Db.Get(&exists, `SELECT EXISTS (SELECT 1 FROM llm_conversation_messages WHERE id = $1 AND conversation_id = $2)`, messageId, conversationId)
	if err != nil {
		return false, fmt.Errorf("conversationMessageExists: %w", err)
	}
	return exists, nil
}

// metricFilterUsageIDs returns the conversation and message to bill the
// metric-filter call to, or empty ids when they are not real rows. Token usage
// references both by foreign key, and some tool contexts carry synthetic ids
// (a watch source uses its watch id for both, see watch/source.go); billing to
// those would fail the insert and lose the usage row it records today.
func metricFilterUsageIDs(conversationId, messageId string) (string, string) {
	if _, err := uuid.Parse(conversationId); err != nil {
		return "", ""
	}
	if _, err := uuid.Parse(messageId); err != nil {
		return "", ""
	}
	exists, err := conversationMessageExists(conversationId, messageId)
	if err != nil || !exists {
		return "", ""
	}
	return conversationId, messageId
}

// filterMetricsWithLLM uses LLM to intelligently filter metrics based on user's question
func filterMetricsWithLLM(nbRequestContext core.NbToolContext, userQuery string, allMetrics []core.ObservabilityMetricsSeries) ([]core.ObservabilityMetricsSeries, error) {
	if len(allMetrics) == 0 {
		return allMetrics, nil
	}

	// Build list of metric names
	metricNames := make([]string, 0, len(allMetrics))
	for _, m := range allMetrics {
		metricNames = append(metricNames, m.Metric)
	}

	// Limit to first 500 metrics to avoid overwhelming the LLM
	maxMetrics := 500
	if len(metricNames) > maxMetrics {
		metricNames = metricNames[:maxMetrics]
	}

	// Build prompt for LLM
	prompt := buildMetricFilterPrompt(userQuery, metricNames)

	// Call LLM via the adapter
	llmClient := core.GetLLMClient()
	if llmClient == nil {
		return nil, errors.New("llm client not initialized")
	}

	conversationId, messageId := metricFilterUsageIDs(nbRequestContext.ConversationId, nbRequestContext.MessageId)
	response, err := llmClient.GenerateContent(
		// The conversation id below only bills the call; a one-shot filter
		// prompt must not create a conversation cache entry.
		core.WithPromptCachingDisabled(nbRequestContext.Ctx),
		nbRequestContext.UserId,
		nbRequestContext.AccountId,
		// Attribute the call to the conversation that ran the tool so it
		// counts against that conversation's budget.
		conversationId,
		messageId,
		prometheusMetricFilterAgent,
		false, // trackContent
		[]llms.MessageContent{
			llms.TextParts(llms.ChatMessageTypeHuman, prompt),
		},
		true, // cleanupMarkdown
	)

	if err != nil {
		return nil, err
	}

	if len(response.Choices) == 0 || len(response.Choices[0].Content) == 0 {
		return nil, errors.New("empty LLM response")
	}

	// Parse LLM response to get filtered metric names
	selectedMetrics := parseMetricNamesFromLLMResponse(response.Choices[0].Content)

	// Filter original metrics based on LLM selection
	filteredMetrics := make([]core.ObservabilityMetricsSeries, 0)
	selectedSet := make(map[string]bool)
	for _, name := range selectedMetrics {
		selectedSet[name] = true
	}

	for _, metric := range allMetrics {
		if selectedSet[metric.Metric] {
			filteredMetrics = append(filteredMetrics, metric)
		}
	}

	// Limit to top maxPrometheusMetricsInResponse results
	if len(filteredMetrics) > maxPrometheusMetricsInResponse {
		filteredMetrics = filteredMetrics[:maxPrometheusMetricsInResponse]
	}

	return filteredMetrics, nil
}

// capMetricFamilies deduplicates histogram families (_bucket, _count, _sum, _total,
// _created) and keeps at most maxPrometheusMetricsInResponse of them, returning the
// family count before the cap. The series arrive in the backend's alphabetical order,
// so a cap of 30 hid every family past the first letters: "connect" matched 87
// families and nudgebee_agent_relay_* never showed (#42990). Names only, so 100 is
// about 1k tokens.
func capMetricFamilies(series []core.ObservabilityMetricsSeries) ([]core.ObservabilityMetricsSeries, int) {
	familySuffixes := []string{"_bucket", "_count", "_sum", "_total", "_created"}
	seen := map[string]bool{}
	deduped := []core.ObservabilityMetricsSeries{}
	for _, m := range series {
		base := m.Metric
		for _, suffix := range familySuffixes {
			if strings.HasSuffix(base, suffix) {
				base = strings.TrimSuffix(base, suffix)
				break
			}
		}
		if !seen[base] {
			seen[base] = true
			deduped = append(deduped, m)
		}
	}
	if len(deduped) > maxPrometheusMetricsInResponse {
		deduped = deduped[:maxPrometheusMetricsInResponse]
	}
	return deduped, len(seen)
}

// filterMetricsWithFuzzyMatch uses traditional fuzzy matching to filter metrics
func filterMetricsWithFuzzyMatch(query string, allMetrics []core.ObservabilityMetricsSeries) []core.ObservabilityMetricsSeries {
	// Score and rank metrics by relevance instead of simple substring match
	type ScoredMetric struct {
		Metric core.ObservabilityMetricsSeries
		Score  int
	}

	scoredMetrics := []ScoredMetric{}
	queryLower := strings.ToLower(query)

	for _, metric := range allMetrics {
		metricLower := strings.ToLower(metric.Metric)
		score := 0

		// Exact match (highest priority)
		if metricLower == queryLower {
			score = 100
		} else if strings.HasPrefix(metricLower, queryLower) {
			// Prefix match: "cpu" matches "cpu_usage_total"
			score = 90
		} else if strings.HasSuffix(metricLower, queryLower) {
			// Suffix match: "total" matches "cpu_usage_total"
			score = 80
		} else {
			// Word boundary match (split by _, ., -)
			words := strings.FieldsFunc(metricLower, func(r rune) bool {
				return r == '_' || r == '.' || r == '-'
			})
			for i, word := range words {
				if word == queryLower {
					// Exact word match, earlier position = higher score
					score = 70 - i*2
					break
				} else if strings.HasPrefix(word, queryLower) {
					// Word prefix match
					score = 60 - i*2
					break
				}
			}

			// Fallback to substring match (lowest priority)
			if score == 0 && strings.Contains(metricLower, queryLower) {
				// Lower score for matches further from start
				idx := strings.Index(metricLower, queryLower)
				score = 50 - (idx / 10)
			}
		}

		// Only include if matched
		if score > 0 {
			scoredMetrics = append(scoredMetrics, ScoredMetric{
				Metric: metric,
				Score:  score,
			})
		}
	}

	// Sort by score (descending), then by name for stable ordering
	sort.Slice(scoredMetrics, func(i, j int) bool {
		if scoredMetrics[i].Score != scoredMetrics[j].Score {
			return scoredMetrics[i].Score > scoredMetrics[j].Score
		}
		return scoredMetrics[i].Metric.Metric < scoredMetrics[j].Metric.Metric
	})

	// Limit to top 100 results
	maxResults := 100
	if len(scoredMetrics) > maxResults {
		scoredMetrics = scoredMetrics[:maxResults]
	}

	// Extract metrics
	filteredMetrics := make([]core.ObservabilityMetricsSeries, len(scoredMetrics))
	for i, sm := range scoredMetrics {
		filteredMetrics[i] = sm.Metric
		// Add match score as metadata for transparency
		if filteredMetrics[i].Attributes == nil {
			filteredMetrics[i].Attributes = make(map[string]any)
		}
		filteredMetrics[i].Attributes["_match_score"] = sm.Score
	}

	return filteredMetrics
}

// buildMetricFilterPrompt creates a prompt for the LLM to filter metrics
func buildMetricFilterPrompt(userQuery string, metricNames []string) string {
	metricsJSON, _ := json.Marshal(metricNames)

	return `You are a metrics filtering assistant. Given a user's question and a list of available metric names, select ONLY the metrics that are relevant to answering the user's question.

User Question: ` + userQuery + `

Available Metrics:
` + string(metricsJSON) + `

Instructions:
1. Analyze the user's question to understand what metrics they need
2. Select ONLY metrics that are directly relevant to answering the question
3. Return the selected metric names as a JSON array
4. If the question is about CPU, select CPU-related metrics
5. If the question is about memory, select memory-related metrics
6. If the question is about network, select network-related metrics
7. Be selective - only include metrics that are clearly relevant

Return ONLY a JSON array of metric names, nothing else. Example: ["metric1", "metric2", "metric3"]`
}

// parseMetricNamesFromLLMResponse extracts metric names from LLM response
func parseMetricNamesFromLLMResponse(content string) []string {
	// Try to parse as JSON array
	var metricNames []string

	// Clean up markdown code blocks if present
	content = strings.TrimSpace(content)
	content = strings.TrimPrefix(content, "```json")
	content = strings.TrimPrefix(content, "```")
	content = strings.TrimSuffix(content, "```")
	content = strings.TrimSpace(content)

	err := json.Unmarshal([]byte(content), &metricNames)
	if err == nil {
		return metricNames
	}

	// Fallback: try to extract metric names line by line
	lines := strings.Split(content, "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		line = strings.Trim(line, `"'`)
		if line != "" && !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "//") {
			metricNames = append(metricNames, line)
		}
	}

	return metricNames
}

type ListMetricsLabelsTool struct {
	core.ReadOnlyTool
	Provider     string
	DefaultIndex string
}

func (m ListMetricsLabelsTool) Name() string {
	return ToolMetricsLabelsList
}

func (m ListMetricsLabelsTool) GetType() core.NBToolType {
	return core.NBToolTypeTool
}

func (m ListMetricsLabelsTool) Description() string {
	return `Returns List of Available labels for a given metric.
		Usage:
		* Input: (required) Metric Name (on Elasticsearch: the index pattern).
		* Optional "filter": part of a field name; only fields whose path contains it are returned (e.g. "DBInstanceIdentifier" finds "aws.dimensions.DBInstanceIdentifier").
		* Output: The tool will return available labels for the given metric.

		Purpose: Use this tool to list the labels available for a given metric name, or to find the full path of a field you know by name.
		`
}

func (m ListMetricsLabelsTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"command": {
				Type:        core.ToolSchemaTypeString,
				Description: "metrics name to fetch labels",
			},
			"filter": {
				Type:        core.ToolSchemaTypeString,
				Description: "Optional part of a field name; only fields whose path contains it are returned (case-insensitive).",
			},
		},
		Required: []string{"command"},
	}
}

// filterLabelsByName keeps the labels whose name contains fragment, case-insensitively.
// On Elasticsearch a field list can run to thousands of paths; this is how the agent
// finds where a field it knows by name actually lives in this index.
func filterLabelsByName(labels []core.ObservabilityMetricsSeriesLabel, fragment string) []core.ObservabilityMetricsSeriesLabel {
	f := strings.ToLower(strings.TrimSpace(fragment))
	if f == "" {
		return labels
	}
	out := make([]core.ObservabilityMetricsSeriesLabel, 0)
	for _, l := range labels {
		if strings.Contains(strings.ToLower(l.Label), f) {
			out = append(out, l)
		}
	}
	return out
}

func (m ListMetricsLabelsTool) Call(nbRequestContext core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	originAccountID := nbRequestContext.AccountId
	nbRequestContext = nbRequestContext.ForTarget()
	if nbRequestContext.AccountId != originAccountID {
		// The provider was resolved for the conversation's account when the
		// tool was built; the target may use a different metrics backend.
		m.Provider = MetricsDiscoveryProvider(nbRequestContext.AccountId)
		m.DefaultIndex = "" // resolved for the target below
	}
	nbRequestContext.Ctx.GetLogger().Info("metrics: executing metrics.label tool call", "query", input.Command)
	query := strings.ReplaceAll(input.Command, "\\", "")
	query = strings.ReplaceAll(query, "`", "")

	if query == "" {
		return core.NBToolResponse{
			Data:   "metrics name is required to fetch labels",
			Status: core.NBToolResponseStatusError,
		}, errors.New("metrics name is required to fetch labels")
	}

	provider := "prometheus"
	if m.Provider != "" {
		provider = m.Provider
	}

	labelsResponse, err := services_server.ListMetricsSeriesLabels(*nbRequestContext.Ctx, nbRequestContext.AccountId, provider, query)

	// On Elasticsearch the input is an index, but the model sometimes passes a metric
	// name instead. That used to be detected by "no wildcard in it" and swapped for the
	// configured index BEFORE asking — which also swapped every exact index name,
	// including remote-cluster ones (`cluster:index`), and returned the configured
	// index's fields labelled as the requested index's. Ask for what was requested
	// first, fall back only when it cannot be read, and say that a fallback happened.
	var fallbackNote string
	if err != nil && strings.EqualFold(provider, "ES") {
		if idxPattern := getESMetricIndexPattern(nbRequestContext, m.DefaultIndex); idxPattern != "" && idxPattern != query {
			if fallback, fallbackErr := services_server.ListMetricsSeriesLabels(*nbRequestContext.Ctx, nbRequestContext.AccountId, provider, idxPattern); fallbackErr == nil {
				fallbackNote = fmt.Sprintf("%q could not be read as an index (%v). These are the fields of the configured metrics index %q instead.", query, err, idxPattern)
				labelsResponse, err = fallback, nil
			}
		}
	}
	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("unable to fetch metrics labels", "error", err.Error())
		return core.NBToolResponse{
			Data:   err.Error(),
			Status: core.NBToolResponseStatusError,
		}, err
	}

	if fragment := sanitizeMetricsArg(argString(input, "filter")); fragment != "" {
		total := len(labelsResponse.Labels)
		labelsResponse.Labels = filterLabelsByName(labelsResponse.Labels, fragment)
		note := fmt.Sprintf("%d of %d fields contain %q.", len(labelsResponse.Labels), total, fragment)
		if fallbackNote != "" {
			fallbackNote += " " + note
		} else {
			fallbackNote = note
		}
	}

	var payload any = labelsResponse
	if fallbackNote != "" {
		payload = map[string]any{"note": fallbackNote, "labels": labelsResponse.Labels}
	}
	dataResponse, err := common.MarshalJson(payload)
	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("metrics: unable to marshal final data", "error", err.Error())
		return core.NBToolResponse{
			Data:   "",
			Status: core.NBToolResponseStatusError,
		}, err
	}

	// No source: a label list is not a query anyone can re-run (see MetricsListTool).
	return core.NBToolResponse{
		Data:   string(dataResponse),
		Type:   core.NBToolResponseTypeJson,
		Status: core.NBToolResponseStatusSuccess,
	}, nil
}

// ListMetricsLabelValuesTool answers "what values does this label actually take?".
//
// metrics_labels_list returns label NAMES only, so an agent that knows a resource by
// its human name (a node, a pod, an instance) had no way to learn how that resource is
// spelled in the label it must filter on. The observed failure mode is a guess-loop:
// filter by a plausible label, get no data, guess a different label name, repeat until
// the iteration budget runs out and the run reports "no data" for a resource that is
// in fact fully instrumented. Enumerating the values ends the loop in one call.
type ListMetricsLabelValuesTool struct {
	core.ReadOnlyTool
	Provider     string
	DefaultIndex string
}

func (m ListMetricsLabelValuesTool) Name() string {
	return ToolMetricsLabelValues
}

func (m ListMetricsLabelValuesTool) GetType() core.NBToolType {
	return core.NBToolTypeTool
}

func (m ListMetricsLabelValuesTool) Description() string {
	return `Returns the actual VALUES a label takes in this environment (metrics_labels_list returns label NAMES only).
		Arguments are JSON, never a query string. Each argument is its own key:
		{"label": "instance", "filter": "worker", "metric": "node_cpu_seconds_total"}
		* label    (required) a single field name, e.g. 'instance', 'node', 'pod'. No spaces, no '&' or '='.
		* filter   (optional) case-insensitive substring narrowing the values. Use it for high-cardinality labels; do NOT append it to 'label'.
		* metric   (optional) narrows to one metric family on Prometheus. IGNORED on Elasticsearch, where the index is resolved from the integration config — do not pass an index here.
		* Output: the list of values for that label, capped and reported as truncated when the cap is hit.

		Purpose: Use this when a query returns no data for a resource you can name, to find out how that resource is actually spelled. Example: a node is known as 'worker-1' but node_* metrics are labelled by 'instance' holding an IP:port — look up the values of 'instance' instead of guessing another label name.` + m.scopedDescription()
}

// labelValuesScopable reports whether the account's metrics provider applies
// match and a window to a label-values lookup (services-server applies them on
// Prometheus, agent-connected or hosted). Other providers would refuse them, so
// the tool does not offer them there.
func (m ListMetricsLabelValuesTool) labelValuesScopable() bool {
	return m.Provider == "" || strings.EqualFold(m.Provider, "prometheus")
}

func (m ListMetricsLabelValuesTool) scopedDescription() string {
	if !m.labelValuesScopable() {
		return ""
	}
	return `
		* match    (optional) only values from series that also carry these labels: a list like ["namespace=demo", "pod=~checkout-.*", "container!=POD"].
		* start_time, end_time (optional, RFC3339) only values seen in this window.
		To list the metric names a namespace or workload has, use label '__name__' with match, e.g. {"label": "__name__", "match": ["namespace=demo"]}. This answers what the Prometheus /api/v1/series API would, without its unbounded output — never query that API directly.`
}

func (m ListMetricsLabelValuesTool) InputSchema() core.ToolSchema {
	schema := core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"label": {
				Type:        core.ToolSchemaTypeString,
				Description: "Label name whose values to list (required), e.g. 'instance', 'node', 'pod'.",
			},
			"filter": {
				Type:        core.ToolSchemaTypeString,
				Description: "Optional case-insensitive substring to narrow the values. Strongly recommended for high-cardinality labels like 'instance' or 'pod'. Pass it as this argument — appending '&filter=...' to 'label' is rejected.",
			},
			"metric": {
				Type:        core.ToolSchemaTypeString,
				Description: "Optional metric name scoping the lookup to one family on Prometheus. Ignored on Elasticsearch, where the index comes from the integration config — passing an index or a metric name here has no effect.",
			},
		},
		Required: []string{"label"},
	}
	if m.labelValuesScopable() {
		schema.Properties["match"] = core.ToolSchemaProperty{
			Type:        core.ToolSchemaTypeArray,
			Items:       map[string]any{"type": "string"},
			Description: "Optional label matchers: only values from series that also carry these labels. Each is label=value, label!=value or label=~regex, e.g. [\"namespace=demo\"]. With label '__name__' this lists the metric names those series have.",
		}
		schema.Properties["start_time"] = core.ToolSchemaProperty{
			Type:        core.ToolSchemaTypeString,
			Description: "Optional start of the window to look in (RFC3339).",
		}
		schema.Properties["end_time"] = core.ToolSchemaProperty{
			Type:        core.ToolSchemaTypeString,
			Description: "Optional end of the window to look in (RFC3339).",
		}
	}
	return schema
}

// parseLabelMatchers turns ["namespace=demo", "pod=~api-.*", "container!=POD"]
// into the label_matchers services-server applies to a label-values lookup.
func parseLabelMatchers(args []string) ([]map[string]any, error) {
	operators := map[string]string{"=": "_eq", "!=": "_neq", "=~": "_regex"}
	matchers := make([]map[string]any, 0, len(args))
	for _, arg := range args {
		arg = strings.TrimSpace(arg)
		if arg == "" {
			continue
		}
		m := labelMatcherArg.FindStringSubmatch(arg)
		if m == nil {
			return nil, fmt.Errorf("'match' entry %q must be one label=value, label!=value or label=~regex — not a {selector}; pass each matcher as its own list entry", arg)
		}
		label, value := strings.TrimSpace(m[1]), strings.Trim(strings.TrimSpace(m[3]), `"'`)
		if label == "" || value == "" || strings.ContainsAny(label, "{}\"' ,") || strings.Contains(value, `"`) {
			return nil, fmt.Errorf("'match' entry %q must be one label=value, label!=value or label=~regex — not a {selector}; pass each matcher as its own list entry", arg)
		}
		matchers = append(matchers, map[string]any{"label": label, "operator": operators[m[2]], "value": value})
	}
	return matchers, nil
}

// sortedJoin keys matchers by content, not by the order the caller listed them.
func sortedJoin(args []string) string {
	sorted := slices.Clone(args)
	slices.Sort(sorted)
	return strings.Join(sorted, "\x00")
}

// labelMatcherArg splits a matcher at its first operator, so a value that itself
// contains "=" or "!=" stays part of the value.
var labelMatcherArg = regexp.MustCompile(`^([^=!~]*)(=~|!=|=)(.*)$`)

// parseLabelValuesWindow parses the optional RFC3339 window of a label-values lookup.
func parseLabelValuesWindow(start, end string) (time.Time, time.Time, error) {
	var startTime, endTime time.Time
	var err error
	if start = strings.TrimSpace(start); start != "" {
		if startTime, err = time.Parse(time.RFC3339, start); err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("'start_time' must be RFC3339 (e.g. 2026-11-03T10:00:00Z), got %q", start)
		}
	}
	if end = strings.TrimSpace(end); end != "" {
		if endTime, err = time.Parse(time.RFC3339, end); err != nil {
			return time.Time{}, time.Time{}, fmt.Errorf("'end_time' must be RFC3339 (e.g. 2026-11-03T11:00:00Z), got %q", end)
		}
	}
	if !startTime.IsZero() && !endTime.IsZero() && endTime.Before(startTime) {
		return time.Time{}, time.Time{}, fmt.Errorf("'end_time' %s is before 'start_time' %s", end, start)
	}
	return startTime, endTime, nil
}

// sanitizeMetricsArg strips the wrapping a planner sometimes emits around an
// argument value — escapes, backticks and surrounding quotes. Quotes matter most:
// on Elasticsearch a quoted value reaches the cluster as an index name, and
// `no such index [\"aws.rds.cpu.total.pct\"]` is the result.
func sanitizeMetricsArg(v string) string {
	v = strings.ReplaceAll(v, "\\", "")
	v = strings.ReplaceAll(v, "`", "")
	return strings.TrimSpace(strings.Trim(strings.TrimSpace(v), `"'`))
}

// validateLabelArg rejects a `label` that is not a single field name.
//
// Observed 2026-08-26: the planner passed
// {"label":"kubernetes.pod.name&filter=api-preprod"} — query-string syntax packed
// into a JSON value, because `filter` is a separate argument it did not reach for.
// The mangled name matched no field, which used to return an empty success, so the
// agent concluded the label did not exist and looked for a different one instead of
// fixing the call. Naming the right argument in the error ends that loop.
func validateLabelArg(label string) error {
	if idx := strings.IndexAny(label, "&?="); idx >= 0 {
		hint := ""
		if amp := strings.Index(label, "&"); amp >= 0 {
			if name, value, found := strings.Cut(label[amp+1:], "="); found {
				hint = fmt.Sprintf(` Pass it as its own argument instead: {"label": %q, %q: %q}.`,
					label[:amp], strings.TrimSpace(name), strings.TrimSpace(value))
			}
		}
		return fmt.Errorf("'label' must be a single field name, got %q — that looks like query-string syntax.%s"+
			" This tool takes JSON arguments, not a URL", label, hint)
	}
	if strings.ContainsAny(label, " \t\n") {
		return fmt.Errorf("'label' must be a single field name with no whitespace, got %q", label)
	}
	return nil
}

// filterAndCapLabelValues drops empties, applies the case-insensitive substring
// filter, sorts, and caps. It returns the capped slice, the count that matched
// BEFORE capping, and whether capping occurred — the agent needs the pre-cap
// count to know whether to narrow its filter.
//
// The second return is every value that passed the filter, for the file a capped
// response points at.
func filterAndCapLabelValues(raw []core.ObservabilityMetricsLabelValue, filter string) ([]string, []string, int, bool) {
	all := filterLabelValues(raw, filter)
	matched := len(all)
	if matched > maxPrometheusLabelValuesInResponse {
		return all[:maxPrometheusLabelValuesInResponse], all, matched, true
	}
	return all, all, matched, false
}

// filterLabelValues is every value that passes the filter, sorted.
func filterLabelValues(raw []core.ObservabilityMetricsLabelValue, filter string) []string {
	lowered := strings.ToLower(filter)
	values := make([]string, 0, len(raw))
	for _, v := range raw {
		if v.Value == "" {
			continue
		}
		if filter != "" && !strings.Contains(strings.ToLower(v.Value), lowered) {
			continue
		}
		values = append(values, v.Value)
	}
	sort.Strings(values)
	return values
}

// saveLabelValuesToWorkspace writes the values a capped response left out, one
// per line, so an agent that needs them all reads the file. Without it the agent
// went around the tool to the backend's HTTP API to get the rest.
func saveLabelValuesToWorkspace(nbRequestContext core.NbToolContext, values []string) (string, []core.NBToolResponseReference, error) {
	filename := fmt.Sprintf("metrics_label_values_%d.txt", time.Now().UnixNano())
	if err := wm.SaveFile(nbRequestContext.Ctx, nbRequestContext.AccountId, nbRequestContext.ConversationId, filename, strings.Join(values, "\n")+"\n"); err != nil {
		return "", nil, err
	}
	return filename, []core.NBToolResponseReference{{
		Text:        filename,
		Url:         filename,
		Type:        "file",
		Description: "All values of the metric label",
	}}, nil
}

// labelValuesProviderParams builds the provider request for metrics_label_values:
// ES takes its index pattern as metric_name, others the metric. ScienceLogic SL1
// can hold thousands of devices, more than the value cap: the filter has to be
// applied on SL1, or a device past the cap could never be found. The local filter
// that follows then sees only matches.
func labelValuesProviderParams(provider, metric, filter, esIndex string) map[string]any {
	params := map[string]any{}
	if strings.EqualFold(provider, "ES") {
		if esIndex != "" {
			params["metric_name"] = esIndex
		}
	} else if metric != "" {
		params["metric_name"] = metric
	}
	// Site24x7 likewise filters its monitor list itself.
	if (strings.EqualFold(provider, "sciencelogic") || strings.EqualFold(provider, "site24x7")) && filter != "" {
		params["filter"] = filter
	}
	return params
}

func (m ListMetricsLabelValuesTool) Call(nbRequestContext core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	// Saved files belong to the conversation's workspace, so they are written with
	// the context as it was before ForTarget (see ForTarget's doc).
	convCtx := nbRequestContext
	originAccountID := nbRequestContext.AccountId
	nbRequestContext = nbRequestContext.ForTarget()
	if nbRequestContext.AccountId != originAccountID {
		// The provider was resolved for the conversation's account when the
		// tool was built; the target may use a different metrics backend.
		m.Provider = MetricsDiscoveryProvider(nbRequestContext.AccountId)
		m.DefaultIndex = "" // resolved for the target below
	}
	label := strings.TrimSpace(argString(input, "label"))
	if label == "" {
		// Some planners pass a single required arg in the bare command instead.
		label = strings.TrimSpace(input.Command)
	}
	label = sanitizeMetricsArg(label)
	// filter and metric were previously passed through raw. An LLM-supplied
	// `"aws.rds.cpu.total.pct"` — quotes included — reached Elasticsearch as the
	// index name and produced `no such index [\"aws.rds.cpu.total.pct\"]`.
	filter := sanitizeMetricsArg(argString(input, "filter"))
	metric := sanitizeMetricsArg(argString(input, "metric"))

	if err := validateLabelArg(label); err != nil {
		return core.NBToolResponse{
			Data:       "Error: " + err.Error(),
			Status:     core.NBToolResponseStatusError,
			IsBadInput: true,
		}, nil
	}

	if label == "" {
		return core.NBToolResponse{
			Data:       "Error: 'label' is required. Provide the label name whose values you want (e.g. 'instance', 'node', 'pod'). Use metrics_labels_list first if you do not know the label names for a metric.",
			Status:     core.NBToolResponseStatusError,
			IsBadInput: true,
		}, nil
	}

	matchArgs := stringArrayArg(input, "match")
	labelMatchers, err := parseLabelMatchers(matchArgs)
	if err != nil {
		return core.NBToolResponse{Data: "Error: " + err.Error(), Status: core.NBToolResponseStatusError, IsBadInput: true}, nil
	}
	startTime, endTime, err := parseLabelValuesWindow(argString(input, "start_time"), argString(input, "end_time"))
	if err != nil {
		return core.NBToolResponse{Data: "Error: " + err.Error(), Status: core.NBToolResponseStatusError, IsBadInput: true}, nil
	}

	provider := "prometheus"
	if m.Provider != "" {
		provider = m.Provider
	}

	nbRequestContext.Ctx.GetLogger().Info("metrics: executing metrics_label_values tool call", "label", label, "filter", filter, "metric", metric, "provider", provider)

	cacheKey := labelValuesCacheKey{
		accountId: nbRequestContext.AccountId,
		provider:  provider,
		label:     label,
		filter:    filter,
		metric:    metric,
		match:     sortedJoin(matchArgs),
		startTime: argString(input, "start_time"),
		endTime:   argString(input, "end_time"),
	}
	if cached, ok := metricsLabelValuesCache.Load(cacheKey); ok {
		if entry, ok := cached.(metricsListCacheEntry); ok && time.Now().Before(entry.expiry) {
			nbRequestContext.Ctx.GetLogger().Info("metrics: cache hit for metrics_label_values", "label", label)
			return entry.response, nil
		}
		metricsLabelValuesCache.Delete(cacheKey)
	}

	// `metric_name` carries two different things depending on provider: a metric name
	// on Prometheus and friends, but on Elasticsearch it IS the index to search
	// (elasticsearch_saas_metrics.go: `index, _ = req.Request["metric_name"]`). The
	// order below therefore matters: letting a caller-supplied `metric` win on ES
	// replaces the index with a metric name and the query dies as
	// `index_not_found_exception: no such index [aws.rds.cpu.total.pct]`. Reproduced
	// on dev account 25f42d26 on 2026-08-26. ListMetricsLabelsTool already resolves
	// this the same way; this tool was the outlier.
	esIndex := ""
	if strings.EqualFold(provider, "ES") {
		esIndex = getESMetricIndexPattern(nbRequestContext, m.DefaultIndex)
	}
	providerParams := labelValuesProviderParams(provider, metric, filter, esIndex)
	// A provider that cannot apply matchers is not sent them; the values come back
	// unscoped and say so, in the same call, rather than as an error the agent
	// has to read and retry around.
	unscoped := len(labelMatchers) > 0 && !m.labelValuesScopable()
	buildRequest := func(withMatchers bool) map[string]any {
		params := maps.Clone(providerParams)
		if withMatchers {
			params["label_matchers"] = labelMatchers
		}
		extraRequest := map[string]any{}
		if len(params) > 0 {
			extraRequest["request"] = params
		}
		if !startTime.IsZero() {
			extraRequest["start_time"] = startTime.UnixMilli()
		}
		if !endTime.IsZero() {
			extraRequest["end_time"] = endTime.UnixMilli()
		}
		return extraRequest
	}

	valuesResponse, err := listMetricsLabelValues(
		*nbRequestContext.Ctx, nbRequestContext.AccountId, provider, label, buildRequest(len(labelMatchers) > 0 && !unscoped),
	)
	if err != nil && len(labelMatchers) > 0 && !unscoped && strings.Contains(err.Error(), labelMatchersRefused) {
		// The provider resolved for this account differs from the one the tool was
		// built for (a cross-account target, a changed integration): same fallback.
		unscoped = true
		valuesResponse, err = listMetricsLabelValues(
			*nbRequestContext.Ctx, nbRequestContext.AccountId, provider, label, buildRequest(false),
		)
	}
	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("metrics: unable to fetch label values", "error", err.Error(), "label", label)
		return core.NBToolResponse{
			Data:   err.Error(),
			Status: core.NBToolResponseStatusError,
		}, err
	}

	values, allValues, matched, truncated := filterAndCapLabelValues(valuesResponse.Values, filter)

	// The label itself resolved to nothing. That is a failed lookup — the label does
	// not exist here, or the argument was malformed — not an answer about the
	// environment. Returning Success made those indistinguishable from "this label
	// exists and is empty": on 2026-08-26 a mangled label and a genuinely absent one
	// both came back `200 []`, so the agent went hunting for a different label name
	// instead of correcting its own call.
	if len(valuesResponse.Values) == 0 {
		return core.NBToolResponse{
			Data: fmt.Sprintf("Error: label %q returned no values — it does not exist in this environment. "+
				"Call %s to list the labels that do exist before retrying. "+
				"Check also that %q is a single field name and not a query string.",
				label, ToolMetricsLabelsList, label),
			Status:     core.NBToolResponseStatusError,
			IsBadInput: true,
		}, nil
	}

	// The label exists; the filter excluded everything. That IS an answer about the
	// environment, so it stays a success — the caller learns the resource is not
	// named that way.
	if matched == 0 {
		return core.NBToolResponse{
			Data: fmt.Sprintf("Label %q exists with %d value(s), but none contains %q. "+
				"Retry without the filter to see the naming scheme.",
				label, len(valuesResponse.Values), filter),
			Status: core.NBToolResponseStatusSuccess,
		}, nil
	}

	payload := map[string]any{"label": label, "values": values, "matched": matched, "truncated": truncated}
	var notes []string
	if unscoped {
		payload["scoped"] = false
		notes = append(notes, fmt.Sprintf("This metrics provider (%s) cannot filter by 'match', so these are the label's values everywhere, not only where %s.", provider, strings.Join(matchArgs, ", ")))
	}
	var refs []core.NBToolResponseReference
	if truncated {
		note := fmt.Sprintf("Showing %d of %d values. Pass a 'filter' substring to narrow the results.", len(values), matched)
		fileRef, savedRefs, err := saveLabelValuesToWorkspace(convCtx, allValues)
		if err != nil {
			nbRequestContext.Ctx.GetLogger().Warn("metrics: failed to save label values to workspace", "error", err.Error())
		} else {
			refs = savedRefs
			note = fmt.Sprintf("Showing %d of %d values. All %d are saved to file_ref %q, one per line. If you need them all and have shell_execute, read that file; otherwise pass a 'filter' substring to narrow the results.", len(values), matched, matched, fileRef)
		}
		notes = append(notes, note)
	}
	if len(notes) > 0 {
		payload["note"] = strings.Join(notes, " ")
	}

	dataResponse, err := common.MarshalJson(payload)
	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("metrics: unable to marshal label values", "error", err.Error())
		return core.NBToolResponse{
			Data:   "",
			Status: core.NBToolResponseStatusError,
		}, err
	}

	response := core.NBToolResponse{
		Data:       string(dataResponse),
		Type:       core.NBToolResponseTypeJson,
		Status:     core.NBToolResponseStatusSuccess,
		References: refs,
	}
	// The cache is per account and a saved file is per conversation, so a response
	// naming a file is not one another conversation can reuse.
	if len(refs) == 0 {
		metricsLabelValuesCache.Store(cacheKey, metricsListCacheEntry{response: response, expiry: time.Now().Add(metricsListCacheTTL())})
	}
	return response, nil
}

// SearchMetricsTool provides semantic/natural language search over customer metrics via RAG.
// Unlike MetricsListTool (keyword substring match), this uses vector similarity search
// against the account-specific prometheus collection in Qdrant, returning the most
// semantically relevant metrics with example PromQL queries.
type SearchMetricsTool struct {
	core.ReadOnlyTool
	Provider string
}

func (s SearchMetricsTool) Name() string {
	return ToolSearchMetrics
}

func (s SearchMetricsTool) GetType() core.NBToolType {
	return core.NBToolTypeTool
}

func (s SearchMetricsTool) Description() string {
	return `Searches for available metrics using semantic/natural language search.
		Usage:
		* Input: (required) natural language description of the metric you're looking for (e.g. 'redis memory usage', 'kafka consumer lag', 'HTTP error rate').
		* Output: Top matching metrics with example PromQL queries.

		Purpose: Use this tool to discover custom/unknown metrics by describing what you need in natural language.
		`
}

func (s SearchMetricsTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"command": {
				Type:        core.ToolSchemaTypeString,
				Description: "natural language description of the metric (e.g. 'redis memory usage', 'kafka consumer lag', 'HTTP error rate')",
			},
		},
		Required: []string{"command"},
	}
}

func (s SearchMetricsTool) Call(nbRequestContext core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	nbRequestContext = nbRequestContext.ForTarget()
	nbRequestContext.Ctx.GetLogger().Info("search_metrics: executing semantic metric search", "query", input.Command)
	query := strings.TrimSpace(input.Command)
	query = strings.ReplaceAll(query, "\\", "")
	query = strings.ReplaceAll(query, "`", "")

	if query == "" {
		return core.NBToolResponse{
			Data:   "Error: search query is required. Provide a natural language description of the metric (e.g., 'redis memory usage', 'kafka consumer lag').",
			Status: core.NBToolResponseStatusError,
		}, nil
	}

	results := knowledge.QueryRAG(
		nbRequestContext.UserId, nbRequestContext.AccountId, query,
		"prometheus", searchMetricsLimit,
		nbRequestContext.ConversationId, nbRequestContext.MessageId, nbRequestContext.ParentAgentId, true,
	)

	if len(results) == 0 {
		return core.NBToolResponse{
			Data:   "No matching metrics found for: " + query + ". Try different search terms or use metrics_list for keyword-based search.",
			Status: core.NBToolResponseStatusSuccess,
		}, nil
	}

	var sb strings.Builder
	sb.WriteString(searchMetricsHeader(len(results)))
	for i, result := range results {
		var doc map[string]any
		if err := json.Unmarshal([]byte(result.Document), &doc); err != nil {
			continue
		}

		metricName := ""
		if metadata, ok := doc["metadata"].(map[string]any); ok {
			if m, ok := metadata["metric"].(string); ok {
				metricName = m
			}
		}
		if metricName == "" {
			if q, ok := doc["question"].(string); ok {
				metricName = q
			}
		}

		question, _ := doc["question"].(string)
		answer, _ := doc["answer"].(string)

		fmt.Fprintf(&sb, "%d. Metric: %s (similarity: %.2f)\n", i+1, metricName, result.SimilarityScore)
		if question != "" {
			fmt.Fprintf(&sb, "   Q: %s\n", question)
		}
		if answer != "" {
			fmt.Fprintf(&sb, "   PromQL: %s\n", answer)
		}
		sb.WriteString("\n")
	}
	sb.WriteString("Use the metric name and example PromQL above to construct your answer directly.")

	return core.NBToolResponse{
		Data:   sb.String(),
		Status: core.NBToolResponseStatusSuccess,
	}, nil
}

// searchMetricsLimit is how many semantic matches search_metrics returns.
const searchMetricsLimit = 5

// searchMetricsHeader opens the search_metrics result. Semantic search returns
// only the closest matches and no total, so a full page says more may exist and
// points to the keyword tool, which can list every matching name.
func searchMetricsHeader(found int) string {
	if found < searchMetricsLimit {
		return fmt.Sprintf("Found %d matching metrics:\n\n", found)
	}
	return fmt.Sprintf("Note: showing the top %d matching metrics; more may exist. Refine the description, or use metrics_list with a keyword to list every matching metric name.\n\n", searchMetricsLimit)
}

func getESMetricIndexPattern(nbRequestContext core.NbToolContext, defaultIndex string) string {
	if defaultIndex != "" {
		return defaultIndex
	}
	if nbRequestContext.Ctx != nil {
		if obsProvider, err := services_server.GetObservabilityProvider(*nbRequestContext.Ctx, nbRequestContext.AccountId, "metrics", ""); err == nil && obsProvider.DefaultIndex != "" {
			return obsProvider.DefaultIndex
		}
	}
	return ""
}

// metricsDiscoveryUsesConfiguredProvider selects integration-backed discovery.
// Agent-backed defaults (including cloud CLI fallbacks) discover Prometheus
// metrics. EE execution independently uses QueryMetrics for every provider.
func metricsDiscoveryUsesConfiguredProvider(provider services_server.ObservabilityProvider) bool {
	if strings.EqualFold(strings.TrimSpace(provider.IntegrationSource), "agent") {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(provider.Provider)) {
	case "", "prometheus":
		return false
	}
	return true
}

// MetricsDiscoveryProvider resolves which provider the metric-discovery tools
// (metrics_list, the label tools, metrics_series_match) should enumerate for an
// account.
//
// PrometheusAgent is the fallback for every backend without a dedicated agent, so
// the literal "prometheus" its tools were built with is a default, not a fact. On a
// CubeAPM or OpenObserve account it made those tools ask the api-server to
// enumerate PROMETHEUS metrics — a provider that account has not configured — so
// discovery came back empty and the agent fell back to guessing metric names from
// its Kubernetes priors (container_http_requests_total, istio_requests_total),
// which match nothing and read as "this service reports no metrics".
//
// Returns "prometheus" unchanged for the agent-backed default, the cloud-CLI
// fallbacks and a user-configured Prometheus. This helper only selects discovery;
// EE execution already resolves the provider through the services-server.
func MetricsDiscoveryProvider(accountId string) string {
	provider, err := GetMetricsProvider(accountId)
	if err != nil {
		slog.Warn("metrics: could not resolve provider for discovery, defaulting to prometheus",
			"accountId", accountId, "error", err)
		return "prometheus"
	}
	return MetricsDiscoveryProviderFor(provider)
}

// MetricsDiscoveryProviderFor is the decision MetricsDiscoveryProvider makes once
// the account's provider is known, split out so it can be exercised for backends
// no test environment has to be wired up to.
func MetricsDiscoveryProviderFor(provider services_server.ObservabilityProvider) string {
	if metricsDiscoveryUsesConfiguredProvider(provider) {
		return strings.TrimSpace(provider.Provider)
	}
	return "prometheus"
}

// promInlineBytes bounds the inline series JSON; past it the full result is saved to
// the workspace and only per-series stats go inline, as for the count limits.
const promInlineBytes = 24 * 1024

// statsOnlySeriesWithin is statsOnlySeries that also stops at promInlineBytes, so a
// result with many wide series still fits; the rest stay in the saved file.
func statsOnlySeriesWithin(apiData []any, shown, used int) ([]any, int, int) {
	ranked, _ := statsOnlySeries(apiData, 0)
	kept := make([]any, 0, len(ranked))
	for _, s := range ranked {
		if shown >= maxInlineSeries {
			break
		}
		b, err := common.MarshalJson(s)
		if err != nil {
			// One bad series must not fail the whole query's marshal below.
			continue
		}
		if used+len(b)+1 > promInlineBytes {
			break
		}
		used += len(b) + 1
		kept = append(kept, s)
		shown++
	}
	return kept, shown, used
}

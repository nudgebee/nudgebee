package tools

import (
	"encoding/json"
	"fmt"
	"math"
	"nudgebee/llm/common"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools/core"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const ToolESMetricsQuery = "es_metrics_query"

func init() {
	core.RegisterNBToolFactory(ToolESMetricsQuery, func(accountId string) (core.NBTool, error) {
		return ESMetricsQueryTool{}, nil
	})
}

type ESMetricsQueryTool struct {
	// Only reads: every call is a query, so it is classified as a read.
	core.ReadOnlyTool
}

func (m ESMetricsQueryTool) Name() string {
	return ToolESMetricsQuery
}

func (m ESMetricsQueryTool) GetType() core.NBToolType {
	return core.NBToolTypeTool
}

func (m ESMetricsQueryTool) Description() string {
	return `Executes an Elasticsearch/Opensearch DSL query against metric indices via the metrics API.

	Usage:
	* Input: Provide a JSON object with:
	  - "index": (required) the Elasticsearch index pattern to query (e.g. "metrics-*", "metricbeat-*")
	  - "query": (required) the Elasticsearch DSL query body as a JSON object with "query" filters.
	* Output: Returns metric time-series results (timestamps and values) built from matching document hits or aggregation buckets.

	Discovery (no "query" needed):
	  - {"index": "<pattern>", "discover": "datasets"} lists the datasets in the index, one line each with example fields.
	  - {"index": "<pattern>", "discover": "sample", "dataset": "<name>"} returns the newest few documents of one dataset, flattened to path: value.

	Important Notes:
	* Always include a range filter on @timestamp in your query (default: now-6h).
	* For an average, sum, count or top-N across many documents or series (e.g. overall average latency, the pod with the most memory, failed invoices per team), use an aggregation with "size:0": metric aggs ("avg", "sum", "max", "value_count") optionally inside "terms" (with "order" and "size" for top-N) or "date_histogram". For "aggregate_metric_double" fields (APM "transaction.duration.summary"), the average is a "sum" aggregation divided by a "value_count" aggregation, both on that field (Elasticsearch applies them to its stored sum and value_count sub-fields; this is not a document count). Otherwise use filter queries to get time series.
	* The query is executed via the metrics_query API which handles Elasticsearch communication.`
}

func (m ESMetricsQueryTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"index": {
				Type:        core.ToolSchemaTypeString,
				Description: "The Elasticsearch index pattern to query (e.g. 'metrics-*', 'metricbeat-*').",
			},
			"query": {
				Type:        core.ToolSchemaTypeObject,
				Description: "The Elasticsearch DSL query body (JSON object with query, aggs, size, etc.). Required unless `discover` is set.",
			},
			"discover": {
				Type:        core.ToolSchemaTypeString,
				Description: "Look at the data instead of querying it: \"datasets\" lists the index's datasets; \"sample\" returns recent documents of `dataset`.",
			},
			"dataset": {
				Type:        core.ToolSchemaTypeString,
				Description: "Dataset to sample when `discover` is \"sample\" (a name from the datasets listing).",
			},
		},
		Required: []string{"index"},
	}
}

// parseESMetricsQueryInput resolves time macros in the raw tool input, then reads
// the index pattern and DSL body out of it. It returns the caller-facing message
// alongside the error so Call stays a thin wrapper, and — the reason it is a
// separate function at all — so the macro substitution is testable without a
// network round trip.
//
// `[[Time:...]]` is how a relative window is written everywhere else in this
// codebase (common/time_macros.go), and this tool's own description tells the model
// to "always include a range filter on @timestamp", so the model reaches for the
// macro here too. Nothing used to substitute it: the literal `[[Time:-24h]]` went
// into the ES range filter, matched nothing, and still came back HTTP 200 — an
// empty result the caller reads as "this environment has no data" rather than as a
// malformed query. Reproduced against a live index that returned 10,000 documents
// for the same query without the macro and 0 with it.
//
// Substituting before the unmarshal, rather than on the marshalled body, also fixes
// extractTimestampFromDSL: it reads the DSL's lower bound to size the api-server
// window, and an unparseable macro sent it to a blanket 7 days.
func parseESMetricsQueryInput(command string) (indexPattern string, queryObj any, userMsg string, err error) {
	var inputObj map[string]any
	if err := common.UnmarshalJson([]byte(common.SubstituteDateMacros(command)), &inputObj); err != nil {
		return "", nil, "Invalid input format. Provide a JSON object with 'index' and 'query' fields.",
			fmt.Errorf("es_metrics_query: invalid input JSON: %w", err)
	}

	// Absent, wrong-typed and blank are reported separately. The message goes back
	// to the model as its only signal, and this ticket is a case study in what a
	// misleading one costs: told "missing index" when it had in fact sent a
	// non-string index, the model re-sends the same shape instead of correcting it.
	rawIndex, ok := inputObj["index"]
	if !ok {
		return "", nil, "Missing required 'index' field. Provide an Elasticsearch index pattern (e.g. 'metrics-*').",
			fmt.Errorf("es_metrics_query: missing index field")
	}
	indexPattern, ok = rawIndex.(string)
	if !ok {
		return "", nil, fmt.Sprintf("Field 'index' must be a string index pattern (e.g. 'metrics-*'), got %T.", rawIndex),
			fmt.Errorf("es_metrics_query: index field is %T, want string", rawIndex)
	}
	if strings.TrimSpace(indexPattern) == "" {
		return "", nil, "Field 'index' is empty. Provide an Elasticsearch index pattern (e.g. 'metrics-*').",
			fmt.Errorf("es_metrics_query: empty index field")
	}

	queryObj, ok = inputObj["query"]
	if !ok {
		return "", nil, "Missing required 'query' field. Provide the Elasticsearch DSL query body.",
			fmt.Errorf("es_metrics_query: missing query field")
	}
	if err := validateESMetricsQueryShape(queryObj); err != nil {
		return "", nil,
			fmt.Sprintf("Invalid Elasticsearch DSL: %s. Build a new query using a real query clause, for example {\"query\":{\"bool\":{\"filter\":[{\"exists\":{\"field\":\"metric.value\"}}]}}}.", err),
			fmt.Errorf("es_metrics_query: invalid DSL: %w", err)
	}

	// Ensure queryObj is wrapped in {"query": ...} so api-server receives a valid ES _search body.
	if qMap, isMap := queryObj.(map[string]any); isMap && qMap != nil {
		if _, hasQuery := qMap["query"]; !hasQuery {
			queryObj = map[string]any{"query": qMap}
		}
	}

	return indexPattern, queryObj, "", nil
}

// esDiscoverRequest is a discovery call: look at the data instead of querying it.
type esDiscoverRequest struct {
	index, mode, dataset string
}

// parseESDiscoverInput reports whether the input asks for discovery, and validates it.
// A normal query (no `discover` key) returns ok=false and is parsed as before.
func parseESDiscoverInput(command string) (req esDiscoverRequest, ok bool, userMsg string, err error) {
	var in map[string]any
	if common.UnmarshalJson([]byte(command), &in) != nil {
		return req, false, "", nil
	}
	mode, _ := in["discover"].(string)
	if strings.TrimSpace(mode) == "" {
		return req, false, "", nil
	}
	req.mode = strings.ToLower(strings.TrimSpace(mode))
	req.index, _ = in["index"].(string)
	req.dataset, _ = in["dataset"].(string)
	req.index, req.dataset = strings.TrimSpace(req.index), strings.TrimSpace(req.dataset)
	switch {
	case req.index == "":
		return req, true, "Field 'index' is required for discovery.", fmt.Errorf("es_metrics_query: discovery without index")
	case req.mode != "datasets" && req.mode != "sample":
		return req, true, fmt.Sprintf("Field 'discover' must be \"datasets\" or \"sample\", got %q.", mode), fmt.Errorf("es_metrics_query: unknown discover mode %q", mode)
	case req.mode == "sample" && req.dataset == "":
		return req, true, "Field 'dataset' is required when 'discover' is \"sample\". Run discover \"datasets\" first to list them.", fmt.Errorf("es_metrics_query: sample without dataset")
	}
	return req, true, "", nil
}

func (m ESMetricsQueryTool) Call(nbRequestContext core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	nbRequestContext = nbRequestContext.ForTarget()
	nbRequestContext.Ctx.GetLogger().Info("es_metrics_query: executing metrics query", "input", input.Command)

	if disc, isDiscover, userMsg, err := parseESDiscoverInput(input.Command); isDiscover {
		if err != nil {
			return core.NBToolResponse{Data: userMsg, Status: core.NBToolResponseStatusError}, err
		}
		return m.discover(nbRequestContext, disc)
	}

	indexPattern, queryObj, userMsg, err := parseESMetricsQueryInput(input.Command)
	if err != nil {
		return core.NBToolResponse{
			Data:   userMsg,
			Status: core.NBToolResponseStatusError,
		}, err
	}

	// Serialize the query object to a JSON string for the queries map.
	queryBytes, err := common.MarshalJson(queryObj)
	if err != nil {
		return core.NBToolResponse{
			Data:   "Failed to serialize query object.",
			Status: core.NBToolResponseStatusError,
		}, fmt.Errorf("es_metrics_query: failed to marshal query: %w", err)
	}

	// Determine API-level time range. The api-server uses StartTime/EndTime to select
	// date-partitioned indices, so this must be at least as wide as the DSL's @timestamp filter.
	// Parse the DSL query's @timestamp range; fall back to 7 days if not found.
	endTime := time.Now()
	startTime := endTime.Add(-7 * 24 * time.Hour)
	if dslStart := extractTimestampFromDSL(queryObj); !dslStart.IsZero() {
		startTime = dslStart
	}
	t1, t2, err := ExtractStartEndtimeFromLabels(nbRequestContext, input.Arguments)
	if err == nil {
		startTime = t1
		endTime = t2
	}
	requestedStart, requestedEnd := startTime, endTime
	startTime, endTime = ExpandNarrowTimeWindow(nbRequestContext.Ctx.GetLogger(), startTime, endTime)

	queryKey := uuid.New().String()
	req := buildESMetricsQueryRequest(nbRequestContext.AccountId, indexPattern, queryKey, string(queryBytes), startTime, endTime)

	response, err := services_server.QueryMetrics(*nbRequestContext.Ctx, req)
	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("es_metrics_query: API call failed", "error", err.Error())
		return core.NBToolResponse{
			Data:   fmt.Sprintf("Metrics query failed: %s", err.Error()),
			Status: core.NBToolResponseStatusError,
		}, err
	}

	// Detect per-query failures BEFORE summarizing: they arrive in results[].Error,
	// NOT in the HTTP status, so the API call above returned nil error even when
	// Elasticsearch refused the query (bad index, closed index, permissions,
	// malformed query). Without this check the tool reports success on a
	// genuinely failed query and the LLM misreads the shaped-empty payload as
	// "no data" — one POC trace had 31 consecutive failures all marked success,
	// and the final report told the customer to check their ingestion pipeline.
	// Fail loudly with error-only content: no empty payload is returned so there
	// is nothing to misread, and every layer above the tool (planner, retry,
	// notebook, critique) sees the failure. Doing this before summarize also
	// skips the per-series stats + sub-sampling work we'd only discard. See #36236.
	if errText := collectESMetricsErrors(response); errText != "" {
		nbRequestContext.Ctx.GetLogger().Warn("es_metrics_query: per-query failure(s) detected",
			"error", errText, "queries", len(response.Results))
		return core.NBToolResponse{
			Data:   fmt.Sprintf("Metrics query failed: %s", errText),
			Status: core.NBToolResponseStatusError,
		}, nil
	}

	summarized, refs, metadata := inlineESResponse(nbRequestContext, response, "es_metrics_query", "Elasticsearch")
	refs = append(refs, core.MetricsQueryStepReference(string(queryBytes)))
	if note := WidenedWindowNote(requestedStart, requestedEnd, startTime, endTime); note != "" {
		summarized["window_note"] = note
	}

	data, err := common.MarshalJson(summarized)
	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("es_metrics_query: unable to serialize response", "error", err.Error())
		return core.NBToolResponse{
			Data:   "",
			Status: core.NBToolResponseStatusError,
		}, fmt.Errorf("es_metrics_query: failed to marshal response: %w", err)
	}

	return core.NBToolResponse{
		Data:       string(data),
		Type:       core.NBToolResponseTypeJson,
		Status:     core.NBToolResponseStatusSuccess,
		References: refs,
		Metadata:   metadata,
	}, nil
}

// esSeriesMaxAbs ranks a series by |max| of its values; empty series sort last.
func esSeriesMaxAbs(s core.ObservabilityMetricsQuerySeries) float64 {
	if len(s.Values) == 0 {
		return math.Inf(-1)
	}
	m := math.Inf(-1)
	for _, v := range s.Values {
		if a := math.Abs(v); !math.IsNaN(a) && a > m {
			m = a
		}
	}
	return m
}

// maxESInlineBytes bounds the serialized result the model reads. Series and point
// counts alone do not: Elasticsearch series carry many labels (ids, IPs, hostnames), so
// 150 stats rows came to ~90 KB and were cut in the middle at the 64 KB observation
// limit, in a third of the agent's calls, at ~16k tokens each.
const maxESInlineBytes = 24 * 1024

// inlineESResponse is what a metrics tool built on this summarizer returns: the whole
// result when it fits, otherwise the complete data saved to the workspace and stats
// rows, most significant first, for as many series as fit in maxESInlineBytes.
//
// It also returns a chart of each result (#40909) for the response metadata.
func inlineESResponse(nbRequestContext core.NbToolContext, response core.ObservabilityMetricsQueryResponse, tool, source string) (map[string]any, []core.NBToolResponseReference, *core.NBToolResponseMetadata) {
	chartNotes, charts := esChartNotes(nbRequestContext, response, tool)
	if !esOversized(response) {
		if s := summarizeESMetricsResponse(response, false); esJSONSize(s) <= maxESInlineBytes {
			addChartNotes(s, chartNotes)
			return s, nil, core.MetricChartMetadata(charts)
		}
	}
	refs := saveESResponseWithNote(nbRequestContext, &response, tool, source)
	s := summarizeESMetricsResponse(response, true)
	addChartNotes(s, chartNotes)
	return s, refs, core.MetricChartMetadata(charts)
}

// esChartNotes builds a chart of each result's full series (#40909) and returns the
// notes that tell the model its chart_ref, with the charts. A chart that cannot be
// built is skipped.
func esChartNotes(nbRequestContext core.NbToolContext, response core.ObservabilityMetricsQueryResponse, tool string) ([]string, map[string]json.RawMessage) {
	var notes []string
	charts := map[string]json.RawMessage{}
	for _, r := range response.Results {
		series := make([]core.MetricChartSeries, 0, len(r.Payload))
		for _, p := range r.Payload {
			series = append(series, core.MetricChartSeries{Labels: p.Metric, Timestamps: p.Timestamps, Values: p.Values})
		}
		title := r.QueryKey
		if title == "" {
			title = tool
		}
		chart, ok := core.BuildMetricChart(title, series)
		if !ok {
			continue
		}
		ref, err := core.AddMetricChart(charts, chart)
		if err != nil {
			nbRequestContext.Ctx.GetLogger().Warn(tool+": unable to build chart", "error", err.Error())
			continue
		}
		notes = append(notes, core.MetricChartNote(ref, chart.Title)+core.MetricChartCoverageNote(chart))
	}
	return notes, charts
}

func addChartNotes(summary map[string]any, notes []string) {
	if len(notes) > 0 {
		summary["chart_note"] = strings.Join(notes, "\n")
	}
}

func esJSONSize(v any) int {
	b, err := common.MarshalJson(v)
	if err != nil {
		return math.MaxInt
	}
	return len(b)
}

// saveESResponseWithNote saves the complete response to the workspace and adds a note
// saying so to every result with series.
func saveESResponseWithNote(nbRequestContext core.NbToolContext, response *core.ObservabilityMetricsQueryResponse, tool, source string) []core.NBToolResponseReference {
	series, points := esResponseSize(*response)
	fileRef, refs, saveErr := saveESSeriesToWorkspace(nbRequestContext, *response, source)
	if saveErr != nil {
		nbRequestContext.Ctx.GetLogger().Warn(tool+": failed to save results to workspace", "error", saveErr.Error())
	}
	note := esSeriesFileNote(fileRef, saveErr != nil, series, points)
	for i := range response.Results {
		if len(response.Results[i].Payload) == 0 {
			continue
		}
		if response.Results[i].Note != "" {
			response.Results[i].Note += " "
		}
		response.Results[i].Note += note
	}
	return refs
}

// saveESSeriesToWorkspace writes every series (labels, timestamps, values) as JSON to
// the conversation workspace, so shell_execute/jq can read what is not inline.
func saveESSeriesToWorkspace(nbRequestContext core.NbToolContext, resp core.ObservabilityMetricsQueryResponse, source string) (string, []core.NBToolResponseReference, error) {
	byQuery := map[string][]core.ObservabilityMetricsQuerySeries{}
	for _, r := range resp.Results {
		byQuery[r.Query] = append(byQuery[r.Query], r.Payload...)
	}
	body, err := common.MarshalJson(byQuery)
	if err != nil {
		return "", nil, err
	}
	filename := fmt.Sprintf("metrics_es_%d.json", time.Now().UnixNano())
	if err := wm.SaveFile(nbRequestContext.Ctx, nbRequestContext.AccountId, nbRequestContext.ConversationId, filename, string(body)); err != nil {
		return "", nil, err
	}
	return filename, []core.NBToolResponseReference{{Text: filename, Url: filename, Type: "file", Description: "Full " + source + " metrics query results"}}, nil
}

// esSeriesFileNote tells the planner the result was too large to inline, what is
// inline, and where the complete data is.
func esSeriesFileNote(fileRef string, saveFailed bool, series, points int) string {
	inline := fmt.Sprintf("This result has %d series and %d points, too much to show in full: inline results carry only per-series stats (min/max/avg/last), largest max first, for as many series as fit.", series, points)
	if saveFailed {
		return inline + " The full data could not be saved to the workspace; narrow the filter to see the rest."
	}
	return fmt.Sprintf("%s The complete results (every series, with timestamps and values) are saved to file_ref %q as JSON {query: [{metric, timestamps, values}]}. If you have shell_execute, use jq/python on that file for per-point detail or for series not shown instead of re-running the query; if you do not, narrow the filter.", inline, fileRef)
}

// validateESMetricsQueryShape catches malformed model output that is valid JSON but
// cannot be an ES query. Keep this narrow: Elasticsearch remains the authority for
// the full DSL, including provider-specific clauses.
func validateESMetricsQueryShape(input any) error {
	body, ok := input.(map[string]any)
	if !ok || body == nil {
		return fmt.Errorf("query must be a JSON object")
	}
	clause := body
	if q, hasQuery := body["query"]; hasQuery {
		var valid bool
		clause, valid = q.(map[string]any)
		if !valid || clause == nil {
			return fmt.Errorf("query clause must be a JSON object")
		}
	}
	for key := range clause {
		if strings.HasPrefix(key, "bool_") || strings.HasPrefix(key, "query_bool_") {
			return fmt.Errorf("%s is not an Elasticsearch query clause; use bool with nested filter clauses", key)
		}
	}
	if _, bad := clause["filter"]; bad {
		return fmt.Errorf("filter must be inside a bool query")
	}
	return validateESMetricsBoolClause(clause)
}

func validateESMetricsBoolClause(clause map[string]any) error {
	rawBool, hasBool := clause["bool"]
	if !hasBool {
		return nil
	}
	boolClause, ok := rawBool.(map[string]any)
	if !ok || boolClause == nil {
		return fmt.Errorf("bool query must be a JSON object")
	}
	for _, name := range []string{"filter", "must", "must_not", "should"} {
		raw, exists := boolClause[name]
		if !exists {
			continue
		}
		children := []any{raw}
		if list, ok := raw.([]any); ok {
			children = list
		}
		for _, child := range children {
			query, ok := child.(map[string]any)
			if !ok || query == nil {
				return fmt.Errorf("bool.%s must contain query objects", name)
			}
			if err := validateESMetricsQueryShape(query); err != nil {
				return err
			}
		}
	}
	return nil
}

// collectESMetricsErrors returns a joined error text if any result in the batch
// carries a non-nil Error, empty string otherwise. Today es_metrics_query sends
// a single-entry batch (Queries map has one key), so any error means the whole
// call failed; the helper is written batch-safe for the day multi-query batches
// are added, and prefixes each error with its query key so an operator can tell
// which sub-query failed.
func collectESMetricsErrors(resp core.ObservabilityMetricsQueryResponse) string {
	var errs []string
	for _, r := range resp.Results {
		if r.Error != nil && *r.Error != "" {
			if r.QueryKey != "" {
				errs = append(errs, fmt.Sprintf("[%s] %s", r.QueryKey, *r.Error))
			} else {
				errs = append(errs, *r.Error)
			}
		}
	}
	return strings.Join(errs, "; ")
}

// Size limits are shared with prometheus_execute (maxInlineSeries, maxInlinePoints):
// past either, only per-series stats go inline for the most significant series and
// the complete result is saved to a workspace file. ES used to keep 10 series and the
// planner showed 5 of them: on dev, a namespace with 43 pods was reported as having
// 10, and "which pod uses the most memory" was answered from a partial list (#39201).

// esResponseSize counts series and raw points across a response.
func esResponseSize(resp core.ObservabilityMetricsQueryResponse) (series, points int) {
	for _, r := range resp.Results {
		series += len(r.Payload)
		for _, s := range r.Payload {
			points += len(s.Values)
		}
	}
	return series, points
}

// esOversized reports whether a response is too large to put inline.
func esOversized(resp core.ObservabilityMetricsQueryResponse) bool {
	series, points := esResponseSize(resp)
	return series > maxInlineSeries || points > maxInlinePoints
}

// maxESMetricsDataPoints caps values/timestamps per series. When exceeded, values
// are sub-sampled and stats are appended for accuracy.
const maxESMetricsDataPoints = 50

// summarizeESMetricsResponse computes per-series stats (min/max/avg), caps the number
// of series, and sub-samples large value arrays. This happens at the tool level so the
// LLM always receives a manageable response regardless of query breadth.
//
// statsOnly drops values and keeps rows, most significant first, until maxInlineSeries
// rows or maxESInlineBytes are reached. Labels every series of a result shares are
// listed once in common_labels instead of on each row.
func summarizeESMetricsResponse(resp core.ObservabilityMetricsQueryResponse, statsOnly bool) map[string]any {
	type seriesSummary struct {
		Metric     map[string]string `json:"metric"`
		Timestamps []int64           `json:"timestamps,omitempty"`
		Values     []float64         `json:"values,omitempty"`
		Stats      map[string]any    `json:"stats,omitempty"`
		NumPoints  int               `json:"num_points"`
	}

	type resultSummary struct {
		QueryKey    string          `json:"query_key"`
		Query       string          `json:"query"`
		Payload     []seriesSummary `json:"payload"`
		TotalSeries int             `json:"total_series"`
		// DocsMatched separates "the query matched nothing" from "the query matched
		// documents but the projection excluded the numeric paths series are built
		// from". Both used to surface as total_series: 0, so the agent discarded
		// correct queries and reformulated — 30 of 35 queries in one customer
		// conversation came back with zero series and no way to tell which case it was.
		DocsMatched *int64 `json:"docs_matched,omitempty"`
		Note        string `json:"note,omitempty"`
		// Sample is real documents from the index when the query matched nothing:
		// the field paths and value shapes the agent needs to correct its filter.
		Sample       string            `json:"sample,omitempty"`
		Error        *string           `json:"error,omitempty"`
		CappedNotice string            `json:"capped_notice,omitempty"`
		CommonLabels map[string]string `json:"common_labels,omitempty"`
	}

	out := map[string]any{}
	results := make([]resultSummary, 0, len(resp.Results))
	shown := 0 // inline series across the whole call, as prometheus_execute counts them
	used := 0  // serialized bytes so far, against maxESInlineBytes

	for _, r := range resp.Results {
		rs := resultSummary{
			QueryKey:    r.QueryKey,
			Query:       r.Query,
			TotalSeries: len(r.Payload),
			DocsMatched: r.DocsMatched,
			Note:        r.Note,
			Sample:      r.Sample,
			Error:       r.Error,
		}

		series := r.Payload
		common := esCommonLabels(series)
		rs.CommonLabels = common
		if statsOnly {
			// Most significant first (largest |max|), so the inline subset is the one
			// that matters and a "top N" reads straight off the list; stable, so a
			// retried call sees the same order.
			series = append([]core.ObservabilityMetricsQuerySeries(nil), series...)
			sort.SliceStable(series, func(i, j int) bool { return esSeriesMaxAbs(series[i]) > esSeriesMaxAbs(series[j]) })
			if room := maxInlineSeries - shown; len(series) > room {
				if room < 0 {
					room = 0
				}
				rs.CappedNotice = fmt.Sprintf("Showing stats for %d of %d series (largest max first); the note says where the rest are.", room, len(series))
				series = series[:room]
			}
			shown += len(series)
		}

		used += esJSONSize(rs)
		payload := make([]seriesSummary, 0, len(series))
		for _, s := range series {
			ss := seriesSummary{
				Metric:    esWithoutLabels(s.Metric, common),
				NumPoints: len(s.Values),
			}

			// Compute stats from values.
			if len(s.Values) > 0 {
				minVal, maxVal, sum := s.Values[0], s.Values[0], 0.0
				for _, v := range s.Values {
					if v < minVal {
						minVal = v
					}
					if v > maxVal {
						maxVal = v
					}
					sum += v
				}
				ss.Stats = map[string]any{
					"min":  minVal,
					"max":  maxVal,
					"avg":  sum / float64(len(s.Values)),
					"last": esLatestValue(s.Timestamps, s.Values),
				}
			}

			// Too large to inline: stats only (the raw values are in the saved file),
			// as many rows as fit.
			if statsOnly {
				if size := esJSONSize(ss) + 1; used+size > maxESInlineBytes {
					rs.CappedNotice = fmt.Sprintf("Showing stats for %d of %d series (largest max first); the note says where the rest are.", len(payload), len(r.Payload))
					shown -= len(series) - len(payload)
					break
				} else {
					used += size
				}
				payload = append(payload, ss)
				continue
			}

			// Sub-sample if too many data points.
			if len(s.Values) <= maxESMetricsDataPoints {
				ss.Values = s.Values
				ss.Timestamps = s.Timestamps
			} else {
				step := max(len(s.Values)/maxESMetricsDataPoints, 1)
				sampledValues := make([]float64, 0, maxESMetricsDataPoints+1)
				sampledTimestamps := make([]int64, 0, maxESMetricsDataPoints+1)
				for i := 0; i < len(s.Values); i += step {
					sampledValues = append(sampledValues, s.Values[i])
					if i < len(s.Timestamps) {
						sampledTimestamps = append(sampledTimestamps, s.Timestamps[i])
					}
				}
				// Ensure last point is included.
				if (len(s.Values)-1)%step != 0 {
					sampledValues = append(sampledValues, s.Values[len(s.Values)-1])
					if len(s.Timestamps) > 0 {
						sampledTimestamps = append(sampledTimestamps, s.Timestamps[len(s.Timestamps)-1])
					}
				}
				ss.Values = sampledValues
				ss.Timestamps = sampledTimestamps
			}

			payload = append(payload, ss)
		}
		rs.Payload = payload
		results = append(results, rs)
	}

	out["results"] = results
	return out
}

// esLatestValue is the value at the newest timestamp (values are not guaranteed to
// arrive in time order). Without timestamps it is the last value.
func esLatestValue(ts []int64, vals []float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	best := len(vals) - 1
	if len(ts) == len(vals) {
		for i := range ts {
			if ts[i] > ts[best] {
				best = i
			}
		}
	}
	return vals[best]
}

// extractTimestampFromDSL parses the DSL query object to find the @timestamp range filter's
// "gte" value (e.g. "now-6h", "now-7d", or an ISO timestamp). Returns the resolved time
// or zero time if not found. This ensures the API-level StartTime covers the DSL's time range.
func extractTimestampFromDSL(queryObj any) time.Time {
	q, ok := queryObj.(map[string]any)
	if !ok {
		return time.Time{}
	}

	// Traverse: query.bool.filter[] looking for range.@timestamp.gte
	queryInner, _ := q["query"].(map[string]any)
	if queryInner == nil {
		return time.Time{}
	}
	boolQuery, _ := queryInner["bool"].(map[string]any)
	if boolQuery == nil {
		return time.Time{}
	}
	filters, _ := boolQuery["filter"].([]any)
	if filters == nil {
		return time.Time{}
	}

	for _, f := range filters {
		fm, ok := f.(map[string]any)
		if !ok {
			continue
		}
		rangeObj, ok := fm["range"].(map[string]any)
		if !ok {
			continue
		}
		// Check both "time" and "@timestamp" — different ES schemas use different field names.
		tsObj, ok := rangeObj["time"].(map[string]any)
		if !ok {
			tsObj, ok = rangeObj["@timestamp"].(map[string]any)
		}
		if !ok {
			continue
		}
		gteVal, ok := tsObj["gte"].(string)
		if !ok || gteVal == "" {
			continue
		}
		return resolveESTimeExpression(gteVal)
	}
	return time.Time{}
}

// resolveESTimeExpression converts ES time expressions like "now-6h", "now-3d" to absolute time.
func resolveESTimeExpression(expr string) time.Time {
	now := time.Now()

	// Try ISO format first.
	if t, err := time.Parse(time.RFC3339, expr); err == nil {
		return t
	}

	// Parse "now-Xunit" format.
	if len(expr) < 5 || expr[:4] != "now-" {
		return time.Time{}
	}
	rest := expr[4:]
	if len(rest) < 2 {
		return time.Time{}
	}

	unit := rest[len(rest)-1]
	numStr := rest[:len(rest)-1]
	num, err := strconv.Atoi(numStr)
	if err != nil || num == 0 {
		return time.Time{}
	}

	switch unit {
	case 's':
		return now.Add(-time.Duration(num) * time.Second)
	case 'm':
		return now.Add(-time.Duration(num) * time.Minute)
	case 'h':
		return now.Add(-time.Duration(num) * time.Hour)
	case 'd':
		return now.Add(-time.Duration(num) * 24 * time.Hour)
	case 'w':
		return now.Add(-time.Duration(num) * 7 * 24 * time.Hour)
	default:
		return time.Time{}
	}
}

// buildESMetricsQueryRequest is the request the tool sends for one query.
func buildESMetricsQueryRequest(accountID, indexPattern, queryKey, query string, startTime, endTime time.Time) core.ObservabilityMetricsQueryRequest {
	return core.ObservabilityMetricsQueryRequest{
		AccountId:      accountID,
		MetricProvider: "ES",
		Queries: map[string]string{
			queryKey: query,
		},
		StartTime: startTime.UnixMilli(),
		EndTime:   endTime.UnixMilli(),
		Request: map[string]any{
			"query_type":  "dsl",
			"metric_name": indexPattern,
			// When the query matches nothing, return a few real documents so the
			// agent can see the index's actual field paths and value shapes. Only
			// this tool asks; pages and dashboards querying the same path do not.
			"zero_match_sample": true,
		},
	}
}

// discover asks the api-server to describe the data: the datasets in the index, or
// recent documents of one dataset. It goes through the same metrics call and the
// same response shape as a query, so the planner view renders it like a sample.
func (m ESMetricsQueryTool) discover(nbRequestContext core.NbToolContext, d esDiscoverRequest) (core.NBToolResponse, error) {
	end := time.Now()
	req := buildESMetricsQueryRequest(nbRequestContext.AccountId, d.index, "discover", "{}", end.Add(-24*time.Hour), end)
	req.Request["discover"] = d.mode
	if d.dataset != "" {
		req.Request["dataset"] = d.dataset
	}
	response, err := services_server.QueryMetrics(*nbRequestContext.Ctx, req)
	if err != nil {
		return core.NBToolResponse{Data: fmt.Sprintf("Discovery failed: %s", err.Error()), Status: core.NBToolResponseStatusError}, err
	}
	if errText := collectESMetricsErrors(response); errText != "" {
		return core.NBToolResponse{Data: fmt.Sprintf("Discovery failed: %s", errText), Status: core.NBToolResponseStatusError}, nil
	}
	data, err := common.MarshalJson(summarizeESMetricsResponse(response, false))
	if err != nil {
		return core.NBToolResponse{Status: core.NBToolResponseStatusError}, fmt.Errorf("es_metrics_query: failed to marshal discovery: %w", err)
	}
	return core.NBToolResponse{Data: string(data), Type: core.NBToolResponseTypeJson, Status: core.NBToolResponseStatusSuccess}, nil
}

// esCommonLabels returns the labels every series carries with the same value, so
// they can be listed once; nil for fewer than two series.
func esCommonLabels(series []core.ObservabilityMetricsQuerySeries) map[string]string {
	if len(series) < 2 {
		return nil
	}
	common := map[string]string{}
	for k, v := range series[0].Metric {
		common[k] = v
	}
	for _, s := range series[1:] {
		for k, v := range common {
			if s.Metric[k] != v {
				delete(common, k)
			}
		}
	}
	if len(common) == 0 {
		return nil
	}
	return common
}

func esWithoutLabels(metric, drop map[string]string) map[string]string {
	if len(drop) == 0 {
		return metric
	}
	out := make(map[string]string, len(metric))
	for k, v := range metric {
		if _, ok := drop[k]; !ok {
			out[k] = v
		}
	}
	return out
}

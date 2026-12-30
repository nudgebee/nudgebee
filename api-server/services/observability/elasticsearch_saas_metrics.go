package observability

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/query"
	"nudgebee/services/security"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ElasticSaasMetricSource implements MetricSource for user-managed OpenSearch/Elasticsearch.
type ElasticSaasMetricSource struct{}

func (e *ElasticSaasMetricSource) GetSupportedOperators() []string {
	return []string{"_eq", "_neq", "_contains", "_like", "_nlike", "_gt", "_lt", "_is_null"}
}

// GetQuery renders one query into the compact ES _search body FetchMetricsQuery
// would POST, so the UI shows the query that actually runs rather than the
// cross-provider builder shape. Two inputs:
//
//   - BUILDER item (single-entry QueryItems) — render the item's LabelMatchers,
//     without a time range: the executor always AND-merges the live window, so
//     an embedded one would be duplicated and go stale on a date-picker change.
//   - Otherwise — the first (and only) entry of req.Queries. Byte-identical to the
//     Query field FetchMetricsQuery stores on each QueryResult; pinned by the parity tests.
func (e *ElasticSaasMetricSource) GetQuery(_ *security.RequestContext, req FetchMetricsRequest) (string, error) {
	if len(req.QueryItems) == 1 {
		for _, item := range req.QueryItems {
			body, err := e.buildESMetricsItemBody(item)
			if err != nil {
				return "", err
			}
			out, err := json.Marshal(body)
			if err != nil {
				return "", err
			}
			return string(out), nil
		}
	}

	queryType, _ := req.Request["query_type"].(string)
	for _, q := range req.Queries {
		body, err := buildESMetricsQueryBody(queryType, q, req.StartTime, req.EndTime)
		if err != nil {
			return "", err
		}
		out, err := json.Marshal(body)
		if err != nil {
			return "", err
		}
		return string(out), nil
	}
	return "", nil
}

// buildESMetricsItemBody renders a BUILDER item's matchers through the same
// Builder-Mode path as execution, so rendered and executed queries cannot drift.
//
// Validated against GetSupportedOperators — the set the builder UI offers — which
// is narrower than what binaryToESClause accepts. _in / _not_in are accepted too:
// the UI sends them for several chips on one label (OR / none-of), not as an
// operator a chip offers. Checking up front also names the offending label, which
// a failure deeper in translation does not.
func (e *ElasticSaasMetricSource) buildESMetricsItemBody(item QueryItem) (map[string]any, error) {
	supported := make(map[string]bool, len(e.GetSupportedOperators()))
	for _, op := range e.GetSupportedOperators() {
		supported[op] = true
	}

	whereClauses := make([]query.QueryWhereClause, 0, len(item.LabelMatchers))
	for _, m := range item.LabelMatchers {
		if !supported[m.Operator] && !isListOperator(m.Operator) {
			return nil, fmt.Errorf("operator %q is not supported for Elasticsearch metrics (label %q)", m.Operator, m.Label)
		}
		value := esMatcherValue(m.Operator, m.Value)
		if isListOperator(m.Operator) {
			values, err := matcherValues(m)
			if err != nil {
				return nil, err
			}
			value = values
		}
		whereClauses = append(whereClauses, query.QueryWhereClause{
			Binary: query.BinaryWhereClause{
				m.Label: {query.BinaryWhereClauseType(m.Operator): value},
			},
		})
	}

	encoded, err := json.Marshal(whereClauses)
	if err != nil {
		return nil, err
	}
	return buildESMetricsQueryBody("", string(encoded), 0, 0)
}

// esMatcherValue coerces a chip's value to the type its operator needs.
// LabelMatcher.Value is always a string (the chip's text), but binaryToESClause
// rejects _is_null unless the value is a real bool — so an "is null" chip, which
// the builder does offer, could never render without this.
func esMatcherValue(op string, val string) any {
	if query.BinaryWhereClauseType(op) == query.IsNull {
		return strings.EqualFold(strings.TrimSpace(val), "true")
	}
	return val
}

// WrapAggregate implements MetricAggregateWrapper: the default `sum(<expr>)` wrap
// would corrupt this JSON body. ES has no builder aggregation yet, so anything
// other than "none" is rejected rather than silently dropped.
func (e *ElasticSaasMetricSource) WrapAggregate(expr string, aggregateOperator string) (string, error) {
	if aggregateOperator == "" {
		return expr, nil
	}
	return "", fmt.Errorf("aggregate_operator %q is not supported for Elasticsearch metrics", aggregateOperator)
}

// esQueryClauseNames are the top-level keys of an Elasticsearch *query clause*,
// as opposed to a _search request body. Not exhaustive — it only needs to cover
// what someone plausibly pastes into the Code tab.
var esQueryClauseNames = map[string]bool{
	"bool": true, "match": true, "match_all": true, "match_none": true,
	"match_phrase": true, "match_phrase_prefix": true, "match_bool_prefix": true,
	"multi_match": true, "combined_fields": true, "query_string": true,
	"simple_query_string": true, "term": true, "terms": true, "terms_set": true,
	"range": true, "exists": true, "prefix": true, "wildcard": true, "regexp": true,
	"fuzzy": true, "ids": true, "nested": true, "has_child": true, "has_parent": true,
	"parent_id": true, "constant_score": true, "dis_max": true, "boosting": true,
	"function_score": true, "script": true, "script_score": true, "wrapper": true,
	"pinned": true, "rank_feature": true, "distance_feature": true, "more_like_this": true,
	"intervals": true, "knn": true, "geo_distance": true, "geo_bounding_box": true,
	"geo_polygon": true, "geo_shape": true, "shape": true,
}

// esWrapBareQueryClause accepts a bare query clause where a _search body is
// expected, wrapping it as {"query": <clause>}. Kibana's DSL box takes either
// form, so users paste either; without this a clause became a stray top-level
// key that ES rejects ("Unknown key for a START_OBJECT in [match_phrase]") while
// the caller separately substituted match_all — an invalid request that had also
// silently dropped the user's filter.
//
// Only rewrites when every top-level key is a query clause name and there is no
// "query" key, so a real body (even one with just "size" or "aggs") is untouched.
func esWrapBareQueryClause(userBody map[string]any) map[string]any {
	if len(userBody) == 0 {
		return userBody
	}
	if _, hasQuery := userBody["query"]; hasQuery {
		return userBody
	}
	for key := range userBody {
		if !esQueryClauseNames[key] {
			return userBody
		}
	}
	return map[string]any{"query": userBody}
}

// buildESMetricsQueryBody renders one query entry into the ES _search body
// that FetchMetricsQuery would POST. Pure: no IO, no config lookups — safe
// to call from GetQuery for query rendering as well as from FetchMetricsQuery
// before execution.
//
// queryType "dsl" — Code Mode: parse queryDSL as a raw ES body, default the
// `size` field if omitted, and AND-merge the time range into a bool filter
// so scans are still bounded.
//
// queryType "kql" — Code Mode: translate the typed KQL expression to DSL via
// kqlToDSL (shared with the logs path), then take the "dsl" branch.
//
// any other queryType — Builder Mode: treat queryDSL as a JSON-encoded
// []QueryWhereClause and render bool/filter via whereToBool +
// normalizeESMetricsWhere, appending the time range.
func buildESMetricsQueryBody(queryType, queryDSL string, startMillis, endMillis int64) (map[string]any, error) {
	if queryType == "kql" {
		// kqlToDSL is signal-agnostic — the logs path (buildESKQLQueryBody) differs
		// only in its log-specific finalization. Translate to a DSL body here and
		// fall through, so KQL and DSL share one size/time-range path.
		inner := map[string]any{"match_all": map[string]any{}}
		if strings.TrimSpace(queryDSL) != "" {
			translated, err := kqlToDSL(queryDSL)
			if err != nil {
				return nil, err
			}
			inner = translated
		}
		encoded, err := json.Marshal(map[string]any{"query": inner})
		if err != nil {
			return nil, fmt.Errorf("failed to build kql query body: %w", err)
		}
		queryDSL, queryType = string(encoded), "dsl"
	}

	if queryType == "dsl" {
		var userBody map[string]any
		if err := json.Unmarshal([]byte(queryDSL), &userBody); err != nil {
			return nil, fmt.Errorf("failed to parse DSL query body: %v", err)
		}
		if userBody == nil {
			// json.Unmarshal leaves userBody nil when the input is literal
			// "null" or empty. Reject up front — follow-on map writes would
			// panic on nil, and a null body is not a valid _search.
			return nil, fmt.Errorf("DSL query body must be a JSON object, got null")
		}
		userBody = esWrapBareQueryClause(userBody)
		if _, ok := userBody["size"]; !ok {
			userBody["size"] = esMetricsDefaultSize
		}
		esDefaultNewestFirst(userBody)
		esDefaultSearchTimeout(userBody)
		if startMillis > 0 && endMillis > 0 {
			userQuery, ok := userBody["query"].(map[string]any)
			if !ok {
				userQuery = map[string]any{"match_all": map[string]any{}}
			}
			userBody["query"] = map[string]any{
				"bool": map[string]any{
					"filter": []any{userQuery, esMetricsTimeRangeClause(startMillis, endMillis)},
				},
			}
		}
		return userBody, nil
	}

	var whereClauses []query.QueryWhereClause
	if err := json.Unmarshal([]byte(queryDSL), &whereClauses); err != nil {
		return nil, fmt.Errorf("failed to parse query filters: %v", err)
	}
	// Non-nil so a zero-clause render marshals to "filter":[] not "filter":null —
	// reachable from the builder item path, and now shown to the user.
	filters := []any{}
	for _, wc := range whereClauses {
		clause, err := whereToBool(normalizeESMetricsWhere(wc))
		if err != nil {
			return nil, fmt.Errorf("failed to build ES clause: %v", err)
		}
		filters = append(filters, clause)
	}
	if startMillis > 0 && endMillis > 0 {
		filters = append(filters, esMetricsTimeRangeClause(startMillis, endMillis))
	}
	body := map[string]any{
		"size": esMetricsDefaultSize,
		"query": map[string]any{
			"bool": map[string]any{
				"filter": filters,
			},
		},
	}
	esDefaultNewestFirst(body)
	esDefaultSearchTimeout(body)
	return body, nil
}

// esSearchTimeout bounds how long Elasticsearch works on one metric or log
// search: under the 30s HTTP client timeout, so the cluster stops before we give
// up. Our HTTP client gives up at 30s, but without this the cluster keeps
// running the search: an agent-written aggregation (terms inside a 1m
// date_histogram over days) could load a customer's cluster for minutes.
const esSearchTimeout = "25s"

// esDefaultSearchTimeout sets the server-side search timeout unless the query
// sets its own. A timed-out search returns what it has with timed_out: true,
// which esTimedOutNote reports.
func esDefaultSearchTimeout(body map[string]any) {
	if _, ok := body["timeout"]; !ok {
		body["timeout"] = esSearchTimeout
	}
}

// esNewestFirstSort orders raw metric documents newest first on either time
// field the window filter accepts (esMetricsTimeRangeClause). unmapped_type
// keeps an index without one of the fields from failing the search.
// A fresh value per call: request bodies must not share mutable maps.
func esNewestFirstSort() []any {
	return []any{
		map[string]any{"@timestamp": map[string]any{"order": "desc", "unmapped_type": "date"}},
		map[string]any{"time": map[string]any{"order": "desc", "unmapped_type": "long"}},
	}
}

// esDefaultNewestFirst sorts a document-returning query newest first unless it
// already has a sort. Unsorted, a query matching more documents than its size
// returned an arbitrary slice: on dev, 44% of capped results held a single
// timestamp of a multi-hour window (#39201). Sorted, the cap keeps the most
// recent part of the window, and esDocCapNote says which part that is.
//
// Skipped when the body has a sort, aggregations (their series already cover the
// whole window), or an option Elasticsearch rejects alongside sort. An index
// pattern mixing @timestamp-only and time-only documents still fills the cap
// with @timestamp documents first; rare enough to leave.
func esDefaultNewestFirst(body map[string]any) {
	for _, key := range []string{"sort", "aggs", "aggregations", "rescore", "knn", "rank", "retriever", "collapse", "search_after"} {
		if _, ok := body[key]; ok {
			return
		}
	}
	if size, ok := body["size"].(float64); ok && size == 0 {
		return
	}
	if size, ok := body["size"].(int); ok && size == 0 {
		return
	}
	body["sort"] = esNewestFirstSort()
}

// esQueryFieldNames extracts the field names a DSL query filters on. Walks the parsed
// body looking for the leaf clauses that name a field — {"term":{"<field>":…}},
// {"exists":{"field":"<field>"}}, and friends — at any depth, so nested bool/must_not
// structures are covered. Aggregations are read as aggregations, by esAggFieldNames:
// a terms aggregation's {"field": …, "size": …} is not a terms query on fields named
// "field" and "size".
func esQueryFieldNames(node any, out map[string]bool) {
	switch v := node.(type) {
	case map[string]any:
		for k, child := range v {
			switch k {
			case "aggs", "aggregations":
				esAggFieldNames(child, out)
				continue
			case "term", "terms", "match", "match_phrase", "wildcard", "prefix", "regexp", "range", "fuzzy":
				// {"term": {"<field>": <value>}}
				if m, ok := child.(map[string]any); ok {
					for field := range m {
						out[field] = true
					}
				}
			case "exists":
				// {"exists": {"field": "<field>"}}
				if m, ok := child.(map[string]any); ok {
					if f, ok := m["field"].(string); ok {
						out[f] = true
					}
				}
			}
			esQueryFieldNames(child, out)
		}
	case []any:
		for _, child := range v {
			esQueryFieldNames(child, out)
		}
	}
}

// esAggFieldNames extracts the fields an aggregation definition ({"<name>": {"<type>":
// {"field": …}, "aggs": {…}}}) reads. An absent field there is as silent as in a
// filter: its buckets are simply empty. Filter-type aggregations hold queries, which
// esQueryFieldNames reads.
func esAggFieldNames(node any, out map[string]bool) {
	aggs, ok := node.(map[string]any)
	if !ok {
		return
	}
	for _, def := range aggs {
		body, ok := def.(map[string]any)
		if !ok {
			continue
		}
		for kind, params := range body {
			switch kind {
			case "aggs", "aggregations":
				esAggFieldNames(params, out)
			case "filter", "filters":
				esQueryFieldNames(params, out)
			case "meta":
				// Caller's own annotations, not settings.
			default:
				// Metadata fields such as _index are valid in an aggregation but are
				// not in the index's field list, so they are left out.
				if m, ok := params.(map[string]any); ok {
					if f, ok := m["field"].(string); ok && !strings.HasPrefix(f, "_") {
						out[f] = true
					}
				}
			}
		}
	}
}

// esUnknownQueryFields returns the fields a query references that the index does not
// have, ignoring any it cannot resolve.
//
// This exists because filtering on a field that is absent fails SILENTLY and in two
// opposite directions. In a `filter`/`must` an absent field matches nothing, which looks
// like "no data". In a `must_not` it excludes nothing, which is worse: the query
// degenerates to whatever remains — often just the time range — and returns a healthy
// row count that looks like the exclusion worked. One traced query excluded
// `__name__: kubernetes.proxy*` and `kubernetes.node*`, matched neither field, and
// returned 224 series that had been filtered by nothing but time.
//
// `__name__` is the common case: the backend synthesises it onto every series, so it
// appears in results and looks queryable, but no such field exists in the index.
func esUnknownQueryFields(fields []OutputMetricLabels, queryDSL string) []string {
	if len(fields) == 0 {
		// Cannot resolve the mapping — say nothing rather than warn wrongly.
		return nil
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(queryDSL), &body); err != nil {
		return nil
	}
	referenced := map[string]bool{}
	esQueryFieldNames(body, referenced)
	if len(referenced) == 0 {
		return nil
	}

	knownTypes := make(map[string]string, len(fields))
	for _, f := range fields {
		t, _ := f.Attributes["type"].(string)
		knownTypes[f.Label] = t
	}

	var unknown []string
	for f := range referenced {
		if _, ok := knownTypes[f]; ok {
			continue
		}
		// `.keyword` is only real when the parent is `text` — Elasticsearch adds that
		// subfield to text fields, not to fields already mapped as keyword. ECS maps
		// `kubernetes.namespace` and friends as plain keyword, so `<field>.keyword`
		// there resolves to nothing and matches nothing: the same silent miss that
		// motivated the unsuffixed fallback in #36408. Treating an unmapped `.keyword`
		// as valid would suppress the warning for exactly that case.
		if strings.HasSuffix(f, ".keyword") {
			if t, ok := knownTypes[strings.TrimSuffix(f, ".keyword")]; ok && t == "text" {
				continue
			}
		}
		unknown = append(unknown, f)
	}
	sort.Strings(unknown)
	return unknown
}

// esDefaultMetricsIndex is the index pattern used when an account has
// Elasticsearch connected but no metrics index configured.
const esDefaultMetricsIndex = "metrics-*"

// resolveESMetricsIndex settles the index a metrics query runs against: the
// caller's explicit selection first, then the account's configured metrics index
// (per-account index_account_mapping override -> top-level metrics_index, both
// already folded into cfg.MetricsIndex by GetElasticsearchConfig), then the
// conventional default. Mirrors the logs path in QueryLogs, which has always
// fallen back to cfg.LogIndex.
//
// The default matters because an account can have Elasticsearch connected with no
// metrics index configured: this path used to fail every such query with
// "index is required", while fetchESMetricUtilisation and the noisy-neighbours
// query both defaulted to metrics-* and worked. Same default here, so one
// unconfigured field no longer decides which features an account gets.
func resolveESMetricsIndex(requested string, cfg *ElasticsearchConfig) string {
	if trimmed := strings.TrimSpace(requested); trimmed != "" {
		return trimmed
	}
	if configured := strings.TrimSpace(cfg.MetricsIndex); configured != "" {
		return configured
	}
	return esDefaultMetricsIndex
}

func (e *ElasticSaasMetricSource) FetchMetricsQuery(ctx *security.RequestContext, req FetchMetricsRequest) (OutputMetricQuery, error) {
	cfg, err := GetElasticsearchConfig(ctx, req.AccountId)
	if err != nil {
		return OutputMetricQuery{}, err
	}

	requested := ""
	if req.Request != nil {
		requested, _ = req.Request["metric_name"].(string)
	}
	index := resolveESMetricsIndex(requested, cfg)
	return runESMetricsQueries(cfg, index, req)
}

// runESMetricsQueries runs req's queries against index. Split from FetchMetricsQuery,
// which only resolves the account's config, so it can run against a real cluster in
// tests.
func runESMetricsQueries(cfg *ElasticsearchConfig, index string, req FetchMetricsRequest) (OutputMetricQuery, error) {
	// Discovery describes the data instead of querying it (agent tool only).
	if mode, _ := req.Request[esDiscoverRequestKey].(string); mode != "" {
		dataset, _ := req.Request["dataset"].(string)
		return OutputMetricQuery{Results: []QueryResult{esDiscover(cfg, index, mode, dataset, req.StartTime, req.EndTime)}}, nil
	}
	var results []QueryResult
	queryType, _ := req.Request["query_type"].(string)
	// Batch callers (rightsizing, and any other non-interactive consumer) skip the
	// two things that exist for a person reading a tool result: the unknown-field
	// note, which costs a full _mapping fetch per request, and the rendered-body log
	// line, which for those callers can carry a thousand pod names per query.
	batch, _ := req.Request["batch"].(bool)
	// Only the agent's query tool asks for zero-match samples. Pages, dashboard panels
	// and playbook actions send the same request and have no reader for one, so for
	// them a miss must not cost extra searches.
	wantSample, _ := req.Request[esZeroMatchSampleRequestKey].(bool)

	// Resolved at most once per request and shared by every query in it: the mapping
	// lookup is a network round trip, and req.Queries can hold several entries.
	var indexFields []OutputMetricLabels
	var indexFieldsErr error
	var fetchedIndexFields bool
	indexFieldList := func() ([]OutputMetricLabels, error) {
		if !fetchedIndexFields {
			indexFields, indexFieldsErr = esFetchMetricFields(cfg, index)
			fetchedIndexFields = true
		}
		return indexFields, indexFieldsErr
	}
	// Zero-match samples cost extra searches; a request with many empty queries reads
	// samples for the first few only.
	samplesRun := 0

	for queryKey, queryDSL := range req.Queries {
		queryBody, buildErr := buildESMetricsQueryBody(queryType, queryDSL, req.StartTime, req.EndTime)
		if buildErr != nil {
			// No body to render — echo raw input back so the user sees what
			// they submitted alongside the error.
			errStr := buildErr.Error()
			results = append(results, QueryResult{
				QueryKey: queryKey,
				Query:    queryDSL,
				Error:    &errStr,
			})
			continue
		}

		// An index known to reject the default sort is queried without it rather
		// than failing, and being rerun, on every query.
		if sortSpec, ok := queryBody["sort"]; ok && reflect.DeepEqual(sortSpec, esNewestFirstSort()) &&
			esSortRejectedRecently(cfg.Url, index) {
			delete(queryBody, "sort")
		}

		renderedJSON, _ := json.Marshal(queryBody)
		renderedQuery := string(renderedJSON)

		// Mirrors the "ES log query" line so both paths are greppable the same way:
		// resolved index, full URL, the window, and the rendered body — enough to
		// replay the exact request by hand against the cluster.
		esURL := esIndexURL(cfg.Url, index, "_search")
		if !batch {
			slog.Info("ES metrics query", "index", index, "url", esURL,
				"query_key", queryKey, "query_type", queryType,
				"start_ms", req.StartTime, "end_ms", req.EndTime,
				"body", renderedQuery)
		}

		resp, err := esRequestJSON("POST", esURL, queryBody, cfg) //nolint:bodyclose
		if err != nil {
			errStr := fmt.Sprintf("failed to query metric: %v", err)
			results = append(results, QueryResult{
				QueryKey: queryKey,
				Query:    renderedQuery,
				Error:    &errStr,
			})
			continue
		}

		bodyBytes, err := readResponse(resp, "metric query")
		if err == nil && esShardsRejectedDefaultSort(queryBody, bodyBytes) {
			// Unsortable time field in some index: Elasticsearch answers 200 but drops
			// that shard. Rerun unsorted so no data is lost to the default sort.
			err = errDefaultSortRejected
		}
		if err != nil && esRejectedDefaultSort(queryBody, err) {
			// A matched index maps a time field to a type that cannot be sorted:
			// run the query as it was before the default sort existed.
			delete(queryBody, "sort")
			if resp, err = esRequestJSON("POST", esURL, queryBody, cfg); err == nil { //nolint:bodyclose
				bodyBytes, err = readResponse(resp, "metric query")
			}
			if err == nil {
				// Only once the unsorted rerun worked: the sort was the problem.
				esMarkSortRejected(cfg.Url, index)
			}
			renderedJSON, _ = json.Marshal(queryBody)
			renderedQuery = string(renderedJSON)
		}
		if err != nil {
			errStr := err.Error()
			results = append(results, QueryResult{
				QueryKey: queryKey,
				Query:    renderedQuery,
				Error:    &errStr,
			})
			continue
		}

		payload, stats, err := parseESMetricsHitsWithStats(bodyBytes, req.EndTime)
		if err != nil {
			errStr := fmt.Sprintf("failed to parse ES metrics response: %v", err)
			results = append(results, QueryResult{
				QueryKey: queryKey,
				Query:    renderedQuery,
				Error:    &errStr,
			})
			continue
		}

		// Report matched-vs-extracted separately. An empty payload has two causes that
		// look identical to the caller: the query matched nothing, or it matched
		// documents that carried no numeric value path the extractor recognised —
		// typically a `_source` projection listing only label fields such as
		// `__name__`, which excludes the very numeric paths the series are built from.
		// Measured on one customer conversation: the same query block with
		// `_source: true` yielded 6, 196 and 28 series, and with a label-only
		// projection yielded zero six times running. The agent read those zeros as
		// "this filter found nothing", discarded correct queries and reformulated.
		docsMatched := stats.DocsMatched
		qr := QueryResult{
			QueryKey:    queryKey,
			Query:       renderedQuery,
			Payload:     payload,
			DocsMatched: &docsMatched,
		}
		if len(payload) == 0 && stats.DocsMatched > 0 {
			if stats.HasAggregations && stats.HitsReturned == 0 {
				qr.Note = esEmptyAggregationNote(stats)
			} else {
				qr.Note = esNoSeriesNote(stats)
			}
		}
		if note := esDocCapNote(stats, queryBody, req.StartTime, req.EndTime); note != "" && len(payload) > 0 {
			qr.Note = esJoinNotes(qr.Note, note)
		}
		if note := esLabelFieldsNote(stats.LabelFields); note != "" && len(payload) > 0 {
			qr.Note = esJoinNotes(qr.Note, note)
		}
		if note := esTimedOutNote(string(bodyBytes)); note != "" {
			qr.Note = esJoinNotes(qr.Note, note)
		}
		if note := esShardFailureNote(string(bodyBytes)); note != "" {
			qr.Note = esJoinNotes(qr.Note, note)
		}
		// Nothing matched: show the agent real documents rather than leave it to guess
		// whether the filter or the data is wrong.
		if wantSample && !batch && stats.DocsMatched == 0 && config.Config.ESMetricsZeroMatchSampleEnabled {
			if samplesRun < esSampleMaxPerRequest {
				samplesRun++
				sample := esZeroMatchSample(cfg, index, queryBody["query"], req.StartTime, req.EndTime, indexFieldList)
				qr.Sample = sample.Sample
				qr.Note = sample.Note
			} else {
				qr.Note = "The query matched no documents. No sample documents were read for it: earlier queries in " +
					"this request already returned them for this index."
			}
		}
		// A capped result must say it is capped. Reported alongside a non-empty
		// payload, unlike the note above: the caller is holding real series and has
		// no other way to know they are a subset.
		if stats.GenericTruncation != "" {
			if qr.Note != "" {
				qr.Note += " "
			}
			qr.Note += stats.GenericTruncation
		}
		if batch {
			results = append(results, qr)
			continue
		}
		// Flag clauses that name fields the index does not have. Absent fields fail
		// silently and in opposite directions depending on where they sit: nothing
		// matches inside a filter, nothing is excluded inside a must_not. The second
		// returns a plausible row count from a query that filtered on nothing at all,
		// so it is reported even when the payload is non-empty.
		indexFields, indexFieldsErr = indexFieldList()
		if indexFieldsErr != nil {
			// Say the check did not run. Skipping it quietly reads as "every field in
			// this query exists", which is the one thing we cannot tell.
			if qr.Note != "" {
				qr.Note += " "
			}
			qr.Note += fmt.Sprintf("Field names in this query were not checked against %s, because its fields could not be listed (%v).", index, indexFieldsErr)
		} else if unknown := esUnknownQueryFields(indexFields, queryDSL); len(unknown) > 0 {
			if qr.Note != "" {
				qr.Note += " "
			}
			qr.Note += fmt.Sprintf(
				"The query references fields that do not exist in %s: %s. "+
					"Elasticsearch does not error on these — inside a filter they match nothing, and inside a "+
					"must_not they exclude nothing, so the result may look filtered when it was not. "+
					"Note that `__name__` is never a queryable field: it is a label this backend builds, either "+
					"a numeric field's path (select it with {\"exists\":{\"field\":\"<path>\"}}) or the value of "+
					"a metric-name field (filter that field).",
				index, strings.Join(unknown, ", "))
		}
		results = append(results, qr)
	}

	return OutputMetricQuery{Results: results}, nil
}

// esMetricsTimeRangeClause returns a bool/should clause that matches documents
// whose `time` OR `@timestamp` field falls inside [start, end] epoch_millis —
// ES metric indices use one or the other depending on the ingestion pipeline.
func esMetricsTimeRangeClause(startMillis, endMillis int64) map[string]any {
	timeRangeVal := map[string]any{
		"gte":    startMillis,
		"lte":    endMillis,
		"format": "epoch_millis",
	}
	return map[string]any{
		"bool": map[string]any{
			"should": []any{
				map[string]any{"range": map[string]any{"time": timeRangeVal}},
				map[string]any{"range": map[string]any{"@timestamp": timeRangeVal}},
			},
			"minimum_should_match": 1,
		},
	}
}

func (e *ElasticSaasMetricSource) FetchMetricList(ctx *security.RequestContext, req FetchMetricsListRequest) ([]OutputMetrics, error) {
	cfg, err := GetElasticsearchConfig(ctx, req.AccountId)
	if err != nil {
		return nil, err
	}

	// List stable data-stream names, not the rolled-over ".ds-*" backing indices
	// that _cat/indices exposes. No type-prefix filter: client clusters don't
	// necessarily name metric streams "metrics-*", so every queryable target is
	// offered. See ListAllESIndexTargets.
	indexNames, err := ListAllESIndexTargets(cfg)
	if err != nil {
		return nil, err
	}

	output := make([]OutputMetrics, 0, len(indexNames))
	for _, indexName := range indexNames {
		output = append(output, OutputMetrics{
			Metric:     indexName,
			Attributes: map[string]any{},
		})
	}

	return output, nil
}

func (e *ElasticSaasMetricSource) FetchMetricLabelValues(ctx *security.RequestContext, req FetchMetricsLabelValueRequest) ([]OutputMetricsLabelValues, error) {
	cfg, err := GetElasticsearchConfig(ctx, req.AccountId)
	if err != nil {
		return nil, err
	}

	requested := ""
	if req.Request != nil {
		requested, _ = req.Request["metric_name"].(string)
	}
	index := resolveESMetricsIndex(requested, cfg)
	if index == "" {
		return nil, fmt.Errorf("index is required for Elasticsearch metric label values query")
	}

	return esFetchLabelValues(cfg, index, req.Label)
}

// esFetchLabelValues aggregates the distinct values of a label field in an index.
// Split from FetchMetricLabelValues so the .keyword fallback can be tested against a
// stub Elasticsearch without a database-backed integration config.
// esLabelValuesWindow bounds label enumeration to actively-written data. Introspection
// does not need history, and an unbounded agg over a snapshot-backed pattern is
// expensive; see buildDSL below.
const (
	esLabelValuesWindow    = "now-24h"
	esLabelValuesTimeField = "@timestamp"
)

func esFetchLabelValues(cfg *ElasticsearchConfig, index, reqLabel string) ([]OutputMetricsLabelValues, error) {
	req := FetchMetricsLabelValueRequest{Label: reqLabel}

	// OTel-native keyword fields (resource.attributes.*, scope.*, metrics.*) are
	// already aggregatable keywords; appending .keyword targets a subfield that
	// does not exist. Append it only for other (legacy text) fields.
	labelField := req.Label
	if !strings.HasSuffix(labelField, ".keyword") && !isOTelKeywordField(labelField) {
		labelField = labelField + ".keyword"
	}

	// Bound the aggregation to recent data.
	//
	// Without a time filter this terms agg runs over every index the pattern matches.
	// On one customer estate that is 276 indices, 211 of them searchable snapshots on
	// object storage — an unbounded frozen-tier scan on every label lookup, paid for in
	// S3 retrieval. With a range filter Elasticsearch can_match-prunes the cold shards:
	// measured on that cluster, a filtered query skipped 287 of 292 shards and returned
	// in 138ms.
	//
	// The window only needs to be long enough to enumerate labels that are in active
	// use; a label absent for this long is not one the caller should be steered toward.
	buildDSL := func(field string) map[string]any {
		return map[string]any{
			"size": 0,
			"query": map[string]any{
				"bool": map[string]any{
					"filter": []any{
						// `@timestamp` or `time`, the two time fields metric queries accept:
						// a filter on `@timestamp` alone returned nothing for indexes that
						// carry only `time`.
						map[string]any{"bool": map[string]any{
							"minimum_should_match": 1,
							"should": []any{
								map[string]any{"range": map[string]any{esLabelValuesTimeField: map[string]any{"gte": esLabelValuesWindow}}},
								// Plain epoch millis, not date math: an index that maps `time` as a
								// number would reject "now-24h" and fail the whole aggregation.
								map[string]any{"range": map[string]any{"time": map[string]any{"gte": time.Now().Add(-24 * time.Hour).UnixMilli()}}},
							},
						}},
					},
				},
			},
			"aggs": map[string]any{
				"label_values": map[string]any{
					"terms": map[string]any{
						"field": field,
						"size":  1000,
					},
				},
			},
		}
	}

	// Aggregating a field that does not exist is NOT an error in Elasticsearch — it
	// returns zero buckets. So a `.keyword` suffix guessed onto a field that is already
	// a plain keyword silently yields "no values" instead of failing, and the
	// retry-without-suffix below never fires.
	//
	// That is the ECS case, and it is not rare: Elastic Agent / Metricbeat map
	// `kubernetes.namespace`, `metricset.name`, `host.name` and friends as plain
	// `keyword`, so `<field>.keyword` does not exist. Every label-values lookup on such
	// an index came back empty while the same field aggregated fine unsuffixed, which
	// read to callers as "this environment has no such label".
	//
	// The suffix is still tried FIRST because the opposite case is a hard error: OTel
	// `name` is `text`, aggregating it unsuffixed fails outright, and only
	// `name.keyword` works. So: try the suffixed field, then fall back on either an
	// error OR an empty result.
	queryLabelValues := func(field string) ([]OutputMetricsLabelValues, error) {
		resp, err := esRequestJSON("POST", esIndexURL(cfg.Url, index, "_search"), buildDSL(field), cfg) //nolint:bodyclose
		if err != nil {
			return nil, fmt.Errorf("failed to query metric label values: %w", err)
		}
		bodyBytes, err := readResponse(resp, "metric label values")
		if err != nil {
			return nil, err
		}

		var searchResp esTraceSearchResponse
		if err := json.Unmarshal(bodyBytes, &searchResp); err != nil {
			return nil, fmt.Errorf("failed to unmarshal metric label values response: %w", err)
		}

		var output []OutputMetricsLabelValues
		if raw, ok := searchResp.Aggregations["label_values"]; ok {
			var termsAgg struct {
				Buckets []struct {
					Key      string `json:"key"`
					DocCount int    `json:"doc_count"`
				} `json:"buckets"`
			}
			if err := json.Unmarshal(raw, &termsAgg); err == nil {
				for _, bucket := range termsAgg.Buckets {
					output = append(output, OutputMetricsLabelValues{
						Value:      bucket.Key,
						Attributes: map[string]any{},
					})
				}
			}
		}
		return output, nil
	}

	output, err := queryLabelValues(labelField)
	if labelField != req.Label && (err != nil || len(output) == 0) {
		fallback, ferr := queryLabelValues(req.Label)
		if ferr == nil && len(fallback) > 0 {
			slog.Info("ES metric label values: resolved unsuffixed field after empty .keyword lookup",
				"index", index, "field", req.Label, "num_values", len(fallback))
			return fallback, nil
		}
		// Keep the original error when neither spelling worked, so a genuine backend
		// failure is not masked by an empty fallback.
		if err != nil {
			if ferr != nil {
				return nil, err
			}
			return nil, err
		}
	}
	if err != nil {
		return nil, err
	}

	return output, nil
}

func (e *ElasticSaasMetricSource) FetchMetricsLabels(ctx *security.RequestContext, req FetchMetricLabelsRequest) ([]OutputMetricLabels, error) {
	cfg, err := GetElasticsearchConfig(ctx, req.AccountId)
	if err != nil {
		return nil, err
	}

	index := resolveESMetricsIndex(req.MetricName, cfg)
	if index == "" {
		return nil, fmt.Errorf("index is required for Elasticsearch metrics labels query")
	}

	return esFetchMetricFields(cfg, index)
}

// esFetchMetricFields returns every field the index pattern exposes, merged across all
// matching indices and carrying each field's type. Split from FetchMetricsLabels so the
// merge can be tested against a stub Elasticsearch without a database-backed config.
func esFetchMetricFields(cfg *ElasticsearchConfig, index string) ([]OutputMetricLabels, error) {
	if esIndexIsRemote(index) {
		fields, err := esFetchFieldCaps(cfg, index)
		if err != nil {
			return nil, err
		}
		output := make([]OutputMetricLabels, 0, len(fields))
		for _, f := range fields {
			output = append(output, OutputMetricLabels{Label: f.Field, Attributes: f.Attributes})
		}
		return esRequireMetricFields(output, index)
	}

	// Fetch field names from the index mapping.
	resp, err := esRequest("GET", esIndexURL(cfg.Url, index, "_mapping"), "", cfg) //nolint:bodyclose
	if err != nil {
		return nil, fmt.Errorf("failed to query metrics labels: %w", err)
	}

	bodyBytes, err := readResponse(resp, "metrics labels")
	if err != nil {
		return nil, err
	}

	var mappingResp map[string]any
	if err := json.Unmarshal(bodyBytes, &mappingResp); err != nil {
		return nil, fmt.Errorf("failed to unmarshal metrics labels response: %w", err)
	}

	// Merge every index the pattern matched, and keep each field's TYPE.
	//
	// This used to `break` after the first index in the response and drop the type.
	// Both were consequential. A metrics index pattern routinely fans out over
	// per-dataset data streams — one customer estate has 64 datasets across 276
	// indices — and the order Elasticsearch returns them in is arbitrary: not
	// alphabetical, not by recency, and it can be an index holding zero documents.
	// So the caller was handed one dataset's fields chosen essentially at random and
	// told that was the index. In the traced incident that was `system.socket`, which
	// carries no `kubernetes.*` fields at all, so the agent never learned that
	// `kubernetes.pod.cpu.usage.nanocores` existed and spent 56 tool calls guessing.
	//
	// The type matters just as much: numeric fields are the metric value paths
	// (select with `exists`), keyword fields are the dimensions (select with `term`).
	// Without it the caller has to guess which is which, and guessing is what the
	// canned field catalogues were papering over.
	seen := make(map[string]bool)
	output := make([]OutputMetricLabels, 0)
	for _, indexData := range mappingResp {
		indexMap, ok := indexData.(map[string]any)
		if !ok {
			continue
		}
		mappings, ok := indexMap["mappings"].(map[string]any)
		if !ok {
			continue
		}
		properties, ok := mappings["properties"].(map[string]any)
		if !ok {
			continue
		}
		for _, f := range extractFieldsFromProperties(properties, "") {
			if seen[f.Field] {
				continue
			}
			seen[f.Field] = true
			attrs := f.Attributes
			if attrs == nil {
				attrs = map[string]any{}
			}
			output = append(output, OutputMetricLabels{Label: f.Field, Attributes: attrs})
		}
	}

	// Stable order, so the same estate always yields the same field list regardless of
	// the order Elasticsearch happened to enumerate its indices in.
	sort.Slice(output, func(i, j int) bool { return output[i].Label < output[j].Label })

	return esRequireMetricFields(output, index)
}

// esRequireMetricFields turns an empty field list into an error. A metrics index with
// no fields is not a real answer: it is a pattern that matched nothing, or a listing the
// cluster could not serve. Returned as success, it told the agent the index had no
// dimensions to filter on and switched off the unknown-field check, so every guessed
// field name went out unchallenged.
func esRequireMetricFields(fields []OutputMetricLabels, index string) ([]OutputMetricLabels, error) {
	if len(fields) == 0 {
		return nil, fmt.Errorf("no fields found for index %q: the pattern matched no index, or its fields could not be listed. Fetch a sample document from the index to see its fields", index)
	}
	return fields, nil
}

// normalizeESMetricsWhere rewrites string equality field names to use the .keyword
// subfield. Metrics index fields are mapped as text (analyzed) with a .keyword subfield
// for exact match. Without this, term/terms queries on bare field names return 0 hits.
func normalizeESMetricsWhere(wc query.QueryWhereClause) query.QueryWhereClause {
	out := query.QueryWhereClause{}
	if wc.Binary != nil {
		out.Binary = query.BinaryWhereClause{}
		for field, ops := range wc.Binary {
			newField := field
			if !strings.HasSuffix(field, ".keyword") && !isOTelKeywordField(field) {
				for op, val := range ops {
					if op == query.Eq || op == query.Nq || op == query.In || op == query.NotIn {
						if _, isString := val.(string); isString {
							newField = field + ".keyword"
							break
						}
						if arr, isArr := val.([]any); isArr && len(arr) > 0 {
							if _, isString := arr[0].(string); isString {
								newField = field + ".keyword"
								break
							}
						}
					}
				}
			}
			out.Binary[newField] = ops
		}
	}
	for _, sub := range wc.And {
		out.And = append(out.And, normalizeESMetricsWhere(sub))
	}
	for _, sub := range wc.Or {
		out.Or = append(out.Or, normalizeESMetricsWhere(sub))
	}
	if wc.Not != nil {
		sub := normalizeESMetricsWhere(*wc.Not)
		out.Not = &sub
	}
	return out
}

// isOTelKeywordField reports whether a field path is already a keyword in the
// OTel-native ES mapping (mapping.mode: otel) — resource attributes, scope
// fields and metric dimensions are all keyword at the base level, so appending
// a ".keyword" subfield (needed for legacy text fields) would target a field
// that does not exist and silently match nothing.
func isOTelKeywordField(field string) bool {
	return strings.HasPrefix(field, "resource.attributes.") ||
		strings.HasPrefix(field, "scope.") ||
		strings.HasPrefix(field, "metrics.")
}

// otelMetricLabels flattens the dimensions of an OTel-native metric doc into a
// label map: resource.attributes.* (k8s.namespace.name, k8s.pod.name, …) plus
// any per-datapoint attributes.*.
func otelMetricLabels(src map[string]any) map[string]string {
	ra, _ := nestedMap(src, "resource", "attributes")
	a, _ := src["attributes"].(map[string]any)
	labels := make(map[string]string, len(ra)+len(a))
	for k, v := range ra {
		if v != nil {
			labels[k] = fmt.Sprintf("%v", v)
		}
	}
	for k, v := range a {
		if v != nil {
			labels[k] = fmt.Sprintf("%v", v)
		}
	}
	return labels
}

// esNoSeriesNote explains an empty payload over a non-empty match in terms of what
// the extractor actually observed.
//
// The text this replaces asserted one cause for every case — a label-only `_source`
// projection. On the RDS conversation of 2026-08-26 that cause was wrong (the
// documents were an unsupported shape), and the agent spent 15 minutes and 86 queries
// re-running the same query with and without `_source` on its advice, then abandoned
// Elasticsearch for CloudWatch and reported a different AWS account's databases. The
// drop counters that would have said so were computed and left in the logs.
func esNoSeriesNote(stats esParseStats) string {
	var b strings.Builder
	fmt.Fprintf(&b, "The query matched %d document(s) but no metric series could be extracted from them. "+
		"This is NOT an absence of data.", stats.DocsMatched)

	// Independent, not a switch: one response can drop documents for both reasons, and
	// a note whose whole purpose is explaining an empty result must not report one and
	// hide the other.
	if stats.DroppedNoValue > 0 {
		fmt.Fprintf(&b, " %d document(s) carried no numeric value at any path the extractor recognises, "+
			"which means their shape is not supported yet — not that the filter was wrong.", stats.DroppedNoValue)
	}
	if stats.DroppedNoTimestamp > 0 {
		fmt.Fprintf(&b, " %d document(s) had no parseable timestamp; one must be an RFC3339 string at "+
			"`time` or `@timestamp`.", stats.DroppedNoTimestamp)
	}
	if len(stats.SampleSourceFields) > 0 {
		fmt.Fprintf(&b, " Top-level fields of the first matched document: %s.",
			strings.Join(stats.SampleSourceFields, ", "))
	}
	b.WriteString(" A `_source` projection that keeps only label fields also produces this — if one is set, " +
		"re-run without it. If not, do not reformulate the query: the field list above is what needs " +
		"extractor support, and repeating the search will return zero every time.")
	return b.String()
}

// esDataStreamTypes are the data-stream types Elastic writes. Only these names are
// treated as the "{type}" of a "{type}-{dataset}-{namespace}" index.
var esDataStreamTypes = map[string]bool{
	"metrics":    true,
	"logs":       true,
	"traces":     true,
	"synthetics": true,
	"profiling":  true,
}

// esIndexDataset extracts the data-stream dataset from a hit's `_index`.
//
// Elastic data streams are named "{type}-{dataset}-{namespace}", so the dataset
// ("aws.cloudwatch_metrics", "kubernetes.state_pod", ...) is a DECLARATION of the
// document's shape rather than something to infer from its body. It is the right
// dispatch key for one reason the in-document identity fields cannot match: the
// `_source` projection that is currently the only way to narrow a query to one
// metric strips `metricset.name` / `agent.type`, but never touches `_index`.
//
// Handles the cross-cluster prefix and the hidden backing-index form:
//
//	remote-cluster:.ds-metrics-aws.cloudwatch_metrics-prod-2026.08.16-000018
//	  -> "aws.cloudwatch_metrics"
//
// Returns "" for names that are not data-stream shaped (legacy concrete indices), so
// callers fall through to the body-shape detection below.
func esIndexDataset(index string) string {
	// Index names cannot contain ':', so a colon can only be the remote-cluster
	// prefix of a cross-cluster search result.
	if i := strings.LastIndex(index, ":"); i >= 0 {
		index = index[i+1:]
	}
	// A snapshot-restored backing index carries a restore prefix before ".ds-".
	if i := strings.Index(index, ".ds-"); i >= 0 {
		index = index[i+len(".ds-"):]
	}
	index = backingIndexSuffix.ReplaceAllString(index, "")

	// "{type}-{dataset}-{namespace}": a dataset never contains '-' (it uses '.' and
	// '_'), while a namespace routinely does, so cut at the first two separators.
	//
	// The type must be one Elastic actually uses for data streams. Without that check
	// any hyphenated legacy index parses as a data stream — "metricbeat-7.17.0-2026.08.16"
	// yields dataset "7.17.0" — and a name that happened to collide with a registered
	// dataset would be dispatched to the wrong parser.
	typeEnd := strings.Index(index, "-")
	if typeEnd < 0 || !esDataStreamTypes[index[:typeEnd]] {
		return ""
	}
	rest := index[typeEnd+1:]
	datasetEnd := strings.Index(rest, "-")
	if datasetEnd <= 0 {
		return ""
	}
	return rest[:datasetEnd]
}

// esUnsupportedAggError names aggregation responses the walker does not understand.
// It is an error rather than an empty result on purpose: an aggregation Elasticsearch
// executed and we could not read is a defect on our side, and reporting it as "no
// data" is what sent one investigation through 86 queries against data that was there.
type esUnsupportedAggError struct{ names []string }

func (e *esUnsupportedAggError) Error() string {
	return fmt.Sprintf("unsupported aggregation response shape for %s — "+
		"supported: terms, date_histogram, histogram, range, filters (bucketing) and "+
		"avg, max, min, sum, value_count, cardinality, stats (values). "+
		"Rewrite the aggregation using those, or query raw documents instead",
		strings.Join(e.names, ", "))
}

// esAggTimeBucketMinMs is the epoch-millis floor above which a numeric bucket key
// accompanied by key_as_string is read as a date_histogram bucket rather than a terms
// bucket over a numeric field. 1e12 ms is 2001; no plausible terms key is that large
// while also carrying a parseable date string.
const esAggTimeBucketMinMs = 1_000_000_000_000

// parseESAggregations walks an Elasticsearch aggregation response into series.
//
// Bucket aggregations contribute labels (the agg name is the label key, the bucket key
// its value); metric aggregations contribute values, named by the agg name. A
// date_histogram contributes timestamps instead of a label, so one nested agg becomes
// a proper time series.
//
//	"inst": {"buckets": [{"key": "db-1", "m": {"buckets": [
//	    {"key": "CPUUtilization", "avg_v": {"value": 53.5}}]}}]}
//	  -> {__name__: "avg_v", inst: "db-1", m: "CPUUtilization"} = 53.5
//
// Shapes it does not recognise produce an error naming them, never an empty result.
//
// The second return is the number of documents a terms aggregation left out
// (sum_other_doc_count, summed over every terms bucket list in the response): zero
// when the response is complete.
func parseESAggregations(aggs map[string]any, fallbackTs int64) ([]Result, int, error) {
	var out []Result
	var unsupported []string
	termsDocsDropped := 0

	// walk reports whether it emitted anything beneath this node. A bucket that
	// produced no value from a sub-aggregation is a leaf, and its value is its
	// doc_count — see the fallback below.
	var walk func(node map[string]any, labels map[string]string, ts int64) bool
	walk = func(node map[string]any, labels map[string]string, ts int64) bool {
		emitted := false
		for name, raw := range node {
			// doc_count / key / key_as_string are bucket metadata, not sub-aggregations.
			if name == "doc_count" || name == "key" || name == "key_as_string" ||
				name == "doc_count_error_upper_bound" || name == "sum_other_doc_count" {
				continue
			}
			agg, ok := raw.(map[string]any)
			if !ok {
				continue
			}

			// Bucket aggregation: recurse, extending the label set (or the timestamp).
			if buckets, isBucket := esAggBuckets(agg); isBucket {
				// sum_other_doc_count is the one piece of bucket-list metadata that
				// changes what the result MEANS: non-zero says this terms aggregation
				// returned fewer buckets than the field has values, so series are
				// missing and nothing else in the response shows it. Recorded here,
				// reported by the caller.
				if dropped, isNum := agg["sum_other_doc_count"].(float64); isNum && dropped > 0 {
					termsDocsDropped += int(dropped)
				}
				for _, b := range buckets {
					childLabels := make(map[string]string, len(labels)+1)
					for k, v := range labels {
						childLabels[k] = v
					}
					childTs := ts
					if bts, isTime := esAggBucketTime(b); isTime {
						// date_histogram: the bucket IS the timestamp, not a label.
						childTs = bts
					} else {
						childLabels[name] = fmt.Sprintf("%v", b["key"])
					}
					if walk(b, childLabels, childTs) {
						emitted = true
						continue
					}
					// Leaf bucket: no sub-aggregation produced a value, so the
					// bucket's own doc_count is what it measures. A bare
					// `terms` aggregation — "which datasets exist", "which
					// instances exist" — is exactly this shape, and it is the
					// most common aggregation there is. Skipping doc_count as
					// bucket metadata made every one of them return nothing.
					count, ok := b["doc_count"].(float64)
					if !ok {
						continue
					}
					m := make(map[string]string, len(childLabels)+1)
					for k, v := range childLabels {
						m[k] = v
					}
					m["__name__"] = "doc_count"
					out = append(out, Result{Metric: m, Timestamps: []int64{childTs}, Values: []float64{count}})
					emitted = true
				}
				continue
			}

			// Metric aggregation: emit one series per value it carries.
			values, isMetric := esAggValues(agg)
			if !isMetric {
				unsupported = append(unsupported, name)
				continue
			}
			for statistic, v := range values {
				m := make(map[string]string, len(labels)+2)
				for k, val := range labels {
					m[k] = val
				}
				m["__name__"] = name
				if statistic != "" {
					// Same `statistic` label the CloudWatch parser uses, so a stats
					// aggregation and a raw-document read describe series alike.
					m["statistic"] = statistic
				}
				out = append(out, Result{Metric: m, Timestamps: []int64{ts}, Values: []float64{v}})
				emitted = true
			}
		}
		return emitted
	}

	if fallbackTs <= 0 {
		fallbackTs = time.Now().UnixMilli()
	}
	_ = walk(aggs, map[string]string{}, fallbackTs/1000)

	if len(unsupported) > 0 {
		sort.Strings(unsupported)
		return out, termsDocsDropped, &esUnsupportedAggError{names: unsupported}
	}
	// Map iteration is random; sort so series order is stable across calls. Keys are
	// built once rather than inside the comparator, which would format every label
	// map on each of the O(n log n) comparisons.
	keys := make([]string, len(out))
	order := make([]int, len(out))
	for i, r := range out {
		keys[i] = fmt.Sprint(r.Metric)
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool { return keys[order[i]] < keys[order[j]] })
	sorted := make([]Result, len(out))
	for i, idx := range order {
		sorted[i] = out[idx]
	}
	return sorted, termsDocsDropped, nil
}

// esAggBuckets returns the buckets of a bucket aggregation. Elasticsearch renders them
// as an array (terms, date_histogram, histogram, range) or as a keyed object (filters,
// keyed ranges); both are accepted.
func esAggBuckets(agg map[string]any) ([]map[string]any, bool) {
	raw, ok := agg["buckets"]
	if !ok {
		return nil, false
	}
	switch b := raw.(type) {
	case []any:
		out := make([]map[string]any, 0, len(b))
		for _, item := range b {
			if m, ok := item.(map[string]any); ok {
				out = append(out, m)
			}
		}
		return out, true
	case map[string]any:
		out := make([]map[string]any, 0, len(b))
		for key, item := range b {
			if m, ok := item.(map[string]any); ok {
				// Keyed buckets carry their name as the map key, not a "key" field.
				if _, has := m["key"]; !has {
					m["key"] = key
				}
				out = append(out, m)
			}
		}
		return out, true
	}
	return nil, false
}

// esAggBucketTime reports whether a bucket is a date_histogram bucket, and its epoch
// seconds. A numeric key large enough to be epoch millis AND carrying key_as_string is
// a time bucket; a terms aggregation over a numeric field has no key_as_string.
func esAggBucketTime(b map[string]any) (int64, bool) {
	if _, hasStr := b["key_as_string"].(string); !hasStr {
		return 0, false
	}
	k, ok := b["key"].(float64)
	if !ok || k < esAggTimeBucketMinMs {
		return 0, false
	}
	return int64(k) / 1000, true
}

// esAggValues extracts the numeric results of a metric aggregation, keyed by statistic
// name ("" for single-value aggregations like avg/max/sum/value_count/cardinality).
// Returns false for anything else, so the caller can report it rather than guess.
func esAggValues(agg map[string]any) (map[string]float64, bool) {
	if v, ok := agg["value"]; ok {
		if v == nil {
			// A null value is a real answer: the aggregation matched no documents.
			// nil rather than an empty map — this is the common path on a filter that
			// excludes everything, and it allocates nothing.
			return nil, true
		}
		f, isNum := v.(float64)
		if !isNum {
			// Present, non-null and not a number: a shape we do not understand.
			// Reporting it as "no documents" would be this change's own defect,
			// one level up.
			return nil, false
		}
		return map[string]float64{"": f}, true
	}
	// percentiles: one number per requested percentile, under "values".
	if vals, ok := agg["values"]; ok {
		return esPercentileValues(vals)
	}
	// stats / extended_stats: several numbers under one name.
	out := map[string]float64{}
	for _, k := range []string{"count", "min", "max", "avg", "sum"} {
		if f, ok := agg[k].(float64); ok {
			out[k] = f
		}
	}
	if len(out) > 0 {
		return out, true
	}
	return nil, false
}

// esPercentileValues reads a percentiles aggregation's results, keyed by the
// percentile as Elasticsearch names it ("95.0"), which becomes the statistic label
// on the series. Both response forms are handled: keyed (the default,
// {"95.0": 1.5}) and keyed:false ([{"key": 95.0, "value": 1.5}]).
//
// A null value is a real answer — that percentile matched no documents — so it is
// skipped rather than reported as a shape we do not understand. All-null therefore
// returns an empty map, which reads the same as any other aggregation with no data.
func esPercentileValues(vals any) (map[string]float64, bool) {
	out := map[string]float64{}
	switch v := vals.(type) {
	case map[string]any:
		for percentile, value := range v {
			if f, ok := value.(float64); ok {
				out[percentile] = f
			}
		}
	case []any:
		for _, entry := range v {
			e, ok := entry.(map[string]any)
			if !ok {
				return nil, false
			}
			key, keyOK := e["key"].(float64)
			value, valueOK := e["value"].(float64)
			if keyOK && valueOK {
				out[strconv.FormatFloat(key, 'f', -1, 64)] = value
			}
		}
	default:
		return nil, false
	}
	return out, true
}

// esSeriesPoint is one (labels, value) pair extracted from a single document.
type esSeriesPoint struct {
	Labels map[string]string
	Value  float64
}

// esDatasetParsers maps a data-stream dataset to the extractor for its shape.
//
// Adding a source is an entry here plus its parser — not another shape guess
// appended to the if-chain in parseESMetricsHitsWithStats. A dataset absent from
// this map falls through to that chain unchanged, so existing callers are
// unaffected. A parser returns ok=false when the document does not match the
// shape its dataset implies, which also falls through rather than dropping.
var esDatasetParsers = map[string]func(src map[string]any) (points []esSeriesPoint, ts int64, ok bool){
	"aws.cloudwatch_metrics": awsCloudwatchMetricsetSeries,
}

// esDatasetLabelFields maps a label a dataset parser emits to the document field
// it came from, for parsers whose labels are not field paths. Labels stay short
// because dashboards, alerts and rightsizing store label keys; the mapping goes
// to the caller in a note so a follow-up query filters on the real field (#39201).
var esDatasetLabelFields = map[string]func(label string) string{
	"aws.cloudwatch_metrics": func(label string) string {
		switch label {
		case "__name__":
			return "metricset.metric_name"
		case "unit":
			return "metricset.unit"
		case "statistic":
			return "metricset.value.max / metricset.value.min / metricset.value.sum ÷ metricset.value.count (avg)"
		default:
			return "metricset.dimensions." + label
		}
	},
}

// esLabelFieldsNote lists each short label's source field, sorted, or "" when
// no parser with short labels contributed.
func esLabelFieldsNote(fields map[string]string) string {
	if len(fields) == 0 {
		return ""
	}
	labels := make([]string, 0, len(fields))
	for l := range fields {
		labels = append(labels, l)
	}
	sort.Strings(labels)
	parts := make([]string, 0, len(labels))
	for _, l := range labels {
		parts = append(parts, l+" = "+fields[l])
	}
	return "The aws.cloudwatch_metrics series use short labels; to filter or group, use these document fields: " + strings.Join(parts, "; ") + "."
}

// awsCloudwatchMetricsetSeries reads the Elastic AWS "cloudwatch_metrics" shape:
//
//	metricset: {metric_name, dimensions{...}, unit, timestamp,
//	            value{count, max, min, sum}}
//
// Two details that a scalar-value assumption gets wrong:
//
// CloudWatch metric streams deliver a StatisticSet per period, not a single reading,
// so one document yields three series — avg (sum/count), max and min — separated by a
// `statistic` label. Collapsing to one loses the peak, which is the number that
// matters on saturation metrics like CPUUtilization.
//
// `metricset.timestamp` is when the metric was observed; `@timestamp` is when it was
// ingested, ~3 minutes later on sampled documents. Charting on `@timestamp` buckets
// every metric of one ingest batch onto the same instant.
//
// The same metric arrives at several dimension granularities (DBInstanceIdentifier,
// DBClusterIdentifier+Role, EngineName, DatabaseClass). Each dimension set is its own
// series; callers must filter by dimension or they will double count.
func awsCloudwatchMetricsetSeries(src map[string]any) ([]esSeriesPoint, int64, bool) {
	ms, ok := src["metricset"].(map[string]any)
	if !ok {
		return nil, 0, false
	}
	name, _ := ms["metric_name"].(string)
	if name == "" {
		return nil, 0, false
	}

	base := map[string]string{"__name__": name}
	// "None" is CloudWatch's placeholder for dimensionless metrics; carrying it as a
	// label would just add a constant that distinguishes no two series.
	if unit, _ := ms["unit"].(string); unit != "" && unit != "None" {
		base["unit"] = unit
	}
	if dims, ok := ms["dimensions"].(map[string]any); ok {
		for k, v := range dims {
			// Dimensions are part of a series' identity, so a non-string value is
			// still rendered rather than dropped — dropping one would merge two
			// distinct series and misreport both. A null dimension is absent,
			// though, and must not become the literal string "<nil>".
			switch dv := v.(type) {
			case string:
				base[k] = dv
			case nil:
			default:
				base[k] = fmt.Sprintf("%v", dv)
			}
		}
	}

	var ts int64
	if tsStr, _ := ms["timestamp"].(string); tsStr != "" {
		if t, err := time.Parse(time.RFC3339Nano, tsStr); err == nil {
			ts = t.Unix()
		}
	}

	point := func(statistic string, val float64) esSeriesPoint {
		labels := make(map[string]string, len(base)+1)
		for k, v := range base {
			labels[k] = v
		}
		if statistic != "" {
			labels["statistic"] = statistic
		}
		return esSeriesPoint{Labels: labels, Value: val}
	}

	// Scalar form: some streams emit a plain number rather than a StatisticSet.
	if v, ok := ms["value"].(float64); ok {
		return []esSeriesPoint{point("", v)}, ts, true
	}

	stat, ok := ms["value"].(map[string]any)
	if !ok {
		return nil, 0, false
	}
	sum, hasSum := stat["sum"].(float64)
	count, hasCount := stat["count"].(float64)
	maxVal, hasMax := stat["max"].(float64)
	minVal, hasMin := stat["min"].(float64)

	points := make([]esSeriesPoint, 0, 4)
	// count is the number of raw samples folded into the period; a zero count is a
	// period with no observation, not an average of zero.
	if hasSum && hasCount && count > 0 {
		points = append(points, point("avg", sum/count))
	}
	if hasMax {
		points = append(points, point("max", maxVal))
	}
	if hasMin {
		points = append(points, point("min", minVal))
	}
	// sum is the meaningful statistic for Count-unit metrics — Deadlocks,
	// Aurora_pq_request_attempted, AuroraNumOomRecoveryTriggered are all in one
	// customer's live sample. Emitting only avg/max/min made "how many deadlocks in
	// the last hour" unanswerable, and worse, answerable wrongly: {count:2, sum:5}
	// renders as avg 2.5, a plausible number that means nothing.
	if hasSum {
		points = append(points, point("sum", sum))
	}
	if len(points) == 0 {
		return nil, 0, false
	}
	return points, ts, true
}

// beatsLabelSkip are `kubernetes.*` subtrees that are constant per pod, node or
// namespace and repeated on every single document. They would bloat every
// series' label set without distinguishing any two series; the log pipeline
// drops the same ones for the same reason.
var beatsLabelSkip = []string{
	"kubernetes.labels.",
	"kubernetes.annotations.",
	"kubernetes.namespace_labels.",
	"kubernetes.node.labels.",
}

// esGenericTruncationNote describes which bound bit, for the caller to pass on.
// esTermsTruncationNote states that a terms aggregation left buckets out, which is
// invisible in the response itself: the series that came back look like the whole
// answer. Callers that group by pod are the reason it matters — a workload with more
// pods than the terms size would silently lose some.
func esTermsTruncationNote(docsDropped int) string {
	if docsDropped <= 0 {
		return ""
	}
	return fmt.Sprintf("Truncated: a terms aggregation left out buckets covering %d document(s). "+
		"Raise its `size` or narrow the query to see the rest.", docsDropped)
}

// esJoinNotes joins the non-empty notes with a space, so a result carrying two
// truncation reasons states both.
func esJoinNotes(notes ...string) string {
	present := make([]string, 0, len(notes))
	for _, n := range notes {
		if n != "" {
			present = append(present, n)
		}
	}
	return strings.Join(present, " ")
}

func esGenericTruncationNote(leafDocs int, seriesCapped bool) string {
	switch {
	case leafDocs > 0 && seriesCapped:
		return fmt.Sprintf("Truncated: %d series (cap %d), and %d document(s) had more than %d numeric fields. "+
			"Narrow the query or name the fields you need.",
			esGenericMaxSeries, esGenericMaxSeries, leafDocs, esGenericMaxLeavesPerDoc)
	case seriesCapped:
		return fmt.Sprintf("Truncated to %d series. Narrow the query to see the rest.", esGenericMaxSeries)
	case leafDocs > 0:
		return fmt.Sprintf("%d document(s) carried more than %d numeric fields; only the first %d by name were read. "+
			"Name the fields you need to see the others.",
			leafDocs, esGenericMaxLeavesPerDoc, esGenericMaxLeavesPerDoc)
	}
	return ""
}

// esLooksLikeTimestamp reports whether a string is an RFC3339 instant.
//
// Shape-checked before parsing: this runs on every string leaf of every document, and
// the overwhelming majority are names, versions and identifiers that would fail the
// parse anyway.
func esLooksLikeTimestamp(v string) bool {
	if len(v) < 20 || len(v) > 35 || !strings.Contains(v, "T") {
		return false
	}
	_, err := time.Parse(time.RFC3339, v)
	return err == nil
}

// esGenericMaxLeavesPerDoc and esGenericMaxSeries bound the generic reader.
//
// It emits one series per numeric leaf, labelled from every string leaf, for every
// document in a response — and `size` defaults to 10,000. On a shape carrying a
// per-document string (a request id, a trace id) that is one series per document with
// a large label map, which is the same unbounded-work failure as the label-values
// blow-up. The dataset-registry and Beats paths are not capped: their shapes are known
// and their leaf counts are not open-ended.
//
// Truncation is always reported. Silently returning a subset would recreate, one level
// up, the "you were given less than exists and not told" defect this path exists to
// remove.
const (
	esGenericMaxLeavesPerDoc = 250
	esGenericMaxSeries       = 5000
)

// genericMetricSkip are top-level branches that describe a document rather than
// measure anything. Walking them would emit series for log offsets, event durations
// and agent metadata alongside the real metrics.
// genericMetricSkip are top-level branches dropped as document metadata.
//
// `agent` stays on the list despite carrying a useful agent.name: it also carries
// agent.id and agent.ephemeral_id, which change per agent and per restart, and no
// value-based rule catches a UUID the way esLooksLikeTimestamp catches an instant.
// `data_stream` came off it — see below.
var genericMetricSkip = map[string]bool{
	"@timestamp":    true,
	"@version":      true,
	"time":          true,
	"timestamp":     true,
	"datetime":      true,
	"tags":          true,
	"ecs":           true,
	"agent":         true,
	"elastic_agent": true,
	"log":           true,
	"stream":        true,
	"input":         true,
	"error":         true,
}

// genericLabelSkip are path fragments whose leaves are per-resource constants. They
// are labels at best and repeated on every document, so they bloat every series'
// label set without distinguishing any two — the same reason beatsLabelSkip exists.
var genericLabelSkip = []string{"labels", "annotations", "namespace_labels"}

// genericNumericLeafSeries is the last resort before a document is dropped: walk the
// whole `_source` and treat every numeric leaf as a metric keyed by its dotted path,
// every string leaf as a label.
//
// It exists so an unrecognised shape degrades to "here is what we found" instead of
// "0", which is indistinguishable from an idle database and is what sent one
// investigation to the wrong AWS account. It is deliberately the LAST branch: a
// registered dataset parser produces better names, correct statistics and the right
// timestamp, and this one produces none of that. A non-zero fallback count in the
// logs is the signal that a shape has earned a real parser.
// genericNumericLeafSeries extracts every numeric leaf of a document as a metric and
// every string leaf as a label. Truncated reports whether the per-document leaf cap
// was reached, so the caller can say so rather than quietly return a subset.
func genericNumericLeafSeries(src map[string]any) (labels map[string]string, values map[string]float64, truncated bool) {
	labels = map[string]string{}
	values = map[string]float64{}
	walkGenericLeaves(src, "", labels, values)
	if len(values) > esGenericMaxLeavesPerDoc {
		// Deterministic subset: sorted by path, so the same document always yields
		// the same metrics and a caller diffing two responses sees real change.
		names := make([]string, 0, len(values))
		for n := range values {
			names = append(names, n)
		}
		sort.Strings(names)
		capped := make(map[string]float64, esGenericMaxLeavesPerDoc)
		for _, n := range names[:esGenericMaxLeavesPerDoc] {
			capped[n] = values[n]
		}
		return labels, capped, true
	}
	return labels, values, false
}

// walkGenericLeaves is the recursive half of genericNumericLeafSeries, at package
// level rather than a closure inside it: a self-referencing closure cannot be stack
// allocated, and this runs once per document — 10,000 allocations on a full response
// for a context that never varies.
//
// An empty path marks the document root, where the branches that describe the document
// rather than measure anything are dropped.
func walkGenericLeaves(node map[string]any, path string, labels map[string]string, values map[string]float64) {
	atRoot := path == ""
	for k, v := range node {
		// Elasticsearch's own document fields are underscore-prefixed. _doc_count
		// rides along on aggregated documents (APM rollups carry one per bucket) and
		// is bookkeeping, not something anyone asked to measure.
		if atRoot && (genericMetricSkip[k] || strings.HasPrefix(k, "_")) {
			continue
		}
		p := k
		if !atRoot {
			p = path + "." + k
		}
		switch tv := v.(type) {
		case map[string]any:
			// An Elasticsearch histogram is an object, not a leaf: {values, counts}.
			// Recognising it here rather than recursing keeps the paired arrays
			// together, which is the only way the numbers mean anything.
			if hist, ok := esHistogramValues(tv); ok {
				for stat, n := range hist {
					values[p+"."+stat] = n
				}
				continue
			}
			walkGenericLeaves(tv, p, labels, values)
		case float64:
			values[p] = tv
		case []any:
			for stat, n := range esNumericArrayStats(tv) {
				values[p+"."+stat] = n
			}
		case string:
			// A timestamp-valued string is unique per document, so as a label it
			// would put every document in its own series — the cardinality blow-up
			// the skip list was over-reaching to prevent. Dropping them by VALUE
			// rather than by field name is what lets whole branches stay in: `event`
			// holds event.ingested (a timestamp, dropped here) alongside
			// event.success_count (a real APM measurement that used to go with it).
			if !containsLabelSkip(p, genericLabelSkip) && !esLooksLikeTimestamp(tv) {
				labels[p] = tv
			}
		}
	}
}

// esHistogramValues reduces an Elasticsearch `histogram` field to scalars.
//
// The type is {"values": [...bucket centres...], "counts": [...frequencies...]} — two
// parallel arrays that only mean something together. It is a datatype, not a vendor
// schema: APM stores transaction latency this way, and so does anything else using a
// histogram field. Skipping it, as the walk did, silently discarded the single most
// useful metric an APM deployment produces.
//
// Reduced to a count, a sum and a weighted average rather than expanded per bucket:
// a bucket-per-series would multiply cardinality by the bucket count for a shape we
// have no name for, and an average is what a caller asking "how slow is it" wants.
// Returns false for anything that is not the paired-array form.
func esHistogramValues(node map[string]any) (map[string]float64, bool) {
	rawValues, hasValues := node["values"].([]any)
	rawCounts, hasCounts := node["counts"].([]any)
	if !hasValues || !hasCounts || len(rawValues) != len(rawCounts) || len(rawValues) == 0 {
		return nil, false
	}

	var totalCount, weighted float64
	for i := range rawValues {
		centre, okV := rawValues[i].(float64)
		count, okC := rawCounts[i].(float64)
		if !okV || !okC {
			return nil, false
		}
		totalCount += count
		weighted += centre * count
	}
	if totalCount == 0 {
		// A histogram with no observations. Real, and not an average of zero.
		return map[string]float64{"count": 0}, true
	}
	return map[string]float64{
		"count": totalCount,
		"sum":   weighted,
		"avg":   weighted / totalCount,
	}, true
}

// esNumericArrayStats reduces an array of numbers to scalars.
//
// Arrays were skipped entirely, so any metric stored as a list produced nothing at
// all. One series per element is not an option — the index carries no meaning and the
// element count varies per document — so the array is summarised. Non-numeric arrays
// (tags, ip addresses) yield nothing, which is correct: they are not measurements.
func esNumericArrayStats(arr []any) map[string]float64 {
	var sum, minV, maxV float64
	var count int
	for _, item := range arr {
		f, ok := item.(float64)
		if !ok {
			continue
		}
		if count == 0 {
			minV, maxV = f, f
		} else if f < minV {
			minV = f
		} else if f > maxV {
			maxV = f
		}
		sum += f
		count++
	}
	if count == 0 {
		// Not a numeric array — tags, ip addresses. nil rather than an empty map:
		// this is the common case on a document full of string arrays, and it
		// should cost nothing.
		return nil
	}
	return map[string]float64{
		"count": float64(count),
		"sum":   sum,
		"min":   minV,
		"max":   maxV,
		"avg":   sum / float64(count),
	}
}

// containsLabelSkip reports whether any skip name appears in p as a whole path
// segment.
//
// It walks p segment by segment rather than testing decorated substrings. Two
// reasons, in order:
//
// Correctness. Substring tests over "."+skip / skip+"." misfire on names that
// merely contain a skip word — `strings.Contains("my_labels.value", "labels.")`
// is true, so that path would be dropped as a constant when it is a real label.
// The form this replaced had the mirror-image bug: it matched only ".labels.",
// so a root `labels` map ("labels.app", no leading dot) was never skipped and
// every top-level label became a series label.
//
// Allocation. Comparing segments needs no concatenation, so this allocates
// nothing per call — it runs once per string leaf per document, and a 10k-hit
// response is millions of calls.
func containsLabelSkip(p string, skips []string) bool {
	for len(p) > 0 {
		segment := p
		if i := strings.IndexByte(p, '.'); i >= 0 {
			segment, p = p[:i], p[i+1:]
		} else {
			p = ""
		}
		for _, skip := range skips {
			if segment == skip {
				return true
			}
		}
	}
	return false
}

// beatsMetricSeries splits a Metricbeat document's `kubernetes` subtree into
// numeric leaves (one metric apiece, keyed by full dotted path) and string
// leaves (labels).
//
// Metricbeat encodes a metric's identity in its field path and carries no
// name/value pair: `kubernetes.pod.cpu.usage.nanocores` IS the metric name, and
// one document holds ~16 of them. All are emitted; callers narrow to a single
// metric with `_source` filtering on the query, which is the only selector the
// request contract offers today (`metric_name` is consumed as the ES index).
func beatsMetricSeries(src map[string]any) (labels map[string]string, values map[string]float64) {
	labels = map[string]string{}
	values = map[string]float64{}

	root, ok := src["kubernetes"].(map[string]any)
	if !ok {
		return labels, values
	}

	var walk func(node map[string]any, path string)
	walk = func(node map[string]any, path string) {
		for k, v := range node {
			p := path + "." + k
			switch tv := v.(type) {
			case map[string]any:
				walk(tv, p)
			case float64:
				values[p] = tv
			case string:
				if !hasAnyPrefix(p, beatsLabelSkip) {
					labels[p] = tv
				}
			}
		}
	}
	walk(root, "kubernetes")

	return labels, values
}

func hasAnyPrefix(s string, prefixes []string) bool {
	for _, p := range prefixes {
		if strings.HasPrefix(s, p) {
			return true
		}
	}
	return false
}

// parseESMetricsHits parses an ES search response into []Result grouped by label set.
// Each unique combination of metric name + attributes becomes one Result with
// collected timestamps (epoch seconds) and values.
// esParseStats is what the extractor observed, so callers can tell "nothing matched"
// from "documents matched but nothing was extractable from them". These numbers were
// already computed for the log lines below; they were simply never returned.
type esParseStats struct {
	DocsMatched  int64
	HitsReturned int
	SeriesParsed int
	// Drop counters and the first document's field list. These were already computed
	// for the log lines below but never returned, so a caller seeing zero series had
	// to guess why — and the fixed note it got guessed wrong (see esNoSeriesNote).
	DroppedNoTimestamp int
	DroppedNoValue     int
	SampleSourceFields []string
	// GenericTruncation is non-empty when a bound on the generic reader bit. The
	// caller states it: a capped result that does not say it is capped reads as the
	// complete answer, which is the defect this whole path exists to remove.
	GenericTruncation string
	// TotalIsLowerBound is hits.total.relation == "gte": more documents matched
	// than DocsMatched says. FirstTs/LastTs bound the parsed points (epoch s).
	TotalIsLowerBound bool
	FirstTs, LastTs   int64
	// HasAggregations: the response carried an aggregations section.
	HasAggregations bool
	// LabelFields maps short series labels to the document fields they came from
	// (see esDatasetLabelFields); empty when every label is already a field path.
	LabelFields map[string]string
}

func parseESMetricsHits(bodyBytes []byte) ([]Result, error) {
	res, _, err := parseESMetricsHitsWithStats(bodyBytes, 0)
	return res, err
}

// parseESMetricsHitsWithStats decodes an ES _search response into series.
//
// queryEndMs stamps aggregation results that carry no time bucket of their own
// (a bare `terms` agg is a single reading over the query window). Pass 0 when
// there is no window; the current time is used.
func parseESMetricsHitsWithStats(bodyBytes []byte, queryEndMs int64) ([]Result, esParseStats, error) {
	termsDocsDropped := 0
	var esResp struct {
		Hits struct {
			Hits []struct {
				// Index is the data-stream backing index the hit came from. It is
				// decoded because the index NAME declares the document's shape
				// (see esIndexDataset) and, unlike the in-document identity fields,
				// no `_source` projection can strip it.
				Index  string         `json:"_index"`
				Source map[string]any `json:"_source"`
			} `json:"hits"`
		} `json:"hits"`
		// Aggregations was absent from this struct, so encoding/json dropped it as an
		// unknown key: Elasticsearch computed the aggregation, returned it, and the
		// caller was told `total_series: 0`. An agent that reached for the only
		// strategy that scales — one terms aggregation instead of 10k raw documents —
		// got nothing back and fell into fetch-and-truncate.
		Aggregations map[string]any `json:"aggregations"`
	}
	if err := json.Unmarshal(bodyBytes, &esResp); err != nil {
		return nil, esParseStats{}, err
	}

	type seriesData struct {
		metric     map[string]string
		timestamps []int64
		values     []float64
	}

	groups := make(map[string]*seriesData)
	var groupOrder []string

	// add appends one datapoint to the series identified by labels.
	add := func(labels map[string]string, ts int64, val float64) {
		keyBytes, _ := json.Marshal(labels)
		key := string(keyBytes)
		if _, exists := groups[key]; !exists {
			groups[key] = &seriesData{metric: labels}
			groupOrder = append(groupOrder, key)
		}
		groups[key].timestamps = append(groups[key].timestamps, ts)
		groups[key].values = append(groups[key].values, val)
	}

	// Drop counters — an empty metrics result carries no error, so without these
	// "matched nothing" and "matched but every hit was discarded" are the same
	// observation. Tracked per reason so the log names which shape assumption failed.
	var droppedNoTimestamp, droppedNonNumericValue int
	labelFields := map[string]string{}
	// fallbackHits counts documents only the generic numeric-leaf walk could read.
	// A non-zero count names a shape that deserves an esDatasetParsers entry.
	var fallbackHits int
	// genericLeavesTruncated and genericSeriesTruncated record where a bound bit, so
	// a capped result can say so instead of looking like the whole answer.
	var genericLeavesTruncated int
	var genericSeriesTruncated bool
	sampleTimestamp := ""

	for _, hit := range esResp.Hits.Hits {
		src := hit.Source

		// Parse ISO timestamp to epoch seconds (time, else @timestamp).
		timeStr, _ := src["time"].(string)
		if timeStr == "" {
			timeStr, _ = src["@timestamp"].(string)
		}
		t, err := time.Parse(time.RFC3339Nano, timeStr)
		if err != nil {
			// Record the raw value and its Go type once: a JSON number, or the
			// epoch-millis string OTel-native indices use, fails the .(string)
			// assertion or RFC3339Nano and lands here for every hit in the response.
			if sampleTimestamp == "" {
				raw, exists := src["time"]
				if !exists {
					raw = src["@timestamp"]
				}
				sampleTimestamp = fmt.Sprintf("%T(%v)", raw, raw)
			}
			droppedNoTimestamp++
			continue
		}
		ts := t.Unix()

		// Dataset-declared shape first: the index name states what this document is
		// (see esIndexDataset), so no body sniffing is needed and a `_source`
		// projection cannot hide it. Datasets with no registered parser — and
		// documents that do not match the shape their dataset implies — fall through
		// to the detection chain below unchanged.
		if dataset := esIndexDataset(hit.Index); dataset != "" {
			if parse, known := esDatasetParsers[dataset]; known {
				if points, datasetTs, matched := parse(src); matched {
					// The shape carries its own observation time; the generic `ts` above
					// is the ingest time for these documents.
					if datasetTs > 0 {
						ts = datasetTs
					}
					fieldOf := esDatasetLabelFields[dataset]
					for _, pt := range points {
						add(pt.Labels, ts, pt.Value)
						if fieldOf != nil {
							for l := range pt.Labels {
								if _, seen := labelFields[l]; !seen {
									labelFields[l] = fieldOf(l)
								}
							}
						}
					}
					continue
				}
			}
		}

		// OTel-native mapping (mapping.mode: otel): each doc keys its metrics by
		// name under "metrics" and carries dimensions under resource.attributes.
		// One doc can hold several metrics sharing the same labels+timestamp, so
		// emit a series per metric name.
		if metricsMap, ok := src["metrics"].(map[string]any); ok && len(metricsMap) > 0 {
			base := otelMetricLabels(src)
			for name, raw := range metricsMap {
				val, ok := raw.(float64)
				if !ok {
					droppedNonNumericValue++
					continue
				}
				labels := make(map[string]string, len(base)+1)
				for k, v := range base {
					labels[k] = v
				}
				labels["__name__"] = name
				add(labels, ts, val)
			}
			continue
		}

		// Legacy flat shape: {name, value|sum|count, attributes}.
		name, _ := src["name"].(string)
		var val float64
		var haveVal bool
		if v, ok := src["value"].(float64); ok {
			val, haveVal = v, true
		} else if v, ok := src["sum"].(float64); ok {
			val, haveVal = v, true
		} else if v, ok := src["count"].(float64); ok {
			val, haveVal = v, true
		}

		if !haveVal {
			// Beats (Metricbeat) shape: no name/value pair anywhere — every value
			// is a numeric leaf nested under `kubernetes.*`, and the metric's
			// identity IS its field path. Emit one series per leaf; narrow to a
			// single metric with `_source` filtering on the query.
			//
			// Dispatch is by shape, not by shipper. Keying off `metricset.name` or
			// `agent.type` looks tempting but breaks twice: `_source` filtering
			// strips those fields (so the documented way to select one metric would
			// disable detection), and a Beat emitting a reshaped name/value document
			// would be stolen from the flat branch below.
			labels, values := beatsMetricSeries(src)
			if len(values) == 0 {
				// Catch-all: no known shape matched, so walk the document for numeric
				// leaves rather than dropping it. The logs path has done this since
				// sourceAsMessage ("render the whole _source ... instead of silently
				// returning nothing"); metrics did not, and every shape we had not
				// met returned zero — 84,478 documents discarded in 19 minutes on
				// 2026-08-26, read by the agent as "this database has no data".
				//
				// Generic names ("system.cpu.total.pct") are worse than a purpose-built
				// parser's, which is why esDatasetParsers is still the first choice.
				// They are enormously better than nothing: the caller can see what
				// exists and say so.
				//
				// On by default, and previously behind a flag that was never enabled
				// anywhere. The flag protected nothing: this branch is reached only
				// after the dataset registry, the OTel branch, the flat name/value
				// branch and the Beats branch have all produced nothing for THIS
				// document, so it can only add series where we currently return zero
				// — it cannot alter one we already produce. Off, it meant shipping
				// "a shape we have not met means you have no data" as the default,
				// which is the defect this whole path exists to remove. Growth is
				// bounded by esGenericMaxLeavesPerDoc / esGenericMaxSeries instead,
				// which is the protection that was actually needed.
				var leafTruncated bool
				labels, values, leafTruncated = genericNumericLeafSeries(src)
				if leafTruncated {
					genericLeavesTruncated++
				}
				if len(values) == 0 {
					// Genuinely no number anywhere. Falling through would append a
					// datapoint of 0 — indistinguishable from a real zero reading — so
					// an unknown shape rendered as a flat zero line with no error
					// anywhere, and dropped_non_numeric_value stayed 0 while the log
					// said "parsed". A value key that *is* present and holds 0 keeps
					// haveVal=true and never reaches here.
					droppedNonNumericValue++
					continue
				}
				fallbackHits++
			}
			// Map iteration order is random; sort so series order is stable.
			names := make([]string, 0, len(values))
			for n := range values {
				names = append(names, n)
			}
			sort.Strings(names)
			for _, n := range names {
				m := make(map[string]string, len(labels)+1)
				for k, v := range labels {
					m[k] = v
				}
				m["__name__"] = n
				add(m, ts, values[n])
			}
			continue
		}

		labels := map[string]string{}
		if name != "" {
			labels["__name__"] = name
		}
		if attrs, ok := src["attributes"].(map[string]any); ok {
			for k, v := range attrs {
				labels[k] = fmt.Sprintf("%v", v)
			}
		}
		add(labels, ts, val)
	}

	returned := len(esResp.Hits.Hits)
	switch {
	case returned == 0:
		slog.Info("ES metrics query: matched no documents",
			"matched", esHitsTotal(string(bodyBytes)), "returned", 0,
			"hint", "index or the time filter (`time` OR `@timestamp`) excludes everything; label-values aggregate with no time bound, which is why they still return data")
	case len(groups) == 0:
		slog.Warn("ES metrics query: no series parsed from hits",
			"matched", esHitsTotal(string(bodyBytes)), "returned", returned,
			"dropped_unparseable_timestamp", droppedNoTimestamp,
			"dropped_non_numeric_value", droppedNonNumericValue,
			"sample_timestamp", sampleTimestamp,
			"sample_source_fields", esSourceFieldNames(esResp.Hits.Hits[0].Source),
			"sample_index", esResp.Hits.Hits[0].Index,
			"sample_dataset", esIndexDataset(esResp.Hits.Hits[0].Index),
			"hint", "timestamps must be an RFC3339 string at `time` or `@timestamp`; values at metrics.<name>, name+value|sum|count, numeric leaves under kubernetes.* (Metricbeat), or a dataset registered in esDatasetParsers")
	default:
		slog.Info("ES metrics query: parsed hits",
			"matched", esHitsTotal(string(bodyBytes)), "returned", returned, "series", len(groups),
			"dropped_unparseable_timestamp", droppedNoTimestamp,
			"dropped_non_numeric_value", droppedNonNumericValue,
			"generic_fallback_hits", fallbackHits)
	}
	// A shape only the generic walk could read is one esDatasetParsers should own:
	// the caller gets dotted-path names and no statistics until it does. Logged at
	// WARN with the field list so the shape is identifiable from the log alone.
	if fallbackHits > 0 && returned > 0 {
		slog.Warn("ES metrics query: shape read by generic fallback",
			"hits", fallbackHits, "returned", returned,
			"sample_index", esResp.Hits.Hits[0].Index,
			"sample_dataset", esIndexDataset(esResp.Hits.Hits[0].Index),
			"sample_source_fields", esSourceFieldNames(esResp.Hits.Hits[0].Source),
			"hint", "add a parser for this dataset to esDatasetParsers for real metric names, statistics and observation timestamps")
	}

	results := make([]Result, 0, len(groups))
	for _, key := range groupOrder {
		g := groups[key]
		// Co-sort timestamps and values together
		indices := make([]int, len(g.timestamps))
		for i := range indices {
			indices[i] = i
		}
		sort.Slice(indices, func(i, j int) bool {
			return g.timestamps[indices[i]] < g.timestamps[indices[j]]
		})
		sortedTs := make([]int64, len(indices))
		sortedVals := make([]float64, len(indices))
		for i, idx := range indices {
			sortedTs[i] = g.timestamps[idx]
			sortedVals[i] = g.values[idx]
		}
		results = append(results, Result{
			Metric:     g.metric,
			Timestamps: sortedTs,
			Values:     sortedVals,
		})
	}

	// Aggregations, if any. A size:0 aggregation query has no hits by design, so
	// without this the response looks identical to "matched nothing".
	if len(esResp.Aggregations) > 0 {
		aggResults, aggTermsDropped, aggErr := parseESAggregations(esResp.Aggregations, queryEndMs)
		termsDocsDropped += aggTermsDropped
		results = append(aggResults, results...)
		if aggErr != nil {
			// Surface it: an aggregation we executed and could not read is our defect,
			// and returning an empty result instead would repeat the failure this
			// whole path exists to end. Any series we DID read are still returned.
			return results, esParseStats{
				DocsMatched:  esHitsTotal(string(bodyBytes)),
				HitsReturned: returned,
				SeriesParsed: len(results),
			}, aggErr
		}
	}

	// Total-series bound. The per-document cap limits one document; a response of
	// 10,000 documents each contributing distinct label sets is the other half.
	if len(results) > esGenericMaxSeries && fallbackHits > 0 {
		results = results[:esGenericMaxSeries]
		genericSeriesTruncated = true
	}

	var sampleFields []string
	if returned > 0 {
		sampleFields = esSourceFieldNames(esResp.Hits.Hits[0].Source)
	}
	var firstTs, lastTs int64
	for _, r := range results {
		for _, ts := range r.Timestamps {
			if firstTs == 0 || ts < firstTs {
				firstTs = ts
			}
			if ts > lastTs {
				lastTs = ts
			}
		}
	}
	return results, esParseStats{
		TotalIsLowerBound:  esHitsTotalIsLowerBound(string(bodyBytes)),
		HasAggregations:    len(esResp.Aggregations) > 0,
		FirstTs:            firstTs,
		LastTs:             lastTs,
		DocsMatched:        esHitsTotal(string(bodyBytes)),
		HitsReturned:       returned,
		SeriesParsed:       len(results),
		DroppedNoTimestamp: droppedNoTimestamp,
		DroppedNoValue:     droppedNonNumericValue,
		SampleSourceFields: sampleFields,
		GenericTruncation:  esJoinNotes(esGenericTruncationNote(genericLeavesTruncated, genericSeriesTruncated), esTermsTruncationNote(termsDocsDropped)),
		LabelFields:        labelFields,
	}, nil
}

// fetchESMetricUtilisation executes utilisation queries against Elasticsearch.
// Documents follow the OTLP/Data-Prepper schema produced by kubeletstatsreceiver:
//
//	{name, time|@timestamp, value, attributes:{metric:{attributes:{namespace,pod,container,...}},
//	 resource:{attributes:{k8s@namespace@name, k8s@pod@name, k8s@node@name, ...}}}}
//
// Abstract metric keys (cpu_real, mem_real, …) are mapped to OTLP names via esOtlpMetricName.
// Index is resolved: req.Request["metric_index"] → cfg.MetricsIndex → "metrics-*".
func fetchESMetricUtilisation(ctx *security.RequestContext, req GetUtilisationTrendRequest, meta RequestMetadata) (OutputMetricQuery, error) {
	cfg, err := GetElasticsearchConfig(ctx, req.AccountId)
	if err != nil {
		return OutputMetricQuery{}, err
	}

	index := "metrics-*"
	if idx, ok := req.Request["metric_index"].(string); ok && idx != "" {
		index = idx
	} else if cfg.MetricsIndex != "" {
		index = cfg.MetricsIndex
	}

	scope := esUtilisationScope(meta)
	stepSec := esUtilStepSeconds(meta, req.StartTime, req.EndTime)

	// One request per metric key, run concurrently. They were sequential, and on a
	// real cluster each takes ~250ms, so the fourteen keys the utilisation panel asks
	// for cost ~3.5s of round-trips before the page can draw anything. The queries are
	// independent — separate keys, separate aggregations — so the only reason they
	// were serial was the loop.
	//
	// Bounded so a wide request cannot open an unbounded fan-out against a customer's
	// cluster; the panel asks for fourteen, and esUtilisationConcurrency keeps that to
	// a couple of waves.
	results := make([]QueryResult, len(meta.RequestedMetrics))
	var wg sync.WaitGroup
	sem := make(chan struct{}, esUtilisationConcurrency)

	// Keys that resolve to the same candidate sources produce byte-identical search
	// bodies and differ only in which reduction they read back — cpu_real, p50_cpu,
	// p90_cpu and max_usage_cpu are one query, not four. Group them so each distinct
	// search is issued once. On the panel's fourteen keys this is six searches.
	groups := map[string]*esUtilQueryGroup{}
	var groupOrder []string
	plans := make([]esUtilMetric, len(meta.RequestedMetrics))

	// Every plan is resolved before any body is rendered, because the pod join below has
	// to run first: it fills meta.NodePods, which changes the filters those bodies carry.
	// Rendering first and joining second would silently produce the pre-join queries.
	resolved := make([]bool, len(meta.RequestedMetrics))
	for idx, metricKey := range meta.RequestedMetrics {
		plan, ok := esUtilisationMetric(metricKey, scope, meta.ContainerName != "")
		if !ok {
			// No equivalent in any Elasticsearch layout. Say so: the old code returned
			// an empty payload here, which the caller could not tell apart from a
			// cluster that simply has no data for a metric we do support.
			results[idx] = QueryResult{
				QueryKey: metricKey,
				Payload:  []Result{},
				Note:     esUtilUnsupportedNote(metricKey, scope),
			}
			continue
		}
		plans[idx] = plan
		resolved[idx] = true
	}

	// One join for the whole request: node-scoped keys whose source carries no node
	// field (requests and limits, from state_container) are narrowed by the pods on the
	// node instead. Done once here rather than per key, and only when a candidate needs it.
	if esScopeNeedsPodJoin(plans, meta, scope) {
		pods, truncated, joinErr := esPodsOnNode(ctx, cfg, index, meta, req.StartTime, req.EndTime)
		switch {
		case joinErr != nil:
			// NodePods stays empty, which leaves those sources unusable at this scope —
			// the affected lines stay absent rather than showing the cluster total.
			ctx.GetLogger().Warn("ES utilisation: node pod join failed; node-less sources omitted",
				"node", meta.NodeName, "err", joinErr)
		case truncated:
			// A short pod list under-counts the node without looking like it did.
			ctx.GetLogger().Warn("ES utilisation: node pod list truncated by terms cap",
				"node", meta.NodeName, "cap", esUtilTermsSize, "pods", len(pods))
			meta.NodePods = pods
		default:
			meta.NodePods = pods
		}
	}

	for idx, metricKey := range meta.RequestedMetrics {
		if !resolved[idx] {
			continue
		}
		plan := plans[idx]

		// The grouping key is the rendered query itself, not a summary of the fields
		// that went into it. A hand-listed signature has to be updated every time
		// esMetricSource grows a field, and forgetting one groups two keys that need
		// different searches — they would then share a single response, and one of
		// them would be answered by the other's query. Keying on the bytes that will
		// actually be sent makes that impossible to get wrong. json.Marshal sorts map
		// keys, so equal bodies render to equal strings.
		body := buildESUtilisationAggQuery(plan, meta, scope, req.StartTime, req.EndTime, stepSec)
		rendered, marshalErr := json.Marshal(body)
		if marshalErr != nil {
			errStr := fmt.Sprintf("failed to marshal query for metric %s: %v", metricKey, marshalErr)
			results[idx] = QueryResult{QueryKey: metricKey, Error: &errStr}
			continue
		}
		sig := string(rendered)
		g, seen := groups[sig]
		if !seen {
			g = &esUtilQueryGroup{rendered: sig}
			groups[sig] = g
			groupOrder = append(groupOrder, sig)
		}
		g.members = append(g.members, idx)
	}

	for _, sig := range groupOrder {
		group := groups[sig]
		members := group.members
		// Every member rendered this identical body, so any one of them names it.
		plan := plans[members[0]]
		metricKey := meta.RequestedMetrics[members[0]]

		wg.Add(1)
		go func(group *esUtilQueryGroup, members []int, metricKey string, plan esUtilMetric) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			renderedQuery := group.rendered

			esURL := esIndexURL(cfg.Url, index, "_search")
			slog.Info("ES utilisation query", "index", index, "url", esURL,
				"metric", metricKey, "scope", scope, "sources", len(plan.Sources), "step_sec", stepSec,
				"start_ms", req.StartTime, "end_ms", req.EndTime)

			spec := esUtilSearchSpec{cfg: cfg, esURL: esURL, index: index, plan: plan, meta: meta, scope: scope,
				startMs: req.StartTime, endMs: req.EndTime}
			bodyBytes, sentQuery, searchErr := spec.search(stepSec)
			if sentQuery != "" {
				renderedQuery = sentQuery
			}
			if searchErr != nil {
				// An Elasticsearch error response reads as it always has; only a failure
				// to reach Elasticsearch at all names the metric.
				errStr := fmt.Sprintf("failed to query metric %s: %v", metricKey, searchErr)
				var statusErr *esStatusError
				if errors.As(searchErr, &statusErr) {
					errStr = searchErr.Error()
				}
				esUtilAssignError(results, meta.RequestedMetrics, members, renderedQuery, errStr)
				return
			}

			// Decode the envelope once; every member then reads it with its own
			// reduction rather than re-unmarshalling the same bytes per key.
			var aggResp esUtilAggResponse
			if unmarshalErr := json.Unmarshal(bodyBytes, &aggResp); unmarshalErr != nil {
				errStr := fmt.Sprintf("failed to parse ES response: %v", unmarshalErr)
				esUtilAssignError(results, meta.RequestedMetrics, members, renderedQuery, errStr)
				return
			}

			// One response, read once per member with that member's own reduction.
			for _, m := range members {
				memberPlan := plans[m]
				memberKey := meta.RequestedMetrics[m]
				out, parseErr := parseESUtilisationResponse(&aggResp, memberPlan, meta)
				if parseErr != nil {
					errStr := fmt.Sprintf("failed to parse ES response for metric %s: %v", memberKey, parseErr)
					results[m] = QueryResult{QueryKey: memberKey, Query: renderedQuery, Error: &errStr}
					continue
				}
				matched := out.DocsMatched
				qr := QueryResult{QueryKey: memberKey, Query: renderedQuery, Payload: out.Series, DocsMatched: &matched}
				switch {
				case len(out.Series) == 0:
					qr.Payload = []Result{}
					qr.Note = esUtilNoDataNote(memberPlan, matched)
					slog.Info("ES utilisation: no series", "metric", memberKey, "scope", scope, "docs_matched", matched)
				case out.TruncatedDocs > 0:
					// The cap dropped series from the sum, so the number reads low.
					// Say so on the result: logging it alone leaves a wrong figure
					// looking authoritative in the UI.
					field := memberPlan.Sources[out.SourceIdx].Field
					qr.Note = esUtilTruncatedNote(field, out.TruncatedDocs)
					slog.Warn("ES utilisation: series truncated by terms cap",
						"metric", memberKey, "scope", scope, "field", field,
						"cap", esUtilTermsSize, "dropped_docs", out.TruncatedDocs)
				default:
					slog.Info("ES utilisation: series resolved", "metric", memberKey, "scope", scope,
						"source", memberPlan.Sources[out.SourceIdx].Field, "points", len(out.Series[0].Values))
				}
				results[m] = qr
			}
		}(group, members, metricKey, plan)
	}
	wg.Wait()

	return OutputMetricQuery{Results: results}, nil
}

// esHitsTotalIsLowerBound reports hits.total.relation == "gte": Elasticsearch
// stopped counting (10,000 by default), so more documents matched.
func esHitsTotalIsLowerBound(rawJSON string) bool {
	var probe struct {
		Hits struct {
			Total struct {
				Relation string `json:"relation"`
			} `json:"total"`
		} `json:"hits"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &probe); err != nil {
		return false
	}
	return probe.Hits.Total.Relation == "gte"
}

// esDocCapNote says when a raw-document query read fewer documents than it
// matched, and which part of the requested window the series cover. Without it
// a 10,000-document slice of a 6 h window read as the whole window: 254 of 258
// capped results on dev carried no sign of it (#39201). Empty when not capped.
func esDocCapNote(stats esParseStats, body map[string]any, startMs, endMs int64) string {
	if _, ok := body["aggs"]; ok {
		return "" // aggregation series cover the whole window; the note would misdescribe them
	}
	if _, ok := body["aggregations"]; ok {
		return ""
	}
	// Only the default cap: a deliberate small size ("size":1 for the latest value) is not a gap.
	if stats.HitsReturned < esMetricsDefaultSize || (!stats.TotalIsLowerBound && stats.DocsMatched <= int64(stats.HitsReturned)) {
		return ""
	}
	matched := fmt.Sprintf("%d", stats.DocsMatched)
	if stats.TotalIsLowerBound {
		matched = "more than " + matched
	}
	which, span := "the newest", ", so these series cover only %s to %s"
	if sortSpec, ok := body["sort"]; !ok {
		// Unsorted (e.g. an index that rejected the default sort): an arbitrary slice.
		which, span = "an arbitrary set of", ", spread unevenly between %s and %s"
	} else if !reflect.DeepEqual(sortSpec, esNewestFirstSort()) {
		which = "the first (in the query's sort order)"
	}
	note := fmt.Sprintf("The query matched %s documents but only %s %d were read", matched, which, stats.HitsReturned)
	if stats.FirstTs > 0 && stats.LastTs > 0 {
		note += fmt.Sprintf(span, common.PresentationTime(time.Unix(stats.FirstTs, 0)), common.PresentationTime(time.Unix(stats.LastTs, 0)))
		if startMs > 0 && endMs > 0 {
			note += fmt.Sprintf(" of the requested %s to %s", common.PresentationTime(time.UnixMilli(startMs)), common.PresentationTime(time.UnixMilli(endMs)))
		}
	}
	return note + ". Values outside that span were not read: narrow the filters (one entity, fewer fields) or shorten the window before reporting peaks, averages or trends for the whole window."
}

// esMetricsDefaultSize is how many raw documents a metric query reads when it
// does not set a size.
const esMetricsDefaultSize = 10000

// esRejectedDefaultSort reports whether a failed search carried the default
// sort and Elasticsearch's error points at sorting (a time field mapped as text,
// or date vs date_nanos across indices).
func esRejectedDefaultSort(body map[string]any, err error) bool {
	if err == nil {
		return false
	}
	sortSpec, ok := body["sort"]
	if !ok || !reflect.DeepEqual(sortSpec, esNewestFirstSort()) {
		return false
	}
	msg := strings.ToLower(err.Error())
	return err == errDefaultSortRejected || strings.Contains(msg, "sort") || strings.Contains(msg, "fielddata")
}

var errDefaultSortRejected = errors.New("shard failed on the default sort")

// esSortRejectedTTL is how long an index that rejected the default sort is
// queried without it. Mappings rarely change; the TTL bounds how long a fixed
// mapping still gets unsorted (arbitrary-slice) answers.
const esSortRejectedTTL = time.Hour

// esSortRejected holds the indices, keyed by cluster URL and index string, whose
// mapping rejected the default sort, with when that stops applying. Without it
// every query on such an index ran twice (#39201).
var esSortRejected sync.Map // string → time.Time

func esSortRejectedKey(clusterURL, index string) string {
	return clusterURL + "\x00" + index
}

func esMarkSortRejected(clusterURL, index string) {
	esSortRejected.Store(esSortRejectedKey(clusterURL, index), time.Now().Add(esSortRejectedTTL))
}

// esSortRejectedRecently reports whether the index rejected the default sort
// within esSortRejectedTTL, dropping an expired entry.
func esSortRejectedRecently(clusterURL, index string) bool {
	key := esSortRejectedKey(clusterURL, index)
	v, ok := esSortRejected.Load(key)
	if !ok {
		return false
	}
	if time.Now().After(v.(time.Time)) {
		esSortRejected.CompareAndDelete(key, v)
		return false
	}
	return true
}

// esShardFailures reads _shards from a search response: how many failed of how
// many, and the first failure's reason.
func esShardFailures(raw string) (failed, total int, reason string) {
	var probe struct {
		Shards struct {
			Total    int `json:"total"`
			Failed   int `json:"failed"`
			Failures []struct {
				Reason any `json:"reason"` // an object with a reason, or a plain string
			} `json:"failures"`
		} `json:"_shards"`
	}
	if err := json.Unmarshal([]byte(raw), &probe); err != nil {
		return 0, 0, ""
	}
	if len(probe.Shards.Failures) > 0 {
		switch r := probe.Shards.Failures[0].Reason.(type) {
		case string:
			reason = r
		case map[string]any:
			reason, _ = r["reason"].(string)
		}
	}
	return probe.Shards.Failed, probe.Shards.Total, reason
}

// esShardsRejectedDefaultSort: the search succeeded but some shard failed on
// the default sort (e.g. "match_only_text fields do not support sorting").
func esShardsRejectedDefaultSort(body map[string]any, bodyBytes []byte) bool {
	failed, _, reason := esShardFailures(string(bodyBytes))
	return failed > 0 && esRejectedDefaultSort(body, errors.New(reason))
}

// esShardFailureNote says when some shards failed: Elasticsearch still answers
// 200 with the other shards' documents, which otherwise read as the whole answer.
func esShardFailureNote(raw string) string {
	failed, total, reason := esShardFailures(raw)
	if failed == 0 {
		return ""
	}
	if reason != "" {
		reason = " (" + reason + ")"
	}
	return fmt.Sprintf("%d of %d shards failed%s, so these results are partial: documents on the failed shards were not read.", failed, total, reason)
}

// esEmptyAggregationNote is for a size:0 aggregation whose documents matched but
// whose buckets or metric values came back empty (a null avg/max): almost always
// a field name that does not exist in these documents. Unlike esNoSeriesNote it
// asks for a corrected query, because rewriting is the fix here (#39201).
func esEmptyAggregationNote(stats esParseStats) string {
	return fmt.Sprintf("The query matched %d document(s) but its aggregation returned no buckets or only empty values. "+
		"Check that the aggregated and grouped fields exist in these documents (sample one, or list the fields), then rerun with the correct field names.", stats.DocsMatched)
}

// esTimedOutNote says when Elasticsearch stopped the search at its time limit:
// it still answers 200 with whatever it had gathered, which otherwise reads as
// the whole answer.
func esTimedOutNote(raw string) string {
	var probe struct {
		TimedOut bool `json:"timed_out"`
	}
	if err := json.Unmarshal([]byte(raw), &probe); err != nil || !probe.TimedOut {
		return ""
	}
	return "Elasticsearch stopped this query at its time limit, so these results are partial. " +
		"Narrow the window or filters, or use a coarser date_histogram interval or fewer terms buckets."
}

package tools

import (
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/relay"
	"nudgebee/llm/security"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools/core"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// lokiMaxLogLimit is the per-query cap Loki enforces (HTTP 400 above this).
// Sourced from the production error string `loki: limit exceeds maximum of 5000`
// (services-server wrapped) — pin here so the clamp does not lag the upstream
// reality. If Loki raises its cap, bump this constant. Nudgebee's ClickHouse
// logs (otel_clickhouse) keep the same cap (logql2ch.MaxLimit).
const lokiMaxLogLimit = 5000

// IsLogQLProvider reports whether a log provider is queried in LogQL: Loki, and
// the agent's ClickHouse (otel_clickhouse), whose LogQL services-server
// translates. Provider name is normalised (trimmed + lowercased).
func IsLogQLProvider(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "loki", "otel_clickhouse":
		return true
	}
	return false
}

// clampLogLimitForProvider returns the (possibly capped) limit + a flag that
// indicates whether a clamp actually happened. Returns (limit, false) for
// providers without a known cap so the caller logs nothing in the common path.
// Provider name is normalised (trimmed + lowercased) so accidental whitespace
// in integration config doesn't bypass the clamp.
func clampLogLimitForProvider(provider string, limit int) (int, bool) {
	if IsLogQLProvider(provider) && limit > lokiMaxLogLimit {
		return lokiMaxLogLimit, true
	}
	return limit, false
}

// LogCountEnabled reports whether a canonical log query may ask provider to count
// the matching lines instead of returning them (services-server count mode): the
// backend says it can (supports_log_count) and llm_server_fetch_logs_count_mode_enabled is on.
func LogCountEnabled(provider services_server.ObservabilityProvider) bool {
	return config.Config.LlmServerFetchLogsCountModeEnabled && provider.Capabilities.SupportsLogCount
}

// fetchLogParams holds the time-window/paging knobs parsed from the loosely-typed
// `configs` map shared by the legacy (executeFetchLogs) and canonical
// (executeFetchLogsCanonical) log-fetch paths.
type fetchLogParams struct {
	limit     int
	startTime int64
	endTime   int64
	offset    int
	request   map[string]any
	index     string
	// windowNote says the window was reset because it was empty or inverted.
	windowNote string
}

// parseFetchLogConfigs normalizes the loosely-typed `configs` map into typed
// fetch params. Extracted verbatim from executeFetchLogs so the legacy and
// canonical paths share identical limit/time-window/offset handling.
func parseFetchLogConfigs(configs map[string]any) (fetchLogParams, error) {
	p := fetchLogParams{
		limit:     1000,
		endTime:   int64(time.Now().UnixMilli()),
		startTime: int64(time.Now().Add(-1 * time.Hour).UnixMilli()),
		request:   map[string]any{},
	}
	if val, ok := configs["limit"]; ok {
		switch limitValue := val.(type) {
		case string:
			limit1, err := strconv.Atoi(limitValue)
			if err != nil {
				return p, err
			}
			p.limit = limit1
		case float64:
			p.limit = int(limitValue)
		case int:
			p.limit = limitValue
		case int64:
			p.limit = int(limitValue)
		default:
			return p, fmt.Errorf("invalid limit value - %v", val)
		}
	}
	if val, ok := configs["end_time"]; ok {
		if intVal, ok := val.(int64); ok {
			p.endTime = intVal
		} else {
			return p, fmt.Errorf("invalid end_time value - %v", val)
		}
	}
	if val, ok := configs["start_time"]; ok {
		if intVal, ok := val.(int64); ok {
			p.startTime = intVal
		} else {
			return p, fmt.Errorf("invalid start_time value - %v", val)
		}
	}

	// Guard: if startTime >= endTime (LLM can produce same/inverted timestamps),
	// default to a 1-hour window ending at endTime.
	if p.startTime >= p.endTime {
		slog.Warn("parseFetchLogConfigs: startTime >= endTime, defaulting to 1h window", "startTime", p.startTime, "endTime", p.endTime)
		askedStart := p.startTime
		p.startTime = p.endTime - time.Hour.Milliseconds()
		p.windowNote = fmt.Sprintf("the start asked for (%s) was not before the end (%s), so the window was reset to the hour before the end: %s to %s",
			formatWindowMs(askedStart), formatWindowMs(p.endTime), formatWindowMs(p.startTime), formatWindowMs(p.endTime))
	}

	if val, ok := configs["offset"]; ok {
		switch offsetValue := val.(type) {
		case string:
			offsetParsed, err := strconv.Atoi(offsetValue)
			if err != nil {
				return p, err
			}
			p.offset = offsetParsed
		case float64:
			p.offset = int(offsetValue)
		case int:
			p.offset = offsetValue
		case int64:
			p.offset = int(offsetValue)
		default:
			return p, fmt.Errorf("invalid offset value - %v", val)
		}
	}
	if val, ok := configs["request"]; ok {
		if valMap, ok := val.(map[string]any); ok {
			p.request = valMap
		} else {
			return p, fmt.Errorf("invalid request value - %v", val)
		}
	}
	if val, ok := configs["index"]; ok {
		if s, ok := val.(string); ok {
			p.index = s
		}
	}
	return p, nil
}

func formatWindowMs(ms int64) string {
	return time.UnixMilli(ms).UTC().Format(time.RFC3339)
}

// annotateLogRead records on a read's response what the tool changed before
// reading: a limit lowered to the provider's cap (requestedLimit > 0), and a
// reset window. A lowered limit only matters when the read reached the cap,
// which is when the response carries coverage.
func annotateLogRead(logs *core.ObservabilityLogResponse, p fetchLogParams, requestedLimit int) {
	if requestedLimit > 0 && logs.Coverage != nil {
		logs.Coverage.RequestedLimit = requestedLimit
	}
	logs.WindowNote = JoinWindowNotes(logs.WindowNote, p.windowNote)
}

// setRequestIndex puts the resolved index into the free-form `request` bag, which
// is the ONLY place services-server reads it from. LogQueryRequest.Index is a
// top-level field with no counterpart on services-server's FetchLogRequest — the
// struct /rpc/logs decodes into for both logs_query and logs_get_query — so
// setting it alone drops the index silently on the wire. Elasticsearch is the
// only provider that consumes an index, and both its sources need this:
// ElasticSaasSource falls back to the account's cfg.LogIndex (so a caller-chosen
// index is ignored, and the label/type checks run against the wrong index — ES
// field types are per-index), while the relay-backed ElasticSource has no
// fallback at all and the agent rejects the query with "index is required".
// Copies rather than assigns or mutates in place: the bag already carries
// provider parameters on some paths, and parseFetchLogConfigs aliases it
// straight from the caller's configs["request"] — writing through that alias
// would leak the index back into a configs map the caller may reuse across
// calls, or race a concurrent reader of it.
func setRequestIndex(logRequest *services_server.LogQueryRequest, index string) {
	if index == "" {
		return
	}
	bag := make(map[string]any, len(logRequest.Request)+1)
	for k, v := range logRequest.Request {
		bag[k] = v
	}
	bag["index"] = index
	logRequest.Request = bag
}

func executeFetchLogs(ctx core.NbToolContext, logProvider services_server.ObservabilityProvider, query string, configs map[string]any) (core.ObservabilityLogResponse, error) {
	if logProvider.Provider == "" {
		return core.ObservabilityLogResponse{}, errors.New("log_provider is required")
	}
	p, err := parseFetchLogConfigs(configs)
	if err != nil {
		return core.ObservabilityLogResponse{}, err
	}

	// Defensive per-provider limit clamp. Some backends reject above their own
	// ceiling (Loki: HTTP 400 `limit exceeds maximum of 5000`); rather than
	// letting that surface to the LLM as an opaque error, cap the request and
	// log it. A capped fetch is strictly more useful than a failed one.
	requestedLimit := 0
	if newLimit, clamped := clampLogLimitForProvider(logProvider.Provider, p.limit); clamped {
		slog.Warn("executeFetchLogs: clamped limit to provider backend cap", "provider", logProvider.Provider, "requested", p.limit, "capped_to", newLimit)
		requestedLimit = p.limit
		p.limit = newLimit
	}

	// Leave an empty source empty: api-server re-resolves it from the account's
	// integration. Forcing "agent" here would pin SaaS providers to the wrong backend.

	queryAccountId := ctx.AccountId
	if target := ctx.QueryConfig.DelegatedTarget; target != nil && target.AccountID != "" {
		queryAccountId = target.AccountID
	}

	logRequest := services_server.LogQueryRequest{
		Query:             query,
		Limit:             p.limit,
		StartTime:         p.startTime,
		EndTime:           p.endTime,
		AccountId:         queryAccountId,
		LogProvider:       logProvider.Provider,
		LogProviderSource: logProvider.IntegrationSource,
		Offset:            p.offset,
		Request:           p.request,
		Index:             p.index,
	}

	setRequestIndex(&logRequest, p.index)

	logs, err := services_server.QueryLogs(*ctx.Ctx, logRequest)
	if err != nil {
		return core.ObservabilityLogResponse{}, err
	}
	annotateLogRead(&logs, p, requestedLimit)
	return logs, nil
}

// ExecuteNativeLogQuery sends an already-authored provider query to
// services-server without translating it through the canonical where-clause
// path. The caller resolves the account's provider; services-server validates
// the provider-native syntax during execution.
func ExecuteNativeLogQuery(ctx core.NbToolContext, logProvider services_server.ObservabilityProvider, query string, configs map[string]any) (core.ObservabilityLogResponse, error) {
	return executeFetchLogs(ctx, logProvider, query, configs)
}

// executeFetchLogsCanonical sends a provider-independent canonical `where` clause
// to services-server with an EMPTY Query, so FetchLogs resolves canonical→provider
// labels and builds the native query server-side (the same path the UI query
// builder uses). Sibling to executeFetchLogs (which sends a pre-built
// provider-native Query); both share parseFetchLogConfigs. Used by the canonical
// fetch_logs v2 tool (logs_execute_v2).
//
// LogProvider/LogProviderSource ARE forwarded from the caller's already-resolved
// logProvider (mirroring the legacy path) — services-server falls back to its own
// account-default lookup when they're empty, so this is a no-op for the common
// case FetchLogsAgent relies on (a well-formed account with exactly one default
// log provider: services-server would resolve the same provider either way). It
// stops being a no-op for a per-request provider override (e.g.
// ai_generate_log_query honoring the user's "Log Provider:" dropdown selection on
// an account with multiple integrations) — without forwarding these fields,
// services-server would silently re-resolve its own account default and ignore
// the override the agent already used to build the prompt.
//
// A non-nil count asks services-server to count the lines matching where instead of
// returning them (count mode); the caller decides whether it may (LogCountEnabled).
func executeFetchLogsCanonical(ctx core.NbToolContext, logProvider services_server.ObservabilityProvider, where core.QueryWhereClause, count *core.LogCountRequest, configs map[string]any) (core.ObservabilityLogResponse, error) {
	p, err := parseFetchLogConfigs(configs)
	if err != nil {
		return core.ObservabilityLogResponse{}, err
	}
	if count != nil {
		// Count mode refuses a line limit or offset, whatever the plan carried:
		// count.limit is the number of groups.
		p.limit, p.offset = 0, 0
	}

	// Same per-provider limit clamp as the legacy path (Loki rejects >5000).
	requestedLimit := 0
	if newLimit, clamped := clampLogLimitForProvider(logProvider.Provider, p.limit); clamped {
		slog.Warn("executeFetchLogsCanonical: clamped limit to provider backend cap", "provider", logProvider.Provider, "requested", p.limit, "capped_to", newLimit)
		requestedLimit = p.limit
		p.limit = newLimit
	}

	idx := p.index
	if idx == "" {
		idx = logProvider.DefaultIndex
	}

	queryAccountId := ctx.AccountId
	if target := ctx.QueryConfig.DelegatedTarget; target != nil && target.AccountID != "" {
		queryAccountId = target.AccountID
	}

	logRequest := services_server.LogQueryRequest{
		Query:             "",
		Limit:             p.limit,
		StartTime:         p.startTime,
		EndTime:           p.endTime,
		AccountId:         queryAccountId,
		LogProvider:       logProvider.Provider,
		LogProviderSource: logProvider.IntegrationSource,
		Offset:            p.offset,
		Request:           p.request,
		Index:             idx,
		QueryRequest:      &services_server.LogsQueryBuilderRequest{Where: where, Count: count},
		// On an empty/failed result, name the mistyped label so the agent can
		// self-correct. Only meaningful on this where-clause path.
		ValidateRequest: config.Config.LlmServerLogValidateRequestEnabled,
	}

	// Escape hatch: a pinned provider (env var or per-request override) may have no
	// integration row for services-server to resolve, so forward it explicitly.
	if strings.TrimSpace(config.Config.LLMServerLogProviderOverride) != "" ||
		strings.TrimSpace(ctx.QueryConfig.LogProviderOverride) != "" {
		logRequest.LogProvider = logProvider.Provider
		logRequest.LogProviderSource = logProvider.IntegrationSource
	}

	setRequestIndex(&logRequest, idx)

	slog.Info("executeFetchLogsCanonical: sending LogQueryRequest", "account_id", ctx.AccountId, "provider", logProvider.Provider, "where", where, "count", count, "index", idx)
	logs, err := services_server.QueryLogs(*ctx.Ctx, logRequest)
	if err != nil {
		slog.Warn("executeFetchLogsCanonical: QueryLogs returned error", "error", err)
		return core.ObservabilityLogResponse{}, err
	}
	slog.Info("executeFetchLogsCanonical: QueryLogs complete", "log_count", len(logs.Logs), "suggestion", logs.Suggestion)
	annotateLogRead(&logs, p, requestedLimit)
	return logs, nil
}

// GetLogsQueryPreview resolves a canonical where-clause into the provider-native
// query text via GetLogsQuery/logs_get_query — no execution against the real
// backend, no log data fetched. Sibling to executeFetchLogsCanonical, but for
// callers (ai_generate_log_query) whose job is only to show the resolved query
// text, not to also validate it by actually running it. Exported for LogQueryAgent,
// which calls it directly (not through a tool.Call) since there is no log data
// to fetch or tool-config to resolve — just account/tenant context.
func GetLogsQueryPreview(ctx *security.RequestContext, accountId string, logProvider services_server.ObservabilityProvider, where core.QueryWhereClause, configs map[string]any) (string, error) {
	p, err := parseFetchLogConfigs(configs)
	if err != nil {
		return "", err
	}

	logRequest := services_server.LogQueryRequest{
		StartTime:         p.startTime,
		EndTime:           p.endTime,
		Limit:             p.limit,
		Offset:            p.offset,
		AccountId:         accountId,
		LogProvider:       logProvider.Provider,
		LogProviderSource: logProvider.IntegrationSource,
		Index:             p.index,
		QueryRequest:      &services_server.LogsQueryBuilderRequest{Where: where},
	}
	setRequestIndex(&logRequest, p.index)

	// The index has to ride in `request`, not just the top-level field:
	// services-server's FetchLogRequest — the struct logs_get_query decodes
	// into — has no top-level index at all, and reads it only out of the
	// free-form request bag (labelDiscoveryRequest). Without this, an ES index
	// selection is silently dropped and logs_get_query type-checks the where
	// clause against whichever index label discovery falls back to, since
	// Elasticsearch field types are per-index.
	if p.index != "" {
		logRequest.Request = map[string]any{"index": p.index}
	}

	output, err := services_server.GetLogsQuery(*ctx, logRequest)
	if err != nil {
		return "", err
	}
	return output.Query, nil
}

func executeFetchLogLabels(accountId string, logProvider services_server.ObservabilityProvider) (core.ObservabilityLogLabelResponse, error) {
	if logProvider.Provider == "" {
		return core.ObservabilityLogLabelResponse{}, errors.New("log_provider is required")
	}

	tenantId, err := security.GetTenantIdFromAccountId(accountId)
	if err != nil {
		return core.ObservabilityLogLabelResponse{}, err
	}
	ctx := security.NewRequestContextForTenantAccountAdmin(tenantId, "", []string{accountId})

	labels, err := services_server.QueryLogLabels(*ctx, accountId, logProvider)
	if err != nil {
		return core.ObservabilityLogLabelResponse{}, err
	}
	return labels, nil
}

// executeFetchTraceLabels returns the live label names for the account's trace
// provider (canonical fields ∪ merged mapping ∪ backend-discovered attribute keys)
// via the traces_list_labels action. Trace counterpart of executeFetchLogLabels.
func executeFetchTraceLabels(accountId string, traceProvider services_server.ObservabilityProvider) ([]string, error) {
	if traceProvider.Provider == "" {
		return nil, errors.New("trace_provider is required")
	}
	tenantId, err := security.GetTenantIdFromAccountId(accountId)
	if err != nil {
		return nil, err
	}
	ctx := security.NewRequestContextForTenantAccountAdmin(tenantId, "", []string{accountId})
	return services_server.QueryTraceLabels(*ctx, accountId, traceProvider)
}

// FetchTraceLabelKeys returns the live trace label names for prompt building,
// degrading to an empty slice (with a warn) on error so a label-discovery failure
// never blocks query generation. Exported for the v2 traces agent — mirrors
// NBLogTool.QueryLabels for the log agent.
func FetchTraceLabelKeys(accountId string, traceProvider services_server.ObservabilityProvider) []string {
	labels, err := executeFetchTraceLabels(accountId, traceProvider)
	if err != nil {
		slog.Warn("traces: unable to fetch provider labels", "error", err,
			"provider", traceProvider.Provider, "account_id", accountId)
		return []string{}
	}
	return labels
}

func getProvider(accountId, providerType, requestedProvider string) (services_server.ObservabilityProvider, error) {
	if accountId == "" || providerType == "" {
		return services_server.ObservabilityProvider{}, fmt.Errorf("accountId or providerType cannot be empty")
	}

	tenantId, err := security.GetTenantIdFromAccountId(accountId)
	if err != nil {
		return services_server.ObservabilityProvider{}, err
	}
	securityContext := security.NewRequestContextForTenantAccountAdmin(tenantId, "", []string{accountId})
	provider, err := services_server.GetObservabilityProvider(*securityContext, accountId, providerType, requestedProvider)
	if err != nil {
		return services_server.ObservabilityProvider{}, err
	}
	return provider, nil
}

// tracePayloadForResponse shapes what a trace tool hands back to the agent: the spans plus the
// metadata naming the query services-server actually ran and the provider that answered it. The
// metadata travels on every path, empty results included — that is the point (#37406). A bare span
// array (what this used to return on success and on a clean empty result) leaves an answer of "no
// traces found" unable to say what was asked or which backend answered, the same defect the logs
// path fixed in tool_logs_v2.go. Suggestion and Result stay omitempty, so the payload only grows by
// the metadata object.
func tracePayloadForResponse(resp core.ObservabilityTraceResponse) core.ObservabilityTraceResponse {
	if resp.Traces == nil {
		// Explicit empty array: a nil slice marshals to `null`, and "null" reads to the agent
		// as a broken tool rather than a window with no spans in it.
		resp.Traces = []core.ObservabilityTrace{}
	}
	return resp
}

// maxTraceQueryLimit is the ceiling on how many traces one query asks the backend for. A model's
// own larger limit is lowered to it; the result then says it stopped at this cap.
const maxTraceQueryLimit = 1000

// effectiveTraceLimit is the limit a trace query is sent with. A limit the model put in the query
// itself counts when no limit came in config (before, the default silently replaced it); either
// way the backend is asked for at most maxTraceQueryLimit traces.
func effectiveTraceLimit(configLimit int, configHasLimit bool, builderLimit int) int {
	limit := configLimit
	if !configHasLimit && builderLimit > 0 {
		limit = builderLimit
	}
	if limit <= 0 || limit > maxTraceQueryLimit {
		limit = maxTraceQueryLimit
	}
	return limit
}

// capTraceResponse keeps at most max traces and says so when a cap cut the result: either the
// tool kept fewer than the backend returned, or the backend returned exactly the query's limit
// (so the window may hold more). The note is what the agent repeats instead of reading a sample
// as the whole window.
//
// A backend that stopped short of the query's limit returned every matching trace, so Received is
// the exact count for the window even though only max are shown; Total carries it.
func capTraceResponse(resp core.ObservabilityTraceResponse, max int) core.ObservabilityTraceResponse {
	received := len(resp.Traces)
	limit := resp.Metadata.Limit
	switch {
	case max > 0 && received > max:
		resp.Traces = resp.Traces[:max]
		coverage := &core.ObservabilityTraceCoverage{Limit: max, Received: received, Returned: max}
		if limit > 0 && received < limit {
			total := received
			coverage.Total = &total
			coverage.Note = fmt.Sprintf("partial: the backend returned all %d matching traces%s and only the first %d are shown — %d is the exact count for this window, report it as exact; the traces below are the first %d of them", received, traceWindowPhrase(resp.Metadata), max, received, max)
		} else {
			coverage.Note = fmt.Sprintf("sample: the backend returned %d traces and only the first %d are shown%s; the window may hold more — report counts and rates as from this sample, not the whole window, or narrow the query (service, operation, status, shorter window)", received, max, traceWindowPhrase(resp.Metadata))
		}
		resp.Coverage = coverage
	case limit > 0 && received >= limit:
		resp.Coverage = &core.ObservabilityTraceCoverage{
			Limit: limit, Received: received, Returned: received,
			Note: fmt.Sprintf("sample: the query stopped at its limit of %d traces%s; the window may hold more — report counts and rates as from this sample, not the whole window, or narrow the query", limit, traceWindowPhrase(resp.Metadata)),
		}
	}
	return resp
}

// traceWindowPhrase names the window a trace query asked for, so a default window the model never
// chose (one hour when none is given) is visible in the note.
func traceWindowPhrase(meta core.ObservabilityTraceMetadata) string {
	if meta.StartTime <= 0 || meta.EndTime <= 0 {
		return ""
	}
	return fmt.Sprintf(" (window %s to %s)", time.UnixMilli(meta.StartTime).UTC().Format(time.RFC3339), time.UnixMilli(meta.EndTime).UTC().Format(time.RFC3339))
}

// traceValidateRequestEnabled reads the trace-validation flag from package scope.
// executeFetchTrace takes a parameter named `config`, which shadows the config package inside it.
func traceValidateRequestEnabled() bool {
	return config.Config.LlmServerTraceValidateRequestEnabled
}

func executeFetchTrace(ctx core.NbToolContext, traceProvider string, traceProviderSource string, query string, queryBuilder core.TraceQueryBuilder, config map[string]any) (core.ObservabilityTraceResponse, error) {
	limit := maxTraceQueryLimit
	if val, ok := config["limit"]; ok {
		switch limitValue := val.(type) {
		case string:
			limit1, err := strconv.Atoi(limitValue)
			if err != nil {
				return core.ObservabilityTraceResponse{}, err
			} else {
				limit = limit1
			}
		case float64:
			limit = int(limitValue)
		case int:
			limit = limitValue
		case int64:
			limit = int(limitValue)
		default:
			return core.ObservabilityTraceResponse{}, fmt.Errorf("invalid limit value - %v", val)

		}
	}
	endTime := int64(time.Now().UnixMilli())
	if val, ok := config["end_time"]; ok {
		if intVal, ok := val.(int64); ok {
			endTime = intVal
		} else {
			return core.ObservabilityTraceResponse{}, fmt.Errorf("invalid end_time value - %v", val)
		}
	}
	startTime := int64(time.Now().Add(-1 * time.Hour).UnixMilli())
	if val, ok := config["start_time"]; ok {
		if intVal, ok := val.(int64); ok {
			startTime = intVal
		} else {
			return core.ObservabilityTraceResponse{}, fmt.Errorf("invalid start_time value - %v", val)
		}
	}

	offset := 0
	if val, ok := config["offset"]; ok {
		switch offsetValue := val.(type) {
		case string:
			offsetParsed, err := strconv.Atoi(offsetValue)
			if err != nil {
				return core.ObservabilityTraceResponse{}, err
			} else {
				offset = offsetParsed
			}
		case float64:
			offset = int(offsetValue)
		case int:
			offset = offsetValue
		case int64:
			offset = int(offsetValue)
		default:
			return core.ObservabilityTraceResponse{}, fmt.Errorf("invalid offset value - %v", val)
		}
	}
	_, configHasLimit := config["limit"]
	limit = effectiveTraceLimit(limit, configHasLimit, queryBuilder.Limit)
	queryBuilder.Offset = offset
	queryBuilder.Limit = limit
	queryAccountId := ctx.AccountId
	if target := ctx.QueryConfig.DelegatedTarget; target != nil && target.AccountID != "" {
		queryAccountId = target.AccountID
	}
	traceRequest := core.ObservabilityTracesV3Request{
		AccountId:      queryAccountId,
		ProviderType:   traceProvider,
		ProviderSource: traceProviderSource,
		StartTime:      startTime,
		EndTime:        endTime,
		Limit:          limit,
		Offset:         offset,
		QueryRequest:   queryBuilder,
		Query:          query,

		// Only the free-form ClickHouse SQL path (traces_execute) asks for the raw column/row
		// table, so aggregation / custom-projection queries keep their real values instead of
		// being zeroed by the fixed span-schema mapping. Other providers and the structured
		// query-builder path keep the typed span array.
		IncludeRawResult: traceProvider == "otel_clickhouse" && query != "",
		// On an empty or failed result, name the mistyped field or value so the agent can
		// self-correct instead of re-issuing the same query. Only meaningful on the
		// where-clause path — the raw-SQL and Datadog facet paths carry no canonical where
		// clause, so services-server finds nothing to validate and the flag is a no-op there.
		ValidateRequest: traceValidateRequestEnabled(),
		// Always ask for the executed query and resolved provider so an empty result can still
		// name what ran and where (#37406). Unconditional, mirroring the log path where
		// FetchLogs resolves them for every caller: the canonical path sends an empty Query and
		// ProviderType, so without this the metadata reaching the agent is blank. Free on the
		// raw-SQL and Datadog paths, where a non-empty Query short-circuits the resolution.
		IncludeExecutedQuery: true,
	}
	traces, err := services_server.QueryTraces(*ctx.Ctx, traceRequest)
	if err != nil {
		return core.ObservabilityTraceResponse{}, err
	}
	return traces, nil
}

// executeFetchTraceCanonical is the integration-agnostic (v2) trace executor: it sends
// the canonical where-clause with an EMPTY provider so services-server resolves the
// account's default trace provider and translates the query per its label mapping
// (mirrors executeFetchLogsCanonical). Query is always empty and IncludeRawResult false
// — the raw-SQL path stays on the dedicated ClickHouse agent. Reuses executeFetchTrace
// for time/limit/offset parsing and the QueryTraces round-trip; returns errors verbatim
// (never a soft-completion "no traces" string).
func executeFetchTraceCanonical(ctx core.NbToolContext, queryBuilder core.TraceQueryBuilder, configs map[string]any) (core.ObservabilityTraceResponse, error) {
	providerType := ""
	providerSource := ""
	// Dev-only escape hatch for local setups with no integration rows for services-server
	// to resolve: pin the provider so the query targets that backend.
	if override := strings.TrimSpace(config.Config.LLMServerTraceProviderOverride); override != "" {
		providerType = override
	}
	return executeFetchTrace(ctx, providerType, providerSource, "", queryBuilder, configs)
}

func GetTraceProvider(accountId string) (services_server.ObservabilityProvider, error) {
	providerFromServicesServer, err := getProvider(accountId, "traces", "")
	if err == nil {
		if providerFromServicesServer.Provider != "" {
			return providerFromServicesServer, nil
		}
	}

	if err != nil {
		slog.Warn("trace: could not fetch provider from services-server, falling back to default provider", "error", err, "accountId", accountId)
	}

	// No first-class trace provider configured. For a cloud-ONLY GCP/Azure account
	// (no connected k8s agent) the ClickHouse default can't answer, so fall back to
	// the account's cloud CLI (Cloud Trace / Application Insights). The
	// hasConnectedK8sAgent guard keeps a GKE/AKS account on its in-cluster
	// ClickHouse. AWS/unknown keep the clickhouse default.
	if cloud := cloudFallbackProvider(accountId); cloud != "" && !hasConnectedK8sAgent(accountId) {
		return services_server.ObservabilityProvider{
			IntegrationSource: "agent",
			Provider:          cloud,
		}, nil
	}

	traceProvider := "clickhouse"
	return services_server.ObservabilityProvider{
		IntegrationSource: "agent",
		Provider:          traceProvider,
	}, nil
}

func GetMetricsProvider(accountId string) (services_server.ObservabilityProvider, error) {
	metricsConnectionProvider := "prometheus"
	providerFromServicesServer, err := getProvider(accountId, "metrics", "")
	if err == nil {
		if providerFromServicesServer.Provider != "" {
			if !isCloudObservabilityProvider(providerFromServicesServer.Provider) || hasActiveCloudProvider(accountId, providerFromServicesServer.Provider) {
				return providerFromServicesServer, nil
			}
			slog.Warn("metrics: ignoring cloud provider for inactive account", "provider", providerFromServicesServer.Provider, "accountId", accountId)
		}
	}

	if err != nil {
		slog.Warn("metrics: could not fetch provider from services-server, falling back to local DB", "error", err, "accountId", accountId)
	}

	// No first-class metrics provider (Prometheus / Datadog / Elasticsearch) is
	// configured. For a cloud-only account (no connected k8s agent) the
	// in-cluster Prometheus default can't answer, so fall back to the account's
	// cloud CLI. The hasConnectedK8sAgent guard keeps an account that merely also
	// has cloud creds on its cluster's Prometheus.
	if cloud := cloudFallbackProvider(accountId); cloud != "" && !hasConnectedK8sAgent(accountId) {
		return services_server.ObservabilityProvider{
			Provider:          cloud,
			IntegrationSource: "agent",
		}, nil
	}

	return services_server.ObservabilityProvider{
		Provider:          metricsConnectionProvider,
		IntegrationSource: "agent",
	}, nil
}

// cloudFallbackProvider returns the CLI observability provider for an active
// AWS/GCP/Azure cloud account, else "". A lookup failure degrades to "" (no
// fallback) so provider resolution never enables a cloud capability on doubt.
func cloudFallbackProvider(accountId string) string {
	if _, err := uuid.Parse(accountId); err != nil {
		return ""
	}
	cloudProvider, err := getActiveCloudProvider(accountId)
	if err != nil {
		slog.Warn("observability: could not resolve cloud type for CLI fallback", "error", err, "accountId", accountId)
		return ""
	}
	return cloudProviderToObservabilityFallback(cloudProvider)
}

// getActiveCloudProvider deliberately reads only the provider field and only
// from an active account. GetCloudAccountCredentials also returns disabled
// rows, which is appropriate for some lifecycle operations but unsafe for
// deciding whether an integration-backed runtime capability may execute.
func getActiveCloudProvider(accountId string) (string, error) {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return "", fmt.Errorf("get database manager: %w", err)
	}

	var cloudProviders []string
	if err := dbms.Db.Select(&cloudProviders, `
		SELECT cloud_provider
		FROM cloud_accounts
		WHERE id = $1 AND status = 'active'
	`, accountId); err != nil {
		return "", fmt.Errorf("get active cloud provider: %w", err)
	}
	if len(cloudProviders) == 0 {
		return "", nil
	}
	return cloudProviders[0], nil
}

func IsCloudObservabilityProvider(provider string) bool {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "aws", "gcp", "azure":
		return true
	default:
		return false
	}
}

func isCloudObservabilityProvider(provider string) bool {
	return IsCloudObservabilityProvider(provider)
}

func HasActiveCloudProvider(accountId, requestedProvider string) bool {
	activeProvider, err := getActiveCloudProvider(accountId)
	if err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(activeProvider), strings.TrimSpace(requestedProvider))
}

func hasActiveCloudProvider(accountId, requestedProvider string) bool {
	return HasActiveCloudProvider(accountId, requestedProvider)
}

// cloudProviderToObservabilityFallback maps a cloud_accounts.cloud_provider value
// to the observability fallback provider name, or "" when the cloud has no
// fallback provider wired here. Pure (no DB) so the mapping — including the
// case/whitespace normalization — is unit-testable without a database.
func cloudProviderToObservabilityFallback(cloudProvider string) string {
	switch strings.ToLower(strings.TrimSpace(cloudProvider)) {
	case "aws":
		return "aws"
	case "gcp":
		return "gcp"
	case "azure":
		return "azure"
	}
	return ""
}

// hasConnectedK8sAgent reports whether the account has a CONNECTED in-cluster
// Kubernetes agent. When it does, in-cluster observability (Prometheus /
// ClickHouse / streamed pod logs) is authoritative for the account's workloads,
// so the cloud-CLI observability fallback must NOT fire — otherwise a GKE/AKS
// account that also has GCP/Azure cloud creds connected would be pulled off its
// cluster's Prometheus/ClickHouse and onto gcloud monitoring / Azure Monitor,
// where the pod-level data the k8s orchestrator wants does not live. Mirrors the
// connected-agent probe in tools/core/tool_config.go. Fails closed (treats a DB
// error as "agent present") so a transient error never silently enables the
// hijack this guard exists to prevent.
//
// Delegates to relay.AgentConnected for the lookup rather than running its own
// query: that is the same lookup gating relay calls, so two copies could drift
// into answering differently about the same account. It also adds the per-account
// cache this had none of — every call used to hit the metastore.
func HasConnectedK8sAgent(accountId string) bool {
	// This caller's own precondition, not the relay gate's: an account id that
	// is not a uuid cannot name a cloud account, and for the hijack guard the
	// safe answer is "no k8s agent". relay.AgentConnected deliberately lets a
	// malformed id fall through and fail open, which is the wrong default here.
	if _, err := uuid.Parse(accountId); err != nil {
		return false
	}
	return relay.AgentConnected(accountId)
}

func hasConnectedK8sAgent(accountId string) bool {
	return HasConnectedK8sAgent(accountId)
}

// logProviderCacheNS caches the resolved observability log provider per account.
// Resolution costs an HTTP round-trip to services-server (get_default_provider),
// and a single fetch_logs call resolves it three times over — once when the
// LogAgent picks its provider-specific variant (agents/agent_logs.go), once at
// FetchLogsAgent construction, and once more at logs_execute_v2 construction.
// None of those share an instance, so without this every log fetch pays three
// round-trips before the query-generation LLM call even starts.
const logProviderCacheNS = "llm_log_provider"

// logProviderCacheTTL matches the 30-minute TTL used by the other
// integration-derived caches (llm_tool_config, MCP tools). The value only
// changes when the account's integrations change, and that path already busts
// this cache via RegisterToolCacheInvalidator, so the TTL is a backstop rather
// than the primary freshness mechanism.
const logProviderCacheTTL = 30 * time.Minute

// cachedLogProvider wraps the provider with an explicit expiry stamp.
//
// The TTL is enforced here rather than delegated to the cache store because the
// default in_memory backend (bigcache) ignores per-entry expiration — gocache's
// BigcacheStore.Set drops the option, and bigcache exposes only one global
// LifeWindow shared across every namespace. Stamping keeps logProviderCacheTTL
// meaningful under either backend. A zero ExpiresAt (entry from an older build)
// reads as expired and triggers a fresh resolve, which is the safe direction.
type cachedLogProvider struct {
	Provider  services_server.ObservabilityProvider `json:"provider"`
	ExpiresAt time.Time                             `json:"expires_at"`
}

func init() {
	common.CacheCreateNamespace(logProviderCacheNS, common.CacheNamespaceWithExpiration(logProviderCacheTTL))
	core.RegisterToolCacheInvalidator(func(accountId string) {
		if err := common.CacheDelete(logProviderCacheNS, accountId); err != nil {
			slog.Debug("logs: unable to evict cached log provider", "error", err, "account_id", accountId)
		}
	})
}

// GetLogProvider resolves the account's observability log provider, memoised for
// logProviderCacheTTL.
//
// Only a successful, non-empty resolution is cached. An error or an empty
// provider falls through to a fresh lookup on the next call rather than pinning
// a degraded result for the whole TTL — a transient services-server blip must
// not silently route an account down the kubectl path for half an hour.
// EffectiveLogProvider returns the provider for one call: request override,
// otherwise the account-resolved provider. Keep the result local because tool
// instances are shared between requests.
func EffectiveLogProvider(resolved services_server.ObservabilityProvider, requestOverride string) services_server.ObservabilityProvider {
	override := strings.TrimSpace(requestOverride)
	if override == "" || strings.EqualFold(override, resolved.Provider) {
		return resolved
	}
	return services_server.ObservabilityProvider{Provider: override}
}

func GetLogProvider(accountId string) (services_server.ObservabilityProvider, error) {
	if accountId == "" {
		return getLogProviderUncached(accountId)
	}
	if data, ok := common.CacheGet(logProviderCacheNS, accountId); ok {
		var cached cachedLogProvider
		if err := common.UnmarshalJson(data, &cached); err != nil {
			// Evict rather than leave it: the success path below overwrites this
			// key anyway, but if resolution keeps failing (an error or empty
			// provider is never cached) the unreadable bytes would otherwise
			// linger and re-warn on every call.
			slog.Warn("logs: cached log provider is unreadable, resolving fresh", "account_id", accountId)
			if err := common.CacheDelete(logProviderCacheNS, accountId); err != nil {
				slog.Debug("logs: unable to evict unreadable provider entry", "error", err, "account_id", accountId)
			}
		} else if time.Now().Before(cached.ExpiresAt) {
			return cached.Provider, nil
		}
	}

	provider, err := getLogProviderUncached(accountId)
	if err != nil || provider.Provider == "" {
		return provider, err
	}
	data, err := common.MarshalJson(cachedLogProvider{Provider: provider, ExpiresAt: time.Now().Add(logProviderCacheTTL)})
	if err != nil {
		slog.Debug("logs: unable to serialize log provider for cache", "error", err, "account_id", accountId)
		return provider, nil
	}
	if err := common.CacheSet(logProviderCacheNS, accountId, data, common.CacheSetWithExpiration(logProviderCacheTTL)); err != nil {
		slog.Debug("logs: unable to cache log provider", "error", err, "account_id", accountId)
	}
	return provider, nil
}

func getLogProviderUncached(accountId string) (services_server.ObservabilityProvider, error) {
	logConnectionProvider := "k8s"
	providerFromServicesServer, err := getProvider(accountId, "logs", "")
	if err == nil {
		if providerFromServicesServer.Provider != "" {
			return providerFromServicesServer, nil
		}
	}

	if err != nil {
		slog.Warn("logs: could not fetch provider from services-server, falling back to local DB", "error", err, "accountId", accountId)
	}

	if _, err := uuid.Parse(accountId); err != nil {
		return services_server.ObservabilityProvider{Provider: logConnectionProvider, IntegrationSource: "agent"}, nil
	}

	// Fallback to fetching from DB
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error("logs: unable to fetch dbms", "error", err)
		return services_server.ObservabilityProvider{}, err
	}
	rows, err := dbms.Db.Queryx("select connection_status::text, status, coalesce(type, '') from agent where cloud_account_id = $1", accountId)
	if err != nil {
		slog.Error("logs: unable to query agents", "error", err)
		return services_server.ObservabilityProvider{}, err
	}
	defer func() {
		if err := rows.Close(); err != nil {
			slog.Error("logs: failed to close rows", "error", err)
		}
	}()

	explicitlySet := false
	hasConnectedK8s := false
	for rows.Next() {
		var connectionStatusString *string
		var agentStatus string
		var agentType string
		err := rows.Scan(&connectionStatusString, &agentStatus, &agentType)
		if err != nil {
			slog.Error("logs: unable to scan rows", "error", err)
			return services_server.ObservabilityProvider{}, err
		}
		if agentStatus == "CONNECTED" && strings.EqualFold(strings.TrimSpace(agentType), "k8s") {
			hasConnectedK8s = true
		}
		connectionStatus := map[string]any{}
		if connectionStatusString != nil {
			err = common.UnmarshalJson([]byte(*connectionStatusString), &connectionStatus)
			if err != nil {
				slog.Error("logs: unable to unmarshal rows", "error", err)
				break
			}
		}
		logConnectionProvider1 := connectionStatus["logsConnectionProvider"]
		if s, ok := logConnectionProvider1.(string); ok {
			logConnectionProvider = s
			explicitlySet = true
		} else {
			slog.Info("logs: unable to find log connection provider, will be using default")
		}
	}
	if err := rows.Err(); err != nil {
		slog.Error("logs: error iterating rows", "error", err)
		return services_server.ObservabilityProvider{}, err
	}

	// No log provider was explicitly configured (neither services-server nor the
	// agent connection_status named one). For a cloud-only account (no
	// connected k8s agent) the bare "k8s" default can't read logs, so fall back to
	// the account's cloud CLI (Cloud Logging / Log Analytics / CloudWatch Logs).
	if !explicitlySet {
		if cloud := cloudFallbackProvider(accountId); cloud != "" && !hasConnectedK8s {
			return services_server.ObservabilityProvider{Provider: cloud, IntegrationSource: "agent"}, nil
		}
	}

	return services_server.ObservabilityProvider{Provider: logConnectionProvider, IntegrationSource: "agent"}, nil
}

// GetLogProviderWithOverride resolves the account's log provider, optionally
// pinned to requestedProvider (e.g. "loki") instead of the account default —
// mirrors the logs tab's provider switcher (log_provider on observability.fetchLogs).
// Empty requestedProvider behaves exactly like GetLogProvider. Unlike
// GetLogProvider, an override that fails to resolve (or isn't configured for
// this account) is returned as an error rather than silently falling back to
// the account's default provider — a caller that explicitly asked for a
// specific provider should be told it isn't available, not served a different
// one without realizing it.
func GetLogProviderWithOverride(accountId, requestedProvider string) (services_server.ObservabilityProvider, error) {
	if requestedProvider == "" {
		return GetLogProvider(accountId)
	}
	provider, err := getProvider(accountId, "logs", requestedProvider)
	if err != nil {
		return services_server.ObservabilityProvider{}, fmt.Errorf("logs: unable to resolve requested provider %q: %w", requestedProvider, err)
	}
	if provider.Provider == "" {
		return services_server.ObservabilityProvider{}, fmt.Errorf("logs: requested provider %q is not configured for this account", requestedProvider)
	}
	return provider, nil
}

func HasDatadogIntegration(accountId string) bool {
	if accountId == "" {
		return false
	}

	// Query database for Datadog integration
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error("HasDatadogIntegration: unable to get database manager", "error", err)
		return false
	}

	// Check if account has Datadog integration configured
	// Based on pattern from tools/tool_docs.go:204 and llms/runtime/llm_common.go:1443
	query := `
		SELECT COUNT(*)
		FROM integrations i
		JOIN integrations_cloud_accounts ia ON i.id = ia.integration_id
		WHERE i.type = 'datadog' AND ia.cloud_account_id = $1 and i.status = 'enabled'
	`

	var count int
	err = dbms.Db.Get(&count, query, accountId)
	if err != nil {
		slog.Warn("HasDatadogIntegration: error querying integrations", "error", err, "accountId", accountId)
		return false
	}

	return count > 0
}

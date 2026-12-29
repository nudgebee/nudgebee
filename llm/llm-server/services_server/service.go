package services_server

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/relay"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
	"nudgebee/llm/utils"
	"strings"
	"time"
)

const contentTypeJson = "application/json"

func ExecuteQuery(serviceRequest ServicesQueryRequest) (map[string]string, error) {
	response := make(map[string]string)

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/query", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
	}), common.HttpWithJsonBody(serviceRequest))

	if err != nil {
		return response, fmt.Errorf("services: executequery, unable to process request: %v", err)
	}

	jsonBody, err := readAndCloseServicesResponseBody(resp, "services_server")
	if err != nil {
		return response, err
	}

	if err := servicesHTTPStatusError("executequery", resp.StatusCode, jsonBody); err != nil {
		return response, err
	}

	var responseData map[string]any
	err = common.UnmarshalJson(jsonBody, &responseData)
	if err != nil {
		return response, err
	}
	for index, value := range responseData["rows"].([]any) {
		data := make(map[string]any)
		for key, value := range value.(map[string]any) {
			if strings.Contains(key, "ServiceName") {
				data["ServiceName"] = value
			}
			if strings.Contains(key, "SpanName") {
				data["SpanName"] = value
			}
			if strings.Contains(key, "status_code") {
				data["StatusCode"] = value
			}
			if strings.Contains(key, "Timestamp") {
				data["Timestamp"] = value
			}
			if strings.Contains(key, "destination.name") {
				data["DestinationName"] = value
			}
			if strings.Contains(key, "destination.workload_namespace") {
				data["DestinationWorkloadNamespace"] = value
			}
			if strings.Contains(key, "destination.workload_name") {
				data["DestinationWorkloadName"] = value
			}
			if strings.Contains(key, "source.workload_name") {
				data["SourceWorkloadName"] = value
			}
			if strings.Contains(key, "source.workload_namespace") {
				data["SourceWorkloadNamespace"] = value
			}
			if key == "Timestamp" {
				data["Timestamp"] = value
			}

		}
		dataJson, err := common.MarshalJson(data)
		if err != nil {
			return response, err
		}
		response[fmt.Sprintf("%v", index)] = string(dataJson)
	}
	return response, err
}

// ScanImageActionPermission is the grant key the app gateway classifies
// security_scan_image as. This call goes to the server directly, not through
// the gateway, so it sends the key itself: without it the server honours only
// built-in roles, and a custom-role caller (an automation account) is refused. The
// grant is still checked on the caller (session user). Pinned to the
// classification by app/src/lib/__tests__/permissionCatalog.test.ts.
const ScanImageActionPermission = "security:Execute"

func ExecuteScanImageQuery(scanImageRequest ScanImageServiceRequest) (map[string]string, error) {
	response := make(map[string]string)
	scanImageRequest.Action.Permission = ScanImageActionPermission

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/recommendation", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
	}), common.HttpWithJsonBody(scanImageRequest))

	if err != nil {
		return response, fmt.Errorf("services: scanimage, unable to process request: %v", err)
	}

	jsonBody, err := readAndCloseServicesResponseBody(resp, "services_server")
	if err != nil {
		return response, err
	}

	if err := servicesHTTPStatusError("scanimage", resp.StatusCode, jsonBody); err != nil {
		return response, err
	}

	var responseData RecommendationApplyResponse
	err = common.UnmarshalJson(jsonBody, &responseData)
	if err != nil {
		return response, err
	}

	// Marshal the struct to JSON and store as a single entry in the map
	dataJson, err := common.MarshalJson(responseData.Data)
	if err != nil {
		return response, err
	}
	response["result"] = string(dataJson)
	return response, nil
}

// CisScanActionPermission is the grant key sent with the CIS scan the AI
// starts (recommendation_job_create). Not the gateway's classification of that
// action (recommendations:Write, a person creating a job from the UI): a scan
// the AI runs needs Execute on security, the module its tool (trigger_cis_scan)
// is checked against at dispatch, as the image scan above.
const CisScanActionPermission = "security:Execute"

func ExecuteScanCisQuery(scanCisRequest ScanCisServiceRequest) (map[string]string, error) {
	response := make(map[string]string)
	scanCisRequest.Action.Permission = CisScanActionPermission

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/recommendation", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
	}), common.HttpWithJsonBody(scanCisRequest))

	if err != nil {
		return response, fmt.Errorf("services: scancis, unable to process request: %v", err)
	}

	jsonBody, err := readAndCloseServicesResponseBody(resp, "services_server")
	if err != nil {
		return response, err
	}

	if err := servicesHTTPStatusError("scancis", resp.StatusCode, jsonBody); err != nil {
		return response, err
	}

	var responseData ScanCisServiceResponse
	err = common.UnmarshalJson(jsonBody, &responseData)
	if err != nil {
		return response, err
	}

	// Marshal the struct to JSON and store as a single entry in the map
	dataJson, err := common.MarshalJson(responseData.Data)
	if err != nil {
		return response, err
	}
	response["result"] = string(dataJson)
	return response, nil
}

func readAndCloseServicesResponseBody(resp *http.Response, logPrefix string) ([]byte, error) {
	if resp == nil || resp.Body == nil {
		return nil, errors.New("services: response body is empty")
	}
	defer closeResponseBody(resp.Body, logPrefix)
	return io.ReadAll(resp.Body)
}

func servicesHTTPStatusError(operation string, statusCode int, body []byte) error {
	if statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices {
		return nil
	}

	bodyText := strings.TrimSpace(string(body))
	if statusCode == http.StatusUnauthorized {
		if bodyText == "" {
			return errors.New("unauthorized")
		}
		return fmt.Errorf("unauthorized: %s", bodyText)
	}

	if statusCode >= http.StatusInternalServerError {
		return fmt.Errorf("services: %s failed with status %d", operation, statusCode)
	}

	if bodyText == "" {
		return fmt.Errorf("services: %s failed with status %d", operation, statusCode)
	}
	return fmt.Errorf("services: %s failed with status %d: %s", operation, statusCode, bodyText)
}

func closeResponseBody(body io.Closer, logPrefix string) {
	if body == nil {
		return
	}
	if err := body.Close(); err != nil {
		slog.Info(logPrefix+": failed to close response body", "error", err)
	}
}

func GetServiceDependencyGraph(ctx security.RequestContext, accountId, namespace, workload string) (GetServiceDependencyGraphResponse, error) {
	endTime := time.Now().UTC()
	startTime := endTime.Add(time.Hour * -6)
	relayFmt := "2006-01-02T15:04:05.000Z"
	actionParams := map[string]any{
		"r_end_time":   endTime.Format(relayFmt),
		"r_start_time": startTime.Format(relayFmt),
		"workload_filter": map[string]string{
			"workload_namespace": namespace,
			"workload_name":      workload,
		},
	}

	response, err := relay.Execute(ctx.GetContext(), relay.FromRequestContext(&ctx), relay.ActionExecuteBody{
		AccountID:    accountId,
		ActionName:   "service_map",
		ActionParams: actionParams,
	})

	if err != nil {
		ctx.GetLogger().Error("services: dependencygraph, unable to process request", "error", err)
		return GetServiceDependencyGraphResponse{}, err
	}

	if response["status_code"] == nil || response["status_code"].(float64) != 200 {
		ctx.GetLogger().Info("services: unable to process request", "response", slog.AnyValue(response))
		return GetServiceDependencyGraphResponse{}, errors.New("services: unable to process request")
	}

	data, ok := response["data"].(map[string]any)

	if !ok {
		ctx.GetLogger().Info("serices: unable to process request", "response", slog.AnyValue(response))
		return GetServiceDependencyGraphResponse{}, errors.New("serices: unable to process request")
	}

	dataArr, ok := data["data"].([]any)
	if !ok {
		ctx.GetLogger().Info("serices: unable to process request", "response", slog.AnyValue(response))
		return GetServiceDependencyGraphResponse{}, errors.New("serices: unable to process request")
	}

	if len(dataArr) == 0 {
		return GetServiceDependencyGraphResponse{
			Dependency:          []ServiceDependency{},
			DependencyStartTime: startTime,
			DependencyEndTime:   endTime,
		}, nil
	}

	byteArr, err := common.MarshalJson(dataArr)
	if err != nil {
		ctx.GetLogger().Info("serices: unable to process request", "error", err, "response", slog.AnyValue(response))
		return GetServiceDependencyGraphResponse{}, err
	}

	deps := make([]ServiceDependency, 0, len(dataArr))

	err = common.UnmarshalJson(byteArr, &deps)

	if err != nil {
		ctx.GetLogger().Info("serices: unable to process request", "error", err, "response", slog.AnyValue(response))
		return GetServiceDependencyGraphResponse{}, err
	}

	workloadKeys := make([]WorkloadKey, 0)
	// First pass: collect keys for batch fetching
	for _, dep := range deps {
		if dep.ID.Name != nil && dep.ID.Kind != nil && (strings.EqualFold(*dep.ID.Kind, "deployment") || strings.EqualFold(*dep.ID.Kind, "statefulset") || strings.EqualFold(*dep.ID.Kind, "daemonset") || strings.EqualFold(*dep.ID.Kind, "job")) {
			workloadKeys = append(workloadKeys, WorkloadKey{
				Namespace:    *dep.ID.Namespace,
				WorkloadName: *dep.ID.Name,
			})
		}
	}

	// Batch fetch repo info
	repos, err := GetSourceCodeReposBatch(&ctx, accountId, workloadKeys)
	if err != nil {
		ctx.GetLogger().Warn("services: failed to batch fetch source code repos", "error", err)
	}

	for i, dep := range deps {
		if dep.ID.Name != nil && dep.ID.Kind != nil && (strings.EqualFold(*dep.ID.Kind, "deployment") || strings.EqualFold(*dep.ID.Kind, "statefulset") || strings.EqualFold(*dep.ID.Kind, "daemonset") || strings.EqualFold(*dep.ID.Kind, "job")) {
			key := WorkloadKey{
				Namespace:    *dep.ID.Namespace,
				WorkloadName: *dep.ID.Name,
			}

			if repos != nil {
				if repo, ok := repos[key]; ok {
					if repo.CodeRepo == "" && repo.CIRepo == "" {
						continue
					}
					dep.SourceCode = ServiceDependencySourceCode{
						CodeRepo: repo.CodeRepo,
						CiCdRepo: repo.CIRepo,
					}
					deps[i] = dep
				}
			}
		}
	}

	return GetServiceDependencyGraphResponse{
		Dependency:                  deps,
		DependencyStartTime:         startTime,
		DependencyEndTime:           endTime,
		DependencyWorkloadName:      workload,
		DependencyWorkloadNamespace: namespace,
	}, nil
}

func QueryLogs(ctx security.RequestContext, request LogQueryRequest) (core.ObservabilityLogResponse, error) {
	if err := checkObservabilityUse(ctx, request.AccountId, "logs", request.LogProvider, request.LogProviderSource); err != nil {
		return core.ObservabilityLogResponse{}, err
	}
	// Count mode refuses a line limit; its own group limit is in QueryRequest.Count.
	counting := request.QueryRequest != nil && request.QueryRequest.Count != nil
	if request.Limit == 0 && !counting {
		request.Limit = 1000
	}

	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "logs_query",
		},
		"input": map[string]any{
			"request": request,
		},
	}

	observabilityResp := core.ObservabilityLogResponse{
		Metadata: core.ObservabilityLogMetadata{
			StartTime: request.StartTime,
			EndTime:   request.EndTime,
			Limit:     request.Limit,
			Query:     request.Query,
			Provider:  request.LogProvider,
		},
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(request.AccountId)
		if err != nil {
			return observabilityResp, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return observabilityResp, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/logs", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().EffectiveUserIdForRPC(),
	}), common.HttpWithJsonBody(queryPayload))

	if err != nil {
		return observabilityResp, fmt.Errorf("services: logs, unable to process request: %v", err)
	}
	defer func() {
		if resp.Body != nil {
			if err := resp.Body.Close(); err != nil {
				slog.Info("services_server: failed to close response body", "error", err)
			}
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return observabilityResp, err
	}

	if resp.StatusCode == 401 {
		return observabilityResp, fmt.Errorf("unauthorized: %v", string(jsonBody))
	}

	// On any non-200 the services server returns an error object (e.g.
	// {"message":"..."}); surface its message when present.
	if resp.StatusCode != 200 {
		var errResp struct {
			Message string `json:"message"`
		}
		if unmarshalErr := common.UnmarshalJson(jsonBody, &errResp); unmarshalErr == nil && errResp.Message != "" {
			return observabilityResp, fmt.Errorf("services: logs query error: %s", errResp.Message)
		}
		return observabilityResp, fmt.Errorf("services: logs, unexpected response (status %d): %s", resp.StatusCode, string(jsonBody))
	}

	// Success: the services server returns {logs, query, provider, suggestion}. Carry the
	// query/provider it actually executed into the metadata so the agent and UI can report
	// which query produced these logs (the request query is empty on the canonical
	// where-clause path). suggestion is set instead of a 400 when the ValidateRequest
	// empty-result diagnosis found an actionable fix (unknown label name/value) — see
	// ObservabilityLogResponse.Suggestion.
	var body struct {
		Logs       []core.ObservabilityLog `json:"logs"`
		Query      string                  `json:"query"`
		Provider   string                  `json:"provider"`
		Suggestion string                  `json:"suggestion"`
		// Partial: the backend stopped before reading the whole window without
		// reaching the limit, so Logs are the newest matches, not all of them.
		Partial bool `json:"partial"`
		// Total / TotalRelation: the backend's own match count, when it reports one
		// with the result (Elasticsearch); absent otherwise.
		Total         *int64 `json:"total"`
		TotalRelation string `json:"total_relation"`
		// Mode is "count" for a count-mode answer, which carries the fields below
		// instead of lines.
		Mode       string                                 `json:"mode"`
		Series     []core.ObservabilityMetricsQuerySeries `json:"series"`
		SeriesNote string                                 `json:"series_note"`
		Truncated  bool                                   `json:"truncated"`
		Count      *core.ObservabilityLogCountDetails     `json:"count"`
		// EmptyReason / EmptyIsAuthoritative: why an empty line read is empty, and
		// whether the source holds every workload's logs. Absent from older servers.
		EmptyReason          string `json:"empty_reason"`
		EmptyIsAuthoritative bool   `json:"empty_is_authoritative"`
	}
	if err = common.UnmarshalJson(jsonBody, &body); err != nil {
		return observabilityResp, err
	}

	observabilityResp.Logs = body.Logs
	observabilityResp.Suggestion = body.Suggestion
	observabilityResp.EmptyReason = body.EmptyReason
	observabilityResp.EmptyIsAuthoritative = body.EmptyIsAuthoritative
	if body.Query != "" {
		observabilityResp.Metadata.Query = body.Query
	}
	if body.Provider != "" {
		observabilityResp.Metadata.Provider = body.Provider
	}
	if body.Mode == core.LogResultModeCount {
		// The backend's exact count of every matching line, not a read that can stop
		// at a limit: no coverage. Its window is the one counted, which an interval
		// widens to whole buckets.
		observabilityResp.Mode = body.Mode
		observabilityResp.Total = body.Total
		observabilityResp.TotalRelation = body.TotalRelation
		observabilityResp.Series = body.Series
		observabilityResp.SeriesNote = body.SeriesNote
		observabilityResp.Truncated = body.Truncated
		observabilityResp.Count = body.Count
		if body.Count != nil {
			observabilityResp.Metadata.StartTime = body.Count.StartTime
			observabilityResp.Metadata.EndTime = body.Count.EndTime
		}
		return observabilityResp, nil
	}
	observabilityResp.Coverage = core.NewObservabilityLogCoverage(body.Logs, request.Limit, request.StartTime, request.EndTime)
	if body.Partial {
		observabilityResp.Coverage = core.NewPartialObservabilityLogCoverage(body.Logs, request.Limit, request.StartTime, request.EndTime)
	}
	observabilityResp.Coverage = core.WithBackendLogTotal(observabilityResp.Coverage, body.Logs, request.Limit, request.StartTime, request.EndTime, body.Total, body.TotalRelation)

	return observabilityResp, nil
}

// OutputLogQuery carries just the resolved provider-native query text — no log
// data. Mirrors api-server's observability.OutputLogQuery (the logs_get_query
// action's response shape).
type OutputLogQuery struct {
	Query string `json:"query"`
}

// GetLogsQuery resolves a canonical where-clause (or pre-built query) into the
// provider-native query text via the logs_get_query action, WITHOUT executing
// it against the real backend or fetching any log data — the query-preview
// counterpart to QueryLogs. Used by ai_generate_log_query, whose job is only to
// fill in the query bar; running the real query for every "generate" click
// wasted backend load and network bytes for data the caller always discarded.
func GetLogsQuery(ctx security.RequestContext, request LogQueryRequest) (OutputLogQuery, error) {
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "logs_get_query",
		},
		"input": map[string]any{
			"request": request,
		},
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(request.AccountId)
		if err != nil {
			return OutputLogQuery{}, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return OutputLogQuery{}, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/logs", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().EffectiveUserIdForRPC(),
	}), common.HttpWithJsonBody(queryPayload))
	if err != nil {
		return OutputLogQuery{}, fmt.Errorf("services: logs_get_query, unable to process request: %v", err)
	}
	defer func() {
		if resp.Body != nil {
			if err := resp.Body.Close(); err != nil {
				slog.Info("services_server: failed to close response body", "error", err)
			}
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return OutputLogQuery{}, err
	}

	if resp.StatusCode == 401 {
		return OutputLogQuery{}, fmt.Errorf("unauthorized: %v", string(jsonBody))
	}
	if resp.StatusCode != 200 {
		var errResp struct {
			Message string `json:"message"`
		}
		if unmarshalErr := common.UnmarshalJson(jsonBody, &errResp); unmarshalErr == nil && errResp.Message != "" {
			return OutputLogQuery{}, fmt.Errorf("services: logs_get_query error: %s", errResp.Message)
		}
		return OutputLogQuery{}, fmt.Errorf("services: logs_get_query, unexpected response (status %d): %s", resp.StatusCode, string(jsonBody))
	}

	var output OutputLogQuery
	if err = common.UnmarshalJson(jsonBody, &output); err != nil {
		return OutputLogQuery{}, err
	}
	return output, nil
}

func QueryTraces(ctx security.RequestContext, request core.ObservabilityTracesV3Request) (core.ObservabilityTraceResponse, error) {
	if err := checkObservabilityUse(ctx, request.AccountId, "traces", request.ProviderType, request.ProviderSource); err != nil {
		return core.ObservabilityTraceResponse{}, err
	}
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "traces_query",
		},
		"input": map[string]any{
			"request": request,
		},
	}

	observabilityResp := core.ObservabilityTraceResponse{
		Metadata: core.ObservabilityTraceMetadata{
			StartTime: request.StartTime,
			EndTime:   request.EndTime,
			Limit:     request.Limit,
			Query:     request.Query,
			Provider:  request.ProviderType,
		},
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(request.AccountId)
		if err != nil {
			return observabilityResp, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return observabilityResp, errors.New("tenant id is empty")
	}
	jsonBodyTemp := common.HttpWithJsonBody(queryPayload)

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/traces", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().EffectiveUserIdForRPC(),
	}), jsonBodyTemp)

	if err != nil {
		return observabilityResp, fmt.Errorf("services: traces, unable to process request: %v", err)
	}
	defer func() {
		if resp.Body != nil {
			if err := resp.Body.Close(); err != nil {
				slog.Info("services_server: failed to close response body", "error", err)
			}
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return observabilityResp, err
	}

	if resp.StatusCode == 401 {
		return observabilityResp, fmt.Errorf("unauthorized: %v", string(jsonBody))
	}

	// Any non-2xx is a real failure and must surface as an error. The services-server
	// trace handler returns HTTP 400 when the (LLM-generated) SQL is invalid — e.g. it
	// references a column that does not exist in the traces_view projection. Previously
	// only 401/500 were treated as errors, so a 400 error body silently unmarshalled
	// into an empty trace slice with a nil error, and the agent read a failed query as
	// "no traces exist". Returning the error lets the agent reflect and fix its query.
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return observabilityResp, fmt.Errorf("services: traces query failed (status %d): %s", resp.StatusCode, string(jsonBody))
	}

	if err := decodeTraceQueryBody(jsonBody, &observabilityResp); err != nil {
		return observabilityResp, err
	}

	return observabilityResp, nil
}

// decodeTraceQueryBody fills the trace response from the services-server body, tolerating rollout
// version skew in both directions: an older services-server returns the bare []ObservabilityTrace
// array, a newer one may return either object shape. The body shape is decided by peeking the
// first non-whitespace byte ('{' → object, else array) so a large payload is unmarshaled once.
func decodeTraceQueryBody(jsonBody []byte, observabilityResp *core.ObservabilityTraceResponse) error {
	// Three body shapes reach here, distinguished by the first non-space byte:
	//   {"result":{columns,…}}          the free-form ClickHouse path (IncludeRawResult)
	//   {"traces":[…],"suggestion":"…", the validated path (ValidateRequest), where an empty
	//    "query":"…","provider":"…"}    result carries the diagnosis of why it is empty plus
	//                                   the query that ran and the provider that answered
	//   [ … ]                           the plain typed span array every other caller gets
	// The two object shapes are decoded together rather than branched on includeRaw: a raw
	// request whose provider returned no raw table falls through server-side to the typed path,
	// so it can legitimately come back as the envelope.
	if firstNonSpaceByte(jsonBody) == '{' {
		var objResp struct {
			Result     *core.ObservabilityTraceRawTable `json:"result"`
			Traces     []core.ObservabilityTrace        `json:"traces"`
			Suggestion string                           `json:"suggestion"`
			Query      string                           `json:"query"`
			Provider   string                           `json:"provider"`
		}
		if err := common.UnmarshalJson(jsonBody, &objResp); err != nil {
			return err
		}
		observabilityResp.Result = objResp.Result
		observabilityResp.Traces = objResp.Traces
		observabilityResp.Suggestion = objResp.Suggestion
		// Carry the query/provider services-server actually executed into the metadata so the
		// agent can report them on an empty result (#37406) — the canonical path sends both
		// fields empty, so the request-seeded values below are placeholders. Guarded on
		// non-empty: an older services-server, or a raw-table body, omits them and the seed
		// (the requested provider) must survive. Mirrors the log path above.
		if objResp.Query != "" {
			observabilityResp.Metadata.Query = objResp.Query
		}
		if objResp.Provider != "" {
			observabilityResp.Metadata.Provider = objResp.Provider
		}
		return nil
	}

	response := make([]core.ObservabilityTrace, 0, 100)
	if err := common.UnmarshalJson(jsonBody, &response); err != nil {
		return err
	}
	observabilityResp.Traces = response
	return nil
}

// firstNonSpaceByte returns the first non-whitespace byte of b, or 0 if b is empty/all whitespace.
func firstNonSpaceByte(b []byte) byte {
	for _, c := range b {
		if c == ' ' || c == '\t' || c == '\r' || c == '\n' {
			continue
		}
		return c
	}
	return 0
}

func QueryLogLabels(ctx security.RequestContext, accountId string, provider ObservabilityProvider) (core.ObservabilityLogLabelResponse, error) {
	if err := checkObservabilityUse(ctx, accountId, "logs", provider.Provider, provider.IntegrationSource); err != nil {
		return core.ObservabilityLogLabelResponse{}, err
	}

	if provider.IntegrationSource == "" {
		provider.IntegrationSource = "agent"
	}
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "logs_list_labels",
		},
		"input": map[string]any{
			"request": map[string]any{
				"account_id":          accountId,
				"log_provider":        provider.Provider,
				"log_provider_source": provider.IntegrationSource,
				"start_time":          time.Now().Add(-1 * time.Hour).UnixMilli(),
				"end_time":            time.Now().UnixMilli(),
			},
		},
	}

	if strings.EqualFold(provider.Provider, "ES") || strings.EqualFold(provider.Provider, "elasticsearch") {
		esIndex := provider.DefaultIndex
		if esIndex == "" {
			esIndex = utils.GetESAccountIndexConfig(accountId, "logs").DefaultIndex
		}
		// An empty index is fine — logs_list_labels resolves the account default
		// server-side. fetch_index is deliberately unset: it now asks for the
		// index list, and this caller wants fields, which is the default.
		queryPayload["input"].(map[string]any)["request"].(map[string]any)["request"] = map[string]any{
			"index": esIndex,
		}
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(accountId)
		if err != nil {
			return core.ObservabilityLogLabelResponse{}, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return core.ObservabilityLogLabelResponse{}, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/logs", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().EffectiveUserIdForRPC(),
	}), common.HttpWithJsonBody(queryPayload))

	if err != nil {
		return core.ObservabilityLogLabelResponse{}, fmt.Errorf("services: loglabels, unable to process request: %v", err)
	}
	defer func() {
		if resp.Body != nil {
			if err := resp.Body.Close(); err != nil {
				slog.Info("services_server: failed to close response body", "error", err)
			}
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return core.ObservabilityLogLabelResponse{}, err
	}

	if resp.StatusCode == 401 {
		return core.ObservabilityLogLabelResponse{}, fmt.Errorf("unauthorized: %v", string(jsonBody))
	}

	if resp.StatusCode == 500 {
		return core.ObservabilityLogLabelResponse{}, fmt.Errorf("internal Server Error from Services Server, %v", string(jsonBody))
	}

	response := make([]core.ObservabilityLogLabel, 0, 100)

	err = common.UnmarshalJson(jsonBody, &response)
	if err != nil {
		return core.ObservabilityLogLabelResponse{}, err
	}

	slog.Info("services_server: QueryLogLabels complete", "account_id", accountId, "provider", provider.Provider, "status_code", resp.StatusCode, "label_count", len(response))
	return core.ObservabilityLogLabelResponse{Labels: response}, nil
}

// QueryTraceLabels calls the traces_list_labels action and returns the label names
// available for the account's trace provider — the authoritative set of canonical
// fields ∪ merged label mapping ∪ backend-discovered span/resource attribute keys.
// Mirrors QueryLogLabels; the v2 traces agent uses it for live, per-account field
// discovery (the trace counterpart of the log agent's get_labels call).
func QueryTraceLabels(ctx security.RequestContext, accountId string, provider ObservabilityProvider) ([]string, error) {
	if err := checkObservabilityUse(ctx, accountId, "traces", provider.Provider, provider.IntegrationSource); err != nil {
		return nil, err
	}
	if provider.IntegrationSource == "" {
		provider.IntegrationSource = "agent"
	}
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "traces_list_labels",
		},
		"input": map[string]any{
			"request": map[string]any{
				"account_id":      accountId,
				"provider_type":   provider.Provider,
				"provider_source": provider.IntegrationSource,
				"start_time":      time.Now().Add(-1 * time.Hour).UnixMilli(),
				"end_time":        time.Now().UnixMilli(),
			},
		},
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(accountId)
		if err != nil {
			return nil, err
		}
		tenant = tenant1
	}
	if tenant == "" {
		return nil, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/traces", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().EffectiveUserIdForRPC(),
	}), common.HttpWithJsonBody(queryPayload))
	if err != nil {
		return nil, fmt.Errorf("services: tracelabels, unable to process request: %v", err)
	}
	defer func() {
		if resp.Body != nil {
			if err := resp.Body.Close(); err != nil {
				slog.Info("services_server: failed to close response body", "error", err)
			}
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == 401 {
		return nil, fmt.Errorf("unauthorized: %v", string(jsonBody))
	}
	if resp.StatusCode == 500 {
		return nil, fmt.Errorf("internal Server Error from Services Server, %v", string(jsonBody))
	}

	// traces_list_labels returns { "labels": [ { "label": "...", "attributes": {...} } ] }.
	var parsed struct {
		Labels []struct {
			Label string `json:"label"`
		} `json:"labels"`
	}
	if err := common.UnmarshalJson(jsonBody, &parsed); err != nil {
		return nil, err
	}
	names := make([]string, 0, len(parsed.Labels))
	for _, l := range parsed.Labels {
		if l.Label != "" {
			names = append(names, l.Label)
		}
	}
	return names, nil
}

// ProviderCapabilities is the subset of get_default_provider's `capabilities`
// block the llm-server consumes. The backend returns more fields (service map,
// heatmap, raw query, etc.); only the operator set is parsed here.
type ProviderCapabilities struct {
	// SupportedOperators are the backend-authoritative query operators for this
	// provider+type, runtime-detected per source. Injected into the
	// log-query-generator prompt so the LLM only emits operators the backend can
	// actually execute (e.g. Signoz lacks `_ilike`, Pinot lacks `_in`). Empty
	// when the backend omits the capabilities block — callers fall back to a
	// static default operator list.
	SupportedOperators []string `json:"supported_operators"`
	// LabelMappings is the backend's canonical→provider field map for this
	// provider+type (e.g. `pod`→`kubernetes.pod_name.keyword`). The canonical
	// fetch_logs v2 path advertises these canonical entity names to the LLM so it
	// emits a provider-independent where clause that services-server resolves.
	// Empty when the backend omits it — callers fall back to provider-native labels.
	LabelMappings map[string]string `json:"label_mappings"`
	// CanonicalFields is the provider-independent log vocabulary this backend will
	// resolve, minus anything it declares it cannot (services-server subtracts
	// GetIgnoredQueryRequestKeys — e.g. Dynatrace and New Relic strip `trace_id`).
	//
	// This is the list the query generator should advertise, and it is why
	// llm-server no longer invents a field name of its own: before #39573 nothing
	// told it what the backend accepted, so QueryLabels stapled a synthetic `_body`
	// onto every provider. Empty when the backend predates that — callers fall back
	// to the old behaviour. Logs only; traces and metrics leave it unset.
	CanonicalFields []string `json:"canonical_fields"`
	// SupportsLogCount says the backend can count matching log lines itself
	// (logs_query count mode, LogsQueryBuilderRequest.Count). False when the backend
	// omits it, which keeps the line read.
	SupportsLogCount bool `json:"supports_log_count"`
}

type ObservabilityProvider struct {
	// Wire key must be snake_case to match api-server's DefaultProviderResponse.
	IntegrationSource string `json:"integration_source"`
	Provider          string `json:"provider"`
	// IntegrationId is the integrations.id behind Provider+IntegrationSource,
	// empty only for a provider with no integration row behind it (the
	// cluster agent's own backend, a cloud provider's monitoring). Lets a
	// caller check an integration-scoped grant against the exact entry
	// instead of only its type.
	IntegrationId string `json:"integration_id"`
	// DefaultIndex is the backend's account-default log index/pattern as
	// returned by the get_default_provider action (empty for backends that
	// have no index concept, e.g. Loki). Surfaced into the query-generator
	// prompt so the LLM knows what omitting the `index` field resolves to.
	DefaultIndex string `json:"default_index"`
	// Capabilities carries the backend's per-provider capability block (the
	// operator set is the only part consumed today). Empty when get_default_provider
	// omits it.
	Capabilities ProviderCapabilities `json:"capabilities"`
}

// requestedProvider optionally pins resolution to a specific provider (e.g.
// "loki") instead of the account's default for providerType — mirrors
// DefaultProvider.Provider on the api-server side (used by the logs tab's
// provider switcher). Empty keeps the existing default-provider behavior.
func GetObservabilityProvider(ctx security.RequestContext, accountId, provider, requestedProvider string) (ObservabilityProvider, error) {
	return getObservabilityProviderForSource(ctx, accountId, provider, requestedProvider, "")
}

// getObservabilityProviderForSource is GetObservabilityProvider, plus source
// to pin resolution to one exact row (mirrors DefaultProvider.ProviderSource
// on the api-server side) instead of the account's unpinned default — used by
// checkObservabilityUse, which already knows the source and needs the id of
// the one row it names rather than whichever row would otherwise win as
// default. Kept unexported and separate from GetObservabilityProvider so its
// nine existing, unrelated callers (none of which have a source to pin) keep
// their exact current behavior untouched.
func getObservabilityProviderForSource(ctx security.RequestContext, accountId, provider, requestedProvider, source string) (ObservabilityProvider, error) {
	status, jsonBody, err := requestObservabilityProvider(ctx, accountId, provider, requestedProvider, source)
	if err != nil {
		return ObservabilityProvider{}, err
	}
	if status == 401 {
		return ObservabilityProvider{}, fmt.Errorf("GetObservabilityProvider unauthorized: %v", string(jsonBody))
	}
	if status == 500 {
		return ObservabilityProvider{}, fmt.Errorf("GetObservabilityProvider internal Server Error from Services Server, %v", string(jsonBody))
	}
	var response ObservabilityProvider
	if err := common.UnmarshalJson(jsonBody, &response); err != nil {
		return ObservabilityProvider{}, err
	}

	return response, nil
}

// AccountHasObservabilityProvider reports whether services-server resolves a
// provider of providerType ("metrics", "logs" or "traces") for the account.
// Unlike GetObservabilityProvider, any answer but 200 is an error, so a refused
// or failed lookup never reads as "no provider".
func AccountHasObservabilityProvider(ctx security.RequestContext, accountId, providerType string) (bool, error) {
	status, jsonBody, err := requestObservabilityProvider(ctx, accountId, providerType, "", "")
	if err != nil {
		return false, err
	}
	if status != http.StatusOK {
		return false, fmt.Errorf("services: get_default_provider returned status %d", status)
	}
	var response ObservabilityProvider
	if err := common.UnmarshalJson(jsonBody, &response); err != nil {
		return false, fmt.Errorf("services: failed to parse get_default_provider: %w", err)
	}
	return response.Provider != "", nil
}

// requestObservabilityProvider calls services-server's get_default_provider and
// returns its status and body.
func requestObservabilityProvider(ctx security.RequestContext, accountId, provider, requestedProvider, source string) (int, []byte, error) {
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "get_default_provider",
		},
		"input": map[string]any{
			"request": map[string]any{
				"account_id":      accountId,
				"provider_type":   provider,
				"provider":        requestedProvider,
				"provider_source": source,
			},
		},
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(accountId)
		if err != nil {
			return 0, nil, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return 0, nil, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/provider", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
	}), common.HttpWithJsonBody(queryPayload))
	if err != nil {
		return 0, nil, fmt.Errorf("services: GetObservabilityProvider unable to process request: %v", err)
	}
	defer func() {
		if resp.Body != nil {
			if err := resp.Body.Close(); err != nil {
				slog.Info("services: GetObservabilityProvider: failed to close response body", "error", err)
			}
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, jsonBody, nil
}

func CreateIntegrationConfig(ctx security.RequestContext, serviceRequest IntegrationCreateConfig) (map[string]any, error) {
	response := make(map[string]any)

	resp, err := common.HttpPost(
		fmt.Sprintf("%s/rpc/integration", config.Config.ServiceEndpoint),
		common.HttpWithHeaders(map[string]string{
			"Content-Type":   contentTypeJson,
			"Accept":         contentTypeJson,
			"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		}),
		common.HttpWithJsonBody(serviceRequest),
	)
	if err != nil {
		return response, fmt.Errorf("services: integrations, unable to process request: %v", err)
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			slog.Info("services_server: failed to close response body", "error", cerr)
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return response, fmt.Errorf("failed to read response body: %v", err)
	}

	if resp.StatusCode == 401 {
		return response, fmt.Errorf("unauthorized: %s", string(jsonBody))
	}
	if resp.StatusCode == 500 {
		return response, fmt.Errorf("internal server error from services server: %s", string(jsonBody))
	}

	var responseData map[string]any
	if err := common.UnmarshalJson(jsonBody, &responseData); err != nil {
		return response, fmt.Errorf("failed to unmarshal response: %v", err)
	}

	return responseData, nil
}

func ListMetricsSeries(ctx security.RequestContext, accountId, provider, filter string) (core.ObservabilityMetricsSeriesResponse, error) {
	if err := checkObservabilityUse(ctx, accountId, "metrics", provider, ""); err != nil {
		return core.ObservabilityMetricsSeriesResponse{}, err
	}
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "metrics_list_names",
		},
		"input": map[string]any{
			"request": map[string]any{
				"account_id":      accountId,
				"metric_provider": provider,
			},
		},
	}

	if filter != "" {
		if req, ok := queryPayload["input"].(map[string]any)["request"].(map[string]any); ok {
			req["metric"] = filter
		}
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(accountId)
		if err != nil {
			return core.ObservabilityMetricsSeriesResponse{}, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return core.ObservabilityMetricsSeriesResponse{}, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/metrics", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().EffectiveUserIdForRPC(),
	}), common.HttpWithJsonBody(queryPayload))

	if err != nil {
		return core.ObservabilityMetricsSeriesResponse{}, fmt.Errorf("services: list_metrics_series, unable to process request: %v", err)
	}
	defer func() {
		if resp.Body != nil {
			if err := resp.Body.Close(); err != nil {
				slog.Info("services_server: failed to close response body", "error", err)
			}
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return core.ObservabilityMetricsSeriesResponse{}, err
	}

	if resp.StatusCode != 200 {
		return core.ObservabilityMetricsSeriesResponse{}, fmt.Errorf("services: metrics_list_names failed with status %d: %s", resp.StatusCode, string(jsonBody))
	}

	response := make([]core.ObservabilityMetricsSeries, 0, 100)

	err = common.UnmarshalJson(jsonBody, &response)
	if err != nil {
		// Try unmarshaling into a map to handle wrapped responses
		var wrappedResponse struct {
			Data []core.ObservabilityMetricsSeries `json:"data"`
		}
		if err2 := common.UnmarshalJson(jsonBody, &wrappedResponse); err2 == nil {
			response = wrappedResponse.Data
		} else {
			return core.ObservabilityMetricsSeriesResponse{}, err
		}
	}

	return core.ObservabilityMetricsSeriesResponse{Series: response}, nil
}

func ListMetricsSeriesLabels(ctx security.RequestContext, accountId, provider, seriesName string) (core.ObservabilityMetricsSeriesLabelsResponse, error) {
	if err := checkObservabilityUse(ctx, accountId, "metrics", provider, ""); err != nil {
		return core.ObservabilityMetricsSeriesLabelsResponse{}, err
	}
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "metrics_list_labels",
		},
		"input": map[string]any{
			"request": map[string]any{
				"account_id":      accountId,
				"metric_provider": provider,
				"metric":          seriesName,
			},
		},
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(accountId)
		if err != nil {
			return core.ObservabilityMetricsSeriesLabelsResponse{}, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return core.ObservabilityMetricsSeriesLabelsResponse{}, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/metrics", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().EffectiveUserIdForRPC(),
	}), common.HttpWithJsonBody(queryPayload))

	if err != nil {
		return core.ObservabilityMetricsSeriesLabelsResponse{}, fmt.Errorf("services: loglabels, unable to process request: %v", err)
	}
	defer func() {
		if resp.Body != nil {
			if err := resp.Body.Close(); err != nil {
				slog.Info("services_server: failed to close response body", "error", err)
			}
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return core.ObservabilityMetricsSeriesLabelsResponse{}, err
	}

	if resp.StatusCode != 200 {
		return core.ObservabilityMetricsSeriesLabelsResponse{}, fmt.Errorf("services: metrics_list_labels failed with status %d: %s", resp.StatusCode, string(jsonBody))
	}

	response := make([]core.ObservabilityMetricsSeriesLabel, 0, 100)

	err = common.UnmarshalJson(jsonBody, &response)
	if err != nil {
		// Try unmarshaling into a map to handle wrapped responses
		var wrappedResponse struct {
			Data []core.ObservabilityMetricsSeriesLabel `json:"data"`
		}
		if err2 := common.UnmarshalJson(jsonBody, &wrappedResponse); err2 == nil {
			response = wrappedResponse.Data
		} else {
			return core.ObservabilityMetricsSeriesLabelsResponse{}, err
		}
	}

	return core.ObservabilityMetricsSeriesLabelsResponse{Labels: response}, nil
}

// ListMetricsSeriesMatch asks the metrics_list_series action which metric families actually
// have series for (namespace, workload), grouped by the (namespace-label, workload-label)
// that found them. It makes workload metric discovery deterministic — the agent picks the
// relevant family from real names instead of guessing default templates and reporting N/A.
// startTime/endTime are unix seconds; pass 0 to let the backend apply its default lookback.
func ListMetricsSeriesMatch(ctx security.RequestContext, accountId, provider, namespace, workload string, startTime, endTime int64) (core.ObservabilityMetricSeriesMatchResponse, error) {
	if accountId == "" {
		return core.ObservabilityMetricSeriesMatchResponse{}, errors.New("account id is empty")
	}
	if err := checkObservabilityUse(ctx, accountId, "metrics", provider, ""); err != nil {
		return core.ObservabilityMetricSeriesMatchResponse{}, err
	}
	request := map[string]any{
		"account_id":      accountId,
		"metric_provider": provider,
		"namespace":       namespace,
		"workload":        workload,
	}
	if startTime > 0 {
		request["start_time"] = startTime
	}
	if endTime > 0 {
		request["end_time"] = endTime
	}
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "metrics_list_series",
		},
		"input": map[string]any{
			"request": request,
		},
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(accountId)
		if err != nil {
			return core.ObservabilityMetricSeriesMatchResponse{}, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return core.ObservabilityMetricSeriesMatchResponse{}, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/metrics", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().EffectiveUserIdForRPC(),
	}), common.HttpWithJsonBody(queryPayload))

	if err != nil {
		return core.ObservabilityMetricSeriesMatchResponse{}, fmt.Errorf("services: metrics_list_series, unable to process request: %v", err)
	}
	defer func() {
		if resp.Body != nil {
			if err := resp.Body.Close(); err != nil {
				slog.Info("services_server: failed to close response body", "error", err)
			}
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return core.ObservabilityMetricSeriesMatchResponse{}, err
	}

	if resp.StatusCode != 200 {
		return core.ObservabilityMetricSeriesMatchResponse{}, fmt.Errorf("services: metrics_list_series failed with status %d: %s", resp.StatusCode, string(jsonBody))
	}

	var response core.ObservabilityMetricSeriesMatchResponse
	if err := common.UnmarshalJson(jsonBody, &response); err != nil {
		// Tolerate a gateway-style {"data": {...}} envelope.
		var wrapped struct {
			Data core.ObservabilityMetricSeriesMatchResponse `json:"data"`
		}
		if err2 := common.UnmarshalJson(jsonBody, &wrapped); err2 == nil {
			response = wrapped.Data
		} else {
			return core.ObservabilityMetricSeriesMatchResponse{}, err
		}
	}

	return response, nil
}

// metricsLabelValuesRequestTimeout bounds the RPC round-trip for a single
// metrics_list_label_values call. Package-level for test override; do not
// mutate at runtime. 60s picks a value comfortably above the ~0.1s median
// and above p95 for legitimate calls, while still short enough that the
// LLM sees the error mid-investigation and can pivot (versus stalling the
// whole conversation until its TTL reap — the observed prod bug pattern).
var metricsLabelValuesRequestTimeout = 60 * time.Second

// ListMetricsSeriesLabelValues fetches values for a given label. For ES/Opensearch, pass
// request with metric_name set to the index pattern (e.g. {"metric_name": "metrics-*"}).
func ListMetricsSeriesLabelValues(ctx security.RequestContext, accountId, provider, label string, request ...map[string]any) (core.ObservabilityMetricsLabelValuesResponse, error) {
	if err := checkObservabilityUse(ctx, accountId, "metrics", provider, ""); err != nil {
		return core.ObservabilityMetricsLabelValuesResponse{}, err
	}
	reqMap := map[string]any{
		"account_id":      accountId,
		"metric_provider": provider,
		"label":           label,
	}
	if len(request) > 0 && request[0] != nil {
		maps.Copy(reqMap, request[0])
	}
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "metrics_list_label_values",
		},
		"input": map[string]any{
			"request": reqMap,
		},
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(accountId)
		if err != nil {
			return core.ObservabilityMetricsLabelValuesResponse{}, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return core.ObservabilityMetricsLabelValuesResponse{}, errors.New("tenant id is empty")
	}

	// Bound the round-trip so a wedged provider (a direct-API Datadog call that
	// skips relay's own 180s×3 budget, or a relay path that somehow escapes it —
	// the two 85-min hangs at 2026-08-03 conv 9591d843 + a9ea0c9e both exceeded
	// relay's ~554s theoretical max) surfaces as an actionable tool error
	// instead of stalling the conversation until its TTL reap.
	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/metrics", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().EffectiveUserIdForRPC(),
	}), common.HttpWithJsonBody(queryPayload), common.HttpWithTimeout(metricsLabelValuesRequestTimeout))

	if err != nil {
		return core.ObservabilityMetricsLabelValuesResponse{}, fmt.Errorf("services: loglabels, unable to process request: %v", err)
	}
	defer func() {
		if resp.Body != nil {
			if err := resp.Body.Close(); err != nil {
				slog.Info("services_server: failed to close response body", "error", err)
			}
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return core.ObservabilityMetricsLabelValuesResponse{}, err
	}

	if resp.StatusCode != 200 {
		return core.ObservabilityMetricsLabelValuesResponse{}, fmt.Errorf("services: metrics_list_label_values failed with status %d: %s", resp.StatusCode, string(jsonBody))
	}

	response := make([]core.ObservabilityMetricsLabelValue, 0, 100)

	err = common.UnmarshalJson(jsonBody, &response)
	if err != nil {
		// Try unmarshaling into a map to handle wrapped responses
		var wrappedResponse struct {
			Data []core.ObservabilityMetricsLabelValue `json:"data"`
		}
		if err2 := common.UnmarshalJson(jsonBody, &wrappedResponse); err2 == nil {
			response = wrappedResponse.Data
		} else {
			return core.ObservabilityMetricsLabelValuesResponse{}, err
		}
	}

	return core.ObservabilityMetricsLabelValuesResponse{Values: response}, nil
}

// QueryMetrics executes a metrics_query action against api-server (e.g. Elasticsearch DSL aggregation).
func QueryMetrics(ctx security.RequestContext, req core.ObservabilityMetricsQueryRequest) (core.ObservabilityMetricsQueryResponse, error) {
	if err := checkObservabilityUse(ctx, req.AccountId, "metrics", req.MetricProvider, ""); err != nil {
		return core.ObservabilityMetricsQueryResponse{}, err
	}
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "metrics_query",
		},
		"input": map[string]any{
			"request": map[string]any{
				"account_id":      req.AccountId,
				"metric_provider": req.MetricProvider,
				"queries":         req.Queries,
				"start_time":      req.StartTime,
				"end_time":        req.EndTime,
				"step_interval":   req.StepInterval,
				"instant":         req.Instant,
				"request":         req.Request,
			},
		},
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(req.AccountId)
		if err != nil {
			return core.ObservabilityMetricsQueryResponse{}, fmt.Errorf("services: query_metrics, unable to resolve tenant: %w", err)
		}
		tenant = tenant1
	}

	if tenant == "" {
		return core.ObservabilityMetricsQueryResponse{}, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/metrics", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().EffectiveUserIdForRPC(),
	}), common.HttpWithJsonBody(queryPayload))

	if err != nil {
		return core.ObservabilityMetricsQueryResponse{}, fmt.Errorf("services: query_metrics, unable to process request: %w", err)
	}
	defer func() {
		if resp.Body != nil {
			if err := resp.Body.Close(); err != nil {
				slog.Info("services_server: failed to close response body", "error", err)
			}
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return core.ObservabilityMetricsQueryResponse{}, fmt.Errorf("services: query_metrics, unable to read response: %w", err)
	}

	if resp.StatusCode != 200 {
		return core.ObservabilityMetricsQueryResponse{}, fmt.Errorf("services: metrics_query failed with status %d: %s", resp.StatusCode, string(jsonBody))
	}

	var response core.ObservabilityMetricsQueryResponse
	err = common.UnmarshalJson(jsonBody, &response)
	if err != nil {
		// Try wrapped response
		var wrappedResponse struct {
			Data core.ObservabilityMetricsQueryResponse `json:"data"`
		}
		if err2 := common.UnmarshalJson(jsonBody, &wrappedResponse); err2 == nil {
			response = wrappedResponse.Data
		} else {
			return core.ObservabilityMetricsQueryResponse{}, fmt.Errorf("services: query_metrics, unable to parse response (direct: %v, wrapped: %v)", err, err2)
		}
	}

	return response, nil
}

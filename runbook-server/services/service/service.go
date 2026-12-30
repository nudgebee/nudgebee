package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"nudgebee/runbook/common"
	"nudgebee/runbook/config"
	"nudgebee/runbook/services/integrations"
	"nudgebee/runbook/services/security"
	"strings"
	"time"
)

const contentTypeJson = "application/json"

func GetResourceID(ctx *security.RequestContext, accountID, namespace, workloadName, workloadType string) (string, error) {
	request := map[string]any{
		"action": Action{
			Name: "k8s_workloads_v2",
		},
		"input": map[string]any{
			"where": map[string]any{
				"account_id": QueryCondition{Eq: accountID},
				"namespace":  QueryCondition{Eq: namespace},
				"name":       QueryCondition{Eq: workloadName},
			},
		},
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/query", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    ctx.GetSecurityContext().GetTenantId(),
		"x-user-id":      ctx.GetSecurityContext().GetUserId(),
	}), common.HttpWithJsonBody(request))

	if err != nil {
		return "", common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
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
		return "", err
	}

	if resp.StatusCode != 200 {
		ctx.GetLogger().Error("services: get_resource_id failed with status", "status", resp.StatusCode, "body", string(jsonBody))
		return "", common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	var responseData map[string]any
	if err := common.UnmarshalJson(jsonBody, &responseData); err != nil {
		return "", err
	}

	if rows, ok := responseData["rows"].([]any); ok && len(rows) > 0 {
		if firstRow, ok := rows[0].(map[string]any); ok {
			if id, ok := firstRow["cloud_resource_id"].(string); ok {
				return id, nil
			}
		}
	}

	return "", nil
}

// GetCloudResourceField looks up a single cloud resource by account, name, type
// and status, then returns the value of the requested field (e.g. "resource_id").
// Returns "" when no matching resource is found.
func GetCloudResourceField(ctx *security.RequestContext, accountID, name, resourceType, status, field string) (string, error) {
	request := map[string]any{
		"action": Action{
			Name: "cloud_resource_v2",
		},
		"input": map[string]any{
			"where": map[string]any{
				"account": QueryCondition{Eq: accountID},
				"name":    QueryCondition{Eq: name},
				"type":    QueryCondition{Eq: resourceType},
				"status":  QueryCondition{Eq: status},
			},
		},
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/query", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    ctx.GetSecurityContext().GetTenantId(),
		"x-user-id":      ctx.GetSecurityContext().GetUserId(),
	}), common.HttpWithJsonBody(request))

	if err != nil {
		return "", common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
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
		return "", err
	}

	if resp.StatusCode != 200 {
		return "", common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	var responseData map[string]any
	if err := common.UnmarshalJson(jsonBody, &responseData); err != nil {
		return "", err
	}

	if rows, ok := responseData["rows"].([]any); ok && len(rows) > 0 {
		if firstRow, ok := rows[0].(map[string]any); ok {
			if val, ok := firstRow[field].(string); ok {
				return val, nil
			}
		}
	}

	return "", nil
}

func ExecuteQuery(ctx *security.RequestContext, serviceRequest ServicesQueryRequest) (map[string]string, error) {
	response := make(map[string]string)

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/query", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
	}), common.HttpWithJsonBody(serviceRequest))

	if err != nil {
		return response, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
	}

	if resp.StatusCode == 401 {
		return response, peerFailure(ctx.GetContext(), resp)
	}

	if resp.StatusCode == 500 {
		return response, peerFailure(ctx.GetContext(), resp)
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Info("services_server: failed to close response body", "error", err)
		}
	}()
	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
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

func ExecuteScanImageQuery(ctx *security.RequestContext, scanImageRequest ScanImageServiceRequest) (map[string]string, error) {
	response := make(map[string]string)

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/recommendation", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
	}), common.HttpWithJsonBody(scanImageRequest))

	if err != nil {
		return response, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
	}

	if resp.StatusCode == 401 {
		return response, peerFailure(ctx.GetContext(), resp)
	}

	if resp.StatusCode == 500 {
		return response, peerFailure(ctx.GetContext(), resp)
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Info("services_server: failed to close response body", "error", err)
		}
	}()
	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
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

func ExecuteScanCisQuery(ctx *security.RequestContext, scanCisRequest ScanCisServiceRequest) (map[string]string, error) {
	response := make(map[string]string)

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/recommendation", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
	}), common.HttpWithJsonBody(scanCisRequest))

	if err != nil {
		return response, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
	}

	if resp.StatusCode == 401 {
		return response, peerFailure(ctx.GetContext(), resp)
	}

	if resp.StatusCode == 500 {
		return response, peerFailure(ctx.GetContext(), resp)
	}

	defer func() {
		if err := resp.Body.Close(); err != nil {
			slog.Info("services: failed to close response body", "error", err)
		}
	}()
	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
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

func QueryLogs(ctx *security.RequestContext, request ObservabilityLogQueryRequest) (ObservabilityLogResponse, error) {
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "logs_list",
		},
		"input": map[string]any{
			"request": request,
		},
	}

	observabilityResp := ObservabilityLogResponse{
		Metadata: ObservabilityLogMetadata{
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
		"x-user-id":      ctx.GetSecurityContext().GetUserId(),
	}), common.HttpWithJsonBody(queryPayload))

	if err != nil {
		return observabilityResp, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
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

	if resp.StatusCode != 200 {
		return observabilityResp, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	// Success: the services server returns {logs, query, provider}. Carry the
	// query/provider it actually executed into the metadata so callers can
	// report which query produced these logs (the request query is empty on the
	// canonical where-clause path).
	var body struct {
		Logs     []ObservabilityLog `json:"logs"`
		Query    string             `json:"query"`
		Provider string             `json:"provider"`
	}
	if err = common.UnmarshalJson(jsonBody, &body); err != nil {
		return observabilityResp, err
	}

	observabilityResp.Logs = body.Logs
	if body.Query != "" {
		observabilityResp.Metadata.Query = body.Query
	}
	if body.Provider != "" {
		observabilityResp.Metadata.Provider = body.Provider
	}

	return observabilityResp, nil
}

func QueryTraces(ctx *security.RequestContext, request ObservabilityTracesV3Request) (ObservabilityTraceResponse, error) {
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "traces_list",
		},
		"input": map[string]any{
			"request": request,
		},
	}

	observabilityResp := ObservabilityTraceResponse{
		Metadata: ObservabilityTraceMetadata{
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
		"x-user-id":      ctx.GetSecurityContext().GetUserId(),
	}), jsonBodyTemp)

	if err != nil {
		return observabilityResp, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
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

	if resp.StatusCode != 200 {
		return observabilityResp, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	// API may return a JSON error object (e.g. {"message":"..."}) with 200 status
	trimmed := bytes.TrimSpace(jsonBody)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		var errResp struct {
			Message string `json:"message"`
		}
		if parseErr := common.UnmarshalJson(jsonBody, &errResp); parseErr == nil && errResp.Message != "" {
			return observabilityResp, fmt.Errorf("traces query error: %s", errResp.Message)
		}
	}

	response := make([]ObservabilityTrace, 0, 100)
	err = common.UnmarshalJson(jsonBody, &response)
	if err != nil {
		return observabilityResp, err
	}

	observabilityResp.Traces = response

	return observabilityResp, nil
}

func QueryLogLabels(ctx *security.RequestContext, accountId string, provider ObservabilityProvider) (ObservabilityLogLabelResponse, error) {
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

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(accountId)
		if err != nil {
			return ObservabilityLogLabelResponse{}, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return ObservabilityLogLabelResponse{}, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/logs", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().GetUserId(),
	}), common.HttpWithJsonBody(queryPayload))

	if err != nil {
		return ObservabilityLogLabelResponse{}, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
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
		return ObservabilityLogLabelResponse{}, err
	}

	if resp.StatusCode == 401 {
		return ObservabilityLogLabelResponse{}, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	if resp.StatusCode == 500 {
		return ObservabilityLogLabelResponse{}, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	response := make([]ObservabilityLogLabel, 0, 100)

	err = common.UnmarshalJson(jsonBody, &response)
	if err != nil {
		return ObservabilityLogLabelResponse{}, err
	}

	return ObservabilityLogLabelResponse{Labels: response}, nil
}

type ObservabilityProvider struct {
	IntegrationSource string `json:"integrationSource"`
	Provider          string `json:"provider"`
}

func GetObservabilityProvider(ctx *security.RequestContext, accountId, provider string) (ObservabilityProvider, error) {
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "get_default_provider",
		},
		"input": map[string]any{
			"request": map[string]any{
				"account_id":    accountId,
				"provider_type": provider,
			},
		},
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(accountId)
		if err != nil {
			return ObservabilityProvider{}, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return ObservabilityProvider{}, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/provider", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
	}), common.HttpWithJsonBody(queryPayload))
	if err != nil {
		return ObservabilityProvider{}, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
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
		return ObservabilityProvider{}, err
	}

	if resp.StatusCode == 401 {
		return ObservabilityProvider{}, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}
	if resp.StatusCode == 500 {
		return ObservabilityProvider{}, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}
	var response ObservabilityProvider
	if err := common.UnmarshalJson(jsonBody, &response); err != nil {
		return ObservabilityProvider{}, err
	}

	return response, nil
}

func CreateIntegrationConfig(ctx *security.RequestContext, serviceRequest IntegrationCreateConfig) (map[string]any, error) {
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
		return response, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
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
		return response, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}
	if resp.StatusCode == 500 {
		return response, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	var responseData map[string]any
	if err := common.UnmarshalJson(jsonBody, &responseData); err != nil {
		return response, fmt.Errorf("failed to unmarshal response: %v", err)
	}

	return responseData, nil
}

func CreatePullRequest(ctx *security.RequestContext, input GitPullRequest) (map[string]any, error) {
	response := make(map[string]any)

	serviceRequest := PullRequestServiceRequest{
		Action: Action{
			Name: "create_pull_request",
		},
		Input: input,
		SessionVariables: SessionVariables{
			UserID:       ctx.GetSecurityContext().GetUserId(),
			UserTenantID: ctx.GetSecurityContext().GetTenantId(),
		},
	}

	resp, err := common.HttpPost(
		fmt.Sprintf("%s/rpc/gitops", config.Config.ServiceEndpoint),
		common.HttpWithHeaders(map[string]string{
			"Content-Type":   contentTypeJson,
			"Accept":         contentTypeJson,
			"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
			"x-tenant-id":    ctx.GetSecurityContext().GetTenantId(),
			"x-user-id":      ctx.GetSecurityContext().GetUserId(),
		}),
		common.HttpWithJsonBody(serviceRequest),
	)

	if err != nil {
		return response, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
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
		return response, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}
	if resp.StatusCode == 500 {
		return response, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	if err := common.UnmarshalJson(jsonBody, &response); err != nil {
		return response, fmt.Errorf("failed to unmarshal response: %v", err)
	}

	return response, nil
}

func RaisePR(ctx *security.RequestContext, input GitPushRequest) (string, error) {

	if input.ProviderConfig.Name == "" {
		integrationConfigs, err := integrations.ListIntegrationsByType(ctx, input.AccountID, "github")
		if err != nil {
			return "", fmt.Errorf("failed to get integration details: %w", err)
		}

		if len(integrationConfigs) > 0 {
			input.ProviderConfig.Name = integrationConfigs[0].Name
		} else {
			return "", fmt.Errorf("no github integration found for account: %s", input.AccountID)
		}
	}

	serviceRequest := PushRequestServiceRequest{
		Action: Action{
			Name: "pr_raise",
		},
		Input: input,
	}

	resp, err := common.HttpPost(
		fmt.Sprintf("%s/rpc/pr-raise", config.Config.ServiceEndpoint),
		common.HttpWithHeaders(map[string]string{
			"Content-Type":   contentTypeJson,
			"Accept":         contentTypeJson,
			"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
			"x-tenant-id":    input.TenantID,
			"x-user-id":      input.CreatedBy,
		}),
		common.HttpWithJsonBody(serviceRequest),
	)

	if err != nil {
		return "", common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
	}

	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			slog.Info("services_server: failed to close response body", "error", cerr)
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", fmt.Errorf("failed to read response body: %v", err)
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	var response PushRequestResponse
	if err := common.UnmarshalJson(jsonBody, &response); err != nil {
		return "", fmt.Errorf("failed to unmarshal response: %v", err)
	}

	if response.Status != "" && response.Status != "InProgress" {
		return "", fmt.Errorf("got %s from service server for PR request", response.Status)
	}

	return response.Resolution.ID, nil
}

func RecommendationResolve(ctx *security.RequestContext, input RecommendationResolutionRequest) (RecommendationResolveResult, error) {
	serviceRequest := map[string]any{
		"action": map[string]any{
			"name": "recommendation_resolve",
		},
		"input": input,
	}

	resp, err := common.HttpPost(
		fmt.Sprintf("%s/rpc/recommendation", config.Config.ServiceEndpoint),
		common.HttpWithHeaders(map[string]string{
			"Content-Type":   contentTypeJson,
			"Accept":         contentTypeJson,
			"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
			"x-tenant-id":    ctx.GetSecurityContext().GetTenantId(),
			"x-user-id":      ctx.GetSecurityContext().GetUserId(),
		}),
		common.HttpWithJsonBody(serviceRequest),
	)

	if err != nil {
		return RecommendationResolveResult{}, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
	}

	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			slog.Info("services_server: failed to close response body", "error", cerr)
		}
	}()

	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return RecommendationResolveResult{}, fmt.Errorf("failed to read response body: %w", err)
	}

	if resp.StatusCode == 401 {
		return RecommendationResolveResult{}, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}
	if resp.StatusCode != 200 {
		return RecommendationResolveResult{}, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	var response struct {
		Status     string `json:"status"`
		PRAction   string `json:"pr_action"`
		Resolution struct {
			ID string `json:"id"`
		} `json:"resolution"`
		Data []struct {
			Message string `json:"message"`
		} `json:"data"`
	}

	if err := common.UnmarshalJson(jsonBody, &response); err != nil {
		return RecommendationResolveResult{}, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	if response.Status != "" && response.Status != "InProgress" {
		return RecommendationResolveResult{}, fmt.Errorf("got %s from service server for PR request", response.Status)
	}

	// The api-server returns one entry carrying the human-readable outcome; older
	// builds and non-PR resolutions may return none, which reads as "no comment".
	var message string
	if len(response.Data) > 0 {
		message = response.Data[0].Message
	}

	return RecommendationResolveResult{
		ID:       response.Resolution.ID,
		PRAction: response.PRAction,
		Message:  message,
	}, nil
}

// ExecuteVerticalRightsizing queues a rightsizing scan through api-server. The scan
// runs later, so success means queued; a refusal comes back as the error.
func ExecuteVerticalRightsizing(ctx *security.RequestContext, input VerticalRightsizingRequest) error {
	serviceRequest := map[string]any{
		"action": Action{Name: "recommendations_execute_vertical_rightsizing"},
		"input":  input,
	}

	// A stuck downstream would otherwise hang the workflow: the client has no overall
	// deadline of its own.
	timeout := time.Duration(config.Config.RunbookServerRelayCommandExecutionTimeoutSeconds) * time.Second

	resp, err := common.HttpPost(
		fmt.Sprintf("%s/rpc/recommendation", config.Config.ServiceEndpoint),
		common.HttpWithHeaders(map[string]string{
			"Content-Type":   contentTypeJson,
			"Accept":         contentTypeJson,
			"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
			"x-tenant-id":    ctx.GetSecurityContext().GetTenantId(),
			"x-user-id":      ctx.GetSecurityContext().GetUserId(),
		}),
		common.HttpWithJsonBody(serviceRequest),
		common.HttpWithTimeout(timeout),
	)
	if err != nil {
		return common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
	}
	defer func() {
		if cerr := resp.Body.Close(); cerr != nil {
			slog.Info("services_server: failed to close response body", "error", cerr)
		}
	}()

	if resp.StatusCode == 200 {
		return nil
	}
	jsonBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("services: execute_vertical_rightsizing, status %d: %w", resp.StatusCode, err)
	}
	return common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
}

func ListMetricsSeries(ctx *security.RequestContext, accountId, provider string) (ObservabilityMetricsSeriesResponse, error) {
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

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(accountId)
		if err != nil {
			return ObservabilityMetricsSeriesResponse{}, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return ObservabilityMetricsSeriesResponse{}, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/metrics", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().GetUserId(),
	}), common.HttpWithJsonBody(queryPayload))

	if err != nil {
		return ObservabilityMetricsSeriesResponse{}, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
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
		return ObservabilityMetricsSeriesResponse{}, err
	}

	if resp.StatusCode == 401 {
		return ObservabilityMetricsSeriesResponse{}, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	if resp.StatusCode == 500 {
		return ObservabilityMetricsSeriesResponse{}, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	response := make([]ObservabilityMetricsSeries, 0, 100)

	err = common.UnmarshalJson(jsonBody, &response)
	if err != nil {
		return ObservabilityMetricsSeriesResponse{}, err
	}

	return ObservabilityMetricsSeriesResponse{Series: response}, nil
}

func ListMetricsSeriesLabels(ctx *security.RequestContext, accountId, provider, seriesName string) (ObservabilityMetricsSeriesLabelsResponse, error) {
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
			return ObservabilityMetricsSeriesLabelsResponse{}, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return ObservabilityMetricsSeriesLabelsResponse{}, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/metrics", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().GetUserId(),
	}), common.HttpWithJsonBody(queryPayload))

	if err != nil {
		return ObservabilityMetricsSeriesLabelsResponse{}, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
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
		return ObservabilityMetricsSeriesLabelsResponse{}, err
	}

	if resp.StatusCode == 401 {
		return ObservabilityMetricsSeriesLabelsResponse{}, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	if resp.StatusCode == 500 {
		return ObservabilityMetricsSeriesLabelsResponse{}, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	response := make([]ObservabilityMetricsSeriesLabel, 0, 100)

	err = common.UnmarshalJson(jsonBody, &response)
	if err != nil {
		return ObservabilityMetricsSeriesLabelsResponse{}, err
	}

	return ObservabilityMetricsSeriesLabelsResponse{Labels: response}, nil
}

func ListMetricsSeriesLabelValues(ctx *security.RequestContext, accountId, provider, label string) (ObservabilityMetricsLabelValuesResponse, error) {
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "metrics_list_label_values",
		},
		"input": map[string]any{
			"request": map[string]any{
				"account_id":      accountId,
				"metric_provider": provider,
				"label":           label,
			},
		},
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(accountId)
		if err != nil {
			return ObservabilityMetricsLabelValuesResponse{}, err
		}
		tenant = tenant1
	}

	if tenant == "" {
		return ObservabilityMetricsLabelValuesResponse{}, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/metrics", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().GetUserId(),
	}), common.HttpWithJsonBody(queryPayload))

	if err != nil {
		return ObservabilityMetricsLabelValuesResponse{}, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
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
		return ObservabilityMetricsLabelValuesResponse{}, err
	}

	if resp.StatusCode == 401 {
		return ObservabilityMetricsLabelValuesResponse{}, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	if resp.StatusCode == 500 {
		return ObservabilityMetricsLabelValuesResponse{}, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	response := make([]ObservabilityMetricsLabelValue, 0, 100)

	err = common.UnmarshalJson(jsonBody, &response)
	if err != nil {
		return ObservabilityMetricsLabelValuesResponse{}, err
	}

	return ObservabilityMetricsLabelValuesResponse{Values: response}, nil
}

func QueryMetrics(ctx *security.RequestContext, request ObservabilityMetricsQueryRequest) (ObservabilityMetricsQueryResponse, error) {
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "metrics_list",
		},
		"input": map[string]any{
			"request": request,
		},
	}

	observabilityResp := ObservabilityMetricsQueryResponse{}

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

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/metrics", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().GetUserId(),
	}), jsonBodyTemp)

	if err != nil {
		return observabilityResp, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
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

	if resp.StatusCode != 200 {
		return observabilityResp, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	err = common.UnmarshalJson(jsonBody, &observabilityResp)
	if err != nil {
		return observabilityResp, err
	}

	return observabilityResp, nil
}

func InvestigateEvent(tenantId string, events []Event) ([]string, error) {

	for _, e := range events {
		if err := common.ValidateStruct(e); err != nil {
			return nil, err
		}
	}

	serviceRequest := map[string]any{
		"action": map[string]any{
			"name": "trigger_investigation",
		},
		"input": map[string]any{
			"events": events,
		},
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/event", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenantId,
	}), common.HttpWithJsonBody(serviceRequest))

	if err != nil {
		return nil, common.PeerTransportError(context.Background(), servicesPeer, err)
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

	if resp.StatusCode != 200 {
		return nil, common.PeerResponseError(context.Background(), servicesPeer, resp.StatusCode, jsonBody)
	}

	var responseData map[string]any
	err = json.Unmarshal(jsonBody, &responseData)
	if err != nil {
		return nil, err
	}

	if idsAny, ok := responseData["id"].([]any); ok {
		ids := make([]string, 0, len(idsAny))
		for _, v := range idsAny {
			if id, ok := v.(string); ok {
				ids = append(ids, id)
			}
		}
		return ids, nil
	} else if idsAny, ok := responseData["id"].([]string); ok {
		ids := idsAny
		return ids, nil
	}

	return nil, errors.New("events: unable to process request")
}

// EvidenceSourceWorkflow identifies the automation run that produced an
// evidence. It travels with the append so api-server can stamp it onto each
// element server-side; the Investigate page reads the stamp to show which
// automation a card came from, and RefreshInvestigation reads it to know the
// evidence is not its own to regenerate.
type EvidenceSourceWorkflow struct {
	WorkflowID   string `json:"workflow_id"`
	WorkflowName string `json:"workflow_name"`
	ExecutionID  string `json:"execution_id"`
	// TaskID scopes api-server's "replace my own previous output" rule to one
	// task. Two tasks in the same workflow both attaching evidence is a real
	// shape, and without this the later one deletes the earlier one's cards.
	TaskID string `json:"task_id,omitempty"`
}

// AddEventEvidence appends evidences to an event that already exists, via the
// `add_event_evidence` RPC action.
//
// InvestigateEvent (used by events.store) cannot do this: for an existing
// finding it takes a duplicate branch that deliberately leaves evidences
// untouched, so an automation attaching its output to the event that triggered
// it would silently lose the data. api-server performs the append as a single
// atomic jsonb concatenation, because the playbook enricher pipeline writes the
// same column concurrently.
//
// `source` carries the run's identity. It is sent rather than injected here so
// the stamp is applied once, server-side, where it cannot be omitted or forged
// by a workflow author writing evidence objects by hand.
func AddEventEvidence(tenantId string, eventId string, evidences []any, source EvidenceSourceWorkflow) error {
	if eventId == "" {
		return errors.New("event_id is required")
	}
	if len(evidences) == 0 {
		return errors.New("at least one evidence is required")
	}

	return postEventEvidence(tenantId, map[string]any{
		"event_id":  eventId,
		"evidences": evidences,
	}, source)
}

// AuthoredEvidence is a card an automation author filled in by hand: the type
// they picked plus the fields that type takes. api-server owns the envelope the
// Investigate page reads, and rejects a type it cannot draw — which is the
// point of sending the fields rather than a hand-built evidence object.
type AuthoredEvidence struct {
	Type     string   `json:"type"`
	Title    string   `json:"title,omitempty"`
	Summary  string   `json:"summary,omitempty"`
	Severity string   `json:"severity,omitempty"`
	Content  string   `json:"content,omitempty"`
	JsonData string   `json:"json_data,omitempty"`
	Headers  []string `json:"headers,omitempty"`
	Rows     string   `json:"rows,omitempty"`
	// Group and Variant are optional: cards an automation writes with the same
	// Group on one event are shown as one card with a switch between Variants.
	Group   string `json:"group,omitempty"`
	Variant string `json:"variant,omitempty"`
}

// AddAuthoredEventEvidence attaches one authored card to an existing event.
func AddAuthoredEventEvidence(tenantId string, eventId string, evidence AuthoredEvidence, source EvidenceSourceWorkflow) error {
	if eventId == "" {
		return errors.New("event_id is required")
	}
	if evidence.Type == "" {
		return errors.New("type is required")
	}

	return postEventEvidence(tenantId, map[string]any{
		"event_id": eventId,
		"evidence": evidence,
	}, source)
}

func postEventEvidence(tenantId string, input map[string]any, source EvidenceSourceWorkflow) error {
	// Omitted for a task running outside a workflow context (no id to attribute
	// to); api-server then appends unstamped, exactly as before.
	if source.WorkflowID != "" {
		sourceWorkflow := map[string]any{
			"workflow_id":   source.WorkflowID,
			"workflow_name": source.WorkflowName,
			"execution_id":  source.ExecutionID,
		}
		// Omitted rather than sent empty, matching the `omitempty` on TaskID.
		// Absence is meaningful on the far side: api-server's replace filter
		// treats an element with no task_id as a legacy one, so "unset" and
		// "the empty task" must not arrive looking the same.
		if source.TaskID != "" {
			sourceWorkflow["task_id"] = source.TaskID
		}
		input["source_workflow"] = sourceWorkflow
	}

	serviceRequest := map[string]any{
		"action": map[string]any{
			"name": "add_event_evidence",
		},
		"input": input,
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/event", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenantId,
	}), common.HttpWithJsonBody(serviceRequest))
	if err != nil {
		return common.PeerTransportError(context.Background(), servicesPeer, err)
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
		return err
	}
	if resp.StatusCode != 200 {
		return common.PeerResponseError(context.Background(), servicesPeer, resp.StatusCode, jsonBody)
	}
	return nil
}

// FetchLogGroup invokes the RPC `log_group` action (handler:
// {{SERVICE_API_SERVER_URL}}/rpc/logs-group) which routes by
// (LogProvider, LogProviderSource) to the per-provider
// LogSource.QueryLogGroup implementation on api-server. Use this in place of
// the old PromQL-on-container_log_messages_total approach so cloud (AWS,
// Datadog, NewRelic), SaaS (Signoz, Dynatrace), and ES paths all work.
func FetchLogGroup(ctx *security.RequestContext, request ObservabilityLogGroupQueryRequest) (ObservabilityLogGroupQueryResponse, error) {
	queryPayload := map[string]any{
		"action": map[string]any{
			"name": "log_group",
		},
		"input": map[string]any{
			"request": request,
		},
	}

	tenant := ctx.GetSecurityContext().GetTenantId()
	if tenant == "" {
		tenant1, err := security.GetTenantIdFromAccountId(request.AccountId)
		if err != nil {
			return ObservabilityLogGroupQueryResponse{}, err
		}
		tenant = tenant1
	}
	if tenant == "" {
		return ObservabilityLogGroupQueryResponse{}, errors.New("tenant id is empty")
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/rpc/logs-group", config.Config.ServiceEndpoint), common.HttpWithHeaders(map[string]string{
		"Content-Type":   contentTypeJson,
		"Accept":         contentTypeJson,
		"X-ACTION-TOKEN": config.Config.ServiceApiServerToken,
		"x-tenant-id":    tenant,
		"x-user-id":      ctx.GetSecurityContext().GetUserId(),
	}), common.HttpWithJsonBody(queryPayload))
	if err != nil {
		return ObservabilityLogGroupQueryResponse{}, common.PeerTransportError(ctx.GetContext(), servicesPeer, err)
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
		return ObservabilityLogGroupQueryResponse{}, err
	}

	if resp.StatusCode != 200 {
		return ObservabilityLogGroupQueryResponse{}, common.PeerResponseError(ctx.GetContext(), servicesPeer, resp.StatusCode, jsonBody)
	}

	var response ObservabilityLogGroupQueryResponse
	if err := common.UnmarshalJson(jsonBody, &response); err != nil {
		return ObservabilityLogGroupQueryResponse{}, err
	}
	return response, nil
}

// servicesPeer names services-server in an error a user may read.
const servicesPeer = "Nudgebee API"

// peerFailure is the error for a non-2xx answer whose body was not read yet.
func peerFailure(ctx context.Context, resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	return common.PeerResponseError(ctx, servicesPeer, resp.StatusCode, body)
}

package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"nudgebee/llm/common"
	"nudgebee/llm/knowledge"

	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
)

const (
	nudgebeeDocsModule          = "knowledge_base"
	nudgebeeDocsSource          = knowledge.ProductDocsSource
	nudgebeeDocsResultLimit     = 5
	nudgebeeDocsExcerptMaxRunes = 1600
	nudgebeeDocsOutputMaxRunes  = 6000
	// nudgebeeDocsNoteMaxRunes is held back from the output budget for the
	// cut-off notes, so the result stays within nudgebeeDocsOutputMaxRunes.
	nudgebeeDocsNoteMaxRunes    = 400
	nudgebeeDocsNoResult        = "No matching Nudgebee product documentation was found for this query."
	nudgebeeEventFreshness      = 45 * time.Minute
	nudgebeeDailySyncFreshness  = 36 * time.Hour
	nudgebeeDatasourceFreshness = 30 * time.Minute
	nudgebeeFutureClockSkew     = 5 * time.Minute
)

type nudgebeeProviderErrorClassification struct {
	reasonCode string
	summary    string
	patterns   []string
}

var (
	queryNudgebeeDocs                    = knowledge.QueryRAGCollection
	nudgebeeNow                          = time.Now
	nudgebeeHTMLTags                     = regexp.MustCompile(`(?i)</?[a-z](?:[^'">]|"[^"]*"|'[^']*')*?>`)
	nudgebeeHTTPStatusCode               = regexp.MustCompile(`(?i)\b(?:http(?: status)?|status(?: code)?|response|returned|googleapi: error)\s*[:=]?\s*(401|403|502|503)\b`)
	nudgebeeProviderErrorClassifications = []nudgebeeProviderErrorClassification{
		{reasonCode: "AUTHENTICATION_FAILED", summary: "The provider rejected authentication.", patterns: []string{"authentication failed", "authenticationfailed", "invalid client secret", "invalidclientsecret", "invalid_client", "invalid credentials", "unauthenticated", "authfailure", "invalidclienttokenid", "signaturedoesnotmatch", "expiredtoken", "tokenexpired", "invalidaccesskeyid", "unrecognizedclientexception"}},
		{reasonCode: "AUTHORIZATION_FAILED", summary: "The provider denied permission.", patterns: []string{"authorization failed", "authorizationfailed", "authorizationpermissiondenied", "linkedauthorizationfailed", "permission denied", "permissiondenied", "access denied", "accessdenied", "forbidden", "insufficient permission", "not authorized", "unauthorizedoperation"}},
		{reasonCode: "DNS_FAILED", summary: "The provider endpoint could not be resolved.", patterns: []string{"no such host", "name resolution", "nxdomain", "servfail", "dns lookup"}},
		{reasonCode: "TLS_FAILED", summary: "TLS or certificate validation failed.", patterns: []string{"tls handshake", "x509", "certificate signed", "certificate verify", "certificate validation", "certificate has expired", "ssl certificate"}},
		{reasonCode: "TIMEOUT", summary: "The provider request timed out.", patterns: []string{"context deadline exceeded", "deadline exceeded", "i/o timeout", "request timeout", "request timed out", "connection timed out"}},
		{reasonCode: "ENDPOINT_UNREACHABLE", summary: "The provider endpoint could not be reached.", patterns: []string{"connection refused", "no route to host", "network unreachable", "endpoint unreachable"}},
		{reasonCode: "INVALID_CONFIGURATION", summary: "The provider configuration is invalid or incomplete.", patterns: []string{"invalid configuration", "invalid config", "missing required", "malformed configuration", "invalid endpoint", "invalid subscription", "invalid project"}},
		{reasonCode: "PROVIDER_UNAVAILABLE", summary: "The provider service was unavailable.", patterns: []string{"service unavailable", "provider unavailable", "temporarily unavailable", "bad gateway"}},
		{reasonCode: "NO_RECENT_DATA", summary: "No recent provider data was received.", patterns: []string{"no recent data", "stale data", "no data received"}},
	}
)

const (
	ToolNudgebeeAccountsList         = "nudgebee_accounts_list"
	ToolNudgebeeAccountsCount        = "nudgebee_accounts_count"
	ToolNudgebeeAccountGet           = "nudgebee_account_get"
	ToolNudgebeeIntegrationsList     = "nudgebee_integrations_list"
	ToolNudgebeeIntegrationsCount    = "nudgebee_integrations_count"
	ToolNudgebeeIntegrationGetStatus = "nudgebee_integration_get_status"
	ToolNudgebeeIntegrationDiagnose  = "nudgebee_integration_diagnose"
	ToolNudgebeeAgentHealthGet       = "nudgebee_agent_health_get"
	ToolNudgebeeDocsSearch           = "nudgebee_docs_search"

	ToolNudgebeeNotificationDeliveriesList = "nudgebee_notification_deliveries_list"
	ToolNudgebeeNotificationRulesList      = "nudgebee_notification_rules_list"
)

var nudgebeeAccountColumns = []string{
	"id", "account_name", "account_type", "cloud_provider", "status",
	"sync_status", "synced_at", "agent_synced_at", "created_at",
}

var nudgebeeIntegrationColumns = []string{
	"id", "name", "type", "source", "status", "updated_at", nudgebeeIntegrationHealthColumn,
}

// nudgebeeIntegrationHealthColumn is the list's derived health (#42309). The
// tools return it as "health", next to "status" (the configured on/off state).
const nudgebeeIntegrationHealthColumn = "integration_health"

// nudgebeeIntegrationHealthDescription explains the two fields every integration
// read tool returns, so the planner never reads "enabled" as "working".
const nudgebeeIntegrationHealthDescription = "Each row has 'status', the configured on/off state (for example enabled or disabled; it says nothing about whether the integration works), and 'health', the last known working state from signals Nudgebee already stores: overall.status is healthy, unhealthy or unknown with a reason. nudgebee_integration_get_status also returns scopes, the same per account ('*' when not per account) with last_checked_at; nudgebee_integrations_list returns differing_scopes, the number of accounts whose verdict differs from overall. Unknown means no stored signal covers it; only nudgebee_integration_diagnose actively tests a connection."

// nudgebeeExposeIntegrationHealth renames each row's integration_health to health.
// The query column keeps its own name because "health" is the MCP verdict column.
// With fullScopes false (the list) a row keeps only health.overall and
// differing_scopes, the number of accounts whose verdict differs from it, so a
// long list stays small; nudgebee_integration_get_status returns every scope.
func nudgebeeExposeIntegrationHealth(data string, fullScopes bool) string {
	var wrapped map[string]any
	if json.Unmarshal([]byte(data), &wrapped) != nil {
		return data
	}
	rows, ok := wrapped["rows"].([]any)
	if !ok {
		return data
	}
	for _, r := range rows {
		row, ok := r.(map[string]any)
		if !ok {
			continue
		}
		if health, present := row[nudgebeeIntegrationHealthColumn]; present {
			delete(row, nudgebeeIntegrationHealthColumn)
			if text, isText := health.(string); isText {
				var parsed any
				if json.Unmarshal([]byte(text), &parsed) == nil {
					health = parsed
				}
			}
			if !fullScopes {
				health = nudgebeeSummarizeIntegrationHealth(health)
			}
			row["health"] = health
		}
	}
	b, err := json.Marshal(wrapped)
	if err != nil {
		return data
	}
	return string(b)
}

func nudgebeeSummarizeIntegrationHealth(health any) any {
	h, ok := health.(map[string]any)
	if !ok {
		return health
	}
	overall, _ := h["overall"].(map[string]any)
	overallStatus, _ := overall["status"].(string)
	scopes, _ := h["scopes"].(map[string]any)
	differing := 0
	for _, scope := range scopes {
		entry, _ := scope.(map[string]any)
		if status, _ := entry["status"].(string); status != overallStatus {
			differing++
		}
	}
	return map[string]any{"overall": overall, "differing_scopes": differing}
}

func init() {
	register := func(name string, factory func() core.NBTool) {
		core.RegisterNBToolFactory(name, func(string) (core.NBTool, error) {
			return factory(), nil
		})
	}
	register(ToolNudgebeeAccountsList, func() core.NBTool { return NudgebeeAccountsListTool{} })
	register(ToolNudgebeeAccountsCount, func() core.NBTool { return NudgebeeAccountsCountTool{} })
	register(ToolNudgebeeAccountGet, func() core.NBTool { return NudgebeeAccountGetTool{} })
	register(ToolNudgebeeIntegrationsList, func() core.NBTool { return NudgebeeIntegrationsListTool{} })
	register(ToolNudgebeeIntegrationsCount, func() core.NBTool { return NudgebeeIntegrationsCountTool{} })
	register(ToolNudgebeeIntegrationGetStatus, func() core.NBTool { return NudgebeeIntegrationGetStatusTool{} })
	register(ToolNudgebeeIntegrationDiagnose, func() core.NBTool { return NudgebeeIntegrationDiagnoseTool{} })
	register(ToolNudgebeeAgentHealthGet, func() core.NBTool { return NudgebeeAgentHealthGetTool{} })
	register(ToolNudgebeeDocsSearch, func() core.NBTool { return NudgebeeDocsSearchTool{} })
	register(ToolNudgebeeNotificationDeliveriesList, func() core.NBTool { return NudgebeeNotificationDeliveriesListTool{} })
	register(ToolNudgebeeNotificationRulesList, func() core.NBTool { return NudgebeeNotificationRulesListTool{} })
}

var nudgebeeAgentFeatureKeys = map[string]bool{
	"relayConnection": true, "prometheusConnection": true, "alertManagerConnection": true,
	"logsConnection": true, "nodeAgentConnection": true, "opencostConnection": true,
	"opencostServerSide": true, "tracesEnabled": true, "grafanaEnabled": true,
	"autoScalerEnabled": true, "nodeAgentCount": true, "logsConnectionProvider": true,
	"traceProvider": true, "prometheusRetentionTime": true, "installationNamespace": true,
	"clickhouseLogsConnection": true,
}

// nudgebeeAgentFeatures keeps the allowlisted keys of connection_status, plus
// logsServedBy when the server's provider check found the cluster's logs come from
// the agent's ClickHouse, and logsServedByFailed when that check also found it
// unusable. Only the provider name and whether there was an error are read from the
// check's stamp, never the error text.
func nudgebeeAgentFeatures(connectionStatus map[string]any) map[string]any {
	features := map[string]any{}
	for key, value := range connectionStatus {
		if nudgebeeAgentFeatureKeys[key] {
			features[key] = value
		}
	}
	stamp, _ := connectionStatus["providerStatus"].(map[string]any)
	logs, _ := stamp["logs"].(map[string]any)
	if logs["provider"] == "otel_clickhouse" && logs["source"] == "agent" {
		features["logsServedBy"] = "otel_clickhouse"
		if failed, _ := logs["error"].(string); failed != "" {
			features["logsServedByFailed"] = true
		}
	}
	return features
}

// NudgebeeAgentHealthGetTool returns the platform-recorded collector heartbeat
// and a narrow feature-health allowlist. Raw connection_status includes URLs,
// provider configuration and schedules, so it must never be passed through.
type NudgebeeAgentHealthGetTool struct{}

func (NudgebeeAgentHealthGetTool) Name() string             { return ToolNudgebeeAgentHealthGet }
func (NudgebeeAgentHealthGetTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (NudgebeeAgentHealthGetTool) InferToolRequestType(ctx *security.RequestContext, input, conversation string) (core.ToolRequestType, error) {
	return nudgebeeReadRequestType(ctx, input, conversation)
}
func (NudgebeeAgentHealthGetTool) Description() string {
	return "Get Nudgebee-recorded agent or collector health for one visible account: normalized deployment model and health verdicts, heartbeat or synchronization status, bounded provider failure reason, VM/proxy datasource health, version, Kubernetes metadata, and sanitized feature connectivity. Use for Nudgebee agent disconnected, Prometheus disconnected, datasource, synchronization, or collector health questions. Ready Kubernetes workloads alone do not prove this health. Read-only."
}
func (NudgebeeAgentHealthGetTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{Type: core.ToolSchemaTypeObject, Properties: map[string]core.ToolSchemaProperty{
		"account_id": nudgebeeStringProperty("Optional exact visible account id; defaults to the current account."),
	}, Required: []string{}}
}
func (t NudgebeeAgentHealthGetTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	accountID := nudgebeeStringArg(input, "account_id")
	if accountID == "" {
		// "The current account" is a handed target's account when there is one.
		dataCtx := nbCtx.ForTarget()
		accountID = strings.TrimSpace(dataCtx.AccountId)
	}
	if accountID == "" {
		return triageErrorResponse(errors.New("nudgebee_agent_health_get requires an account id")), nil
	}
	data, err := doNudgebeeQueryRequest(nbCtx, "agents_list_health", map[string]any{
		"columns": []string{"id", "cloud_account_id", "type", "version", "status_message", "status", "last_connected_at", "last_synced_at", "created_at", "k8s_version", "k8s_provider", "connection_status"},
		"where":   map[string]any{"cloud_account_id": map[string]any{"_eq": accountID}},
		"limit":   20,
	})
	if err != nil {
		return triageErrorResponse(err), nil
	}
	var result struct {
		DeploymentModel string           `json:"deployment_model"`
		OverallHealth   string           `json:"overall_health"`
		Rows            []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal([]byte(data), &result); err != nil {
		return triageErrorResponse(errors.New("nudgebee: agent health returned an invalid response")), nil
	}
	normalizedRows := result.Rows[:0]
	for _, row := range result.Rows {
		if row == nil {
			continue
		}
		connectionStatus, _ := row["connection_status"].(map[string]any)
		if encoded, ok := row["connection_status"].(string); ok {
			_ = json.Unmarshal([]byte(encoded), &connectionStatus)
		}
		features := nudgebeeAgentFeatures(connectionStatus)
		row["features"] = features
		deploymentModel := nudgebeeDeploymentModel(row["type"])
		row["deployment_model"] = deploymentModel
		now := nudgebeeNow()
		datasourceHealth := nudgebeeDatasourceHealth(connectionStatus, now)
		synchronizationHealth := nudgebeeSynchronizationHealth(connectionStatus, now)
		row["health_signal"] = map[string]any{
			"kind":        nudgebeeHealthSignalKind(row["type"]),
			"status":      nudgebeeHealthSignalStatus(row["type"], row["status"], synchronizationHealth),
			"observed_at": nudgebeeHealthSignalObservedAt(row["type"], row["last_connected_at"], row["last_synced_at"], connectionStatus["relayLastSeenAt"]),
		}
		featureHealth := nudgebeeFeatureHealthForModel(features, deploymentModel)
		row["feature_health"] = featureHealth
		if len(datasourceHealth) > 0 {
			row["datasource_health"] = datasourceHealth
		}
		if len(synchronizationHealth) > 0 {
			row["synchronization_health"] = synchronizationHealth
		}
		row["overall_health"] = nudgebeeRowHealth(row["type"], row["status"], featureHealth, datasourceHealth, synchronizationHealth)
		if row["deployment_model"] == "agentless_cloud" {
			if healthError, ok := nudgebeeHealthError(row["status_message"]); ok {
				row["health_error"] = healthError
				row["status_message"] = healthError["summary"]
			}
		}
		delete(row, "connection_status")
		delete(row, "last_synced_at")
		normalizedRows = append(normalizedRows, row)
	}
	result.Rows = normalizedRows
	result.DeploymentModel, result.OverallHealth = nudgebeeAggregateHealth(result.Rows)
	encoded, err := json.Marshal(result)
	if err != nil {
		return triageErrorResponse(errors.New("nudgebee: could not format agent health")), nil
	}
	return triageResponse(string(encoded)), nil
}

func nudgebeeHealthError(value any) (map[string]string, bool) {
	rawMessage, ok := value.(string)
	if !ok {
		return nil, false
	}
	message := strings.ToLower(strings.TrimSpace(rawMessage))
	if message == "" {
		return nil, false
	}

	for _, candidate := range nudgebeeProviderErrorClassifications {
		for _, pattern := range candidate.patterns {
			if strings.Contains(message, pattern) {
				return map[string]string{"reason_code": candidate.reasonCode, "summary": candidate.summary}, true
			}
		}
	}
	if matches := nudgebeeHTTPStatusCode.FindStringSubmatch(message); len(matches) == 2 {
		switch matches[1] {
		case "401":
			return map[string]string{"reason_code": "AUTHENTICATION_FAILED", "summary": "The provider rejected authentication."}, true
		case "403":
			return map[string]string{"reason_code": "AUTHORIZATION_FAILED", "summary": "The provider denied permission."}, true
		case "502", "503":
			return map[string]string{"reason_code": "PROVIDER_UNAVAILABLE", "summary": "The provider service was unavailable."}, true
		}
	}
	return map[string]string{"reason_code": "UNKNOWN_FAILURE", "summary": "The provider health check failed."}, true
}

func nudgebeeDeploymentModel(value any) string {
	switch strings.ToLower(strings.TrimSpace(fmt.Sprint(value))) {
	case "k8s", "kubernetes":
		return "kubernetes_agent"
	case "proxy", "vm", "vm_agent":
		return "vm_proxy"
	case "aws", "azure", "gcp", "eventbridge", "gcp_monitoring_webhook":
		return "agentless_cloud"
	default:
		return "unknown"
	}
}

func nudgebeeHealthSignalKind(value any) string {
	switch nudgebeeDeploymentModel(value) {
	case "kubernetes_agent", "vm_proxy":
		return "heartbeat"
	case "agentless_cloud":
		return "synchronization"
	default:
		return "unknown"
	}
}

func nudgebeeHealthSignalStatus(agentType, status any, synchronizationHealth map[string]any) string {
	model := nudgebeeDeploymentModel(agentType)
	if model == "agentless_cloud" {
		return nudgebeeEvidenceHealth(synchronizationHealth)
	}
	if model == "unknown" {
		return "unknown"
	}
	return nudgebeeStatusVerdict(status)
}

func nudgebeeHealthSignalObservedAt(agentType, lastConnectedAt, lastSyncedAt, relayLastSeenAt any) any {
	model := nudgebeeDeploymentModel(agentType)
	if model == "agentless_cloud" {
		return lastSyncedAt
	}
	if model == "unknown" {
		return nil
	}
	// last_connected_at is when the relay session started and does not move while it
	// stays up; the relay's heartbeat (relayLastSeenAt) is the later observation.
	if nudgebeeLaterTime(relayLastSeenAt, lastConnectedAt) {
		return relayLastSeenAt
	}
	return lastConnectedAt
}

// nudgebeeLaterTime reports whether a is an RFC 3339 time after b, or b is not one.
func nudgebeeLaterTime(a, b any) bool {
	as, ok := a.(string)
	if !ok {
		return false
	}
	at, err := time.Parse(time.RFC3339Nano, as)
	if err != nil {
		return false
	}
	bs, _ := b.(string)
	bt, err := time.Parse(time.RFC3339Nano, bs)
	return err != nil || at.After(bt)
}

func nudgebeeStatusVerdict(value any) string {
	switch strings.ToLower(strings.TrimSpace(fmt.Sprint(value))) {
	case "connected", "healthy", "success", "succeeded":
		return "healthy"
	case "not_connected", "disconnected", "unhealthy", "failed", "failure", "error":
		return "disconnected"
	case "stale":
		return "stale"
	default:
		return "unknown"
	}
}

func nudgebeeFeatureHealth(features map[string]any) map[string]string {
	result := map[string]string{}
	connections := map[string]string{
		"relayConnection": "relay", "prometheusConnection": "prometheus",
		"alertManagerConnection": "alertmanager", "logsConnection": "logs",
		"nodeAgentConnection": "node_agents", "opencostConnection": "opencost",
	}
	for key, name := range connections {
		result[name] = nudgebeeConnectionVerdict(features[key])
	}
	// logsConnection is the agent's Loki / Elasticsearch check. ClickHouse logs have
	// their own: ClickHouse answers and the logs table is present. As on the agent page
	// (app/src/utils/logsServedBy.js), the server's provider check finding them
	// unusable reads as down whatever the agent's flag says.
	if features["logsServedBy"] == "otel_clickhouse" {
		result["logs"] = nudgebeeConnectionVerdict(features["clickhouseLogsConnection"])
		if failed, _ := features["logsServedByFailed"].(bool); failed {
			result["logs"] = "disconnected"
		}
	}
	if serverManaged, _ := features["opencostServerSide"].(bool); serverManaged {
		result["opencost"] = "server_managed"
	}
	return result
}

func nudgebeeFeatureHealthForModel(features map[string]any, deploymentModel string) map[string]string {
	switch deploymentModel {
	case "kubernetes_agent":
		return nudgebeeFeatureHealth(features)
	case "vm_proxy":
		return map[string]string{"relay": nudgebeeConnectionVerdict(features["relayConnection"])}
	default:
		return map[string]string{}
	}
}

func nudgebeeConnectionVerdict(value any) string {
	connected, ok := value.(bool)
	if !ok {
		return "unknown"
	}
	if connected {
		return "healthy"
	}
	return "disconnected"
}

func nudgebeeRowHealth(agentType, status any, features map[string]string, datasourceHealth []map[string]any, synchronizationHealth map[string]any) string {
	model := nudgebeeDeploymentModel(agentType)
	if model == "agentless_cloud" {
		return nudgebeeEvidenceHealth(synchronizationHealth)
	}
	if model == "unknown" {
		return "unknown"
	}
	heartbeat := nudgebeeStatusVerdict(status)
	if heartbeat != "healthy" {
		return heartbeat
	}
	if model == "vm_proxy" {
		return nudgebeeDatasourceOverallHealth(datasourceHealth)
	}
	hasUnknown := false
	for _, verdict := range features {
		if verdict == "disconnected" {
			return "degraded"
		}
		if verdict == "unknown" {
			hasUnknown = true
		}
	}
	if hasUnknown {
		return "unknown"
	}
	return "healthy"
}

func nudgebeeDatasourceHealth(connectionStatus map[string]any, now time.Time) []map[string]any {
	rawDatasources, ok := connectionStatus["datasources"].(map[string]any)
	if !ok {
		return nil
	}
	result := make([]map[string]any, 0, len(rawDatasources))
	for _, raw := range rawDatasources {
		datasource, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		observedAt, observed := nudgebeeCanonicalObservedAt(datasource["last_check"], now)
		status := nudgebeeStatusVerdict(datasource["status"])
		if status == "healthy" {
			status = nudgebeeFreshnessVerdict(observedAt, nudgebeeDatasourceFreshness, now)
		}
		normalized := map[string]any{
			"name":       safeString(datasource["name"]),
			"type":       safeString(datasource["type"]),
			"proxy_type": safeString(datasource["proxy_type"]),
			"status":     status,
		}
		if observed {
			normalized["observed_at"] = observedAt
		}
		if healthError, found := nudgebeeHealthError(datasource["error"]); found {
			normalized["status"] = "disconnected"
			normalized["health_error"] = healthError
		}
		result = append(result, normalized)
	}
	sort.Slice(result, func(i, j int) bool {
		leftName, _ := result[i]["name"].(string)
		rightName, _ := result[j]["name"].(string)
		if leftName != rightName {
			return leftName < rightName
		}
		leftType, _ := result[i]["type"].(string)
		rightType, _ := result[j]["type"].(string)
		return leftType < rightType
	})
	return result
}

func nudgebeeDatasourceOverallHealth(datasources []map[string]any) string {
	if len(datasources) == 0 {
		return "unknown"
	}
	overall := "healthy"
	for _, datasource := range datasources {
		status := fmt.Sprint(datasource["status"])
		if status == "disconnected" {
			return "degraded"
		}
		if status == "stale" {
			overall = "stale"
		} else if status == "unknown" && overall != "stale" {
			overall = "unknown"
		}
	}
	return overall
}

func nudgebeeSynchronizationHealth(connectionStatus map[string]any, now time.Time) map[string]any {
	result := map[string]any{}
	for _, feature := range []string{"events", "resources", "recommendations", "spends"} {
		raw, ok := connectionStatus[feature].(map[string]any)
		if !ok {
			continue
		}
		observedAt, observed := nudgebeeFirstObservedAt(now, raw["updated_at"], raw["end"])
		freshness := nudgebeeDailySyncFreshness
		if feature == "events" {
			freshness = nudgebeeEventFreshness
		}
		entry := map[string]any{"status": nudgebeeFreshnessVerdict(observedAt, freshness, now)}
		if observed {
			entry["observed_at"] = observedAt
		}
		if healthError, found := nudgebeeHealthError(raw["err"]); found {
			entry["status"] = "disconnected"
			entry["health_error"] = healthError
		}
		result[feature] = entry
	}
	return result
}

func nudgebeeEvidenceHealth(evidence map[string]any) string {
	if len(evidence) == 0 {
		return "unknown"
	}
	overall := "healthy"
	for _, raw := range evidence {
		entry, ok := raw.(map[string]any)
		if !ok {
			return "unknown"
		}
		switch fmt.Sprint(entry["status"]) {
		case "disconnected":
			return "degraded"
		case "stale":
			overall = "stale"
		case "healthy":
		default:
			return "unknown"
		}
	}
	if overall == "stale" {
		return "stale"
	}
	if len(evidence) < 4 {
		return "unknown"
	}
	return overall
}

func nudgebeeFreshnessVerdict(observedAt any, maxAge time.Duration, now time.Time) string {
	value, ok := observedAt.(string)
	if !ok {
		return "unknown"
	}
	observed, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return "unknown"
	}
	age := now.Sub(observed)
	if age < -nudgebeeFutureClockSkew {
		return "unknown"
	}
	if age > maxAge {
		return "stale"
	}
	return "healthy"
}

func nudgebeeCanonicalObservedAt(value any, now time.Time) (string, bool) {
	text, ok := value.(string)
	if !ok || strings.TrimSpace(text) == "" {
		return "", false
	}
	observed, err := time.Parse(time.RFC3339Nano, text)
	if err != nil || now.Sub(observed) < -nudgebeeFutureClockSkew {
		return "", false
	}
	return observed.UTC().Format(time.RFC3339Nano), true
}

func nudgebeeFirstObservedAt(now time.Time, values ...any) (string, bool) {
	for _, value := range values {
		if observedAt, ok := nudgebeeCanonicalObservedAt(value, now); ok {
			return observedAt, true
		}
	}
	return "", false
}

func safeString(value any) string {
	text, _ := value.(string)
	return strings.TrimSpace(text)
}

func nudgebeeAggregateHealth(rows []map[string]any) (string, string) {
	first := 0
	for first < len(rows) && rows[first] == nil {
		first++
	}
	if first == len(rows) {
		return "unknown", "unknown"
	}
	model := fmt.Sprint(rows[first]["deployment_model"])
	overall := "healthy"
	for _, row := range rows[first:] {
		if row == nil {
			continue
		}
		if fmt.Sprint(row["deployment_model"]) != model {
			model = "mixed"
		}
		candidate := fmt.Sprint(row["overall_health"])
		if nudgebeeHealthSeverity(candidate) > nudgebeeHealthSeverity(overall) {
			overall = candidate
		}
	}
	return model, overall
}

func nudgebeeHealthSeverity(verdict string) int {
	switch verdict {
	case "disconnected":
		return 4
	case "degraded":
		return 3
	case "stale":
		return 2
	case "unknown":
		return 1
	default:
		return 0
	}
}

func nudgebeeStringProperty(description string) core.ToolSchemaProperty {
	return core.ToolSchemaProperty{Type: core.ToolSchemaTypeString, Description: description}
}

func nudgebeeStringArrayProperty(description string) core.ToolSchemaProperty {
	return core.ToolSchemaProperty{
		Type:        core.ToolSchemaTypeArray,
		Description: description,
		Items:       map[string]any{"type": "string"},
	}
}

func nudgebeeLimitProperty() core.ToolSchemaProperty {
	return core.ToolSchemaProperty{
		Type:        core.ToolSchemaTypeInteger,
		Description: "Maximum rows to return (default 20, maximum 100).",
	}
}

func nudgebeeReadRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeRead, nil
}

func nudgebeeStringArg(input core.NBToolCallRequest, key string) string {
	return strings.TrimSpace(stringArg(input, key))
}

func nudgebeeStringSliceArg(input core.NBToolCallRequest, key string) []string {
	val, ok := input.Arguments[key]
	if !ok || val == nil {
		return nil
	}
	switch v := val.(type) {
	case []string:
		var result []string
		for _, s := range v {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				result = append(result, trimmed)
			}
		}
		return result
	case []any:
		var result []string
		for _, item := range v {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					result = append(result, trimmed)
				}
			}
		}
		return result
	case string:
		var result []string
		for _, part := range strings.Split(v, ",") {
			if trimmed := strings.TrimSpace(part); trimmed != "" {
				result = append(result, trimmed)
			}
		}
		return result
	default:
		return nil
	}
}

func normalizeIntegrationCategory(category string) string {
	c := strings.ToLower(strings.TrimSpace(category))
	switch c {
	case "databases":
		return "database"
	case "queues", "messaging_queue", "messaging_queues", "queue":
		return "messaging_queue"
	case "cicd", "ci-cd":
		return "ci_cd"
	case "logs":
		return "log"
	case "traces":
		return "trace"
	case "observability", "observability_platforms", "observabilityplatform":
		return "observability_platform"
	default:
		return c
	}
}

func nudgebeeBuildIntegrationTypeFilters(input core.NBToolCallRequest) (map[string]any, error) {
	exactType := nudgebeeStringArg(input, "type")
	types := nudgebeeStringSliceArg(input, "types")
	category := strings.TrimSpace(nudgebeeStringArg(input, "category"))

	selectorsProvided := 0
	if exactType != "" {
		selectorsProvided++
	}
	if len(types) > 0 {
		selectorsProvided++
	}
	if category != "" {
		selectorsProvided++
	}
	if selectorsProvided > 1 {
		return nil, errors.New("nudgebee: specify at most one of 'category', 'type', or 'types' to filter integrations")
	}

	filters := map[string]any{}
	if category != "" {
		filters["category"] = map[string]any{"_eq": normalizeIntegrationCategory(category)}
	} else if len(types) > 0 {
		filters["type"] = map[string]any{"_in": types}
	} else if exactType != "" {
		filters["type"] = map[string]any{"_eq": exactType}
	}
	return filters, nil
}

func nudgebeeLimit(input core.NBToolCallRequest, defaultLimit int) int {
	limit := defaultLimit
	if limit < 1 {
		limit = 20
	}
	switch value := input.Arguments["limit"].(type) {
	case float64:
		limit = int(value)
	case int:
		limit = value
	}
	if limit < 1 {
		return defaultLimit
	}
	if limit > 100 {
		return 100
	}
	return limit
}

// doNudgebeeQueryRequest is intentionally stricter than doRPCQueryRequest.
// api-server treats a tenant id without a user id as an internal tenant-admin
// call, which is valid for background jobs but would silently elevate an
// interactive Nubi request. Self-awareness tools therefore require a real
// requesting user (or the authorized system user sentinel for automated
// background triage) before crossing the service boundary.
func doNudgebeeQueryRequest(nbCtx core.NbToolContext, action string, input map[string]any) (string, error) {
	if err := requireNudgebeeUser(nbCtx); err != nil {
		return "", err
	}
	return doRPCQueryRequest(nbCtx, action, input)
}

func requireNudgebeeUser(nbCtx core.NbToolContext) error {
	if nbCtx.Ctx == nil || nbCtx.Ctx.GetSecurityContext() == nil {
		return errors.New("nudgebee: authenticated user context is required")
	}
	sc := nbCtx.Ctx.GetSecurityContext()
	// Allow automated background triage / event-analysis flows executing under the system-user sentinel.
	if sc.GetUserId() == security.GetSystemUserId() {
		return nil
	}
	// For interactive requests, require a real user ID so an unauthenticated call cannot elevate to tenant-admin.
	if strings.TrimSpace(sc.GetUserId()) == "" || strings.TrimSpace(sc.EffectiveUserIdForRPC()) == "" {
		return errors.New("nudgebee: requesting user is required; refusing tenant-admin fallback")
	}
	return nil
}

func nudgebeeToolResponse(nbCtx core.NbToolContext, toolName string, action string, input map[string]any) (core.NBToolResponse, error) {
	data, err := doNudgebeeQueryRequest(nbCtx, action, input)
	if err != nil {
		if nbCtx.Ctx != nil {
			nbCtx.Ctx.GetLogger().Warn("nudgebee: read tool failed", "tool", toolName, "action", action, "error", err)
		}
		return triageErrorResponse(err), nil
	}
	if nbCtx.Ctx != nil {
		nbCtx.Ctx.GetLogger().Info("nudgebee: read tool completed", "tool", toolName, "action", action)
	}
	return triageResponse(data), nil
}

// ownAccountOnly narrows an accounts query to the conversation's account when
// the tenant has cross-account access turned off.
func ownAccountOnly(nbCtx core.NbToolContext, where map[string]any) error {
	return ownAccountColumn(nbCtx, where, "id")
}

// ownAccountColumn pins where[column] to the conversation's account when the
// tenant has cross-account access turned off, refusing a query that names
// another account.
func ownAccountColumn(nbCtx core.NbToolContext, where map[string]any, column string) error {
	if allowed, err := crossAccountAllowed(nbCtx.Ctx, nbCtx.AccountId); err == nil && allowed {
		return nil
	}
	if existing, named := where[column].(map[string]any); named {
		if id, _ := existing["_eq"].(string); !strings.EqualFold(id, nbCtx.AccountId) {
			return common.ErrCrossAccountDisabled
		}
	}
	where[column] = map[string]any{"_eq": nbCtx.AccountId}
	return nil
}

// integrationsLinkedOnlyElsewhere lists the tenant's integrations linked to
// other accounts and not to accountID. A variable so tests need no database.
var integrationsLinkedOnlyElsewhere = func(accountID string) ([]string, error) {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return nil, err
	}
	var ids []string
	err = dbms.Db.Select(&ids, `SELECT DISTINCT ia.integration_id::text
		FROM integrations_cloud_accounts ia
		JOIN integrations i ON i.id = ia.integration_id
		WHERE i.tenant_id IN (SELECT tenant FROM cloud_accounts WHERE id = $1::uuid)
		  AND ia.cloud_account_id <> $1::uuid
		  AND NOT EXISTS (SELECT 1 FROM integrations_cloud_accounts own WHERE own.integration_id = ia.integration_id AND own.cloud_account_id = $1::uuid)`, accountID)
	return ids, err
}

// ownIntegrationsOnly narrows an integrations query when the tenant has
// cross-account access turned off: integrations linked only to other accounts
// are hidden, while those linked to the conversation's account or to no
// account stay visible. A query that names a hidden integration by id is
// refused.
func ownIntegrationsOnly(nbCtx core.NbToolContext, where map[string]any) error {
	if allowed, err := crossAccountAllowed(nbCtx.Ctx, nbCtx.AccountId); err == nil && allowed {
		return nil
	}
	hidden, err := integrationsLinkedOnlyElsewhere(nbCtx.AccountId)
	if err != nil {
		return fmt.Errorf("nudgebee: list integrations linked only to other accounts: %w", err)
	}
	if named, ok := where["id"].(map[string]any); ok {
		if id, isEq := named["_eq"].(string); isEq {
			if slices.ContainsFunc(hidden, func(other string) bool { return strings.EqualFold(other, id) }) {
				return fmt.Errorf("integration %q is linked only to other accounts: %w", id, common.ErrCrossAccountDisabled)
			}
			return nil
		}
		if len(hidden) > 0 {
			named["_not_in"] = hidden
		}
		return nil
	}
	if len(hidden) > 0 {
		where["id"] = map[string]any{"_not_in": hidden}
	}
	return nil
}

type NudgebeeAccountsListTool struct{}

func (NudgebeeAccountsListTool) Name() string             { return ToolNudgebeeAccountsList }
func (NudgebeeAccountsListTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (NudgebeeAccountsListTool) InferToolRequestType(ctx *security.RequestContext, input, conversation string) (core.ToolRequestType, error) {
	return nudgebeeReadRequestType(ctx, input, conversation)
}
func (NudgebeeAccountsListTool) Description() string {
	return "List Nudgebee accounts visible to the requesting user. Apply every status, provider and name constraint from the question in this first call; do not fetch an unfiltered list first. Returns only account identity, provider, status and synchronization metadata. Read-only."
}
func (NudgebeeAccountsListTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{Type: core.ToolSchemaTypeObject, Properties: map[string]core.ToolSchemaProperty{
		"status":         nudgebeeStringProperty("Optional exact account status."),
		"cloud_provider": nudgebeeStringProperty("Optional exact cloud provider."),
		"name":           nudgebeeStringProperty("Optional case-insensitive account-name substring."),
		"limit":          nudgebeeLimitProperty(),
	}, Required: []string{}}
}
func (t NudgebeeAccountsListTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	where := map[string]any{}
	if value := nudgebeeStringArg(input, "status"); value != "" {
		where["status"] = map[string]any{"_eq": value}
	}
	if value := nudgebeeStringArg(input, "cloud_provider"); value != "" {
		where["cloud_provider"] = map[string]any{"_eq": value}
	}
	if value := nudgebeeStringArg(input, "name"); value != "" {
		where["account_name"] = map[string]any{"_ilike": "%" + value + "%"}
	}
	if err := ownAccountOnly(nbCtx, where); err != nil {
		return triageErrorResponse(err), nil
	}
	return nudgebeeToolResponse(nbCtx, t.Name(), "accounts_list", map[string]any{
		"columns": nudgebeeAccountColumns,
		"where":   where,
		"limit":   nudgebeeLimit(input, 20),
		"order_by": []map[string]any{
			{"column": "account_name", "order": "asc"},
		},
	})
}

type NudgebeeAccountsCountTool struct{}

func (NudgebeeAccountsCountTool) Name() string             { return ToolNudgebeeAccountsCount }
func (NudgebeeAccountsCountTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (NudgebeeAccountsCountTool) InferToolRequestType(ctx *security.RequestContext, input, conversation string) (core.ToolRequestType, error) {
	return nudgebeeReadRequestType(ctx, input, conversation)
}
func (NudgebeeAccountsCountTool) Description() string {
	return "Count Nudgebee accounts visible to the requesting user. Use status/cloud_provider filters for a specific subset; use group_by only when the user asks for a breakdown. Do not list accounts to calculate a count. Read-only."
}
func (NudgebeeAccountsCountTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{Type: core.ToolSchemaTypeObject, Properties: map[string]core.ToolSchemaProperty{
		"status":         nudgebeeStringProperty("Optional exact account status."),
		"cloud_provider": nudgebeeStringProperty("Optional exact cloud provider, for example K8s, AWS, GCP, or Azure."),
		"group_by":       nudgebeeStringProperty("Optional grouping: status or cloud_provider. Do not group when filtering for one provider."),
	}, Required: []string{}}
}
func (t NudgebeeAccountsCountTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	where := map[string]any{}
	if value := nudgebeeStringArg(input, "status"); value != "" {
		where["status"] = map[string]any{"_eq": value}
	}
	if value := nudgebeeStringArg(input, "cloud_provider"); value != "" {
		where["cloud_provider"] = map[string]any{"_eq": value}
	}
	if err := ownAccountOnly(nbCtx, where); err != nil {
		return triageErrorResponse(err), nil
	}
	columns := []string{"count"}
	query := map[string]any{"columns": columns, "where": where}
	if groupBy := nudgebeeStringArg(input, "group_by"); groupBy == "status" || groupBy == "cloud_provider" {
		query["columns"] = []string{groupBy, "count"}
		query["group_by"] = []string{groupBy}
	}
	return nudgebeeToolResponse(nbCtx, t.Name(), "accounts_aggregate", query)
}

type NudgebeeAccountGetTool struct{}

func (NudgebeeAccountGetTool) Name() string             { return ToolNudgebeeAccountGet }
func (NudgebeeAccountGetTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (NudgebeeAccountGetTool) InferToolRequestType(ctx *security.RequestContext, input, conversation string) (core.ToolRequestType, error) {
	return nudgebeeReadRequestType(ctx, input, conversation)
}
func (NudgebeeAccountGetTool) Description() string {
	return "Get one Nudgebee account visible to the requesting user by exact id or exact name. Read-only."
}
func (NudgebeeAccountGetTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{Type: core.ToolSchemaTypeObject, Properties: map[string]core.ToolSchemaProperty{
		"id":   nudgebeeStringProperty("Exact Nudgebee account id."),
		"name": nudgebeeStringProperty("Exact Nudgebee account name."),
	}, Required: []string{}}
}
func (t NudgebeeAccountGetTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	where := map[string]any{}
	if id := nudgebeeStringArg(input, "id"); id != "" {
		where["id"] = map[string]any{"_eq": id}
	} else if name := nudgebeeStringArg(input, "name"); name != "" {
		where["account_name"] = map[string]any{"_eq": name}
	} else {
		return triageErrorResponse(errors.New("nudgebee_account_get requires id or name")), nil
	}
	if err := ownAccountOnly(nbCtx, where); err != nil {
		return triageErrorResponse(err), nil
	}
	return nudgebeeToolResponse(nbCtx, t.Name(), "accounts_list", map[string]any{
		"columns": nudgebeeAccountColumns, "where": where, "limit": 1,
	})
}

type NudgebeeIntegrationsListTool struct{}

func (NudgebeeIntegrationsListTool) Name() string             { return ToolNudgebeeIntegrationsList }
func (NudgebeeIntegrationsListTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (NudgebeeIntegrationsListTool) InferToolRequestType(ctx *security.RequestContext, input, conversation string) (core.ToolRequestType, error) {
	return nudgebeeReadRequestType(ctx, input, conversation)
}
func (NudgebeeIntegrationsListTool) Description() string {
	return "List configured Nudgebee integrations visible to the requesting user. Supports filtering by category (e.g., 'database', 'messaging', 'ticketing', 'observability_platform'), exact type, multiple types, status, or name substring. Defaults to 20 results (100 for category queries, max 100). If the response indicates truncation, use limit or narrow your filter. Shows what this tenant has configured, not which integration types or cloud services Nudgebee supports. " + nudgebeeIntegrationHealthDescription + " Read-only."
}
func (NudgebeeIntegrationsListTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{Type: core.ToolSchemaTypeObject, Properties: map[string]core.ToolSchemaProperty{
		"category": nudgebeeStringProperty("Optional integration category (e.g., 'database', 'messaging', 'ticketing', 'observability_platform', 'ci_cd', 'messaging_queue'). Filter matching integrations in the authoritative registry."),
		"type":     nudgebeeStringProperty("Optional exact integration type (e.g., 'postgresql', 'github', 'ES')."),
		"types":    nudgebeeStringArrayProperty("Optional list of integration types to filter by."),
		"status":   nudgebeeStringProperty("Optional exact configured status, for example enabled or disabled. This is the on/off state, not health."),
		"name":     nudgebeeStringProperty("Optional case-insensitive integration-name substring."),
		"limit":    nudgebeeLimitProperty(),
	}, Required: []string{}}
}
func (t NudgebeeIntegrationsListTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	where := map[string]any{}
	if value := nudgebeeStringArg(input, "status"); value != "" {
		where["status"] = map[string]any{"_eq": value}
	}
	typeFilters, err := nudgebeeBuildIntegrationTypeFilters(input)
	if err != nil {
		return triageErrorResponse(err), nil
	}
	for k, v := range typeFilters {
		where[k] = v
	}
	if value := nudgebeeStringArg(input, "name"); value != "" {
		where["name"] = map[string]any{"_ilike": "%" + value + "%"}
	}
	if err := ownIntegrationsOnly(nbCtx, where); err != nil {
		return triageErrorResponse(err), nil
	}

	defaultLimit := 20
	if _, ok := where["category"]; ok {
		defaultLimit = 100
	}
	limit := nudgebeeLimit(input, defaultLimit)

	data, err := doNudgebeeQueryRequest(nbCtx, "integrations_list", map[string]any{
		"columns": nudgebeeIntegrationColumns,
		"where":   where,
		"limit":   limit + 1,
		"order_by": []map[string]any{
			{"column": "name", "order": "asc"},
		},
	})
	if err != nil {
		if nbCtx.Ctx != nil {
			nbCtx.Ctx.GetLogger().Warn("nudgebee: read tool failed", "tool", t.Name(), "action", "integrations_list", "error", err)
		}
		return triageErrorResponse(err), nil
	}
	if nbCtx.Ctx != nil {
		nbCtx.Ctx.GetLogger().Info("nudgebee: read tool completed", "tool", t.Name(), "action", "integrations_list")
	}

	// Probe with limit+1 so truncation is established by presence of the extra row rather than ambiguous count.
	var parsed struct {
		Rows []any `json:"rows"`
	}
	if json.Unmarshal([]byte(data), &parsed) == nil {
		truncated := len(parsed.Rows) > limit
		if truncated {
			parsed.Rows = parsed.Rows[:limit]
		}
		var wrapped map[string]any
		if json.Unmarshal([]byte(data), &wrapped) == nil {
			wrapped["rows"] = parsed.Rows
			wrapped["truncated"] = truncated
			wrapped["limit"] = limit
			wrapped["total_returned"] = len(parsed.Rows)
			if b, mErr := json.Marshal(wrapped); mErr == nil {
				data = string(b)
			}
		}
	}
	return triageResponse(nudgebeeExposeIntegrationHealth(data, false)), nil
}

type NudgebeeIntegrationsCountTool struct{}

func (NudgebeeIntegrationsCountTool) Name() string             { return ToolNudgebeeIntegrationsCount }
func (NudgebeeIntegrationsCountTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (NudgebeeIntegrationsCountTool) InferToolRequestType(ctx *security.RequestContext, input, conversation string) (core.ToolRequestType, error) {
	return nudgebeeReadRequestType(ctx, input, conversation)
}
func (NudgebeeIntegrationsCountTool) Description() string {
	return "Count configured Nudgebee integrations visible to the requesting user. Supports filtering by category (e.g., 'database', 'messaging', 'ticketing', 'observability_platform'), exact type, multiple types, or status. Use group_by only when the user asks for a breakdown. Do not list integrations to calculate a count. Read-only."
}
func (NudgebeeIntegrationsCountTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{Type: core.ToolSchemaTypeObject, Properties: map[string]core.ToolSchemaProperty{
		"category": nudgebeeStringProperty("Optional integration category (e.g., 'database', 'messaging', 'ticketing', 'observability_platform', 'ci_cd', 'messaging_queue')."),
		"type":     nudgebeeStringProperty("Optional exact integration type, for example github, datadog, or slack."),
		"types":    nudgebeeStringArrayProperty("Optional list of integration types to count."),
		"status":   nudgebeeStringProperty("Optional exact integration status."),
		"group_by": nudgebeeStringProperty("Optional grouping: status or type. Do not group when filtering for one type or category."),
	}, Required: []string{}}
}
func (t NudgebeeIntegrationsCountTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	where := map[string]any{}
	if value := nudgebeeStringArg(input, "status"); value != "" {
		where["status"] = map[string]any{"_eq": value}
	}
	typeFilters, err := nudgebeeBuildIntegrationTypeFilters(input)
	if err != nil {
		return triageErrorResponse(err), nil
	}
	for k, v := range typeFilters {
		where[k] = v
	}
	if err := ownIntegrationsOnly(nbCtx, where); err != nil {
		return triageErrorResponse(err), nil
	}
	query := map[string]any{"columns": []string{"count"}, "where": where}
	if groupBy := nudgebeeStringArg(input, "group_by"); groupBy == "status" || groupBy == "type" {
		query["columns"] = []string{groupBy, "count"}
		query["group_by"] = []string{groupBy}
	}
	return nudgebeeToolResponse(nbCtx, t.Name(), "integrations_aggregate", query)
}

type NudgebeeIntegrationGetStatusTool struct{}

func (NudgebeeIntegrationGetStatusTool) Name() string             { return ToolNudgebeeIntegrationGetStatus }
func (NudgebeeIntegrationGetStatusTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (NudgebeeIntegrationGetStatusTool) InferToolRequestType(ctx *security.RequestContext, input, conversation string) (core.ToolRequestType, error) {
	return nudgebeeReadRequestType(ctx, input, conversation)
}
func (NudgebeeIntegrationGetStatusTool) Description() string {
	return "Get a configured Nudgebee integration by exact id, or by a substring of its name or type, with its configured status and its health. " + nudgebeeIntegrationHealthDescription + " Use this to answer whether an integration is working. Read-only."
}
func (NudgebeeIntegrationGetStatusTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{Type: core.ToolSchemaTypeObject, Properties: map[string]core.ToolSchemaProperty{
		"id":   nudgebeeStringProperty("Exact integration id."),
		"name": nudgebeeStringProperty("Substring of the integration's name or type, for example Datadog or slack. A chat app is often named after its workspace id, so a type word such as slack, teams or google_chat matches on type."),
	}, Required: []string{}}
}
func (t NudgebeeIntegrationGetStatusTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	where := map[string]any{}
	if id := nudgebeeStringArg(input, "id"); id != "" {
		where["id"] = map[string]any{"_eq": id}
	} else if name := nudgebeeStringArg(input, "name"); name != "" {
		where["_or"] = []any{
			map[string]any{"name": map[string]any{"_ilike": "%" + name + "%"}},
			map[string]any{"type": map[string]any{"_ilike": "%" + strings.ReplaceAll(name, " ", "_") + "%"}},
		}
	} else {
		return triageErrorResponse(errors.New("nudgebee_integration_get_status requires id or name")), nil
	}
	if err := ownIntegrationsOnly(nbCtx, where); err != nil {
		return triageErrorResponse(err), nil
	}
	resp, err := nudgebeeToolResponse(nbCtx, t.Name(), "integrations_list", map[string]any{
		"columns": []string{"id", "name", "type", "status", "updated_at", nudgebeeIntegrationHealthColumn},
		"where":   where,
		"limit":   10,
	})
	if err == nil && resp.Status == core.NBToolResponseStatusSuccess {
		resp.Data = nudgebeeExposeIntegrationHealth(resp.Data, true)
	}
	return resp, err
}

// NudgebeeIntegrationDiagnoseTool runs the api-server's bounded connection
// diagnostic after the planner has resolved a visible integration to its id.
// api-server independently rechecks linked-account read access and returns only
// classified, sanitized failure details.
type NudgebeeIntegrationDiagnoseTool struct{}

func (NudgebeeIntegrationDiagnoseTool) Name() string { return ToolNudgebeeIntegrationDiagnose }
func (NudgebeeIntegrationDiagnoseTool) GetType() core.NBToolType {
	return core.NBToolTypeTool
}
func (NudgebeeIntegrationDiagnoseTool) InferToolRequestType(ctx *security.RequestContext, input, conversation string) (core.ToolRequestType, error) {
	return nudgebeeReadRequestType(ctx, input, conversation)
}
func (NudgebeeIntegrationDiagnoseTool) Description() string {
	return "Safely diagnose one configured Nudgebee integration by exact id. Use only when the user explicitly asks why an integration is not working or connected, or explicitly asks to test or check its connection. Unknown stored health is not a reason to run it: offer it instead. It calls the provider. First resolve a name to an id with nudgebee_integration_get_status. Returns whether an active test passed, failed, or is unsupported, plus normalized health, failure stage, reason code, and sanitized summary; it never returns credentials or raw provider errors."
}
func (NudgebeeIntegrationDiagnoseTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{Type: core.ToolSchemaTypeObject, Properties: map[string]core.ToolSchemaProperty{
		"id": nudgebeeStringProperty("Exact integration id returned by nudgebee_integration_get_status."),
	}, Required: []string{"id"}}
}
func (NudgebeeIntegrationDiagnoseTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	if err := requireNudgebeeUser(nbCtx); err != nil {
		return triageErrorResponse(err), nil
	}
	integrationID := nudgebeeStringArg(input, "id")
	if integrationID == "" {
		return triageErrorResponse(errors.New("nudgebee_integration_diagnose requires an exact integration id")), nil
	}
	if err := ownIntegrationsOnly(nbCtx, map[string]any{"id": map[string]any{"_eq": integrationID}}); err != nil {
		return triageErrorResponse(err), nil
	}
	data, err := doApiServerActionRequest(nbCtx, "/rpc/integration", "integrations_diagnose_connection", "", map[string]any{
		"request": map[string]any{"integration_id": integrationID},
	}, ToolNudgebeeIntegrationDiagnose)
	if err != nil {
		return triageErrorResponse(err), nil
	}
	return triageResponse(data), nil
}

var nudgebeeDeliveryColumns = []string{
	"created_at", "account_id", "event_id", "fingerprint", "kind", "source", "title", "platform",
	"destination", "destination_name", "status", "reason", "error_code", "routed_by", "attempt",
}

var nudgebeeNotificationRuleColumns = []string{
	"id", "name", "description", "is_active", "sources", "event_types", "scope_mode", "account_ids",
	"severity", "namespace", "workload", "aggregation_key", "exceptions", "is_suppressed", "expires_at",
	"delivery_mode", "notification_rule_mappings",
}

const nudgebeeNoAlertNameDeliveryNote = "No delivery in this window has a title or fingerprint containing this alert name. That does not show the alert was not sent: the name may differ from the delivery title, or the send may be older than the window (raise hours). Look up the alert's event_id or fingerprint and pass it instead."

const nudgebeeDeliveryAlertTruncatedNote = "These are only the newest %d deliveries matching that alert name in the window, not all of them, so a firing missing from this list is NOT shown to be unsent. To check one firing, pass its event_id or fingerprint."

const nudgebeeDeliveryWindowTruncatedNote = "These are only the newest %d deliveries in the window, not all of them, so an alert missing from this list is NOT shown to be unsent. To check one alert, pass its event_id, fingerprint or alert name."

const nudgebeeNoAlertDeliveryNote = "No notification is recorded for this alert. Either it fired before delivery history starts (history_starts_at), or Nudgebee did not try to send it: it sends only HIGH-priority alerts that triage did not silence, and sends SLO breaches as SLO alerts. Check the alert's priority and triage status before concluding that a rule or channel is missing."

// NudgebeeNotificationDeliveriesListTool reads delivery history: one row per
// send of a message to one destination, with the rule that routed or stopped it
// as notifications-server decided at the time. api-server scopes the rows like alerts.
type NudgebeeNotificationDeliveriesListTool struct{}

func (NudgebeeNotificationDeliveriesListTool) Name() string {
	return ToolNudgebeeNotificationDeliveriesList
}
func (NudgebeeNotificationDeliveriesListTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (NudgebeeNotificationDeliveriesListTool) InferToolRequestType(ctx *security.RequestContext, input, conversation string) (core.ToolRequestType, error) {
	return nudgebeeReadRequestType(ctx, input, conversation)
}
func (NudgebeeNotificationDeliveriesListTool) Description() string {
	return "List what Nudgebee did with its notifications, newest first: one row per message and destination (a Slack, Microsoft Teams or Google Chat channel, a webhook, an email). status is sent, failed or not_sent; reason and error_code say why. routed_by is the decision made when the message was sent: the notification rules that sent it to that destination, \"default\" when it went to the default channel, \"requested\" when the sender named the channel, or the rule that stopped it. Use this first to answer why an alert did or did not reach a channel: pass the alert's event_id, and its fingerprint when you have it; with only the alert's name, pass alert. Without them it reads a recent time window: summary counts its deliveries per status and destination with the latest reason, so one call shows failures and skipped sends; deliveries are the newest rows. history_starts_at is the oldest delivery still kept. Read-only."
}
func (NudgebeeNotificationDeliveriesListTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{Type: core.ToolSchemaTypeObject, Properties: map[string]core.ToolSchemaProperty{
		"event_id":    nudgebeeStringProperty("Id of the alert (event) whose notifications to read."),
		"fingerprint": nudgebeeStringProperty("Fingerprint of the alert; matches every firing of it."),
		"alert":       nudgebeeStringProperty("Alert name or part of it, for example QA44040LinkDown or a resource name; case-insensitive match on the delivery title or fingerprint within the hours window."),
		"account_id":  nudgebeeStringProperty("Optional exact Nudgebee account id."),
		"platform":    nudgebeeStringProperty("Optional platform, for example slack, ms_teams or google_chat."),
		"status":      nudgebeeStringProperty("Optional status: sent, failed or not_sent."),
		"hours": {
			Type:        core.ToolSchemaTypeInteger,
			Description: "How many hours back to look when neither event_id nor fingerprint is given (default 24).",
		},
		"limit": nudgebeeLimitProperty(),
	}, Required: []string{}}
}
func (t NudgebeeNotificationDeliveriesListTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	where := map[string]any{"is_final": map[string]any{"_eq": true}}
	eventID := nudgebeeStringArg(input, "event_id")
	fingerprint := nudgebeeStringArg(input, "fingerprint")
	for key, value := range map[string]string{
		"event_id": eventID, "fingerprint": fingerprint, "account_id": nudgebeeStringArg(input, "account_id"),
		"platform": nudgebeeStringArg(input, "platform"), "status": nudgebeeStringArg(input, "status"),
	} {
		if value != "" {
			where[key] = map[string]any{"_eq": value}
		}
	}
	alert := nudgebeeStringArg(input, "alert")
	if alert != "" {
		where["_or"] = []any{
			map[string]any{"title": map[string]any{"_ilike": "%" + alert + "%"}},
			map[string]any{"fingerprint": map[string]any{"_ilike": "%" + alert + "%"}},
		}
	}
	if eventID == "" && fingerprint == "" {
		hours := 24
		switch value := input.Arguments["hours"].(type) {
		case float64:
			hours = int(value)
		case int:
			hours = value
		}
		if hours < 1 {
			hours = 24
		}
		where["created_at"] = map[string]any{"_gte": time.Now().UTC().Add(-time.Duration(hours) * time.Hour).Format(time.RFC3339)}
	}
	if err := ownAccountColumn(nbCtx, where, "account_id"); err != nil {
		return triageErrorResponse(err), nil
	}
	limit := nudgebeeLimit(input, 20)

	data, err := doNudgebeeQueryRequest(nbCtx, "notifications_list_deliveries", map[string]any{
		"columns":  nudgebeeDeliveryColumns,
		"where":    where,
		"limit":    limit + 1,
		"order_by": []map[string]any{{"column": "created_at", "order": "desc"}},
	})
	if err != nil {
		if nbCtx.Ctx != nil {
			nbCtx.Ctx.GetLogger().Warn("nudgebee: read tool failed", "tool", t.Name(), "action", "notifications_list_deliveries", "error", err)
		}
		return triageErrorResponse(err), nil
	}
	var parsed struct {
		Rows []map[string]any `json:"rows"`
	}
	if err := json.Unmarshal([]byte(data), &parsed); err != nil {
		return triageErrorResponse(fmt.Errorf("nudgebee: unreadable delivery history: %w", err)), nil
	}
	truncated := len(parsed.Rows) > limit
	if truncated {
		parsed.Rows = parsed.Rows[:limit]
	}
	for _, row := range parsed.Rows {
		// routed_by is jsonb and arrives as JSON text.
		if text, ok := row["routed_by"].(string); ok {
			var decoded any
			if json.Unmarshal([]byte(text), &decoded) == nil {
				row["routed_by"] = decoded
			}
		}
	}
	result := map[string]any{"deliveries": parsed.Rows, "truncated": truncated, "limit": limit}
	if eventID == "" && fingerprint == "" && alert == "" {
		// The newest rows of a busy window are mostly sent; the summary shows the
		// failures and skipped sends behind them without another call. An alert-name
		// lookup has none: the grouped table carries no title to filter on.
		if summary := nudgebeeDeliverySummary(nbCtx, where); summary != nil {
			result["summary"] = summary
		}
	}
	if start := nudgebeeDeliveryHistoryStart(nbCtx); start != "" {
		result["history_starts_at"] = start
	}
	switch {
	case len(parsed.Rows) == 0 && (eventID != "" || fingerprint != ""):
		result["note"] = nudgebeeNoAlertDeliveryNote
	case len(parsed.Rows) == 0 && alert != "":
		result["note"] = nudgebeeNoAlertNameDeliveryNote
	case truncated && eventID == "" && fingerprint == "" && alert != "":
		result["note"] = fmt.Sprintf(nudgebeeDeliveryAlertTruncatedNote, limit)
	case truncated && eventID == "" && fingerprint == "":
		result["note"] = fmt.Sprintf(nudgebeeDeliveryWindowTruncatedNote, limit)
	}
	nbCtx.Ctx.GetLogger().Info("nudgebee: read tool completed", "tool", t.Name(), "action", "notifications_list_deliveries")
	out, err := json.Marshal(result)
	if err != nil {
		return triageErrorResponse(fmt.Errorf("nudgebee: encoding delivery history: %w", err)), nil
	}
	return triageResponse(string(out)), nil
}

// nudgebeeDeliverySummary counts the deliveries matching where per status and
// destination, with each group's latest reason, or nil when it cannot be read.
func nudgebeeDeliverySummary(nbCtx core.NbToolContext, where map[string]any) []any {
	data, err := doNudgebeeQueryRequest(nbCtx, "notifications_aggregate_deliveries", map[string]any{
		"columns":  []string{"status", "platform", "destination", "count", "last_reason", "last_destination_name", "last_at"},
		"where":    where,
		"group_by": []string{"status", "platform", "destination"},
		"order_by": []map[string]any{{"column": "count", "order": "desc"}},
		"limit":    20,
	})
	if err != nil {
		nbCtx.Ctx.GetLogger().Warn("nudgebee: delivery summary unavailable", "error", err)
		return nil
	}
	var parsed struct {
		Rows []any `json:"rows"`
	}
	if json.Unmarshal([]byte(data), &parsed) != nil {
		return nil
	}
	return parsed.Rows
}

// nudgebeeDeliveryHistoryStart is the oldest delivery the user can see, or ""
// when it cannot be read; the history keeps only recent days.
func nudgebeeDeliveryHistoryStart(nbCtx core.NbToolContext) string {
	data, err := doNudgebeeQueryRequest(nbCtx, "notifications_aggregate_deliveries", map[string]any{"columns": []string{"first_at"}})
	if err != nil {
		nbCtx.Ctx.GetLogger().Warn("nudgebee: delivery history start unavailable", "error", err)
		return ""
	}
	var parsed struct {
		Rows []struct {
			FirstAt string `json:"first_at"`
		} `json:"rows"`
	}
	if json.Unmarshal([]byte(data), &parsed) != nil || len(parsed.Rows) == 0 {
		return ""
	}
	return parsed.Rows[0].FirstAt
}

// NudgebeeNotificationRulesListTool lists the tenant's notification rules. The
// rules page is open to tenant-wide roles only; for anyone else api-server returns
// just the rules scoped to their own accounts, which reads like a complete list,
// so the tool refuses instead.
type NudgebeeNotificationRulesListTool struct{}

func (NudgebeeNotificationRulesListTool) Name() string             { return ToolNudgebeeNotificationRulesList }
func (NudgebeeNotificationRulesListTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (NudgebeeNotificationRulesListTool) InferToolRequestType(ctx *security.RequestContext, input, conversation string) (core.ToolRequestType, error) {
	return nudgebeeReadRequestType(ctx, input, conversation)
}
func (NudgebeeNotificationRulesListTool) Description() string {
	return "List the tenant's notification rules: the alert types each covers (sources), its accounts (scope_mode all means every account), its filters and exceptions, the channels it sends to (notification_rule_mappings), whether it is on (is_active) and whether it stops messages instead of sending them (is_suppressed; expires_at ends a pause). Alerts from every monitoring source, cloud alarms included, are type troubleshoot; type cloud covers only the cloud cost summary. Only tenant admins can read rules. To learn which rule sent or stopped a particular alert, use nudgebee_notification_deliveries_list: its routed_by is the decision actually made. Read-only."
}
func (NudgebeeNotificationRulesListTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{Type: core.ToolSchemaTypeObject, Properties: map[string]core.ToolSchemaProperty{
		"name":  nudgebeeStringProperty("Optional case-insensitive rule-name substring."),
		"limit": {Type: core.ToolSchemaTypeInteger, Description: "Maximum rules to return (default and maximum 100)."},
	}, Required: []string{}}
}
func (t NudgebeeNotificationRulesListTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	if err := requireNudgebeeUser(nbCtx); err != nil {
		return triageErrorResponse(err), nil
	}
	if sc := nbCtx.Ctx.GetSecurityContext(); !sc.IsTenantAdmin() && !sc.IsTenantReadAdmin() &&
		!sc.HasPermission("notifications", "Read") && !sc.HasPermission("notifications", "Write") {
		return triageErrorResponse(errors.New("nudgebee: not permitted: only tenant admins can read notification rules, so the rules could not be checked for this user")), nil
	}
	where := map[string]any{}
	if name := nudgebeeStringArg(input, "name"); name != "" {
		where["name"] = map[string]any{"_ilike": "%" + name + "%"}
	}
	if allowed, err := crossAccountAllowed(nbCtx.Ctx, nbCtx.AccountId); err != nil || !allowed {
		// The query layer binds _contains as a JSON literal (account_ids @> '["id"]'::jsonb).
		where["account_ids"] = map[string]any{"_contains": fmt.Sprintf("[%q]", nbCtx.AccountId)}
	}
	limit := nudgebeeLimit(input, 100)
	data, err := doNudgebeeQueryRequest(nbCtx, "notifications_list_rules", map[string]any{
		"columns":  nudgebeeNotificationRuleColumns,
		"where":    where,
		"limit":    limit + 1,
		"order_by": []map[string]any{{"column": "name", "order": "asc"}},
	})
	if err != nil {
		if nbCtx.Ctx != nil {
			nbCtx.Ctx.GetLogger().Warn("nudgebee: read tool failed", "tool", t.Name(), "action", "notifications_list_rules", "error", err)
		}
		return triageErrorResponse(err), nil
	}
	var parsed struct {
		Rows []any `json:"rows"`
	}
	if err := json.Unmarshal([]byte(data), &parsed); err != nil {
		return triageErrorResponse(fmt.Errorf("nudgebee: unreadable notification rules: %w", err)), nil
	}
	truncated := len(parsed.Rows) > limit
	if truncated {
		parsed.Rows = parsed.Rows[:limit]
	}
	nbCtx.Ctx.GetLogger().Info("nudgebee: read tool completed", "tool", t.Name(), "action", "notifications_list_rules")
	out, err := json.Marshal(map[string]any{"rules": parsed.Rows, "truncated": truncated, "limit": limit})
	if err != nil {
		return triageErrorResponse(fmt.Errorf("nudgebee: encoding notification rules: %w", err)), nil
	}
	return triageResponse(string(out)), nil
}

// NudgebeeDocsSearchTool searches only the centrally indexed Nudgebee product
// documentation. It deliberately does not fall back to tenant knowledge bases.
type NudgebeeDocsSearchTool struct{}

func (NudgebeeDocsSearchTool) Name() string             { return ToolNudgebeeDocsSearch }
func (NudgebeeDocsSearchTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (NudgebeeDocsSearchTool) InferToolRequestType(ctx *security.RequestContext, input, conversation string) (core.ToolRequestType, error) {
	return nudgebeeReadRequestType(ctx, input, conversation)
}
func (NudgebeeDocsSearchTool) Description() string {
	return "Search indexed Nudgebee product documentation. Use once for product concepts, features, setup, and instructions; never use it as evidence for current tenant counts, configuration, or status. A service or feature missing from the results is not evidence that Nudgebee does not support it."
}
func (NudgebeeDocsSearchTool) InputSchema() core.ToolSchema {
	return DocsAgentTool{}.InputSchema()
}
func (NudgebeeDocsSearchTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	if err := requireNudgebeeUser(nbCtx); err != nil {
		return triageErrorResponse(err), nil
	}
	input.Command = strings.TrimSpace(input.Command)
	if input.Command == "" {
		return triageErrorResponse(fmt.Errorf("%s requires a search query", ToolNudgebeeDocsSearch)), nil
	}

	started := time.Now()
	userID := nbCtx.Ctx.GetSecurityContext().EffectiveUserIdForRPC()
	searchCtx, traceID := knowledge.WithRetrievalTraceID(nbCtx.Ctx.GetContext())
	results := queryNudgebeeDocs(
		searchCtx, userID, nbCtx.AccountId, "", input.Command, nudgebeeDocsModule, "",
		nudgebeeDocsResultLimit, nbCtx.ConversationId, nbCtx.MessageId,
		nbCtx.ParentAgentId, true, map[string]any{"source": nudgebeeDocsSource},
	)
	rawCount := len(results)
	results = knowledge.JudgeKBResults(nbCtx.Ctx, nbCtx.AccountId, userID, nbCtx.ConversationId, nbCtx.MessageId, input.Command, results, traceID)
	data, references, selected, truncated := formatNudgebeeDocsResults(results)
	// Retrieval returned as many results as it was asked for, so more pages may
	// match. Counted before the judge, so the note names the retrieval limit
	// rather than how many results are shown.
	if selected > 0 && rawCount >= nudgebeeDocsResultLimit {
		data += fmt.Sprintf("\n\nNote: the search returned its limit of %d matches; more documentation may match. Refine the query to find other pages.", nudgebeeDocsResultLimit)
	}
	if nbCtx.Ctx != nil {
		nbCtx.Ctx.GetLogger().Info("nudgebee: product docs search completed",
			"source", nudgebeeDocsSource,
			"result_count", len(results),
			"selected_count", selected,
			"no_result", selected == 0,
			"truncated", truncated,
			"duration_ms", time.Since(started).Milliseconds(),
		)
	}
	return core.NBToolResponse{
		Data: data, Type: core.NBToolResponseTypeText,
		Status: core.NBToolResponseStatusSuccess, References: references,
	}, nil
}

func formatNudgebeeDocsResults(results knowledge.RAGSearchResults) (string, []core.NBToolResponseReference, int, bool) {
	var blocks []string
	var references []core.NBToolResponseReference
	seenDocuments := make(map[string]bool)
	seenURLs := make(map[string]bool)
	totalRunes := utf8.RuneCountInString("Nudgebee product documentation:\n")
	truncated := false
	excerptCut := false
	budgetCut := false

	for _, result := range results {
		title := nudgebeeMetadataString(result.Metadata, "title")
		section := nudgebeeMetadataString(result.Metadata, "section")
		if section == "" {
			section = nudgebeeMetadataString(result.Metadata, "path")
		}
		sourceURL := nudgebeeDocsURL(result.Metadata)
		excerpt := normalizeNudgebeeDocsText(result.Document)
		if excerpt == "" {
			continue
		}
		if utf8.RuneCountInString(excerpt) > nudgebeeDocsExcerptMaxRunes {
			excerpt = truncateNudgebeeDocsText(excerpt, nudgebeeDocsExcerptMaxRunes)
			truncated = true
			excerptCut = true
		}
		dedupeKey := strings.ToLower(sourceURL + "\x00" + title + "\x00" + section + "\x00" + excerpt)
		if seenDocuments[dedupeKey] {
			continue
		}
		seenDocuments[dedupeKey] = true

		var lines []string
		if title != "" {
			lines = append(lines, "Title: "+title)
		}
		if section != "" {
			lines = append(lines, "Section: "+section)
		}
		lines = append(lines, "Evidence: "+excerpt)
		if sourceURL != "" {
			lines = append(lines, "Source: "+sourceURL)
		}
		block := fmt.Sprintf("[%d] %s", len(blocks)+1, strings.Join(lines, "\n"))
		blockRunes := utf8.RuneCountInString(block) + 2
		if totalRunes+blockRunes > nudgebeeDocsOutputMaxRunes-nudgebeeDocsNoteMaxRunes {
			truncated = true
			budgetCut = true
			break
		}
		blocks = append(blocks, block)
		totalRunes += blockRunes

		if sourceURL != "" && !seenURLs[sourceURL] {
			seenURLs[sourceURL] = true
			label := title
			if label == "" {
				label = sourceURL
			}
			references = append(references, core.NBToolResponseReference{Text: label, Url: sourceURL, Type: "link"})
		}
	}
	if len(blocks) == 0 {
		return nudgebeeDocsNoResult, nil, 0, truncated
	}
	data := "Nudgebee product documentation:\n" + strings.Join(blocks, "\n\n")
	if budgetCut {
		data += fmt.Sprintf("\n\nNote: output limit of %d characters reached; %d results shown and more matched. Refine the query to see the others.", nudgebeeDocsOutputMaxRunes, len(blocks))
	}
	if excerptCut {
		data += fmt.Sprintf("\n\nNote: excerpts marked … were cut at %d characters; open the Source URL for the full page.", nudgebeeDocsExcerptMaxRunes)
	}
	return data, references, len(blocks), truncated
}

func normalizeNudgebeeDocsText(value string) string {
	unescaped := html.UnescapeString(value)
	stripped := nudgebeeHTMLTags.ReplaceAllString(unescaped, " ")
	return strings.Join(strings.Fields(stripped), " ")
}

func nudgebeeMetadataString(metadata map[string]any, key string) string {
	value, ok := metadata[key].(string)
	if !ok {
		return ""
	}
	return normalizeNudgebeeDocsText(value)
}

func nudgebeeDocsURL(metadata map[string]any) string {
	raw, ok := metadata["url"].(string)
	if !ok {
		return ""
	}
	raw = html.UnescapeString(strings.TrimSpace(raw))
	parsed, err := url.Parse(raw)
	if err != nil || (parsed.Scheme != "https" && parsed.Scheme != "http") || parsed.Host == "" {
		return ""
	}
	return parsed.String()
}

func truncateNudgebeeDocsText(value string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(value) <= maxRunes {
		return value
	}
	if maxRunes == 1 {
		return "…"
	}
	keptRunes := 0
	for byteIndex := range value {
		if keptRunes == maxRunes-1 {
			return strings.TrimSpace(value[:byteIndex]) + "…"
		}
		keptRunes++
	}
	return value
}

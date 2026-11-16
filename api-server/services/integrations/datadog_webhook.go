package integrations

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"nudgebee/services/common"
	"nudgebee/services/event"
	"nudgebee/services/eventrule"
	"nudgebee/services/integrations/core"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
	"nudgebee/services/tenant"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/lib/pq"
)

func init() {
	core.RegisterIntegration(DatadogWebhook{})
}

type DatadogWebhook struct {
}

var datadogIssueIdRegex = regexp.MustCompile(`{issue.id:(\S+)}`)
var datadogTitleRegex = regexp.MustCompile(`^(?:\[(P\d+)\]\s)?\[((?:Re-)?Triggered|Recovered|Alert|Warn|No Data)(?: on [^\]]+)?\]\s(.*)`)

// datadogTitleGroupRegex matches a title that names the group a multi-alert
// monitor fired for: "[Triggered on {host:web-1}] …".
var datadogTitleGroupRegex = regexp.MustCompile(`\[(?:(?:Re-)?Triggered|Recovered|Alert|Warn|No Data) on [^\]]+\]`)
var datadogMonitorURLRegex = regexp.MustCompile(`https(://[a-zA-Z0-9.-]+/monitors/(\d+)[^)]*)`)
var datadogMonitorIDRegex = regexp.MustCompile(`monitor_id=(\d+)`)
var datadogTagsRegex = regexp.MustCompile(`tags=([^&)]+)`)
var datadogMonitorPathRegex = regexp.MustCompile(`/monitors/(\d+)`)

const IntegrationDatadogWebhook = "datadog_webhook"

const TenantAttrHistoricalIncidentsKey = "DATADOG_INCIDENT_TITLE_SERVICE_MAPPING"

func (m DatadogWebhook) Name() string {
	return IntegrationDatadogWebhook
}

type OutputMetricQuery struct {
	Results []QueryResult `json:"results"`
}

type QueryResult struct {
	QueryKey string   `json:"query_key"`
	Payload  []Result `json:"payload"`
}

type Result struct {
	Metric     map[string]string `json:"metric"`
	Timestamps []int64           `json:"timestamps"`
	Values     []float64         `json:"values"`
}

type DatadogResponse struct {
	Status  string          `json:"status"`
	ResType string          `json:"res_type"`
	Series  []SeriesItem    `json:"series"`
	Values  [][]interface{} `json:"values"`
	Times   []int64         `json:"times"`
	GroupBy []string        `json:"group_by"`
}

type SeriesItem struct {
	Unit        []*UnitItem `json:"unit"`
	QueryIdx    int         `json:"query_index"`
	Aggr        string      `json:"aggr"`
	Metric      string      `json:"metric"`
	TagSet      []string    `json:"tag_set"`
	Expression  string      `json:"expression"`
	Scope       string      `json:"scope"`
	Interval    int         `json:"interval"`
	Start       int64       `json:"start"`
	End         int64       `json:"end"`
	PointList   [][]float64 `json:"pointlist"`
	DisplayName string      `json:"display_name"`
}

type UnitItem struct {
	Family      string  `json:"family"`
	ID          int     `json:"id"`
	Name        string  `json:"name"`
	ShortName   string  `json:"short_name"`
	Plural      string  `json:"plural"`
	ScaleFactor float64 `json:"scale_factor"`
}

func (m DatadogWebhook) Category() core.IntegrationCategory {
	return core.IntegrationCategoryIncidentWebhook
}

// WebhookLabelHelp describes the labels ProcessEventWebook builds. Update it with the parser.
func (m DatadogWebhook) WebhookLabelHelp() core.WebhookLabelHelp {
	return core.WebhookLabelHelp{
		Summary: "Monitor tags become labels: a tag key:value gives the label key. Tags are read through the Datadog API, so the Datadog integration must be linked to the same account.",
		Labels: []core.WebhookLabelSource{
			{Label: "<tag key>", Source: "monitor tag key:value"},
			{Label: "alert_name", Source: "monitor name, or the incident title"},
			{Label: "pod_name", Source: "pod_name or pod in the monitor's group or tags"},
			{Label: "container_name", Source: "kube_container_name or container_name"},
			{Label: "<incident field>", Source: "incident field name, lowercased with underscores"},
			{Label: "incident_uuid", Source: "incident.incident_uuid"},
		},
		Notes: []string{
			"Without the Datadog integration, only tags in a tags= link inside the message are seen.",
			"A tag without a colon is not a label.",
			"The monitor's status, priority and title are not labels.",
		},
	}
}

func (m DatadogWebhook) ConfigSchema() core.IntegrationSchema {
	return core.IntegrationSchema{
		Type:     core.ToolSchemaTypeObject,
		Required: []string{},
		Properties: map[string]core.IntegrationSchemaProperty{
			"integration_config_name": {
				Type:        core.ToolSchemaTypeString,
				Description: "Name of Datadog Webhook",
				Default:     "",
				Priority:    100,
			},
			"account_id": {
				Type:             core.ToolSchemaTypeArray,
				Description:      "Select Account",
				Default:          "",
				AutoGenerateFunc: "listAccounts",
				Priority:         95,
			},
			"token": {
				Type:     core.ToolSchemaTypeString,
				Default:  "",
				Priority: 70,
			},
		},
	}
}

func (m DatadogWebhook) ValidateConfig(securityContext *security.SecurityContext, integrationConfig []core.IntegrationConfigValue, accountId string) []error {
	return []error{}
}

func (m DatadogWebhook) MergeEventWebhooks(sc *security.RequestContext, previous core.EventIncomingWebhook, new core.EventIncomingWebhook) (core.EventIncomingWebhook, error) {
	return new, nil
}

func getDatadogEvent(sc *security.RequestContext, apiKey, appKey, site, eventId string) (map[string]any, event.EventEvidence, error) {
	url := fmt.Sprintf("https://%s/api/v1/events/%s", site, eventId)

	sc.GetLogger().Info("datadog_webhook.getDatadogEvent event url", "url", url)
	headers := map[string]string{
		"Content-Type":       "application/json",
		"DD-API-KEY":         apiKey,
		"DD-APPLICATION-KEY": appKey,
	}

	body, err := common.HttpGet(url, common.HttpWithHeaders(headers))
	if err != nil {
		return nil, event.EventEvidence{}, fmt.Errorf("failed to make request to datadog events api: %w", err)
	}
	defer func() { _ = body.Body.Close() }()

	bodyBytes, err := io.ReadAll(body.Body)
	if err != nil {
		return nil, event.EventEvidence{}, fmt.Errorf("failed to read datadog event details body: %w", err)
	}

	var eventDetails map[string]any
	if err := common.UnmarshalJson(bodyBytes, &eventDetails); err != nil {
		return nil, event.EventEvidence{}, fmt.Errorf("failed to unmarshal datadog event details: %w", err)
	}

	sc.GetLogger().Info("datadog_webhook.getDatadogEvent", "eventDetails", eventDetails)
	evidence := event.EventEvidence{}
	if eventDetails["event"] != nil {
		if event1, ok := eventDetails["event"].(map[string]any); ok {
			evidence.Data = map[string]any{
				"name": "Datadog Event",
				"data": event1,
			}
			evidence.Type = "json"
			evidence.Insight = []event.EventEvidenceInsight{
				{
					Message:  "Datadog Event Id - " + eventId,
					Severity: "info",
				},
			}
			evidence.AdditionalInfo = map[string]any{
				"action_name":            "datadog_event",
				"actual_action_name":     "datadog_event",
				"action_title":           "Datadog Event",
				"conditional_expression": "",
			}
		}
	}

	if eventDetails["errors"] != nil {
		if errs, ok := eventDetails["errors"].([]interface{}); ok && len(errs) > 0 {
			errMsg := fmt.Sprintf("%v", errs[0])
			return map[string]any{}, evidence, fmt.Errorf("%s", errMsg)
		}
	}
	return eventDetails, evidence, nil
}

func getDatadogIncidentDetails(sc *security.RequestContext, apiKey, appKey, site, incidentId string) (map[string]any, event.EventEvidence, error) {
	url := fmt.Sprintf("https://%s/api/v2/incidents/%s", site, incidentId)

	sc.GetLogger().Info("datadog_webhook.getDatadogIncidentDetails incident url", "url", url)
	headers := map[string]string{
		"Content-Type":       "application/json",
		"DD-API-KEY":         apiKey,
		"DD-APPLICATION-KEY": appKey,
	}

	body, err := common.HttpGet(url, common.HttpWithHeaders(headers), common.HttpWithTimeout(60*time.Second))
	if err != nil {
		return nil, event.EventEvidence{}, fmt.Errorf("failed to make request to datadog incidents api: %w", err)
	}
	defer func() {
		err := body.Body.Close()
		if err != nil {
			sc.GetLogger().Error("webhook.getDatadogIncidentDetails: failed to close rows", "error", err)
		}
	}()
	bodyBytes, err := io.ReadAll(body.Body)
	if err != nil {
		return nil, event.EventEvidence{}, fmt.Errorf("failed to read datadog incidents details body: %w", err)
	}

	var incidentDetails map[string]any
	if err := common.UnmarshalJson(bodyBytes, &incidentDetails); err != nil {
		return nil, event.EventEvidence{}, fmt.Errorf("failed to unmarshal datadog incidents details: %w", err)
	}

	sc.GetLogger().Info("datadog_webhook.getDatadogIncidentDetails", "eventDetails", incidentDetails)
	evidence := event.EventEvidence{}
	if incidentDetails["data"] != nil {
		if incident, ok := incidentDetails["data"].(map[string]any); ok {
			evidence.Data = map[string]any{
				"name": "Datadog Incident",
				"data": incident,
			}
			evidence.Type = "json"
			evidence.Insight = []event.EventEvidenceInsight{
				{
					Message:  "Datadog Incident Id - " + incidentId,
					Severity: "info",
				},
			}
			evidence.AdditionalInfo = map[string]any{
				"action_name":            "datadog_incident",
				"actual_action_name":     "datadog_incident",
				"action_title":           "Datadog Incident",
				"conditional_expression": "",
			}
		}
	}

	return incidentDetails, evidence, nil
}

func getDatadogMonitorDetails(sc *security.RequestContext, apiKey, appKey, site, monitorId string) (map[string]any, event.EventEvidence, error) {
	url := fmt.Sprintf("https://%s/api/v1/monitor/%s", site, monitorId)

	sc.GetLogger().Info("datadog_webhook.getDatadogMonitorDetails monitor url", "url", url)
	headers := map[string]string{
		"Content-Type":       "application/json",
		"DD-API-KEY":         apiKey,
		"DD-APPLICATION-KEY": appKey,
	}

	body, err := common.HttpGet(url, common.HttpWithHeaders(headers))
	if err != nil {
		return nil, event.EventEvidence{}, fmt.Errorf("failed to make request to datadog monitors api: %w", err)
	}
	defer func() {
		err := body.Body.Close()
		if err != nil {
			sc.GetLogger().Error("webhook.getDatadogMonitorDetails: failed to close body", "error", err)
		}
	}()
	bodyBytes, err := io.ReadAll(body.Body)
	if err != nil {
		return nil, event.EventEvidence{}, fmt.Errorf("failed to read datadog monitor details body: %w", err)
	}

	var monitorDetails map[string]any
	if err := common.UnmarshalJson(bodyBytes, &monitorDetails); err != nil {
		return nil, event.EventEvidence{}, fmt.Errorf("failed to unmarshal datadog monitor details: %w", err)
	}

	sc.GetLogger().Info("datadog_webhook.getDatadogMonitorDetails", "monitorDetails", monitorDetails)
	evidence := event.EventEvidence{}
	evidence.Data = map[string]any{
		"name": "Datadog Monitor",
		"data": monitorDetails,
	}
	evidence.Type = "json"
	evidence.Insight = []event.EventEvidenceInsight{
		{
			Message:  "Datadog Monitor Id - " + monitorId,
			Severity: "info",
		},
	}
	evidence.AdditionalInfo = map[string]any{
		"action_name":            "datadog_monitor",
		"actual_action_name":     "datadog_monitor",
		"action_title":           "Datadog Monitor",
		"conditional_expression": "",
	}

	return monitorDetails, evidence, nil
}

func getDatadogEventPayload(sc *security.RequestContext, eventPayload map[string]any, datadogPayload DatadogPayload) (map[string]any, event.EventEvidence, error) {
	evidence := event.EventEvidence{}
	evidence.Type = "json"
	jsonBytes, err := json.Marshal(eventPayload)
	if err != nil {
		sc.GetLogger().Error("failed to marshal eventPayload", "error", err)
		return nil, evidence, err
	}
	evidence.Data = string(jsonBytes)
	evidence.Insight = []event.EventEvidenceInsight{
		{
			Message:  "Datadog Event Id - " + datadogPayload.ID,
			Severity: "Info",
		},
	}
	evidence.AdditionalInfo = map[string]any{
		"action_name":            "datadog_event_details",
		"actual_action_name":     "datadog_event_details",
		"action_title":           "Datadog Event Details",
		"conditional_expression": "",
	}
	return eventPayload, evidence, nil
}

func getDatadogTraces(sc *security.RequestContext, apiKey, appKey, site string, tracesQueryParams DatadogQueryParams, datadogPayload DatadogPayload) (map[string]any, event.EventEvidence, error) {
	url := fmt.Sprintf(
		"https://%s/api/v2/spans/events?filter[query]=%s&filter[from]=%d&filter[to]=%d&page[limit]=%d",
		site, tracesQueryParams.TraceQuery, tracesQueryParams.TraceFromTs, tracesQueryParams.TraceToTs, 1000,
	)

	headers := map[string]string{
		"Content-Type":       "application/json",
		"DD-API-KEY":         apiKey,
		"DD-APPLICATION-KEY": appKey,
	}

	body, err := common.HttpGet(url, common.HttpWithHeaders(headers))
	if err != nil {
		return nil, event.EventEvidence{}, fmt.Errorf("failed to make request to datadog traces api: %w", err)
	}
	defer func() { _ = body.Body.Close() }()

	bodyBytes, err := io.ReadAll(body.Body)
	if err != nil {
		return nil, event.EventEvidence{}, fmt.Errorf("failed to read datadog traces body: %w", err)
	}

	var eventTraces map[string]any
	if err := common.UnmarshalJson(bodyBytes, &eventTraces); err != nil {
		return nil, event.EventEvidence{}, fmt.Errorf("failed to unmarshal datadog traces: %w", err)
	}

	evidence := event.EventEvidence{}
	if raw, ok := eventTraces["data"]; ok {
		rawBytes, err := json.Marshal(raw)
		if err != nil {
			return nil, event.EventEvidence{}, fmt.Errorf("failed to marshal datadog traces: %w", err)
		}

		var ddTrace common.DatadogTrace
		err = json.Unmarshal(rawBytes, &ddTrace.Data)
		if err != nil {
			return nil, event.EventEvidence{}, fmt.Errorf("failed to unmarshal datadog traces: %w", err)
		}

		common.LogDatadogShapeDrift(sc.GetLogger(), "getDatadogTraces", ddTrace.Data)

		otelTraces := common.MapDatadogToOpenTelemetry(ddTrace)
		payload := map[string]any{
			"data": otelTraces,
			"name": "datadog_traces",
		}
		jsonStr, err := common.MarshalJson(payload)
		if err != nil {
			return nil, event.EventEvidence{}, fmt.Errorf("marshaling to JSON of otelTraces: %v", err)
		}
		evidence.Data = string(jsonStr)
		evidence.Type = "json"
		evidence.Insight = []event.EventEvidenceInsight{
			{
				Message:  "Datadog Event Id - " + datadogPayload.ID,
				Severity: "info",
			},
		}
		evidence.AdditionalInfo = map[string]any{
			"action_name":            "datadog_traces",
			"actual_action_name":     "datadog_traces",
			"action_title":           "Datadog Traces",
			"conditional_expression": "",
		}
	}

	return eventTraces, evidence, nil
}

func getDatadogMetrics(sc *security.RequestContext, apiKey, appKey, site string, logsQueryParams DatadogQueryParams) (OutputMetricQuery, event.EventEvidence, error) {
	encodedQuery := url.QueryEscape(logsQueryParams.MetricsQuery)
	url := fmt.Sprintf("https://%s/api/v1/query?from=%d&to=%d&query=%s", site, logsQueryParams.MetricsFromTs, logsQueryParams.MetricsToTs, encodedQuery)

	headers := map[string]string{
		"Content-Type":       "application/json",
		"DD-API-KEY":         apiKey,
		"DD-APPLICATION-KEY": appKey,
	}

	body, err := common.HttpGet(url, common.HttpWithHeaders(headers))
	if err != nil {
		return OutputMetricQuery{}, event.EventEvidence{}, fmt.Errorf("datadog_webhook.getDatadogMetrics failed to make request to datadog metrics api for query %q: %w", logsQueryParams.MetricsQuery, err)
	}
	defer func() { _ = body.Body.Close() }()

	bodyBytes, err := io.ReadAll(body.Body)
	if err != nil {
		return OutputMetricQuery{}, event.EventEvidence{}, fmt.Errorf("datadog_webhook.getDatadogMetrics failed to read body for query %q: %w", logsQueryParams.MetricsQuery, err)
	}
	var data map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &data); err != nil {
		return OutputMetricQuery{}, event.EventEvidence{}, fmt.Errorf("datadog_webhook.getDatadogMetrics failed to parse JSON for query %q: %w", logsQueryParams.MetricsQuery, err)
	}

	if errMsg, ok := data["error"].(string); ok {
		return OutputMetricQuery{}, event.EventEvidence{}, fmt.Errorf("datadog_webhook.getDatadogMetrics datadog query %q returned error: %s", logsQueryParams.MetricsQuery, errMsg)
	}
	queryOutput, err := datadogMapToOutputMetricWithKey(bodyBytes, "1")
	if err != nil {
		return OutputMetricQuery{}, event.EventEvidence{}, fmt.Errorf("datadog_webhook.getDatadogMetrics failed to map datadog response for query %q: %w", logsQueryParams.MetricsQuery, err)
	}
	evidence := event.EventEvidence{}
	evidence.Type = "json"
	jsonBytes, err := json.Marshal(queryOutput)
	if err != nil {
		sc.GetLogger().Error("datadog_webhook.getDatadogMetrics failed to marshal queryOutput", "error", err)
		return OutputMetricQuery{}, evidence, err
	}
	evidence.Data = string(jsonBytes)
	evidence.AdditionalInfo = map[string]any{
		"action_name":            "datadog_metrics",
		"actual_action_name":     "datadog_metrics_details",
		"action_title":           "Datadog Metrics",
		"conditional_expression": "",
	}
	return queryOutput, evidence, nil
}

func datadogMapToOutputMetricWithKey(bodyBytes []byte, queryKey string) (OutputMetricQuery, error) {
	var ddResp DatadogResponse
	if err := json.Unmarshal(bodyBytes, &ddResp); err != nil {
		return OutputMetricQuery{}, fmt.Errorf("failed to unmarshal datadog response: %w", err)
	}

	qr := QueryResult{
		QueryKey: queryKey,
		Payload:  []Result{},
	}

	for _, s := range ddResp.Series {
		metricMap := make(map[string]string)
		metricMap["__name__"] = s.Metric

		for _, t := range s.TagSet {
			if kv := strings.SplitN(t, ":", 2); len(kv) == 2 {
				metricMap[kv[0]] = kv[1]
			}
		}

		if len(s.Unit) > 0 && s.Unit[0] != nil {
			metricMap["unit"] = s.Unit[0].Name
		}

		var timestamps []int64
		var values []float64
		for _, point := range s.PointList {
			if len(point) == 2 {
				t := int64(point[0] / 1000) // ms to sec
				v := point[1]
				timestamps = append(timestamps, t)
				values = append(values, v)
			}
		}

		qr.Payload = append(qr.Payload, Result{
			Metric:     metricMap,
			Timestamps: timestamps,
			Values:     values,
		})
	}

	return OutputMetricQuery{Results: []QueryResult{qr}}, nil
}

func getDatadogErrorTrackingIssueDetails(sc *security.RequestContext, apiKey, appKey, site, issueId string) (map[string]any, event.EventEvidence, error) {
	sources := []struct {
		apiType string
		url     string
		query   string
	}{
		{apiType: "logs", url: fmt.Sprintf("https://%s/api/v2/logs/events", site), query: fmt.Sprintf("issue.id:%s", issueId)},
		{apiType: "traces", url: fmt.Sprintf("https://%s/api/v2/spans/events", site), query: fmt.Sprintf("@issue.id:%s", issueId)},
		{apiType: "rum", url: fmt.Sprintf("https://%s/api/v2/rum/events", site), query: fmt.Sprintf("issue.id:%s", issueId)},
	}

	for _, s := range sources {
		headers := map[string]string{
			"Content-Type":       "application/json",
			"DD-API-KEY":         apiKey,
			"DD-APPLICATION-KEY": appKey,
		}

		requestBody := map[string]any{
			"filter": map[string]string{
				"query": s.query,
			},
			"page": map[string]int{
				"limit": 1, // We only need one event to get details
			},
		}

		var body *http.Response
		var err error

		if s.apiType == "traces" || s.apiType == "logs" {
			query := map[string]string{"filter[query]": s.query}
			query["filter[from]"] = fmt.Sprintf("%d", time.Now().UTC().UnixMilli()-24*60*60*1000)
			body, err = common.HttpGet(s.url, common.HttpWithHeaders(headers), common.HttpWithQueryParams(query), common.HttpWithContext(sc.GetContext()))
		} else {
			body, err = common.HttpPost(s.url, common.HttpWithHeaders(headers), common.HttpWithJsonBody(requestBody))
		}
		if err != nil {
			sc.GetLogger().Error("failed to make request to datadog api", "error", err, "api_type", s.apiType)
			continue
		}

		bodyBytes, err := io.ReadAll(body.Body)
		_ = body.Body.Close()
		if err != nil {
			sc.GetLogger().Error("failed to read datadog api response body", "error", err, "api_type", s.apiType)
			continue
		}

		var response map[string]any
		if err := common.UnmarshalJson(bodyBytes, &response); err != nil {
			sc.GetLogger().Error("failed to unmarshal datadog api response", "error", err, "api_type", s.apiType)
			continue
		}

		if data, ok := response["data"].([]any); ok && len(data) > 0 {
			sc.GetLogger().Info("found datadog error tracking issue details", "issue_id", issueId, "api_type", s.apiType)
			return response, event.EventEvidence{
				Type: "json",
				Data: map[string]any{
					"name": "Datadog Error Tracking Issue Details",
					"data": data[0],
				},
				Insight: []event.EventEvidenceInsight{
					{
						Message:  "Datadog Error Tracking Issue Id - " + issueId,
						Severity: "info",
					},
				},
				AdditionalInfo: map[string]any{
					"action_name":        "datadog_error_tracking_issue",
					"actual_action_name": "datadog_error_tracking_issue",
					"action_title":       "Datadog Error Tracking Issue",
				},
			}, nil
		}
	}

	return nil, event.EventEvidence{}, fmt.Errorf("could not find error tracking issue details for issueId: %s in any source", issueId)
}

// DatadogIncident represents the incident section of a Datadog webhook payload.
// Datadog sends the literal string "null" for all incident fields on non-incident
// alerts. The custom UnmarshalJSON normalizes these to empty strings automatically.
type DatadogIncident struct {
	IncidentPublicID     string `json:"incident_public_id"`
	IncidentSeverity     string `json:"incident_severity"`
	IncidentStatus       string `json:"incident_status"`
	IncidentURL          string `json:"incident_url"`
	IncidentUUID         string `json:"incident_uuid"`
	IncidentTitle        string `json:"incident_title"`
	IncidentMessage      string `json:"incident_message"`
	IncidentIntegrations []struct {
		UUID            string `json:"uuid"`
		IntegrationType int    `json:"integration_type"`
		Status          int    `json:"status"`
		Metadata        struct {
			Channels []struct {
				OrgID        int    `json:"org_id"`
				TeamID       string `json:"team_id"`
				ChannelID    string `json:"channel_id"`
				ChannelName  string `json:"channel_name"`
				RedirectURL  string `json:"redirect_url"`
				IncidentUUID string `json:"incident_uuid"`
			} `json:"channels"`
		} `json:"metadata"`
	} `json:"incident_integrations"`
	IncidentFields interface{} `json:"incident_fields"`
}

func (d *DatadogIncident) UnmarshalJSON(data []byte) error {
	// Use an alias to avoid infinite recursion.
	type Alias DatadogIncident
	var raw Alias
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	*d = DatadogIncident(raw)

	// Datadog templates emit the literal string "null" for every incident
	// field when the webhook is not related to an incident. Walk all top-level
	// string fields and normalize them.
	for _, ptr := range []*string{
		&d.IncidentPublicID,
		&d.IncidentSeverity,
		&d.IncidentStatus,
		&d.IncidentURL,
		&d.IncidentUUID,
		&d.IncidentTitle,
		&d.IncidentMessage,
	} {
		if *ptr == "null" {
			*ptr = ""
		}
	}
	return nil
}

type DatadogPayload struct {
	ID          string `json:"id"`
	LastUpdated int64  `json:"last_updated,string"`
	EventType   string `json:"event_type"`
	Title       string `json:"title"`
	Date        int64  `json:"date,string"`
	Org         struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"org"`
	Body string `json:"body"`

	Alert struct {
		AlertID              string `json:"alert_id"`
		AlertMetric          string `json:"alert_metric"`
		AlertQuery           string `json:"alert_query"`
		AlertStatus          string `json:"alert_status"`
		AlertScope           string `json:"alert_scope"`
		AlertTransition      string `json:"alert_transition"`
		AlertType            string `json:"alert_type"`
		AlertMetricNamespace string `json:"alert_metric_namespace"`
	} `json:"alert"`

	Incident DatadogIncident `json:"incident"`

	LogsSample string `json:"logs_sample"`

	Event struct {
		AggregKey string `json:"aggreg_key"`
		EventID   string `json:"event_id"`
		EventURL  string `json:"event_url"`
	} `json:"event"`
}

type DatadogQueryParams struct {
	TraceQuery    string
	LogQuery      string
	TraceFromTs   int64
	TraceToTs     int64
	LogFromTs     int64
	LogToTs       int64
	MetricsQuery  string
	MetricsFromTs int64
	MetricsToTs   int64
}

// Helper function to find a URL by key in message_parts.links
func extractLinkByKey(context *security.RequestContext, targetKey string, data any, pathToLinks ...string) string {
	current := data
	for _, key := range pathToLinks {
		m, ok := current.(map[string]any)
		if !ok {
			context.GetLogger().Error("Expected map at key %v, got %T\n", key, current)
			return ""
		}
		current = m[key]
	}

	// At this point, current should be a []any (slice of links)
	links, ok := current.([]any)
	if !ok {
		context.GetLogger().Error("Expected slice at end of path, got %T\n", current)
		return ""
	}

	for _, link := range links {
		if m, ok := link.(map[string]any); ok {
			if keyVal, ok := m["key"].(string); ok && keyVal == targetKey {
				if urlStr, ok := m["url"].(string); ok {
					return urlStr
				}
			}
		}
	}
	return ""
}

var (
	// The evaluation prefix may nest one level of parens, e.g.
	// change(max(last_5m),last_5m): — so the inner group has to allow a
	// balanced (...) pair, not just non-paren runs.
	rePrefix        = regexp.MustCompile(`^[a-z_]+\((?:[^()]|\([^()]*\))+\):(.+)`)
	reThreshold     = regexp.MustCompile(`(.+)\s+(?:>|>=|<|<=|==|!=)\s+[0-9\.-]+$`)
	reLogAlertQuery = regexp.MustCompile(`^logs?\("((?:[^"\\]|\\.)*)"\)`)
)

// parseLogQueryFromResultURL extracts the log search query and time range from result.logs_url
func parseLogQueryFromResultURL(logsURL string) (query string, fromTs, toTs int64, ok bool) {
	// logsURL is a relative path like /logs/analytics?query=...&from_ts=...&to_ts=...
	parsed, err := url.Parse(logsURL)
	if err != nil {
		return "", 0, 0, false
	}
	params := parsed.Query()
	query = params.Get("query")
	if query == "" {
		return "", 0, 0, false
	}
	if from := params.Get("from_ts"); from != "" {
		if v, err := strconv.ParseInt(from, 10, 64); err == nil {
			fromTs = v / 1000 // convert ms to seconds
		}
	}
	if to := params.Get("to_ts"); to != "" {
		if v, err := strconv.ParseInt(to, 10, 64); err == nil {
			toTs = v / 1000
		}
	}
	return query, fromTs, toTs, true
}

// datadogK8sSubject is the Kubernetes subject extracted from a set of Datadog
// facets (monitor_groups, result.group, tags, or a log-query string).
//
// Name/Kind is the *resolvable* subject: the owning workload (Deployment,
// StatefulSet, …) is preferred over the pod because the k8s_workloads inventory
// MatchWorkloadAndEnrich validates against holds controllers, not the ephemeral
// pods whose names carry a random ReplicaSet hash suffix. Pod and Container are
// kept as supporting identifiers so the specific instance isn't lost.
type datadogK8sSubject struct {
	Name      string // resolvable subject name (controller, else pod, else node)
	Kind      string // deployment|statefulset|daemonset|replicaset|job|cronjob|pod|node
	Namespace string
	Pod       string
	Container string
	Owner     string // owning controller name (empty when subject already is one / a node)
	OwnerKind string
}

// controllerFacets lists the Datadog workload tags in resolution priority. Datadog
// resolves a pod's ReplicaSet up to its Deployment, so kube_deployment carries the
// clean controller name and is preferred over kube_replica_set.
var controllerFacets = []struct{ tag, kind string }{
	{"kube_deployment", "deployment"},
	{"kube_stateful_set", "statefulset"},
	{"kube_daemon_set", "daemonset"},
	{"kube_replica_set", "replicaset"},
	{"kube_replication_controller", "replicationcontroller"},
	{"kube_job", "job"},
	{"kube_cronjob", "cronjob"},
}

// parseDatadogK8sSubject parses a list of "key:value" Datadog facets into a
// Kubernetes subject. Facets may be space- or comma-separated within a single
// entry (monitor_groups list items, result.group "a:b,c:d", or log-query tokens),
// so each entry is split on both before the key:value cut.
func parseDatadogK8sSubject(facets []string) datadogK8sSubject {
	vals := map[string]string{}
	for _, entry := range facets {
		for _, token := range strings.FieldsFunc(entry, func(r rune) bool { return r == ' ' || r == ',' }) {
			key, value, ok := strings.Cut(token, ":")
			if !ok {
				continue
			}
			key = strings.ToLower(strings.TrimSpace(key))
			// Datadog log queries and facets often quote values, e.g.
			// kube_deployment:"app-dev" or host:"node-1"; strip the quotes so the
			// parsed name matches the unquoted workload/host in the inventory.
			value = strings.Trim(strings.TrimSpace(value), `"'`)
			if key == "" || value == "" || value == "*" {
				continue
			}
			if _, seen := vals[key]; !seen {
				vals[key] = value
			}
		}
	}

	firstOf := func(keys ...string) string {
		for _, k := range keys {
			if v := vals[k]; v != "" {
				return v
			}
		}
		return ""
	}

	s := datadogK8sSubject{
		Namespace: firstOf("kube_namespace", "namespace"),
		Pod:       firstOf("pod_name", "pod"),
		Container: firstOf("kube_container_name", "container_name"),
	}

	// Resolve the owning controller from the specific workload tags first, then
	// fall back to the generic owner reference Datadog stamps on every pod.
	for _, cf := range controllerFacets {
		if v := vals[cf.tag]; v != "" {
			s.Owner = v
			s.OwnerKind = cf.kind
			break
		}
	}
	if s.Owner == "" {
		if name := vals["kube_ownerref_name"]; name != "" {
			s.Owner = name
			s.OwnerKind = strings.ToLower(vals["kube_ownerref_kind"])
		}
	}

	// Pick the subject: a resolvable controller, else the pod, else the node.
	switch {
	case s.Owner != "":
		s.Name = s.Owner
		s.Kind = s.OwnerKind
	case s.Pod != "":
		s.Name = s.Pod
		s.Kind = "pod"
	default:
		if node := firstOf("kube_node", "node", "host"); node != "" {
			s.Name = node
			s.Kind = "node"
		}
	}
	return s
}

// cloudResourceDimensions maps Datadog metric-query scope keys (CloudWatch / Azure
// Monitor / GCP dimension names) to a subject kind, in resolution priority. A
// metric or anomaly monitor's query filter names the exact resource it alerts on
// (e.g. aws.rds.write_latency{dbinstanceidentifier:my-db}); that identifier is a
// far better subject than the generic `service:` category tag or an LLM guess.
// Only specific, single-resource dimensions are listed — broad selectors such as
// env/region/availability-zone are intentionally excluded so a fleet-wide monitor
// doesn't resolve to a meaningless subject.
var cloudResourceDimensions = []struct{ key, kind string }{
	// AWS CloudWatch
	{"dbinstanceidentifier", "rds_instance"},
	{"dbclusteridentifier", "rds_cluster"},
	{"functionname", "lambda_function"},
	{"instance-id", "ec2_instance"},
	{"instanceid", "ec2_instance"},
	{"targetgroup", "elb_target_group"},
	{"loadbalancer", "load_balancer"},
	{"autoscalinggroupname", "auto_scaling_group"},
	{"tablename", "dynamodb_table"},
	{"cacheclusterid", "elasticache_cluster"},
	{"queuename", "sqs_queue"},
	{"topicname", "sns_topic"},
	{"streamname", "kinesis_stream"},
	{"bucketname", "s3_bucket"},
	{"distributionid", "cloudfront_distribution"},
	{"clustername", "cluster"},
	// Azure Monitor
	{"resource_name", "azure_resource"},
	{"resourcename", "azure_resource"},
	// GCP (project_id is least specific — a project-scoped quota alert has nothing finer)
	{"database_id", "gcp_database"},
	{"instance_id", "gcp_instance"},
	{"subscription_id", "gcp_subscription"},
	{"project_id", "gcp_project"},
}

// parseDatadogCloudSubject extracts a cloud-resource subject from Datadog metric
// query / scope strings. Each input may be a full monitor query
// ("avg:aws.rds.write_latency{dbinstanceidentifier:foo} > 1"), a comma-separated
// scope ("project_id:foo,location:global"), or a group string. Tokens are split on
// the punctuation Datadog uses in query expressions ({ } ( ) , whitespace) before
// the key:value cut, so a scope dimension is found wherever it sits. Returns the
// highest-priority resource found, its kind, and the matched dimension key.
func parseDatadogCloudSubject(inputs []string) (name, kind, dimension string) {
	vals := map[string]string{}
	for _, in := range inputs {
		for _, token := range strings.FieldsFunc(in, func(r rune) bool {
			return r == ' ' || r == ',' || r == '{' || r == '}' || r == '(' || r == ')'
		}) {
			key, value, ok := strings.Cut(token, ":")
			if !ok {
				continue
			}
			key = strings.ToLower(strings.TrimSpace(key))
			// Datadog quotes some scope values; strip them so the parsed name
			// matches the unquoted resource id in the inventory.
			value = strings.Trim(strings.TrimSpace(value), `"'`)
			if key == "" || value == "" || value == "*" {
				continue
			}
			if _, seen := vals[key]; !seen {
				vals[key] = value
			}
		}
	}
	for _, d := range cloudResourceDimensions {
		if v := vals[d.key]; v != "" {
			return normalizeCloudResourceValue(d.key, v), d.kind, d.key
		}
	}
	return "", "", ""
}

// normalizeCloudResourceValue trims Datadog's compound dimension encodings down to
// the bare resource name the inventory holds. ELB/target-group dimensions arrive as
// "targetgroup/<name>/<id>" or "app/<name>/<id>"; the middle segment is the name.
func normalizeCloudResourceValue(key, value string) string {
	switch key {
	case "targetgroup", "loadbalancer":
		if parts := strings.Split(value, "/"); len(parts) >= 2 {
			return parts[1]
		}
	}
	return value
}

// datadogWorkload is a workload row resolved from the k8s_workloads inventory.
type datadogWorkload struct {
	Name            string `db:"name"`
	Namespace       string `db:"namespace"`
	Kind            string `db:"kind"`
	CloudResourceId string `db:"cloud_resource_id"`
	CloudAccountId  string `db:"cloud_account_id"`
}

// lookupWorkloadByDatadogService resolves a Datadog `service` tag value to a
// workload via its tags.datadoghq.com/service label, searching every candidate
// cloud account. Jobs/CronJobs are excluded (they aren't in the workload
// inventory). Returns ok=false on no match; a no-rows result is not logged as an
// error since "this alert isn't about a known workload" is an expected outcome.
func lookupWorkloadByDatadogService(sc *security.RequestContext, dbms *database.DatabaseManager, tenantId string, candidateAccountIds []string, service string) (datadogWorkload, bool) {
	lookupService := service
	if parts := strings.SplitN(service, ",", 2); len(parts) > 1 {
		lookupService = strings.TrimSpace(parts[0])
	}
	if lookupService == "" {
		return datadogWorkload{}, false
	}
	var w datadogWorkload
	err := dbms.Db.Get(&w, `
		SELECT name, namespace, kind, cloud_resource_id, cloud_account_id::text
		FROM k8s_workloads
		WHERE tenant_id = $1
		  AND cloud_account_id = ANY($2)
		  AND is_active = true
		  AND kind NOT IN ('Job', 'CronJob')
		  AND labels->>'tags.datadoghq.com/service'::text = $3
		LIMIT 1
	`, tenantId, pq.Array(candidateAccountIds), lookupService)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			sc.GetLogger().Error("datadog service-tag workload lookup failed", "error", err, "service", lookupService)
		}
		return datadogWorkload{}, false
	}
	return w, true
}

// lookupWorkloadByName resolves a workload by its plain k8s name across the
// candidate accounts. Used as a fallback when the datadog service-tag lookup
// misses: the webhook_subject_name_extractor agent's options include bare workload
// names (not only tags.datadoghq.com/service values), so it can legitimately return
// a name with no matching service tag.
func lookupWorkloadByName(sc *security.RequestContext, dbms *database.DatabaseManager, tenantId string, candidateAccountIds []string, name string) (datadogWorkload, bool) {
	lookupName := name
	if parts := strings.SplitN(name, ",", 2); len(parts) > 1 {
		lookupName = strings.TrimSpace(parts[0])
	}
	if lookupName == "" {
		return datadogWorkload{}, false
	}
	var w datadogWorkload
	err := dbms.Db.Get(&w, `
		SELECT name, namespace, kind, cloud_resource_id, cloud_account_id::text
		FROM k8s_workloads
		WHERE tenant_id = $1
		  AND cloud_account_id = ANY($2)
		  AND is_active = true
		  AND kind NOT IN ('Job', 'CronJob')
		  AND name = $3
		LIMIT 1
	`, tenantId, pq.Array(candidateAccountIds), lookupName)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			sc.GetLogger().Error("datadog plain-name workload lookup failed", "error", err, "name", lookupName)
		}
		return datadogWorkload{}, false
	}
	return w, true
}

// lookupPodOwner resolves a pod to its owning workload from k8s_pods, searching
// every candidate cloud account. The k8s-collector already resolves each pod to its
// top-level controller and stores it in workload_name/workload_type (Deployment,
// StatefulSet, DaemonSet, Job, …), so a plain read suffices — no join to
// k8s_workloads needed. (For the rare pod recorded with a ReplicaSet owner, that
// ReplicaSet name is used as-is; it's still closer to the workload than the
// hash-suffixed pod, and it's a fraction of a percent of pods.) namespace may be
// empty — Datadog "No data" scopes often omit kube_namespace — so the pod is matched
// by name alone and its namespace is returned to the caller for backfill. Returns
// ok=false on no match; an alert about a pod not in k8s state is expected, so a
// no-rows result is not logged as an error.
func lookupPodOwner(sc *security.RequestContext, dbms *database.DatabaseManager, tenantId string, candidateAccountIds []string, namespace, podName string) (ownerName, ownerKind, ns string, ok bool) {
	// Fail-fast: without a tenant and at least one cloud account this would either
	// error or scan across tenants — never run it unscoped.
	if strings.TrimSpace(podName) == "" || tenantId == "" || len(candidateAccountIds) == 0 {
		return "", "", "", false
	}
	var row struct {
		WorkloadName string `db:"workload_name"`
		WorkloadType string `db:"workload_type"`
		Namespace    string `db:"namespace"`
	}
	// Build the namespace filter dynamically rather than "$4 = '' OR namespace = $4":
	// the OR form defeats the index on (tenant_id, name), so omit the
	// predicate entirely when the scope carried no namespace.
	query := `
		SELECT workload_name, workload_type, namespace
		FROM k8s_pods
		WHERE tenant_id = $1
		  AND cloud_account_id = ANY($2)
		  AND name = $3
		  AND workload_name IS NOT NULL AND workload_name <> ''`
	args := []any{tenantId, pq.Array(candidateAccountIds), strings.TrimSpace(podName)}
	if ns := strings.TrimSpace(namespace); ns != "" {
		query += " AND namespace = $4"
		args = append(args, ns)
	}
	query += " ORDER BY last_seen DESC NULLS LAST LIMIT 1"
	err := dbms.Db.Get(&row, query, args...)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			sc.GetLogger().Error("datadog pod-owner lookup failed", "error", err, "pod", podName)
		}
		return "", "", "", false
	}
	return row.WorkloadName, strings.ToLower(row.WorkloadType), row.Namespace, true
}

// parseLogAlertQuery extracts the inner search query from a log alert monitor query
// e.g. logs("service:sqlserver \"Login failed\"").index("*").rollup("count").by("host").last("5m") > 0
// returns: service:sqlserver "Login failed"
// Also handles log() (singular) and escaped quotes inside the query.
func parseLogAlertQuery(monitorQuery string) (string, bool) {
	matches := reLogAlertQuery.FindStringSubmatch(monitorQuery)
	if len(matches) == 2 {
		// Unescape inner quotes from the monitor query DSL
		query := strings.ReplaceAll(matches[1], `\"`, `"`)
		return query, true
	}
	return "", false
}

// extractServiceFromLogQuery pulls a single service name from a Datadog log search
// query (the inner query of a log alert, e.g. `service:dd-log-demo status:error`).
// It returns a service only when the query names exactly one concrete service:
// alternation (`service:a OR service:b`) and wildcards (`service:*`) are ambiguous
// and left to the existing resolution path (Events-API tag / LLM). The scan is
// quote-aware: a `service:` that appears inside another filter's quoted value
// (e.g. `message:"... service:x ..."`) or a bare quoted phrase is free text, not a
// `service:` facet, and is skipped.
func extractServiceFromLogQuery(logQuery string) string {
	if logQuery == "" || strings.Contains(strings.ToUpper(logQuery), " OR ") {
		return ""
	}
	found := ""
	i, n := 0, len(logQuery)
	for i < n {
		switch c := logQuery[i]; {
		case isLogQuerySep(c):
			i++
		case c == '"' || c == '\'':
			// Bare quoted phrase (free-text search term) — not a facet; skip it.
			i = skipQuotedValue(logQuery, i)
		default:
			// Bareword key up to ':' or a separator.
			keyStart := i
			for i < n && !isLogQuerySep(logQuery[i]) && logQuery[i] != ':' {
				i++
			}
			if i >= n || logQuery[i] != ':' {
				continue // bareword term, not a key:value facet
			}
			key := logQuery[keyStart:i]
			i++ // consume ':'
			// Value: a quoted span or a bareword up to the next separator.
			var value string
			if i < n && (logQuery[i] == '"' || logQuery[i] == '\'') {
				vStart := i
				i = skipQuotedValue(logQuery, i)
				value = strings.Trim(logQuery[vStart:i], `"'`)
			} else {
				vStart := i
				for i < n && !isLogQuerySep(logQuery[i]) {
					i++
				}
				value = logQuery[vStart:i]
			}
			if !strings.EqualFold(strings.TrimSpace(key), "service") {
				continue
			}
			value = strings.TrimSpace(value)
			if value == "" || strings.Contains(value, "*") {
				continue
			}
			if found != "" && !strings.EqualFold(found, value) {
				return "" // more than one distinct service — ambiguous
			}
			found = value
		}
	}
	return found
}

// isLogQuerySep reports whether c separates tokens in a Datadog log query.
func isLogQuerySep(c byte) bool {
	return c == ' ' || c == '(' || c == ')'
}

// skipQuotedValue returns the index just past the quoted span that starts at i
// (logQuery[i] must be a quote), honoring backslash escapes. If the quote is
// unterminated it returns len(s).
func skipQuotedValue(s string, i int) int {
	quote := s[i]
	for i++; i < len(s); i++ {
		if s[i] == '\\' && i+1 < len(s) {
			i++ // skip the escaped char
			continue
		}
		if s[i] == quote {
			return i + 1
		}
	}
	return len(s)
}

func parseMetricFromMonitorQuery(monitorQuery string) (string, error) {
	var metricAndThreshold string
	if matches := rePrefix.FindStringSubmatch(monitorQuery); len(matches) == 2 {
		metricAndThreshold = strings.TrimSpace(matches[1])
	} else {
		metricAndThreshold = monitorQuery
	}
	if matches := reThreshold.FindStringSubmatch(metricAndThreshold); len(matches) == 2 {
		return strings.TrimSpace(matches[1]), nil
	}
	if metricAndThreshold == "" {
		return "", fmt.Errorf("failed to parse empty query from monitor: %s", monitorQuery)
	}
	return metricAndThreshold, nil
}

// CallChatCompletionAPI resolves a service name for the given title via the
// webhook_subject_name_extractor agent. It is retained for the historical-mapping
// backfill (see webhook_subject_mappings.go); the applicationNames argument is
// ignored — the agent sources the running services itself, server-side and cached.
func CallChatCompletionAPI(sc *security.RequestContext, accountId, title, applicationNames string) string {
	return core.ResolveSubjectNameViaAgent(sc, accountId, "", title, "", "", map[string]string{})
}

func (m DatadogWebhook) ProcessEventWebook(sc *security.RequestContext, settings []core.IntegrationConfigValue, accountId, webhookPayloadString string) ([]core.EventIncomingWebhook, error) {
	// The incoming payload is a JSON with a "payload" field which is a stringified JSON.
	var outerPayload map[string]any
	if err := common.UnmarshalJson([]byte(webhookPayloadString), &outerPayload); err != nil {
		return nil, fmt.Errorf("datadogwebhook: failed to unmarshal outer payload: %w", err)
	}

	innerPayloadStr, ok := outerPayload["payload"].(string)
	if !ok {
		if _, ok := outerPayload["event_type"]; ok {
			innerPayloadStr = webhookPayloadString
		} else {
			sc.GetLogger().Error("datadogwebhook: unable to process webhook data", "payload_bytes", len(webhookPayloadString))
			return nil, errors.New("datadogwebhook: unable to process webhook data")
		}
	}

	var p DatadogPayload
	if err := common.UnmarshalJson([]byte(innerPayloadStr), &p); err != nil {
		return nil, fmt.Errorf("datadogwebhook: failed to unmarshal inner payload: %w", err)
	}

	// Datadog sends literal string "null" for incident fields on non-incident alerts.
	// Normalize these to empty strings so downstream checks work correctly.
	if p.Incident.IncidentPublicID == "null" {
		p.Incident.IncidentPublicID = ""
	}
	if p.Incident.IncidentUUID == "null" {
		p.Incident.IncidentUUID = ""
	}
	if p.Incident.IncidentSeverity == "null" {
		p.Incident.IncidentSeverity = ""
	}
	if p.Incident.IncidentStatus == "null" {
		p.Incident.IncidentStatus = ""
	}
	if p.Incident.IncidentURL == "null" {
		p.Incident.IncidentURL = ""
	}

	// Extract status and priority from title
	titleMatches := datadogTitleRegex.FindStringSubmatch(p.Title)
	var priority, status, cleanTitle string
	if len(titleMatches) == 4 {
		priority = titleMatches[1]
		rawStatus := titleMatches[2]
		switch rawStatus {
		case "Triggered", "Re-Triggered", "Alert":
			status = string(event.EventStatusFiring)
		case "Recovered", "No Data":
			status = string(event.EventStatusResolved)
		case "Warn":
			status = string(event.EventStatusFiring)
		default:
			status = string(event.EventStatusFiring)
		}
		cleanTitle = titleMatches[3]
	} else {
		cleanTitle = p.Title
		// Attempt to extract status from title even if regex doesn't fully match
		if strings.Contains(strings.ToLower(p.Title), "recovered") || strings.Contains(strings.ToLower(p.Title), "no data") {
			status = string(event.EventStatusResolved)
		} else if strings.Contains(strings.ToLower(p.Title), "triggered") || strings.Contains(strings.ToLower(p.Title), "alert") {
			status = string(event.EventStatusFiring)
		} else if p.Incident.IncidentStatus == "completed" {
			status = string(event.EventStatusResolved)
		} else {
			status = string(event.EventStatusFiring)
		}
		priority = "P3" // Default priority if not found in title
	}

	if p.Incident.IncidentSeverity != "" && p.Incident.IncidentSeverity != "UNKNOWN" {
		priority = p.Incident.IncidentSeverity
	}
	if p.Incident.IncidentStatus != "" {
		if p.Incident.IncidentStatus == "active" {
			status = string(event.EventStatusFiring)
		}
		if p.Incident.IncidentStatus == "resolved" || p.Incident.IncidentStatus == "stable" {
			status = string(event.EventStatusResolved)
		}
	}
	if p.Incident.IncidentTitle != "" {
		cleanTitle = p.Incident.IncidentTitle
	}

	var eventURL, monitorID string
	// Read here, from the webhook's own body: the Events API text that replaces
	// p.Body below links the monitor by relative URL, which the regex never matches.
	monitorGroup := datadogMonitorGroup(p.Body)
	monitorURLMatches := datadogMonitorURLRegex.FindStringSubmatch(p.Body)
	if len(monitorURLMatches) >= 2 {
		eventURL = monitorURLMatches[0]
		monitorID = monitorURLMatches[2] // Capture group 2 for the ID
	} else {
		// Try to extract monitor ID from title if not found in body
		monitorIDMatches := datadogMonitorIDRegex.FindStringSubmatch(p.Title)
		if len(monitorIDMatches) >= 2 {
			monitorID = monitorIDMatches[1]
		}
	}
	// Fallback: use alert_id as monitor ID (e.g. synthetics alerts have alert_id but no /monitors/ URL in body)
	if monitorID == "" && p.Alert.AlertID != "" {
		monitorID = p.Alert.AlertID
	}
	if p.Incident.IncidentURL != "" {
		eventURL = p.Incident.IncidentURL
	}
	if eventURL == "" && p.Event.EventURL != "" {
		eventURL = p.Event.EventURL
	}
	apiKey, appKey, site, err := GetDatadogConfigs(sc, accountId)
	if err != nil {
		sc.GetLogger().Error("datadogwebhook: failed to get datadog configs", "error", err)
	}

	evidences := []event.EventEvidence{}

	// Extract tags from URLs in the body
	labels := make(map[string]string)
	var allTags []string

	// Get additional event details from Datadog Events API
	eventDetails := make(map[string]any)
	if apiKey != "" && p.Incident.IncidentPublicID == "" {
		const (
			maxRetries = 3
			retryDelay = 5 * time.Second
		)
		time.Sleep(retryDelay)
		eventDetails1, evidence1, err := getDatadogEvent(sc, apiKey, appKey, site, p.ID)
		attempts := 1
		for i := 1; i <= maxRetries && err != nil; i++ {
			sc.GetLogger().Warn("Failed to get Datadog event details, retrying...", "attempt", i, "error", err)
			time.Sleep(retryDelay)
			eventDetails1, evidence1, err = getDatadogEvent(sc, apiKey, appKey, site, p.ID)
			attempts++
		}
		if err != nil {
			sc.GetLogger().Error("Failed to get Datadog event details after all retries", "attempts", attempts, "error", err)
		} else {
			sc.GetLogger().Info("Successfully fetched Datadog event details", "attempts", attempts)
		}
		eventDetails = eventDetails1
		if evidence1.Type != "" {
			evidences = append(evidences, evidence1)
		}
	}

	tracesURL := ""
	logURL := ""
	var eventPayload map[string]any
	var alertName string
	var subjectName string
	var subjectNamespace string
	var subjectKind string
	var deploymentName string
	var deploymentKind string

	// applyK8sSubject merges a parsed Datadog k8s subject into the running subject
	// vars. First non-empty wins so an earlier, more authoritative source (the
	// monitor's group-by) isn't clobbered by a later one (the log URL), which
	// instead fills any gaps. s.Name already carries the resolution priority
	// (owning controller > pod > node), so whatever Datadog names in the scope —
	// deployment, or just a pod_name — becomes the subject directly, with its kind.
	applyK8sSubject := func(s datadogK8sSubject) {
		if subjectNamespace == "" && s.Namespace != "" {
			subjectNamespace = s.Namespace
		}
		if deploymentName == "" && s.Owner != "" {
			deploymentName = s.Owner
			deploymentKind = s.OwnerKind
		}
		if subjectName == "" && s.Name != "" {
			subjectName = s.Name
			subjectKind = s.Kind
		}
		if s.Pod != "" && labels["pod_name"] == "" {
			labels["pod_name"] = s.Pod
		}
		if s.Container != "" && labels["container_name"] == "" {
			labels["container_name"] = s.Container
		}
	}

	issueId := ""
	if len(eventDetails) > 0 {
		if event, ok := eventDetails["event"].(map[string]any); ok {
			if payload, ok := event["payload"].(string); ok {
				// Unescape and parse the JSON
				if err := json.Unmarshal([]byte(payload), &eventPayload); err != nil {
					sc.GetLogger().Error("failed to unmarshal datadog payload", "error", err)
				}
				tracesURL = extractLinkByKey(sc, "traces", eventPayload, "message_parts", "links")
				logURL = extractLinkByKey(sc, "logs", eventPayload, "message_parts", "links")
				if monitors, ok := eventPayload["monitor"].(map[string]any); ok {
					if name, ok := monitors["name"].(string); ok {
						if name != "" {
							alertName = name
						} else {
							alertName = monitorID
						}
					} else {
						alertName = monitorID
						sc.GetLogger().Warn("monitor.name is missing or empty string")
					}
				} else {
					sc.GetLogger().Warn("eventPayload.monitors is not a map")
				}
				// Fallback: extract monitorID from Datadog API response when body/title regex failed
				if monitorID == "" {
					if mid, ok := event["monitor_id"]; ok {
						switch v := mid.(type) {
						case float64:
							monitorID = fmt.Sprintf("%.0f", v)
						case string:
							monitorID = v
						}
					}
				}
				// monitor_groups is the monitor's group-by, a list of "key:value" tags
				// e.g. ["kube_cluster_name:example-cluster", "pod_name:app-dev-bf96c4549-9wnpn"].
				// It's the most authoritative subject source, so it runs first.
				if monitorGroups, ok := event["monitor_groups"].([]interface{}); ok {
					facets := make([]string, 0, len(monitorGroups))
					for _, mg := range monitorGroups {
						if group, ok := mg.(string); ok {
							facets = append(facets, group)
						}
					}
					applyK8sSubject(parseDatadogK8sSubject(facets))
				}
				// result.group is a comma-separated facet string ("a:b,c:d"); parse it
				// the same way instead of dumping the raw, key-prefixed string into the
				// subject. Fills any gap the monitor groups left.
				if result, ok := eventPayload["result"].(map[string]interface{}); ok {
					if group, ok := result["group"].(string); ok && group != "" {
						applyK8sSubject(parseDatadogK8sSubject([]string{group}))
					}
				}

			}
			if text, ok := event["text"].(string); ok {
				p.Body = text
			}
			if tags, ok := event["tags"].([]any); ok {
				for _, tag := range tags {
					if tagStr, ok := tag.(string); ok {
						allTags = append(allTags, tagStr)
						kv := strings.SplitN(tagStr, ":", 2)
						if len(kv) == 2 {
							labels[kv[0]] = kv[1]
							// Check for issue.id in tags for error tracking
							if kv[0] == "issue.id" {
								issueId = kv[1]
							}
						}
					}
				}
			}
		}
	} else {
		// Fallback to extracting tags from the body if API call fails
		tagsMatches := datadogTagsRegex.FindAllStringSubmatch(p.Body, -1)
		for _, match := range tagsMatches {
			if len(match) >= 2 {
				decodedTags, err := url.QueryUnescape(match[1])
				if err == nil {
					for pair := range strings.SplitSeq(decodedTags, ",") {
						allTags = append(allTags, pair)
						kv := strings.SplitN(pair, ":", 2)
						if len(kv) == 2 {
							labels[kv[0]] = kv[1]
						}
					}
				}
			}
		}
	}

	// Event tags carry the same kube_* facets and are a reliable subject source
	// when the monitor wasn't grouped by a k8s tag. Lowest priority — only fills
	// gaps the monitor_groups/result.group left.
	if len(allTags) > 0 {
		applyK8sSubject(parseDatadogK8sSubject(allTags))
	}

	if p.Incident.IncidentUUID != "" {
		labels["incident_uuid"] = p.Incident.IncidentUUID
		incidentDetails, evidence5, err := getDatadogIncidentDetails(sc, apiKey, appKey, site, p.Incident.IncidentPublicID)
		if err != nil {
			sc.GetLogger().Error("Failed to get Datadog incident details", "error", err)
		} else {
			if incident, ok := incidentDetails["data"].(map[string]interface{}); ok {
				if attributes, ok := incident["attributes"].(map[string]interface{}); ok {
					if fields, ok := attributes["fields"].(map[string]interface{}); ok {
						// Extract ALL incident fields automatically with normalized names
						for fieldName, fieldData := range fields {
							if fieldMap, ok := fieldData.(map[string]interface{}); ok {
								if value := fieldMap["value"]; value != nil {
									// Normalize field names: "Product SKU" → "product_sku"
									normalizedName := strings.ToLower(strings.ReplaceAll(fieldName, " ", "_"))

									switch v := value.(type) {
									case string:
										// Single string value
										labels[normalizedName] = v
										// Backward compatibility: set subjectName for services field
										if normalizedName == "services" {
											subjectName = v
										}

									case []interface{}:
										// Multiselect field (e.g., Env: ["eu-production", "us-production"])
										var parts []string
										for i, item := range v {
											if s, ok := item.(string); ok {
												parts = append(parts, s)
												// Create indexed labels: env_0, env_1, etc.
												labels[fmt.Sprintf("%s_%d", normalizedName, i)] = s
											}
										}
										// Also create main label with first value
										if len(parts) > 0 {
											labels[normalizedName] = parts[0]
											// Backward compatibility: set subjectName for services field
											switch normalizedName {
											case "services":
												subjectName = parts[0]
												labels["service"] = strings.Join(parts, ",")
											case "env":
												labels["env"] = parts[0]
											}
										}

									case float64, int, bool:
										// Numeric or boolean values
										labels[normalizedName] = fmt.Sprintf("%v", v)
									}
								}
							}
						}
					}
				}
			}

			// Extract monitor ID from summary URL (e.g. https://p44.datadoghq.com/monitors/10285541)
			if summary, ok := labels["summary"]; ok {
				if matches := datadogMonitorPathRegex.FindStringSubmatch(summary); len(matches) > 1 {
					labels["monitor_id"] = matches[1]

					// Fetch monitor details from Datadog API
					monitorDetails, monitorEvidence, monitorErr := getDatadogMonitorDetails(sc, apiKey, appKey, site, matches[1])
					if monitorErr != nil {
						sc.GetLogger().Error("Failed to get Datadog monitor details", "monitorId", matches[1], "error", monitorErr)
					} else {
						evidences = append(evidences, monitorEvidence)
						if query, ok := monitorDetails["query"].(string); ok && query != "" {
							labels["monitor_query"] = query
						}
					}
				}
			}

		}
		evidences = append(evidences, evidence5)
	}
	if p.Incident.IncidentTitle != "" {
		alertName = p.Incident.IncidentTitle
	}

	if len(p.Incident.IncidentIntegrations) > 0 {
		var slackChannelIDs []string
		var slackChannelNames []string
		for _, integration := range p.Incident.IncidentIntegrations {
			for _, ch := range integration.Metadata.Channels {
				if ch.RedirectURL == "" {
					continue
				}
				parsedURL, err := url.Parse(ch.RedirectURL)
				if err == nil && strings.HasSuffix(strings.ToLower(parsedURL.Host), "slack.com") {
					slackChannelIDs = append(slackChannelIDs, ch.ChannelID)
					slackChannelNames = append(slackChannelNames, ch.ChannelName)
				}
			}
		}
		if len(slackChannelIDs) > 0 {
			labels["slack_channel_id"] = strings.Join(slackChannelIDs, ",")
			labels["slack_channel_name"] = strings.Join(slackChannelNames, ",")
		}
	}

	//"[P2] [Triggered on {issue.id:2df20914-58c8-11f0-b092-da7ad0900000}] [New issue] New issue to review"
	if issueId == "" && strings.Contains(p.Title, "issue.id") {
		sc.GetLogger().Info("unable to find issue detail for monitor trigger, looking for title", "title", p.Title, "issue", p.ID)
		issueIdMatches := datadogIssueIdRegex.FindStringSubmatch(p.Title)
		if len(issueIdMatches) >= 2 {
			issueId = issueIdMatches[1]
		}
	}

	if issueId != "" {
		sc.GetLogger().Info("fetching issue details from datadog", "issue_id", issueId)
		data, errTrackingEvidence, err := getDatadogErrorTrackingIssueDetails(sc, apiKey, appKey, site, issueId)
		if err != nil {
			sc.GetLogger().Error("failed to get datadog error tracking issue details", "error", err, "issue_id", issueId)
		} else {
			evidences = append(evidences, errTrackingEvidence)
			if data != nil {
				if dataItems, ok := data["data"].([]any); ok && len(dataItems) > 0 {
					if firstItem, ok := dataItems[0].(map[string]any); ok {
						if attributes, ok := firstItem["attributes"].(map[string]any); ok {
							if tags, ok := attributes["tags"].([]any); ok {
								for _, tag := range tags {
									if tagStr, ok := tag.(string); ok {
										allTags = append(allTags, tagStr)
										kv := strings.SplitN(tagStr, ":", 2)
										if len(kv) == 2 {
											labels[kv[0]] = kv[1]
										}
									}
								}
							}
						}
					}
				}
			}
		}
	}

	// alertName comes only from the Datadog event fetched above. When that fetch
	// did not happen — most often because the account has no Datadog API
	// integration linked — there is no name and no monitor query to record, so
	// skip the rule rather than write a nameless one.
	if p.Incident.IncidentPublicID == "" && strings.TrimSpace(alertName) == "" {
		sc.GetLogger().Warn("datadogwebhook: skipping event rule, alert name unresolved", "account_id", accountId, "event_id", p.ID)
	}
	if p.Incident.IncidentPublicID == "" && strings.TrimSpace(alertName) != "" {
		go func() {
			alertQuery := ""
			alertMessage := ""
			alertDuration := 0.0
			alertCategory := "alert"
			if p.Incident.IncidentPublicID != "" {
				alertCategory = "incident"
			}
			if transition, ok := eventPayload["transition"].(map[string]interface{}); ok {
				if transType, ok := transition["trans_type"].(string); ok {
					alertCategory = transType
				}
			}
			if monitor, ok := eventPayload["monitor"].(map[string]interface{}); ok {
				if query, ok := monitor["query"].(string); ok {
					alertQuery = query
				}
				if message, ok := monitor["message"].(string); ok {
					alertMessage = message
				}
			}
			if duration, ok := eventPayload["duration"].(float64); ok {
				alertDuration = duration
			}

			eventReq := eventrule.EventConfig{
				Annotations: struct {
					Description string `json:"description"`
					Summary     string `json:"summary"`
					Runbook     string `json:"runbook"`
				}{
					Description: alertMessage,
					Summary:     alertMessage,
				},
				Expr: alertQuery,
				Labels: struct {
					Severity string `json:"severity"`
				}{Severity: "warning"},
				Alert:         alertName,
				Duration:      strconv.FormatFloat(alertDuration, 'f', -1, 64),
				AccountID:     accountId,
				Source:        "datadog_webhook",
				Category:      alertCategory,
				Severity:      "warning",
				Enabled:       true,
				TriggerParams: []map[string]interface{}{},
				ActionParams:  []map[string]interface{}{},
			}
			_, err := eventrule.CreateEventRule(sc, eventReq)
			if err != nil {
				sc.GetLogger().Error("CreateEventRule failed", "error", err)
			}
		}()

	}

	var queryParams []DatadogQueryParams

	defaultFromTs := int64(p.Date/1000 - 600)
	defaultToTs := int64(p.Date/1000 + 600)

	if tracesURL != "" {
		traces, err := url.Parse(tracesURL)
		if err != nil {
			sc.GetLogger().Error("failed to parse datadog trace url", "error", err)
		} else {
			tracesQueryParams := traces.Query()
			qp := DatadogQueryParams{}
			if query := tracesQueryParams.Get("query"); query != "" {
				qp.TraceQuery = query
			}

			if fromTs := tracesQueryParams.Get("from_ts"); fromTs != "" {
				if fromInt, err := strconv.Atoi(fromTs); err == nil {
					qp.TraceFromTs = int64(fromInt)
				} else {
					sc.GetLogger().Error("Invalid 'from_ts' value for traces, using fallback", "from_ts", fromTs, "error", err)
					qp.TraceFromTs = defaultFromTs
				}
			} else {
				qp.TraceFromTs = defaultFromTs
			}

			if toTs := tracesQueryParams.Get("to_ts"); toTs != "" {
				if toInt, err := strconv.Atoi(toTs); err == nil {
					qp.TraceToTs = int64(toInt)
				} else {
					sc.GetLogger().Error("Invalid 'to_ts' value for traces, using fallback", "to_ts", toTs, "error", err)
					qp.TraceToTs = defaultToTs
				}
			} else {
				qp.TraceToTs = defaultToTs
			}

			if qp.TraceQuery != "" {
				queryParams = append(queryParams, qp)
			}
		}
	}

	// Fallback to parsing logURL only if no log query was found in playbooks
	if logURL != "" {
		log, err := url.Parse(logURL)
		if err != nil {
			sc.GetLogger().Error("failed to parse datadog log url", "error", err)
		} else {
			logQueryParams := log.Query()
			qp := DatadogQueryParams{}
			logQuery := logQueryParams.Get("query")
			if logQuery != "" {
				qp.LogQuery = logQuery
			}

			// Extract the K8s subject from the log query facets. Fills any gap the
			// monitor groups / result.group left; first-non-empty wins so a subject
			// already resolved upstream isn't clobbered.
			if logQuery != "" {
				applyK8sSubject(parseDatadogK8sSubject([]string{logQuery}))
				sc.GetLogger().Info("k8s subject after datadog log url",
					"namespace", subjectNamespace, "kind", subjectKind, "owner", deploymentName, "subject", subjectName)
			}

			if fromTs := logQueryParams.Get("from_ts"); fromTs != "" {
				if fromInt, err := strconv.Atoi(fromTs); err == nil {
					qp.LogFromTs = int64(fromInt)
				} else {
					sc.GetLogger().Error("Invalid 'from_ts' value for log, using fallback", "from_ts", fromTs, "error", err)
					qp.LogFromTs = defaultFromTs
				}
			} else {
				qp.LogFromTs = defaultFromTs
			}

			if toTs := logQueryParams.Get("to_ts"); toTs != "" {
				if toInt, err := strconv.Atoi(toTs); err == nil {
					qp.LogToTs = int64(toInt)
				} else {
					sc.GetLogger().Error("Invalid 'to_ts' value for log, using fallback", "to_ts", toTs, "error", err)
					qp.LogToTs = defaultToTs
				}
			} else {
				qp.LogToTs = defaultToTs
			}

			// Default to wildcard when log URL has timestamps but no query
			// (e.g. synthetics_alert where alert_query is "no_query").
			if qp.LogQuery == "" {
				qp.LogQuery = "*"
			}
			queryParams = append(queryParams, qp)
		}
	}

	if len(eventPayload) > 0 {
		_, evidence4, err := getDatadogEventPayload(sc, eventPayload, p)
		if err != nil {
			sc.GetLogger().Error("failed to get datadog event payload", "error", err)
		}
		if evidence4.Type != "" {
			evidences = append(evidences, evidence4)
		}

		if monitors, ok := eventPayload["monitor"].(map[string]any); ok {
			monitorType, _ := monitors["type"].(string)
			monitorQuery, _ := monitors["query"].(string)

			if monitorType == "query alert" && monitorQuery != "" {
				apiQuery, err := parseMetricFromMonitorQuery(monitorQuery)
				if err != nil {
					sc.GetLogger().Error("failed to parse datadog monitor query", "query", monitorQuery, "error", err)
				} else {
					queryParams = append(queryParams, DatadogQueryParams{
						MetricsQuery:  apiQuery,
						MetricsFromTs: defaultFromTs,
						MetricsToTs:   defaultToTs,
					})
				}
			}

			// For log alert monitors, extract the inner log search query.
			// Prefer timestamps from result.logs_url (exact alert window) over defaults.
			if monitorType == "log alert" && monitorQuery != "" && logURL == "" {
				if logQuery, ok := parseLogAlertQuery(monitorQuery); ok {
					sc.GetLogger().Info("extracted log query from log alert monitor", "query", logQuery)
					qp := DatadogQueryParams{
						LogQuery:  logQuery,
						LogFromTs: defaultFromTs,
						LogToTs:   defaultToTs,
					}
					// Try to use precise timestamps from result.logs_url
					if result, ok := eventPayload["result"].(map[string]any); ok {
						if resultLogsURL, ok := result["logs_url"].(string); ok && resultLogsURL != "" {
							if _, fromTs, toTs, ok := parseLogQueryFromResultURL(resultLogsURL); ok {
								if fromTs > 0 {
									qp.LogFromTs = fromTs
								}
								if toTs > 0 {
									qp.LogToTs = toTs
								}
							}
						}
					}
					queryParams = append(queryParams, qp)
					logURL = "from_monitor_query"
				}
			}
		}

		// Fallback: extract log query from result.logs_url (when no monitor query was available)
		if logURL == "" {
			if result, ok := eventPayload["result"].(map[string]any); ok {
				if resultLogsURL, ok := result["logs_url"].(string); ok && resultLogsURL != "" {
					if query, fromTs, toTs, ok := parseLogQueryFromResultURL(resultLogsURL); ok {
						sc.GetLogger().Info("extracted log query from result.logs_url", "query", query, "fromTs", fromTs, "toTs", toTs)
						qp := DatadogQueryParams{LogQuery: query}
						if fromTs > 0 {
							qp.LogFromTs = fromTs
						} else {
							qp.LogFromTs = defaultFromTs
						}
						if toTs > 0 {
							qp.LogToTs = toTs
						} else {
							qp.LogToTs = defaultToTs
						}
						queryParams = append(queryParams, qp)
						logURL = "from_result_logs_url"
					}
				}
			}
		}
	}

	// Fallback: build log query from available tags (K8s and non-K8s)
	if logURL == "" {
		var parts []string
		// K8s labels
		if labels["kube_namespace"] != "" {
			parts = append(parts, fmt.Sprintf("kube_namespace:%s", labels["kube_namespace"]))
		}
		if labels["pod_name"] != "" {
			parts = append(parts, fmt.Sprintf("pod_name:%s", labels["pod_name"]))
		}
		// Non-K8s: use host and service tags
		if len(parts) == 0 {
			if labels["host"] != "" {
				parts = append(parts, fmt.Sprintf("host:%s", labels["host"]))
			}
			if labels["service"] != "" {
				parts = append(parts, fmt.Sprintf("service:%s", labels["service"]))
			}
			if labels["dbms"] != "" {
				parts = append(parts, fmt.Sprintf("service:%s", labels["dbms"]))
			}
		}
		query := strings.Join(parts, " ")
		if query != "" {
			qp := DatadogQueryParams{LogQuery: query}
			monitor, err := url.Parse(eventURL)
			if err != nil {
				sc.GetLogger().Error("failed to parse datadog monitor url", "error", err)
				qp.LogFromTs = defaultFromTs
				qp.LogToTs = defaultToTs
			} else {
				monitorQueryParams := monitor.Query()
				if fromTs := monitorQueryParams.Get("from_ts"); fromTs != "" {
					if fromInt, err := strconv.Atoi(fromTs); err == nil {
						qp.LogFromTs = int64(fromInt)
					} else {
						sc.GetLogger().Error("Invalid 'from_ts' value for monitor, using fallback", "from_ts", fromTs, "error", err)
						qp.LogFromTs = defaultFromTs
					}
				} else {
					qp.LogFromTs = defaultFromTs
				}

				if toTs := monitorQueryParams.Get("to_ts"); toTs != "" {
					if toInt, err := strconv.Atoi(toTs); err == nil {
						qp.LogToTs = int64(toInt)
					} else {
						sc.GetLogger().Error("Invalid 'to_ts' value for monitor, using fallback", "to_ts", toTs, "error", err)
						qp.LogToTs = defaultToTs
					}
				} else {
					qp.LogToTs = defaultToTs
				}
			}
			queryParams = append(queryParams, qp)
		}
	}

	// Set log_query and time range labels for auto-execute actions (datadogLogsAction checks this)
	for _, qp := range queryParams {
		if qp.LogQuery != "" {
			labels["log_query"] = qp.LogQuery
			if qp.LogFromTs > 0 {
				labels["log_from_ts"] = fmt.Sprintf("%d", qp.LogFromTs)
			}
			if qp.LogToTs > 0 {
				labels["log_to_ts"] = fmt.Sprintf("%d", qp.LogToTs)
			}
			break
		}
	}

	if apiKey != "" {
		for _, qp := range queryParams {
			if qp.TraceQuery != "" {
				sc.GetLogger().Info("datadog trace details", "queryParam", qp)
				_, evidence2, err := getDatadogTraces(sc, apiKey, appKey, site, qp, p)
				if err != nil {
					sc.GetLogger().Error("failed to get datadog trace details", "error", err)
				}
				if evidence2.Type != "" {
					evidences = append(evidences, evidence2)
				}
			}
			if qp.MetricsQuery != "" {
				sc.GetLogger().Info("datadog metric details", "queryParam", qp)
				_, evidence4, err := getDatadogMetrics(sc, apiKey, appKey, site, qp)
				if err != nil {
					sc.GetLogger().Error("failed to get datadog metrics data of actions", "error", err, "query", qp.MetricsQuery)
				} else if evidence4.Type != "" {
					evidences = append(evidences, evidence4)
				}
			}
		}
	}

	createdAt := time.UnixMilli(p.Date)
	updatedAt := time.UnixMilli(p.LastUpdated)

	// Add Datadog URLs to labels for auto-execute actions
	if tracesURL != "" {
		labels["traces_url"] = tracesURL
	}
	if logURL != "" {
		labels["log_url"] = logURL
	}

	// Add alert name for potential metric queries
	if alertName != "" {
		labels["alert_name"] = alertName
	}

	priorityMap := map[string]event.EventPriority{
		"P1":      event.EventPriorityHigh,
		"P2":      event.EventPriorityMedium,
		"P3":      event.EventPriorityLow,
		"P4":      event.EventPriorityInfo,
		"Unknown": event.EventPriorityInfo,
		"SEV-5":   event.EventPriorityInfo,
		"SEV-4":   event.EventPriorityLow,
		"SEV-3":   event.EventPriorityMedium,
		"SEV-2":   event.EventPriorityHigh,
		"SEV-1":   event.EventPriorityHigh,
	}

	fingerprint := p.Event.AggregKey
	legacyFingerprint := ""
	firingKey := ""
	findingId := p.ID
	isIncident := false
	if monitorID != "" && p.EventType != "notification" {
		fingerprint = fmt.Sprintf("%s-%s", monitorID, p.Event.AggregKey)
		// $AGGREG_KEY is already one per monitor group. A template without it left
		// every group of a multi-alert monitor on "<monitorID>-", so one group's
		// recovery closed them all; key on the group itself instead. Events opened
		// under the old key still close through legacyFingerprint.
		if p.Event.AggregKey == "" {
			if group := firstNonEmpty(monitorGroup, datadogGroupKey(p.Alert.AlertScope)); group != "" {
				legacyFingerprint = fingerprint
				fingerprint = fmt.Sprintf("%s-%s", monitorID, group)
			}
		}
		// $ID is new on every notification, so a re-notification of a group that is
		// still firing ([Re-Triggered], or [Warn] escalating to [Triggered]) opened
		// an event of its own beside the open one. With a FiringKey it updates the
		// group's open event instead, and a new event opens only when none is open
		// (core.firingFindingIDFor). The payload carries no key for one alert from
		// trigger to recovery, so the delivery's own time stands in: on the
		// notification that opens an event, that is when the alert began.
		// A multi-alert monitor whose group could not be derived is still on the
		// monitor-wide "<monitorID>-", shared by all its groups; folding there would
		// hide every group but the first, so it keeps one event per notification.
		if p.Event.AggregKey != "" || legacyFingerprint != "" || !datadogTitleGroupRegex.MatchString(p.Title) {
			firingKey = core.FiringKeyFromStart(fingerprint, createdAt)
		}
	} else if p.Incident.IncidentPublicID != "" {
		isIncident = true
		findingId = p.Incident.IncidentUUID
		fingerprint = p.Incident.IncidentUUID
	}
	ruleId, ruleIdIsFallback := datadogRuleID(alertName, monitorID, cleanTitle, isIncident)
	if ruleIdIsFallback {
		labels[event.LabelUnstableAggregationKey] = "true"
	}
	// Fallback: ensure fingerprint is never empty
	if fingerprint == "" && monitorID != "" {
		fingerprint = monitorID
	}
	if fingerprint == "" && alertName != "" {
		fingerprint = alertName
	}
	investigation := core.EventIncomingWebhookInvestigation{
		RuleName:    cleanTitle,
		RuleId:      ruleId,
		Fingerprint: fingerprint,
		Status:      event.EventStatus(status),
		Severity:    priorityMap[priority],
		SourceUrl:   eventURL,
		Labels:      labels,
		Evidences:   evidences,
	}

	// Remap account before enrichment so workload lookups target the correct account
	accountMapping := core.ParseAccountMapping(settings, sc.GetLogger())
	accountId = core.ApplyAccountMapping(accountId, labels, accountMapping)

	cloudResourceId := ""

	// alert_scope k8s fallback. alert_scope is Datadog's own structured group key
	// for the firing group — the exact "key:value,key:value" scope
	// (e.g. "kube_cluster_name:...,pod_name:app-dev-...") that the monitor's
	// group_states expose, delivered in the webhook itself (no API call). For
	// transitions where Datadog omits monitor_groups / result.group / tags —
	// notably "No data" — this is the ONLY place the k8s subject appears, so without
	// it the subject resolves empty and the event is dropped by the empty-subject
	// guard on ingest. Lowest priority: applyK8sSubject keeps the first non-empty
	// value, so any earlier, more authoritative source (monitor_groups / result /
	// tags / log-url) still wins; otherwise the pod (or node) here becomes the
	// subject directly. Cloud dimensions in the scope are ignored by
	// parseDatadogK8sSubject and handled by the query-scope cloud parser further
	// down (which reads alert_query/alert_scope for filter-scoped cloud monitors).
	if p.Alert.AlertScope != "" {
		applyK8sSubject(parseDatadogK8sSubject([]string{p.Alert.AlertScope}))
	}

	// Deterministic service from the log alert query. A log monitor's alert_query
	// (`logs("service:dd-log-demo status:error")...`) names the service in the raw
	// webhook for EVERY transition — including Recovered / No Data, where the
	// Datadog Events API event carries no `service:` tag and the body has no `tags=`
	// param, so labels["service"] would otherwise be empty and the alert falls to
	// the LLM even though the service is right there in the query. Only fills the
	// gap: the Events-API tag (parsed into labels["service"] above) still wins when
	// present, and parseLogAlertQuery returns false for non-log (metric) queries.
	if labels["service"] == "" {
		if logQuery, ok := parseLogAlertQuery(p.Alert.AlertQuery); ok {
			if svc := extractServiceFromLogQuery(logQuery); svc != "" {
				labels["service"] = svc
			}
		}
	}

	// Deterministic service-tag → workload match. Datadog tags every workload
	// with tags.datadoghq.com/service, and the alert already carries that value
	// in labels["service"]. Resolve it directly — this is the deterministic
	// equivalent of the LLM step below, which (per production data) just echoes
	// the same service tag back. Runs before the pod/node fallback so the
	// resolvable workload wins over an ephemeral pod, and before the LLM so this
	// path never needs an LLM call. Not gated on the LLM feature flag.
	if subjectName == "" {
		if svc := strings.TrimSpace(labels["service"]); svc != "" {
			if dbms, err := database.GetDatabaseManager(database.Metastore); err != nil {
				sc.GetLogger().Error("failed to get database manager for service-tag match", "error", err)
			} else {
				candidateAccountIds, lookupErr := core.GetLinkedCloudAccountIds(sc, accountId, IntegrationDatadogWebhook)
				if lookupErr != nil {
					sc.GetLogger().Warn("failed to expand linked cloud accounts for service-tag match, falling back to single account",
						"error", lookupErr, "account_id", accountId)
				}
				if len(candidateAccountIds) == 0 {
					candidateAccountIds = []string{accountId}
				}
				if workload, ok := lookupWorkloadByDatadogService(sc, dbms, sc.GetSecurityContext().GetTenantId(), candidateAccountIds, svc); ok {
					subjectName = workload.Name
					subjectNamespace = workload.Namespace
					subjectKind = strings.ToLower(workload.Kind)
					cloudResourceId = workload.CloudResourceId
					labels["kind"] = workload.Kind
					labels["cloud_resource_id"] = workload.CloudResourceId
					labels["nb_subject_match"] = "datadog_service_tag"
					common.MetricsSubjectResolution(sc.GetContext(), IntegrationDatadogWebhook, "live", "matched_service_tag", sc.GetSecurityContext().GetTenantId())
					// Re-anchor accountId on the matched workload's cloud account so
					// downstream enrichment targets the correct account.
					if workload.CloudAccountId != "" && workload.CloudAccountId != accountId {
						sc.GetLogger().Info("rebinding webhook accountId to service-matched workload's cloud account",
							"original_account_id", accountId, "matched_account_id", workload.CloudAccountId, "service", svc)
						accountId = workload.CloudAccountId
					}
				}
			}
		}
	}

	// Cloud-resource subject from the metric-query scope. A metric/anomaly monitor's
	// query filter names the exact resource it alerts on — e.g.
	// aws.rds.write_latency{dbinstanceidentifier:my-db},
	// aws.lambda.invocations{functionname:my-fn}, or a GCP quota's project_id in the
	// alert scope. That resource is a specific, deterministic subject. Runs after the
	// service-tag → workload match (a validated k8s workload still wins) but before
	// the raw service-tag fallback below so the named resource beats the generic
	// `service:` category tag (e.g. service:rds), and before the LLM so it needs no
	// LLM call. Sources are the raw webhook (alert_query/alert_scope) plus the
	// API-enriched monitor query when present — the webhook alert_query already
	// carries the scope, so this resolves without an extra Datadog call.
	if subjectName == "" {
		scopeInputs := []string{p.Alert.AlertQuery, p.Alert.AlertScope}
		if len(eventPayload) > 0 {
			if monitor, ok := eventPayload["monitor"].(map[string]any); ok {
				if q, ok := monitor["query"].(string); ok && q != "" {
					scopeInputs = append(scopeInputs, q)
				}
			}
		}
		if resource, kind, dim := parseDatadogCloudSubject(scopeInputs); resource != "" {
			subjectName = resource
			subjectKind = kind
			labels["nb_subject_match"] = "datadog_query_scope"
			labels["nb_cloud_resource_dimension"] = dim
			common.MetricsSubjectResolution(sc.GetContext(), IntegrationDatadogWebhook, "live", "matched_query_scope", sc.GetSecurityContext().GetTenantId())
			sc.GetLogger().Info("resolved datadog subject from query scope",
				"subject", subjectName, "kind", subjectKind, "dimension", dim)
		}
	}

	// Raw service-tag fallback: if the service tag mapped to no workload, still
	// use its value as the subject. The `service` tag names the entity the alert
	// is about — e.g. an AWS Lambda function or other non-k8s Datadog service /
	// log source that has no workload in the inventory — which is a better,
	// deterministic subject than an LLM guess that just echoes this same tag back.
	// Runs before the pod/node fallback so the named service wins over an
	// ephemeral pod, and before the LLM so it never needs an LLM call.
	if subjectName == "" {
		if svc := strings.TrimSpace(labels["service"]); svc != "" {
			subjectName = svc
			labels["nb_subject_match"] = "datadog_service_name"
			common.MetricsSubjectResolution(sc.GetContext(), IntegrationDatadogWebhook, "live", "matched_service_name", sc.GetSecurityContext().GetTenantId())
		}
	}

	// Host-scoped titles ("CPU usage is high for host <node>") name a Kubernetes
	// node directly. Match it against the node inventory before the LLM, which would
	// only echo the hostname back and, being a node, never validate as a workload.
	if subjectName == "" && cleanTitle != "" {
		candidateAccountIds, lookupErr := core.GetLinkedCloudAccountIds(sc, accountId, IntegrationDatadogWebhook)
		if lookupErr != nil {
			sc.GetLogger().Warn("failed to expand linked cloud accounts for title node match, falling back to single account",
				"error", lookupErr, "account_id", accountId)
		}
		if len(candidateAccountIds) == 0 {
			candidateAccountIds = []string{accountId}
		}
		if node, nodeAccountId := core.ResolveNodeNameFromTitle(sc, cleanTitle, candidateAccountIds); node != "" {
			subjectName = node
			subjectKind = "node"
			labels["nb_subject_resolution"] = "title_node_name"
			common.MetricsSubjectResolution(sc.GetContext(), IntegrationDatadogWebhook, "live", "matched_title_node", sc.GetSecurityContext().GetTenantId())
			if nodeAccountId != "" && nodeAccountId != accountId {
				sc.GetLogger().Info("rebinding webhook accountId to title-matched node's cloud account",
					"original_account_id", accountId, "matched_account_id", nodeAccountId, "node", node)
				accountId = nodeAccountId
			}
		}
	}

	resolvedByLLM := false
	if subjectName == "" && tenant.IsFeatureEnabled(sc, sc.GetSecurityContext().GetTenantId(), tenant.FEATURE_WEBHOOK_LLM_RESOLUTION) {
		databaseManager, err := database.GetDatabaseManager(database.Metastore)
		if err != nil {
			sc.GetLogger().Error("failed to get database manager", "error", err)
		} else {
			// A single Datadog integration can be wired to multiple cloud accounts via
			// integrations_cloud_accounts. lookupIntegrationByToken arbitrarily picks the
			// first row, so workload lookups scoped to that one accountId can miss the
			// real workload (or worse, hit a same-named workload in the wrong account).
			// Expand the search to every cloud account this integration covers.
			candidateAccountIds, lookupErr := core.GetLinkedCloudAccountIds(sc, accountId, IntegrationDatadogWebhook)
			if lookupErr != nil {
				sc.GetLogger().Warn("failed to expand linked cloud accounts, falling back to single account",
					"error", lookupErr, "account_id", accountId)
			}
			if len(candidateAccountIds) == 0 {
				candidateAccountIds = []string{accountId}
			}

			// The webhook_subject_name_extractor agent owns the running-services and
			// historical context (fetched + cached server-side), so we send only the
			// alert and receive the matched service name.
			serviceName := core.ResolveSubjectNameViaAgent(sc, accountId, findingId, cleanTitle, p.Body, "", labels)
			sc.GetLogger().Info("LLM returned service name", "service_name", serviceName, "title", cleanTitle)
			resolutionResult := "not_found"
			if serviceName != "" {
				resolutionResult = "matched"
			}
			common.MetricsSubjectResolution(sc.GetContext(), IntegrationDatadogWebhook, "live", resolutionResult, sc.GetSecurityContext().GetTenantId())
			if serviceName != "" {
				// labels["service"] and nb_llm_match are set by ResolveSubjectNameViaAgent.
				// Resolve the extracted service to a workload via the datadog service-tag
				// lookup the deterministic path uses above. The extractor's options
				// include bare workload names (not only tags.datadoghq.com/service
				// values), so fall back to a plain-name match when the tag lookup misses.
				workload, ok := lookupWorkloadByDatadogService(sc, databaseManager, sc.GetSecurityContext().GetTenantId(), candidateAccountIds, serviceName)
				if !ok {
					workload, ok = lookupWorkloadByName(sc, databaseManager, sc.GetSecurityContext().GetTenantId(), candidateAccountIds, serviceName)
				}
				if ok {
					subjectName = workload.Name
					subjectNamespace = workload.Namespace
					subjectKind = strings.ToLower(workload.Kind)
					cloudResourceId = workload.CloudResourceId
					labels["kind"] = workload.Kind
					labels["cloud_resource_id"] = workload.CloudResourceId
					resolvedByLLM = true
					// Re-anchor accountId on the matched workload's cloud account so
					// downstream enrichment (event_incoming_webhooks insert, routing,
					// EventIncomingWebhook.AccountId) targets the correct account.
					if workload.CloudAccountId != "" && workload.CloudAccountId != accountId {
						sc.GetLogger().Info("rebinding webhook accountId to matched workload's cloud account",
							"original_account_id", accountId,
							"matched_account_id", workload.CloudAccountId,
							"service_name", serviceName,
						)
						accountId = workload.CloudAccountId
					}
				}
			}
		}
	} else if subjectName == "" {
		labels["nb_llm_match"] = "disabled"
	}

	// Auto-learn: save confirmed title → service mapping for future LLM prompts.
	// Only LLM-resolved subjects are learned — a deterministic match (service
	// tag, query scope, etc.) already came from structured alert metadata, not
	// from the title's wording, so it isn't a genuine title→service pattern and
	// would misleadingly bias future historicalPatterns() prompts.
	if resolvedByLLM && subjectName != "" && cleanTitle != "" {
		LearnSubjectMapping(sc, sc.GetSecurityContext().GetTenantId(), TenantAttrHistoricalIncidentsKey, cleanTitle, subjectName)
	}

	// When the subject is a bare pod (no owning controller was in the alert scope),
	// resolve the pod's owning workload from k8s state so the event's owner is the
	// deployment — what k8s_workloads / downstream enrichment key on — instead of the
	// ephemeral pod. Also backfills the namespace when the scope didn't carry one
	// (common on "No data" transitions). Only runs for a pod subject with no owner
	// yet, so it's at most one extra query and a no-op for controller/cloud subjects.
	if subjectKind == "pod" && deploymentName == "" && subjectName != "" {
		if dbms, err := database.GetDatabaseManager(database.Metastore); err != nil {
			sc.GetLogger().Error("failed to get database manager for pod-owner lookup", "error", err)
		} else {
			candidateAccountIds, lookupErr := core.GetLinkedCloudAccountIds(sc, accountId, IntegrationDatadogWebhook)
			if lookupErr != nil {
				sc.GetLogger().Warn("failed to expand linked cloud accounts for pod-owner lookup, falling back to single account",
					"error", lookupErr, "account_id", accountId)
			}
			if len(candidateAccountIds) == 0 {
				candidateAccountIds = []string{accountId}
			}
			if ownerName, ownerKind, ns, ok := lookupPodOwner(sc, dbms, sc.GetSecurityContext().GetTenantId(), candidateAccountIds, subjectNamespace, subjectName); ok {
				deploymentName = ownerName
				deploymentKind = ownerKind
				if subjectNamespace == "" && ns != "" {
					subjectNamespace = ns
				}
				labels["nb_pod_owner"] = ownerName
				sc.GetLogger().Info("resolved datadog pod owner from k8s state",
					"pod", subjectName, "owner", ownerName, "kind", ownerKind, "namespace", subjectNamespace)
			}
		}
	}

	// The deployment owns the pod, so prefer it as the subject owner when known.
	subjectOwner := subjectName
	subjectOwnerKind := subjectKind
	if deploymentName != "" {
		subjectOwner = deploymentName
		subjectOwnerKind = deploymentKind
	}

	// Only a recovery ends a monitor alert. Datadog sets last_updated to the
	// notification's own time, equal to date on a firing delivery, and ends_at ==
	// starts_at makes InsertEvent store the alert CLOSED on arrival (point-in-time).
	// A one-shot delivery (no monitor, or event_type "notification") never gets a
	// Recovered that could close it, so it keeps that point-in-time end.
	var endsAt time.Time
	if status == string(event.EventStatusResolved) || monitorID == "" || p.EventType == "notification" {
		endsAt = updatedAt
	}

	event := core.EventIncomingWebhook{
		WebhookId:             p.ID,
		EventType:             p.EventType,
		EventId:               findingId,
		EventUrl:              eventURL,
		EventStatus:           status,
		EventPriority:         priority,
		EventCreatedAt:        createdAt,
		EventEndsAt:           endsAt,
		EventTitle:            cleanTitle,
		EventDescription:      p.Body,
		EventTags:             allTags,
		Investigation:         investigation,
		EventSubjectName:      subjectName,
		EventSubjectNamespace: subjectNamespace,
		EventSubjectKind:      subjectKind,
		CloudResourceId:       cloudResourceId,
		AccountId:             accountId,
		EventSubjectOwner:     subjectOwner,
		EventSubjectOwnerKind: subjectOwnerKind,
		FiringKey:             firingKey,
		LegacyFingerprint:     legacyFingerprint,
	}
	return []core.EventIncomingWebhook{event}, nil
}

// datadogMonitorGroup returns the group a monitor notification is about, read from
// the group parameter of a monitor link in the body ("[[Monitor Status](…/monitors/
// 123?group=host%3Aweb-1&…)]"), in datadogGroupKey form. Empty for a simple monitor,
// whose links carry no group.
func datadogMonitorGroup(body string) string {
	for _, match := range datadogMonitorURLRegex.FindAllString(body, -1) {
		link, err := url.Parse(match)
		if err != nil {
			continue
		}
		if group := datadogGroupKey(link.Query().Get("group")); group != "" {
			return group
		}
	}
	return ""
}

// datadogGroupKey is the canonical form of a Datadog monitor group
// ("key:value,key:value"), so the monitor link's group and $ALERT_SCOPE name one
// group the same way: tags trimmed and sorted, and the simple-monitor group "*"
// read as no group.
func datadogGroupKey(group string) string {
	var tags []string
	for _, tag := range strings.Split(group, ",") {
		if tag = strings.TrimSpace(tag); tag != "" && tag != "*" {
			tags = append(tags, tag)
		}
	}
	sort.Strings(tags)
	return strings.Join(tags, ",")
}

// datadogRuleID picks the event's rule id, which becomes its aggregation key
// and therefore its workflow "event type".
//
// The monitor name is the real key: it is what the webhook's own event rule is
// named after. When the name could not be fetched (typically no Datadog API
// integration on the account) the id falls back to the monitor ID, then to the
// rendered title. fallback reports that case: such a key never matches the
// monitor's event rule, so it must not be registered as an event type, or every
// monitor gains a second, query-less rule named after a bare ID.
func datadogRuleID(alertName, monitorID, cleanTitle string, isIncident bool) (ruleID string, fallback bool) {
	if isIncident {
		return "datadog_incident", false
	}
	if strings.TrimSpace(alertName) != "" {
		return alertName, false
	}
	if monitorID != "" {
		return monitorID, true
	}
	return cleanTitle, true
}

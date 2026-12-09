package tools

import (
	"fmt"
	"net/http"
	"net/url"
	"nudgebee/llm/common"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
	"strings"
	"time"
)

const ToolDatadogIncidentExecute = "datadog_incident_execute"

func init() {
	core.RegisterNBToolFactory(ToolDatadogIncidentExecute, func(accountId string) (core.NBTool, error) {
		return DatadogIncidentExecuteTool{}, nil
	})
}

type DatadogIncidentExecuteTool struct {
	// Only reads: every call is a query, so it is classified as a read.
	core.ReadOnlyTool
}

func (m DatadogIncidentExecuteTool) Name() string { return ToolDatadogIncidentExecute }

func (m DatadogIncidentExecuteTool) GetType() core.NBToolType { return core.NBToolTypeTool }

func (m DatadogIncidentExecuteTool) Description() string {
	return `Executes a Datadog incident search query and returns the incidents that were open during the requested time window (default: last hour). Input is a search query (e.g. "severity:SEV-1", "state:active"). Datadog has no time filter for incidents, so the newest 100 matching incidents are read and filtered to the window; the result says when older ones were not checked.`
}

func (m DatadogIncidentExecuteTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"instance": instanceProperty,
			"command":  {Type: core.ToolSchemaTypeString, Description: "The Datadog incident query to execute (e.g., 'severity:critical')."},
		},
		Required: []string{"command"},
	}
}

func (m DatadogIncidentExecuteTool) cleanupQuery(query string) string {
	finalQuery := strings.TrimSpace(query)
	finalQuery = strings.TrimPrefix(finalQuery, "`")
	finalQuery = strings.TrimSuffix(finalQuery, "`")
	return finalQuery
}

func (m DatadogIncidentExecuteTool) Call(nbRequestContext core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	nbRequestContext.Ctx.GetLogger().Info("datadog: executing incidents tool call", "query", input.Command)
	finalQuery := m.cleanupQuery(input.Command)

	endTime := time.Now().UTC()
	startTime := endTime.Add(-1 * time.Hour)
	defaulted := true
	t1, t2, err := ExtractStartEndtimeFromLabels(nbRequestContext, input.Arguments)
	if err == nil {
		startTime = t1
		endTime = t2
		defaulted = false
	}

	response, err := m.executeDatadogIncidents(nbRequestContext, finalQuery)
	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("datadog: unable to execute incidents api call", "error", err.Error())
		return core.NBToolResponse{Data: err.Error(), Status: core.NBToolResponseStatusError}, err
	}
	response = filterDatadogIncidentsToWindow(response, startTime, endTime)
	if response == nil {
		response = map[string]any{}
	}
	response["queried_window"] = datadogQueriedWindow(startTime, endTime, defaulted, "1h")

	data, err := common.MarshalJson(response)
	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("datadog: unable to serialize incidents json", "error", err.Error())
		return core.NBToolResponse{Data: "", Status: core.NBToolResponseStatusError}, err
	}

	return core.NBToolResponse{Data: string(data), Type: core.NBToolResponseTypeJson, Status: core.NBToolResponseStatusSuccess}, nil
}

func (m DatadogIncidentExecuteTool) ConfigSchema(ctx *security.RequestContext) core.ToolConfigSchema {
	return getDatadogConfigSchema()
}

func (m DatadogIncidentExecuteTool) executeDatadogIncidents(ctx core.NbToolContext, query string) (map[string]any, error) {
	apiKey, appKey, site, err := getDataDogConfigs(ctx)
	if err != nil {
		return nil, err
	}

	// The list endpoint (/api/v2/incidents) ignores any filter and returns the
	// oldest incidents first, so search instead: it applies the query and can
	// sort newest first. Neither endpoint filters by time; the caller narrows
	// the page to the requested window.
	// See: https://docs.datadoghq.com/api/latest/incidents/#search-for-incidents
	requestURL := datadogIncidentSearchURL(site, query)

	req, err := http.NewRequest("GET", requestURL, nil)
	if err != nil {
		return nil, err
	}
	return doDatadogRequest(req, apiKey, appKey)
}

func datadogIncidentSearchURL(site, query string) string {
	if query == "" {
		query = datadogIncidentDefaultQuery
	}
	queryParams := url.Values{}
	queryParams.Set("query", query)
	queryParams.Set("sort", "-created")
	queryParams.Set("page[size]", fmt.Sprintf("%d", datadogIncidentPageSize))
	return fmt.Sprintf("https://%s/api/v2/incidents/search?%s", site, queryParams.Encode())
}

const (
	datadogIncidentPageSize     = 100
	datadogIncidentDefaultQuery = "state:(active OR stable OR resolved)"
)

// filterDatadogIncidentsToWindow keeps the incidents from a search response that
// were open at some point in [start, end]: created before the window ended and
// not resolved before it started. It reports how many were read and how many
// fell in the window. When the page was full and more incidents match, it says
// older ones were not checked: an older incident that was never resolved is
// open in every later window, so a full page is always partial.
// A response in any other shape is returned unchanged.
func filterDatadogIncidentsToWindow(response map[string]any, start, end time.Time) map[string]any {
	data, _ := response["data"].(map[string]any)
	attributes, _ := data["attributes"].(map[string]any)
	incidents, ok := attributes["incidents"].([]any)
	if !ok {
		return response
	}

	kept := make([]any, 0, len(incidents))
	var oldestCreated time.Time
	for _, item := range incidents {
		wrapper, _ := item.(map[string]any)
		incident, ok := wrapper["data"].(map[string]any)
		if !ok {
			continue
		}
		incidentAttrs, _ := incident["attributes"].(map[string]any)
		createdRaw, _ := incidentAttrs["created"].(string)
		created, err := time.Parse(time.RFC3339Nano, createdRaw)
		if err != nil {
			// Without a start time the window can't be checked; keep it rather
			// than hide it.
			kept = append(kept, incident)
			continue
		}
		if oldestCreated.IsZero() || created.Before(oldestCreated) {
			oldestCreated = created
		}
		if created.After(end) {
			continue
		}
		if resolvedRaw, ok := incidentAttrs["resolved"].(string); ok && resolvedRaw != "" {
			if resolved, err := time.Parse(time.RFC3339Nano, resolvedRaw); err == nil && resolved.Before(start) {
				continue
			}
		}
		kept = append(kept, incident)
	}

	result := map[string]any{
		"incidents":       kept,
		"in_window_count": len(kept),
		"fetched_count":   len(incidents),
	}
	total, hasTotal := attributes["total"].(float64)
	if hasTotal {
		result["total_matching_query"] = int(total)
	}
	moreExist := !hasTotal || int(total) > len(incidents)
	if len(incidents) >= datadogIncidentPageSize && moreExist && !oldestCreated.IsZero() {
		result["coverage_note"] = fmt.Sprintf(
			"partial: Datadog cannot filter incidents by time, so only the %d newest incidents matching the query were checked (the oldest was created %s). Incidents created before that may also have been open in this window; narrow the query (for example by severity or service) to reach them.",
			len(incidents), oldestCreated.UTC().Format(time.RFC3339))
	}
	return result
}

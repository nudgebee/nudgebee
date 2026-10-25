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

const ToolDatadogEventsExecute = "datadog_events_execute"

func init() {
	core.RegisterNBToolFactory(ToolDatadogEventsExecute, func(accountId string) (core.NBTool, error) {
		return DatadogEventsExecuteTool{}, nil
	})
}

type DatadogEventsExecuteTool struct {
	// Only reads: every call is a query, so it is classified as a read.
	core.ReadOnlyTool
}

func (m DatadogEventsExecuteTool) Name() string { return ToolDatadogEventsExecute }

func (m DatadogEventsExecuteTool) GetType() core.NBToolType { return core.NBToolTypeTool }

func (m DatadogEventsExecuteTool) Description() string {
	return `Executes a Datadog event query and retrieves the event data. Input is a tag query (e.g. "tags:env:prod,source:kubernetes"); returns events in the requested time window (default: last 2 hours); the window used is echoed as ` + "`queried_window`" + `.`
}

func (m DatadogEventsExecuteTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"instance": instanceProperty,
			"command":  {Type: core.ToolSchemaTypeString, Description: "The Datadog event query to execute (e.g., 'tags:env:prod,source:kubernetes')."},
		},
		Required: []string{"command"},
	}
}

func (m DatadogEventsExecuteTool) cleanupQuery(query string) string {
	finalQuery := strings.TrimSpace(query)
	finalQuery = strings.TrimPrefix(finalQuery, "`")
	finalQuery = strings.TrimSuffix(finalQuery, "`")
	return finalQuery
}

func (m DatadogEventsExecuteTool) Call(nbRequestContext core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	nbRequestContext.Ctx.GetLogger().Info("datadog: executing events tool call", "query", input.Command)
	finalQuery := m.cleanupQuery(input.Command)

	endTime := time.Now().UTC()
	startTime := endTime.Add(-2 * time.Hour)
	defaulted := true
	t1, t2, err := ExtractStartEndtimeFromLabels(nbRequestContext, input.Arguments)
	if err == nil {
		startTime = t1
		endTime = t2
		defaulted = false
	}

	response, err := m.executeDatadogEvents(nbRequestContext, finalQuery, startTime, endTime)
	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("datadog: unable to execute events api call", "error", err.Error())
		return core.NBToolResponse{Data: err.Error(), Status: core.NBToolResponseStatusError}, err
	}
	if response == nil {
		response = map[string]any{}
	}
	response["queried_window"] = datadogQueriedWindow(startTime, endTime, defaulted, "2h")

	data, err := common.MarshalJson(response)
	if err != nil {
		nbRequestContext.Ctx.GetLogger().Error("datadog: unable to serialize events json", "error", err.Error())
		return core.NBToolResponse{Data: "", Status: core.NBToolResponseStatusError}, err
	}

	return core.NBToolResponse{Data: string(data), Type: core.NBToolResponseTypeJson, Status: core.NBToolResponseStatusSuccess}, nil
}

func (m DatadogEventsExecuteTool) ConfigSchema(ctx *security.RequestContext) core.ToolConfigSchema {
	return getDatadogConfigSchema()
}

func (m DatadogEventsExecuteTool) executeDatadogEvents(ctx core.NbToolContext, query string, start, end time.Time) (map[string]any, error) {
	apiKey, appKey, site, err := getDataDogConfigs(ctx)

	if err != nil {
		return nil, err
	}

	requestURL := datadogEventsURL(site, query, start, end)

	req, err := http.NewRequest("GET", requestURL, nil)
	if err != nil {
		return nil, err
	}

	return doDatadogRequest(req, apiKey, appKey)
}

// datadogEventsURL builds the v1 events request for the given window. The query
// is a tag string, e.g. `tags:env:prod,source:nagios`.
func datadogEventsURL(site, query string, start, end time.Time) string {
	return fmt.Sprintf("https://%s/api/v1/events?start=%d&end=%d&query=%s",
		site, start.Unix(), end.Unix(), url.QueryEscape(query))
}

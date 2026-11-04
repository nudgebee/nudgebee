package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
	"reflect"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

func init() {
	core.RegisterNBToolFactory(ToolWorkflowList, func(accountId string) (core.NBTool, error) {
		return WorkflowListTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowGet, func(accountId string) (core.NBTool, error) {
		return WorkflowGetTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowTrigger, func(accountId string) (core.NBTool, error) {
		return WorkflowTriggerTool{accountId: accountId}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowCreate, func(accountId string) (core.NBTool, error) {
		return WorkflowCreateTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowValidate, func(accountId string) (core.NBTool, error) {
		return WorkflowValidateTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowTaskList, func(accountId string) (core.NBTool, error) {
		return TaskListTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowExamples, func(accountId string) (core.NBTool, error) {
		return WorkflowExamplesTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowTaskSchema, func(accountId string) (core.NBTool, error) {
		return TaskSchemaLookupTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowUpdate, func(accountId string) (core.NBTool, error) {
		return WorkflowUpdateTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowExecutions, func(accountId string) (core.NBTool, error) {
		return WorkflowExecutionsTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowExecutionGet, func(accountId string) (core.NBTool, error) {
		return WorkflowExecutionGetTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowExecutionRetrigger, func(accountId string) (core.NBTool, error) {
		return WorkflowExecutionRetriggerTool{accountId: accountId}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowState, func(accountId string) (core.NBTool, error) {
		return WorkflowStateTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowConfigList, func(accountId string) (core.NBTool, error) {
		return WorkflowConfigListTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowConfigGet, func(accountId string) (core.NBTool, error) {
		return WorkflowConfigGetTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowConfigSave, func(accountId string) (core.NBTool, error) {
		return WorkflowConfigSaveTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowDryRun, func(accountId string) (core.NBTool, error) {
		return WorkflowDryRunTool{accountId: accountId}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowListVersions, func(accountId string) (core.NBTool, error) {
		return WorkflowListVersionsTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowGetVersion, func(accountId string) (core.NBTool, error) {
		return WorkflowGetVersionTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowPublish, func(accountId string) (core.NBTool, error) {
		return WorkflowPublishTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowMakeVersionLive, func(accountId string) (core.NBTool, error) {
		return WorkflowMakeVersionLiveTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowRestoreVersion, func(accountId string) (core.NBTool, error) {
		return WorkflowRestoreVersionTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowUpdateVersionMeta, func(accountId string) (core.NBTool, error) {
		return WorkflowUpdateVersionMetaTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowDeleteVersion, func(accountId string) (core.NBTool, error) {
		return WorkflowDeleteVersionTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowPause, func(accountId string) (core.NBTool, error) {
		return WorkflowPauseTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowResume, func(accountId string) (core.NBTool, error) {
		return WorkflowResumeTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowDelete, func(accountId string) (core.NBTool, error) {
		return WorkflowDeleteTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowExecutionCancel, func(accountId string) (core.NBTool, error) {
		return WorkflowExecutionCancelTool{accountId: accountId}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowTaskExecute, func(accountId string) (core.NBTool, error) {
		return WorkflowTaskExecuteTool{}, nil
	})
	core.RegisterNBToolFactory(ToolWorkflowConfigDelete, func(accountId string) (core.NBTool, error) {
		return WorkflowConfigDeleteTool{}, nil
	})
}

const (
	ToolWorkflowList               = "workflow_list"
	ToolWorkflowGet                = "workflow_get"
	ToolWorkflowTrigger            = "workflow_trigger"
	ToolWorkflowCreate             = "workflow_create"
	ToolWorkflowValidate           = "workflow_validate"
	ToolWorkflowTaskList           = "workflow_task_list"
	ToolWorkflowExamples           = "workflow_examples"
	ToolWorkflowTaskSchema         = "workflow_task_schema"
	ToolWorkflowUpdate             = "workflow_update"
	ToolWorkflowExecutions         = "workflow_executions"
	ToolWorkflowExecutionGet       = "workflow_execution_get"
	ToolWorkflowExecutionRetrigger = "workflow_execution_retrigger"
	ToolWorkflowState              = "workflow_state"
	ToolWorkflowConfigList         = "workflow_config_list"
	ToolWorkflowConfigGet          = "workflow_config_get"
	ToolWorkflowConfigSave         = "workflow_config_save"
	ToolWorkflowDryRun             = "workflow_dry_run"
	// Phase 2 — versioning & publish
	ToolWorkflowListVersions      = "workflow_list_versions"
	ToolWorkflowGetVersion        = "workflow_get_version"
	ToolWorkflowPublish           = "workflow_publish"
	ToolWorkflowMakeVersionLive   = "workflow_make_version_live"
	ToolWorkflowRestoreVersion    = "workflow_restore_version"
	ToolWorkflowUpdateVersionMeta = "workflow_update_version_metadata"
	ToolWorkflowDeleteVersion     = "workflow_delete_version"
	// Phase 3 — lifecycle
	ToolWorkflowPause  = "workflow_pause"
	ToolWorkflowResume = "workflow_resume"
	ToolWorkflowDelete = "workflow_delete"
	// Phase 4 — execution control & advanced
	ToolWorkflowExecutionCancel = "workflow_execution_cancel"
	ToolWorkflowTaskExecute     = "workflow_task_execute"
	ToolWorkflowConfigDelete    = "workflow_config_delete"
)

// dryRunTimeout bounds the synchronous dry-run call. The shared HTTP client has no
// timeout, and the runbook dry-run handler can block up to its own 30m ceiling, which
// would hang the agent turn. Most automations dry-run in seconds; a workflow that
// exceeds this is reported as "still running" rather than blocking indefinitely.
const dryRunTimeout = 3 * time.Minute

// AIWorkflowDryRunFeature is the tenant flag that lets the AI assistant dry-run an
// automation (#42752). runbook-server enforces it; llm-server only uses it to
// stop offering the dry-run tools where they would be refused.
const AIWorkflowDryRunFeature = "AI_WORKFLOW_DRY_RUN"

// AIDryRunEnabled reports whether the request's tenant lets the AI assistant dry-run.
// Fails closed. A var so tests can stub it.
var AIDryRunEnabled = func(ctx *security.RequestContext) bool {
	tenantId := ctx.GetSecurityContext().GetTenantId()
	if tenantId == "" {
		return false
	}
	on, err := common.IsFeatureEnabled(AIWorkflowDryRunFeature, tenantId)
	if err != nil {
		ctx.GetLogger().Warn("workflow: unable to read the AI dry-run feature flag, treating as off",
			"feature", AIWorkflowDryRunFeature, "tenant_id", tenantId, "error", err)
		return false
	}
	return on
}

func getRunbookServerURL(path string) string {
	url := strings.TrimSpace(config.Config.WorkflowServerEndpoint)
	if url != "" && !strings.HasPrefix(url, "http://") && !strings.HasPrefix(url, "https://") {
		slog.Warn("workflow: endpoint missing scheme, defaulting to http", "endpoint", url)
		url = "http://" + url
	}
	if !strings.HasSuffix(url, "/") {
		url += "/"
	}
	// remove leading slash from path if present to avoid double slash
	path = strings.TrimPrefix(path, "/")
	return url + path
}

func DoRunbookRequest(method, path string, body any, accountId, tenantId, userId string) ([]byte, error) {
	return DoRunbookRequestWithContext(context.Background(), method, path, body, accountId, tenantId, userId)
}

// DoRunbookRequestWithContext is DoRunbookRequest with a caller-supplied context, so
// callers can bound a request that the shared (timeout-less) HTTP client would
// otherwise let block indefinitely — notably the synchronous dry-run endpoint.
func DoRunbookRequestWithContext(reqCtx context.Context, method, path string, body any, accountId, tenantId, userId string) ([]byte, error) {
	return doRunbookRequestWithHeaders(reqCtx, method, path, body, accountId, tenantId, userId, nil)
}

// runbookStatusError is a response from runbook-server with an error status.
// Its text is what DoRunbookRequest has always returned; the fields let a
// caller act on the status and body.
type runbookStatusError struct {
	status int
	body   string
}

func (e *runbookStatusError) Error() string {
	return fmt.Sprintf("runbook server returned error (status %d): %s", e.status, e.body)
}

// doRunbookRequestWithHeaders is DoRunbookRequestWithContext with extra
// request headers, set after the standard ones.
func doRunbookRequestWithHeaders(reqCtx context.Context, method, path string, body any, accountId, tenantId, userId string, headers map[string]string) ([]byte, error) {
	url := getRunbookServerURL(path)

	var reqBody io.Reader
	if body != nil {
		jsonBytes, err := common.MarshalJson(body)
		if err != nil {
			return nil, fmt.Errorf("failed to marshal request body: %w", err)
		}
		reqBody = bytes.NewBuffer(jsonBytes)
	}

	req, err := http.NewRequestWithContext(reqCtx, method, url, reqBody)
	if err != nil {
		return nil, fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	// Assuming authentication via token or account ID headers is handled similarly to other services
	req.Header.Set("X-Account-ID", accountId)
	req.Header.Set("X-Tenant-ID", tenantId)
	if config.Config.WorkflowServerToken != "" {
		req.Header.Set("X-ACTION-TOKEN", config.Config.WorkflowServerToken)
	}
	if userId != "" && userId != uuid.Nil.String() {
		req.Header.Set("X-User-ID", userId)
	}
	// Declare AI origin on every call. llm-server IS the AI assistant, so this is
	// simply true, and setting it centrally means no future tool can forget it.
	//
	// The header only ever costs the caller privileges: runbook-server uses it to
	// apply the extra AI-invocation restrictions (opted-in + ACTIVE + manual
	// trigger + feature flag) to workflow execution. Reads and non-execution
	// endpoints ignore it.
	req.Header.Set(headerTriggerSource, triggerSourceAI)
	for k, v := range headers {
		req.Header.Set(k, v)
	}

	client := common.HttpClient()
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to send request: %w", err)
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	respBytes, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response body: %w", err)
	}

	if resp.StatusCode >= 400 {
		return nil, &runbookStatusError{status: resp.StatusCode, body: string(respBytes)}
	}

	return respBytes, nil
}

// --- Workflow List Tool ---

type WorkflowListTool struct{ core.ReadOnlyTool }

func (t WorkflowListTool) Name() string             { return ToolWorkflowList }
func (t WorkflowListTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowListTool) Description() string {
	return "Lists existing automations with optional filtering — for managing and " +
		"inspecting them (what exists, its status, when it last ran). This conversation's account's " +
		"automations come under this_account, those of other accounts the user can access under " +
		"other_accounts, grouped by account with its account_id and account_name. To find an " +
		"automation that fits a problem someone described, use workflow_search: it " +
		"matches against what each automation is for and reads published data, which " +
		"this listing does not. " + automationURLToolHint
}

// automationURLToolHint tells the model to use the returned url, not invent one.
// Lives in tool descriptions so it survives scratchpad compression.
const automationURLToolHint = "Each automation comes back with a `url` — the only correct link to it. " +
	"Use it exactly as given; never build an automation URL from an id."

func (t WorkflowListTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"limit": {Type: core.ToolSchemaTypeString, Description: "Number of automations to return (default 20)"},
			"name":  {Type: core.ToolSchemaTypeString, Description: "Filter by automation name (partial match)"},
		},
	}
}
func (t WorkflowListTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	queryParams := []string{}
	if val, ok := input.Arguments["limit"]; ok {
		queryParams = append(queryParams, fmt.Sprintf("limit=%v", val))
	}
	if val, ok := input.Arguments["name"]; ok {
		queryParams = append(queryParams, fmt.Sprintf("name=%v", val))
	}

	path := "workflows"
	if len(queryParams) > 0 {
		path += "?" + strings.Join(queryParams, "&")
	}

	resp, err := DoRunbookRequest("GET", path, nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	groups, otherTotal, problem := otherWorkflowAccounts(ctx, path, projectWorkflowListResponse)
	own := projectWorkflowListResponse(resp, ctx.AccountId)
	return core.NBToolResponse{Data: string(withWorkflowAccounts(own, ctx.AccountId, groups, otherTotal, problem)), Type: core.NBToolResponseTypeJson}, nil
}

// projectWorkflowListResponse trims the runbook-server `GET /workflows` payload
// to the fields the LLM actually needs to pick a workflow. The full definition
// (tasks, scripts, layouts), tenant/account IDs, and created/updated_by user
// blobs are dropped — callers fetch them on demand via workflow_get.
// Each item gets the canonical `url` so the model links it instead of inventing
// one (#37882); it is omitted when accountId is empty.
// If the response is not the expected shape, the original bytes are returned
// so the LLM still sees something usable.
func projectWorkflowListResponse(raw []byte, accountId string) []byte {
	var parsed struct {
		Workflows []map[string]any `json:"workflows"`
		NextPage  any              `json:"next_page_token,omitempty"`
		Total     any              `json:"total_count,omitempty"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil || parsed.Workflows == nil {
		return raw
	}

	const maxStatusMsg = 200
	slim := make([]map[string]any, 0, len(parsed.Workflows))
	for _, wf := range parsed.Workflows {
		item := map[string]any{}
		// ai_invocable tells the model which automations it may actually run, so
		// it can say "that one isn't enabled for me" instead of attempting a call
		// the server will refuse. description is the human-facing summary.
		for _, k := range []string{"id", "name", "description", "status", "ai_invocable", "last_execution_status", "last_execution_time"} {
			if v, ok := wf[k]; ok && v != nil {
				item[k] = v
			}
		}
		if id, ok := item["id"].(string); ok {
			if u := core.BuildAutomationURL(accountId, id, nil, ""); u != "" {
				item["url"] = u
			}
		}
		if msg, ok := wf["last_execution_status_message"].(string); ok && msg != "" {
			item["last_execution_status_message"] = truncateRunes(msg, maxStatusMsg)
		}
		if def, ok := wf["definition"].(map[string]any); ok {
			// llm_description is deliberately NOT projected here, even though it is
			// the field that says when to use an automation. This endpoint returns
			// the DRAFT definition, so what it carries is AI text nobody published —
			// and offering it made the model treat the listing as good enough for
			// "which automation fits this symptom", skipping workflow_search in half
			// of observed runs and once triggering an automation chosen from unpublished
			// text. workflow_search reads the live version and is the only place that
			// question is answered. Everything else projected here (ai_invocable,
			// status) is a workflow-level column, so the listing stays accurate.
			if triggers, ok := def["triggers"].([]any); ok && len(triggers) > 0 {
				types := make([]string, 0, len(triggers))
				for _, tr := range triggers {
					if m, ok := tr.(map[string]any); ok {
						if typ, ok := m["type"].(string); ok && typ != "" {
							types = append(types, typ)
						}
					}
				}
				if len(types) > 0 {
					item["trigger_types"] = types
				}
			}
		}
		slim = append(slim, item)
	}

	out := map[string]any{"workflows": slim}
	if parsed.NextPage != nil {
		out["next_page_token"] = parsed.NextPage
	}
	if parsed.Total != nil {
		out["total_count"] = parsed.Total
	}
	b, err := marshalNoHTMLEscape(out, "")
	if err != nil {
		return raw
	}
	return b
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i] + "..."
		}
		count++
	}
	return s
}

// --- Workflow Get Tool ---

type WorkflowGetTool struct{ core.ReadOnlyTool }

func (t WorkflowGetTool) Name() string             { return ToolWorkflowGet }
func (t WorkflowGetTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowGetTool) Description() string {
	return "Gets the definition and details of a specific automation. Args: id (string, required), " +
		"account_id (string, optional: for an automation listed under other_accounts). " + automationURLToolHint
}
func (t WorkflowGetTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":               {Type: core.ToolSchemaTypeString, Description: "The ID of the automation to retrieve"},
			workflowAccountArg: workflowAccountSchemaProperty(),
		},
		Required: []string{"id"},
	}
}
func (t WorkflowGetTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, ok := input.Arguments["id"].(string)
	if !ok || id == "" {
		return core.NBToolResponse{}, errors.New("id is required")
	}
	accountId, err := workflowCallAccount(ctx, input)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	resp, err := t.get(ctx, input, accountId, id)
	return ranOnWorkflowAccount(resp, ctx, accountId), err
}

func (t WorkflowGetTool) get(ctx core.NbToolContext, input core.NBToolCallRequest, accountId, id string) (core.NBToolResponse, error) {
	resp, err := DoRunbookRequest("GET", fmt.Sprintf("workflows/%s", id), nil, accountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, withOtherAccountHint(err, input, ctx.AccountId)
	}

	link := core.BuildAutomationURL(accountId, id, nil, "")
	var references []core.NBToolResponseReference
	if link != "" {
		references = []core.NBToolResponseReference{{Text: "Open automation", Url: link, Type: "link"}}
	}

	// Steps whose integration points at nothing. Without this an answer to "why doesn't it run"
	// works from status and configs alone, and tells the person to create a config when what is
	// missing is the integration itself (#42204).
	problems := workflowIntegrationProblems(ctx.Ctx, accountId, resp)

	// For large workflows (>8KB), return a compact summary to fit within the ReAct scratchpad budget
	const compactThreshold = 8192
	if len(resp) > compactThreshold {
		compact := compactWorkflowResponse(resp, link)
		if compact != "" {
			return core.NBToolResponse{Data: string(withIntegrationProblems([]byte(compact), problems)), Type: core.NBToolResponseTypeJson, References: references}, nil
		}
	}

	return core.NBToolResponse{Data: string(withIntegrationProblems(withAutomationURL(resp, link), problems)), Type: core.NBToolResponseTypeJson, References: references}, nil
}

// workflowIntegrationProblems describes the automation's steps whose integration points at
// nothing; nil when there are none or the check cannot run.
func workflowIntegrationProblems(ctx *security.RequestContext, accountId string, raw []byte) []string {
	var workflow map[string]interface{}
	if json.Unmarshal(raw, &workflow) != nil {
		return nil
	}
	gaps := WorkflowIntegrationGaps(ctx, accountId, workflow)
	if len(gaps) == 0 {
		return nil
	}
	return IntegrationGapLines(ctx, accountId, gaps)
}

// withIntegrationProblems sets a top-level `integration_problems` list on a single-automation
// JSON object. raw is returned unchanged when there are none or raw is not a JSON object.
func withIntegrationProblems(raw []byte, problems []string) []byte {
	if len(problems) == 0 {
		return raw
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw
	}
	encoded, err := marshalNoHTMLEscape(problems, "")
	if err != nil {
		return raw
	}
	obj["integration_problems"] = encoded
	b, err := marshalNoHTMLEscape(obj, "")
	if err != nil {
		return raw
	}
	return b
}

// withAutomationURL sets a top-level `url` on a single-automation JSON object.
// raw is returned unchanged when link is empty or raw is not a JSON object.
func withAutomationURL(raw []byte, link string) []byte {
	if link == "" {
		return raw
	}
	// RawMessage + no HTML escaping keeps scripts in the definition byte-faithful.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		return raw
	}
	encodedLink, err := marshalNoHTMLEscape(link, "")
	if err != nil {
		return raw
	}
	obj["url"] = encodedLink
	b, err := marshalNoHTMLEscape(obj, "")
	if err != nil {
		return raw
	}
	return b
}

// marshalNoHTMLEscape is json.Marshal without escaping &, <, > (url query strings
// and scripts must reach the model verbatim, not as \u0026). indent "" = compact.
func marshalNoHTMLEscape(v any, indent string) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if indent != "" {
		enc.SetIndent("", indent)
	}
	if err := enc.Encode(v); err != nil {
		return nil, fmt.Errorf("marshal json: %w", err)
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// compactWorkflowResponse returns a structured summary of a large workflow,
// preserving task IDs, types, dependencies, and conditions while omitting large param values.
func compactWorkflowResponse(resp []byte, link string) string {
	var workflow map[string]interface{}
	if err := json.Unmarshal(resp, &workflow); err != nil {
		return ""
	}

	summary := map[string]interface{}{
		"id":     workflow["id"],
		"name":   workflow["name"],
		"status": workflow["status"],
	}
	if link != "" {
		summary["url"] = link
	}

	definition, ok := workflow["definition"].(map[string]interface{})
	if !ok {
		return ""
	}

	compactDef := map[string]interface{}{
		"version":  definition["version"],
		"triggers": definition["triggers"],
	}

	if inputs, ok := definition["inputs"]; ok {
		compactDef["inputs"] = inputs
	}

	tasks, ok := definition["tasks"].([]interface{})
	if !ok {
		return ""
	}

	compactTasks := make([]map[string]interface{}, 0, len(tasks))
	for _, t := range tasks {
		task, ok := t.(map[string]interface{})
		if !ok {
			continue
		}

		ct := map[string]interface{}{
			"id":   task["id"],
			"type": task["type"],
		}
		if deps, ok := task["depends_on"]; ok {
			ct["depends_on"] = deps
		}
		if cond, ok := task["if"]; ok {
			ct["if"] = cond
		}

		// Include param keys but truncate large values
		if params, ok := task["params"].(map[string]interface{}); ok {
			compactParams := make(map[string]interface{}, len(params))
			for k, v := range params {
				if strVal, ok := v.(string); ok && len(strVal) > 200 {
					compactParams[k] = common.TruncateHead(strVal, 200) + "...(truncated)"
				} else {
					compactParams[k] = v
				}
			}
			ct["params"] = compactParams
		}

		compactTasks = append(compactTasks, ct)
	}

	compactDef["tasks"] = compactTasks
	summary["definition"] = compactDef

	result, err := marshalNoHTMLEscape(summary, "  ")
	if err != nil {
		return ""
	}
	return string(result)
}

// --- Workflow Trigger Tool ---

type WorkflowTriggerTool struct {
	// accountId is only for telling another account apart (RequestedAccountID);
	// Call runs against the account in its context.
	accountId string
}

func (t WorkflowTriggerTool) Name() string { return ToolWorkflowTrigger }

// ConfirmationQuestionFor names the automation behind the id on the approval
// card. The cached AI-invocable list misses exactly the automations the
// assistant reaches through workflow_trigger rather than their own tool (one
// just made or enabled, #39838), so a miss reads the automation as the asking
// user; only when that fails too is the id shown, in the same plain words.
func (t WorkflowTriggerTool) ConfirmationQuestionFor(accountId, userId, toolInput string) string {
	args := confirmationArgs(toolInput)
	id, _ := args["id"].(string)
	if id = strings.TrimSpace(id); id == "" {
		return ""
	}
	inputs, _ := args["inputs"].(map[string]any)
	if other := requestedWorkflowAccount(args, accountId); other != "" {
		accountId = other
	}
	if automation, ok := automationForConfirmation(accountId, id); ok {
		return automationRunQuestion(automation.name, id, automation.description, inputs, "")
	}
	name, description := automationDetails(accountId, userId, id)
	return automationRunQuestion(name, id, description, inputs, "")
}

// InferToolRequestType classifies triggering a live run as create so the executor
// gates it behind user confirmation + RBAC (it has real effects).
func (t WorkflowTriggerTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeCreate, nil
}

func (t WorkflowTriggerTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowTriggerTool) Description() string {
	return "Runs an automation and waits for it to finish, returning its final status and result. " +
		"If it is still running after a few minutes, or is paused waiting for someone's approval, " +
		"returns the current status with a note — check back later with workflow_execution_get. " +
		"Only automations the account has opted in to AI invocation can be run this way. " +
		"Args: id (string, required), inputs (object, optional), account_id (string, optional: the account " +
		"of an automation listed under other_accounts; it then runs there)."
}
func (t WorkflowTriggerTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":               {Type: core.ToolSchemaTypeString, Description: "The ID of the automation to trigger"},
			"inputs":           {Type: core.ToolSchemaTypeObject, Description: "Input parameters for the automation execution"},
			workflowAccountArg: workflowAccountSchemaProperty(),
		},
		Required: []string{"id"},
	}
}

// RequestedAccountID is the other account a run names, so its approval, its
// write-access check and its card are that account's.
func (t WorkflowTriggerTool) RequestedAccountID(toolInput string) string {
	return requestedWorkflowAccount(confirmationArgs(toolInput), t.accountId)
}

func (t WorkflowTriggerTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, ok := input.Arguments["id"].(string)
	if !ok || id == "" {
		return core.NBToolResponse{}, errors.New("id is required")
	}
	accountId, err := workflowCallAccount(ctx, input)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	// The run, its name and the wait are all the automation's account's.
	onAccount := ctx
	onAccount.AccountId = accountId
	resp, err := t.trigger(onAccount, input, id)
	return ranOnWorkflowAccount(resp, ctx, accountId), err
}

func (t WorkflowTriggerTool) trigger(ctx core.NbToolContext, input core.NBToolCallRequest, id string) (core.NBToolResponse, error) {
	inputs := input.Arguments["inputs"]
	if inputs == nil {
		inputs = map[string]any{}
	}

	tenantId := ctx.Ctx.GetSecurityContext().GetTenantId()
	userId := ctx.Ctx.GetSecurityContext().GetUserId()

	// Refuse rather than run as nobody. DoRunbookRequest omits X-User-ID when it
	// is empty or nil, and runbook-server reads a missing user as a system call
	// and grants tenant-account-admin — so an anonymous run would execute with
	// more authority than the person who asked for it, skipping their own
	// canRunWorkflows check. Reads are unaffected; only execution demands an
	// identity to attribute and authorize against.
	if userId == "" || userId == uuid.Nil.String() {
		ctx.Ctx.GetLogger().Warn("workflow: refused AI run with no identified user",
			"outcome", "refused_no_user", "workflow_id", id, "account_id", ctx.AccountId)
		return core.NBToolResponse{}, errors.New("cannot run an automation without an identified user")
	}

	resp, err := DoRunbookRequest("POST", fmt.Sprintf("workflows/%s/trigger", id), inputs, ctx.AccountId, tenantId, userId)
	if err != nil {
		if refused, ok := runNotStartedResponse(refusedAutomationName(ctx, ToolWorkflowTrigger, id), err); ok {
			return refused, nil
		}
		return core.NBToolResponse{}, err
	}

	// The trigger response only carries ids; wait for the run so the user is told
	// what actually happened instead of an execution id they cannot interpret.
	var triggered struct {
		WorkflowID  string `json:"workflow_id"`
		ExecutionID string `json:"execution_id"`
	}
	if err := common.UnmarshalJson(resp, &triggered); err != nil || triggered.ExecutionID == "" {
		// Started, but the response was not in the expected shape — hand back the
		// raw body rather than inventing an outcome.
		return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
	}
	if triggered.WorkflowID == "" {
		triggered.WorkflowID = id
	}

	outcome := waitForExecution(ctx.GoContext(), triggered.WorkflowID, triggered.ExecutionID, ctx.AccountId, tenantId, userId)

	// One structured line per AI-initiated run. These fields are the feature's
	// blast-radius signal during rollout — how often the AI runs automations, and
	// how those runs end — queried from Loki. llm-server has no application
	// metrics registry, so logs are the observability surface here.
	ctx.Ctx.GetLogger().Info("workflow: AI-initiated run finished watching",
		"outcome", "completed_watch",
		"workflow_id", triggered.WorkflowID,
		"execution_id", triggered.ExecutionID,
		"account_id", ctx.AccountId,
		"execution_status", outcome.Status,
		"terminal", outcome.Note == "",
		"note", outcome.Note)

	return core.NBToolResponse{Data: marshalOutcome(outcome), Type: core.NBToolResponseTypeJson}, nil
}

// --- Workflow Create Tool ---

type WorkflowCreateTool struct{}

func (t WorkflowCreateTool) Name() string             { return ToolWorkflowCreate }
func (t WorkflowCreateTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowCreateTool) Description() string {
	return "Creates a new automation. Requires the automation definition object under 'definition' (tasks, triggers, version, …). Use workflow_examples for the shape and workflow_validate to check it before creating."
}
func (t WorkflowCreateTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"definition": {Type: core.ToolSchemaTypeObject, Description: "The automation definition (JSON/YAML structure)"},
		},
		Required: []string{"definition"},
	}
}

// Creating an automation changes the account, so a person approves it, and
// the approval covers only this exact definition.
func (t WorkflowCreateTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeCreate, nil
}

func (t WorkflowCreateTool) ConfirmationKey(toolInput string) string {
	return perActionConfirmationKey(t.Name(), toolInput)
}

func (t WorkflowCreateTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	// The input args might contain the whole definition mixed in or nested.
	// Expecting the agent to pass the workflow object directly or under a key.
	// Based on schema, it should be under "definition".

	definition, ok := input.Arguments["definition"]
	if !ok {
		// Fallback: try to use the whole args if it looks like a workflow
		definition = input.Arguments
	}

	// Ensure definition is an object (LLM may pass it as a JSON string)
	definition, err := EnsureDefinitionObject(definition)
	if err != nil {
		return core.NBToolResponse{}, fmt.Errorf("invalid definition: %w", err)
	}

	resp, err := DoRunbookRequest("POST", "workflows", definition, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// --- Workflow Validate Tool ---

type WorkflowValidateTool struct{ core.ReadOnlyTool }

func (t WorkflowValidateTool) Name() string             { return ToolWorkflowValidate }
func (t WorkflowValidateTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowValidateTool) Description() string {
	return "Validates an automation definition without creating it."
}
func (t WorkflowValidateTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"definition": {Type: core.ToolSchemaTypeObject, Description: "The automation definition to validate"},
		},
		Required: []string{"definition"},
	}
}
func (t WorkflowValidateTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	definition, ok := input.Arguments["definition"]
	if !ok {
		definition = input.Arguments
	}

	resp, err := DoRunbookRequest("POST", "workflows/validate", definition, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// --- Task List Tool ---

type TaskListTool struct{ core.ReadOnlyTool }

func (t TaskListTool) Name() string             { return ToolWorkflowTaskList }
func (t TaskListTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t TaskListTool) Description() string {
	return "Lists available tasks and their input/output schemas."
}
func (t TaskListTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type:       core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{},
	}
}
func (t TaskListTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	resp, err := DoRunbookRequest("GET", "tasks", nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// --- Workflow Examples Tool ---

type WorkflowExamplesTool struct{ core.ReadOnlyTool }

func (t WorkflowExamplesTool) Name() string             { return ToolWorkflowExamples }
func (t WorkflowExamplesTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowExamplesTool) Description() string {
	return "Returns real production automation examples filtered by task types. Shows correct Jinja2 syntax, conditionals, state management patterns."
}
func (t WorkflowExamplesTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"task_types": {
				Type:        core.ToolSchemaTypeArray,
				Items:       map[string]any{"type": "string"},
				Description: "Task types to filter examples by (e.g., ['k8s.cli', 'notifications.im'])",
			},
		},
		Required: []string{},
	}
}
func (t WorkflowExamplesTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	// Production workflow examples with correct Jinja2 syntax
	examples := map[string]string{
		"simple": `{
  "name": "cluster-health-check",
  "definition": {
    "version": "v1",
    "triggers": [{"type": "manual"}],
    "tasks": [
      {
        "id": "review-health",
        "type": "llm.investigate",
        "params": {
          "message": "Investigate cluster health in nudgebee namespace"
        }
      },
      {
        "id": "send-notification",
        "depends_on": ["review-health"],
        "type": "notifications.im",
        "params": {
          "message": "{{ Tasks['review-health'].output.data }}",
          "channel": "{{ Configs.slack_testnotification_channel }}",
          "provider": "slack"
        }
      }
    ]
  }
}`,
		"conditional": `{
  "name": "logs-monitoring",
  "definition": {
    "version": "v1",
    "inputs": [
      {"id": "namespace", "type": "string", "default": "nudgebee", "description": "monitoring namespace"}
    ],
    "triggers": [
      {"type": "schedule", "params": {"cron": "0 * * * *", "overlap_policy": "Skip"}}
    ],
    "tasks": [
      {
        "id": "list-logs",
        "type": "observability.log_groups",
        "params": {
          "start_time": "{{ now() | time_add('-1h') }}",
          "end_time": "{{ now() }}",
          "namespace": "{{ Inputs.namespace }}"
        }
      },
      {
        "id": "notify-errors",
        "depends_on": ["list-logs"],
        "if": "{{ Tasks['list-logs'].output.groups | length > 0 }}",
        "type": "notifications.im",
        "params": {
          "provider": "slack",
          "channel": "{{ Configs.slack_channel }}",
          "message": "Found {{ Tasks['list-logs'].output.groups | length }} error logs"
        }
      }
    ]
  }
}`,
		"state_management": `{
  "name": "threaded-notifications",
  "definition": {
    "version": "v1",
    "triggers": [{"type": "manual"}],
    "tasks": [
      {
        "id": "create-thread",
        "type": "notifications.im",
        "if": "{{ State['log_thread_' ~ (now() | date_format('2006-01-02'))] == null }}",
        "params": {
          "provider": "slack",
          "channel": "{{ Configs.slack_channel }}",
          "message": "Log Monitoring for {{ now() | date_format('2006-01-02') }}"
        },
        "set_state": {
          "log_thread_{{ now() | date_format('2006-01-02') }}": "{{ Self.output.message_id }}"
        }
      },
      {
        "id": "send-update",
        "depends_on": ["create-thread"],
        "if": "{{ Tasks['create-thread'].status == 'COMPLETED' or Tasks['create-thread'].status == 'SKIPPED' }}",
        "type": "notifications.im",
        "params": {
          "provider": "slack",
          "channel": "{{ Configs.slack_channel }}",
          "message_thread_id": "{{ State['log_thread_' ~ (now() | date_format('2006-01-02'))] }}",
          "message": "Status update"
        }
      }
    ]
  }
}`,
		"data_transform": `{
  "name": "aws-alarm-processing",
  "definition": {
    "version": "v1",
    "triggers": [{"type": "manual"}],
    "tasks": [
      {
        "id": "get-alarms",
        "type": "cloud.aws.cli",
        "params": {
          "account_id": "{{ Configs.aws_account_id }}",
          "command": "aws cloudwatch describe-alarms --region us-east-1 --output json"
        }
      },
      {
        "id": "extract-data",
        "type": "data.transform",
        "depends_on": ["get-alarms"],
        "params": {
          "input": "{{ Tasks['get-alarms'].output.data }}",
          "inputType": "json",
          "expression": "{\"metric\": MetricAlarms[0].MetricName, \"namespace\": MetricAlarms[0].Namespace}"
        }
      }
    ]
  }
}`,
		"foreach_loop": `{
  "name": "multi-namespace-health",
  "definition": {
    "version": "v1",
    "triggers": [{"type": "schedule", "params": {"cron": "0 */6 * * *", "overlap_policy": "Skip"}}],
    "inputs": [
      {"id": "namespaces", "type": "json", "default": ["nudgebee", "monitoring", "default"], "description": "Namespaces to check"}
    ],
    "tasks": [
      {
        "id": "check-namespaces",
        "type": "core.foreach",
        "params": {
          "items": "{{ Inputs.namespaces }}",
          "concurrency": 3,
          "tasks": [
            {
              "id": "check-pods",
              "type": "k8s.cli",
              "params": {"command": "get pods -n {{ item }} --field-selector=status.phase!=Running -o json"}
            },
            {
              "id": "notify-if-issues",
              "depends_on": ["check-pods"],
              "if": "{{ Tasks['check-pods'].output.data | to_json | length > 10 }}",
              "type": "notifications.im",
              "params": {
                "provider": "slack",
                "channel": "{{ Configs.slack_warroom_channel }}",
                "message": "Issues in namespace {{ item }}: {{ Tasks['check-pods'].output.data }}"
              }
            }
          ]
        }
      }
    ]
  }
}`,
		"scripting_http": `{
  "name": "api-health-check",
  "definition": {
    "version": "v1",
    "triggers": [{"type": "schedule", "params": {"cron": "*/5 * * * *", "overlap_policy": "Skip"}}],
    "tasks": [
      {
        "id": "check-endpoints",
        "type": "scripting.run_script",
        "params": {
          "language": "python",
          "parser_type": "json",
          "script": "import json\nimport urllib.request\ntry:\n    endpoints = ['https://api.example.com/health', 'https://api.example.com/status']\n    results = []\n    for url in endpoints:\n        try:\n            req = urllib.request.urlopen(url, timeout=10)\n            results.append({'url': url, 'status': req.status, 'healthy': True})\n        except Exception as e:\n            results.append({'url': url, 'error': str(e), 'healthy': False})\n    print(json.dumps({'endpoints': results, 'unhealthy_count': sum(1 for r in results if not r['healthy'])}))\nexcept Exception as e:\n    print(json.dumps({'error': str(e), 'endpoints': [], 'unhealthy_count': -1}))\n"
        },
        "failure_policy": {"retry": {"maximum_attempts": 2, "initial_interval": "5s"}}
      },
      {
        "id": "alert-if-unhealthy",
        "depends_on": ["check-endpoints"],
        "if": "{{ (Tasks['check-endpoints'].output.data | default({})).unhealthy_count | default(0) > 0 }}",
        "type": "notifications.im",
        "params": {
          "provider": "slack",
          "channel": "{{ Configs.slack_warroom_channel }}",
          "message": "API Health Alert: {{ Tasks['check-endpoints'].output.data.unhealthy_count }} unhealthy endpoints detected"
        }
      }
    ]
  }
}`,
		"matrix_bulk_ops": `{
  "name": "stale-tickets-report",
  "definition": {
    "version": "v1",
    "triggers": [{"type": "schedule", "params": {"cron": "0 9 * * MON", "overlap_policy": "Skip"}}],
    "tasks": [
      {
        "id": "fetch-stale-tickets",
        "type": "scripting.run_script",
        "params": {
          "language": "python",
          "parser_type": "json",
          "script": "import json, urllib.request\ntry:\n    # Fetch open issues older than 14 days\n    url = 'https://api.github.com/repos/org/repo/issues?state=open&per_page=50'\n    req = urllib.request.Request(url, headers={'Accept': 'application/json'})\n    resp = urllib.request.urlopen(req)\n    issues = json.loads(resp.read())\n    stale = [{'number': i['number'], 'title': i['title']} for i in issues if i.get('pull_request') is None]\n    print(json.dumps({'issues': stale[:20], 'count': len(stale)}))\nexcept Exception as e:\n    print(json.dumps({'error': str(e), 'issues': [], 'count': 0}))"
        }
      },
      {
        "id": "label-stale-tickets",
        "type": "scm.github.cli",
        "depends_on": ["fetch-stale-tickets"],
        "if": "{{ Tasks['fetch-stale-tickets'].output.data.count > 0 }}",
        "matrix": {
          "issue": "{{ Tasks['fetch-stale-tickets'].output.data.issues }}"
        },
        "failure_policy": {"action": "continue"},
        "params": {
          "integration_id": "github-main",
          "command": "gh issue edit {{ Matrix.issue.number | int }} --repo org/repo --add-label stale"
        }
      },
      {
        "id": "notify-summary",
        "depends_on": ["label-stale-tickets"],
        "type": "notifications.im",
        "params": {
          "provider": "slack",
          "channel": "{{ Configs.slack_channel }}",
          "message": "Labeled {{ Tasks['fetch-stale-tickets'].output.data.count }} stale tickets. See https://github.com/org/repo/labels/stale"
        }
      }
    ]
  }
}`,
		"python_data_processing": `{
  "name": "hn-top-stories",
  "definition": {
    "version": "v1",
    "triggers": [{"type": "manual"}],
    "tasks": [
      {
        "id": "fetch-top-stories",
        "type": "integrations.http",
        "params": {
          "url": "https://hacker-news.firebaseio.com/v0/topstories.json",
          "method": "GET"
        }
      },
      {
        "id": "slice-top-3",
        "type": "scripting.run_script",
        "depends_on": ["fetch-top-stories"],
        "params": {
          "language": "python",
          "parser_type": "json",
          "script": "import json\ntry:\n    ids = json.loads('''{{ Tasks['fetch-top-stories'].output.body | to_json }}''')\n    print(json.dumps(ids[:3]))\nexcept Exception as e:\n    print(json.dumps({'error': str(e)}))"
        }
      },
      {
        "id": "fetch-stories",
        "type": "core.foreach",
        "depends_on": ["slice-top-3"],
        "params": {
          "items": "{{ Tasks['slice-top-3'].output.data }}",
          "item": "story_id",
          "concurrency": 3,
          "tasks": [
            {
              "id": "get-story",
              "type": "integrations.http",
              "params": {
                "url": "https://hacker-news.firebaseio.com/v0/item/{{ story_id }}.json",
                "method": "GET"
              }
            }
          ]
        }
      },
      {
        "id": "summarize",
        "type": "scripting.run_script",
        "depends_on": ["fetch-stories"],
        "params": {
          "language": "python",
          "parser_type": "json",
          "script": "import json\ntry:\n    results = json.loads('''{{ Tasks['fetch-stories'].output.results | to_json }}''')\n    stories = []\n    for r in results:\n        body = r.get('output', {}).get('body', {})\n        if isinstance(body, str):\n            body = json.loads(body)\n        stories.append({'title': body.get('title', 'N/A'), 'url': body.get('url', ''), 'score': body.get('score', 0)})\n    print(json.dumps({'stories': stories}))\nexcept Exception as e:\n    print(json.dumps({'error': str(e), 'stories': []}))"
        }
      },
      {
        "id": "print-summary",
        "type": "core.print",
        "depends_on": ["summarize"],
        "params": {
          "message": "Top 3 HN Stories:\n{{ Tasks['summarize'].output.data | to_json }}"
        }
      }
    ]
  }
}`,
		"github_cli": `{
  "name": "trigger-deploy-workflow",
  "definition": {
    "version": "v1",
    "triggers": [{"type": "manual"}],
    "inputs": [
      {"id": "repo", "type": "string", "default": "org/service", "description": "GitHub repo"},
      {"id": "workflow_file", "type": "string", "default": "deploy.yaml", "description": "Workflow file name"}
    ],
    "tasks": [
      {
        "id": "trigger-workflow",
        "type": "scm.github.cli",
        "params": {
          "integration_id": "github-main",
          "command": "gh workflow run {{ Inputs.workflow_file }} --repo {{ Inputs.repo }}"
        }
      },
      {
        "id": "notify-triggered",
        "depends_on": ["trigger-workflow"],
        "type": "notifications.im",
        "params": {
          "provider": "slack",
          "channel": "{{ Configs.slack_channel }}",
          "message": "Triggered {{ Inputs.workflow_file }} on {{ Inputs.repo }}"
        }
      }
    ]
  }
}`}

	// Filter examples based on task_types if provided
	taskTypes, ok := input.Arguments["task_types"].([]interface{})
	var result strings.Builder
	result.WriteString("# Production Automation Examples\n\n")

	if ok && len(taskTypes) > 0 {
		// Return examples that contain the requested task types
		fmt.Fprintf(&result, "Examples filtered by task types: %v\n\n", taskTypes)
		for name, example := range examples {
			fmt.Fprintf(&result, "## Example: %s\n```json\n%s\n```\n\n", name, example)
		}
	} else {
		// Return all examples
		result.WriteString("## Simple Automation (llm.investigate + notifications.im)\n")
		result.WriteString("```json\n" + examples["simple"] + "\n```\n\n")
		result.WriteString("## Conditional Execution (if field)\n")
		result.WriteString("```json\n" + examples["conditional"] + "\n```\n\n")
		result.WriteString("## State Management (set_state, message threading)\n")
		result.WriteString("```json\n" + examples["state_management"] + "\n```\n\n")
	}

	result.WriteString("\n## Key Patterns:\n")
	result.WriteString("- Jinja2 syntax: {{ Tasks['task_id'].output.data }}\n")
	result.WriteString("- Conditionals: \"if\": \"{{ condition }}\"\n")
	result.WriteString("- State: set_state and {{ State['key'] }}\n")
	result.WriteString("- Filters: | length, | default(''), | to_json, | from_json\n")
	result.WriteString("- Time functions: now(), | time_add('-1h'), | date_format('2006-01-02')\n")

	return core.NBToolResponse{Data: result.String(), Type: core.NBToolResponseTypeText}, nil
}

// --- Task Schema Lookup Tool ---

type TaskSchemaLookupTool struct{ core.ReadOnlyTool }

func (t TaskSchemaLookupTool) Name() string             { return ToolWorkflowTaskSchema }
func (t TaskSchemaLookupTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t TaskSchemaLookupTool) Description() string {
	return "Gets the parameter schema for a specific task type. Use this to find valid parameters before building automation tasks."
}
func (t TaskSchemaLookupTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"task_type": {
				Type:        core.ToolSchemaTypeString,
				Description: "The task type to look up (e.g., 'k8s.cli', 'notifications.im')",
			},
		},
		Required: []string{"task_type"},
	}
}
func (t TaskSchemaLookupTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	taskType, ok := input.Arguments["task_type"].(string)
	if !ok {
		return core.NBToolResponse{}, errors.New("task_type parameter is required")
	}

	// Get all tasks from API
	resp, err := DoRunbookRequest("GET", "tasks", nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}

	// Parse the tasks JSON to find the specific task type
	var tasks []map[string]interface{}
	if err := common.UnmarshalJson(resp, &tasks); err != nil {
		return core.NBToolResponse{}, fmt.Errorf("failed to parse tasks response: %w", err)
	}

	// Find the requested task type
	for _, task := range tasks {
		if task["type"] == taskType {
			// Return the task schema
			schemaBytes, err := common.MarshalJson(task)
			if err != nil {
				return core.NBToolResponse{}, err
			}
			return core.NBToolResponse{Data: string(schemaBytes), Type: core.NBToolResponseTypeJson}, nil
		}
	}

	return core.NBToolResponse{}, fmt.Errorf("task type '%s' not found", taskType)
}

// coerceWorkflowTypes walks a JSON map and converts float64 values that are
// whole numbers to int. Go's json.Unmarshal into map[string]interface{} always
// produces float64 for JSON numbers, but the workflow API expects integer types
// for fields like concurrency, max_retries, etc.
func coerceWorkflowTypes(data map[string]interface{}) {
	for key, val := range data {
		switch v := val.(type) {
		case float64:
			if v == float64(int(v)) {
				data[key] = int(v)
			}
		case map[string]interface{}:
			coerceWorkflowTypes(v)
		case []interface{}:
			for i, item := range v {
				switch itemVal := item.(type) {
				case float64:
					if itemVal == float64(int(itemVal)) {
						v[i] = int(itemVal)
					}
				case map[string]interface{}:
					coerceWorkflowTypes(itemVal)
				}
			}
		}
	}
}

// EnsureDefinitionObject ensures the definition is a map[string]interface{}.
// LLM agents sometimes pass the definition as a JSON string instead of an object;
// this causes DoRunbookRequest to double-encode it, resulting in unmarshal errors.
func EnsureDefinitionObject(definition interface{}) (interface{}, error) {
	if defStr, ok := definition.(string); ok {
		defStr = strings.TrimSpace(defStr)
		if defStr == "" {
			return nil, errors.New("definition is empty")
		}
		var defObj map[string]interface{}
		if err := json.Unmarshal([]byte(defStr), &defObj); err != nil {
			return nil, fmt.Errorf("definition is not valid JSON: %w", err)
		}
		definition = defObj
	}
	if defMap, ok := definition.(map[string]interface{}); ok {
		coerceWorkflowTypes(defMap)
	}
	return definition, nil
}

// --- Workflow Update Tool ---

type WorkflowUpdateTool struct{}

func (t WorkflowUpdateTool) Name() string { return ToolWorkflowUpdate }

// InferToolRequestType classifies updating a definition as update so the executor
// gates it behind ask-before-edit confirmation + RBAC.
func (t WorkflowUpdateTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeUpdate, nil
}

func (t WorkflowUpdateTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowUpdateTool) Description() string {
	return "Updates an existing automation. Pass the inner definition (with tasks, triggers, version) under 'definition'; the tool wraps it into the {name, definition} shape the server expects. Pass 'name' if you want to rename — otherwise the existing name is reused. " +
		"It cannot switch on ai_invocable or ai_auto_approve: those are the automation owner's settings, and the server never turns them on for an update you make. " +
		"Never use it to make an automation runnable by you; tell the user to turn on \"Allow the AI assistant to run this automation\" in the automation's settings instead."
}

// ConfirmationQuestionFor names the automation and the parts the update changes (#42401: the generic card read
// "update resources on cluster X" with the whole definition as the command, and hid an ai_invocable switch).
func (t WorkflowUpdateTool) ConfirmationQuestionFor(accountId, userId, toolInput string) string {
	args := confirmationArgs(toolInput)
	id, _ := args["id"].(string)
	if id = strings.TrimSpace(id); id == "" {
		return ""
	}
	saved := readAutomation(accountId, userId, id)
	automation := "with ID " + id
	if saved.Name != "" {
		automation = fmt.Sprintf("%q (ID %s)", saved.Name, id)
	}
	proposed, _ := args["definition"].(map[string]any)
	if s, ok := args["definition"].(string); ok {
		_ = json.Unmarshal([]byte(s), &proposed)
	}
	outer := proposed
	if nested, ok := proposed["definition"].(map[string]any); ok {
		proposed = nested
	}

	var changes []string
	// The name inside the definition wins, as in NormaliseWorkflowUpdatePayload.
	name, _ := outer["name"].(string)
	if name == "" {
		name, _ = args["name"].(string)
	}
	if name = strings.TrimSpace(name); name != "" && name != saved.Name {
		changes = append(changes, fmt.Sprintf("renames it to %q", name))
	}
	if saved.Definition == nil {
		changes = append(changes, "saves a new definition for it (steps, triggers and inputs); the current one could not be read to list what differs")
	} else if parts := changedDefinitionParts(saved.Definition, proposed); len(parts) > 0 {
		changes = append(changes, "changes its "+strings.Join(parts, ", "))
	}

	question := fmt.Sprintf("Change the automation %s?", automation)
	if len(changes) == 0 {
		question += " Its steps, triggers and inputs stay the same."
	} else {
		question += " This " + strings.Join(changes, " and ") + "."
	}
	// Unread, the saved settings are unknown, so a requested change cannot be told from a no-op.
	if saved.Definition != nil && asksToChangeAISettings(saved, args, outer, proposed) {
		question += " It also asks to change whether the AI assistant may run this automation, which the assistant cannot do: " +
			"that part is not applied. Only a person can change it, with \"Allow the AI assistant to run this automation\" in the automation's settings."
	}
	return question
}

// changedDefinitionParts names, sorted, the top-level parts of the definition that differ.
func changedDefinitionParts(saved, proposed map[string]any) []string {
	keys := map[string]bool{}
	for k := range saved {
		keys[k] = true
	}
	for k := range proposed {
		keys[k] = true
	}
	var parts []string
	for k := range keys {
		if k == "name" || k == "ai_invocable" || k == "ai_auto_approve" || reflect.DeepEqual(saved[k], proposed[k]) {
			continue
		}
		label := strings.ReplaceAll(k, "_", " ")
		if l, ok := updatePartNames[k]; ok {
			label = l
		}
		parts = append(parts, label)
	}
	sort.Strings(parts)
	return parts
}

// updatePartNames words a definition's top-level keys for the update card.
var updatePartNames = map[string]string{"tasks": "steps", "llm_description": "description for the AI assistant"}

// asksToChangeAISettings reports whether the call sets ai_invocable or ai_auto_approve to something other than the
// saved value. runbook-server ignores both on an AI-originated update, so the card says that part won't apply.
func asksToChangeAISettings(saved savedAutomation, objects ...map[string]any) bool {
	current := map[string]bool{"ai_invocable": saved.AIInvocable, "ai_auto_approve": saved.AIAutoApprove}
	for _, o := range objects {
		for key, was := range current {
			if v, ok := o[key]; ok && v != was {
				return true
			}
		}
	}
	return false
}
func (t WorkflowUpdateTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":         {Type: core.ToolSchemaTypeString, Description: "The ID of the automation to update"},
			"name":       {Type: core.ToolSchemaTypeString, Description: "Optional. Automation name. If omitted, the existing name is reused. Provide ONLY to rename."},
			"definition": {Type: core.ToolSchemaTypeObject, Description: "The inner definition object containing 'tasks', 'triggers', 'version', etc. Do NOT wrap it in another 'definition' key — the tool does that."},
		},
		Required: []string{"id", "definition"},
	}
}
func (t WorkflowUpdateTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, ok := input.Arguments["id"].(string)
	if !ok || id == "" {
		return core.NBToolResponse{}, errors.New("id is required")
	}

	definition, ok := input.Arguments["definition"]
	if !ok {
		return core.NBToolResponse{}, errors.New("definition is required")
	}

	// Ensure definition is an object (LLM may pass it as a JSON string)
	definition, err := EnsureDefinitionObject(definition)
	if err != nil {
		return core.NBToolResponse{}, fmt.Errorf("invalid definition: %w", err)
	}

	// Normalise to the {name, definition: {...}} wrapper the runbook server expects.
	// Accepts whatever shape the LLM produces (inner-only, full-wrapper, or flat).
	payload, err := NormaliseWorkflowUpdatePayload(ctx, id, input.Arguments, definition)
	if err != nil {
		return core.NBToolResponse{}, err
	}

	resp, err := DoRunbookRequest("PUT", fmt.Sprintf("workflows/%s", id), payload, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// NormaliseWorkflowUpdatePayload reshapes whatever the LLM passes into the {name,
// definition: {...}} wrapper the runbook server expects on PUT /workflows/{id}.
//
// LLMs have been observed to produce three shapes — all of which previously caused
// validation failures because the tool forwarded the raw bytes:
//
//  1. Inner definition only:  {tasks, triggers, version, ...}
//  2. Full wrapper:           {name, definition: {tasks, triggers, ...}}
//  3. Flat (mistaken):        {name, tasks, triggers, ...}
//
// This helper detects which shape was sent and assembles the wrapper. If a name is
// not supplied via args["name"] or inside the payload, the existing workflow's name
// is fetched and reused — preserving the natural semantic that workflow_update is
// for editing the definition, not renaming.
func NormaliseWorkflowUpdatePayload(ctx core.NbToolContext, id string, args map[string]interface{}, definition interface{}) (interface{}, error) {
	defMap, ok := definition.(map[string]interface{})
	if !ok {
		// Not a map (rare); pass through and let the server validate.
		return definition, nil
	}

	explicitName, _ := args["name"].(string)

	// Shape 2: caller already wrapped — has a nested "definition" object.
	if nested, hasNested := defMap["definition"]; hasNested {
		if _, isMap := nested.(map[string]interface{}); isMap {
			if name, ok := defMap["name"].(string); !ok || name == "" {
				if explicitName != "" {
					defMap["name"] = explicitName
				} else if fetched, fErr := fetchWorkflowName(ctx, id); fErr == nil && fetched != "" {
					defMap["name"] = fetched
				}
			}
			return defMap, nil
		}
	}

	// Shape 3: flat — has BOTH "name" and "tasks" at the top level.
	if name, hasName := defMap["name"].(string); hasName && name != "" {
		if _, hasTasks := defMap["tasks"]; hasTasks {
			inner := make(map[string]interface{}, len(defMap)-1)
			for k, v := range defMap {
				if k != "name" {
					inner[k] = v
				}
			}
			return map[string]interface{}{"name": name, "definition": inner}, nil
		}
	}

	// Shape 1: inner-only. Build the wrapper using explicit name or fetched name.
	name := explicitName
	if name == "" {
		fetched, fErr := fetchWorkflowName(ctx, id)
		if fErr != nil {
			return nil, fmt.Errorf("workflow_update: 'name' not provided and could not fetch existing workflow %s: %w", id, fErr)
		}
		name = fetched
	}
	if name == "" {
		return nil, errors.New("workflow_update: 'name' is required and could not be inferred from the existing automation")
	}
	return map[string]interface{}{"name": name, "definition": defMap}, nil
}

// fetchWorkflowName fetches the existing workflow's "name" so workflow_update can
// preserve it when the LLM doesn't provide one.
func fetchWorkflowName(ctx core.NbToolContext, id string) (string, error) {
	resp, err := DoRunbookRequest("GET", fmt.Sprintf("workflows/%s", id), nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return "", err
	}
	var wf map[string]interface{}
	if err := json.Unmarshal(resp, &wf); err != nil {
		return "", fmt.Errorf("parse workflow response: %w", err)
	}
	name, _ := wf["name"].(string)
	return name, nil
}

// --- Workflow Executions Tool ---

type WorkflowExecutionsTool struct{ core.ReadOnlyTool }

func (t WorkflowExecutionsTool) Name() string             { return ToolWorkflowExecutions }
func (t WorkflowExecutionsTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowExecutionsTool) Description() string {
	return "Lists executions (runs) of an automation with optional filtering by status. " +
		"Pass account_id for an automation in another account."
}
func (t WorkflowExecutionsTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":               {Type: core.ToolSchemaTypeString, Description: "The ID of the automation"},
			"limit":            {Type: core.ToolSchemaTypeString, Description: "Number of executions to return (default 20)"},
			"status":           {Type: core.ToolSchemaTypeString, Description: "Filter by execution status (e.g., FAILED, COMPLETED, RUNNING)"},
			workflowAccountArg: workflowAccountSchemaProperty(),
		},
		Required: []string{"id"},
	}
}
func (t WorkflowExecutionsTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, ok := input.Arguments["id"].(string)
	if !ok || id == "" {
		return core.NBToolResponse{}, errors.New("id is required")
	}

	queryParams := []string{}
	if val, ok := input.Arguments["limit"]; ok {
		queryParams = append(queryParams, fmt.Sprintf("limit=%v", val))
	}
	if val, ok := input.Arguments["status"]; ok {
		queryParams = append(queryParams, fmt.Sprintf("status=%v", val))
	}

	path := fmt.Sprintf("workflows/%s/runs", id)
	if len(queryParams) > 0 {
		path += "?" + strings.Join(queryParams, "&")
	}

	accountId, err := workflowCallAccount(ctx, input)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	resp, err := DoRunbookRequest("GET", path, nil, accountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return ranOnWorkflowAccount(core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, ctx, accountId), nil
}

// --- Workflow Execution Get Tool ---

type WorkflowExecutionGetTool struct{ core.ReadOnlyTool }

func (t WorkflowExecutionGetTool) Name() string             { return ToolWorkflowExecutionGet }
func (t WorkflowExecutionGetTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowExecutionGetTool) Description() string {
	return "Gets details of a specific automation execution including task-level errors, inputs, and outputs. Args: id (string, required), execution_id (string, required), account_id (string, optional: when the automation is in another account)."
}
func (t WorkflowExecutionGetTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":               {Type: core.ToolSchemaTypeString, Description: "The ID of the automation"},
			"execution_id":     {Type: core.ToolSchemaTypeString, Description: "The ID of the execution to retrieve"},
			workflowAccountArg: workflowAccountSchemaProperty(),
		},
		Required: []string{"id", "execution_id"},
	}
}
func (t WorkflowExecutionGetTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, ok := input.Arguments["id"].(string)
	if !ok || id == "" {
		return core.NBToolResponse{}, errors.New("id is required")
	}
	executionId, ok := input.Arguments["execution_id"].(string)
	if !ok || executionId == "" {
		return core.NBToolResponse{}, errors.New("execution_id is required")
	}
	accountId, err := workflowCallAccount(ctx, input)
	if err != nil {
		return core.NBToolResponse{}, err
	}

	resp, err := DoRunbookRequest("GET", fmt.Sprintf("workflows/%s/runs/%s", id, executionId), nil, accountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return ranOnWorkflowAccount(core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, ctx, accountId), nil
}

// --- Workflow Execution Retrigger Tool ---

type WorkflowExecutionRetriggerTool struct {
	// accountId is the conversation's account; Call runs on the one a call
	// names (account_id), else this one.
	accountId string
}

func (t WorkflowExecutionRetriggerTool) Name() string { return ToolWorkflowExecutionRetrigger }

// RequestedAccountID is the other account a re-run names, so its approval,
// write-access check and card are that account's.
func (t WorkflowExecutionRetriggerTool) RequestedAccountID(toolInput string) string {
	return requestedWorkflowAccount(confirmationArgs(toolInput), t.accountId)
}

// InferToolRequestType classifies re-running an execution as create (new run, real
// effects) so the executor gates it behind confirmation + RBAC.
func (t WorkflowExecutionRetriggerTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeCreate, nil
}

func (t WorkflowExecutionRetriggerTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowExecutionRetriggerTool) Description() string {
	return "Re-triggers an automation execution. Useful for retrying a failed execution. Args: id (string, required), execution_id (string, required), inputs (object, optional), " +
		"account_id (string, optional: when the automation is in another account)."
}
func (t WorkflowExecutionRetriggerTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":               {Type: core.ToolSchemaTypeString, Description: "The ID of the automation"},
			"execution_id":     {Type: core.ToolSchemaTypeString, Description: "The ID of the execution to retrigger"},
			"inputs":           {Type: core.ToolSchemaTypeObject, Description: "Optional input parameters for the new execution"},
			workflowAccountArg: workflowAccountSchemaProperty(),
		},
		Required: []string{"id", "execution_id"},
	}
}
func (t WorkflowExecutionRetriggerTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, ok := input.Arguments["id"].(string)
	if !ok || id == "" {
		return core.NBToolResponse{}, errors.New("id is required")
	}
	executionId, ok := input.Arguments["execution_id"].(string)
	if !ok || executionId == "" {
		return core.NBToolResponse{}, errors.New("execution_id is required")
	}

	body := input.Arguments["inputs"]
	if body == nil {
		body = map[string]any{}
	}

	accountId, err := workflowCallAccount(ctx, input)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	// The re-run and the name of a refused one are the automation's account's.
	onAccount := ctx
	onAccount.AccountId = accountId
	resp, err := DoRunbookRequest("POST", fmt.Sprintf("workflows/%s/runs/%s/retrigger", id, executionId), body, accountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		if refused, ok := runNotStartedResponse(refusedAutomationName(onAccount, ToolWorkflowExecutionRetrigger, id), err); ok {
			return ranOnWorkflowAccount(refused, ctx, accountId), nil
		}
		return ranOnWorkflowAccount(core.NBToolResponse{}, ctx, accountId), err
	}
	return ranOnWorkflowAccount(core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, ctx, accountId), nil
}

// --- Workflow State Tool ---

type WorkflowStateTool struct{ core.ReadOnlyTool }

func (t WorkflowStateTool) Name() string             { return ToolWorkflowState }
func (t WorkflowStateTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowStateTool) Description() string {
	return "Gets the persistent state of an automation (key-value store that persists across runs). Arg: id (string, required)."
}
func (t WorkflowStateTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id": {Type: core.ToolSchemaTypeString, Description: "The ID of the automation"},
		},
		Required: []string{"id"},
	}
}
func (t WorkflowStateTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, ok := input.Arguments["id"].(string)
	if !ok || id == "" {
		return core.NBToolResponse{}, errors.New("id is required")
	}

	resp, err := DoRunbookRequest("GET", fmt.Sprintf("workflows/%s/state", id), nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// --- Workflow Config List Tool ---

type WorkflowConfigListTool struct{ core.ReadOnlyTool }

func (t WorkflowConfigListTool) Name() string             { return ToolWorkflowConfigList }
func (t WorkflowConfigListTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowConfigListTool) Description() string {
	return "Lists automation configs with optional label filtering. Secret values are masked."
}
func (t WorkflowConfigListTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"labels": {Type: core.ToolSchemaTypeObject, Description: "Optional label filters as key-value pairs (e.g., {\"env\": \"prod\"})"},
		},
	}
}
func (t WorkflowConfigListTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	path := "configs"

	if labels, ok := input.Arguments["labels"].(map[string]interface{}); ok && len(labels) > 0 {
		queryParams := []string{}
		for k, v := range labels {
			queryParams = append(queryParams, fmt.Sprintf("labels[%s]=%v", k, v))
		}
		path += "?" + strings.Join(queryParams, "&")
	}

	resp, err := DoRunbookRequest("GET", path, nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// --- Workflow Config Get Tool ---

type WorkflowConfigGetTool struct{ core.ReadOnlyTool }

func (t WorkflowConfigGetTool) Name() string             { return ToolWorkflowConfigGet }
func (t WorkflowConfigGetTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowConfigGetTool) Description() string {
	return "Gets a specific automation config by key. Secret values are masked. Arg: key (string, required)."
}
func (t WorkflowConfigGetTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"key": {Type: core.ToolSchemaTypeString, Description: "The config key to retrieve"},
		},
		Required: []string{"key"},
	}
}
func (t WorkflowConfigGetTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	key, ok := input.Arguments["key"].(string)
	if !ok || key == "" {
		return core.NBToolResponse{}, errors.New("key is required")
	}

	resp, err := DoRunbookRequest("GET", fmt.Sprintf("configs/%s", key), nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// --- Workflow Config Save Tool ---

type WorkflowConfigSaveTool struct{}

func (t WorkflowConfigSaveTool) Name() string { return ToolWorkflowConfigSave }

// InferToolRequestType classifies saving a config/secret as update so the executor
// gates it behind ask-before-edit confirmation + RBAC.
func (t WorkflowConfigSaveTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeUpdate, nil
}

func (t WorkflowConfigSaveTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowConfigSaveTool) Description() string {
	return "Creates or updates an automation config. Secret values are encrypted at rest. Args: key (string, required), value (string, required), type (optional: 'config' (default) or 'secret')."
}
func (t WorkflowConfigSaveTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"key":   {Type: core.ToolSchemaTypeString, Description: "The config key"},
			"value": {Type: core.ToolSchemaTypeString, Description: "The config value"},
			"type":  {Type: core.ToolSchemaTypeString, Description: "Config type: 'config' (default) or 'secret'"},
		},
		Required: []string{"key", "value"},
	}
}
func (t WorkflowConfigSaveTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	key, ok := input.Arguments["key"].(string)
	if !ok || key == "" {
		return core.NBToolResponse{}, errors.New("key is required")
	}
	value, ok := input.Arguments["value"].(string)
	if !ok {
		return core.NBToolResponse{}, errors.New("value is required")
	}
	configType := "config"
	if t, ok := input.Arguments["type"].(string); ok && t != "" {
		configType = t
	}

	body := map[string]string{
		"key":   key,
		"value": value,
		"type":  configType,
	}

	resp, err := DoRunbookRequest("POST", "configs", body, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// --- Workflow Dry-Run Tool ---

// WorkflowDryRunTool executes an automation against the runbook engine so the
// agent can prove a workflow works and ground failure diagnosis in real
// task-level errors. Most tasks do not honour dry-run and reach external
// systems as in a real run. It is classified `create` so the executor gates it
// behind explicit user approval.
type WorkflowDryRunTool struct {
	// accountId is the conversation's account; Call dry-runs on the one a call
	// names (account_id), else this one.
	accountId string
}

// RequestedAccountID is the other account a dry-run names, so its approval,
// write-access check and card are that account's.
func (t WorkflowDryRunTool) RequestedAccountID(toolInput string) string {
	return requestedWorkflowAccount(confirmationArgs(toolInput), t.accountId)
}

// ConfirmationQuestionFor names the automation and says its steps run for real
// (#42751: the generic card showed only an id, and the "dry run" scaled down a namespace).
// A dry run of a raw definition keeps the generic card, which shows that definition.
func (t WorkflowDryRunTool) ConfirmationQuestionFor(accountId, userId, toolInput string) string {
	args := confirmationArgs(toolInput)
	id, _ := args["id"].(string)
	if id = strings.TrimSpace(id); id == "" {
		return ""
	}
	if other := requestedWorkflowAccount(args, accountId); other != "" {
		accountId = other
	}
	automation := "with ID " + id
	if name := automationName(accountId, userId, id); name != "" {
		automation = fmt.Sprintf("%q (ID %s)", name, id)
	}
	return fmt.Sprintf("Dry-run the automation %s? A dry run is not a simulation: most of its steps run for real, as in a real run (Kubernetes and cloud commands apply, messages send, scripts and HTTP calls run).", automation)
}

func (t WorkflowDryRunTool) Name() string             { return ToolWorkflowDryRun }
func (t WorkflowDryRunTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowDryRunTool) Description() string {
	return "Dry-runs an automation: runs its tasks and returns per-task status and errors; most tasks still change external systems, as in a real run. Use it to verify an automation works and to diagnose why a run failed. To read an automation's steps, use workflow_get. Provide either an automation `id` or a raw `definition`; pass account_id for an automation listed under other_accounts."
}

// InferToolRequestType classifies dry-run as create so it is gated behind user
// approval — the engine's dry-run path is not guaranteed free of side effects.
func (t WorkflowDryRunTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeCreate, nil
}

func (t WorkflowDryRunTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":               {Type: core.ToolSchemaTypeString, Description: "The ID of an existing automation to dry-run (its current definition is fetched). Provide this OR `definition`."},
			"definition":       {Type: core.ToolSchemaTypeObject, Description: "A raw automation definition (version/triggers/tasks) to dry-run. Provide this OR `id`."},
			"inputs":           {Type: core.ToolSchemaTypeObject, Description: "Optional input parameters for the dry-run."},
			"name":             {Type: core.ToolSchemaTypeString, Description: "Optional automation name, used in any notifications the dry-run produces."},
			workflowAccountArg: workflowAccountSchemaProperty(),
		},
	}
}

func (t WorkflowDryRunTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	accountId, err := workflowCallAccount(ctx, input)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	resp, err := t.dryRun(ctx, input, accountId)
	return ranOnWorkflowAccount(resp, ctx, accountId), err
}

func (t WorkflowDryRunTool) dryRun(ctx core.NbToolContext, input core.NBToolCallRequest, accountId string) (core.NBToolResponse, error) {
	tenantId := ctx.Ctx.GetSecurityContext().GetTenantId()
	userId := ctx.Ctx.GetSecurityContext().GetUserId()

	definition := input.Arguments["definition"]
	// id is the saved automation the dry run is of, sent with any definition.
	// runbook-server gates a dry run of a saved automation as it does a real
	// run, and needs the id to do so.
	id, _ := input.Arguments["id"].(string)
	if definition == nil {
		if id == "" {
			return core.NBToolResponse{}, errors.New("provide either `id` or `definition` to dry-run")
		}
		wfResp, err := DoRunbookRequest("GET", fmt.Sprintf("workflows/%s", id), nil, accountId, tenantId, userId)
		if err != nil {
			return core.NBToolResponse{}, fmt.Errorf("failed to fetch automation %s for dry-run: %w", id, withOtherAccountHint(err, input, ctx.AccountId))
		}
		var wf map[string]interface{}
		if err := json.Unmarshal(wfResp, &wf); err != nil {
			return core.NBToolResponse{}, fmt.Errorf("failed to parse automation %s: %w", id, err)
		}
		definition = wf["definition"]
		if definition == nil {
			return core.NBToolResponse{}, fmt.Errorf("automation %s has no definition to dry-run", id)
		}
	}

	body := map[string]any{"definition": definition}
	if id != "" {
		body["workflow_id"] = id
	}
	if inputs := input.Arguments["inputs"]; inputs != nil {
		body["inputs"] = inputs
	}
	if name, ok := input.Arguments["name"].(string); ok && name != "" {
		body["name"] = name
	}

	reqCtx, cancel := context.WithTimeout(context.Background(), dryRunTimeout)
	defer cancel()

	resp, err := DoRunbookRequestWithContext(reqCtx, "POST", "workflows/dry-run", body, accountId, tenantId, userId)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(reqCtx.Err(), context.DeadlineExceeded) {
			return core.NBToolResponse{
				Data: fmt.Sprintf("Dry-run is still running after %s — this automation is long-running. Trigger it as a real run and inspect the execution instead.", dryRunTimeout),
				Type: core.NBToolResponseTypeText,
			}, nil
		}
		name := "the composed automation"
		if id != "" {
			name = refusedAutomationName(ctx, ToolWorkflowDryRun, id)
		}
		if refused, ok := runNotStartedResponse(name, err); ok {
			return refused, nil
		}
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: SummarizeDryRunResponse(resp), Type: core.NBToolResponseTypeJson}, nil
}

// SummarizeDryRunResponse trims a DryRunWorkflowResponse to the fields the agent
// needs to diagnose: overall status, top-level error, and per-task id/type/status/
// error/rendered_params. It keeps the execution id, which the run record shows
// (tool_workflow_run_record.go). Falls back to the raw body if the shape is
// unexpected.
func SummarizeDryRunResponse(resp []byte) string {
	var dr map[string]interface{}
	if err := json.Unmarshal(resp, &dr); err != nil {
		return string(resp)
	}
	out := map[string]interface{}{"status": dr["status"]}
	if e, ok := dr["execution_id"].(string); ok && e != "" {
		out["execution_id"] = e
		out["note"] = "dry run"
	}
	if e, ok := dr["error"]; ok && e != nil && e != "" {
		out["error"] = e
	}
	if tasks, ok := dr["tasks"].([]interface{}); ok {
		compact := make([]map[string]interface{}, 0, len(tasks))
		for _, ti := range tasks {
			task, ok := ti.(map[string]interface{})
			if !ok {
				continue
			}
			entry := map[string]interface{}{
				"id":     task["id"],
				"type":   task["type"],
				"status": task["status"],
			}
			if e, ok := task["error"]; ok && e != nil && e != "" {
				entry["error"] = e
				entry["rendered_params"] = task["rendered_params"]
			}
			compact = append(compact, entry)
		}
		out["tasks"] = compact
	}
	b, err := json.Marshal(out)
	if err != nil {
		return string(resp)
	}
	return string(b)
}

// --- Workflow Versioning & Publishing Tools (Phase 2) ---
//
// Version/draft/live model: a workflow has a current draft (its definition) and a
// list of published versions; one version is "live" (what triggers run). publish
// snapshots the draft into a new version; make_version_live selects which version
// runs; restore copies an old version back into the draft. Mutating ops declare
// their request type so the executor gates them behind confirmation + RBAC.

// versionPathSegment extracts a version number argument as a path segment. JSON
// numbers arrive as float64; we also accept a string.
func versionPathSegment(args map[string]any) (string, bool) {
	switch v := args["version_number"].(type) {
	case string:
		if v != "" {
			return v, true
		}
	case float64:
		return fmt.Sprintf("%d", int64(v)), true
	case int:
		return fmt.Sprintf("%d", v), true
	}
	return "", false
}

func requireWorkflowID(args map[string]any) (string, error) {
	id, ok := args["id"].(string)
	if !ok || id == "" {
		return "", errors.New("id is required")
	}
	return id, nil
}

// WorkflowListVersionsTool — list published versions of an automation (read).
type WorkflowListVersionsTool struct{ core.ReadOnlyTool }

func (t WorkflowListVersionsTool) Name() string             { return ToolWorkflowListVersions }
func (t WorkflowListVersionsTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowListVersionsTool) Description() string {
	return "Lists the published versions of an automation (version number, name, which is live). Arg: id (string, required)."
}
func (t WorkflowListVersionsTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type:       core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{"id": {Type: core.ToolSchemaTypeString, Description: "The automation ID"}},
		Required:   []string{"id"},
	}
}
func (t WorkflowListVersionsTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, err := requireWorkflowID(input.Arguments)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	resp, err := DoRunbookRequest("GET", fmt.Sprintf("workflows/%s/versions", id), nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// WorkflowGetVersionTool — get a specific published version's definition (read).
type WorkflowGetVersionTool struct{ core.ReadOnlyTool }

func (t WorkflowGetVersionTool) Name() string             { return ToolWorkflowGetVersion }
func (t WorkflowGetVersionTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowGetVersionTool) Description() string {
	return "Gets a specific published version of an automation. Args: id (string, required), version_number (int, required)."
}
func (t WorkflowGetVersionTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":             {Type: core.ToolSchemaTypeString, Description: "The automation ID"},
			"version_number": {Type: core.ToolSchemaTypeNumber, Description: "The version number"},
		},
		Required: []string{"id", "version_number"},
	}
}
func (t WorkflowGetVersionTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, err := requireWorkflowID(input.Arguments)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	ver, ok := versionPathSegment(input.Arguments)
	if !ok {
		return core.NBToolResponse{}, errors.New("version_number is required")
	}
	resp, err := DoRunbookRequest("GET", fmt.Sprintf("workflows/%s/versions/%s", id, ver), nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// WorkflowPublishTool — snapshot the current draft as a new published version (update).
type WorkflowPublishTool struct{}

func (t WorkflowPublishTool) Name() string             { return ToolWorkflowPublish }
func (t WorkflowPublishTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowPublishTool) Description() string {
	return "Publishes the current draft of an automation as a new version. Args: id (string, required), name (optional), description (optional), set_live (bool, default true). Requires user approval."
}
func (t WorkflowPublishTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeUpdate, nil
}
func (t WorkflowPublishTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":          {Type: core.ToolSchemaTypeString, Description: "The automation ID"},
			"name":        {Type: core.ToolSchemaTypeString, Description: "Optional version name"},
			"description": {Type: core.ToolSchemaTypeString, Description: "Optional version description"},
			"set_live":    {Type: core.ToolSchemaTypeBoolean, Description: "Whether to make this version live (default true)"},
		},
		Required: []string{"id"},
	}
}
func (t WorkflowPublishTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, err := requireWorkflowID(input.Arguments)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	body := map[string]any{}
	if v, ok := input.Arguments["name"].(string); ok && v != "" {
		body["name"] = v
	}
	if v, ok := input.Arguments["description"].(string); ok && v != "" {
		body["description"] = v
	}
	if v, ok := input.Arguments["set_live"].(bool); ok {
		body["set_live"] = v
	}
	resp, err := DoRunbookRequest("POST", fmt.Sprintf("workflows/%s/publish", id), body, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// WorkflowMakeVersionLiveTool — select which published version runs (update).
type WorkflowMakeVersionLiveTool struct{}

func (t WorkflowMakeVersionLiveTool) Name() string             { return ToolWorkflowMakeVersionLive }
func (t WorkflowMakeVersionLiveTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowMakeVersionLiveTool) Description() string {
	return "Makes an existing published version the live version that triggers run. Args: id (string, required), version_number (int, required). Requires user approval."
}
func (t WorkflowMakeVersionLiveTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeUpdate, nil
}
func (t WorkflowMakeVersionLiveTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":             {Type: core.ToolSchemaTypeString, Description: "The automation ID"},
			"version_number": {Type: core.ToolSchemaTypeNumber, Description: "The version number to make live"},
		},
		Required: []string{"id", "version_number"},
	}
}
func (t WorkflowMakeVersionLiveTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, err := requireWorkflowID(input.Arguments)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	ver, ok := versionPathSegment(input.Arguments)
	if !ok {
		return core.NBToolResponse{}, errors.New("version_number is required")
	}
	resp, err := DoRunbookRequest("POST", fmt.Sprintf("workflows/%s/versions/%s/make-live", id, ver), nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// WorkflowRestoreVersionTool — copy an old version back into the draft (update).
type WorkflowRestoreVersionTool struct{}

func (t WorkflowRestoreVersionTool) Name() string             { return ToolWorkflowRestoreVersion }
func (t WorkflowRestoreVersionTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowRestoreVersionTool) Description() string {
	return "Restores an old published version into the current draft (does not change the live version). Args: id (string, required), version_number (int, required). Requires user approval."
}
func (t WorkflowRestoreVersionTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeUpdate, nil
}
func (t WorkflowRestoreVersionTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":             {Type: core.ToolSchemaTypeString, Description: "The automation ID"},
			"version_number": {Type: core.ToolSchemaTypeNumber, Description: "The version number to restore into the draft"},
		},
		Required: []string{"id", "version_number"},
	}
}
func (t WorkflowRestoreVersionTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, err := requireWorkflowID(input.Arguments)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	ver, ok := versionPathSegment(input.Arguments)
	if !ok {
		return core.NBToolResponse{}, errors.New("version_number is required")
	}
	resp, err := DoRunbookRequest("POST", fmt.Sprintf("workflows/%s/versions/%s/restore", id, ver), nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// WorkflowUpdateVersionMetaTool — edit a version's name/description only (update).
type WorkflowUpdateVersionMetaTool struct{}

func (t WorkflowUpdateVersionMetaTool) Name() string             { return ToolWorkflowUpdateVersionMeta }
func (t WorkflowUpdateVersionMetaTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowUpdateVersionMetaTool) Description() string {
	return "Updates a published version's name/description (does not change its definition). Args: id (string, required), version_number (int, required), name (optional), description (optional). Requires user approval."
}
func (t WorkflowUpdateVersionMetaTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeUpdate, nil
}
func (t WorkflowUpdateVersionMetaTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":             {Type: core.ToolSchemaTypeString, Description: "The automation ID"},
			"version_number": {Type: core.ToolSchemaTypeNumber, Description: "The version number"},
			"name":           {Type: core.ToolSchemaTypeString, Description: "New version name"},
			"description":    {Type: core.ToolSchemaTypeString, Description: "New version description"},
		},
		Required: []string{"id", "version_number"},
	}
}
func (t WorkflowUpdateVersionMetaTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, err := requireWorkflowID(input.Arguments)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	ver, ok := versionPathSegment(input.Arguments)
	if !ok {
		return core.NBToolResponse{}, errors.New("version_number is required")
	}
	body := map[string]any{}
	if v, ok := input.Arguments["name"].(string); ok && v != "" {
		body["name"] = v
	}
	if v, ok := input.Arguments["description"].(string); ok && v != "" {
		body["description"] = v
	}
	resp, err := DoRunbookRequest("PATCH", fmt.Sprintf("workflows/%s/versions/%s", id, ver), body, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// WorkflowDeleteVersionTool — delete a published version (delete; cannot delete live).
type WorkflowDeleteVersionTool struct{}

func (t WorkflowDeleteVersionTool) Name() string             { return ToolWorkflowDeleteVersion }
func (t WorkflowDeleteVersionTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowDeleteVersionTool) Description() string {
	return "Deletes a published version of an automation (cannot delete the live version). Args: id (string, required), version_number (int, required). Requires user approval."
}
func (t WorkflowDeleteVersionTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeDelete, nil
}
func (t WorkflowDeleteVersionTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":             {Type: core.ToolSchemaTypeString, Description: "The automation ID"},
			"version_number": {Type: core.ToolSchemaTypeNumber, Description: "The version number to delete"},
		},
		Required: []string{"id", "version_number"},
	}
}
func (t WorkflowDeleteVersionTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, err := requireWorkflowID(input.Arguments)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	ver, ok := versionPathSegment(input.Arguments)
	if !ok {
		return core.NBToolResponse{}, errors.New("version_number is required")
	}
	resp, err := DoRunbookRequest("DELETE", fmt.Sprintf("workflows/%s/versions/%s", id, ver), nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// --- Workflow Lifecycle Tools (Phase 3) ---

// WorkflowPauseTool — pause schedule/event triggers (update).
type WorkflowPauseTool struct{}

func (t WorkflowPauseTool) Name() string             { return ToolWorkflowPause }
func (t WorkflowPauseTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowPauseTool) Description() string {
	return "Pauses an automation so its schedule/event triggers stop firing (manual/webhook still work). Arg: id (string, required). Requires user approval."
}
func (t WorkflowPauseTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeUpdate, nil
}
func (t WorkflowPauseTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type:       core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{"id": {Type: core.ToolSchemaTypeString, Description: "The automation ID"}},
		Required:   []string{"id"},
	}
}
func (t WorkflowPauseTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, err := requireWorkflowID(input.Arguments)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	resp, err := DoRunbookRequest("POST", fmt.Sprintf("workflows/%s/pause", id), nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// WorkflowResumeTool — resume a paused automation (update).
type WorkflowResumeTool struct{}

func (t WorkflowResumeTool) Name() string             { return ToolWorkflowResume }
func (t WorkflowResumeTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowResumeTool) Description() string {
	return "Resumes a paused automation so its schedule/event triggers fire again (sets it ACTIVE). Arg: id (string, required). Requires user approval."
}
func (t WorkflowResumeTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeUpdate, nil
}

// ConfirmationQuestionFor says resuming turns the paused automation back on (was a generic "update cluster resources" card).
func (t WorkflowResumeTool) ConfirmationQuestionFor(accountId, userId, toolInput string) string {
	id, _ := confirmationArgs(toolInput)["id"].(string)
	if id = strings.TrimSpace(id); id == "" {
		return ""
	}
	automation := "with ID " + id
	if name := automationName(accountId, userId, id); name != "" {
		automation = fmt.Sprintf("%q (ID %s)", name, id)
	}
	return fmt.Sprintf("Turn the paused automation %s back on? Its schedule and event triggers will start running it again. This does not run it now.", automation)
}

// automationNameTimeout bounds the name read for an approval card; past it the card shows the id.
var automationNameTimeout = 5 * time.Second

// automationName reads the automation's name as userId, or "" when unreadable.
// The AI-invocable list (automationForConfirmation) omits paused automations.
func automationName(accountId, userId, id string) string {
	return readAutomation(accountId, userId, id).Name
}

// automationDetails reads the automation's name and the AI-assistant
// description of its LIVE version as userId. The live version is what a run
// executes and what the AI-invocable list shows; workflows/{id} returns the
// draft, which can say something the run will not do. No live version (or an
// unreadable one): no description.
func automationDetails(accountId, userId, id string) (name, description string) {
	saved := readAutomation(accountId, userId, id)
	if saved.LiveVersionNumber == nil {
		return saved.Name, ""
	}
	log := slog.With("account_id", accountId, "workflow_id", id)
	tenantId, err := resolveTenantForAccount(accountId)
	if err != nil || tenantId == "" {
		return saved.Name, ""
	}
	reqCtx, cancel := context.WithTimeout(context.Background(), automationNameTimeout)
	defer cancel()
	raw, err := DoRunbookRequestWithContext(reqCtx, "GET", fmt.Sprintf("workflows/%s/versions/%d", url.PathEscape(id), *saved.LiveVersionNumber), nil, accountId, tenantId, userId)
	if err != nil {
		log.Warn("workflow: live version for the approval card not read, showing the name only", "error", err)
		return saved.Name, ""
	}
	var version struct {
		Definition struct {
			LLMDescription string `json:"llm_description"`
		} `json:"definition"`
	}
	if err := json.Unmarshal(raw, &version); err != nil {
		log.Warn("workflow: live version for the approval card not decoded, showing the name only", "error", err)
		return saved.Name, ""
	}
	return saved.Name, strings.TrimSpace(version.Definition.LLMDescription)
}

// savedAutomation is what an approval card reads of a saved automation.
type savedAutomation struct {
	Name              string         `json:"name"`
	Definition        map[string]any `json:"definition"`
	AIInvocable       bool           `json:"ai_invocable"`
	AIAutoApprove     bool           `json:"ai_auto_approve"`
	LiveVersionNumber *int           `json:"live_version_number"`
}

// readAutomation reads the automation as userId; the zero value when unreadable.
func readAutomation(accountId, userId, id string) savedAutomation {
	if accountId == "" || userId == "" {
		return savedAutomation{}
	}
	log := slog.With("account_id", accountId, "workflow_id", id)
	tenantId, err := resolveTenantForAccount(accountId)
	if err != nil || tenantId == "" {
		log.Warn("workflow: tenant for the approval card not resolved, showing the automation's id", "error", err)
		return savedAutomation{}
	}
	// Bounded: the shared client has no timeout, and the card waits on this read.
	reqCtx, cancel := context.WithTimeout(context.Background(), automationNameTimeout)
	defer cancel()
	raw, err := DoRunbookRequestWithContext(reqCtx, "GET", "workflows/"+url.PathEscape(id), nil, accountId, tenantId, userId)
	if err != nil {
		log.Warn("workflow: automation name for the approval card not read, showing its id", "error", err)
		return savedAutomation{}
	}
	var workflow savedAutomation
	if err := json.Unmarshal(raw, &workflow); err != nil {
		log.Warn("workflow: automation for the approval card not decoded, showing its id", "error", err)
		return savedAutomation{}
	}
	workflow.Name = strings.TrimSpace(workflow.Name)
	return workflow
}
func (t WorkflowResumeTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type:       core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{"id": {Type: core.ToolSchemaTypeString, Description: "The automation ID"}},
		Required:   []string{"id"},
	}
}
func (t WorkflowResumeTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, err := requireWorkflowID(input.Arguments)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	resp, err := DoRunbookRequest("POST", fmt.Sprintf("workflows/%s/resume", id), nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: withResumeNote(resp), Type: core.NBToolResponseTypeJson}, nil
}

// resumeNote travels with every resume result. Resuming only switches an
// automation's triggers back on, and without saying so a resume was reported
// as a run, with an execution id and per-step results that no tool returned.
const resumeNote = "The automation is now ACTIVE. Resuming does not run it: no execution was created and there is no execution ID or result."

// withResumeNote returns the resume result with resumeNote beside it. A body
// that is not JSON is kept as a string.
func withResumeNote(raw []byte) string {
	out := map[string]any{"note": resumeNote}
	var parsed any
	if err := common.UnmarshalJson(raw, &parsed); err == nil {
		out["result"] = parsed
	} else {
		out["result"] = string(raw)
	}
	b, err := marshalNoHTMLEscape(out, "")
	if err != nil {
		return string(raw)
	}
	return string(b)
}

// WorkflowDeleteTool — delete an automation and its versions (delete).
type WorkflowDeleteTool struct{}

func (t WorkflowDeleteTool) Name() string             { return ToolWorkflowDelete }
func (t WorkflowDeleteTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowDeleteTool) Description() string {
	return "Permanently deletes an automation and all its version history. Arg: id (string, required). Destructive — requires explicit user confirmation."
}
func (t WorkflowDeleteTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeDelete, nil
}
func (t WorkflowDeleteTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type:       core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{"id": {Type: core.ToolSchemaTypeString, Description: "The automation ID"}},
		Required:   []string{"id"},
	}
}
func (t WorkflowDeleteTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, err := requireWorkflowID(input.Arguments)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	resp, err := DoRunbookRequest("DELETE", fmt.Sprintf("workflows/%s", id), nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// --- Workflow Execution Control & Advanced Tools (Phase 4) ---

// WorkflowExecutionCancelTool — cancel a running execution (delete; stops a live run).
type WorkflowExecutionCancelTool struct {
	// accountId is the conversation's account; Call cancels on the one a call
	// names (account_id), else this one.
	accountId string
}

// RequestedAccountID is the other account a cancel names, so its approval,
// write-access check and card are that account's.
func (t WorkflowExecutionCancelTool) RequestedAccountID(toolInput string) string {
	return requestedWorkflowAccount(confirmationArgs(toolInput), t.accountId)
}

func (t WorkflowExecutionCancelTool) Name() string             { return ToolWorkflowExecutionCancel }
func (t WorkflowExecutionCancelTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowExecutionCancelTool) Description() string {
	return "Cancels a running automation execution. Args: id (string, required), execution_id (string, required), account_id (string, optional: when the automation is in another account). Requires user approval (stops a live run)."
}
func (t WorkflowExecutionCancelTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeDelete, nil
}
func (t WorkflowExecutionCancelTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"id":               {Type: core.ToolSchemaTypeString, Description: "The automation ID"},
			"execution_id":     {Type: core.ToolSchemaTypeString, Description: "The execution ID to cancel"},
			workflowAccountArg: workflowAccountSchemaProperty(),
		},
		Required: []string{"id", "execution_id"},
	}
}
func (t WorkflowExecutionCancelTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	id, err := requireWorkflowID(input.Arguments)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	execId, ok := input.Arguments["execution_id"].(string)
	if !ok || execId == "" {
		return core.NBToolResponse{}, errors.New("execution_id is required")
	}
	accountId, err := workflowCallAccount(ctx, input)
	if err != nil {
		return core.NBToolResponse{}, err
	}
	resp, err := DoRunbookRequest("POST", fmt.Sprintf("workflows/%s/executions/%s/cancel", id, execId), nil, accountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return ranOnWorkflowAccount(core.NBToolResponse{}, ctx, accountId), err
	}
	return ranOnWorkflowAccount(core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, ctx, accountId), nil
}

// WorkflowTaskExecuteTool — run a single task type in isolation for testing (create).
type WorkflowTaskExecuteTool struct{}

func (t WorkflowTaskExecuteTool) Name() string             { return ToolWorkflowTaskExecute }
func (t WorkflowTaskExecuteTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowTaskExecuteTool) Description() string {
	return "Executes a single task type in isolation (outside a workflow) for testing. Args: task_type (string, required), params (object). Executes real task logic — requires user approval."
}
func (t WorkflowTaskExecuteTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeCreate, nil
}
func (t WorkflowTaskExecuteTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"task_type": {Type: core.ToolSchemaTypeString, Description: "The task type to execute (e.g. core.print)"},
			"params":    {Type: core.ToolSchemaTypeObject, Description: "Task-specific parameters"},
		},
		Required: []string{"task_type"},
	}
}
func (t WorkflowTaskExecuteTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	taskType, ok := input.Arguments["task_type"].(string)
	if !ok || taskType == "" {
		return core.NBToolResponse{}, errors.New("task_type is required")
	}
	params := input.Arguments["params"]
	if params == nil {
		params = map[string]any{}
	}
	resp, err := DoRunbookRequest("POST", fmt.Sprintf("tasks/%s/execute", taskType), params, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

// WorkflowConfigDeleteTool — delete a config/secret (delete).
type WorkflowConfigDeleteTool struct{}

func (t WorkflowConfigDeleteTool) Name() string             { return ToolWorkflowConfigDelete }
func (t WorkflowConfigDeleteTool) GetType() core.NBToolType { return core.NBToolTypeTool }
func (t WorkflowConfigDeleteTool) Description() string {
	return "Deletes an automation config/secret by key. Arg: key (string, required). Requires user approval."
}
func (t WorkflowConfigDeleteTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeDelete, nil
}
func (t WorkflowConfigDeleteTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type:       core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{"key": {Type: core.ToolSchemaTypeString, Description: "The config key to delete"}},
		Required:   []string{"key"},
	}
}
func (t WorkflowConfigDeleteTool) Call(ctx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	key, ok := input.Arguments["key"].(string)
	if !ok || key == "" {
		return core.NBToolResponse{}, errors.New("key is required")
	}
	resp, err := DoRunbookRequest("DELETE", fmt.Sprintf("configs/%s", key), nil, ctx.AccountId, ctx.Ctx.GetSecurityContext().GetTenantId(), ctx.Ctx.GetSecurityContext().GetUserId())
	if err != nil {
		return core.NBToolResponse{}, err
	}
	return core.NBToolResponse{Data: string(resp), Type: core.NBToolResponseTypeJson}, nil
}

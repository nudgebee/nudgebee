package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/workflow"
	configSvc "nudgebee/runbook/services/config"
	"nudgebee/runbook/services/security"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

func (s *Server) handleAction(c *gin.Context) {
	var actionReq ActionRequest
	if err := c.ShouldBindJSON(&actionReq); err != nil {
		s.logger.Warn("invalid RPC request format", "error", err)
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{errors.New("invalid request format")}))
		return
	}

	sc, err := s.securityContextBuilder.BuildContextFromPayload(c.Request.Context(), c, &actionReq, s.tracer, s.meter, s.logger)
	if err != nil || sc == nil {
		if err != nil {
			s.logger.Error("failed to build security context for RPC", "error", err)
		}
		c.JSON(http.StatusUnauthorized, buildApiResponse(nil, []error{errors.New("unauthorized")}))
		return
	}

	args := actionReq.Input
	if input, ok := actionReq.Input["input"].(map[string]any); ok {
		args = input
	} else if arg, ok := actionReq.Input["arg1"].(map[string]any); ok {
		args = arg
	} else if arg, ok := actionReq.Input["request"].(map[string]any); ok {
		args = arg
	}

	switch actionReq.Action.Name {
	case "workflow_create":
		s.handleCreateWorkflow(c, sc, args)
	case "workflow_list":
		s.handleListWorkflows(c, sc, args)
	case "workflow_get":
		s.handleGetWorkflow(c, sc, args)
	case "workflow_get_account":
		s.handleGetWorkflowAccount(c, sc, args)
	case "workflow_update":
		s.handleUpdateWorkflow(c, sc, args)
	case "workflow_delete":
		s.handleDeleteWorkflow(c, sc, args)
	case "workflow_list_callers":
		s.handleListWorkflowCallers(c, sc, args)
	case "workflow_trigger", "workflow_execute":
		s.handleTriggerWorkflow(c, sc, args)
	case "workflow_retrigger_execution", "workflow_replay_execution":
		s.handleRetriggerWorkflowExecution(c, sc, args)
	case "workflow_list_executions":
		s.handleListWorkflowExecutions(c, sc, args)
	case "workflow_list_executions_for_event":
		s.handleListWorkflowExecutionsForEvent(c, sc, args)
	case "executions_list":
		s.handleListAccountExecutions(c, sc, args)
	case "executions_aggregate":
		s.handleAggregateExecutions(c, sc, args)
	case "workflow_get_execution":
		s.handleGetWorkflowExecution(c, sc, args)
	case "workflow_cancel_execution":
		s.handleCancelWorkflowExecution(c, sc, args)
	case "workflow_complete_approval":
		s.handleCompleteWorkflowApproval(c, sc, args)
	case "workflow_validate", "workflow_check":
		s.handleValidateWorkflow(c, sc, args)
	case "workflow_trigger_dryrun", "workflow_dryrun_execute":
		s.handleDryRunWorkflow(c, sc, args)
	case "workflow_check_trigger_match":
		s.handleCheckTriggerMatch(c, sc, args)
	case "workflow_list_taskdefinitions":
		s.handleListTasks(c, sc)
	case "workflow_trigger_task", "workflow_execute_task":
		s.handleExecuteTask(c, sc, args)
	case "workflow_pause":
		s.handlePauseWorkflow(c, sc, args)
	case "workflow_resume":
		s.handleResumeWorkflow(c, sc, args)
	case "config_save":
		s.handleSaveConfig(c, sc, args)
	case "config_get":
		s.handleGetConfig(c, sc, args)
	case "config_list":
		s.handleListConfigs(c, sc, args)
	case "config_delete":
		s.handleDeleteConfig(c, sc, args)
	case "workflow_list_templating_functions":
		s.handleListTemplatingFunctions(c, sc)
	case "auto_optimize_trigger":
		s.handleTriggerAutoOptimize(c, sc, args)
	case "workflow_get_count", "workflows_count":
		s.handleWorkflowCount(c, sc, args)
	case "workflow_get_execution_count", "workflows_count_executions":
		s.handleWorkflowExecutionCount(c, sc, args)
	case "workflow_list_template":
		s.handleListTemplates(c, sc, args)
	case "workflow_get_template":
		s.handleGetTemplate(c, sc, args)
	case "workflow_sync_templates":
		s.handleSyncTemplates(c, sc, args)
	case "workflow_list_mcp_tools":
		s.handleListMCPTools(c, sc, args)
	case "workflow_list_versions":
		s.handleListWorkflowVersions(c, sc, args)
	case "workflow_get_version":
		s.handleGetWorkflowVersion(c, sc, args)
	case "workflow_restore_version", "workflows_update_definition":
		s.handleRestoreWorkflowVersion(c, sc, args)
	case "workflows_publish_version", "workflows_create_version":
		s.handlePublishWorkflowVersion(c, sc, args)
	case "workflows_make_version_live", "workflows_update_live_version":
		s.handleMakeWorkflowVersionLive(c, sc, args)
	case "workflows_update_version_metadata":
		s.handleUpdateWorkflowVersionMetadata(c, sc, args)
	case "workflows_update_version_status":
		s.handleUpdateWorkflowVersionStatus(c, sc, args)
	case "workflows_list_ai_settings":
		s.handleListAIToolSettings(c, sc, args)
	case "workflows_update_ai_settings":
		s.handleUpdateAISettings(c, sc, args)
	case "workflows_check_approval_skip":
		s.handleCheckApprovalSkip(c, sc, args)
	case "workflows_update_approval_skip":
		s.handleUpdateApprovalSkip(c, sc, args)
	case "workflows_delete_version":
		s.handleDeleteWorkflowVersion(c, sc, args)
	default:
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("action '%s' not supported", actionReq.Action.Name)}))
	}
}

func (s *Server) handleTriggerAutoOptimize(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}

	// CanAccessAccount, not bare HasAccountAccess: a custom-role autooptimize:Execute
	// holder must be allowed here too, grant-aware like the other two call sites (#44285).
	if !sc.GetSecurityContext().CanAccessAccount(accountID, security.SecurityAccessTypeUpdate) {
		c.JSON(http.StatusUnauthorized, buildApiResponse(nil, []error{errors.New("unauthorized to trigger auto optimize")}))
		return
	}

	autoOptimizeID, ok := args["id"].(string)
	if !ok || autoOptimizeID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("id is required")}))
		return
	}

	aoID, err := uuid.Parse(autoOptimizeID)
	if err != nil {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("invalid auto optimize id")}))
		return
	}

	if err := s.optimizerService.ExecuteAutoOptimize(c.Request.Context(), aoID); err != nil {
		s.logger.Error("failed to trigger auto optimize via RPC", "error", err)
		handleServiceError(c, err, "failed to trigger auto optimize")
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "auto optimize triggered successfully"})
}

func (s *Server) handleCreateWorkflow(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}

	if _, ok := args["workflow"].(map[string]any); !ok {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow is required")}))
		return
	}

	var workflow model.Workflow
	if err := common.DecodeMapToStruct(args["workflow"].(map[string]any), &workflow); err != nil {
		s.logger.Warn("invalid workflow payload from RPC", "error", err)
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{errors.New("invalid workflow payload")}))
		return
	}

	if workflow.Definition.Version == "" {
		workflow.Definition.Version = "v1"
	}
	if err := model.ValidateWorkflow(workflow); err != nil {
		s.logger.Warn("invalid workflow definition from RPC", "error", err)
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("%s", formatValidationError(err))}))
		return
	}

	workflowID, token, err := s.workflowService.CreateWorkflow(sc, accountID, workflow)
	if err != nil {
		s.logger.Error("failed to create workflow via RPC", "error", err)
		handleServiceError(c, err, "failed to create workflow")
		return
	}

	responsePayload := gin.H{"id": workflowID}
	if token != "" {
		responsePayload["token"] = token
	}
	c.JSON(http.StatusOK, responsePayload)
}

func (s *Server) handleListWorkflows(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	// The Automations listing is tenant-level with an account filter (#35113):
	// no account means "every account this caller can read".
	accountIDs := parseAccountFilter(args)

	var search model.ListWorkflowRequest
	if name, ok := args["name"].(string); ok {
		search.Name = name
	}
	if status, ok := args["status"].(string); ok {
		search.Status = model.WorkflowStatus(status)
	}
	if lastExecStatus, ok := args["last_execution_status"].(string); ok {
		search.LastExecutionStatus = model.WorkflowExecutionStatus(lastExecStatus)
	}
	if triggerType, ok := args["type"].(string); ok {
		search.TriggerType = triggerType
	}
	if tagsStr, ok := args["tags"].(string); ok {
		tagsStr = strings.TrimSpace(tagsStr)
		if tagsStr != "" {
			tagsMap := map[string]string{}
			var simpleTags []string
			for _, tag := range strings.Split(tagsStr, ",") {
				tag = strings.TrimSpace(tag)
				if tag == "" {
					continue
				}
				if kv := strings.SplitN(tag, ":", 2); len(kv) == 2 {
					tagsMap[strings.TrimSpace(kv[0])] = strings.TrimSpace(kv[1])
				} else {
					simpleTags = append(simpleTags, tag)
				}
			}
			if len(tagsMap) > 0 {
				search.Tags = tagsMap
			}
			if len(simpleTags) > 0 {
				search.TagsText = simpleTags
			}
		}
	}
	if limit, ok := args["limit"].(float64); ok {
		search.Limit = int(limit)
	}
	if createdBy, ok := args["created_by"].(string); ok {
		search.CreatedBy = createdBy
	}
	// Accepts a real bool or the string form, since this filter is also reached
	// over REST query params where everything arrives as text.
	if aiInvocable, ok := args["ai_invocable"].(bool); ok {
		search.AIInvocable = &aiInvocable
	} else if raw, ok := args["ai_invocable"].(string); ok {
		if parsed, err := strconv.ParseBool(strings.TrimSpace(raw)); err == nil {
			search.AIInvocable = &parsed
		}
	}
	if nextPageToken, ok := args["next_page_token"].(string); ok {
		search.NextPageToken = nextPageToken
	}

	workflows, err := s.workflowService.ListWorkflows(sc, accountIDs, search)
	if err != nil {
		s.logger.Error("failed to list workflows via RPC", "error", err)
		handleServiceError(c, err, "failed to list workflows")
		return
	}

	c.JSON(http.StatusOK, workflows)
}

// handleListAIToolSettings lists the automations that are or could be offered
// to the AI assistant, across the caller's readable accounts, with whether each
// is offered right now.
func (s *Server) handleListAIToolSettings(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	resp, err := s.workflowService.ListAIToolSettings(sc, parseAccountFilter(args))
	if err != nil {
		s.logger.Error("failed to list automation AI settings via RPC", "error", err)
		handleServiceError(c, err, "failed to list automation AI settings")
		return
	}
	c.JSON(http.StatusOK, resp)
}

// handleUpdateAISettings sets an automation's two AI flags. Both are required,
// so an omitted flag is never read as "off".
func (s *Server) handleUpdateAISettings(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, _ := args["account_id"].(string)
	workflowID, _ := args["id"].(string)
	aiInvocable, invocableSet := args["ai_invocable"].(bool)
	aiAutoApprove, autoSet := args["ai_auto_approve"].(bool)
	if accountID == "" || workflowID == "" || !invocableSet || !autoSet {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{errors.New("account_id, id, ai_invocable and ai_auto_approve are required")}))
		return
	}
	updated, err := s.workflowService.UpdateAISettings(sc, accountID, workflowID, aiInvocable, aiAutoApprove)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{errors.New("workflow not found")}))
			return
		}
		s.logger.Error("failed to update automation AI settings via RPC", "workflowID", workflowID, "error", err)
		handleServiceError(c, err, "failed to update automation AI settings")
		return
	}
	c.JSON(http.StatusOK, updated)
}

// handleCheckApprovalSkip says whether an approval step may run without
// asking, counting its clean runs.
func (s *Server) handleCheckApprovalSkip(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, _ := args["account_id"].(string)
	workflowID, _ := args["id"].(string)
	taskID, _ := args["task_id"].(string)
	check, err := s.workflowService.CheckApprovalSkip(sc, accountID, workflowID, taskID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{errors.New("workflow not found")}))
			return
		}
		handleServiceError(c, err, "failed to check whether the step can run without approval")
		return
	}
	c.JSON(http.StatusOK, check)
}

// handleUpdateApprovalSkip marks an approval step to run without asking, or
// removes the mark. enabled is required, so an omitted flag never removes one.
func (s *Server) handleUpdateApprovalSkip(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, _ := args["account_id"].(string)
	workflowID, _ := args["id"].(string)
	taskID, _ := args["task_id"].(string)
	enabled, enabledSet := args["enabled"].(bool)
	undo, _ := args["undo"].(string)
	if !enabledSet {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{errors.New("account_id, id, task_id and enabled are required")}))
		return
	}
	skip, err := s.workflowService.UpdateApprovalSkip(sc, accountID, workflowID, taskID, enabled, undo)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{errors.New("workflow not found")}))
			return
		}
		s.logger.Error("failed to update approval skip via RPC", "workflowID", workflowID, "taskID", taskID, "error", err)
		handleServiceError(c, err, "failed to update whether the step runs without approval")
		return
	}
	c.JSON(http.StatusOK, skip)
}

// parseAccountFilter reads the optional account scope shared by the tenant-level
// listing actions. It accepts `account_ids` (the multi-select filter) and falls
// back to a single `account_id`, which every pre-#35113 caller — and the
// per-account deep links still scattered through the UI — sends. Empty means
// "no filter"; ResolveReadableAccounts turns that into the caller's full set.
func parseAccountFilter(args map[string]any) []string {
	if ids := parseStringSlice(args["account_ids"]); len(ids) > 0 {
		return ids
	}
	if accountID, ok := args["account_id"].(string); ok && accountID != "" {
		return []string{accountID}
	}
	return nil
}

// mergeEventIntoInputs tags a trigger's inputs with the event it was run
// against, using the same "event" input key the Nubi automation tool sets
// (llm/llm-server/tools/tool_workflow_automation.go). executor.go's
// initial-pass tagging reads inputs["event"]["id"] and upserts it as the
// nb_event_id search attribute, which is what listExecutionsForEvent queries
// — so this is the one place a trigger request needs to touch to show up in
// an event's automation history.
//
// A caller-supplied "event" input always wins: an automation the model or
// user explicitly points at a different event should not be silently
// re-pointed at the triggering page's event.
func mergeEventIntoInputs(inputs map[string]any, eventID string) map[string]any {
	if eventID == "" {
		return inputs
	}
	if inputs == nil {
		inputs = map[string]any{}
	}
	if _, exists := inputs["event"]; !exists {
		inputs["event"] = map[string]any{"id": eventID}
	}
	return inputs
}

func (s *Server) handleGetWorkflow(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}
	workflowID, ok := args["id"].(string)
	if !ok || workflowID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow id is required")}))
		return
	}

	wf, err := s.workflowService.GetWorkflow(sc, accountID, workflowID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{errors.New("workflow not found")}))
		} else {
			s.logger.Error("failed to get workflow via RPC", "workflowID", workflowID, "error", err)
			c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to get workflow"))
		}
		return
	}

	c.JSON(http.StatusOK, wf)
}

// handleGetWorkflowAccount answers which account a workflow belongs to, for a link
// with no account. Missing and not-readable both return 404 so ids don't leak across accounts.
func (s *Server) handleGetWorkflowAccount(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	workflowID, ok := args["id"].(string)
	if !ok || workflowID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow id is required")}))
		return
	}

	accountID, err := s.workflowService.GetWorkflowAccount(sc, workflowID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{errors.New("workflow not found")}))
		} else {
			s.logger.Error("failed to resolve workflow account via RPC", "workflowID", workflowID, "error", err)
			c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to get workflow"))
		}
		return
	}

	c.JSON(http.StatusOK, gin.H{"id": workflowID, "account_id": accountID})
}

func (s *Server) handleUpdateWorkflow(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}
	workflowID, ok := args["id"].(string)
	if !ok || workflowID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow id is required")}))
		return
	}

	if _, ok := args["workflow"].(map[string]any); !ok {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow is required")}))
		return
	}

	var workflow model.Workflow
	if err := common.DecodeMapToStruct(args["workflow"].(map[string]any), &workflow); err != nil {
		s.logger.Warn("invalid workflow payload from RPC", "error", err)
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{errors.New("invalid workflow payload")}))
		return
	}

	if err := model.ValidateWorkflow(workflow); err != nil {
		s.logger.Warn("invalid workflow definition from RPC", "error", err)
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("%s", formatValidationError(err))}))
		return
	}

	updatedWf, err := s.workflowService.UpdateWorkflow(sc, accountID, workflowID, workflow)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{errors.New("workflow not found")}))
		} else {
			s.logger.Error("failed to update workflow via RPC", "workflowID", workflowID, "error", err)
			handleServiceError(c, err, "failed to update workflow")
		}
		return
	}

	c.JSON(http.StatusOK, updatedWf)
}

func (s *Server) handleListWorkflowCallers(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}
	workflowID, ok := args["id"].(string)
	if !ok || workflowID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow id is required")}))
		return
	}

	resp, err := s.workflowService.ListWorkflowCallers(sc, accountID, workflowID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{errors.New("workflow not found")}))
		} else {
			s.logger.Error("failed to list workflow callers", "workflowID", workflowID, "error", err)
			handleServiceError(c, err, "failed to list workflow callers")
		}
		return
	}
	c.JSON(http.StatusOK, resp)
}

func (s *Server) handleDeleteWorkflow(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}
	workflowID, ok := args["id"].(string)
	if !ok || workflowID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow id is required")}))
		return
	}

	err := s.workflowService.DeleteWorkflow(sc, accountID, workflowID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{errors.New("workflow not found")}))
		} else {
			s.logger.Error("failed to delete workflow via RPC", "workflowID", workflowID, "error", err)
			c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to delete workflow"))
		}
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "workflow deleted successfully"})
}

func (s *Server) handleTriggerWorkflow(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}
	workflowID, ok := args["id"].(string)
	if !ok || workflowID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow id is required")}))
		return
	}

	var inputs map[string]any
	if i, ok := args["inputs"].(map[string]any); ok {
		inputs = i
	}

	// Tags the run with the event under investigation so it surfaces in that
	// event's automation history — read here, ahead of the trigger call, so
	// the tag is in place before the workflow's first search-attribute pass
	// runs (see mergeEventIntoInputs).
	eventID, hasEventID := args["event_id"].(string)
	// The event_id tags the run (it then shows in that event's automation
	// history), reaches the steps, and is written to event_resolution, which has
	// no tenant column: refuse, before anything runs, an event outside the
	// caller's tenant or in another account than the one the run is authorized
	// on.
	if hasEventID && eventID != "" {
		found, err := eventInRunAccount(sc.GetSecurityContext().GetTenantId(), accountID, eventID)
		if err != nil {
			s.logger.Error("failed to verify event for workflow trigger", "eventID", eventID, "workflowID", workflowID, "error", err)
			c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to verify event"))
			return
		}
		if !found {
			c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{errors.New("event not found")}))
			return
		}
	}
	inputs = mergeEventIntoInputs(inputs, eventID)

	// use_draft_definition routes the trigger to the draft-snapshot path
	// (canvas "Run current" button) instead of the live version. Event-
	// resolution callers below never set this flag.
	useDraft, _ := args["use_draft_definition"].(bool)

	var (
		we     string
		err    error
		callTy = "live"
	)
	if useDraft {
		callTy = "draft"
		we, err = s.workflowService.TriggerWorkflowFromDraft(sc, accountID, workflowID, inputs)
	} else {
		we, err = s.workflowService.ExecuteWorkflow(sc, accountID, workflowID, "manual", inputs)
	}
	if err != nil {
		s.logger.Error("failed to trigger workflow via RPC", "workflowID", workflowID, "mode", callTy, "error", err)
		handleServiceError(c, err, "failed to trigger workflow")
		return
	}

	// If triggered from an event context, create an event_resolution record to track this execution
	if hasEventID && eventID != "" {
		s.createWorkflowEventResolution(sc, accountID, eventID, workflowID, we)
	}

	c.JSON(http.StatusOK, gin.H{"id": workflowID, "execution_id": we})
}

func (s *Server) handleRetriggerWorkflowExecution(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}
	workflowID, ok := args["workflow_id"].(string)
	if !ok || workflowID == "" {
		workflowID, ok = args["id"].(string)
		if !ok || workflowID == "" {
			c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow_id is required")}))
			return
		}
	}
	executionID, ok := args["execution_id"].(string)
	if !ok || executionID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("execution_id is required")}))
		return
	}

	var inputs map[string]any
	if i, ok := args["inputs"].(map[string]any); ok {
		inputs = i
	}

	we, err := s.workflowService.RetriggerWorkflowExecution(sc, accountID, workflowID, executionID, inputs)
	if err != nil {
		s.logger.Error("failed to retrigger workflow via RPC", "workflowID", workflowID, "executionID", executionID, "error", err)
		c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to relay workflow"))
		return
	}

	c.JSON(http.StatusOK, gin.H{"id": workflowID, "execution_id": we})
}

func (s *Server) handleListWorkflowExecutions(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}
	workflowID, ok := args["id"].(string)
	if !ok || workflowID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow id is required")}))
		return
	}

	var request model.ListWorkflowExecutionRequest
	if limit, ok := args["limit"].(float64); ok {
		request.Limit = int(limit)
	}
	if nextPageToken, ok := args["next_page_token"].(string); ok {
		request.NextPageToken = nextPageToken
	}
	if status, ok := args["status"].(string); ok {
		request.Status = model.WorkflowExecutionStatus(status)
	}
	if triggerType, ok := args["type"].(string); ok {
		request.TriggerType = triggerType
	}
	if triggeredBy, ok := args["triggered_by"].(string); ok {
		request.TriggeredBy = triggeredBy
	}
	if orderBy, ok := args["order_by"].(string); ok {
		request.OrderBy = orderBy
	}
	if orderDir, ok := args["order_dir"].(string); ok {
		request.OrderDir = orderDir
	}

	executions, err := s.workflowService.ListWorkflowExecutions(sc, accountID, workflowID, request)
	if err != nil {
		s.logger.Error("failed to list workflow executions via RPC", "workflowID", workflowID, "error", err)
		c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to list workflow executions"))
		return
	}

	c.JSON(http.StatusOK, executions)
}

func (s *Server) handleListWorkflowExecutionsForEvent(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}
	eventID, ok := args["event_id"].(string)
	if !ok || eventID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("event_id is required")}))
		return
	}

	executions, err := s.workflowService.ListWorkflowExecutionsForEvent(sc, accountID, eventID)
	if err != nil {
		s.logger.Error("failed to list workflow executions for event via RPC", "eventID", eventID, "error", err)
		c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to list workflow executions for event"))
		return
	}

	c.JSON(http.StatusOK, executions)
}

func (s *Server) handleGetWorkflowExecution(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}
	workflowID, ok := args["workflow_id"].(string)
	if !ok || workflowID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow_id is required")}))
		return
	}
	runID, ok := args["id"].(string)
	if !ok || runID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("id is required")}))
		return
	}

	details, err := s.workflowService.GetDetailedWorkflowExecution(sc, accountID, workflowID, runID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{errors.New("workflow execution or definition not found")}))
		} else {
			s.logger.Error("failed to get workflow execution details via RPC", "workflowID", workflowID, "runID", runID, "error", err)
			c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to get workflow execution"))
		}
		return
	}

	c.JSON(http.StatusOK, details)
}

func (s *Server) handleCancelWorkflowExecution(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}
	workflowID, ok := args["id"].(string)
	if !ok || workflowID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow id is required")}))
		return
	}
	runID, ok := args["execution_id"].(string)
	if !ok || runID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("execution_id is required")}))
		return
	}

	err := s.workflowService.CancelWorkflowExecution(sc, accountID, workflowID, runID)
	if err != nil {
		var commonErr common.Error
		if (errors.As(err, &commonErr) && commonErr.Code == 404) || errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{errors.New("workflow execution not found")}))
		} else {
			s.logger.Error("failed to cancel workflow execution via RPC", "workflowID", workflowID, "runID", runID, "error", err)
			c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to cancel workflow execution"))
		}
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "workflow execution canceled successfully"})
}

func (s *Server) handleCompleteWorkflowApproval(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	// A chat approval card carries the approval token instead of the run's ids.
	if token, _ := args["token"].(string); token != "" {
		status, _ := args["status"].(string)
		err := s.workflowService.CompleteApprovalTaskByToken(sc, token, status)
		s.respondToApproval(c, err, http.StatusInternalServerError, "by", "token")
		return
	}

	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}
	workflowID, ok := args["workflow_id"].(string)
	if !ok || workflowID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow_id is required")}))
		return
	}
	executionID, ok := args["execution_id"].(string)
	if !ok || executionID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("execution_id is required")}))
		return
	}
	taskID, ok := args["task_id"].(string)
	if !ok || taskID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("task_id is required")}))
		return
	}
	status, ok := args["status"].(string)
	if !ok || status == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("status is required")}))
		return
	}
	comments, _ := args["comments"].(string)

	err := s.workflowService.CompleteApprovalTaskFromUI(sc, accountID, workflowID, executionID, taskID, status, comments)
	s.respondToApproval(c, err, http.StatusBadRequest, "workflowID", workflowID, "executionID", executionID, "taskID", taskID)
}

func (s *Server) respondToApproval(c *gin.Context, err error, internalStatus int, logArgs ...any) {
	if err != nil {
		var commonErr common.Error
		if errors.As(err, &commonErr) {
			s.logger.Warn("failed to complete approval via RPC", append(logArgs, "error", err)...)
			c.JSON(commonErr.Code, ApiResponse{Errors: []ApiResponseError{{Message: commonErr.Message, Code: commonErr.Reason}}})
			return
		}
		s.logger.Error("failed to complete approval via RPC", append(logArgs, "error", err)...)
		c.JSON(internalStatus, common.ErrorActionInternal("failed to complete approval"))
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "approval recorded"})
}

func (s *Server) handleValidateWorkflow(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	if _, ok := args["workflow"].(map[string]any); !ok {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow is required")}))
		return
	}

	var workflow model.Workflow
	if err := common.DecodeMapToStruct(args["workflow"].(map[string]any), &workflow); err != nil {
		s.logger.Warn("invalid workflow payload for validation from RPC", "error", err)
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{errors.New("invalid workflow payload")}))
		return
	}

	if workflow.Definition.Version == "" {
		workflow.Definition.Version = "v1"
	}

	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}

	if err := s.workflowService.ValidateWorkflow(sc, accountID, workflow); err != nil {
		s.logger.Warn("workflow validation failed from RPC", "error", err)
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("%s", formatValidationError(err))}))
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "workflow definition is valid"})
}

func (s *Server) handleDryRunWorkflow(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusOK, gin.H{"status": "FAILED", "error": "account_id is required"})
		return
	}

	var req model.DryRunWorkflowRequest
	if err := common.DecodeMapToStruct(args, &req); err != nil {
		s.logger.Warn("invalid dry-run request from RPC", "error", err)
		c.JSON(http.StatusOK, gin.H{"status": "FAILED", "error": "invalid dry-run request payload"})
		return
	}

	if req.Definition.Version == "" {
		req.Definition.Version = "v1"
	}

	dryRunID, executionID, err := s.workflowService.DryRunWorkflowAsync(sc, accountID, req)
	if err != nil {
		s.logger.Error("failed to start dry-run workflow via RPC", "error", err)
		c.JSON(http.StatusOK, gin.H{"status": "FAILED", "error": err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":       "RUNNING",
		"dryrun_id":    dryRunID,
		"execution_id": executionID,
	})
}

// handleCheckTriggerMatch answers "would this event fire this trigger?" for the
// automation builder's trigger simulator. Read-only, and the trigger comes from
// the request because the user is usually still editing it.
func (s *Server) handleCheckTriggerMatch(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}

	var req model.CheckTriggerMatchRequest
	if err := common.DecodeMapToStruct(args, &req); err != nil {
		s.logger.Warn("invalid trigger-match request from RPC", "error", err)
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{errors.New("invalid trigger match request payload")}))
		return
	}

	resp, err := s.workflowService.CheckTriggerMatch(sc, accountID, req)
	if err != nil {
		s.logger.Warn("trigger match check failed from RPC", "error", err)
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{err}))
		return
	}

	c.JSON(http.StatusOK, resp)
}

func (s *Server) handleListTasks(c *gin.Context, sc *security.RequestContext) {
	tasks := s.workflowService.ListAllTasks(sc)
	c.JSON(http.StatusOK, tasks)
}

func (s *Server) handleExecuteTask(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	taskType, ok := args["task_type"].(string)
	if !ok || taskType == "" {
		c.JSON(http.StatusOK, gin.H{"status": "FAILED", "error": "task_type is required", "result": nil})
		return
	}

	var params map[string]any
	if p, ok := args["params"].(map[string]any); ok {
		params = p
	}

	// account_id may be supplied as the top-level RPC action arg or as a
	// task param. The task param wins when both are present and is the only
	// required source — callers that already select an account in the form
	// (e.g. observability.metrics) need not duplicate it on the outer arg.
	accountID, _ := args["account_id"].(string)
	if v, ok := params["account_id"].(string); ok && v != "" {
		accountID = v
	}
	if accountID == "" {
		c.JSON(http.StatusOK, gin.H{"status": "FAILED", "error": "account_id is required", "result": nil})
		return
	}

	result, err := s.workflowService.ExecuteTask(sc, accountID, taskType, params)
	if err != nil {
		s.logger.Error("failed to execute task via RPC", "taskType", taskType, "error", err)
		c.JSON(http.StatusOK, gin.H{"status": "FAILED", "error": err.Error(), "result": nil})
		return
	}

	c.JSON(http.StatusOK, gin.H{"status": "COMPLETED", "result": result})
}

func (s *Server) handleListMCPTools(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}

	var params map[string]any
	if p, ok := args["params"].(map[string]any); ok {
		params = p
	}

	result, err := s.workflowService.ListMCPTools(sc, accountID, params)
	if err != nil {
		s.logger.Error("failed to list MCP tools", "error", err)
		c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to list MCP tools"))
		return
	}

	c.JSON(http.StatusOK, result)
}

func (s *Server) handlePauseWorkflow(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}
	workflowID, ok := args["id"].(string)
	if !ok || workflowID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow id is required")}))
		return
	}

	err := s.workflowService.PauseWorkflow(sc, accountID, workflowID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{errors.New("workflow not found")}))
		} else {
			s.logger.Error("failed to pause workflow via RPC", "workflowID", workflowID, "error", err)
			c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to pause workflow"))
		}
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "workflow paused successfully"})

}

func (s *Server) handleResumeWorkflow(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}
	workflowID, ok := args["id"].(string)
	if !ok || workflowID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("workflow id is required")}))
		return
	}

	err := s.workflowService.ResumeWorkflow(sc, accountID, workflowID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{errors.New("workflow not found")}))
		} else {
			s.logger.Error("failed to resume workflow via RPC", "workflowID", workflowID, "error", err)
			c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to resume workflow"))
		}
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "workflow resumed successfully"})

}

func (s *Server) handleSaveConfig(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, _ := args["account_id"].(string)

	if _, ok := args["config"].(map[string]any); !ok {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("config is required")}))
		return
	}

	var config model.Config
	if err := common.DecodeMapToStruct(args["config"].(map[string]any), &config); err != nil {
		s.logger.Warn("invalid config payload from RPC", "error", err)
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{errors.New("invalid config payload")}))
		return
	}

	// Empty account_id means tenant-level (config.AccountID nil), otherwise the
	// write is scoped to that account. configAccountScope resolves both the scope
	// and the write verdict, and accepts a dynamic-RBAC config:Write grant on top
	// of the built-in tenant/account write roles — the same rule the get/list/
	// delete handlers already use. This handler used to run its own role-only
	// check, so a pure config:Write holder was 401'd here after the read path had
	// already served them the rows they were editing.
	scopedAccountID, _, hasWrite := configAccountScope(sc, args)
	if !hasWrite {
		if accountID == "" {
			c.JSON(http.StatusUnauthorized, buildApiResponse(nil, []error{errors.New("unauthorized to save tenant-level config")}))
		} else {
			c.JSON(http.StatusUnauthorized, buildApiResponse(nil, []error{errors.New("unauthorized to save config")}))
		}
		return
	}
	config.AccountID = scopedAccountID

	config.TenantID = sc.GetSecurityContext().GetTenantId()
	config.UpdatedBy = sc.GetSecurityContext().GetUserId()
	if config.CreatedBy == "" {
		config.CreatedBy = sc.GetSecurityContext().GetUserId()
	}

	id, err := s.configService.SaveConfig(c.Request.Context(), config)
	var commonErr common.Error
	if errors.As(err, &commonErr) {
		c.JSON(http.StatusBadRequest, common.ErrorActionBadRequest(commonErr.Message))
		return
	}
	if err != nil {
		s.logger.Error("failed to save config via RPC", "error", err)
		c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to save config"))
		return
	}

	c.JSON(http.StatusOK, gin.H{"id": id})
}

// configPermissionModule is the dynamic-RBAC module the config_* actions
// classify to (see app/src/lib/permissionCatalog.ts — `config_list` →
// `config:Read`). Keep in lockstep with that classifier.
const configPermissionModule = "config"

// canReadTenantConfigs reports whether the caller may see tenant-scoped config
// rows: a built-in tenant read role, or a tenant-global `config:Read` custom
// grant (`config:Write` implies read). Account-scoped grants are deliberately
// not consulted — a tenant-scoped row belongs to no account.
func canReadTenantConfigs(sc *security.RequestContext) bool {
	return sc.GetSecurityContext().HasTenantAccess(security.SecurityAccessTypeRead) ||
		sc.GetSecurityContext().HasPermission(configPermissionModule, "Read") ||
		sc.GetSecurityContext().HasPermission(configPermissionModule, "Write")
}

// canWriteTenantConfigs reports whether the caller may edit tenant-scoped config
// rows: the built-in tenant update role or a tenant-global `config:Write` grant.
func canWriteTenantConfigs(sc *security.RequestContext) bool {
	return sc.GetSecurityContext().HasTenantAccess(security.SecurityAccessTypeUpdate) ||
		sc.GetSecurityContext().HasPermission(configPermissionModule, "Write")
}

// requestedDecrypt reads the optional decrypt arg (default false: masked).
func requestedDecrypt(args map[string]any) bool {
	d, _ := args["decrypt"].(bool)
	return d
}

// maskTenantSecretUnlessWriter re-masks a decrypted tenant-scoped secret for a
// caller who may write configs on the account but not on the tenant: the
// service merges tenant rows into account-scoped lookups, and only a tenant
// config writer may read tenant secrets in plaintext.
func maskTenantSecretUnlessWriter(sc *security.RequestContext, cfg *model.Config) {
	if cfg.IsTenantScoped() && cfg.Type == model.ConfigTypeSecret && !canWriteTenantConfigs(sc) {
		cfg.Value = configSvc.SecretMask
	}
}

// configAccountScope reads the optional account_id arg and returns:
//   - the *string to pass to ConfigService (nil when tenant-scoped)
//   - whether the caller is authorized to read at that scope
//   - whether the caller is authorized to write at that scope
//
// Both flags accept a dynamic-RBAC `config:<Class>` grant in addition to the
// built-in roles: a pure custom-role holder has no built-in tenant/account role,
// so the role checks alone would 401 a caller the gateway already admitted.
func configAccountScope(sc *security.RequestContext, args map[string]any) (*string, bool, bool) {
	accountID, _ := args["account_id"].(string)
	if accountID == "" {
		return nil, canReadTenantConfigs(sc), canWriteTenantConfigs(sc)
	}
	hasRead := sc.GetSecurityContext().CanReadAccountData(accountID, configPermissionModule)
	hasWrite := sc.GetSecurityContext().HasAccountAccess(accountID, security.SecurityAccessTypeUpdate) ||
		sc.GetSecurityContext().HasScopedPermission(accountID, configPermissionModule, "Write")
	acc := accountID
	return &acc, hasRead, hasWrite
}

func (s *Server) handleGetConfig(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, hasRead, hasWrite := configAccountScope(sc, args)
	if !hasRead {
		c.JSON(http.StatusUnauthorized, buildApiResponse(nil, []error{errors.New("unauthorized to get config")}))
		return
	}
	key, ok := args["key"].(string)
	if !ok || key == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("key is required")}))
		return
	}

	// Secrets come back in plaintext only to callers who may edit configs at
	// this scope; read-only callers asking for decrypt are refused.
	decrypt := requestedDecrypt(args)
	if decrypt && !hasWrite {
		c.JSON(http.StatusUnauthorized, buildApiResponse(nil, []error{errors.New("unauthorized to decrypt config")}))
		return
	}

	config, err := s.configService.GetConfig(c.Request.Context(), sc.GetSecurityContext().GetTenantId(), accountID, key, decrypt)
	if err != nil {
		s.logger.Error("failed to get config via RPC", "key", key, "error", err)
		c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to get config"))
		return
	}

	if config == nil {
		c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{fmt.Errorf("config not found")}))
		return
	}

	// Callers without tenant read access must never see tenant-scoped rows even
	// when querying via an account scope (the service merges tenant rows into
	// account-scoped lookups). Return 404 rather than 401 to avoid leaking key
	// existence.
	if config.IsTenantScoped() && !canReadTenantConfigs(sc) {
		c.JSON(http.StatusNotFound, buildApiResponse(nil, []error{fmt.Errorf("config not found")}))
		return
	}
	if decrypt {
		maskTenantSecretUnlessWriter(sc, config)
	}

	c.JSON(http.StatusOK, config)
}

func (s *Server) handleListConfigs(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, hasRead, hasWrite := configAccountScope(sc, args)
	if !hasRead {
		c.JSON(http.StatusUnauthorized, buildApiResponse(nil, []error{errors.New("unauthorized to list configs")}))
		return
	}
	// Secrets come back in plaintext only to callers who may edit configs at
	// this scope; read-only callers asking for decrypt are refused.
	decrypt := requestedDecrypt(args)
	if decrypt && !hasWrite {
		c.JSON(http.StatusUnauthorized, buildApiResponse(nil, []error{errors.New("unauthorized to decrypt configs")}))
		return
	}

	var labels map[string]string
	if labelsArg, ok := args["labels"].(map[string]any); ok {
		labels = make(map[string]string)
		for k, v := range labelsArg {
			if strVal, ok := v.(string); ok {
				labels[k] = strVal
			}
		}
	}

	var configs []model.Config
	var err error

	if decrypt {
		configs, err = s.configService.ListConfigsDecrypted(c.Request.Context(), sc.GetSecurityContext().GetTenantId(), accountID, labels)
	} else {
		configs, err = s.configService.ListConfigs(c.Request.Context(), sc.GetSecurityContext().GetTenantId(), accountID, labels)
	}

	if err != nil {
		s.logger.Error("failed to list configs via RPC", "error", err)
		c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to list configs"))
		return
	}

	// Callers without tenant read access must never see tenant-scoped rows.
	// The service merges tenant rows into account-scoped lookups for tenant
	// admins; strip them here for everyone else.
	if !canReadTenantConfigs(sc) {
		filtered := configs[:0]
		for _, cfg := range configs {
			if cfg.IsTenantScoped() {
				continue
			}
			filtered = append(filtered, cfg)
		}
		configs = filtered
	}
	if decrypt {
		for i := range configs {
			maskTenantSecretUnlessWriter(sc, &configs[i])
		}
	}

	c.JSON(http.StatusOK, configs)
}

func (s *Server) handleDeleteConfig(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, _, hasWrite := configAccountScope(sc, args)
	if !hasWrite {
		c.JSON(http.StatusUnauthorized, buildApiResponse(nil, []error{errors.New("unauthorized to delete config")}))
		return
	}
	key, ok := args["key"].(string)
	if !ok || key == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("key is required")}))
		return
	}

	err := s.configService.DeleteConfig(c.Request.Context(), sc.GetSecurityContext().GetTenantId(), accountID, key)
	if err != nil {
		s.logger.Error("failed to delete config via RPC", "key", key, "error", err)
		c.JSON(http.StatusBadRequest, common.ErrorActionInternal("failed to delete config"))
		return
	}

	c.JSON(http.StatusOK, gin.H{"message": "config deleted successfully"})
}

func (s *Server) handleListTemplatingFunctions(c *gin.Context, sc *security.RequestContext) {
	filters, tests := workflow.GetTemplatingDocs()

	c.JSON(http.StatusOK, gin.H{
		"filters": filters,
		"tests":   tests,
	})
}

func (s *Server) handleWorkflowCount(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	req := model.WorkflowCountRequest{
		AccountIDs: parseAccountFilter(args),
	}

	if status, ok := args["status"].(string); ok && status != "" {
		req.Status = model.WorkflowStatus(status)
	}

	if triggerType, ok := args["trigger_type"].(string); ok && triggerType != "" {
		req.TriggerType = triggerType
	}

	response, err := s.workflowService.CountWorkflows(sc, req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			s.logger.Info("failed to count workflows via RPC: context canceled", "error", err)
		} else {
			s.logger.Error("failed to count workflows via RPC", "error", err)
		}
		handleServiceError(c, err, "failed to count workflows")
		return
	}

	c.JSON(http.StatusOK, response)
}

func (s *Server) handleWorkflowExecutionCount(c *gin.Context, sc *security.RequestContext, args map[string]any) {
	accountID, ok := args["account_id"].(string)
	if !ok || accountID == "" {
		c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("account_id is required")}))
		return
	}

	req := model.WorkflowExecutionCountRequest{
		AccountID: accountID,
	}

	if status, ok := args["status"].(string); ok && status != "" {
		req.Status = model.WorkflowExecutionStatus(status)
	}

	if triggerType, ok := args["trigger_type"].(string); ok && triggerType != "" {
		req.TriggerType = triggerType
	}

	if workflowID, ok := args["workflow_id"].(string); ok && workflowID != "" {
		req.WorkflowID = workflowID
	}

	if startDateStr, ok := args["start_date"].(string); ok && startDateStr != "" {
		t, err := parseTimestamp(startDateStr)
		if err != nil {
			c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("invalid start_date format: %v", err)}))
			return
		}
		req.StartDate = &t
	}

	if endDateStr, ok := args["end_date"].(string); ok && endDateStr != "" {
		t, err := parseTimestamp(endDateStr)
		if err != nil {
			c.JSON(http.StatusBadRequest, buildApiResponse(nil, []error{fmt.Errorf("invalid end_date format: %v", err)}))
			return
		}
		req.EndDate = &t
	}

	response, err := s.workflowService.CountWorkflowExecutions(sc, req)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			s.logger.Info("failed to count workflow executions via RPC: context canceled", "error", err)
		} else {
			s.logger.Error("failed to count workflow executions via RPC", "error", err)
		}
		handleServiceError(c, err, "failed to count workflow executions")
		return
	}

	c.JSON(http.StatusOK, response)
}

// parseTimestamp parses a timestamp string in various formats
func parseTimestamp(s string) (time.Time, error) {
	// Try RFC3339 first
	t, err := time.Parse(time.RFC3339, s)
	if err == nil {
		return t, nil
	}

	// Try without timezone
	t, err = time.Parse("2006-01-02T15:04:05", s)
	if err == nil {
		return t, nil
	}

	// Try date only
	t, err = time.Parse("2006-01-02", s)
	if err == nil {
		return t, nil
	}

	return time.Time{}, fmt.Errorf("unable to parse timestamp: %s", s)
}

// eventInRunAccount reports whether a run on accountID may carry the event. A
// variable so tests can stub the metastore lookup.
var eventInRunAccount = func(tenantID, accountID, eventID string) (bool, error) {
	db, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return false, err
	}
	return eventExistsInAccount(db.Db.DB, tenantID, accountID, eventID)
}

// eventExistsInAccount looks the event up by id within the tenant, in accountID
// or in no account (a tenant-level event belongs to none, and stays linkable as
// before). A malformed id is "not found", not a query error.
func eventExistsInAccount(db *sql.DB, tenantID, accountID, eventID string) (bool, error) {
	if _, err := uuid.Parse(eventID); err != nil {
		return false, nil
	}
	if _, err := uuid.Parse(accountID); err != nil {
		return false, nil
	}
	var exists bool
	err := db.QueryRow(`SELECT EXISTS (SELECT 1 FROM events WHERE id = $1::uuid AND tenant = $2::uuid
		AND (cloud_account_id = $3::uuid OR cloud_account_id IS NULL))`, eventID, tenantID, accountID).Scan(&exists)
	return exists, err
}

// createWorkflowEventResolution creates an event_resolution record linking a workflow execution to an event.
// This is a best-effort operation — failures are logged but don't block the trigger response.
func (s *Server) createWorkflowEventResolution(sc *security.RequestContext, accountID, eventID, workflowID, runID string) {
	db, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		s.logger.Error("failed to get DB for event resolution", "error", err)
		return
	}

	typeRefID := workflowID + ":" + runID
	resolverID := sc.GetSecurityContext().GetUserId()

	linked, err := insertWorkflowEventResolution(db.Db, sc.GetSecurityContext().GetTenantId(), accountID, eventID, typeRefID, resolverID)
	if err != nil {
		s.logger.Error("failed to create workflow event resolution", "eventID", eventID, "workflowID", workflowID, "error", err)
		return
	}
	if !linked {
		s.logger.Warn("event is not in the run's account; no event resolution recorded", "eventID", eventID, "accountID", accountID, "workflowID", workflowID)
	}
}

// insertWorkflowEventResolution writes the row only for an event of tenantID in
// accountID, the account the run was authorized on, or in no account, as
// eventExistsInAccount checked before the run: the event id comes from the
// request. Reports whether a row was written.
func insertWorkflowEventResolution(db interface {
	Exec(query string, args ...any) (sql.Result, error)
}, tenantID, accountID, eventID, typeRefID, resolverID string) (bool, error) {
	res, err := db.Exec(`
		INSERT INTO event_resolution (id, event_id, type, status, type_reference_id, resolver_type, resolver_id, created_at, updated_at)
		SELECT gen_random_uuid(), e.id, 'WorkflowExecution', 'InProgress', $2, 'User', $3, now(), now()
		FROM events e
		WHERE e.id = $1 AND e.tenant = $4 AND (e.cloud_account_id = $5 OR e.cloud_account_id IS NULL)`,
		eventID, typeRefID, resolverID, tenantID, accountID)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

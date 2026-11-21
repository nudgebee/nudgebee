package workflow

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/runbook/common"
	"nudgebee/runbook/config"
	"nudgebee/runbook/internal/events"
	"nudgebee/runbook/internal/logsafe"
	"nudgebee/runbook/internal/model" // Updated import
	"nudgebee/runbook/internal/storage"
	"nudgebee/runbook/internal/tasks"
	aiTasks "nudgebee/runbook/internal/tasks/ai"
	eventTasks "nudgebee/runbook/internal/tasks/events"
	"nudgebee/runbook/internal/tasks/types"
	"nudgebee/runbook/services/audit"
	"nudgebee/runbook/services/cloud"
	configSvc "nudgebee/runbook/services/config"
	"nudgebee/runbook/services/integrations"
	"nudgebee/runbook/services/security"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"
	"google.golang.org/protobuf/types/known/timestamppb"
	jsonata "nudgebee/runbook/internal/jsonata"
)

type WorkflowService interface {
	CreateWorkflow(ctx *security.RequestContext, accountId string, wf model.Workflow) (string, string, error)
	ExecuteWorkflow(ctx *security.RequestContext, accountId, id string, triggerType model.WorkflowTrigger, inputs map[string]any) (string, error)
	TriggerWorkflowFromDraft(ctx *security.RequestContext, accountId, id string, inputs map[string]any) (string, error)
	RetriggerWorkflowExecution(ctx *security.RequestContext, accountId, workflowId, executionId string, inputs map[string]any) (string, error)
	ListWorkflows(ctx *security.RequestContext, accountIds []string, request model.ListWorkflowRequest) (model.ListWorkflowResponse, error)
	SearchAIInvocableWorkflows(ctx *security.RequestContext, accountId, query string, limit int) (model.AIWorkflowSearchResponse, error)
	SearchAIInvocableWorkflowsInOtherAccounts(ctx *security.RequestContext, excludeAccountId, query string, limit int) (model.AIWorkflowSearchResponse, error)
	ListAIToolSettings(ctx *security.RequestContext, accountIds []string) (model.ListAIToolSettingsResponse, error)
	UpdateAISettings(ctx *security.RequestContext, accountId, id string, aiInvocable, aiAutoApprove bool) (model.AIToolSetting, error)
	CheckApprovalSkip(ctx *security.RequestContext, accountId, id, taskId string) (model.ApprovalSkipCheck, error)
	UpdateApprovalSkip(ctx *security.RequestContext, accountId, id, taskId string, enabled bool, undo string) (*model.ApprovalSkip, error)
	GetWorkflow(ctx *security.RequestContext, accountId, id string) (*model.Workflow, error)
	GetWorkflowAccount(ctx *security.RequestContext, id string) (string, error)
	UpdateWorkflow(ctx *security.RequestContext, accountId, id string, workflow model.Workflow) (model.Workflow, error)
	DeleteWorkflow(ctx *security.RequestContext, accountId, id string) error
	ListWorkflowCallers(ctx *security.RequestContext, accountId, id string) (model.ListWorkflowCallersResponse, error)
	UpdateWorkflowStatus(ctx *security.RequestContext, accountId, id string, status model.WorkflowStatus) error
	ListWorkflowExecutions(ctx *security.RequestContext, accountId, workflowId string, request model.ListWorkflowExecutionRequest) (model.ListWorkflowExecutionResponse, error)
	ListWorkflowExecutionsForEvent(ctx *security.RequestContext, accountId, eventId string) (model.ListWorkflowExecutionResponse, error)
	GetDetailedWorkflowExecution(ctx *security.RequestContext, accountId, workflowId, executionId string) (*model.WorkflowExecutionDetails, error)
	UpdateWorkflowExecution(ctx *security.RequestContext, accountId, workflowId, executionId string, inputs map[string]any) error
	CompleteApprovalTask(ctx *security.RequestContext, token, status string, result any) error
	CompleteApprovalTaskFromLink(ctx *security.RequestContext, token, status, approverEmail string, result any) error
	CompleteApprovalTaskFromUI(ctx *security.RequestContext, accountID, workflowID, executionID, taskID, status, comments string) error
	CompleteApprovalTaskByToken(ctx *security.RequestContext, token, status string) error
	CancelWorkflowExecution(ctx *security.RequestContext, accountId, workflowId, executionId string) error
	PauseWorkflow(ctx *security.RequestContext, accountId, id string) error
	ResumeWorkflow(ctx *security.RequestContext, accountId, id string) error
	ListAllTasks(ctx *security.RequestContext) model.ListTaskDefinitionResponse
	ExecuteTask(ctx *security.RequestContext, accountId, taskType string, params map[string]any) (any, error)
	ListMCPTools(ctx *security.RequestContext, accountId string, params map[string]any) (any, error)
	ValidateWorkflow(ctx *security.RequestContext, accountId string, wf model.Workflow) error
	GetWorkflowState(ctx *security.RequestContext, accountId, id string) ([]model.WorkflowStateItem, error)
	DryRunWorkflow(ctx *security.RequestContext, accountId string, request model.DryRunWorkflowRequest) (model.DryRunWorkflowResponse, error)
	DryRunWorkflowAsync(ctx *security.RequestContext, accountId string, request model.DryRunWorkflowRequest) (string, string, error)
	CheckTriggerMatch(ctx *security.RequestContext, accountId string, request model.CheckTriggerMatchRequest) (model.CheckTriggerMatchResponse, error)
	CountWorkflows(ctx *security.RequestContext, req model.WorkflowCountRequest) (model.WorkflowCountResponse, error)
	CountWorkflowExecutions(ctx *security.RequestContext, req model.WorkflowExecutionCountRequest) (model.WorkflowExecutionCountResponse, error)
	// Cross-automation execution dashboard (see execution_dashboard.go)
	ListAccountExecutions(ctx *security.RequestContext, req model.ListAccountExecutionsRequest) (model.ListAccountExecutionsResponse, error)
	AggregateExecutions(ctx *security.RequestContext, req model.AggregateExecutionsRequest) (model.AggregateExecutionsResponse, error)
	// Template operations (type=system uses global store, type=user reserved for future)
	ListTemplates(ctx *security.RequestContext, request model.ListWorkflowTemplateRequest) (model.ListWorkflowTemplateResponse, error)
	GetTemplate(ctx *security.RequestContext, id string) (*model.WorkflowTemplate, error)
	// FanOutWebhookEvent dispatches a webhook payload to every active workflow whose
	// webhook trigger subscribes to the integration name. Each subscriber's trigger
	// filter is evaluated independently; only matching ones execute.
	FanOutWebhookEvent(ctx *security.RequestContext, integrationName string, payload []byte) (FanOutResult, error)
	// Version history operations.
	ListWorkflowVersions(ctx *security.RequestContext, accountId, id string) ([]model.WorkflowVersion, error)
	GetWorkflowVersion(ctx *security.RequestContext, accountId, id string, versionNumber int) (*model.WorkflowVersion, error)
	RestoreWorkflowVersion(ctx *security.RequestContext, accountId, id string, versionNumber int) (model.Workflow, error)
	PublishWorkflow(ctx *security.RequestContext, accountId, id string, name, description *string, setLive bool, status model.WorkflowStatus) (*model.WorkflowVersion, error)
	UpdateWorkflowVersionStatus(ctx *security.RequestContext, accountId, id string, versionNumber int, status model.WorkflowStatus) (*model.WorkflowVersion, error)
	SetLiveWorkflowVersion(ctx *security.RequestContext, accountId, id string, versionNumber int) (*model.Workflow, error)
	UpdateWorkflowVersionMetadata(ctx *security.RequestContext, accountId, id string, versionNumber int, name, description *string) (*model.WorkflowVersion, error)
	DeleteWorkflowVersion(ctx *security.RequestContext, accountId, id string, versionNumber int) error
}

// FanOutResult summarizes a webhook fan-out dispatch — one entry per subscriber
// workflow, with a status of "fired", "filtered" (filter returned non-true),
// "skipped" (auth/state mismatch), or "failed".
type FanOutResult struct {
	Subscribers []FanOutSubscriberResult `json:"subscribers"`
	Fired       int                      `json:"fired"`
	Filtered    int                      `json:"filtered"`
	Skipped     int                      `json:"skipped"`
	Failed      int                      `json:"failed"`
}

// FanOutSubscriberResult describes one workflow's outcome during fan-out.
type FanOutSubscriberResult struct {
	WorkflowID  string `json:"workflow_id"`
	AccountID   string `json:"account_id"`
	Status      string `json:"status"`
	ExecutionID string `json:"execution_id,omitempty"`
	Error       string `json:"error,omitempty"`
}

type Service struct {
	temporalClient   client.Client
	store            model.WorkflowStore // Use model.WorkflowStore
	templateStore    model.WorkflowTemplateStore
	dataConverter    converter.DataConverter
	taskRegistry     *tasks.TaskRegistry
	workflowExecutor *WorkflowExecutor
	configService    configSvc.ConfigService
	// runGate decides runs of automations bound to an agent; nil (no extension
	// registered) refuses them all.
	runGate RunGate

	// Temporal namespace retention, read lazily and cached once known. It is
	// the hard ceiling on how far back the execution dashboard can look.
	retentionMu   sync.RWMutex
	retentionDays int
}

func NewService(temporalClient client.Client, store model.WorkflowStore, dataConverter converter.DataConverter, taskRegistry *tasks.TaskRegistry, workflowExecutor *WorkflowExecutor, configService configSvc.ConfigService, templateStore ...model.WorkflowTemplateStore) *Service {
	s := &Service{
		temporalClient:   temporalClient,
		store:            store,
		dataConverter:    dataConverter,
		taskRegistry:     taskRegistry,
		workflowExecutor: workflowExecutor,
		configService:    configService,
	}
	if len(templateStore) > 0 {
		s.templateStore = templateStore[0]
	}
	if runGateFactory != nil {
		s.runGate = runGateFactory(RunGateDeps{Store: store, TaskRegistry: taskRegistry, Workflows: s})
	}
	return s
}

// validateTaskTypes checks if all task types in a workflow definition are valid and their parameters conform to the task's schema.
func (s *Service) validateTaskTypes(ctx *security.RequestContext, accountID string, wf model.Workflow) error {
	knownTaskTypes := make(map[string]types.Task)
	for _, task := range s.taskRegistry.ListTasks() {
		knownTaskTypes[task.GetName()] = task
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()
	configValue := s.nonSecretConfigValues(ctx, accountID)

	validateHooks := func(hooks *model.Hooks, ownerID string) error {
		if hooks == nil {
			return nil
		}
		lists := map[string][]model.Action{
			"success": hooks.Success,
			"failure": hooks.Failure,
			"always":  hooks.Always,
		}
		for hookType, actions := range lists {
			for i, action := range actions {
				if action.Type == "" {
					return common.ErrorBadRequest(fmt.Sprintf("hook '%s[%d]' for '%s' has an empty type", hookType, i, ownerID))
				}
				taskImpl, ok := knownTaskTypes[action.Type]
				if !ok {
					return common.ErrorBadRequest(fmt.Sprintf("hook '%s[%d]' for '%s' has an unknown type '%s'", hookType, i, ownerID, action.Type))
				}
				if taskImpl.InputSchema() != nil {
					if err := taskImpl.InputSchema().Validate(action.Params); err != nil {
						return common.ErrorBadRequest(fmt.Sprintf("hook '%s[%d]' for '%s' parameters validation failed: %v", hookType, i, ownerID, err))
					}
					owner := fmt.Sprintf("hook '%s[%d]' for '%s'", hookType, i, ownerID)
					for paramName, prop := range taskImpl.InputSchema().Properties {
						if prop.Type != types.PropertyTypeTicket && prop.Type != types.PropertyTypeIntegration {
							continue
						}
						strVal, _ := action.Params[paramName].(string)
						if strVal == "" {
							continue
						}
						if _, err := validateIntegrationParam(ctx, owner, paramName, prop, strVal, configValue); err != nil {
							return err
						}
					}
				}
			}
		}
		return nil
	}

	if err := validateHooks(wf.Definition.Hooks, "workflow"); err != nil {
		return err
	}

	var validateRecursive func(tasks []model.Task) error
	validateRecursive = func(tasks []model.Task) error {
		for _, task := range tasks {
			if task.Type == "" {
				return common.ErrorBadRequest(fmt.Sprintf("task '%s' has an empty type", task.ID))
			}

			taskImpl, ok := knownTaskTypes[task.Type]
			if !ok {
				return common.ErrorBadRequest(fmt.Sprintf("task '%s' has an unknown type '%s'", task.ID, task.Type))
			}

			if err := validateHooks(task.Hooks, task.ID); err != nil {
				return err
			}

			// Validate task parameters against its schema
			if taskImpl.InputSchema() != nil {
				if err := taskImpl.InputSchema().Validate(task.Params); err != nil {
					return common.ErrorBadRequest(fmt.Sprintf("task '%s' parameters validation failed: %v", task.ID, err))
				}
				// Before anything below looks up an account the step names.
				if err := validateStepAccountParams(ctx, accountID, task, taskImpl.InputSchema()); err != nil {
					return err
				}

				// Specific validation for core.call-workflow
				if task.Type == "core.call-workflow" {
					workflowName, nameOk := task.Params["workflow_name"].(string)
					if !nameOk || workflowName == "" {
						return common.ErrorBadRequest(fmt.Sprintf("core.call-workflow task '%s' missing or invalid 'workflow_name' parameter", task.ID))
					}
					// Skip DB validation for template expressions — they resolve at execution time
					if !strings.Contains(workflowName, "{{") {
						// Validate that the referenced workflow exists
						_, err := s.store.FindByName(context.Background(), tenantID, accountID, workflowName)
						if err != nil {
							if errors.Is(err, sql.ErrNoRows) {
								return common.ErrorBadRequest(fmt.Sprintf("core.call-workflow task '%s' references non-existent workflow '%s'", task.ID, workflowName))
							}
							return fmt.Errorf("failed to validate workflow reference for task '%s': %w", task.ID, err)
						}
					}
				}

				// Specific validation for data.transform / data.filter: compile JSONata.
				// data.transform uses an "expression"; it also supports scriptType
				// "javascript", whose expression is JS and not valid JSONata, so only
				// compile-check the JSONata case. data.filter uses a "condition" that
				// runs as "$[<condition>]", so validate it the same way it executes.
				switch task.Type {
				case "data.transform":
					scriptType, _ := task.Params["scriptType"].(string)
					if scriptType != "javascript" {
						if expression, ok := task.Params["expression"].(string); ok && expression != "" {
							// Skip template expressions, they resolve at execution time.
							if !strings.Contains(expression, "{{") {
								if _, err := jsonata.Compile(expression); err != nil {
									return common.ErrorBadRequest(fmt.Sprintf("task '%s' has invalid JSONata expression: %v", task.ID, err))
								}
							}
						}
					}
				case "scripting.run_script":
					if err := validateScriptAccount(ctx, accountID, task); err != nil {
						return err
					}
				case "events.store":
					if err := eventTasks.ValidateStoreEvidences(task.Params); err != nil {
						return common.ErrorBadRequest(fmt.Sprintf("task '%s' parameters validation failed: %v", task.ID, err))
					}
				case "events.add_evidence":
					if err := eventTasks.ValidateAddEvidence(task.Params); err != nil {
						return common.ErrorBadRequest(fmt.Sprintf("task '%s' parameters validation failed: %v", task.ID, err))
					}
				case "data.filter":
					if condition, ok := task.Params["condition"].(string); ok && condition != "" {
						// Skip template expressions, they resolve at execution time.
						if !strings.Contains(condition, "{{") {
							if _, err := jsonata.Compile(fmt.Sprintf("$[%s]", condition)); err != nil {
								return common.ErrorBadRequest(fmt.Sprintf("task '%s' has invalid JSONata condition: %v", task.ID, err))
							}
						}
					}
				}

				// Extended validation for specific types
				for paramName, prop := range taskImpl.InputSchema().Properties {
					val, exists := task.Params[paramName]
					if !exists || val == "" {
						continue
					}

					strVal, ok := val.(string)
					if !ok {
						continue
					}

					if prop.Type == types.PropertyTypeTicket || prop.Type == types.PropertyTypeIntegration {
						resolvedID, err := validateIntegrationParam(ctx, fmt.Sprintf("task '%s'", task.ID), paramName, prop, strVal, configValue)
						if err != nil {
							return err
						}
						// The account-scoped lookup predates the kind check and stays limited to what it
						// covered: a literal value on a parameter that declares a single integration type.
						if prop.Type == types.PropertyTypeIntegration && prop.SubType != "" && resolvedID != "" && !isTemplated(strVal) {
							if lookupAccount, known := integrationLookupAccount(accountID, task); known {
								if _, err := integrations.GetIntegration(ctx, lookupAccount, prop.SubType, resolvedID); err != nil {
									return common.ErrorBadRequest(fmt.Sprintf("task '%s' parameter '%s' validation failed: %v", task.ID, paramName, err))
								}
							}
						}
						continue
					}

					// Skip DB-level validation for template expressions — they resolve at execution time
					if isTemplated(strVal) {
						continue
					}

					if prop.Type == types.PropertyTypeAccount {
						if err := validateAccount(ctx, strVal); err != nil {
							return common.ErrorBadRequest(fmt.Sprintf("task '%s' parameter '%s' validation failed: %v", task.ID, paramName, err))
						}
					}
				}
			}

			// Recursively validate child tasks for group and foreach task types

			var tasksToValidate []model.Task

			switch task.Type {
			case "core.group", "group":
				// core.group uses Tasks field or params.tasks
				if len(task.Tasks) > 0 {
					tasksToValidate = append(tasksToValidate, task.Tasks...)
				}
				if childTasks, ok := task.Params["tasks"].([]any); ok {
					for _, t := range childTasks {
						var modelTask model.Task
						taskBytes, err := json.Marshal(t)
						if err != nil {
							return fmt.Errorf("failed to marshal child task in group '%s': %w", task.ID, err)
						}
						if err := json.Unmarshal(taskBytes, &modelTask); err != nil {
							return fmt.Errorf("failed to unmarshal child task in group '%s': %w", task.ID, err)
						}
						tasksToValidate = append(tasksToValidate, modelTask)
					}
				}

			case "core.foreach":
				// core.foreach stores subtasks in params.tasks
				if childTasks, ok := task.Params["tasks"].([]any); ok {
					for _, t := range childTasks {
						var modelTask model.Task
						taskBytes, err := json.Marshal(t)
						if err != nil {
							return fmt.Errorf("failed to marshal subtask in foreach '%s': %w", task.ID, err)
						}
						if err := json.Unmarshal(taskBytes, &modelTask); err != nil {
							return fmt.Errorf("failed to unmarshal subtask in foreach '%s': %w", task.ID, err)
						}
						tasksToValidate = append(tasksToValidate, modelTask)
					}
				}
			}

			if len(tasksToValidate) > 0 {
				if err := validateRecursive(tasksToValidate); err != nil {
					return fmt.Errorf("in task '%s': %w", task.ID, err)
				}
			}
		}
		return nil
	}

	if err := validateAIStepAccounts(ctx, accountID, wf.Definition); err != nil {
		return err
	}

	return validateRecursive(wf.Definition.Tasks)
}

// validateAccount is a variable so tests can check a step's account without a database.
var validateAccount = cloud.ValidateAccount

// validateStepAccountParams refuses a step whose account-typed parameter names
// an account, other than the workflow's own (which the action already
// authorized), that the caller cannot read: a built-in role with Read there or
// a workflows grant on it, as for AI steps and listened-to accounts. Templated
// values resolve at run time, where every step is authorized again.
func validateStepAccountParams(ctx *security.RequestContext, workflowAccountID string, task model.Task, schema *types.Schema) error {
	for paramName, prop := range schema.Properties {
		if prop.Type != types.PropertyTypeAccount {
			continue
		}
		target, _ := task.Params[paramName].(string)
		if target == "" || target == workflowAccountID || isTemplated(target) {
			continue
		}
		if !ctx.GetSecurityContext().CanReadAccountData(target, workflowsModule) {
			return common.ErrorBadRequest(fmt.Sprintf("task '%s' parameter '%s' names account '%s', which is not accessible", task.ID, paramName, target))
		}
	}
	return nil
}

// triggerInternalNameCanonical returns Internal.Name with any legacy
// "wf-<workflowID>-" shadow prefix removed. Used only for cross-trigger
// matching inside enforceWebhookSecrets, so a legacy row whose existing
// trigger still has the prefixed form ("wf-<id>-github_ci_webhook")
// matches an incoming request that carries the unprefixed picker name
// ("github_ci_webhook"). The actual Internal.Name on either side stays
// untouched so the cleanup paths in UpdateWorkflow / DeleteWorkflow can
// still read the prefix as the auto-managed marker.
func triggerInternalNameCanonical(name, workflowID string) string {
	if workflowID == "" {
		return name
	}
	prefix := "wf-" + workflowID + "-"
	if strings.HasPrefix(name, prefix) {
		return strings.TrimPrefix(name, prefix)
	}
	return name
}

func enforceWebhookSecrets(wf, existingWf *model.Workflow, workflowID string) error {
	for i, t := range wf.Definition.Triggers {
		if t.Type == model.WorkflowTriggerWebhook {
			userSecret, userProvided := t.Params["secret"].(string)
			if !userProvided && t.Params["secret"] != nil {
				return common.ErrorBadRequest("webhook secret must be a string")
			}

			if existingWf == nil {
				// Create case: No secrets allowed
				if userProvided {
					return common.ErrorBadRequest("webhook secret is system managed and cannot be provided")
				}
				continue
			}

			// Update case
			matchFound := false
			if t.Internal != nil && t.Internal.Name != "" {
				incomingCanonical := triggerInternalNameCanonical(t.Internal.Name, workflowID)
				for _, et := range existingWf.Definition.Triggers {
					if et.Type != model.WorkflowTriggerWebhook || et.Internal == nil {
						continue
					}
					if triggerInternalNameCanonical(et.Internal.Name, workflowID) != incomingCanonical {
						continue
					}
					matchFound = true
					if systemSecret, ok := et.Params["secret"].(string); ok {
						if userProvided {
							if userSecret != systemSecret {
								return common.ErrorBadRequest("webhook secret cannot be modified")
							}
						} else {
							if wf.Definition.Triggers[i].Params == nil {
								wf.Definition.Triggers[i].Params = make(map[string]any)
							}
							wf.Definition.Triggers[i].Params["secret"] = systemSecret
						}
					}
					break
				}
			}

			if !matchFound && userProvided {
				return common.ErrorBadRequest("webhook secret cannot be provided for new trigger")
			}
		}
	}
	return nil
}

// webhookTriggerMatchesIntegration reports whether a webhook trigger on the
// workflow identified by workflowID subscribes to the integration identified by
// integrationName. Matches on:
//   - trigger.params.integration_name (picker flow / new workflows where params
//     and internal are the same string), or
//   - trigger.internal.name (legacy workflows where internal carries the
//     `wf-<workflowID>-<name>` prefix while params is the bare name), or
//   - the prefix reconstructed from workflowID + the bare params name
//     ("wf-<workflowID>-<params.integration_name>"). This last branch matches a
//     legacy prefixed URL even when internal.name has been clobbered back to the
//     bare form by a builder save (extractTriggersFromNodes drops internal, so
//     the backend re-derives the bare name on the next normalize).
//
// Must stay aligned with the JSONB predicate in
// WorkflowDao.ListByIntegrationName — the DAO selects candidate workflows
// from Postgres; this function picks the matching trigger inside each
// candidate. If only one side knows about a branch, fan-out either drops
// subscribers (DAO too narrow) or wastes ExecuteWorkflow calls on non-matching
// workflows (loop too narrow).
func webhookTriggerMatchesIntegration(trigger model.Trigger, workflowID, integrationName string) bool {
	if trigger.Type != model.WorkflowTriggerWebhook {
		return false
	}
	if integrationName == "" {
		return false
	}
	paramsName, _ := trigger.Params["integration_name"].(string)
	if paramsName == integrationName {
		return true
	}
	if trigger.Internal != nil && trigger.Internal.Name == integrationName {
		return true
	}
	if paramsName != "" && workflowID != "" && "wf-"+workflowID+"-"+paramsName == integrationName {
		return true
	}
	return false
}

func normalizeWebhookTriggers(workflowID string, wf *model.Workflow) {
	prefix := fmt.Sprintf("wf-%s-", workflowID)
	for i, trigger := range wf.Definition.Triggers {
		if trigger.Type != model.WorkflowTriggerWebhook {
			continue
		}
		integrationID, ok := trigger.Params["integration_name"].(string)
		if !ok || integrationID == "" {
			continue
		}
		if wf.Definition.Triggers[i].Internal == nil {
			wf.Definition.Triggers[i].Internal = &model.TriggerInternal{}
		}
		// Already normalized on a prior save — keep the existing binding.
		// Re-deriving here would rebind the workflow to a different
		// integration if the user later created one with the same
		// unprefixed name. Internal.Name intentionally keeps the legacy
		// "wf-<id>-" shadow prefix on pre-#30059 rows because the cleanup
		// paths in UpdateWorkflow / DeleteWorkflow read that prefix to
		// distinguish auto-managed shadow integrations from user-managed
		// ones. Stripping here would orphan the shadow on legacy rows.
		// enforceWebhookSecrets unprefixes at compare time instead.
		if wf.Definition.Triggers[i].Internal.Name != "" {
			continue
		}
		if strings.HasPrefix(integrationID, prefix) {
			// Legacy data path: Params held the prefixed name. Strip it.
			wf.Definition.Triggers[i].Internal.Name = integrationID
			wf.Definition.Triggers[i].Params["integration_name"] = strings.TrimPrefix(integrationID, prefix)
			continue
		}
		// New picker flow: Params has the user's chosen integration name.
		// Use it as-is so we bind to (and reuse) the user-managed
		// workflow_webhook integration instead of auto-creating a
		// prefixed shadow that the user can't see in the UI.
		wf.Definition.Triggers[i].Internal.Name = integrationID
	}
}

func (s *Service) CreateWorkflow(ctx *security.RequestContext, accountId string, wf model.Workflow) (string, string, error) {
	// Authorize the create: the built-in account-role path (unchanged — the only
	// path in OSS and for built-in roles), OR a workflows:Write custom grant. The
	// grant alone is sufficient, matching every other workflow operation: reads go
	// through CanReadAccountData and the mutations below through canWriteWorkflows,
	// so requiring built-in Read on top here would make create the one write a
	// pure custom-role holder could not perform.
	sc := ctx.GetSecurityContext()
	if !sc.HasAccountAccess(accountId, security.SecurityAccessTypeCreate) &&
		!canWriteWorkflows(sc, accountId) {
		return "", "", common.ErrorUnauthorized("not allowed to create workflows on this account")
	}

	wf.CreatedBy = ctx.GetSecurityContext().GetUserId()
	wf.UpdatedBy = ctx.GetSecurityContext().GetUserId()
	wf.ID = uuid.New().String() // Always generate a new ID for CreateWorkflow

	// An AI-authored automation is never born AI-invocable. Nothing stops the model
	// putting ai_invocable:true in the definition it composes, and letting that
	// through would mean the AI granting itself permission to run its own creation
	// — the opt-in exists precisely so a human decides that, in the settings UI,
	// after reading what the automation does.
	if ctx.IsAITriggered() {
		wf.AIInvocable = false
		// And with the grant gone, the modifier on it goes too — otherwise the
		// saved row carries an unattended-run opt-in waiting for the moment a
		// human ticks ai_invocable, which is not what that human agreed to.
		wf.AIAutoApprove = false
		// Nor is it born switched on. The model can write "status": "ACTIVE" into
		// the definition, and honouring it starts an event, webhook or schedule
		// trigger firing before anyone has reviewed the automation. Switching it
		// on is the user's call, through Activate. INACTIVE (missing configs) stays.
		if wf.Status == model.WorkflowStatusActive {
			wf.Status = model.WorkflowStatusPaused
		}
	}

	validStatuses := []model.WorkflowStatus{model.WorkflowStatusActive, model.WorkflowStatusPaused, model.WorkflowStatusInactive}
	isValidStatus := false
	for _, status := range validStatuses {
		if wf.Status == status {
			isValidStatus = true
			break
		}
	}
	if wf.Status == "" || !isValidStatus {
		// New workflows now land PAUSED so the user opts in before scheduled /
		// event triggers fire. With status moved onto each workflow_versions row
		// (V746) and workflow.status acting as a derived mirror of the live
		// version's status, a paused v1 keeps the workflow runnable via manual
		// triggers while preventing surprise auto-execution after create —
		// reversing the V742 auto-activate decision that confused users who
		// wanted to inspect their workflow before letting it loose.
		wf.Status = model.WorkflowStatusPaused
	}

	if wf.Definition.Version == "" {
		wf.Definition.Version = "v1"
	}

	normalizeWebhookTriggers(wf.ID, &wf)

	if err := enforceWebhookSecrets(&wf, nil, wf.ID); err != nil {
		return "", "", err
	}

	if err := s.ValidateWorkflow(ctx, accountId, wf); err != nil {
		return "", "", err
	}

	// Validate schedule trigger inputs before saving
	for i, trigger := range wf.Definition.Triggers {
		if trigger.Type == model.WorkflowTriggerSchedule {
			inputs := make(map[string]any)
			for k, v := range trigger.Params {
				if k != "cron" && k != "overlap_policy" && k != "catchup_window" {
					inputs[k] = v
				}
			}
			if err := s.validateWorkflowInputs(wf.Definition.Inputs, inputs); err != nil {
				return "", "", fmt.Errorf("invalid inputs for schedule trigger index %d: %w", i, err)
			}
		}
	}

	// Check if a workflow with the same name already exists for this tenant and account
	existingWf, err := s.store.FindByName(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, wf.Name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("failed to check for existing workflow: %w", err)
	}
	if existingWf != nil {
		return "", "", common.ErrorBadRequest(fmt.Sprintf("workflow with name '%s' already exists for this tenant and account", wf.Name))
	}

	// Insert the workflow, snapshot it as v1, and mark v1 live — all in one
	// transaction. Atomicity matters: a workflow with no live version cannot be
	// executed, so a partial create must not be left behind.
	storedId, _, err := s.store.CreateWorkflowWithInitialVersion(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, wf)
	if err != nil {
		return "", "", err
	}
	wf.ID = storedId
	wf.TenantID = ctx.GetSecurityContext().GetTenantId()
	wf.AccountID = accountId

	// Only handle schedule triggers here, webhooks are handled by a generic endpoint
	_, token, err := s.handleWorkflowTrigger(ctx, storedId, ctx.GetSecurityContext().GetTenantId(), accountId, &wf)
	if err != nil {
		// Stage 1 above is durable, this stage is not. Leaving the row behind on a
		// trigger-registration failure reports "not saved" for an automation that is
		// sitting in the user's list, and blocks the retry on the duplicate-name
		// guard (#35385).
		return s.rollbackFailedCreate(ctx, accountId, storedId, &wf, err)
	}
	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationCreate, audit.EventActionCreate, audit.EventStatusSuccess,
		storedId, nil, workflowAuditSnapshot(&wf), nil,
	)
	return storedId, token, nil
}

// hasScheduleTrigger reports whether any trigger is a schedule.
func hasScheduleTrigger(triggers []model.Trigger) bool {
	for _, t := range triggers {
		if t.Type == model.WorkflowTriggerSchedule {
			return true
		}
	}
	return false
}

func (s *Service) handleWorkflowTrigger(ctx *security.RequestContext, id, tenantId, accountId string, wf *model.Workflow) (client.WorkflowRun, string, error) {
	scheduleClient := s.temporalClient.ScheduleClient()

	var webhookToken string
	scheduleCount := 0

	// Schedules run the live version as the workflow's owner, so their cron and
	// inputs come from the live version's triggers too, not the draft. A draft
	// save must not change what a schedule does with the owner's rights; only
	// making a version live does (#41035).
	var liveExecDef model.WorkflowDefinition
	var liveVersionMemo map[string]any
	liveLoaded := false
	if d, m, rerr := s.resolveLiveExecution(ctx.GetContext(), id); rerr == nil {
		liveExecDef, liveVersionMemo, liveLoaded = d, m, true
	} else if hasScheduleTrigger(wf.Definition.Triggers) {
		return nil, "", rerr
	}

	if liveLoaded {
		for i, trigger := range liveExecDef.Triggers {
			if trigger.Type != model.WorkflowTriggerSchedule {
				continue
			}
			c, ok := trigger.Params["cron"].(string)
			if !ok || c == "" {
				// A schedule trigger with no cron registers nothing, so the workflow
				// looks scheduled and active and never fires. Trigger.Validate now
				// rejects this on create and update, which is where it can still be
				// fixed; the paths that reach here without validating (status change,
				// version publish) only ever see rows that were stored before that
				// check existed. Failing them would leave such a row unpauseable and
				// unactivatable with no in-product repair, so log and carry on.
				slog.Warn("schedule trigger has no cron expression; no schedule registered",
					"workflowID", id, "accountID", accountId, "triggerIndex", i)
				continue
			}
			// If workflow is Inactive, its schedules are removed below.
			if wf.Status == model.WorkflowStatusInactive {
				continue
			}
			var overlapPolicy, catchupWindow string
			inputs := make(map[string]any)
			if op, ok := trigger.Params["overlap_policy"].(string); ok {
				overlapPolicy = op
			}
			if cw, ok := trigger.Params["catchup_window"].(string); ok {
				catchupWindow = cw
			}
			// Workflow inputs are every other param.
			for k, v := range trigger.Params {
				if k != "cron" && k != "overlap_policy" && k != "catchup_window" {
					inputs[k] = v
				}
			}
			paused := wf.Status == model.WorkflowStatusPaused
			if err := s.createOrUpdateSchedule(ctx.GetContext(), id, tenantId, accountId, wf, scheduleCount, c, overlapPolicy, catchupWindow, inputs, paused, liveExecDef, liveVersionMemo); err != nil {
				return nil, "", fmt.Errorf("failed to create or update schedule index %d: %w", scheduleCount, err)
			}
			scheduleCount++
		}
	}

	// Webhook triggers are registered from the draft: they only create the
	// subscription and its secret; the run they start executes the live version.
	for i, trigger := range wf.Definition.Triggers {
		switch trigger.Type {
		case model.WorkflowTriggerWebhook:
			if trigger.Internal == nil || trigger.Internal.Name == "" {
				return nil, "", common.ErrorBadRequest("webhook trigger requires params.integration_name")
			}
			integrationID := trigger.Internal.Name

			// Check if secret already exists
			if _, hasSecret := trigger.Params["secret"]; !hasSecret {
				resp, err := integrations.CreateWorkflowWebhookTrigger(ctx, accountId, id, integrationID)
				if err != nil {
					return nil, "", fmt.Errorf("failed to create webhook trigger: %w", err)
				}
				wf.Definition.Triggers[i].Params["secret"] = resp.Token
				webhookToken = resp.Token

				// Update workflow in DB to persist the secret. This is an
				// internal touch-up (webhook secret injection), not a user
				// publish, so we only write the draft — no version row — and
				// UpdateInternal leaves updated_by/updated_at untouched so the
				// triggering request's identity doesn't corrupt the edit trail.
				err = s.store.UpdateInternal(ctx.GetContext(), tenantId, accountId, id, *wf)
				if err != nil {
					return nil, "", fmt.Errorf("failed to update workflow with webhook secret: %w", err)
				}
			} else {
				if token, ok := trigger.Params["secret"].(string); ok {
					webhookToken = token
				}
			}
		}
	}

	// Cleanup logic
	// 1. Check for and delete legacy single schedule "workflow-schedule-<id>"
	legacyScheduleID := "workflow-schedule-" + id
	if _, err := scheduleClient.GetHandle(ctx.GetContext(), legacyScheduleID).Describe(ctx.GetContext()); err == nil {
		_ = scheduleClient.GetHandle(ctx.GetContext(), legacyScheduleID).Delete(ctx.GetContext())
	}

	// 2. Identify all valid schedule IDs we just processed
	validScheduleIDs := make(map[string]bool)
	// If workflow is Inactive, valid set is empty (all should be deleted)
	if wf.Status != model.WorkflowStatusInactive {
		for i := 0; i < scheduleCount; i++ {
			validScheduleIDs[fmt.Sprintf("workflow-schedule-%s-%d", id, i)] = true
		}
	}

	// 3. List ALL schedules for this workflow using Search Attribute and delete invalid ones.
	// We rely on the fact that we add SearchAttrWorkflowID to every schedule we create.
	// Query: "nb_workflow_id = '<id>'"
	listView, err := scheduleClient.List(ctx.GetContext(), client.ScheduleListOptions{
		Query: fmt.Sprintf("%s = '%s'", model.SearchAttrWorkflowID, escapeTemporalString(id)),
	})
	if err != nil {
		slog.Error("failed to list schedules for cleanup", "workflowID", id, "error", err)
		// Fallback to sequential cleanup if list fails (e.g. search attribute not indexed yet)
		// Try to cleanup next 10 potential schedules to be safe.
		for i := scheduleCount; ; i++ {
			sid := fmt.Sprintf("workflow-schedule-%s-%d", id, i)
			handle := scheduleClient.GetHandle(ctx.GetContext(), sid)
			_, err := handle.Describe(ctx.GetContext())
			if err != nil {
				var notFound *serviceerror.NotFound
				if errors.As(err, &notFound) {
					break
				}
				slog.Warn("failed to describe schedule for cleanup fallback", "scheduleID", sid, "error", err)
				break
			}
			if err := handle.Delete(ctx.GetContext()); err != nil {
				slog.Warn("failed to delete extra schedule (fallback)", "scheduleID", sid, "error", err)
			}
		}
	} else {
		// Iterate through the list view
		for listView.HasNext() {
			sEntry, err := listView.Next()
			if err != nil {
				slog.Error("failed to iterate schedule list", "error", err)
				break
			}

			// Check if this schedule belongs to us and is NOT in the valid list
			// Note: legacy schedules might show up here too if they have the search attribute.
			// We already deleted legacy specific ID above, but let's be safe.
			if !validScheduleIDs[sEntry.ID] {
				// Double check it matches our naming convention to avoid deleting something else (unlikely with search attr)
				if strings.HasPrefix(sEntry.ID, "workflow-schedule-"+id) {
					slog.Info("Deleting orphaned schedule", "scheduleID", sEntry.ID)
					if err := scheduleClient.GetHandle(ctx.GetContext(), sEntry.ID).Delete(ctx.GetContext()); err != nil {
						slog.Warn("failed to delete orphaned schedule", "scheduleID", sEntry.ID, "error", err)
					}
				}
			}
		}
	}

	return nil, webhookToken, nil
}

func (s *Service) createOrUpdateSchedule(ctx context.Context, workflowID string, tenantId, accountId string, wf *model.Workflow, index int, cron, overlapPolicy, catchupWindow string, inputs map[string]any, paused bool, execDef model.WorkflowDefinition, versionMemo map[string]any) error {
	if tenantId == "" || accountId == "" {
		return fmt.Errorf("tenantId and accountId are required for scheduling")
	}

	// Scheduled runs start on Temporal without passing runWorkflow, so the run
	// gate never sees them: a bound automation must not get a schedule. Read
	// from the store, never from wf, which may be bound from a request.
	if s.runGate != nil {
		if b, err := s.runGate.Binding(ctx, tenantId, workflowID); err != nil {
			return fmt.Errorf("read binding of workflow %s before scheduling: %w", workflowID, err)
		} else if b.IsAutomation() {
			return common.ErrorBadRequest("a bound automation cannot have a schedule: only its agent starts it")
		}
	}

	scheduleClient := s.temporalClient.ScheduleClient()
	scheduleID := fmt.Sprintf("workflow-schedule-%s-%d", workflowID, index)

	searchAttributes := make(map[string]any)
	if len(wf.Tags) > 0 {
		var tags []string
		for k, v := range wf.Tags {
			if s, ok := v.(string); ok {
				tags = append(tags, fmt.Sprintf("%s:%s", k, s))
			}
		}
		if len(tags) > 0 {
			searchAttributes[model.SearchAttrExecutionTags] = tags
		}
	}

	searchAttributes[model.SearchAttrTenantID] = tenantId
	searchAttributes[model.SearchAttrAccountID] = accountId
	searchAttributes[model.SearchAttrWorkflowID] = workflowID
	searchAttributes[model.SearchAttrWorkflowTrigger] = "schedule"

	// Create a shallow copy of the workflow to ensure we don't modify the original pointer
	wfCopy := *wf
	wfCopy.AccountID = accountId
	wfCopy.TenantID = tenantId

	// Bake the LIVE version's definition into the schedule action: scheduled runs
	// execute the published version, never the draft (workflows.definition). The
	// trigger config (cron/inputs) still comes from the draft trigger that drove
	// this call — only the executed graph is pinned to the live version.
	wfCopy.Definition = execDef

	ensureUpdatedByUser(&wfCopy)
	// Scheduled runs have no requester: they act as the owner, baked here.
	// Every path that changes the owner (create, publish-as-live, set-live)
	// re-registers triggers, so the baked value follows it.
	owner, err := s.workflowOwner(ctx, tenantId, &wfCopy)
	if err != nil {
		return err
	}
	wfCopy.PrincipalUserID = owner

	// IMPORTANT: Deep copy Inputs slice because we will modify elements within it
	if execDef.Inputs != nil {
		newInputs := make([]model.Input, len(execDef.Inputs))
		copy(newInputs, execDef.Inputs)
		wfCopy.Definition.Inputs = newInputs
	}

	// Patch default values with provided inputs for this schedule
	for key, value := range inputs {
		for i, input := range wfCopy.Definition.Inputs {
			if input.ID == key {
				wfCopy.Definition.Inputs[i].Default = value
			}
		}
	}

	var typedSAs []temporal.SearchAttributeUpdate
	for k, v := range searchAttributes {
		if k == model.SearchAttrExecutionTags {
			if tags, ok := v.([]string); ok {
				typedSAs = append(typedSAs, temporal.NewSearchAttributeKeyKeywordList(k).ValueSet(tags))
			}
		} else if s, ok := v.(string); ok {
			typedSAs = append(typedSAs, temporal.NewSearchAttributeKeyKeyword(k).ValueSet(s))
		}
	}

	action := &client.ScheduleWorkflowAction{
		ID:                    fmt.Sprintf("scheduled-run-%s-%d", workflowID, index), // Unique run ID prefix? Temporal adds timestamp usually.
		Workflow:              s.workflowExecutor.ExecuteWorkflowInternal,
		Args:                  []any{&wfCopy, inputs},
		TaskQueue:             config.Config.RunbookServerTemporalQueue,
		TypedSearchAttributes: temporal.NewSearchAttributes(typedSAs...),
		// Stamp the live version linkage so scheduled executions show the correct
		// version banner and are retryable, exactly like ExecuteWorkflow runs.
		Memo: versionMemo,
	}

	spec := client.ScheduleSpec{
		CronExpressions: []string{cron},
	}

	overlap := enums.SCHEDULE_OVERLAP_POLICY_SKIP // Default

	switch overlapPolicy {
	case "BufferOne":
		overlap = enums.SCHEDULE_OVERLAP_POLICY_BUFFER_ONE
	case "BufferAll":
		overlap = enums.SCHEDULE_OVERLAP_POLICY_BUFFER_ALL
	case "CancelOther":
		overlap = enums.SCHEDULE_OVERLAP_POLICY_CANCEL_OTHER
	case "TerminateOther":
		overlap = enums.SCHEDULE_OVERLAP_POLICY_TERMINATE_OTHER
	case "AllowAll":
		overlap = enums.SCHEDULE_OVERLAP_POLICY_ALLOW_ALL
	case "Skip":
		overlap = enums.SCHEDULE_OVERLAP_POLICY_SKIP
	}

	var catchup time.Duration
	if catchupWindow != "" {
		if d, err := time.ParseDuration(catchupWindow); err == nil {
			catchup = d
		}
	}

	// Check if schedule exists
	handle := scheduleClient.GetHandle(ctx, scheduleID)
	_, err = handle.Describe(ctx)
	exists := err == nil

	if exists {
		// Delete and recreate to ensure all properties (especially SearchAttributes and Action Args) are updated
		if err := handle.Delete(ctx); err != nil {
			return fmt.Errorf("failed to delete existing schedule for update: %w", err)
		}
	}

	_, err = scheduleClient.Create(ctx, client.ScheduleOptions{
		ID:                    scheduleID,
		Spec:                  spec,
		Action:                action,
		TypedSearchAttributes: model.ToTypedSearchAttributes(searchAttributes),
		Overlap:               overlap,
		CatchupWindow:         catchup,
		Paused:                paused,
	})
	return err
}

// resolveUserDisplayName looks up a user's display name from the database.
// Returns empty string if the lookup fails or the user is not found.
func resolveUserDisplayName(userID string) string {
	if userID == "" {
		return ""
	}
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Warn("Failed to get database manager for user display name lookup", "error", err)
		return ""
	}
	var displayName string
	err = dbManager.Db.Get(&displayName, "SELECT display_name FROM users WHERE id = $1", userID)
	if err != nil {
		return ""
	}
	return displayName
}

// ensureUpdatedByUser populates wf.UpdatedByUser if it's not already set.
func ensureUpdatedByUser(wf *model.Workflow) {
	if wf.UpdatedByUser != nil || wf.UpdatedBy == "" {
		return
	}
	displayName := resolveUserDisplayName(wf.UpdatedBy)
	if displayName != "" {
		wf.UpdatedByUser = &model.WorkflowUser{
			ID:          wf.UpdatedBy,
			DisplayName: displayName,
		}
	}
}

// setTriggeredByUser populates wf.TriggeredByUser based on the requesting user.
// Empty triggererID (e.g. scheduled/webhook triggers) is a no-op.
func setTriggeredByUser(wf *model.Workflow, triggererID string) {
	if triggererID == "" {
		return
	}
	displayName := resolveUserDisplayName(triggererID)
	wf.TriggeredByUser = &model.WorkflowUser{
		ID:          triggererID,
		DisplayName: displayName,
	}
}

// runPrincipal is whose rights every step of a run is checked against: the
// requester when there is one (manual, retrigger, AI), else the workflow's
// owner (event, webhook, optimization — these arrive with the system user).
func (s *Service) runPrincipal(ctx *security.RequestContext, wf *model.Workflow) (string, error) {
	if u := ctx.GetSecurityContext().GetUserId(); u != "" && u != security.GetSystemUserId() {
		return u, nil
	}
	return s.workflowOwner(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), wf)
}

// workflowOwner reads the workflow's owner from the store. Always the store,
// never wf.RunAsUserID: callers pass request-bound workflows (create, update),
// and a client must not be able to name the user its schedule acts as. ""
// (no owner) makes every effectful step refuse, which is the intended outcome
// for an owner that was deleted. A read error is returned, not treated as "no
// owner": the run is not started rather than started to be refused.
func (s *Service) workflowOwner(ctx context.Context, tenantID string, wf *model.Workflow) (string, error) {
	owner, err := s.store.GetRunAsUserID(ctx, tenantID, wf.ID)
	if err != nil {
		return "", fmt.Errorf("read owner of workflow %s: %w", wf.ID, err)
	}
	return owner, nil
}

// resolveLiveExecution loads a workflow's live version and returns the definition
// to execute plus the version-linkage Memo. It is the single resolver every
// server-side path that must run the live version shares — manual / webhook /
// event / optimization (ExecuteWorkflow) and scheduled-run registration
// (handleWorkflowTrigger) — so they stay byte-for-byte consistent. A workflow
// with no resolvable live version is a real inconsistency (CreateWorkflow
// publishes v1 + marks it live in one txn), so callers should fail loudly here
// rather than silently fall back to the draft.
func (s *Service) resolveLiveExecution(ctx context.Context, id string) (model.WorkflowDefinition, map[string]any, error) {
	liveVersion, err := s.store.GetLiveWorkflowVersion(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.WorkflowDefinition{}, nil, fmt.Errorf("workflow %s %w", id, model.ErrNoLiveVersion)
		}
		return model.WorkflowDefinition{}, nil, fmt.Errorf("failed to load live workflow version for %s: %w", id, err)
	}
	return liveVersion.Definition, model.WorkflowVersionMemo(liveVersion), nil
}

func (s *Service) ExecuteWorkflow(ctx *security.RequestContext, accountId, id string, triggerType model.WorkflowTrigger, inputs map[string]any) (string, error) {
	return s.executeLiveWorkflow(ctx, accountId, id, triggerType, inputs, "")
}

// StartTriggeredWorkflow is ExecuteWorkflow for triggers that retry a start or
// may see the same message twice (event and optimization triggers). startID
// becomes the Temporal workflow ID, so a second start with the same ID — while
// the first run is open, or after it closed within the namespace retention —
// fails with *serviceerror.WorkflowExecutionAlreadyStarted instead of starting
// another run.
func (s *Service) StartTriggeredWorkflow(ctx *security.RequestContext, accountId, id string, triggerType model.WorkflowTrigger, inputs map[string]any, startID string) (string, error) {
	if startID == "" {
		return "", errors.New("start id is required")
	}
	return s.executeLiveWorkflow(ctx, accountId, id, triggerType, inputs, startID)
}

// executeLiveWorkflow runs the workflow's live version. startID, when set, is
// the Temporal workflow ID and makes the start idempotent (see
// StartTriggeredWorkflow); empty means a fresh ID per run.
func (s *Service) executeLiveWorkflow(ctx *security.RequestContext, accountId, id string, triggerType model.WorkflowTrigger, inputs map[string]any, startID string) (string, error) {
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeCreate) &&
		!canRunWorkflows(ctx.GetSecurityContext(), accountId) {
		return "", common.ErrorUnauthorized("account not accessible")
	}

	wf, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id)
	if err != nil {
		return "", err
	}

	if triggerType == "" {
		triggerType = model.WorkflowTriggerManual
	}

	if wf.Status != model.WorkflowStatusActive {
		switch wf.Status {
		case model.WorkflowStatusPaused:
			if triggerType != model.WorkflowTriggerManual {
				return "", common.ErrorBadRequest(fmt.Sprintf("workflow %s is paused and can only be run manually", id))
			}
		default:
			// Manual triggers may run ACTIVE or PAUSED workflows; all other
			// trigger types require ACTIVE. Reflect that in the message so an
			// INACTIVE workflow reads accurately for the caller's trigger type.
			expected := "ACTIVE"
			if triggerType == model.WorkflowTriggerManual {
				expected = "ACTIVE or PAUSED"
			}
			return "", common.ErrorBadRequest(fmt.Sprintf("workflow cannot be run because its status is %s (must be %s)", wf.Status, expected))
		}
	}

	// Load the LIVE version snapshot — executions run published versions, not
	// the draft (workflows.definition). CreateWorkflow auto-publishes v1 and
	// sets it live, so a missing pointer is a defensive error.
	if wf.LiveVersionID == nil || *wf.LiveVersionID == "" {
		return "", fmt.Errorf("workflow %s %w", id, model.ErrNoLiveVersion)
	}
	execDef, memo, err := s.resolveLiveExecution(ctx.GetContext(), id)
	if err != nil {
		return "", err
	}

	// Run the live version snapshot; the Memo stamps its identity so the
	// execution detail UI can render exactly what ran.
	wf.Definition = execDef

	// AI-originated runs face extra restrictions on top of the caller's own
	// permissions. Checked after the live definition is resolved so the gate
	// inspects what will actually run, not the draft.
	//
	// A bound automation is not opted in to the assistant at large: the run
	// gate in runWorkflow decides instead (only its agent).
	if ctx.IsAITriggered() && !wf.Binding.IsAutomation() {
		if err := s.assertAIInvocationAllowed(ctx, accountId, wf); err != nil {
			return "", err
		}
	}

	return s.runWorkflow(ctx, accountId, id, wf, memo, triggerType, inputs, startID)
}

// TriggerWorkflowFromDraft runs the workflow's current on-screen draft definition
// directly (no version snapshot), tagging the execution with a draft-run Memo
// marker. Powers the canvas "Run current" button so a user can iterate on a draft
// without publishing. The exact graph that ran is recovered from Temporal history
// (the start-event input) by GetDetailedWorkflowExecution — so we don't pollute
// workflow_versions (and its retention cap) with throwaway dev runs.
//
// Differences from ExecuteWorkflow:
//   - Runs the current draft (workflows.definition), not the live version pointer.
//   - Writes no workflow_versions row and never touches the live pointer.
//   - Trigger type is forced to manual.
func (s *Service) TriggerWorkflowFromDraft(ctx *security.RequestContext, accountId, id string, inputs map[string]any) (string, error) {
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeCreate) &&
		!canRunWorkflows(ctx.GetSecurityContext(), accountId) {
		return "", common.ErrorUnauthorized("account not accessible")
	}

	// The AI never runs drafts. This path deliberately skips the live-version
	// pointer, so allowing it would let an AI caller sidestep every check in
	// assertAIInvocationAllowed that reads the published definition simply by
	// asking for the draft. AI exposure is tied to what has been published.
	if ctx.IsAITriggered() {
		ctx.GetLogger().Warn("refused AI-originated draft workflow run",
			"workflow_id", id, "account_id", accountId)
		return "", common.ErrorUnauthorized("the AI assistant cannot run draft workflows")
	}

	wf, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id)
	if err != nil {
		return "", err
	}

	// Manual draft runs are allowed for Active and Paused workflows (both accept
	// manual triggers). Only fully Inactive / unknown statuses are refused, so a
	// disabled workflow can't be hot-revived through the draft path.
	if wf.Status != model.WorkflowStatusActive && wf.Status != model.WorkflowStatusPaused {
		return "", common.ErrorBadRequest(fmt.Sprintf("workflow cannot be run because its status is %s (must be ACTIVE or PAUSED)", wf.Status))
	}

	// wf.Definition is the current draft as loaded by Find — run it as-is.
	memo := map[string]any{model.MemoWorkflowIsDraftRun: true}
	return s.runWorkflow(ctx, accountId, id, wf, memo, model.WorkflowTriggerManual, inputs, "")
}

// runWorkflow is the shared tail of ExecuteWorkflow and TriggerWorkflowFromDraft.
// The caller sets wf.Definition to the exact definition to run (live snapshot for
// ExecuteWorkflow, on-screen draft for TriggerWorkflowFromDraft) and supplies the
// Temporal Memo (version linkage, or the draft-run marker). This function kicks
// off the Temporal workflow; Temporal records wf (incl. its definition) in history,
// which is the canonical record of what ran. Callers own status checks.
// startID, when set, is used as the Temporal workflow ID and the start refuses
// a duplicate (see StartTriggeredWorkflow).
func (s *Service) runWorkflow(ctx *security.RequestContext, accountId, id string, wf *model.Workflow, memo map[string]any, triggerType model.WorkflowTrigger, inputs map[string]any, startID string) (string, error) {
	// 1. Validate provided inputs against workflow definition
	if err := s.validateWorkflowInputs(wf.Definition.Inputs, inputs); err != nil {
		return "", err // Return validation error
	}

	var runWorkflowID string
	switch {
	case startID != "":
		runWorkflowID = startID
	case triggerType != model.WorkflowTriggerSchedule:
		runWorkflowID = uuid.New().String()
	default:
		runWorkflowID = id
	}

	// A bound automation runs only when the run gate allows it. Checked on
	// this shared tail so no execution path skips it.
	var decision RunDecision
	if wf.Binding.IsAutomation() {
		if s.runGate == nil {
			return "", errBoundAutomationUnavailable()
		}
		var err error
		if decision, err = s.runGate.CheckRun(ctx, accountId, wf, memo, triggerType, inputs); err != nil {
			return "", err
		}
	} else if wf.Binding.IsTrigger() && triggerType == model.WorkflowTriggerManual && s.runGate != nil {
		// A person starting an agent's trigger by hand: the extension decides,
		// and says whose rights the run has.
		var err error
		if decision, err = s.runGate.CheckTriggerRun(ctx, accountId, wf, memo, inputs, runWorkflowID); err != nil {
			return "", err
		}
	}
	boundRunStarted := decision.Started
	approval := decision.Approval
	// Only the run tail decides whether a run waits on an approval gate.
	wf.ApprovalGate = ""
	if approval != nil {
		gated, err := withApprovalGate(wf.Definition, approval)
		if err != nil {
			return "", err
		}
		wf.Definition = gated
		wf.ApprovalGate = approval.Ref
	}

	searchAttributes := make(map[string]any)
	if len(wf.Tags) > 0 {
		var tags []string
		for k, v := range wf.Tags {
			if s, ok := v.(string); ok {
				tags = append(tags, fmt.Sprintf("%s:%s", k, s))
			}
		}
		if len(tags) > 0 {
			searchAttributes[model.SearchAttrExecutionTags] = tags
		}
	}

	searchAttributes[model.SearchAttrTenantID] = ctx.GetSecurityContext().GetTenantId()
	searchAttributes[model.SearchAttrAccountID] = accountId
	searchAttributes[model.SearchAttrWorkflowID] = id // Store the definition ID as well
	searchAttributes[model.SearchAttrWorkflowTrigger] = triggerType
	searchAttributes[model.SearchAttrTriggeredBy] = ctx.GetSecurityContext().GetUserId()

	// memo (execution-to-version linkage, or the draft-run marker) is supplied by
	// the caller and stamped into Temporal Memo. Memo (not SearchAttributes) keeps
	// zero coupling to per-namespace admin config — the only consumer is
	// GetDetailedWorkflowExecution for display, never a filter.
	if memo == nil {
		memo = map[string]any{}
	}

	// Stamp AI-initiated runs so their blast radius is measurable — the whole
	// point of shipping this behind a flag is being able to see what it did.
	// Set here, on the shared tail, so no execution path can start an AI run
	// without the marker.
	if ctx.IsAITriggered() {
		memo[model.MemoWorkflowAITriggered] = true
	}
	if wf.ApprovalGate != "" {
		memo[model.MemoApprovalGate] = wf.ApprovalGate
	} else {
		delete(memo, model.MemoApprovalGate)
	}

	// Determine workflow timeout
	workflowTimeout := 1 * time.Hour // Default
	if wf.Definition.Timeout != "" {
		if d, err := time.ParseDuration(wf.Definition.Timeout); err == nil {
			workflowTimeout = d
		} else {
			slog.Warn("Invalid workflow timeout duration, using default", "timeout", wf.Definition.Timeout, "error", err)
		}
	}
	// A gated run first waits for its approval, then gets its own time.
	if approval != nil {
		workflowTimeout += approval.Timeout
	}

	options := client.StartWorkflowOptions{
		ID:                       runWorkflowID, // Use the generated unique ID for Temporal Workflow ID
		TaskQueue:                config.Config.RunbookServerTemporalQueue,
		TypedSearchAttributes:    model.ToTypedSearchAttributes(searchAttributes),
		Memo:                     memo,
		WorkflowExecutionTimeout: workflowTimeout,
	}
	if startID != "" {
		// Refuse a second run under the same ID whether the first is still
		// running (conflict policy) or already closed (reuse policy), and
		// return the error: by default the SDK swallows it and hands back
		// the existing run, which would hide the duplicate from the caller.
		options.WorkflowIDReusePolicy = enums.WORKFLOW_ID_REUSE_POLICY_REJECT_DUPLICATE
		options.WorkflowIDConflictPolicy = enums.WORKFLOW_ID_CONFLICT_POLICY_FAIL
		options.WorkflowExecutionErrorWhenAlreadyStarted = true
	}

	for key, value := range inputs {
		for i, input := range wf.Definition.Inputs {
			if input.ID == key {
				wf.Definition.Inputs[i].Default = value
			}
		}
	}

	wf.AccountID = accountId
	wf.TenantID = ctx.GetSecurityContext().GetTenantId()
	wf.ID = id

	ensureUpdatedByUser(wf)
	setTriggeredByUser(wf, ctx.GetSecurityContext().GetUserId())
	// A run that acts as its stored owner is not the requester's: it does not
	// get the requester's tenant-wide configs.
	wf.RestrictToAccountConfigs = decision.RunAsOwner || !ctx.GetSecurityContext().HasTenantAccess(security.SecurityAccessTypeRead)
	var principal string
	var err error
	if decision.RunAsOwner {
		principal, err = s.workflowOwner(ctx.GetContext(), wf.TenantID, wf)
	} else {
		principal, err = s.runPrincipal(ctx, wf)
	}
	if err != nil {
		if decision.NotStarted != nil {
			decision.NotStarted(err)
		}
		return "", err
	}
	wf.PrincipalUserID = principal

	// Thread the request context so the tracing.Propagator injects the
	// caller's trace context into the workflow header (start call is a fast
	// gRPC roundtrip; matches the retrigger path below).
	we, err := s.temporalClient.ExecuteWorkflow(ctx.GetContext(), options, s.workflowExecutor.ExecuteWorkflowInternal, wf, inputs)
	if err != nil {
		if decision.NotStarted != nil {
			decision.NotStarted(err)
		}
		return "", err
	}
	if boundRunStarted != nil {
		boundRunStarted(we.GetRunID())
	}
	if triggerType == model.WorkflowTriggerManual {
		emitWorkflowAudit(
			ctx, accountId,
			audit.EventTypeAutomationManualRun, audit.EventActionExecute, audit.EventStatusSuccess,
			id, nil,
			map[string]any{"workflow_id": id, "workflow_name": wf.Name},
			map[string]any{"execution_id": we.GetRunID(), "trigger_type": string(triggerType)},
		)
	}
	return we.GetRunID(), nil // Return the actual Temporal Run ID
}

// WebhookRunInputs builds a webhook run's inputs: webhook_payload is the raw body and
// webhook_json the parsed body, set only when the body is a JSON object or array.
func WebhookRunInputs(payload []byte) map[string]any {
	inputs := map[string]any{"webhook_payload": string(payload)}
	var parsed any
	if json.Unmarshal(payload, &parsed) == nil {
		switch parsed.(type) {
		case map[string]any, []any:
			inputs["webhook_json"] = parsed
		}
	}
	return inputs
}

// FanOutWebhookEvent dispatches a webhook payload to every active workflow whose
// webhook trigger subscribes to the given integration name, scoped to the calling
// security context's tenant. For each subscriber:
//
//  1. The trigger's params.filter (Jinja) is evaluated against the payload.
//     A subscriber whose filter does not render to "true" is counted as
//     `filtered` and skipped without executing.
//  2. Otherwise ExecuteWorkflow is called with the workflow's own accountId so
//     cross-account routing forwards the correct tenant+account pair.
//
// A best-effort dispatch: errors on individual subscribers are captured per-
// entry in the returned result; the function only errors out when the
// subscriber lookup itself fails (DB failure, etc.). Caller can rely on
// the per-subscriber Status to know what actually happened.
//
// The security context must be tenant-admin level for this to work — every
// subscriber may live in a different account inside the tenant.
func (s *Service) FanOutWebhookEvent(ctx *security.RequestContext, integrationName string, payload []byte) (FanOutResult, error) {
	if integrationName == "" {
		return FanOutResult{}, common.ErrorBadRequest("integration_name is required")
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()
	if tenantID == "" {
		return FanOutResult{}, common.ErrorUnauthorized("tenant id missing on security context")
	}

	subscribers, err := s.store.ListByIntegrationName(ctx.GetContext(), tenantID, integrationName)
	if err != nil {
		ctx.GetLogger().Error("fanout: failed to list subscribers", "integration_name", integrationName, "tenant_id", tenantID, "error", err)
		return FanOutResult{}, err
	}

	// Parse the payload once; reuse for every subscriber's filter evaluation.
	// Non-JSON payloads fall through as a raw string so Jinja expressions like
	// {{ webhook_payload | trim }} can still operate on them.
	var payloadData any
	if json.Unmarshal(payload, &payloadData) != nil {
		payloadData = string(payload)
	}

	// Build the template context once. The payload is identical across every
	// subscriber's filter render, and Render does not mutate the context, so
	// constructing it inside the loop would be pure overhead at the hot path.
	tplCtx := NewTemplateContext(nil, nil)
	tplCtx.Secrets = nil // Don't expose secrets via filter expressions
	tplCtx.Inputs["webhook_payload"] = payloadData
	tplCtx.Vars["webhook_payload"] = payloadData

	result := FanOutResult{Subscribers: make([]FanOutSubscriberResult, 0, len(subscribers))}
	for _, wf := range subscribers {
		sub := FanOutSubscriberResult{WorkflowID: wf.ID, AccountID: wf.AccountID}
		// A single workflow can declare multiple webhook triggers; iterate
		// every trigger that matches the integration and try each one. A
		// filter failure or non-true result on one trigger must not
		// short-circuit subsequent triggers — pick the best outcome across
		// all of them: fired > failed > filtered > skipped.
		matched := false
		fired := false
		sawFailure := false
		sawFiltered := false
		var lastErr string

		for _, trigger := range wf.Definition.Triggers {
			if trigger.Type != model.WorkflowTriggerWebhook {
				continue
			}
			if !webhookTriggerMatchesIntegration(trigger, wf.ID, integrationName) {
				continue
			}
			matched = true

			triggerFilter, _ := trigger.Params["filter"].(string)
			if triggerFilter != "" {
				rendered, ferr := Render(triggerFilter, tplCtx)
				if ferr != nil {
					sawFailure = true
					lastErr = "filter render error: " + ferr.Error()
					ctx.GetLogger().Error("fanout: failed to render filter", "workflow_id", wf.ID, "error", ferr)
					continue
				}
				if strings.ToLower(strings.TrimSpace(rendered)) != "true" {
					sawFiltered = true
					continue
				}
			}

			inputs := WebhookRunInputs(payload)
			runID, exerr := s.ExecuteWorkflow(ctx, wf.AccountID, wf.ID, model.WorkflowTriggerWebhook, inputs)
			if exerr != nil {
				sawFailure = true
				lastErr = exerr.Error()
				ctx.GetLogger().Error("fanout: failed to execute workflow", "workflow_id", wf.ID, "account_id", wf.AccountID, "error", exerr)
				continue
			}
			sub.ExecutionID = runID
			fired = true
			break // Fire once per workflow; don't double-execute even with multiple matching triggers.
		}

		switch {
		case !matched:
			// Workflow row came back from the index but its in-memory definition
			// lost the matching trigger (rare — possible mid-edit race).
			sub.Status = "skipped"
			sub.Error = "no webhook trigger matches integration_name"
			result.Skipped++
		case fired:
			sub.Status = "fired"
			result.Fired++
		case sawFailure:
			sub.Status = "failed"
			sub.Error = lastErr
			result.Failed++
		case sawFiltered:
			sub.Status = "filtered"
			result.Filtered++
		}
		result.Subscribers = append(result.Subscribers, sub)
	}

	return result, nil
}

func (s *Service) RetriggerWorkflowExecution(ctx *security.RequestContext, accountId, workflowId, executionId string, inputs map[string]any) (string, error) {
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeCreate) &&
		!canRunWorkflows(ctx.GetSecurityContext(), accountId) {
		return "", common.ErrorUnauthorized("account not accessible")
	}

	// 1. Get original execution details
	details, err := s.GetDetailedWorkflowExecution(ctx, accountId, workflowId, executionId)
	if err != nil {
		return "", fmt.Errorf("failed to get original execution details: %w", err)
	}

	// 2. Check status (Must NOT be RUNNING)
	if details.Status == model.WorkflowExecutionStatusRunning {
		return "", common.ErrorBadRequest(fmt.Sprintf("cannot relay running workflow execution %s", executionId))
	}

	// 3. Retrieve the current workflow row for status check, tags, and row
	// metadata. The DEFINITION to run is NOT taken from here — see step 3b.
	wf, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, workflowId)
	if err != nil {
		return "", fmt.Errorf("failed to retrieve workflow definition: %w", err)
	}

	if wf.Status != model.WorkflowStatusActive && wf.Status != model.WorkflowStatusPaused {
		return "", fmt.Errorf("workflow %s is not active or paused", workflowId)
	}
	// A bound automation runs only when its agent starts it.
	if wf.Binding.IsAutomation() {
		return "", errBoundAutomationUnavailable()
	}

	// 3b. Prefer the EXACT version the original execution ran, and re-run that
	// snapshot — not the current live/draft definition. If the pinned version is
	// unavailable (legacy run with no version Memo predating tracking, or a row
	// pruned by the 50-version retention cap), fall back to the LIVE version
	// rather than refusing the retry: exact replay is impossible there anyway, and
	// live is the closest proxy. Mirrors the detail-display fallback above.
	var memo map[string]any
	if details.VersionID != nil && *details.VersionID != "" {
		if pinnedVersion, verr := s.store.GetWorkflowVersionByID(ctx.GetContext(), *details.VersionID); verr == nil && pinnedVersion != nil {
			// Run the pinned snapshot's definition everywhere downstream and stamp
			// its identity so the new run is linked to the version that was retried.
			wf.Definition = pinnedVersion.Definition
			memo = model.WorkflowVersionMemo(pinnedVersion)
		}
	}
	if memo == nil {
		// Pinned version unavailable — run the live version and stamp its identity
		// so the new run is still version-labeled (not unversioned).
		ctx.GetLogger().Warn("retry: pinned version unavailable, falling back to live version",
			"workflow_id", workflowId, "execution_id", executionId)
		execDef, liveMemo, lerr := s.resolveLiveExecution(ctx.GetContext(), workflowId)
		if lerr != nil {
			return "", lerr
		}
		wf.Definition = execDef
		memo = liveMemo
	}
	// As runWorkflow does: an AI-started retry is marked, so it is measured and
	// none of its approvals answers from a mark (#44556).
	if ctx.IsAITriggered() {
		if memo == nil {
			memo = map[string]any{}
		}
		memo[model.MemoWorkflowAITriggered] = true
	}

	// 4. Merge inputs
	mergedInputs := make(map[string]any)
	// Start with original inputs
	for k, v := range details.Inputs {
		mergedInputs[k] = v
	}
	// Override with new inputs
	for k, v := range inputs {
		mergedInputs[k] = v
	}

	// 5. Validate merged inputs against workflow definition
	if err := s.validateWorkflowInputs(wf.Definition.Inputs, mergedInputs); err != nil {
		return "", err
	}

	runWorkflowID := uuid.New().String()

	searchAttributes := make(map[string]any)
	if len(wf.Tags) > 0 {
		var tags []string
		for k, v := range wf.Tags {
			if s, ok := v.(string); ok {
				tags = append(tags, fmt.Sprintf("%s:%s", k, s))
			}
		}
		if len(tags) > 0 {
			searchAttributes[model.SearchAttrExecutionTags] = tags
		}
	}

	searchAttributes[model.SearchAttrTenantID] = ctx.GetSecurityContext().GetTenantId()
	searchAttributes[model.SearchAttrAccountID] = accountId
	searchAttributes[model.SearchAttrWorkflowID] = workflowId
	searchAttributes[model.SearchAttrWorkflowTrigger] = model.WorkflowTriggerManual
	searchAttributes[model.SearchAttrTriggeredBy] = ctx.GetSecurityContext().GetUserId()

	// Determine workflow timeout
	workflowTimeout := 1 * time.Hour // Default
	if wf.Definition.Timeout != "" {
		if d, err := time.ParseDuration(wf.Definition.Timeout); err == nil {
			workflowTimeout = d
		} else {
			slog.Warn("Invalid workflow timeout duration, using default", "timeout", wf.Definition.Timeout, "error", err)
		}
	}

	// `memo` was resolved in step 3b (pinned version, or live-version fallback) and
	// stamps the run's version identity so the execution-detail UI stays accurate.
	options := client.StartWorkflowOptions{
		ID:                       runWorkflowID,
		TaskQueue:                config.Config.RunbookServerTemporalQueue,
		TypedSearchAttributes:    model.ToTypedSearchAttributes(searchAttributes),
		Memo:                     memo,
		WorkflowExecutionTimeout: workflowTimeout,
	}

	// Create a shallow copy of the workflow to ensure we don't modify the original pointer
	wfCopy := *wf

	// IMPORTANT: Deep copy Inputs slice because we will modify elements within it
	if wf.Definition.Inputs != nil {
		newInputs := make([]model.Input, len(wf.Definition.Inputs))
		copy(newInputs, wf.Definition.Inputs)
		wfCopy.Definition.Inputs = newInputs
	}

	// Update default values in definition for execution
	for key, value := range mergedInputs {
		for i, input := range wfCopy.Definition.Inputs {
			if input.ID == key {
				wfCopy.Definition.Inputs[i].Default = value
			}
		}
	}

	wfCopy.AccountID = accountId
	wfCopy.TenantID = ctx.GetSecurityContext().GetTenantId()
	wfCopy.ID = workflowId

	ensureUpdatedByUser(&wfCopy)
	setTriggeredByUser(&wfCopy, ctx.GetSecurityContext().GetUserId())
	wfCopy.RestrictToAccountConfigs = !ctx.GetSecurityContext().HasTenantAccess(security.SecurityAccessTypeRead)
	principal, err := s.runPrincipal(ctx, &wfCopy)
	if err != nil {
		return "", err
	}
	wfCopy.PrincipalUserID = principal

	we, err := s.temporalClient.ExecuteWorkflow(ctx.GetContext(), options, s.workflowExecutor.ExecuteWorkflowInternal, &wfCopy, mergedInputs)
	if err != nil {
		return "", err
	}
	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationManualRun, audit.EventActionExecute, audit.EventStatusSuccess,
		workflowId, nil,
		map[string]any{"workflow_id": workflowId, "workflow_name": wf.Name},
		map[string]any{"execution_id": we.GetRunID(), "replay_of": executionId, "trigger_type": "manual"},
	)
	return we.GetRunID(), nil
}

func (s *Service) DryRunWorkflow(ctx *security.RequestContext, accountId string, request model.DryRunWorkflowRequest) (model.DryRunWorkflowResponse, error) {
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeRead) &&
		!canRunWorkflows(ctx.GetSecurityContext(), accountId) {
		return model.DryRunWorkflowResponse{}, common.ErrorUnauthorized("account not accessible")
	}
	if err := s.assertAIDryRunAllowed(ctx, accountId, request.WorkflowID); err != nil {
		return model.DryRunWorkflowResponse{}, err
	}

	// 1. Validate provided inputs against workflow definition
	if err := s.validateWorkflowInputs(request.Definition.Inputs, request.Inputs); err != nil {
		return model.DryRunWorkflowResponse{}, err
	}

	// 2. Validate task types and parameters
	dummyWf := model.Workflow{
		Definition: request.Definition,
	}
	if err := s.validateTaskTypes(ctx, accountId, dummyWf); err != nil {
		return model.DryRunWorkflowResponse{}, err
	}

	runWorkflowID := "dry-run-" + uuid.New().String()

	searchAttributes := make(map[string]any)
	searchAttributes[model.SearchAttrTenantID] = ctx.GetSecurityContext().GetTenantId()
	searchAttributes[model.SearchAttrAccountID] = accountId
	searchAttributes[model.SearchAttrWorkflowTrigger] = model.WorkflowTriggerManual
	searchAttributes[model.SearchAttrTriggeredBy] = ctx.GetSecurityContext().GetUserId()

	// Determine workflow timeout for dry run
	workflowTimeout := 30 * time.Minute // Default for dry run
	if request.Definition.Timeout != "" {
		if d, err := time.ParseDuration(request.Definition.Timeout); err == nil {
			workflowTimeout = d
		}
	}

	options := client.StartWorkflowOptions{
		ID:                       runWorkflowID,
		TaskQueue:                config.Config.RunbookServerTemporalQueue,
		TypedSearchAttributes:    model.ToTypedSearchAttributes(searchAttributes),
		WorkflowExecutionTimeout: workflowTimeout,
	}

	sourceID, sourceName := s.dryRunSource(ctx, accountId, request.WorkflowID)
	name := request.Name
	if strings.TrimSpace(name) == "" {
		name = sourceName
	}
	wf := model.Workflow{
		ID:                       runWorkflowID,
		TenantID:                 ctx.GetSecurityContext().GetTenantId(),
		AccountID:                accountId,
		Definition:               request.Definition,
		DryRun:                   true,
		Name:                     dryRunWorkflowName(name),
		SourceWorkflowID:         sourceID,
		CreatedBy:                ctx.GetSecurityContext().GetUserId(),
		UpdatedBy:                ctx.GetSecurityContext().GetUserId(),
		RestrictToAccountConfigs: !ctx.GetSecurityContext().HasTenantAccess(security.SecurityAccessTypeRead),
		PrincipalUserID:          ctx.GetSecurityContext().GetUserId(),
	}
	setTriggeredByUser(&wf, ctx.GetSecurityContext().GetUserId())

	run, err := s.temporalClient.ExecuteWorkflow(context.Background(), options, s.workflowExecutor.ExecuteWorkflowInternal, &wf, request.Inputs)
	if err != nil {
		return model.DryRunWorkflowResponse{}, err
	}

	var result string
	err = run.Get(context.Background(), &result)

	response := model.DryRunWorkflowResponse{
		ExecutionID: runWorkflowID,
		Status:      model.WorkflowExecutionStatusCompleted,
	}

	if err != nil {
		response.Status = model.WorkflowExecutionStatusFailed
		response.Error = err.Error()
	}

	// Fetch details from history to populate tasks and inputs
	historyIterator := s.temporalClient.GetWorkflowHistory(ctx.GetContext(), run.GetID(), run.GetRunID(), false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	historyDetails, historyErr := s.processWorkflowHistory(ctx, accountId, historyIterator, request.Definition)
	if historyErr == nil {
		response.Tasks = historyDetails.Tasks
		response.Inputs = historyDetails.Inputs

		if historyDetails.WorkflowResult != nil {
			response.Output = historyDetails.WorkflowResult
		}

		// Use more detailed error from history if available
		if response.Status == model.WorkflowExecutionStatusFailed && historyDetails.Error != "" {
			response.Error = historyDetails.Error
		}
	} else {
		ctx.GetLogger().Warn("failed to get history for dry run", "error", historyErr)
	}

	// For DryRun, history processing might miss tasks because activities are skipped.
	// Try to query the execution trace directly from the workflow.
	if len(response.Tasks) == 0 {
		queryResp, queryErr := s.temporalClient.QueryWorkflow(context.Background(), run.GetID(), run.GetRunID(), "getDryRunTrace")
		if queryErr == nil {
			var trace []model.TaskExecutionDetails
			if err := queryResp.Get(&trace); err == nil {
				// The queried trace never passed through processWorkflowHistory,
				// so it has had no redaction at all.
				RedactSecretsFromTasks(trace, request.Definition)
				ScrubTaskValues(trace, s.secretValues(ctx, accountId))
				response.Tasks = trace
			} else {
				ctx.GetLogger().Warn("failed to deserialize dry run trace", "error", err)
			}
		} else {
			// Query might fail if workflow failed/panic early, or history replay failed.
			ctx.GetLogger().Warn("failed to query dry run trace", "error", queryErr)
		}
	}

	// Fallback for output if history processing didn't capture it (e.g. malformed history or race)
	if response.Output == nil && result != "" {
		var output any
		if err := json.Unmarshal([]byte(result), &output); err == nil {
			response.Output = output
		}
	}

	response.Error = logsafe.ScrubSecretValues(response.Error, s.secretValues(ctx, accountId))

	return response, nil
}

// The event type optimization triggers are registered under — hardcoded in
// WorkflowDao.FindEventTriggers and published by the recommendation poller.
const optimizationEventType = "optimization.recommendation"

// CheckTriggerMatch reports whether a payload would fire the given trigger. Replays
// the gates EventRegistry.Match applies, in order, with the same evaluator. Read-only:
// nothing stored, no run, no tenant data read. Tenancy is checked here instead.
func (s *Service) CheckTriggerMatch(ctx *security.RequestContext, accountId string, request model.CheckTriggerMatchRequest) (model.CheckTriggerMatchResponse, error) {
	if !ctx.GetSecurityContext().CanAccessAccount(accountId, security.SecurityAccessTypeRead) {
		return model.CheckTriggerMatchResponse{}, common.ErrorUnauthorized("account not accessible")
	}
	if request.Payload == nil {
		return model.CheckTriggerMatchResponse{}, fmt.Errorf("payload is required")
	}

	var filter string
	switch request.TriggerType {
	case model.WorkflowTriggerEvent:
		if resp, done := checkEventTriggerGates(request); done {
			return resp, nil
		}
		filter, _ = request.Params["filter"].(string)
		if filter == "" {
			if len(model.Trigger{Params: request.Params}.EventTypes()) == 0 {
				// Registry.Refresh drops these — an unfiltered wildcard would match
				// every event in the account, so it is never registered.
				return model.CheckTriggerMatchResponse{
					Gate:   model.CheckTriggerGateFilter,
					Reason: "this trigger has neither an event type nor a filter, so it is never registered and fires on nothing",
				}, nil
			}
		}

	case model.WorkflowTriggerOptimization:
		// Registered under a fixed event type, so other types never reach them.
		if payloadType, _ := request.Payload["event_type"].(string); payloadType != "" && payloadType != optimizationEventType {
			return model.CheckTriggerMatchResponse{
				Gate:   model.CheckTriggerGateEventType,
				Reason: fmt.Sprintf("this payload's type is '%s', but optimization triggers only receive '%s' events", payloadType, optimizationEventType),
			}, nil
		}

		// Dropdowns become one Jinja expression when the registry loads the rule.
		paramsJSON, err := json.Marshal(request.Params)
		if err != nil {
			return model.CheckTriggerMatchResponse{}, fmt.Errorf("invalid trigger params: %w", err)
		}
		filter = storage.BuildOptimizationFilter(string(paramsJSON))
		if filter == "" {
			return model.CheckTriggerMatchResponse{
				Gate:   model.CheckTriggerGateFilter,
				Reason: "this trigger has no category, rule, cluster or filter set, so it is never registered and fires on nothing",
			}, nil
		}

	default:
		return model.CheckTriggerMatchResponse{}, fmt.Errorf("trigger type '%s' cannot be checked against a payload", request.TriggerType)
	}

	if resp, done := checkTriggerAccountGate(request, accountId); done {
		return resp, nil
	}

	if filter == "" {
		return model.CheckTriggerMatchResponse{Matched: true, Gate: model.CheckTriggerGateFilter, Reason: "no filter is set, so every event of this type matches"}, nil
	}

	query, err := events.CompileFilter(filter)
	if err != nil {
		return model.CheckTriggerMatchResponse{Gate: model.CheckTriggerGateFilter, Filter: filter, Error: err.Error()}, nil
	}
	matched, err := events.EvaluateFilter(query, request.Payload)
	if err != nil {
		return model.CheckTriggerMatchResponse{Gate: model.CheckTriggerGateFilter, Filter: filter, Error: err.Error()}, nil
	}

	resp := model.CheckTriggerMatchResponse{Matched: matched, Filter: filter}
	if !matched {
		resp.Gate = model.CheckTriggerGateFilter
		resp.Reason = "the filter did not evaluate to true for this payload"
	}
	return resp, nil
}

// checkTriggerAccountGate mirrors the registry's account check: the payload's account
// (account_id, else cloud_account_id, as the consumer resolves it) must be one the trigger listens to.
func checkTriggerAccountGate(request model.CheckTriggerMatchRequest, workflowAccountID string) (model.CheckTriggerMatchResponse, bool) {
	payloadAccount, _ := request.Payload["account_id"].(string)
	if payloadAccount == "" {
		payloadAccount, _ = request.Payload["cloud_account_id"].(string)
	}
	if payloadAccount == "" {
		return model.CheckTriggerMatchResponse{
			Gate:   model.CheckTriggerGateAccount,
			Reason: "this payload has no account_id or cloud_account_id, so it cannot be routed to any automation",
		}, true
	}
	trigger := model.Trigger{Type: request.TriggerType, Params: request.Params}
	if !slices.Contains(trigger.ListenAccounts(workflowAccountID), payloadAccount) {
		return model.CheckTriggerMatchResponse{
			Gate:   model.CheckTriggerGateAccount,
			Reason: fmt.Sprintf("this event is from account '%s', which this automation does not listen to", payloadAccount),
		}, true
	}
	return model.CheckTriggerMatchResponse{}, false
}

// checkEventTriggerGates applies the event-type and lifecycle-phase gates, returning
// done=true with the rejection when one fails.
func checkEventTriggerGates(request model.CheckTriggerMatchRequest) (model.CheckTriggerMatchResponse, bool) {
	// The consumer falls back to aggregation_key when event_type is absent.
	payloadType, _ := request.Payload["event_type"].(string)
	if payloadType == "" {
		payloadType, _ = request.Payload["aggregation_key"].(string)
	}
	// An empty params.event_type is a wildcard rule: evaluated against every event.
	if triggerTypes := (model.Trigger{Params: request.Params}).EventTypes(); len(triggerTypes) > 0 && !slices.Contains(triggerTypes, payloadType) {
		return model.CheckTriggerMatchResponse{
			Gate:   model.CheckTriggerGateEventType,
			Reason: fmt.Sprintf("this event's type is '%s', but the trigger listens for '%s'", payloadType, strings.Join(triggerTypes, "', '")),
		}, true
	}

	// Lifecycle phase — exact match, both sides defaulting to event.created.
	triggerPhase := string(model.DefaultLifecyclePhase)
	if p, ok := request.Params["on"].(string); ok && p != "" {
		triggerPhase = p
	}
	payloadPhase := string(model.DefaultLifecyclePhase)
	if p, ok := request.Payload["lifecycle_phase"].(string); ok && p != "" {
		payloadPhase = p
	}
	if triggerPhase != payloadPhase {
		return model.CheckTriggerMatchResponse{
			Gate:   model.CheckTriggerGatePhase,
			Reason: fmt.Sprintf("this payload is at lifecycle phase '%s', but the trigger fires at '%s'", payloadPhase, triggerPhase),
		}, true
	}

	return model.CheckTriggerMatchResponse{}, false
}

// DryRunWorkflowAsync starts a dry-run workflow in Temporal and returns immediately
// with the workflow ID and execution ID for polling. The caller should use
// GetDetailedWorkflowExecution to poll for the result.
func (s *Service) DryRunWorkflowAsync(ctx *security.RequestContext, accountId string, request model.DryRunWorkflowRequest) (string, string, error) {
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeRead) &&
		!canRunWorkflows(ctx.GetSecurityContext(), accountId) {
		return "", "", common.ErrorUnauthorized("account not accessible")
	}
	if err := s.assertAIDryRunAllowed(ctx, accountId, request.WorkflowID); err != nil {
		return "", "", err
	}

	// Validate provided inputs against workflow definition
	if err := s.validateWorkflowInputs(request.Definition.Inputs, request.Inputs); err != nil {
		return "", "", err
	}

	// Validate task types and parameters
	dummyWf := model.Workflow{
		Definition: request.Definition,
	}
	if err := s.validateTaskTypes(ctx, accountId, dummyWf); err != nil {
		return "", "", err
	}

	runWorkflowID := "dry-run-" + uuid.New().String()

	searchAttributes := make(map[string]any)
	searchAttributes[model.SearchAttrTenantID] = ctx.GetSecurityContext().GetTenantId()
	searchAttributes[model.SearchAttrAccountID] = accountId
	searchAttributes[model.SearchAttrWorkflowTrigger] = model.WorkflowTriggerManual
	searchAttributes[model.SearchAttrTriggeredBy] = ctx.GetSecurityContext().GetUserId()
	searchAttributes[model.SearchAttrWorkflowID] = runWorkflowID

	// Determine workflow timeout for dry run
	workflowTimeout := 30 * time.Minute
	if request.Definition.Timeout != "" {
		if d, err := time.ParseDuration(request.Definition.Timeout); err == nil {
			workflowTimeout = d
		}
	}

	options := client.StartWorkflowOptions{
		ID:                       runWorkflowID,
		TaskQueue:                config.Config.RunbookServerTemporalQueue,
		TypedSearchAttributes:    model.ToTypedSearchAttributes(searchAttributes),
		WorkflowExecutionTimeout: workflowTimeout,
	}

	sourceID, sourceName := s.dryRunSource(ctx, accountId, request.WorkflowID)
	name := request.Name
	if strings.TrimSpace(name) == "" {
		name = sourceName
	}
	wf := model.Workflow{
		ID:                       runWorkflowID,
		TenantID:                 ctx.GetSecurityContext().GetTenantId(),
		AccountID:                accountId,
		Definition:               request.Definition,
		DryRun:                   true,
		Name:                     dryRunWorkflowName(name),
		SourceWorkflowID:         sourceID,
		CreatedBy:                ctx.GetSecurityContext().GetUserId(),
		UpdatedBy:                ctx.GetSecurityContext().GetUserId(),
		RestrictToAccountConfigs: !ctx.GetSecurityContext().HasTenantAccess(security.SecurityAccessTypeRead),
		PrincipalUserID:          ctx.GetSecurityContext().GetUserId(),
	}
	setTriggeredByUser(&wf, ctx.GetSecurityContext().GetUserId())

	run, err := s.temporalClient.ExecuteWorkflow(context.Background(), options, s.workflowExecutor.ExecuteWorkflowInternal, &wf, request.Inputs)
	if err != nil {
		return "", "", err
	}

	return runWorkflowID, run.GetRunID(), nil
}

// dryRunSource returns the saved automation a dry run names, and its name, when
// it exists in the account; "" otherwise, so a stale or foreign id is never linked.
func (s *Service) dryRunSource(ctx *security.RequestContext, accountId, workflowID string) (string, string) {
	if workflowID == "" {
		return "", ""
	}
	wf, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, workflowID)
	if err != nil || wf == nil {
		ctx.GetLogger().Warn("dry run names an automation that was not found; treating it as unsaved", "workflow_id", workflowID, "error", err)
		return "", ""
	}
	return wf.ID, wf.Name
}

// dryRunWorkflowName uses the supplied automation name, falling back to a
// readable placeholder when empty.
func dryRunWorkflowName(name string) string {
	if strings.TrimSpace(name) != "" {
		return name
	}
	return "Untitled automation"
}

// escapeTemporalString escapes a value for a single-quoted string literal in a
// Temporal visibility query. Temporal parses the query with a MySQL-style
// tokenizer, which reads a backslash as an escape character as well as a doubled
// quote, so both are escaped: backslashes first, then quotes. Every value written
// into a visibility query goes through this.
func escapeTemporalString(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), "'", "''")
}

// temporalIDPattern matches the IDs a caller passes to the execution APIs:
// UUIDs, and UUIDs with a prefix such as "dry-run-" or "workflow-schedule-".
var temporalIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,254}$`)

// checkTemporalIDs refuses a caller-supplied ID that is not a plain ID, before
// any visibility query is built from it.
func checkTemporalIDs(ids ...string) error {
	for _, id := range ids {
		if !temporalIDPattern.MatchString(id) {
			return common.ErrorBadRequest("invalid id")
		}
	}
	return nil
}

// validateWorkflowInputs checks if the provided inputs conform to the workflow's defined inputs.
func (s *Service) validateWorkflowInputs(definedInputs []model.Input, providedParams map[string]any) error {
	for _, input := range definedInputs {
		val, exists := providedParams[input.ID]

		if input.Required {
			// Check if input is provided OR if a default value exists
			if (!exists || val == nil) && input.Default == nil {
				return common.ErrorBadRequest(fmt.Sprintf("required input '%s' is missing", input.ID))
			}
			// For string types, check if empty string.
			// Note: If input.Default is defined, we assume it's valid.
			// If user provided explicitly empty string "", that might be invalid if required.
			if input.Type == "string" {
				if exists && val != nil {
					if strVal, ok := val.(string); ok && strVal == "" {
						return common.ErrorBadRequest(fmt.Sprintf("required string input '%s' cannot be empty", input.ID))
					}
				} else if input.Default != nil {
					// If relying on default, check if default is empty string (though definition validtion should catch this)
					if defStr, ok := input.Default.(string); ok && defStr == "" {
						// This arguably should be allowed if default is explicitly "", but usually required means non-empty.
						// Let's keep it strict: required means non-empty value eventually.
						return common.ErrorBadRequest(fmt.Sprintf("required input '%s' is missing and default is empty", input.ID))
					}
				}
			}
		}

		if exists && val != nil { // Only validate type if the value is provided
			switch input.Type {
			case "string":
				if _, ok := val.(string); !ok {
					return common.ErrorBadRequest(fmt.Sprintf("input '%s' must be a string, got %T", input.ID, val))
				}
			case "int":
				// JSON unmarshals numbers to float64 by default.
				// We accept either float64 or int for flexibility.
				if _, ok := val.(float64); !ok {
					if _, ok := val.(int); !ok {
						return common.ErrorBadRequest(fmt.Sprintf("input '%s' must be an integer, got %T", input.ID, val))
					}
				}
			case "bool":
				if _, ok := val.(bool); !ok {
					return common.ErrorBadRequest(fmt.Sprintf("input '%s' must be a boolean, got %T", input.ID, val))
				}
			case "json":
				// Attempt to marshal and unmarshal to ensure it's valid JSON
				// This handles cases where 'val' might be a string that needs parsing or an object.
				jsonBytes, err := json.Marshal(val)
				if err != nil {
					return common.ErrorBadRequest(fmt.Sprintf("input '%s' could not be marshaled to JSON: %v", input.ID, err))
				}
				var temp any
				if err := json.Unmarshal(jsonBytes, &temp); err != nil {
					return common.ErrorBadRequest(fmt.Sprintf("input '%s' must be valid JSON, parsing failed: %v", input.ID, err))
				}
			case "object": // Alias for JSON object
				// Check if it's a map (JSON object)
				if _, ok := val.(map[string]any); !ok {
					// Also check if it's a string that can be unmarshaled into a map
					if strVal, ok := val.(string); ok {
						var tempMap map[string]any
						if err := json.Unmarshal([]byte(strVal), &tempMap); err != nil {
							return common.ErrorBadRequest(fmt.Sprintf("input '%s' must be a JSON object, parsing failed: %v", input.ID, err))
						}
					} else {
						return common.ErrorBadRequest(fmt.Sprintf("input '%s' must be a JSON object, got %T", input.ID, val))
					}
				}
			case "array": // New case for JSON arrays
				if _, ok := val.([]any); !ok {
					// Also check if it's a string that can be unmarshaled into a slice
					if strVal, ok := val.(string); ok {
						var tempSlice []any
						if err := json.Unmarshal([]byte(strVal), &tempSlice); err != nil {
							return common.ErrorBadRequest(fmt.Sprintf("input '%s' must be a JSON array, parsing failed: %v", input.ID, err))
						}
					} else {
						return common.ErrorBadRequest(fmt.Sprintf("input '%s' must be a JSON array, got %T", input.ID, val))
					}
				}

			// Add other types as needed
			default:
				// If type is unspecified, or a custom type, we just pass through for now.
				// For now, only validate explicitly defined types.
				slog.Warn("Unhandled input type during validation", "inputType", input.Type, "inputID", input.ID)
			}
		}
	}
	return nil
}

// ResolveReadableAccounts turns the account filter sent by a tenant-level
// listing into the concrete set of accounts to query.
//
// `requested` empty  → every account the caller can read (the tenant-level default).
// `requested` set    → the requested accounts, minus any the caller can't read.
//
// It deliberately does NOT fall back to HasTenantAccess the way configAccountScope
// does: that would 401 account admins, who are exactly the users the account
// filter exists for. An empty result is an authorization failure rather than an
// empty page — a caller with no readable accounts should be told so, and an
// unbounded `account_id = ANY('{}')` is a bug we want surfaced, not answered.
func ResolveReadableAccounts(ctx *security.RequestContext, requested []string) ([]string, error) {
	scope, err := ResolveAccountScope(ctx, requested)
	if err != nil {
		return nil, err
	}
	return scope.AccountIDs, nil
}

// AccountScope is a resolved account filter.
type AccountScope struct {
	// AccountIDs is the concrete set to filter on. Never empty.
	AccountIDs []string
	// TenantWide reports that AccountIDs is exactly "every account in the
	// tenant": the caller holds tenant-level read and asked for no subset. A
	// query that already scopes by tenant can then drop the per-account
	// predicate entirely — it is equivalent, and it avoids enumerating every
	// account of a large tenant into the query.
	TenantWide bool
}

// ResolveAccountScope is ResolveReadableAccounts plus the tenant-wide signal.
func ResolveAccountScope(ctx *security.RequestContext, requested []string) (AccountScope, error) {
	sc := ctx.GetSecurityContext()

	// Built-in account scope UNION the accounts a dynamic-RBAC workflows grant
	// reaches. ListAccountIds() alone is empty for a pure custom-role holder, so
	// every tenant-level listing would answer "no accessible accounts" for exactly
	// the users the grant was created for.
	readable := readableWorkflowAccounts(sc)
	if len(readable) == 0 {
		return AccountScope{}, common.ErrorUnauthorized("no accessible accounts")
	}

	// A tenant-global workflows grant reads the whole tenant, so it earns the same
	// drop-the-per-account-predicate shortcut as a built-in tenant read role. An
	// account-scoped grant must NOT: its accounts stay enumerated.
	tenantWide := sc.HasTenantAccess(security.SecurityAccessTypeRead) || hasTenantWideWorkflowsGrant(sc)

	if len(requested) == 0 {
		return AccountScope{
			AccountIDs: readable,
			TenantWide: tenantWide,
		}, nil
	}

	scoped := make([]string, 0, len(requested))
	for _, accountId := range requested {
		if accountId == "" {
			continue
		}
		if !sc.CanReadAccountData(accountId, workflowsModule) {
			continue
		}
		scoped = append(scoped, accountId)
	}
	if len(scoped) == 0 {
		return AccountScope{}, common.ErrorUnauthorized("account not accessible")
	}

	// Selecting every account you can see is the same request as selecting
	// none — the account filter's per-provider "Select All" makes that a click
	// away, and on a large tenant enumerating the result would blow the
	// downstream filter-size cap for no reason.
	if len(scoped) == len(readable) && tenantWide {
		return AccountScope{AccountIDs: scoped, TenantWide: true}, nil
	}

	return AccountScope{AccountIDs: scoped}, nil
}

// ListWorkflows lists automations across `accountIds`. The Automations page is
// tenant-level with an account filter (#35113), so an empty `accountIds` means
// "every account this caller can read" rather than "none".
func (s *Service) ListWorkflows(ctx *security.RequestContext, accountIds []string, request model.ListWorkflowRequest) (model.ListWorkflowResponse, error) {
	scopedAccountIds, err := ResolveReadableAccounts(ctx, accountIds)
	if err != nil {
		return model.ListWorkflowResponse{}, err
	}

	if request.Limit <= 0 {
		request.Limit = 50
	}

	workflows, totalCount, err := s.store.List(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), scopedAccountIds, request)
	if err != nil {
		return model.ListWorkflowResponse{}, err
	}
	for i := range workflows {
		if workflows[i].Tags == nil {
			workflows[i].Tags = make(map[string]any)
		}
		if workflows[i].Definition.Inputs == nil {
			workflows[i].Definition.Inputs = []model.Input{}
		}
		if workflows[i].Definition.Triggers == nil {
			workflows[i].Definition.Triggers = []model.Trigger{}
		}
		if workflows[i].Definition.Tasks == nil {
			workflows[i].Definition.Tasks = []model.Task{}
		}
		if workflows[i].Definition.Version == "" {
			workflows[i].Definition.Version = "v1"
		}
		workflows[i].LastExecutionFailedStepCount = failedStepCountFromStatusMessage(workflows[i].LastExecutionStatus, workflows[i].LastExecutionStatusMessage)
	}

	// Reconcile stale RUNNING statuses by checking Temporal's actual execution status.
	// When WorkflowExecutionTimeout fires, Temporal terminates the workflow server-side
	// without running cleanup code, leaving last_execution_status as RUNNING in the DB.
	s.reconcileRunningStatuses(ctx, workflows)

	var nextPageToken string
	if len(workflows) == request.Limit {
		offset, _ := strconv.Atoi(request.NextPageToken)
		nextPageToken = strconv.Itoa(offset + request.Limit)
	}

	return model.ListWorkflowResponse{
		Workflows:     workflows,
		NextPageToken: nextPageToken,
		TotalCount:    totalCount,
	}, nil
}

// reconcileRunningStatuses checks workflows with RUNNING status against Temporal
// to fix stale statuses caused by server-side timeouts or terminations.
// NOTE: This makes one Temporal visibility query per RUNNING workflow. This is acceptable
// because (a) very few workflows are in RUNNING state at any time, and (b) after the first
// reconciliation the DB is corrected so subsequent calls won't re-query for that workflow.
// A page can span several accounts, so the visibility query is built from each
// row's own account rather than a single page-level one.
func (s *Service) reconcileRunningStatuses(ctx *security.RequestContext, workflows []model.Workflow) {
	tenantID := ctx.GetSecurityContext().GetTenantId()
	for i := range workflows {
		if workflows[i].LastExecutionStatus != model.WorkflowExecutionStatusRunning {
			continue
		}

		query := fmt.Sprintf("%s='%s' AND %s='%s' AND %s='%s'",
			model.SearchAttrTenantID, escapeTemporalString(tenantID),
			model.SearchAttrAccountID, escapeTemporalString(workflows[i].AccountID),
			model.SearchAttrWorkflowID, escapeTemporalString(workflows[i].ID))

		resp, err := s.temporalClient.ListWorkflow(ctx.GetContext(), &workflowservice.ListWorkflowExecutionsRequest{
			Query:    query,
			PageSize: 1,
		})
		if err != nil || resp == nil || len(resp.Executions) == 0 {
			continue
		}

		latestExec := resp.Executions[0]
		latestStatus := mapTemporalStatusToModelStatus(latestExec.GetStatus())
		if latestStatus == model.WorkflowExecutionStatusRunning {
			continue
		}

		// Status is stale — update the workflow in the response
		workflows[i].LastExecutionStatus = latestStatus

		var runVersion *int
		if latestExec.Memo != nil {
			if val, ok := latestExec.Memo.Fields[model.MemoWorkflowVersionNumber]; ok {
				var vn int64
				if err := s.dataConverter.FromPayload(val, &vn); err == nil {
					v := int(vn)
					runVersion = &v
					workflows[i].LastExecutionVersion = &v
				}
			}
		}

		// Asynchronously update the DB so future reads are correct
		wfID := workflows[i].ID
		wfAccountID := workflows[i].AccountID
		closeTime := time.Now().UTC()
		if latestExec.CloseTime != nil {
			closeTime = latestExec.CloseTime.AsTime()
		}
		var statusMessage string
		switch latestStatus {
		case model.WorkflowExecutionStatusTimedOut:
			statusMessage = "Workflow execution timed out"
		case model.WorkflowExecutionStatusCompleted:
			failed := s.failedStepsFromMemo(latestExec.Memo)
			statusMessage = failedStepsStatusMessage(failed)
			workflows[i].LastExecutionFailedStepCount = failed.FailedStepCount
		}
		go func() {
			dbCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := s.store.SetLastExecutionStatus(dbCtx, tenantID, wfAccountID, wfID, latestStatus, closeTime, statusMessage, runVersion); err != nil {
				slog.Error("Failed to reconcile stale workflow status", "workflowID", wfID, "error", err)
			}
		}()
	}
}

// GetWorkflowAccount resolves a workflow id to its account for a link that carries
// none. A workflow the caller cannot read is reported as sql.ErrNoRows, like a missing one.
func (s *Service) GetWorkflowAccount(ctx *security.RequestContext, id string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("id is required")
	}
	// Same account set the Automations list uses, so the link and the list agree.
	scope, err := ResolveAccountScope(ctx, nil)
	if err != nil {
		return "", sql.ErrNoRows
	}
	accountID, err := s.store.FindAccountID(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), id)
	if err != nil {
		return "", err
	}
	if !scope.TenantWide && !slices.Contains(scope.AccountIDs, accountID) {
		return "", sql.ErrNoRows
	}
	return accountID, nil
}

func (s *Service) GetWorkflow(ctx *security.RequestContext, accountId, id string) (*model.Workflow, error) {
	if !ctx.GetSecurityContext().CanReadAccountData(accountId, "workflows") {
		return nil, common.ErrorUnauthorized("account not accessible")
	}

	if accountId == "" || id == "" {
		return nil, fmt.Errorf("tenantId, accountId, id are required")
	}
	wf, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id)
	if err != nil {
		return nil, err
	}

	if wf.Tags == nil {
		wf.Tags = make(map[string]any)
	}

	// Ensure slices within WorkflowDefinition are not nil
	if wf.Definition.Inputs == nil {
		wf.Definition.Inputs = []model.Input{}
	}
	if wf.Definition.Triggers == nil {
		wf.Definition.Triggers = []model.Trigger{}
	}
	if wf.Definition.Tasks == nil {
		wf.Definition.Tasks = []model.Task{}
	}

	if wf.Definition.Version == "" {
		wf.Definition.Version = "v1"
	}

	// The approval steps marked to run without asking, for the editor.
	if skips, err := s.store.ListApprovalSkips(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id); err != nil {
		ctx.GetLogger().Warn("approval skip: marks not read", "workflow_id", id, "error", err)
	} else if len(skips) > 0 {
		wf.ApprovalSkips = s.namedApprovalSkips(ctx, skips)
	}

	// If the workflow has a schedule, try to get the next execution time.
	// We scan all possible schedules (legacy and indexed) and pick the earliest next run.
	var earliestNextRun *time.Time

	// Check legacy
	legacyScheduleID := "workflow-schedule-" + id
	if desc, err := s.temporalClient.ScheduleClient().GetHandle(ctx.GetContext(), legacyScheduleID).Describe(ctx.GetContext()); err == nil {
		if len(desc.Info.NextActionTimes) > 0 {
			next := desc.Info.NextActionTimes[0]
			earliestNextRun = &next
		}
	}

	// Check indexed schedules (scan up to 10 for example, or count triggers)
	// We can limit scan to number of schedule triggers defined in workflow, assuming consistency.
	scheduleTriggers := 0
	for _, t := range wf.Definition.Triggers {
		if t.Type == model.WorkflowTriggerSchedule {
			scheduleTriggers++
		}
	}

	for i := 0; i < scheduleTriggers; i++ {
		sid := fmt.Sprintf("workflow-schedule-%s-%d", id, i)
		if desc, err := s.temporalClient.ScheduleClient().GetHandle(ctx.GetContext(), sid).Describe(ctx.GetContext()); err == nil {
			if len(desc.Info.NextActionTimes) > 0 {
				next := desc.Info.NextActionTimes[0]
				if earliestNextRun == nil || next.Before(*earliestNextRun) {
					earliestNextRun = &next
				}
			}
		}
	}

	if earliestNextRun != nil {
		if wf.TriggerDetails == nil {
			wf.TriggerDetails = &model.TriggerInfo{}
		}
		wf.TriggerDetails.NextScheduledRun = earliestNextRun
	}

	return wf, nil
}

func (s *Service) UpdateWorkflow(ctx *security.RequestContext, accountId, id string, workflow model.Workflow) (model.Workflow, error) {
	// Snapshot the pre-edit state for the audit row. Tolerate a lookup miss
	// (sql.ErrNoRows) — updateWorkflowInternal will surface the real error;
	// we only need prevSnap for the audit and a nil snapshot is fine if the
	// workflow is missing.
	var prevSnap map[string]any
	if existing, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id); err == nil {
		prevSnap = workflowAuditSnapshot(existing)
	}
	updated, err := s.updateWorkflowInternal(ctx, accountId, id, workflow)
	if err != nil {
		return updated, err
	}
	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationUpdate, audit.EventActionUpdate, audit.EventStatusSuccess,
		id, prevSnap, workflowAuditSnapshot(&updated), nil,
	)
	return updated, nil
}

// updateWorkflowInternal is the shared update path for user saves and version
// restores. It only mutates the draft (workflows.definition) — no version row
// is written here. Publishing is a separate, explicit action (see
// PublishWorkflow / Service.SetLiveWorkflowVersion).
func (s *Service) updateWorkflowInternal(ctx *security.RequestContext, accountId, id string, workflow model.Workflow) (model.Workflow, error) {
	if accountId == "" || id == "" {
		return model.Workflow{}, fmt.Errorf("tenantId, accountId, id are required")
	}
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeUpdate) &&
		!canWriteWorkflows(ctx.GetSecurityContext(), accountId) {
		return model.Workflow{}, common.ErrorUnauthorized("account not accessible")
	}

	workflow.UpdatedBy = ctx.GetSecurityContext().GetUserId()

	// Check if workflow exists
	existingWf, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Workflow{}, fmt.Errorf("workflow with ID %s not found: %w", id, sql.ErrNoRows)
		}
		return model.Workflow{}, err
	}

	// Preserve Status if not provided or validate if provided
	if workflow.Status == "" {
		workflow.Status = existingWf.Status
	} else {
		validStatuses := []model.WorkflowStatus{model.WorkflowStatusActive, model.WorkflowStatusPaused, model.WorkflowStatusInactive}
		isValidStatus := false
		for _, status := range validStatuses {
			if workflow.Status == status {
				isValidStatus = true
				break
			}
		}
		if !isValidStatus {
			return model.Workflow{}, fmt.Errorf("invalid workflow status: %s", workflow.Status)
		}
	}
	// An AI edit cannot switch an automation on either: ACTIVE is kept only when the
	// automation already is. Activating stays its own step, which asks the user.
	if ctx.IsAITriggered() && workflow.Status == model.WorkflowStatusActive && existingWf.Status != model.WorkflowStatusActive {
		workflow.Status = existingWf.Status
	}
	// Always preserve LastExecutionStatus (system managed)
	workflow.LastExecutionStatus = existingWf.LastExecutionStatus

	// Preserve Description when the payload omits it. It is a *string, so a caller
	// clearing the description sends "" — an absent key is not the same statement,
	// and reading it as one wiped the column for every caller that sends the
	// {name, definition} pair the AI's workflow_update builds.
	if workflow.Description == nil {
		workflow.Description = existingWf.Description
	}

	// ai_invocable is a grant a human makes in the settings UI, so an AI-originated
	// update never changes it, in either direction. That closes both halves at once:
	// the AI editing a definition cannot silently revoke the opt-in (the payload it
	// builds omits the field, and an absent bool is indistinguishable from false),
	// and it cannot grant itself one either.
	//
	// Deliberately keyed on the request being AI-originated rather than on the field
	// being absent: a plain bool cannot tell absent from false, and of the two
	// readings, "a non-AI caller that omits it means false" is the safe one — it
	// revokes rather than grants.
	//
	// The one case where the grant does not survive is an edit that leaves the
	// definition unable to support it — no llm_description, or no manual trigger.
	// Carrying the flag through then would fail the whole save on struct validation
	// instead of the edit landing, and dropping it is what the settings UI already
	// does when those preconditions stop holding.
	if ctx.IsAITriggered() {
		workflow.AIInvocable = existingWf.AIInvocable && workflow.Definition.SupportsAIInvocation()
		// ai_auto_approve is the same kind of grant and moves with it: preserved
		// from the existing row on an AI edit, and cleared whenever the
		// invocation grant it modifies is cleared.
		workflow.AIAutoApprove = existingWf.AIAutoApprove && workflow.AIInvocable
	}

	if workflow.Definition.Version == "" {
		workflow.Definition.Version = "v1"
	}

	normalizeWebhookTriggers(id, &workflow)
	normalizeWebhookTriggers(id, existingWf) // Normalize existing to facilitate matching

	if err := enforceWebhookSecrets(&workflow, existingWf, id); err != nil {
		return model.Workflow{}, err
	}

	if err := s.ValidateWorkflow(ctx, accountId, workflow); err != nil {
		return model.Workflow{}, err
	}

	// Validate schedule trigger inputs before saving
	for i, trigger := range workflow.Definition.Triggers {
		if trigger.Type == model.WorkflowTriggerSchedule {
			inputs := make(map[string]any)
			for k, v := range trigger.Params {
				if k != "cron" && k != "overlap_policy" && k != "catchup_window" {
					inputs[k] = v
				}
			}
			if err := s.validateWorkflowInputs(workflow.Definition.Inputs, inputs); err != nil {
				return model.Workflow{}, fmt.Errorf("invalid inputs for schedule trigger index %d: %w", i, err)
			}
		}
	}

	err = s.store.Update(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id, workflow)
	if err != nil {
		return model.Workflow{}, err
	}
	// A save that changes what a mark was checked on takes the mark away.
	s.clearStaleApprovalSkips(ctx, accountId, id, workflow.Definition)

	// Cleanup removed webhook triggers
	newWebhookTriggers := make(map[string]bool)
	for _, t := range workflow.Definition.Triggers {
		if t.Type == model.WorkflowTriggerWebhook {
			if t.Internal != nil && t.Internal.Name != "" {
				newWebhookTriggers[t.Internal.Name] = true
			}
		}
	}

	autoManagedPrefix := fmt.Sprintf("wf-%s-", id)
	for _, t := range existingWf.Definition.Triggers {
		if t.Type == model.WorkflowTriggerWebhook {
			if t.Internal == nil || t.Internal.Name == "" {
				// This should not happen if normalizeWebhookTriggers was called correctly.
				// If it happens, it indicates a workflow definition error or bug in normalization.
				slog.Warn("webhook trigger missing internal name in existing workflow during update cleanup", "workflowID", id)
				continue
			}
			integrationID := t.Internal.Name

			if !newWebhookTriggers[integrationID] {
				// Only delete auto-managed integrations (the wf-{id}- prefix
				// signals one this server created with the workflow). For
				// user-managed integrations (created via the Integrations
				// tab and shared with this workflow), leave them — the
				// user owns them and may reuse them elsewhere.
				if !strings.HasPrefix(integrationID, autoManagedPrefix) {
					continue
				}
				err := integrations.DeleteWorkflowWebhookTrigger(ctx, accountId, integrationID)
				if err != nil {
					// Log error but don't fail update (best effort cleanup)
					slog.Warn("failed to delete webhook trigger during update", "workflowID", id, "integrationID", integrationID, "error", err)
				}
			}
		}
	}

	workflow.TenantID = ctx.GetSecurityContext().GetTenantId()
	workflow.AccountID = accountId
	workflow.ID = id
	_, _, err = s.handleWorkflowTrigger(ctx, id, ctx.GetSecurityContext().GetTenantId(), accountId, &workflow)
	if err != nil {
		return workflow, err
	}

	if workflow.Tags == nil {
		workflow.Tags = make(map[string]any)
	}

	// Ensure slices within WorkflowDefinition are not nil
	if workflow.Definition.Inputs == nil {
		workflow.Definition.Inputs = []model.Input{}
	}
	if workflow.Definition.Triggers == nil {
		workflow.Definition.Triggers = []model.Trigger{}
	}
	if workflow.Definition.Tasks == nil {
		workflow.Definition.Tasks = []model.Task{}
	}

	if workflow.Definition.Version == "" {
		workflow.Definition.Version = "v1"
	}

	// Audit emit is the caller's responsibility — UpdateWorkflow tags it as a
	// user "edit", RestoreWorkflowVersion tags it as a "restore_version", and
	// any future caller (e.g. a system-driven status flip) tags its own intent.
	// Emitting here would double-fire on restores and lose the action context
	// every other caller needs.
	return workflow, nil
}

// ListWorkflowCallers returns workflows in the same account whose definition
// contains a `core.call-workflow` task referencing the given workflow's name.
// Used by the UI as a "where used" pre-check before deleting or renaming so
// the user sees which callers will silently break.
//
// Permission model matches GetWorkflow (read): a caller who can see the target
// workflow can see what references it; we don't expose any names they couldn't
// already enumerate via workflow_list.
//
// Caveats: templated `workflow_name` values (`{{ ... }}`) can't be resolved
// statically and are excluded — UI should note that the list is best-effort.
func (s *Service) ListWorkflowCallers(ctx *security.RequestContext, accountId, id string) (model.ListWorkflowCallersResponse, error) {
	if !ctx.GetSecurityContext().CanReadAccountData(accountId, "workflows") {
		return model.ListWorkflowCallersResponse{}, common.ErrorUnauthorized("account not accessible")
	}
	tenantID := ctx.GetSecurityContext().GetTenantId()
	wf, err := s.store.Find(ctx.GetContext(), tenantID, accountId, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.ListWorkflowCallersResponse{}, fmt.Errorf("workflow with ID %s not found: %w", id, sql.ErrNoRows)
		}
		return model.ListWorkflowCallersResponse{}, fmt.Errorf("failed to retrieve workflow: %w", err)
	}
	callers, err := s.store.ListCallers(ctx.GetContext(), tenantID, accountId, wf.Name)
	if err != nil {
		return model.ListWorkflowCallersResponse{}, fmt.Errorf("failed to list callers: %w", err)
	}
	// Exclude self in case the target name happens to match its own
	// core.call-workflow reference (legal in templated chains but never useful
	// to surface in the warning).
	// Allocate as `[]WorkflowCaller{}` (not `nil`) so JSON marshals to `[]`
	// rather than `null`. The GraphQL schema declares callers non-nullable
	// (`[WorkflowCaller!]!`); returning null would surface as an execution
	// error to the client even though "no callers" is the expected happy path.
	filtered := []model.WorkflowCaller{}
	for _, c := range callers {
		if c.ID == id {
			continue
		}
		filtered = append(filtered, c)
	}
	return model.ListWorkflowCallersResponse{Callers: filtered}, nil
}

// teardownWorkflowExternals removes the resources a workflow owns outside its own
// row: the auto-managed webhook integrations it created, and every Temporal
// schedule registered under its id. It deliberately does NOT touch the database
// row, the audit trail, or running executions — DeleteWorkflow owns those, and a
// create-rollback must do none of them (#35385).
//
// Returns false if any step failed or could not be verified. DeleteWorkflow
// ignores the result: a user-intent delete is best-effort and unchanged. The
// create-rollback path uses it to decide whether removing the row is safe —
// deleting the row while a schedule survives turns a visible orphan the user can
// delete into an invisible one that still fires on its cron.
//
// The caller must have normalized the workflow's webhook triggers first;
// Internal.Name is what distinguishes an auto-managed shadow integration from a
// user-managed one the workflow merely binds to.
func (s *Service) teardownWorkflowExternals(ctx *security.RequestContext, accountId, id string, wf *model.Workflow) bool {
	clean := true

	autoManagedPrefix := fmt.Sprintf("wf-%s-", id)
	for _, trigger := range wf.Definition.Triggers {
		switch trigger.Type {
		case model.WorkflowTriggerWebhook:
			if trigger.Internal == nil || trigger.Internal.Name == "" {
				// This should not happen if normalizeWebhookTriggers was called correctly.
				// If it happens, it indicates a workflow definition error or bug in normalization.
				slog.Warn("webhook trigger missing internal name in workflow during deletion", "workflowID", id)
				continue
			}
			integrationID := trigger.Internal.Name

			// Only delete auto-managed integrations (wf-{id}- prefix);
			// leave user-managed shared webhooks intact.
			if !strings.HasPrefix(integrationID, autoManagedPrefix) {
				continue
			}
			err := integrations.DeleteWorkflowWebhookTrigger(ctx, accountId, integrationID)
			if err != nil {
				clean = false
				slog.Warn("failed to delete webhook trigger during deletion", "workflowID", id, "integrationID", integrationID, "error", err)
			}
		}
	}

	// Delete all associated schedules
	scheduleClient := s.temporalClient.ScheduleClient()

	// Try to delete legacy
	legacyScheduleID := "workflow-schedule-" + id
	if _, err := scheduleClient.GetHandle(ctx.GetContext(), legacyScheduleID).Describe(ctx.GetContext()); err == nil {
		if err := scheduleClient.GetHandle(ctx.GetContext(), legacyScheduleID).Delete(ctx.GetContext()); err != nil {
			clean = false
			slog.Warn("failed to delete legacy schedule", "workflowID", id, "scheduleID", legacyScheduleID, "error", err)
		}
	}

	// List ALL schedules for this workflow using Search Attribute and delete them.
	// Query: "nb_workflow_id = '<id>'"
	listView, err := scheduleClient.List(ctx.GetContext(), client.ScheduleListOptions{
		Query: fmt.Sprintf("%s = '%s'", model.SearchAttrWorkflowID, escapeTemporalString(id)),
	})
	if err != nil {
		// The schedules cannot be enumerated, so the sequential probe below is a
		// guess at how many exist — it stops at the first id that does not answer.
		// That is good enough for a best-effort delete but never proof the workflow
		// owns no schedules, so this is not a clean teardown either way.
		clean = false
		slog.Error("failed to list schedules for deletion cleanup", "workflowID", id, "error", err)
		// Fallback to sequential cleanup if list fails
		for i := 0; ; i++ {
			sid := fmt.Sprintf("workflow-schedule-%s-%d", id, i)
			handle := scheduleClient.GetHandle(ctx.GetContext(), sid)
			if _, err := handle.Describe(ctx.GetContext()); err != nil {
				break
			}
			_ = handle.Delete(ctx.GetContext())
		}
	} else {
		for listView.HasNext() {
			sEntry, err := listView.Next()
			if err != nil {
				clean = false
				slog.Error("failed to iterate schedule list during deletion", "error", err)
				break
			}
			// Double check if this schedule belongs to us (redundant if query works, but safe)
			if strings.HasPrefix(sEntry.ID, "workflow-schedule-"+id) {
				if err := scheduleClient.GetHandle(ctx.GetContext(), sEntry.ID).Delete(ctx.GetContext()); err != nil {
					clean = false
					slog.Warn("failed to delete schedule", "workflowID", id, "scheduleID", sEntry.ID, "error", err)
				}
			}
		}
	}

	return clean
}

// rollbackTimeout bounds the detached cleanup in rollbackFailedCreate. Generous
// enough for a schedule listing plus a delete against a degraded Temporal, short
// enough that a hung cleanup cannot pin the request goroutine indefinitely.
const rollbackTimeout = 30 * time.Second

// rollbackFailedCreate undoes a create whose trigger-registration stage failed
// after the workflow row was already committed (#35385). Without it the caller is
// told the automation was not saved while it sits in their list half-configured,
// and the retry is refused by the duplicate-name guard in CreateWorkflow.
//
// The row is removed only when the external teardown came back clean. When it did
// not — which is the common case, because the thing that fails trigger
// registration is usually the same Temporal/integrations outage that fails the
// teardown — the row is deliberately left behind: it is visible in the automation
// list and the user can delete it, whereas a surviving schedule with no row is
// invisible and keeps firing.
//
// Always returns the original error. A rollback problem is logged, never
// substituted for the failure the caller actually needs to see.
func (s *Service) rollbackFailedCreate(ctx *security.RequestContext, accountId, storedId string, wf *model.Workflow, cause error) (string, string, error) {
	// Detach from the request's context first. One way trigger registration fails
	// is the request timing out or being cancelled — and on that same context every
	// call below (schedule teardown, the audit write, the row delete) would fail
	// instantly, making the rollback a guaranteed no-op precisely in the case it
	// exists for. The replacement carries its own deadline so a hung cleanup cannot
	// outlive the process.
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), rollbackTimeout)
	defer cancel()
	ctx = ctx.WithContext(rollbackCtx)

	// Record the failure before removing the evidence of it. Nothing else on this
	// path writes an audit event, so without this the rollback would erase the only
	// durable trace that the create was attempted at all.
	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationCreate, audit.EventActionCreate, audit.EventStatusFailure,
		storedId, nil, workflowAuditSnapshot(wf),
		map[string]any{"error": cause.Error()},
	)

	if !s.teardownWorkflowExternals(ctx, accountId, storedId, wf) {
		slog.Error("create rollback: external teardown incomplete, keeping workflow row so it stays visible and deletable",
			"workflowID", storedId, "accountID", accountId, "error", cause)
		return storedId, "", cause
	}

	if err := s.store.Delete(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, storedId); err != nil {
		slog.Error("create rollback: failed to delete workflow row after a failed create",
			"workflowID", storedId, "accountID", accountId, "error", err, "cause", cause)
		return storedId, "", cause
	}

	slog.Info("create rollback: removed workflow left behind by a failed trigger registration",
		"workflowID", storedId, "accountID", accountId, "cause", cause)
	return "", "", cause
}

func (s *Service) DeleteWorkflow(ctx *security.RequestContext, accountId, id string) error {
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeDelete) &&
		!canWriteWorkflows(ctx.GetSecurityContext(), accountId) {
		return common.ErrorUnauthorized("account not accessible")
	}
	// Retrieve the workflow to check for schedule triggers
	wf, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("workflow with ID %s not found: %w", id, sql.ErrNoRows)
		}
		return fmt.Errorf("failed to retrieve workflow: %w", err)
	}

	normalizeWebhookTriggers(id, wf)

	// A user-intent delete stays best-effort: the row goes regardless of what the
	// external teardown managed to remove, because the user asked for it gone.
	_ = s.teardownWorkflowExternals(ctx, accountId, id, wf)

	// Delete workflow from database
	err = s.store.Delete(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id)
	if err != nil {
		return fmt.Errorf("failed to delete workflow from database: %w", err)
	}

	// Terminate any running workflow executions
	listExecutionsReq := model.ListWorkflowExecutionRequest{
		Limit: 100, // Adjust limit as needed
	}
	executionsResp, err := s.ListWorkflowExecutions(ctx, accountId, id, listExecutionsReq)
	if err != nil {
		return fmt.Errorf("failed to list workflow executions for termination: %w", err)
	}

	for _, exec := range executionsResp.Executions {
		// Only terminate if the workflow is still running
		if exec.Status == model.WorkflowExecutionStatusRunning {
			err = s.temporalClient.TerminateWorkflow(ctx.GetContext(), exec.TemporalWorkflowID, exec.ID, "Workflow deleted by user")
			if err != nil {
				// Log the error but continue with other terminations
				fmt.Printf("Failed to terminate workflow execution %s (run %s): %v\n", exec.TemporalWorkflowID, exec.ID, err)
				continue
			}
			tellRunFinished(ctx.GetContext(), wf, exec.ID, model.WorkflowExecutionStatusTerminated, "Workflow deleted by user")
		}
	}

	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationDelete, audit.EventActionDelete, audit.EventStatusSuccess,
		id, workflowAuditSnapshot(wf), nil, nil,
	)
	return nil
}

func (s *Service) UpdateWorkflowStatus(ctx *security.RequestContext, accountId, id string, status model.WorkflowStatus) error {
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeUpdate) &&
		!canWriteWorkflows(ctx.GetSecurityContext(), accountId) {
		return common.ErrorUnauthorized("account not accessible")
	}

	wf, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil // If the workflow doesn't exist, there's nothing to update.
		}
		return fmt.Errorf("failed to find workflow to update status: %w", err)
	}

	// Capture before the switch below mutates wf.Status — the audit's
	// prev_state must reflect the pre-transition status.
	prevStatus := wf.Status

	// Handle side-effects based on the new status
	switch status {
	case model.WorkflowStatusInactive:
		// Update workflow status to target
		wf.Status = status
		// Re-run handleWorkflowTrigger to cleanup schedules
		// We can set Status to target, pass it to handleTrigger.
		// handleWorkflowTrigger checks status and cleans up schedules if inactive.
		_, _, err := s.handleWorkflowTrigger(ctx, id, ctx.GetSecurityContext().GetTenantId(), accountId, wf)
		if err != nil {
			return fmt.Errorf("failed to cleanup schedules for inactive workflow: %w", err)
		}
	case model.WorkflowStatusActive:
		// When reactivating, recreate the schedule if it has a schedule trigger.
		wf.Status = status
		_, _, err := s.handleWorkflowTrigger(ctx, id, ctx.GetSecurityContext().GetTenantId(), accountId, wf)
		if err != nil {
			return fmt.Errorf("failed to reactivate workflow trigger: %w", err)
		}
	case model.WorkflowStatusPaused:
		// Guide the user to use PauseWorkflow instead of directly updating status to Paused.
		// PauseWorkflow handles both Temporal scheduling actions and DB status updates.
		return fmt.Errorf("use PauseWorkflow to set workflow status to Paused")
	}

	// Finally, update the status in the database.
	if err := s.store.UpdateWorkflowStatus(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id, ctx.GetSecurityContext().GetUserId(), status); err != nil {
		return err
	}
	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationStatusUpdate, audit.EventActionUpdate, audit.EventStatusSuccess,
		id, map[string]any{"status": string(prevStatus)}, map[string]any{"status": string(status)},
		nil,
	)
	return nil
}

func mapTemporalStatusToModelStatus(status enums.WorkflowExecutionStatus) model.WorkflowExecutionStatus {
	switch status {
	case enums.WORKFLOW_EXECUTION_STATUS_RUNNING:
		return model.WorkflowExecutionStatusRunning
	case enums.WORKFLOW_EXECUTION_STATUS_COMPLETED:
		return model.WorkflowExecutionStatusCompleted
	case enums.WORKFLOW_EXECUTION_STATUS_FAILED:
		return model.WorkflowExecutionStatusFailed
	case enums.WORKFLOW_EXECUTION_STATUS_CANCELED:
		return model.WorkflowExecutionStatusCanceled
	case enums.WORKFLOW_EXECUTION_STATUS_TERMINATED:
		return model.WorkflowExecutionStatusTerminated
	case enums.WORKFLOW_EXECUTION_STATUS_CONTINUED_AS_NEW:
		return model.WorkflowExecutionStatusContinuedAsNew
	case enums.WORKFLOW_EXECUTION_STATUS_TIMED_OUT:
		return model.WorkflowExecutionStatusTimedOut
	default:
		return model.WorkflowExecutionStatusUnspecified
	}
}

func timestampPBToTimestamp(timePb *timestamppb.Timestamp) *time.Time {
	var timeNative *time.Time
	if timePb != nil {
		startTime2 := timePb.AsTime()
		timeNative = &startTime2
	}
	return timeNative
}

func (s *Service) ListWorkflowExecutions(ctx *security.RequestContext, accountId, workflowId string, request model.ListWorkflowExecutionRequest) (model.ListWorkflowExecutionResponse, error) {
	if accountId == "" || workflowId == "" {
		return model.ListWorkflowExecutionResponse{}, fmt.Errorf("tenantId, accountId, and workflowId are required")
	}
	if !ctx.GetSecurityContext().CanReadAccountData(accountId, "workflows") {
		return model.ListWorkflowExecutionResponse{}, common.ErrorUnauthorized("account not accessible")
	}

	if err := checkTemporalIDs(accountId, workflowId); err != nil {
		return model.ListWorkflowExecutionResponse{}, err
	}

	if request.Limit <= 0 {
		request.Limit = 50
	}

	var conditions []string
	conditions = append(conditions, fmt.Sprintf("%s='%s'", model.SearchAttrTenantID, escapeTemporalString(ctx.GetSecurityContext().GetTenantId())))
	conditions = append(conditions, fmt.Sprintf("%s='%s'", model.SearchAttrAccountID, escapeTemporalString(accountId)))
	conditions = append(conditions, fmt.Sprintf("%s='%s'", model.SearchAttrWorkflowID, escapeTemporalString(workflowId)))

	if request.Status != "" && request.Status != model.WorkflowExecutionStatusUnspecified {
		// Temporal status values are case-sensitive in some contexts, but usually uppercase in query.
		// Map model status to Temporal status string if needed, or rely on compatible string values.
		// Model: "RUNNING", Temporal: "Running" or "RUNNING"?
		// Temporal Visibility Query uses "ExecutionStatus = 'Running'".
		// We need to map our UPPERCASE status to TitleCase for Temporal if that's what it expects,
		// or check if Temporal accepts uppercase. Temporal is case-sensitive for ExecutionStatus values.
		// Valid values: Running, Completed, Failed, Canceled, Terminated, ContinuedAsNew, TimedOut.
		temporalStatus := ""
		switch request.Status {
		case model.WorkflowExecutionStatusRunning:
			temporalStatus = "Running"
		case model.WorkflowExecutionStatusCompleted:
			temporalStatus = "Completed"
		case model.WorkflowExecutionStatusFailed:
			temporalStatus = "Failed"
		case model.WorkflowExecutionStatusCanceled:
			temporalStatus = "Canceled"
		case model.WorkflowExecutionStatusTerminated:
			temporalStatus = "Terminated"
		case model.WorkflowExecutionStatusTimedOut:
			temporalStatus = "TimedOut"
		case model.WorkflowExecutionStatusContinuedAsNew:
			temporalStatus = "ContinuedAsNew"
		}
		if temporalStatus != "" {
			conditions = append(conditions, fmt.Sprintf("ExecutionStatus='%s'", temporalStatus))
		}
	}

	if request.TriggerType != "" {
		conditions = append(conditions, fmt.Sprintf("%s='%s'", model.SearchAttrWorkflowTrigger, escapeTemporalString(request.TriggerType)))
	}

	if request.TriggeredBy != "" {
		conditions = append(conditions, fmt.Sprintf("%s='%s'", model.SearchAttrTriggeredBy, escapeTemporalString(request.TriggeredBy)))
	}

	if len(request.Tags) > 0 {
		for k, v := range request.Tags {
			// Assuming tags are stored as "key:value"
			tagStr := fmt.Sprintf("%s:%s", escapeTemporalString(k), escapeTemporalString(v))
			conditions = append(conditions, fmt.Sprintf("%s='%s'", model.SearchAttrExecutionTags, tagStr))
		}
	}

	query := strings.Join(conditions, " and ")

	if request.OrderBy != "" {
		orderDir := "DESC" // Default
		if strings.EqualFold(request.OrderDir, "ASC") {
			orderDir = "ASC"
		}
		// Whitelist allowed sort keys
		switch request.OrderBy {
		case "StartTime", "CloseTime":
			query += fmt.Sprintf(" ORDER BY %s %s", request.OrderBy, orderDir)
		}
	}

	var nextPageToken []byte
	if request.NextPageToken != "" {
		nextPageToken = []byte(request.NextPageToken)
	}

	resp, err := s.temporalClient.ListWorkflow(ctx.GetContext(), &workflowservice.ListWorkflowExecutionsRequest{
		Query:         query,
		PageSize:      int32(request.Limit),
		NextPageToken: nextPageToken,
	})
	if err != nil {
		return model.ListWorkflowExecutionResponse{}, err
	}

	summaries := make([]model.WorkflowExecutionSummary, 0, len(resp.Executions))
	for _, info := range resp.Executions {
		summary := model.WorkflowExecutionSummary{
			WorkflowID:         workflowId,
			TemporalWorkflowID: info.Execution.GetWorkflowId(),
			ID:                 info.Execution.GetRunId(),
			Status:             mapTemporalStatusToModelStatus(info.GetStatus()),
			StartTime:          timestampPBToTimestamp(info.StartTime),
			CloseTime:          timestampPBToTimestamp(info.CloseTime),
		}

		// Extract TriggeredBy, TriggerType, and ParentWorkflowID from Search Attributes
		if info.SearchAttributes != nil {
			if sa, ok := info.SearchAttributes.GetIndexedFields()[model.SearchAttrTriggeredBy]; ok {
				var triggeredBy string
				if err := s.dataConverter.FromPayload(sa, &triggeredBy); err == nil {
					summary.TriggeredBy = triggeredBy
				}
			}
			if sa, ok := info.SearchAttributes.GetIndexedFields()[model.SearchAttrWorkflowTrigger]; ok {
				var triggerType string
				if err := s.dataConverter.FromPayload(sa, &triggerType); err == nil {
					summary.TriggerType = triggerType
				}
			}
			// Check both "parent_workflow_id" (legacy/incorrect) and "nb_parent_workflow_id" (new constant)
			// to be safe during migration or if existing data has mixed keys.
			// Prefer the constant one.
			if sa, ok := info.SearchAttributes.GetIndexedFields()[model.SearchAttrParentWorkflowID]; ok {
				var parentWorkflowID string
				if err := s.dataConverter.FromPayload(sa, &parentWorkflowID); err == nil {
					summary.ParentWorkflowID = parentWorkflowID
				}
			} else if sa, ok := info.SearchAttributes.GetIndexedFields()["parent_workflow_id"]; ok {
				var parentWorkflowID string
				if err := s.dataConverter.FromPayload(sa, &parentWorkflowID); err == nil {
					summary.ParentWorkflowID = parentWorkflowID
				}
			}
		}

		if info.Memo != nil {
			if v, ok := info.Memo.GetFields()[model.MemoWorkflowVersionNumber]; ok {
				var val any
				if err := s.dataConverter.FromPayload(v, &val); err == nil {
					if vn, ok := toInt(val); ok {
						summary.Version = &vn
						summary.VersionNumber = &vn
					}
				}
			}
		}
		summary.FailedSteps = s.failedStepsFromMemo(info.Memo)

		summaries = append(summaries, summary)
	}

	if summaries == nil {
		summaries = []model.WorkflowExecutionSummary{}
	}

	return model.ListWorkflowExecutionResponse{
		Executions:    summaries,
		NextPageToken: string(resp.NextPageToken),
	}, nil
}

func (s *Service) ListWorkflowExecutionsForEvent(ctx *security.RequestContext, accountId, eventId string) (model.ListWorkflowExecutionResponse, error) {
	if accountId == "" || eventId == "" {
		return model.ListWorkflowExecutionResponse{}, fmt.Errorf("accountId and eventId are required")
	}
	if !ctx.GetSecurityContext().CanReadAccountData(accountId, "workflows") {
		return model.ListWorkflowExecutionResponse{}, common.ErrorUnauthorized("account not accessible")
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()
	if tenantID == "" {
		return model.ListWorkflowExecutionResponse{}, fmt.Errorf("tenantID is required")
	}
	query := fmt.Sprintf("%s='%s' and %s='%s' and %s='%s'",
		model.SearchAttrTenantID, escapeTemporalString(tenantID),
		model.SearchAttrAccountID, escapeTemporalString(accountId),
		model.SearchAttrEventID, escapeTemporalString(eventId))

	resp, err := s.temporalClient.ListWorkflow(ctx.GetContext(), &workflowservice.ListWorkflowExecutionsRequest{
		Query:    query,
		PageSize: 50,
	})
	if err != nil {
		return model.ListWorkflowExecutionResponse{}, err
	}

	summaries := make([]model.WorkflowExecutionSummary, 0, len(resp.Executions))
	idSet := map[string]struct{}{}
	for _, info := range resp.Executions {
		summary := model.WorkflowExecutionSummary{
			TemporalWorkflowID: info.Execution.GetWorkflowId(),
			ID:                 info.Execution.GetRunId(),
			Status:             mapTemporalStatusToModelStatus(info.GetStatus()),
			StartTime:          timestampPBToTimestamp(info.StartTime),
			CloseTime:          timestampPBToTimestamp(info.CloseTime),
		}
		if info.SearchAttributes != nil {
			if sa, ok := info.SearchAttributes.GetIndexedFields()[model.SearchAttrWorkflowID]; ok {
				var wfID string
				if err := s.dataConverter.FromPayload(sa, &wfID); err == nil {
					summary.WorkflowID = wfID
					if wfID != "" {
						idSet[wfID] = struct{}{}
					}
				}
			}
			if sa, ok := info.SearchAttributes.GetIndexedFields()[model.SearchAttrTriggeredBy]; ok {
				var triggeredBy string
				if err := s.dataConverter.FromPayload(sa, &triggeredBy); err == nil {
					summary.TriggeredBy = triggeredBy
				}
			}
			if sa, ok := info.SearchAttributes.GetIndexedFields()[model.SearchAttrWorkflowTrigger]; ok {
				var triggerType string
				if err := s.dataConverter.FromPayload(sa, &triggerType); err == nil {
					summary.TriggerType = triggerType
				}
			}
		}

		if info.Memo != nil {
			if v, ok := info.Memo.GetFields()[model.MemoWorkflowVersionNumber]; ok {
				var val any
				if err := s.dataConverter.FromPayload(v, &val); err == nil {
					if vn, ok := toInt(val); ok {
						summary.Version = &vn
						summary.VersionNumber = &vn
					}
				}
			}
		}

		summaries = append(summaries, summary)
	}

	if len(idSet) > 0 {
		ids := make([]string, 0, len(idSet))
		for id := range idSet {
			ids = append(ids, id)
		}
		names, nameErr := s.store.GetWorkflowNames(ctx.GetContext(), tenantID, []string{accountId}, ids)
		if nameErr != nil {
			ctx.GetLogger().Error("failed to get workflow names for executions", "error", nameErr)
		} else {
			for i := range summaries {
				if name, ok := names[summaries[i].WorkflowID]; ok {
					summaries[i].WorkflowName = name
				}
			}
		}
	}

	return model.ListWorkflowExecutionResponse{
		Executions:    summaries,
		NextPageToken: string(resp.NextPageToken),
	}, nil
}

func (s *Service) GetDetailedWorkflowExecution(ctx *security.RequestContext, accountId, workflowId, executionId string) (*model.WorkflowExecutionDetails, error) {
	logger := ctx.GetLogger()
	if accountId == "" || workflowId == "" || executionId == "" {
		return nil, fmt.Errorf("tenantId, accountId, workflowId, executionId are required")
	}
	if !ctx.GetSecurityContext().CanReadAccountData(accountId, "workflows") {
		return nil, common.ErrorUnauthorized("account not accessible")
	}
	// Validate at this entry point too (not only via ResolveTemporalWorkflowID),
	// matching ListWorkflowExecutions so a malformed id fails fast.
	if err := checkTemporalIDs(accountId, workflowId, executionId); err != nil {
		return nil, err
	}

	temporalId, err := s.ResolveTemporalWorkflowID(ctx, accountId, workflowId, executionId)
	if err != nil {
		return nil, err
	}

	// 1. Get high-level workflow execution info
	describeResp, err := s.temporalClient.DescribeWorkflowExecution(ctx.GetContext(), temporalId, executionId)
	if err != nil {
		// If not found, try to find the correct Workflow ID using Visibility (ListWorkflow) by RunID
		// This handles cases like Scheduled workflows where the Temporal Workflow ID differs from the Runbook Workflow ID
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			listResp, listErr := s.temporalClient.ListWorkflow(ctx.GetContext(), &workflowservice.ListWorkflowExecutionsRequest{
				Query: fmt.Sprintf("%s='%s' AND %s='%s' AND RunId='%s'",
					model.SearchAttrTenantID, escapeTemporalString(ctx.GetSecurityContext().GetTenantId()),
					model.SearchAttrAccountID, escapeTemporalString(accountId),
					escapeTemporalString(executionId)),
			})
			if listErr == nil && len(listResp.Executions) > 0 {
				// Use the found Temporal Workflow ID
				workflowId = listResp.Executions[0].Execution.GetWorkflowId()
				// Retry Describe
				describeResp, err = s.temporalClient.DescribeWorkflowExecution(ctx.GetContext(), temporalId, executionId)
			}
		}
		if err != nil {
			return nil, fmt.Errorf("failed to describe workflow execution: %w", err)
		}
	}

	info := describeResp.WorkflowExecutionInfo
	dbWorkflowId := workflowId // Assume it's a parent by default

	// Try to get definition ID from Search Attributes (Preferred)
	if info.SearchAttributes != nil {
		if sa, ok := info.SearchAttributes.GetIndexedFields()[model.SearchAttrWorkflowID]; ok {
			var saWorkflowID string
			if err := s.dataConverter.FromPayload(sa, &saWorkflowID); err == nil && saWorkflowID != "" {
				dbWorkflowId = saWorkflowID
			}
		}
	}

	// If it's a child, its memo will contain the definition ID
	if info.Memo != nil {
		if memo, ok := info.Memo.GetFields()["child_definition_id"]; ok {
			var childDefinitionID string
			if err := s.dataConverter.FromPayload(memo, &childDefinitionID); err == nil {
				dbWorkflowId = childDefinitionID
			}
		}
	}

	// Fallback: If still using composite ID (contains slash), it means we failed to resolve the definition ID from Memo.
	if strings.Contains(dbWorkflowId, "/") && !strings.HasPrefix(dbWorkflowId, "inline-") {
		return nil, fmt.Errorf("failed to resolve workflow definition ID for execution %s: 'child_definition_id' missing from memo and ID contains '/'", workflowId)
	}

	// 2. Fetch the workflow definition
	var wf *model.Workflow
	var findErr error

	isNonPersistedWorkflow := strings.HasPrefix(dbWorkflowId, "inline-") || strings.HasPrefix(dbWorkflowId, "dry-run-")
	if isNonPersistedWorkflow {
		// Inline and dry-run workflows are not persisted in DB.
		// Set error to sql.ErrNoRows to trigger the history reconstruction logic below.
		findErr = sql.ErrNoRows
	} else {
		wf, findErr = s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, dbWorkflowId)
	}

	// If not found in DB and it's a non-persisted workflow, try to reconstruct from history
	if errors.Is(findErr, sql.ErrNoRows) && isNonPersistedWorkflow {
		// Create a new history iterator to get the STARTED event input
		startHistoryIterator := s.temporalClient.GetWorkflowHistory(ctx.GetContext(), temporalId, executionId, false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
		foundStartEvent := false
		for startHistoryIterator.HasNext() {
			event, iterErr := startHistoryIterator.Next()
			if iterErr != nil {
				return nil, fmt.Errorf("failed to read history for non-persisted workflow: %w", iterErr)
			}
			if event.GetEventType() == enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED {
				attrs := event.GetWorkflowExecutionStartedEventAttributes()
				if attrs.GetInput() != nil && len(attrs.GetInput().GetPayloads()) > 0 {
					var syntheticWf model.Workflow
					if dcErr := s.dataConverter.FromPayload(attrs.GetInput().GetPayloads()[0], &syntheticWf); dcErr == nil {
						wf = &syntheticWf
						foundStartEvent = true
						break
					} else {
						logger.Error("Failed to deserialize workflow input from history", "error", dcErr)
					}
				}
			}
		}
		if !foundStartEvent || wf == nil {
			return nil, fmt.Errorf("workflow definition %s not found in history input", dbWorkflowId)
		}
		findErr = nil // Clear findErr as we successfully found the definition in history
	}

	if findErr != nil {
		if errors.Is(findErr, sql.ErrNoRows) {
			return nil, fmt.Errorf("workflow with ID %s not found: %w", dbWorkflowId, sql.ErrNoRows)
		}
		return nil, fmt.Errorf("failed to retrieve workflow definition: %w", findErr)
	}

	workflowDetails := &model.WorkflowExecutionDetails{
		WorkflowId:       workflowId,
		Id:               info.Execution.GetRunId(),
		Status:           mapTemporalStatusToModelStatus(info.GetStatus()),
		StartTime:        timestampPBToTimestamp(info.GetStartTime()),
		CloseTime:        timestampPBToTimestamp(info.GetCloseTime()),
		HistoryLength:    info.GetHistoryLength(),
		TaskQueue:        info.GetTaskQueue(),
		HistorySizeBytes: info.GetHistorySizeBytes(),
	}

	// Extract Memo and harvest the workflow-version linkage keys (stamped by
	// ExecuteWorkflow). Missing keys -> legacy execution from before V736.
	var versionIDFromMemo string
	var isDraftRun bool
	if info.Memo != nil {
		memoMap := make(map[string]any)
		for k, v := range info.Memo.GetFields() {
			var val any
			if err := s.dataConverter.FromPayload(v, &val); err != nil {
				fmt.Printf("Failed to deserialize memo field %s: %v\n", k, err)
				continue
			}
			memoMap[k] = val
			switch k {
			case model.MemoWorkflowVersionID:
				if vid, ok := val.(string); ok && vid != "" {
					versionIDFromMemo = vid
					workflowDetails.VersionID = &vid
				}
			case model.MemoWorkflowVersionNumber:
				if vn, ok := toInt(val); ok {
					workflowDetails.VersionNumber = &vn
				}
			case model.MemoWorkflowVersionName:
				if vn, ok := val.(string); ok && vn != "" {
					workflowDetails.VersionName = &vn
				}
			case model.MemoWorkflowIsDraftRun:
				if b, ok := val.(bool); ok {
					isDraftRun = b
				}
			}
		}
		workflowDetails.Memo = memoMap
		workflowDetails.FailedSteps = s.failedStepsFromMemo(info.Memo)
	}

	// Prefer the version snapshot for definition display so the execution
	// canvas shows what actually ran (not the current draft). Fall back to
	// the live workflow row when the version row was pruned away or the
	// execution predates Memo stamping ("live_fallback" — UI should warn).
	if versionIDFromMemo != "" {
		if v, vErr := s.store.GetWorkflowVersionByID(ctx.GetContext(), versionIDFromMemo); vErr == nil && v != nil {
			snapshotCopy := v.Definition
			workflowDetails.Definition = &snapshotCopy
			workflowDetails.DefinitionSource = "version"
		}
	}
	if workflowDetails.DefinitionSource == "" && !isNonPersistedWorkflow && !isDraftRun {
		// Memo missing or version row pruned. Prefer the current live
		// version snapshot — for pre-V741 executions, V741's backfill
		// makes live == what ran at backfill time, which is a much closer
		// proxy than the current draft (which the user may have edited).
		// Only fall through to the draft if even the live snapshot is
		// unavailable.
		if wf.LiveVersionID != nil && *wf.LiveVersionID != "" {
			if v, vErr := s.store.GetLiveWorkflowVersion(ctx.GetContext(), wf.ID); vErr == nil && v != nil {
				snapshotCopy := v.Definition
				workflowDetails.Definition = &snapshotCopy
				workflowDetails.DefinitionSource = "legacy_live_snapshot"
				vn := v.VersionNumber
				workflowDetails.VersionNumber = &vn
				if v.Name != nil {
					name := *v.Name
					workflowDetails.VersionName = &name
				}
			}
		}
		if workflowDetails.DefinitionSource == "" {
			liveCopy := wf.Definition
			workflowDetails.Definition = &liveCopy
			workflowDetails.DefinitionSource = "live_fallback"
		}
	}

	// Extract Search Attributes
	if info.SearchAttributes != nil {
		saMap := make(map[string]any)
		for k, v := range info.SearchAttributes.GetIndexedFields() {
			var val any
			if err := s.dataConverter.FromPayload(v, &val); err != nil {
				fmt.Printf("Failed to deserialize search attribute %s: %v\n", k, err)
				continue
			}
			saMap[k] = val
			if k == model.SearchAttrTriggeredBy {
				if triggeredBy, ok := val.(string); ok {
					workflowDetails.TriggeredBy = triggeredBy
				}
			}
			if k == model.SearchAttrParentWorkflowID || k == "parent_workflow_id" {
				if parentWorkflowID, ok := val.(string); ok {
					workflowDetails.ParentWorkflowID = parentWorkflowID
				}
			}
		}
		workflowDetails.SearchAttributes = saMap
	}

	// 2. Get workflow history and process it.
	// Feed processWorkflowHistory the snapshot definition we decided on above
	// (version preferred, draft fallback) so task reconstruction matches what
	// actually ran rather than current draft state.
	processingDef := wf.Definition
	if workflowDetails.Definition != nil {
		processingDef = *workflowDetails.Definition
	}
	historyIterator := s.temporalClient.GetWorkflowHistory(ctx.GetContext(), temporalId, executionId, false, enums.HISTORY_EVENT_FILTER_TYPE_ALL_EVENT)
	historyDetails, err := s.processWorkflowHistory(ctx, accountId, historyIterator, processingDef)
	if err != nil {
		return nil, err
	}

	workflowDetails.Inputs = historyDetails.Inputs
	workflowDetails.WorkflowResult = historyDetails.WorkflowResult
	workflowDetails.Error = historyDetails.Error
	workflowDetails.Tasks = historyDetails.Tasks

	// Reconcile pending approvals against Temporal's live PendingActivities set.
	// A core.approval task is an async-completed activity (Execute returns
	// activity.ErrResultPending), so while it waits for a human the persisted
	// history carries only ACTIVITY_TASK_SCHEDULED and processWorkflowHistory
	// correctly reconstructs it as SCHEDULED. But history-replay is the only
	// signal: if the activity leaves the pending set without replay seeing a
	// recognized terminal event (e.g. an unhandled ACTIVITY_TASK_CANCELED, or
	// history/mutable-state skew on the async-completion path), the task stays
	// SCHEDULED forever and the UI keeps showing it as a pending approval even
	// after it was approved and the page hard-refreshed (#32891). PendingActivities
	// is the authoritative "still actionable" signal (also used by
	// fetchApprovalIMContext and the integration tests): a genuinely-waiting
	// approval is always present here — Temporal lists scheduled-but-not-yet-started
	// activities too — so demoting an approval that is absent from it is safe (no
	// false negatives, no flicker). Task IDs equal their Temporal ActivityId
	// (processWorkflowHistory sets taskID := attrs.GetActivityId()).
	pendingActivityIDs := make(map[string]struct{})
	for _, pa := range describeResp.GetPendingActivities() {
		pendingActivityIDs[pa.GetActivityId()] = struct{}{}
	}
	reconcileApprovalTaskStatuses(
		workflowDetails.Tasks,
		pendingActivityIDs,
		workflowDetails.Status != model.WorkflowExecutionStatusRunning,
	)

	// For non-persisted (inline/dry-run) workflows the history reconstruction
	// is the only source of truth for the definition itself — keep it.
	if isNonPersistedWorkflow && historyDetails.Definition != nil {
		workflowDetails.Definition = historyDetails.Definition
		workflowDetails.DefinitionSource = "history"
	}
	// Draft ("Run current") executions snapshot no version row — the exact graph
	// that ran lives only in Temporal history. Render that, tagged so the UI can
	// banner it as a draft run.
	if isDraftRun && historyDetails.Definition != nil {
		workflowDetails.Definition = historyDetails.Definition
		workflowDetails.DefinitionSource = "draft_run"
	}

	return workflowDetails, nil
}

// reconcileApprovalTaskStatuses demotes core.approval tasks (any depth) left at SCHEDULED
// by replay: CANCELED if the run is terminal (#36358), COMPLETED if it moved on (#32891).
func reconcileApprovalTaskStatuses(tasks []model.TaskExecutionDetails, pendingActivityIDs map[string]struct{}, execTerminal bool) {
	for i := range tasks {
		t := &tasks[i]
		reconcileApprovalTaskStatuses(t.Children, pendingActivityIDs, execTerminal)
		if t.Type != "core.approval" || t.Status != model.TaskStatusScheduled {
			continue
		}
		if _, stillPending := pendingActivityIDs[t.ID]; stillPending {
			continue
		}
		if execTerminal {
			t.Status = model.TaskStatusCanceled
		} else {
			t.Status = model.TaskStatusCompleted
		}
	}
}

// toInt coerces interface{} values from Temporal Memo deserialization into an
// int. The data converter may yield int64, float64, json.Number, etc.
// depending on payload encoding.
func toInt(v any) (int, bool) {
	switch x := v.(type) {
	case int:
		return x, true
	case int32:
		return int(x), true
	case int64:
		return int(x), true
	case float64:
		return int(x), true
	case float32:
		return int(x), true
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return int(n), true
		}
	}
	return 0, false
}

// TODO: Implement update logic
// Can be status, inputs, etc.
func (s *Service) UpdateWorkflowExecution(ctx *security.RequestContext, accountId, workflowId, executionId string, inputs map[string]any) error {
	if accountId == "" || workflowId == "" || executionId == "" {
		return fmt.Errorf("tenantId, accountId, workflowId, executionId are required")
	}

	signal := model.UpdateWorkflowExecutionSignal{
		Inputs: inputs,
	}

	temporalId, err := s.ResolveTemporalWorkflowID(ctx, accountId, workflowId, executionId)
	if err != nil {
		return err
	}

	return s.temporalClient.SignalWorkflow(ctx.GetContext(), temporalId, executionId, "update-workflow-inputs", signal)
}

func (s *Service) CompleteApprovalTask(ctx *security.RequestContext, token, status string, result any) error {
	return s.completeApprovalTask(ctx, token, status, result, ctx.GetSecurityContext().GetUserId())
}

// CompleteApprovalTaskFromLink records a decision made through a signed
// approval email link; the run names the address the link was sent to.
func (s *Service) CompleteApprovalTaskFromLink(ctx *security.RequestContext, token, status, approverEmail string, result any) error {
	return s.completeApprovalTask(ctx, token, status, result, "email:"+approverEmail)
}

func (s *Service) completeApprovalTask(ctx *security.RequestContext, token, status string, result any, approver string) error {
	var taskTokenStr string
	var accountID, workflowID, runID, taskID string

	// Parse compound token if present (hexToken:accountID:workflowID:runID:taskID)
	parts := strings.Split(token, ":")
	if len(parts) == 5 {
		taskTokenStr = parts[0]
		accountID = parts[1]
		workflowID = parts[2]
		runID = parts[3]
		taskID = parts[4]
	} else {
		taskTokenStr = token
	}

	tokenBytes, err := hex.DecodeString(taskTokenStr)
	if err != nil {
		return fmt.Errorf("invalid token format: %w", err)
	}

	// Validate status against approval_options if metadata is available
	if accountID != "" && workflowID != "" && runID != "" && taskID != "" {
		details, err := s.GetDetailedWorkflowExecution(ctx, accountID, workflowID, runID)
		if err == nil && details != nil {
			// Slack/email buttons stay clickable after the run ends. Without this the caller
			// gets "already been processed" — a decision that was never made (#36358).
			if details.Status != model.WorkflowExecutionStatusRunning {
				return common.Error{Code: 409, Reason: ApprovalReasonNotRunning, Message: fmt.Sprintf("execution is no longer running (%s); approval cannot be recorded", details.Status)}
			}

			var targetTask *model.TaskExecutionDetails
			for i := range details.Tasks {
				if details.Tasks[i].ID == taskID {
					targetTask = &details.Tasks[i]
					break
				}
			}

			if targetTask != nil && targetTask.Input != nil {
				if opts, ok := targetTask.Input["approval_options"].([]any); ok && len(opts) > 0 {
					valid := false
					var validOptions []string
					for _, opt := range opts {
						optStr := fmt.Sprint(opt)
						validOptions = append(validOptions, optStr)
						if optStr == status {
							valid = true
							break
						}
					}
					if !valid {
						return common.ErrorBadRequest(fmt.Sprintf("invalid status '%s'. must be one of: %s", status, strings.Join(validOptions, ", ")))
					}
				}
			}
		} else if err != nil {
			slog.Warn("failed to fetch workflow details for approval validation", "workflowID", workflowID, "runID", runID, "error", err)
		}
	}

	// Construct the output map
	output := make(map[string]any)

	// Merge result if it's a map
	if result != nil {
		if m, ok := result.(map[string]any); ok {
			for k, v := range m {
				output[k] = v
			}
		} else if s, ok := result.(string); ok {
			// If result is a string, map it to 'comments' to preserve data and match schema expectations
			output["comments"] = s
		}
	}

	// Set/Overwrite mandatory fields
	output["status"] = status
	output["approver"] = approver

	// Merge IM thread coordinates the activity stashed via heartbeat (#29110)
	// so downstream notifications.im tasks can reply in the same Slack thread
	// via {{ tasks.<approval_id>.im_message_id }}. Best-effort: a missing/decode
	// failure just leaves the fields absent and downstream messages post top-level.
	if workflowID != "" && runID != "" && taskID != "" {
		if imCtx, lookupErr := s.fetchApprovalIMContext(ctx.GetContext(), workflowID, runID, taskID); lookupErr == nil {
			for k, v := range imCtx {
				if v == "" {
					continue
				}
				if _, exists := output[k]; !exists {
					output[k] = v
				}
			}
		} else {
			slog.Warn("failed to fetch approval IM context", "workflowID", workflowID, "runID", runID, "taskID", taskID, "error", lookupErr)
		}
	}

	// Completing the activity successfully allows the workflow to proceed with the provided status.
	err = s.temporalClient.CompleteActivity(ctx.GetContext(), tokenBytes, output, nil)
	if err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			return common.Error{Code: 409, Reason: ApprovalReasonGone, Message: "approval has already been processed"}
		}
		return err
	}
	// Compound-token path (Slack / MS Teams approval URLs) carries the
	// workflow/execution/task triple. Plain hex-token path (len(parts) == 1)
	// has no audit context here — CompleteApprovalTaskFromUI emits for the
	// UI path with the fields it already has.
	if accountID != "" && workflowID != "" && runID != "" && taskID != "" {
		emitWorkflowAudit(
			ctx, accountID,
			audit.EventTypeAutomationTaskManualRun, audit.EventActionExecute, audit.EventStatusSuccess,
			workflowID, nil,
			map[string]any{"workflow_id": workflowID, "execution_id": runID, "task_id": taskID, "status": status},
			map[string]any{"source": "compound_token"},
		)
	}
	return nil
}

// CompleteApprovalTaskFromUI completes a pending core.approval task without
// requiring the caller to know the compound approval token. The token is
// resolved by querying the running Temporal workflow's pendingApprovalTokens
// map (via the "getApprovalToken" query handler), and the rest of the flow
// (status validation against approval_options, output construction, IM
// context merge, activity completion) reuses CompleteApprovalTask so the UI
// and Slack/MS Teams paths cannot drift.
func (s *Service) CompleteApprovalTaskFromUI(ctx *security.RequestContext, accountID, workflowID, executionID, taskID, status, comments string) error {
	if accountID == "" || workflowID == "" || executionID == "" || taskID == "" {
		return common.ErrorBadRequest("account_id, workflow_id, execution_id, task_id are required")
	}
	if status == "" {
		return common.ErrorBadRequest("status is required")
	}

	if !ctx.GetSecurityContext().HasAccountAccess(accountID, security.SecurityAccessTypeUpdate) &&
		!canRunWorkflows(ctx.GetSecurityContext(), accountID) {
		return common.ErrorUnauthorized("account not accessible")
	}

	temporalID, err := s.ResolveTemporalWorkflowID(ctx, accountID, workflowID, executionID)
	if err != nil {
		return err
	}

	// A closed run has nothing to approve; the query below would only fail with an opaque
	// "failed to resolve approval token" (#36358).
	describeResp, err := s.temporalClient.DescribeWorkflowExecution(ctx.GetContext(), temporalID, executionID)
	if err != nil {
		return fmt.Errorf("describe workflow execution: %w", err)
	}
	if status := mapTemporalStatusToModelStatus(describeResp.GetWorkflowExecutionInfo().GetStatus()); status != model.WorkflowExecutionStatusRunning {
		// A run terminated outside the app never told its automation's agent
		// that it ended, so its approval still shows; tell it now.
		s.tellRunEnded(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountID, workflowID, executionID, status, "")
		return common.Error{Code: 409, Reason: ApprovalReasonNotRunning, Message: fmt.Sprintf("execution is no longer running (%s); approval cannot be recorded", status)}
	}

	queryResp, err := s.temporalClient.QueryWorkflow(ctx.GetContext(), temporalID, executionID, "getApprovalToken", taskID)
	if err != nil {
		return common.ErrorBadRequest(fmt.Sprintf("failed to resolve approval token: %v", err))
	}
	var token string
	if err := queryResp.Get(&token); err != nil {
		return fmt.Errorf("decode approval token: %w", err)
	}
	if token == "" {
		return common.Error{Code: 409, Message: "no pending approval for this task"}
	}

	result := map[string]any{}
	if comments != "" {
		result["comments"] = comments
	}
	// A run's approval gate is answered through its run gate, which checks the
	// decider; the answer then carries the gate's reference, without which the
	// run does not go on (checkApprovalGateAnswer).
	gateRef := ""
	if taskID == model.ApprovalGateTaskID {
		if field := describeResp.GetWorkflowExecutionInfo().GetMemo().GetFields()[model.MemoApprovalGate]; field != nil {
			if err := s.dataConverter.FromPayload(field, &gateRef); err != nil {
				return fmt.Errorf("decode approval gate: %w", err)
			}
		}
		if gateRef == "" || s.runGate == nil {
			return common.Error{Code: 409, Message: "this run has no approval gate to answer"}
		}
		if err := s.runGate.DecideApproval(ctx, accountID, workflowID, gateRef, status); err != nil {
			return err
		}
		result[approvalGateOutputRef] = gateRef
	}
	if err := s.CompleteApprovalTask(ctx, token, status, result); err != nil {
		if gateRef != "" {
			s.runGate.ApprovalNotDelivered(ctx, gateRef, err)
		}
		return err
	}
	emitWorkflowAudit(
		ctx, accountID,
		audit.EventTypeAutomationTaskManualRun, audit.EventActionExecute, audit.EventStatusSuccess,
		workflowID, nil,
		map[string]any{"workflow_id": workflowID, "execution_id": executionID, "task_id": taskID, "status": status},
		map[string]any{"source": "ui"},
	)
	return nil
}

// CompleteApprovalTaskByToken records a decision taken on a chat approval card
// as the caller, who must be allowed to approve in the app and belong to the
// run's tenant. The token still identifies the approval; it no longer decides
// who may answer it.
func (s *Service) CompleteApprovalTaskByToken(ctx *security.RequestContext, token, status string) error {
	parts := strings.Split(token, ":")
	if len(parts) != 5 || slices.Contains(parts, "") {
		return common.ErrorBadRequest("invalid approval token")
	}
	if status == "" {
		return common.ErrorBadRequest("status is required")
	}
	accountID, temporalID, runID, taskID := parts[1], parts[2], parts[3], parts[4]
	// The gate is answered through its run gate, which needs the automation;
	// the card never carries one (the gate is always in_app).
	if taskID == model.ApprovalGateTaskID {
		return common.ErrorUnauthorized("this approval can only be answered in the app, by a person allowed to make its changes")
	}

	if ctx == nil || ctx.GetSecurityContext() == nil {
		return common.ErrorUnauthorized("account not accessible")
	}
	sc := ctx.GetSecurityContext()
	if !sc.HasAccountAccess(accountID, security.SecurityAccessTypeUpdate) && !canRunWorkflows(sc, accountID) {
		return common.ErrorUnauthorized("account not accessible")
	}

	describeResp, err := s.temporalClient.DescribeWorkflowExecution(ctx.GetContext(), temporalID, runID)
	if err != nil {
		var notFound *serviceerror.NotFound
		if errors.As(err, &notFound) {
			return common.ErrorNotFound("approval not found")
		}
		return fmt.Errorf("describe workflow execution: %w", err)
	}
	info := describeResp.GetWorkflowExecutionInfo()
	// The account in the token is plain text; the run's own attributes say
	// whose it is. A run of another tenant or account reads as not found.
	if s.searchAttrString(info.GetSearchAttributes(), model.SearchAttrTenantID) != sc.GetTenantId() ||
		s.searchAttrString(info.GetSearchAttributes(), model.SearchAttrAccountID) != accountID {
		return common.ErrorNotFound("approval not found")
	}
	if runStatus := mapTemporalStatusToModelStatus(info.GetStatus()); runStatus != model.WorkflowExecutionStatusRunning {
		return common.Error{Code: 409, Reason: ApprovalReasonNotRunning, Message: fmt.Sprintf("execution is no longer running (%s); approval cannot be recorded", runStatus)}
	}
	// The ids were checked, but the task token in front of them is what gets
	// completed; it must be the one this run is waiting on.
	queryResp, err := s.temporalClient.QueryWorkflow(ctx.GetContext(), temporalID, runID, "getApprovalToken", taskID)
	if err != nil {
		var queryFailed *serviceerror.QueryFailed
		if errors.As(err, &queryFailed) {
			return common.ErrorNotFound("approval not found")
		}
		return fmt.Errorf("resolve approval token: %w", err)
	}
	var pending string
	if err := queryResp.Get(&pending); err != nil {
		return fmt.Errorf("decode approval token: %w", err)
	}
	if subtle.ConstantTimeCompare([]byte(pending), []byte(token)) != 1 {
		return common.ErrorNotFound("approval not found")
	}

	return s.CompleteApprovalTask(ctx, token, status, nil)
}

// fetchApprovalIMContext reads the IM thread coordinates the approval activity
// stashed via heartbeat (see ApprovalTask.Execute). Returns nil map (and no
// error) when the activity didn't heartbeat — e.g. email approvals or sends
// that failed.
func (s *Service) fetchApprovalIMContext(ctx context.Context, workflowID, runID, taskID string) (map[string]string, error) {
	desc, err := s.temporalClient.DescribeWorkflowExecution(ctx, workflowID, runID)
	if err != nil {
		return nil, err
	}
	for _, pa := range desc.GetPendingActivities() {
		if pa.GetActivityId() != taskID {
			continue
		}
		details := pa.GetHeartbeatDetails()
		if details == nil {
			return nil, nil
		}
		var imCtx map[string]string
		if err := s.dataConverter.FromPayloads(details, &imCtx); err != nil {
			return nil, fmt.Errorf("decode heartbeat: %w", err)
		}
		return imCtx, nil
	}
	return nil, nil
}

func (s *Service) CancelWorkflowExecution(ctx *security.RequestContext, accountId, workflowId, executionId string) error {
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeCreate) &&
		!canRunWorkflows(ctx.GetSecurityContext(), accountId) {
		return common.ErrorUnauthorized("account not accessible")
	}

	// Stopping the run outlives the click. A browser that navigates away cancels
	// the request context, and a lookup, terminate or status write issued on a
	// canceled context fails on the spot — silently leaving the automation on
	// "Running", which is the exact failure this function exists to end.
	stopCtx, releaseStopCtx := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), cancelCompletionTimeout)
	defer releaseStopCtx()

	temporalId, err := s.ResolveTemporalWorkflowID(ctx.WithContext(stopCtx), accountId, workflowId, executionId)
	if err != nil {
		return err
	}

	if err := s.temporalClient.CancelWorkflow(stopCtx, temporalId, executionId); err != nil {
		return err
	}

	// Cancel is only a request: a run parked on a task that never observes it
	// keeps running, and the automation keeps reporting "Running" no matter how
	// often the user clicks Cancel (#37544). Give the run a moment to stop
	// itself — that path records CANCELED and runs the On.Always hook — then
	// terminate whatever is still standing, exactly as deleting a workflow does.
	var terminateErr error
	if !s.awaitExecutionClosed(stopCtx, temporalId, executionId) {
		terminateErr = s.temporalClient.TerminateWorkflow(stopCtx, temporalId, executionId, "Canceled by user")
		if terminateErr == nil {
			s.tellRunEnded(stopCtx, ctx.GetSecurityContext().GetTenantId(), accountId, workflowId, executionId, model.WorkflowExecutionStatusTerminated, "Canceled by user")
		}
	}

	// The listing reads last_execution_status off the workflow row, and a
	// canceled run cannot always write its own (see cleanupContext in the
	// executor). Reconcile the row from Temporal before returning so the Cancel
	// click is visible on the next render instead of never. Runs even when the
	// terminate failed — the commonest reason is a run that closed itself in
	// the window after the last poll, which is precisely the case whose status
	// the row is still missing.
	s.syncLastExecutionStatus(stopCtx, ctx.GetSecurityContext().GetTenantId(), accountId, workflowId)

	if terminateErr != nil {
		return terminateErr
	}

	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationExecutionCancel, audit.EventActionUpdate, audit.EventStatusSuccess,
		workflowId, nil,
		map[string]any{"workflow_id": workflowId, "execution_id": executionId},
		nil,
	)
	return nil
}

// cancelSettleAttempts / cancelSettleInterval bound how long a cancel waits for
// a graceful stop before it escalates to a terminate. Long enough for a run
// that honours cancellation to close its own books, short enough to stay inside
// one UI click. cancelCompletionTimeout caps the whole stop sequence once it is
// detached from the request.
const (
	cancelSettleAttempts    = 6
	cancelSettleInterval    = 500 * time.Millisecond
	cancelCompletionTimeout = 30 * time.Second
)

// awaitExecutionClosed reports whether the run reached a terminal state within
// the settle window. A Describe error is treated as "not closed": escalating to
// a terminate on a run that is already closed is harmless (Temporal rejects it
// and the caller surfaces the error), while skipping the escalation on a run
// that is still going is the bug this exists to prevent.
func (s *Service) awaitExecutionClosed(ctx context.Context, temporalId, executionId string) bool {
	for attempt := 0; attempt < cancelSettleAttempts; attempt++ {
		desc, err := s.temporalClient.DescribeWorkflowExecution(ctx, temporalId, executionId)
		if err == nil && desc.GetWorkflowExecutionInfo().GetStatus() != enums.WORKFLOW_EXECUTION_STATUS_RUNNING {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(cancelSettleInterval):
		}
	}
	return false
}

// syncLastExecutionStatus writes the workflow row's last_execution_* columns
// from its latest Temporal execution. Same reconciliation reconcileRunningStatuses
// does lazily on list, run on demand for one workflow — and reading the LATEST
// run rather than assuming the canceled one keeps a concurrent second run from
// being mislabelled.
func (s *Service) syncLastExecutionStatus(ctx context.Context, tenantID, accountId, workflowId string) {
	query := fmt.Sprintf("%s='%s' AND %s='%s' AND %s='%s'",
		model.SearchAttrTenantID, escapeTemporalString(tenantID),
		model.SearchAttrAccountID, escapeTemporalString(accountId),
		model.SearchAttrWorkflowID, escapeTemporalString(workflowId))

	resp, err := s.temporalClient.ListWorkflow(ctx, &workflowservice.ListWorkflowExecutionsRequest{
		Query:    query,
		PageSize: 1,
	})
	if err != nil || resp == nil || len(resp.Executions) == 0 {
		return
	}

	latestExec := resp.Executions[0]
	latestStatus := mapTemporalStatusToModelStatus(latestExec.GetStatus())
	if latestStatus == model.WorkflowExecutionStatusRunning || latestStatus == model.WorkflowExecutionStatusUnspecified {
		return
	}

	closeTime := time.Now().UTC()
	if latestExec.CloseTime != nil {
		closeTime = latestExec.CloseTime.AsTime()
	}
	var runVersion *int
	if latestExec.Memo != nil {
		if val, ok := latestExec.Memo.Fields[model.MemoWorkflowVersionNumber]; ok {
			var vn int64
			if err := s.dataConverter.FromPayload(val, &vn); err == nil {
				v := int(vn)
				runVersion = &v
			}
		}
	}
	var statusMessage string
	switch latestStatus {
	case model.WorkflowExecutionStatusCanceled:
		statusMessage = "Execution canceled"
	case model.WorkflowExecutionStatusTerminated:
		statusMessage = "Execution terminated"
	case model.WorkflowExecutionStatusCompleted:
		statusMessage = failedStepsStatusMessage(s.failedStepsFromMemo(latestExec.Memo))
	}
	if err := s.store.SetLastExecutionStatus(ctx, tenantID, accountId, workflowId, latestStatus, closeTime, statusMessage, runVersion); err != nil {
		slog.Error("failed to sync last execution status after cancel", "workflowID", workflowId, "error", err)
	}
}

func (s *Service) PauseWorkflow(ctx *security.RequestContext, accountId, id string) error {
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeCreate) &&
		!canRunWorkflows(ctx.GetSecurityContext(), accountId) {
		return common.ErrorUnauthorized("account not accessible")
	}
	// Schedule ids name only the workflow, so it must be found in this tenant
	// and account before any schedule is touched.
	wf, err := s.findForStatusChange(ctx, accountId, id)
	if err != nil {
		return err
	}

	// Pause all schedules
	scheduleClient := s.temporalClient.ScheduleClient()

	// Legacy
	legacyScheduleID := "workflow-schedule-" + id
	if _, err := scheduleClient.GetHandle(ctx.GetContext(), legacyScheduleID).Describe(ctx.GetContext()); err == nil {
		_ = scheduleClient.GetHandle(ctx.GetContext(), legacyScheduleID).Pause(ctx.GetContext(), client.SchedulePauseOptions{Note: "Paused by user"})
	}

	// Indexed
	for i := 0; ; i++ {
		sid := fmt.Sprintf("workflow-schedule-%s-%d", id, i)
		handle := scheduleClient.GetHandle(ctx.GetContext(), sid)
		if _, err := handle.Describe(ctx.GetContext()); err != nil {
			break
		}
		if err := handle.Pause(ctx.GetContext(), client.SchedulePauseOptions{Note: "Paused by user"}); err != nil {
			// Log error
			slog.Error("failed to pause schedule", "scheduleID", sid, "error", err)
		}
	}

	if err := s.applyStatusToLiveVersion(ctx, accountId, id, wf, model.WorkflowStatusPaused); err != nil {
		return err
	}
	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationPause, audit.EventActionUpdate, audit.EventStatusSuccess,
		id, nil,
		map[string]any{"status": string(model.WorkflowStatusPaused)},
		nil,
	)
	return nil
}

func (s *Service) ResumeWorkflow(ctx *security.RequestContext, accountId, id string) error {
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeCreate) &&
		!canRunWorkflows(ctx.GetSecurityContext(), accountId) {
		return common.ErrorUnauthorized("account not accessible")
	}
	// Schedule ids name only the workflow, so it must be found in this tenant
	// and account before any schedule is touched.
	wf, err := s.findForStatusChange(ctx, accountId, id)
	if err != nil {
		return err
	}

	// Unpause all schedules
	scheduleClient := s.temporalClient.ScheduleClient()

	// Legacy
	legacyScheduleID := "workflow-schedule-" + id
	if _, err := scheduleClient.GetHandle(ctx.GetContext(), legacyScheduleID).Describe(ctx.GetContext()); err == nil {
		_ = scheduleClient.GetHandle(ctx.GetContext(), legacyScheduleID).Unpause(ctx.GetContext(), client.ScheduleUnpauseOptions{Note: "Resumed by user"})
	}

	// Indexed
	for i := 0; ; i++ {
		sid := fmt.Sprintf("workflow-schedule-%s-%d", id, i)
		handle := scheduleClient.GetHandle(ctx.GetContext(), sid)
		if _, err := handle.Describe(ctx.GetContext()); err != nil {
			break
		}
		if err := handle.Unpause(ctx.GetContext(), client.ScheduleUnpauseOptions{Note: "Resumed by user"}); err != nil {
			slog.Error("failed to unpause schedule", "scheduleID", sid, "error", err)
		}
	}

	if err := s.applyStatusToLiveVersion(ctx, accountId, id, wf, model.WorkflowStatusActive); err != nil {
		return err
	}
	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationResume, audit.EventActionUpdate, audit.EventStatusSuccess,
		id, nil,
		map[string]any{"status": string(model.WorkflowStatusActive)},
		nil,
	)
	return nil
}

// findForStatusChange loads the workflow a pause or resume names, scoped to
// the caller's tenant and accountId.
func (s *Service) findForStatusChange(ctx *security.RequestContext, accountId, id string) (*model.Workflow, error) {
	wf, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id)
	if err != nil {
		// Propagate sql.ErrNoRows up so the HTTP handler can return 404 instead
		// of silently 200ing a pause/resume call on a deleted or wrong-tenant
		// workflow. The legacy UpdateWorkflowStatus path swallowed ErrNoRows
		// for idempotency, but PauseWorkflow / ResumeWorkflow are explicit
		// state-machine transitions and a missing target is a client error.
		if errors.Is(err, sql.ErrNoRows) {
			return nil, sql.ErrNoRows
		}
		return nil, fmt.Errorf("failed to load workflow for status change: %w", err)
	}
	return wf, nil
}

// applyStatusToLiveVersion is the canonical "set this workflow's status"
// helper post-V746. It writes status onto workflows.live_version row and the
// DAO mirrors it onto workflows.status in the same tx. Falls back to the
// pre-versioning UpdateWorkflowStatus path when a workflow somehow has no
// live version (defensive — CreateWorkflow always sets one). Both branches
// fail fast on missing access checks because callers already validated above.
// wf is the row findForStatusChange loaded.
func (s *Service) applyStatusToLiveVersion(ctx *security.RequestContext, accountId, id string, wf *model.Workflow, status model.WorkflowStatus) error {
	tenantId := ctx.GetSecurityContext().GetTenantId()
	if wf.LiveVersionID == nil || *wf.LiveVersionID == "" {
		return s.store.UpdateWorkflowStatus(ctx.GetContext(), tenantId, accountId, id, ctx.GetSecurityContext().GetUserId(), status)
	}
	if _, err := s.store.UpdateVersionStatus(ctx.GetContext(), tenantId, accountId, id, *wf.LiveVersionID, ctx.GetSecurityContext().GetUserId(), status); err != nil {
		return fmt.Errorf("failed to update live version status: %w", err)
	}
	return nil
}

func convertSchemaPropertiesToMapAny(properties map[string]types.Property) map[string]any {
	result := make(map[string]any)
	for k, v := range properties {
		title := v.Title
		if title == "" {
			title = cases.Title(language.English, cases.NoLower).String(strings.ReplaceAll(k, "_", " "))
		}

		propMap := map[string]any{
			"type":         v.Type,
			"description":  v.Description,
			"required":     v.Required,
			"default":      v.Default,
			"title":        title,
			"order":        v.Order,
			"is_encrypted": v.IsEncrypted,
		}
		if v.Help != "" {
			propMap["help"] = v.Help
		}
		if len(v.Examples) > 0 {
			propMap["examples"] = v.Examples
		}
		if v.Hidden {
			propMap["hidden"] = true
		}
		if v.SubType != "" {
			propMap["sub_type"] = v.SubType
		}
		if len(v.SubTypes) > 0 {
			propMap["sub_types"] = v.SubTypes
		}
		if len(v.Options) > 0 {
			propMap["options"] = v.Options
		}
		if v.Schema != nil {
			propMap["schema"] = convertSchemaPropertiesToMapAny(v.Schema.Properties)
		}
		if len(v.DependsOn) > 0 {
			propMap["depends_on"] = v.DependsOn
		}
		if v.VisibleWhen != nil {
			propMap["visible_when"] = map[string]any{
				"field": v.VisibleWhen.Field,
				"value": v.VisibleWhen.Value,
			}
		}
		if v.RequiredWhen != nil {
			propMap["required_when"] = map[string]any{
				"field": v.RequiredWhen.Field,
				"value": v.RequiredWhen.Value,
			}
		}
		if v.OptionsSource != nil {
			osMap := map[string]any{
				"type": v.OptionsSource.Type,
			}
			if len(v.OptionsSource.DependencyMapping) > 0 {
				osMap["dependency_mapping"] = v.OptionsSource.DependencyMapping
			}
			propMap["options_source"] = osMap
		}
		if v.DynamicFieldsSource != nil {
			dfsMap := map[string]any{
				"type": v.DynamicFieldsSource.Type,
			}
			if len(v.DynamicFieldsSource.DependencyMapping) > 0 {
				dfsMap["dependency_mapping"] = v.DynamicFieldsSource.DependencyMapping
			}
			propMap["dynamic_fields_source"] = dfsMap
		}
		result[k] = propMap
	}
	return result
}

func (s *Service) ListAllTasks(ctx *security.RequestContext) model.ListTaskDefinitionResponse {
	taskDefs := make([]model.TaskDefinition, 0)
	for _, task := range s.taskRegistry.ListTasks() {
		var outputSchema map[string]any
		if task.OutputSchema() != nil {
			outputSchema = convertSchemaPropertiesToMapAny(task.OutputSchema().Properties)
		} else {
			outputSchema = make(map[string]any) // Initialize to empty map if nil
		}

		displayName := task.GetDisplayName()
		if displayName == "" {
			parts := strings.Split(task.GetName(), ".")
			if len(parts) > 0 {
				lastPart := parts[len(parts)-1]
				displayName = cases.Title(language.English, cases.NoLower).String(strings.ReplaceAll(lastPart, "_", " "))
			} else {
				displayName = task.GetName()
			}
		}

		var runtimeNotes []string
		if rn, ok := task.(types.RuntimeNotesProvider); ok {
			runtimeNotes = rn.RuntimeNotes()
		}

		taskDefs = append(taskDefs, model.TaskDefinition{
			Name:         task.GetName(),
			DisplayName:  displayName,
			Description:  task.GetDescription(),
			InputSchema:  convertSchemaPropertiesToMapAny(task.InputSchema().Properties),
			OutputSchema: outputSchema,
			RuntimeNotes: runtimeNotes,
			Aliases:      tasks.AliasesFor(task.GetName()),
		})
	}
	return model.ListTaskDefinitionResponse{
		Tasks: taskDefs,
	}
}

// newIsolatedTaskContext builds a TaskContext for one-off task execution that
// is NOT part of a real Temporal workflow run — the "Run Task" tester and MCP
// tool listing. It carries the real store / temporal client / data converter,
// but deliberately leaves workflow id, name and run id empty: there is no
// automation run to attribute, so downstream consumers (e.g. the notification
// tracing footer in notifications.im) must not fabricate a workflow link.
//
// This previously used testutils.NewTestTaskContext, a unit-test helper that
// stamped a random uuid as the workflow id and the literal name "trigger-task"
// onto every isolated run — which surfaced as a Slack/Teams footer linking to a
// bogus /workflow/<random-uuid> URL.
func (s *Service) newIsolatedTaskContext(ctx *security.RequestContext, accountId string) types.TaskContext {
	taskCtx := types.NewTemporalTaskContext(
		ctx.GetContext(),
		ctx.GetSecurityContext().GetTenantId(),
		accountId,
		"", // workflowID — isolated run, not tied to a workflow execution
		"", // eventID — isolated run, no triggering event
		ctx.GetSecurityContext().GetUserId(),
		"", // workflowName — empty so the tracing footer/link is omitted
		"", // userDisplayName
		s.temporalClient,
		s.dataConverter,
		s.store,
		"", // workflowRunID
		"", // taskID
		ctx.GetLogger(),
		false, // dryRun
	)
	// cloud-collector alerts on credentials requested outside an automation
	// run; a person testing a step by hand is told apart from that (#43751).
	if tc, ok := taskCtx.(*types.TemporalTaskContext); ok {
		tc.SetTrigger(security.TriggerTaskRunner)
	}
	return taskCtx
}

func (s *Service) ExecuteTask(ctx *security.RequestContext, accountId, taskType string, params map[string]any) (any, error) {
	// Built-in account role, or a dynamic-RBAC workflows:Execute grant (Write does
	// not imply it). A pure custom-role holder has no built-in account role, so
	// the role check alone would 401 the Task Runner the gateway already admitted.
	sc := ctx.GetSecurityContext()
	if !sc.HasAccountAccess(accountId, security.SecurityAccessTypeCreate) &&
		!canRunWorkflows(sc, accountId) {
		return nil, common.ErrorUnauthorized("account not accessible")
	}

	task, err := s.taskRegistry.GetTask(taskType)
	if err != nil {
		return nil, err
	}

	if schema := task.InputSchema(); schema != nil {
		if err := schema.Validate(params); err != nil {
			return nil, common.ErrorBadRequest(fmt.Sprintf("task '%s' parameters validation failed: %v", taskType, err))
		}
	}

	tenantId := ctx.GetSecurityContext().GetTenantId()

	// Fetch configs and secrets for template rendering
	var renderedParams map[string]any
	// Masked out of the error and result below: unlike a workflow step, a Task
	// Runner call does not go through TaskWrapper's scrubbing.
	var secretValues []string
	if s.configService != nil {
		configs, err := s.configService.ListConfigsDecrypted(ctx.GetContext(), tenantId, &accountId, nil)
		if err != nil {
			ctx.GetLogger().Warn("failed to fetch configs for task execution, proceeding without config context", "error", err)
			renderedParams = params
		} else {
			// Separate configs and secrets
			configMap := make(map[string]any)
			secretMap := make(map[string]any)
			// Same rule as a run (RestrictToAccountConfigs): no tenant read, no tenant-scoped rows.
			restrictToAccount := !sc.HasTenantAccess(security.SecurityAccessTypeRead)
			for _, cfg := range configs {
				if restrictToAccount && cfg.IsTenantScoped() {
					continue
				}
				if cfg.Type == model.ConfigTypeSecret {
					secretMap[cfg.Key] = cfg.Value
				} else {
					configMap[cfg.Key] = cfg.Value
				}
			}

			// Create template context with configs and secrets
			templateContext := NewTemplateContext(nil, nil)
			templateContext.Configs = configMap
			templateContext.Secrets = secretMap
			secretValues = logsafe.SecretValues(secretMap)

			// Render params using template context
			renderedValue, err := ProcessValue(params, templateContext)
			if err != nil {
				return nil, fmt.Errorf("failed to render task params: %s", logsafe.ScrubSecretValues(err.Error(), secretValues))
			}
			var ok bool
			renderedParams, ok = renderedValue.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("rendered params is not a map")
			}
		}
	} else {
		renderedParams = params
	}

	// The same per-step check a workflow step passes, against the requester.
	// The requester's permissions are already loaded; only their status is read.
	authz := tasks.StepAuthorizer{
		LoadContext: func(context.Context, string, string) (*security.SecurityContext, error) { return sc, nil },
		UserStatus:  tasks.DefaultStepAuthorizer.UserStatus,
	}
	if err := authz.Authorize(ctx.GetContext(), tasks.StepAuthInput{
		TaskName:      taskType,
		TenantID:      tenantId,
		Principal:     sc.GetUserId(),
		StepAccountID: tasks.StepAccount(renderedParams, accountId),
		Params:        renderedParams,
	}); err != nil {
		return nil, common.ErrorUnauthorized(logsafe.ScrubSecretValues(err.Error(), secretValues))
	}

	// Isolated execution: real store/client, no fabricated workflow identity.
	taskCtx := s.newIsolatedTaskContext(ctx, accountId)
	result, err := task.Execute(taskCtx, renderedParams)
	return maskTaskOutcome(result, err, secretValues)
}

// maskTaskOutcome replaces the account's secret values in a Task Runner
// result and error, which go straight back to the caller.
func maskTaskOutcome(result any, err error, secretValues []string) (any, error) {
	if len(secretValues) == 0 {
		return result, err
	}
	if err != nil {
		err = errors.New(logsafe.ScrubSecretValues(err.Error(), secretValues))
	}
	return logsafe.ScrubValue(result, secretValues), err
}

func (s *Service) ListMCPTools(ctx *security.RequestContext, accountId string, params map[string]any) (any, error) {
	if !ctx.GetSecurityContext().CanReadAccountData(accountId, "workflows") {
		return nil, common.ErrorUnauthorized("account not accessible")
	}

	taskCtx := s.newIsolatedTaskContext(ctx, accountId)

	mcpTask := &aiTasks.MCPTask{}
	tools, err := mcpTask.ListTools(taskCtx, params)
	if err != nil {
		return nil, err
	}
	return map[string]any{"tools": tools}, nil
}

// secretValues returns the account's credential values for scrubbing error
// text; nil when configs cannot be read, which leaves the text as it was.
func (s *Service) secretValues(ctx *security.RequestContext, accountID string) []string {
	if s.configService == nil {
		return nil
	}
	tenantID := ctx.GetSecurityContext().GetTenantId()
	configs, err := s.configService.ListConfigsDecrypted(ctx.GetContext(), tenantID, &accountID, nil)
	if err != nil {
		ctx.GetLogger().Warn("failed to fetch secrets for error scrubbing", "error", err)
		return nil
	}
	secrets := make(map[string]any)
	for _, cfg := range configs {
		if cfg.Type == model.ConfigTypeSecret {
			secrets[cfg.Key] = cfg.Value
		}
	}
	return logsafe.SecretValues(secrets)
}

func (s *Service) ValidateWorkflow(ctx *security.RequestContext, accountId string, wf model.Workflow) error {
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeCreate) &&
		!canInspectWorkflows(ctx.GetSecurityContext(), accountId) {
		return common.ErrorUnauthorized("account not accessible")
	}

	if err := model.ValidateWorkflow(wf); err != nil {
		return err
	}

	// Validate DAG (cycles, missing dependencies, duplicate IDs, dependency completeness)
	if err := ValidateDAG(wf.Definition.Tasks); err != nil {
		return common.ErrorBadRequest(err.Error())
	}

	// Validate template syntax (parse all templates without evaluating them)
	if err := ValidateTemplateSyntax(wf.Definition.Tasks); err != nil {
		return common.ErrorBadRequest(err.Error())
	}

	if err := ValidateNoSecretsInState(wf.Definition.Tasks); err != nil {
		return common.ErrorBadRequest(err.Error())
	}

	if err := ValidateUnrenderedInputs(wf.Definition); err != nil {
		return common.ErrorBadRequest(err.Error())
	}

	// Surface non-fatal date-format lint warnings (e.g. mixing strftime %-codes with
	// the Go reference layout) without blocking the save.
	for _, w := range LintTemplates(wf.Definition.Tasks) {
		ctx.GetLogger().Warn("workflow template lint", "workflow_id", wf.ID, "warning", w)
	}

	if err := validateTriggerAccounts(ctx, accountId, wf.Definition.Triggers); err != nil {
		return err
	}

	return s.validateTaskTypes(ctx, accountId, wf)
}

func (s *Service) GetWorkflowState(ctx *security.RequestContext, accountId, id string) ([]model.WorkflowStateItem, error) {
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeCreate) {
		return []model.WorkflowStateItem{}, common.ErrorUnauthorized("account not accessible")
	}
	// Validate workflow exists and belongs to account
	_, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id)
	if err != nil {
		return nil, err
	}

	return s.store.GetState(ctx.GetContext(), id)
}

// resolveTemporalWorkflowID resolves the actual Temporal Workflow ID for a given runbook workflow definition ID and Temporal Run ID.
// This is needed because the Temporal Workflow ID can be dynamic (e.g., for webhooks/events) while the API might receive the
// static runbook workflow definition ID.
func (s *Service) ResolveTemporalWorkflowID(reqCtx *security.RequestContext, accountID, workflowDefinitionID, runID string) (string, error) {
	if err := checkTemporalIDs(accountID, workflowDefinitionID, runID); err != nil {
		return "", err
	}
	for range 3 {
		query := fmt.Sprintf("%s='%s' and %s='%s' and %s='%s' and RunId='%s'",
			model.SearchAttrTenantID, escapeTemporalString(reqCtx.GetSecurityContext().GetTenantId()),
			model.SearchAttrAccountID, escapeTemporalString(accountID),
			model.SearchAttrWorkflowID, escapeTemporalString(workflowDefinitionID),
			escapeTemporalString(runID))

		listResp, err := s.temporalClient.ListWorkflow(reqCtx.GetContext(), &workflowservice.ListWorkflowExecutionsRequest{
			Query:    query,
			PageSize: 1, // We only expect one result
		})
		if err != nil {
			return "", fmt.Errorf("failed to list workflow executions to resolve Temporal Workflow ID: %w", err)
		}

		if len(listResp.Executions) == 0 {
			continue
		}

		return listResp.Executions[0].Execution.GetWorkflowId(), nil
	}
	return "", common.ErrorNotFound(fmt.Sprintf("workflow execution not found for definition ID '%s' and run ID '%s'", workflowDefinitionID, runID))
}

// formatTemporalFailure renders a Temporal failure into the single-line
// message shape the executions panel already displays for activity failures.
func formatTemporalFailure(failure *failurepb.Failure, fallback string) string {
	if failure == nil {
		return fallback
	}
	var sb strings.Builder
	sb.WriteString(failure.GetMessage())
	if cause := failure.GetCause(); cause != nil {
		if causeMsg := cause.GetMessage(); causeMsg != "" {
			sb.WriteString(" | Cause: ")
			sb.WriteString(causeMsg)
		}
	}
	if stack := failure.GetStackTrace(); stack != "" {
		sb.WriteString(" | StackTrace: ")
		sb.WriteString(stack)
	}
	return sb.String()
}

// resolveChildParentTaskID recovers the parent task ID a child workflow was
// spawned for. The ID lives in the child's Memo (set by the executor); the
// Workflow ID is parsed as a fallback for runs started before the memo existed.
func (s *Service) resolveChildParentTaskID(ctx *security.RequestContext, childWorkflowID, childRunID string) (string, bool) {
	childDescribe, err := s.temporalClient.DescribeWorkflowExecution(ctx.GetContext(), childWorkflowID, childRunID)
	if err == nil {
		if memo, ok := childDescribe.GetWorkflowExecutionInfo().GetMemo().GetFields()["parent_task_id"]; ok {
			var parentTaskID string
			if err := s.dataConverter.FromPayload(memo, &parentTaskID); err == nil {
				return parentTaskID, true
			}
		}
	}

	parts := strings.Split(childWorkflowID, "/")
	if len(parts) > 0 {
		compositeID := parts[len(parts)-1]
		if len(compositeID) > 74 {
			remaining := compositeID[37:]
			if len(remaining) > 37 {
				return remaining[:len(remaining)-37], true
			}
		}
	}
	return "", false
}

func (s *Service) processWorkflowHistory(ctx *security.RequestContext, accountID string, historyIterator client.HistoryEventIterator, wfDef model.WorkflowDefinition) (*model.WorkflowExecutionDetails, error) {
	logger := ctx.GetLogger()
	workflowDetails := &model.WorkflowExecutionDetails{
		Inputs: make(map[string]any),
	}
	taskMap := make(map[string]*model.TaskExecutionDetails)
	scheduledEventIdToTaskIdMap := make(map[int64]string)

	// Define internal Temporal activity names to filter out
	internalTemporalActivities := map[string]bool{
		Internal_UpdateLastExecutionStatusActivity:   true,
		FetchWorkflowStateActivity:                   true,
		FetchWorkflowConfigsActivity:                 true,
		UpdateWorkflowStateActivity:                  true,
		FetchWorkflowDefinitionActivity:              true,
		Internal_UpdateEventResolutionStatusActivity: true,
	}

	// 3. Build a set of defined task IDs from the workflow definition. The companion
	// definedTaskByID map preserves the full task definition so child-workflow events
	// (which only carry the parent task ID via memo) can recover the real task Type
	// and Params instead of falling back to a generic "uses" placeholder.
	definedTaskIDs := make(map[string]struct{})
	definedTaskByID := make(map[string]model.Task)
	var buildDefinedTaskIDs func(tasks []model.Task)
	buildDefinedTaskIDs = func(tasks []model.Task) {
		for _, task := range tasks {
			definedTaskIDs[task.ID] = struct{}{}
			definedTaskByID[task.ID] = task
			if len(task.Tasks) > 0 {
				buildDefinedTaskIDs(task.Tasks)
			}
		}
	}
	buildDefinedTaskIDs(wfDef.Tasks)

	// Steps selected by a case-routing task (core.switch) do not run under their
	// own ID: the executor hydrates them into the switch's inline child workflow
	// as "{switchID}-{branchID}" (executor.go, originalToRenamedID). History
	// events therefore carry the renamed ID, which matches no node in the
	// definition. switchBranchOwner maps branchID -> switchID so those runtime
	// IDs can be resolved back to the graph node the user drew.
	// branchIDByRuntimeID is the same relation keyed by the runtime ID
	// ("{switchID}-{branchID}") so resolution is a single map lookup.
	switchBranchOwner := make(map[string]string)
	branchIDByRuntimeID := make(map[string]string)
	var buildSwitchBranchOwners func(tasks []model.Task)
	buildSwitchBranchOwners = func(tasks []model.Task) {
		own := func(switchID, branchID string) {
			if branchID == "" {
				return
			}
			switchBranchOwner[branchID] = switchID
			branchIDByRuntimeID[switchID+"-"+branchID] = branchID
		}
		for _, task := range tasks {
			if cases, ok := task.Params["cases"].([]any); ok {
				for _, c := range cases {
					cm, ok := c.(map[string]any)
					if !ok {
						continue
					}
					next, _ := cm["next"].(string)
					own(task.ID, next)
				}
			}
			defaultNext, _ := task.Params["default_next"].(string)
			own(task.ID, defaultNext)
			if len(task.Tasks) > 0 {
				buildSwitchBranchOwners(task.Tasks)
			}
		}
	}
	buildSwitchBranchOwners(wfDef.Tasks)

	// resolveGraphTaskID maps a runtime task ID back to the definition node it
	// belongs to. Only "{switchID}-{branchID}" pairs that the definition actually
	// declares are rewritten, so a task whose own ID contains a dash is left
	// alone. Returns the input unchanged when it is already a defined ID.
	resolveGraphTaskID := func(runtimeID string) string {
		if _, ok := definedTaskIDs[runtimeID]; ok {
			return runtimeID
		}
		if branchID, ok := branchIDByRuntimeID[runtimeID]; ok {
			return branchID
		}
		return runtimeID
	}

	for historyIterator.HasNext() {
		event, err := historyIterator.Next()
		if err != nil {
			return nil, fmt.Errorf("failed to get next history event: %w", err)
		}

		switch event.GetEventType() {
		case enums.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED:
			if attrs := event.GetWorkflowExecutionStartedEventAttributes(); attrs.GetInput() != nil {
				payloads := attrs.GetInput().GetPayloads()
				if len(payloads) > 0 {
					// Arg 0: model.Workflow — captures the definition snapshot that ACTUALLY ran,
					// which can drift from the current saved def if the workflow was edited
					// after the run.
					var wfArgs model.Workflow
					if err := s.dataConverter.FromPayload(payloads[0], &wfArgs); err == nil {
						def := wfArgs.Definition
						workflowDetails.Definition = &def
						for _, input := range wfArgs.Definition.Inputs {
							if input.Default != nil {
								workflowDetails.Inputs[input.ID] = input.Default
							}
						}
					}
				}
				if len(payloads) > 1 {
					// Arg 1: inputs map[string]any
					var inputsArg map[string]any
					if err := s.dataConverter.FromPayload(payloads[1], &inputsArg); err == nil {
						for k, v := range inputsArg {
							workflowDetails.Inputs[k] = v
						}
					}
				}
			}

		case enums.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED:
			attrs := event.GetActivityTaskScheduledEventAttributes()
			activityType := attrs.GetActivityType().GetName()
			// Filter out internal Temporal activities
			if internalTemporalActivities[activityType] {
				continue
			}

			taskID := attrs.GetActivityId()
			scheduledEventIdToTaskIdMap[event.GetEventId()] = taskID
			taskMap[taskID] = &model.TaskExecutionDetails{
				ID:               taskID,
				ActivityID:       attrs.GetActivityId(),
				Type:             activityType,
				Status:           model.TaskStatusScheduled,
				ScheduledEventID: event.GetEventId(),
				StartTime:        timestampPBToTimestamp(event.GetEventTime()),
			}
			if attrs.GetRetryPolicy() != nil {
				rp := attrs.GetRetryPolicy()
				taskMap[taskID].RetryPolicy = &model.WorkflowRetryPolicy{
					InitialInterval:        rp.GetInitialInterval().String(),
					BackoffCoefficient:     rp.GetBackoffCoefficient(),
					MaximumInterval:        rp.GetMaximumInterval().String(),
					MaximumAttempts:        rp.GetMaximumAttempts(),
					NonRetryableErrorTypes: rp.GetNonRetryableErrorTypes(),
				}
			}

			if attrs.GetInput() != nil && len(attrs.GetInput().GetPayloads()) > 0 {
				var activityInput map[string]any
				if err := s.dataConverter.FromPayload(attrs.GetInput().GetPayloads()[0], &activityInput); err == nil {
					taskMap[taskID].Input = activityInput
					renderedParams := make(map[string]any)
					for k, v := range activityInput {
						if !strings.HasPrefix(k, "_") {
							renderedParams[k] = v
						}
					}
					if len(renderedParams) > 0 {
						taskMap[taskID].RenderedParams = renderedParams
					}
				}
			}

		case enums.EVENT_TYPE_ACTIVITY_TASK_STARTED:
			attrs := event.GetActivityTaskStartedEventAttributes()
			if taskID, ok := scheduledEventIdToTaskIdMap[attrs.GetScheduledEventId()]; ok {
				if task, ok := taskMap[taskID]; ok {
					task.Status = model.TaskStatusStarted
					task.StartedEventID = event.GetEventId()
					task.StartTime = timestampPBToTimestamp(event.GetEventTime())
					task.Attempt = int(attrs.GetAttempt())
				}
			}

		case enums.EVENT_TYPE_ACTIVITY_TASK_COMPLETED:
			attrs := event.GetActivityTaskCompletedEventAttributes()
			if taskID, ok := scheduledEventIdToTaskIdMap[attrs.GetScheduledEventId()]; ok {
				if task, ok := taskMap[taskID]; ok {
					task.Status = model.TaskStatusCompleted
					task.CompletedEventID = event.GetEventId()
					task.EndTime = timestampPBToTimestamp(event.GetEventTime())
					var result any
					if attrs.GetResult() != nil && len(attrs.GetResult().GetPayloads()) > 0 {
						if err := s.dataConverter.FromPayload(attrs.GetResult().GetPayloads()[0], &result); err == nil {
							// If result is a JSON string, unmarshal it
							if resStr, ok := result.(string); ok && resStr != "" {
								var resMap any
								if err := json.Unmarshal([]byte(resStr), &resMap); err == nil {
									result = resMap
								}
							}
							task.Output = result
						} else {
							task.Error = fmt.Sprintf("Failed to deserialize activity result: %v", err)
						}
					}
				}
			}

		case enums.EVENT_TYPE_ACTIVITY_TASK_FAILED:
			attrs := event.GetActivityTaskFailedEventAttributes()
			if taskID, ok := scheduledEventIdToTaskIdMap[attrs.GetScheduledEventId()]; ok {
				if task, ok := taskMap[taskID]; ok {
					task.Status = model.TaskStatusFailed
					task.CompletedEventID = event.GetEventId()
					task.EndTime = timestampPBToTimestamp(event.GetEventTime())
					if failure := attrs.GetFailure(); failure != nil {
						var sb strings.Builder
						sb.WriteString(failure.GetMessage())
						if cause := failure.GetCause(); cause != nil {
							if causeMsg := cause.GetMessage(); causeMsg != "" {
								sb.WriteString(" | Cause: ")
								sb.WriteString(causeMsg)
							}
						}
						if stack := failure.GetStackTrace(); stack != "" {
							sb.WriteString(" | StackTrace: ")
							sb.WriteString(stack)
						}
						task.Error = sb.String()
					} else {
						task.Error = "Unknown failure (no details)"
					}
				}
			}

		case enums.EVENT_TYPE_ACTIVITY_TASK_TIMED_OUT:
			attrs := event.GetActivityTaskTimedOutEventAttributes()
			if taskID, ok := scheduledEventIdToTaskIdMap[attrs.GetScheduledEventId()]; ok {
				if task, ok := taskMap[taskID]; ok {
					task.Status = model.TaskStatusTimedOut
					task.CompletedEventID = event.GetEventId()
					task.EndTime = timestampPBToTimestamp(event.GetEventTime())
					if failure := attrs.GetFailure(); failure != nil {
						var sb strings.Builder
						sb.WriteString(failure.GetMessage())
						if cause := failure.GetCause(); cause != nil {
							if causeMsg := cause.GetMessage(); causeMsg != "" {
								sb.WriteString(" | Cause: ")
								sb.WriteString(causeMsg)
							}
						}
						if stack := failure.GetStackTrace(); stack != "" {
							sb.WriteString(" | StackTrace: ")
							sb.WriteString(stack)
						}
						task.Error = sb.String()
					} else {
						task.Error = "Timeout (no failure details)"
					}
				}
			}

		// Cancel abandons the waiting activity. With WaitForCancellation false, history
		// often carries only CANCEL_REQUESTED, so handle both or replay keeps SCHEDULED (#36358).
		case enums.EVENT_TYPE_ACTIVITY_TASK_CANCEL_REQUESTED:
			attrs := event.GetActivityTaskCancelRequestedEventAttributes()
			if taskID, ok := scheduledEventIdToTaskIdMap[attrs.GetScheduledEventId()]; ok {
				if task, ok := taskMap[taskID]; ok {
					task.Status = model.TaskStatusCanceled
					task.EndTime = timestampPBToTimestamp(event.GetEventTime())
				}
			}

		case enums.EVENT_TYPE_ACTIVITY_TASK_CANCELED:
			attrs := event.GetActivityTaskCanceledEventAttributes()
			if taskID, ok := scheduledEventIdToTaskIdMap[attrs.GetScheduledEventId()]; ok {
				if task, ok := taskMap[taskID]; ok {
					task.Status = model.TaskStatusCanceled
					task.CompletedEventID = event.GetEventId()
					task.EndTime = timestampPBToTimestamp(event.GetEventTime())
				}
			}

		case enums.EVENT_TYPE_START_CHILD_WORKFLOW_EXECUTION_INITIATED:
			attrs := event.GetStartChildWorkflowExecutionInitiatedEventAttributes()
			var parentTaskID string
			found := false

			// Try to get from Memo first
			if attrs.Memo != nil {
				if memo, ok := attrs.Memo.GetFields()["parent_task_id"]; ok {
					if err := s.dataConverter.FromPayload(memo, &parentTaskID); err == nil {
						found = true
					}
				}
			}

			// Fallback: Parse from WorkflowID
			if !found {
				// Format: tenantID/accountID/parentWfID-taskID-parentRunID
				wfID := attrs.GetWorkflowId()
				parts := strings.Split(wfID, "/")
				if len(parts) > 0 {
					compositeID := parts[len(parts)-1]
					if len(compositeID) > 74 {
						remaining := compositeID[37:]
						if len(remaining) > 37 {
							parentTaskID = remaining[:len(remaining)-37]
							found = true
						}
					}
				}
			}

			if !found {
				logger.Error("Failed to resolve parent task ID for initiated child workflow", "workflowID", attrs.GetWorkflowId(), "error", "parent_task_id missing from memo and fallback parsing failed")
			}

			if found {
				// A switch-selected branch spawns its child workflow under the
				// hydrated ID "{switchID}-{branchID}", which is absent from the
				// definition. Resolve it so the branch is kept (it used to be
				// dropped here, leaving the step statusless) and so its Type and
				// Params are read from the node it belongs to.
				graphTaskID := resolveGraphTaskID(parentTaskID)
				if _, ok := definedTaskIDs[graphTaskID]; ok {
					// Prefer the real task Type/Params from the definition so the UI can render
					// a typed icon, schema-aware input panel, and the right detail label.
					// Falls back to the legacy "uses" placeholder when the parent task
					// isn't found in the definition (e.g. mid-edit workflow).
					defTask, hasDef := definedTaskByID[graphTaskID]
					taskType := "uses"
					if hasDef && defTask.Type != "" {
						taskType = defTask.Type
					}
					details := &model.TaskExecutionDetails{
						ID:               parentTaskID,
						Type:             taskType,
						Status:           model.TaskStatusScheduled,
						ScheduledEventID: event.GetEventId(),
						StartTime:        timestampPBToTimestamp(event.GetEventTime()),
					}
					if hasDef && len(defTask.Params) > 0 {
						details.Input = defTask.Params
					} else if attrs.GetInput() != nil && len(attrs.GetInput().GetPayloads()) > 0 {
						// Legacy fallback: surface the child workflow's declared input defaults
						// when we can't recover the call-site params from the definition.
						var childWf model.Workflow
						if err := s.dataConverter.FromPayload(attrs.GetInput().GetPayloads()[0], &childWf); err == nil {
							inputMap := make(map[string]any)
							for _, inp := range childWf.Definition.Inputs {
								inputMap[inp.ID] = inp.Default
							}
							details.Input = inputMap
						}
					}
					taskMap[parentTaskID] = details
				}
			}

		case enums.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED:
			attrs := event.GetWorkflowExecutionCompletedEventAttributes()
			if attrs.GetResult() != nil && len(attrs.GetResult().GetPayloads()) > 0 {
				var workflowResult any
				if err := s.dataConverter.FromPayload(attrs.GetResult().GetPayloads()[0], &workflowResult); err == nil {
					// If result is a JSON string, unmarshal it
					if resStr, ok := workflowResult.(string); ok && resStr != "" {
						var resMap any
						if err := json.Unmarshal([]byte(resStr), &resMap); err == nil {
							workflowResult = resMap
						}
					}
					workflowDetails.WorkflowResult = workflowResult
				} else {
					logger.Error("Failed to deserialize workflow result", "error", err)
				}
			}

		case enums.EVENT_TYPE_WORKFLOW_EXECUTION_FAILED:
			attrs := event.GetWorkflowExecutionFailedEventAttributes()
			if failure := attrs.GetFailure(); failure != nil {
				var sb strings.Builder
				sb.WriteString(failure.GetMessage())
				if cause := failure.GetCause(); cause != nil {
					if causeMsg := cause.GetMessage(); causeMsg != "" {
						sb.WriteString(" | Cause: ")
						sb.WriteString(causeMsg)
					}
				}
				if stack := failure.GetStackTrace(); stack != "" {
					sb.WriteString(" | StackTrace: ")
					sb.WriteString(stack)
				}
				workflowDetails.Error = sb.String()
			} else {
				workflowDetails.Error = "Unknown failure (no details)"
			}
		case enums.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_COMPLETED:
			attrs := event.GetChildWorkflowExecutionCompletedEventAttributes()
			childWorkflowId := attrs.GetWorkflowExecution().GetWorkflowId()
			childRunId := attrs.GetWorkflowExecution().GetRunId()

			var parentTaskID string
			var resolvedChildWorkflowID = childWorkflowId // Fallback to Temporal ID
			found := false

			// Describe the child workflow to get its memo
			childDescribe, err := s.temporalClient.DescribeWorkflowExecution(ctx.GetContext(), childWorkflowId, childRunId)
			if err != nil {
				logger.Error("Failed to describe child workflow execution", "error", err)
				continue
			}

			if childDescribe.WorkflowExecutionInfo.Memo != nil {
				memoFields := childDescribe.WorkflowExecutionInfo.Memo.GetFields()
				if memo, ok := memoFields["parent_task_id"]; ok {
					if err := s.dataConverter.FromPayload(memo, &parentTaskID); err == nil {
						found = true
					}
				}
				if memo, ok := memoFields["child_definition_id"]; ok {
					var childDefID string
					if err := s.dataConverter.FromPayload(memo, &childDefID); err == nil {
						resolvedChildWorkflowID = childDefID
					} else {
						logger.Error("Failed to decode child_definition_id from memo", "error", err)
					}
				}
			}

			if resolvedChildWorkflowID == childWorkflowId && !strings.HasPrefix(resolvedChildWorkflowID, "inline-") {
				logger.Warn("Could not resolve child definition ID from Memo, using Temporal WorkflowID", "temporalID", childWorkflowId)
			}

			// Fallback: Parse from WorkflowID
			if !found {
				parts := strings.Split(childWorkflowId, "/")
				if len(parts) > 0 {
					compositeID := parts[len(parts)-1]
					if len(compositeID) > 74 {
						remaining := compositeID[37:]
						if len(remaining) > 37 {
							parentTaskID = remaining[:len(remaining)-37]
							found = true
						}
					}
				}
			}

			if !found {
				logger.Error("Failed to resolve parent task ID for completed child workflow", "workflowID", childWorkflowId, "error", "parent_task_id missing from memo and fallback parsing failed")
			}

			if found {
				if parentTask, ok := taskMap[parentTaskID]; ok {
					parentTask.Status = model.TaskStatusCompleted
					parentTask.EndTime = timestampPBToTimestamp(event.GetEventTime())

					// Capture the child workflow's result on the parent task so the
					// Executions panel renders Output (was always empty before).
					// core.call-workflow has a fixed OutputSchema of
					// {workflow_id, run_id, output} — shape the payload to match so the
					// "Formatted according to ... output schema" UI binds correctly.
					if attrs.GetResult() != nil && len(attrs.GetResult().GetPayloads()) > 0 {
						var childResult any
						if err := s.dataConverter.FromPayload(attrs.GetResult().GetPayloads()[0], &childResult); err == nil {
							if parentTask.Type == "core.call-workflow" {
								parentTask.Output = map[string]any{
									"workflow_id": resolvedChildWorkflowID,
									"run_id":      childRunId,
									"output":      childResult,
								}
							} else {
								parentTask.Output = childResult
							}
						} else {
							logger.Error("Failed to deserialize child workflow result", "error", err)
						}
					}

					childDetails, err := s.GetDetailedWorkflowExecution(ctx, accountID, resolvedChildWorkflowID, childRunId)
					if err != nil {
						logger.Error("Failed to get child workflow execution details", "error", err)
					} else {
						parentTask.Children = childDetails.Tasks
					}
				}
			}

		case enums.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_FAILED, enums.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_TIMED_OUT:
			// Without these the step that spawned a child workflow (a branch of a
			// switch, or any core.call-workflow) stays SCHEDULED forever once the
			// child fails — the run view then shows a completed workflow with a
			// step stuck mid-flight.
			var childWorkflowId, childRunId, errMsg string
			status := model.TaskStatusFailed
			if event.GetEventType() == enums.EVENT_TYPE_CHILD_WORKFLOW_EXECUTION_FAILED {
				attrs := event.GetChildWorkflowExecutionFailedEventAttributes()
				childWorkflowId = attrs.GetWorkflowExecution().GetWorkflowId()
				childRunId = attrs.GetWorkflowExecution().GetRunId()
				errMsg = formatTemporalFailure(attrs.GetFailure(), "Child workflow failed (no details)")
			} else {
				attrs := event.GetChildWorkflowExecutionTimedOutEventAttributes()
				childWorkflowId = attrs.GetWorkflowExecution().GetWorkflowId()
				childRunId = attrs.GetWorkflowExecution().GetRunId()
				status = model.TaskStatusTimedOut
				errMsg = "Child workflow timed out"
			}

			parentTaskID, found := s.resolveChildParentTaskID(ctx, childWorkflowId, childRunId)
			if !found {
				logger.Error("Failed to resolve parent task ID for failed child workflow", "workflowID", childWorkflowId)
				continue
			}
			if parentTask, ok := taskMap[parentTaskID]; ok {
				parentTask.Status = status
				parentTask.EndTime = timestampPBToTimestamp(event.GetEventTime())
				parentTask.Error = errMsg
			}
		}
	}

	// Handle recursion for group tasks
	for _, task := range taskMap {
		if task.Type == "core.group" && task.Status == model.TaskStatusCompleted {
			if resultMap, ok := task.Output.(map[string]any); ok {
				childWorkflowId, wOK := resultMap["workflowId"].(string)
				childRunId, rOK := resultMap["runId"].(string)
				if wOK && rOK {
					childDetails, err := s.GetDetailedWorkflowExecution(ctx, accountID, childWorkflowId, childRunId)
					if err != nil {
						fmt.Printf("Failed to get child workflow execution details: %v\n", err)
					} else {
						task.Children = childDetails.Tasks
					}
				}
			}
		}
	}

	// core.call-workflow drill-down. When the executor's inline branch fires we already
	// populate Children from CHILD_WORKFLOW_EXECUTION_COMPLETED above. But the fallback
	// path in CallWorkflowTask.Execute() starts the called workflow via temporalClient
	// rather than as a Temporal child workflow, so the parent's history only carries
	// an ActivityTaskCompleted with the {workflow_id, run_id, output} payload — no
	// CHILD_WORKFLOW events. Recover the called run's task list by re-resolving from
	// the payload here so the Executions panel can show the nested tasks just like for
	// individually-run workflows.
	for _, task := range taskMap {
		if task.Type != "core.call-workflow" || task.Status != model.TaskStatusCompleted {
			continue
		}
		if task.Children != nil {
			continue // already populated via the inline child-workflow path
		}
		resultMap, ok := task.Output.(map[string]any)
		if !ok {
			continue
		}
		childWfID, wOK := resultMap["workflow_id"].(string)
		childRunID, rOK := resultMap["run_id"].(string)
		if !wOK || !rOK || childWfID == "" || childRunID == "" {
			continue
		}
		childDetails, err := s.GetDetailedWorkflowExecution(ctx, accountID, childWfID, childRunID)
		if err != nil {
			logger.Warn("Failed to resolve core.call-workflow drill-down", "taskID", task.ID, "childWorkflowID", childWfID, "childRunID", childRunID, "error", err)
			continue
		}
		task.Children = childDetails.Tasks
	}

	tasks := make([]model.TaskExecutionDetails, 0, len(taskMap))
	for _, task := range taskMap {
		tasks = append(tasks, *task)
	}

	// Virtualize container tasks. We detect containers by parameter shape so any
	// task adopting these conventions is handled uniformly:
	//   - `Tasks` / `params["tasks"]` — task lists embedded directly (group, foreach).
	//   - `params["cases"]`            — case-routing tasks where children execute
	//                                    under hydrated IDs like "{parentID}-{targetID}"
	//                                    (core.switch). The container itself runs as
	//                                    a real activity (resolution dispatch), so it
	//                                    arrives in taskMap with Input/Output/Status
	//                                    already populated and is folded back into the
	//                                    synthesized container below.
	containerTasks := make(map[string]bool)
	// Case-routing containers are handled differently from task-list containers:
	// their branches are nodes the user drew on the canvas, so they are hoisted
	// back to the top level under their original ID instead of being nested as
	// children of the switch. That is what lets the run view give the selected
	// branch its own status.
	caseRoutingContainers := make(map[string]bool)
	for _, t := range wfDef.Tasks {
		if len(t.Tasks) > 0 {
			containerTasks[t.ID] = true
		} else if _, ok := t.Params["tasks"]; ok {
			containerTasks[t.ID] = true
		} else if _, ok := t.Params["cases"]; ok {
			containerTasks[t.ID] = true
			caseRoutingContainers[t.ID] = true
		}
	}

	if len(containerTasks) > 0 {
		var newTasks []model.TaskExecutionDetails
		containerChildren := make(map[string][]model.TaskExecutionDetails)
		// Some container tasks (case-routing tasks like core.switch) dispatch
		// their resolution as an activity, so taskMap already carries an entry
		// for the container itself. Pull those aside so they become the
		// synthesized container rather than appearing as duplicates at the top
		// level.
		preexistingContainerEntries := make(map[string]model.TaskExecutionDetails)

		for _, t := range tasks {
			if _, isContainer := containerTasks[t.ID]; isContainer {
				preexistingContainerEntries[t.ID] = t
				continue
			}
			matchedContainer := ""
			// A task the definition declares under this exact ID ran in its own
			// right — never treat it as a container child, even when its name
			// happens to start with a container's ID ("dispatch-report").
			if _, isDefined := definedTaskIDs[t.ID]; !isDefined {
				// Find if task belongs to any container
				for containerID := range containerTasks {
					prefix := containerID + "-"
					if !strings.HasPrefix(t.ID, prefix) {
						continue
					}
					// Case-routing containers only own the branches they declare,
					// so an unrelated "{switchID}-…" task is not adopted.
					if caseRoutingContainers[containerID] && switchBranchOwner[strings.TrimPrefix(t.ID, prefix)] != containerID {
						continue
					}
					// Check if it's the longest match (handle nested naming if ambiguous)
					if len(containerID) > len(matchedContainer) {
						matchedContainer = containerID
					}
				}
			}

			if matchedContainer != "" {
				child := t
				child.ID = strings.TrimPrefix(t.ID, matchedContainer+"-")
				if caseRoutingContainers[matchedContainer] {
					// Branch selected by a switch: keep it at the top level under the
					// graph node's own ID so the run view and the API report its real
					// status instead of leaving the node blank.
					newTasks = append(newTasks, child)
				} else {
					containerChildren[matchedContainer] = append(containerChildren[matchedContainer], child)
				}
			} else {
				newTasks = append(newTasks, t)
			}
		}

		// Ensure containers with a preexisting entry are emitted even when no
		// child branch was scheduled (e.g. a switch that fell through with no
		// matching case and an empty default).
		for containerID := range preexistingContainerEntries {
			if _, ok := containerChildren[containerID]; !ok {
				containerChildren[containerID] = nil
			}
		}

		for containerID, children := range containerChildren {
			// Find definitions to get the type and params
			var taskType string
			var taskParams map[string]any
			for _, t := range wfDef.Tasks {
				if t.ID == containerID {
					taskType = t.Type
					taskParams = t.Params
					break
				}
			}

			// Special handling for core.foreach to group by iteration
			if taskType == "core.foreach" {
				iterationGroups := make(map[string][]model.TaskExecutionDetails)
				for _, child := range children {
					// Expected format: "{index}-{childTaskID}"
					parts := strings.SplitN(child.ID, "-", 2)
					if len(parts) == 2 {
						index := parts[0]
						// Update child ID to remove the index prefix for cleaner display inside the iteration group
						child.ID = parts[1]
						iterationGroups[index] = append(iterationGroups[index], child)
					} else {
						// Fallback for unexpected ID format
						iterationGroups["unknown"] = append(iterationGroups["unknown"], child)
					}
				}

				var newChildren []model.TaskExecutionDetails

				// Extract keys and sort them numerically
				var indices []int
				for indexStr := range iterationGroups {
					if idx, err := strconv.Atoi(indexStr); err == nil {
						indices = append(indices, idx)
					} else {
						// Handle non-numeric keys, or just append them directly
						newChildren = append(newChildren, model.TaskExecutionDetails{
							ID:       fmt.Sprintf("Iteration %s", indexStr),
							Type:     "iteration",
							Status:   model.TaskStatusFailed,
							Error:    fmt.Sprintf("Non-numeric iteration index: %s", indexStr),
							Children: iterationGroups[indexStr],
						})
					}
				}
				sort.Ints(indices) // Sort numerically

				for _, idx := range indices {
					index := strconv.Itoa(idx)
					iterChildren := iterationGroups[index]
					// Synthesize an "iteration" container
					iterTask := model.TaskExecutionDetails{
						ID:       fmt.Sprintf("Iteration %s", index),
						Type:     "iteration",               // synthetic type
						Status:   model.TaskStatusCompleted, // Aggregate status below
						Children: iterChildren,
					}

					// Aggregate status/time for the iteration container
					hasRunning := false
					hasFailed := false
					var minStart, maxEnd time.Time

					for _, child := range iterChildren {
						if child.Status == model.TaskStatusFailed {
							hasFailed = true
						}
						if child.Status == model.TaskStatusStarted || child.Status == model.TaskStatusScheduled {
							hasRunning = true
						}
						if child.StartTime != nil {
							if minStart.IsZero() || child.StartTime.Before(minStart) {
								minStart = *child.StartTime
							}
						}
						if child.EndTime != nil {
							if maxEnd.IsZero() || child.EndTime.After(maxEnd) {
								maxEnd = *child.EndTime
							}
						}
					}

					if hasFailed {
						iterTask.Status = model.TaskStatusFailed
					} else if hasRunning {
						iterTask.Status = model.TaskStatusStarted
					}

					if !minStart.IsZero() {
						iterTask.StartTime = &minStart
					}
					if !maxEnd.IsZero() {
						iterTask.EndTime = &maxEnd
					}
					newChildren = append(newChildren, iterTask)
				}
				children = newChildren
			}

			// Synthesize container task. If a preexisting entry exists (e.g. the
			// core.switch dispatched its resolution as an activity), use it as
			// the base so we preserve the container's own Input, Output, Status,
			// Error, and timings — children are the only field we always derive
			// here.
			preexisting, hasPreexisting := preexistingContainerEntries[containerID]
			var containerTask model.TaskExecutionDetails
			if hasPreexisting {
				containerTask = preexisting
				containerTask.Children = children
			} else {
				containerTask = model.TaskExecutionDetails{
					ID:     containerID,
					Type:   taskType,
					Status: model.TaskStatusCompleted,
					// Synthesized containers never ran as an activity, so they have
					// no recorded input. Surface the definition params instead —
					// otherwise the executions panel renders every field as N/A.
					Input:    taskParams,
					Children: children,
				}
			}

			hasRunning := false
			hasFailed := false
			var minStart, maxEnd time.Time

			for _, child := range children {
				if child.Status == model.TaskStatusFailed {
					hasFailed = true
				}
				if child.Status == model.TaskStatusStarted || child.Status == model.TaskStatusScheduled {
					hasRunning = true
				}
				if child.StartTime != nil {
					if minStart.IsZero() || child.StartTime.Before(minStart) {
						minStart = *child.StartTime
					}
				}
				if child.EndTime != nil {
					if maxEnd.IsZero() || child.EndTime.After(maxEnd) {
						maxEnd = *child.EndTime
					}
				}
			}

			// Only aggregate child status/timings into the container when it did NOT
			// record its own. The activity entry captures the container's intrinsic
			// outcome (e.g. switch resolved successfully) — a child branch failure
			// shouldn't overwrite that.
			if !hasPreexisting {
				if hasFailed {
					containerTask.Status = model.TaskStatusFailed
				} else if hasRunning {
					containerTask.Status = model.TaskStatusStarted
				}
				if !minStart.IsZero() {
					containerTask.StartTime = &minStart
				}
				if !maxEnd.IsZero() {
					containerTask.EndTime = &maxEnd
				}
			}

			newTasks = append(newTasks, containerTask)
		}
		tasks = newTasks
	}

	// Branches a switch did NOT take never reach Temporal, so history carries no
	// event for them and they would otherwise be indistinguishable from a step
	// that ran without reporting. Derive their outcome from the switch's own
	// `routed_to` output and stamp them SKIPPED.
	if len(switchBranchOwner) > 0 {
		present := make(map[string]bool, len(tasks))
		taskByID := make(map[string]model.TaskExecutionDetails, len(tasks))
		for _, t := range tasks {
			present[t.ID] = true
			taskByID[t.ID] = t
		}

		var skippedIDs []string
		for branchID, switchID := range switchBranchOwner {
			if present[branchID] {
				continue
			}
			switchTask, ok := taskByID[switchID]
			if !ok || switchTask.Status != model.TaskStatusCompleted {
				continue // switch never resolved — nothing to infer from
			}
			out, ok := switchTask.Output.(map[string]any)
			if !ok {
				continue
			}
			routed, ok := out["routed_to"].([]any)
			if !ok {
				continue // legacy switch shape (embedded_tasks) — leave as-is
			}
			wasRouted := false
			for _, r := range routed {
				if id, ok := r.(string); ok && id == branchID {
					wasRouted = true
					break
				}
			}
			if wasRouted {
				continue // selected branch missing for some other reason; don't mislabel
			}
			skippedIDs = append(skippedIDs, branchID)
		}

		sort.Strings(skippedIDs) // map iteration order would otherwise vary per call
		for _, branchID := range skippedIDs {
			defTask := definedTaskByID[branchID]
			tasks = append(tasks, model.TaskExecutionDetails{
				ID:     branchID,
				Type:   defTask.Type,
				Status: model.TaskStatusSkipped,
				Input:  defTask.Params,
			})
		}
	}

	workflowDetails.Tasks = tasks

	// Redact after virtualization so synthesized and skipped rows are covered and
	// task IDs are exact definition IDs.
	RedactExecutionSecrets(workflowDetails, wfDef, s.secretValues(ctx, accountID))

	var sanitizeTaskExecutionDetails func([]model.TaskExecutionDetails)
	sanitizeTaskExecutionDetails = func(tasks []model.TaskExecutionDetails) {
		for i := range tasks {
			if tasks[i].Children == nil {
				tasks[i].Children = []model.TaskExecutionDetails{}
			}
			if tasks[i].RetryPolicy != nil && tasks[i].RetryPolicy.NonRetryableErrorTypes == nil {
				tasks[i].RetryPolicy.NonRetryableErrorTypes = []string{}
			}
			sanitizeTaskExecutionDetails(tasks[i].Children) // Recurse for children
		}
	}
	sanitizeTaskExecutionDetails(workflowDetails.Tasks) // Start sanitization from the top-level tasks

	return workflowDetails, nil
}

// CountWorkflows counts workflows with optional filters for status and trigger type.
func (s *Service) CountWorkflows(ctx *security.RequestContext, req model.WorkflowCountRequest) (model.WorkflowCountResponse, error) {
	accountIDs, err := ResolveReadableAccounts(ctx, req.AccountIDs)
	if err != nil {
		return model.WorkflowCountResponse{}, err
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()

	count, err := s.store.CountWorkflows(ctx.GetContext(), tenantID, accountIDs, req.Status, req.TriggerType)
	if err != nil {
		return model.WorkflowCountResponse{}, fmt.Errorf("failed to count workflows: %w", err)
	}

	return model.WorkflowCountResponse{Count: count}, nil
}

// CountWorkflowExecutions counts workflow executions with optional filters using Temporal's CountWorkflow API.
func (s *Service) CountWorkflowExecutions(ctx *security.RequestContext, req model.WorkflowExecutionCountRequest) (model.WorkflowExecutionCountResponse, error) {
	if !ctx.GetSecurityContext().CanReadAccountData(req.AccountID, "workflows") {
		return model.WorkflowExecutionCountResponse{}, common.ErrorUnauthorized("account not accessible")
	}

	if err := checkTemporalIDs(req.AccountID); err != nil {
		return model.WorkflowExecutionCountResponse{}, err
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()

	// Build the Temporal query with filters
	var conditions []string
	conditions = append(conditions, fmt.Sprintf("%s='%s'", model.SearchAttrTenantID, escapeTemporalString(tenantID)))
	conditions = append(conditions, fmt.Sprintf("%s='%s'", model.SearchAttrAccountID, escapeTemporalString(req.AccountID)))

	if req.TriggerType != "" {
		conditions = append(conditions, fmt.Sprintf("%s='%s'", model.SearchAttrWorkflowTrigger, escapeTemporalString(req.TriggerType)))
	}

	if req.WorkflowID != "" {
		conditions = append(conditions, fmt.Sprintf("%s='%s'", model.SearchAttrWorkflowID, escapeTemporalString(req.WorkflowID)))
	}

	if req.StartDate != nil {
		conditions = append(conditions, fmt.Sprintf("StartTime >= '%s'", req.StartDate.Format(time.RFC3339)))
	}

	if req.EndDate != nil {
		conditions = append(conditions, fmt.Sprintf("StartTime <= '%s'", req.EndDate.Format(time.RFC3339)))
	}

	if req.Status != "" {
		// Map our status to Temporal execution status
		temporalStatus := mapToTemporalStatus(req.Status)
		if temporalStatus != "" {
			conditions = append(conditions, fmt.Sprintf("ExecutionStatus='%s'", temporalStatus))
		}
	}

	query := strings.Join(conditions, " AND ")

	resp, err := s.temporalClient.CountWorkflow(ctx.GetContext(), &workflowservice.CountWorkflowExecutionsRequest{
		Query: query,
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			slog.Info("workflow execution count canceled", "error", err, "query", query)
		} else {
			slog.Error("failed to count workflow executions", "error", err, "query", query)
		}
		return model.WorkflowExecutionCountResponse{}, fmt.Errorf("failed to count workflow executions: %w", err)
	}

	return model.WorkflowExecutionCountResponse{Count: resp.GetCount()}, nil
}

// mapToTemporalStatus maps our workflow execution status to Temporal's execution status
func mapToTemporalStatus(status model.WorkflowExecutionStatus) string {
	switch status {
	case model.WorkflowExecutionStatusRunning:
		return "Running"
	case model.WorkflowExecutionStatusCompleted:
		return "Completed"
	case model.WorkflowExecutionStatusFailed:
		return "Failed"
	case model.WorkflowExecutionStatusCanceled:
		return "Canceled"
	case model.WorkflowExecutionStatusTerminated:
		return "Terminated"
	case model.WorkflowExecutionStatusTimedOut:
		return "TimedOut"
	case model.WorkflowExecutionStatusContinuedAsNew:
		return "ContinuedAsNew"
	default:
		return ""
	}
}

// ListWorkflowVersions returns the retained history (up to
// model.MaxWorkflowVersionsPerWorkflow) for a workflow, newest first.
func (s *Service) ListWorkflowVersions(ctx *security.RequestContext, accountId, id string) ([]model.WorkflowVersion, error) {
	if accountId == "" || id == "" {
		return nil, fmt.Errorf("accountId and id are required")
	}
	if !ctx.GetSecurityContext().CanReadAccountData(accountId, "workflows") {
		return nil, common.ErrorUnauthorized("account not accessible")
	}
	if _, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("workflow with ID %s not found: %w", id, sql.ErrNoRows)
		}
		return nil, err
	}
	return s.store.ListWorkflowVersions(ctx.GetContext(), id, model.MaxWorkflowVersionsPerWorkflow)
}

// GetWorkflowVersion returns one workflow_versions row for preview.
func (s *Service) GetWorkflowVersion(ctx *security.RequestContext, accountId, id string, versionNumber int) (*model.WorkflowVersion, error) {
	if accountId == "" || id == "" || versionNumber <= 0 {
		return nil, fmt.Errorf("accountId, id, version_number are required")
	}
	if !ctx.GetSecurityContext().CanReadAccountData(accountId, "workflows") {
		return nil, common.ErrorUnauthorized("account not accessible")
	}
	if _, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("workflow with ID %s not found: %w", id, sql.ErrNoRows)
		}
		return nil, err
	}
	v, err := s.store.GetWorkflowVersion(ctx.GetContext(), id, versionNumber)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("version %d of workflow %s not found: %w", versionNumber, id, sql.ErrNoRows)
		}
		return nil, err
	}
	return v, nil
}

// RestoreWorkflowVersion loads the definition from `versionNumber` into the
// draft (workflows.definition). It does NOT create a new version row and does
// NOT change the live version pointer — it is purely a draft mutation, so the
// user can either re-publish or keep iterating. Live + history are preserved.
func (s *Service) RestoreWorkflowVersion(ctx *security.RequestContext, accountId, id string, versionNumber int) (model.Workflow, error) {
	if accountId == "" || id == "" || versionNumber <= 0 {
		return model.Workflow{}, fmt.Errorf("accountId, id, version_number are required")
	}
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeUpdate) &&
		!canWriteWorkflows(ctx.GetSecurityContext(), accountId) {
		return model.Workflow{}, common.ErrorUnauthorized("account not accessible")
	}

	current, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Workflow{}, fmt.Errorf("workflow with ID %s not found: %w", id, sql.ErrNoRows)
		}
		return model.Workflow{}, err
	}

	target, err := s.store.GetWorkflowVersion(ctx.GetContext(), id, versionNumber)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Workflow{}, fmt.Errorf("version %d of workflow %s not found: %w", versionNumber, id, sql.ErrNoRows)
		}
		return model.Workflow{}, err
	}

	// Preserve name/tags/status; swap in the target version's definition.
	// updateWorkflowInternal handles updated_by, validation, webhook side-effects.
	toApply := *current
	toApply.Definition = target.Definition

	// Drop the AI-invocation grant if the version being restored cannot carry it.
	// Every version saved before this feature existed lacks an llm_description, so
	// carrying the flag through would fail struct validation and make rollback
	// impossible for any automation that has since been opted in — the common case,
	// not an edge one. Dropping it matches what an AI edit and the settings UI both
	// do when the preconditions stop holding: the automation is genuinely no longer
	// describable to the assistant, so the grant cannot stand.
	if toApply.AIInvocable && !toApply.Definition.SupportsAIInvocation() {
		toApply.AIInvocable = false
		toApply.AIAutoApprove = false
		ctx.GetLogger().Info("restore dropped AI invocation: restored version cannot support it",
			"workflow_id", id, "account_id", accountId, "version_number", versionNumber)
	}

	updated, err := s.updateWorkflowInternal(ctx, accountId, id, toApply)
	if err != nil {
		return updated, err
	}

	// Lineage bookkeeping: the draft now mirrors `target`, so point
	// draft_version_id at it. Done after the definition write succeeds so a
	// validation failure above leaves the existing draft_version_id intact.
	if err := s.store.SetDraftVersionID(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id, target.ID); err != nil {
		return updated, fmt.Errorf("failed to update draft_version_id after restore: %w", err)
	}
	updated.DraftVersionID = &target.ID
	n := target.VersionNumber
	updated.DraftVersionNumber = &n
	if target.Name != nil {
		nm := *target.Name
		updated.DraftVersionName = &nm
	} else {
		updated.DraftVersionName = nil
	}
	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationVersionRestore, audit.EventActionUpdate, audit.EventStatusSuccess,
		id, workflowAuditSnapshot(current), workflowAuditSnapshot(&updated),
		map[string]any{
			"version_number": versionNumber,
			"version_id":     target.ID,
		},
	)
	return updated, nil
}

// PublishWorkflow snapshots the current draft (workflows.definition) as a new
// workflow_versions row. If setLive is true the new version is also marked
// live so future executions run it; otherwise the existing live pointer is
// unchanged. Either way the draft itself is preserved untouched.
//
// status decides what state the new version (and, when setLive=true, the
// workflow row mirror) lands in. Empty defaults to PAUSED — see the
// CreateWorkflow comment for the reasoning behind opt-in activation. This is
// the only path that lets a user publish directly into ACTIVE / PAUSED /
// INACTIVE; the publish action no longer silently force-activates.
func (s *Service) PublishWorkflow(ctx *security.RequestContext, accountId, id string, name, description *string, setLive bool, status model.WorkflowStatus) (*model.WorkflowVersion, error) {
	if accountId == "" || id == "" {
		return nil, fmt.Errorf("accountId and id are required")
	}
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeUpdate) &&
		!canWriteWorkflows(ctx.GetSecurityContext(), accountId) {
		return nil, common.ErrorUnauthorized("account not accessible")
	}
	if status == "" {
		status = model.WorkflowStatusPaused
	}
	validStatuses := map[model.WorkflowStatus]struct{}{
		model.WorkflowStatusActive:   {},
		model.WorkflowStatusPaused:   {},
		model.WorkflowStatusInactive: {},
	}
	if _, ok := validStatuses[status]; !ok {
		return nil, common.ErrorBadRequest(fmt.Sprintf("invalid status %q for publish", status))
	}
	wf, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("workflow with ID %s not found: %w", id, sql.ErrNoRows)
		}
		return nil, err
	}
	// No-change guard: publishing a draft that is byte-for-byte (JSONB
	// semantically) identical to the live version would only mint a duplicate
	// workflow_versions row, so reject it outright. Find computes
	// DraftDiffersFromLive as true whenever no live version exists, keeping
	// first-time publishes unaffected. Known TOCTOU: Find runs outside
	// PublishVersion's tx, so a concurrent racing publish can still slip
	// through — worst case is the old (pre-guard) behavior.
	if wf.LiveVersionID != nil && !wf.DraftDiffersFromLive {
		liveV := 0
		if wf.LiveVersionNumber != nil {
			liveV = *wf.LiveVersionNumber
		}
		return nil, common.ErrorBadRequest(fmt.Sprintf("no changes to publish: draft is identical to live version v%d", liveV))
	}
	userID := ctx.GetSecurityContext().GetUserId()
	v, err := s.store.PublishVersion(ctx.GetContext(), id, userID, model.WorkflowVersionSourcePublish, name, description, nil, status)
	if err != nil {
		return nil, fmt.Errorf("failed to publish workflow version: %w", err)
	}
	if setLive {
		// SetLiveVersion mirrors the new live version's status onto
		// workflows.status in the same UPDATE, so the workflow row's
		// administrative state always matches what the live version says.
		if err := s.store.SetLiveVersion(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id, v.ID, ctx.GetSecurityContext().GetUserId()); err != nil {
			return nil, fmt.Errorf("failed to mark new version live: %w", err)
		}
		v.IsLive = true
		wf.Status = status
		wf.LiveVersionStatus = status
		if err := s.recordOwner(ctx, accountId, id, wf); err != nil {
			return nil, err
		}

		// (Re)register triggers for the just-published definition. Re-registering
		// on every publish (rather than only on status flips) keeps the system
		// resilient: schedule / webhook triggers may have been added or removed
		// in the new definition, and handleWorkflowTrigger re-syncs them.
		// handleWorkflowTrigger itself looks at wf.Status to decide whether the
		// scheduled job should be left paused or running, so flipping
		// wf.Status above is the single decision point.
		tenantId := ctx.GetSecurityContext().GetTenantId()
		if _, _, err := s.handleWorkflowTrigger(ctx, id, tenantId, accountId, wf); err != nil {
			return nil, fmt.Errorf("failed to register triggers on publish: %w", err)
		}
	}
	publishAttrs := map[string]any{
		"version_number": v.VersionNumber,
		"version_id":     v.ID,
		"set_live":       setLive,
		"status":         string(status),
	}
	if name != nil {
		publishAttrs["name"] = *name
	}
	if description != nil {
		publishAttrs["description"] = *description
	}
	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationVersionPublish, audit.EventActionCreate, audit.EventStatusSuccess,
		id, nil, workflowAuditSnapshot(wf), publishAttrs,
	)
	return v, nil
}

// recordOwner makes the caller the owner unattended runs of this workflow act
// as. Called only when a version becomes live (publish-as-live, set-live) — the
// deliberate "this is what runs now" act. Pause/resume and draft edits never
// call it, so they cannot silently change whose rights an automation uses. A
// system caller (no user) leaves the owner unchanged. wf, when given, is updated
// in memory so trigger registration that follows bakes the new owner.
func (s *Service) recordOwner(ctx *security.RequestContext, accountId, id string, wf *model.Workflow) error {
	userID := ctx.GetSecurityContext().GetUserId()
	if userID == "" || userID == security.GetSystemUserId() {
		return nil
	}
	if err := s.store.SetRunAsUserID(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id, userID); err != nil {
		return err
	}
	if wf != nil {
		wf.RunAsUserID = userID
	}
	return nil
}

// SetLiveWorkflowVersion flips workflows.live_version_id to the given version.
// This is a pointer-only change: it does NOT modify the draft (workflows.definition)
// or the workflow's status, so unpublished edits are preserved across rollbacks.
func (s *Service) SetLiveWorkflowVersion(ctx *security.RequestContext, accountId, id string, versionNumber int) (*model.Workflow, error) {
	if accountId == "" || id == "" || versionNumber <= 0 {
		return nil, fmt.Errorf("accountId, id, version_number are required")
	}
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeUpdate) &&
		!canWriteWorkflows(ctx.GetSecurityContext(), accountId) {
		return nil, common.ErrorUnauthorized("account not accessible")
	}
	target, err := s.store.GetWorkflowVersion(ctx.GetContext(), id, versionNumber)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("version %d of workflow %s not found: %w", versionNumber, id, sql.ErrNoRows)
		}
		return nil, err
	}
	if err := s.store.SetLiveVersion(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id, target.ID, ctx.GetSecurityContext().GetUserId()); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("workflow with ID %s not found: %w", id, sql.ErrNoRows)
		}
		return nil, fmt.Errorf("failed to set live workflow version: %w", err)
	}
	if err := s.recordOwner(ctx, accountId, id, nil); err != nil {
		return nil, err
	}
	wf, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id)
	if err != nil {
		return wf, err
	}

	// Re-sync Temporal so scheduled runs follow the rolled-back live version.
	// SetLiveVersion only moves the DB live pointer; without this the Temporal
	// schedule keeps executing the previously-baked version's definition and
	// paused-state (H3). handleWorkflowTrigger re-bakes from the new live version
	// (via createOrUpdateSchedule's resolver) and re-applies the runtime gate —
	// mirroring what UpdateWorkflowVersionStatus already does for the live version.
	if _, _, err := s.handleWorkflowTrigger(ctx, id, ctx.GetSecurityContext().GetTenantId(), accountId, wf); err != nil {
		return wf, fmt.Errorf("failed to re-sync triggers after set-live: %w", err)
	}

	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationVersionSetLive, audit.EventActionUpdate, audit.EventStatusSuccess,
		id, nil, workflowAuditSnapshot(wf),
		map[string]any{
			"version_number": versionNumber,
			"version_id":     target.ID,
		},
	)
	return wf, nil
}

// UpdateWorkflowVersionMetadata patches the mutable metadata fields (name,
// description) on an existing version. A nil pointer leaves the column
// unchanged; "" clears it.
func (s *Service) UpdateWorkflowVersionMetadata(ctx *security.RequestContext, accountId, id string, versionNumber int, name, description *string) (*model.WorkflowVersion, error) {
	if accountId == "" || id == "" || versionNumber <= 0 {
		return nil, fmt.Errorf("accountId, id, version_number are required")
	}
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeUpdate) &&
		!canWriteWorkflows(ctx.GetSecurityContext(), accountId) {
		return nil, common.ErrorUnauthorized("account not accessible")
	}
	if _, err := s.store.Find(ctx.GetContext(), ctx.GetSecurityContext().GetTenantId(), accountId, id); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("workflow with ID %s not found: %w", id, sql.ErrNoRows)
		}
		return nil, err
	}
	v, err := s.store.UpdateVersionMetadata(ctx.GetContext(), id, versionNumber, name, description)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("version %d of workflow %s not found: %w", versionNumber, id, sql.ErrNoRows)
		}
		return nil, err
	}
	metaAttrs := map[string]any{
		"version_number": versionNumber,
		"version_id":     v.ID,
	}
	if name != nil {
		metaAttrs["name"] = *name
	}
	if description != nil {
		metaAttrs["description"] = *description
	}
	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationVersionUpdate, audit.EventActionUpdate, audit.EventStatusSuccess,
		id, nil,
		map[string]any{"version_number": v.VersionNumber, "version_id": v.ID, "name": v.Name, "description": v.Description},
		metaAttrs,
	)
	return v, nil
}

// UpdateWorkflowVersionStatus flips a single version's runtime gate
// (Active / Paused / Inactive). When the target is the live version the DAO
// mirrors status onto workflows.status in the same transaction, so listing
// filters stay consistent. Triggers are re-synced after a live-version status
// change so Temporal schedule jobs / webhook subscriptions follow the gate.
func (s *Service) UpdateWorkflowVersionStatus(ctx *security.RequestContext, accountId, id string, versionNumber int, status model.WorkflowStatus) (*model.WorkflowVersion, error) {
	if accountId == "" || id == "" || versionNumber <= 0 {
		return nil, fmt.Errorf("accountId, id, version_number are required")
	}
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeUpdate) &&
		!canWriteWorkflows(ctx.GetSecurityContext(), accountId) {
		return nil, common.ErrorUnauthorized("account not accessible")
	}
	validStatuses := map[model.WorkflowStatus]struct{}{
		model.WorkflowStatusActive:   {},
		model.WorkflowStatusPaused:   {},
		model.WorkflowStatusInactive: {},
	}
	if _, ok := validStatuses[status]; !ok {
		return nil, common.ErrorBadRequest(fmt.Sprintf("invalid status %q", status))
	}
	tenantId := ctx.GetSecurityContext().GetTenantId()
	target, err := s.store.GetWorkflowVersion(ctx.GetContext(), id, versionNumber)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("version %d of workflow %s not found: %w", versionNumber, id, sql.ErrNoRows)
		}
		return nil, err
	}
	wasLive, err := s.store.UpdateVersionStatus(ctx.GetContext(), tenantId, accountId, id, target.ID, ctx.GetSecurityContext().GetUserId(), status)
	if err != nil {
		return nil, fmt.Errorf("failed to update version status: %w", err)
	}
	// Mutating a non-live version is just a metadata change — no Temporal
	// schedules to (re)wire. Mutating the live version flips the runtime gate,
	// so re-run handleWorkflowTrigger to register / unregister downstream.
	if wasLive {
		wf, err := s.store.Find(ctx.GetContext(), tenantId, accountId, id)
		if err != nil {
			return nil, fmt.Errorf("failed to reload workflow after status change: %w", err)
		}
		if _, _, err := s.handleWorkflowTrigger(ctx, id, tenantId, accountId, wf); err != nil {
			return nil, fmt.Errorf("failed to resync triggers after status change: %w", err)
		}
	}
	target.Status = status
	target.IsLive = wasLive
	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationVersionStatusUpdate, audit.EventActionUpdate, audit.EventStatusSuccess,
		id, nil,
		map[string]any{"version_number": versionNumber, "version_id": target.ID, "status": string(status), "is_live": wasLive},
		nil,
	)
	return target, nil
}

// DeleteWorkflowVersion hard-deletes a single version of a workflow. It refuses
// to delete the live version (workflows.live_version_id) or the version the
// current draft is branched off (workflows.draft_version_id) — those are still
// load-bearing, so the user must make another version live / checkout elsewhere
// first. Past executions store version_number as a plain int, so deleting a
// version never orphans execution history. The DAO repeats the live/draft guard
// inside its DELETE to stay correct under a concurrent make-live / checkout.
func (s *Service) DeleteWorkflowVersion(ctx *security.RequestContext, accountId, id string, versionNumber int) error {
	if accountId == "" || id == "" || versionNumber <= 0 {
		return fmt.Errorf("accountId, id, version_number are required")
	}
	if !ctx.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeUpdate) &&
		!canWriteWorkflows(ctx.GetSecurityContext(), accountId) {
		return common.ErrorUnauthorized("account not accessible")
	}
	tenantId := ctx.GetSecurityContext().GetTenantId()
	// Resolve the workflow first: Find is tenant/account-scoped, so a caller
	// with no access (or a cross-tenant id) fails fast here before we touch the
	// unscoped GetWorkflowVersion lookup.
	wf, err := s.store.Find(ctx.GetContext(), tenantId, accountId, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("workflow with ID %s not found: %w", id, sql.ErrNoRows)
		}
		return err
	}
	if wf == nil {
		return fmt.Errorf("workflow with ID %s not found: %w", id, sql.ErrNoRows)
	}
	target, err := s.store.GetWorkflowVersion(ctx.GetContext(), id, versionNumber)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("version %d of workflow %s not found: %w", versionNumber, id, sql.ErrNoRows)
		}
		return err
	}
	if target == nil {
		return fmt.Errorf("version %d of workflow %s not found: %w", versionNumber, id, sql.ErrNoRows)
	}
	if wf.LiveVersionID != nil && *wf.LiveVersionID == target.ID {
		return common.ErrorBadRequest("cannot delete the live version; make another version live first")
	}
	if wf.DraftVersionID != nil && *wf.DraftVersionID == target.ID {
		return common.ErrorBadRequest("cannot delete the version the current draft is based on")
	}
	if err := s.store.DeleteWorkflowVersion(ctx.GetContext(), tenantId, accountId, id, target.ID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("version %d of workflow %s not found: %w", versionNumber, id, sql.ErrNoRows)
		}
		return fmt.Errorf("failed to delete workflow version: %w", err)
	}
	emitWorkflowAudit(
		ctx, accountId,
		audit.EventTypeAutomationVersionDelete, audit.EventActionDelete, audit.EventStatusSuccess,
		id, map[string]any{"version_number": versionNumber, "version_id": target.ID}, nil,
		map[string]any{"version_number": versionNumber, "version_id": target.ID},
	)
	return nil
}

// approvalSkipState is a mark's audit state: whether the step runs without asking.
func approvalSkipState(taskID string, on bool) map[string]any {
	return map[string]any{"task_id": taskID, "runs_without_approval": on}
}

// isAccountAdmin: a super admin, a tenant admin of the account's tenant, or a
// holder of the account_admin role on it. Never HasAccountAccess, which also
// passes a k8s namespace admin.
func isAccountAdmin(sc *security.SecurityContext, accountID string) bool {
	if sc == nil || accountID == "" {
		return false
	}
	if sc.IsSuperAdmin() {
		return true
	}
	if !slices.Contains(sc.ListAccountIds(), accountID) {
		return false
	}
	return sc.IsTenantAdmin() || sc.HasScopedRole(security.AUTH_ACCOUNT_ADMIN_ROLE, accountID)
}

func approvalSkipCaller(ctx *security.RequestContext, accountID string) error {
	sc := ctx.GetSecurityContext()
	if !isAccountAdmin(sc, accountID) {
		return common.ErrorUnauthorized("only an account admin can let a step run without approval")
	}
	if ctx.IsAITriggered() {
		return common.ErrorUnauthorized("the AI assistant cannot let a step run without approval")
	}
	if user := sc.GetUserId(); user == "" || user == security.GetSystemUserId() {
		return common.ErrorUnauthorized("a signed-in person is required to let a step run without approval")
	}
	return nil
}

const (
	// approvalSkipScanRuns is how many of the newest runs are read to find
	// the clean ones; older runs, and runs past the server's run retention,
	// do not count.
	approvalSkipScanRuns = 20
	// approvalSkipMaxUndo is the longest undo note a mark takes, in characters.
	approvalSkipMaxUndo = 1000
)

// loadRecentRuns returns the newest finished runs of a workflow with their
// steps, newest first, and fails when any of them cannot be read (readRuns).
// A var so tests can supply runs.
var loadRecentRuns = func(s *Service, ctx *security.RequestContext, accountID, workflowID string) ([]*model.WorkflowExecutionDetails, error) {
	list, err := s.ListWorkflowExecutions(ctx, accountID, workflowID, model.ListWorkflowExecutionRequest{Limit: approvalSkipScanRuns})
	if err != nil {
		return nil, err
	}
	return readRuns(list.Executions, func(executionID string) (*model.WorkflowExecutionDetails, error) {
		return s.GetDetailedWorkflowExecution(ctx, accountID, workflowID, executionID)
	})
}

type approvalSkipEval struct {
	check  model.ApprovalSkipCheck
	target model.ApprovalSkipTarget
	runs   []model.ApprovalSkipRun
}

// evaluateApprovalSkip judges an approval step against the live version and,
// when nothing else stands in the way, counts its clean runs. A run that
// cannot be read is an error, not a run passed over.
func (s *Service) evaluateApprovalSkip(ctx *security.RequestContext, accountID, workflowID, taskID string) (approvalSkipEval, error) {
	tenantID := ctx.GetSecurityContext().GetTenantId()
	wf, err := s.store.Find(ctx.GetContext(), tenantID, accountID, workflowID)
	if err != nil {
		return approvalSkipEval{}, err
	}
	ev := approvalSkipEval{check: model.ApprovalSkipCheck{TaskID: taskID, RequiredRuns: approvalSkipRequiredRuns, Reasons: []string{}}}
	add := func(rs ...string) {
		for _, r := range rs {
			if !slices.Contains(ev.check.Reasons, r) {
				ev.check.Reasons = append(ev.check.Reasons, r)
			}
		}
	}
	on, flagErr := featureEnabledForAccount(common.FeatureApprovalSkip, tenantID, accountID)
	if flagErr != nil {
		ctx.GetLogger().Warn("approval skip: feature flag lookup failed", "account_id", accountID, "error", flagErr)
	}
	if !on || flagErr != nil {
		add(skipFeatureOff)
	}
	if wf.Binding != nil {
		add(skipAgentAutomation)
	}
	live, _, err := s.resolveLiveExecution(ctx.GetContext(), workflowID)
	switch {
	case errors.Is(err, model.ErrNoLiveVersion):
		add(skipNotPublished)
	case err != nil:
		return ev, err
	default:
		target, reasons := approvalSkipTarget(live, accountID, taskID)
		add(reasons...)
		ev.target = target
		ev.check.GatedTaskID, ev.check.Answer = target.GatedTaskID, target.Answer
		if target.Hash != "" && definitionHash(wf.Definition) != target.Hash {
			add(skipDraftDiffers)
		}
		if len(reasons) == 0 {
			ev.check.Change = approvalSkipChange(live, target.GatedTaskID)
			runs, err := loadRecentRuns(s, ctx, accountID, workflowID)
			if err != nil {
				return ev, err
			}
			ev.check.ScannedRuns = len(runs)
			ev.runs = cleanApprovedRuns(runs, taskID, target)
			ev.check.CleanRuns = len(ev.runs)
			if len(ev.runs) < approvalSkipRequiredRuns {
				add(skipTooFewCleanRuns)
			}
		}
	}
	ev.check.Eligible = len(ev.check.Reasons) == 0
	skip, err := s.store.FindApprovalSkip(ctx.GetContext(), tenantID, accountID, workflowID, taskID)
	if err != nil {
		return ev, err
	}
	if skip != nil {
		named := s.namedApprovalSkips(ctx, []model.ApprovalSkip{*skip})
		ev.check.Skip = &named[0]
	}
	return ev, nil
}

// CheckApprovalSkip says whether an approval step may run without asking,
// counting its clean runs. Account admins only: it reads the run history.
func (s *Service) CheckApprovalSkip(ctx *security.RequestContext, accountID, workflowID, taskID string) (model.ApprovalSkipCheck, error) {
	if accountID == "" || workflowID == "" || taskID == "" {
		return model.ApprovalSkipCheck{}, common.ErrorBadRequest("account_id, id and task_id are required")
	}
	if err := approvalSkipCaller(ctx, accountID); err != nil {
		return model.ApprovalSkipCheck{}, err
	}
	ev, err := s.evaluateApprovalSkip(ctx, accountID, workflowID, taskID)
	return ev.check, err
}

// UpdateApprovalSkip marks an approval step to run without asking, or removes
// the mark. Marking re-checks everything against the live version and needs
// the admin's note on how to undo the change; removing always works, and the
// next run asks.
func (s *Service) UpdateApprovalSkip(ctx *security.RequestContext, accountID, workflowID, taskID string, enabled bool, undo string) (*model.ApprovalSkip, error) {
	if accountID == "" || workflowID == "" || taskID == "" {
		return nil, common.ErrorBadRequest("account_id, id and task_id are required")
	}
	if err := approvalSkipCaller(ctx, accountID); err != nil {
		return nil, err
	}
	tenantID := ctx.GetSecurityContext().GetTenantId()
	if !enabled {
		if _, err := s.store.Find(ctx.GetContext(), tenantID, accountID, workflowID); err != nil {
			return nil, err
		}
		deleted, err := s.store.DeleteApprovalSkip(ctx.GetContext(), tenantID, accountID, workflowID, taskID)
		if err != nil {
			return nil, err
		}
		if deleted {
			emitWorkflowAudit(ctx, accountID, audit.EventTypeAutomationUpdate, audit.EventActionDelete, audit.EventStatusSuccess,
				workflowID, approvalSkipState(taskID, true), approvalSkipState(taskID, false), map[string]any{"change": "approval_skip"})
		}
		return nil, nil
	}
	undo = strings.TrimSpace(undo)
	if undo == "" {
		return nil, common.ErrorBadRequest("say how to undo the change before letting it run without approval")
	}
	if len([]rune(undo)) > approvalSkipMaxUndo {
		return nil, common.ErrorBadRequest(fmt.Sprintf("the undo note is longer than %d characters", approvalSkipMaxUndo))
	}
	ev, err := s.evaluateApprovalSkip(ctx, accountID, workflowID, taskID)
	if err != nil {
		return nil, err
	}
	if !ev.check.Eligible {
		return nil, common.ErrorBadRequest("this step cannot run without approval: " + strings.Join(ev.check.Reasons, ", "))
	}
	skip := model.ApprovalSkip{
		TaskID:         taskID,
		GatedTaskID:    ev.target.GatedTaskID,
		Answer:         ev.target.Answer,
		StepHash:       ev.target.Hash,
		Undo:           undo,
		CleanRuns:      len(ev.runs),
		QualifyingRuns: ev.runs,
		AllowedBy:      ctx.GetSecurityContext().GetUserId(),
		AllowedAt:      time.Now().UTC(),
	}
	if err := s.store.UpsertApprovalSkip(ctx.GetContext(), tenantID, accountID, workflowID, skip); err != nil {
		return nil, err
	}
	emitWorkflowAudit(ctx, accountID, audit.EventTypeAutomationUpdate, audit.EventActionUpdate, audit.EventStatusSuccess,
		workflowID, approvalSkipState(taskID, false),
		map[string]any{"task_id": taskID, "runs_without_approval": true, "gated_task_id": skip.GatedTaskID, "answer": skip.Answer, "undo": undo, "clean_runs": skip.CleanRuns, "qualifying_runs": skip.QualifyingRuns},
		map[string]any{"change": "approval_skip"})
	named := s.namedApprovalSkips(ctx, []model.ApprovalSkip{skip})
	return &named[0], nil
}

// namedApprovalSkips fills in who allowed each mark.
func (s *Service) namedApprovalSkips(ctx *security.RequestContext, skips []model.ApprovalSkip) []model.ApprovalSkip {
	ids := make([]string, 0, len(skips))
	for _, sk := range skips {
		ids = append(ids, sk.AllowedBy)
	}
	names, err := s.store.GetUserNames(ctx.GetContext(), ids)
	if err != nil {
		ctx.GetLogger().Warn("approval skip: user names not read", "error", err)
	}
	for i := range skips {
		skips[i].AllowedByName = names[skips[i].AllowedBy]
	}
	return skips
}

// clearStaleApprovalSkips deletes the marks a saved draft no longer binds: any
// edit to the definition other than moving nodes changes the hash. A failure
// is logged, not returned: a stale mark never answers, since the run hashes
// what it executes.
func (s *Service) clearStaleApprovalSkips(ctx *security.RequestContext, accountID, workflowID string, def model.WorkflowDefinition) {
	tenantID := ctx.GetSecurityContext().GetTenantId()
	skips, err := s.store.ListApprovalSkips(ctx.GetContext(), tenantID, accountID, workflowID)
	if err != nil {
		ctx.GetLogger().Warn("approval skip: marks not read after a save", "workflow_id", workflowID, "error", err)
		return
	}
	for _, sk := range skips {
		target, reasons := approvalSkipTarget(def, accountID, sk.TaskID)
		if len(reasons) == 0 && target.Hash == sk.StepHash && target.GatedTaskID == sk.GatedTaskID && target.Answer == sk.Answer {
			continue
		}
		deleted, err := s.store.DeleteApprovalSkip(ctx.GetContext(), tenantID, accountID, workflowID, sk.TaskID)
		if err != nil {
			ctx.GetLogger().Warn("approval skip: stale mark not deleted", "workflow_id", workflowID, "task_id", sk.TaskID, "error", err)
			continue
		}
		if deleted {
			emitWorkflowAudit(ctx, accountID, audit.EventTypeAutomationUpdate, audit.EventActionDelete, audit.EventStatusSuccess,
				workflowID, approvalSkipState(sk.TaskID, true), approvalSkipState(sk.TaskID, false), map[string]any{"change": "approval_skip", "reason": "step_edited"})
		}
	}
}

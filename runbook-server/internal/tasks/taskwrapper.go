package tasks

import (
	"context" // Add this import
	"encoding/json"
	"errors"
	"fmt"
	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks/types"
	"nudgebee/runbook/services/audit"
	"nudgebee/runbook/services/security"
	"strings"
	"time"

	"github.com/google/uuid"
	enums "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
)

// TaskWrapper adapts a Task to the Temporal activity signature.
type TaskWrapper struct {
	Task           types.Task
	TemporalClient client.Client
	Store          model.WorkflowStore
	Converter      converter.DataConverter
	// Authorizer checks each step against the run's principal. Nil means
	// DefaultStepAuthorizer; tests set a stub.
	Authorizer *StepAuthorizer
	// Secrets loads the run account's secret values, which are masked in the
	// step's logs and in the error it returns. Nil masks nothing.
	Secrets SecretLoader
}

func (tw *TaskWrapper) authorizer() StepAuthorizer {
	if tw.Authorizer != nil {
		return *tw.Authorizer
	}
	return DefaultStepAuthorizer
}

const (
	// Internal param keys for workflow metadata
	ParamTenantID   = "_tenant_id"
	ParamAccountID  = "_account_id"
	ParamWorkflowID = "_workflow_id"
	ParamEventID    = "_event_id"
	ParamUserID     = "_user_id"
	// ParamRunAsUserID is the run's principal: whose rights each step is
	// checked against. _user_id stays the display identity (last editor).
	ParamRunAsUserID     = "_run_as_user_id"
	ParamVars            = "_vars" // New: Current state of global vars map
	ParamDryRun          = "_dry_run"
	ParamWorkflowName    = "_workflow_name"
	ParamUserDisplayName = "_user_display_name"
	// ParamSourceWorkflowID is the saved automation a dry run was started from.
	ParamSourceWorkflowID = "_source_workflow_id"
	// ParamMaxTier is the run's tier ceiling (the definition's max_tier): a
	// step with a higher tier is refused. Absent or 0 means no ceiling.
	ParamMaxTier = "_max_tier"
	// ParamApprovalGate marks the run's own approval gate (the engine-added
	// model.ApprovalGateTaskID step); set only by the executor.
	ParamApprovalGate = "_approval_gate"
	// ParamApprovalSkip lets an approval step answer from an account admin's
	// mark (#44556): the hash, gated step and answer the run's definition
	// binds. Set only by the executor; the mark must match all three.
	ParamApprovalSkip = "_approval_skip"
)

// Execute is the method registered with Temporal. It extracts workflow metadata from params,
// injects them into context, builds TaskContext, and calls the real Task.Execute.
func (tw *TaskWrapper) Execute(ctx context.Context, params map[string]any) (any, error) {
	if !activity.IsActivity(ctx) {
		return nil, fmt.Errorf("TaskWrapper.Execute must be called within a Temporal Activity context")
	}

	// Extract workflow metadata from params if present
	tenantID, _ := params[ParamTenantID].(string)
	accountID, _ := params[ParamAccountID].(string)
	workflowID, _ := params[ParamWorkflowID].(string)
	eventID, _ := params[ParamEventID].(string)
	userID, _ := params[ParamUserID].(string)
	isDryRun, _ := params[ParamDryRun].(bool)
	workflowName, _ := params[ParamWorkflowName].(string)
	userDisplayName, _ := params[ParamUserDisplayName].(string)
	sourceWorkflowID, _ := params[ParamSourceWorkflowID].(string)
	// The run's principal. Runs started before principals existed carry only
	// _user_id (the workflow's last editor), which is who they acted as then.
	principal, _ := params[ParamRunAsUserID].(string)
	if principal == "" {
		principal = userID
	}
	maxTier, readable := tierParam(params[ParamMaxTier])
	approvalGate, _ := params[ParamApprovalGate].(string)
	approvalSkip := approvalSkipFromParam(params[ParamApprovalSkip])

	// Build TaskContext (includes logger, metadata, etc.). Its user is the
	// principal, so outbound calls carry the identity the step was checked as.
	// Its logger masks the account's secret values, as does every error below.
	secrets := newStepSecrets(ctx, tw.Secrets, tenantID, accountID, activity.GetLogger(ctx))
	logger := newScrubbingLogger(activity.GetLogger(ctx), secrets)
	taskCtx := types.NewTemporalTaskContextFromActivity(ctx, tenantID, accountID, workflowID, eventID, principal, workflowName, userDisplayName, sourceWorkflowID, tw.TemporalClient, tw.Converter, tw.Store, logger, isDryRun)

	// Remove internal metadata keys from params before passing to real task
	delete(params, ParamTenantID)
	delete(params, ParamAccountID)
	delete(params, ParamWorkflowID)
	delete(params, ParamEventID)
	delete(params, ParamUserID)
	delete(params, ParamRunAsUserID)
	delete(params, ParamVars) // Defensive: strip legacy ParamVars from in-flight (pre-fix) activity inputs; no longer attached by the executor
	delete(params, ParamDryRun)
	delete(params, ParamWorkflowName)
	delete(params, ParamUserDisplayName)
	delete(params, ParamSourceWorkflowID)
	delete(params, ParamMaxTier)
	delete(params, ParamApprovalGate)
	delete(params, ParamApprovalSkip)

	// Checked before anything else about the step: it needs no lookups, and a
	// step built at run time is exactly what the static check could not see.
	// A ceiling that cannot be read refuses the step rather than lifting it.
	if !readable {
		return nil, temporal.NewNonRetryableApplicationError(
			fmt.Sprintf("step %s has an unreadable tier ceiling", tw.Task.GetName()), "StepTierExceeded", nil)
	}
	if maxTier > 0 {
		if tier, _ := TierFor(tw.Task.GetName()); tier > maxTier {
			activity.GetLogger(ctx).Warn("step refused: above the run's tier",
				"task", tw.Task.GetName(), "tier", tier, "max_tier", maxTier, "workflow_id", workflowID)
			return nil, temporal.NewNonRetryableApplicationError(
				fmt.Sprintf("step %s is tier %d, above this automation's tier %d", tw.Task.GetName(), tier, maxTier),
				"StepTierExceeded", nil)
		}
	}

	if err := readOnlyTenantRefusal(tw.Task.GetName(), tenantID); err != nil {
		activity.GetLogger(ctx).Warn("step refused: tenant is read-only", "task", tw.Task.GetName(), "workflow_id", workflowID)
		return nil, err
	}

	if schema := tw.Task.InputSchema(); schema != nil {
		if err := schema.Process(params); err != nil {
			return nil, scrubError(err, secrets)
		}
		// Saving refuses a value outside a parameter's options; an automation
		// saved before that check keeps running, and is reported here instead.
		if bad := schema.OptionViolations(params); len(bad) > 0 {
			logger.Warn("step parameters outside their allowed values; saving this automation again will be refused",
				"task", tw.Task.GetName(), "params", bad, "workflow_id", workflowID)
		}
	}

	// The run's own approval gate only waits for an answer: it needs no right
	// of the principal's, and who may answer is checked when they answer.
	if approvalGate != "" && tw.Task.GetName() == "core.approval" && activity.GetInfo(ctx).ActivityID == model.ApprovalGateTaskID {
		activity.GetLogger(ctx).Info("step authorization skipped for the run's approval gate", "workflow_id", workflowID)
		return tw.Task.Execute(taskCtx, params)
	}

	stepAccount := StepAccount(params, accountID)
	authErr := tw.authorizer().Authorize(ctx, StepAuthInput{
		TaskName:      tw.Task.GetName(),
		TenantID:      tenantID,
		Principal:     principal,
		RunAccountID:  accountID,
		StepAccountID: stepAccount,
		CheckRunRight: true,
		Params:        params,
	})
	activity.GetLogger(ctx).Info("step authorization",
		"task", tw.Task.GetName(), "principal", principal, "account_id", stepAccount,
		"workflow_id", workflowID, "allowed", authErr == nil)
	if authErr != nil {
		return nil, authErr
	}

	if approvalSkip != nil && !isDryRun && tw.Task.GetName() == "core.approval" {
		if output, ok := tw.answerFromMark(ctx, tenantID, accountID, workflowID, *approvalSkip); ok {
			return output, nil
		}
	}

	result, err := tw.Task.Execute(taskCtx, params)
	return result, scrubError(err, secrets)
}

// tierParam reads the tier ceiling from activity params, where a number
// arrives as float64 after the JSON round trip and as an int when built in the
// same process. Absent means no ceiling; anything else that is not a whole
// number from 0 to TierUnrestricted is unreadable.
func tierParam(v any) (int, bool) {
	var n float64
	switch x := v.(type) {
	case nil:
		return 0, true
	case int:
		n = float64(x)
	case int32:
		n = float64(x)
	case int64:
		n = float64(x)
	case float64:
		n = x
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return 0, false
		}
		n = f
	default:
		return 0, false
	}
	if n != float64(int(n)) || n < 0 || n > TierUnrestricted {
		return 0, false
	}
	return int(n), true
}

// approvalSkipFromParam reads ParamApprovalSkip; nil when absent or unreadable.
func approvalSkipFromParam(v any) *model.ApprovalSkipTarget {
	m, _ := v.(map[string]any)
	hash, _ := m["hash"].(string)
	gated, _ := m["gated_task_id"].(string)
	answer, _ := m["answer"].(string)
	if hash == "" || gated == "" || answer == "" {
		return nil
	}
	return &model.ApprovalSkipTarget{Hash: hash, GatedTaskID: gated, Answer: answer}
}

// approvalSkipEnabled reports whether the account has steps that run without
// approval turned on. A var so tests can set it.
var approvalSkipEnabled = func(tenantID, accountID string) (bool, error) {
	return common.IsFeatureEnabledForAccount(common.FeatureApprovalSkip, tenantID, accountID)
}

// recordApprovalSkipped writes the audit row of an approval that answers
// itself. A var so tests can see it.
var recordApprovalSkipped = func(ctx context.Context, tenantID, accountID, workflowID, executionID, taskID string, skip *model.ApprovalSkip) error {
	rc := security.NewRequestContextForTenantAccountAdmin(tenantID, skip.AllowedBy, []string{accountID}).WithContext(context.WithoutCancel(ctx))
	err := audit.CreateAudit(rc, &audit.AuditRequest{Audits: []audit.Audit{{
		Id:            uuid.New().String(),
		UserId:        skip.AllowedBy,
		TenantId:      tenantID,
		AccountId:     accountID,
		EventTime:     time.Now().UTC(),
		EventCategory: audit.EventCategoryAutomation,
		EventType:     audit.EventTypeAutomationApprovalSkipped,
		EventState:    map[string]any{"workflow_id": workflowID, "execution_id": executionID, "task_id": taskID, "status": skip.Answer},
		EventActor:    audit.EventActorAutorunbookService,
		EventTarget:   workflowID,
		EventAction:   audit.EventActionExecute,
		EventStatus:   audit.EventStatusSuccess,
		EventAttr: map[string]any{
			"source": "ran_without_approval", "allowed_by": skip.AllowedBy, "allowed_at": skip.AllowedAt.UTC().Format(time.RFC3339),
			"clean_runs": skip.CleanRuns, "gated_task_id": skip.GatedTaskID,
		},
	}}})
	if err != nil {
		return fmt.Errorf("approval skip audit: %w", err)
	}
	return nil
}

// recordApprovalSkipDemoted writes the audit row of a mark the answer path
// deleted because the workflow's last run failed, the same row the run-end
// demotion writes. A var so tests can see it.
var recordApprovalSkipDemoted = func(ctx context.Context, tenantID, accountID, workflowID, taskID, failedRunID string) error {
	rc := security.NewRequestContextForTenantAccountAdmin(tenantID, "", []string{accountID}).WithContext(context.WithoutCancel(ctx))
	return audit.CreateAudit(rc, &audit.AuditRequest{Audits: []audit.Audit{{
		Id:             uuid.New().String(),
		TenantId:       tenantID,
		AccountId:      accountID,
		EventTime:      time.Now().UTC(),
		EventCategory:  audit.EventCategoryAutomation,
		EventType:      audit.EventTypeAutomationUpdate,
		EventPrevState: map[string]any{"task_id": taskID, "runs_without_approval": true},
		EventState:     map[string]any{"task_id": taskID, "runs_without_approval": false},
		EventActor:     audit.EventActorAutorunbookService,
		EventTarget:    workflowID,
		EventAction:    audit.EventActionDelete,
		EventStatus:    audit.EventStatusSuccess,
		EventAttr:      map[string]any{"change": "approval_skip", "reason": "demoted", "execution_id": failedRunID},
	}}})
}

// lastRunVerdict is what the workflow's last closed run says about answering
// from a mark.
type lastRunVerdict int

const (
	lastRunClean  lastRunVerdict = iota // completed with no failed step on record, or no closed run
	lastRunFailed                       // failed: ask, and the mark goes
	lastRunUnsure                       // nothing says it failed, nor that it did not: ask, keep the mark
)

// lastClosedRun reads the newest closed run of the workflow other than the
// current one (one row of the run list's visibility query; the current run is
// still running, so it is not listed) and judges it:
//
//   - Failed, TimedOut and Terminated failed. So did a run that completed with
//     a step failed under failure_policy "continue" (its failed_step_count
//     memo): the listing does not say which step, and it may be the gated one.
//   - A canceled run (or any other end) is unsure: the listing cannot tell a
//     cancel after a failure from a plain cancel, so the step asks and the
//     mark stays. Once a person's run completes, the mark answers again.
//
// Every closed run of the workflow counts, a draft run's or a called run's
// too. The visibility store lists the newest close first by default (as
// syncLastExecutionStatus relies on). It returns the run's id. Any read error
// is returned, and the caller asks.
func (tw *TaskWrapper) lastClosedRun(ctx context.Context, tenantID, accountID, workflowID, currentRunID string) (lastRunVerdict, string, error) {
	if tw.TemporalClient == nil {
		return lastRunUnsure, "", errors.New("no Temporal client to read the last run")
	}
	quote := strings.NewReplacer(`\`, `\\`, "'", "''").Replace
	query := fmt.Sprintf("%s='%s' AND %s='%s' AND %s='%s' AND ExecutionStatus!='Running'",
		model.SearchAttrTenantID, quote(tenantID), model.SearchAttrAccountID, quote(accountID), model.SearchAttrWorkflowID, quote(workflowID))
	resp, err := tw.TemporalClient.ListWorkflow(ctx, &workflowservice.ListWorkflowExecutionsRequest{Query: query, PageSize: 1})
	if err != nil {
		return lastRunUnsure, "", err
	}
	if len(resp.GetExecutions()) == 0 {
		return lastRunClean, "", nil
	}
	last := resp.GetExecutions()[0]
	runID := last.GetExecution().GetRunId()
	if runID == currentRunID {
		return lastRunUnsure, runID, errors.New("the last closed run is this run")
	}
	switch last.GetStatus() {
	case enums.WORKFLOW_EXECUTION_STATUS_FAILED, enums.WORKFLOW_EXECUTION_STATUS_TIMED_OUT, enums.WORKFLOW_EXECUTION_STATUS_TERMINATED:
		return lastRunFailed, runID, nil
	case enums.WORKFLOW_EXECUTION_STATUS_COMPLETED:
	default:
		return lastRunUnsure, runID, nil
	}
	p, ok := last.GetMemo().GetFields()[model.MemoFailedStepCount]
	if !ok {
		return lastRunClean, runID, nil
	}
	dc := tw.Converter
	if dc == nil {
		dc = converter.GetDefaultDataConverter()
	}
	var failed int64
	if err := dc.FromPayload(p, &failed); err != nil {
		return lastRunUnsure, runID, fmt.Errorf("failed_step_count of run %s: %w", runID, err)
	}
	if failed > 0 {
		return lastRunFailed, runID, nil
	}
	return lastRunClean, runID, nil
}

// demoteMark deletes a mark the answer path found after a failed run, with
// the audit row the run-end demotion writes. Best effort: the step asks
// whether or not the mark goes.
func (tw *TaskWrapper) demoteMark(ctx context.Context, tenantID, accountID, workflowID, taskID, failedRunID string) {
	logger := activity.GetLogger(ctx)
	deleted, err := tw.Store.DeleteApprovalSkip(ctx, tenantID, accountID, workflowID, taskID)
	if err != nil {
		logger.Warn("approval skip: mark not deleted after a failed run; asking", "workflow_id", workflowID, "task_id", taskID, "failed_run_id", failedRunID, "error", err)
		return
	}
	if !deleted {
		return
	}
	if err := recordApprovalSkipDemoted(ctx, tenantID, accountID, workflowID, taskID, failedRunID); err != nil {
		logger.Warn("approval skip: demotion audit row not written", "workflow_id", workflowID, "task_id", taskID, "error", err)
	}
}

// answerFromMark answers an approval step from an account admin's mark
// instead of asking, when the account has the feature on, the mark binds
// exactly what this run's definition does (hash, gated step and answer), and
// the workflow's last closed run did not fail. After any failed last run the
// step asks and the mark is deleted, whether or not the run-end demotion ran
// (its activity can run out of retries, and a terminated run or a dead worker
// never runs it). The audit row is written before the answer; any doubt (a
// lookup error, no mark, a mismatch, a last run that cannot be read, an audit
// row that could not be written) means the step asks.
//
// The executor sends no target for a run the AI assistant started, so such a
// run never gets here.
//
// The output says who allowed it and leaves approver empty: nobody approved
// this run.
func (tw *TaskWrapper) answerFromMark(ctx context.Context, tenantID, accountID, workflowID string, target model.ApprovalSkipTarget) (map[string]any, bool) {
	logger := activity.GetLogger(ctx)
	info := activity.GetInfo(ctx)
	taskID := info.ActivityID
	if tw.Store == nil || workflowID == "" || taskID == "" {
		return nil, false
	}
	on, err := approvalSkipEnabled(tenantID, accountID)
	if err != nil || !on {
		if err != nil {
			logger.Warn("approval skip: feature flag lookup failed; asking", "workflow_id", workflowID, "task_id", taskID, "error", err)
		}
		return nil, false
	}
	skip, err := tw.Store.FindApprovalSkip(ctx, tenantID, accountID, workflowID, taskID)
	if err != nil {
		logger.Warn("approval skip: mark lookup failed; asking", "workflow_id", workflowID, "task_id", taskID, "error", err)
		return nil, false
	}
	if skip == nil || skip.StepHash != target.Hash || skip.GatedTaskID != target.GatedTaskID || skip.Answer != target.Answer {
		if skip != nil {
			logger.Info("approval skip: mark does not match this run's steps; asking", "workflow_id", workflowID, "task_id", taskID)
		}
		return nil, false
	}
	verdict, lastRunID, err := tw.lastClosedRun(ctx, tenantID, accountID, workflowID, info.WorkflowExecution.RunID)
	switch {
	case err != nil:
		logger.Warn("approval skip: last run not read; asking", "workflow_id", workflowID, "task_id", taskID, "error", err)
		return nil, false
	case verdict == lastRunFailed:
		logger.Info("approval skip: the last run failed; asking and deleting the mark", "workflow_id", workflowID, "task_id", taskID, "failed_run_id", lastRunID)
		tw.demoteMark(ctx, tenantID, accountID, workflowID, taskID, lastRunID)
		return nil, false
	case verdict != lastRunClean:
		logger.Info("approval skip: the last run neither completed cleanly nor failed (a cancel); asking", "workflow_id", workflowID, "task_id", taskID, "last_run_id", lastRunID)
		return nil, false
	}
	if err := recordApprovalSkipped(ctx, tenantID, accountID, workflowID, info.WorkflowExecution.RunID, taskID, skip); err != nil {
		logger.Warn("approval skip: audit row not written; asking", "workflow_id", workflowID, "task_id", taskID, "error", err)
		return nil, false
	}
	name := ""
	if names, err := tw.Store.GetUserNames(ctx, []string{skip.AllowedBy}); err == nil {
		name = names[skip.AllowedBy]
	}
	who := name
	if who == "" {
		who = "an account admin"
	}
	logger.Info("approval answered from its mark", "workflow_id", workflowID, "task_id", taskID, "answer", skip.Answer, "allowed_by", skip.AllowedBy)
	return map[string]any{
		"status":               skip.Answer,
		"approver":             "",
		"comments":             fmt.Sprintf("Ran without approval, allowed by %s on %s", who, skip.AllowedAt.UTC().Format("2 Jan 2006")),
		"ran_without_approval": true,
		"allowed_by":           skip.AllowedBy,
		"allowed_by_name":      name,
		"allowed_at":           skip.AllowedAt.UTC().Format(time.RFC3339),
		"clean_runs":           skip.CleanRuns,
		"undo":                 skip.Undo,
	}, true
}

package workflow

import (
	"context"
	"log/slog"
	"time"

	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks"
	"nudgebee/runbook/services/security"
)

// RunGate decides runs of automations bound to an agent (workflows.bee). An
// extension registers one from its init(); without one, a bound automation
// never runs and gets no schedule.
type RunGate interface {
	// CheckRun is called on the shared run tail for every run of a bound
	// automation, whatever started it. On success it says how the run starts.
	CheckRun(ctx *security.RequestContext, accountID string, wf *model.Workflow, memo map[string]any, trigger model.WorkflowTrigger, inputs map[string]any) (RunDecision, error)
	// CheckTriggerRun is called on the shared run tail when a person starts a
	// workflow bound as a trigger by hand (its other starts never reach the
	// gate). runKey is the Temporal workflow id the run will have, so the
	// extension can find this run from inside it. On success it says how the
	// run starts.
	CheckTriggerRun(ctx *security.RequestContext, accountID string, wf *model.Workflow, memo map[string]any, inputs map[string]any, runKey string) (RunDecision, error)
	// DecideApproval is called when a person answers a run's approval gate
	// in the app, before the answer reaches the run. It refuses a decider who
	// may not decide (an approver must be allowed every step the run would
	// take) and records the decision. status is "approve" or "reject".
	DecideApproval(ctx *security.RequestContext, accountID, workflowID, ref, status string) error
	// ApprovalNotDelivered records that a decision DecideApproval accepted did
	// not reach the run, so the decider may answer again.
	ApprovalNotDelivered(ctx *security.RequestContext, ref string, cause error)
	// Binding returns the stored binding of a workflow (nil when unbound).
	// Read before a schedule is registered: scheduled runs start on Temporal
	// without passing CheckRun.
	Binding(ctx context.Context, tenantID, workflowID string) (*model.WorkflowBinding, error)
}

// RunDecision is how an allowed run starts.
type RunDecision struct {
	// Started, when set, is called with the new execution's id.
	Started func(executionID string)
	// Approval, when set, puts an approval in front of the run's own steps:
	// none of them runs until a person approves it through DecideApproval.
	Approval *RunApproval
	// RunAsOwner makes the workflow's owner, as stored, the run's principal
	// instead of the requester, who stays the one recorded as starting it. A
	// gate can only choose the stored owner, never name another user.
	RunAsOwner bool
	// NotStarted, when set, is called when the run was allowed but did not
	// start.
	NotStarted func(cause error)
}

// RunApproval is the approval a run waits on before its own steps.
type RunApproval struct {
	// Ref names the decision at the gate; only an approval carrying it lets
	// the run go on.
	Ref string
	// Timeout is how long the run waits; no answer by then stops the run.
	Timeout time.Duration
	// Message is what the approver is asked.
	Message string
}

// RunGateDeps is what a RunGate gets when the service is built.
type RunGateDeps struct {
	Store        model.WorkflowStore
	TaskRegistry *tasks.TaskRegistry
	// Workflows is the service's own writer, for an extension that creates
	// and deletes workflows (a bee install) through the same checks,
	// schedules and audit as every other caller.
	Workflows WorkflowWriter
}

// WorkflowWriter creates, deletes and runs workflows as the request's user.
type WorkflowWriter interface {
	CreateWorkflow(ctx *security.RequestContext, accountId string, wf model.Workflow) (string, string, error)
	DeleteWorkflow(ctx *security.RequestContext, accountId, id string) error
	ExecuteWorkflow(ctx *security.RequestContext, accountId, id string, triggerType model.WorkflowTrigger, inputs map[string]any) (string, error)
	// CompleteApprovalTaskFromUI answers a run's pending approval as the
	// request's user (a run gate's approval goes through DecideApproval).
	CompleteApprovalTaskFromUI(ctx *security.RequestContext, accountID, workflowID, executionID, taskID, status, comments string) error
}

// Reasons an approval answer is refused with because its run can no longer
// take it: the execution has ended, or the approval it waited on is gone
// (timed out or already completed).
const (
	ApprovalReasonNotRunning = "not_running"
	ApprovalReasonGone       = "approval_gone"
)

var runGateFactory func(RunGateDeps) RunGate

// RegisterRunGate sets the RunGate every Service built afterwards uses. Call
// it from an init().
func RegisterRunGate(factory func(RunGateDeps) RunGate) {
	runGateFactory = factory
}

// SetRunGate replaces the service's gate (tests).
func (s *Service) SetRunGate(g RunGate) {
	s.runGate = g
}

// RunFinishedFunc is told, from the activity that records a run's last status,
// that the execution of a bound automation (its Temporal run id) ended with
// status and message. It runs on whichever worker records the status, so it
// may not rely on state the run's starter held. A run that ends without that
// activity (a terminated one) is told by tellRunFinished instead, so the
// function may be told twice of one run.
type RunFinishedFunc func(ctx context.Context, wf model.Workflow, executionID string, status model.WorkflowExecutionStatus, message string) error

var runFinished RunFinishedFunc

// RegisterRunFinished sets the function told when a bound automation's run
// ends. Call it from an init().
func RegisterRunFinished(f RunFinishedFunc) {
	runFinished = f
}

// tellRunFinished tells the run-finished function of a bound automation's run
// that ended where its own status activity never ran: one this service
// terminated, or one found closed when a person tried to answer it. A failure
// is logged; what the caller was doing stands.
func tellRunFinished(ctx context.Context, wf *model.Workflow, executionID string, status model.WorkflowExecutionStatus, message string) {
	if runFinished == nil || wf == nil || !wf.Binding.IsAutomation() || !isTerminalStatus(status) {
		return
	}
	if err := runFinished(ctx, *wf, executionID, status, message); err != nil {
		slog.Error("could not record the end of a bound automation's run", "workflow_id", wf.ID, "execution_id", executionID, "status", status, "error", err)
	}
}

// tellRunEnded is tellRunFinished for a caller that has only the workflow's id.
func (s *Service) tellRunEnded(ctx context.Context, tenantID, accountID, workflowID, executionID string, status model.WorkflowExecutionStatus, message string) {
	if runFinished == nil {
		return
	}
	wf, err := s.store.Find(ctx, tenantID, accountID, workflowID)
	if err != nil {
		slog.Warn("could not read the workflow to record the end of its run", "workflow_id", workflowID, "execution_id", executionID, "error", err)
		return
	}
	tellRunFinished(ctx, wf, executionID, status, message)
}

// errBoundAutomationUnavailable refuses a bound automation when no gate is
// registered: only its agent may start it, and nothing here can tell.
var errBoundAutomationUnavailable = func() error {
	e := common.ErrorUnauthorized("this automation is bound to an agent and only that agent can run it")
	e.Reason = "bound_automation"
	return e
}

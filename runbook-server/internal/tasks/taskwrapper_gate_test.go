package tasks

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks/types"
	"nudgebee/runbook/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enums "go.temporal.io/api/enums/v1"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/mocks"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/workflow"
)

// approvalDouble stands in for core.approval: it records that it ran.
type approvalDouble struct{ ran *bool }

func (approvalDouble) GetName() string             { return "core.approval" }
func (approvalDouble) GetDescription() string      { return "test double" }
func (approvalDouble) GetDisplayName() string      { return "test double" }
func (approvalDouble) InputSchema() *types.Schema  { return nil }
func (approvalDouble) OutputSchema() *types.Schema { return nil }
func (a approvalDouble) Execute(types.TaskContext, map[string]any) (any, error) {
	*a.ran = true
	return map[string]any{"status": "approve"}, nil
}

// runApprovalStep runs the approval through TaskWrapper as activity
// activityID, with a principal who holds no right at all.
func runApprovalStep(t *testing.T, activityID string, params map[string]any) (ran, checked bool, err error) {
	t.Helper()
	authz := StepAuthorizer{
		LoadContext: func(context.Context, string, string) (*security.SecurityContext, error) {
			checked = true
			return principalContext(t, nil, nil, nil), nil
		},
		UserStatus: func(context.Context, string, string) (UserState, error) { return UserState{Active: true}, nil },
	}
	tw := &TaskWrapper{Task: approvalDouble{ran: &ran}, Authorizer: &authz}

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(tw.Execute, activity.RegisterOptions{Name: "core.approval"})
	env.RegisterWorkflowWithOptions(func(ctx workflow.Context) error {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{ActivityID: activityID, StartToCloseTimeout: time.Minute})
		return workflow.ExecuteActivity(ctx, "core.approval", params).Get(ctx, nil)
	}, workflow.RegisterOptions{Name: "gate-test"})
	env.ExecuteWorkflow("gate-test")
	return ran, checked, env.GetWorkflowError()
}

// The run's own approval gate waits for an answer without any right of the
// principal's; any other approval step is checked as before.
func TestTaskWrapperExemptsOnlyTheRunsApprovalGate(t *testing.T) {
	gate := stepParams(map[string]any{ParamRunAsUserID: "bee", ParamApprovalGate: "run-1/entry-1"})
	ran, checked, err := runApprovalStep(t, model.ApprovalGateTaskID, gate)
	require.NoError(t, err)
	assert.True(t, ran)
	assert.False(t, checked, "the gate needs no right of the principal's")

	for name, tc := range map[string]struct {
		activityID string
		params     map[string]any
	}{
		"an approval step of the workflow's own": {"ask", gate},
		"the gate's id without the run's mark":   {model.ApprovalGateTaskID, stepParams(map[string]any{ParamRunAsUserID: "bee"})},
	} {
		t.Run(name, func(t *testing.T) {
			ran, checked, err := runApprovalStep(t, tc.activityID, tc.params)
			require.Error(t, err)
			assert.Contains(t, err.Error(), ErrTypeStepPermissionDenied, "checked like any step, and refused")
			assert.True(t, checked)
			assert.False(t, ran)
		})
	}
}

// Tests here run without a database: read the tenant flag as off unless a test
// sets it.
func init() {
	tenantReadOnlyLookup = func(string) (bool, error) { return false, nil }
}

// A read-only tenant's automation refuses any step that changes something
// (an MCP call, kubectl, a script); reads, messages, AI steps and child
// automations still run, and other tenants are unchanged.
func TestReadOnlyTenantRefusal(t *testing.T) {
	orig := tenantReadOnlyLookup
	t.Cleanup(func() { tenantReadOnlyLookup = orig })
	tenantReadOnlyLookup = func(tenantID string) (bool, error) { return tenantID == "t-read-only", nil }

	for _, step := range []string{"llm.mcp_call", "llm.a2a_call"} {
		err := readOnlyTenantRefusal(step, "t-read-only")
		require.Error(t, err, step)
		assert.Contains(t, err.Error(), "read-only", step)
		assert.NoError(t, readOnlyTenantRefusal(step, "t-normal"), step)
	}
	for _, step := range []string{"core.print", "llm.summary", "notifications.dm", "llm.nubi", "llm.investigate", "core.call-workflow"} {
		assert.NoError(t, readOnlyTenantRefusal(step, "t-read-only"), step)
	}

	tenantReadOnlyLookup = func(string) (bool, error) { return false, assert.AnError }
	assert.Error(t, readOnlyTenantRefusal("llm.mcp_call", "t-any"), "an unreadable flag refuses the change")
	assert.NoError(t, readOnlyTenantRefusal("core.print", "t-any"), "reads never look the flag up")
}

// markStore serves one approval-skip mark; nothing else of the store is used.
type markStore struct {
	model.WorkflowStore
	mark    *model.ApprovalSkip
	err     error
	delErr  error
	deleted bool
}

func (m *markStore) FindApprovalSkip(_ context.Context, tenantID, accountID, workflowID, taskID string) (*model.ApprovalSkip, error) {
	if tenantID != "t" || accountID != "acct-a" || workflowID != "wf-1" || taskID != "approve" {
		return nil, nil
	}
	return m.mark, m.err
}

func (m *markStore) DeleteApprovalSkip(_ context.Context, tenantID, accountID, workflowID, taskID string) (bool, error) {
	if m.delErr != nil {
		return false, m.delErr
	}
	m.deleted = tenantID == "t" && accountID == "acct-a" && workflowID == "wf-1" && taskID == "approve" && m.mark != nil
	return m.deleted, nil
}

func (m *markStore) GetUserNames(context.Context, []string) (map[string]string, error) {
	return map[string]string{"admin-1": "Alice"}, nil
}

// lastRun lists one closed run of wf-1 for lastClosedRun, or fails with err.
// The query must name the workflow and leave running runs out.
func lastRun(t *testing.T, status enums.WorkflowExecutionStatus, failedSteps int64, err error) *mocks.Client {
	t.Helper()
	c := mocks.NewClient(t)
	call := c.On("ListWorkflow", mock.Anything, mock.MatchedBy(func(req *workflowservice.ListWorkflowExecutionsRequest) bool {
		return req.PageSize == 1 && strings.Contains(req.Query, model.SearchAttrWorkflowID+"='wf-1'") &&
			strings.Contains(req.Query, model.SearchAttrAccountID+"='acct-a'") && strings.Contains(req.Query, "ExecutionStatus!='Running'")
	})).Maybe()
	if err != nil {
		call.Return(nil, err)
		return c
	}
	info := &workflowpb.WorkflowExecutionInfo{Execution: &commonpb.WorkflowExecution{WorkflowId: "temporal-1", RunId: "last-run"}, Status: status}
	if failedSteps > 0 {
		p, perr := converter.GetDefaultDataConverter().ToPayload(failedSteps)
		require.NoError(t, perr)
		info.Memo = &commonpb.Memo{Fields: map[string]*commonpb.Payload{model.MemoFailedStepCount: p}}
	}
	call.Return(&workflowservice.ListWorkflowExecutionsResponse{Executions: []*workflowpb.WorkflowExecutionInfo{info}}, nil)
	return c
}

// runMarkedApproval runs the approval "approve" through TaskWrapper, as a
// principal allowed to run it, with store serving the marks and temporal
// listing the workflow's last closed run.
func runMarkedApproval(t *testing.T, store *markStore, temporal client.Client, params map[string]any) (ran bool, out map[string]any, err error) {
	t.Helper()
	sc := principalContext(t, []string{"tenant_admin"}, nil, nil)
	authz := stubAuthorizer(sc, true)
	tw := &TaskWrapper{Task: approvalDouble{ran: &ran}, Authorizer: &authz, Store: store, TemporalClient: temporal}

	var suite testsuite.WorkflowTestSuite
	env := suite.NewTestWorkflowEnvironment()
	env.RegisterActivityWithOptions(tw.Execute, activity.RegisterOptions{Name: "core.approval"})
	env.RegisterWorkflowWithOptions(func(ctx workflow.Context) (map[string]any, error) {
		ctx = workflow.WithActivityOptions(ctx, workflow.ActivityOptions{ActivityID: "approve", StartToCloseTimeout: time.Minute})
		var result map[string]any
		err := workflow.ExecuteActivity(ctx, "core.approval", params).Get(ctx, &result)
		return result, err
	}, workflow.RegisterOptions{Name: "mark-test"})
	env.ExecuteWorkflow("mark-test")
	if err = env.GetWorkflowError(); err == nil {
		require.NoError(t, env.GetWorkflowResult(&out))
	}
	return ran, out, err
}

func TestTaskWrapperAnswersAMarkedApproval(t *testing.T) {
	allowedAt := time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC)
	mark := func() *model.ApprovalSkip {
		return &model.ApprovalSkip{TaskID: "approve", GatedTaskID: "scale", Answer: "approve", StepHash: "v1:abc",
			Undo: "Scale back to 3.", CleanRuns: 3, AllowedBy: "admin-1", AllowedAt: allowedAt}
	}
	target := map[string]any{"hash": "v1:abc", "gated_task_id": "scale", "answer": "approve"}
	completed := func(t *testing.T) *mocks.Client {
		return lastRun(t, enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, 0, nil)
	}
	flag := func(t *testing.T, on bool, err error) {
		prev := approvalSkipEnabled
		approvalSkipEnabled = func(string, string) (bool, error) { return on, err }
		t.Cleanup(func() { approvalSkipEnabled = prev })
	}
	var audited, demoted []string
	var auditErr error
	prevRecord, prevDemoted := recordApprovalSkipped, recordApprovalSkipDemoted
	recordApprovalSkipped = func(_ context.Context, _, _, workflowID, _, taskID string, skip *model.ApprovalSkip) error {
		if auditErr != nil {
			return auditErr
		}
		audited = append(audited, workflowID+"/"+taskID+"/"+skip.AllowedBy)
		return nil
	}
	recordApprovalSkipDemoted = func(_ context.Context, _, _, workflowID, taskID, failedRunID string) error {
		demoted = append(demoted, workflowID+"/"+taskID+"/"+failedRunID)
		return nil
	}
	t.Cleanup(func() { recordApprovalSkipped, recordApprovalSkipDemoted = prevRecord, prevDemoted })

	t.Run("a matching mark after a completed run answers, and nobody is named as approver", func(t *testing.T) {
		flag(t, true, nil)
		audited, demoted = nil, nil
		store := &markStore{mark: mark()}
		ran, out, err := runMarkedApproval(t, store, completed(t), stepParams(map[string]any{ParamApprovalSkip: target}))
		require.NoError(t, err)
		assert.False(t, ran, "the approval never asked")
		assert.Equal(t, "approve", out["status"])
		assert.Equal(t, "", out["approver"])
		assert.Equal(t, true, out["ran_without_approval"])
		assert.Equal(t, "admin-1", out["allowed_by"])
		assert.Equal(t, "Alice", out["allowed_by_name"])
		assert.Equal(t, "2026-11-19T09:00:00Z", out["allowed_at"])
		assert.Equal(t, "Ran without approval, allowed by Alice on 19 Nov 2026", out["comments"])
		assert.Equal(t, []string{"wf-1/approve/admin-1"}, audited)
		assert.False(t, store.deleted)
		assert.Empty(t, demoted)
	})

	t.Run("a mark with no closed run on record answers", func(t *testing.T) {
		flag(t, true, nil)
		audited = nil
		c := mocks.NewClient(t)
		c.On("ListWorkflow", mock.Anything, mock.Anything).Return(&workflowservice.ListWorkflowExecutionsResponse{}, nil)
		ran, _, err := runMarkedApproval(t, &markStore{mark: mark()}, c, stepParams(map[string]any{ParamApprovalSkip: target}))
		require.NoError(t, err)
		assert.False(t, ran, "the approval never asked")
		assert.Len(t, audited, 1)
	})

	// Whether or not the run-end demotion ran, a failed last run means the
	// step asks and the mark goes, with the run-end demotion's audit row.
	for name, last := range map[string]struct {
		status enums.WorkflowExecutionStatus
		failed int64
	}{
		"failed":                       {status: enums.WORKFLOW_EXECUTION_STATUS_FAILED},
		"timed out":                    {status: enums.WORKFLOW_EXECUTION_STATUS_TIMED_OUT},
		"terminated":                   {status: enums.WORKFLOW_EXECUTION_STATUS_TERMINATED},
		"completed with a failed step": {status: enums.WORKFLOW_EXECUTION_STATUS_COMPLETED, failed: 1},
	} {
		t.Run("a mark after a "+name+" run asks and deletes the mark", func(t *testing.T) {
			flag(t, true, nil)
			audited, demoted = nil, nil
			store := &markStore{mark: mark()}
			ran, out, err := runMarkedApproval(t, store, lastRun(t, last.status, last.failed, nil), stepParams(map[string]any{ParamApprovalSkip: target}))
			require.NoError(t, err)
			assert.True(t, ran, "the approval asked")
			assert.NotEqual(t, true, out["ran_without_approval"])
			assert.True(t, store.deleted, "the mark is deleted")
			assert.Equal(t, []string{"wf-1/approve/last-run"}, demoted)
			assert.Empty(t, audited, "no skip is recorded")
		})
	}

	t.Run("a mark after a failed run asks even when the mark cannot be deleted", func(t *testing.T) {
		flag(t, true, nil)
		audited, demoted = nil, nil
		store := &markStore{mark: mark(), delErr: errors.New("db down")}
		ran, _, err := runMarkedApproval(t, store, lastRun(t, enums.WORKFLOW_EXECUTION_STATUS_FAILED, 0, nil), stepParams(map[string]any{ParamApprovalSkip: target}))
		require.NoError(t, err)
		assert.True(t, ran, "the approval asked")
		assert.Empty(t, demoted)
		assert.Empty(t, audited)
	})

	t.Run("a mark after a canceled run asks and keeps the mark", func(t *testing.T) {
		flag(t, true, nil)
		audited, demoted = nil, nil
		store := &markStore{mark: mark()}
		ran, _, err := runMarkedApproval(t, store, lastRun(t, enums.WORKFLOW_EXECUTION_STATUS_CANCELED, 0, nil), stepParams(map[string]any{ParamApprovalSkip: target}))
		require.NoError(t, err)
		assert.True(t, ran, "the approval asked")
		assert.False(t, store.deleted, "a cancel is not known to be a failure")
		assert.Empty(t, audited)
	})

	t.Run("a last run that cannot be read asks", func(t *testing.T) {
		flag(t, true, nil)
		audited, demoted = nil, nil
		store := &markStore{mark: mark()}
		ran, _, err := runMarkedApproval(t, store, lastRun(t, 0, 0, errors.New("visibility down")), stepParams(map[string]any{ParamApprovalSkip: target}))
		require.NoError(t, err)
		assert.True(t, ran, "the approval asked")
		assert.False(t, store.deleted)
		assert.Empty(t, audited)
	})

	t.Run("no Temporal client asks", func(t *testing.T) {
		flag(t, true, nil)
		audited = nil
		ran, _, err := runMarkedApproval(t, &markStore{mark: mark()}, nil, stepParams(map[string]any{ParamApprovalSkip: target}))
		require.NoError(t, err)
		assert.True(t, ran, "the approval asked")
		assert.Empty(t, audited)
	})

	// The audit row comes first: without it the step does not answer.
	t.Run("an audit row that cannot be written asks", func(t *testing.T) {
		flag(t, true, nil)
		audited, auditErr = nil, errors.New("audit db down")
		t.Cleanup(func() { auditErr = nil })
		ran, out, err := runMarkedApproval(t, &markStore{mark: mark()}, completed(t), stepParams(map[string]any{ParamApprovalSkip: target}))
		require.NoError(t, err)
		assert.True(t, ran, "the approval asked")
		assert.NotEqual(t, true, out["ran_without_approval"])
		assert.Empty(t, audited)
	})

	for name, tc := range map[string]struct {
		params  map[string]any
		mark    *model.ApprovalSkip
		storeEr error
		flagOn  bool
		flagErr error
	}{
		"no mark":                 {params: stepParams(map[string]any{ParamApprovalSkip: target}), flagOn: true},
		"the mark cannot be read": {params: stepParams(map[string]any{ParamApprovalSkip: target}), mark: mark(), storeEr: errors.New("db down"), flagOn: true},
		"the feature is off":      {params: stepParams(map[string]any{ParamApprovalSkip: target}), mark: mark()},
		"the flag lookup fails":   {params: stepParams(map[string]any{ParamApprovalSkip: target}), mark: mark(), flagOn: true, flagErr: errors.New("db down")},
		"another hash":            {params: stepParams(map[string]any{ParamApprovalSkip: map[string]any{"hash": "v1:other", "gated_task_id": "scale", "answer": "approve"}}), mark: mark(), flagOn: true},
		"another gated step":      {params: stepParams(map[string]any{ParamApprovalSkip: map[string]any{"hash": "v1:abc", "gated_task_id": "restart", "answer": "approve"}}), mark: mark(), flagOn: true},
		"another answer":          {params: stepParams(map[string]any{ParamApprovalSkip: map[string]any{"hash": "v1:abc", "gated_task_id": "scale", "answer": "reject"}}), mark: mark(), flagOn: true},
		"a dry run":               {params: stepParams(map[string]any{ParamApprovalSkip: target, ParamDryRun: true}), mark: mark(), flagOn: true},
		"the run did not say so":  {params: stepParams(nil), mark: mark(), flagOn: true},
	} {
		t.Run(name+" asks", func(t *testing.T) {
			flag(t, tc.flagOn, tc.flagErr)
			audited = nil
			ran, _, err := runMarkedApproval(t, &markStore{mark: tc.mark, err: tc.storeEr}, completed(t), tc.params)
			require.NoError(t, err)
			assert.True(t, ran, "the approval asked")
			assert.Empty(t, audited)
		})
	}
}

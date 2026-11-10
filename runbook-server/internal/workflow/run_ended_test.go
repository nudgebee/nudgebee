package workflow

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	"go.temporal.io/api/serviceerror"
	workflowpb "go.temporal.io/api/workflow/v1"
	"go.temporal.io/api/workflowservice/v1"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/mocks"

	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks"
	"nudgebee/runbook/services/security"
)

// A terminated run never runs its own status activity, so the run-finished
// function is told by whoever terminated it, or by whoever finds it closed:
// otherwise an agent's approval for the run waits on a run that is gone.

// tellsOfEndedRuns swaps the run-finished function for one recording what it
// is told.
func tellsOfEndedRuns(t *testing.T) *[]endedRun {
	t.Helper()
	got := &[]endedRun{}
	prev := runFinished
	runFinished = func(_ context.Context, _ model.Workflow, executionID string, status model.WorkflowExecutionStatus, message string) error {
		*got = append(*got, endedRun{executionID, status, message})
		return nil
	}
	t.Cleanup(func() { runFinished = prev })
	return got
}

func TestCancelWorkflowExecutionTellsOfTheRunItTerminated(t *testing.T) {
	got := tellsOfEndedRuns(t)
	service, temporalClient, store := newCancelTestService(enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED)
	temporalClient.On("DescribeWorkflowExecution", mock.Anything, mock.Anything, mock.Anything).
		Return(describeWith(enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING), nil)
	store.On("Find", mock.Anything, "test-tenant", "test-account", "wf-1").Return(boundAutomation(), nil)

	sc := security.NewRequestContextForTenantAccountAdmin("test-tenant", "test-user", []string{"test-account"})
	require.NoError(t, service.CancelWorkflowExecution(sc, "test-account", "wf-1", "run-1"))

	assert.Equal(t, []endedRun{{"run-1", model.WorkflowExecutionStatusTerminated, "Canceled by user"}}, *got)
}

// A run that stopped on its own told the function from its own activity.
func TestCancelWorkflowExecutionLeavesARunThatStoppedItselfToItsOwnActivity(t *testing.T) {
	got := tellsOfEndedRuns(t)
	service, temporalClient, _ := newCancelTestService(enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED)
	temporalClient.On("DescribeWorkflowExecution", mock.Anything, mock.Anything, mock.Anything).
		Return(describeWith(enumspb.WORKFLOW_EXECUTION_STATUS_CANCELED), nil)

	sc := security.NewRequestContextForTenantAccountAdmin("test-tenant", "test-user", []string{"test-account"})
	require.NoError(t, service.CancelWorkflowExecution(sc, "test-account", "wf-1", "run-1"))

	assert.Empty(t, *got)
}

func TestDeleteWorkflowTellsOfTheRunsItTerminated(t *testing.T) {
	cases := map[string]struct {
		wf   *model.Workflow
		told []endedRun
	}{
		"a bound automation":   {boundAutomation(), []endedRun{{"run-1", model.WorkflowExecutionStatusTerminated, "Workflow deleted by user"}}},
		"an ordinary workflow": {&model.Workflow{ID: "wf-bound"}, nil},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			got := tellsOfEndedRuns(t)
			service, temporalClient, store := newCancelTestService(enumspb.WORKFLOW_EXECUTION_STATUS_RUNNING)
			store.On("Find", mock.Anything, "test-tenant", "test-account", "wf-bound").Return(tc.wf, nil)
			store.On("Delete", mock.Anything, "test-tenant", "test-account", "wf-bound").Return(nil)
			temporalClient.On("Describe", "workflow-schedule-wf-bound").Return(nil, serviceerror.NewNotFound("not found"))
			temporalClient.On("List", mock.Anything, mock.Anything).Return(&MockScheduleListIterator{Schedules: []*client.ScheduleListEntry{}}, nil)

			sc := security.NewRequestContextForTenantAccountAdmin("test-tenant", "test-user", []string{"test-account"})
			require.NoError(t, service.DeleteWorkflow(sc, "test-account", "wf-bound"))

			assert.Equal(t, []string{"run-1"}, temporalClient.terminated)
			if tc.told == nil {
				assert.Empty(t, *got)
				return
			}
			assert.Equal(t, tc.told, *got)
		})
	}
}

// A run terminated outside the app (Temporal's own UI) is found closed when a
// person answers its approval: the answer is still refused, and the run's end
// is told so the approval stops waiting.
func TestUIApprovalOfAClosedRunTellsOfItsEnd(t *testing.T) {
	got := tellsOfEndedRuns(t)
	temporal := mocks.NewClient(t)
	temporal.On("ListWorkflow", mock.Anything, mock.Anything).Return(&workflowservice.ListWorkflowExecutionsResponse{
		Executions: []*workflowpb.WorkflowExecutionInfo{{Execution: &commonpb.WorkflowExecution{WorkflowId: "temporal-1", RunId: "exec-1"}}},
	}, nil)
	temporal.On("DescribeWorkflowExecution", mock.Anything, "temporal-1", "exec-1").Return(&workflowservice.DescribeWorkflowExecutionResponse{
		WorkflowExecutionInfo: &workflowpb.WorkflowExecutionInfo{Status: enumspb.WORKFLOW_EXECUTION_STATUS_TERMINATED},
	}, nil)
	store := &MockWorkflowStore{}
	store.On("Find", mock.Anything, "t1", "acct", "wf-1").Return(boundAutomation(), nil)
	gate := &fakeRunGate{}
	s := &Service{store: store, taskRegistry: tasks.NewInitializedTaskRegistry(), temporalClient: temporal, dataConverter: converter.GetDefaultDataConverter()}
	s.SetRunGate(gate)

	err := s.CompleteApprovalTaskFromUI(person(), "acct", "wf-1", "exec-1", model.ApprovalGateTaskID, "approve", "")

	require.ErrorContains(t, err, "execution is no longer running (TERMINATED)")
	assert.Empty(t, gate.decided, "nothing is decided on a closed run")
	assert.Equal(t, []endedRun{{"exec-1", model.WorkflowExecutionStatusTerminated, ""}}, *got)
}

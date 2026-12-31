package workflow

import (
	"context"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/suite"
	commonpb "go.temporal.io/api/common/v1"
	enumspb "go.temporal.io/api/enums/v1"
	failurepb "go.temporal.io/api/failure/v1"
	historypb "go.temporal.io/api/history/v1"
	taskqueuepb "go.temporal.io/api/taskqueue/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"
	"go.temporal.io/sdk/testsuite"
	"go.temporal.io/sdk/worker"
	"go.temporal.io/sdk/workflow"
	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks"
	// "nudgebee/runbook/internal/tasks/core" // Not directly imported here, but types used.
	// "nudgebee/runbook/internal/tasks/types" // Not directly imported here, but types used.
)

type ExecutorTestSuite struct {
	suite.Suite
	testsuite.WorkflowTestSuite
	env *testsuite.TestWorkflowEnvironment
}

func (s *ExecutorTestSuite) SetupTest() {
	s.env = s.NewTestWorkflowEnvironment()
}

func (s *ExecutorTestSuite) AfterTest(suiteName, testName string) {
	s.env.AssertExpectations(s.T())
}

func TestExecutorTestSuite(t *testing.T) {
	suite.Run(t, new(ExecutorTestSuite))
}

// switchFanInWorkflow builds a workflow with the shape that previously stalled:
// a `core.switch` fans out to three leaf tasks, all of which are listed in the
// downstream `converge` task's DependsOn. Caller picks the case value to force
// a specific branch.
func switchFanInWorkflow(caseValue string) *model.Workflow {
	return &model.Workflow{
		ID:        "test-switch-fanin-wf",
		TenantID:  "test-tenant",
		AccountID: "test-account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{
				{
					ID:   "router",
					Type: "core.switch",
					Params: map[string]any{
						"expression":   caseValue,
						"default_next": "leaf_default",
						"cases": []any{
							map[string]any{"value": "a", "next": "leaf_a"},
							map[string]any{"value": "b", "next": "leaf_b"},
							map[string]any{"value": "c", "next": "leaf_c"},
						},
					},
				},
				{ID: "leaf_a", Type: "core.print", Params: map[string]any{"message": "ran-leaf_a"}},
				{ID: "leaf_b", Type: "core.print", Params: map[string]any{"message": "ran-leaf_b"}},
				{ID: "leaf_c", Type: "core.print", Params: map[string]any{"message": "ran-leaf_c"}},
				{ID: "leaf_default", Type: "core.print", Params: map[string]any{"message": "ran-default"}},
				{
					ID:        "converge",
					Type:      "data.transform",
					DependsOn: []string{"leaf_a", "leaf_b", "leaf_c", "leaf_default"},
					Params: map[string]any{
						"expression": "joined:" +
							"{{ Tasks['leaf_a'].status }}/{{ Tasks['leaf_a'].output.data | default('-') }}|" +
							"{{ Tasks['leaf_b'].status }}/{{ Tasks['leaf_b'].output.data | default('-') }}|" +
							"{{ Tasks['leaf_c'].status }}/{{ Tasks['leaf_c'].output.data | default('-') }}|" +
							"{{ Tasks['leaf_default'].status }}/{{ Tasks['leaf_default'].output.data | default('-') }}",
					},
				},
			},
			Output: map[string]any{
				"converge": "{{ Tasks['converge'].output.data }}",
			},
		},
	}
}

func (s *ExecutorTestSuite) registerFanInActivities() {
	s.env.RegisterActivityWithOptions(func(ctx context.Context, params map[string]any) (any, error) {
		msg, _ := params["message"].(string)
		return map[string]string{"data": msg}, nil
	}, activity.RegisterOptions{Name: "core.print"})

	s.env.RegisterActivityWithOptions(func(ctx context.Context, params map[string]any) (any, error) {
		expr, _ := params["expression"].(string)
		return map[string]any{"data": expr}, nil
	}, activity.RegisterOptions{Name: "data.transform"})

	// core.switch is dispatched as an activity; mirror SwitchTask.Execute's
	// shape (selected_case + routed_to) so the executor can build the inline
	// branch definition from the result.
	s.env.RegisterActivityWithOptions(func(ctx context.Context, params map[string]any) (any, error) {
		expr, _ := params["expression"].(string)
		out := map[string]any{"routed_to": []string{}}
		if cases, ok := params["cases"].([]any); ok {
			for _, c := range cases {
				cm, _ := c.(map[string]any)
				if cm == nil {
					continue
				}
				val := fmt.Sprintf("%v", cm["value"])
				if val != expr {
					continue
				}
				out["selected_case"] = val
				if next, _ := cm["next"].(string); next != "" {
					out["routed_to"] = []string{next}
				}
				return out, nil
			}
		}
		if defaultNext, _ := params["default_next"].(string); defaultNext != "" {
			out["selected_case"] = "default"
			out["routed_to"] = []string{defaultNext}
		}
		return out, nil
	}, activity.RegisterOptions{Name: "core.switch"})

	s.env.RegisterActivityWithOptions(func(ctx context.Context, wf *model.Workflow, status model.WorkflowExecutionStatus, message string) error {
		return nil
	}, activity.RegisterOptions{Name: "Internal_UpdateLastExecutionStatusActivity"})

	s.env.RegisterActivityWithOptions(func(ctx context.Context, workflowID string) (map[string]any, error) {
		return map[string]any{}, nil
	}, activity.RegisterOptions{Name: "FetchWorkflowStateActivity"})

	s.env.RegisterActivityWithOptions(func(ctx context.Context, tenantID, accountID string, restrictToAccount bool) (FetchConfigsResponse, error) {
		return FetchConfigsResponse{}, nil
	}, activity.RegisterOptions{Name: "FetchWorkflowConfigsActivity"})
}

func (s *ExecutorTestSuite) newFanInExecutor() *WorkflowExecutor {
	mockStore := new(MockWorkflowStore)
	mockStore.On("GetState", mock.Anything, mock.Anything).Return([]model.WorkflowStateItem{}, nil).Maybe()
	mockStore.On("SetLastExecutionStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	return &WorkflowExecutor{workflowStore: mockStore}
}

func (s *ExecutorTestSuite) runOutputTemplateFailureWorkflow(wf *model.Workflow) ([]string, int) {
	s.registerFanInActivities()
	var ranTasks []string
	stateWrites := 0
	s.env.RegisterActivityWithOptions(func(ctx context.Context, params map[string]any) (any, error) {
		message, _ := params["message"].(string)
		ranTasks = append(ranTasks, message)
		return map[string]string{"data": message}, nil
	}, activity.RegisterOptions{Name: "test.record-task"})
	s.env.RegisterActivityWithOptions(func(ctx context.Context, workflowID string, stateUpdates map[string]model.StateUpdateDTO, executionID, taskID string) error {
		if taskID != "system-final-update" {
			stateWrites++
		}
		return nil
	}, activity.RegisterOptions{Name: UpdateWorkflowStateActivity})

	executor := s.newFanInExecutor()
	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, wf, nil)
	return ranTasks, stateWrites
}

func (s *ExecutorTestSuite) runStatePersistenceFailureWorkflow(wf *model.Workflow) []string {
	s.registerFanInActivities()
	var ranTasks []string
	s.env.RegisterActivityWithOptions(func(ctx context.Context, params map[string]any) (any, error) {
		message, _ := params["message"].(string)
		ranTasks = append(ranTasks, message)
		return map[string]string{"data": message}, nil
	}, activity.RegisterOptions{Name: "test.record-task"})
	s.env.RegisterActivityWithOptions(func(ctx context.Context, workflowID string, stateUpdates map[string]model.StateUpdateDTO, executionID, taskID string) error {
		return fmt.Errorf("state store unavailable")
	}, activity.RegisterOptions{Name: UpdateWorkflowStateActivity})
	s.env.RegisterActivityWithOptions(func(ctx context.Context, typeReferenceID string, workflowFailed bool) error {
		return nil
	}, activity.RegisterOptions{Name: "Internal_UpdateEventResolutionStatusActivity"})

	executor := s.newFanInExecutor()
	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, wf, nil)
	return ranTasks
}

// TestSwitchFanOutFanInConvergence reproduces the original bug: a switch fans
// out to three branches that converge into one downstream task. Before the fix,
// the parent loop never marked branch IDs complete (selected or otherwise), so
// the join's dependency check stalled forever. Asserts the selected branch
// produced output the join can read, and the unselected branches are SKIPPED.
func (s *ExecutorTestSuite) TestSwitchFanOutFanInConvergence() {
	s.registerFanInActivities()
	executor := s.newFanInExecutor()

	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, switchFanInWorkflow("b"), nil)

	s.True(s.env.IsWorkflowCompleted(), "workflow should complete (no stall)")
	s.NoError(s.env.GetWorkflowError())

	var resultStr string
	s.NoError(s.env.GetWorkflowResult(&resultStr))
	// Selected branch (b) carries its output; the other three are SKIPPED with no output.
	s.JSONEq(
		`{"converge":"joined:SKIPPED/-|COMPLETED/ran-leaf_b|SKIPPED/-|SKIPPED/-"}`,
		resultStr,
	)
}

// TestSwitchDefaultBranchFanIn covers the default branch path when no case
// matches. Mirrors the above shape but routes through `default_next`.
func (s *ExecutorTestSuite) TestSwitchDefaultBranchFanIn() {
	s.registerFanInActivities()
	executor := s.newFanInExecutor()

	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, switchFanInWorkflow("nope"), nil)

	s.True(s.env.IsWorkflowCompleted())
	s.NoError(s.env.GetWorkflowError())

	var resultStr string
	s.NoError(s.env.GetWorkflowResult(&resultStr))
	s.JSONEq(
		`{"converge":"joined:SKIPPED/-|SKIPPED/-|SKIPPED/-|COMPLETED/ran-default"}`,
		resultStr,
	)
}

// TestSwitchBranchThatDependsOnItsSwitchRuns reproduces #41250: JSON authors list
// the switch under each branch's depends_on. The chosen branch must still run.
func (s *ExecutorTestSuite) TestSwitchBranchThatDependsOnItsSwitchRuns() {
	s.registerFanInActivities()
	executor := s.newFanInExecutor()
	wf := switchFanInWorkflow("b")
	for i, t := range wf.Definition.Tasks {
		if t.ID != "router" && t.ID != "converge" {
			wf.Definition.Tasks[i].DependsOn = []string{"router"}
		}
	}

	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, wf, nil)

	s.True(s.env.IsWorkflowCompleted())
	s.NoError(s.env.GetWorkflowError())
	var resultStr string
	s.NoError(s.env.GetWorkflowResult(&resultStr))
	s.JSONEq(`{"converge":"joined:SKIPPED/-|COMPLETED/ran-leaf_b|SKIPPED/-|SKIPPED/-"}`, resultStr)
}

// TestSwitchFanInAllSkippedSkipsDownstream locks in the all-skipped propagation
// rule. If every dependency is SKIPPED — e.g. because the converge task's
// `If` is empty and every parent was a non-selected switch branch (no case
// matched and no default) — the converge task should also be SKIPPED. Here we
// test the simpler form: every parent is a disabled task.
func (s *ExecutorTestSuite) TestSwitchFanInAllSkippedSkipsDownstream() {
	s.registerFanInActivities()
	executor := s.newFanInExecutor()

	wf := &model.Workflow{
		ID:        "test-all-skipped-wf",
		TenantID:  "test-tenant",
		AccountID: "test-account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{
				{ID: "p1", Type: "core.print", Disabled: true, Params: map[string]any{"message": "x"}},
				{ID: "p2", Type: "core.print", Disabled: true, Params: map[string]any{"message": "y"}},
				{
					ID:        "joined",
					Type:      "data.transform",
					DependsOn: []string{"p1", "p2"},
					Params:    map[string]any{"expression": "should-not-run"},
				},
			},
			Output: map[string]any{
				"joined_status": "{{ Tasks['joined'].status }}",
			},
		},
	}

	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, wf, nil)

	s.True(s.env.IsWorkflowCompleted())
	s.NoError(s.env.GetWorkflowError())

	var resultStr string
	s.NoError(s.env.GetWorkflowResult(&resultStr))
	s.JSONEq(`{"joined_status":"SKIPPED"}`, resultStr)
}

// TestSwitchUnselectedBranchSkipsDependent covers the regression report from
// the SwitchFanInFanOut workflow: a downstream task whose ONLY dependency is
// an unselected switch branch must be SKIPPED. Before the fix, the dep-check
// unconditionally exempted switch branches from skip-propagation, so the
// downstream task ran with empty input from the SKIPPED branch.
//
// Shape mirrors the user's workflow: switch routes to leaf_selected (case "one"),
// leaf_unselected is the case "two" target, and tail depends only on
// leaf_unselected.
func (s *ExecutorTestSuite) TestSwitchUnselectedBranchSkipsDependent() {
	s.registerFanInActivities()
	executor := s.newFanInExecutor()

	wf := &model.Workflow{
		ID:        "test-unselected-dep-wf",
		TenantID:  "test-tenant",
		AccountID: "test-account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{
				{
					ID:   "router",
					Type: "core.switch",
					Params: map[string]any{
						"expression":   "one",
						"default_next": "",
						"cases": []any{
							map[string]any{"value": "one", "next": "leaf_selected"},
							map[string]any{"value": "two", "next": "leaf_unselected"},
						},
					},
				},
				{ID: "leaf_selected", Type: "core.print", Params: map[string]any{"message": "ran-selected"}},
				{ID: "leaf_unselected", Type: "core.print", Params: map[string]any{"message": "ran-unselected"}},
				{
					ID:        "tail",
					Type:      "core.print",
					DependsOn: []string{"leaf_unselected"},
					Params:    map[string]any{"message": "tail-should-not-run"},
				},
			},
			Output: map[string]any{
				"selected_status":   "{{ Tasks['leaf_selected'].status }}",
				"unselected_status": "{{ Tasks['leaf_unselected'].status }}",
				"tail_status":       "{{ Tasks['tail'].status }}",
			},
		},
	}

	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, wf, nil)

	s.True(s.env.IsWorkflowCompleted(), "workflow should complete")
	s.NoError(s.env.GetWorkflowError())

	var resultStr string
	s.NoError(s.env.GetWorkflowResult(&resultStr))
	s.JSONEq(
		`{"selected_status":"COMPLETED","unselected_status":"SKIPPED","tail_status":"SKIPPED"}`,
		resultStr,
	)
}

// registerSystemActivities registers no-op stubs for the internal Temporal
// activities every workflow runs (status updates, state fetches, config
// fetches). Used by the shape-based switch dispatch tests.
func (s *ExecutorTestSuite) registerSystemActivities() {
	s.env.RegisterActivityWithOptions(func(ctx context.Context, wf *model.Workflow, status model.WorkflowExecutionStatus, message string) error {
		return nil
	}, activity.RegisterOptions{Name: "Internal_UpdateLastExecutionStatusActivity"})
	s.env.RegisterActivityWithOptions(func(ctx context.Context, workflowID string) (map[string]any, error) {
		return map[string]any{}, nil
	}, activity.RegisterOptions{Name: "FetchWorkflowStateActivity"})
	s.env.RegisterActivityWithOptions(func(ctx context.Context, tenantID, accountID string, restrictToAccount bool) (FetchConfigsResponse, error) {
		return FetchConfigsResponse{}, nil
	}, activity.RegisterOptions{Name: "FetchWorkflowConfigsActivity"})
	s.env.RegisterActivityWithOptions(func(ctx context.Context, workflowID string, stateUpdates map[string]model.StateUpdateDTO, executionID string, taskID string) error {
		return nil
	}, activity.RegisterOptions{Name: "UpdateWorkflowStateActivity"})
}

// runSwitchWorkflow registers a real-shape core.switch activity (returning the
// plain map[string]any the executor reads via buildRoutingDef) plus a core.print
// branch activity, runs the workflow, and reports which branches fired their
// print. The map shape (selected_case / routed_to) is the contract — keep
// stable.
func (s *ExecutorTestSuite) runSwitchWorkflow(wf *model.Workflow) ([]string, error) {
	var firedBranches []string

	s.env.RegisterActivityWithOptions(func(ctx context.Context, params map[string]any) (any, error) {
		if msg, ok := params["message"].(string); ok {
			firedBranches = append(firedBranches, msg)
		}
		return "printed", nil
	}, activity.RegisterOptions{Name: "core.print"})

	s.env.RegisterActivityWithOptions(func(ctx context.Context, params map[string]any) (any, error) {
		expr, _ := params["expression"].(string)
		out := map[string]any{"routed_to": []string{}}
		if cases, ok := params["cases"].([]any); ok {
			for _, c := range cases {
				cm, _ := c.(map[string]any)
				if cm == nil {
					continue
				}
				val, _ := cm["value"].(string)
				if val != expr {
					continue
				}
				out["selected_case"] = val
				if next, _ := cm["next"].(string); next != "" {
					out["routed_to"] = []string{next}
				}
				return out, nil
			}
		}
		if defaultNext, _ := params["default_next"].(string); defaultNext != "" {
			out["selected_case"] = "default"
			out["routed_to"] = []string{defaultNext}
		}
		return out, nil
	}, activity.RegisterOptions{Name: "core.switch"})

	s.registerSystemActivities()

	executor := s.newFanInExecutor()
	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, wf, nil)

	if !s.env.IsWorkflowCompleted() {
		return firedBranches, nil
	}
	return firedBranches, s.env.GetWorkflowError()
}

func switchTestWorkflow(switchValue, defaultNext string) *model.Workflow {
	return &model.Workflow{
		ID:        "switch-wf",
		TenantID:  "tenant",
		AccountID: "account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{
				{
					ID:   "my-switch",
					Type: "core.switch",
					Params: map[string]any{
						"expression": switchValue,
						"cases": []any{
							map[string]any{"value": "A", "next": "task-a"},
							map[string]any{"value": "B", "next": "task-b"},
						},
						"default_next": defaultNext,
					},
				},
				{ID: "task-a", Type: "core.print", Params: map[string]any{"message": "branch-A"}},
				{ID: "task-b", Type: "core.print", Params: map[string]any{"message": "branch-B"}},
				{ID: "task-c", Type: "core.print", Params: map[string]any{"message": "branch-default"}},
			},
		},
	}
}

// Switch dispatched as an activity routes to the matched case's branch;
// task-b/task-c must NOT run (they're filtered by the case-routing shape).
func (s *ExecutorTestSuite) TestSwitchActivityDispatch_MatchedCase() {
	fired, err := s.runSwitchWorkflow(switchTestWorkflow("A", "task-c"))
	s.NoError(err)
	s.True(s.env.IsWorkflowCompleted())
	s.Equal([]string{"branch-A"}, fired, "only the matched branch should fire")
}

// When no case matches, the switch routes to default_next.
func (s *ExecutorTestSuite) TestSwitchActivityDispatch_DefaultBranch() {
	fired, err := s.runSwitchWorkflow(switchTestWorkflow("Z", "task-c"))
	s.NoError(err)
	s.True(s.env.IsWorkflowCompleted())
	s.Equal([]string{"branch-default"}, fired, "the default branch should fire")
}

// No case matches and default_next is empty → no branch runs but the workflow
// still completes successfully because the switch activity returned cleanly.
// The wfDef must only contain branch tasks reachable via the switch's cases or
// default_next; otherwise a stray top-level task with no depends_on would run
// on its own (expected workflow behaviour, not part of routing).
func (s *ExecutorTestSuite) TestSwitchActivityDispatch_NoMatchEmptyDefault() {
	wf := &model.Workflow{
		ID:        "switch-wf",
		TenantID:  "tenant",
		AccountID: "account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{
				{
					ID:   "my-switch",
					Type: "core.switch",
					Params: map[string]any{
						"expression": "Z",
						"cases": []any{
							map[string]any{"value": "A", "next": "task-a"},
							map[string]any{"value": "B", "next": "task-b"},
						},
						"default_next": "",
					},
				},
				{ID: "task-a", Type: "core.print", Params: map[string]any{"message": "branch-A"}},
				{ID: "task-b", Type: "core.print", Params: map[string]any{"message": "branch-B"}},
			},
		},
	}
	fired, err := s.runSwitchWorkflow(wf)
	s.NoError(err)
	s.True(s.env.IsWorkflowCompleted())
	s.Empty(fired, "no branch should fire when nothing matches and default is empty")
}

func (s *ExecutorTestSuite) TestExecuteWorkflow_NilInputs() {
	// Register mock activities
	s.env.RegisterActivityWithOptions(func(ctx context.Context, wf *model.Workflow, status model.WorkflowExecutionStatus, message string) error {
		return nil
	}, activity.RegisterOptions{Name: "Internal_UpdateLastExecutionStatusActivity"})

	s.env.RegisterActivityWithOptions(func(ctx context.Context, workflowID string) (map[string]any, error) {
		return map[string]any{}, nil
	}, activity.RegisterOptions{Name: "FetchWorkflowStateActivity"})

	s.env.RegisterActivityWithOptions(func(ctx context.Context, tenantID, accountID string, restrictToAccount bool) (FetchConfigsResponse, error) {
		return FetchConfigsResponse{}, nil
	}, activity.RegisterOptions{Name: "FetchWorkflowConfigsActivity"})

	s.env.RegisterActivityWithOptions(func(ctx context.Context, workflowID string, stateUpdates map[string]model.StateUpdateDTO, executionID string, taskID string) error {
		return nil
	}, activity.RegisterOptions{Name: "UpdateWorkflowStateActivity"})

	mockStore := new(MockWorkflowStore)
	mockStore.On("GetState", mock.Anything, mock.Anything).Return([]model.WorkflowStateItem{}, nil).Maybe()
	mockStore.On("SetLastExecutionStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()

	executor := &WorkflowExecutor{
		workflowStore: mockStore,
	}

	wf := &model.Workflow{
		ID:        "test-nil-inputs-wf",
		TenantID:  "test-tenant",
		AccountID: "test-account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{}, // Empty tasks
		},
	}

	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)

	// Execute with nil inputs
	// Note: We need to pass nil explicitly as the second argument
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, wf, nil)

	s.True(s.env.IsWorkflowCompleted())
	s.NoError(s.env.GetWorkflowError())
}

// A run started by core.call-workflow carries the CALLEE's workflow id in its
// start search attributes, while the definition handed to the child workflow is a
// synthetic "inline-…" snapshot. ExecuteWorkflowInternal must not overwrite the
// id with that snapshot's, or the run stops matching the callee's executions
// query and disappears from its Executions tab.
func (s *ExecutorTestSuite) TestCalleeWorkflowIDSurvivesSystemUpsert() {
	s.registerFanInActivities()
	executor := s.newFanInExecutor()

	s.NoError(s.env.SetTypedSearchAttributesOnStart(temporal.NewSearchAttributes(
		temporal.NewSearchAttributeKeyKeyword(model.SearchAttrWorkflowID).ValueSet("callee-workflow-id"),
	)))

	var upserted []temporal.SearchAttributes
	s.env.OnUpsertTypedSearchAttributes(mock.Anything).Run(func(args mock.Arguments) {
		if attrs, ok := args.Get(0).(temporal.SearchAttributes); ok {
			upserted = append(upserted, attrs)
		}
	}).Return(nil).Maybe()

	inlineChildSnapshot := switchFanInWorkflow("b")
	inlineChildSnapshot.ID = "inline-call_k8s-1234"

	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, inlineChildSnapshot, nil)

	s.True(s.env.IsWorkflowCompleted())
	s.NoError(s.env.GetWorkflowError())

	for _, attrs := range upserted {
		val, ok := attrs.GetKeyword(temporal.NewSearchAttributeKeyKeyword(model.SearchAttrWorkflowID))
		s.False(ok && val == inlineChildSnapshot.ID, "must not overwrite the callee id with the synthetic snapshot id")
	}
}

func (s *ExecutorTestSuite) TestHookActionsReceiveTrustedWorkflowMetadata() {
	s.registerFanInActivities()
	executor := s.newFanInExecutor()
	captured := make(chan map[string]any, 2)
	s.env.RegisterActivityWithOptions(func(ctx context.Context, params map[string]any) (any, error) {
		captured <- params
		return nil, nil
	}, activity.RegisterOptions{Name: "test.capture-hook"})

	spoofedParams := map[string]any{
		"marker":                   "hook",
		tasks.ParamTenantID:        "attacker-tenant",
		tasks.ParamAccountID:       "attacker-account",
		tasks.ParamDryRun:          false,
		tasks.ParamWorkflowID:      "attacker-workflow",
		tasks.ParamEventID:         "attacker-event",
		tasks.ParamUserID:          "attacker-user",
		tasks.ParamWorkflowName:    "attacker-name",
		tasks.ParamUserDisplayName: "attacker-display-name",
	}
	hook := model.Action{Type: "test.capture-hook", Params: spoofedParams}
	wf := &model.Workflow{
		ID:        "trusted-workflow-id",
		TenantID:  "trusted-tenant-id",
		AccountID: "trusted-account-id",
		UpdatedBy: "trusted-user-id",
		// A hook names who started the run, never its last editor.
		TriggeredByUser: &model.WorkflowUser{DisplayName: "Trusted User"},
		Name:            "Trusted Workflow",
		DryRun:          true,
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{{
				ID:     "task",
				Type:   "core.print",
				Params: map[string]any{"message": "run"},
				Hooks:  &model.Hooks{Success: []model.Action{hook}},
			}},
			Hooks: &model.Hooks{Success: []model.Action{hook}},
		},
	}

	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, wf, map[string]any{
		"event": map[string]any{"id": "trusted-event-id"},
	})

	s.True(s.env.IsWorkflowCompleted())
	s.NoError(s.env.GetWorkflowError())
	s.Equal(2, len(captured), "task and workflow hooks should both run")
	for i := 0; i < 2; i++ {
		params := <-captured
		s.Equal(true, params[tasks.ParamDryRun], "dry-run flag must be set by the workflow, not hook params")
		s.Equal("trusted-tenant-id", params[tasks.ParamTenantID])
		s.Equal("trusted-account-id", params[tasks.ParamAccountID])
		s.Equal("trusted-workflow-id", params[tasks.ParamWorkflowID])
		s.Equal("trusted-event-id", params[tasks.ParamEventID])
		s.Equal("trusted-user-id", params[tasks.ParamUserID])
		s.Equal("Trusted Workflow", params[tasks.ParamWorkflowName])
		s.Equal("Trusted User", params[tasks.ParamUserDisplayName])
	}
}

func templateClockWorkflow(ctx workflow.Context) (map[string]string, error) {
	if err := workflow.Sleep(ctx, 24*time.Hour); err != nil {
		return nil, err
	}

	expected := workflow.Now(ctx).UTC()
	tplCtx := newWorkflowTemplateContext(ctx, nil, nil).Clone()
	date, err := tplCtx.Render("{{ date_iso }}")
	if err != nil {
		return nil, err
	}
	datetime, err := tplCtx.Render("{{ datetime }}")
	if err != nil {
		return nil, err
	}
	timestamp, err := tplCtx.Render("{{ timestamp_iso }}")
	if err != nil {
		return nil, err
	}
	now, err := tplCtx.Render("{{ now() | strftime(\"%Y-%m-%dT%H:%M:%SZ\") }}")
	if err != nil {
		return nil, err
	}

	return map[string]string{
		"expected_date":      expected.Format("2006-01-02"),
		"expected_datetime":  expected.Format("02012006_1504"),
		"expected_timestamp": expected.Format(time.RFC3339),
		"date":               date,
		"datetime":           datetime,
		"timestamp":          timestamp,
		"now":                now,
	}, nil
}

func (s *ExecutorTestSuite) TestWorkflowTemplateClockUsesTemporalTime() {
	s.env.RegisterWorkflow(templateClockWorkflow)
	s.env.ExecuteWorkflow(templateClockWorkflow)

	s.True(s.env.IsWorkflowCompleted())
	s.NoError(s.env.GetWorkflowError())
	var result map[string]string
	s.NoError(s.env.GetWorkflowResult(&result))
	s.Equal(result["expected_date"], result["date"])
	s.Equal(result["expected_datetime"], result["datetime"])
	s.Equal(result["expected_timestamp"], result["timestamp"])
	s.Equal(result["expected_timestamp"], result["now"])
}

// TestSwitchBranchDependsOnEarlierSwitchBranch covers a branch that depends on
// a finished branch of an earlier switch (#41250 review).
func (s *ExecutorTestSuite) TestSwitchBranchDependsOnEarlierSwitchBranch() {
	s.registerFanInActivities()
	executor := s.newFanInExecutor()
	p := func(id string, deps ...string) model.Task {
		return model.Task{ID: id, Type: "core.print", DependsOn: deps, Params: map[string]any{"message": "ran-" + id}}
	}
	wf := &model.Workflow{ID: "test-cross-switch", TenantID: "test-tenant", AccountID: "test-account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{
				{ID: "sw1", Type: "core.switch", Params: map[string]any{"expression": "a", "default_next": "b1",
					"cases": []any{map[string]any{"value": "a", "next": "a1"}}}},
				p("a1"), p("b1"),
				{ID: "sw2", Type: "core.switch", DependsOn: []string{"a1", "b1"}, Params: map[string]any{"expression": "a",
					"default_next": "b2", "cases": []any{map[string]any{"value": "a", "next": "a2"}}}},
				p("a2", "sw2", "a1"), p("b2", "sw2"),
			},
			Output: map[string]any{"a2": "{{ Tasks['a2'].output.data }}"},
		}}

	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, wf, nil)

	s.True(s.env.IsWorkflowCompleted())
	s.NoError(s.env.GetWorkflowError())
	var resultStr string
	s.NoError(s.env.GetWorkflowResult(&resultStr))
	s.JSONEq(`{"a2":"ran-a2"}`, resultStr)
}

// TestNestedSwitchBranchDependsOnItsSwitch covers a branch of a switch that is
// itself a branch of another switch (#41250 review).
func (s *ExecutorTestSuite) TestNestedSwitchBranchDependsOnItsSwitch() {
	s.registerFanInActivities()
	executor := s.newFanInExecutor()
	p := func(id string, deps ...string) model.Task {
		return model.Task{ID: id, Type: "core.print", DependsOn: deps, Params: map[string]any{"message": "ran-" + id}}
	}
	wf := &model.Workflow{ID: "test-nested-switch", TenantID: "test-tenant", AccountID: "test-account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{
				{ID: "sw1", Type: "core.switch", Params: map[string]any{"expression": "a", "default_next": "other",
					"cases": []any{map[string]any{"value": "a", "next": "sw2"}}}},
				{ID: "sw2", Type: "core.switch", Params: map[string]any{"expression": "x", "default_next": "inner_d",
					"cases": []any{map[string]any{"value": "x", "next": "inner_x"}}}},
				p("inner_x", "sw2"), p("inner_d", "sw2"), p("other"),
			},
			Output: map[string]any{"x": "{{ Tasks['inner_x'].output.data }}"},
		}}

	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, wf, nil)

	s.True(s.env.IsWorkflowCompleted())
	s.NoError(s.env.GetWorkflowError())
}

// TestSwitchBranchKeepsUnrelatedSuffixDep: a branch of "db-cleanup" that depends
// on an unfinished, unrelated step "cleanup" must keep that dependency.
func (s *ExecutorTestSuite) TestSwitchBranchKeepsUnrelatedSuffixDep() {
	s.registerFanInActivities()
	executor := s.newFanInExecutor()
	wf := &model.Workflow{ID: "test-suffix-dep", TenantID: "test-tenant", AccountID: "test-account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{
				{ID: "db-cleanup", Type: "core.switch", Params: map[string]any{"expression": "a",
					"cases": []any{map[string]any{"value": "a", "next": "leaf"}}}},
				{ID: "leaf", Type: "core.print", DependsOn: []string{"db-cleanup", "cleanup"}, Params: map[string]any{"message": "leaf"}},
				{ID: "cleanup", Type: "core.print", DependsOn: []string{"db-cleanup"}, Params: map[string]any{"message": "cleanup"}},
			},
		}}

	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, wf, nil)

	s.True(s.env.IsWorkflowCompleted())
	s.Error(s.env.GetWorkflowError())
	s.Contains(s.env.GetWorkflowError().Error(), "cleanup")
}

func (s *ExecutorTestSuite) TestSetStatePersistenceFailureFailsWorkflowBeforeNextTask() {
	wf := &model.Workflow{
		ID:        "set-state-failure-wf",
		TenantID:  "test-tenant",
		AccountID: "test-account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{
				{ID: "save", Type: "test.record-task", Params: map[string]any{"message": "save"}, SetState: map[string]any{"key": "value"}},
				{ID: "later", Type: "test.record-task", DependsOn: []string{"save"}, Params: map[string]any{"message": "later"}},
			},
		},
	}

	ranTasks := s.runStatePersistenceFailureWorkflow(wf)

	s.True(s.env.IsWorkflowCompleted())
	s.ErrorContains(s.env.GetWorkflowError(), "state store unavailable")
	s.Equal([]string{"save"}, ranTasks, "later tasks must not run after SetState persistence fails")
}

func (s *ExecutorTestSuite) assertOutputTemplateFailure(wfID string, firstTask model.Task, message string) {
	wf := &model.Workflow{
		ID:        wfID,
		TenantID:  "test-tenant",
		AccountID: "test-account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{
				firstTask,
				{ID: "later", Type: "test.record-task", DependsOn: []string{"save"}, Params: map[string]any{"message": "later"}},
			},
		},
	}

	ranTasks, stateWrites := s.runOutputTemplateFailureWorkflow(wf)
	s.True(s.env.IsWorkflowCompleted())
	s.ErrorContains(s.env.GetWorkflowError(), message)
	s.Equal([]string{"save"}, ranTasks, "downstream tasks must not run after output rendering fails")
	s.Zero(stateWrites, "invalid SetState templates must not be persisted")
}

func (s *ExecutorTestSuite) TestSetVarsTemplateErrorFailsWorkflow() {
	s.assertOutputTemplateFailure("set-vars-template-failure-wf", model.Task{
		ID: "save", Type: "test.record-task", Params: map[string]any{"message": "save"},
		SetVars: map[string]any{"z_output": "{{ unterminated", "a_output": "{{ unterminated"},
	}, "failed to process task output template a_output")
}

func (s *ExecutorTestSuite) TestSetStateKeyTemplateErrorFailsWorkflow() {
	s.assertOutputTemplateFailure("set-state-key-template-failure-wf", model.Task{
		ID: "save", Type: "test.record-task", Params: map[string]any{"message": "save"},
		SetState: map[string]any{"{{ unterminated": "value"},
	}, "failed to render task state key")
}

func (s *ExecutorTestSuite) TestSetStateValueTemplateErrorFailsWorkflow() {
	s.assertOutputTemplateFailure("set-state-value-template-failure-wf", model.Task{
		ID: "save", Type: "test.record-task", Params: map[string]any{"message": "save"},
		SetState: map[string]any{"key": "{{ unterminated"},
	}, "failed to process task state value")
}

func (s *ExecutorTestSuite) TestSetStatePersistenceFailureHonorsContinuePolicy() {
	wf := &model.Workflow{
		ID:        "set-state-continue-wf",
		TenantID:  "test-tenant",
		AccountID: "test-account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{
				{
					ID: "save", Type: "test.record-task", Params: map[string]any{"message": "save"},
					SetVars:       map[string]any{"partial": "should-not-commit"},
					SetState:      map[string]any{"key": "value"},
					FailurePolicy: &model.FailurePolicy{Action: "continue"},
				},
				{
					ID: "later", Type: "test.record-task", DependsOn: []string{"save"},
					Params: map[string]any{"message": "{{ Tasks['save'].status }}|{{ Vars.partial | default('missing') }}"},
				},
			},
		},
	}

	ranTasks := s.runStatePersistenceFailureWorkflow(wf)
	s.True(s.env.IsWorkflowCompleted())
	s.NoError(s.env.GetWorkflowError(), "continue policy must allow the dependent task to run")
	s.Equal([]string{"save", string(model.TaskStatusFailed) + "|missing"}, ranTasks)
}

func (s *ExecutorTestSuite) TestSetStatePersistenceFailureRunsOnFailureHook() {
	var hookCalls int
	var hookTaskStatus string
	s.env.RegisterActivityWithOptions(func(ctx context.Context, params map[string]any) error {
		hookCalls++
		hookTaskStatus, _ = params["task_status"].(string)
		return nil
	}, activity.RegisterOptions{Name: "test.failure-hook"})

	wf := &model.Workflow{
		ID:        "set-state-on-failure-wf",
		TenantID:  "test-tenant",
		AccountID: "test-account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{{
				ID: "save", Type: "test.record-task", Params: map[string]any{"message": "save"},
				SetState: map[string]any{"key": "value"},
				Hooks: &model.Hooks{Failure: []model.Action{{
					Type:   "test.failure-hook",
					Params: map[string]any{"task_status": "{{ Tasks['save'].status }}"},
				}}},
			}},
		},
	}

	s.runStatePersistenceFailureWorkflow(wf)
	s.True(s.env.IsWorkflowCompleted())
	s.ErrorContains(s.env.GetWorkflowError(), "state store unavailable")
	s.Equal(1, hookCalls)
	s.Equal(string(model.TaskStatusFailed), hookTaskStatus, "failure hooks must see the task's failed status")
}

func (s *ExecutorTestSuite) TestSetStatePersistenceFailureLegacyVersionContinues() {
	s.env.OnGetVersion("fail-task-on-state-errors", workflow.DefaultVersion, 1).
		Return(workflow.DefaultVersion)

	wf := &model.Workflow{
		ID:        "set-state-legacy-version-wf",
		TenantID:  "test-tenant",
		AccountID: "test-account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{
				{ID: "save", Type: "test.record-task", Params: map[string]any{"message": "save"}, SetState: map[string]any{"key": "value"}},
				{ID: "later", Type: "test.record-task", DependsOn: []string{"save"}, Params: map[string]any{"message": "later"}},
			},
		},
	}

	ranTasks := s.runStatePersistenceFailureWorkflow(wf)
	s.True(s.env.IsWorkflowCompleted())
	s.NoError(s.env.GetWorkflowError())
	s.Equal([]string{"save", "later"}, ranTasks, "legacy histories must preserve the old downstream command sequence")
}

const replayTaskQueue = "replay-task-queue"

// legacyReplayHistory builds histories the way Temporal numbers them: a workflow
// task's commands start at WorkflowTaskStarted+2, and an activity's ID is the ID
// of its ActivityTaskScheduled event.
type legacyReplayHistory struct {
	events         []*historypb.HistoryEvent
	wftCompletedID int64
}

func (h *legacyReplayHistory) next() int64 { return int64(len(h.events) + 1) }

func (h *legacyReplayHistory) started(input *commonpb.Payloads) {
	h.events = append(h.events, &historypb.HistoryEvent{
		EventId:   h.next(),
		EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_STARTED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionStartedEventAttributes{
			WorkflowExecutionStartedEventAttributes: &historypb.WorkflowExecutionStartedEventAttributes{
				WorkflowType: &commonpb.WorkflowType{Name: "ExecuteWorkflowInternal"},
				TaskQueue:    &taskqueuepb.TaskQueue{Name: replayTaskQueue},
				Input:        input,
			},
		},
	})
}

func (h *legacyReplayHistory) workflowTask() {
	scheduled := h.next()
	h.events = append(h.events, &historypb.HistoryEvent{
		EventId:   scheduled,
		EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_SCHEDULED,
		Attributes: &historypb.HistoryEvent_WorkflowTaskScheduledEventAttributes{
			WorkflowTaskScheduledEventAttributes: &historypb.WorkflowTaskScheduledEventAttributes{
				TaskQueue: &taskqueuepb.TaskQueue{Name: replayTaskQueue},
			},
		},
	})
	started := h.next()
	h.events = append(h.events, &historypb.HistoryEvent{
		EventId:   started,
		EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_STARTED,
		Attributes: &historypb.HistoryEvent_WorkflowTaskStartedEventAttributes{
			WorkflowTaskStartedEventAttributes: &historypb.WorkflowTaskStartedEventAttributes{ScheduledEventId: scheduled},
		},
	})
	h.wftCompletedID = h.next()
	h.events = append(h.events, &historypb.HistoryEvent{
		EventId:   h.wftCompletedID,
		EventType: enumspb.EVENT_TYPE_WORKFLOW_TASK_COMPLETED,
		Attributes: &historypb.HistoryEvent_WorkflowTaskCompletedEventAttributes{
			WorkflowTaskCompletedEventAttributes: &historypb.WorkflowTaskCompletedEventAttributes{
				ScheduledEventId: scheduled,
				StartedEventId:   started,
			},
		},
	})
}

func (h *legacyReplayHistory) upsertSearchAttributes() {
	h.events = append(h.events, &historypb.HistoryEvent{
		EventId:   h.next(),
		EventType: enumspb.EVENT_TYPE_UPSERT_WORKFLOW_SEARCH_ATTRIBUTES,
		Attributes: &historypb.HistoryEvent_UpsertWorkflowSearchAttributesEventAttributes{
			UpsertWorkflowSearchAttributesEventAttributes: &historypb.UpsertWorkflowSearchAttributesEventAttributes{
				WorkflowTaskCompletedEventId: h.wftCompletedID,
				SearchAttributes:             &commonpb.SearchAttributes{IndexedFields: map[string]*commonpb.Payload{}},
			},
		},
	})
}

func (h *legacyReplayHistory) activity(name string) {
	h.activityEvent(name, "")
}

func (h *legacyReplayHistory) namedActivity(name, activityID string) {
	// Task activities are scheduled with ActivityID = task.ID, unlike the
	// executor's own activities, whose IDs are the scheduling event's position.
	h.activityEventWithID(name, "", activityID)
}

func (h *legacyReplayHistory) failedActivity(name, message string) {
	h.activityEvent(name, message)
}

func (h *legacyReplayHistory) activityEvent(name, failureMessage string) {
	h.activityEventWithID(name, failureMessage, "")
}

func (h *legacyReplayHistory) activityEventWithID(name, failureMessage, activityID string) {
	scheduled := h.next()
	if activityID == "" {
		activityID = strconv.FormatInt(scheduled, 10)
	}
	h.events = append(h.events, &historypb.HistoryEvent{
		EventId:   scheduled,
		EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_SCHEDULED,
		Attributes: &historypb.HistoryEvent_ActivityTaskScheduledEventAttributes{
			ActivityTaskScheduledEventAttributes: &historypb.ActivityTaskScheduledEventAttributes{
				ActivityId:                   activityID,
				ActivityType:                 &commonpb.ActivityType{Name: name},
				TaskQueue:                    &taskqueuepb.TaskQueue{Name: replayTaskQueue},
				WorkflowTaskCompletedEventId: h.wftCompletedID,
			},
		},
	})
	started := h.next()
	attempt := int32(1)
	retryState := enumspb.RETRY_STATE_UNSPECIFIED
	if failureMessage != "" {
		// Temporal records only the terminal attempt after an activity exhausts retries.
		attempt = 3
		retryState = enumspb.RETRY_STATE_MAXIMUM_ATTEMPTS_REACHED
	}
	h.events = append(h.events, &historypb.HistoryEvent{
		EventId:   started,
		EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_STARTED,
		Attributes: &historypb.HistoryEvent_ActivityTaskStartedEventAttributes{
			ActivityTaskStartedEventAttributes: &historypb.ActivityTaskStartedEventAttributes{ScheduledEventId: scheduled, Attempt: attempt},
		},
	})
	closed := h.next()
	if failureMessage != "" {
		h.events = append(h.events, &historypb.HistoryEvent{
			EventId:   closed,
			EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_FAILED,
			Attributes: &historypb.HistoryEvent_ActivityTaskFailedEventAttributes{
				ActivityTaskFailedEventAttributes: &historypb.ActivityTaskFailedEventAttributes{
					ScheduledEventId: scheduled,
					StartedEventId:   started,
					RetryState:       retryState,
					Failure:          &failurepb.Failure{Message: failureMessage},
				},
			},
		})
		return
	}
	h.events = append(h.events, &historypb.HistoryEvent{
		EventId:   closed,
		EventType: enumspb.EVENT_TYPE_ACTIVITY_TASK_COMPLETED,
		Attributes: &historypb.HistoryEvent_ActivityTaskCompletedEventAttributes{
			ActivityTaskCompletedEventAttributes: &historypb.ActivityTaskCompletedEventAttributes{
				ScheduledEventId: scheduled,
				StartedEventId:   started,
			},
		},
	})
}

func (h *legacyReplayHistory) completed() {
	h.events = append(h.events, &historypb.HistoryEvent{
		EventId:   h.next(),
		EventType: enumspb.EVENT_TYPE_WORKFLOW_EXECUTION_COMPLETED,
		Attributes: &historypb.HistoryEvent_WorkflowExecutionCompletedEventAttributes{
			WorkflowExecutionCompletedEventAttributes: &historypb.WorkflowExecutionCompletedEventAttributes{
				WorkflowTaskCompletedEventId: h.wftCompletedID,
			},
		},
	})
}

// TestReplayLegacySetStatePersistenceFailureHistory replays a history recorded
// before fail-task-on-state-errors existed: the save task completed, its state
// write failed, and the old code logged the error and still ran `later`. Replay
// must take the DefaultVersion branch and reproduce that command sequence.
func (s *ExecutorTestSuite) TestReplayLegacySetStatePersistenceFailureHistory() {
	wf := &model.Workflow{
		ID:        "legacy-set-state-persistence-failure-wf",
		TenantID:  "test-tenant",
		AccountID: "test-account",
		Definition: model.WorkflowDefinition{
			Tasks: []model.Task{
				{ID: "save", Type: "test.record-task", Params: map[string]any{"message": "save"}, SetState: map[string]any{"key": "value"}},
				{ID: "later", Type: "test.record-task", DependsOn: []string{"save"}, Params: map[string]any{"message": "later"}},
			},
		},
	}
	input, err := converter.GetDefaultDataConverter().ToPayloads(wf, map[string]any{})
	s.Require().NoError(err)

	h := &legacyReplayHistory{}
	h.started(input)
	h.workflowTask()
	h.upsertSearchAttributes()
	h.activity(Internal_UpdateLastExecutionStatusActivity) // running status
	h.workflowTask()
	h.activity(FetchWorkflowStateActivity)
	h.workflowTask()
	h.activity(FetchWorkflowConfigsActivity)
	h.workflowTask()
	h.namedActivity("test.record-task", "save") // save
	h.workflowTask()
	h.failedActivity(UpdateWorkflowStateActivity, "state store unavailable")
	h.workflowTask()
	h.namedActivity("test.record-task", "later") // later, the old code continued
	h.workflowTask()
	h.activity(UpdateWorkflowStateActivity) // system-final-update
	h.workflowTask()
	h.activity(Internal_UpdateLastExecutionStatusActivity) // completed status
	h.workflowTask()
	h.activity(Internal_UpdateEventResolutionStatusActivity)
	h.workflowTask()
	h.completed()

	replayer := worker.NewWorkflowReplayer()
	replayer.RegisterWorkflow(s.newFanInExecutor().ExecuteWorkflowInternal)
	s.NoError(
		replayer.ReplayWorkflowHistory(nil, &historypb.History{Events: h.events}),
		"a history recorded before fail-task-on-state-errors must replay on the DefaultVersion branch",
	)
}

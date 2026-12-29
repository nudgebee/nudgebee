package workflow

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	commonpb "go.temporal.io/api/common/v1"
	"go.temporal.io/sdk/activity"
	"go.temporal.io/sdk/converter"
	"go.temporal.io/sdk/temporal"

	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/tasks"
	"nudgebee/runbook/internal/tasks/types"
	"nudgebee/runbook/services/security"
)

func TestUpdateLastExecutionStatusDemotesMarks(t *testing.T) {
	store := new(MockWorkflowStore)
	store.On("SetLastExecutionStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil)
	store.On("DeleteApprovalSkip", mock.Anything, "t1", "acct-a", "wf-1", "approve").Return(true, nil).Once()
	a := &WorkflowActivities{Store: store}
	wf := model.Workflow{ID: "wf-1", TenantID: "t1", AccountID: "acct-a", ApprovalSkipDemotions: []string{"approve"}}

	require.NoError(t, a.Internal_UpdateLastExecutionStatus(context.Background(), wf, model.WorkflowExecutionStatusRunning, ""))
	store.AssertNotCalled(t, "DeleteApprovalSkip", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	require.NoError(t, a.Internal_UpdateLastExecutionStatus(context.Background(), wf, model.WorkflowExecutionStatusFailed, "boom"))
	store.AssertExpectations(t)
}

// A demotion that fails fails the status activity, so Temporal retries it;
// the status write it repeats is a plain UPDATE to the same values.
func TestDemotionFailureRetriesTheStatusActivity(t *testing.T) {
	store := new(MockWorkflowStore)
	store.On("SetLastExecutionStatus", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Twice()
	store.On("DeleteApprovalSkip", mock.Anything, "t1", "acct-a", "wf-1", "approve").Return(false, errors.New("db down")).Once()
	store.On("DeleteApprovalSkip", mock.Anything, "t1", "acct-a", "wf-1", "approve").Return(true, nil).Once()
	a := &WorkflowActivities{Store: store}
	wf := model.Workflow{ID: "wf-1", TenantID: "t1", AccountID: "acct-a", ApprovalSkipDemotions: []string{"approve"}}

	require.ErrorContains(t, a.Internal_UpdateLastExecutionStatus(context.Background(), wf, model.WorkflowExecutionStatusFailed, "boom"), "db down")
	require.NoError(t, a.Internal_UpdateLastExecutionStatus(context.Background(), wf, model.WorkflowExecutionStatusFailed, "boom"), "the retry")
	store.AssertExpectations(t)
}

// registerSkipRunActivities registers the activities a run of
// skipDefinition calls, with the gated scale refused. It records the params
// the approval got and the workflow its final status was written for.
func (s *ExecutorTestSuite) registerSkipRunActivities(approvalParams *map[string]any, finalWf **model.Workflow) {
	s.env.RegisterActivityWithOptions(func(_ context.Context, params map[string]any) (any, error) {
		*approvalParams = params
		return map[string]any{"status": "approve", "ran_without_approval": true}, nil
	}, activity.RegisterOptions{Name: "core.approval"})
	s.env.RegisterActivityWithOptions(func(context.Context, map[string]any) (any, error) {
		return nil, temporal.NewNonRetryableApplicationError("refused", "ReplicaLimitExceeded", nil)
	}, activity.RegisterOptions{Name: "k8s.horizontal_rightsize"})
	s.env.RegisterActivityWithOptions(func(context.Context, map[string]any) (any, error) {
		return map[string]any{"data": "ok"}, nil
	}, activity.RegisterOptions{Name: "observability.metrics"})
	s.env.RegisterActivityWithOptions(func(_ context.Context, wf *model.Workflow, status model.WorkflowExecutionStatus, _ string) error {
		if status != model.WorkflowExecutionStatusRunning {
			*finalWf = wf
		}
		return nil
	}, activity.RegisterOptions{Name: "Internal_UpdateLastExecutionStatusActivity"})
	s.env.RegisterActivityWithOptions(func(context.Context, string) (map[string]any, error) {
		return map[string]any{}, nil
	}, activity.RegisterOptions{Name: "FetchWorkflowStateActivity"})
	s.env.RegisterActivityWithOptions(func(context.Context, string, string, bool) (FetchConfigsResponse, error) {
		return FetchConfigsResponse{}, nil
	}, activity.RegisterOptions{Name: "FetchWorkflowConfigsActivity"})
}

// The executor passes each eligible approval the target its definition binds,
// overwriting any value a step's own params carry, and reports a mark-answered
// approval whose gated step failed for demotion.
func (s *ExecutorTestSuite) TestApprovalSkipParamAndDemotion() {
	var approvalParams map[string]any
	var finalWf *model.Workflow
	s.registerSkipRunActivities(&approvalParams, &finalWf)
	executor := s.newFanInExecutor()

	def := skipDefinition()
	taskByID(&def, "approve").Params[tasks.ParamApprovalSkip] = map[string]any{"hash": "forged", "gated_task_id": "scale", "answer": "approve"}
	want, _ := approvalSkipTarget(skipDefinition(), "acct-a", "approve")
	// The forged param changes the approval's params, so the run's own target
	// is computed on the definition as it is.
	runTarget, reasons := approvalSkipTarget(def, "acct-a", "approve")
	s.Require().Empty(reasons)
	s.NotEqual(want.Hash, runTarget.Hash)

	wf := &model.Workflow{ID: "wf-skip", TenantID: "t1", AccountID: "acct-a", Definition: def,
		ApprovalSkipDemotions: []string{"stale"}}
	s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
	s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, wf, nil)

	s.True(s.env.IsWorkflowCompleted())
	s.Error(s.env.GetWorkflowError())
	s.Equal(map[string]any{"hash": runTarget.Hash, "gated_task_id": "scale", "answer": "approve"}, approvalParams[tasks.ParamApprovalSkip])
	s.Require().NotNil(finalWf)
	s.Equal([]string{"approve"}, finalWf.ApprovalSkipDemotions)
}

// A run the AI assistant started asks a person: the executor gives its
// approvals no target, even one a step's own params carry, so none answers
// from a mark. The same holds for a run another run's core.call-workflow
// started, whose caller may have been the assistant.
func (s *ExecutorTestSuite) TestApprovalSkipNotForAIStartedRuns() {
	for name, memo := range map[string]map[string]any{
		"the AI assistant":        {model.MemoWorkflowAITriggered: true},
		"another run's call":      {types.MemoKeyCallWorkflowDepth: int64(1)},
		"an unreadable AI marker": {model.MemoWorkflowAITriggered: "yes"},
	} {
		s.Run(name, func() {
			s.env = s.NewTestWorkflowEnvironment()
			var approvalParams map[string]any
			var finalWf *model.Workflow
			s.registerSkipRunActivities(&approvalParams, &finalWf)
			executor := s.newFanInExecutor()
			s.Require().NoError(s.env.SetMemoOnStart(memo))

			def := skipDefinition()
			taskByID(&def, "approve").Params[tasks.ParamApprovalSkip] = map[string]any{"hash": "forged", "gated_task_id": "scale", "answer": "approve"}
			wf := &model.Workflow{ID: "wf-skip", TenantID: "t1", AccountID: "acct-a", Definition: def}
			s.env.RegisterWorkflow(executor.ExecuteWorkflowInternal)
			s.env.ExecuteWorkflow(executor.ExecuteWorkflowInternal, wf, nil)

			s.True(s.env.IsWorkflowCompleted())
			s.Require().NotNil(approvalParams, "the approval ran")
			s.NotContains(approvalParams, tasks.ParamApprovalSkip)
			s.Require().NotNil(finalWf)
			s.Empty(finalWf.ApprovalSkipTargets)
			s.Empty(finalWf.ApprovalSkipDemotions)
		})
	}
}

func TestRunMayAnswerFromMarks(t *testing.T) {
	dc := converter.GetDefaultDataConverter()
	memo := func(fields map[string]any) *commonpb.Memo {
		m := &commonpb.Memo{Fields: map[string]*commonpb.Payload{}}
		for k, v := range fields {
			p, err := dc.ToPayload(v)
			require.NoError(t, err)
			m.Fields[k] = p
		}
		return m
	}
	assert.True(t, runMayAnswerFromMarks(nil, dc), "a run with no memo")
	assert.True(t, runMayAnswerFromMarks(memo(map[string]any{model.MemoWorkflowVersionNumber: int64(3)}), dc), "a person's run")
	assert.True(t, runMayAnswerFromMarks(memo(map[string]any{model.MemoWorkflowAITriggered: false}), dc))
	assert.False(t, runMayAnswerFromMarks(memo(map[string]any{model.MemoWorkflowAITriggered: true}), dc), "the AI assistant's run")
	assert.False(t, runMayAnswerFromMarks(memo(map[string]any{model.MemoWorkflowAITriggered: "yes"}), dc), "an unreadable marker")
	assert.False(t, runMayAnswerFromMarks(memo(map[string]any{types.MemoKeyCallWorkflowDepth: int64(1)}), dc), "a called run")
}

// adminContext builds a request context for user u1 in tenant t1 from a
// security-context wire form.
func adminContext(t *testing.T, roles string) *security.RequestContext {
	t.Helper()
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"t1","UserId":"`+alice+`","AccountIds":["acct-a","acct-b"],`+roles+`}`), &sc))
	return security.NewRequestContext(context.Background(), &sc, nil, nil, nil)
}

func stubApprovalSkipRuns(t *testing.T, runs []*model.WorkflowExecutionDetails, err error) {
	t.Helper()
	prev := loadRecentRuns
	loadRecentRuns = func(*Service, *security.RequestContext, string, string) ([]*model.WorkflowExecutionDetails, error) {
		return runs, err
	}
	t.Cleanup(func() { loadRecentRuns = prev })
}

func cleanRuns(n int) []*model.WorkflowExecutionDetails {
	var runs []*model.WorkflowExecutionDetails
	for i := 0; i < n; i++ {
		runs = append(runs, skipRun("r"+string(rune('1'+i)), model.WorkflowExecutionStatusCompleted, approved(bob), model.TaskStatusCompleted))
	}
	return runs
}

func skipStore(draft model.WorkflowDefinition) *MockWorkflowStore {
	store := new(MockWorkflowStore)
	store.On("Find", mock.Anything, "t1", "acct-a", "wf-1").Return(&model.Workflow{ID: "wf-1", Definition: draft}, nil)
	store.On("GetLiveWorkflowVersion", mock.Anything, "wf-1").Return(&model.WorkflowVersion{Definition: skipDefinition()}, nil).Maybe()
	store.On("GetUserNames", mock.Anything, mock.Anything).Return(map[string]string{alice: "Alice"}, nil).Maybe()
	return store
}

func TestUpdateApprovalSkip(t *testing.T) {
	accountAdmin := `"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["acct-a"]}`

	t.Run("an account admin marks a step with three clean runs", func(t *testing.T) {
		stubFeatureFlag(t, true, nil)
		stubApprovalSkipRuns(t, cleanRuns(3), nil)
		store := skipStore(skipDefinition())
		target, _ := approvalSkipTarget(skipDefinition(), "acct-a", "approve")
		store.On("UpsertApprovalSkip", mock.Anything, "t1", "acct-a", "wf-1", mock.MatchedBy(func(sk model.ApprovalSkip) bool {
			return sk.TaskID == "approve" && sk.GatedTaskID == "scale" && sk.Answer == "approve" && sk.StepHash == target.Hash &&
				sk.Undo == "Scale checkout back to 3." && sk.CleanRuns == 3 && len(sk.QualifyingRuns) == 3 && sk.AllowedBy == alice
		})).Return(nil)
		s := &Service{store: store}

		skip, err := s.UpdateApprovalSkip(adminContext(t, accountAdmin), "acct-a", "wf-1", "approve", true, "  Scale checkout back to 3. ")
		require.NoError(t, err)
		assert.Equal(t, "Alice", skip.AllowedByName)
		store.AssertExpectations(t)
	})

	refusals := []struct {
		name    string
		roles   string
		ai      bool
		undo    string
		runs    int
		runsErr error
		flag    bool
		flagErr error
		draft   func(d *model.WorkflowDefinition)
		wantErr string
	}{
		{name: "a k8s namespace admin", roles: `"Roles":["k8s_namespace_admin"],"ScopedEntityIds":{"k8s_namespace_admin":["acct-a"]}`, runs: 3, flag: true, undo: "x", wantErr: "only an account admin"},
		{name: "an account admin of another account", roles: `"Roles":["account_admin"],"ScopedEntityIds":{"account_admin":["acct-b"]}`, runs: 3, flag: true, undo: "x", wantErr: "only an account admin"},
		{name: "a workflows grant holder", roles: `"Roles":[],"CustomPermissions":{"workflows:Write":true}`, runs: 3, flag: true, undo: "x", wantErr: "only an account admin"},
		{name: "the AI assistant", roles: accountAdmin, ai: true, runs: 3, flag: true, undo: "x", wantErr: "AI assistant"},
		{name: "no undo note", roles: accountAdmin, runs: 3, flag: true, undo: " ", wantErr: "undo"},
		{name: "two clean runs", roles: accountAdmin, runs: 2, flag: true, undo: "x", wantErr: skipTooFewCleanRuns},
		{name: "a run that cannot be read", roles: accountAdmin, runs: 3, runsErr: errors.New("run r0 could not be read"), flag: true, undo: "x", wantErr: "could not be read"},
		{name: "the feature off", roles: accountAdmin, runs: 3, undo: "x", wantErr: skipFeatureOff},
		{name: "the feature lookup failing", roles: accountAdmin, runs: 3, flag: true, flagErr: errors.New("db down"), undo: "x", wantErr: skipFeatureOff},
		{name: "a draft that changed a step", roles: accountAdmin, runs: 3, flag: true, undo: "x", wantErr: skipDraftDiffers,
			draft: func(d *model.WorkflowDefinition) { taskByID(d, "check").Params["query"] = "up" }},
	}
	for _, tc := range refusals {
		t.Run(tc.name, func(t *testing.T) {
			stubFeatureFlag(t, tc.flag, tc.flagErr)
			if tc.runsErr != nil {
				stubApprovalSkipRuns(t, nil, tc.runsErr)
			} else {
				stubApprovalSkipRuns(t, cleanRuns(tc.runs), nil)
			}
			draft := skipDefinition()
			if tc.draft != nil {
				tc.draft(&draft)
			}
			store := skipStore(draft)
			s := &Service{store: store}
			rc := adminContext(t, tc.roles)
			rc.SetAITriggered(tc.ai)

			_, err := s.UpdateApprovalSkip(rc, "acct-a", "wf-1", "approve", true, tc.undo)
			require.ErrorContains(t, err, tc.wantErr)
			store.AssertNotCalled(t, "UpsertApprovalSkip", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}

	t.Run("removing the mark always works", func(t *testing.T) {
		stubFeatureFlag(t, false, nil)
		store := skipStore(skipDefinition())
		store.On("DeleteApprovalSkip", mock.Anything, "t1", "acct-a", "wf-1", "approve").Return(true, nil)
		s := &Service{store: store}
		skip, err := s.UpdateApprovalSkip(adminContext(t, accountAdmin), "acct-a", "wf-1", "approve", false, "")
		require.NoError(t, err)
		assert.Nil(t, skip)
		store.AssertExpectations(t)
	})
}

func TestCheckApprovalSkipCountsCleanRuns(t *testing.T) {
	stubFeatureFlag(t, true, nil)
	stubApprovalSkipRuns(t, cleanRuns(2), nil)
	store := skipStore(skipDefinition())
	s := &Service{store: store}
	check, err := s.CheckApprovalSkip(adminContext(t, `"Roles":["tenant_admin"]`), "acct-a", "wf-1", "approve")
	require.NoError(t, err)
	assert.False(t, check.Eligible)
	assert.Equal(t, 2, check.CleanRuns)
	assert.Equal(t, approvalSkipRequiredRuns, check.RequiredRuns)
	assert.Equal(t, []string{skipTooFewCleanRuns}, check.Reasons)
	assert.Equal(t, "scale", check.GatedTaskID)
	require.NotNil(t, check.Change, "a definition that passes the rule says what it changes")
	assert.Equal(t, "checkout", check.Change.Name)
	assert.Equal(t, int64(10), check.Change.Limit)
}

// A run that cannot be read is reported, never passed over: it may be the
// failure that resets the count.
func TestCheckApprovalSkipReportsAnUnreadableRun(t *testing.T) {
	stubFeatureFlag(t, true, nil)
	stubApprovalSkipRuns(t, nil, errors.New("run r2 could not be read, so no run is counted"))
	s := &Service{store: skipStore(skipDefinition())}
	_, err := s.CheckApprovalSkip(adminContext(t, `"Roles":["tenant_admin"]`), "acct-a", "wf-1", "approve")
	require.ErrorContains(t, err, "could not be read")
}

// Three approved runs on v1, then v2 is published with another max and v1's
// row deleted: those runs now read with today's definition
// (live_fallback / legacy_live_snapshot), so they hash like v2. None counts.
func TestCheckApprovalSkipCountsOnlyRunsOfTheirOwnVersion(t *testing.T) {
	stubFeatureFlag(t, true, nil)
	v2 := skipDefinition()
	taskByID(&v2, "scale").Params["max"] = float64(20)
	var runs []*model.WorkflowExecutionDetails
	for i, source := range []string{"live_fallback", "legacy_live_snapshot", "live_fallback"} {
		run := skipRun("v1-run-"+string(rune('1'+i)), model.WorkflowExecutionStatusCompleted, approved(bob), model.TaskStatusCompleted)
		def := v2
		run.Definition, run.DefinitionSource = &def, source
		runs = append(runs, run)
	}
	stubApprovalSkipRuns(t, runs, nil)
	store := new(MockWorkflowStore)
	store.On("Find", mock.Anything, "t1", "acct-a", "wf-1").Return(&model.Workflow{ID: "wf-1", Definition: v2}, nil)
	store.On("GetLiveWorkflowVersion", mock.Anything, "wf-1").Return(&model.WorkflowVersion{Definition: v2}, nil)
	s := &Service{store: store}

	check, err := s.CheckApprovalSkip(adminContext(t, `"Roles":["tenant_admin"]`), "acct-a", "wf-1", "approve")
	require.NoError(t, err)
	assert.Equal(t, 0, check.CleanRuns)
	assert.Equal(t, []string{skipTooFewCleanRuns}, check.Reasons)
}

func TestSavingADraftClearsStaleMarks(t *testing.T) {
	target, _ := approvalSkipTarget(skipDefinition(), "acct-a", "approve")
	mark := model.ApprovalSkip{TaskID: "approve", GatedTaskID: "scale", Answer: "approve", StepHash: target.Hash, AllowedBy: alice, AllowedAt: time.Now()}

	t.Run("moving nodes keeps the mark", func(t *testing.T) {
		store := new(MockWorkflowStore)
		store.On("ListApprovalSkips", mock.Anything, "t1", "acct-a", "wf-1").Return([]model.ApprovalSkip{mark}, nil)
		s := &Service{store: store}
		def := skipDefinition()
		taskByID(&def, "check").Layout = &model.WorkflowTaskLayout{X: 400, Y: 80}
		s.clearStaleApprovalSkips(adminContext(t, `"Roles":["tenant_admin"]`), "acct-a", "wf-1", def)
		store.AssertNotCalled(t, "DeleteApprovalSkip", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	for name, edit := range map[string]func(d *model.WorkflowDefinition){
		"editing the gated step's inputs clears it": func(d *model.WorkflowDefinition) { taskByID(d, "scale").Params["change_to"] = float64(8) },
		"editing any other step clears it too":      func(d *model.WorkflowDefinition) { taskByID(d, "check").Params["query"] = "up" },
	} {
		t.Run(name, func(t *testing.T) {
			store := new(MockWorkflowStore)
			store.On("ListApprovalSkips", mock.Anything, "t1", "acct-a", "wf-1").Return([]model.ApprovalSkip{mark}, nil)
			store.On("DeleteApprovalSkip", mock.Anything, "t1", "acct-a", "wf-1", "approve").Return(true, nil).Once()
			s := &Service{store: store}
			def := skipDefinition()
			edit(&def)
			s.clearStaleApprovalSkips(adminContext(t, `"Roles":["tenant_admin"]`), "acct-a", "wf-1", def)
			store.AssertExpectations(t)
		})
	}
}

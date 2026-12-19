package optimizer

import (
	"context"
	"testing"
	"time"

	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/services/security"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/mocks"
)

func limitedAutoOptimize() *model.AutoOptimize {
	ao := gatedAutoOptimize()
	limits := map[string]any{"trigger": map[string]any{"change_pct": 10.0, "max_change_pct": 100.0}}
	ao.Rule = map[string]any{"cpu": limits, "memory": limits}
	return ao
}

func rightsizeRec(name string, cpuAllocated, cpuRecommended, memAllocated, memRecommended any) model.RecommendationWithResource {
	entry := func(resource string, allocated, recommended any) map[string]any {
		return map[string]any{
			"resource":    resource,
			"allocated":   map[string]any{"request": allocated, "limit": nil},
			"recommended": map[string]any{"request": recommended, "limit": nil},
		}
	}
	return model.RecommendationWithResource{
		Recommendation: model.Recommendation{ID: uuid.New(), Recommendation: map[string]any{
			name: []any{entry("cpu", cpuAllocated, cpuRecommended), entry("memory", memAllocated, memRecommended)},
		}},
		ResourceIdentifier: "shop/Deployment/" + name,
	}
}

// acceptedRec moves CPU and memory by 50% and 25%, inside the limits.
func acceptedRec(name string) model.RecommendationWithResource {
	return rightsizeRec(name, 0.5, 0.25, 268435456.0, 201326592.0)
}

// refusedRec leaves CPU where it is and grows memory by 400%, outside them.
func refusedRec(name string) model.RecommendationWithResource {
	return rightsizeRec(name, 0.1, 0.1, 67108864.0, 335544320.0)
}

func planningService(ao *model.AutoOptimize, recs ...model.RecommendationWithResource) (*optimizerService, *MockOptimizerRepository) {
	repo := new(MockOptimizerRepository)
	svc := &optimizerService{dao: repo, factory: NewExecutorFactory()}
	svc.factory.Register("vertical_rightsize", &VerticalRightsizeGenerator{})

	repo.On("GetAutoOptimize", mock.Anything, ao.ID).Return(ao, nil)
	repo.On("GetAgent", mock.Anything, ao.AccountID).Return(&model.Agent{Status: "Connected"}, nil)
	repo.expectNoApprovals(ao.ID)
	repo.On("GetFullRecommendationsForOptimizerCategory", mock.Anything, ao.AccountID, "vertical_rightsize").Return(recs, nil)
	repo.On("GetActiveTasksForRecommendations", mock.Anything, mock.Anything).Return(map[uuid.UUID]model.AutoOptimizeTask{}, nil)
	repo.On("GetRecommendationsSettledInPlace", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(map[uuid.UUID]struct{}{}, nil).Maybe()
	repo.On("GetActiveResolutionsForRecommendations", mock.Anything, mock.Anything).Return(map[uuid.UUID][]model.RecommendationResolution{}, nil)
	repo.On("GetWorkloadFiltersForNamespace", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return([]model.AutoOptimizeResourceFilter{}, nil).Maybe()
	repo.On("SaveAutoOptimize", mock.Anything, mock.Anything).Return(nil)
	return svc, repo
}

func expectParked(repo *MockOptimizerRepository) (*[]model.AutoOptimizeTask, *model.AutoOptimizeApproval) {
	saved, filed := &[]model.AutoOptimizeTask{}, &model.AutoOptimizeApproval{}
	repo.On("ParkAutoOptimizeRun", mock.Anything,
		mock.MatchedBy(func(ts []model.AutoOptimizeTask) bool { *saved = ts; return true }),
		mock.MatchedBy(func(a model.AutoOptimizeApproval) bool { *filed = a; return true })).Return(nil)
	return saved, filed
}

func expectSaved(repo *MockOptimizerRepository) *[]model.AutoOptimizeTask {
	saved := &[]model.AutoOptimizeTask{}
	repo.On("SaveAutoOptimizeTasks", mock.Anything,
		mock.MatchedBy(func(ts []model.AutoOptimizeTask) bool { *saved = ts; return true })).Return(nil)
	return saved
}

func taskFor(t *testing.T, tasks []model.AutoOptimizeTask, rec model.RecommendationWithResource) model.AutoOptimizeTask {
	t.Helper()
	for _, task := range tasks {
		if task.RecommendationID != nil && *task.RecommendationID == rec.ID {
			return task
		}
	}
	require.Fail(t, "no task for recommendation", rec.ResourceIdentifier)
	return model.AutoOptimizeTask{}
}

// A change the rule's limits refuse never reaches the approval: the reviewer
// decides only the one that can apply, and sees the other as skipped.
func TestGenerateTasks_GatedRunPlansOnlyWhatItsLimitsAllow(t *testing.T) {
	withApprovalClock(t)
	ao := limitedAutoOptimize()
	email, currency := acceptedRec("email"), refusedRec("currency")
	svc, repo := planningService(ao, email, currency)
	saved, filed := expectParked(repo)

	tasks, err := svc.GenerateTasks(context.Background(), ao.ID)
	require.NoError(t, err)
	assert.Empty(t, tasks)

	parked, skipped := taskFor(t, *saved, email), taskFor(t, *saved, currency)
	assert.Equal(t, string(model.AutopilotTaskStatusPendingApproval), parked.Status)
	assert.Nil(t, parked.Reason)
	assert.Equal(t, string(model.AutopilotTaskStatusSkipped), skipped.Status)
	require.NotNil(t, skipped.Reason)
	assert.Contains(t, *skipped.Reason, "[CPU Min Change]")
	assert.Contains(t, *skipped.Reason, "[Memory Max Change]")

	assert.Equal(t, []uuid.UUID{parked.ID}, filed.Attributes.TaskIDs)
	assert.Equal(t, []uuid.UUID{skipped.ID}, filed.Attributes.SkippedTaskIDs)
}

// A parked task carries what would apply per resource for the reviewer, and the
// recommendation execution reads stays exactly as stored.
func TestGenerateTasks_GatedRunSavesThePlanPerResource(t *testing.T) {
	withApprovalClock(t)
	ao := limitedAutoOptimize()
	mixed := rightsizeRec("email", 0.1, 0.1, 268435456.0, 201326592.0)
	currency := refusedRec("currency")
	svc, repo := planningService(ao, mixed, currency)
	saved, _ := expectParked(repo)

	_, err := svc.GenerateTasks(context.Background(), ao.ID)
	require.NoError(t, err)

	parked := taskFor(t, *saved, mixed)
	require.Len(t, parked.Attributes.PlannedChanges, 2)
	cpu, memory := parked.Attributes.PlannedChanges[0], parked.Attributes.PlannedChanges[1]
	assert.Equal(t, model.PlannedOutcomeSkip, cpu.Request.Outcome)
	assert.Contains(t, cpu.Reason, "below the minimum threshold")
	assert.Equal(t, model.PlannedOutcomeApply, memory.Request.Outcome)
	require.NotNil(t, memory.Request.Value)
	assert.Equal(t, "192Mi", *memory.Request.Value)

	assert.Equal(t, mixed.Recommendation.Recommendation, parked.Meta["recommendation"])
	assert.Empty(t, taskFor(t, *saved, currency).Attributes.PlannedChanges)
}

// The generator puts the rule's gitops config in meta as a struct, and only the
// stored form tells planning a pull request keeps the CPU limit.
func TestGenerateTasks_PlanReadsTheConfigExecutionReads(t *testing.T) {
	withApprovalClock(t)
	ao := limitedAutoOptimize()
	ao.Rule["cpu"] = map[string]any{"algo": "NBALGO"}
	ao.Attributes.GitOpsConfig.Enabled = true
	rec := rightsizeRec("email", 0.5, 0.25, 268435456.0, 201326592.0)
	entries := rec.Recommendation.Recommendation["email"].([]any)
	entries[0].(map[string]any)["allocated"].(map[string]any)["limit"] = 1.0
	svc, repo := planningService(ao, rec)
	saved, _ := expectParked(repo)

	_, err := svc.GenerateTasks(context.Background(), ao.ID)
	require.NoError(t, err)

	limit := taskFor(t, *saved, rec).Attributes.PlannedChanges[0].Limit
	assert.Equal(t, model.PlannedOutcomeUnchanged, limit.Outcome)
	assert.Equal(t, 1.0, limit.Current)
}

// When nothing is left to decide, nobody is asked: the run ends as an ordinary
// one and its skipped tasks are still recorded.
func TestGenerateTasks_GatedRunWithEverythingSkippedFilesNoApproval(t *testing.T) {
	withApprovalClock(t)
	ao := limitedAutoOptimize()
	svc, repo := planningService(ao, refusedRec("currency"), refusedRec("cart"))
	saved := expectSaved(repo)

	tasks, err := svc.GenerateTasks(context.Background(), ao.ID)
	require.NoError(t, err)

	repo.AssertNotCalled(t, "ParkAutoOptimizeRun", mock.Anything, mock.Anything, mock.Anything)
	require.Len(t, *saved, 2)
	require.Len(t, tasks, 2)
	for _, task := range *saved {
		assert.Equal(t, string(model.AutopilotTaskStatusSkipped), task.Status)
		require.NotNil(t, task.Reason)
	}
}

// Without a stored request the percentage has no base, so planning can't say
// the limits refuse the change. It stays for the reviewer and for execution.
func TestGenerateTasks_GatedRunKeepsWhatStoredValuesCantAnswer(t *testing.T) {
	withApprovalClock(t)
	ao := limitedAutoOptimize()
	unset := rightsizeRec("search", nil, 0.25, 67108864.0, 335544320.0)
	svc, repo := planningService(ao, unset)
	saved, filed := expectParked(repo)

	_, err := svc.GenerateTasks(context.Background(), ao.ID)
	require.NoError(t, err)

	task := taskFor(t, *saved, unset)
	assert.Equal(t, string(model.AutopilotTaskStatusPendingApproval), task.Status)
	assert.Equal(t, []uuid.UUID{task.ID}, filed.Attributes.TaskIDs)
	assert.Empty(t, filed.Attributes.SkippedTaskIDs)
}

// A task the run skipped for another reason sits beside the plan too, with the
// reason it already has.
func TestParkForApproval_ListsEveryPlanningSkip(t *testing.T) {
	withApprovalClock(t)
	ao := limitedAutoOptimize()
	repo := new(MockOptimizerRepository)
	svc := &optimizerService{dao: repo}
	_, filed := expectParked(repo)

	reason := "Will be handled by workload level auto optimize"
	tasks := []model.AutoOptimizeTask{
		{ID: uuid.New(), Status: string(model.AutopilotTaskStatusScheduled)},
		{ID: uuid.New(), Status: string(model.AutopilotTaskStatusSkipped), Reason: &reason},
	}
	parked, err := svc.parkForApproval(context.Background(), ao, tasks, nil)
	require.NoError(t, err)
	require.True(t, parked)

	assert.Equal(t, []uuid.UUID{tasks[0].ID}, filed.Attributes.TaskIDs)
	assert.Equal(t, []uuid.UUID{tasks[1].ID}, filed.Attributes.SkippedTaskIDs)
	assert.Equal(t, reason, *tasks[1].Reason)
}

// The limits run at planning only for vertical rightsizing, whose rules they are.
func TestParkForApproval_OtherCategoriesAreNotJudged(t *testing.T) {
	withApprovalClock(t)
	ao := limitedAutoOptimize()
	ao.Category = "horizontal_rightsize"
	repo := new(MockOptimizerRepository)
	svc := &optimizerService{dao: repo}
	_, filed := expectParked(repo)

	content := refusedRec("currency").Recommendation.Recommendation
	task := model.AutoOptimizeTask{ID: uuid.New(), Status: string(model.AutopilotTaskStatusScheduled),
		Meta: map[string]any{"cpu": ao.Rule["cpu"], "memory": ao.Rule["memory"], "recommendation": content}}
	parked, err := svc.parkForApproval(context.Background(), ao, []model.AutoOptimizeTask{task}, nil)
	require.NoError(t, err)
	require.True(t, parked)
	assert.Equal(t, []uuid.UUID{task.ID}, filed.Attributes.TaskIDs)
}

// A run with no gate plans the same changes it always did: execution decides.
func TestGenerateTasks_UngatedRunIsNotJudgedAtPlanning(t *testing.T) {
	withApprovalClock(t)
	ao := limitedAutoOptimize()
	ao.Attributes.RequireApproval = false
	rec := refusedRec("currency")
	svc, repo := planningService(ao, rec)
	saved := expectSaved(repo)

	_, err := svc.GenerateTasks(context.Background(), ao.ID)
	require.NoError(t, err)

	repo.AssertNotCalled(t, "ParkAutoOptimizeRun", mock.Anything, mock.Anything, mock.Anything)
	task := taskFor(t, *saved, rec)
	assert.Equal(t, string(model.AutopilotTaskStatusScheduled), task.Status)
	assert.Nil(t, task.Reason)
}

// A Dry Run reports on every workload, whatever the rule's limits make of it.
func TestGenerateTasks_DryRunIsNotJudgedAtPlanning(t *testing.T) {
	withApprovalClock(t)
	ao := limitedAutoOptimize()
	ao.Status = model.AutoOptimizeStatusDryrun
	rec := refusedRec("currency")
	svc, repo := planningService(ao, rec)
	saved := expectSaved(repo)

	_, err := svc.GenerateTasks(context.Background(), ao.ID)
	require.NoError(t, err)

	repo.AssertNotCalled(t, "ParkAutoOptimizeRun", mock.Anything, mock.Anything, mock.Anything)
	task := taskFor(t, *saved, rec)
	assert.Equal(t, string(model.AutoOptimizeStatusDryrun), task.Status)
	assert.Nil(t, task.Reason)
}

// Planning skips are settled before the reviewer answers, so approving neither
// touches them nor counts them with the changes it skipped itself.
func TestDecideApproval_ApprovingLeavesPlanningSkipsOut(t *testing.T) {
	f := newDecideFixture(t)
	recID := uuid.New()
	planned := verticalContent(0.25, 0.2)
	keep := f.parkedTask(recID, planned)
	f.approval.Attributes.SkippedTaskIDs = []uuid.UUID{uuid.New()}

	var applied, skipped int
	emitApprovalAudit = func(_ *security.RequestContext, _ *model.AutoOptimize, _ uuid.UUID, _ ApprovalDecision, a, s int) {
		applied, skipped = a, s
	}

	f.repo.On("DecideAutoOptimizeApproval", mock.Anything, f.approval.ID, model.AutoOptimizeApprovalStatusPending, model.AutoOptimizeApprovalStatusApproved,
		&f.reviewer, mock.Anything, mock.MatchedBy(func(at *time.Time) bool { return at != nil })).Return(true, nil)
	f.repo.On("GetAutoOptimizeTasksByIDs", mock.Anything, []uuid.UUID{keep.ID}).Return([]model.AutoOptimizeTask{keep}, nil)
	f.repo.On("GetRecommendationSnapshots", mock.Anything, mock.Anything).Return(map[uuid.UUID]model.RecommendationSnapshot{
		recID: {Status: "Open", Content: planned},
	}, nil)
	f.repo.On("GetActiveResolutionsForRecommendations", mock.Anything, mock.Anything).Return(map[uuid.UUID][]model.RecommendationResolution{}, nil)
	f.repo.On("MoveAutoOptimizeTasks", mock.Anything, []uuid.UUID{keep.ID}, model.AutopilotTaskStatusPendingApproval, model.AutopilotTaskStatusScheduled, (*string)(nil)).Return([]uuid.UUID{keep.ID}, nil)
	f.repo.On("SetAutoOptimizeExecutionStatus", mock.Anything, f.ao.ID, model.AutopilotExecutionStatusInProgress).Return(nil)
	f.temporal.On("ExecuteWorkflow", mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(&mocks.WorkflowRun{}, nil)

	msg, err := f.decide(ApprovalDecisionApprove, "")
	require.NoError(t, err)
	assert.Equal(t, "Approved. Applying 1 change(s).", msg)
	assert.Equal(t, 1, applied)
	assert.Equal(t, 0, skipped)
	f.repo.AssertExpectations(t)
}

func TestDecideApproval_RejectingLeavesPlanningSkipsOut(t *testing.T) {
	f := newDecideFixture(t)
	keep := f.parkedTask(uuid.New(), verticalContent(0.25, 0.2))
	f.approval.Attributes.SkippedTaskIDs = []uuid.UUID{uuid.New()}

	f.repo.On("DecideAutoOptimizeApproval", mock.Anything, f.approval.ID, model.AutoOptimizeApprovalStatusPending, model.AutoOptimizeApprovalStatusRejected,
		&f.reviewer, mock.Anything, (*time.Time)(nil)).Return(true, nil)
	f.repo.On("MoveAutoOptimizeTasks", mock.Anything, []uuid.UUID{keep.ID}, model.AutopilotTaskStatusPendingApproval, model.AutopilotTaskStatusSkipped,
		mock.MatchedBy(func(r *string) bool { return *r == reasonApprovalRejected })).Return(nil, nil)

	msg, err := f.decide(ApprovalDecisionReject, "not now")
	require.NoError(t, err)
	assert.Equal(t, "Rejected. 1 planned change(s) will not be applied.", msg)
	f.repo.AssertExpectations(t)
}

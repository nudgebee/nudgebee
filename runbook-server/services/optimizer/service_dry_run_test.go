package optimizer

import (
	"context"
	"net/http"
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

type dryRunFixture struct {
	repo   *MockOptimizerRepository
	handle *mocks.ScheduleHandle
	svc    *optimizerService
	sc     *security.RequestContext
	ao     *model.AutoOptimize
	saved  *model.AutoOptimize
}

func newDryRunFixture(status model.AutoOptimizeStatus, remembered bool) *dryRunFixture {
	ao := gatedAutoOptimize()
	ao.Status = status
	ao.Attributes.DryRun = remembered
	f := &dryRunFixture{
		repo:   new(MockOptimizerRepository),
		handle: &mocks.ScheduleHandle{},
		sc:     security.NewRequestContextForTenantAccountAdmin(ao.TenantID.String(), uuid.NewString(), []string{ao.AccountID.String()}),
		ao:     ao,
	}
	schedules := &mocks.ScheduleClient{}
	schedules.On("GetHandle", mock.Anything, mock.Anything).Return(f.handle)
	schedules.On("Create", mock.Anything, mock.Anything).Return(nil, nil).Maybe()
	tc := &mocks.Client{}
	tc.On("ScheduleClient").Return(schedules)
	f.svc = &optimizerService{dao: f.repo, temporalClient: tc}

	f.repo.On("GetAutoOptimize", mock.Anything, ao.ID).Return(ao, nil)
	f.repo.On("SaveAutoOptimize", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		saved := args.Get(1).(model.AutoOptimize)
		f.saved = &saved
	}).Return(nil)
	return f
}

func (f *dryRunFixture) expectDisable() {
	f.handle.On("Pause", mock.Anything, mock.Anything).Return(nil)
	f.repo.On("DeleteScheduledTasks", mock.Anything, f.ao.ID).Return(nil)
	f.repo.On("CancelPendingAutoOptimizeApprovals", mock.Anything, f.ao.ID, mock.Anything, reasonCancelDisabled).Return([]model.AutoOptimizeApproval{}, nil)
}

func (f *dryRunFixture) expectConflictCheck() *mock.Call {
	return f.repo.On("GetAutoOptimizeIdsByFilter", mock.Anything, f.ao.AccountID, f.ao.TenantID, mock.Anything, mock.Anything).Return([]uuid.UUID{}, nil)
}

func (f *dryRunFixture) assertConflictChecked(t *testing.T, want bool) {
	t.Helper()
	args := []any{mock.Anything, f.ao.AccountID, f.ao.TenantID, mock.Anything, mock.Anything}
	if want {
		f.repo.AssertCalled(t, "GetAutoOptimizeIdsByFilter", args...)
		return
	}
	f.repo.AssertNotCalled(t, "GetAutoOptimizeIdsByFilter", args...)
}

func (f *dryRunFixture) update(t *testing.T, dryRun bool) {
	t.Helper()
	f.updateApproval(t, dryRun, nil)
}

func (f *dryRunFixture) updateApproval(t *testing.T, dryRun bool, approval *bool) {
	t.Helper()
	f.repo.On("CancelPendingAutoOptimizeApprovals", mock.Anything, f.ao.ID, mock.Anything, mock.Anything).Return([]model.AutoOptimizeApproval{}, nil).Maybe()
	f.repo.On("DeleteResourceFilters", mock.Anything, f.ao.ID).Return(nil)
	f.repo.On("SaveResourceFilters", mock.Anything, mock.Anything).Return(nil)
	f.handle.On("Update", mock.Anything, mock.Anything).Return(nil)
	f.expectConflictCheck().Maybe()
	_, err := f.svc.UpdateAutoOptimize(context.Background(), f.sc, f.ao.AccountID, model.AutoOptimizeRequestModel{
		ID:              &f.ao.ID,
		Category:        f.ao.Category,
		DryRun:          dryRun,
		RequireApproval: approval,
	})
	require.NoError(t, err)
}

func (f *dryRunFixture) changeStatus(t *testing.T, status model.AutoOptimizeStatus, goLive bool) {
	t.Helper()
	f.expectDisable()
	f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil)
	f.repo.On("GetFiltersForAutoOptimize", mock.Anything, f.ao.ID).Return([]model.AutoOptimizeResourceFilter{}, nil).Maybe()
	f.expectConflictCheck().Maybe()
	now := time.Now()
	f.ao.NextScheduleTime = &now
	require.NoError(t, f.svc.ChangeStatus(context.Background(), f.sc, f.ao.AccountID, f.ao.ID, status, goLive))
}

// runParks plays one scheduled run of the saved rule and reports whether it
// stopped for approval. The run always plans a task, so false means it applied.
func runParks(t *testing.T, saved model.AutoOptimize) bool {
	t.Helper()
	ctx := context.Background()
	repo := new(MockOptimizerRepository)
	svc := &optimizerService{dao: repo, factory: NewExecutorFactory()}
	svc.factory.Register("vertical_rightsize", &VerticalRightsizeGenerator{})

	saved.ResourceFilters = gatedAutoOptimize().ResourceFilters
	content := map[string]any{"cart": []any{map[string]any{
		"resource": "cpu", "allocated": map[string]any{"request": 0.5}, "recommended": map[string]any{"request": 0.25},
		"metric": map[string]any{"p99": 0.21},
	}}}
	repo.On("GetAutoOptimize", ctx, saved.ID).Return(&saved, nil)
	repo.On("GetAgent", ctx, saved.AccountID).Return(&model.Agent{Status: "Connected"}, nil)
	repo.expectNoApprovals(saved.ID)
	repo.On("GetFullRecommendationsForOptimizerCategory", ctx, saved.AccountID, "vertical_rightsize").
		Return([]model.RecommendationWithResource{{
			Recommendation:     model.Recommendation{ID: uuid.New(), Recommendation: content},
			ResourceIdentifier: "shop/Deployment/cart",
		}}, nil)
	repo.On("GetActiveTasksForRecommendations", ctx, mock.Anything).Return(map[uuid.UUID]model.AutoOptimizeTask{}, nil)
	repo.On("GetRecommendationsSettledInPlace", ctx, mock.Anything, mock.Anything, mock.Anything).Return(map[uuid.UUID]struct{}{}, nil)
	repo.On("GetActiveResolutionsForRecommendations", ctx, mock.Anything).Return(map[uuid.UUID][]model.RecommendationResolution{}, nil)
	repo.On("GetWorkloadFiltersForNamespace", ctx, mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return([]model.AutoOptimizeResourceFilter{}, nil).Maybe()
	repo.On("SaveAutoOptimize", ctx, mock.Anything).Return(nil)
	repo.On("SaveAutoOptimizeTasks", ctx, mock.Anything).Return(nil).Maybe()

	parked := false
	repo.On("ParkAutoOptimizeRun", ctx, mock.Anything, mock.Anything).Run(func(mock.Arguments) { parked = true }).Return(nil).Maybe()

	tasks, err := svc.GenerateTasks(ctx, saved.ID)
	require.NoError(t, err)
	require.True(t, parked || len(tasks) > 0, "the run planned nothing, so it proves nothing about the gate")
	return parked
}

func TestIsDryRun(t *testing.T) {
	cases := []struct {
		status     model.AutoOptimizeStatus
		remembered bool
		want       bool
	}{
		{model.AutoOptimizeStatusDryrun, false, true},
		{model.AutoOptimizeStatusDisabled, true, true},
		{model.AutoOptimizeStatusDisabled, false, false},
		{model.AutoOptimizeStatusActive, false, false},
		{model.AutoOptimizeStatusActive, true, false},
		{model.AutoOptimizeStatusDraft, true, false},
	}
	for _, c := range cases {
		ao := model.AutoOptimize{Status: c.status, Attributes: model.AutoOptimizeAttributes{DryRun: c.remembered}}
		assert.Equal(t, c.want, ao.IsDryRun(), "%s remembered=%v", c.status, c.remembered)
	}
}

func TestChangeStatus_DisableRemembersDryRun(t *testing.T) {
	cases := []struct {
		name       string
		status     model.AutoOptimizeStatus
		remembered bool
		want       bool
	}{
		{"dry run", model.AutoOptimizeStatusDryrun, false, true},
		{"live", model.AutoOptimizeStatusActive, false, false},
		{"already disabled in dry run", model.AutoOptimizeStatusDisabled, true, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newDryRunFixture(c.status, c.remembered)
			f.expectDisable()
			require.NoError(t, f.svc.ChangeStatus(context.Background(), f.sc, f.ao.AccountID, f.ao.ID, model.AutoOptimizeStatusDisabled, false))
			assert.Equal(t, model.AutoOptimizeStatusDisabled, f.saved.Status)
			assert.Equal(t, c.want, f.saved.Attributes.DryRun)
		})
	}
}

// Enabling never takes a dry run live, and needs no conflict check to resume it.
func TestChangeStatus_EnableResumesDryRun(t *testing.T) {
	cases := []struct {
		name       string
		status     model.AutoOptimizeStatus
		remembered bool
	}{
		{"disabled in dry run", model.AutoOptimizeStatusDisabled, true},
		{"enable sent for a running dry run", model.AutoOptimizeStatusDryrun, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newDryRunFixture(c.status, c.remembered)
			f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil)
			now := time.Now()
			f.ao.NextScheduleTime = &now
			require.NoError(t, f.svc.ChangeStatus(context.Background(), f.sc, f.ao.AccountID, f.ao.ID, model.AutoOptimizeStatusActive, false))
			assert.Equal(t, model.AutoOptimizeStatusDryrun, f.saved.Status)
			assert.False(t, f.saved.Attributes.DryRun)
			f.repo.AssertNotCalled(t, "GetAutoOptimizeIdsByFilter", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func TestChangeStatus_EnableLiveRuleChecksConflicts(t *testing.T) {
	f := newDryRunFixture(model.AutoOptimizeStatusDisabled, false)
	f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil)
	f.repo.On("GetFiltersForAutoOptimize", mock.Anything, f.ao.ID).Return([]model.AutoOptimizeResourceFilter{}, nil)
	f.expectConflictCheck()
	now := time.Now()
	f.ao.NextScheduleTime = &now
	require.NoError(t, f.svc.ChangeStatus(context.Background(), f.sc, f.ao.AccountID, f.ao.ID, model.AutoOptimizeStatusActive, false))
	assert.Equal(t, model.AutoOptimizeStatusActive, f.saved.Status)
	f.repo.AssertCalled(t, "GetAutoOptimizeIdsByFilter", mock.Anything, f.ao.AccountID, f.ao.TenantID, mock.Anything, mock.Anything)
}

func TestUpdate_DisabledRuleStaysOffAndRemembersToggle(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		f := newDryRunFixture(model.AutoOptimizeStatusDisabled, !dryRun)
		f.update(t, dryRun)
		assert.Equal(t, model.AutoOptimizeStatusDisabled, f.saved.Status)
		assert.Equal(t, dryRun, f.saved.Attributes.DryRun)
		f.handle.AssertNotCalled(t, "Unpause", mock.Anything, mock.Anything)
	}
}

func TestUpdate_RunningRuleTogglesAndUnpauses(t *testing.T) {
	cases := []struct {
		name   string
		status model.AutoOptimizeStatus
		dryRun bool
		want   model.AutoOptimizeStatus
	}{
		{"live to dry run", model.AutoOptimizeStatusActive, true, model.AutoOptimizeStatusDryrun},
		{"dry run to live", model.AutoOptimizeStatusDryrun, false, model.AutoOptimizeStatusActive},
		{"stays dry run", model.AutoOptimizeStatusDryrun, true, model.AutoOptimizeStatusDryrun},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newDryRunFixture(c.status, false)
			f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil)
			f.update(t, c.dryRun)
			assert.Equal(t, c.want, f.saved.Status)
			assert.False(t, f.saved.Attributes.DryRun)
			f.handle.AssertCalled(t, "Unpause", mock.Anything, mock.Anything)
		})
	}
}

func TestCheckPreFlight_EndDateRemembersDryRun(t *testing.T) {
	cases := []struct {
		status model.AutoOptimizeStatus
		want   bool
	}{
		{model.AutoOptimizeStatusDryrun, true},
		{model.AutoOptimizeStatusActive, false},
	}
	for _, c := range cases {
		f := newDryRunFixture(c.status, false)
		f.handle.On("Pause", mock.Anything, mock.Anything).Return(nil)
		f.repo.On("CancelPendingAutoOptimizeApprovals", mock.Anything, f.ao.ID, mock.Anything, reasonCancelEnded).Return([]model.AutoOptimizeApproval{}, nil)
		past := time.Now().Add(-time.Hour)
		f.ao.EndAt = &past
		skip, err := f.svc.checkPreFlight(context.Background(), f.ao)
		require.NoError(t, err)
		assert.True(t, skip)
		assert.Equal(t, model.AutoOptimizeStatusDisabled, f.saved.Status)
		assert.Equal(t, c.want, f.saved.Attributes.DryRun)
	}
}

func TestChangeStatus_GoLive(t *testing.T) {
	cases := []struct {
		name       string
		status     model.AutoOptimizeStatus
		remembered bool
	}{
		{"running dry run", model.AutoOptimizeStatusDryrun, false},
		{"disabled in dry run", model.AutoOptimizeStatusDisabled, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newDryRunFixture(c.status, c.remembered)
			f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil)
			f.repo.On("GetFiltersForAutoOptimize", mock.Anything, f.ao.ID).Return([]model.AutoOptimizeResourceFilter{}, nil)
			f.expectConflictCheck()
			now := time.Now()
			f.ao.NextScheduleTime = &now
			require.NoError(t, f.svc.ChangeStatus(context.Background(), f.sc, f.ao.AccountID, f.ao.ID, model.AutoOptimizeStatusActive, true))
			assert.Equal(t, model.AutoOptimizeStatusActive, f.saved.Status)
			assert.False(t, f.saved.Attributes.DryRun)
			f.assertConflictChecked(t, true)
		})
	}
}

func TestChangeStatus_GoLiveRefusedByConflict(t *testing.T) {
	f := newDryRunFixture(model.AutoOptimizeStatusDryrun, false)
	name := "other-rule"
	other := &model.AutoOptimize{ID: uuid.New(), Name: &name, Status: model.AutoOptimizeStatusActive, Category: f.ao.Category,
		CreationDate: time.Date(2026, 11, 3, 14, 26, 0, 0, time.UTC)}
	f.repo.On("GetFiltersForAutoOptimize", mock.Anything, f.ao.ID).Return([]model.AutoOptimizeResourceFilter{}, nil)
	f.repo.On("GetAutoOptimizeIdsByFilter", mock.Anything, f.ao.AccountID, f.ao.TenantID, mock.Anything, mock.Anything).Return([]uuid.UUID{other.ID}, nil)
	f.repo.On("GetAutoOptimize", mock.Anything, other.ID).Return(other, nil)

	err := f.svc.ChangeStatus(context.Background(), f.sc, f.ao.AccountID, f.ao.ID, model.AutoOptimizeStatusActive, true)
	require.Error(t, err)
	assert.Equal(t, http.StatusBadRequest, approvalErrCode(t, err))
	assert.Contains(t, err.Error(), `"other-rule" (created 3 Nov 2026) is already live on this workload`)
	assert.Nil(t, f.saved)
}

func TestChangeStatus_EnableInDryRun(t *testing.T) {
	f := newDryRunFixture(model.AutoOptimizeStatusDisabled, false)
	f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil)
	now := time.Now()
	f.ao.NextScheduleTime = &now
	require.NoError(t, f.svc.ChangeStatus(context.Background(), f.sc, f.ao.AccountID, f.ao.ID, model.AutoOptimizeStatusDryrun, false))
	assert.Equal(t, model.AutoOptimizeStatusDryrun, f.saved.Status)
	assert.False(t, f.saved.Attributes.DryRun)
	f.assertConflictChecked(t, false)
}

// A live rule may hold a waiting approval, which only Edit cancels on the way to Dry Run.
func TestChangeStatus_DryRunRefusedOnLiveRule(t *testing.T) {
	f := newDryRunFixture(model.AutoOptimizeStatusActive, false)
	err := f.svc.ChangeStatus(context.Background(), f.sc, f.ao.AccountID, f.ao.ID, model.AutoOptimizeStatusDryrun, false)
	require.Error(t, err)
	assert.Equal(t, http.StatusBadRequest, approvalErrCode(t, err))
	assert.Nil(t, f.saved)
}

func TestUpdate_ConflictCheckOnlyWhenRuleEndsLive(t *testing.T) {
	cases := []struct {
		name   string
		status model.AutoOptimizeStatus
		dryRun bool
		want   bool
	}{
		{"disabled stays off", model.AutoOptimizeStatusDisabled, false, false},
		{"dry run stays dry run", model.AutoOptimizeStatusDryrun, true, false},
		{"live moves to dry run", model.AutoOptimizeStatusActive, true, false},
		{"dry run goes live", model.AutoOptimizeStatusDryrun, false, true},
		{"live stays live", model.AutoOptimizeStatusActive, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newDryRunFixture(c.status, false)
			f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil).Maybe()
			f.update(t, c.dryRun)
			f.assertConflictChecked(t, c.want)
		})
	}
}

func TestCreate_ConflictCheckOnlyWhenRuleStartsLive(t *testing.T) {
	for _, dryRun := range []bool{true, false} {
		f := newDryRunFixture(model.AutoOptimizeStatusActive, false)
		f.expectConflictCheck().Maybe()
		f.repo.On("SaveResourceFilters", mock.Anything, mock.Anything).Return(nil)
		_, err := f.svc.CreateAutoOptimize(context.Background(), f.sc, f.ao.AccountID, model.AutoOptimizeRequestModel{
			Category: f.ao.Category,
			DryRun:   dryRun,
			Schedule: model.ScheduleConfig{Frequency: "0 * * * *"},
		})
		require.NoError(t, err)
		f.assertConflictChecked(t, !dryRun)
	}
}

// Every fixture rule stores require_approval true, so a Dry Run one here is what
// an earlier save left behind.
func TestUpdate_DryRunSaveClearsApproval(t *testing.T) {
	on := true
	cases := []struct {
		name       string
		status     model.AutoOptimizeStatus
		remembered bool
		approval   *bool
	}{
		{"live to dry run", model.AutoOptimizeStatusActive, false, nil},
		{"live to dry run, request still on", model.AutoOptimizeStatusActive, false, &on},
		{"stale dry run stays dry run", model.AutoOptimizeStatusDryrun, false, nil},
		{"dry run, request on", model.AutoOptimizeStatusDryrun, false, &on},
		{"disabled rule turned to dry run", model.AutoOptimizeStatusDisabled, false, nil},
		{"stale disabled rule remembering dry run", model.AutoOptimizeStatusDisabled, true, nil},
		{"disabled rule remembering dry run, request on", model.AutoOptimizeStatusDisabled, true, &on},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newDryRunFixture(c.status, c.remembered)
			f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil).Maybe()
			f.updateApproval(t, true, c.approval)
			assert.True(t, f.saved.IsDryRun())
			assert.False(t, f.saved.Attributes.RequireApproval)
		})
	}
}

func TestUpdate_LeavingDryRunKeepsOnlyWhatTheFormSent(t *testing.T) {
	on, off := true, false
	cases := []struct {
		name       string
		status     model.AutoOptimizeStatus
		remembered bool
		approval   *bool
		want       bool
	}{
		{"stale rule goes live, field omitted", model.AutoOptimizeStatusDryrun, false, nil, false},
		{"stale rule goes live, form showed off", model.AutoOptimizeStatusDryrun, false, &off, false},
		{"goes live with approval turned on", model.AutoOptimizeStatusDryrun, false, &on, true},
		{"stale disabled rule leaves dry run, field omitted", model.AutoOptimizeStatusDisabled, true, nil, false},
		{"disabled rule leaves dry run with approval turned on", model.AutoOptimizeStatusDisabled, true, &on, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newDryRunFixture(c.status, c.remembered)
			f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil).Maybe()
			f.updateApproval(t, false, c.approval)
			assert.False(t, f.saved.IsDryRun())
			assert.Equal(t, c.want, f.saved.Attributes.RequireApproval)
		})
	}
}

func TestUpdate_LiveRuleKeepsApprovalWhenOmitted(t *testing.T) {
	for _, status := range []model.AutoOptimizeStatus{model.AutoOptimizeStatusActive, model.AutoOptimizeStatusDisabled} {
		f := newDryRunFixture(status, false)
		f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil).Maybe()
		f.update(t, false)
		assert.True(t, f.saved.Attributes.RequireApproval, status)
	}
}

func TestChangeStatus_DropsApprovalKeptThroughDryRun(t *testing.T) {
	cases := []struct {
		name       string
		status     model.AutoOptimizeStatus
		remembered bool
		to         model.AutoOptimizeStatus
		goLive     bool
		want       model.AutoOptimizeStatus
	}{
		{"go live", model.AutoOptimizeStatusDryrun, false, model.AutoOptimizeStatusActive, true, model.AutoOptimizeStatusActive},
		{"enable live from a remembered dry run", model.AutoOptimizeStatusDisabled, true, model.AutoOptimizeStatusActive, true, model.AutoOptimizeStatusActive},
		{"enable resumes a remembered dry run", model.AutoOptimizeStatusDisabled, true, model.AutoOptimizeStatusActive, false, model.AutoOptimizeStatusDryrun},
		{"enable a live rule in dry run", model.AutoOptimizeStatusDisabled, false, model.AutoOptimizeStatusDryrun, false, model.AutoOptimizeStatusDryrun},
		{"disable a dry run", model.AutoOptimizeStatusDryrun, false, model.AutoOptimizeStatusDisabled, false, model.AutoOptimizeStatusDisabled},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newDryRunFixture(c.status, c.remembered)
			f.changeStatus(t, c.to, c.goLive)
			assert.Equal(t, c.want, f.saved.Status)
			assert.False(t, f.saved.Attributes.RequireApproval)
		})
	}
}

func TestChangeStatus_LiveRuleKeepsApproval(t *testing.T) {
	cases := []struct {
		name   string
		status model.AutoOptimizeStatus
		to     model.AutoOptimizeStatus
		goLive bool
	}{
		{"enable live", model.AutoOptimizeStatusDisabled, model.AutoOptimizeStatusActive, true},
		{"disable", model.AutoOptimizeStatusActive, model.AutoOptimizeStatusDisabled, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newDryRunFixture(c.status, false)
			f.changeStatus(t, c.to, c.goLive)
			assert.Equal(t, c.to, f.saved.Status)
			assert.True(t, f.saved.Attributes.RequireApproval)
		})
	}
}

func TestCreate_DryRunStoresNoApproval(t *testing.T) {
	on := true
	for _, dryRun := range []bool{true, false} {
		f := newDryRunFixture(model.AutoOptimizeStatusActive, false)
		f.expectConflictCheck().Maybe()
		f.repo.On("SaveResourceFilters", mock.Anything, mock.Anything).Return(nil)
		_, err := f.svc.CreateAutoOptimize(context.Background(), f.sc, f.ao.AccountID, model.AutoOptimizeRequestModel{
			Category:        f.ao.Category,
			DryRun:          dryRun,
			RequireApproval: &on,
			Schedule:        model.ScheduleConfig{Frequency: "0 * * * *"},
		})
		require.NoError(t, err)
		assert.Equal(t, !dryRun, f.saved.Attributes.RequireApproval)
	}
}

func TestRun_ParksOnlyWhenApprovalWasShownOn(t *testing.T) {
	on := true
	cases := []struct {
		name       string
		status     model.AutoOptimizeStatus
		remembered bool
		act        func(t *testing.T, f *dryRunFixture)
		want       bool
	}{
		{"go live on a stale rule", model.AutoOptimizeStatusDryrun, false, func(t *testing.T, f *dryRunFixture) {
			f.changeStatus(t, model.AutoOptimizeStatusActive, true)
		}, false},
		{"enable live on a stale disabled rule", model.AutoOptimizeStatusDisabled, true, func(t *testing.T, f *dryRunFixture) {
			f.changeStatus(t, model.AutoOptimizeStatusActive, true)
		}, false},
		{"edit a stale rule live", model.AutoOptimizeStatusDryrun, false, func(t *testing.T, f *dryRunFixture) {
			f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil)
			f.update(t, false)
		}, false},
		{"edit a rule live with approval turned on", model.AutoOptimizeStatusDryrun, false, func(t *testing.T, f *dryRunFixture) {
			f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil)
			f.updateApproval(t, false, &on)
		}, true},
		{"enable a disabled live rule", model.AutoOptimizeStatusDisabled, false, func(t *testing.T, f *dryRunFixture) {
			f.changeStatus(t, model.AutoOptimizeStatusActive, true)
		}, true},
		{"edit a live rule", model.AutoOptimizeStatusActive, false, func(t *testing.T, f *dryRunFixture) {
			f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil)
			f.update(t, false)
		}, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newDryRunFixture(c.status, c.remembered)
			c.act(t, f)
			require.Equal(t, model.AutoOptimizeStatusActive, f.saved.Status)
			assert.Equal(t, c.want, runParks(t, *f.saved))
		})
	}
}

func TestConflictingRule(t *testing.T) {
	name := "other-rule"
	created := time.Date(2026, 11, 3, 14, 26, 0, 0, time.UTC)
	assert.Equal(t, `"other-rule" (created 3 Nov 2026)`, conflictingRule(&model.AutoOptimize{Name: &name, CreationDate: created}))
	assert.Equal(t, `"Unnamed rule" (created 3 Nov 2026)`, conflictingRule(&model.AutoOptimize{CreationDate: created}))
}

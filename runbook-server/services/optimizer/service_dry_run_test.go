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

func (f *dryRunFixture) expectConflictCheck() {
	f.repo.On("GetAutoOptimizeIdsByFilter", mock.Anything, f.ao.AccountID, f.ao.TenantID, mock.Anything, mock.Anything).Return([]uuid.UUID{}, nil)
}

func (f *dryRunFixture) update(t *testing.T, dryRun bool) {
	t.Helper()
	f.repo.On("CancelPendingAutoOptimizeApprovals", mock.Anything, f.ao.ID, mock.Anything, mock.Anything).Return([]model.AutoOptimizeApproval{}, nil).Maybe()
	f.repo.On("DeleteResourceFilters", mock.Anything, f.ao.ID).Return(nil)
	f.repo.On("SaveResourceFilters", mock.Anything, mock.Anything).Return(nil)
	f.handle.On("Update", mock.Anything, mock.Anything).Return(nil)
	f.expectConflictCheck()
	_, err := f.svc.UpdateAutoOptimize(context.Background(), f.sc, f.ao.AccountID, model.AutoOptimizeRequestModel{
		ID:       &f.ao.ID,
		Category: f.ao.Category,
		DryRun:   dryRun,
	})
	require.NoError(t, err)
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
			require.NoError(t, f.svc.ChangeStatus(context.Background(), f.sc, f.ao.AccountID, f.ao.ID, model.AutoOptimizeStatusDisabled))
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
			require.NoError(t, f.svc.ChangeStatus(context.Background(), f.sc, f.ao.AccountID, f.ao.ID, model.AutoOptimizeStatusActive))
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
	require.NoError(t, f.svc.ChangeStatus(context.Background(), f.sc, f.ao.AccountID, f.ao.ID, model.AutoOptimizeStatusActive))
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

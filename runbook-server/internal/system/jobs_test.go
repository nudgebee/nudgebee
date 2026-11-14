package system

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/mocks"
)

func withJobs(t *testing.T, js ...Job) {
	t.Helper()
	jobsMu.Lock()
	saved := jobs
	jobs = map[string]Job{}
	jobsMu.Unlock()
	for _, j := range js {
		RegisterJob(j)
	}
	t.Cleanup(func() { jobsMu.Lock(); jobs = saved; jobsMu.Unlock() })
}

// A registered job gets a schedule that runs it on the system queue.
func TestEnsureSchedulesCreatesARegisteredJobsSchedule(t *testing.T) {
	withJobs(t, Job{Name: "bee-stale-runs", Cron: "*/5 * * * *", Timeout: time.Minute})
	var action *client.ScheduleWorkflowAction
	job := &mocks.ScheduleHandle{}
	job.On("Describe", mock.Anything).Return(&client.ScheduleDescription{}, nil)
	job.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		upd, err := args.Get(1).(client.ScheduleUpdateOptions).DoUpdate(client.ScheduleUpdateInput{Description: client.ScheduleDescription{
			Schedule: client.Schedule{Policy: &client.SchedulePolicies{}},
		}})
		if err != nil {
			t.Fatalf("DoUpdate: %v", err)
		}
		action = upd.Schedule.Action.(*client.ScheduleWorkflowAction)
	}).Return(nil)
	other := &mocks.ScheduleHandle{}
	other.On("Describe", mock.Anything).Return(&client.ScheduleDescription{}, nil)
	other.On("Update", mock.Anything, mock.Anything).Return(nil)
	schedules := &mocks.ScheduleClient{}
	schedules.On("GetHandle", mock.Anything, "system-job-bee-stale-runs").Return(job)
	schedules.On("GetHandle", mock.Anything, "system-state-cleanup").Return(other)
	tc := &mocks.Client{}
	tc.On("ScheduleClient").Return(schedules)

	m := NewSystemJobManager(tc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	assert.NoError(t, m.EnsureSchedules(context.Background(), nil))

	if assert.NotNil(t, action) {
		assert.Equal(t, "system-job-bee-stale-runs-run", action.ID)
		assert.Equal(t, SystemTaskQueue, action.TaskQueue)
		assert.Equal(t, []any{"bee-stale-runs", time.Minute}, action.Args)
	}
}

// A job schedule whose job is no longer registered is deleted; a registered one is kept.
func TestDeleteRetiredJobSchedules(t *testing.T) {
	withJobs(t, Job{Name: "bee-stale-runs", Cron: "*/5 * * * *"})
	retired := &mocks.ScheduleHandle{}
	retired.On("Delete", mock.Anything).Return(nil).Once()
	schedules := &mocks.ScheduleClient{}
	schedules.On("List", mock.Anything, mock.Anything).Return(&scheduleEntries{entries: []*client.ScheduleListEntry{
		{ID: "system-job-bee-stale-runs"},
		{ID: "system-job-old"},
		{ID: "cron-slo-execute"},
	}}, nil)
	schedules.On("GetHandle", mock.Anything, "system-job-old").Return(retired)
	tc := &mocks.Client{}
	tc.On("ScheduleClient").Return(schedules)

	m := NewSystemJobManager(tc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.deleteRetiredCronSchedules(context.Background(), []CronTrigger{{Name: "SLO Execute"}})

	retired.AssertExpectations(t)
	schedules.AssertNumberOfCalls(t, "GetHandle", 1)
}

func TestSystemJobActivityRunsTheNamedJob(t *testing.T) {
	withJobs(t, Job{Name: "count", Run: func(context.Context) (int, error) { return 3, nil }})
	a := &SystemActivities{}
	n, err := a.SystemJobActivity(context.Background(), "count")
	assert.NoError(t, err)
	assert.Equal(t, 3, n)
	_, err = a.SystemJobActivity(context.Background(), "gone")
	assert.Error(t, err)
}

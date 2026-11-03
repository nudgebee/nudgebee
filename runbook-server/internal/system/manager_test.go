package system

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/mock"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
	"go.temporal.io/sdk/mocks"
)

type scheduleEntries struct {
	entries []*client.ScheduleListEntry
}

func (s *scheduleEntries) HasNext() bool { return len(s.entries) > 0 }

func (s *scheduleEntries) Next() (*client.ScheduleListEntry, error) {
	e := s.entries[0]
	s.entries = s.entries[1:]
	return e, nil
}

// Only cron schedules that no longer have a trigger are deleted; schedules
// outside the cron namespace and current triggers are left alone.
func TestDeleteRetiredCronSchedules(t *testing.T) {
	retired := &mocks.ScheduleHandle{}
	retired.On("Delete", mock.Anything).Return(nil).Once()
	gone := &mocks.ScheduleHandle{}
	gone.On("Delete", mock.Anything).Return(serviceerror.NewNotFound("gone")).Once()

	schedules := &mocks.ScheduleClient{}
	schedules.On("List", mock.Anything, mock.Anything).Return(&scheduleEntries{entries: []*client.ScheduleListEntry{
		{ID: "cron-slo-execute"},
		{ID: "cron-old-refresh"},
		{ID: "cron-already-gone"},
		{ID: "auto_optimize_123"},
		{ID: "system-state-cleanup"},
	}}, nil)
	schedules.On("GetHandle", mock.Anything, "cron-old-refresh").Return(retired)
	schedules.On("GetHandle", mock.Anything, "cron-already-gone").Return(gone)
	tc := &mocks.Client{}
	tc.On("ScheduleClient").Return(schedules)

	m := NewSystemJobManager(tc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	m.deleteRetiredCronSchedules(context.Background(), []CronTrigger{{Name: "SLO Execute"}})

	retired.AssertExpectations(t)
	gone.AssertExpectations(t)
	schedules.AssertNumberOfCalls(t, "GetHandle", 2)
}

// A schedule that fails to sync must not stop the ones after it, and the
// failure is still reported so the caller can retry.
func TestEnsureSchedulesContinuesPastFailure(t *testing.T) {
	ok := &mocks.ScheduleHandle{}
	ok.On("Describe", mock.Anything).Return(&client.ScheduleDescription{}, nil)
	ok.On("Update", mock.Anything, mock.Anything).Return(nil)
	wedged := &mocks.ScheduleHandle{}
	wedged.On("Describe", mock.Anything).Return(nil, context.DeadlineExceeded)

	schedules := &mocks.ScheduleClient{}
	schedules.On("GetHandle", mock.Anything, "system-state-cleanup").Return(ok)
	schedules.On("GetHandle", mock.Anything, "cron-slo-execute").Return(wedged)
	schedules.On("GetHandle", mock.Anything, "cron-insight-refresh").Return(ok)
	schedules.On("List", mock.Anything, mock.Anything).Return(&scheduleEntries{}, nil)
	tc := &mocks.Client{}
	tc.On("ScheduleClient").Return(schedules)

	m := NewSystemJobManager(tc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	err := m.EnsureSchedules(context.Background(), []CronTrigger{
		{Name: "SLO Execute", Schedule: "0 * * * *"},
		{Name: "Insight Refresh", Schedule: "0 * * * *"},
	})

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected the wedged schedule's error, got %v", err)
	}
	ok.AssertNumberOfCalls(t, "Update", 2)
}

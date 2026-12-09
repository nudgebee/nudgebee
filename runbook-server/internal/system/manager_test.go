package system

import (
	"context"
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

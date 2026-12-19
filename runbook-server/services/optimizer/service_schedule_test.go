package optimizer

import (
	"context"
	"strings"
	"testing"
	"time"

	"nudgebee/runbook/internal/model"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"go.temporal.io/sdk/client"
)

// storedSchedule behaves as a Temporal server does with a spec: each cron it
// receives becomes a calendar entry (an interval for @every) added to the entries
// sent with it, and a read returns those entries but never the cron itself.
type storedSchedule struct {
	spec client.ScheduleSpec
}

func (s *storedSchedule) store(spec client.ScheduleSpec) {
	for _, cron := range spec.CronExpressions {
		if every, ok := strings.CutPrefix(cron, "@every "); ok {
			d, _ := time.ParseDuration(every)
			spec.Intervals = append(spec.Intervals, client.ScheduleIntervalSpec{Every: d})
			continue
		}
		spec.Calendars = append(spec.Calendars, client.ScheduleCalendarSpec{Comment: cron})
	}
	spec.CronExpressions = nil
	s.spec = spec
}

func (s *storedSchedule) update(t *testing.T, args mock.Arguments) {
	t.Helper()
	readBack := s.spec
	updated, err := args.Get(1).(client.ScheduleUpdateOptions).DoUpdate(client.ScheduleUpdateInput{
		Description: client.ScheduleDescription{Schedule: client.Schedule{Spec: &readBack, Action: &client.ScheduleWorkflowAction{}}},
	})
	require.NoError(t, err)
	s.store(*updated.Schedule.Spec)
}

func (s *storedSchedule) crons() []string {
	var crons []string
	for _, c := range s.spec.Calendars {
		crons = append(crons, c.Comment)
	}
	return crons
}

func TestUpdateAutoOptimize_ScheduleHoldsOnlyTheCurrentEntry(t *testing.T) {
	const twoMin, nightly, hourly = "*/2 * * * *", "0 3 * * *", "@every 1h"
	five := func(frequency string) []string {
		return []string{frequency, frequency, frequency, frequency, frequency}
	}

	cases := []struct {
		name          string
		saved         string
		stored        []string
		saves         []string
		wantCalendars []string
		wantIntervals int
	}{
		{name: "unchanged schedule saved five times", saved: twoMin, stored: []string{twoMin}, saves: five(twoMin), wantCalendars: []string{twoMin}},
		{name: "request omits the schedule five times", saved: twoMin, stored: []string{twoMin}, saves: five(""), wantCalendars: []string{twoMin}},
		{name: "interval schedule saved five times", saved: hourly, stored: []string{hourly}, saves: five(hourly), wantIntervals: 1},
		{name: "changed schedule drops the old times", saved: twoMin, stored: []string{twoMin}, saves: []string{nightly}, wantCalendars: []string{nightly}},
		{name: "interval changed to cron drops the old times", saved: hourly, stored: []string{hourly}, saves: []string{nightly}, wantCalendars: []string{nightly}},
		{name: "existing duplicates are cleaned on the next save", saved: twoMin, stored: []string{twoMin, twoMin, twoMin, twoMin}, saves: []string{twoMin}, wantCalendars: []string{twoMin}},
		{name: "entries left by an earlier change are cleaned on the next save", saved: nightly, stored: []string{hourly, twoMin, twoMin, nightly}, saves: []string{nightly}, wantCalendars: []string{nightly}},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newDryRunFixture(model.AutoOptimizeStatusActive, false)
			f.ao.ScheduleTime = c.saved
			schedule := &storedSchedule{}
			for _, cron := range c.stored {
				schedule.spec.CronExpressions = []string{cron}
				schedule.store(schedule.spec)
			}

			f.repo.On("CancelPendingAutoOptimizeApprovals", mock.Anything, f.ao.ID, mock.Anything, mock.Anything).Return([]model.AutoOptimizeApproval{}, nil).Maybe()
			f.repo.On("DeleteResourceFilters", mock.Anything, f.ao.ID).Return(nil)
			f.repo.On("SaveResourceFilters", mock.Anything, mock.Anything).Return(nil)
			f.repo.On("GetAutoOptimizeIdsByFilter", mock.Anything, f.ao.AccountID, f.ao.TenantID, mock.Anything, mock.Anything).Return([]uuid.UUID{}, nil)
			f.handle.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) { schedule.update(t, args) }).Return(nil)
			f.handle.On("Unpause", mock.Anything, mock.Anything).Return(nil)

			for _, frequency := range c.saves {
				_, err := f.svc.UpdateAutoOptimize(context.Background(), f.sc, f.ao.AccountID, model.AutoOptimizeRequestModel{
					ID:       &f.ao.ID,
					Category: f.ao.Category,
					Schedule: model.ScheduleConfig{Frequency: frequency},
				})
				require.NoError(t, err)
			}

			assert.Equal(t, c.wantCalendars, schedule.crons())
			assert.Len(t, schedule.spec.Intervals, c.wantIntervals)
		})
	}
}

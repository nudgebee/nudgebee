package system

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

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

func TestScheduleIntervalAndJitter(t *testing.T) {
	cases := []struct {
		expr     string
		interval time.Duration
		jitter   time.Duration
	}{
		{"* * * * *", time.Minute, 6 * time.Second},
		{"*/5 * * * *", 5 * time.Minute, 30 * time.Second},
		{"5-59/10 * * * *", 10 * time.Minute, time.Minute},
		{"0 * * * *", time.Hour, 5 * time.Minute},
		{"0 */6 * * *", 6 * time.Hour, 5 * time.Minute},
		{"0 0 * * *", 24 * time.Hour, 5 * time.Minute},
		{"0 0 * * 6", 7 * 24 * time.Hour, 5 * time.Minute},
		{"0 0 31 2 *", 0, 0}, // never fires
		{"not a cron", 0, 0},
	}
	for _, c := range cases {
		if got := scheduleInterval(c.expr); got != c.interval {
			t.Errorf("scheduleInterval(%q) = %v, want %v", c.expr, got, c.interval)
		}
		if got := scheduleJitter(c.expr); got != c.jitter {
			t.Errorf("scheduleJitter(%q) = %v, want %v", c.expr, got, c.jitter)
		}
	}
}

// Every shipped trigger must get jitter and a bounded catch-up window; one that
// failed to parse here would silently fall back to Temporal's one-year catch-up.
func TestEveryCronTriggerGetsJitterAndCatchup(t *testing.T) {
	triggers, err := LoadCronTriggers()
	if err != nil {
		t.Fatalf("LoadCronTriggers: %v", err)
	}
	for _, trigger := range triggers {
		if scheduleInterval(trigger.Schedule) == 0 {
			t.Errorf("trigger %q: schedule %q has no interval", trigger.Name, trigger.Schedule)
		}
	}
}

// A new schedule is created with jitter, and a trigger without a tolerance gets
// one interval of catch-up instead of the server's one-year default; an explicit
// tolerance still wins.
func TestEnsureSchedulesSetsJitterAndCatchup(t *testing.T) {
	notFound := &mocks.ScheduleHandle{}
	notFound.On("Describe", mock.Anything).Return(nil, serviceerror.NewNotFound("missing"))

	var created []client.ScheduleOptions
	schedules := &mocks.ScheduleClient{}
	schedules.On("GetHandle", mock.Anything, mock.Anything).Return(notFound)
	schedules.On("Create", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
		created = append(created, args.Get(1).(client.ScheduleOptions))
	}).Return(nil, nil)
	schedules.On("List", mock.Anything, mock.Anything).Return(&scheduleEntries{}, nil)
	tc := &mocks.Client{}
	tc.On("ScheduleClient").Return(schedules)

	m := NewSystemJobManager(tc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := m.EnsureSchedules(context.Background(), []CronTrigger{
		{Name: "Hourly", Schedule: "0 * * * *"},
		{Name: "Tolerant", Schedule: "0 * * * *", RetryConf: &CronRetryConf{ToleranceSeconds: 21600}},
	}); err != nil {
		t.Fatalf("EnsureSchedules: %v", err)
	}

	want := map[string]struct{ jitter, catchup time.Duration }{
		"system-state-cleanup": {90 * time.Second, 15 * time.Minute},
		"cron-hourly":          {5 * time.Minute, time.Hour},
		"cron-tolerant":        {5 * time.Minute, 6 * time.Hour},
	}
	if len(created) != len(want) {
		t.Fatalf("created %d schedules, want %d", len(created), len(want))
	}
	for _, opts := range created {
		w := want[opts.ID]
		if opts.Spec.Jitter != w.jitter || opts.CatchupWindow != w.catchup {
			t.Errorf("%s: jitter=%v catchup=%v, want jitter=%v catchup=%v",
				opts.ID, opts.Spec.Jitter, opts.CatchupWindow, w.jitter, w.catchup)
		}
	}
}

// Existing schedules go through Update; it must apply the same jitter and
// catch-up, replacing the server's one-year default.
func TestEnsureSchedulesUpdateSetsJitterAndCatchup(t *testing.T) {
	updated := map[string]*client.Schedule{}
	handle := func(id string) *mocks.ScheduleHandle {
		h := &mocks.ScheduleHandle{}
		h.On("Describe", mock.Anything).Return(&client.ScheduleDescription{}, nil)
		h.On("Update", mock.Anything, mock.Anything).Run(func(args mock.Arguments) {
			opts := args.Get(1).(client.ScheduleUpdateOptions)
			res, err := opts.DoUpdate(client.ScheduleUpdateInput{Description: client.ScheduleDescription{
				Schedule: client.Schedule{Policy: &client.SchedulePolicies{CatchupWindow: 365 * 24 * time.Hour}},
			}})
			if err != nil {
				t.Fatalf("DoUpdate: %v", err)
			}
			updated[id] = res.Schedule
		}).Return(nil)
		return h
	}

	schedules := &mocks.ScheduleClient{}
	schedules.On("GetHandle", mock.Anything, "system-state-cleanup").Return(handle("system-state-cleanup"))
	schedules.On("GetHandle", mock.Anything, "cron-hourly").Return(handle("cron-hourly"))
	schedules.On("List", mock.Anything, mock.Anything).Return(&scheduleEntries{}, nil)
	tc := &mocks.Client{}
	tc.On("ScheduleClient").Return(schedules)

	m := NewSystemJobManager(tc, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err := m.EnsureSchedules(context.Background(), []CronTrigger{{Name: "Hourly", Schedule: "0 * * * *"}}); err != nil {
		t.Fatalf("EnsureSchedules: %v", err)
	}

	got := updated["cron-hourly"]
	if got == nil {
		t.Fatal("cron-hourly was not updated")
	}
	if got.Spec.Jitter != 5*time.Minute || got.Policy.CatchupWindow != time.Hour {
		t.Errorf("jitter=%v catchup=%v, want 5m and 1h", got.Spec.Jitter, got.Policy.CatchupWindow)
	}
}

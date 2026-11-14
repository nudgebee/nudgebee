package system

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/robfig/cron"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

const (
	SystemTaskQueue = "runbook-system-tasks"
)

type SystemJobManager struct {
	client client.Client
	logger *slog.Logger
}

func NewSystemJobManager(c client.Client, logger *slog.Logger) *SystemJobManager {
	return &SystemJobManager{
		client: c,
		logger: logger,
	}
}

// EnsureSchedules makes sure all required system schedules exist and are up to date.
// It registers both hardcoded system schedules and cron triggers loaded from YAML.
// A schedule that fails does not stop the others: one wedged schedule on the
// Temporal side would otherwise block every schedule listed after it. The
// failures come back joined, so the caller can retry the pass.
func (m *SystemJobManager) EnsureSchedules(ctx context.Context, cronTriggers []CronTrigger) error {
	m.logger.Info("Ensuring system schedules are up to date...")
	var errs []error

	// System cleanup schedule (hardcoded — internal to runbook-server)
	if err := m.ensureSchedule(ctx, scheduleConfig{
		scheduleID:    "system-state-cleanup",
		workflowID:    "system-state-cleanup-run",
		workflow:      SystemCleanupWorkflow,
		cron:          "*/15 * * * *",
		taskQueue:     SystemTaskQueue,
		catchupWindow: scheduleInterval("*/15 * * * *"),
	}); err != nil {
		m.logger.Warn("failed to ensure schedule", "scheduleID", "system-state-cleanup", "error", err)
		errs = append(errs, err)
	}

	// Jobs registered by extensions
	for _, j := range registeredJobs() {
		scheduleID := jobScheduleID(j.Name)
		if err := m.ensureSchedule(ctx, scheduleConfig{
			scheduleID:    scheduleID,
			workflowID:    scheduleID + "-run",
			workflow:      SystemJobWorkflow,
			workflowArgs:  []any{j.Name, j.Timeout},
			cron:          j.Cron,
			taskQueue:     SystemTaskQueue,
			catchupWindow: scheduleInterval(j.Cron),
		}); err != nil {
			m.logger.Warn("failed to ensure schedule", "scheduleID", scheduleID, "error", err)
			errs = append(errs, err)
		}
	}

	// Cron triggers from YAML config
	for _, trigger := range cronTriggers {
		scheduleID := cronScheduleID(trigger.Name)
		workflowID := cronWorkflowID(trigger.Name)

		timeoutSeconds := 600 // default 10 min
		numRetries := 0
		retryIntervalSeconds := 0
		// Without an explicit tolerance, catch up at most one missed run: Temporal's
		// own default (one year) replays every run missed during an outage.
		catchupWindow := scheduleInterval(trigger.Schedule)
		if trigger.RetryConf != nil {
			if trigger.RetryConf.TimeoutSeconds > 0 {
				timeoutSeconds = trigger.RetryConf.TimeoutSeconds
			}
			numRetries = trigger.RetryConf.NumRetries
			retryIntervalSeconds = trigger.RetryConf.RetryIntervalSeconds
			if trigger.RetryConf.ToleranceSeconds > 0 {
				catchupWindow = time.Duration(trigger.RetryConf.ToleranceSeconds) * time.Second
			}
		}

		input := CronWebhookWorkflowInput{
			Name:                 trigger.Name,
			Webhook:              trigger.Webhook,
			Payload:              trigger.Payload,
			Headers:              trigger.Headers,
			TimeoutSeconds:       timeoutSeconds,
			NumRetries:           numRetries,
			RetryIntervalSeconds: retryIntervalSeconds,
		}

		if err := m.ensureSchedule(ctx, scheduleConfig{
			scheduleID:    scheduleID,
			workflowID:    workflowID,
			workflow:      CronWebhookWorkflow,
			workflowArgs:  []any{input},
			cron:          trigger.Schedule,
			taskQueue:     SystemTaskQueue,
			catchupWindow: catchupWindow,
		}); err != nil {
			m.logger.Warn("failed to ensure schedule", "scheduleID", scheduleID, "error", err)
			errs = append(errs, err)
			continue
		}
		m.logger.Info("Registered cron trigger", "name", trigger.Name, "schedule", trigger.Schedule, "webhook", trigger.Webhook)
	}

	if len(cronTriggers) > 0 {
		m.deleteRetiredCronSchedules(ctx, cronTriggers)
	}

	return errors.Join(errs...)
}

// deleteRetiredCronSchedules deletes cron schedules whose trigger is no longer
// in cron_triggers.yaml, and job schedules whose job is no longer registered.
// Ensuring only creates and updates, so a trigger that is
// removed or renamed would otherwise keep firing its old webhook forever.
// Failures are logged, not returned: a leftover schedule is noise, a pod that
// cannot boot is an outage.
func (m *SystemJobManager) deleteRetiredCronSchedules(ctx context.Context, cronTriggers []CronTrigger) {
	wanted := make(map[string]struct{}, len(cronTriggers))
	for _, trigger := range cronTriggers {
		wanted[cronScheduleID(trigger.Name)] = struct{}{}
	}
	for _, j := range registeredJobs() {
		wanted[jobScheduleID(j.Name)] = struct{}{}
	}

	scheduleClient := m.client.ScheduleClient()
	iter, err := scheduleClient.List(ctx, client.ScheduleListOptions{PageSize: 1000})
	if err != nil {
		m.logger.Warn("failed to list schedules, skipping retired cron cleanup", "error", err)
		return
	}
	for iter.HasNext() {
		if ctx.Err() != nil {
			m.logger.Warn("retired cron cleanup interrupted", "error", ctx.Err())
			return
		}
		entry, err := iter.Next()
		if err != nil {
			m.logger.Warn("failed to list schedules, skipping retired cron cleanup", "error", err)
			return
		}
		if !strings.HasPrefix(entry.ID, cronSchedulePrefix) && !strings.HasPrefix(entry.ID, jobSchedulePrefix) {
			continue
		}
		if _, ok := wanted[entry.ID]; ok {
			continue
		}
		err = scheduleClient.GetHandle(ctx, entry.ID).Delete(ctx)
		var notFound *serviceerror.NotFound
		if err != nil && !errors.As(err, &notFound) {
			m.logger.Warn("failed to delete retired cron schedule", "scheduleID", entry.ID, "error", err)
			continue
		}
		m.logger.Info("Deleted retired cron schedule", "scheduleID", entry.ID)
	}
}

type scheduleConfig struct {
	scheduleID    string
	workflowID    string
	workflow      any
	workflowArgs  []any
	cron          string
	taskQueue     string
	catchupWindow time.Duration
}

func (m *SystemJobManager) ensureSchedule(ctx context.Context, cfg scheduleConfig) error {
	scheduleClient := m.client.ScheduleClient()

	action := &client.ScheduleWorkflowAction{
		ID:        cfg.workflowID,
		Workflow:  cfg.workflow,
		Args:      cfg.workflowArgs,
		TaskQueue: cfg.taskQueue,
	}

	spec := client.ScheduleSpec{
		CronExpressions: []string{cfg.cron},
		Jitter:          scheduleJitter(cfg.cron),
	}

	handle := scheduleClient.GetHandle(ctx, cfg.scheduleID)

	updateSchedule := func() error {
		m.logger.Info("Updating existing schedule", "scheduleID", cfg.scheduleID)
		err := handle.Update(ctx, client.ScheduleUpdateOptions{
			DoUpdate: func(input client.ScheduleUpdateInput) (*client.ScheduleUpdate, error) {
				input.Description.Schedule.Spec = &spec
				input.Description.Schedule.Action = action
				if cfg.catchupWindow > 0 {
					input.Description.Schedule.Policy.CatchupWindow = cfg.catchupWindow
				}
				return &client.ScheduleUpdate{
					Schedule: &input.Description.Schedule,
				}, nil
			},
		})
		if err != nil {
			return fmt.Errorf("failed to update schedule %s: %w", cfg.scheduleID, err)
		}
		return nil
	}

	_, err := handle.Describe(ctx)
	if err == nil {
		return updateSchedule()
	}

	var notFound *serviceerror.NotFound
	if !errors.As(err, &notFound) {
		return fmt.Errorf("failed to describe schedule %s: %w", cfg.scheduleID, err)
	}

	m.logger.Info("Creating schedule", "scheduleID", cfg.scheduleID)
	_, err = scheduleClient.Create(ctx, client.ScheduleOptions{
		ID:            cfg.scheduleID,
		Spec:          spec,
		Action:        action,
		CatchupWindow: cfg.catchupWindow,
	})
	if err != nil {
		var alreadyExists *serviceerror.AlreadyExists
		if errors.As(err, &alreadyExists) {
			return updateSchedule()
		}
		return fmt.Errorf("failed to create schedule %s: %w", cfg.scheduleID, err)
	}

	return nil
}

const cronSchedulePrefix = "cron-"

// cronScheduleID converts a trigger name like "SLO Execute" to "cron-slo-execute".
func cronScheduleID(name string) string {
	return cronSchedulePrefix + strings.ToLower(strings.ReplaceAll(strings.TrimSpace(name), " ", "-"))
}

// cronWorkflowID converts a trigger name to a workflow run ID.
func cronWorkflowID(name string) string {
	return cronScheduleID(name) + "-run"
}

const maxScheduleJitter = 5 * time.Minute

// scheduleJitter spreads schedules that share a start minute (dozens fire at :00)
// by delaying each run a random amount: a tenth of the interval, at most
// maxScheduleJitter, so a */5 job still runs roughly every five minutes.
func scheduleJitter(expr string) time.Duration {
	return min(scheduleInterval(expr)/10, maxScheduleJitter)
}

// scheduleInterval returns the shortest gap between consecutive runs of a cron
// expression, or 0 if it cannot be parsed (Temporal then reports the bad
// expression itself). A fixed anchor keeps the result deterministic.
func scheduleInterval(expr string) time.Duration {
	sched, err := cron.ParseStandard(expr)
	if err != nil {
		return 0
	}
	// Next returns the zero time when nothing fires within its search horizon
	// (e.g. "0 0 29 2 *"); stop there rather than produce a negative gap.
	prev := sched.Next(time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC))
	var shortest time.Duration
	for range 64 {
		next := sched.Next(prev)
		if prev.IsZero() || next.IsZero() {
			break
		}
		if gap := next.Sub(prev); shortest == 0 || gap < shortest {
			shortest = gap
		}
		prev = next
	}
	return shortest
}

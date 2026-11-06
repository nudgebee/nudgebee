package events

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"

	"nudgebee/runbook/common"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.temporal.io/api/serviceerror"
)

// Outcomes of one attempt to start a triggered workflow. Every matched trigger
// ends in exactly one of started, already_started, permanent_failure, dropped
// or superseded; retried counts the extra attempts along the way.
const (
	outcomeStarted          = "started"
	outcomeAlreadyStarted   = "already_started"
	outcomeRetried          = "retried"
	outcomePermanentFailure = "permanent_failure"
	outcomeDropped          = "dropped"
	outcomeSuperseded       = "superseded"
)

const meterName = "nudgebee/runbook/events"

// triggerStartID is the Temporal workflow ID for one trigger firing: the same
// (source, workflow) pair always maps to the same ID, so a retried start or a
// redelivered message is refused by Temporal instead of starting a second run.
func triggerStartID(prefix, sourceID, workflowID string) string {
	sum := sha256.Sum256([]byte(sourceID + ":" + workflowID))
	return prefix + hex.EncodeToString(sum[:16])
}

// isAlreadyStarted: Temporal refused the start because a run with this ID
// exists — an earlier attempt succeeded, so the trigger has done its job.
func isAlreadyStarted(err error) bool {
	var e *serviceerror.WorkflowExecutionAlreadyStarted
	return errors.As(err, &e)
}

// isTransient reports whether a start failure may succeed on retry: database,
// network or timeout failures (common.IsInternal, the classifier the API
// handlers use), or Temporal being unavailable or overloaded. Anything else —
// a paused or deleted workflow, no live version, bad inputs, a refusal — will
// fail the same way again, so it is not retried.
func isTransient(err error) bool {
	if common.IsInternal(err) {
		return true
	}
	var unavailable *serviceerror.Unavailable
	var deadline *serviceerror.DeadlineExceeded
	var exhausted *serviceerror.ResourceExhausted
	return errors.As(err, &unavailable) || errors.As(err, &deadline) || errors.As(err, &exhausted)
}

// triggerCounter counts trigger outcomes under one metric name.
type triggerCounter struct {
	counter metric.Int64Counter
}

func newTriggerCounter(meter metric.Meter, name, description string) *triggerCounter {
	c, err := meter.Int64Counter(name, metric.WithDescription(description))
	if err != nil {
		slog.Warn("events: could not create metric; outcomes are logged only", "metric", name, "error", err)
		return &triggerCounter{}
	}
	return &triggerCounter{counter: c}
}

func (t *triggerCounter) add(ctx context.Context, outcome string) {
	if t == nil || t.counter == nil {
		return
	}
	t.counter.Add(ctx, 1, metric.WithAttributes(attribute.String("result", outcome)))
}

// RegisterRegistryReadyGauge exports 1 once the registry has loaded its rules,
// 0 before: while it is 0, event triggers cannot match.
func RegisterRegistryReadyGauge(r *EventRegistry) {
	_, err := otel.Meter(meterName).Int64ObservableGauge("runbook_event_registry_ready",
		metric.WithDescription("1 once event trigger rules have loaded, 0 before"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			if r.IsReady() {
				o.Observe(1)
			} else {
				o.Observe(0)
			}
			return nil
		}))
	if err != nil {
		slog.Warn("events: could not register registry readiness gauge", "error", err)
	}
}

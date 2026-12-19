package queue

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/event"
	integrationcore "nudgebee/services/integrations/core"
	"nudgebee/services/notification"
	"nudgebee/services/security"
)

// Indirection seams so processEventPostProcessMessage is unit-testable without
// a live DB / MQ. Overridden in tests.
var (
	postProcessEventFn             = event.PostProcessEvent
	claimPostProcessFn             = event.ClaimPostProcess
	releasePostProcessFn           = event.ReleasePostProcess
	markPostProcessDoneFn          = event.MarkPostProcessDone
	recordPostProcessLoadFailureFn = event.RecordPostProcessLoadFailure
	reEmitForWorkflowsFn           = event.ReEmitForWorkflows
	processEventResolvedFn         = notification.ProcessEventResolved
	processEventReturnedFn         = notification.ProcessEventReturned
)

func init() {
	err := common.MqConsume(
		config.Config.RabbitMqEventPostProcessExchange,
		config.Config.RabbitMqEventPostProcessQueue,
		config.Config.RabbitMqEventPostProcessQueue,
		config.Config.RabbitMqEventPostProcessConcurrency,
		processEventPostProcessMessage,
	)
	if err != nil {
		slog.Error("event_queue: failed to start consumer", "error", err)
	}
}

func processEventPostProcessMessage(msgCtx context.Context, data []byte) error {
	var message EventPostProcessMessage
	if err := common.UnmarshalJson(data, &message); err != nil {
		slog.Error("event_queue: failed to unmarshal message", "error", err)
		return nil // Don't requeue malformed messages
	}

	message.EventID = strings.TrimSpace(message.EventID)
	if message.EventID == "" {
		slog.Error("event_queue: message missing event_id")
		return nil
	}

	logger := slog.Default().With("event_id", message.EventID)

	// A missing or unconvertible event is permanent: ack it, and count the
	// failure so the recovery sweep gives the event up instead of re-driving it
	// forever. A transient failure is requeued after a short back-off; if the
	// message is lost anyway, the state row stays pending for the sweep.
	ctx, eventMap, err := loadEventMapFn(msgCtx, message.EventID, logger)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) || errors.Is(err, errEventNotConvertible) {
			gaveUp, recErr := recordPostProcessLoadFailureFn(msgCtx, message.EventID)
			if recErr != nil {
				logger.Error("event_queue: failed to record post-process load failure", "error", recErr)
			} else if gaveUp {
				logger.Error("event_queue: event could not be loaded too many times, giving up")
				common.MetricsEventPostProcessState(msgCtx, "gave_up", 1)
			}
			return nil // Load error already logged; nothing to retry
		}
		// Slow RabbitMQ redelivery during transient outages, without
		// holding up shutdown.
		select {
		case <-msgCtx.Done():
		case <-time.After(time.Second):
		}
		return err // Transient lookup failure; let RabbitMQ redeliver
	}

	if message.Phase == EventPostProcessPhaseReturned {
		// RESOLVED→FIRING update of an event that had cleared: deliver the
		// returned notification only; the full pipeline ran on first insert.
		// Checked before workflow_only, which the producer also sets so that a
		// consumer predating phase re-delivers to workflows rather than running
		// the full pipeline again.
		if err := processEventReturnedFn(ctx, eventMap); err != nil {
			logger.Error("event_queue: failed to publish returned notification", "error", err)
		}
		return nil
	}

	if message.WorkflowOnly {
		// Re-fire of an existing event: re-deliver to event-trigger workflows only,
		// without re-running triage/llm/notification (which ran on first insert).
		reEmitForWorkflowsFn(ctx, eventMap)
		return nil
	}

	if message.NotifyResolved {
		// FIRING→RESOLVED update: deliver the resolved notification only; the
		// full pipeline ran on first insert.
		if err := processEventResolvedFn(ctx, eventMap); err != nil {
			logger.Error("event_queue: failed to publish resolved notification", "error", err)
		}
		return nil
	}

	runPostProcess(ctx, message.EventID, eventMap, logger)
	return nil
}

// runPostProcess runs the full pipeline for a new event at most once (#43441):
// it claims the event's state row first, so a duplicate message — the recovery
// sweep's copy racing a late original — is skipped, and marks it done after.
func runPostProcess(ctx *security.RequestContext, eventID string, eventMap map[string]any, logger *slog.Logger) {
	claim, err := claimPostProcessFn(ctx.GetContext(), eventID)
	if err != nil {
		// The state table is unreachable, which means the database is: leave the
		// row pending for the sweep rather than run unguarded.
		logger.Error("event_queue: failed to claim post-processing, leaving it to the recovery sweep", "error", err)
		return
	}
	switch {
	case !claim.Tracked:
		// Stored before the state table existed: run as before.
		logger.Warn("event_queue: event has no post-process state, running unguarded")
		common.MetricsEventPostProcessState(ctx.GetContext(), "untracked", 1)
	case claim.GaveUp:
		logger.Error("event_queue: post-processing failed too many times, giving up")
		common.MetricsEventPostProcessState(ctx.GetContext(), "gave_up", 1)
		return
	case !claim.Claimed:
		logger.Info("event_queue: post-processing already done or in progress, skipping duplicate")
		return
	}

	if skipped := integrationcore.LateAnalysisSkip(claim.Late); skipped != "" {
		eventMap[event.PostProcessLateKey] = skipped
		logger.Warn("event_queue: post-processing late, not investigating",
			"late_s", int(claim.Late.Seconds()), "analysis_skipped", skipped)
		common.MetricsEventPostProcessState(ctx.GetContext(), "late", 1)
	}

	if err := postProcessEventFn(ctx, eventMap); err != nil {
		logger.Error("event_queue: post-processing could not read the event, leaving it to the recovery sweep", "error", err)
		if claim.Tracked {
			if err := releasePostProcessFn(ctx.GetContext(), eventID); err != nil {
				logger.Error("event_queue: failed to release post-process claim", "error", err)
			}
		}
		return
	}
	if claim.Tracked {
		if err := markPostProcessDoneFn(ctx.GetContext(), eventID); err != nil {
			logger.Error("event_queue: failed to mark post-processing done", "error", err)
		}
	}
}

// errEventNotConvertible marks a loadEventMap failure that happened after the
// event row was fetched. The conversion reads nothing else, so a retry fails
// the same way: a consumer that requeues on error must ACK it instead.
var errEventNotConvertible = errors.New("event cannot be converted to a map")

// loadEventMap fetches the event by ID, builds a tenant-scoped request context,
// and converts the event to the map[string]any shape the event processors
// expect (the same format as RPC event.data.new). Evidences are cleared from
// the struct before conversion to avoid massive JSON marshal/unmarshal
// allocations — no processor reads evidence data from the map (triage
// re-fetches from DB, llm only checks existence, others forward metadata only);
// has_evidences records whether they existed. Shared by the post-process
// consumer and the investigation-completed consumer.
func loadEventMap(msgCtx context.Context, eventID string, logger *slog.Logger) (*security.RequestContext, map[string]any, error) {
	// Fail fast on an empty id rather than issuing a guaranteed-miss query.
	// Both callers already guard this, so it is defensive belt-and-suspenders;
	// the error is permanent (callers ACK), never requeued.
	eventID = strings.TrimSpace(eventID)
	if eventID == "" {
		logger.Error("event_queue: eventID is empty")
		return nil, nil, fmt.Errorf("eventID is empty")
	}

	// Build request context (same as RPC webhook handler uses). msgCtx carries
	// the trace context extracted from the consumed message's headers, so the
	// trace continues from the publisher into event post-processing.
	ctx := security.NewRequestContext(
		msgCtx,
		security.NewSecurityContextForSuperAdmin(),
		logger, nil, nil,
	)

	eventObj, err := event.GetEvent(ctx, eventID)
	if err != nil {
		logger.Error("event_queue: failed to fetch event", "error", err)
		return nil, nil, err
	}

	// Rebuild context with tenant from the event so downstream queries have proper tenant scoping
	if eventObj.Tenant != nil && *eventObj.Tenant != "" {
		ctx = security.NewRequestContext(
			msgCtx,
			security.NewSecurityContextForTenantAdmin(*eventObj.Tenant),
			logger, nil, nil,
		)
	}

	hasEvidences := eventObj.Evidences != nil
	eventObj.Evidences = nil

	eventMap, err := structToMap(eventObj)
	if err != nil {
		logger.Error("event_queue: failed to convert event to map", "error", err)
		return nil, nil, fmt.Errorf("%w: %w", errEventNotConvertible, err)
	}

	eventMap["has_evidences"] = hasEvidences

	return ctx, eventMap, nil
}

// structToMap converts a struct to map[string]any using JSON round-trip.
// The JSON tags on models.Event match RPC column names.
func structToMap(v any) (map[string]any, error) {
	data, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var result map[string]any
	err = json.Unmarshal(data, &result)
	return result, err
}

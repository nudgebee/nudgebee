package queue

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/event"
	"nudgebee/services/event/lifecycle"
	eventtypes "nudgebee/services/event/types"

	"github.com/google/uuid"
)

// InvestigationCompletedEnvelope mirrors the shape llm-server's
// publishInvestigationCompleted / publishCompletionUnconditional emits
// (llm/llm-server/api/event_analyzer_mq.go) and runbook-server's mirror
// (runbook-server/internal/events/investigation_completion.go). Field names
// are coupled by JSON tag — if either side changes, all copies must move
// together.
type InvestigationCompletedEnvelope struct {
	TaskToken     string `json:"task_token"`
	EventID       string `json:"event_id"`
	AccountID     string `json:"account_id"`
	Status        string `json:"status"`
	Summary       string `json:"summary,omitempty"`
	LogSummary    string `json:"log_summary,omitempty"`
	LogAnalysis   string `json:"log_analysis,omitempty"`
	Investigation string `json:"investigation,omitempty"`
	StatusReason  string `json:"status_reason,omitempty"`
	Error         string `json:"error,omitempty"`
}

const (
	investigationStatusCompleted = "COMPLETED"
	investigationStatusFailed    = "FAILED"
	// An automatic investigation llm-server's work queue ended without running
	// (#37948): it waited past its live window, or its runs kept failing. The
	// statuses double as the eventtypes.InvestigationSkippedLabel values.
	investigationStatusTooLate = eventtypes.InvestigationSkippedTooLate
	investigationStatusGaveUp  = eventtypes.InvestigationSkippedGaveUp

	// Dedup marker namespace. The same completion may be delivered more than
	// once (llm-server fans out per task-token AND emits one unconditional
	// envelope), so we run the deferred processors at most once per event.
	investigationCompletedDedupNamespace = "investigation_completed_dedup"
	investigationCompletedDedupTTL       = 1 * time.Hour
)

var investigationCompletedDedupOnce sync.Once

// Indirection seams so processInvestigationCompleted is unit-testable without
// a live DB / MQ. Overridden in tests.
var (
	loadEventMapFn             = loadEventMap
	emitLifecycleFn            = lifecycle.Emit
	markInvestigationSkippedFn = event.MarkInvestigationSkipped
)

func init() {
	// Do not dial RabbitMQ during tests.
	if testing.Testing() {
		return
	}
	err := common.MqConsume(
		config.Config.RabbitMqEventInvestigateCompletedExchange,
		config.Config.RabbitMqEventInvestigateCompletedRoutingKey,
		config.Config.RabbitMqEventInvestigateCompletedQueue,
		config.Config.RabbitMqEventInvestigateCompletedConcurrency,
		processInvestigationCompleted,
	)
	if err != nil {
		slog.Error("investigation_completed_queue: failed to start consumer", "error", err)
	}
}

// processInvestigationCompleted reacts to an LLM investigation reaching a
// terminal state by emitting the investigation.completed / investigation.failed
// lifecycle phase. That fans out to the phase's in-process hooks (e.g.
// pagerduty_comment on completed) and publishes to the runbook exchange for
// workflows subscribed via params.on. The analysis result is passed as the
// lifecycle `extra` so hooks/workflows can use the summary / investigation.
// The primary notification is NOT here — it already fired at event.created; its
// AI-summary thread-reply is delivered separately (notifications-server, Phase 2).
//
// Returns nil on every path so the message is always ack'd — a dropped
// callback degrades to "the lifecycle phase didn't fire for this event",
// never an MQ redelivery storm.
func processInvestigationCompleted(msgCtx context.Context, data []byte) error {
	var env InvestigationCompletedEnvelope
	if err := common.UnmarshalJson(data, &env); err != nil {
		slog.Error("investigation_completed_queue: failed to unmarshal envelope", "error", err, "data", string(data))
		return nil // Never requeue malformed messages
	}

	if env.EventID == "" || env.AccountID == "" {
		slog.Warn("investigation_completed_queue: envelope missing event_id/account_id, dropping",
			"event_id", env.EventID, "account_id", env.AccountID)
		return nil
	}

	// Token-bearing envelopes belong to runbook-server's completion consumer
	// (it resumes the suspended workflow activity via the task_token). The
	// completion exchange is shared with one routing key, so every envelope is
	// copied to both queues; api-server must drop token-bearing ones the same
	// way runbook-server drops empty-token ones. api-server only owns the
	// no-token auto-summary path it deferred at creation — without this guard
	// it would run the deferred processors (workflow / pagerduty_comment) for
	// events that already ran them inline at creation (a runbook investigation
	// never goes through api-server's deferral).
	if env.TaskToken != "" {
		return nil
	}

	// Only act on terminal states. llm-server only publishes terminal
	// envelopes, but guard defensively against future shapes.
	skipped := env.Status == investigationStatusTooLate || env.Status == investigationStatusGaveUp
	if env.Status != investigationStatusCompleted && env.Status != investigationStatusFailed && !skipped {
		slog.Info("investigation_completed_queue: non-terminal status, skipping",
			"event_id", env.EventID, "status", env.Status)
		return nil
	}

	// events.id is a uuid column, so any other value fails the lookup below the
	// same way on every delivery. Reject it before the query rather than requeue
	// it forever. Trimmed first, as loadEventMap trims the id it queries with, so
	// the id validated here is the one the dedup key and the lookup use.
	env.EventID = strings.TrimSpace(env.EventID)
	if _, err := uuid.Parse(env.EventID); err != nil {
		slog.Warn("investigation_completed_queue: envelope event_id is not a valid UUID, dropping",
			"event_id", env.EventID, "account_id", env.AccountID)
		return nil
	}

	logger := slog.Default().With("event_id", env.EventID, "account_id", env.AccountID)

	// Idempotency: run the deferred processors at most once per event. The
	// marker is set AFTER a successful run (below), not before — a transient
	// load/enrich failure must not leave a marker that suppresses a later
	// legitimate delivery for the same event. Two truly-concurrent deliveries
	// could still both pass this check and double-run; acceptable, matching
	// the rca_writeback dedup approach (and api-server normally receives only
	// one envelope per event after the task_token drop above).
	investigationCompletedDedupOnce.Do(func() {
		common.CacheCreateNamespace(investigationCompletedDedupNamespace,
			common.CacheNamespaceWithExpiration(investigationCompletedDedupTTL))
	})
	dedupKey := env.AccountID + ":" + env.EventID
	if _, found := common.CacheGet(investigationCompletedDedupNamespace, dedupKey); found {
		logger.Info("investigation_completed_queue: already processed, skipping duplicate", "status", env.Status)
		return nil
	}
	// A skipped investigation has a marker of its own. One event can have two
	// queued rows (a workflow's message and the automatic one) that both end, and
	// it fires once; a later run that publishes a completion here (an MQ
	// redelivery, or the stuck-run recovery) still fires investigation.completed.
	// A run started from the investigate page publishes none. A run that already
	// finished or failed within the hour (the main marker above) wins over a
	// later skip.
	markerKey := dedupKey
	if skipped {
		markerKey = "skipped:" + dedupKey
		if _, found := common.CacheGet(investigationCompletedDedupNamespace, markerKey); found {
			logger.Info("investigation_completed_queue: skip already processed, skipping duplicate", "status", env.Status)
			return nil
		}
	}

	ctx, eventMap, err := loadEventMapFn(msgCtx, env.EventID, logger)
	if err != nil {
		// Distinguish permanent from transient failures. A missing event
		// (sql.ErrNoRows) or one that loaded but cannot be converted
		// (errEventNotConvertible) is permanent — ACK so we don't requeue forever.
		// Any other error (DB / network blip) is transient — return it so RabbitMQ
		// redelivers and the lifecycle phase still fires once the event loads.
		// Safe to requeue: the dedup marker is set only AFTER a successful emit
		// below, so a retry here can never suppress the eventual successful run.
		if errors.Is(err, sql.ErrNoRows) {
			return nil // Already logged; event does not exist
		}
		if errors.Is(err, errEventNotConvertible) {
			return nil // Already logged; a retry would convert the same row
		}
		return err // Transient — requeue for retry
	}

	// Record why on the event, for the event page, before the phase fires. A
	// failed write requeues; writing it again is harmless.
	if skipped {
		if err := markInvestigationSkippedFn(msgCtx, env.AccountID, env.EventID, env.Status); err != nil {
			ctx.GetLogger().Warn("investigation_completed_queue: failed to label the skipped investigation", "status", env.Status, "error", err)
			return err
		}
		// An event with no labels loads with labels null, so start the map.
		labels, _ := eventMap["labels"].(map[string]any)
		if labels == nil {
			labels = map[string]any{}
			eventMap["labels"] = labels
		}
		labels[eventtypes.InvestigationSkippedLabel] = env.Status
	}

	// Pass the analysis result as lifecycle `extra` so hooks / workflows can use
	// it. On FAILED these are empty; the phase still fires (investigation.failed)
	// so the event isn't permanently dropped and on=investigation_failed
	// workflows can react. A skipped investigation fires it too, with
	// analysis_status too_late or gave_up.
	phase := lifecycle.PhaseInvestigationCompleted
	if env.Status == investigationStatusFailed || skipped {
		phase = lifecycle.PhaseInvestigationFailed
	}
	extra := map[string]any{
		"analysis_status":        env.Status,
		"analysis_summary":       env.Summary,
		"analysis_investigation": env.Investigation,
		"analysis_log_summary":   env.LogSummary,
		"analysis_log_analysis":  env.LogAnalysis,
	}
	if env.StatusReason != "" {
		extra["analysis_status_reason"] = env.StatusReason
	}

	// Log through the request context from here on — its logger carries the
	// trace_id/span_id stamped by NewRequestContext (plus event_id/account_id
	// from the logger passed into loadEventMapFn above).
	ctx.GetLogger().Info("investigation_completed_queue: emitting lifecycle phase", "phase", string(phase), "status", env.Status)
	emitLifecycleFn(ctx, phase, eventMap, extra)

	// Mark processed only after the deferred processors have run, so a
	// transient failure above doesn't permanently suppress this event.
	if err := common.CacheSet(investigationCompletedDedupNamespace, markerKey, []byte("1"),
		common.CacheSetWithExpiration(investigationCompletedDedupTTL)); err != nil {
		ctx.GetLogger().Warn("investigation_completed_queue: failed to set dedup marker (may double-run on redelivery)", "error", err)
	}

	return nil
}

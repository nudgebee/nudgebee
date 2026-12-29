package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
	"nudgebee/llm/workqueue"
)

// investigationStatusTooLate is the completion status api-server gets for an
// automatic investigation that waited past its live window and was not run
// (#37948). api-server drops statuses it does not know, so until it handles this
// one nothing downstream happens, the same as a RabbitMQ message that expired. A
// workflow step waiting on the investigation gets FAILED instead, so it is
// released rather than left to its timeout.
const investigationStatusTooLate = "too_late"

// investigationStatusGaveUp is the completion status api-server gets for an
// automatic investigation the queue stopped retrying. Like too_late it is dropped
// until api-server handles it, so it starts no investigation.failed workflows and
// sets no dedup marker that would hide a later real completion.
const investigationStatusGaveUp = "gave_up"

func init() {
	workqueue.Register(workqueue.SourceType{
		Name:        workqueue.SourceInvestigation,
		Lane:        workqueue.LaneBackground,
		Priority:    1,
		NewestFirst: true,
		Deadline:    workqueue.InvestigationDeadline,
		// No RunTimeout: the RabbitMQ consumer runs investigations with no deadline.
		Run:    runQueuedInvestigation,
		Expire: expireQueuedInvestigation,
		GiveUp: giveUpQueuedInvestigation,
	})
}

// queuedInvestigationRequest is the part of the MQ message the queue needs before
// the investigation runs.
type queuedInvestigationRequest struct {
	AccountID string `json:"account_id"`
	EventID   string `json:"event_id"`
	TaskToken string `json:"task_token"`
}

// enqueueInvestigationFromMq adds the message to the work queue instead of running
// it in the consumer, so the message is acked at once. It reports false when the
// message should take today's inline path: a body the queue can't route (the inline
// path fails it the same way as before), or a queue that can't take it right now.
func enqueueInvestigationFromMq(ctx context.Context, data []byte) (bool, error) {
	var req queuedInvestigationRequest
	if err := json.Unmarshal(data, &req); err != nil || req.AccountID == "" || req.EventID == "" {
		return false, nil
	}
	tenantID, err := security.GetTenantIdFromAccountId(req.AccountID)
	if err != nil {
		// Same as the inline path: a lookup failure is transient, requeue the message.
		return true, fmt.Errorf("eventasync: tenant lookup failed: %w", err)
	}
	if tenantID == "" {
		return false, nil
	}
	// The same message delivered twice (its ack was lost) is queued once.
	sum := sha256.Sum256(data)
	if err := workqueue.Enqueue(ctx, workqueue.NewItem{
		Source:    workqueue.SourceInvestigation,
		TenantID:  tenantID,
		AccountID: req.AccountID,
		RefType:   "event",
		RefID:     req.EventID,
		Request:   data,
		DedupKey:  "mq:" + hex.EncodeToString(sum[:]),
	}); err != nil {
		if errors.Is(err, workqueue.ErrAlreadyQueued) {
			// The same message, redelivered after a lost ack: its row is already there.
			slog.Info("eventasync: investigation already queued", "event_id", req.EventID, "account_id", req.AccountID, "tenant_id", tenantID)
			return true, nil
		}
		slog.Warn("eventasync: work queue refused the investigation, running it inline", "error", err, "event_id", req.EventID)
		return false, nil
	}
	slog.Info("eventasync: investigation queued", "event_id", req.EventID, "account_id", req.AccountID, "tenant_id", tenantID)
	return true, nil
}

// runQueuedInvestigation runs today's MQ handler with the stored message. A nil
// return is an ack, an error is a nack-and-requeue, exactly as in the consumer.
func runQueuedInvestigation(ctx context.Context, item workqueue.Item) workqueue.Outcome {
	if err := processTroubleshootingEventFromMqWithRegister(ctx, item.Request, events.RegisterPendingToken); err != nil {
		slog.Warn("eventasync: queued investigation will be retried", "error", err, "event_id", item.RefID)
		return workqueue.Retry
	}
	return workqueue.Done
}

// expireQueuedInvestigation ends an investigation that waited past its live window
// without starting. Nothing was written for it, so no analysis row changes.
func expireQueuedInvestigation(ctx context.Context, item workqueue.Item, waited time.Duration) error {
	reason := fmt.Sprintf("Not investigated: it waited %d min for a free slot, longer than the %d-min limit for automatic investigations.",
		int(waited.Minutes()), int(workqueue.InvestigationDeadline(item.TenantID).Minutes()))
	if item.ClaimedAt != nil {
		// Ended by the maximum age after it had started once and was waiting for a retry.
		reason = fmt.Sprintf("Investigation stopped: it was still waiting to be retried %d hours after the alert.", int(waited.Hours()))
	}
	return publishQueuedInvestigationEnd(ctx, item, investigationStatusTooLate, reason)
}

// giveUpQueuedInvestigation ends an investigation whose runs kept failing or whose
// pod kept dying.
func giveUpQueuedInvestigation(ctx context.Context, item workqueue.Item) error {
	return publishQueuedInvestigationEnd(ctx, item, investigationStatusGaveUp,
		"Investigation stopped: it failed or was interrupted 5 times in a row.")
}

// publishQueuedInvestigationEnd sends the completion for a queued investigation that
// ends without a finished run. A row with a workflow token tells only that step,
// FAILED, so it is released; like the consumer (#39009), a workflow request sends no
// token-less completion for a run it did not finish. A row without a token tells
// api-server status. An error keeps the row so the next tick tries again.
func publishQueuedInvestigationEnd(ctx context.Context, item workqueue.Item, status, reason string) error {
	var req queuedInvestigationRequest
	_ = json.Unmarshal(item.Request, &req)
	env := investigationCompletedEnvelope{
		EventID:      item.RefID,
		AccountID:    item.AccountID,
		Status:       status,
		StatusReason: reason,
		Error:        reason,
	}
	if token := strings.TrimSpace(req.TaskToken); token != "" {
		env.TaskToken = token
		env.Status = string(events.AnalysisStatusFailed)
	}
	return publishCompletionEnvelope(ctx, env)
}

// publishCompletionEnvelope publishes one completion and returns the error, unlike
// the best-effort publishers the consumer uses. A var so tests can capture it.
var publishCompletionEnvelope = func(ctx context.Context, env investigationCompletedEnvelope) error {
	exch := config.Config.RabbitMqEventInvestigateCompletedExchange
	rk := config.Config.RabbitMqEventInvestigateCompletedRoutingKey
	if exch == "" || rk == "" {
		return errors.New("eventasync: completion exchange not configured")
	}
	if err := common.MqPublishWithContext(ctx, exch, rk, env); err != nil {
		return fmt.Errorf("eventasync: publish completion: %w", err)
	}
	return nil
}

package api

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/common"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
)

// A person's follow-up in an alert's chat is learned from like an investigation run: when its answer is saved, a
// fold is queued for the alert's playbook. Only a message marked at creation as a person's chat message counts
// (core.MessageOriginUserChat); investigation stages, planning turns, follow-up checks, approval answers, remediation
// picks and recoveries never carry the mark.

func init() {
	prev := core.AfterAnswerSaved
	core.AfterAnswerSaved = func(ctx *security.RequestContext, request core.NBAgentRequest) {
		if prev != nil {
			prev(ctx, request)
		}
		queueChatPlaybookFold(ctx, request)
	}
}

// goPlaybookChatFold runs the chat fold's work off the turn. A var so tests can run it in place.
var goPlaybookChatFold = func(work func()) { go work() }

// queueChatPlaybookFold queues a fold for a person's follow-up in an alert's chat. Cheap checks run on the turn; the
// rest runs off it and never fails it.
func queueChatPlaybookFold(ctx *security.RequestContext, request core.NBAgentRequest) {
	session := request.SessionId
	if !strings.HasPrefix(session, events.SessionIdPrefixEvent) || strings.HasPrefix(session, events.SessionIdPrefixEventRCA) ||
		events.IsPipelineSession(session) ||
		request.MessageId == "" || request.AccountId == "" {
		return
	}
	var sc *security.SecurityContext
	if ctx != nil {
		sc = ctx.GetSecurityContext()
	}
	goPlaybookChatFold(func() {
		defer func() {
			if r := recover(); r != nil {
				common.MetricsEventAnalysisOperationsTotal("alert_playbook_chat", "panic", request.AccountId)
			}
		}()
		bg, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		logger := slog.Default()
		if ctx != nil && ctx.GetLogger() != nil {
			logger = ctx.GetLogger()
		}
		rc := security.NewRequestContext(bg, sc, logger, nil, nil)
		enqueueChatPlaybookFold(rc, request)
	})
}

func enqueueChatPlaybookFold(ctx *security.RequestContext, request core.NBAgentRequest) {
	if !isAlertPlaybookEnabled(request.AccountId) {
		return
	}
	origin, err := core.GetConversationDao().MessageOrigin(request.MessageId)
	if err != nil || origin != core.MessageOriginUserChat {
		return
	}
	fingerprint, ok := events.AlertFingerprintOfSession(request.SessionId)
	if !ok || fingerprint == "" {
		return
	}
	eventID := request.QueryConfig.EventId
	if eventID == "" {
		if eventID, err = newestEventOfAlert(ctx, request.AccountId, fingerprint); err != nil || eventID == "" {
			return
		}
	}
	eventData, err := getEventData(ctx, EventAnalysisRequest{EventId: eventID, AccountId: request.AccountId})
	if err != nil {
		ctx.GetLogger().Warn("alert playbook: chat fold: event not read", "error", err, "event_id", eventID)
		return
	}
	key := events.PlaybookKey(eventData.AggregationKey)
	if key == "" || playbookKeyExcluded(key) {
		return
	}
	namespace, workload := resolveEventWorkload(ctx, eventData, eventParsedLabels(eventData))
	workloadKey := playbookWorkloadKey(eventData, namespace, workload)
	if playbookWorkloadExcluded(workloadKey) {
		return
	}
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return
	}
	queued, err := events.EnqueuePlaybookFold(ctx.GetContext(), dbManager.Db, request.AccountId, eventID, events.PlaybookFold{
		Source: events.FoldSourceChat, SourceId: request.MessageId, ConversationId: request.ConversationId,
		// No arm: a chat answer never saw the playbook, so it counts apart from the trial's arms.
		Key: key, Workload: workloadKey,
	})
	if err != nil {
		ctx.GetLogger().Warn("alert playbook: unable to queue the chat fold", "error", err, "event_id", eventID)
		return
	}
	ctx.GetLogger().Info("alert playbook: chat fold queued", "event_id", eventID, "queued", queued, "key", key)
}

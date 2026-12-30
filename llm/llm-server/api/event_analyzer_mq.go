package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/llm/agents/core"
	"nudgebee/llm/budget"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
	"nudgebee/llm/security/egressfilter"
	"nudgebee/llm/workqueue"
	"runtime/debug"
	"strings"
	"testing"
	"time"
)

// investigationCompletedEnvelope is published to the
// rabbit_mq_event_investigate_completed_exchange whenever a troubleshoot
// request that originated from a runbook-server workflow activity reaches
// a terminal state. The TaskToken correlates the message back to the
// suspended Temporal activity; runbook-server resumes it via
// CompleteActivity. Only published when EventAnalysisRequest.TaskToken is
// non-empty.
type investigationCompletedEnvelope struct {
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

// autoAnalysisGateApplies reports whether the EVENT_AUTO_AI_SUMMARY kill
// switch should be consulted for a troubleshoot request.
//
// It applies to the automatic path only. The flag means "analyse every event
// as it arrives, without anyone asking for it" — a request carrying a
// task_token was asked for: it came from an llm.event_investigate node someone
// deliberately placed in a workflow, and the Temporal activity behind it is
// suspended waiting for a completion envelope. Gating that path skips the
// publish, so the activity hangs until StartToCloseTimeout and the workflow
// falls back to "AI investigation did not complete".
func autoAnalysisGateApplies(taskToken string) bool {
	return taskToken == ""
}

// publishInvestigationCompleted emits a completion envelope to the
// configured exchange. Best-effort: failures are logged but never bubble
// up — they would only delay the suspended workflow until its activity
// timeout, which is the intended fallback for any signal-loss scenario.
func publishInvestigationCompleted(ctx context.Context, env investigationCompletedEnvelope) {
	if env.TaskToken == "" {
		return
	}
	exch := config.Config.RabbitMqEventInvestigateCompletedExchange
	rk := config.Config.RabbitMqEventInvestigateCompletedRoutingKey
	if exch == "" || rk == "" {
		slog.Warn("eventasync: completion exchange not configured, skipping publish",
			"event_id", env.EventID, "account_id", env.AccountID)
		return
	}
	if err := common.MqPublishWithContext(ctx, exch, rk, env); err != nil {
		slog.Error("eventasync: failed to publish investigation completion",
			"error", err, "event_id", env.EventID, "account_id", env.AccountID)
	}
}

// publishCompletionUnconditional emits a completion envelope regardless of
// whether the request carried a TaskToken. It exists for the auto-AI-summary
// path (api-server's llm.ProcessEvent), which sets no token but still needs a
// callback so api-server can run the event processors it deferred until the
// investigation finished. runbook-server's completion consumer drops
// empty-token envelopes, so the extra publish is a no-op there; api-server's
// own queue acts on it. Best-effort, same as publishInvestigationCompleted.
func publishCompletionUnconditional(ctx context.Context, env investigationCompletedEnvelope) {
	exch := config.Config.RabbitMqEventInvestigateCompletedExchange
	rk := config.Config.RabbitMqEventInvestigateCompletedRoutingKey
	if exch == "" || rk == "" {
		slog.Warn("eventasync: completion exchange not configured, skipping publish",
			"event_id", env.EventID, "account_id", env.AccountID)
		return
	}
	if err := common.MqPublishWithContext(ctx, exch, rk, env); err != nil {
		slog.Error("eventasync: failed to publish unconditional investigation completion",
			"error", err, "event_id", env.EventID, "account_id", env.AccountID)
	}
}

// publishAutoCompletion: a workflow request sends it only if this worker ran the analysis (#39009).
func publishAutoCompletion(taskToken string, ranAnalysis bool) bool {
	return taskToken == "" || ranAnalysis
}

func init() {
	// do not connect with RabbitMQ while doing testing
	if testing.Testing() {
		return
	}
	// MqConsume only registers a supervisor; connecting and consuming happen
	// in the background ("rbmq: consumer running" / GET /health/mq).
	concurrency := max(config.Config.EventMqConcurrency, 1)
	slog.Info("eventasync: registering rabbitmq consumer",
		"exchange", config.Config.RabbitMqTroubleshootExchange,
		"queue", config.Config.RabbitMqTroubleshootQueue,
		"concurrency", concurrency)
	err := common.MqConsume(config.Config.RabbitMqTroubleshootExchange, config.Config.RabbitMqTroubleshootQueue, config.Config.RabbitMqTroubleshootQueue, concurrency, processTroubleshootingEventFromMq)
	if err != nil {
		slog.Error("eventasync: unable to register consumer", "error", err)
		return
	}
	slog.Info("eventasync: consumer supervisor started")
}

// removePendingToken is a var so tests can make Redis fail.
var removePendingToken = events.RemovePendingToken

// finishedAfterRegister re-reads the analysis after this worker registered its token for an analysis that was
// running. If it finished in between, it fills publishState and returns true, and the caller replies for its own token.
// It always replies once the analysis is finished: removing the token first only makes a second reply from a later
// drain less likely. A second completion for the same token is ignored by the workflow side, while a skipped one
// leaves the workflow waiting for its timeout, and "0 removed" can also mean Redis removed it but the reply was lost.
func finishedAfterRegister(ctx *security.RequestContext, request EventAnalysisRequest, dbManager *common.DatabaseManager, token string, publishState *investigationCompletedEnvelope) bool {
	updated, ok := getConfirmedTerminalAnalysis(ctx, request, dbManager)
	if !ok {
		return false
	}
	if _, err := removePendingToken(ctx.GetContext(), request.EventId, token); err != nil {
		ctx.GetLogger().Warn("eventasync: could not remove own pending token, replying anyway", "event_id", request.EventId, "error", err)
	}
	if strings.EqualFold(updated.Status, string(events.AnalysisStatusCompleted)) {
		fillPublishStateFromResponse(publishState, updated, string(events.AnalysisStatusCompleted))
		return true
	}
	if strings.EqualFold(updated.Status, string(events.AnalysisStatusFailed)) {
		publishState.Status = string(events.AnalysisStatusFailed)
		publishState.StatusReason = updated.StatusReason
		publishState.Error = updated.StatusReason
		return true
	}
	return false
}

func processTroubleshootingEventFromMq(msgCtx context.Context, data []byte) error {
	// With the work queue on for investigations (#37948), the consumer only hands the
	// message to the queue and acks; a slot runs the handler below later.
	if workqueue.Enabled(workqueue.SourceInvestigation) {
		if queued, err := enqueueInvestigationFromMq(msgCtx, data); queued || err != nil {
			return err
		}
	}
	return processTroubleshootingEventFromMqWithRegister(msgCtx, data, events.RegisterPendingToken)
}

func processTroubleshootingEventFromMqWithRegister(msgCtx context.Context, data []byte, registerPendingToken func(context.Context, string, string) error) (processErr error) {
	// Track metadata for panic recovery cleanup
	var response EventAnalysisResponse
	var ctx *security.RequestContext

	// State for the workflow-completion publish (deferred below). When the
	// inbound request carries a task_token, we MUST emit a completion
	// envelope on every terminal path so the runbook-server activity is
	// either resumed or fails fast — except for the IN_PROGRESS / WAITING /
	// PENDING / cache-hit-by-other-worker cases, which are handled by
	// whichever worker actually ran the analysis.
	var (
		taskToken    string
		publishState investigationCompletedEnvelope
		skipPublish  bool
		ranAnalysis  bool
		// The message body with credentials masked, computed once for every
		// log line below (and by the panic handler if it fires first).
		loggedData string
	)

	defer func() {
		if r := recover(); r != nil {
			panicErr := fmt.Errorf("recovered from panic: %v", r)
			if loggedData == "" {
				loggedData = egressfilter.RedactForLog(string(data))
			}
			slog.Error("eventasync: unable to process event, recovering", "error", panicErr, "data", loggedData, "stack", string(debug.Stack()))

			// A panic is retryable unless a terminal state was already persisted.
			// Do not ACK or publish an unconfirmed failure, even before context setup.
			skipPublish = true
			processErr = panicErr
			if ctx != nil && publishState.EventID != "" && publishState.AccountID != "" {
				if dbManager, dbErr := common.GetDatabaseManager(common.Metastore); dbErr == nil {
					check := EventAnalysisRequest{EventId: publishState.EventID, AccountId: publishState.AccountID}
					if confirmed, ok := getConfirmedTerminalAnalysis(ctx, check, dbManager); ok {
						skipPublish = false
						processErr = nil
						ranAnalysis = true
						fillPublishStateFromResponse(&publishState, confirmed, confirmed.Status)
						publishState.Error = confirmed.StatusReason
					}
				}
			}
		}

		// 1. Publish for the inbound request's own token, when present
		//    and not in a "skip" state (IN_PROGRESS / WAITING / PENDING /
		//    unparseable request).
		if taskToken != "" && !skipPublish {
			publishState.TaskToken = taskToken
			publishInvestigationCompleted(msgCtx, publishState)
		}

		// 2. Fan-out to any pending tokens registered by workers that
		//    arrived during this analysis run with a non-empty token but
		//    saw IN_PROGRESS. We are the worker that finished the
		//    pipeline (or hit a terminal failure), so the envelope built
		//    above is the canonical result for everyone waiting on this
		//    event_id. Skipped when this worker itself is in a skip
		//    state — in that case some other worker is the real producer
		//    and will run this drain when it finishes.
		if !skipPublish && publishState.EventID != "" {
			pending, derr := events.DrainPendingTokens(context.Background(), publishState.EventID)
			if derr != nil {
				slog.Error("eventasync: drain pending tokens failed",
					"error", derr, "event_id", publishState.EventID)
			}
			for _, t := range pending {
				env := publishState
				env.TaskToken = t
				publishInvestigationCompleted(msgCtx, env)
			}
		}

		// 3. Callback for the non-workflow (no-token) path.
		//    api-server's llm.ProcessEvent defers its downstream event
		//    processors (notification / workflow / pagerduty-comment) until
		//    the investigation finishes; this envelope is how it learns the
		//    analysis is done. Published on terminal, non-skip paths
		//    (COMPLETED or FAILED).
		if !skipPublish && publishState.EventID != "" && publishAutoCompletion(taskToken, ranAnalysis) {
			autoEnv := publishState
			autoEnv.TaskToken = ""
			publishCompletionUnconditional(msgCtx, autoEnv)
		}
	}()

	common.MetricsApiRequestsTotal("event_analyzer_mq")

	loggedData = egressfilter.RedactForLog(string(data))
	slog.Info("eventasync: processing mq request", "data", loggedData)

	eventAnalysisRequest := EventAnalysisRequest{}
	err := common.UnmarshalJson(data, &eventAnalysisRequest)
	if err != nil {
		slog.Error("eventasync: unable to get serialize request", "error", err, "data", loggedData)
		// No token available — request body itself is unreadable.
		skipPublish = true
		return nil
	}
	taskToken = eventAnalysisRequest.TaskToken
	eventAnalysisRequest.Trigger = events.AnalysisTriggerAutomatic
	if taskToken != "" {
		eventAnalysisRequest.Trigger = events.AnalysisTriggerRunbook
	}
	publishState.EventID = eventAnalysisRequest.EventId
	publishState.AccountID = eventAnalysisRequest.AccountId

	if eventAnalysisRequest.AccountId == "" || eventAnalysisRequest.EventId == "" {
		slog.Error("eventasync: unable to process request as accountId/eventId is empty", "data", loggedData)
		publishState.Status = string(events.AnalysisStatusFailed)
		publishState.Error = "account_id or event_id is empty"
		return nil
	}
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		slog.Error("eventasync: unable to get db connections", "error", err)
		skipPublish = true
		return fmt.Errorf("eventasync: database unavailable: %w", err)
	}
	tenantId, err := security.GetTenantIdFromAccountId(eventAnalysisRequest.AccountId)
	if err != nil {
		slog.Error("eventasync: unable to get tenant id", "error", err)
		skipPublish = true
		return fmt.Errorf("eventasync: tenant lookup failed: %w", err)
	}
	// GetTenantIdFromAccountId can return "" without an error (no matching
	// tenant). Fail fast rather than build a context scoped to an empty
	// tenant, which would run tenant-wide queries against no tenant.
	if tenantId == "" {
		slog.Error("eventasync: empty tenant id for account", "accountId", eventAnalysisRequest.AccountId)
		publishState.Status = string(events.AnalysisStatusFailed)
		publishState.Error = "empty tenant id"
		return nil
	}

	// Automated event analysis has no human user; stamp the system user so
	// downstream writes (token usage, conversations) get a valid uuid instead
	// of "" (which uuid columns reject — SQLSTATE 22P02).
	ctx = security.NewRequestContextForTenantAdminWithUser(msgCtx, tenantId, security.GetSystemUserId())
	// NewSecurityContextForTenantAccountAdmin returns nil if the account-id
	// lookup fails; guard so downstream ctx.GetSecurityContext() calls don't
	// nil-panic (otherwise only caught by the defer recover()).
	if ctx.GetSecurityContext() == nil {
		slog.Error("eventasync: failed to initialize security context", "tenantId", tenantId)
		skipPublish = true
		return fmt.Errorf("eventasync: security context initialization failed for account %s", eventAnalysisRequest.AccountId)
	}
	// Set on the request itself so the pipeline's per-stage caches below skip
	// the related event's results too, not just the claim.
	settingsRepo := events.NewEventAnalysisRepositoryForAccount(ctx, dbManager, eventAnalysisRequest.AccountId)
	forcedFresh := !eventAnalysisRequest.Regenerate && shouldForceFreshAnalysis(ctx, settingsRepo, eventAnalysisRequest.EventId, eventAnalysisRequest.AccountId)
	if forcedFresh {
		eventAnalysisRequest.Regenerate = true
	}
	response, err = getOrCreateEventAnalysisStatus(ctx, eventAnalysisRequest, dbManager, true)
	if err != nil {
		ctx.GetLogger().Error("eventasync: unable to get or create event analysis status", "error", err)
		if errors.Is(err, events.ErrEventNotFound) {
			// The referenced event cannot be analysed or persisted. Fail the
			// workflow request once instead of hot-looping this poison message.
			publishState.Status = string(events.AnalysisStatusFailed)
			publishState.Error = err.Error()
			return nil
		}
		// A read or claim failure does not establish a persisted terminal state.
		// Requeue so transient failures cannot acknowledge away the request.
		skipPublish = true
		return fmt.Errorf("eventasync: analysis status init failed: %w", err)
	}
	if forcedFresh && strings.EqualFold(response.Status, string(events.AnalysisStatusCreated)) {
		bindStagesToEvent(ctx, settingsRepo, eventAnalysisRequest.EventId, response.EventFingerprint, eventAnalysisRequest.AccountId, response.EventAggregationKey)
	}

	if strings.EqualFold(response.Status, string(events.AnalysisStatusCompleted)) {
		ctx.GetLogger().Info("eventasync: event is already analyzed once", "relatedEventId", response.RelatedEventId)
		// Cache hit — publish the cached result so the workflow can resume.
		fillPublishStateFromResponse(&publishState, response, string(events.AnalysisStatusCompleted))
		return nil
	}

	if strings.EqualFold(response.Status, string(events.AnalysisStatusInProgress)) {
		ctx.GetLogger().Info("eventasync: event is already being analyzed", "relatedEventId", response.RelatedEventId)
		// Multi-listener: another worker owns the in-progress analysis
		// and will publish the eventual completion. If we have a token,
		// register it in the pending list so that worker's drain at
		// completion time fans out to us as well.
		if taskToken != "" {
			if rerr := registerPendingToken(ctx.GetContext(), eventAnalysisRequest.EventId, taskToken); rerr != nil {
				ctx.GetLogger().Warn("eventasync: failed to register pending token, requeuing",
					"error", rerr, "event_id", eventAnalysisRequest.EventId)
				skipPublish = true
				return rerr
			}
			// Race guard: the in-progress run could have reached a
			// terminal state (COMPLETED or FAILED) between our status
			// read and the token registration. If it has, reply through
			// the normal defer publish path.
			if finishedAfterRegister(ctx, eventAnalysisRequest, dbManager, taskToken, &publishState) {
				return nil
			}
		}
		skipPublish = true
		return nil
	}

	if strings.EqualFold(response.Status, string(core.ConversationStatusWaiting)) {
		ctx.GetLogger().Info("eventasync: event is in waiting state, skipping", "relatedEventId", response.RelatedEventId)
		skipPublish = true
		return nil
	}

	if strings.EqualFold(response.Status, string(core.ConversationStatusPending)) {
		ctx.GetLogger().Info("eventasync: event is in pending state, skipping", "relatedEventId", response.RelatedEventId)
		skipPublish = true
		return nil
	}

	// Defense-in-depth kill switch — primary gate is api-server's ProcessEvent.
	//
	// Scope: the AUTOMATIC path only. EVENT_AUTO_AI_SUMMARY governs analysing
	// every event as it arrives "without anyone asking for it". A request that
	// carries a task_token came from an llm.event_investigate node someone
	// deliberately put in a workflow, so the auto-gate must not swallow it:
	// skipPublish would strand the suspended Temporal activity until its
	// StartToCloseTimeout, and the token-less envelope emitted below is dropped
	// by runbook-server (`empty task_token, dropping`). Budget limits below
	// still apply to both paths.
	if autoAnalysisGateApplies(taskToken) {
		if enabled, ffErr := common.IsFeatureEnabledByDefaultForAccount(
			"EVENT_AUTO_AI_SUMMARY",
			ctx.GetSecurityContext().GetTenantId(),
			eventAnalysisRequest.AccountId,
		); ffErr == nil && !enabled {
			ctx.GetLogger().Info("eventasync: auto-analysis disabled for this scope, skipping",
				"eventId", eventAnalysisRequest.EventId,
				"tenant", ctx.GetSecurityContext().GetTenantId(),
				"account", eventAnalysisRequest.AccountId)
			markAllAnalysisFailed(ctx, events.NewEventAnalysisRepository(dbManager), eventAnalysisRequest.EventId, response.EventFingerprint, eventAnalysisRequest.AccountId, response.EventAggregationKey, "auto-analysis disabled at llm-server")
			skipPublish = true
			confirmed, terminal := getConfirmedTerminalAnalysis(ctx, eventAnalysisRequest, dbManager)
			if !terminal {
				return fmt.Errorf("eventasync: auto-analysis skip not persisted for event %s", eventAnalysisRequest.EventId)
			}
			// api-server's llm.ProcessEvent passed its own feature gate and may
			// have deferred this event's downstream processors pending a
			// completion callback. This re-check disagreeing (a transient
			// flag-toggle race against the primary gate) must not strand them —
			// emit one terminal envelope so api-server still runs them. No token
			// is set, so runbook-server drops it.
			fillPublishStateFromResponse(&publishState, confirmed, confirmed.Status)
			publishState.Error = confirmed.StatusReason
			publishCompletionUnconditional(msgCtx, publishState)
			return nil
		}
	}

	// Check budget limits for event analysis from MQ
	budgetExceeded, budgetErrorMsg := budget.CheckBudgetLimits(ctx.GetSecurityContext().GetTenantId(), eventAnalysisRequest.AccountId, budget.ModuleInvestigation, ctx.GetLogger())
	if budgetExceeded {
		ctx.GetLogger().Warn("eventasync: budget limit exceeded, skipping event analysis", "eventId", eventAnalysisRequest.EventId, "message", budgetErrorMsg)
		// Update status to failed with budget exceeded message for all analysis types
		markAllAnalysisFailed(ctx, events.NewEventAnalysisRepository(dbManager), eventAnalysisRequest.EventId, response.EventFingerprint, eventAnalysisRequest.AccountId, response.EventAggregationKey, budgetErrorMsg)
		confirmed, terminal := getConfirmedTerminalAnalysis(ctx, eventAnalysisRequest, dbManager)
		if !terminal {
			skipPublish = true
			return fmt.Errorf("eventasync: budget failure not persisted for event %s", eventAnalysisRequest.EventId)
		}
		ranAnalysis = true
		fillPublishStateFromResponse(&publishState, confirmed, confirmed.Status)
		publishState.Error = confirmed.StatusReason
		return nil
	}

	ctx.GetLogger().Info("eventasync: starting event analysis", "eventId", eventAnalysisRequest.EventId)
	common.MetricsEventAnalysisOperationsTotal("mq_investigation", "start", eventAnalysisRequest.AccountId)
	mqStart := time.Now()
	eventAnalysisRequest.Source = string(core.ConversationSourceInstantNotification)
	analysisResp, err := analyzeEventUsingAgentsAndUpdateDb(ctx, eventAnalysisRequest)
	if err != nil {
		ctx.GetLogger().Error("eventasync: unable to analyze event", "eventId", eventAnalysisRequest.EventId, "error", err)
		common.MetricsEventAnalysisOperationsTotal("mq_investigation", "fail", eventAnalysisRequest.AccountId)
		// Only a persisted terminal outcome can complete workflow listeners. The
		// error may precede pipeline ownership, leaving the claim recoverable.
		if confirmed, terminal := getConfirmedTerminalAnalysis(ctx, eventAnalysisRequest, dbManager); terminal {
			ranAnalysis = true
			fillPublishStateFromResponse(&publishState, confirmed, confirmed.Status)
			if confirmed.Status == string(events.AnalysisStatusFailed) {
				publishState.Error = confirmed.StatusReason
			}
		} else {
			skipPublish = true
			if taskToken != "" {
				if registerErr := registerPendingToken(ctx.GetContext(), eventAnalysisRequest.EventId, taskToken); registerErr != nil {
					ctx.GetLogger().Error("eventasync: unable to retain task token after analysis error", "error", registerErr, "event_id", eventAnalysisRequest.EventId)
					return registerErr
				}
			}
		}
	} else if strings.EqualFold(analysisResp.Status, string(events.AnalysisStatusInProgress)) {
		skipPublish = true
		ctx.GetLogger().Info("eventasync: analysis in progress or waiting for approval, skipping terminal publication",
			"eventId", eventAnalysisRequest.EventId, "statusReason", analysisResp.StatusReason)
		if taskToken != "" {
			if rerr := registerPendingToken(ctx.GetContext(), eventAnalysisRequest.EventId, taskToken); rerr != nil {
				ctx.GetLogger().Error("eventasync: failed to register pending token on in-progress return",
					"error", rerr, "event_id", eventAnalysisRequest.EventId)
				return rerr
			}
			// Race guard: another replica or recovery worker could have
			// reached a terminal state (COMPLETED or FAILED) and drained
			// tokens between the in-progress return and token registration.
			// If it has, reply immediately.
			if finishedAfterRegister(ctx, eventAnalysisRequest, dbManager, taskToken, &publishState) {
				skipPublish = false
				return nil
			}
		}
		return nil
	} else {
		confirmed, terminal := getConfirmedTerminalAnalysis(ctx, eventAnalysisRequest, dbManager)
		if !terminal {
			analysisStatus := strings.ToUpper(strings.TrimSpace(analysisResp.Status))
			if analysisStatus == string(events.AnalysisStatusCompleted) || analysisStatus == string(events.AnalysisStatusFailed) {
				ctx.GetLogger().Warn("eventasync: analysis returned success without persisted terminal state, falling back to in-memory response",
					"eventId", eventAnalysisRequest.EventId,
					"status", analysisResp.Status,
				)
				confirmed = analysisResp
			} else {
				skipPublish = true
				return fmt.Errorf("eventasync: analysis returned success without persisted terminal state for event %s", eventAnalysisRequest.EventId)
			}
		}
		common.MetricsEventAnalysisOperationsTotal("mq_investigation", "success", eventAnalysisRequest.AccountId)
		ranAnalysis = true
		fillPublishStateFromResponse(&publishState, confirmed, confirmed.Status)
		if confirmed.Status == string(events.AnalysisStatusFailed) {
			publishState.Error = confirmed.StatusReason
		}
	}
	common.MetricsEventAnalysisLatencySeconds("mq_investigation", eventAnalysisRequest.AccountId, time.Since(mqStart).Seconds())

	return nil
}

// publishAnalysisCompletedTerminal drains pending tokens and emits completion envelopes
// when an event analysis finishes asynchronously outside the original MQ worker (e.g. via recovery).
func publishAnalysisCompletedTerminal(ctx context.Context, accountId, eventId string, resp EventAnalysisResponse, status string) {
	if eventId == "" {
		return
	}
	var env investigationCompletedEnvelope
	env.EventID = eventId
	env.AccountID = accountId
	fillPublishStateFromResponse(&env, resp, status)

	pending, derr := events.DrainPendingTokens(ctx, eventId)
	if derr != nil {
		slog.Error("eventasync: drain pending tokens failed in terminal publisher",
			"error", derr, "event_id", eventId)
	}
	for _, t := range pending {
		tokenEnv := env
		tokenEnv.TaskToken = t
		publishInvestigationCompleted(ctx, tokenEnv)
	}

	autoEnv := env
	autoEnv.TaskToken = ""
	publishCompletionUnconditional(ctx, autoEnv)
}

// fillPublishStateFromResponse copies the canonical investigation outputs
// from an EventAnalysisResponse into the completion envelope. Summary
// uses DetailedResponse (Step 4 synthesis output, the canonical answer)
// when present and falls back to Summary (Step 1) for events that only
// have early-pipeline data — e.g. when debug analysis was disabled and
// detailed_response was set to the initial summary.
func fillPublishStateFromResponse(env *investigationCompletedEnvelope, resp EventAnalysisResponse, status string) {
	env.Status = status
	env.StatusReason = resp.StatusReason
	env.Summary = resp.DetailedResponse
	if env.Summary == "" {
		env.Summary = resp.Summary
	}
	env.LogSummary = resp.Summary
	env.LogAnalysis = resp.Analysis
	env.Investigation = resp.Investigation
}

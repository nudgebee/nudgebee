package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"nudgebee/llm/agents"
	"nudgebee/llm/agents/core"
	"nudgebee/llm/analytics"
	"nudgebee/llm/attachments"
	"nudgebee/llm/audit"
	"nudgebee/llm/budget"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/security"
	"nudgebee/llm/security/egressfilter"
	toolcore "nudgebee/llm/tools/core"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

type ActionRequestAction struct {
	Name string `json:"name"`
}

type ActionRequest struct {
	Action           ActionRequestAction `json:"action"`
	Input            map[string]any      `json:"input"`
	RequestQuery     string              `json:"request_query"`
	SessionVariables map[string]any      `json:"session_variables"`
}

type ConversationApiRequest struct {
	// QueueOnly forbids falling through to foreground async execution.
	QueueOnly      bool                          `json:"queue_only"`
	Query          string                        `json:"query" mapstructure:"required" validate:"required"`
	ConversationId string                        `json:"conversation_id"`
	SessionId      string                        `json:"session_id"`
	AccountId      string                        `json:"account_id"`
	UserId         string                        `json:"user_id" mapstructure:"required"`
	MessageId      string                        `json:"message_id"`
	AgentId        string                        `json:"agent_id"`
	Async          *bool                         `json:"async"`
	Config         toolcore.NBQueryConfig        `json:"config"`
	Source         core.ConversationSource       `json:"source"`
	ClientTools    []toolcore.NBToolCommand      `json:"client_tools"`
	Capabilities   toolcore.AgentCapabilities    `json:"capabilities"`
	Images         []attachments.ImageAttachment `json:"images,omitempty"`
	// ChannelContext carries conversation from a watched messaging channel.
	// Callers must never merge it into Query — keeping it separate is what lets
	// the agent treat it as reference material rather than as a request.
	ChannelContext string `json:"channel_context,omitempty"`
	// ChannelContextRefs is structured provenance for ChannelContext — which
	// channel and which retained messages the block was assembled from. Stored
	// as a channel_context conversation reference so the UI can show what the
	// answer drew on. Opaque to the agent; never rendered into the prompt.
	ChannelContextRefs map[string]any `json:"channel_context_refs,omitempty"`
	// LogProvider optionally pins /log-query resolution to a specific log
	// provider (e.g. "loki") instead of the account's default — mirrors the
	// logs tab's "Log Provider:" dropdown override sent as log_provider on
	// observability.fetchLogs. Ignored by every other handler.
	LogProvider string `json:"log_provider,omitempty"`
	// ReplyRef is an opaque per-question correlator the caller attaches and
	// gets back verbatim on the /llm/response webhook (see
	// conversation_notification.go:sendReplyToNotificationServer). It exists
	// because SessionId is deliberately reused across many distinct questions
	// in some callers (notifications-server's bound incident channels route
	// every future @mention to the same SessionId so they share one LLM
	// conversation) — SessionId alone can no longer identify which specific
	// question a response answers. Never read or interpreted here; passed
	// through unchanged.
	ReplyRef string `json:"reply_ref,omitempty"`
	// AskerRef: same mechanism as ReplyRef, for the question's asker instead of
	// the thread. Needed because notifications-server's per-thread identity
	// cache gets overwritten by whoever writes in the thread next, before this
	// async response lands.
	AskerRef string `json:"asker_ref,omitempty"`
	// Index optionally pins query generation to a specific Elasticsearch index —
	// the "Select an Index" dropdown selection on the logs and metrics tabs. It
	// scopes the field list the query generator is shown (fields are per-index)
	// and is the index the generated query is resolved against. Honoured by
	// /log-query and /prometheus-query (the latter only when the account's
	// metrics provider is Elasticsearch). Ignored for backends with no index
	// concept (Loki, Prometheus, …) and by every other handler.
	Index string `json:"index,omitempty"`
	// Limit optionally caps the row limit written into /log-query's generated
	// query at the logs tab's "Limit" dropdown. Zero keeps the generator's own
	// choice. Ignored by every other handler.
	Limit int `json:"limit,omitempty"`
	// Resolution optionally resolves a pending follow-up without answering
	// it. Only "dismiss" is supported (soft-skip the question, then end the
	// conversation with a structured marker — see handleFollowupCancel for
	// why a hard terminate isn't duplicated here). Empty means answer
	// normally.
	Resolution string `json:"resolution,omitempty"`
	// Reason is an optional user-supplied note recorded with a "dismiss"
	// Resolution. With the remediation loop on it is also the optional note a
	// person gives with an answer to an approval of a plan step in an alert's
	// conversation (remediation_approval_note.go). Ignored otherwise.
	Reason string `json:"reason,omitempty"`
	// ExpectedConfirmationKey, when set, is the confirmation key of the step an answer approves or denies (a chat
	// thread's approval card signs it): the answer is refused unless the agent still waits on that exact step
	// (recordKeyedApprovalAnswer). It can't be sent with a Resolution.
	ExpectedConfirmationKey string `json:"expected_confirmation_key,omitempty"`
	// RemediationPick, when set, makes this message a pick of one of the
	// alert's fix options, checked and worded by the server
	// (remediation_pick.go).
	RemediationPick *remediationPickRequest `json:"remediation_pick,omitempty"`
	// Platform names the app this conversation is answered in — "slack",
	// "ms_teams", "google_chat", or "web" — so the agent can shape its answer
	// (table width, chart size) for that destination instead of writing one
	// answer and squeezing it in afterward. Optional: empty falls back to
	// guessing from SessionId's shape (core.resolvePlatform), so callers that
	// don't send it yet, and in-flight conversations, are unaffected.
	Platform string `json:"platform,omitempty"`
	// userChat is set by the chat handler, never decoded: the request is a
	// person's own message (userChatMessage). Its message row, queued or
	// not, is marked with core.MessageOriginUserChat.
	userChat bool
}

// userChatMessage reports whether a chat request is a person's own message: sent from a chat surface (the app, the
// CLI, a chat channel) by a user other than the system user, and not an answer to a follow-up or an approval, a
// dismissal, or a pick of one of an alert's fixes (whose text the server writes). An automation's request is not.
func userChatMessage(request ConversationApiRequest) bool {
	if request.UserId == "" || request.UserId == security.GetSystemUserId() {
		return false
	}
	switch request.Source {
	case "", core.ConversationSourceUserInvestigation, core.ConversationSourceUserInvestigationCLI, core.ConversationSourceInstantNotification:
	default:
		return false
	}
	return !followupAnswer(request) && request.RemediationPick == nil
}

type ConversationTerminateApiRequest struct {
	ConversationId string `json:"conversation_id"`
	AccountId      string `json:"account_id" mapstructure:"required" validate:"required"`
	UserId         string `json:"user_id" mapstructure:"required"`
}

type ClientToolResultItem struct {
	ToolId string `json:"tool_id" validate:"required"`
	Result string `json:"result" validate:"required"`
	Status string `json:"status" validate:"required"`
}

type ClientToolResultApiRequest struct {
	ConversationId string                 `json:"conversation_id" validate:"required"`
	MessageId      string                 `json:"message_id" validate:"required"`
	AgentId        string                 `json:"agent_id" validate:"required"`
	AccountId      string                 `json:"account_id" validate:"required"`
	Async          *bool                  `json:"async"`
	Results        []ClientToolResultItem `json:"results" validate:"required,dive"`
}

func isAsync(async *bool) bool {
	if async == nil {
		return true
	}
	return *async
}

// acceptTimer records how long each step before a chat turn is accepted takes, so
// the accept path's latency can be broken down from one log line per request.
type acceptTimer struct {
	start, last time.Time
	steps       []any
}

func newAcceptTimer() *acceptTimer {
	now := time.Now()
	return &acceptTimer{start: now, last: now}
}

// mark attributes the time since the previous mark to step.
func (t *acceptTimer) mark(step string) {
	now := time.Now()
	t.steps = append(t.steps, step+"_ms", now.Sub(t.last).Milliseconds())
	t.last = now
}

// log reports every marked step and the total, including time spent after the
// last mark (submitting the turn, or an early exit such as queueing a message).
func (t *acceptTimer) log(logger *slog.Logger, endpoint string) {
	args := append([]any{"endpoint", endpoint, "total_ms", time.Since(t.start).Milliseconds()}, t.steps...)
	logger.Info("api: chat accept timing", args...)
}

func handleRequestExecution(
	c *gin.Context,
	agentContext *security.RequestContext,
	async *bool,
	userId string,
	metricsKey string,
	logger *slog.Logger,
	executeFn func(ctx *security.RequestContext) (core.NBAgentResponse, error),
	asyncResponse any,
) {
	startTime := time.Now()
	if isAsync(async) {
		submissionCtx, cancel := context.WithTimeout(context.Background(), time.Duration(config.Config.AsyncApiTimeoutSeconds)*time.Second)
		defer cancel()

		workerQueue := asyncUserOperationWorkerPool
		if userId == "" || userId == uuid.Nil.String() {
			workerQueue = asyncOperationWorkerPool
		}

		detachedCtx := context.WithoutCancel(agentContext.GetContext())
		// Explicitly propagate the trace context to the detached context
		span := trace.SpanFromContext(agentContext.GetContext())
		detachedCtx = trace.ContextWithSpan(detachedCtx, span)

		asyncAgentContext := security.NewRequestContext(detachedCtx, agentContext.GetSecurityContext(), agentContext.GetLogger(), agentContext.GetTracer(), agentContext.GetMeter())

		err := workerQueue.Submit(submissionCtx, func() {
			executionStartTime := time.Now()
			_, executeErr := executeFn(asyncAgentContext)
			if executeErr != nil {
				logger.Error("api: error executing request asynchronously",
					"metrics_key", metricsKey,
					"latency", time.Since(executionStartTime).String(),
					"queue_wait", time.Since(startTime).String(),
					"error", common.SanitizeErrorMessage(executeErr.Error()),
				)
			} else {
				logger.Info("api: async request completed",
					"metrics_key", metricsKey,
					"latency", time.Since(executionStartTime).String(),
					"queue_wait", time.Since(startTime).String(),
				)
			}
		})
		if err != nil {
			common.MetricsApiRequestsFailedTotal(metricsKey, "timedout")
			c.JSON(http.StatusServiceUnavailable, BuildApiResponse(nil, []error{common.Error{Message: "api: unable to queue request, please try again later"}}))
			return
		}
		c.JSON(http.StatusAccepted, BuildApiResponse(asyncResponse, nil))
	} else {
		resp, err := executeFn(agentContext)
		if err != nil {
			// EgressFilter block: surface the user-safe message verbatim with a 400.
			// The error string is constructed in the egressfilter package to avoid
			// echoing any matched value or detector internals; SanitizeErrorMessage
			// would be a no-op on it but we skip it for clarity.
			if scrubErr, ok := egressfilter.AsError(err); ok {
				logger.Warn("api: outbound LLM call blocked by egressfilter", "metrics_key", metricsKey, "latency", time.Since(startTime).String(), "audit_id", scrubErr.AuditID, "rule_ids", scrubErr.RuleIDs)
				c.JSON(http.StatusBadRequest, BuildApiResponse(resp, []error{
					common.Error{Message: scrubErr.Error()},
				}))
				return
			}
			logger.Error("api: error executing request", "metrics_key", metricsKey, "latency", time.Since(startTime).String(), "error", err)
			message, ok := llmruntime.LLMFailureMessage(err)
			if !ok {
				message = common.SanitizeErrorMessage(err.Error())
			}
			c.JSON(http.StatusInternalServerError, BuildApiResponse(resp, []error{
				common.Error{
					Message: message,
				},
			}))
			return
		}
		logger.Info("api: request completed", "metrics_key", metricsKey, "latency", time.Since(startTime).String())
		c.JSON(http.StatusOK, BuildApiResponse(resp, nil))
	}
}

// rejectIfConversationLocked rejects IN_PROGRESS, and rejects KILLED unless
// allowFollowupCompletion — shouldSkipResumeForTerminalConversation always lets a
// pending followup's cancel/resume through regardless of conversation status, so
// this must too. KILLED today comes only from the stranded-conversation sweep
// (MarkInProgressConversationAsKilled), sticky by design in shouldSkipSaveBack: an
// unexempted retry would run a full turn for real and then have it silently
// discarded. See #37486.
func rejectIfConversationLocked(c *gin.Context, endpoint string, conversation core.Conversation, allowFollowupCompletion bool) bool {
	var message string
	switch {
	case conversation.Status == core.ConversationStatusInProgress:
		message = "This conversation is in progress."
	case conversation.Status == core.ConversationStatusKilled && !allowFollowupCompletion:
		message = "This conversation was terminated and cannot be resumed. Please start a new conversation."
	default:
		return false
	}
	slog.Warn("chains: rejecting request for locked conversation",
		"endpoint", endpoint, "conversation_id", conversation.ID.String(),
		"account_id", conversation.AccountID.String(), "status", conversation.Status)
	c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
		common.Error{Message: message},
	}))
	return true
}

func isSecurityContextAdmin(sc *security.SecurityContext, accountID string) bool {
	if sc == nil {
		return false
	}
	return sc.IsSuperAdmin() || sc.IsTenantAdmin() || sc.HasScopedRole(security.AUTH_ACCOUNT_ADMIN_ROLE, accountID)
}

type QueuedMessageDeleteRequest struct {
	AccountId      string `json:"account_id"`
	ConversationId string `json:"conversation_id"`
	MessageId      string `json:"message_id"`
	UserId         string `json:"user_id"`
}

type QueuedMessageUpdateRequest struct {
	AccountId      string `json:"account_id"`
	ConversationId string `json:"conversation_id"`
	MessageId      string `json:"message_id"`
	Message        string `json:"message"`
	UserId         string `json:"user_id"`
}

type QueuedMessageForceRequest struct {
	AccountId      string `json:"account_id"`
	ConversationId string `json:"conversation_id"`
	MessageId      string `json:"message_id"`
	UserId         string `json:"user_id"`
}

func queueConversationMessage(
	conversation core.Conversation,
	request *ConversationApiRequest,
	agentName string,
) (uuid.UUID, error) {
	effectiveAgent := agentName
	if len(request.ClientTools) > 0 {
		request.Config.ClientTools = request.ClientTools
	}
	if !request.Capabilities.IsEmpty() {
		request.Config.Capabilities = request.Capabilities
	}
	queuedMessageId := uuid.New()
	// Attachment refs intentionally have no message FK. Persist them before
	// publishing QUEUED so a completion cannot claim a partially saved request.
	if len(request.Images) > 0 {
		dao := attachments.GetAttachmentDAO()
		if dao == nil {
			return uuid.Nil, errors.New("attachment storage unavailable")
		}
		if _, err := dao.SaveAttachments(queuedMessageId.String(), conversation.ID.String(), conversation.AccountID.String(), request.Images); err != nil {
			return uuid.Nil, err
		}
	}
	_, err := core.GetConversationDao().SaveConversationMessage(
		queuedMessageId.String(),
		conversation.ID.String(),
		conversation.AccountID.String(),
		request.UserId,
		core.MessageRoleHuman,
		core.MessageTypeGeneration,
		request.Query,
		"",
		effectiveAgent,
		uuid.Nil,
		request.Config,
		request.ChannelContext,
		"",
		"",
		core.ConversationStatusQueued,
	)
	if err != nil {
		return uuid.Nil, err
	}
	// Best-effort: the message stays queued either way.
	if request.userChat {
		if err := core.MarkUserChatMessage(queuedMessageId.String()); err != nil {
			slog.Warn("chains: unable to mark the queued message as a person's chat message", "error", err, "message_id", queuedMessageId.String())
		}
	}
	return queuedMessageId, nil
}

// queueAdmits reports whether a chat request should wait in the queue. A
// request naming a message on a WAITING conversation is that turn's own retry
// or resume, not a new message, so it is left to run.
func queueAdmits(conversation core.Conversation, request *ConversationApiRequest) bool {
	if conversation.Status == core.ConversationStatusInProgress {
		return true
	}
	return request.MessageId == "" && core.QueueAcceptsStatus(conversation.Status)
}

// Called after authorized queue admission: a queue-only request must never
// become an independent asynchronous foreground request when status changes.
func rejectUnfulfilledQueueRequest(c *gin.Context, request *ConversationApiRequest) bool {
	if !request.QueueOnly {
		return false
	}
	c.JSON(http.StatusConflict, BuildApiResponse(nil, []error{common.Error{Message: "Conversation is not ready to queue a message. Please retry your message."}}))
	return true
}

func tryQueueConversationMessage(
	c *gin.Context,
	conversation core.Conversation,
	request *ConversationApiRequest,
	agentName string,
) bool {
	// Text-only admission needs no preliminary read: capacity is checked
	// atomically by the DAO. Keep the image preflight to avoid unnecessary uploads.
	if len(request.Images) > 0 {
		maxQueued := config.Config.MaxQueuedMessagesPerConversation
		if maxQueued <= 0 {
			maxQueued = 5
		}
		existingQueued, err := core.GetConversationDao().GetQueuedConversationMessages(conversation.ID.String())
		if err != nil {
			slog.Error("chains: failed to read queued messages", "error", err, "conversation_id", conversation.ID)
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{common.Error{Message: "unable to read queued messages"}}))
			return true
		}
		if len(existingQueued) >= maxQueued {
			slog.Warn("chains: maximum queued messages limit reached",
				"conversation_id", conversation.ID.String(),
				"queued_count", len(existingQueued),
				"max_limit", maxQueued,
			)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: fmt.Sprintf("Maximum queued messages limit reached (max: %d). Please wait for queued messages to process or cancel an existing queued message.", maxQueued),
				},
			}))
			return true
		}

	}

	queuedMessageId, err := queueConversationMessage(conversation, request, agentName)
	if err != nil {
		if errors.Is(err, core.ErrQueueFull) || errors.Is(err, core.ErrQueueInactive) {
			c.JSON(http.StatusConflict, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return true
		}
		slog.Error("chains: failed to queue message", "error", err, "conversation_id", conversation.ID.String())
		c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
			common.Error{Message: "failed to queue message: " + err.Error()},
		}))
		return true
	}
	slog.Info("chains: message queued for in-progress conversation", "conversation_id", conversation.ID.String(), "message_id", queuedMessageId.String())
	c.JSON(http.StatusAccepted, BuildApiResponse(core.NBAgentResponse{
		Response:       []string{"Your request has been queued and will be processed after the current task finishes."},
		Query:          request.Query,
		ConversationId: conversation.ID.String(),
		SessionId:      conversation.SessionID,
		MessageId:      queuedMessageId.String(),
		Status:         core.ConversationStatusQueued,
	}, nil))
	return true
}

// dispatchQueuedMessage is shared by FIFO completion and explicit Send Now.
// Persist failures as terminal messages so a live worker never strands a claim.
func dispatchQueuedMessage(parent *security.RequestContext, conversation core.Conversation, msg core.ConversationMessage) error {
	// Callers may hand over a request-scoped context; queued work outlives the
	// request, so detach it once here. The turn itself runs on a fresh context below.
	parent = security.NewRequestContext(context.WithoutCancel(parent.GetContext()), parent.GetSecurityContext(), parent.GetLogger(), parent.GetTracer(), parent.GetMeter())
	fail := func(err error) {
		parent.GetLogger().Error("chains: queued execution failed", "error", err, "message_id", msg.ID)
		applied, saveErr := core.GetConversationDao().FinalizeConversationMessage(msg.ConversationID.String(), msg.ID.String(), "Queued message could not be executed. Please retry this message.", core.ConversationStatusFailed)
		if saveErr != nil {
			parent.GetLogger().Error("chains: failed to persist queue failure", "error", saveErr)
			return
		}
		if !applied {
			return
		}
		// A failed dispatch may never reach the turn-completion path that claims the
		// next message, so claim here too or the rest of the queue is stranded. If that
		// path already claimed, this claim finds a turn in progress and returns nil.
		// Each failure consumes one queued message, bounded by the queue capacity.
		claimCtx, cancelClaim := context.WithTimeout(parent.GetContext(), 10*time.Second)
		defer cancelClaim()
		next, claimErr := core.GetConversationDao().ClaimNextQueuedMessage(claimCtx, msg.ConversationID.String())
		if claimErr != nil {
			parent.GetLogger().Error("chains: failed to claim next queued message", "error", claimErr, "conversation_id", msg.ConversationID)
			return
		}
		if next == nil {
			return
		}
		// Dispatch on its own goroutine so a run of failures neither nests calls nor
		// holds this worker while the next submission waits for a pool slot.
		logger := parent.GetLogger()
		go func(next core.ConversationMessage) {
			defer func() {
				if recovered := recover(); recovered != nil {
					logger.Error("chains: panic dispatching next queued message", "panic", recovered, "message_id", next.ID, "stack", string(debug.Stack()))
				}
			}()
			if dispatchErr := dispatchQueuedMessage(parent, conversation, next); dispatchErr != nil {
				logger.Error("chains: failed to dispatch next queued message", "error", dispatchErr, "message_id", next.ID)
			}
		}(*next)
	}
	submissionCtx, cancel := context.WithTimeout(context.Background(), time.Duration(config.Config.AsyncApiTimeoutSeconds)*time.Second)
	defer cancel()
	workerQueue := asyncUserOperationWorkerPool
	if msg.UserID == uuid.Nil {
		workerQueue = asyncOperationWorkerPool
	}
	err := workerQueue.Submit(submissionCtx, func() {
		defer func() {
			if recovered := recover(); recovered != nil {
				fail(fmt.Errorf("queued execution panic: %v", recovered))
			}
		}()
		sc, err := queuedMessageSecurityContext(conversation.TenantID.String(), msg.UserID)
		if err != nil {
			fail(err)
			return
		}
		if sc == nil || !sc.CanRunAI(msg.AccountID.String()) {
			fail(errors.New(errorUserAccessMessage))
			return
		}
		logger := slog.With("account_id", msg.AccountID, "conversation_id", msg.ConversationID, "message_id", msg.ID, "user_id", msg.UserID)
		ctx := security.NewRequestContext(context.Background(), sc, logger, parent.GetTracer(), parent.GetMeter())
		module := budget.ModuleForSession(conversation.SessionID)
		if exceeded, reason := budget.CheckBudgetLimitsForReply(sc.GetTenantId(), msg.AccountID.String(), module, logger); exceeded {
			fail(errors.New(reason))
			return
		}
		var msgConfig toolcore.NBQueryConfig
		if msg.MessageConfig != nil && *msg.MessageConfig != "" {
			if err := json.Unmarshal([]byte(*msg.MessageConfig), &msgConfig); err != nil {
				fail(err)
				return
			}
		}
		source := core.ConversationSourceUserInvestigation
		if conversation.Source != nil && *conversation.Source != "" {
			source = *conversation.Source
		}
		var agent core.NBAgent
		if profile := conversation.RunProfile; profile != nil {
			agent, err = pinRunAgent(ctx, profile, msg.AccountID.String(), nil)
		} else if msg.AgentName != nil && *msg.AgentName != "" {
			agent, _ = core.GetNBAgent(ctx, *msg.AgentName, msg.AccountID.String(), core.AgentStatusEnabled)
		} else {
			agent, err = agents.InferAgentOrHelp(ctx, msg.UserID.String(), msg.AccountID.String(), msg.ConversationID.String(), msg.Message, core.ConversationSessionRequestWithSource(source), core.ConversationSessionRequestWithConfig(msgConfig))
		}
		if err != nil || agent == nil {
			fail(fmt.Errorf("queued message agent unavailable: %v", err))
			return
		}
		var images []attachments.ImageAttachment
		if dao := attachments.GetAttachmentDAO(); dao != nil {
			saved, loadErr := dao.LoadAttachments(msg.ID.String(), msg.AccountID.String())
			if loadErr != nil {
				fail(loadErr)
				return
			}
			for _, attachment := range saved {
				images = append(images, attachments.ImageAttachment{Data: attachment.Data, MIMEType: attachment.MIMEType})
			}
		}
		channelContext := ""
		if msg.MessageContext != nil {
			channelContext = *msg.MessageContext
		}
		_, err = core.HandleConversationSessionRequest(ctx, agent, msg.UserID.String(), msg.AccountID.String(), conversation.SessionID, msg.Message,
			core.ConversationSessionRequestWithConversationId(uuid.NullUUID{UUID: msg.ConversationID, Valid: true}),
			core.ConversationSessionRequestWithMessageId(uuid.NullUUID{UUID: msg.ID, Valid: true}),
			// The atomic queue claim already reserved IN_PROGRESS for this message.
			core.ConversationSessionRequestWithQueuedDispatch(),
			core.ConversationSessionRequestWithSource(source), core.ConversationSessionRequestWithConfig(msgConfig),
			core.ConversationSessionRequestWithImages(images), core.ConversationSessionRequestWithChannelContext(channelContext))
		if err != nil {
			fail(err)
		}
	})
	if err != nil {
		fail(err)
	}
	return err
}

// respondUnavailableAgent answers a chat whose @-mentioned agent the account
// can't use, instead of letting another agent answer it. Reports whether it did.
func respondUnavailableAgent(c *gin.Context, err error, query, conversationId, sessionId string) bool {
	var unavailable *agents.UnavailableAgentError
	if !errors.As(err, &unavailable) {
		return false
	}
	c.JSON(http.StatusOK, BuildApiResponse(core.NBAgentResponse{
		Response:       []string{unavailable.Error()},
		Query:          query,
		ConversationId: conversationId,
		SessionId:      sessionId,
		Status:         core.ConversationStatusFailed,
	}, nil))
	return true
}

func handleCompletionApis(r *gin.Engine, tracer trace.Tracer, meter metric.Meter) {
	groupV2 := r.Group("/v1/completions")

	core.SetQueuedMessageDispatcher(func(ctx *security.RequestContext, _ core.NBAgent, conversation core.Conversation, msg core.ConversationMessage) {
		if err := dispatchQueuedMessage(ctx, conversation, msg); err != nil {
			slog.Error("chains: queued message dispatch failed", "error", err, "message_id", msg.ID)
		}
	})

	groupV2.POST("/chat", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_chat")
		timer := newAcceptTimer()
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		var request ConversationApiRequest
		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		trustBeeOrigin(c, &request.Config)
		// The source as sent, before an empty one is filled from the stored
		// conversation: a follow-up on an alert conversation is still a user turn.
		callerSource := request.Source

		if request.Query == "" && request.Resolution == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: query is required",
				},
			}))
			return
		}

		if len(request.Query) > 500000 {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: max query size can be 500000 characters",
				},
			}))
			return
		}

		if len(request.Images) > 0 {
			if err := attachments.ValidateImages(c.Request.Context(), request.Images); err != nil {
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: " + err.Error(),
					},
				}))
				return
			}
		}

		conversationId := uuid.NullUUID{}
		if request.ConversationId != "" {
			parsedUuid, err := uuid.Parse(request.ConversationId)
			if err != nil {
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: invalid conversation_id",
					},
				}))
				return
			}
			conversationId = uuid.NullUUID{
				UUID:  parsedUuid,
				Valid: true,
			}
		}

		// The conversation this request continues, when there is one: its
		// stored run profile decides whether the turn is a governed run.
		var existingConversation *core.Conversation
		if conversationId.Valid {
			conversation, err := core.GetConversationDao().GetConversation(request.ConversationId)
			if err != nil {
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: conversation_id not found",
					},
				}))
				return
			}
			existingConversation = &conversation

			if conversation.AccountID.String() != request.AccountId {
				c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{
					common.Error{
						Message: errorUserAccessMessage,
					},
				}))
				return
			}

			if request.SessionId == "" {
				request.SessionId = conversation.SessionID
			}

			if request.SessionId != conversation.SessionID {
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: invalid sessionId",
					},
				}))
				return
			}

			// A follow-up cancel (request.Resolution) or resume-by-agentId is an
			// in-flight commitment shouldSkipResumeForTerminalConversation always
			// lets through — must not be blocked here just because the parent
			// conversation was swept to KILLED in the meantime.
			isFollowupCompletion := request.Resolution != "" || request.AgentId != ""
			if conversation.Status != core.ConversationStatusInProgress && rejectIfConversationLocked(c, "/v1/completions/chat", conversation, isFollowupCompletion) {
				return
			}

			// use original source
			if request.Source == "" && conversation.Source != nil {
				request.Source = *conversation.Source
			}
		}

		if request.SessionId == "" {
			request.SessionId = uuid.New().String()
		}

		logger := slog.With("account_id", request.AccountId, "session_id", request.SessionId, "user_id", request.UserId)

		if request.ConversationId != "" {
			logger = logger.With("conversation_id", request.ConversationId)
		}
		timer.mark("prepare")
		// A closure, so the log uses logger as it is when the handler returns.
		defer func() { timer.log(logger, "/v1/completions/chat") }()
		ctx := context.WithoutCancel(c.Request.Context())
		// Optimization: Add a thread-safe resolution cache to the context to prevent redundant DB calls for LLM config
		ctx = context.WithValue(ctx, llmruntime.ContextKeyLLMResolution, llmruntime.NewLLMResolutionCache())

		agentContext, err := BuildContextFromPayload(ctx, c, &actionRequest, tracer, meter, logger)
		timer.mark("security_context")
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}
		c.Request = c.Request.WithContext(agentContext.GetContext())

		var agent core.NBAgent
		isNewConversation := false
		if request.ConversationId == "" {
			if request.SessionId != "" {
				// PARALLELIZE: Fetch conversation and history concurrently to save sequential DB tax
				var conv core.Conversation
				var chatHistory []map[string]string
				var wg sync.WaitGroup
				wg.Add(2)

				go func() {
					defer wg.Done()
					conv, _ = core.GetConversationDao().GetConversationBySession(request.AccountId, request.SessionId)
				}()

				go func() {
					defer wg.Done()
					// Pre-load history for InferAgentOrHelp optimization
					// Scope to the account and user to ensure fast lookup
					chatHistory, _ = core.GetConversationDao().LoadConversationMessages(request.AccountId, "", request.UserId, core.MessageTypeRoute, 1)
				}()

				wg.Wait()

				if conv.ID != uuid.Nil {
					request.ConversationId = conv.ID.String()
					existingConversation = &conv
					// Check if we can reuse the last agent from the pre-loaded history
					if len(chatHistory) > 0 && chatHistory[0]["response"] != "" {
						lastAgentName := strings.TrimSpace(chatHistory[0]["response"])
						if lastAgentName != "" && lastAgentName != core.RouterAgentName {
							if agent1, found := core.GetNBAgent(agentContext, lastAgentName, request.AccountId, core.AgentStatusEnabled); found {
								agent = agent1
								logger.Info("api: reusing last active agent from pre-loaded history", "agent_name", lastAgentName)
							}
						}
					}
				} else {
					isNewConversation = true
				}
			} else {
				isNewConversation = true
			}
			if request.ConversationId == "" {
				request.ConversationId = common.GenerateUUID()
			}
		}

		// Update conversationId variable for HandleConversationSessionRequest calls
		if request.ConversationId != "" {
			conversationId = uuid.NullUUID{
				UUID:  uuid.MustParse(request.ConversationId),
				Valid: true,
			}
		}

		if request.UserId == "" {
			request.UserId = agentContext.GetSecurityContext().GetUserId()
		} else if request.UserId != "" && request.UserId != agentContext.GetSecurityContext().GetUserId() && !agentContext.GetSecurityContext().IsSuperAdmin() {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}
		// Resolved before the queue branch so a queued message and an immediately
		// executed one attribute the same author.
		request.UserId = attributionUserId(agentContext.GetSecurityContext(), request.UserId)

		// Every request here runs the agent or resumes its run (or dismisses a
		// follow-up, which ends it): ai_misc Execute, whatever action name the
		// caller sends, so a Read or Write grant does none of it. Gating on the
		// endpoint, not on the gateway's action names, also covers the internal
		// callers (api-server, runbook-server, notifications-server send "chat")
		// and any action routed here later.
		if !agentContext.GetSecurityContext().CanRunAI(request.AccountId) {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		if !isNewConversation && refuseHiddenConversation(c, agentContext.GetSecurityContext(), request.ConversationId) {
			return
		}

		// An approval for a change on an alert needs write access (remediation_approval_gate.go).
		if refuseReadOnlyAlertApproval(c, agentContext, request) {
			return
		}
		// A pick of one of the alert's fixes is checked and worded by the server (remediation_pick.go).
		if !applyRemediationPick(c, agentContext, &request) {
			return
		}

		// Resolve a pending follow-up without answering it (dismiss/terminate).
		// Handled before budget checks — cancelling doesn't consume LLM budget.
		if request.Resolution != "" {
			// A step's approval card answers; it never dismisses (recordKeyedApprovalAnswer).
			if strings.TrimSpace(request.ExpectedConfirmationKey) != "" {
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "remediation: expected_confirmation_key can't be sent with a resolution"}}))
				return
			}
			body, status, err := handleFollowupCancel(agentContext, request)
			if err != nil {
				c.JSON(status, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
				return
			}
			c.JSON(status, BuildApiResponse(body, nil))
			return
		}

		// Check budget limits for tenant and account
		module := budget.ModuleForSession(request.SessionId)

		timer.mark("session_and_access")
		budgetExceeded := checkChatBudgetAndRespond(c, agentContext.GetSecurityContext().GetTenantId(), request.AccountId, request.SessionId, request.AgentId, agentContext.GetSecurityContext().GetUserId(), existingConversation, module, logger)
		timer.mark("budget")
		if budgetExceeded {
			return
		}

		// The note and surface of an answer to an approval in an alert's conversation (remediation_approval_note.go).
		if code, message := recordApprovalAnswer(agentContext, request); code != 0 {
			c.JSON(code, BuildApiResponse(nil, []error{common.Error{Message: message}}))
			return
		}
		// Judged once, here, and stored on the message row (queued or not): a resumed turn rebuilds its request
		// from the stored conversation, so nothing later can tell from the request.
		request.userChat = userChatMessage(request)

		// Queue only after identity, account access, and budget validation. Reload
		// here so session-based requests follow the same path as explicit IDs.
		if request.ConversationId != "" && request.AgentId == "" && request.Resolution == "" {
			if conversation, err := core.GetConversationDao().GetConversation(request.ConversationId); err == nil {
				if conversation.AccountID.String() != request.AccountId {
					c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
					return
				}
				// A governed run takes turns only from whom its owner allows,
				// refused here before a queued row is written.
				if conversation.RunProfile != nil && !core.MayActOnConversation(conversation, core.ActingUser(agentContext, request.UserId)) {
					c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
					return
				}
				if config.Config.QueuedMessagesEnabled && queueAdmits(conversation, &request) {
					if tryQueueConversationMessage(c, conversation, &request, "") {
						return
					}
				}
				if rejectIfConversationLocked(c, "chat", conversation, false) {
					return
				}
			}
		}

		if rejectUnfulfilledQueueRequest(c, &request) {
			return
		}

		// A governed run: the conversation's stored profile, or, for a new
		// conversation, the profile a valid run claim asks for. The run is
		// pinned to the profile's agent instead of being routed.
		runProfile, newRunProfile, claimErr := chatRunProfile(c, agentContext, existingConversation, request.AccountId)
		if claimErr != nil {
			logger.Warn("api: run claim refused", "error", claimErr)
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{claimErr}))
			return
		}
		if runProfile != nil && request.AgentId == "" {
			pinned, err := pinRunAgent(agentContext, runProfile, request.AccountId, agent)
			if err != nil {
				logger.Warn("api: governed run's agent not found", "agent_name", runProfile.Agent, "extension", runProfile.Extension)
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{errors.New("api: agent not found")}))
				return
			}
			agent = pinned
		}

		//TODO validate message_id and agent_id and if they are applicable && correct
		messageId := uuid.NullUUID{}
		if request.MessageId != "" {
			parsedUuid, err := uuid.Parse(request.MessageId)
			if err != nil {
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: invalid message_id",
					},
				}))
				return
			}
			messageId = uuid.NullUUID{
				UUID:  parsedUuid,
				Valid: true,
			}
		}
		agentId := uuid.NullUUID{}
		if request.AgentId != "" {
			parsedUuid, err := uuid.Parse(request.AgentId)
			if err != nil {
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: invalid agent_id",
					},
				}))
				return
			}
			agentId = uuid.NullUUID{
				UUID:  parsedUuid,
				Valid: true,
			}
		}
		//if agentId is available, then populate that agent
		if agentId.Valid {
			resolvedAgent, dto, walked, err := core.ResolveAgentByConversationAgentId(agentContext, agentId.UUID, request.AccountId)
			if err != nil {
				logger.Error("api: error resolving agent for followup resume", "error", err, "agent_id", request.AgentId)
				c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: unable to complete request, Please try again later",
					},
				}))
				return
			}
			if dto == nil {
				logger.Error("api: agent not found", "agent_id", request.AgentId)
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: agent not found",
					},
				}))
				return
			}
			if resolvedAgent == nil {
				logger.Error("api: agent not found", "agent_name", dto.AgentName, "agent_id", dto.ID.String())
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: agent not found",
					},
				}))
				return
			}
			if walked > 0 {
				// Sub-agent constructed on-the-fly by a tool wrapper (delegate_agent's
				// dynamicReActAgent today) — its agent_name isn't registered, so we
				// resumed via a registered ancestor. See ResolveAgentByConversationAgentId
				// for the full rationale.
				logger.Info("api: resumed unregistered dynamic sub-agent via registered ancestor",
					"original_agent_name", dto.AgentName,
					"original_agent_id", dto.ID.String(),
					"ancestor_agent_name", resolvedAgent.GetName(),
					"walked_levels", walked)
			}
			agent = resolvedAgent
		}

		source := core.ConversationSourceUserInvestigation
		if request.Source != "" {
			source = request.Source
		}
		timer.mark("queue_check")
		// Handle user conversation question to add context to the original question
		if agent == nil {
			agent, err = agents.InferAgentOrHelp(agentContext, request.UserId, request.AccountId, request.ConversationId, request.Query, core.ConversationSessionRequestWithSource(source), core.ConversationSessionRequestWithIsNewConversation(isNewConversation), core.ConversationSessionRequestWithConfig(request.Config))
			if respondUnavailableAgent(c, err, request.Query, request.ConversationId, request.SessionId) {
				return
			}
			if err != nil {
				logger.Error("api: error getting router chain", "error", err)
				c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: unable to complete request, Please try again later",
					},
				}))
				return
			}
		}

		if agent == nil {
			logger.Info("api: unable to identify intent", "error", err)
			c.JSON(http.StatusOK, BuildApiResponse(core.NBAgentResponse{
				Response: []string{"Unable to identify intent. My expertise is focused on Kubernetes, Helm, Events, Logs, Metrics, Recommendations, Software Development. Could you please provide more details or rephrase your question so I can better assist you?"},
				Status:   core.ConversationStatusFailed,
			}, nil))
			return
		}

		// Pre-check integrations only when the user explicitly invoked an agent
		// via @<name>. LLM-routed agents can be picked tentatively and the
		// planner already has its own missing-config error path; the @-mention
		// path is the one where the user expects a definitive yes/no upfront.
		if config.Config.AgentIntegrationPrecheckEnabled && runProfile == nil &&
			strings.HasPrefix(strings.TrimSpace(request.Query), "@") {
			if err := agents.EnsureAgentIntegrations(agentContext, agent, request.AccountId); err != nil {
				var missing *agents.MissingIntegrationError
				if errors.As(err, &missing) {
					logger.Info("api: agent missing required integration",
						"agent", missing.AgentName, "tools", missing.MissingTools)
					c.JSON(http.StatusOK, BuildApiResponse(core.NBAgentResponse{
						Response: []string{fmt.Sprintf(
							"@%s needs an integration to run. Configure one of: %s. Open Admin → Integrations to connect it.",
							missing.AgentName, strings.Join(missing.MissingTools, ", "))},
						AgentName:      agent.GetName(),
						Query:          request.Query,
						ConversationId: request.ConversationId,
						SessionId:      request.SessionId,
						Status:         core.ConversationStatusFailed,
					}, nil))
					return
				}
			}
		}

		// An agent bound to an extension runs only in that extension's runs.
		// Refused here, before any conversation or message row is written.
		if err := core.CheckAgentInRun(agent, runProfile); err != nil {
			logger.Warn("api: agent refused outside its run", "agent", agent.GetName(), "error", err)
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{err}))
			return
		}

		// Audit follow-up answers. Emit strictly when a follow-up is actually
		// pending (the agent is 'waiting') — a normal send that merely carries
		// agent_id/message_id has no pending follow-up and must not be logged as
		// an answer. Clarification answers are audited for web sources only;
		// write approvals for every source (alert conversations, Slack, automations),
		// with the approving user, so every approved change has a record of who
		// approved it.
		if !isNewConversation && (request.AgentId != "" || request.MessageId != "") {
			if info, perr := core.GetPendingFollowupInfo(request.AgentId, request.AccountId, request.ConversationId); perr != nil {
				logger.Warn("chat audit: failed to load pending followup info", "error", perr, "agent_id", request.AgentId)
			} else if info != nil && (info.IsToolConfirmation || isWebChatSource(source)) {
				chatState := followupAuditState(info, request.Query)
				chatEventType := audit.EventTypeChatClarificationRespond
				if info.IsToolConfirmation {
					chatEventType = audit.EventTypeChatToolConfirmationRespond
					// The signed-in identity that answered; request.UserId is
					// rewritten to the system user for a super admin with no
					// grant in this tenant.
					approverUserID := ""
					if sc := agentContext.GetSecurityContext(); sc != nil {
						approverUserID = sc.GetUserId()
					}
					chatState["approver_user_id"] = approverUserID
					chatState["source"] = string(source)
				}
				emitChatActionAudit(agentContext, chatEventType, audit.EventActionUpdate, request.AccountId, request.UserId, request.ConversationId, request.SessionId, source, nil, chatState)
			}
		}

		timer.mark("routing")
		// Execute the agent
		handleRequestExecution(c, agentContext, request.Async, request.UserId, "chains_chat", logger, func(ctx *security.RequestContext) (core.NBAgentResponse, error) {
			return core.HandleConversationSessionRequest(ctx, agent, request.UserId, request.AccountId, request.SessionId, request.Query, core.ConversationSessionRequestWithSource(source), core.ConversationSessionRequestWithCallerSource(callerSource), core.ConversationSessionRequestWithConversationId(conversationId), core.ConversationSessionRequestWithMessageId(messageId), core.ConversationSessionRequestWithAgentId(agentId), core.ConversationSessionRequestWithConfig(request.Config), core.ConversationSessionRequestWithClientTools(request.ClientTools), core.ConversationSessionRequestWithCapabilities(request.Capabilities), core.ConversationSessionRequestWithIsNewConversation(isNewConversation), core.ConversationSessionRequestWithImages(request.Images), core.ConversationSessionRequestWithChannelContext(request.ChannelContext), core.ConversationSessionRequestWithChannelContextRefs(request.ChannelContextRefs), core.ConversationSessionRequestWithReplyRef(request.ReplyRef), core.ConversationSessionRequestWithAskerRef(request.AskerRef), core.ConversationSessionRequestWithRunProfile(newRunProfile), core.ConversationSessionRequestWithPlatform(request.Platform), core.ConversationSessionRequestWithUserChatOrigin(request.userChat))
		}, core.NBAgentResponse{
			Response:       []string{"Your request has been received and will be processed asynchronously."},
			Query:          request.Query,
			AgentName:      agent.GetName(),
			ConversationId: request.ConversationId,
			SessionId:      request.SessionId,
			Status:         core.ConversationStatusInProgress,
		})
	})

	// /chat/auto - third-party endpoint that auto-resolves account_id from query text.
	// When account_id is provided, it delegates directly to the main /chat flow.
	// When account_id is absent, it resolves the account via conversation context
	// or query text matching, then continues with the standard execution flow.
	groupV2.POST("/chat/auto", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_chat_auto")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		var request ConversationApiRequest
		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		trustBeeOrigin(c, &request.Config)
		// Only /v1/completions/chat checks the step an answer names (recordKeyedApprovalAnswer); here it would be
		// dropped and the agent would answer whatever it waits on now.
		if strings.TrimSpace(request.ExpectedConfirmationKey) != "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "remediation: expected_confirmation_key is accepted only by /v1/completions/chat"}}))
			return
		}
		// The source as sent, before an empty one is filled from the stored
		// conversation: a follow-up on an alert conversation is still a user turn.
		callerSource := request.Source

		if request.Query == "" {
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: query is required",
				},
			}))
			return
		}

		if len(request.Query) > 500000 {
			c.JSON(400, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: max query size can be 500000 characters",
				},
			}))
			return
		}

		conversationId := uuid.NullUUID{}
		if request.ConversationId != "" {
			parsedUuid, err := uuid.Parse(request.ConversationId)
			if err != nil {
				c.JSON(400, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: invalid conversation_id",
					},
				}))
				return
			}
			conversationId = uuid.NullUUID{
				UUID:  parsedUuid,
				Valid: true,
			}
		}

		// Auto-resolve account_id when not provided
		if request.AccountId == "" {
			earlyCtx := context.WithoutCancel(c.Request.Context())
			earlyAgentContext, earlyErr := BuildContextFromPayload(earlyCtx, c, &actionRequest, tracer, meter, slog.Default())
			if earlyErr != nil {
				slog.Error("chat_auto: failed to build security context", "error", earlyErr)
				c.JSON(401, BuildApiResponse(nil, []error{
					common.Error{
						Message: earlyErr.Error(),
					},
				}))
				return
			}

			// Strategy 1: Inherit account from existing conversation
			if conversationId.Valid {
				conversation, convErr := core.GetConversationDao().GetConversation(request.ConversationId)
				if convErr == nil && conversation.AccountID != uuid.Nil {
					request.AccountId = conversation.AccountID.String()
					slog.Info("chat_auto: resolved from conversation", "account_id", request.AccountId)
				}
			}

			// Strategy 2: Resolve from query text via string matching
			if request.AccountId == "" {
				result, resolveErr := resolveAccountForRequest(earlyAgentContext, request.Query)
				if resolveErr != nil {
					c.JSON(resolveErr.StatusCode, BuildApiResponse(nil, []error{
						common.Error{
							Message: resolveErr.Message,
						},
					}))
					return
				}
				if result.Followup != nil {
					c.JSON(200, BuildApiResponse(*result.Followup, nil))
					return
				}
				request.AccountId = result.AccountId
			}

			if request.AccountId == "" {
				c.JSON(400, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: unable to resolve account from query",
					},
				}))
				return
			}
		}

		// From here, account_id is resolved — standard chat execution flow
		if conversationId.Valid {
			conversation, err := core.GetConversationDao().GetConversation(request.ConversationId)
			if err != nil {
				c.JSON(400, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: conversation_id not found",
					},
				}))
				return
			}

			if conversation.AccountID.String() != request.AccountId {
				c.JSON(403, BuildApiResponse(nil, []error{
					common.Error{
						Message: errorUserAccessMessage,
					},
				}))
				return
			}

			if request.SessionId == "" {
				request.SessionId = conversation.SessionID
			}

			if request.SessionId != conversation.SessionID {
				c.JSON(400, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: invalid sessionId",
					},
				}))
				return
			}

			// See the matching comment in /v1/completions/chat: agentId-resume of a
			// pending followup must stay allowed on a KILLED conversation.
			isFollowupCompletion := request.AgentId != ""
			if conversation.Status != core.ConversationStatusInProgress && rejectIfConversationLocked(c, "/v1/completions/chat/auto", conversation, isFollowupCompletion) {
				return
			}

			// use original source
			if request.Source == "" && conversation.Source != nil {
				request.Source = *conversation.Source
			}
		}

		if request.ConversationId == "" {
			if request.SessionId != "" {
				conversation, err := core.GetConversationDao().GetConversationBySession(request.AccountId, request.SessionId)
				if err == nil && conversation.ID != uuid.Nil {
					request.ConversationId = conversation.ID.String()
				}
			}
			if request.ConversationId == "" {
				request.ConversationId = common.GenerateUUID()
			}
		}

		if request.SessionId == "" {
			request.SessionId = uuid.New().String()
		}

		logger := slog.With("account_id", request.AccountId, "session_id", request.SessionId, "user_id", request.UserId)

		if request.ConversationId != "" {
			logger = logger.With("conversation_id", request.ConversationId)
		}
		ctx := context.WithoutCancel(c.Request.Context())
		c.Request = c.Request.WithContext(ctx)
		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(401, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		// Update conversationId variable for HandleConversationSessionRequest calls
		if request.ConversationId != "" {
			conversationId = uuid.NullUUID{
				UUID:  uuid.MustParse(request.ConversationId),
				Valid: true,
			}
		}

		if request.UserId == "" {
			request.UserId = agentContext.GetSecurityContext().GetUserId()
		} else if request.UserId != "" && request.UserId != agentContext.GetSecurityContext().GetUserId() {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		// Check if user has access to account
		if !agentContext.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) {
			c.JSON(403, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		if refuseHiddenReference(c, agentContext.GetSecurityContext(), request.AccountId, request.ConversationId, request.SessionId) {
			return
		}

		// Check budget limits for tenant and account
		module := budget.ModuleForSession(request.SessionId)

		if checkChatBudgetAndRespond(c, agentContext.GetSecurityContext().GetTenantId(), request.AccountId, request.SessionId, request.AgentId, agentContext.GetSecurityContext().GetUserId(), nil, module, logger) {
			return
		}

		// Queue only after identity, account access, and budget validation. Reload
		// here so session-based requests follow the same path as explicit IDs.
		if request.ConversationId != "" && request.AgentId == "" && request.Resolution == "" {
			if conversation, err := core.GetConversationDao().GetConversation(request.ConversationId); err == nil {
				if conversation.AccountID.String() != request.AccountId {
					c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
					return
				}
				if config.Config.QueuedMessagesEnabled && queueAdmits(conversation, &request) {
					if tryQueueConversationMessage(c, conversation, &request, "") {
						return
					}
				}
				if rejectIfConversationLocked(c, "chat", conversation, false) {
					return
				}
			}
		}

		if rejectUnfulfilledQueueRequest(c, &request) {
			return
		}

		//TODO validate message_id and agent_id and if they are applicable && correct
		messageId := uuid.NullUUID{}
		if request.MessageId != "" {
			parsedUuid, err := uuid.Parse(request.MessageId)
			if err != nil {
				c.JSON(400, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: invalid message_id",
					},
				}))
				return
			}
			messageId = uuid.NullUUID{
				UUID:  parsedUuid,
				Valid: true,
			}
		}
		agentId := uuid.NullUUID{}
		if request.AgentId != "" {
			parsedUuid, err := uuid.Parse(request.AgentId)
			if err != nil {
				c.JSON(400, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: invalid agent_id",
					},
				}))
				return
			}
			agentId = uuid.NullUUID{
				UUID:  parsedUuid,
				Valid: true,
			}
		}
		var agent core.NBAgent
		//if agentId is available, then populate that agent
		if agentId.Valid {
			agents, err := core.GetConversationDao().ListConversationAgents("", agentId.UUID.String())
			if err != nil {
				logger.Error("api: error getting router chain", "error", err)
				c.JSON(500, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: unable to complete request, Please try again later",
					},
				}))
				return
			}
			if len(agents) == 0 {
				logger.Error("api: agent not found", "agent_id", request.AgentId)
				c.JSON(400, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: agent not found",
					},
				}))
				return
			}
			agentDto := agents[0]
			agent1, found := core.GetNBAgent(agentContext, agentDto.AgentName, request.AccountId, core.AgentStatusEnabled)
			if !found {
				logger.Error("api: agent not found", "agent_name", agentDto.AgentName)
				c.JSON(400, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: agent not found",
					},
				}))
				return
			}
			agent = agent1
		}

		source := core.ConversationSourceUserInvestigation
		if request.Source != "" {
			source = request.Source
		}
		// Handle user conversation question to add context to the original question
		if agent == nil {
			agent, err = agents.InferAgentOrHelp(agentContext, request.UserId, request.AccountId, request.ConversationId, request.Query, core.ConversationSessionRequestWithSource(source), core.ConversationSessionRequestWithConfig(request.Config))
			if respondUnavailableAgent(c, err, request.Query, request.ConversationId, request.SessionId) {
				return
			}
			if err != nil {
				logger.Error("api: error getting router chain", "error", err)
				c.JSON(500, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: unable to complete request, Please try again later",
					},
				}))
				return
			}
		}

		if agent == nil {
			logger.Info("api: unable to identify intent", "error", err)
			c.JSON(200, BuildApiResponse(core.NBAgentResponse{
				Response: []string{"Unable to identify intent. My expertise is focused on Kubernetes, Helm, Events, Logs, Metrics, Recommendations, Software Development. Could you please provide more details or rephrase your question so I can better assist you?"},
				Status:   core.ConversationStatusFailed,
			}, nil))
			return
		}

		// Execute the agent
		if *request.Async {
			submissionCtx, cancel := context.WithTimeout(context.Background(), time.Duration(config.Config.AsyncApiTimeoutSeconds)*time.Second)
			defer cancel()

			workerQueue := asyncUserOperationWorkerPool
			if request.UserId == "" || request.UserId == uuid.Nil.String() {
				workerQueue = asyncOperationWorkerPool
			}

			err = workerQueue.Submit(submissionCtx, func() {
				_, executeErr := core.HandleConversationSessionRequest(agentContext, agent, request.UserId, request.AccountId, request.SessionId, request.Query, core.ConversationSessionRequestWithSource(source), core.ConversationSessionRequestWithCallerSource(callerSource), core.ConversationSessionRequestWithConversationId(conversationId), core.ConversationSessionRequestWithMessageId(messageId), core.ConversationSessionRequestWithAgentId(agentId), core.ConversationSessionRequestWithConfig(request.Config), core.ConversationSessionRequestWithClientTools(request.ClientTools), core.ConversationSessionRequestWithCapabilities(request.Capabilities))
				if executeErr != nil {
					logger.Error("api: error executing chain asynchronously", "error", executeErr)
				} else {
					logger.Info("api: async request completed")
				}
			})
			if err != nil {
				common.MetricsApiRequestsFailedTotal("chains_chat_auto", "timedout")
				c.JSON(503, BuildApiResponse(nil, []error{common.Error{Message: "api: unable to queue request, please try again later"}}))
				return
			}
			c.JSON(202, BuildApiResponse(core.NBAgentResponse{
				Response:       []string{"Your request has been received and will be processed asynchronously."},
				Query:          request.Query,
				AgentName:      agent.GetName(),
				ConversationId: request.ConversationId,
				SessionId:      request.SessionId,
				Status:         core.ConversationStatusInProgress,
			}, nil))
		} else {
			chainResponse, executeErr := core.HandleConversationSessionRequest(agentContext, agent, request.UserId, request.AccountId, request.SessionId, request.Query, core.ConversationSessionRequestWithSource(source), core.ConversationSessionRequestWithCallerSource(callerSource), core.ConversationSessionRequestWithConversationId(conversationId), core.ConversationSessionRequestWithMessageId(messageId), core.ConversationSessionRequestWithAgentId(agentId), core.ConversationSessionRequestWithConfig(request.Config), core.ConversationSessionRequestWithClientTools(request.ClientTools), core.ConversationSessionRequestWithCapabilities(request.Capabilities))
			if executeErr != nil {
				logger.Error("api: error executing chain", "error", executeErr)
				c.JSON(500, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: unable to complete request, please try again later",
					},
				}))
				return
			}
			c.JSON(200, BuildApiResponse(chainResponse, nil))
		}
	})

	groupV2.POST("/chat_suggestions", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_chat_suggestions")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		var request core.ConversationSuggestionRequest
		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		err = common.ValidateStruct(request)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		_, err = uuid.Parse(request.ConversationId)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: invalid conversation_id",
				},
			}))
			return
		}

		_, err = uuid.Parse(request.MessageId)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: invalid message_id",
				},
			}))
			return
		}

		_, err = uuid.Parse(request.AccountId)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: invalid account_id",
				},
			}))
			return
		}

		message, err := core.GetConversationDao().GetConversationMessage(request.MessageId, request.AccountId, request.ConversationId)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: message_id not found",
				},
			}))
			return
		}

		if message.Status == core.ConversationStatusInProgress {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: message is in progress",
				},
			}))
			return
		}

		logger := slog.With("account_id", request.AccountId, "conversation_id", request.ConversationId, "user_id", request.UserId)

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		if request.UserId == "" {
			request.UserId = agentContext.GetSecurityContext().GetUserId()
		}

		// Check if user has access to account — honor a dynamic-RBAC
		// ai_conversations:Read grant in addition to built-in account roles
		// (ai_list_conversation_suggestions classifies to ai_conversations).
		if !agentContext.GetSecurityContext().CanReadAccountData(request.AccountId, "ai_conversations") {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		// A hidden conversation's message answers as the wrong id does above.
		if err := core.RequireConversationVisible(agentContext.GetSecurityContext(), request.ConversationId); err != nil {
			if !errors.Is(err, core.ErrConversationNotFound) {
				logger.Error("api: unable to check conversation visibility", "error", err, "conversation_id", request.ConversationId)
				c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{errConversationVisibilityCheck}))
				return
			}
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: message_id not found",
				},
			}))
			return
		}

		//TODO validate message_id and agent_id and if they are applicable && correct
		_, err = uuid.Parse(request.MessageId)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: invalid message_id",
				},
			}))
			return
		}

		// Suggestions already stored on the message cost no LLM call, so serve them
		// before the budget check — a tenant-month spend aggregate (~0.8 s) that
		// every repeat request used to pay for nothing.
		if stored, ok := core.StoredConversationSuggestions(agentContext, request, message); ok {
			c.JSON(http.StatusOK, BuildApiResponse(stored, nil))
			return
		}

		// Check budget limits for tenant and account
		if budget.CheckBudgetAndRespond(c, agentContext.GetSecurityContext().GetTenantId(), request.AccountId, budget.ModuleUserInvestigation, logger) {
			return
		}

		suggestionResponse, executeErr := core.HandleConversationSuggestionRequest(agentContext, request)
		if executeErr != nil {
			logger.Error("api: error executing chain", "error", executeErr)
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: unable to complete request, please try again later",
				},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(suggestionResponse, nil))
	})

	groupV2.POST("/chat_stop", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_chat_stop")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		var request ConversationTerminateApiRequest
		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		logger := slog.With("account_id", request.AccountId, "conversation_id", request.ConversationId, "user_id", request.UserId)

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		if !agentContext.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
			!grantedRun(agentContext.GetSecurityContext(), request.AccountId, moduleAiMisc) {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		if request.ConversationId == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: conversation_id is required to stop the investigation",
				},
			}))
			return
		}

		// TerminateConversation writes to a UUID column — a malformed id would
		// otherwise reach Postgres and surface as an unhandled 500 with a raw
		// `invalid input syntax for type uuid` message. Validate at the RPC
		// boundary so the caller gets a 400 with a clean reason, matching the
		// pattern used elsewhere in this file (e.g. /chat, /chat_suggestions).
		if _, err := uuid.Parse(request.ConversationId); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: invalid conversation_id",
				},
			}))
			return
		}

		if refuseHiddenConversation(c, agentContext.GetSecurityContext(), request.ConversationId) {
			return
		}

		err = core.GetConversationDao().TerminateConversation(agentContext, request.AccountId, request.ConversationId)
		if err != nil {
			logger.Error("api: error terminating conversation message", "error", err)
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		c.JSON(http.StatusOK, BuildApiResponse(map[string]string{"status": "terminated"}, nil))
	})

	// metricsQueryHandler generates ONE provider-native metrics query from a natural
	// language question — Elasticsearch DSL, a Datadog query or PromQL, whichever the
	// account's metrics backend speaks. It does not execute it.
	metricsQueryHandler := func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_prometheus_query")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		var request ConversationApiRequest
		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		trustBeeOrigin(c, &request.Config)

		if request.Query == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: query is required",
				},
			}))
			return
		}

		if request.ConversationId == "" {
			request.ConversationId = uuid.New().String()
		}

		logger := slog.With("account_id", request.AccountId, "conversation_id", request.ConversationId, "user_id", request.UserId)
		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		if request.UserId == "" {
			request.UserId = agentContext.GetSecurityContext().GetUserId()
		}

		// Check if user has access to account
		if !agentContext.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
			!grantedRun(agentContext.GetSecurityContext(), request.AccountId, moduleAiGeneration) {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		if refuseHiddenReference(c, agentContext.GetSecurityContext(), request.AccountId, request.ConversationId, request.ConversationId) {
			return
		}

		source := core.ConversationSourcePrometheusQuery
		if request.Source != "" {
			source = request.Source
		}

		logger.Info("api: processing request", "request", slog.AnyValue(request))

		// Provider-aware query generation: the account's metrics backend decides the
		// query language, so an ES account gets ES DSL rather than the PromQL this
		// handler used to return unconditionally. Resolved before the budget check so
		// an unsupported provider costs the tenant nothing.
		metricsQueryChain, err := agents.NewMetricsQueryAgent(agentContext, request.AccountId, request.Index)
		if err != nil {
			logger.Error("api: unable to build metrics query agent", "error", err.Error())
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		// Check budget limits for tenant and account
		if budget.CheckBudgetAndRespond(c, agentContext.GetSecurityContext().GetTenantId(), request.AccountId, budget.ModuleUserInvestigation, logger) {
			return
		}

		if request.SessionId == "" {
			request.SessionId = request.ConversationId
		}

		handleRequestExecution(c, agentContext, request.Async, request.UserId, "chains_prometheus_query", logger, func(ctx *security.RequestContext) (core.NBAgentResponse, error) {
			return core.HandleConversationSessionRequest(ctx, metricsQueryChain, request.UserId, request.AccountId, request.ConversationId, request.Query, core.ConversationSessionRequestWithSource(source))
		}, core.NBAgentResponse{
			Response:       []string{},
			Query:          request.Query,
			ConversationId: request.ConversationId,
			SessionId:      request.SessionId,
			Status:         core.ConversationStatusInProgress,
		})
	}

	groupV2.POST("/metrics-query", metricsQueryHandler)

	groupV2.POST("/dashboard-generate", dashboardGenerateHandler(tracer, meter))

	// Deprecated alias for /metrics-query, kept because the app and llm-server deploy
	// independently: during a rollout an app still on the old build calls this path,
	// and removing it would 404 every AI-tab request until both services land. Delete
	// once no deployed app references it.
	groupV2.POST("/prometheus-query", metricsQueryHandler)

	groupV2.POST("/log-query", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_log_query")
		var request ConversationApiRequest
		var actionRequest ActionRequest
		err := c.ShouldBindJSON(&actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}
		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}
		trustBeeOrigin(c, &request.Config)

		if request.ConversationId == "" {
			request.ConversationId = uuid.New().String()
		}
		logger := slog.With("account_id", request.AccountId, "conversation_id", request.ConversationId, "user_id", request.UserId)
		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		if request.UserId == "" {
			request.UserId = agentContext.GetSecurityContext().GetUserId()
		}

		// Call the HasAccess method
		if !agentContext.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
			!grantedRun(agentContext.GetSecurityContext(), request.AccountId, moduleAiGeneration) {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		if refuseHiddenReference(c, agentContext.GetSecurityContext(), request.AccountId, request.ConversationId, request.ConversationId) {
			return
		}

		logger.Info("api: processing request", "request", slog.AnyValue(request))

		source := core.ConversationSourceLogQuery
		if request.Source != "" {
			source = request.Source
		}

		var logQueryChain = agents.NewLogQueryAgent(request.AccountId, request.LogProvider, request.Index, request.Limit)
		// Check budget limits for tenant and account
		module := budget.ModuleForSession(request.SessionId)

		if budget.CheckBudgetAndRespond(c, agentContext.GetSecurityContext().GetTenantId(), request.AccountId, module, logger) {
			return
		}

		if request.SessionId == "" {
			request.SessionId = request.ConversationId
		}

		handleRequestExecution(c, agentContext, request.Async, request.UserId, "chains_log_query", logger, func(ctx *security.RequestContext) (core.NBAgentResponse, error) {
			return core.HandleConversationSessionRequest(ctx, logQueryChain, request.UserId, request.AccountId, request.ConversationId, request.Query, core.ConversationSessionRequestWithSource(source))
		}, core.NBAgentResponse{
			Response:       []string{},
			Query:          request.Query,
			ConversationId: request.ConversationId,
			SessionId:      request.SessionId,
			Status:         core.ConversationStatusInProgress,
		})
	})

	groupV2.POST("/workflow-generate", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_workflow_generate")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		var request ConversationApiRequest
		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		trustBeeOrigin(c, &request.Config)

		if request.Query == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: query is required",
				},
			}))
			return
		}

		conversationId := uuid.NullUUID{}
		if request.ConversationId != "" {
			parsedUuid, err := uuid.Parse(request.ConversationId)
			if err != nil {
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: invalid conversation_id",
					},
				}))
				return
			}
			conversationId = uuid.NullUUID{
				UUID:  parsedUuid,
				Valid: true,
			}
		}

		if conversationId.Valid {
			conversation, err := core.GetConversationDao().GetConversation(request.ConversationId)
			if err != nil {
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: conversation_id not found",
					},
				}))
				return
			}

			if conversation.AccountID.String() != request.AccountId {
				c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{
					common.Error{
						Message: errorUserAccessMessage,
					},
				}))
				return
			}

			if request.SessionId == "" {
				request.SessionId = conversation.SessionID
			}

			if request.SessionId != conversation.SessionID {
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: invalid sessionId",
					},
				}))
				return
			}

			// No followup-completion exemption here: this endpoint's agentId feeds
			// ConversationSessionRequestWithAgentId, not a followup-resume lookup.
			if rejectIfConversationLocked(c, "/v1/completions/workflow-generate", conversation, false) {
				return
			}

			// use original source
			if request.Source == "" && conversation.Source != nil {
				request.Source = *conversation.Source
			}
		}

		messageId := uuid.NullUUID{}
		if request.MessageId != "" {
			parsedUuid, err := uuid.Parse(request.MessageId)
			if err != nil {
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: invalid message_id",
					},
				}))
				return
			}
			messageId = uuid.NullUUID{
				UUID:  parsedUuid,
				Valid: true,
			}
		}
		agentId := uuid.NullUUID{}
		if request.AgentId != "" {
			parsedUuid, err := uuid.Parse(request.AgentId)
			if err != nil {
				c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: invalid agent_id",
					},
				}))
				return
			}
			agentId = uuid.NullUUID{
				UUID:  parsedUuid,
				Valid: true,
			}
		}

		if request.SessionId == "" {
			request.SessionId = uuid.New().String()
		}

		logger := slog.With("account_id", request.AccountId, "session_id", request.SessionId, "user_id", request.UserId)
		if request.ConversationId != "" {
			logger = logger.With("conversation_id", request.ConversationId)
		}

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		if request.UserId == "" {
			request.UserId = agentContext.GetSecurityContext().GetUserId()
		}

		// Check if user has access to account
		if !agentContext.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
			!grantedRun(agentContext.GetSecurityContext(), request.AccountId, moduleAiGeneration) {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		if conversationId.Valid && refuseHiddenConversation(c, agentContext.GetSecurityContext(), request.ConversationId) {
			return
		}

		source := core.ConversationSourceWorkflowBuilder
		if request.Source != "" {
			source = request.Source
		}

		logger.Info("api: processing request", "request", slog.AnyValue(request))

		chain, found := core.GetNBAgent(agentContext, agents.WorkflowBuilderAgentName, request.AccountId, core.AgentStatusEnabled)
		if !found {
			logger.Error("api: agent not found", "agent_name", agents.WorkflowBuilderAgentName)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: agent not found",
				},
			}))
			return
		}

		// Check budget limits for tenant and account
		if budget.CheckBudgetAndRespond(c, agentContext.GetSecurityContext().GetTenantId(), request.AccountId, budget.ModuleUserInvestigation, logger) {
			return
		}

		handleRequestExecution(c, agentContext, request.Async, request.UserId, "chains_workflow_generate", logger, func(ctx *security.RequestContext) (core.NBAgentResponse, error) {
			return core.HandleConversationSessionRequest(ctx, chain, request.UserId, request.AccountId, request.SessionId, request.Query, core.ConversationSessionRequestWithSource(source), core.ConversationSessionRequestWithConversationId(conversationId), core.ConversationSessionRequestWithMessageId(messageId), core.ConversationSessionRequestWithAgentId(agentId), core.ConversationSessionRequestWithEnableQueryRefinement(false), core.ConversationSessionRequestWithConfig(request.Config))
		}, core.NBAgentResponse{
			Response:       []string{"Your request has been received and will be processed asynchronously."},
			Query:          request.Query,
			AgentName:      chain.GetName(),
			ConversationId: request.ConversationId,
			SessionId:      request.SessionId,
			Status:         core.ConversationStatusInProgress,
		})
	})

	groupV2.POST("/prompt-refinement", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_prompt_refinement")
		var request ConversationApiRequest
		err := c.ShouldBindJSON(&request)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		logger := slog.With("account_id", request.AccountId, "conversation_id", request.ConversationId, "user_id", request.UserId)
		agentContext, err := buildContextFromRequestPayload(c.Request.Context(), c, map[string]string{"account_id": request.AccountId, "user_id": request.UserId}, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		// Check if user has access to account
		if !agentContext.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		if refuseHiddenReference(c, agentContext.GetSecurityContext(), request.AccountId, request.ConversationId, request.ConversationId) {
			return
		}

		// Check budget limits for tenant and account
		if budget.CheckBudgetAndRespond(c, agentContext.GetSecurityContext().GetTenantId(), request.AccountId, budget.ModuleUserInvestigation, logger) {
			return
		}

		logger.Info("api: processing request", "request", slog.AnyValue(request))
		chain, found := core.GetNBAgent(agentContext, agents.PromptRefinementAgentName, request.AccountId, core.AgentStatusEnabled)
		if !found {
			logger.Error("api: agent not found", "agent_name", agents.PromptRefinementAgentName)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: agent not found",
				},
			}))
			return
		}

		source := core.ConversationSourceUserInvestigation
		if request.Source != "" {
			source = request.Source
		}
		resp, err := core.HandleConversationSessionRequest(agentContext, chain, request.UserId, request.AccountId, request.ConversationId, request.Query, core.ConversationSessionRequestWithSource(source))
		if err != nil {
			logger.Error(errorAuditMessage, "error", err)
			c.JSON(http.StatusInternalServerError, BuildApiResponse(resp, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		c.JSON(http.StatusOK, BuildApiResponse(resp, nil))
	})

	groupV2.POST("/conversation-usage-metrics", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_conversation_usage_metrics")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		var request analytics.ConversationUsageMetricsRequest
		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		logger := slog.With("account_id", request.AccountId, "conversation_id", request.ConversationId, "user_id", request.UserId)

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		if request.ConversationId == "" && (request.SessionId == "" || request.AccountId == "") {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: conversation_id, or session_id and account_id, is required",
				},
			}))
			return
		}

		data, err := analytics.HandleConversationUsageMetricsApi(agentContext, request)

		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	groupV2.POST("/conversation-time-aggregates", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_conversation_time_aggregates")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		var request analytics.ConversationTimeAggregatesRequest
		var actionRequest ActionRequest
		if err = common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		if err = common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		logger := slog.With("account_ids", request.AccountIds, "user_id", request.UserId)

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		// account_ids is intentionally optional. The handler falls back to every
		// account the caller's session is permitted to read, matching the
		// multi-account roll-up the troubleshoot widget needs. Authorization
		// of any explicit account_ids happens inside the handler.
		if request.StartDate == "" || request.EndDate == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: start_date and end_date are required"},
			}))
			return
		}

		data, err := analytics.HandleConversationTimeAggregatesApi(agentContext, request)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	// usage-metrics backs the AI Cost Analyser Overview + Models screens: KPI
	// totals plus one cost breakdown per requested group_by dimension
	// (model/provider/source/agent/status/user/account), all off one filter.
	// Pass several dimensions for the whole Overview in one call, or one for a
	// single cut, or none for the KPI cards only.
	groupV2.POST("/usage-metrics", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_usage_metrics")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var request analytics.UsageMetricsRequest
		var actionRequest ActionRequest
		if err = common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		if err = common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		logger := slog.With("user_id", request.UserId, "group_by", request.GroupBy)

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		if request.StartDate == "" || request.EndDate == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: start_date and end_date are required"},
			}))
			return
		}

		data, err := analytics.HandleUsageMetricsApi(agentContext, request)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	// ai-account-report backs the Cost Analyser dashboard's Accounts tab: the
	// consolidated daily/MTD/prev-month cost report, one row per account. Same
	// computation (core.GetAiCostAccountReport) as the Slack daily digest and
	// the Nubi cost-report agent, so all three surfaces reconcile.
	groupV2.POST("/ai-account-report", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_ai_account_report")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var request analytics.AiCostAccountReportRequest
		var actionRequest ActionRequest
		if err = common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		if err = common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		logger := slog.With("account_ids", request.AccountIds, "reference_date", request.ReferenceDate)

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		if request.ReferenceDate == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: reference_date is required"},
			}))
			return
		}

		data, err := analytics.HandleAiCostAccountReportApi(agentContext, request)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	// usage-filters returns the option-sets that populate the Cost Analyser
	// filter bar (distinct sources/models/providers/agents/statuses/users in
	// the window + the caller's accessible accounts).
	groupV2.POST("/usage-filters", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_usage_filters")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var request analytics.UsageFiltersRequest
		var actionRequest ActionRequest
		if err = common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		if err = common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		if request.StartDate == "" || request.EndDate == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: start_date and end_date are required"},
			}))
			return
		}

		data, err := analytics.HandleUsageFiltersApi(agentContext, request)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	// usage-conversations is the Cost Analyser explorer: a filtered, sorted,
	// paginated list of conversations with per-conversation cost/model/token
	// rollups plus filter-wide KPI totals for the header.
	groupV2.POST("/usage-conversations", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_usage_conversations")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var request analytics.ListConversationCostsRequest
		var actionRequest ActionRequest
		if err = common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		if err = common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		logger := slog.With("user_id", request.UserId, "sort_by", request.SortBy)

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		if request.StartDate == "" || request.EndDate == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: start_date and end_date are required"},
			}))
			return
		}

		data, err := analytics.HandleListConversationCostsApi(agentContext, request)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	// conversation-tree is the Cost Analyser detailed drill-down: the full
	// recursive tree (messages -> agents -> tool calls + model/API calls) of one
	// conversation, with cost/tokens/latency on every node.
	groupV2.POST("/conversation-tree", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_conversation_tree")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var request analytics.ConversationTreeRequest
		var actionRequest ActionRequest
		if err = common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		if err = common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		logger := slog.With("account_id", request.AccountId, "user_id", request.UserId)

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		if request.ConversationId == "" && (request.SessionId == "" || request.AccountId == "") {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: conversation_id, or session_id and account_id, is required"},
			}))
			return
		}

		data, err := analytics.HandleConversationTreeApi(agentContext, request)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	// conversation-agent is the on-click drill-down for ONE agent in the Cost
	// Analyser tree: its execution content (query/thought/response), every tool
	// call (params + response + status) and every model call (tokens + cost
	// breakdown + error/success).
	groupV2.POST("/conversation-agent", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_conversation_agent")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var request analytics.ConversationAgentDetailRequest
		var actionRequest ActionRequest
		if err = common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		if err = common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		logger := slog.With("account_id", request.AccountId, "user_id", request.UserId)

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		if request.AgentId == "" || (request.ConversationId == "" && (request.SessionId == "" || request.AccountId == "")) {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: agent_id, and conversation_id or (session_id and account_id), are required"},
			}))
			return
		}

		data, err := analytics.HandleConversationAgentDetailApi(agentContext, request)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	// event-analysis-digests backs the weekly digest tab: the account's digest
	// history (list) and one week's full briefing including per-class findings.
	groupV2.POST("/event-analysis-digests", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_event_analysis_digests_list")
		var request ListEventAnalysisDigestsRequest
		reqCtx, ok := bindDigestRequest(c, tracer, meter, &request)
		if !ok {
			return
		}
		data, err := HandleListEventAnalysisDigestsApi(reqCtx, request)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	groupV2.POST("/event-analysis-digest", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_event_analysis_digest_get")
		var request GetEventAnalysisDigestRequest
		reqCtx, ok := bindDigestRequest(c, tracer, meter, &request)
		if !ok {
			return
		}
		data, err := HandleGetEventAnalysisDigestApi(reqCtx, request)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	groupV2.POST("/event-analysis-digest-generate", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_event_analysis_digest_generate")
		var request GenerateEventAnalysisDigestRequest
		reqCtx, ok := bindDigestRequest(c, tracer, meter, &request)
		if !ok {
			return
		}
		data, err := HandleGenerateEventAnalysisDigestApi(reqCtx, request)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	// usage-agents is the Cost Analyser "Agents" leaderboard: top agent invocations
	// across conversations ranked by cost / latency / errors, each linked to its
	// conversation for cross-navigation.
	groupV2.POST("/usage-agents", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_usage_agents")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var request analytics.ListAgentCallsRequest
		var actionRequest ActionRequest
		if err = common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		if err = common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		// Reject empty dates with a clean 400 (parity with the sibling handlers);
		// otherwise time.Parse("") inside the handler surfaces as a 500.
		if request.StartDate == "" || request.EndDate == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: start_date and end_date are required"},
			}))
			return
		}

		logger := slog.With("account_id", request.AccountIds, "user_id", request.UserId)

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		data, err := analytics.HandleListAgentCostsApi(agentContext, request)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	// usage-tools is the Cost Analyser "Tools" leaderboard: a per-tool rollup
	// (calls / reliability / latency / reach) across conversations from
	// llm_conversation_tool_calls, with downstream LLM cost attributed to
	// sub-agent-spawn tools.
	groupV2.POST("/usage-tools", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_usage_tools")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var request analytics.ListToolUsageRequest
		var actionRequest ActionRequest
		if err = common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		if err = common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		// Reject empty dates with a clean 400 (parity with the sibling handlers).
		if request.StartDate == "" || request.EndDate == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: start_date and end_date are required"},
			}))
			return
		}

		logger := slog.With("account_id", request.AccountIds, "user_id", request.UserId)

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		data, err := analytics.HandleListToolUsageApi(agentContext, request)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	// tool-calls is the Tools-tab drill-in: the recent invocations of one tool
	// (optionally restricted to failure / in-progress statuses), each linked to its
	// conversation for a deep dive.
	groupV2.POST("/tool-calls", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_tool_calls")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var request analytics.ListToolCallsRequest
		var actionRequest ActionRequest
		if err = common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		if err = common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		if request.StartDate == "" || request.EndDate == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: start_date and end_date are required"},
			}))
			return
		}
		if request.ToolName == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: tool_name is required"},
			}))
			return
		}

		logger := slog.With("account_id", request.AccountIds, "user_id", request.UserId)

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		data, err := analytics.HandleListToolCallsApi(agentContext, request)
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	// Critique Analytics routes, gated by requireTenantReadAdmin. A platform
	// super admin reads every tenant; a tenant admin reads only their own
	// tenant's accounts (analytics.CritiqueScopeFor).

	// Like requireTenantAdmin but also accepts tenant_admin_readonly. Kept
	// separate — requireTenantAdmin's other call sites gate writes.
	requireTenantReadAdmin := func(c *gin.Context, ctx *security.RequestContext) bool {
		sc := ctx.GetSecurityContext()
		if sc == nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{errors.New("critiques: missing security context")}))
			return false
		}
		if sc.IsSuperAdmin() || sc.IsSuperAdminReadonly() || sc.IsTenantAdmin() || sc.IsTenantReadAdmin() {
			return true
		}
		c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New("critiques: tenant admin role required")}))
		return false
	}
	groupV2.POST("/critiques-summary", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_critiques_summary")
		requestMap := make(map[string]any)
		if err := c.ShouldBindJSON(&requestMap); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var request analytics.CritiqueSummaryRequest
		var actionRequest ActionRequest
		if err := common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		if err := common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}
		if request.StartDate == "" || request.EndDate == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: start_date and end_date are required"},
			}))
			return
		}

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}
		if !requireTenantReadAdmin(c, agentContext) {
			return
		}

		data, err := analytics.HandleCritiqueSummaryApi(request, analytics.CritiqueScopeFor(agentContext.GetSecurityContext()))
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	groupV2.POST("/critiques-trend", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_critiques_trend")
		requestMap := make(map[string]any)
		if err := c.ShouldBindJSON(&requestMap); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var request analytics.CritiqueTrendRequest
		var actionRequest ActionRequest
		if err := common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		if err := common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}
		if request.StartDate == "" || request.EndDate == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: start_date and end_date are required"},
			}))
			return
		}

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}
		if !requireTenantReadAdmin(c, agentContext) {
			return
		}

		data, err := analytics.HandleCritiqueTrendApi(request, analytics.CritiqueScopeFor(agentContext.GetSecurityContext()))
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	groupV2.POST("/critiques-list", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_critiques_list")
		requestMap := make(map[string]any)
		if err := c.ShouldBindJSON(&requestMap); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		var request analytics.CritiqueListRequest
		var actionRequest ActionRequest
		if err := common.DecodeMapToStruct(requestMap, &actionRequest); err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		if err := common.DecodeMapToStruct(actionRequestPayload, &request); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: " + err.Error()},
			}))
			return
		}
		if request.StartDate == "" || request.EndDate == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{Message: "api: start_date and end_date are required"},
			}))
			return
		}

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}
		if !requireTenantReadAdmin(c, agentContext) {
			return
		}

		data, err := analytics.HandleCritiqueListApi(request, analytics.CritiqueScopeFor(agentContext.GetSecurityContext()))
		if err != nil {
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{Message: err.Error()},
			}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(data, nil))
	})

	groupV2.POST("/chat_get", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_chat_get")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		var request ConversationGetApiRequest
		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		if !agentContext.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
			!granted(agentContext.GetSecurityContext(), request.AccountId, moduleAiConversations, "Read", "Write") {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		if request.ConversationId == "" && request.SessionId == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: conversationId or sessionId is required",
				},
			}))
			return
		}

		var conversation *core.ConversationWithMessages

		logger := agentContext.GetLogger()
		if request.ConversationId != "" {
			logger = logger.With("conversation_id", request.ConversationId)
			conversation, err = core.GetConversationDao().GetConversationWithMessages(request.ConversationId, request.AccountId)
		} else {
			logger = logger.With("session_id", request.SessionId)
			conversation, err = core.GetConversationDao().GetLatestConversationBySessionIDWithMessages(request.SessionId, request.AccountId)
		}
		if err == nil {
			err = core.RequireConversationVisible(agentContext.GetSecurityContext(), conversation.ID.String())
		}

		if err != nil {
			logger.Error("api: error getting conversation", "error", err)
			statusCode := http.StatusBadRequest
			if errors.Is(err, core.ErrConversationNotFound) {
				statusCode = http.StatusNotFound
			}
			c.JSON(statusCode, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		c.JSON(http.StatusOK, BuildApiResponse(conversation, nil))
	})

	groupV2.POST("/chat_list", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_chat_list")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		var request ConversationListApiRequest
		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}
		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		logger := slog.Default()

		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		if !agentContext.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeRead) &&
			!granted(agentContext.GetSecurityContext(), request.AccountId, moduleAiConversations, "Read", "Write") {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		if request.Limit == 0 {
			request.Limit = 20
		}

		logger = agentContext.GetLogger()

		conversations, err := core.GetConversationDao().ListConversations(request.AccountId, request.UserId, request.Title, string(request.Source), request.Limit, request.Offset, core.ConversationVisibilityFor(agentContext.GetSecurityContext()))
		if err != nil {
			logger.Error("api: error listing conversations", "error", err)
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
				common.Error{
					Message: err.Error(),
				},
			}))
			return
		}

		c.JSON(http.StatusOK, BuildApiResponse(conversations, nil))
	})

	groupV2.POST("/client-tool-result", func(c *gin.Context) {
		common.MetricsApiRequestsTotal("chains_client_tool_result")
		requestMap := make(map[string]any)
		err := c.ShouldBindJSON(&requestMap)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		var request ClientToolResultApiRequest
		var actionRequest ActionRequest
		err = common.DecodeMapToStruct(requestMap, &actionRequest)
		if err != nil {
			slog.Error(errorBindingMessage, "error", err)
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		actionRequestPayload := actionRequest.Input
		if reqVal, ok := actionRequestPayload["request"].(map[string]any); ok {
			actionRequestPayload = reqVal
		}
		if actionRequestPayload == nil {
			actionRequestPayload = requestMap
		}
		err = common.DecodeMapToStruct(actionRequestPayload, &request)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		err = common.ValidateStruct(request)
		if err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: " + err.Error(),
				},
			}))
			return
		}

		logger := slog.With("account_id", request.AccountId, "conversation_id", request.ConversationId, "agent_id", request.AgentId)
		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, logger)
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}

		// Check if user has access to account
		if !agentContext.GetSecurityContext().HasAccountAccess(request.AccountId, security.SecurityAccessTypeUpdate) {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		// Check if conversation is already in progress to prevent race conditions
		conv, err := core.GetConversationDao().GetConversation(request.ConversationId)
		if err == nil && refuseHiddenConversation(c, agentContext.GetSecurityContext(), request.ConversationId) {
			return
		}
		// A governed run takes results only from whom its owner allows,
		// refused before any result is written.
		if err == nil && !core.MayActOnConversation(conv, core.ActingUser(agentContext, "")) {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}
		if err == nil && conv.Status == core.ConversationStatusInProgress {
			logger.Warn("api: conversation already in progress, rejecting tool result submission")
			c.JSON(http.StatusConflict, BuildApiResponse(nil, []error{
				common.Error{
					Message: "api: conversation is currently in progress, please wait",
				},
			}))
			return
		}

		// Check for already submitted tools
		for _, r := range request.Results {
			_, status, err := core.GetConversationDao().GetConversationToolResponse(r.ToolId, request.MessageId, request.ConversationId, request.AccountId)
			if err == nil {
				// If status is success or error, it means we already have a final result
				if strings.EqualFold(string(status), string(toolcore.NBToolResponseStatusSuccess)) || strings.EqualFold(string(status), string(toolcore.NBToolResponseStatusError)) {
					logger.Warn("api: tool response already submitted", "tool_id", r.ToolId, "status", status)
					c.JSON(http.StatusConflict, BuildApiResponse(nil, []error{
						common.Error{
							Message: fmt.Sprintf("api: tool response for %s already submitted", r.ToolId),
						},
					}))
					return
				}
			}
		}

		// Update tool response in DB
		for _, r := range request.Results {
			err = core.GetConversationDao().UpdateConversationToolResponse(r.ToolId, request.MessageId, request.ConversationId, request.AccountId, r.Result, toolcore.NBToolResponseStatus(r.Status))
			if err != nil {
				logger.Error("api: error updating tool response", "tool_id", r.ToolId, "error", err)
				c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{
					common.Error{
						Message: "api: unable to update tool response for " + r.ToolId,
					},
				}))
				return
			}
		}

		// Resume agent execution
		handleRequestExecution(c, agentContext, request.Async, agentContext.GetSecurityContext().GetUserId(), "chains_client_tool_result", logger, func(ctx *security.RequestContext) (core.NBAgentResponse, error) {
			return core.HandleConversationMessageRequest(ctx, request.AccountId, request.ConversationId, request.MessageId, request.AgentId)
		}, map[string]string{"status": "in_progress"})
	})

	// Queued Message Management
	groupV2.POST("/queued_message_delete", func(c *gin.Context) {
		requestMap := make(map[string]any)
		if err := c.ShouldBindJSON(&requestMap); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return
		}
		var req QueuedMessageDeleteRequest
		var actionRequest ActionRequest
		_ = common.DecodeMapToStruct(requestMap, &actionRequest)
		actionPayload := actionRequest.Input
		if reqVal, ok := actionPayload["request"].(map[string]any); ok {
			actionPayload = reqVal
		}
		if actionPayload == nil {
			actionPayload = requestMap
		}
		if err := common.DecodeMapToStruct(actionPayload, &req); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return
		}
		if req.MessageId == "" || req.AccountId == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "api: account_id and message_id are required"}}))
			return
		}
		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}
		if !agentContext.GetSecurityContext().HasAccountAccess(req.AccountId, security.SecurityAccessTypeRead) &&
			!grantedWrite(agentContext.GetSecurityContext(), req.AccountId, moduleAiConversations) {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}
		isAdmin := isSecurityContextAdmin(agentContext.GetSecurityContext(), req.AccountId)
		userId := agentContext.GetSecurityContext().GetUserId()
		if err := core.GetConversationDao().DeleteQueuedMessage(req.MessageId, req.AccountId, userId, isAdmin); err != nil {
			if errors.Is(err, core.ErrQueuedMessageNotFoundOrLocked) {
				c.JSON(http.StatusConflict, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
				return
			}
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(map[string]any{"status": "deleted", "id": req.MessageId}, nil))
	})

	groupV2.DELETE("/queued_message/:id", func(c *gin.Context) {
		messageId := c.Param("id")
		accountId := c.Query("account_id")

		if messageId == "" || accountId == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "api: account_id and id are required"}}))
			return
		}
		var actionRequest ActionRequest
		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}
		if !agentContext.GetSecurityContext().HasAccountAccess(accountId, security.SecurityAccessTypeRead) &&
			!grantedWrite(agentContext.GetSecurityContext(), accountId, moduleAiConversations) {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}
		isAdmin := isSecurityContextAdmin(agentContext.GetSecurityContext(), accountId)
		userId := agentContext.GetSecurityContext().GetUserId()
		if err := core.GetConversationDao().DeleteQueuedMessage(messageId, accountId, userId, isAdmin); err != nil {
			if errors.Is(err, core.ErrQueuedMessageNotFoundOrLocked) {
				c.JSON(http.StatusConflict, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
				return
			}
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(map[string]any{"status": "deleted", "id": messageId}, nil))
	})

	groupV2.POST("/queued_message_update", func(c *gin.Context) {
		requestMap := make(map[string]any)
		if err := c.ShouldBindJSON(&requestMap); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return
		}
		var req QueuedMessageUpdateRequest
		var actionRequest ActionRequest
		_ = common.DecodeMapToStruct(requestMap, &actionRequest)
		actionPayload := actionRequest.Input
		if reqVal, ok := actionPayload["request"].(map[string]any); ok {
			actionPayload = reqVal
		}
		if actionPayload == nil {
			actionPayload = requestMap
		}
		if err := common.DecodeMapToStruct(actionPayload, &req); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return
		}
		if req.MessageId == "" || req.AccountId == "" || strings.TrimSpace(req.Message) == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "api: account_id, message_id, and non-empty message are required"}}))
			return
		}
		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}
		if !agentContext.GetSecurityContext().HasAccountAccess(req.AccountId, security.SecurityAccessTypeRead) &&
			!grantedWrite(agentContext.GetSecurityContext(), req.AccountId, moduleAiConversations) {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}
		isAdmin := isSecurityContextAdmin(agentContext.GetSecurityContext(), req.AccountId)
		userId := agentContext.GetSecurityContext().GetUserId()
		if err := core.GetConversationDao().UpdateQueuedMessage(req.MessageId, req.AccountId, userId, strings.TrimSpace(req.Message), isAdmin); err != nil {
			if errors.Is(err, core.ErrQueuedMessageNotFoundOrLocked) {
				c.JSON(http.StatusConflict, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
				return
			}
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(map[string]any{"status": "updated", "id": req.MessageId, "message": strings.TrimSpace(req.Message)}, nil))
	})

	groupV2.PATCH("/queued_message/:id", func(c *gin.Context) {
		messageId := c.Param("id")
		requestMap := make(map[string]any)
		if err := c.ShouldBindJSON(&requestMap); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return
		}
		var req QueuedMessageUpdateRequest
		var actionRequest ActionRequest
		_ = common.DecodeMapToStruct(requestMap, &actionRequest)
		actionPayload := actionRequest.Input
		if reqVal, ok := actionPayload["request"].(map[string]any); ok {
			actionPayload = reqVal
		}
		if actionPayload == nil {
			actionPayload = requestMap
		}
		_ = common.DecodeMapToStruct(actionPayload, &req)
		if req.MessageId == "" {
			req.MessageId = messageId
		}
		if req.AccountId == "" {
			req.AccountId = c.Query("account_id")
		}
		if req.MessageId == "" || req.AccountId == "" || strings.TrimSpace(req.Message) == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "api: account_id, message_id, and non-empty message are required"}}))
			return
		}
		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}
		if !agentContext.GetSecurityContext().HasAccountAccess(req.AccountId, security.SecurityAccessTypeRead) &&
			!grantedWrite(agentContext.GetSecurityContext(), req.AccountId, moduleAiConversations) {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}
		isAdmin := isSecurityContextAdmin(agentContext.GetSecurityContext(), req.AccountId)
		userId := agentContext.GetSecurityContext().GetUserId()
		if err := core.GetConversationDao().UpdateQueuedMessage(req.MessageId, req.AccountId, userId, strings.TrimSpace(req.Message), isAdmin); err != nil {
			if errors.Is(err, core.ErrQueuedMessageNotFoundOrLocked) {
				c.JSON(http.StatusConflict, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
				return
			}
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{common.Error{Message: err.Error()}}))
			return
		}
		c.JSON(http.StatusOK, BuildApiResponse(map[string]any{"status": "updated", "id": req.MessageId, "message": strings.TrimSpace(req.Message)}, nil))
	})

	groupV2.POST("/queued_message_force", func(c *gin.Context) {
		requestMap := make(map[string]any)
		if err := c.ShouldBindJSON(&requestMap); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return
		}
		var req QueuedMessageForceRequest
		var actionRequest ActionRequest
		_ = common.DecodeMapToStruct(requestMap, &actionRequest)
		actionPayload := actionRequest.Input
		if reqVal, ok := actionPayload["request"].(map[string]any); ok {
			actionPayload = reqVal
		}
		if actionPayload == nil {
			actionPayload = requestMap
		}
		if err := common.DecodeMapToStruct(actionPayload, &req); err != nil {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "api: " + err.Error()}}))
			return
		}
		if req.MessageId == "" || req.AccountId == "" || req.ConversationId == "" {
			c.JSON(http.StatusBadRequest, BuildApiResponse(nil, []error{common.Error{Message: "api: account_id, conversation_id, and message_id are required"}}))
			return
		}
		agentContext, err := BuildContextFromPayload(c.Request.Context(), c, &actionRequest, tracer, meter, slog.Default())
		if err != nil {
			c.JSON(http.StatusUnauthorized, BuildApiResponse(nil, []error{err}))
			return
		}
		if !agentContext.GetSecurityContext().HasAccountAccess(req.AccountId, security.SecurityAccessTypeRead) &&
			!grantedRun(agentContext.GetSecurityContext(), req.AccountId, moduleAiMisc) {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}

		conversation, err := core.GetConversationDao().GetConversation(req.ConversationId)
		if err != nil {
			c.JSON(http.StatusNotFound, BuildApiResponse(nil, []error{common.Error{Message: "api: conversation not found"}}))
			return
		}

		if conversation.AccountID.String() != req.AccountId {
			c.JSON(http.StatusForbidden, BuildApiResponse(nil, []error{errors.New(errorUserAccessMessage)}))
			return
		}
		if refuseHiddenConversation(c, agentContext.GetSecurityContext(), req.ConversationId) {
			return
		}
		if budget.CheckBudgetAndRespond(c, agentContext.GetSecurityContext().GetTenantId(), req.AccountId, budget.ModuleUserInvestigation, slog.Default()) {
			return
		}
		// Validation, interruption and claim are one transaction. An invalid or
		// already-dispatched target must not terminate the current investigation.
		claimedMsg, err := core.GetConversationDao().ClaimQueuedMessageById(agentContext, req.AccountId, req.ConversationId, req.MessageId,
			agentContext.GetSecurityContext().GetUserId(), isSecurityContextAdmin(agentContext.GetSecurityContext(), req.AccountId))
		if err != nil && !errors.Is(err, core.ErrQueuedMessageNotFoundOrLocked) && !errors.Is(err, sql.ErrNoRows) {
			slog.Error("chains: failed to claim queued message", "error", err, "message_id", req.MessageId)
			c.JSON(http.StatusInternalServerError, BuildApiResponse(nil, []error{common.Error{Message: "api: unable to claim queued message"}}))
			return
		}
		if err != nil || claimedMsg == nil {
			c.JSON(http.StatusConflict, BuildApiResponse(nil, []error{common.Error{Message: "api: queued message unavailable or permission denied"}}))
			return
		}
		if err := dispatchQueuedMessage(agentContext, conversation, *claimedMsg); err != nil {
			c.JSON(http.StatusServiceUnavailable, BuildApiResponse(nil, []error{common.Error{Message: "api: unable to dispatch queued message"}}))
			return
		}

		c.JSON(http.StatusOK, BuildApiResponse(map[string]any{"status": "executing", "message_id": req.MessageId}, nil))
	})
}

package core

import (
	"context"
	"io"
	"net/url"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"strings"
	"time"

	"github.com/google/uuid"
)

// resolveNotificationSessionId returns the conversation/session id for the
// notification webhook, preferring response.SessionId and falling back to the
// request's session (same turn, so never a different conversation) when the
// response has none. An empty id is 404'd and silently dropped, so the bool
// reports the fallback for the caller to log.
func resolveNotificationSessionId(response NBAgentResponse, agentRequest NBAgentRequest) (string, bool) {
	if response.SessionId != "" {
		return response.SessionId, false
	}
	return agentRequest.SessionId, true
}

// renderFollowupQuestion converts the followup question to Slack mrkdwn. Only
// Slack needs this; Teams/Google-Chat render GitHub markdown natively.
//
// Deliberately keyed on sessionId alone, not the turn's Platform: this
// formats a reply for sendReplyToNotificationServer's webhook delivery,
// which notifications-server always routes by the conversation's session id
// shape, regardless of which app the triggering turn came from (e.g. a web
// follow-up on a Slack-born conversation still delivers into the Slack
// thread). Platform answers "where did this turn originate", a different
// question from "where will this reply land" — using it here would skip
// Slack's mrkdwn conversion for a reply that still goes to Slack.
func renderFollowupQuestion(question string, sessionId string, accountId string) string {
	if isSlackRequest(NBAgentRequest{SessionId: sessionId}) {
		return convertMarkdownToSlackMarkdown(question, chatCitationPageURL(accountId, sessionId))
	}
	return question
}

// renderFinalResponse is renderFollowupQuestion's counterpart for the "final"
// response text - same gate, same reasoning: only Slack needs mrkdwn
// conversion, Teams/Google-Chat render GitHub markdown closer to natively.
func renderFinalResponse(response string, sessionId string, accountId string) string {
	if isSlackRequest(NBAgentRequest{SessionId: sessionId}) {
		return convertMarkdownToSlackMarkdown(response, chatCitationPageURL(accountId, sessionId))
	}
	return response
}

// chatCitationPageURL is the app's chat page for this conversation, where a
// step citation in a Slack reply links to. Slack only links absolute http(s)
// URLs, so it is "" when the app's address is not configured as one.
func chatCitationPageURL(accountId string, sessionId string) string {
	base := strings.TrimRight(config.Config.BaseUrl, "/")
	if accountId == "" || sessionId == "" || (!strings.HasPrefix(base, "http://") && !strings.HasPrefix(base, "https://")) {
		return ""
	}
	return base + "/ask-nudgebee?" + url.Values{"accountId": {accountId}, "session_id": {sessionId}}.Encode()
}

// Remediation loop hooks (#40734), filled by the api package, which draws an alert's Slack thread from its state; nil
// leaves everything as before. AfterConversationTurn runs after every turn of a conversation ends (an approval raised
// or answered is a turn ending); AfterWaitingClosed after NudgeBee closes a waiting prompt unanswered (lapsed or
// superseded); RemediationApprovalDetails gives what a plan step's approval card shows besides its question (the
// alert's investigation being newer than its plan), for an approval asked in an alert's Slack thread.
var (
	AfterConversationTurn      func(ctx *security.RequestContext, request NBAgentRequest)
	AfterWaitingClosed         func(ctx *security.RequestContext, accountId, conversationId string)
	RemediationApprovalDetails func(ctx *security.RequestContext, request NBAgentRequest, followup FollowupRequest) map[string]any
)

// AfterAnswerSaved runs after a turn's final answer is saved, for completed turns only, from both the normal save-back
// and the follow-up resume path. request names the turn's message, conversation, account and session; whether a
// person wrote the message is read from its row (MessageOrigin), never from request. nil leaves everything as before;
// the api package sets it. It must not block: an implementation does its own work asynchronously.
var AfterAnswerSaved func(ctx *security.RequestContext, request NBAgentRequest)

// runAfterAnswerSaved calls AfterAnswerSaved for a turn whose answer was saved with status, when that status is
// COMPLETED. A panicking hook is logged and never breaks the turn.
func runAfterAnswerSaved(ctx *security.RequestContext, request NBAgentRequest, status ConversationStatus) {
	hook := AfterAnswerSaved
	if hook == nil || status != ConversationStatusCompleted {
		return
	}
	defer func() {
		if r := recover(); r != nil {
			ctx.GetLogger().Error("conversation: after-answer hook panicked", "panic", r, "message_id", request.MessageId, "conversation_id", request.ConversationId)
		}
	}()
	hook(ctx, request)
}

// runStepConfirmationPrefix starts the confirmation key of a remediation plan step's approval (run_step:<plan
// version>:<step>:<action>), a tool only the remediation loop offers.
const runStepConfirmationPrefix = "run_step:"

// withRemediationApproval adds, for a plan step's approval only, what notifications-server needs to draw it as the
// step's approval card: its type and key, and the details the api package gives. Every other follow-up is sent
// exactly as before.
func withRemediationApproval(ctx *security.RequestContext, request NBAgentRequest, followup FollowupRequest, data map[string]any) {
	if !strings.HasPrefix(followup.ConfirmationKey, runStepConfirmationPrefix) {
		return
	}
	data["followupType"] = string(followup.FollowupType)
	data["confirmationKey"] = followup.ConfirmationKey
	if RemediationApprovalDetails != nil {
		if details := RemediationApprovalDetails(ctx, request, followup); len(details) > 0 {
			data["remediation"] = details
		}
	}
}

// chatFollowupQuestion is a follow-up's question as a chat surface (Slack, Teams, Google Chat)
// shows it. Those draw only the question, so a write card's assessment rides in it there.
func chatFollowupQuestion(question string, followup FollowupRequest) string {
	if lines := ReviewLines(followup.Review); lines != "" {
		return question + "\n\n" + lines
	}
	return question
}

func sendReplyToNotificationServer(ctx *security.RequestContext, agentRequest NBAgentRequest, response NBAgentResponse, err error) {
	if response.AgentName == "router" {
		return
	}

	notificationUrl := config.Config.NotificationServerUrl + "/llm/response"
	c, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	sessionId, usedFallback := resolveNotificationSessionId(response, agentRequest)
	if usedFallback {
		ctx.GetLogger().Warn("notifications: response.SessionId empty, falling back to request session", "session_id", sessionId)
	}

	notificationRequest := map[string]any{
		"conversation_id": sessionId,
		"session_id":      sessionId,
		"tenant_id":       ctx.GetSecurityContext().GetTenantId(),
	}
	if agentRequest.ReplyRef != "" {
		// Echoed back exactly as received — see ConversationApiRequest.ReplyRef
		// for why the caller needs this alongside a SessionId it may be reusing
		// across many distinct questions.
		notificationRequest["reply_ref"] = agentRequest.ReplyRef
	}
	if agentRequest.AskerRef != "" {
		// Echoed back exactly as received — see ConversationApiRequest.AskerRef.
		notificationRequest["asker_ref"] = agentRequest.AskerRef
	}

	switch {
	case err != nil:
		notificationRequest["type"] = "error"
		notificationRequest["response"] = err.Error()

	case response.Status == ConversationStatusWaiting || response.Status == ConversationStatusWaitingForClientTool:
		notificationRequest["type"] = "follow-up"
		followupData := map[string]any{
			"question": response.FollowupRequest.Question,
		}
		if response.Status == ConversationStatusWaitingForClientTool {
			followupData["question"] = "Waiting for client tool execution"
			if len(response.Response) > 0 {
				followupData["question"] = response.Response[0]
			}
		}
		if len(response.FollowupRequest.FollowupOptions) > 0 {
			followupData["followupOptions"] = response.FollowupRequest.FollowupOptions
		}
		if response.FollowupRequest.AgentName != "" {
			followupData["agent_name"] = response.FollowupRequest.AgentName
		}
		if response.FollowupRequest.AgentId != uuid.Nil {
			followupData["agent_id"] = response.FollowupRequest.AgentId.String()
		}
		if response.MessageId != "" {
			followupData["message_id"] = response.MessageId
		}
		withRemediationApproval(ctx, agentRequest, response.FollowupRequest, followupData)
		if response.Status == ConversationStatusWaiting {
			if q, ok := followupData["question"].(string); ok {
				followupData["question"] = chatFollowupQuestion(q, response.FollowupRequest)
			}
		}
		if q, ok := followupData["question"].(string); ok {
			followupData["question"] = renderFollowupQuestion(q, sessionId, agentRequest.AccountId)
		}
		jsonBytes, err := common.MarshalJson(followupData)
		if err != nil {
			ctx.GetLogger().Error("notifications: failed to marshal followup request", "error", err)
			notificationRequest["response"] = response.FollowupRequest.Question
		} else {
			notificationRequest["response"] = string(jsonBytes)
		}

	default:
		notificationRequest["type"] = "final"
		if len(response.Response) > 0 {
			notificationRequest["response"] = renderFinalResponse(response.Response[0], sessionId, agentRequest.AccountId)
		} else {
			notificationRequest["response"] = ""
		}
	}

	ctx.GetLogger().Info("notifications: sending notification request", "request_type", notificationRequest["type"], "message_id", response.MessageId, "agent_name", response.AgentName)
	postOptions := []common.HttpOption{common.HttpWithJsonBody(notificationRequest), common.HttpWithContext(c)}
	// Attach the optional X-ACTION-TOKEN when configured.
	if config.Config.NotificationServerToken != "" {
		postOptions = append(postOptions, common.HttpWithHeaders(map[string]string{"X-ACTION-TOKEN": config.Config.NotificationServerToken}))
	}
	resp, err := common.HttpPost(notificationUrl, postOptions...)
	if err != nil {
		ctx.GetLogger().Error("notifications: unable to send webhook notification", "error", err)
		return
	}
	defer func() {
		err := resp.Body.Close()
		if err != nil {
			ctx.GetLogger().Error("notifications: unable to close response body", "error", err)
		}
	}()
	if resp.StatusCode != 200 {
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			ctx.GetLogger().Info("notifications: unable to read notification server resp", "error", err, "statuscode", resp.StatusCode)
		} else {
			ctx.GetLogger().Debug("notifications: notification server response", "statuscode", resp.StatusCode, "data", string(data), "message_id", response.MessageId, "request_type", notificationRequest["type"])
		}
	}
}

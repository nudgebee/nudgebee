package llm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"nudgebee/runbook/common"
	"nudgebee/runbook/config"
	"nudgebee/runbook/services/security"
	"strings"
	"time"
)

// conversationSourceAutomation is the llm-server ConversationSource value used
// to tag every runbook-server-initiated conversation. Mirrors
// core.ConversationSourceAutomation on llm-server (separate Go module — the enum
// cannot be imported, so the string is the cross-service contract).
const conversationSourceAutomation = "Automation"

// The bee that asked travels in these headers, not in the request body: llm-server takes a bee only from
// them, and the app gateway never forwards a client's headers, so a chat or API caller cannot name a bee.
const (
	beeHeader            = "X-NB-Bee"
	beeDisplayNameHeader = "X-NB-Bee-Display-Name"
	beeRunIdHeader       = "X-NB-Bee-Run-Id"
)

type LLMRequest struct {
	Message   string `json:"message" validate:"required"`
	AccountId string `json:"account_id" validate:"required"`
	SessionId string `json:"session_id"`
	// Tools optionally restricts the investigation to a specific allow-list of tool names.
	// When empty, the LLM server uses the auto-selected agent's full tool set.
	Tools []string `json:"tools,omitempty"`
	// LlmProvider / LlmModelName override the account-default LLM for this
	// single request. Empty → llm-server resolves provider/model from its
	// usual env/DB/tier/agent chain. Forwarded into NBQueryConfig.LlmProvider
	// and NBQueryConfig.LlmModelName on llm-server, which honours the override
	// in agents/core/conversation.go.
	LlmProvider  string `json:"llm_provider,omitempty"`
	LlmModelName string `json:"llm_model_name,omitempty"`
	// WorkflowId is the originating workflow definition id. Forwarded into
	// NBQueryConfig.WorkflowId on llm-server so downstream agents (e.g. the code
	// agent raising a PR) can link the result back to the workflow. Empty for
	// non-workflow callers.
	WorkflowId string `json:"workflow_id,omitempty"`
	// ExecutionId is the per-run workflow execution id (Temporal WorkflowRunID).
	// Forwarded into NBQueryConfig.ExecutionId on llm-server so logs, tool
	// contexts, and audit rows trace back to a single workflow run. Empty for
	// non-workflow callers.
	ExecutionId string `json:"execution_id,omitempty"`
	// Bee, BeeDisplayName and BeeRunId name the Worker Bee whose run asked for
	// this request (the bee's own agent, or one of its automations), forwarded
	// into NBQueryConfig so a pull request the code agent opens says which bee
	// asked and links to that run. Empty when no bee asked.
	Bee            string `json:"bee,omitempty"`
	BeeDisplayName string `json:"bee_display_name,omitempty"`
	BeeRunId       string `json:"bee_run_id,omitempty"`
	// Labels is an optional traceability bag forwarded into NBQueryConfig.Labels
	// on llm-server. Use for arbitrary per-run metadata that doesn't deserve a
	// typed slot (e.g. task_id, workflow_name).
	Labels map[string]any `json:"labels,omitempty"`
	// ToolConfirmations pre-answers llm-server's per-call write confirmation for
	// the named tools (tool name -> "yes"), forwarded into
	// NBQueryConfig.ToolConfirmations. llm-server otherwise stops the agent and
	// asks a human before every create/update/delete tool call, which a workflow
	// has no way to answer - the run just hangs. A workflow that has already
	// established authority for this run (an approved ticket, an approval task)
	// names the tools that authority covers. Tools not listed still prompt.
	ToolConfirmations map[string]string `json:"tool_confirmations,omitempty"`
	// Headers are extra request headers for llm-server (a run claim, which
	// llm-server honours only from a caller with the service token). Never
	// part of the request body.
	Headers map[string]string `json:"-"`
}

type LLMEventRequest struct {
	EventId   string `json:"event_id" validate:"required"`
	AccountId string `json:"account_id" validate:"required"`
}

type LLMResponse struct {
	Message        string `json:"message" validate:"required"`
	ConversationId string `json:"conversation_id" validate:"required"`
	SessionId      string `json:"session_id" validate:"required"`
	Status         string `json:"status" validate:"required"`
}

type llmAction struct {
	Name string `json:"name"`
}

type llmChatInputRequest struct {
	Query          string `json:"query,omitempty"`
	AccountId      string `json:"account_id"`
	ConversationId string `json:"conversation_id,omitempty"`
	// SessionId is the caller-supplied stable identifier for the conversation on
	// llm-server. Reusing the same SessionId resumes the same conversation
	// (lookup by (account_id, session_id) in api/chains.go). Runbook-server sets
	// this to a structured workflow-run identifier for traceability.
	SessionId    string         `json:"session_id,omitempty"`
	Capabilities map[string]any `json:"capabilities,omitempty"`
	// Source tags the conversation's origin on llm-server (persisted to
	// llm_conversations.source). Runbook-server requests are always part of a
	// workflow step, so they are tagged "Automation" to keep them out of the
	// human-driven UserInvestigation bucket. Mirrors core.ConversationSource on
	// llm-server (separate Go module — cannot import the enum directly).
	Source string `json:"source,omitempty"`
	// Config is forwarded into llm-server's NBQueryConfig. Used today for the
	// per-request `llm_provider` / `llm_model_name` overrides.
	Config map[string]any `json:"config,omitempty"`
}

type llmChatInput struct {
	Request llmChatInputRequest `json:"request"`
}

type llmChatRequest struct {
	Action llmAction    `json:"action"`
	Input  llmChatInput `json:"input"`
}

type llmMessage struct {
	Id             string `json:"id"`
	ConversationId string `json:"conversation_id"`
	Response       string `json:"response"`
	Status         string `json:"status"`
}

type llmAgentResponse struct {
	Response       []string     `json:"response"`
	ConversationId string       `json:"conversation_id"`
	Id             string       `json:"id"`
	SessionId      string       `json:"session_id"`
	Status         string       `json:"status"`
	Messages       []llmMessage `json:"llm_conversation_messages"`
}

type llmChatResponse struct {
	Data llmAgentResponse `json:"data"`
}

// stoppedConversationStatuses are the states a conversation ends in without ever
// producing an answer: TERMINATED is a user pressing Stop in Nubi, KILLED is the
// server reaping the run. Neither can become COMPLETED, so polling on is waiting
// for something that will not happen — which is what left an automation showing
// "In Progress" for the full retry budget (180 × 5s by default) after its
// conversation had visibly ended (#36990). Same terminal set the chat UI treats
// as final.
var stoppedConversationStatuses = map[string]bool{
	"TERMINATED": true,
	"KILLED":     true,
}

func ProcessRequest(ctx *security.RequestContext, request LLMRequest) (LLMResponse, error) {
	convId, err := StartChat(ctx, request)
	if err != nil {
		return LLMResponse{}, err
	}

	// Polling for completion
	backoff := time.Duration(config.Config.RunbookServerLlmInitialBackoffSeconds) * time.Second
	if backoff <= 0 {
		backoff = 2 * time.Second
	}

	// A task with a deadline (its timeout) waits for as long as that allows;
	// the attempt cap only applies when there is no deadline.
	started := time.Now()
	deadline, hasDeadline := ctx.GetContext().Deadline()
	more := func(int) bool { return true }
	pollCtx := ctx
	if hasDeadline {
		waitCtx, cancel := context.WithDeadline(ctx.GetContext(), deadline.Add(-giveUpMargin(time.Until(deadline))))
		defer cancel()
		pollCtx = ctx.WithContext(waitCtx)
	} else {
		retryAttempts := config.Config.RunbookServerLlmRetryAttempts
		if retryAttempts <= 0 {
			retryAttempts = 15
		}
		more = func(attempt int) bool { return attempt < retryAttempts }
	}
	resp, err := pollChat(pollCtx, convId, request.AccountId, backoff, false, more)
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return LLMResponse{}, gaveUp(ctx, convId, request.AccountId, time.Since(started), deadline, hasDeadline, err)
	}
	return resp, err
}

// stopTimeout bounds the chat_stop sent after the task's deadline has passed.
const stopTimeout = 10 * time.Second

// giveUpMargin is how long before the task's deadline the wait ends, so the
// chat_stop and the task's own "gave up" error land before Temporal times the
// activity out. An error returned after that is discarded, and the run shows
// only "activity StartToClose timeout". Short timeouts give up a quarter of
// their remaining time early instead.
func giveUpMargin(remaining time.Duration) time.Duration {
	return min(stopTimeout+5*time.Second, max(remaining, 0)/4)
}

// gaveUp stops the conversation the task is no longer waiting for (deadline passed or task cancelled), so the
// agent doesn't keep working for nobody, and says so in the error. The task's
// context is already done, so the stop runs on a detached one.
func gaveUp(ctx *security.RequestContext, convId, accountId string, waited time.Duration, deadline time.Time, hasDeadline bool, cause error) error {
	stopCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), stopTimeout)
	defer cancel()
	detail := fmt.Sprintf("waited %s", waited.Round(time.Second))
	if hasDeadline {
		detail += fmt.Sprintf(", task deadline %s", deadline.UTC().Format(time.RFC3339))
	}
	state := "the conversation was stopped"
	if err := StopChat(ctx.WithContext(stopCtx), convId, accountId); err != nil {
		ctx.GetLogger().Warn("llm: failed to stop the conversation after giving up", "conversation_id", convId, "error", err)
		state = "the conversation is still running"
	}
	return fmt.Errorf("llm: gave up waiting for the agent: %s (%s): %w", state, detail, cause)
}

func llmHeaders(ctx *security.RequestContext) map[string]string {
	return map[string]string{
		"x-tenant-id":                      ctx.GetSecurityContext().GetTenantId(),
		"Content-Type":                     "application/json",
		"x-user-id":                        ctx.GetSecurityContext().GetUserId(),
		config.Config.LlmServerTokenHeader: config.Config.LlmServerToken,
	}
}

// StartChat sends a chat request to llm-server and returns the conversation id
// without waiting for the answer.
func StartChat(ctx *security.RequestContext, request LLMRequest) (string, error) {
	if ctx.GetSecurityContext().GetTenantId() == "" {
		return "", errors.New("llm: tenant is required")
	}

	if err := common.ValidateStruct(request); err != nil {
		return "", err
	}

	headersMap := llmHeaders(ctx)
	for name, value := range request.Headers {
		headersMap[name] = value
	}
	if request.BeeRunId != "" {
		headersMap[beeHeader] = request.Bee
		headersMap[beeRunIdHeader] = request.BeeRunId
		// A display name may hold any character; a header value may not.
		headersMap[beeDisplayNameHeader] = url.QueryEscape(request.BeeDisplayName)
	}

	var capabilities map[string]any
	if len(request.Tools) > 0 {
		capabilities = map[string]any{"allowed_tools": request.Tools}
	}

	var configOverride map[string]any
	if request.LlmProvider != "" || request.LlmModelName != "" || request.WorkflowId != "" || request.ExecutionId != "" || len(request.Labels) > 0 || len(request.ToolConfirmations) > 0 {
		configOverride = map[string]any{}
		if request.LlmProvider != "" {
			configOverride["llm_provider"] = request.LlmProvider
		}
		if request.LlmModelName != "" {
			configOverride["llm_model_name"] = request.LlmModelName
		}
		if request.WorkflowId != "" {
			configOverride["workflow_id"] = request.WorkflowId
		}
		if request.ExecutionId != "" {
			configOverride["execution_id"] = request.ExecutionId
		}
		if len(request.Labels) > 0 {
			configOverride["labels"] = request.Labels
		}
		if len(request.ToolConfirmations) > 0 {
			configOverride["tool_confirmations"] = request.ToolConfirmations
		}
	}

	chatReq := llmChatRequest{
		Action: llmAction{Name: "chat"},
		Input: llmChatInput{
			Request: llmChatInputRequest{
				Query:        request.Message,
				AccountId:    request.AccountId,
				SessionId:    request.SessionId,
				Capabilities: capabilities,
				Config:       configOverride,
				Source:       conversationSourceAutomation,
			},
		},
	}

	resp, err := common.HttpPost(fmt.Sprintf("%s/v1/completions/chat", config.Config.LlmServerUrl),
		common.HttpWithHeaders(headersMap),
		common.HttpWithJsonBody(chatReq),
		common.HttpWithContext(ctx.GetContext()))

	if err != nil {
		return "", common.PeerTransportError(ctx.GetContext(), peerName, err)
	}

	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		ctx.GetLogger().Error("llm: unable to read body", "error", err)
		return "", err
	}

	if resp.StatusCode != 200 && resp.StatusCode != 202 {
		return "", common.PeerResponseError(ctx.GetContext(), peerName, resp.StatusCode, body)
	}

	chatResponse := llmChatResponse{}
	if err := common.UnmarshalJson(body, &chatResponse); err != nil {
		ctx.GetLogger().Error("llm: unable to process data", "data", string(body), "error", err)
		return "", err
	}

	convId := chatResponse.Data.ConversationId
	if convId == "" {
		return "", errors.New("llm: conversation_id not found in initial response")
	}
	return convId, nil
}

// WaitForChat polls a conversation started by StartChat until it answers,
// ends, or until passes. tick runs before every poll (a Temporal heartbeat).
// A 401 or 403 from chat_get ends the wait with ErrChatRefused: a permission
// the caller lacks does not appear while it waits.
func WaitForChat(ctx *security.RequestContext, conversationID, accountID string, until time.Time, every time.Duration, tick func()) (LLMResponse, error) {
	return pollChat(ctx, conversationID, accountID, every, true, func(int) bool {
		if tick != nil {
			tick()
		}
		return time.Now().Add(every).Before(until)
	})
}

// StopChat stops a conversation that is still running (llm-server chat_stop).
func StopChat(ctx *security.RequestContext, conversationID, accountID string) error {
	req := llmChatRequest{
		Action: llmAction{Name: "chat_stop"},
		Input:  llmChatInput{Request: llmChatInputRequest{ConversationId: conversationID, AccountId: accountID}},
	}
	resp, err := common.HttpPost(fmt.Sprintf("%s/v1/completions/chat_stop", config.Config.LlmServerUrl),
		common.HttpWithHeaders(llmHeaders(ctx)),
		common.HttpWithJsonBody(req),
		common.HttpWithContext(ctx.GetContext()))
	if err != nil {
		return common.PeerTransportError(ctx.GetContext(), peerName, err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 {
		return common.PeerResponseError(ctx.GetContext(), peerName, resp.StatusCode, body)
	}
	return nil
}

// pollChat polls chat_get every backoff while more(attempt) says so. With
// refusalEnds, a 401 or 403 returns ErrChatRefused instead of polling again.
func pollChat(ctx *security.RequestContext, convId, accountId string, backoff time.Duration, refusalEnds bool, more func(attempt int) bool) (LLMResponse, error) {
	headersMap := llmHeaders(ctx)
	for i := 0; more(i); i++ {
		select {
		case <-ctx.GetContext().Done():
			return LLMResponse{}, ctx.GetContext().Err()
		case <-time.After(backoff):
		}

		getReq := llmChatRequest{
			Action: llmAction{Name: "chat"},
			Input: llmChatInput{
				Request: llmChatInputRequest{
					ConversationId: convId,
					AccountId:      accountId,
				},
			},
		}

		resp, err := common.HttpPost(fmt.Sprintf("%s/v1/completions/chat_get", config.Config.LlmServerUrl),
			common.HttpWithHeaders(headersMap),
			common.HttpWithJsonBody(getReq),
			common.HttpWithContext(ctx.GetContext()))

		if err != nil {
			ctx.GetLogger().Error("llm: error in chat_get", "error", err, "attempt", i+1)
			continue
		}

		body, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			ctx.GetLogger().Error("llm: unable to read body in chat_get", "error", err)
			continue
		}

		if refusalEnds && (resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden) {
			ctx.GetLogger().Error("llm: chat_get refused", "status", resp.StatusCode, "body", string(body))
			return LLMResponse{}, fmt.Errorf("%w (%d)", ErrChatRefused, resp.StatusCode)
		}
		if resp.StatusCode != 200 {
			ctx.GetLogger().Warn("llm: chat_get returned non-200", "status", resp.StatusCode, "body", string(body))
			continue
		}

		getResponse := llmChatResponse{}
		if err := common.UnmarshalJson(body, &getResponse); err != nil {
			ctx.GetLogger().Error("llm: unable to unmarshal chat_get response", "error", err)
			continue
		}

		status := getResponse.Data.Status
		if status == "COMPLETED" {
			if len(getResponse.Data.Messages) > 0 {
				msg := getResponse.Data.Messages[len(getResponse.Data.Messages)-1]
				return LLMResponse{
					Message:        msg.Response,
					ConversationId: convId,
					SessionId:      getResponse.Data.SessionId,
					Status:         getResponse.Data.Status,
				}, nil
			}
			return LLMResponse{}, errors.New("llm: completed but no messages found")
		}

		if stoppedConversationStatuses[status] {
			return LLMResponse{}, fmt.Errorf("llm: conversation was %s before it answered", strings.ToLower(status))
		}

		if status == "FAILED" || status == "ERROR" {
			return LLMResponse{}, fmt.Errorf("llm: request failed with status: %s", status)
		}

		ctx.GetLogger().Info("llm: request in progress", "conversation_id", convId, "attempt", i+1)
	}
	return LLMResponse{}, ErrChatStillRunning
}

// ErrChatStillRunning: polling stopped before the conversation finished.
// peerName names llm-server in an error a user may read.
const peerName = "AI service"

var ErrChatStillRunning = errors.New("llm: max retry attempts reached")

// ErrChatRefused: llm-server refused to show the conversation to the caller.
var ErrChatRefused = errors.New("llm: not allowed to read the conversation")

func ProcessEventRequest(ctx *security.RequestContext, request LLMEventRequest) (LLMResponse, error) {
	return LLMResponse{}, errors.New("not supported")
}

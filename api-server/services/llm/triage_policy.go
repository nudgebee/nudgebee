package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"sync/atomic"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/security"
)

// The customer's alert severity policy lives in llm-server's knowledge base
// (#44040), mapped to the event_triage agent. Triage asks llm-server whether an
// account has one, and asks event_triage for a decision on each new alert.

// TriagePolicyAlertFacts mirrors llm-server's knowledge.TriageAlertFacts.
type TriagePolicyAlertFacts struct {
	Title       string `json:"title"`
	SubjectType string `json:"subject_type,omitempty"`
	SubjectName string `json:"subject_name,omitempty"`
	Client      string `json:"client,omitempty"`
	Group       string `json:"group,omitempty"`
	SourceTool  string `json:"source_tool,omitempty"`
	Check       string `json:"check,omitempty"`
	State       string `json:"state,omitempty"`
	Severity    string `json:"severity,omitempty"`
	Description string `json:"description,omitempty"`
}

// TriagePolicyState says whether an account has a policy, and its version.
type TriagePolicyState struct {
	HasPolicy     bool   `json:"has_policy"`
	PolicyVersion string `json:"policy_version"`
}

// TriagePolicyKBRef names the knowledge base a decision's line came from.
type TriagePolicyKBRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// TriagePolicyResult mirrors llm-server's knowledge.TriagePolicyResult.
type TriagePolicyResult struct {
	Status        string             `json:"status"`
	Applies       bool               `json:"applies"`
	Level         string             `json:"level"`
	QuotedLine    string             `json:"quoted_line"`
	KBRef         *TriagePolicyKBRef `json:"kb_ref"`
	PolicyVersion string             `json:"policy_version"`
	Reason        string             `json:"reason"`
}

// TriageAgentName is llm-server's alert triage agent. Both triage AI calls run as
// it, through the chat path, so they are budget-gated and attributed like any
// chat call.
const TriageAgentName = "event_triage"

// TriagePolicyCheckSource is the chat source of a policy check.
const TriagePolicyCheckSource = "triage_policy_check"

// Why a policy check gave no decision.
var (
	// ErrTriagePolicyUnreachable: llm-server could not be reached or failed
	// (5xx). It affects every tenant, so it is what pauses all checks.
	ErrTriagePolicyUnreachable = errors.New("llm-server unreachable")
	// ErrTriagePolicyTimeout: no answer before the deadline, which is about this
	// tenant's model, not llm-server.
	ErrTriagePolicyTimeout = errors.New("no answer in time")
	// ErrTriagePolicyBudgetExceeded: the tenant or account reached its AI budget
	// (llm-server's 429); no model was called.
	ErrTriagePolicyBudgetExceeded = errors.New("AI budget reached")
	// ErrTriagePolicyRefused: any other 4xx.
	ErrTriagePolicyRefused = errors.New("refused")
	// ErrTriagePolicyNoReply: a 200 without a usable decision.
	ErrTriagePolicyNoReply = errors.New("no usable reply")
)

// GetTriagePolicyState asks whether accountId has a triage policy.
func GetTriagePolicyState(sc *security.RequestContext, accountId string, timeout time.Duration) (TriagePolicyState, error) {
	var out TriagePolicyState
	err := callKnowledgeAction(sc, "ai_get_triage_policy_state", map[string]any{"account_id": accountId}, timeout, &out)
	return out, err
}

// triagePolicyChatRequest is a chat turn. Async is sent even when false: the
// chat endpoint treats a missing "async" as true and would answer 202.
type triagePolicyChatRequest struct {
	Query     string `json:"query"`
	AccountId string `json:"account_id"`
	UserId    string `json:"user_id,omitempty"`
	Async     bool   `json:"async"`
	Source    string `json:"source"`
}

// CheckTriagePolicy asks event_triage for accountId's policy decision on one
// alert: one synchronous chat turn, bounded by timeout, never retried or polled,
// because it runs in triage before the alert is notified. A failed check
// llm-server could answer comes back as a result with status "failed"; an error
// (one of the ErrTriagePolicy* above) means no answer at all.
func CheckTriagePolicy(sc *security.RequestContext, accountId, userId string, facts TriagePolicyAlertFacts, timeout time.Duration) (TriagePolicyResult, error) {
	factsJSON, err := json.Marshal(facts)
	if err != nil {
		return TriagePolicyResult{}, fmt.Errorf("triage policy: encoding the alert: %w", err)
	}
	ctx, cancel := context.WithTimeout(sc.GetContext(), timeout)
	defer cancel()
	// Whether a connection was made tells a server that never answered the dial
	// (unreachable) from one that took the request and ran out of time.
	var connected atomic.Bool
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{GotConn: func(httptrace.GotConnInfo) { connected.Store(true) }})
	body := llmChatRequest{Action: llmAction{Name: "chat"}, Input: llmChatInput{Request: triagePolicyChatRequest{
		Query:     "@" + TriageAgentName + " " + string(factsJSON),
		AccountId: accountId,
		UserId:    userId,
		Async:     false,
		Source:    TriagePolicyCheckSource,
	}}}
	resp, err := common.HttpPost(fmt.Sprintf("%s/v1/completions/chat", config.Config.LLMServerEndpoint),
		common.HttpWithJsonBody(body),
		common.HttpWithHeaders(llmRequestHeaders(sc, userId)),
		common.HttpWithTimeout(timeout),
		common.HttpWithContext(ctx),
	)
	if err != nil {
		return TriagePolicyResult{}, transportError(ctx, err, connected.Load())
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return TriagePolicyResult{}, transportError(ctx, err, true)
	}
	switch {
	case resp.StatusCode == http.StatusTooManyRequests:
		return TriagePolicyResult{}, ErrTriagePolicyBudgetExceeded
	case resp.StatusCode >= http.StatusInternalServerError:
		return TriagePolicyResult{}, fmt.Errorf("%w: status %d", ErrTriagePolicyUnreachable, resp.StatusCode)
	case resp.StatusCode != http.StatusOK:
		return TriagePolicyResult{}, fmt.Errorf("%w: status %d: %s", ErrTriagePolicyRefused, resp.StatusCode, firstAPIError(raw))
	}
	var envelope llmApiResponse
	if err := json.Unmarshal(raw, &envelope); err != nil || envelope.Data == nil {
		return TriagePolicyResult{}, fmt.Errorf("%w: unreadable response", ErrTriagePolicyNoReply)
	}
	if envelope.Data.Status != "COMPLETED" || len(envelope.Data.Response) == 0 {
		return TriagePolicyResult{}, fmt.Errorf("%w: status %q", ErrTriagePolicyNoReply, envelope.Data.Status)
	}
	var out TriagePolicyResult
	if err := json.Unmarshal([]byte(envelope.Data.Response[0]), &out); err != nil || out.Status == "" {
		return TriagePolicyResult{}, fmt.Errorf("%w: not a decision", ErrTriagePolicyNoReply)
	}
	return out, nil
}

// transportError classifies a failed request. No connection at all, even at
// the deadline, means llm-server could not be reached (every account is
// affected); the deadline passing once connected is a timeout (this account's
// model is slow).
func transportError(ctx context.Context, err error, connected bool) error {
	if !connected {
		return fmt.Errorf("%w: %v", ErrTriagePolicyUnreachable, err)
	}
	var netErr net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) ||
		(errors.As(err, &netErr) && netErr.Timeout()) {
		return fmt.Errorf("%w: %v", ErrTriagePolicyTimeout, err)
	}
	return fmt.Errorf("%w: %v", ErrTriagePolicyUnreachable, err)
}

// firstAPIError is the first error message of an API envelope, or "".
func firstAPIError(raw []byte) string {
	var envelope llmApiResponse
	if json.Unmarshal(raw, &envelope) != nil || len(envelope.Errors) == 0 {
		return ""
	}
	return envelope.Errors[0].Message
}

func callKnowledgeAction(sc *security.RequestContext, action string, input map[string]any, timeout time.Duration, out any) error {
	body := map[string]any{"action": llmAction{Name: action}, "input": input}
	resp, err := common.HttpPost(fmt.Sprintf("%s/v1/knowledgebases", config.Config.LLMServerEndpoint),
		common.HttpWithJsonBody(body),
		common.HttpWithHeaders(llmRequestHeaders(sc, "")),
		common.HttpWithTimeout(timeout),
		common.HttpWithContext(sc.GetContext()),
	)
	if err != nil {
		return fmt.Errorf("%s: %w: %v", action, ErrTriagePolicyUnreachable, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("%s: %w: reading response: %v", action, ErrTriagePolicyUnreachable, err)
	}
	if resp.StatusCode >= http.StatusInternalServerError {
		return fmt.Errorf("%s: %w: status %d", action, ErrTriagePolicyUnreachable, resp.StatusCode)
	}
	var envelope struct {
		Data   json.RawMessage `json:"data"`
		Errors []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return fmt.Errorf("%s: unreadable response (status %d): %w", action, resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusOK || len(envelope.Errors) > 0 {
		msg := ""
		if len(envelope.Errors) > 0 {
			msg = envelope.Errors[0].Message
		}
		return fmt.Errorf("%s: refused (status %d): %s", action, resp.StatusCode, msg)
	}
	if len(envelope.Data) == 0 {
		return fmt.Errorf("%s: no data in response", action)
	}
	return json.Unmarshal(envelope.Data, out)
}

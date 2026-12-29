package core

import (
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveNotificationSessionId guards the fix for the empty-conversation_id
// regression: a followup answer routed through the resume-v2 path returns a
// response with no SessionId, which previously went on the wire as
// conversation_id="" and got 404'd by the notification server — dropping every
// followup/final message after the first turn.
func TestResolveNotificationSessionId(t *testing.T) {
	const slackSession = "C08MHJWAA1Z-1779282615.385979"

	tests := []struct {
		name         string
		respSession  string
		reqSession   string
		wantSession  string
		wantFallback bool
	}{
		{
			name:         "uses response session when present",
			respSession:  slackSession,
			reqSession:   "OTHER-should-not-win",
			wantSession:  slackSession,
			wantFallback: false,
		},
		{
			name:         "falls back to request session when response empty",
			respSession:  "",
			reqSession:   slackSession,
			wantSession:  slackSession,
			wantFallback: true,
		},
		{
			name:         "both empty stays empty rather than inventing an id",
			respSession:  "",
			reqSession:   "",
			wantSession:  "",
			wantFallback: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, usedFallback := resolveNotificationSessionId(
				NBAgentResponse{SessionId: tc.respSession},
				NBAgentRequest{SessionId: tc.reqSession},
			)
			assert.Equal(t, tc.wantSession, got)
			assert.Equal(t, tc.wantFallback, usedFallback)
		})
	}
}

// TestRenderFollowupQuestion: Slack followups convert to mrkdwn, others pass through.
func TestRenderFollowupQuestion(t *testing.T) {
	const markdown = "# Plan\nApprove **this**?"

	t.Run("slack session converts markdown", func(t *testing.T) {
		got := renderFollowupQuestion(markdown, "C08MHJWAA1Z-1779282615.385979", "acc")
		assert.Equal(t, "*Plan*\nApprove *this*?", got)
	})

	t.Run("non-slack session keeps original markdown", func(t *testing.T) {
		got := renderFollowupQuestion(markdown, "fd343b9a-63e2-459c-8c22-3361f308d076", "acc")
		assert.Equal(t, markdown, got)
	})
}

// TestRenderFinalResponse: same gate as TestRenderFollowupQuestion, applied to
// the "final" response text - guards the fix where this case unconditionally
// called convertMarkdownToSlackMarkdown regardless of destination platform,
// corrupting Teams/Google-Chat messages with Slack-only mrkdwn syntax
// (**bold**->*bold*, [x](y)-><y|x>) that those platforms don't render.
func TestRenderFinalResponse(t *testing.T) {
	const markdown = "# Plan\nApprove **this**?"

	t.Run("slack session converts markdown", func(t *testing.T) {
		got := renderFinalResponse(markdown, "C08MHJWAA1Z-1779282615.385979", "acc")
		assert.Equal(t, "*Plan*\nApprove *this*?", got)
	})

	t.Run("non-slack session keeps original markdown", func(t *testing.T) {
		got := renderFinalResponse(markdown, "fd343b9a-63e2-459c-8c22-3361f308d076", "acc")
		assert.Equal(t, markdown, got)
	})
}

// TestChatCitationPageURL: Slack only links absolute http(s) URLs, so the page
// is left out when the app's address is not one.
func TestChatCitationPageURL(t *testing.T) {
	saved := config.Config.BaseUrl
	t.Cleanup(func() { config.Config.BaseUrl = saved })

	config.Config.BaseUrl = "https://app.example.com/"
	assert.Equal(t, "https://app.example.com/ask-nudgebee?accountId=acc&session_id=C0123456789-1792769289.338369",
		chatCitationPageURL("acc", "C0123456789-1792769289.338369"))
	assert.Equal(t, "", chatCitationPageURL("", "C0123456789-1.2"))

	config.Config.BaseUrl = "nudgebee"
	assert.Equal(t, "", chatCitationPageURL("acc", "C0123456789-1.2"))
}

// A plan step's approval (run_step, remediation loop) carries its type, key and the api package's details, so
// notifications-server draws it as the step's approval card; every other follow-up is sent exactly as before.
func TestWithRemediationApproval(t *testing.T) {
	orig := RemediationApprovalDetails
	t.Cleanup(func() { RemediationApprovalDetails = orig })
	RemediationApprovalDetails = func(*security.RequestContext, NBAgentRequest, FollowupRequest) map[string]any {
		return map[string]any{"recheck": true}
	}
	ctx := security.NewRequestContextForSuperAdmin()
	for _, f := range []FollowupRequest{
		{FollowupType: FollowupTypeToolConfirmation, ConfirmationKey: "kubectl_write"},
		{FollowupType: FollowupTypeToolConfirmation},
		{Question: "which cluster?"},
	} {
		data := map[string]any{"question": "q"}
		withRemediationApproval(ctx, NBAgentRequest{}, f, data)
		assert.Equal(t, map[string]any{"question": "q"}, data, "unchanged: %+v", f)
	}
	data := map[string]any{"question": "q"}
	withRemediationApproval(ctx, NBAgentRequest{}, FollowupRequest{FollowupType: FollowupTypeToolConfirmation, ConfirmationKey: "run_step:pv:1:apply"}, data)
	assert.Equal(t, map[string]any{"question": "q", "followupType": string(FollowupTypeToolConfirmation),
		"confirmationKey": "run_step:pv:1:apply", "remediation": map[string]any{"recheck": true}}, data)
}

// AfterAnswerSaved runs once for a completed turn and for no other outcome, and a panicking hook never reaches the
// turn.
func TestRunAfterAnswerSaved(t *testing.T) {
	original := AfterAnswerSaved
	t.Cleanup(func() { AfterAnswerSaved = original })
	ctx := security.NewRequestContextForSuperAdmin()
	request := NBAgentRequest{MessageId: "message-1", ConversationId: "conversation-1"}

	AfterAnswerSaved = nil
	assert.NotPanics(t, func() { runAfterAnswerSaved(ctx, request, ConversationStatusCompleted) })

	var announced []NBAgentRequest
	AfterAnswerSaved = func(_ *security.RequestContext, r NBAgentRequest) { announced = append(announced, r) }
	for _, status := range []ConversationStatus{
		ConversationStatusFailed, ConversationStatusWaiting, ConversationStatusWaitingForClientTool,
		ConversationStatusTerminated, ConversationStatusKilled, ConversationStatusInProgress,
	} {
		runAfterAnswerSaved(ctx, request, status)
	}
	assert.Empty(t, announced, "only a completed turn is announced")

	runAfterAnswerSaved(ctx, request, ConversationStatusCompleted)
	require.Len(t, announced, 1)
	assert.Equal(t, request, announced[0])

	AfterAnswerSaved = func(*security.RequestContext, NBAgentRequest) { panic("hook bug") }
	assert.NotPanics(t, func() { runAfterAnswerSaved(ctx, request, ConversationStatusCompleted) })
}

// Slack, Teams and Google Chat draw only the question, so a write card's review is appended to it;
// any other follow-up goes out unchanged.
func TestChatFollowupQuestion(t *testing.T) {
	q := "Allow this change?\nCommand - kubectl scale deploy/checkout --replicas=5 -n shop"
	assert.Equal(t, q, chatFollowupQuestion(q, FollowupRequest{}))
	got := chatFollowupQuestion(q, FollowupRequest{Review: &WriteCardReview{Undo: "kubectl scale deploy/checkout --replicas=3 -n shop", Reversible: ReviewReversibleYes, PriorStateSeen: true}})
	assert.Equal(t, q+"\n\n_Assistant's assessment — may be wrong_\nUndo: kubectl scale deploy/checkout --replicas=3 -n shop", got)
}

package core

import (
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"

	toolcore "nudgebee/llm/tools/core"
)

// TestFollowupRequestForToolOperationConfirmation_QuerySubstring guards the
// confirmation-followup builder against tool inputs that contain the literal
// "query" substring without a top-level string "query" key. The presence check
// is only a substring match, so the literal can appear inside the command text
// while the top-level key is something else (or null). Before the comma-ok
// guard, commandMap["query"].(string) panicked
// ("interface conversion: interface {} is nil, not string") on those inputs.
func TestFollowupRequestForToolOperationConfirmation_QuerySubstring(t *testing.T) {
	query := NBAgentRequest{AgentId: uuid.New().String()}
	agent := LLMAgent{}

	cases := []struct {
		name         string
		toolInput    string
		wantContains string
	}{
		{
			name:         "top-level string query is unwrapped",
			toolInput:    `{"query": "SELECT 1"}`,
			wantContains: "SELECT 1",
		},
		{
			name:         "query substring inside command value does not panic",
			toolInput:    `{"command": "SELECT * FROM t WHERE note = 'query'"}`,
			wantContains: `{"command": "SELECT * FROM t WHERE note = 'query'"}`,
		},
		{
			name:         "null query value does not panic",
			toolInput:    `{"query": null}`,
			wantContains: `{"query": null}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			action := NBAgentPlannerToolAction{Tool: "mysql_query_execute", ToolInput: tc.toolInput}
			var fr FollowupRequest
			var err error
			assert.NotPanics(t, func() {
				fr, err = FollowupRequestForToolOperationConfirmation(
					llmOverrideContext(), query, agent, action, toolcore.ToolRequestTypeUpdate, action.Tool, "")
			})
			assert.NoError(t, err)
			assert.Contains(t, fr.Question, tc.wantContains)
		})
	}
}

// A tool-provided question replaces the default "Command - <raw input>"
// rendering; an empty override keeps it.
func TestFollowupRequestForToolOperationConfirmation_QuestionOverride(t *testing.T) {
	query := NBAgentRequest{AgentId: uuid.New().String()}
	agent := LLMAgent{}
	action := NBAgentPlannerToolAction{Tool: "recommendation_apply", ToolInput: `{"recommendation_id":"rec-1"}`}

	fr, err := FollowupRequestForToolOperationConfirmation(
		llmOverrideContext(), query, agent, action, toolcore.ToolRequestTypeUpdate, "key-1",
		"Apply this change? memory 512Mi → 300Mi. Do you want to continue?")
	assert.NoError(t, err)
	assert.Equal(t, "Apply this change? memory 512Mi → 300Mi. Do you want to continue?", fr.Question)
	assert.Equal(t, "key-1", fr.ConfirmationKey)

	fr, err = FollowupRequestForToolOperationConfirmation(
		llmOverrideContext(), query, agent, action, toolcore.ToolRequestTypeUpdate, "key-1", "")
	assert.NoError(t, err)
	assert.Contains(t, fr.Question, "Tool(recommendation_apply) is trying to update cluster resources")
	assert.Contains(t, fr.Question, `{"recommendation_id":"rec-1"}`)
}

// genericConfirmationQuestion is the fallback FollowupRequestForToolOperationConfirmation
// uses when nothing overrides it; doAction also calls it directly when a
// destination can't be named, so the resolved command (not the LLM's raw
// input) still reaches the card.
func TestGenericConfirmationQuestion(t *testing.T) {
	action := NBAgentPlannerToolAction{Tool: "custom_container", ToolInput: `{"command":"date -u"}`}
	got := genericConfirmationQuestion(action, toolcore.ToolRequestTypeUpdate)
	assert.Equal(t, `Tool(custom_container) is trying to update cluster resources. Do you want to continue?
Command - {"command":"date -u"}`, got)
}

// The create path and the already-active-followup update path persist the same
// config — the update path silently dropping confirmationKey recorded the
// user's approval under the bare tool name, which a per-action-scoped tool's
// resume could never match (approval invisible → fail-fast on a confirmed run).
func TestFollowupMessageConfig_CarriesConfirmationKey(t *testing.T) {
	withKey := followupMessageConfig(FollowupRequest{
		Question:        "q",
		FollowupType:    FollowupTypeToolConfirmation,
		ToolName:        "recommendation_apply",
		ToolId:          "recommendation_apply-1",
		ConfirmationKey: "recommendation_apply:abc123",
	})
	assert.Equal(t, "recommendation_apply:abc123", withKey["confirmationKey"])
	assert.Equal(t, "recommendation_apply", withKey["toolName"])

	withoutKey := followupMessageConfig(FollowupRequest{
		Question:     "q",
		FollowupType: FollowupTypeToolConfirmation,
		ToolName:     "kubectl_execute",
	})
	_, present := withoutKey["confirmationKey"]
	assert.False(t, present, "per-tool confirmations must not gain an empty key entry")
}

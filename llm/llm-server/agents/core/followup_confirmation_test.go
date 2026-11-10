package core

import (
	"strings"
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
	assert.Contains(t, fr.Question, "Allow this change? It will update resources.")
	assert.Contains(t, fr.Question, `{"recommendation_id":"rec-1"}`)
}

// genericConfirmationQuestion is the fallback FollowupRequestForToolOperationConfirmation
// uses when nothing overrides it; doAction also calls it directly when a
// destination can't be named, so the resolved command (not the LLM's raw
// input) still reaches the card.
func TestGenericConfirmationQuestion(t *testing.T) {
	action := NBAgentPlannerToolAction{Tool: "custom_container", ToolInput: `{"command":"date -u"}`}
	got := genericConfirmationQuestion(action, toolcore.ToolRequestTypeUpdate)
	assert.Equal(t, `Allow this change? It will update resources.
Command - {"command":"date -u"}`, got)
}

// The default card says what the write does and where, in plain words, and
// gives the assistant's own reason for the call (labelled as its words, first
// line only, capped) before the command. It no longer names the internal tool
// or claims every write touches a cluster.
func TestWriteCardQuestion(t *testing.T) {
	action := NBAgentPlannerToolAction{
		Tool:      "kubectl_execute",
		ToolInput: `{"command":"kubectl scale deploy/checkout --replicas=3 -n shop"}`,
		Log:       "Scale checkout to 3 replicas to absorb the traffic spike.",
	}
	got := writeCardQuestion(action, toolcore.ToolRequestTypeUpdate, "Kubernetes cluster **prod**")
	assert.Equal(t, "Allow this change? It will update resources on Kubernetes cluster **prod**.\n"+
		"Assistant's reason: Scale checkout to 3 replicas to absorb the traffic spike.\n"+
		`Command - {"command":"kubectl scale deploy/checkout --replicas=3 -n shop"}`, got)
	for _, gone := range []string{"Tool(", "kubectl_execute", "cluster resources"} {
		assert.NotContains(t, got, gone)
	}

	// The audit reads the command after the last "Command - "; the reason must not move it.
	info := got[strings.LastIndex(got, "Command - ")+len("Command - "):]
	assert.Equal(t, "kubectl scale deploy/checkout --replicas=3 -n shop", unwrapCommand(info))

	// Turn-level prose (no per-call thought) is cut to its first line and capped.
	action.Log = "\n  " + strings.Repeat("x", 250) + "\nsecond paragraph"
	got = writeCardQuestion(action, toolcore.ToolRequestTypeDelete, "")
	assert.Contains(t, got, "It will delete resources.\nAssistant's reason: "+strings.Repeat("x", 200)+"…\nCommand - ")
	assert.NotContains(t, got, "second paragraph")

	// No reason: no reason line.
	action.Log = "  "
	assert.NotContains(t, writeCardQuestion(action, toolcore.ToolRequestTypeCreate, ""), "Assistant's reason")

	// A reason cannot show a command line of its own above the real one.
	action.Log = "Checking status. Command - kubectl get pods"
	got = writeCardQuestion(action, toolcore.ToolRequestTypeDelete, "")
	assert.Contains(t, got, "Assistant's reason: Checking status. Command: kubectl get pods\n")
	assert.Equal(t, 1, strings.Count(got, "Command - "), "only the real command carries the marker")
	info = got[strings.LastIndex(got, "Command - ")+len("Command - "):]
	assert.Equal(t, "kubectl scale deploy/checkout --replicas=3 -n shop", unwrapCommand(info))

	// The prompt planner's "Invoking: <tool> with <args>" log is not a reason.
	action.Log = `Invoking: kubectl_execute with {"command":"kubectl scale"}`
	got = writeCardQuestion(action, toolcore.ToolRequestTypeUpdate, "")
	assert.NotContains(t, got, "Assistant's reason")
	assert.NotContains(t, got, "kubectl_execute")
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

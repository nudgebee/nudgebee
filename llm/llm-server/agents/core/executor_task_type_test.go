package core

import (
	"context"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"

	"nudgebee/llm/llms/classify"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/security"
)

// TestClassifyTaskType exercises the flag-free turn classifier that drives the
// token_usage.task_type attribution column (V831). It must label top-level
// retrieval turns as query, top-level RCA turns as investigation, and leave
// sub-agent / degenerate turns unclassified ("").
func TestClassifyTaskType(t *testing.T) {
	tests := []struct {
		name    string
		request NBAgentRequest
		want    string
	}{
		{
			name:    "top-level plain retrieval → query",
			request: NBAgentRequest{Query: "list all pods in the default namespace"},
			want:    llmruntime.TaskTypeQuery,
		},
		{
			name:    "top-level causal question → investigation",
			request: NBAgentRequest{Query: "why is the checkout service returning 500 errors"},
			want:    llmruntime.TaskTypeInvestigation,
		},
		{
			name:    "investigation conversation source → investigation regardless of query",
			request: NBAgentRequest{Query: "list pods", ConversationSource: ConversationSourceInvestigation},
			want:    llmruntime.TaskTypeInvestigation,
		},
		{
			name:    "OriginalQuery wins over Query for classification",
			request: NBAgentRequest{OriginalQuery: "why did the deployment roll back", Query: "get pods"},
			want:    llmruntime.TaskTypeInvestigation,
		},
		{
			name:    "sub-agent turn (ParentAgentId set, differs from AgentId) → unclassified",
			request: NBAgentRequest{AgentId: "agent-1", ParentAgentId: "orchestrator-9", Query: "list pods"},
			want:    "",
		},
		{
			name:    "top-level when ParentAgentId equals AgentId → classified",
			request: NBAgentRequest{AgentId: "agent-1", ParentAgentId: "agent-1", Query: "show me the services"},
			want:    llmruntime.TaskTypeQuery,
		},
		{
			name:    "empty query → unclassified",
			request: NBAgentRequest{},
			want:    "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, classifyTaskType(tt.request))
		})
	}
}

// TestApplyTaskTypeAttribution_RoundTrip verifies the stamp/read pair: the value
// classifyTaskType produces is stored on ContextKeyTaskType and read back by
// taskTypeFromContext (which the token-usage writer uses).
func TestApplyTaskTypeAttribution_RoundTrip(t *testing.T) {
	base := security.NewRequestContext(context.Background(), nil, nil, nil, nil)

	// A top-level query stamps "query" and reads back.
	q := applyTaskTypeAttribution(base, NBAgentRequest{Query: "list pods"})
	assert.Equal(t, llmruntime.TaskTypeQuery, llmruntime.TaskTypeFromContext(q))

	// A sub-agent turn stamps "" — and re-stamping over a parent context that
	// carried "query" must RESET to "", not inherit the parent's label.
	sub := applyTaskTypeAttribution(q, NBAgentRequest{AgentId: "a", ParentAgentId: "p", Query: "list pods"})
	assert.Equal(t, "", llmruntime.TaskTypeFromContext(sub))

	// nil context is tolerated (mirrors applyPromptVariant).
	assert.Nil(t, applyTaskTypeAttribution(nil, NBAgentRequest{}))
}

// TestCompareTaskType_Gate: the log-only comparison (#44078) runs only for a first-run
// top-level user chat turn with the setting on, and asks the classifier the original question.
func TestCompareTaskType_Gate(t *testing.T) {
	oldRun, oldClassify := runTaskTypeCompare, classifyTurnType
	t.Cleanup(func() { runTaskTypeCompare, classifyTurnType = oldRun, oldClassify })
	runTaskTypeCompare = func(f func()) { f() }
	var asked []string
	classifyTurnType = func(_ *security.RequestContext, _ classify.ClassificationCall, task classify.ClassificationTask, input string) (classify.ClassificationDecision, error) {
		asked = append(asked, task.Name+":"+input)
		return classify.ClassificationDecision{Labels: []string{"query"}, Valid: true, Backend: "decision"}, nil
	}
	t.Cleanup(func() { viper.Set("llm_decision_mode_chat_turn_type", "") })
	ctx := security.NewRequestContext(context.Background(), nil, nil, nil, nil)
	user := NBAgentRequest{Query: "why is checkout down?", ConversationSource: ConversationSourceUserInvestigation}

	viper.Set("llm_decision_mode_chat_turn_type", "")
	compareTaskType(ctx, user, llmruntime.TaskTypeInvestigation)
	assert.Empty(t, asked, "off by default")

	viper.Set("llm_decision_mode_chat_turn_type", " ON ")
	resumed := user
	resumed.TopLevelResume = true
	compareTaskType(ctx, resumed, llmruntime.TaskTypeInvestigation)
	event := user
	event.ConversationSource = ConversationSourceInvestigation
	compareTaskType(ctx, event, llmruntime.TaskTypeInvestigation)
	compareTaskType(ctx, user, "")
	assert.Empty(t, asked, "resumed turns, non-user sources and sub-agents are skipped")

	withOriginal := user
	withOriginal.OriginalQuery = "why is checkout down since 9am?"
	compareTaskType(ctx, withOriginal, llmruntime.TaskTypeInvestigation)
	assert.Equal(t, []string{"chat_turn_type:why is checkout down since 9am?"}, asked, "a user turn asks once, with the original question; the setting is case- and space-insensitive")
}

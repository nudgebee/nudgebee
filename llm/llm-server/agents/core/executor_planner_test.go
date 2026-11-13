package core

import (
	"context"
	"fmt"
	"log/slog"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- Mocks ---

type MockContextCapturingTool struct {
	NameVal      string
	CapturedCtx  string
	ReturnOutput string
	ReturnStatus toolcore.NBToolResponseStatus
}

type MockConfigurableTool struct {
	MockContextCapturingTool
}

type MockClassifiedTool struct {
	MockContextCapturingTool
	RequestType  toolcore.ToolRequestType
	InferenceErr error
}

func (m *MockClassifiedTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (toolcore.ToolRequestType, error) {
	return m.RequestType, m.InferenceErr
}

type MockPromptClassifiedTool struct {
	MockClassifiedTool
}

func (m *MockPromptClassifiedTool) InferToolRequestTypePrompt(_ *security.RequestContext, _, _ string) (string, error) {
	return "classify this request", nil
}

type MockAgentTypeTool struct {
	MockContextCapturingTool
}

func (m *MockAgentTypeTool) GetType() toolcore.NBToolType {
	return toolcore.NBToolTypeAgent
}

func (m *MockConfigurableTool) ConfigSchema(_ *security.RequestContext) toolcore.ToolConfigSchema {
	return toolcore.ToolConfigSchema{}
}

func TestParallelPreflightDoesNotBorrowConfigFromUnrelatedTool(t *testing.T) {
	actionTool := &MockContextCapturingTool{NameVal: "kubectl_execute"}
	unrelatedConfigTool := &MockConfigurableTool{
		MockContextCapturingTool: MockContextCapturingTool{NameVal: "unrelated_integration"},
	}

	name, unresolved := unresolvedConfigForActionTool(actionTool, nil, 2)
	assert.False(t, unresolved, "the action must not inherit a sibling tool's config requirement")
	assert.Empty(t, name)

	name, unresolved = unresolvedConfigForActionTool(unrelatedConfigTool, nil, 2)
	assert.True(t, unresolved, "a configurable action tool must still force sequential preflight")
	assert.Equal(t, "unrelated_integration", name)

	name, unresolved = unresolvedConfigForActionTool(unrelatedConfigTool, map[string]string{"unrelated_integration": "config-1"}, 2)
	assert.False(t, unresolved, "a resolved configurable action remains parallel-safe")
	assert.Equal(t, "unrelated_integration", name)

	name, unresolved = unresolvedConfigForActionTool(unrelatedConfigTool, nil, 1)
	assert.False(t, unresolved, "a single available config cannot require a selection followup")
	assert.Equal(t, "unrelated_integration", name)

	name, unresolved = unresolvedConfigForActionTool(unrelatedConfigTool, nil, 0)
	assert.False(t, unresolved, "missing config is a tool failure, not a selection followup")
	assert.Equal(t, "unrelated_integration", name)
}

func TestParallelAuthorizationFallbackPolicy(t *testing.T) {
	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	tests := []struct {
		name string
		tool toolcore.NBTool
		want string
	}{
		{
			name: "nil registry entry is ignored",
		},
		{
			name: "no classifier remains parallel eligible",
			tool: &MockContextCapturingTool{NameVal: "legacy_read_tool"},
		},
		{
			name: "agent authorization belongs to child executor",
			tool: &MockAgentTypeTool{MockContextCapturingTool: MockContextCapturingTool{NameVal: "logs"}},
		},
		{
			name: "static read remains parallel eligible",
			tool: &MockClassifiedTool{MockContextCapturingTool: MockContextCapturingTool{NameVal: "kubectl_execute"}, RequestType: toolcore.ToolRequestTypeRead},
		},
		{
			name: "static write requires sequential execution",
			tool: &MockClassifiedTool{MockContextCapturingTool: MockContextCapturingTool{NameVal: "kubectl_execute"}, RequestType: toolcore.ToolRequestTypeUpdate},
			want: "potential_write",
		},
		{
			name: "implemented but unknown classifier fails closed",
			tool: &MockPromptClassifiedTool{MockClassifiedTool: MockClassifiedTool{MockContextCapturingTool: MockContextCapturingTool{NameVal: "kubectl_execute"}}},
			want: "llm_only_request_classification",
		},
		{
			name: "unknown static classifier without fallback also fails closed",
			tool: &MockClassifiedTool{MockContextCapturingTool: MockContextCapturingTool{NameVal: "custom_execute"}},
			want: "unknown_static_request_classification",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, parallelAuthorizationFallbackReason(ctx, tc.tool, "tool", "request"))
		})
	}
}

func (m *MockContextCapturingTool) Name() string {
	return m.NameVal
}

func (m *MockContextCapturingTool) Description() string {
	return "Mock tool"
}

func (m *MockContextCapturingTool) GetType() toolcore.NBToolType {
	return toolcore.NBToolTypeTool
}

func (m *MockContextCapturingTool) Call(ctx toolcore.NbToolContext, request toolcore.NBToolCallRequest) (toolcore.NBToolResponse, error) {
	m.CapturedCtx = ctx.QueryContext
	return toolcore.NBToolResponse{
		Data:   m.ReturnOutput,
		Status: m.ReturnStatus,
	}, nil
}

func (m *MockContextCapturingTool) InputSchema() toolcore.ToolSchema {
	return toolcore.ToolSchema{}
}

// MockAgent implements NBAgent
type MockAgent struct {
	SupportedTools []toolcore.NBTool
}

func (m *MockAgent) GetName() string          { return "mock_agent" }
func (m *MockAgent) GetNameAliases() []string { return []string{} }
func (m *MockAgent) GetDescription() string   { return "mock description" }
func (m *MockAgent) GetSupportedTools(ctx *security.RequestContext) []toolcore.NBTool {
	return m.SupportedTools
}
func (m *MockAgent) GetSystemPrompt(ctx *security.RequestContext, query NBAgentRequest) NBAgentPrompt {
	return NBAgentPrompt{}
}
func (m *MockAgent) GetPlannerType() AgentPlannerType { return AgentPlannerTypeOrchestrating }

// --- New Tests ---

func TestDoIterationSequential_ContextBuilding(t *testing.T) {
	// Setup tools
	tool1 := &MockContextCapturingTool{NameVal: "TOOL1", ReturnOutput: "Output1", ReturnStatus: toolcore.NBToolResponseStatusSuccess}
	tool2 := &MockContextCapturingTool{NameVal: "TOOL2", ReturnOutput: "Output2", ReturnStatus: toolcore.NBToolResponseStatusSuccess}
	nameToTool := map[string]toolcore.NBTool{
		"TOOL1": tool1,
		"TOOL2": tool2,
	}

	// Setup dependencies
	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	mockAgent := &MockAgent{SupportedTools: []toolcore.NBTool{tool1, tool2}}

	agentRequest := NBAgentRequest{
		AccountId:      "cccccccc-cccc-cccc-cccc-cccccccccccc",
		UserId:         "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
		ConversationId: "conv_id",
		MessageId:      "msg_id",
		AgentId:        "agent_id",
	}

	executor := &plannerExecutor{
		ctx:           ctx,
		agent:         mockAgent,
		agentRequest:  agentRequest,
		toolCallCache: turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}

	// Setup previous steps (simulating history)
	prevSteps := []NBAgentPlannerToolActionStep{
		{
			Action:      NBAgentPlannerToolAction{ToolID: "Plan1", Tool: "TOOL1", ToolInput: "Input1"},
			Observation: "Output1",
			Status:      ToolStatusSuccess,
		},
	}

	// Setup actions for this iteration
	// Action 2 depends on Plan1.
	actions := []NBAgentPlannerToolAction{
		{
			ToolID:     "Plan2",
			Tool:       "TOOL2",
			ToolInput:  "Input2",
			Dependency: []string{"Plan1"},
		},
	}

	// Execute
	_, _, err := executor.doIterationSequential(prevSteps, nameToTool, actions)
	assert.NoError(t, err)

	// Verify context captured by Tool2
	expectedPart := "\n#PlanId: Plan1\n#ToolName: TOOL1\n#Question: Input1\n#Answer: Output1\n"
	assert.Contains(t, tool2.CapturedCtx, expectedPart, "Sequential execution context should contain properly formatted previous step")
}

func TestDoIterationParallel_ContextBuilding(t *testing.T) {
	// Setup tools
	tool1 := &MockContextCapturingTool{NameVal: "TOOL1", ReturnOutput: "Output1", ReturnStatus: toolcore.NBToolResponseStatusSuccess}
	tool2 := &MockContextCapturingTool{NameVal: "TOOL2", ReturnOutput: "Output2", ReturnStatus: toolcore.NBToolResponseStatusSuccess}
	nameToTool := map[string]toolcore.NBTool{
		"TOOL1": tool1,
		"TOOL2": tool2,
	}

	// Setup dependencies
	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	mockAgent := &MockAgent{SupportedTools: []toolcore.NBTool{tool1, tool2}}
	agentRequest := NBAgentRequest{
		AccountId:      "cccccccc-cccc-cccc-cccc-cccccccccccc",
		UserId:         "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
		ConversationId: "conv_id",
		MessageId:      "msg_id",
		AgentId:        "agent_id",
	}

	executor := &plannerExecutor{
		ctx:             ctx,
		agent:           mockAgent,
		agentRequest:    agentRequest,
		summaryToolName: "TOOL2", // Bypass rewriteToolInput for TOOL2
		toolCallCache:   turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}

	// Setup actions
	// Plan1: Independent
	// Plan2: Depends on Plan1
	actions := []NBAgentPlannerToolAction{
		{
			ToolID:     "Plan1",
			Tool:       "TOOL1",
			ToolInput:  "Input1",
			Dependency: []string{},
		},
		{
			ToolID:     "Plan2",
			Tool:       "TOOL2",
			ToolInput:  "Input2",
			Dependency: []string{"Plan1"},
		},
	}

	// Execute
	// We need a timeout because it uses goroutines
	done := make(chan struct{})
	go func() {
		_, _, err := executor.doIterationParallel(context.Background(), nil, nameToTool, actions)
		assert.NoError(t, err)
		close(done)
	}()

	select {
	case <-done:
		// success
	case <-time.After(5 * time.Second):
		t.Fatal("doIterationParallel timed out")
	}

	// Verify
	expectedPart := "\n#PlanId: Plan1\n#ToolName: TOOL1\n#Question: Input1\n#Answer: Output1\n"
	assert.Contains(t, tool2.CapturedCtx, expectedPart, "Parallel execution context for dependent tool should contain dependency result")
}

// TestDoIterationParallel_NoDependency_BlindExecution reproduces the logs-agent
// file_ref bug structurally (see agents/agent_logs_fetch.go and agents/agent_logs.go):
// planner_react_3.go's processToolActions never populates Dependency for a live
// <actions> block, so when the model batches a fetch_logs-style action and a
// dependent shell_execute-style action in the same turn, both land here with
// Dependency: []string{} — exactly like Plan1/Plan2 below. Contrast with
// TestDoIterationParallel_ContextBuilding, where declaring Dependency: []string
// {"Plan1"} threads FETCH_LOGS's real output into SHELL_EXECUTE's context. With
// zero Dependency, that never happens: SHELL_EXECUTE runs blind to FETCH_LOGS's
// real (runtime-generated) output, which is why a model-guessed filename can
// never match the file fetch_logs actually saves.
func TestDoIterationParallel_NoDependency_BlindExecution(t *testing.T) {
	// FETCH_LOGS stands in for the real tool: its output (a file_ref) is only
	// known once it actually runs — it is not derivable in advance.
	tool1 := &MockContextCapturingTool{NameVal: "FETCH_LOGS", ReturnOutput: `{"file_ref":"logs_pinot_1784552556131489668.txt"}`, ReturnStatus: toolcore.NBToolResponseStatusSuccess}
	// SHELL_EXECUTE stands in for shell_execute grepping a *guessed* file_ref —
	// exactly what the model has to write when it plans this in the same turn.
	tool2 := &MockContextCapturingTool{NameVal: "SHELL_EXECUTE", ReturnOutput: "grep: logs_kubectl_1784552026142158849.txt: No such file or directory", ReturnStatus: toolcore.NBToolResponseStatusSuccess}
	nameToTool := map[string]toolcore.NBTool{
		"FETCH_LOGS":    tool1,
		"SHELL_EXECUTE": tool2,
	}

	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	mockAgent := &MockAgent{SupportedTools: []toolcore.NBTool{tool1, tool2}}
	agentRequest := NBAgentRequest{
		AccountId:      "cccccccc-cccc-cccc-cccc-cccccccccccc",
		UserId:         "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
		ConversationId: "conv_id",
		MessageId:      "msg_id",
		AgentId:        "agent_id",
	}

	executor := &plannerExecutor{
		ctx:             ctx,
		agent:           mockAgent,
		agentRequest:    agentRequest,
		summaryToolName: "SHELL_EXECUTE", // Bypass rewriteToolInput, matching reality — it only fires when len(Dependency) > 0 anyway (executor_planner.go:3805-3806).
		toolCallCache:   turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}

	// Mirrors exactly what processToolActions constructs for a live multi-action
	// turn: no Dependency on either action.
	actions := []NBAgentPlannerToolAction{
		{ToolID: "Plan1", Tool: "FETCH_LOGS", ToolInput: "fetch rabbitmq-0 logs", Dependency: []string{}},
		{ToolID: "Plan2", Tool: "SHELL_EXECUTE", ToolInput: `grep ERROR logs_kubectl_1784552026142158849.txt`, Dependency: []string{}},
	}

	done := make(chan struct{})
	go func() {
		_, _, err := executor.doIterationParallel(context.Background(), nil, nameToTool, actions)
		assert.NoError(t, err)
		close(done)
	}()

	select {
	case <-done:
		// success
	case <-time.After(5 * time.Second):
		t.Fatal("doIterationParallel timed out")
	}

	// The real FETCH_LOGS output never reaches SHELL_EXECUTE's context. This is
	// the structural root cause: nothing about the model's request is checked
	// here — the same-wave dispatch alone guarantees the grep runs blind.
	assert.NotContains(t, tool2.CapturedCtx, "file_ref", "SHELL_EXECUTE should never see FETCH_LOGS's real output when no Dependency is declared — this is why a same-turn guessed filename can't match")
}

func TestDoIterationParallel_SelfDependency(t *testing.T) {
	// Setup tools
	tool1 := &MockContextCapturingTool{NameVal: "TOOL1", ReturnOutput: "Output1", ReturnStatus: toolcore.NBToolResponseStatusSuccess}
	nameToTool := map[string]toolcore.NBTool{
		"TOOL1": tool1,
	}

	// Setup dependencies
	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	mockAgent := &MockAgent{SupportedTools: []toolcore.NBTool{tool1}}
	agentRequest := NBAgentRequest{
		AccountId:      "cccccccc-cccc-cccc-cccc-cccccccccccc",
		UserId:         "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
		ConversationId: "conv_id",
		MessageId:      "msg_id",
		AgentId:        "agent_id",
	}

	executor := &plannerExecutor{
		ctx:             ctx,
		agent:           mockAgent,
		agentRequest:    agentRequest,
		summaryToolName: "TOOL1", // Bypass rewriteToolInput
		toolCallCache:   turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}

	// Setup action with SELF DEPENDENCY
	actions := []NBAgentPlannerToolAction{
		{
			ToolID:     "Plan1",
			Tool:       "TOOL1",
			ToolInput:  "Input1",
			Dependency: []string{"Plan1"}, // Depends on itself!
		},
	}

	// Execute
	done := make(chan struct{})
	var steps []NBAgentPlannerToolActionStep
	var err error
	go func() {
		steps, _, err = executor.doIterationParallel(context.Background(), nil, nameToTool, actions)
		close(done)
	}()

	select {
	case <-done:
		// success
	case <-time.After(5 * time.Second):
		t.Fatal("doIterationParallel timed out (likely deadlock)")
	}

	assert.NoError(t, err)
	assert.Len(t, steps, 1)
	assert.Equal(t, "Plan1", steps[0].Action.ToolID)
	assert.Equal(t, ToolStatusSuccess, steps[0].Status)
}

// TestDoIterationParallel_MultipleClientToolsAggregated verifies that when a
// parallel batch dispatches N ClientToolWrappers — each returning
// WAITING_FOR_CLIENT_TOOL with single-tool AdditionalDetails — the executor
// aggregates ALL of them into AdditionalDetails["client_tools"]. Without this,
// only waitingFollowups[0]'s tool surfaces to chat_get and the rest are
// silently dropped, breaking parallel emission for client-tool agents (tbench).
func TestDoIterationParallel_MultipleClientToolsAggregated(t *testing.T) {
	clientTools := []toolcore.NBToolCommand{
		{Name: "shell_a", Description: "shell a", InputSchema: toolcore.ToolSchema{}},
		{Name: "shell_b", Description: "shell b", InputSchema: toolcore.ToolSchema{}},
		{Name: "shell_c", Description: "shell c", InputSchema: toolcore.ToolSchema{}},
	}

	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	mockAgent := &MockAgent{SupportedTools: []toolcore.NBTool{}} // client tools resolve via agentRequest.ClientTools fallback

	agentRequest := NBAgentRequest{
		AccountId:      "cccccccc-cccc-cccc-cccc-cccccccccccc",
		UserId:         "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
		ConversationId: "conv_id",
		MessageId:      "msg_id",
		AgentId:        "agent_id",
		ClientTools:    clientTools,
	}

	executor := &plannerExecutor{
		ctx:           ctx,
		agent:         mockAgent,
		agentRequest:  agentRequest,
		toolCallCache: turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}

	actions := []NBAgentPlannerToolAction{
		{ToolID: "E1", Tool: "shell_a", ToolInput: `{"command":"ls /tmp"}`},
		{ToolID: "E2", Tool: "shell_b", ToolInput: `{"command":"cat /etc/os-release"}`},
		{ToolID: "E3", Tool: "shell_c", ToolInput: `{"command":"uname -a"}`},
	}

	done := make(chan struct{})
	var steps []NBAgentPlannerToolActionStep
	var finish *NBAgentPlannerFinishAction
	var err error
	go func() {
		steps, finish, err = executor.doIterationParallel(context.Background(), nil, map[string]toolcore.NBTool{}, actions)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("doIterationParallel timed out")
	}

	assert.NoError(t, err)
	assert.NotNil(t, finish, "expected a finish action since all actions are client tools")
	assert.Equal(t, ConversationStatusWaitingForClientTool, finish.Status)

	// All three nodes ran and produced WaitingForClient steps in newStepsThisIteration.
	assert.Len(t, steps, 3)
	for _, s := range steps {
		assert.Equal(t, ToolStatusWaitingForClient, s.Status)
	}

	// Aggregation: every dispatched client-tool call is surfaced via client_tools.
	rawTools, ok := finish.AdditionalDetails["client_tools"]
	assert.True(t, ok, "AdditionalDetails['client_tools'] should be set when >1 client tools wait")
	tools, ok := rawTools.([]any)
	assert.True(t, ok, "client_tools should be []any")
	assert.Len(t, tools, 3)

	seenIds := map[string]bool{}
	for _, raw := range tools {
		tc, ok := raw.(map[string]any)
		assert.True(t, ok)
		seenIds[tc["tool_id"].(string)] = true
		assert.NotEmpty(t, tc["tool_name"])
		assert.NotEmpty(t, tc["tool_input"])
	}
	assert.True(t, seenIds["E1"] && seenIds["E2"] && seenIds["E3"], "all three tool_ids should be present")

	// Resume state preserves all N actions so the planner re-enters them after
	// the client returns results. Without this, siblings are re-planned by the
	// LLM on resume (token waste, plan drift).
	assert.Len(t, executor.currentAction, 3)
}

// TestDoIterationParallel_SameClientToolMultipleCalls verifies aggregation
// fires even when N>1 actions target the SAME client tool with different
// inputs. tbench-style workloads frequently emit "shell_execute /tmp/A" +
// "shell_execute /tmp/B" in one parallel turn; both must surface to the
// adapter, not just the first.
func TestDoIterationParallel_SameClientToolMultipleCalls(t *testing.T) {
	clientTools := []toolcore.NBToolCommand{
		{Name: "shell_only", Description: "shell only", InputSchema: toolcore.ToolSchema{}},
	}
	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	mockAgent := &MockAgent{SupportedTools: []toolcore.NBTool{}}
	agentRequest := NBAgentRequest{
		AccountId:      "cccccccc-cccc-cccc-cccc-cccccccccccc",
		UserId:         "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
		ConversationId: "conv_id",
		MessageId:      "msg_id",
		AgentId:        "agent_id",
		ClientTools:    clientTools,
	}
	executor := &plannerExecutor{
		ctx:           ctx,
		agent:         mockAgent,
		agentRequest:  agentRequest,
		toolCallCache: turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}

	actions := []NBAgentPlannerToolAction{
		{ToolID: "E1", Tool: "shell_only", ToolInput: `{"command":"echo hi"}`},
		{ToolID: "E2", Tool: "shell_only", ToolInput: `{"command":"echo bye"}`},
	}

	done := make(chan struct{})
	var finish *NBAgentPlannerFinishAction
	go func() {
		_, finish, _ = executor.doIterationParallel(context.Background(), nil, map[string]toolcore.NBTool{}, actions)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("doIterationParallel timed out")
	}

	// Two parallel calls of the same client tool — both should aggregate.
	assert.NotNil(t, finish)
	assert.Equal(t, ConversationStatusWaitingForClientTool, finish.Status)
	rawTools, ok := finish.AdditionalDetails["client_tools"]
	assert.True(t, ok)
	tools := rawTools.([]any)
	assert.Len(t, tools, 2)
}

// MockDelayingTool sleeps before returning, simulating a slow LLM/relay call.
// Used to exercise the cleanup-while-workers-still-running race.
type MockDelayingTool struct {
	NameVal      string
	Delay        time.Duration
	ReturnOutput string
}

func (m *MockDelayingTool) Name() string                 { return m.NameVal }
func (m *MockDelayingTool) Description() string          { return "Delaying mock tool" }
func (m *MockDelayingTool) GetType() toolcore.NBToolType { return toolcore.NBToolTypeTool }
func (m *MockDelayingTool) InputSchema() toolcore.ToolSchema {
	return toolcore.ToolSchema{}
}
func (m *MockDelayingTool) Call(ctx toolcore.NbToolContext, request toolcore.NBToolCallRequest) (toolcore.NBToolResponse, error) {
	time.Sleep(m.Delay)
	return toolcore.NBToolResponse{
		Data:   m.ReturnOutput,
		Status: toolcore.NBToolResponseStatusSuccess,
	}, nil
}

// TestDoIterationParallel_NoRaceOnContextCancel verifies that cancelling the
// parent context while workers are still in flight does not panic on
// channel-send-after-close (the race that the previous safeResultSend/recover()
// helper papered over). With the producerWg fix, cleanup() waits for all
// workers before closing resultsChan, so plain channel sends are panic-safe.
//
// Run with -race for full effect.
func TestDoIterationParallel_NoRaceOnContextCancel(t *testing.T) {
	const numActions = 8
	tools := make(map[string]toolcore.NBTool, numActions)
	supported := make([]toolcore.NBTool, 0, numActions)
	actions := make([]NBAgentPlannerToolAction, 0, numActions)
	for i := 0; i < numActions; i++ {
		name := "TOOL" + string(rune('A'+i))
		tool := &MockDelayingTool{
			NameVal:      name,
			Delay:        50 * time.Millisecond,
			ReturnOutput: "ok-" + name,
		}
		tools[name] = tool
		supported = append(supported, tool)
		actions = append(actions, NBAgentPlannerToolAction{
			ToolID:    "Plan" + string(rune('A'+i)),
			Tool:      name,
			ToolInput: "input",
		})
	}

	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	mockAgent := &MockAgent{SupportedTools: supported}
	agentRequest := NBAgentRequest{
		AccountId:      "cccccccc-cccc-cccc-cccc-cccccccccccc",
		UserId:         "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
		ConversationId: "conv_id",
		MessageId:      "msg_id",
		AgentId:        "agent_id",
	}
	executor := &plannerExecutor{
		ctx:           ctx,
		agent:         mockAgent,
		agentRequest:  agentRequest,
		toolCallCache: turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}

	// Cancel partway through to force cleanup() while goroutines are still running.
	parentCtx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	done := make(chan struct{})
	go func() {
		// We don't assert on err — the cancel will produce ctx.Err(). The point
		// of the test is that this returns at all (no panic, no deadlock).
		_, _, _ = executor.doIterationParallel(parentCtx, nil, tools, actions)
		close(done)
	}()

	select {
	case <-done:
		// success — function returned cleanly
	case <-time.After(5 * time.Second):
		t.Fatal("doIterationParallel deadlocked after context cancel")
	}
}

// --- Original Tests (Restored) ---

func TestEvaluateConditionsConditionLLM(t *testing.T) {
	t.Skip("Skipping long running test")
	// Setup mock plannerExecutor dependencies
	ctx := security.NewRequestContextForTenantAccountAdmin(os.Getenv("TEST_TENANT"), os.Getenv("TEST_USER"), []string{os.Getenv("TEST_ACCOUNT")})
	llmAgent := LLMAgent{}
	agentRequest := NBAgentRequest{
		AccountId: "cccccccc-cccc-cccc-cccc-cccccccccccc",
	}
	// Create a minimal plannerExecutor instance
	executor := &plannerExecutor{
		ctx:           ctx,
		agent:         llmAgent,
		agentRequest:  agentRequest,
		toolCallCache: turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}

	testCases := []struct {
		name            string
		action          NBAgentPlannerToolAction
		availableSteps  []NBAgentPlannerToolActionStep
		expectedExecute bool
		expectError     bool
		errorSubstring  string
	}{
		{
			name: "LLM Condition True",
			action: NBAgentPlannerToolAction{
				ToolID: "action1",
				Tool:   "tool1",
				Condition: NBAgentPlannerToolActionCondition{
					Prompt:           `"{{input_data}} \nIs this true?`,
					ExpectedResponse: "true",
				},
				Dependency: []string{"action2"},
			},
			availableSteps: []NBAgentPlannerToolActionStep{
				{Action: NBAgentPlannerToolAction{ToolID: "action2", Tool: "tool2"}, Observation: "Sky is blue."},
			},
			expectedExecute: true,
			expectError:     false,
		},
		{
			name: "LLM Condition False (Response Mismatch)",
			action: NBAgentPlannerToolAction{
				ToolID: "action1",
				Tool:   "tool1",
				Condition: NBAgentPlannerToolActionCondition{
					Prompt:           "{{input_data}} \n Is this true?",
					ExpectedResponse: "true",
				},
				Dependency: []string{"action2"},
			},
			availableSteps: []NBAgentPlannerToolActionStep{
				{Action: NBAgentPlannerToolAction{ToolID: "action2", Tool: "tool2"}, Observation: "Sky is Red."},
			},
			expectedExecute: false,
			expectError:     false,
		},
		{
			name: "LLM Condition with Input Data (String)",
			action: NBAgentPlannerToolAction{
				ToolID:     "action2",
				Tool:       "tool2",
				Dependency: []string{"dep1"},
				Condition: NBAgentPlannerToolActionCondition{
					Prompt:           "Analyze: '{{input_data}}'. Is it positive?",
					ExpectedResponse: "true",
				},
			},
			availableSteps: []NBAgentPlannerToolActionStep{
				{Action: NBAgentPlannerToolAction{ToolID: "dep1", Tool: "dep_tool"}, Observation: "vaue = 1000"},
			},
			expectedExecute: true,
			expectError:     false,
		},
		{
			name: "LLM Condition with Input Data (JSON)",
			action: NBAgentPlannerToolAction{
				ToolID:     "action3",
				Tool:       "tool3",
				Dependency: []string{"dep2"},
				Condition: NBAgentPlannerToolActionCondition{
					Prompt:           "Analyze JSON: '{{input_data}}'. \n\nIs status success?",
					ExpectedResponse: "true",
				},
			},
			availableSteps: []NBAgentPlannerToolActionStep{
				{Action: NBAgentPlannerToolAction{ToolID: "dep2", Tool: "dep_tool"}, Observation: `{"status": "success", "value": 100}`},
			},
			expectedExecute: true,
			expectError:     false,
		},
		{
			name: "LLM Condition with Input Data (Multiple Dependencies)",
			action: NBAgentPlannerToolAction{
				ToolID:     "action4",
				Tool:       "tool4",
				Dependency: []string{"dep3", "dep4"},
				Condition: NBAgentPlannerToolActionCondition{
					Prompt:           "Analyze data: '{{input_data}}'. Is the combined status good?",
					ExpectedResponse: "true",
				},
			},
			availableSteps: []NBAgentPlannerToolActionStep{
				{Action: NBAgentPlannerToolAction{ToolID: "dep3", Tool: "dep_tool_3"}, Observation: `{"status": "ok"}`},
				{Action: NBAgentPlannerToolAction{ToolID: "dep4", Tool: "dep_tool_4"}, Observation: "All checks passed."},
			},
			expectedExecute: true,
			expectError:     false,
		},
		{
			name: "LLM Condition Fails (LLM Error)",
			action: NBAgentPlannerToolAction{
				ToolID: "action5",
				Tool:   "tool5",
				Condition: NBAgentPlannerToolActionCondition{
					Prompt:           "Cause an error",
					ExpectedResponse: "false",
				},
			},
			availableSteps:  []NBAgentPlannerToolActionStep{},
			expectedExecute: false,
			expectError:     true,
			errorSubstring:  "LLM condition call failed",
		},
		{
			name: "LLM Condition Fails (Empty LLM Response)",
			action: NBAgentPlannerToolAction{
				ToolID: "action6",
				Tool:   "tool6",
				Condition: NBAgentPlannerToolActionCondition{
					Prompt:           "Return empty",
					ExpectedResponse: "false",
				},
			},
			availableSteps:  []NBAgentPlannerToolActionStep{},
			expectedExecute: true,
			expectError:     false,
			errorSubstring:  "LLM condition call failed",
		},
		{
			name: "LLM Condition with Dependency Not Found",
			action: NBAgentPlannerToolAction{
				ToolID:     "action7",
				Tool:       "tool7",
				Dependency: []string{"missing_dep"},
				Condition: NBAgentPlannerToolActionCondition{
					Prompt:           "Analyze: '{{input_data}}'. Is it good?",
					ExpectedResponse: "false",
				},
			},
			availableSteps:  []NBAgentPlannerToolActionStep{},
			expectedExecute: false,
			expectError:     false,
		},
		{
			name: "LLM Condition with Dependency Not Found (Expected True)",
			action: NBAgentPlannerToolAction{
				ToolID:     "action8",
				Tool:       "tool8",
				Dependency: []string{"missing_dep_2"},
				Condition: NBAgentPlannerToolActionCondition{
					Prompt:           "Analyze: '{{input_data}}'. Is it good?",
					ExpectedResponse: "false",
				},
			},
			availableSteps:  []NBAgentPlannerToolActionStep{},
			expectedExecute: true,
			expectError:     false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			shouldExecute, err := executor.evaluateConditions(tc.action, tc.availableSteps)

			if tc.expectError {
				assert.Error(t, err)
				if err != nil && tc.errorSubstring != "" {
					assert.Contains(t, err.Error(), tc.errorSubstring)
				}
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.expectedExecute, shouldExecute)
			}
		})
	}
}

func TestDoActionToolNotFound_LegacySkipped(t *testing.T) {
	t.Skip("Skipping test due to missing DB environment causing panic")
	const toolNotFoundMessage = "Tool not found"
	// Setup test environment
	ctx := security.NewRequestContextForTenantAccountAdmin(os.Getenv("TEST_TENANT"), os.Getenv("TEST_USER"), []string{os.Getenv("TEST_ACCOUNT")})
	llmAgent := LLMAgent{}
	agentRequest := NBAgentRequest{
		AccountId:      os.Getenv("TEST_ACCOUNT"),
		UserId:         os.Getenv("TEST_USER"),
		ConversationId: "68845d1d-aaed-469d-a261-ef0fa7676d7c",
		MessageId:      "f29b37dc-dca7-45ef-9b28-b6d004d1c871",
		AgentId:        "tickets",
		QueryContext:   "test context",
		QueryConfig:    toolcore.NBQueryConfig{},
	}

	// Create executor instance
	executor := &plannerExecutor{
		ctx:           ctx,
		agent:         llmAgent,
		agentRequest:  agentRequest,
		toolCallCache: turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}

	testCases := []struct {
		name                string
		nameToTool          map[string]toolcore.NBTool
		action              NBAgentPlannerToolAction
		queryContext        string
		expectedToolID      string
		expectedTool        string
		expectedObservation string
	}{
		{
			name:       "Tool not found",
			nameToTool: map[string]toolcore.NBTool{},
			action: NBAgentPlannerToolAction{
				ToolID:    "test-tool-id-1",
				Tool:      "NONEXISTENT_TOOL",
				ToolInput: "test input",
				Log:       "test log",
			},
			queryContext:        "",
			expectedToolID:      "test-tool-id-1",
			expectedTool:        "NONEXISTENT_TOOL",
			expectedObservation: toolNotFoundMessage,
		},
		{
			name:       "ticket_master",
			nameToTool: map[string]toolcore.NBTool{},
			action: NBAgentPlannerToolAction{
				ToolID:    "ticket_master-1749643888403447000",
				Tool:      "ticket_master",
				ToolInput: "{\"command\":\"{\\\"operation_type\\\": \\\"search\\\", \\\"query\\\": \\\"status = 'To Do' ORDER BY created ASC\\\"}\",\"args\":null,\"context\":\"\"}",
				Log:       "Thought: The user wants to retrieve a list of 20 tickets with 'To Do' status from Jira. I should use the ticket_master tool with the 'search' operation type and construct a JQL query to find these tickets.\nAction: ticket_master\nAction Input: {\"operation_type\": \"search\", \"query\": \"status = 'To Do' ORDER BY created ASC\"}",
			},
			queryContext:        "",
			expectedToolID:      "ticket_master-1749643888403447000",
			expectedTool:        "ticket_master",
			expectedObservation: toolNotFoundMessage,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			step, finish, err := executor.doAction(tc.nameToTool, tc.action, tc.queryContext)

			// Should not return an error for tool not found
			assert.NoError(t, err)

			// Should not have a finish action
			assert.Nil(t, finish)

			// Should return a step with the correct action details
			assert.Equal(t, tc.expectedToolID, step.Action.ToolID)
			assert.Equal(t, tc.expectedTool, step.Action.Tool)
			assert.Equal(t, tc.action.ToolInput, step.Action.ToolInput)
			assert.Equal(t, tc.action.Log, step.Action.Log)

			// Should have "Tool not found" observation
			assert.Contains(t, step.Observation, tc.expectedObservation)
		})
	}
}

func TestIsInvalidToolName(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected bool
	}{
		{"empty string", "", true},
		{"whitespace only", "   ", true},
		{"three dots", "...", true},
		{"two dots", "..", true},
		{"single dot", ".", true},
		{"unicode ellipsis", "\u2026", true},
		{"dots with spaces", " ... ", true},
		{"valid tool name", "events_execute", false},
		{"valid with dots", "my.tool.name", false},
		{"valid LLM", "LLM", false},
		{"valid kubectl", "kubectl_execute", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, isInvalidToolName(tc.input))
		})
	}
}

// mockToolWithAliases is a test tool that implements GetNameAliases.
type mockToolWithAliases struct {
	name    string
	aliases []string
}

func (m mockToolWithAliases) Name() string        { return m.name }
func (m mockToolWithAliases) Description() string { return "test tool" }
func (m mockToolWithAliases) Call(_ toolcore.NbToolContext, _ toolcore.NBToolCallRequest) (toolcore.NBToolResponse, error) {
	return toolcore.NBToolResponse{}, nil
}
func (m mockToolWithAliases) GetType() toolcore.NBToolType { return toolcore.NBToolTypeTool }
func (m mockToolWithAliases) InputSchema() toolcore.ToolSchema {
	return toolcore.ToolSchema{}
}
func (m mockToolWithAliases) GetNameAliases() []string { return m.aliases }

func TestGetNameToToolIncludesAliases(t *testing.T) {
	tools := []toolcore.NBTool{
		mockToolWithAliases{name: "kubectl_execute", aliases: []string{"kubectl"}},
		mockToolWithAliases{name: "events_execute", aliases: []string{"events", "Events Execute"}},
	}

	nameToTool := getNameToTool(tools)

	// Canonical names (uppercased)
	require.NotNil(t, nameToTool["KUBECTL_EXECUTE"])
	require.NotNil(t, nameToTool["EVENTS_EXECUTE"])

	// Aliases (uppercased) — require so a missing entry fails the test
	// cleanly instead of NPE-panicking on the .Name() calls below.
	require.NotNil(t, nameToTool["KUBECTL"])
	require.NotNil(t, nameToTool["EVENTS"])
	require.NotNil(t, nameToTool["EVENTS EXECUTE"])

	// Alias resolves to the correct tool
	assert.Equal(t, "kubectl_execute", nameToTool["KUBECTL"].Name())
	assert.Equal(t, "events_execute", nameToTool["EVENTS"].Name())
}

func TestDoActionClientTool(t *testing.T) {
	// Setup test environment
	ctx := security.NewRequestContextForTenantAccountAdmin(os.Getenv("TEST_TENANT"), os.Getenv("TEST_USER"), []string{os.Getenv("TEST_ACCOUNT")})
	llmAgent := LLMAgent{}
	agentRequest := NBAgentRequest{
		AccountId:      "test-account",
		UserId:         "test-user",
		ConversationId: "68845d1d-aaed-469d-a261-ef0fa7676d7c",
		MessageId:      "f29b37dc-dca7-45ef-9b28-b6d004d1c871",
		AgentId:        "test-agent",
		ClientTools: []toolcore.NBToolCommand{
			{
				Name: "local_shell",
			},
		},
	}

	// Create executor instance
	executor := &plannerExecutor{
		ctx:           ctx,
		agent:         llmAgent,
		agentRequest:  agentRequest,
		toolCallCache: turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}

	action := NBAgentPlannerToolAction{
		ToolID:    "test-tool-id-1",
		Tool:      "local_shell",
		ToolInput: "ls",
	}

	_, finish, err := executor.doAction(map[string]toolcore.NBTool{}, action, "")

	assert.NoError(t, err)
	assert.NotNil(t, finish)
	assert.Equal(t, ConversationStatusWaitingForClientTool, finish.Status)
	assert.Equal(t, "local_shell", finish.AdditionalDetails["tool_name"])
	assert.Equal(t, "ls", finish.AdditionalDetails["tool_input"])
	assert.Equal(t, "test-tool-id-1", finish.AdditionalDetails["tool_id"])
}

// --- resolveMaxIterations tests ---

// MockIterAgent implements NBAgent + NBAgentIterationProvider
type MockIterAgent struct {
	MockAgent
	maxIterations int
}

func (m *MockIterAgent) GetMaxIterations() int { return m.maxIterations }

func TestResolveMaxIterations(t *testing.T) {
	// Save original config and restore after test
	origReAct := config.Config.LLMServerAgentReActMaxIterations
	origSubAgent := config.Config.LLMServerAgentReActSubAgentMaxIterations
	defer func() {
		config.Config.LLMServerAgentReActMaxIterations = origReAct
		config.Config.LLMServerAgentReActSubAgentMaxIterations = origSubAgent
	}()

	tests := []struct {
		name           string
		globalMax      int
		subAgentMax    int
		agentMaxIter   int // 0 means agent doesn't implement NBAgentIterationProvider
		parentAgentId  string
		agentId        string
		expectedResult int
	}{
		{
			name:           "top-level agent uses global config",
			globalMax:      50,
			subAgentMax:    10,
			parentAgentId:  "agent-1",
			agentId:        "agent-1", // same = top-level
			expectedResult: 50,
		},
		{
			name:           "sub-agent capped by sub-agent config",
			globalMax:      50,
			subAgentMax:    10,
			parentAgentId:  "parent-1",
			agentId:        "child-1", // different = sub-agent
			expectedResult: 10,
		},
		{
			name:           "sub-agent with own lower cap wins over sub-agent config",
			globalMax:      50,
			subAgentMax:    10,
			agentMaxIter:   4, // agent's own cap (e.g. promql)
			parentAgentId:  "parent-1",
			agentId:        "child-1",
			expectedResult: 4,
		},
		{
			name:           "sub-agent with own higher cap still capped by sub-agent config",
			globalMax:      50,
			subAgentMax:    10,
			agentMaxIter:   15, // agent's own cap is higher than sub-agent config
			parentAgentId:  "parent-1",
			agentId:        "child-1",
			expectedResult: 10,
		},
		{
			name:           "top-level agent with own cap uses agent cap",
			globalMax:      50,
			subAgentMax:    10,
			agentMaxIter:   8,
			parentAgentId:  "agent-1",
			agentId:        "agent-1",
			expectedResult: 8,
		},
		{
			name:           "sub-agent with empty parent ID treated as top-level",
			globalMax:      50,
			subAgentMax:    10,
			parentAgentId:  "",
			agentId:        "agent-1",
			expectedResult: 50,
		},
		{
			name:           "sub-agent with empty agent ID still capped (DB save failure case)",
			globalMax:      50,
			subAgentMax:    10,
			parentAgentId:  "parent-1",
			agentId:        "",
			expectedResult: 10,
		},
		{
			name:           "sub-agent config of 0 means no cap applied",
			globalMax:      50,
			subAgentMax:    0,
			parentAgentId:  "parent-1",
			agentId:        "child-1",
			expectedResult: 50,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			config.Config.LLMServerAgentReActMaxIterations = tt.globalMax
			config.Config.LLMServerAgentReActSubAgentMaxIterations = tt.subAgentMax

			var agent NBAgent
			if tt.agentMaxIter > 0 {
				agent = &MockIterAgent{maxIterations: tt.agentMaxIter}
			} else {
				agent = &MockAgent{}
			}

			request := NBAgentRequest{
				ParentAgentId: tt.parentAgentId,
				AgentId:       tt.agentId,
			}

			result := resolveMaxIterations(agent, request)
			assert.Equal(t, tt.expectedResult, result)
		})
	}
}

func TestTruncateToolResponse(t *testing.T) {
	origOut := config.Config.LlmServerMaxToolOutputLen
	origErr := config.Config.LlmServerMaxToolErrorOutputLen
	defer func() {
		config.Config.LlmServerMaxToolOutputLen = origOut
		config.Config.LlmServerMaxToolErrorOutputLen = origErr
	}()

	config.Config.LlmServerMaxToolOutputLen = 30000
	config.Config.LlmServerMaxToolErrorOutputLen = 10000

	t.Run("success under limit returns unchanged + reports original length", func(t *testing.T) {
		data := "small observation"
		got, origLen := truncateToolResponse(nil, data, ToolStatusSuccess, "tool")
		assert.Equal(t, data, got)
		assert.Equal(t, len(data), origLen)
	})

	t.Run("success over limit gets truncated + origLen is pre-truncation size", func(t *testing.T) {
		data := strings.Repeat("x", 50000)
		got, origLen := truncateToolResponse(nil, data, ToolStatusSuccess, "tool")
		assert.Less(t, len(got), len(data))
		assert.LessOrEqual(t, len(got), 30500) // cap + truncation marker overhead
		assert.Contains(t, got, "TRUNCATED")
		assert.Equal(t, 50000, origLen)
	})

	t.Run("failure over limit uses smaller error cap", func(t *testing.T) {
		data := strings.Repeat("stack trace line\n", 2000)
		got, origLen := truncateToolResponse(nil, data, ToolStatusFailure, "tool")
		assert.LessOrEqual(t, len(got), 10500)
		assert.Contains(t, got, "TRUNCATED")
		assert.Equal(t, len(data), origLen)
	})

	t.Run("empty sentinel values are never truncated", func(t *testing.T) {
		got, origLen := truncateToolResponse(nil, "", ToolStatusSuccess, "tool")
		assert.Equal(t, "", got)
		assert.Equal(t, 0, origLen)
		got, _ = truncateToolResponse(nil, plannerToolNoData, ToolStatusSuccess, "tool")
		assert.Equal(t, plannerToolNoData, got)
		got, _ = truncateToolResponse(nil, "[]", ToolStatusSuccess, "tool")
		assert.Equal(t, "[]", got)
	})

	t.Run("limit of zero disables truncation", func(t *testing.T) {
		config.Config.LlmServerMaxToolOutputLen = 0
		data := strings.Repeat("x", 100000)
		got, _ := truncateToolResponse(nil, data, ToolStatusSuccess, "tool")
		assert.Equal(t, data, got)
		config.Config.LlmServerMaxToolOutputLen = 30000
	})

	t.Run("preserves head and tail of the data", func(t *testing.T) {
		data := "HEADER_START" + strings.Repeat("x", 50000) + "FOOTER_END"
		got, _ := truncateToolResponse(nil, data, ToolStatusSuccess, "tool")
		assert.True(t, strings.HasPrefix(got, "HEADER_START"))
		assert.True(t, strings.HasSuffix(got, "FOOTER_END"))
	})
}

func TestIsToolConfirmationApproved(t *testing.T) {
	cases := []struct {
		name          string
		confirmations map[string]string
		tool          string
		want          bool
	}{
		{"yes", map[string]string{"github_execute": "yes"}, "github_execute", true},
		{"ok with surrounding space and caps", map[string]string{"t": " OK "}, "t", true},
		{"true", map[string]string{"t": "true"}, "t", true},
		{"no", map[string]string{"github_execute": "no"}, "github_execute", false},
		{"absent key", map[string]string{}, "github_execute", false},
		{"nil map", nil, "github_execute", false},
		{"alias in map, canonical requested", map[string]string{"aws": "yes"}, "aws_execute", true},
		{"canonical in map, alias requested", map[string]string{"aws_execute": "yes"}, "AWS", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isToolConfirmationApproved(tc.confirmations, tc.tool))
		})
	}
}

func TestToolStatusToExitCode(t *testing.T) {
	cases := []struct {
		name   string
		status ToolStatus
		want   int
	}{
		{"success", ToolStatusSuccess, 0},
		{"failure", ToolStatusFailure, 1},
		{"empty result is success, not error", ToolStatusEmptyResult, 0},
		{"unknown defaults to success", ToolStatus("weird"), 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, toolStatusToExitCode(tc.status))
		})
	}
}

// TestIsNoMatchEnvelope pins the classifier's recognition of the
// `"no_matches":true` JSON envelope that shell_execute / kubectl_execute
// / helm_execute emit via successResponseNoMatches. Without this, those
// tools' non-empty Data falls through to ToolStatusSuccess instead of
// ToolStatusEmptyResult, losing the empty-result classification.
func TestIsNoMatchEnvelope(t *testing.T) {
	cases := []struct {
		name string
		data string
		want bool
	}{
		// Positive — the canonical shape successResponseNoMatches emits.
		{"canonical shell shape (alphabetical key order)", `{"no_matches":true,"stdout":""}`, true},
		{"canonical with stdout content", `{"no_matches":true,"stdout":"hello\nworld\n"}`, true},
		{"tolerant whitespace between colon and true", `{"no_matches": true,"stdout":""}`, true},
		{"key order reversed", `{"stdout":"","no_matches":true}`, true},
		{"nested inside an outer wrapper (future-proofing)", `{"result":{"no_matches":true,"stdout":""}}`, true},

		// Negative — must NOT trigger.
		{"empty string", "", false},
		{"plain success with content", `{"stdout":"alpha\nbeta\n"}`, false},
		{"no_matches false", `{"no_matches":false,"stdout":"alpha"}`, false},
		{"merely contains the word no_matches", `{"stdout":"the no_matches script ran"}`, false},
		{"different key entirely", `{"matches":0,"stdout":""}`, false},
		// JSON-escaped quotes (`\"`) do NOT trigger — the literal
		// `"no_matches":true` substring isn't there, only the escaped
		// form `\"no_matches\":true`. Confirms the recognition is
		// quote-shape-sensitive, not just keyword-presence-based.
		{"no_matches:true mentioned in escaped form in user text — no false positive",
			`{"stdout":"the response is \"no_matches\":true literally"}`, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isNoMatchEnvelope(c.data))
		})
	}
}

// TestClassifierEmptyResult_FiresForNoMatchEnvelope pins that a no-match envelope
// classifies as ToolStatusEmptyResult, not Success (PR #32253 follow-up).
func TestClassifierEmptyResult_FiresForNoMatchEnvelope(t *testing.T) {
	cases := []struct {
		name           string
		status         toolcore.NBToolResponseStatus
		data           string
		wantToolStatus ToolStatus
	}{
		{"Error trumps everything",
			toolcore.NBToolResponseStatusError, `{"no_matches":true,"stdout":""}`, ToolStatusFailure},
		{"empty Data → EmptyResult (legacy path)",
			toolcore.NBToolResponseStatusSuccess, "", ToolStatusEmptyResult},
		{"plannerToolNoData sentinel → EmptyResult (legacy path)",
			toolcore.NBToolResponseStatusSuccess, plannerToolNoData, ToolStatusEmptyResult},
		{"`[]` Data → EmptyResult (legacy path)",
			toolcore.NBToolResponseStatusSuccess, "[]", ToolStatusEmptyResult},
		{"no_matches:true envelope → EmptyResult (this PR)",
			toolcore.NBToolResponseStatusSuccess, `{"no_matches":true,"stdout":""}`, ToolStatusEmptyResult},
		{"no_matches:true envelope with content stdout → EmptyResult (this PR)",
			toolcore.NBToolResponseStatusSuccess, `{"no_matches":true,"stdout":"some text"}`, ToolStatusEmptyResult},
		{"regular success with content → Success",
			toolcore.NBToolResponseStatusSuccess, `{"stdout":"hello"}`, ToolStatusSuccess},
		{"explicit no_matches:false → Success (not EmptyResult)",
			toolcore.NBToolResponseStatusSuccess, `{"no_matches":false,"stdout":"hit"}`, ToolStatusSuccess},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// Mirror the classifier branch order from doAction. Keeping
			// this in lockstep with the production code is the point.
			var got ToolStatus
			switch {
			case c.status == toolcore.NBToolResponseStatusError:
				got = ToolStatusFailure
			case c.data == "" || c.data == plannerToolNoData || c.data == "[]" || isNoMatchEnvelope(c.data):
				got = ToolStatusEmptyResult
			default:
				got = ToolStatusSuccess
			}
			assert.Equal(t, c.wantToolStatus, got)
			assert.Equal(t, exitCodeFor(c.wantToolStatus), toolStatusToExitCode(got))
		})
	}
}

func exitCodeFor(s ToolStatus) int {
	switch s {
	case ToolStatusFailure:
		return 1
	default:
		return 0
	}
}

func TestFormatToolMetadataFooter(t *testing.T) {
	cases := []struct {
		name string
		md   *toolcore.NBToolResponseMetadata
		want string
	}{
		{"nil metadata renders nothing", nil, ""},
		{"success", &toolcore.NBToolResponseMetadata{ExitStatus: 0, ExecutionDurationMs: 123}, "\n[exitStatus: 0 | executionDuration: 123ms]"},
		{"failure", &toolcore.NBToolResponseMetadata{ExitStatus: 1, ExecutionDurationMs: 45}, "\n[exitStatus: 1 | executionDuration: 45ms]"},
		{"formatter renders arbitrary exit code faithfully", &toolcore.NBToolResponseMetadata{ExitStatus: 2, ExecutionDurationMs: 8}, "\n[exitStatus: 2 | executionDuration: 8ms]"},
		{"negative duration clamps to 0", &toolcore.NBToolResponseMetadata{ExitStatus: 0, ExecutionDurationMs: -1}, "\n[exitStatus: 0 | executionDuration: 0ms]"},
		{"multi-second renders as ms", &toolcore.NBToolResponseMetadata{ExitStatus: 0, ExecutionDurationMs: 3200}, "\n[exitStatus: 0 | executionDuration: 3200ms]"},
		{
			"truncated response notes the original length",
			&toolcore.NBToolResponseMetadata{ExitStatus: 0, ExecutionDurationMs: 50, Truncated: true, OriginalLen: 65445},
			"\n[exitStatus: 0 | executionDuration: 50ms | truncated: output cut from 65445 bytes, narrow the query for full detail]",
		},
		{
			"untruncated response omits the truncation note even with OriginalLen set",
			&toolcore.NBToolResponseMetadata{ExitStatus: 0, ExecutionDurationMs: 50, Truncated: false, OriginalLen: 65445},
			"\n[exitStatus: 0 | executionDuration: 50ms]",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, formatToolMetadataFooter(tc.md))
		})
	}
}

func TestRenderObservationWithMetadata(t *testing.T) {
	t.Run("nil metadata returns observation unchanged", func(t *testing.T) {
		assert.Equal(t, "raw output", renderObservationWithMetadata("raw output", nil))
	})
	t.Run("metadata appended at the end", func(t *testing.T) {
		md := &toolcore.NBToolResponseMetadata{ExitStatus: 1, ExecutionDurationMs: 42}
		got := renderObservationWithMetadata("raw output", md)
		assert.Equal(t, "raw output\n[exitStatus: 1 | executionDuration: 42ms]", got)
	})
	t.Run("truncated metadata tells the planner it is missing data", func(t *testing.T) {
		md := &toolcore.NBToolResponseMetadata{ExitStatus: 0, ExecutionDurationMs: 42, Truncated: true, OriginalLen: 200000}
		got := renderObservationWithMetadata("partial output", md)
		assert.Equal(t, "partial output\n[exitStatus: 0 | executionDuration: 42ms | truncated: output cut from 200000 bytes, narrow the query for full detail]", got)
	})
}

// mockNBAgentPlanner is a minimal NBAgentPlanner with no-op Marshal/Unmarshal,
// used to exercise plannerExecutor.Marshal/Unmarshal in isolation.
type mockNBAgentPlanner struct{}

func (m *mockNBAgentPlanner) Plan(_ context.Context, _ []NBAgentPlannerToolActionStep, _ string) ([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) {
	return nil, nil, nil
}
func (m *mockNBAgentPlanner) GetTools() []toolcore.NBTool { return nil }
func (m *mockNBAgentPlanner) Marshal() ([]byte, error)    { return nil, nil }
func (m *mockNBAgentPlanner) Unmarshal([]byte) error      { return nil }

// TestUnmarshal_DropsWaitingStepsOnResume verifies the fix for the
// confirmation-resume hallucination bug: when the saved state includes a
// WAITING step (the stub created at a confirmation pause whose Observation is
// the prompt text, not a tool result), Unmarshal must strip it so the
// resumed planner doesn't feed the prompt into the summarizer LLM as a fake
// tool response — which manifested as "the tool's configuration could not be
// resolved" answers even after the tool ran successfully.
func TestUnmarshal_DropsWaitingStepsOnResume(t *testing.T) {
	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	mockAgent := &MockAgent{}
	planner := &mockNBAgentPlanner{}

	original := &plannerExecutor{
		ctx:          ctx,
		agent:        mockAgent,
		agentPlanner: planner,
		stepKeys:     map[string]bool{},
		steps: []NBAgentPlannerToolActionStep{
			{
				Action:      NBAgentPlannerToolAction{ToolID: "done-1", Tool: "lookup", ToolInput: "q1"},
				Observation: "real result",
				Status:      ToolStatusSuccess,
			},
			{
				Action:      NBAgentPlannerToolAction{ToolID: "pending-1", Tool: "github_execute", ToolInput: "gh issue create ..."},
				Observation: "Tool(github_execute) is trying to create cluster resources. Do you want to continue?",
				Status:      ToolStatusWaiting,
			},
			{
				Action:      NBAgentPlannerToolAction{ToolID: "client-pending-1", Tool: "custom_shell_execute", ToolInput: "uname -a"},
				Observation: "Waiting for client execution",
				Status:      ToolStatusWaitingForClient,
			},
		},
		currentAction: []NBAgentPlannerToolAction{
			{
				ToolID:           "pending-1",
				Tool:             "github_execute",
				ToolInput:        "gh issue create ...",
				NativeToolInput:  `{"title":"bug","_thought":"Creating the approved issue."}`,
				MemoryRefs:       []NBAgentPlannerToolActionMemoryRef{{Position: 1, Note: "preferred tracker"}},
				DisplayID:        "E2",
				SourceToolID:     "ran-earlier-2",
				TurnID:           "turn-2",
				ThoughtSignature: []byte{0x01, 0x02, 0xfe, 0xff},
			},
		},
		toolCallCache: turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}
	// Seed stepKeys with both IDs so we can verify the dropped one is removed.
	original.stepKeys["done-1"] = true
	original.stepKeys["pending-1"] = true
	original.stepKeys["client-pending-1"] = true

	state, err := original.Marshal()
	assert.NoError(t, err)

	restored := &plannerExecutor{
		ctx:           ctx,
		agent:         mockAgent,
		agentPlanner:  planner,
		stepKeys:      map[string]bool{},
		toolCallCache: turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}
	assert.NoError(t, restored.Unmarshal(state))

	// Only the SUCCESS step survives; the WAITING stub is gone.
	assert.Len(t, restored.steps, 1, "WAITING step should be dropped on resume")
	assert.Equal(t, "done-1", restored.steps[0].Action.ToolID)
	assert.Equal(t, ToolStatusSuccess, restored.steps[0].Status)

	// stepKeys for the dropped WAITING ID must be cleared so the resume
	// restoration's doAction can append its real result into e.steps
	// (Call()'s dedup only appends when the key isn't already present).
	assert.True(t, restored.stepKeys["done-1"], "completed step's key must survive")
	assert.False(t, restored.stepKeys["pending-1"], "waiting step's key must be cleared so the real result can land")
	assert.False(t, restored.stepKeys["client-pending-1"], "client-waiting step's key must be cleared so its submitted result can land")

	// currentAction is the source of truth for what to re-run on resume;
	// it must be preserved.
	assert.Len(t, restored.currentAction, 1)
	restoredAction := restored.currentAction[0]
	assert.Equal(t, "pending-1", restoredAction.ToolID)
	assert.Equal(t, "E2", restoredAction.DisplayID)
	assert.Equal(t, "ran-earlier-2", restoredAction.SourceToolID)
	assert.Equal(t, "turn-2", restoredAction.TurnID)
	assert.Equal(t, `{"title":"bug","_thought":"Creating the approved issue."}`, restoredAction.NativeToolInput)
	assert.Equal(t, []NBAgentPlannerToolActionMemoryRef{{Position: 1, Note: "preferred tracker"}}, restoredAction.MemoryRefs)
	assert.Equal(t, []byte{0x01, 0x02, 0xfe, 0xff}, restoredAction.ThoughtSignature)
}

func TestCompleteResumedPlanAdvancesPlannerIteration(t *testing.T) {
	executor := &plannerExecutor{
		currentIteration: 4,
		currentAction: []NBAgentPlannerToolAction{
			{ToolID: "client-call", Tool: "custom_shell_execute"},
		},
	}

	executor.completeResumedPlan()

	assert.Equal(t, 5, executor.currentIteration)
	assert.Empty(t, executor.currentAction)
}

// TestGetToolInvocations_SkipsWaitingSteps is the defense-in-depth check:
// even if a WAITING step somehow survives into a live executor, it must not
// be surfaced to the summarizer LLM as if its Observation were a tool result.
func TestGetToolInvocations_SkipsWaitingSteps(t *testing.T) {
	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	executor := &plannerExecutor{
		ctx:           ctx,
		agent:         &MockAgent{},
		toolCallCache: turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
		steps: []NBAgentPlannerToolActionStep{
			{
				Action:      NBAgentPlannerToolAction{ToolID: "ok", Tool: "gh", ToolInput: "i1"},
				Observation: "https://github.com/foo/bar/issues/1",
				Status:      ToolStatusSuccess,
			},
			{
				Action:      NBAgentPlannerToolAction{ToolID: "pending", Tool: "gh", ToolInput: "i2"},
				Observation: "Do you want to continue?",
				Status:      ToolStatusWaiting,
			},
			{
				Action:      NBAgentPlannerToolAction{ToolID: "fail", Tool: "gh", ToolInput: "i3"},
				Observation: "permission denied",
				Status:      ToolStatusFailure,
			},
		},
	}

	invs := executor.GetToolInvocations()
	assert.Len(t, invs, 2, "WAITING step must be excluded; SUCCESS and FAILURE preserved")

	// Confirm the confirmation-prompt text never reaches the invocation list.
	for _, inv := range invs {
		assert.NotContains(t, inv.Response.Content, "Do you want to continue?")
	}
	// Failure must survive into the invocation so a wrapper forwarding
	// Response.Content can't relabel the error as success (#36633).
	assert.False(t, invs[0].Failed)
	assert.True(t, invs[1].Failed)
}

// --- validateToolInput evidence tests ---

// stubTool builds a minimal NBTool with the given name and required fields for
// testing validateToolInput in isolation — no real tool registration needed.
type stubTool struct {
	name     string
	required []string
	props    map[string]toolcore.ToolSchemaProperty
}

func (s *stubTool) Name() string                 { return s.name }
func (s *stubTool) Description() string          { return "" }
func (s *stubTool) GetType() toolcore.NBToolType { return toolcore.NBToolTypeTool }
func (s *stubTool) Call(_ toolcore.NbToolContext, _ toolcore.NBToolCallRequest) (toolcore.NBToolResponse, error) {
	return toolcore.NBToolResponse{}, nil
}
func (s *stubTool) InputSchema() toolcore.ToolSchema {
	return toolcore.ToolSchema{Required: s.required, Properties: s.props}
}

// TestValidateToolInput_EmptyCommand shows the exact error message the LLM
// receives when kubectl_execute is called with an empty command. This is the
// core evidence that the fix returns an actionable message instead of the
// generic "Empty tool input".
func TestValidateToolInput_EmptyCommand(t *testing.T) {
	tool := &stubTool{
		name:     "kubectl_execute",
		required: []string{"command"},
		props: map[string]toolcore.ToolSchemaProperty{
			"command": {Type: "string", Description: "Kubectl command to execute"},
		},
	}

	// Empty command — simulates what the LLM sends when it hallucinates a blank input.
	resp := validateToolInput(tool, toolcore.NBToolCallRequest{Command: ""})

	require.NotNil(t, resp, "expected validation error, got nil")
	t.Logf("Error returned to LLM: %q", resp.Data)
	assert.Equal(t, toolcore.NBToolResponseStatusError, resp.Status)
	assert.Contains(t, resp.Data, "kubectl_execute")
	assert.Contains(t, resp.Data, "command")
	assert.Contains(t, resp.Data, "string")
	assert.Contains(t, resp.Data, "Kubectl command to execute")
	// Universal recovery guidance — applies to any tool, not just shell —
	// so the model can pick either path: populate the field or drop the
	// action from the batch. Locks in the executor_planner.go enhancement
	// that replaced the per-tool shell responder.
	assert.Contains(t, resp.Data, "drop this action from your batch",
		"generic hint must nudge the model at the universal recovery — drop the action if no work")
}

// TestValidateToolInput_ValidInput confirms no false positives — a well-formed
// request passes through without error.
func TestValidateToolInput_ValidInput(t *testing.T) {
	tool := &stubTool{
		name:     "kubectl_execute",
		required: []string{"command"},
		props: map[string]toolcore.ToolSchemaProperty{
			"command": {Type: "string", Description: "Kubectl command to execute"},
		},
	}

	resp := validateToolInput(tool, toolcore.NBToolCallRequest{Command: "kubectl get pods -n nudgebee"})
	assert.Nil(t, resp, "valid input must pass through without error")
}

// TestValidateToolInput_MissingArgField shows the error for a tool whose
// required field lives in Arguments (not Command), e.g. metrics_series_match.
func TestValidateToolInput_MissingArgField(t *testing.T) {
	tool := &stubTool{
		name:     "metrics_series_match",
		required: []string{"workload"},
		props: map[string]toolcore.ToolSchemaProperty{
			"workload": {Type: "string", Description: "Workload name to match metrics for"},
		},
	}

	resp := validateToolInput(tool, toolcore.NBToolCallRequest{})
	require.NotNil(t, resp, "expected validation error, got nil")
	t.Logf("Error returned to LLM: %q", resp.Data)
	assert.Equal(t, toolcore.NBToolResponseStatusError, resp.Status)
	assert.Contains(t, resp.Data, "metrics_series_match")
	assert.Contains(t, resp.Data, "workload")
}

// TestValidateToolInput_NoRequiredFields confirms tools with no required fields
// are not affected (early return, no false errors).
func TestValidateToolInput_NoRequiredFields(t *testing.T) {
	tool := &stubTool{name: "shell_execute", required: nil}
	resp := validateToolInput(tool, toolcore.NBToolCallRequest{})
	assert.Nil(t, resp, "tool with no required fields must always pass")
}

// stubResponderTool is a stubTool that implements MissingFieldsResponder,
// used to pin the escape-hatch that lets a tool override the generic
// missing-fields line without weakening the schema-Required spec the LLM
// sees at call time.
type stubResponderTool struct {
	stubTool
	response *toolcore.NBToolResponse
}

func (s *stubResponderTool) OnMissingRequiredFields(_ toolcore.NBToolCallRequest, _ []string) *toolcore.NBToolResponse {
	return s.response
}

// TestValidateToolInput_ResponderOverridesGenericMessage pins the escape
// hatch: when a tool implements MissingFieldsResponder and returns a
// non-nil response, that response reaches the LLM instead of the generic
// "<tool>: missing required fields — <field> (<type>): <desc>" line.
func TestValidateToolInput_ResponderOverridesGenericMessage(t *testing.T) {
	custom := &toolcore.NBToolResponse{
		Status: toolcore.NBToolResponseStatusError,
		Data:   "think rejected: reasoning belongs in the 'reasoning' field, not the top-level command.",
	}
	tool := &stubResponderTool{
		stubTool: stubTool{
			name:     "think",
			required: []string{"reasoning"},
			props: map[string]toolcore.ToolSchemaProperty{
				"reasoning": {Type: "string", Description: "The conflict, stuck point, etc."},
			},
		},
		response: custom,
	}
	resp := validateToolInput(tool, toolcore.NBToolCallRequest{Command: "I have all the evidence needed."})
	if assert.NotNil(t, resp, "responder must produce a response, not nil") {
		assert.Equal(t, custom, resp, "responder response must be returned verbatim")
		assert.NotContains(t, resp.Data, "missing required fields",
			"responder overrides the generic missing-fields line")
	}
}

// TestValidateToolInput_ResponderFallsBackWhenNil confirms that a responder
// returning nil falls back to the generic message — so a tool can opt out
// case-by-case without breaking the default validator behavior.
func TestValidateToolInput_ResponderFallsBackWhenNil(t *testing.T) {
	tool := &stubResponderTool{
		stubTool: stubTool{
			name:     "think",
			required: []string{"reasoning"},
			props: map[string]toolcore.ToolSchemaProperty{
				"reasoning": {Type: "string", Description: "The conflict, stuck point, etc."},
			},
		},
		response: nil,
	}
	resp := validateToolInput(tool, toolcore.NBToolCallRequest{})
	if assert.NotNil(t, resp) {
		assert.Contains(t, resp.Data, "missing required fields",
			"nil responder must fall back to the generic message")
		assert.Contains(t, resp.Data, "reasoning")
	}
}

// newAccumulateStepsExecutor builds a minimal plannerExecutor suitable for
// exercising accumulateSteps in isolation (no DB / tool execution needed).
func newAccumulateStepsExecutor() *plannerExecutor {
	ctx := security.NewRequestContextForTenantAccountAdmin(
		"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		"bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
		[]string{"cccccccc-cccc-cccc-cccc-cccccccccccc"},
	)
	return &plannerExecutor{
		ctx:      ctx,
		agent:    &MockAgent{},
		stepKeys: map[string]bool{},
	}
}

func stepWith(toolID, tool string, status ToolStatus, observation string) NBAgentPlannerToolActionStep {
	return NBAgentPlannerToolActionStep{
		Action:      NBAgentPlannerToolAction{ToolID: toolID, Tool: tool, ToolInput: "gh issue create ..."},
		Observation: observation,
		Status:      status,
	}
}

// TestAccumulateSteps_RetrySuccessReplacesPriorFailure is the regression test
// for the "ticket created but reported as config failure" bug: an identical
// retried command hashes to the same ToolID, so the successful retry must
// replace the stranded failure rather than being dropped by the dedup.
func TestAccumulateSteps_RetrySuccessReplacesPriorFailure(t *testing.T) {
	const toolID = "github_execute-abc123"

	t.Run("failed then identical success upgrades in place", func(t *testing.T) {
		e := newAccumulateStepsExecutor()

		// Iteration 1: the create attempt fails with the config error.
		upgraded := e.accumulateSteps([]NBAgentPlannerToolActionStep{
			stepWith(toolID, "github_execute", ToolStatusFailure, "Tool github_execute requires configuration but none was found"),
		})
		assert.False(t, upgraded)
		require.Len(t, e.steps, 1)
		assert.Equal(t, ToolStatusFailure, e.steps[0].Status)

		// Iteration 2: the LLM retries the byte-identical command and it succeeds.
		upgraded = e.accumulateSteps([]NBAgentPlannerToolActionStep{
			stepWith(toolID, "github_execute", ToolStatusSuccess, "https://github.com/nudgebee/nudgebee-enterprise/issues/31141"),
		})
		assert.True(t, upgraded, "successful retry of a previously failed identical command must be recorded as progress")
		require.Len(t, e.steps, 1, "the retry must replace the failed step, not append a duplicate")
		assert.Equal(t, ToolStatusSuccess, e.steps[0].Status)
		assert.Contains(t, e.steps[0].Observation, "issues/31141")
	})

	t.Run("stale failure never downgrades a recorded success", func(t *testing.T) {
		e := newAccumulateStepsExecutor()
		e.accumulateSteps([]NBAgentPlannerToolActionStep{
			stepWith(toolID, "github_execute", ToolStatusSuccess, "https://github.com/nudgebee/nudgebee-enterprise/issues/31141"),
		})
		// A later identical-ID failure must be dropped, leaving success intact.
		upgraded := e.accumulateSteps([]NBAgentPlannerToolActionStep{
			stepWith(toolID, "github_execute", ToolStatusFailure, "transient error"),
		})
		assert.False(t, upgraded)
		require.Len(t, e.steps, 1)
		assert.Equal(t, ToolStatusSuccess, e.steps[0].Status, "a recorded success must not be downgraded by a later duplicate failure")
	})

	t.Run("new tool ids are appended", func(t *testing.T) {
		e := newAccumulateStepsExecutor()
		upgraded := e.accumulateSteps([]NBAgentPlannerToolActionStep{
			stepWith("a", "github_execute", ToolStatusSuccess, "out-a"),
			stepWith("b", "github_execute", ToolStatusSuccess, "out-b"),
		})
		assert.False(t, upgraded)
		assert.Len(t, e.steps, 2)
	})
}

// TestBuildToolCallSummary_EmptyResultIsNotFailure pins the regression for
// issue #29875: a tool call that exits 0 with empty stdout (e.g. `gh run
// rerun`, `kubectl apply`, `helm upgrade`) MUST be classified as
// SUCCESS_NO_OUTPUT and MUST NOT set hasAnyFailure. Treating it as a failure
// caused the React loop to retry write/mutation commands and the summarizer
// to report failure to users when the action had actually succeeded.
func TestBuildToolCallSummary_EmptyResultIsNotFailure(t *testing.T) {
	mkStep := func(tool string, status ToolStatus) NBAgentPlannerToolActionStep {
		return NBAgentPlannerToolActionStep{
			Action: NBAgentPlannerToolAction{Tool: tool},
			Status: status,
		}
	}

	t.Run("all success → no failure, all SUCCESS", func(t *testing.T) {
		summary, anyFail := buildToolCallSummary([]NBAgentPlannerToolActionStep{
			mkStep("github_execute", ToolStatusSuccess),
			mkStep("kubectl", ToolStatusSuccess),
		})
		assert.False(t, anyFail)
		assert.Contains(t, summary, "1. github_execute — SUCCESS")
		assert.Contains(t, summary, "2. kubectl — SUCCESS")
		assert.NotContains(t, summary, "FAILED")
		assert.NotContains(t, summary, "NO_DATA") // legacy label must be gone
	})

	t.Run("empty result is success-no-output, NOT failure (regression for #29875)", func(t *testing.T) {
		summary, anyFail := buildToolCallSummary([]NBAgentPlannerToolActionStep{
			mkStep("github_execute", ToolStatusEmptyResult), // gh run rerun: silent on success
		})
		assert.False(t, anyFail, "empty stdout on a successful tool call must NOT be flagged as failure")
		assert.Contains(t, summary, "SUCCESS_NO_OUTPUT")
		assert.NotContains(t, summary, "NO_DATA")
		assert.NotContains(t, summary, "FAILED")
	})

	t.Run("mixed empty + success → still no failure", func(t *testing.T) {
		summary, anyFail := buildToolCallSummary([]NBAgentPlannerToolActionStep{
			mkStep("github_execute", ToolStatusEmptyResult), // silent-success write
			mkStep("github_execute", ToolStatusSuccess),
		})
		assert.False(t, anyFail)
		assert.Contains(t, summary, "1. github_execute — SUCCESS_NO_OUTPUT")
		assert.Contains(t, summary, "2. github_execute — SUCCESS")
	})

	t.Run("real failure → flagged", func(t *testing.T) {
		summary, anyFail := buildToolCallSummary([]NBAgentPlannerToolActionStep{
			mkStep("kubectl", ToolStatusFailure),
		})
		assert.True(t, anyFail)
		assert.Contains(t, summary, "FAILED")
	})

	t.Run("waiting steps are labeled WAITING, not SUCCESS, and don't flag failure", func(t *testing.T) {
		// A step still pending user confirmation / client execution must not be
		// reported to the summarizer as a completed SUCCESS — mirrors the
		// WAITING skip in GetToolInvocations.
		summary, anyFail := buildToolCallSummary([]NBAgentPlannerToolActionStep{
			mkStep("github_execute", ToolStatusWaiting),
			mkStep("kubectl", ToolStatusWaitingForClient),
		})
		assert.False(t, anyFail, "a pending/waiting step is not a failure")
		assert.Contains(t, summary, "1. github_execute — WAITING")
		assert.Contains(t, summary, "2. kubectl — WAITING")
		// Pin intent without false-matching the SUCCESS_NO_OUTPUT substring:
		// a plain-success line ends "— SUCCESS\n", which SUCCESS_NO_OUTPUT does not.
		assert.NotContains(t, summary, "— SUCCESS\n")
	})

	t.Run("mixed empty + failure → only the failure flips the flag", func(t *testing.T) {
		_, anyFail := buildToolCallSummary([]NBAgentPlannerToolActionStep{
			mkStep("github_execute", ToolStatusEmptyResult),
			mkStep("kubectl", ToolStatusFailure),
		})
		assert.True(t, anyFail, "real failure must still flip hasAnyFailure")
	})

	t.Run("unnamed tool falls back to (unknown)", func(t *testing.T) {
		summary, _ := buildToolCallSummary([]NBAgentPlannerToolActionStep{
			mkStep("", ToolStatusSuccess),
		})
		assert.Contains(t, summary, "(unknown)")
	})

	t.Run("empty steps → header only, no failure", func(t *testing.T) {
		summary, anyFail := buildToolCallSummary(nil)
		assert.False(t, anyFail)
		assert.Contains(t, summary, "TOOL CALL SUMMARY")
	})
}

// TestPlannerToolNoData_IsInformative pins that the empty-stdout sentinel
// observation does not literally read "No Data" any more — the new text must
// be self-explanatory enough that a downstream LLM does not mistake silent
// success for failure (issue #29875).
func TestPlannerToolNoData_IsInformative(t *testing.T) {
	assert.NotEqual(t, "No Data", plannerToolNoData,
		"sentinel must not read like a failure marker")
	assert.Contains(t, strings.ToLower(plannerToolNoData), "successfully",
		"sentinel must signal success to the LLM")
	assert.Contains(t, strings.ToLower(plannerToolNoData), "write",
		"sentinel must explain the write/mutation case")
}

// TestDoIterationParallel_ConcurrentStatusAccess guards the data race fixed alongside
// this test: the dispatcher (preResolveToolConfigs / submitReadyNodes) read
// ActionNode.Status while already-dispatched workers wrote it under mu, so the reads
// had to take the same lock.
//
// The race is scheduling-dependent, so this maximises the window rather than asserting
// on it directly: many independent nodes mean the dispatcher is still walking the node
// map while the first workers are already completing and writing Status. Run under
// -race (as CI does); a regression surfaces as a DATA RACE report, not a failed assert.
// -count=N makes it near-certain.
func TestDoIterationParallel_ConcurrentStatusAccess(t *testing.T) {
	const nodeCount = 16

	nameToTool := map[string]toolcore.NBTool{}
	supported := make([]toolcore.NBTool, 0, nodeCount)
	actions := make([]NBAgentPlannerToolAction, 0, nodeCount)
	for i := range nodeCount {
		name := fmt.Sprintf("TOOL_%d", i)
		tool := &MockContextCapturingTool{
			NameVal:      name,
			ReturnOutput: fmt.Sprintf(`{"result":%d}`, i),
			ReturnStatus: toolcore.NBToolResponseStatusSuccess,
		}
		nameToTool[name] = tool
		supported = append(supported, tool)
		// No Dependency: every node is dispatchable at once, so the dispatcher keeps
		// iterating while earlier workers are already mutating their Status.
		actions = append(actions, NBAgentPlannerToolAction{
			ToolID:     fmt.Sprintf("Plan%d", i),
			Tool:       name,
			ToolInput:  fmt.Sprintf("input-%d", i),
			Dependency: []string{},
		})
	}

	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	executor := &plannerExecutor{
		ctx:           ctx,
		agent:         &MockAgent{SupportedTools: supported},
		agentRequest:  NBAgentRequest{AccountId: "cccccccc-cccc-cccc-cccc-cccccccccccc", UserId: "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", ConversationId: "conv_id", MessageId: "msg_id", AgentId: "agent_id"},
		toolCallCache: turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}

	done := make(chan struct{})
	go func() {
		steps, _, err := executor.doIterationParallel(context.Background(), nil, nameToTool, actions)
		assert.NoError(t, err)
		assert.Len(t, steps, nodeCount, "every independent node should execute")
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(15 * time.Second):
		// A timeout here most likely means the added locking deadlocked the dispatcher
		// against in-flight workers (e.g. mu held across the semaphore acquire).
		t.Fatal("doIterationParallel did not complete — possible deadlock in status locking")
	}
}

// Resume rebuilds each NBAgentPlannerToolAction FIELD BY FIELD, so any field the
// reconstruction forgets is silently dropped on every resume — and resume is not
// an edge case, it is the write-approval path.
//
// For react_4 four fields are load-bearing. Without ThoughtSignature a replayed
// Gemini functionCall is rejected outright ("missing a thought_signature"), so an
// approved write would resume into a dead conversation. Without TurnID a parallel
// batch splits into separate assistant messages, which strips the signature from
// every sibling but the first — the same failure by a different route. DisplayID
// keeps citations ([E3]) pointing at the same step across the pause.
// NativeToolInput preserves the exact provider arguments, including planner-only
// metadata that is stripped from ToolInput before execution.
func TestUnmarshal_PreservesReAct4ActionFieldsOnResume(t *testing.T) {
	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	mockAgent := &MockAgent{}
	planner := &mockNBAgentPlanner{}

	original := &plannerExecutor{
		ctx:          ctx,
		agent:        mockAgent,
		agentPlanner: planner,
		stepKeys:     map[string]bool{},
		steps: []NBAgentPlannerToolActionStep{
			{
				Action: NBAgentPlannerToolAction{
					ToolID:           "call-1",
					Tool:             "kubectl_execute",
					ToolInput:        `{"command":"get pods"}`,
					NativeToolInput:  `{"command":"get pods","_thought":"Checking pods."}`,
					MemoryRefs:       []NBAgentPlannerToolActionMemoryRef{{Position: 2, Note: "default namespace"}},
					Log:              "checking pods",
					DisplayID:        "E3",
					SourceToolID:     "ran-earlier-3",
					TurnID:           "t7-2",
					ThoughtSignature: []byte{0x01, 0x02, 0xfe, 0xff},
				},
				Observation: "pod running",
				Status:      ToolStatusSuccess,
			},
		},
		toolCallCache: turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}
	original.stepKeys["call-1"] = true

	state, err := original.Marshal()
	assert.NoError(t, err)

	restored := &plannerExecutor{
		ctx:           ctx,
		agent:         mockAgent,
		agentPlanner:  planner,
		stepKeys:      map[string]bool{},
		toolCallCache: turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
	}
	assert.NoError(t, restored.Unmarshal(state))
	assert.Len(t, restored.steps, 1)

	got := restored.steps[0].Action
	assert.Equal(t, "E3", got.DisplayID, "citations must still resolve after a resume")
	assert.Equal(t, "ran-earlier-3", got.SourceToolID, "a cached step's citation must still open the row that ran")
	assert.Equal(t, "t7-2", got.TurnID, "batch grouping must survive or siblings replay unsigned")
	assert.Equal(t, `{"command":"get pods","_thought":"Checking pods."}`, got.NativeToolInput,
		"provider-native arguments must survive so replay does not alter the signed function call")
	assert.Equal(t, []NBAgentPlannerToolActionMemoryRef{{Position: 2, Note: "default namespace"}}, got.MemoryRefs)
	assert.Equal(t, []byte{0x01, 0x02, 0xfe, 0xff}, got.ThoughtSignature,
		"the signature is base64 in JSON and must be decoded back to bytes, "+
			"or every replayed tool call after a write approval is rejected")
}

// TestSummarizeConversation_LLMError_PropagatesError guards a real bug found
// via benchmark run dd7bc6b21b45 (test 111_pod_names_contain_service): when
// the main ReAct loop's LLM call fails (there, a Vertex 429) with steps
// already accumulated, the executor falls through to summarizeConversation to
// synthesize a partial answer. If THAT summarization LLM call also fails,
// summarizeConversation used to swallow the error (log it, then return
// (nil, nil)) — the caller's (err == nil, result == nil) then falls through to
// the generic agents.ErrNotFinished ("agent not finished before max
// iterations"), masking the real cause (e.g. a 429) behind a message that
// looks exactly like the sub-agent genuinely exhausted its iteration budget,
// even though only 2 of 10 were used. summarizeConversation must propagate
// its own LLM-call error instead.
func TestSummarizeConversation_LLMError_PropagatesError(t *testing.T) {
	fake := &fakeLLMModel{err: fmt.Errorf("provider API error: 429 RESOURCE_EXHAUSTED")}
	withFakeLLMModel(t, fake)

	e := &plannerExecutor{
		ctx: llmOverrideContext(),
		agentRequest: NBAgentRequest{
			Query:          "get logs for pod search-engine-service in namespace app-111 since 24h",
			AccountId:      "acct-1",
			UserId:         "user-1",
			ConversationId: "conv-1",
			MessageId:      "msg-1",
		},
	}

	result, err := e.summarizeConversation()

	require.Error(t, err, "the real LLM-call error must propagate, not be swallowed into (nil, nil)")
	assert.Contains(t, err.Error(), "429 RESOURCE_EXHAUSTED",
		"the caller (chains.Run) sets Response: err.Error(), so the real provider "+
			"error must be what surfaces — not the generic agents.ErrNotFinished text")
	assert.Nil(t, result)
}

// TestSummarizeConversation_NotebookLeak_UnwrapsToInnerContent reproduces the
// exact bug found live in benchmark run dd7bc6b21b45's 108_logs_nearby_lines
// rerun: after a conversation spent its whole iteration budget on
// notebook-only turns (never once producing a <final_answer>), the model
// answered summarizeConversation's own "summarize in prose" prompt with
// another bare <update_notebook> block instead — and that raw markup was
// returned to the user verbatim as the final answer.
func TestSummarizeConversation_NotebookLeak_UnwrapsToInnerContent(t *testing.T) {
	leaked := "<update_notebook>\n# Investigation Notebook: Connection Refused Errors\n\n## Root Cause\n- api-service cannot reach db-staging.internal:5432\n</update_notebook>"
	fake := &fakeLLMModel{response: leaked}
	withFakeLLMModel(t, fake)

	e := &plannerExecutor{
		ctx: llmOverrideContext(),
		agentRequest: NBAgentRequest{
			Query:          "What is causing connection refused errors in api-service namespace app-108?",
			AccountId:      "acct-1",
			UserId:         "user-1",
			ConversationId: "conv-1",
			MessageId:      "msg-1",
		},
	}

	result, err := e.summarizeConversation()

	require.NoError(t, err)
	require.NotNil(t, result)
	output, _ := result["output"].(string)
	assert.NotContains(t, output, "<update_notebook>", "the raw notebook wrapper tags must never reach the user")
	assert.NotContains(t, output, "</update_notebook>")
	assert.Contains(t, output, "api-service cannot reach db-staging.internal:5432",
		"the notebook's own content is genuinely informative — unwrap it, don't discard it")
}

// #39704 on the fallback path: a summary that is itself a tool plan written as
// text fails the run visibly instead of being returned as the answer.
func TestSummarizeConversation_TextToolPlan_Fails(t *testing.T) {
	withFakeLLMModel(t, &fakeLLMModel{response: issue39704Leak})
	e := &plannerExecutor{
		ctx:          llmOverrideContext(),
		agentRequest: NBAgentRequest{Query: "investigate oom on llm-server", AccountId: "acct-1", UserId: "user-1", ConversationId: "conv-1", MessageId: "msg-1"},
	}

	result, err := e.summarizeConversation()

	require.ErrorIs(t, err, errSummaryTextToolCall)
	assert.Nil(t, result)
}

// hsundar-git on #40562: a summary holding a call keeps the answer around it; only a summary that
// is nothing but a call fails. Shapes are Bedrock Llama summaries stored on test.
func TestSummarizeConversation_TextToolCallInsideAnswer(t *testing.T) {
	analysis := "### Event Summary\n- **Title:** Pod chg-test/chg-test-api is crashing\n" +
		"### Root Cause\nThe container is OOMKilled: its memory limit is 256Mi and the in-process cache grows without a bound, " +
		"reaching the limit about 40 minutes after each restart.\n### Fix\nRaise the limit to 512Mi and cap the cache size.\n"
	call := `{"type": "function", "name": "logs", "parameters": {"command": "Why is the pod crashing?", "_memory_refs": "[]"}}`
	for name, tc := range map[string]struct {
		summary  string
		wantFail bool
	}{
		"answer then a trailing call":    {analysis + "\n### Related Alerts Check\n```json\n" + call + "\n```\n", false},
		"how-to answer quoting a call":   {analysis + "\nExample: `" + call + "`", false},
		"only a call":                    {"metrics = " + call, true},
		"only a call with a short intro": {"I will check the logs next.\n\nlogs = json.dumps(" + call + ")\nprint(logs)", true},
		"hermes block after an answer":   {analysis + "\n<tool_call>\n" + call + "\n</tool_call>", false},
		"function call after an answer":  {analysis + "\n" + nemotronFunctionCall, false},
		"only a function call":           {nemotronFunctionCall, true},
		"answer naming the syntax":       {analysis + "\nNemotron's tool calls open with `<function=name>`.", false},
		"unclosed call before more text": {analysis + "\n<function=logs>\n<parameter=command>\ntail\nRaise the limit to 512Mi.", true},
	} {
		t.Run(name, func(t *testing.T) {
			withFakeLLMModel(t, &fakeLLMModel{response: tc.summary})
			e := &plannerExecutor{
				ctx:          llmOverrideContext(),
				agentRequest: NBAgentRequest{Query: "why is chg-test-api crashing", AccountId: "acct-1", UserId: "user-1", ConversationId: "conv-1", MessageId: "msg-1"},
			}

			result, err := e.summarizeConversation()

			if tc.wantFail {
				require.ErrorIs(t, err, errSummaryTextToolCall)
				return
			}
			require.NoError(t, err)
			output, _ := result["output"].(string)
			assert.Contains(t, output, "Raise the limit to 512Mi")
			assert.False(t, containsTextToolCall(output, nil), "the call must be removed: %q", output)
			assert.NotContains(t, output, "```json\n```", "an emptied fence must go too")
		})
	}
}

// A genuine prose answer that merely mentions the tag name in passing must
// pass through unchanged — only a response that IS the notebook block gets
// unwrapped.
func TestSummarizeConversation_ProseMentioningNotebookTagUnchanged(t *testing.T) {
	prose := "The investigation used the <update_notebook> block to track findings; the root cause was a missing PROD_CONFIG env var."
	fake := &fakeLLMModel{response: prose}
	withFakeLLMModel(t, fake)

	e := &plannerExecutor{
		ctx: llmOverrideContext(),
		agentRequest: NBAgentRequest{
			Query:          "What is causing connection refused errors?",
			AccountId:      "acct-1",
			UserId:         "user-1",
			ConversationId: "conv-1",
			MessageId:      "msg-1",
		},
	}

	result, err := e.summarizeConversation()

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, prose, result["output"])
}

// TestDoIterationSequential_PriorObservationFallback covers #37183: ReAct-3/4
// actions never declare Dependency, so an agent-type tool called without one
// used to get every earlier observation as QueryContext. Only summarizers keep
// that fallback; specialists get nothing, and declared dependencies still flow.
func TestDoIterationSequential_PriorObservationFallback(t *testing.T) {
	const priorObservation = "pod checkout-7f9 is CrashLoopBackOff"
	priorStep := NBAgentPlannerToolActionStep{
		Action:      NBAgentPlannerToolAction{ToolID: "Plan1", Tool: "kubectl", ToolInput: "get pods"},
		Observation: priorObservation,
		Status:      ToolStatusSuccess,
	}

	tests := []struct {
		name        string
		tool        toolcore.NBTool
		summaryTool string
		dependency  []string
		wantPrior   bool
	}{
		{
			name:      "independent specialist gets no unrelated observations",
			tool:      &MockAgentTypeTool{MockContextCapturingTool{NameVal: "logs", ReturnOutput: "ok", ReturnStatus: toolcore.NBToolResponseStatusSuccess}},
			wantPrior: false,
		},
		{
			name:        "summary tool keeps prior observations",
			tool:        &MockAgentTypeTool{MockContextCapturingTool{NameVal: "event_summarizer", ReturnOutput: "ok", ReturnStatus: toolcore.NBToolResponseStatusSuccess}},
			summaryTool: "event_summarizer",
			wantPrior:   true,
		},
		{
			name:      "agent-tool that implements PriorObservationsConsumer keeps prior observations",
			tool:      &mockPriorObservationsConsumerTool{MockAgentTypeTool{MockContextCapturingTool{NameVal: "answer_from_context", ReturnOutput: "ok", ReturnStatus: toolcore.NBToolResponseStatusSuccess}}},
			wantPrior: true,
		},
		{
			name:      "clarification by name alone is not an opt-in",
			tool:      &MockAgentTypeTool{MockContextCapturingTool{NameVal: ToolClarification, ReturnOutput: "ok", ReturnStatus: toolcore.NBToolResponseStatusSuccess}},
			wantPrior: false,
		},
		{
			name:        "declared dependency still flows to a specialist",
			tool:        &MockAgentTypeTool{MockContextCapturingTool{NameVal: "logs", ReturnOutput: "ok", ReturnStatus: toolcore.NBToolResponseStatusSuccess}},
			summaryTool: "logs", // bypass rewriteToolInput, which calls the LLM when deps are declared
			dependency:  []string{"Plan1"},
			wantPrior:   true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
			executor := &plannerExecutor{
				ctx:   ctx,
				agent: &MockAgent{SupportedTools: []toolcore.NBTool{tc.tool}},
				agentRequest: NBAgentRequest{
					AccountId:      "cccccccc-cccc-cccc-cccc-cccccccccccc",
					UserId:         "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb",
					ConversationId: "conv_id",
					MessageId:      "msg_id",
					AgentId:        "agent_id",
				},
				summaryToolName: tc.summaryTool,
				steps:           []NBAgentPlannerToolActionStep{priorStep},
				toolCallCache:   turnToolCallCache{cache: make(map[string]NBAgentPlannerToolActionStep)},
			}
			actions := []NBAgentPlannerToolAction{
				{ToolID: "Plan2", Tool: tc.tool.Name(), ToolInput: "error logs for checkout", Dependency: tc.dependency},
			}

			_, _, err := executor.doIterationSequential([]NBAgentPlannerToolActionStep{priorStep}, map[string]toolcore.NBTool{strings.ToUpper(tc.tool.Name()): tc.tool}, actions)
			assert.NoError(t, err)

			var captured string
			switch tool := tc.tool.(type) {
			case *MockAgentTypeTool:
				captured = tool.CapturedCtx
			case *mockPriorObservationsConsumerTool:
				captured = tool.CapturedCtx
			}
			if tc.wantPrior {
				assert.Contains(t, captured, priorObservation)
			} else {
				assert.NotContains(t, captured, priorObservation)
				assert.Empty(t, captured)
			}
		})
	}
}

type mockPriorObservationsConsumerTool struct {
	MockAgentTypeTool
}

func (m *mockPriorObservationsConsumerTool) ConsumesPriorObservations() {}

// TestConsumesPriorObservations_AgentTools checks the opt-in through the real
// agent-tool wrapper: LLM and clarification opt in through their agents, a
// specialist does not, and the executor's own summary tool always does.
func TestConsumesPriorObservations_AgentTools(t *testing.T) {
	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	executor := &plannerExecutor{ctx: ctx, summaryToolName: "logs"}

	assert.True(t, executor.consumesPriorObservations(NewToolFromAgent(LLMAgent{})))
	assert.True(t, executor.consumesPriorObservations(NewToolFromAgent(ClarificationAgent{})))
	assert.False(t, executor.consumesPriorObservations(NewToolFromAgent(&MockAgent{})))
	assert.True(t, executor.consumesPriorObservations(&MockAgentTypeTool{MockContextCapturingTool{NameVal: "logs"}}), "the executor's summary tool keeps the fallback")
}

// Sub-agents wait on their own parallel actions. Under the old shared pool of 10 workers, 3 nested levels of 4
// actions each (84 actions, 20 of them waiting on children) stalled once waiting parents held every worker (#43347).
// With one goroutine per action, every level finishes.
func TestGoParallelAction_NestedFanOutCompletes(t *testing.T) {
	const fanOut, depth = 4, 3
	// The gauge is process-wide; actions left running by earlier tests may still finish.
	before := common.PlannerActionsInFlight.Load()
	var run func(level int)
	run = func(level int) {
		if level == depth {
			time.Sleep(5 * time.Millisecond) // a leaf tool doing work
			return
		}
		var children sync.WaitGroup
		for range fanOut {
			children.Add(1)
			goParallelAction(slog.Default(), func() {
				defer children.Done()
				run(level + 1)
			})
		}
		children.Wait() // a sub-agent waiting on its parallel actions
	}

	done := make(chan struct{})
	go func() {
		run(0)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("nested parallel actions did not finish")
	}
	require.Eventually(t, func() bool { return common.PlannerActionsInFlight.Load() <= before }, time.Second, 10*time.Millisecond)
}

// A panic in a parallel action is logged, does not take the process down, and leaves the in-flight count balanced.
func TestGoParallelAction_SurvivesPanic(t *testing.T) {
	before := common.PlannerActionsInFlight.Load()
	finished := make(chan struct{})
	goParallelAction(slog.Default(), func() {
		defer close(finished)
		panic("boom")
	})
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("panicking action never ran")
	}
	require.Eventually(t, func() bool { return common.PlannerActionsInFlight.Load() <= before }, time.Second, 10*time.Millisecond)
}

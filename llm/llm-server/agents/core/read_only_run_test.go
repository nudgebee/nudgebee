package core

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/common"
	"nudgebee/llm/memory"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"
)

func TestReadOnlyRunMarksOnlyTheCopy(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	readOnly := WithReadOnlyRun(ctx)
	assert.True(t, IsReadOnlyRun(readOnly))
	assert.False(t, IsReadOnlyRun(ctx), "the caller's own context stays as it was")
	assert.False(t, IsReadOnlyRun(nil))
	assert.Nil(t, WithReadOnlyRun(nil))
}

// readOnlyWriteExecutor returns an executor for a read-only run whose agent
// has one write tool, and an action calling it. Tool-call rows go to the
// returned DAO.
func readOnlyWriteExecutor(t *testing.T) (*plannerExecutor, map[string]toolcore.NBTool, NBAgentPlannerToolAction, *toolCallRowDao) {
	dao := &toolCallRowDao{}
	previous := GetConversationDao()
	SetConversationDao(dao)
	t.Cleanup(func() { SetConversationDao(previous) })

	tool := &MockClassifiedTool{
		MockContextCapturingTool: MockContextCapturingTool{NameVal: "write_tool"},
		RequestType:              toolcore.ToolRequestTypeCreate,
	}
	request := NBAgentRequest{AccountId: "cccccccc-cccc-cccc-cccc-cccccccccccc"}
	ctx := WithReadOnlyRun(security.NewRequestContextForSuperAdmin())
	executor := newPlannerExecutor(ctx, &mockNBAgentPlanner{}, &MockAgent{SupportedTools: []toolcore.NBTool{tool}}, request, 3)
	action := NBAgentPlannerToolAction{ToolID: "probe", Tool: "write_tool", ToolInput: "redis-cli set test 1"}
	return executor, getNameToTool([]toolcore.NBTool{tool}), action, dao
}

// A write in a read-only run is refused as a step, with no approval prompt,
// and the first refusal says how to get the evidence without a change.
func TestReadOnlyRunRefusesWriteWithoutPrompt(t *testing.T) {
	executor, nameToTool, action, _ := readOnlyWriteExecutor(t)
	step, finish, err := executor.doAction(nameToTool, action, "")
	require.NoError(t, err)
	assert.Nil(t, finish, "no approval prompt and no end of run")
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "read-only investigation")
	assert.Contains(t, step.Observation, "redis-cli INFO")
	assert.Contains(t, step.Observation, "`gh api --method GET` when passing `-f`/`-F` fields")
	assert.Contains(t, step.Observation, "Not checked (needs write access)")
}

// A write under a read-only agent is refused as a step naming the agent, with
// no approval prompt, and the run is not marked read-only: the agent can still
// ask the person questions. The first read-only agent in a run stays named, so
// a sub-agent it calls cannot lift the flag.
func TestReadOnlyAgentRefusesWrite(t *testing.T) {
	executor, nameToTool, action, _ := readOnlyWriteExecutor(t)
	executor.ctx = withReadOnlyAgent(security.NewRequestContextForSuperAdmin(), "triage_helper")
	step, finish, err := executor.doAction(nameToTool, action, "")
	require.NoError(t, err)
	assert.Nil(t, finish, "no approval prompt and no end of run")
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "triage_helper is set to read-only")
	assert.False(t, IsReadOnlyRun(executor.ctx))
	assert.Equal(t, "triage_helper", readOnlyAgentOf(withReadOnlyAgent(executor.ctx, "k8s_orchestrator")))
}

// A write for a read-only tenant is refused before any approval is asked for,
// and a recorded approval for the tool does not let it through. The run is
// not marked read-only, so the person can still be asked questions.
func TestReadOnlyTenantRefusesWriteEvenWhenApproved(t *testing.T) {
	executor, nameToTool, action, _ := readOnlyWriteExecutor(t)
	executor.ctx = withReadOnlyTenant(security.NewRequestContextForSuperAdmin())
	executor.agentRequest.QueryConfig.ToolConfirmations = map[string]string{"write_tool": "yes"}
	step, finish, err := executor.doAction(nameToTool, action, "")
	require.NoError(t, err)
	assert.Nil(t, finish, "no approval prompt and no end of run")
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "AI is set to read-only for this workspace")
	assert.False(t, IsReadOnlyRun(executor.ctx))
	assert.Empty(t, nameToTool["WRITE_TOOL"].(*MockClassifiedTool).CapturedCtx, "the tool never ran")
}

// A read for a read-only tenant runs as usual.
func TestReadOnlyTenantAllowsReads(t *testing.T) {
	executor, nameToTool, action, _ := readOnlyWriteExecutor(t)
	executor.ctx = withReadOnlyTenant(security.NewRequestContextForSuperAdmin())
	nameToTool["WRITE_TOOL"].(*MockClassifiedTool).RequestType = toolcore.ToolRequestTypeRead
	// The read goes past the read-only check; this helper's request is too thin
	// for the rest of doAction, so only the absence of a refusal is checked.
	step, _, _ := executor.doAction(nameToTool, action, "")
	assert.NotContains(t, step.Observation, "read-only for this workspace")
}

// The tenant flag is cached; a failed lookup keeps the last answer, and with
// no earlier answer counts as read-only.
func TestTenantReadOnlyLookup(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()

	calls := 0
	restore := SetTenantReadOnlyLookup(func(string) (bool, error) { calls++; return true, nil })
	t.Cleanup(restore)
	assert.True(t, tenantReadOnlyForTenant(ctx, "t-cached"))
	assert.True(t, tenantReadOnlyForTenant(ctx, "t-cached"))
	assert.Equal(t, 1, calls, "second read comes from the cache")

	SetTenantReadOnlyLookup(func(string) (bool, error) { return false, assert.AnError })
	tenantReadOnlyCache.Store("t-cached", tenantReadOnlyEntry{on: false, at: time.Now().Add(-time.Minute)})
	assert.False(t, tenantReadOnlyForTenant(ctx, "t-cached"), "a recent value is kept when the lookup fails")

	tenantReadOnlyCache.Store("t-cached", tenantReadOnlyEntry{on: false, at: time.Now().Add(-time.Hour)})
	assert.True(t, tenantReadOnlyForTenant(ctx, "t-cached"), "a value older than the stale bound is not trusted")

	tenantReadOnlyCache.Delete("t-unknown")
	assert.True(t, tenantReadOnlyForTenant(ctx, "t-unknown"), "no value and a failed lookup counts as read-only")
}

// Later refusals in the same run tell the model to stop trying writes.
func TestReadOnlyRunRepeatedRefusalSaysStop(t *testing.T) {
	executor, nameToTool, action, _ := readOnlyWriteExecutor(t)
	_, _, err := executor.doAction(nameToTool, action, "")
	require.NoError(t, err)
	action.ToolID = "probe-2"
	step, finish, err := executor.doAction(nameToTool, action, "")
	require.NoError(t, err)
	assert.Nil(t, finish)
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "Do not retry write actions")
	assert.Contains(t, step.Observation, "1 write actions have already been refused")
}

// A run's own message saved with the read-only flag is recovered read-only,
// whoever started the run; any other message is not.
func TestMessageRanReadOnly(t *testing.T) {
	saved, err := common.MarshalJson(toolcore.NBQueryConfig{EventId: "e1", ReadOnlyRun: true})
	require.NoError(t, err)
	stored := string(saved)
	assert.True(t, messageRanReadOnly(ConversationMessage{MessageConfig: &stored}))

	followup := `{"event_id":"e1"}`
	assert.False(t, messageRanReadOnly(ConversationMessage{MessageConfig: &followup}), "a person's follow-up does not carry the flag")
	assert.False(t, messageRanReadOnly(ConversationMessage{}))
	empty := ""
	assert.False(t, messageRanReadOnly(ConversationMessage{MessageConfig: &empty}))
}

// writeThenFinishPlanner proposes one write, then finishes with whatever the
// steps hold, recording what it was shown.
type writeThenFinishPlanner struct {
	mockNBAgentPlanner
	tools []toolcore.NBTool
	calls int
	steps []NBAgentPlannerToolActionStep
}

func (p *writeThenFinishPlanner) GetTools() []toolcore.NBTool { return p.tools }

func (p *writeThenFinishPlanner) Plan(_ context.Context, steps []NBAgentPlannerToolActionStep, _ string) ([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) {
	p.calls++
	p.steps = append([]NBAgentPlannerToolActionStep(nil), steps...)
	if p.calls == 1 {
		return []NBAgentPlannerToolAction{{ToolID: "probe", Tool: "write_tool", ToolInput: "redis-cli set test 1"}}, nil, nil
	}
	return nil, &NBAgentPlannerFinishAction{Data: "root cause found from read-only evidence", Status: ConversationStatusCompleted}, nil
}

// The whole planner loop of a read-only run: the write is refused, the
// planner sees the refusal, and the run finishes with an answer instead of
// pausing on an approval nobody answers.
func TestReadOnlyRunCompletesInsteadOfWaitingForApproval(t *testing.T) {
	previousDao := GetConversationDao()
	SetConversationDao(readOnlyLoopDao{})
	defer SetConversationDao(previousDao)
	defer memory.SetStore(memory.SetStore(readOnlyLoopMemory{}))

	tool := &MockClassifiedTool{
		MockContextCapturingTool: MockContextCapturingTool{NameVal: "write_tool"},
		RequestType:              toolcore.ToolRequestTypeCreate,
	}
	planner := &writeThenFinishPlanner{tools: []toolcore.NBTool{tool}}
	agent := &MockAgent{SupportedTools: []toolcore.NBTool{tool}}
	request := readOnlyLoopRequest()
	ctx := WithReadOnlyRun(security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", security.GetSystemUserId(), []string{request.AccountId}))

	response, err := executeAgentPlanner(ctx, planner, agent, request, "")
	require.NoError(t, err)
	assert.Equal(t, AgentExecutionStatusSuccess, response.Status)
	assert.Empty(t, response.Followup, "no approval prompt")
	assert.Contains(t, response.Response, "root cause found")
	require.Len(t, planner.steps, 1, "the planner saw the refused step")
	assert.Equal(t, ToolStatusFailure, planner.steps[0].Status)
	assert.Contains(t, planner.steps[0].Observation, "read-only investigation")
	assert.Empty(t, tool.CapturedCtx, "the write never ran")
}

// readOnlyLoopRequest turns memory off: a finished run otherwise starts a
// background memory extraction that reads the conversation store after the
// test has put the real one back.
func readOnlyLoopRequest() NBAgentRequest {
	return NBAgentRequest{
		AccountId: "cccccccc-cccc-cccc-cccc-cccccccccccc", AgentId: uuid.NewString(), ConversationId: "conversation", MessageId: "message",
		Query: "why is the cart cache slow", QueryConfig: toolcore.NBQueryConfig{Memory: &toolcore.MemoryOverrides{Read: offPtr()}},
	}
}

// readOnlyLoopDao is a conversation store that accepts the writes a planner
// loop makes and returns nothing.
type readOnlyLoopDao struct{ rejectionContinuationDao }

func (readOnlyLoopDao) SaveCompletedConversationAgentCall(id uuid.UUID, _, _, _, _, _, _, _, _, _, _ string, _ toolcore.NBQueryConfig, _ AgentExecutionStatus, _ string) (uuid.UUID, error) {
	return id, nil
}

// Control: the same loop for a run with no read-only mark stops on an
// approval prompt, as a person's own turn does today.
func TestSameLoopWithoutReadOnlyRunAsksForApproval(t *testing.T) {
	previousDao := GetConversationDao()
	SetConversationDao(readOnlyLoopDao{})
	defer SetConversationDao(previousDao)
	defer memory.SetStore(memory.SetStore(readOnlyLoopMemory{}))

	tool := &MockClassifiedTool{
		MockContextCapturingTool: MockContextCapturingTool{NameVal: "write_tool"},
		RequestType:              toolcore.ToolRequestTypeCreate,
	}
	planner := &writeThenFinishPlanner{tools: []toolcore.NBTool{tool}}
	agent := &MockAgent{SupportedTools: []toolcore.NBTool{tool}}
	request := readOnlyLoopRequest()
	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "dddddddd-dddd-dddd-dddd-dddddddddddd", []string{request.AccountId})

	response, err := executeAgentPlanner(ctx, planner, agent, request, "")
	require.NoError(t, err)
	assert.NotEmpty(t, response.Followup, "the approval prompt is raised")
	assert.Empty(t, tool.CapturedCtx, "the write waits for the approval")
}

func (readOnlyLoopDao) ListConversationAgents(_, _ string) ([]ConversationAgent, error) {
	return nil, nil
}

func (readOnlyLoopDao) SaveConversationMessage(_, _, _, _ string, _ MessageRole, _ MessageType, _, _, _ string, _ uuid.UUID, _ any, _ string, _, _ string, _ ConversationStatus) (uuid.UUID, error) {
	return uuid.New(), nil
}

func (readOnlyLoopDao) UpdateConversationAgentWithFollowup(_, _ string) error { return nil }

func (readOnlyLoopDao) SaveConversationToolCall(_, _, _, _, _, _, _, _, _, _, _ string, _ toolcore.NBToolResponseStatus, _ toolcore.NBToolType, _ *string, _ []toolcore.NBToolResponseReference, _, _ []byte) error {
	return nil
}

func (readOnlyLoopDao) GetConversationAgentInput(_, _ string) (string, error) { return "", nil }

// readOnlyLoopMemory is a memory store with nothing in it.
type readOnlyLoopMemory struct{ memory.Store }

func (readOnlyLoopMemory) LoadLongTermMemories(_ string, _ string, _ int) ([]string, error) {
	return nil, nil
}

func (readOnlyLoopDao) UpdateConversationMessage(_, _ string, _ ConversationStatus) error { return nil }

func (readOnlyLoopDao) GetConversation(_ string) (Conversation, error) { return Conversation{}, nil }

func TestReadOnlyChoiceRefusalNamesOptionsAndNextStep(t *testing.T) {
	msg := ReadOnlyChoiceRefusal("repository", []string{"https://example.com/a.git", "https://example.com/b.git"})
	assert.Contains(t, msg, "which repository to use (https://example.com/a.git, https://example.com/b.git)")
	assert.Contains(t, msg, "naming it explicitly")
	assert.Contains(t, msg, `"Not checked"`)
	assert.NotContains(t, ReadOnlyChoiceRefusal("repository", nil), "()")
}

// countingConfigurableTool records whether it ran, so a test can prove a
// refused call never reached the tool.
type countingConfigurableTool struct {
	MockConfigurableTool
	calls int
}

func (m *countingConfigurableTool) Call(ctx toolcore.NbToolContext, request toolcore.NBToolCallRequest) (toolcore.NBToolResponse, error) {
	m.calls++
	return m.MockConfigurableTool.Call(ctx, request)
}

// A read-only run calling a tool with several configurations and nothing to
// pick one gets the refusal as its step, does not pause, and the tool does not
// run with no configuration chosen (doAction used to drop a refusal step that
// came without a finish and call the tool anyway).
func TestReadOnlyRunConfigurationChoiceRefusedThroughDoAction(t *testing.T) {
	const account = "read-only-doaction-config-test"
	const toolName = "ticket_master_v2"
	seedConfigs(t, account, toolName, "jira-primary", "servicenow-eu")
	dao := &toolCallRowDao{}
	previousDao := GetConversationDao()
	SetConversationDao(dao)
	defer SetConversationDao(previousDao)

	tool := &countingConfigurableTool{MockConfigurableTool: MockConfigurableTool{MockContextCapturingTool{NameVal: toolName}}}
	request := NBAgentRequest{AccountId: account, AgentId: uuid.NewString()}
	ctx := WithReadOnlyRun(security.NewRequestContextForSuperAdmin())
	executor := newPlannerExecutor(ctx, &mockNBAgentPlanner{}, &MockAgent{SupportedTools: []toolcore.NBTool{tool}}, request, 3)
	action := NBAgentPlannerToolAction{ToolID: "call-1", Tool: toolName, ToolInput: "list open tickets"}

	step, finish, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), action, "")
	require.NoError(t, err)
	assert.Nil(t, finish, "no question and no pause in a read-only run")
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "no one available to answer questions")
	assert.Equal(t, 0, tool.calls, "the tool must not run without a chosen configuration")
	require.NotEmpty(t, dao.rows, "the refused call is recorded")
	assert.Equal(t, toolcore.NBToolResponseStatusError, dao.rows[len(dao.rows)-1].status)
}

// A read-only tenant's agents are told so; other tenants' are not.
func TestApplyReadOnlyTenantRule(t *testing.T) {
	request := NBAgentRequest{AgentInstructions: "skill text"}
	applyReadOnlyTenantRule(security.NewRequestContextForSuperAdmin(), &request)
	assert.Equal(t, "skill text", request.AgentInstructions)

	applyReadOnlyTenantRule(withReadOnlyTenant(security.NewRequestContextForSuperAdmin()), &request)
	assert.Contains(t, request.AgentInstructions, "skill text")
	assert.Contains(t, request.AgentInstructions, "AI is set to read-only in this workspace")
}

// For a read-only tenant an MCP tool no classifier decided on is refused; a
// built-in tool without a classifier still runs.
func TestReadOnlyTenantUnclassifiedTools(t *testing.T) {
	prevDao := GetConversationDao()
	SetConversationDao(fakeConversationDao{})
	t.Cleanup(func() { SetConversationDao(prevDao) })
	run := func(tool toolcore.NBTool) NBAgentPlannerToolActionStep {
		t.Helper()
		ctx := withReadOnlyTenant(security.NewRequestContextForSuperAdmin())
		executor := newPlannerExecutor(ctx, &mockNBAgentPlanner{}, &MockAgent{SupportedTools: []toolcore.NBTool{tool}}, policyActionRequest(), 3)
		executor.toolCallbackHandler = nil
		step, _, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), NBAgentPlannerToolAction{ToolID: "t1", Tool: tool.Name(), ToolInput: "{}"}, "")
		require.NoError(t, err)
		return step
	}

	mcp := &mcpLikeTool{runCountingTool{MockContextCapturingTool: MockContextCapturingTool{NameVal: "mcp_tool"}}}
	step := run(mcp)
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "read-only for this workspace")
	assert.Equal(t, 0, mcp.calls)

	plain := &runCountingTool{MockContextCapturingTool: MockContextCapturingTool{NameVal: "plain_tool"}}
	step = run(plain)
	assert.Equal(t, ToolStatusSuccess, step.Status)
	assert.Equal(t, 1, plain.calls)
}

// shellLikeTool vouches for its own input, like the shell tool.
type shellLikeTool struct{ runCountingTool }

func (*shellLikeTool) ReadOnlySafe(input string) bool { return strings.HasPrefix(input, "cat ") }

func (*shellLikeTool) ReadOnlyClassifierPrompt() string { return "classify the whole command" }

// An undecided shell command runs in a read-only tenant or read-only run only
// when the tool vouches it is safe; elsewhere it runs as before.
func TestReadOnlyUndecidedShellCommands(t *testing.T) {
	prevDao := GetConversationDao()
	SetConversationDao(fakeConversationDao{})
	t.Cleanup(func() { SetConversationDao(prevDao) })
	run := func(ctx *security.RequestContext, input string) (NBAgentPlannerToolActionStep, int) {
		t.Helper()
		tool := &shellLikeTool{runCountingTool{MockContextCapturingTool: MockContextCapturingTool{NameVal: "shell_like"}}}
		executor := newPlannerExecutor(ctx, &mockNBAgentPlanner{}, &MockAgent{SupportedTools: []toolcore.NBTool{tool}}, policyActionRequest(), 3)
		executor.toolCallbackHandler = nil
		step, _, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), NBAgentPlannerToolAction{ToolID: "t1", Tool: tool.Name(), ToolInput: input}, "")
		require.NoError(t, err)
		return step, tool.calls
	}
	tenant := withReadOnlyTenant(security.NewRequestContextForSuperAdmin())
	classified := 0
	prevClassify := readOnlyPromptClassify
	t.Cleanup(func() { readOnlyPromptClassify = prevClassify })
	readOnlyPromptClassify = func(_ *security.RequestContext, _ NBAgentRequest, _ NBAgent, _ string, action NBAgentPlannerToolAction, _ toolcore.ToolRequestInferencePrompt) (toolcore.ToolRequestType, error) {
		classified++
		switch {
		case strings.Contains(action.ToolInput, "json.load"):
			return toolcore.ToolRequestTypeRead, nil
		case strings.Contains(action.ToolInput, "flaky"):
			return "", assert.AnError
		}
		return toolcore.ToolRequestTypeCreate, nil
	}

	step, calls := run(tenant, "python3 -c 'import json; json.load(open(\"m.json\"))'")
	assert.Equal(t, ToolStatusSuccess, step.Status, "the classifier calls a local-file script a read")
	assert.Equal(t, 1, calls)

	step, calls = run(tenant, "flaky script")
	assert.Equal(t, ToolStatusFailure, step.Status, "a classifier error refuses")
	assert.Equal(t, 0, calls)

	step, calls = run(tenant, "cat /etc/hosts")
	assert.Equal(t, ToolStatusSuccess, step.Status)
	assert.Equal(t, 1, calls)
	assert.Equal(t, 2, classified, "a safe command needs no classifier call")

	step, calls = run(tenant, "terraform destroy")
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "read-only for this workspace")
	assert.Equal(t, 0, calls)

	step, calls = run(tenant, "cat /etc/hosts")
	assert.Equal(t, ToolStatusSuccess, step.Status)
	assert.Equal(t, 1, calls)

	step, calls = run(WithReadOnlyRun(security.NewRequestContextForSuperAdmin()), "./deploy.sh")
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "read-only investigation", "a read-only run keeps its own guidance")
	assert.Equal(t, 0, calls)

	step, calls = run(security.NewRequestContextForSuperAdmin(), "./deploy.sh")
	assert.Equal(t, ToolStatusSuccess, step.Status, "no read-only mode: unchanged")
	assert.Equal(t, 1, calls)
}

// A read-only run on a read-only tenant keeps the read-only run's guidance.
func TestReadOnlyTenantWriteInReadOnlyRun(t *testing.T) {
	executor, nameToTool, action, _ := readOnlyWriteExecutor(t)
	executor.ctx = WithReadOnlyRun(withReadOnlyTenant(security.NewRequestContextForSuperAdmin()))
	step, finish, err := executor.doAction(nameToTool, action, "")
	require.NoError(t, err)
	assert.Nil(t, finish)
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "read-only investigation")
	assert.Empty(t, nameToTool["WRITE_TOOL"].(*MockClassifiedTool).CapturedCtx, "the tool never ran")
}

// undecidedClassifiedTool has its own classifier, which cannot decide.
type undecidedClassifiedTool struct{ runCountingTool }

func (*undecidedClassifiedTool) InferToolRequestType(*security.RequestContext, string, string) (toolcore.ToolRequestType, error) {
	return "", nil
}

// A built-in tool whose own classifier cannot decide is refused for a
// read-only tenant; outside read-only mode it runs as before.
func TestReadOnlyTenantRefusesUndecidedClassifiedTool(t *testing.T) {
	tool := &undecidedClassifiedTool{runCountingTool{MockContextCapturingTool: MockContextCapturingTool{NameVal: "classified_tool"}}}
	assert.True(t, readOnlyRefusesUndecided(withReadOnlyTenant(security.NewRequestContextForSuperAdmin()), tool, "{}"))
	assert.False(t, readOnlyRefusesUndecided(security.NewRequestContextForSuperAdmin(), tool, "{}"))
	plain := &runCountingTool{MockContextCapturingTool: MockContextCapturingTool{NameVal: "plain_tool"}}
	assert.False(t, readOnlyRefusesUndecided(withReadOnlyTenant(security.NewRequestContextForSuperAdmin()), plain, "{}"), "a tool with no classifier is a read")
}

func TestUnattendedRunMarksOnlyTheCopy(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	unattended := WithUnattendedRun(ctx)
	assert.True(t, IsUnattendedRun(unattended))
	assert.False(t, IsUnattendedRun(ctx), "the caller's own context stays as it was")
	assert.False(t, IsUnattendedRun(nil))
	assert.Nil(t, WithUnattendedRun(nil))
}

// A read-only run is unattended too: it also has nobody to answer. The reverse
// must not hold, or marking an automation would stop it making the changes a
// tool approval rule allows.
func TestReadOnlyRunIsUnattendedButNotTheReverse(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	assert.True(t, IsUnattendedRun(WithReadOnlyRun(ctx)))
	assert.False(t, IsReadOnlyRun(WithUnattendedRun(ctx)),
		"an automation still writes what a rule allows")
}

// The wording has to say which kind of run refused, so the model is told to
// find a read-only alternative only when there is one to find.
func TestRefusalWordingMatchesTheKindOfRun(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	readOnly, unattended := WithReadOnlyRun(ctx), WithUnattendedRun(ctx)

	assert.Equal(t, ReadOnlyQuestionRefusal, QuestionNotAsked(readOnly))
	assert.Equal(t, UnattendedQuestionRefusal, QuestionNotAsked(unattended))

	assert.Contains(t, choiceNotAsked(readOnly, "configuration of logs", nil), "automatic investigation")
	assert.Contains(t, choiceNotAsked(unattended, "configuration of logs", nil), "automated run")

	write := unattendedWriteRefusal(toolcore.ToolRequestTypeUpdate)
	assert.Contains(t, write, "needs an approval")
	assert.Contains(t, write, "tool approval rule")
	assert.NotContains(t, write, "read-only", "an automation is not read-only")
}

// The behaviour #43047 is about: a write needing an approval in an automation's
// AI step is refused as a failed step, so the automation's later steps run,
// instead of raising a prompt that sits WAITING until the unattended expiry.
func TestUnattendedRunRefusesApprovalWithoutPrompt(t *testing.T) {
	executor, nameToTool, action, _ := readOnlyWriteExecutor(t)
	executor.ctx = WithUnattendedRun(security.NewRequestContextForSuperAdmin())

	step, finish, err := executor.doAction(nameToTool, action, "")
	require.NoError(t, err)
	assert.Nil(t, finish, "no approval prompt and no end of run")
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "needs an approval")
	assert.Contains(t, step.Observation, "tool approval rule")
	assert.NotContains(t, step.Observation, "read-only",
		"an automation is not read-only; it still writes what a rule allows")
}

// The read-only wording and its repeat counter are untouched by the new mark,
// so alert investigations behave exactly as before.
func TestReadOnlyRunKeepsItsOwnRefusalAfterTheUnattendedMark(t *testing.T) {
	executor, nameToTool, action, _ := readOnlyWriteExecutor(t)
	step, _, err := executor.doAction(nameToTool, action, "")
	require.NoError(t, err)
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "read-only investigation")
	assert.Contains(t, step.Observation, "redis-cli INFO")
}

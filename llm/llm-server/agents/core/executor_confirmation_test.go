package core

import (
	"context"
	"encoding/json"
	"testing"

	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestWriteConfirmationRequired: write tools (create/update/delete) prompt, except
// watch_resource which is exempt; watch_cancel is intentionally NOT exempt.
func TestWriteConfirmationRequired(t *testing.T) {
	rt := func(t toolcore.ToolRequestType) *toolcore.ToolRequestType { return &t }

	cases := []struct {
		name        string
		requestType *toolcore.ToolRequestType
		toolName    string
		want        bool
	}{
		{"nil request type", nil, "kubectl_execute", false},
		{"empty request type", rt(""), "kubectl_execute", false},
		{"read is never confirmed", rt(toolcore.ToolRequestTypeRead), "kubectl_execute", false},
		{"create write tool confirms", rt(toolcore.ToolRequestTypeCreate), "kubectl_execute", true},
		{"update write tool confirms", rt(toolcore.ToolRequestTypeUpdate), "aws_execute", true},
		{"delete write tool confirms", rt(toolcore.ToolRequestTypeDelete), "shell_execute", true},
		{"watch_resource create is exempt", rt(toolcore.ToolRequestTypeCreate), tools.ToolWatchResource, false},
		{"watch_resource exempt case-insensitive", rt(toolcore.ToolRequestTypeCreate), "Watch_Resource", false},
		{"watch_cancel update still confirms", rt(toolcore.ToolRequestTypeUpdate), tools.ToolWatchCancel, true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			action := NBAgentPlannerToolAction{Tool: tc.toolName}
			assert.Equal(t, tc.want, writeConfirmationRequired(confirmStubTool{name: tc.toolName}, tc.requestType, action))
		})
	}
}

// TestWriteConfirmationRequired_Exempt: a tool implementing
// ToolConfirmationExempt suppresses the card only when it says so, and only for
// write request types — a read was never confirmed in the first place.
func TestWriteConfirmationRequired_Exempt(t *testing.T) {
	rt := func(t toolcore.ToolRequestType) *toolcore.ToolRequestType { return &t }
	action := NBAgentPlannerToolAction{Tool: "automation_restart_pods", ToolInput: `{"reason":"x"}`}

	exempt := confirmExemptStubTool{confirmStubTool{name: "automation_restart_pods"}, true}
	notExempt := confirmExemptStubTool{confirmStubTool{name: "automation_restart_pods"}, false}

	assert.False(t, writeConfirmationRequired(exempt, rt(toolcore.ToolRequestTypeCreate), action))
	assert.True(t, writeConfirmationRequired(notExempt, rt(toolcore.ToolRequestTypeCreate), action))
	// Still no confirmation for reads, exempt or not.
	assert.False(t, writeConfirmationRequired(notExempt, rt(toolcore.ToolRequestTypeRead), action))
}

// TestWriteConfirmationRequired_RecommendationWriteTools: the typed resolution
// write tools must never slip into the watch_resource exemption.
func TestWriteConfirmationRequired_RecommendationWriteTools(t *testing.T) {
	rt := func(t toolcore.ToolRequestType) *toolcore.ToolRequestType { return &t }
	confirms := func(requestType *toolcore.ToolRequestType, name string) bool {
		return writeConfirmationRequired(confirmStubTool{name: name}, requestType, NBAgentPlannerToolAction{Tool: name})
	}
	assert.True(t, confirms(rt(toolcore.ToolRequestTypeUpdate), tools.ToolRecommendationApply))
	assert.True(t, confirms(rt(toolcore.ToolRequestTypeUpdate), tools.ToolRecommendationExecuteCli))
	assert.True(t, confirms(rt(toolcore.ToolRequestTypeCreate), tools.ToolRecommendationRecordTicketResolution))
	assert.True(t, confirms(rt(toolcore.ToolRequestTypeUpdate), tools.ToolRecommendationSetDismissal))
}

// confirmStubTool / confirmScopedStubTool exercise confirmationKeyForAction's two paths.
type confirmStubTool struct{ name string }

func (s confirmStubTool) Name() string                     { return s.name }
func (s confirmStubTool) GetType() toolcore.NBToolType     { return toolcore.NBToolTypeTool }
func (s confirmStubTool) Description() string              { return "" }
func (s confirmStubTool) InputSchema() toolcore.ToolSchema { return toolcore.ToolSchema{} }
func (s confirmStubTool) Call(toolcore.NbToolContext, toolcore.NBToolCallRequest) (toolcore.NBToolResponse, error) {
	return toolcore.NBToolResponse{}, nil
}

type confirmExemptStubTool struct {
	confirmStubTool
	skip bool
}

func (s confirmExemptStubTool) SkipWriteConfirmation(string) bool { return s.skip }

type confirmScopedStubTool struct{ confirmStubTool }

func (s confirmScopedStubTool) ConfirmationKey(toolInput string) string {
	return s.name + ":" + toolInput
}

func TestConfirmationKeyForAction(t *testing.T) {
	plain := confirmStubTool{name: "plain_tool"}
	scoped := confirmScopedStubTool{confirmStubTool{name: "scoped_tool"}}

	// Unscoped tools keep the historical per-tool key.
	key := confirmationKeyForAction(plain, NBAgentPlannerToolAction{Tool: "plain_tool", ToolInput: "a"})
	assert.Equal(t, "plain_tool", key)

	// Scoped tools key per action: same input → same key, different input → different key.
	k1 := confirmationKeyForAction(scoped, NBAgentPlannerToolAction{Tool: "scoped_tool", ToolInput: "a"})
	k2 := confirmationKeyForAction(scoped, NBAgentPlannerToolAction{Tool: "scoped_tool", ToolInput: "b"})
	assert.Equal(t, "scoped_tool:a", k1)
	assert.NotEqual(t, k1, k2)
}

func TestConfirmationApprovedForAction(t *testing.T) {
	scoped := confirmScopedStubTool{confirmStubTool{name: "scoped_tool"}}
	nameToTool := map[string]toolcore.NBTool{"SCOPED_TOOL": scoped}
	action := NBAgentPlannerToolAction{Tool: "scoped_tool", ToolInput: "a"}

	// Approval recorded under the per-action key is found; an approval under a
	// different action's key is not.
	e := &plannerExecutor{agentRequest: NBAgentRequest{AccountId: "account"}}
	approved := func(confirmations map[string]string, action NBAgentPlannerToolAction) bool {
		return isToolConfirmationApproved(confirmations, e.confirmationKeyOf(nameToTool, action))
	}
	assert.True(t, approved(map[string]string{perCallApprovalKey("scoped_tool:a", "a"): "yes"}, action))
	assert.False(t, approved(map[string]string{perCallApprovalKey("scoped_tool:b", "b"): "yes"}, action))
	// A bare per-tool approval no longer unlocks a scoped tool's other actions.
	assert.False(t, approved(map[string]string{"scoped_tool": "yes"}, action))
	// Rejection under the right key stays a rejection.
	assert.False(t, approved(map[string]string{perCallApprovalKey("scoped_tool:a", "a"): "no"}, action))

	// Tools absent from the map fall back to the per-tool key.
	unknown := NBAgentPlannerToolAction{Tool: "other_tool", ToolInput: "x"}
	assert.True(t, approved(map[string]string{"other_tool": "yes"}, unknown))
}

func TestConfirmationRejectedForAction(t *testing.T) {
	scoped := confirmScopedStubTool{confirmStubTool{name: "scoped_tool"}}
	nameToTool := map[string]toolcore.NBTool{"SCOPED_TOOL": scoped}
	action := NBAgentPlannerToolAction{Tool: "scoped_tool", ToolInput: "a"}

	e := &plannerExecutor{agentRequest: NBAgentRequest{AccountId: "account"}}
	rejected := func(confirmations map[string]string) bool {
		return confirmationRejected(confirmations, e.confirmationKeyOf(nameToTool, action))
	}
	assert.True(t, rejected(map[string]string{perCallApprovalKey("scoped_tool:a", "a"): "no"}))
	assert.True(t, rejected(map[string]string{perCallApprovalKey("scoped_tool:a", "a"): ""}))
	assert.False(t, rejected(map[string]string{perCallApprovalKey("scoped_tool:a", "a"): "yes"}))
	assert.False(t, rejected(map[string]string{perCallApprovalKey("scoped_tool:b", "b"): "no"}))
	assert.False(t, rejected(nil))
}

type rejectionContinuationPlanner struct {
	mockNBAgentPlanner
	steps []NBAgentPlannerToolActionStep
}

func (p *rejectionContinuationPlanner) Plan(_ context.Context, steps []NBAgentPlannerToolActionStep, _ string) ([]NBAgentPlannerToolAction, *NBAgentPlannerFinishAction, error) {
	p.steps = append([]NBAgentPlannerToolActionStep(nil), steps...)
	return nil, &NBAgentPlannerFinishAction{Data: "planner continued", Status: ConversationStatusCompleted}, nil
}

type rejectionContinuationDao struct{ IConversationDao }

func (rejectionContinuationDao) GetConversationMessage(_, _, _ string) (ConversationMessage, error) {
	return ConversationMessage{Status: ConversationStatusInProgress}, nil
}

func TestRejectedConfirmationContinuesResumedPlannerTurn(t *testing.T) {
	previousDao := GetConversationDao()
	SetConversationDao(rejectionContinuationDao{})
	defer SetConversationDao(previousDao)

	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb", []string{"cccccccc-cccc-cccc-cccc-cccccccccccc"})
	agent := &MockAgent{}
	planner := &rejectionContinuationPlanner{}
	request := NBAgentRequest{AccountId: "cccccccc-cccc-cccc-cccc-cccccccccccc", ConversationId: "conversation", MessageId: "message", Query: "run the command"}
	executor := newPlannerExecutor(ctx, planner, agent, request, 3)
	executor.currentAction = []NBAgentPlannerToolAction{{ToolID: "pending-write", Tool: "write_tool", ToolInput: "touch /tmp/probe"}}
	state, err := executor.Marshal()
	require.NoError(t, err)

	request.QueryConfig.ToolConfirmations = map[string]string{"write_tool": "no"}
	response, err := executeAgentPlanner(ctx, planner, agent, request, string(state))
	require.NoError(t, err)
	assert.Equal(t, AgentExecutionStatusSuccess, response.Status)
	assert.Contains(t, response.Response, "planner continued")
	assert.Empty(t, response.Followup)
	require.Len(t, planner.steps, 1)
	assert.Equal(t, ToolStatusFailure, planner.steps[0].Status)
	assert.Contains(t, planner.steps[0].Observation, "User rejected approval")
	assert.Contains(t, planner.steps[0].Observation, "not executed")
	assert.True(t, planner.steps[0].ApprovalDenied)
}

func TestRejectedWriteRetryRemainsToolFailure(t *testing.T) {
	tool := &MockClassifiedTool{
		MockContextCapturingTool: MockContextCapturingTool{NameVal: "write_tool"},
		RequestType:              toolcore.ToolRequestTypeCreate,
	}
	request := NBAgentRequest{
		AccountId: "cccccccc-cccc-cccc-cccc-cccccccccccc",
		QueryConfig: toolcore.NBQueryConfig{
			ToolConfirmations: map[string]string{perCallApprovalKey("write_tool", "touch /tmp/probe"): "no"},
		},
	}
	executor := newPlannerExecutor(security.NewRequestContextForSuperAdmin(), &mockNBAgentPlanner{}, &MockAgent{SupportedTools: []toolcore.NBTool{tool}}, request, 3)
	action := NBAgentPlannerToolAction{ToolID: "denied-write", Tool: "write_tool", ToolInput: "touch /tmp/probe"}
	step, finish, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), action, "")
	require.NoError(t, err)
	assert.Nil(t, finish)
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "not executed")
	assert.True(t, step.ApprovalDenied)
}

// A bare-string `commands` must still produce the full card, DESTRUCTIVE warning included.
func TestConfirmationQuestionForAction_UsesRepairedInput(t *testing.T) {
	tool := tools.RecommendationCliTool{}
	cmd := "aws ec2 terminate-instances --instance-ids i-aaa"

	asString := NBAgentPlannerToolAction{Tool: tools.ToolRecommendationExecuteCli, ToolInput: `{"commands":"` + cmd + `"}`}
	asArray := NBAgentPlannerToolAction{Tool: tools.ToolRecommendationExecuteCli, ToolInput: `{"commands":["` + cmd + `"]}`}

	assert.Empty(t, tool.ConfirmationQuestion(asString.ToolInput),
		"precondition: the tool cannot read a bare string, which is what made the card empty")

	got := confirmationQuestionForAction(tool, asString, "", "")
	assert.Contains(t, got, cmd)
	assert.Contains(t, got, "DESTRUCTIVE")
	assert.Equal(t, confirmationQuestionForAction(tool, asArray, "", ""), got,
		"a bare string and the array the model should have sent must produce the same card")

	// The approval key stays on the original input (resume re-derives it from that).
	assert.Equal(t, tool.ConfirmationKey(asString.ToolInput), confirmationKeyForAction(tool, asString))

	// Tools without a custom question keep the default rendering.
	assert.Empty(t, confirmationQuestionForAction(confirmStubTool{name: "plain_tool"}, asString, "", ""))
}

// Running an automation is not "creating cluster resources": both tools that
// run one supply their own card, so the default sentence, the internal tool

// promptForWriteTool is a write whose card reads as the person being asked (ToolConfirmationPromptFor).
type promptForWriteTool struct {
	*countingWriteTool
	gotAccount, gotUser string
}

func (p *promptForWriteTool) ConfirmationQuestionFor(accountId, userId, _ string) string {
	p.gotAccount, p.gotUser = accountId, userId
	return "Turn it back on?"
}

// The gate hands such a card the conversation's account and user, in that order.
func TestConfirmationQuestionFor_GetsTheConversationsAccountAndUser(t *testing.T) {
	stubRecorder(t, func(*security.RequestContext, ApprovedWrite) ApprovedWriteClaim { return ApprovedWriteClaim{} })
	tool := &promptForWriteTool{countingWriteTool: newCountingWriteTool()}
	executor, action := approvedKubectlExecutor(tool, nil)
	executor.agentRequest.UserId = approvedWritePerson

	_, _, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), action, "")
	require.NoError(t, err)
	assert.Equal(t, approvalTestAccount, tool.gotAccount)
	assert.Equal(t, approvedWritePerson, tool.gotUser)
}

// name and the raw arguments never reach the user.
func TestConfirmationQuestionForAction_AutomationRunIsNotTheGenericCard(t *testing.T) {
	action := NBAgentPlannerToolAction{Tool: tools.ToolWorkflowTrigger, ToolInput: `{"id":"wf-1"}`}
	override := confirmationQuestionForAction(tools.WorkflowTriggerTool{}, action, "", "")
	require.NotEmpty(t, override)

	fr, err := FollowupRequestForToolOperationConfirmation(llmOverrideContext(),
		NBAgentRequest{AgentId: uuid.New().String()}, LLMAgent{}, action, toolcore.ToolRequestTypeCreate, action.Tool, override)
	require.NoError(t, err)
	assert.Equal(t, "Run the automation with ID wf-1?", fr.Question)
	assert.Equal(t, []string{"yes", "no"}, fr.FollowupOptions, "the card keeps its yes / no buttons")
	assert.Equal(t, FollowupTypeToolConfirmation, fr.FollowupType)
}

const approvalTestAccount = "cccccccc-cccc-cccc-cccc-cccccccccccc"

// approvedWriteExecutor returns an executor whose request carries a "yes" for
// write_tool, running under ctx (the request that answered the approval).
func approvedWriteExecutor(ctx *security.RequestContext) (*plannerExecutor, map[string]toolcore.NBTool, NBAgentPlannerToolAction) {
	tool := &MockClassifiedTool{
		MockContextCapturingTool: MockContextCapturingTool{NameVal: "write_tool"},
		RequestType:              toolcore.ToolRequestTypeCreate,
	}
	request := NBAgentRequest{
		AccountId:   approvalTestAccount,
		QueryConfig: toolcore.NBQueryConfig{ToolConfirmations: map[string]string{perCallApprovalKey("write_tool", "touch /tmp/probe"): "yes"}},
	}
	executor := newPlannerExecutor(ctx, &mockNBAgentPlanner{}, &MockAgent{SupportedTools: []toolcore.NBTool{tool}}, request, 3)
	action := NBAgentPlannerToolAction{ToolID: "approved-write", Tool: "write_tool", ToolInput: "touch /tmp/probe"}
	return executor, getNameToTool([]toolcore.NBTool{tool}), action
}

// An approval answered by a request with no person behind it (the system user,
// or no user at all) is not used: the write is refused as a step.
func TestApprovalWithoutAPersonIsNotUsed(t *testing.T) {
	for name, user := range map[string]string{"system user": security.GetSystemUserId(), "no user": ""} {
		t.Run(name, func(t *testing.T) {
			ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", user, []string{approvalTestAccount})
			executor, nameToTool, action := approvedWriteExecutor(ctx)
			step, finish, err := executor.doAction(nameToTool, action, "")
			require.NoError(t, err)
			assert.Nil(t, finish)
			assert.Equal(t, ToolStatusFailure, step.Status)
			assert.False(t, step.ApprovalDenied, "an authorization refusal is not a user denial")
			assert.Contains(t, step.Observation, "without a signed-in user")
			assert.Contains(t, step.Observation, "not executed")
		})
	}
}

// A person whose role cannot write to the account cannot make a write run by
// approving it: the gate checks the approving request's own access.
func TestApprovalFromReadOnlyPersonDoesNotRunWrite(t *testing.T) {
	sc := &security.SecurityContext{}
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa","UserId":"dddddddd-dddd-dddd-dddd-dddddddddddd","AccountIds":["`+approvalTestAccount+`"],"Roles":["`+security.AUTH_TENANT_READ_ADMIN_ROLE+`"]}`), sc))
	require.False(t, sc.HasAccountAccess(approvalTestAccount, security.SecurityAccessTypeCreate))
	executor, nameToTool, action := approvedWriteExecutor(security.NewRequestContext(context.Background(), sc, nil, nil, nil))
	_, finish, err := executor.doAction(nameToTool, action, "")
	require.NoError(t, err)
	require.NotNil(t, finish)
	assert.Contains(t, finish.Data, "doesnt have access to update")
}

func TestApprovedByPerson(t *testing.T) {
	person := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "dddddddd-dddd-dddd-dddd-dddddddddddd", []string{approvalTestAccount})
	system := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", security.GetSystemUserId(), []string{approvalTestAccount})
	assert.True(t, approvedByPerson(person))
	assert.False(t, approvedByPerson(system))
	assert.False(t, approvedByPerson(security.NewRequestContextForSuperAdmin()))
	assert.False(t, approvedByPerson(nil))
}

// commandTool is a classified tool whose schema requires a command, like kubectl_execute.
type commandTool struct{ MockClassifiedTool }

func (c *commandTool) InputSchema() toolcore.ToolSchema {
	return toolcore.ToolSchema{Required: []string{"command"}}
}

// listAllTool is a read-only tool that declares command required but reads an
// empty one as "list everything", like datadog_services_execute.
type listAllTool struct{ MockContextCapturingTool }

func (l *listAllTool) InputSchema() toolcore.ToolSchema {
	return toolcore.ToolSchema{Required: []string{"command"}}
}

func (l *listAllTool) ReadOnly() bool { return true }

// #37692: a call with no command was classified as an update and raised an
// approval card reading "Command -" with nothing to approve. It must go back to
// the model as a failed step instead, and never reach the tool or a card.
func TestEmptyToolInputIsSentBackNotApproved(t *testing.T) {
	for name, input := range map[string]string{"blank": "", "spaces": "  ", "empty object": "{}", "empty command": `{"command":""}`, "null command": `{"command":null}`} {
		t.Run(name, func(t *testing.T) {
			tool := &commandTool{MockClassifiedTool{MockContextCapturingTool: MockContextCapturingTool{NameVal: "kubectl_execute"}, RequestType: toolcore.ToolRequestTypeUpdate}}
			executor := newPlannerExecutor(security.NewRequestContextForSuperAdmin(), &mockNBAgentPlanner{}, &MockAgent{SupportedTools: []toolcore.NBTool{tool}}, NBAgentRequest{AccountId: approvalTestAccount}, 3)
			executor.toolCallbackHandler = nil
			step, finish, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), NBAgentPlannerToolAction{ToolID: "empty", Tool: "kubectl_execute", ToolInput: input}, "ran")
			require.NoError(t, err)
			assert.Nil(t, finish, "no approval card")
			assert.Equal(t, ToolStatusFailure, step.Status)
			assert.Contains(t, step.Observation, "empty input")
			assert.Contains(t, step.Observation, "command")
			assert.Empty(t, tool.CapturedCtx, "the tool did not run")
		})
	}

	// A call with a command still reaches the tool.
	tool := &commandTool{MockClassifiedTool{MockContextCapturingTool: MockContextCapturingTool{NameVal: "kubectl_execute", ReturnStatus: toolcore.NBToolResponseStatusSuccess}, RequestType: toolcore.ToolRequestTypeRead}}
	request := NBAgentRequest{AccountId: approvalTestAccount, ConversationId: "conversation", MessageId: "message"}
	executor := newPlannerExecutor(security.NewRequestContextForSuperAdmin(), &mockNBAgentPlanner{}, &MockAgent{SupportedTools: []toolcore.NBTool{tool}}, request, 3)
	executor.toolCallbackHandler = nil
	_, _, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), NBAgentPlannerToolAction{ToolID: "real", Tool: "kubectl_execute", ToolInput: `{"command":"kubectl get pods"}`}, "ran")
	require.NoError(t, err)
	assert.Equal(t, "ran", tool.CapturedCtx)

	// A tool that never asks for approval still runs on empty input.
	listAll := &listAllTool{MockContextCapturingTool{NameVal: "datadog_services_execute", ReturnStatus: toolcore.NBToolResponseStatusSuccess}}
	executor = newPlannerExecutor(security.NewRequestContextForSuperAdmin(), &mockNBAgentPlanner{}, &MockAgent{SupportedTools: []toolcore.NBTool{listAll}}, request, 3)
	executor.toolCallbackHandler = nil
	_, _, err = executor.doAction(getNameToTool([]toolcore.NBTool{listAll}), NBAgentPlannerToolAction{ToolID: "all", Tool: "datadog_services_execute", ToolInput: "{}"}, "ran")
	require.NoError(t, err)
	assert.Equal(t, "ran", listAll.CapturedCtx)
}

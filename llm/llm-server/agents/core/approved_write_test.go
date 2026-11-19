package core

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/security/toolapproval"
	toolcore "nudgebee/llm/tools/core"
)

// countingWriteTool is a write tool that counts its runs and returns err.
type countingWriteTool struct {
	MockClassifiedTool
	runs int
	err  error
}

func (c *countingWriteTool) Call(ctx toolcore.NbToolContext, request toolcore.NBToolCallRequest) (toolcore.NBToolResponse, error) {
	c.runs++
	if approvedWriteOf(ctx.Ctx, c) != nil {
		panic("the tool's own context must not carry the approval mark")
	}
	return toolcore.NBToolResponse{Data: "deployment.apps/x scaled", Status: toolcore.NBToolResponseStatusSuccess}, c.err
}

func newCountingWriteTool() *countingWriteTool {
	return &countingWriteTool{MockClassifiedTool: MockClassifiedTool{
		MockContextCapturingTool: MockContextCapturingTool{NameVal: "kubectl_execute"},
		RequestType:              toolcore.ToolRequestTypeUpdate,
	}}
}

// stubRecorder installs recorder as the ApprovedWriteRecorder for one test.
func stubRecorder(t *testing.T, recorder func(*security.RequestContext, ApprovedWrite) ApprovedWriteClaim) {
	t.Helper()
	previous := ApprovedWriteRecorder
	ApprovedWriteRecorder = recorder
	t.Cleanup(func() { ApprovedWriteRecorder = previous })
}

const approvedWritePerson = "dddddddd-dddd-dddd-dddd-dddddddddddd"

// The write approvedKubectlExecutor runs, and the key its approval is recorded under.
const approvedKubectlInput = `{"command":"kubectl scale deploy/x --replicas=0 -n demo"}`

var approvedKubectlKey = perCallApprovalKey("kubectl_execute", approvedKubectlInput)

// approvedKubectlExecutor is an executor whose request carries a person's "yes" for kubectl_execute,
// answered in follow-up message "followup-1".
func approvedKubectlExecutor(tool toolcore.NBTool, refs map[string]toolcore.ToolConfirmationRef) (*plannerExecutor, NBAgentPlannerToolAction) {
	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", approvedWritePerson, []string{approvalTestAccount})
	request := NBAgentRequest{
		AccountId:      approvalTestAccount,
		ConversationId: "conversation-1",
		MessageId:      "message-1",
		AgentId:        uuid.NewString(),
		QueryConfig: toolcore.NBQueryConfig{
			ToolConfirmations:    map[string]string{approvedKubectlKey: "yes"},
			ToolConfirmationRefs: refs,
		},
	}
	executor := newPlannerExecutor(ctx, &mockNBAgentPlanner{}, &MockAgent{SupportedTools: []toolcore.NBTool{tool}}, request, 3)
	executor.toolCallbackHandler = nil
	return executor, NBAgentPlannerToolAction{ToolID: "w-1", Tool: "kubectl_execute", ToolInput: approvedKubectlInput}
}

// A person's approved write reaches the recorder once, with the approval it was given under, before
// it runs; the tool runs once and its outcome is settled once.
func TestApprovedWriteIsClaimedBeforeItRunsAndSettledOnce(t *testing.T) {
	var claims []ApprovedWrite
	var settled []error
	stubRecorder(t, func(_ *security.RequestContext, w ApprovedWrite) ApprovedWriteClaim {
		claims = append(claims, w)
		return ApprovedWriteClaim{Settle: func(_ toolcore.NBToolResponse, err error) { settled = append(settled, err) }}
	})
	tool := newCountingWriteTool()
	tool.err = errors.New("exit status 1")
	refs := map[string]toolcore.ToolConfirmationRef{approvedKubectlKey: {MessageId: "followup-1", ApprovedBy: approvedWritePerson}}
	executor, action := approvedKubectlExecutor(tool, refs)

	_, finish, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), action, "")
	require.NoError(t, err)
	assert.Nil(t, finish)
	assert.Equal(t, 1, tool.runs)
	require.Len(t, claims, 1)
	assert.Equal(t, approvedKubectlKey, claims[0].ConfirmationKey)
	assert.Equal(t, toolcore.ToolConfirmationRef{MessageId: "followup-1", ApprovedBy: approvedWritePerson}, claims[0].Ref)
	assert.Equal(t, "kubectl_execute", claims[0].Tool)
	assert.Equal(t, approvalTestAccount, claims[0].AccountId)
	assert.Equal(t, "conversation-1", claims[0].ConversationId)
	assert.Contains(t, claims[0].Input, "kubectl scale deploy/x")
	require.Len(t, settled, 1)
	assert.EqualError(t, settled[0], "exit status 1", "the settle sees the tool's own error")
}

// Resume finds the approval even when the call holds a [[Time:…]] macro (re-expanded each pass).
func TestApprovedWriteWithATimeMacroRunsOnResume(t *testing.T) {
	stubRecorder(t, func(*security.RequestContext, ApprovedWrite) ApprovedWriteClaim { return ApprovedWriteClaim{} })
	tool := newCountingWriteTool()
	executor, action := approvedKubectlExecutor(tool, nil)
	action.ToolInput = `{"command":"kubectl annotate deploy/x paused-at=[[Time:-1h]] -n demo"}`
	nameToTool := getNameToTool([]toolcore.NBTool{tool})
	executor.agentRequest.QueryConfig.ToolConfirmations = map[string]string{executor.confirmationKeyOf(nameToTool, action): "yes"}

	_, finish, err := executor.doAction(nameToTool, action, "")
	require.NoError(t, err)
	assert.Nil(t, finish, "the approved write is not asked again")
	assert.Equal(t, 1, tool.runs)
}

// A refused claim never runs the tool; its refusal is what the model reads.
func TestRefusedApprovedWriteDoesNotRun(t *testing.T) {
	stubRecorder(t, func(*security.RequestContext, ApprovedWrite) ApprovedWriteClaim {
		return ApprovedWriteClaim{Refusal: "This change already ran under this approval, so it was not run again."}
	})
	tool := newCountingWriteTool()
	executor, action := approvedKubectlExecutor(tool, map[string]toolcore.ToolConfirmationRef{approvedKubectlKey: {MessageId: "followup-1"}})
	step, finish, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), action, "")
	require.NoError(t, err)
	assert.Nil(t, finish)
	assert.Zero(t, tool.runs)
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "already ran under this approval")
}

// reaskDao is the conversation store a re-asked approval writes its follow-up to: the agent already
// has an active follow-up, which is updated in place.
type reaskDao struct {
	IConversationDao
	followup uuid.UUID
	updated  []FollowupRequest
}

func (d *reaskDao) ListConversationAgents(_, agentId string) ([]ConversationAgent, error) {
	return []ConversationAgent{{ID: uuid.MustParse(agentId), FollowupMessageID: d.followup}}, nil
}

func (d *reaskDao) GetConversationMessage(_, _, _ string) (ConversationMessage, error) {
	return ConversationMessage{ID: d.followup, Status: ConversationStatusWaiting}, nil
}

func (d *reaskDao) UpdateConversationMessageFollowupConfig(_ string, request FollowupRequest) error {
	d.updated = append(d.updated, request)
	return nil
}

// An approval the recorder cannot use (another write already used it) is asked for again, with the
// same key and the alert's card, and the tool does not run.
func TestApprovedWriteWhoseApprovalIsUsedIsAskedAgain(t *testing.T) {
	dao := &reaskDao{followup: uuid.New()}
	previousDao := GetConversationDao()
	SetConversationDao(dao)
	t.Cleanup(func() { SetConversationDao(previousDao) })
	stubRecorder(t, func(*security.RequestContext, ApprovedWrite) ApprovedWriteClaim {
		return ApprovedWriteClaim{Reask: true}
	})
	previousCard := ApprovalCardQuestion
	ApprovalCardQuestion = func(_ *security.RequestContext, w ApprovedWrite) (string, bool) {
		assert.Empty(t, w.Ref.MessageId, "the card is built before anything is approved")
		return "Approve this change?\nCommand - kubectl scale deploy/x --replicas=0 -n demo", false
	}
	t.Cleanup(func() { ApprovalCardQuestion = previousCard })

	tool := newCountingWriteTool()
	executor, action := approvedKubectlExecutor(tool, map[string]toolcore.ToolConfirmationRef{approvedKubectlKey: {MessageId: "followup-1"}})
	step, finish, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), action, "")
	require.NoError(t, err)
	assert.Zero(t, tool.runs)
	require.NotNil(t, finish)
	assert.Equal(t, ConversationStatusWaiting, finish.Status)
	assert.Equal(t, approvedKubectlKey, finish.Followup.ConfirmationKey)
	assert.Equal(t, "Approve this change?\nCommand - kubectl scale deploy/x --replicas=0 -n demo", finish.Followup.Question)
	assert.Equal(t, ToolStatusWaiting, step.Status)
}

// Without a recorder (or for a call no approval covers) the tool runs as before.
func TestCallWithoutApprovalMarkRunsAsBefore(t *testing.T) {
	calls := 0
	stubRecorder(t, func(*security.RequestContext, ApprovedWrite) ApprovedWriteClaim { calls++; return ApprovedWriteClaim{} })
	tool := newCountingWriteTool()
	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", approvedWritePerson, []string{approvalTestAccount})
	request := NBAgentRequest{AccountId: approvalTestAccount, UserId: "u", ConversationId: "c", MessageId: "m", AgentId: "a"}

	_, err := callNbTool(ctx, request, "agent", tool, `{"command":"kubectl get pods"}`, nil, "", "t-1", "", toolcore.ToolRequestTypeRead)
	require.NoError(t, err)
	assert.Zero(t, calls)

	// A mark for another tool is not this call's.
	marked := withApprovedWrite(ctx, &ApprovedWrite{Tool: "helm_execute"})
	_, err = callNbTool(marked, request, "agent", tool, `{"command":"kubectl get pods"}`, nil, "", "t-2", "", toolcore.ToolRequestTypeRead)
	require.NoError(t, err)
	assert.Zero(t, calls)
	assert.Equal(t, 2, tool.runs)

	// A marked call reaches the recorder once; a zero claim runs it unrecorded.
	marked = withApprovedWrite(ctx, &ApprovedWrite{Tool: "kubectl_execute"})
	_, err = callNbTool(marked, request, "agent", tool, `{"command":"kubectl scale deploy/x --replicas=0"}`, nil, "", "t-3", "", toolcore.ToolRequestTypeUpdate)
	require.NoError(t, err)
	assert.Equal(t, 1, calls)
	assert.Equal(t, 3, tool.runs)
}

// approvalSeeingTool records the approval its call runs under.
type approvalSeeingTool struct {
	countingWriteTool
	seen     ApprovedWrite
	approved bool
}

func (a *approvalSeeingTool) Call(ctx toolcore.NbToolContext, request toolcore.NBToolCallRequest) (toolcore.NBToolResponse, error) {
	a.seen, a.approved = CallApproval(ctx.Ctx)
	return a.countingWriteTool.Call(ctx, request)
}

// A tool that records its own decision (run_step) sees the approval its call runs under; a call
// nobody approved sees none.
func TestApprovedToolSeesItsApproval(t *testing.T) {
	stubRecorder(t, func(*security.RequestContext, ApprovedWrite) ApprovedWriteClaim { return ApprovedWriteClaim{} })
	tool := &approvalSeeingTool{countingWriteTool: *newCountingWriteTool()}
	ctx := security.NewRequestContextForTenantAccountAdmin("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", approvedWritePerson, []string{approvalTestAccount})
	request := NBAgentRequest{AccountId: approvalTestAccount, UserId: "u", ConversationId: "c", MessageId: "m", AgentId: "a"}

	_, err := callNbTool(ctx, request, "agent", tool, `{"command":"kubectl get pods"}`, nil, "", "t-1", "", toolcore.ToolRequestTypeRead)
	require.NoError(t, err)
	assert.False(t, tool.approved)

	approval := ApprovedWrite{Tool: "kubectl_execute", ConfirmationKey: "kubectl_execute", Ref: toolcore.ToolConfirmationRef{MessageId: "followup-1", ApprovedBy: approvedWritePerson}}
	_, err = callNbTool(withApprovedWrite(ctx, &approval), request, "agent", tool, `{"command":"kubectl scale deploy/x --replicas=0"}`, nil, "", "t-2", "", toolcore.ToolRequestTypeUpdate)
	require.NoError(t, err)
	require.True(t, tool.approved)
	assert.Equal(t, approval.Ref, tool.seen.Ref)
	assert.Equal(t, "kubectl_execute", tool.seen.ConfirmationKey)
}

// A write that lands on another account says so, so the alert does not count it as its own attempt.
func TestApprovedWriteNamesAnotherTargetAccount(t *testing.T) {
	tool := newCountingWriteTool()
	executor, action := approvedKubectlExecutor(tool, nil)
	own := executor.approvedWriteFor(tool, action, "kubectl_execute", nil, nil)
	assert.Empty(t, own.TargetAccountId)

	other := &writeTarget{Target: toolcore.ExecutionTarget{Name: "k8s-other", AccountID: "dddddddd-0000-0000-0000-000000000000"}}
	w := executor.approvedWriteFor(tool, action, "kubectl_execute@dddddddd-0000-0000-0000-000000000000", other, other)
	assert.Equal(t, "dddddddd-0000-0000-0000-000000000000", w.TargetAccountId)
	assert.Equal(t, approvalTestAccount, w.AccountId)

	same := &writeTarget{Target: toolcore.ExecutionTarget{Name: "prod-east", AccountID: approvalTestAccount}}
	assert.Empty(t, executor.approvedWriteFor(tool, action, "kubectl_execute", same, same).TargetAccountId)
}

func TestRecordConfirmationRef(t *testing.T) {
	assert.Nil(t, recordConfirmationRef(nil, "k", toolcore.ToolConfirmationRef{}), "no message, nothing recorded")
	refs := recordConfirmationRef(nil, "k", toolcore.ToolConfirmationRef{MessageId: "m1", ApprovedBy: "u"})
	assert.Equal(t, map[string]toolcore.ToolConfirmationRef{"k": {MessageId: "m1", ApprovedBy: "u"}}, refs)
	refs = recordConfirmationRef(refs, "k", toolcore.ToolConfirmationRef{MessageId: "m2", ApprovedBy: "u"})
	assert.Equal(t, "m2", refs["k"].MessageId, "a newer answer replaces the older one")
}

// A new message does not inherit approvals, nor which follow-up they were answered in.
func TestInheritableMessageConfigDropsConfirmationRefs(t *testing.T) {
	got := inheritableMessageConfig(toolcore.NBQueryConfig{
		ToolConfirmations:    map[string]string{"kubectl_execute": "yes"},
		ToolConfirmationRefs: map[string]toolcore.ToolConfirmationRef{"kubectl_execute": {MessageId: "m1"}},
	})
	assert.Nil(t, got.ToolConfirmations)
	assert.Nil(t, got.ToolConfirmationRefs)
}

// A write a tool-approval rule approved is recorded like a person's, in the rule's name and under the
// rule's decision for this call; nobody's follow-up answer is named.
func TestWriteApprovedByARuleIsRecorded(t *testing.T) {
	previousPolicy := config.Config.LlmServerToolApprovalPolicyEnabled
	config.Config.LlmServerToolApprovalPolicyEnabled = true
	t.Cleanup(func() { config.Config.LlmServerToolApprovalPolicyEnabled = previousPolicy })
	ruleID := uuid.New()
	previousMatch := matchToolApprovalRule
	matchToolApprovalRule = func(*plannerExecutor, NBAgentPlannerToolAction, string, string, toolApprovalTarget) *toolapproval.Match {
		return &toolapproval.Match{RuleID: ruleID, RuleName: "restart api", Revision: 3}
	}
	t.Cleanup(func() { matchToolApprovalRule = previousMatch })
	var claims []ApprovedWrite
	stubRecorder(t, func(_ *security.RequestContext, w ApprovedWrite) ApprovedWriteClaim {
		claims = append(claims, w)
		return ApprovedWriteClaim{}
	})
	tool := newCountingWriteTool()
	executor, action := approvedKubectlExecutor(tool, nil)
	executor.agentRequest.QueryConfig.ToolConfirmations = nil

	_, finish, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), action, "")
	require.NoError(t, err)
	assert.Nil(t, finish)
	assert.Equal(t, 1, tool.runs)
	require.Len(t, claims, 1)
	assert.Equal(t, &RuleApproval{RuleID: ruleID.String(), RuleName: "restart api", Revision: 3, ToolCallID: "w-1"}, claims[0].Rule)
	assert.Empty(t, claims[0].Ref.MessageId)
	assert.Equal(t, approvedKubectlKey, claims[0].ConfirmationKey)
}

// stubWriteCardReview turns the card review on and answers it with review (or err), counting calls
// and keeping the steps it was given.
func stubWriteCardReview(t *testing.T, review *WriteCardReview, err error) (calls *int, gotSteps *[]NBAgentPlannerToolActionStep) {
	t.Helper()
	previousEnabled, previousFn := config.Config.WriteCardReviewEnabled, generateWriteCardReviewFn
	config.Config.WriteCardReviewEnabled = true
	n, steps := 0, []NBAgentPlannerToolActionStep{}
	generateWriteCardReviewFn = func(_ *security.RequestContext, _ NBAgentRequest, card FollowupRequest, s []NBAgentPlannerToolActionStep) (*WriteCardReview, error) {
		n++
		steps = s
		assert.Contains(t, card.Question, "Command - ", "the review reads the card the person will see")
		return review, err
	}
	t.Cleanup(func() {
		config.Config.WriteCardReviewEnabled, generateWriteCardReviewFn = previousEnabled, previousFn
	})
	return &n, &steps
}

// raiseReaskedCard raises an approval card for the kubectl write through the re-ask path, with the
// card the hook gives.
func raiseReaskedCard(t *testing.T, dao IConversationDao, fromPlan bool, steps []NBAgentPlannerToolActionStep) *NBAgentPlannerFinishAction {
	t.Helper()
	previousDao := GetConversationDao()
	SetConversationDao(dao)
	t.Cleanup(func() { SetConversationDao(previousDao) })
	stubRecorder(t, func(*security.RequestContext, ApprovedWrite) ApprovedWriteClaim {
		return ApprovedWriteClaim{Reask: true}
	})
	previousCard := ApprovalCardQuestion
	ApprovalCardQuestion = func(*security.RequestContext, ApprovedWrite) (string, bool) {
		return "Approve this change?\nCommand - kubectl scale deploy/x --replicas=5 -n demo", fromPlan
	}
	t.Cleanup(func() { ApprovalCardQuestion = previousCard })

	tool := newCountingWriteTool()
	executor, action := approvedKubectlExecutor(tool, map[string]toolcore.ToolConfirmationRef{approvedKubectlKey: {MessageId: "followup-1"}})
	executor.steps = steps
	_, finish, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), action, "")
	require.NoError(t, err)
	require.NotNil(t, finish)
	assert.Zero(t, tool.runs)
	return finish
}

// The card carries the assistant's assessment, built from the agent's own steps, and it is stored
// with the card's config so every surface and the audit read the same one.
func TestWriteCardReviewRidesOnTheCard(t *testing.T) {
	want := &WriteCardReview{Impact: "Deployment demo/x goes from 3 to 5 pods.", Undo: "kubectl scale deploy/x --replicas=3 -n demo", Reversible: ReviewReversibleYes, PriorStateSeen: true}
	calls, gotSteps := stubWriteCardReview(t, want, nil)
	read := NBAgentPlannerToolActionStep{Action: NBAgentPlannerToolAction{Tool: "kubectl_execute", ToolInput: `{"command":"kubectl get deploy x -n demo"}`}, Observation: "x 3/3", Status: ToolStatusSuccess}
	dao := &reaskDao{followup: uuid.New()}

	finish := raiseReaskedCard(t, dao, false, []NBAgentPlannerToolActionStep{read})

	assert.Equal(t, 1, *calls)
	assert.Equal(t, want, finish.Followup.Review)
	assert.Equal(t, []NBAgentPlannerToolActionStep{read}, *gotSteps, "the review reads the agent's own steps")
	require.NotEmpty(t, dao.updated)
	assert.Equal(t, want, dao.updated[0].Review, "stored with the card")
	assert.Equal(t, want, followupMessageConfig(finish.Followup)["review"])
}

// A plan's option or step gets no review: the plan holds its checked rollback, and a second,
// model-written undo on the same card could disagree with it.
func TestWriteCardReviewSkipsPlanWrites(t *testing.T) {
	calls, _ := stubWriteCardReview(t, &WriteCardReview{Undo: "x", Reversible: ReviewReversibleYes}, nil)

	finish := raiseReaskedCard(t, &reaskDao{followup: uuid.New()}, true, nil)

	assert.Zero(t, *calls)
	assert.Nil(t, finish.Followup.Review)
}

// Off by default; a failed review raises the card without one.
func TestWriteCardReviewOffOrFailedRaisesTheCardAsBefore(t *testing.T) {
	t.Run("flag off", func(t *testing.T) {
		calls, _ := stubWriteCardReview(t, &WriteCardReview{Undo: "x"}, nil)
		config.Config.WriteCardReviewEnabled = false
		finish := raiseReaskedCard(t, &reaskDao{followup: uuid.New()}, false, nil)
		assert.Zero(t, *calls)
		assert.Nil(t, finish.Followup.Review)
	})
	t.Run("review failed", func(t *testing.T) {
		calls, _ := stubWriteCardReview(t, nil, errors.New("context deadline exceeded"))
		finish := raiseReaskedCard(t, &reaskDao{followup: uuid.New()}, false, nil)
		assert.Equal(t, 1, *calls)
		assert.Nil(t, finish.Followup.Review)
		assert.Equal(t, "Approve this change?\nCommand - kubectl scale deploy/x --replicas=5 -n demo", finish.Followup.Question)
	})
}

// pendingReviewDao is a reaskDao whose pending card already carries a review.
type pendingReviewDao struct {
	reaskDao
	config string
}

func (d *pendingReviewDao) GetConversationMessage(_, _, _ string) (ConversationMessage, error) {
	return ConversationMessage{ID: d.followup, Status: ConversationStatusWaiting, MessageConfig: &d.config}, nil
}

// The same card raised again while it is still pending keeps the review it shows; a pending card
// for another write does not lend it its review.
func TestWriteCardReviewIsKeptForTheSamePendingCard(t *testing.T) {
	shown := &WriteCardReview{Undo: "kubectl scale deploy/x --replicas=3 -n demo", Reversible: ReviewReversibleYes, PriorStateSeen: true}
	fresh := &WriteCardReview{Undo: "kubectl scale deploy/x --replicas=4 -n demo", Reversible: ReviewReversibleYes, PriorStateSeen: true}
	pendingConfig := func(key string) string {
		cfg, err := json.Marshal(followupMessageConfig(FollowupRequest{FollowupType: FollowupTypeToolConfirmation, ConfirmationKey: key, Review: shown}))
		require.NoError(t, err)
		return string(cfg)
	}

	t.Run("same write", func(t *testing.T) {
		calls, _ := stubWriteCardReview(t, fresh, nil)
		finish := raiseReaskedCard(t, &pendingReviewDao{reaskDao: reaskDao{followup: uuid.New()}, config: pendingConfig(approvedKubectlKey)}, false, nil)
		assert.Zero(t, *calls)
		assert.Equal(t, shown, finish.Followup.Review)
	})
	t.Run("another write", func(t *testing.T) {
		calls, _ := stubWriteCardReview(t, fresh, nil)
		finish := raiseReaskedCard(t, &pendingReviewDao{reaskDao: reaskDao{followup: uuid.New()}, config: pendingConfig("kubectl_execute:other")}, false, nil)
		assert.Equal(t, 1, *calls)
		assert.Equal(t, fresh, finish.Followup.Review)
	})
}

// Package tests have no database: without a limit read, every scale they run would be refused as
// unreadable. They run with no limit unless a test stubs one.
func init() {
	AccountReplicaLimit = func(*security.RequestContext, string) (int64, error) { return 0, nil }
}

// stubReplicaLimit gives each account its replica limit (absent = none) for one test, and counts the reads.
func stubReplicaLimit(t *testing.T, limits map[string]int64, err error) *int {
	t.Helper()
	reads := 0
	previous := AccountReplicaLimit
	AccountReplicaLimit = func(_ *security.RequestContext, account string) (int64, error) {
		reads++
		return limits[account], err
	}
	t.Cleanup(func() { AccountReplicaLimit = previous })
	return &reads
}

// scaleExecutor is a chat on approvalTestAccount with nothing approved yet, whose approval cards are stored.
func scaleExecutor(t *testing.T, toolName string) (*plannerExecutor, *countingWriteTool) {
	t.Helper()
	previousDao := GetConversationDao()
	SetConversationDao(&reaskDao{followup: uuid.New()})
	t.Cleanup(func() { SetConversationDao(previousDao) })
	tool := newCountingWriteTool()
	tool.NameVal = toolName
	executor, _ := approvedKubectlExecutor(tool, nil)
	executor.agentRequest.QueryConfig.ToolConfirmations = nil
	return executor, tool
}

func runScaleCall(t *testing.T, toolName, input string) (NBAgentPlannerToolActionStep, *NBAgentPlannerFinishAction, *countingWriteTool) {
	t.Helper()
	executor, tool := scaleExecutor(t, toolName)
	step, finish, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), NBAgentPlannerToolAction{ToolID: "s-1", Tool: toolName, ToolInput: input}, "")
	require.NoError(t, err)
	return step, finish, tool
}

func assertCardRaised(t *testing.T, finish *NBAgentPlannerFinishAction, tool *countingWriteTool) {
	t.Helper()
	require.NotNil(t, finish, "the approval card is raised as before")
	assert.Equal(t, ConversationStatusWaiting, finish.Status)
	assert.Zero(t, tool.runs)
}

func assertRefusedBeforeTheCard(t *testing.T, step NBAgentPlannerToolActionStep, finish *NBAgentPlannerFinishAction, tool *countingWriteTool, want ...string) {
	t.Helper()
	assert.Nil(t, finish, "no approval card")
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Zero(t, tool.runs)
	for _, w := range want {
		assert.Contains(t, step.Observation, w)
	}
}

const scaleTo50 = `{"command":"kubectl scale deploy/checkout --replicas=50 -n shop"}`

// With a limit of 10, a scale to 50 is refused before any card, naming the limit; a second try in the
// turn is told to stop. A scale to 8 raises the card as before.
func TestReplicaLimitRefusesAScalePastItBeforeTheCard(t *testing.T) {
	stubReplicaLimit(t, map[string]int64{approvalTestAccount: 10}, nil)
	executor, tool := scaleExecutor(t, "kubectl_execute")
	nameToTool := getNameToTool([]toolcore.NBTool{tool})

	step, finish, err := executor.doAction(nameToTool, NBAgentPlannerToolAction{ToolID: "s-1", Tool: "kubectl_execute", ToolInput: scaleTo50}, "")
	require.NoError(t, err)
	assertRefusedBeforeTheCard(t, step, finish, tool, "50 replicas", "replica limit of 10", "Tell the user")
	assert.NotContains(t, step.Observation, "already been refused")

	step, finish, err = executor.doAction(nameToTool, NBAgentPlannerToolAction{ToolID: "s-2", Tool: "kubectl_execute", ToolInput: `{"command":"kubectl scale deploy/checkout --replicas=11 -n shop"}`}, "")
	require.NoError(t, err)
	assertRefusedBeforeTheCard(t, step, finish, tool, "already been refused", "stop")

	_, finish, tool = runScaleCall(t, "kubectl_execute", `{"command":"kubectl scale deploy/checkout --replicas=8 -n shop"}`)
	assertCardRaised(t, finish, tool)
}

// An approval recorded before the limit was set does not carry a scale past it.
func TestReplicaLimitHoldsOverARecordedApproval(t *testing.T) {
	stubReplicaLimit(t, map[string]int64{approvalTestAccount: 10}, nil)
	claims := 0
	stubRecorder(t, func(*security.RequestContext, ApprovedWrite) ApprovedWriteClaim {
		claims++
		return ApprovedWriteClaim{}
	})
	tool := newCountingWriteTool()
	executor, action := approvedKubectlExecutor(tool, nil)
	action.ToolInput = scaleTo50
	nameToTool := getNameToTool([]toolcore.NBTool{tool})
	executor.agentRequest.QueryConfig.ToolConfirmations = map[string]string{executor.confirmationKeyOf(nameToTool, action): "yes"}

	step, finish, err := executor.doAction(nameToTool, action, "")
	require.NoError(t, err)
	assertRefusedBeforeTheCard(t, step, finish, tool, "replica limit of 10")
	assert.Zero(t, claims)
}

// No limit set: every scale behaves as today, even one whose count cannot be read.
func TestNoReplicaLimitBehavesAsToday(t *testing.T) {
	stubReplicaLimit(t, nil, nil)
	for _, input := range []string{scaleTo50, `{"command":"kubectl scale deploy/checkout --replicas=$N"}`} {
		_, finish, tool := runScaleCall(t, "kubectl_execute", input)
		assertCardRaised(t, finish, tool)
	}
}

// With a limit set, a scale whose count cannot be read is refused, and so is any scale when the limit
// itself cannot be read. A write that sets no replica count never reads the limit.
func TestReplicaLimitRefusesWhatItCannotRead(t *testing.T) {
	stubReplicaLimit(t, map[string]int64{approvalTestAccount: 10}, nil)
	step, finish, tool := runScaleCall(t, "kubectl_execute", `{"command":"kubectl scale deploy/checkout --replicas=$N"}`)
	assertRefusedBeforeTheCard(t, step, finish, tool, "replica limit of 10", "explicit count")

	reads := stubReplicaLimit(t, nil, errors.New("connection refused"))
	step, finish, tool = runScaleCall(t, "kubectl_execute", scaleTo50)
	assertRefusedBeforeTheCard(t, step, finish, tool, "could not be read")

	*reads = 0
	_, finish, tool = runScaleCall(t, "kubectl_execute", `{"command":"kubectl rollout restart deploy/checkout"}`)
	assertCardRaised(t, finish, tool)
	assert.Zero(t, *reads)
}

// The narrow capability and the prefix-less k8s.cli form, both through workflow_task_execute.
func TestReplicaLimitCoversWorkflowTasks(t *testing.T) {
	stubReplicaLimit(t, map[string]int64{approvalTestAccount: 10}, nil)
	rightsize := func(params string) string {
		return `{"task_type":"k8s.horizontal_rightsize","params":{"kind":"Deployment","namespace":"shop","name":"checkout",` + params + `}}`
	}
	for name, input := range map[string]string{
		"change_to past the limit": rightsize(`"change_to":50,"direction":"up"`),
		"change_by up":             rightsize(`"change_by":2,"direction":"up"`),
		"k8s.cli without kubectl":  `{"task_type":"k8s.cli","params":{"command":"scale deploy/checkout --replicas=50 -n shop"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			step, finish, tool := runScaleCall(t, "workflow_task_execute", input)
			assertRefusedBeforeTheCard(t, step, finish, tool, "replica limit of 10")
		})
	}
	step, _, _ := runScaleCall(t, "workflow_task_execute", rightsize(`"change_by":2,"direction":"up"`))
	assert.Contains(t, step.Observation, "change_to instead of change_by")
	for name, input := range map[string]string{
		"change_to inside the limit": rightsize(`"change_to":8,"direction":"up"`),
		"change_by down":             rightsize(`"change_by":2,"scale_up":false`),
		"another task":               `{"task_type":"core.print","params":{"message":"replicas: 50"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			_, finish, tool := runScaleCall(t, "workflow_task_execute", input)
			assertCardRaised(t, finish, tool)
		})
	}
}

// The limit is the one of the account the scale lands on (params.account_id), not the chat's.
func TestReplicaLimitIsTheLandingAccounts(t *testing.T) {
	const other = "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
	onOther := `{"task_type":"k8s.cli","params":{"account_id":"` + other + `","command":"kubectl scale deploy/checkout --replicas=50"}}`

	stubReplicaLimit(t, map[string]int64{other: 10}, nil)
	step, finish, tool := runScaleCall(t, "workflow_task_execute", onOther)
	assertRefusedBeforeTheCard(t, step, finish, tool, "replica limit of 10")

	stubReplicaLimit(t, map[string]int64{approvalTestAccount: 10}, nil)
	_, finish, tool = runScaleCall(t, "workflow_task_execute", onOther)
	assertCardRaised(t, finish, tool)
}

const helmTo50 = `{"command":"helm upgrade checkout ./chart --set replicaCount=50"}`

// targetNamingTool names a cluster on every call, as kubectl's --context does.
type targetNamingTool struct {
	countingWriteTool
	requested string
}

func (t *targetNamingTool) RequestedTarget(string) (string, error) { return t.requested, nil }

// A scale that names a cluster which does not resolve cannot have its limit checked, so it is refused
// even when its classifier called it a read; one that names none uses the conversation's own account.
func TestReplicaLimitRefusesAScaleWhoseClusterDoesNotResolve(t *testing.T) {
	reads := stubReplicaLimit(t, nil, nil)
	tool := &targetNamingTool{countingWriteTool: *newCountingWriteTool(), requested: "no-such-cluster"}
	tool.NameVal = "helm_execute"
	tool.RequestType = toolcore.ToolRequestTypeRead
	executor, _ := approvedKubectlExecutor(tool, nil)
	executor.agentRequest.QueryConfig.ToolConfirmations = nil
	step, finish, err := executor.doAction(getNameToTool([]toolcore.NBTool{tool}), NBAgentPlannerToolAction{ToolID: "s-1", Tool: "helm_execute", ToolInput: helmTo50}, "")
	require.NoError(t, err)
	assert.Nil(t, finish)
	assert.Equal(t, ToolStatusFailure, step.Status)
	assert.Contains(t, step.Observation, "could not be resolved")
	assert.Zero(t, tool.runs)
	assert.Zero(t, *reads)

	tool.requested = ""
	step, _, err = executor.doAction(getNameToTool([]toolcore.NBTool{tool}), NBAgentPlannerToolAction{ToolID: "s-2", Tool: "helm_execute", ToolInput: helmTo50}, "")
	require.NoError(t, err)
	assert.NotContains(t, step.Observation, "could not be resolved")
	assert.Equal(t, 1, *reads, "the conversation's own limit is read")
}

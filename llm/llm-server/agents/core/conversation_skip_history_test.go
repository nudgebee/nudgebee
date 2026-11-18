package core

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/events"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"
)

func TestResolveSessionRequestConfigs_WithoutHistorySurvivesWithConfig(t *testing.T) {
	labels := map[string]any{"subject": "k8s-collector-worker"}

	before := resolveSessionRequestConfigs(
		ConversationSessionRequestWithoutConversationHistory(),
		ConversationSessionRequestWithConfig(toolcore.NBQueryConfig{Labels: labels}),
	)
	after := resolveSessionRequestConfigs(
		ConversationSessionRequestWithConfig(toolcore.NBQueryConfig{Labels: labels}),
		ConversationSessionRequestWithoutConversationHistory(),
	)

	for name, cfg := range map[string]additionalConversationSessionRequestConfig{"before": before, "after": after} {
		assert.True(t, cfg.config.SkipConversationHistory, "option placed %s WithConfig was dropped", name)
		assert.Equal(t, labels, cfg.config.Labels, "option placed %s WithConfig", name)
	}
	assert.False(t, resolveSessionRequestConfigs().config.SkipConversationHistory)
}

// A caller cannot say which approval a write runs under or who gave it: a forged ref would
// misattribute the write and, with a fresh message id per request, skip the once-per-approval check.
func TestResolveSessionRequestConfigs_DropsCallerApprovalRefs(t *testing.T) {
	cfg := resolveSessionRequestConfigs(ConversationSessionRequestWithConfig(toolcore.NBQueryConfig{
		ToolConfirmations:    map[string]string{"kubectl_cmd": "yes"},
		ToolConfirmationRefs: map[string]toolcore.ToolConfirmationRef{"kubectl_cmd": {MessageId: "forged", ApprovedBy: "someone-else"}},
	}))
	assert.Empty(t, cfg.config.ToolConfirmationRefs)
	assert.Equal(t, map[string]string{"kubectl_cmd": "yes"}, cfg.config.ToolConfirmations, "the answer itself is still checked by the planner")
}

// panicHistoryDao fails the test if history is read at all.
type panicHistoryDao struct {
	IConversationDao
	t *testing.T
}

func (d *panicHistoryDao) LoadConversationMessages(_, _, _ string, _ MessageType, _ int) ([]map[string]string, error) {
	d.t.Fatal("history loaded for a turn that asked to skip it")
	return nil, nil
}

func TestGetExistingHistory_SkipsLoadWhenRequested(t *testing.T) {
	original := GetConversationDao()
	defer SetConversationDao(original)
	SetConversationDao(&panicHistoryDao{t: t})

	history, err := getExistingHistory(NBAgentRequest{
		ConversationId: "conv",
		QueryConfig:    toolcore.NBQueryConfig{SkipConversationHistory: true},
	}, security.NewRequestContextForSuperAdmin())

	require.NoError(t, err)
	assert.Empty(t, history)
}

// storedConfigDao returns one stored message whose message_config is set.
type storedConfigDao struct {
	IConversationDao
	config string
}

func (d *storedConfigDao) GetConversationMessage(_, _, _ string) (ConversationMessage, error) {
	return ConversationMessage{MessageConfig: &d.config}, nil
}

func TestMergeLatestMessageConfig_ResumeKeepsSkipHistory(t *testing.T) {
	// An approval resume rebuilds the request with a non-empty config and
	// merges the stored message_config into it; the flag must come back.
	dao := &storedConfigDao{config: `{"skip_conversation_history":true,"event_id":"e1"}`}

	merged := mergeLatestMessageConfig(dao, "m", "a", "c",
		toolcore.NBQueryConfig{Namespace: "nudgebee"}, security.NewRequestContextForSuperAdmin().GetLogger(), "test")

	assert.True(t, merged.SkipConversationHistory)
	assert.Equal(t, "nudgebee", merged.Namespace)
}

// historyRowsDao returns fixed history rows, newest first, like the real query.
type historyRowsDao struct {
	IConversationDao
	rows []map[string]string
}

func (d *historyRowsDao) LoadConversationMessages(_, _, _ string, _ MessageType, _ int) ([]map[string]string, error) {
	out := make([]map[string]string, len(d.rows))
	for i, r := range d.rows {
		out[len(d.rows)-1-i] = r
	}
	return out, nil
}

// This turn's approval exchange must not be replayed as history: it changed
// the opening human message after every approval and lost its prompt cache
// (#40085). Earlier turns' approvals and this turn's other followups stay.
func TestGetExistingHistory_SkipsThisTurnsApproval(t *testing.T) {
	original := GetConversationDao()
	defer SetConversationDao(original)
	const approval = `{"followupType":"tool_confirmation","toolName":"kubectl"}`
	SetConversationDao(&historyRowsDao{rows: []map[string]string{ // oldest first
		{"id": "g0", "role": "human", "message_type": "generation", "content": "earlier question", "response": "earlier answer"},
		{"id": "f0", "role": "ai", "message_type": "followup", "content": "Approve restart in an earlier turn?", "response": "yes", "message_config": approval},
		{"id": "g1", "role": "human", "message_type": "generation", "content": "why is vmsingle restarting? fix it"},
		{"id": "f1", "role": "ai", "message_type": "followup", "content": "Approve rollout restart of vmsingle?", "response": "yes", "message_config": approval},
		{"id": "f2", "role": "ai", "message_type": "followup", "content": "Which namespace?", "response": "monitoring", "message_config": `{"followupType":"text"}`},
	}})

	history, err := getExistingHistory(NBAgentRequest{ConversationId: "conv", MessageId: "g1"}, security.NewRequestContextForSuperAdmin())
	require.NoError(t, err)

	var texts []string
	for _, f := range history {
		msgs, err := f.FormatMessages(map[string]any{})
		require.NoError(t, err)
		for _, m := range msgs {
			texts = append(texts, m.GetContent())
		}
	}
	assert.Equal(t, []string{
		"earlier question", "earlier answer",
		"Approve restart in an earlier turn?", "yes",
		"Which namespace?", "monitoring",
	}, texts)
}

func TestFollowupTypeOf(t *testing.T) {
	assert.Equal(t, FollowupTypeToolConfirmation, followupTypeOf(`{"followupType":"tool_confirmation"}`))
	assert.Equal(t, FollowupType(""), followupTypeOf(""))
	assert.Equal(t, FollowupType(""), followupTypeOf("not json"))
}

func TestInheritableMessageConfig_NewMessageDropsApprovals(t *testing.T) {
	// A "yes" given in one message must not run a different change in a later
	// one; the cluster the person picked still carries over.
	prev := toolcore.NBQueryConfig{
		ToolConfigs:             map[string]string{"kubectl_execute": "c1"},
		ToolConfirmations:       map[string]string{"kubectl_execute": "yes"},
		SkipConversationHistory: true,
		ReadOnlyRun:             true,
		StrictReadOnly:          true,
		RemediationPlanTurn:     "auto",
		InvestigationRunId:      "run-1",
		PreviousConversationId:  "conv-0",
	}

	var next toolcore.NBQueryConfig
	next.MergeFrom(inheritableMessageConfig(prev))

	assert.Equal(t, map[string]string{"kubectl_execute": "c1"}, next.ToolConfigs)
	assert.Empty(t, next.ToolConfirmations)
	assert.False(t, next.SkipConversationHistory)
	assert.False(t, next.ReadOnlyRun)
	assert.False(t, next.StrictReadOnly, "a person's next turn is not the follow-up check")
	assert.Empty(t, next.RemediationPlanTurn, "a person's next turn is not the planning turn")
	assert.Empty(t, next.InvestigationRunId, "a person's next turn is not a stage of the run")
	assert.Empty(t, next.PreviousConversationId, "only the run's own stage turns link the archived conversation")
	assert.Equal(t, "yes", prev.ToolConfirmations["kubectl_execute"], "the stored message keeps its own approvals")
}

func TestMergeLatestMessageConfig_ResumeKeepsApprovals(t *testing.T) {
	// Answering a second approval in the same request resumes that message:
	// the first approval, saved on it, must still be there.
	dao := &storedConfigDao{config: `{"tool_confirmations":{"kubectl_execute":"yes"}}`}

	merged := mergeLatestMessageConfig(dao, "m", "a", "c",
		toolcore.NBQueryConfig{ToolConfirmations: map[string]string{"helm_execute": "yes"}},
		security.NewRequestContextForSuperAdmin().GetLogger(), "test")

	assert.Equal(t, map[string]string{"kubectl_execute": "yes", "helm_execute": "yes"}, merged.ToolConfirmations)
}

func TestResolveSessionRequestConfigs_TitleOption(t *testing.T) {
	assert.Equal(t, "Event details - x", resolveSessionRequestConfigs(ConversationSessionRequestWithTitle("Event details - x")).title)
	assert.Empty(t, resolveSessionRequestConfigs().title)
}

// In an alert's conversation with the remediation loop on (or its flag unread) a caller cannot send an approval with
// the request: the "yes" counts only as the answer to its follow-up. Other conversations, and the loop off, are as
// before.
func TestDropCallerApprovalsInAlertChat(t *testing.T) {
	orig := events.RemediationLoopRead
	t.Cleanup(func() { events.RemediationLoopRead = orig })
	ctx := security.NewRequestContextForSuperAdmin()
	approvals := func() *toolcore.NBQueryConfig {
		return &toolcore.NBQueryConfig{ToolConfirmations: map[string]string{"kubectl_execute": "yes"}}
	}
	for _, tc := range []struct {
		name    string
		session string
		on      bool
		err     error
		dropped bool
	}{
		{"alert, loop on", "event-fp-1", true, nil, true},
		{"alert, flag unread", "event-fp-1", false, errors.New("tenant not found"), true},
		{"alert, loop off", "event-fp-1", false, nil, false},
		{"another chat", "chat-1", true, nil, false},
	} {
		events.RemediationLoopRead = func(string) (bool, error) { return tc.on, tc.err }
		cfg := approvals()
		dropCallerApprovalsInAlertChat(ctx, "acc", tc.session, cfg)
		assert.Equal(t, tc.dropped, cfg.ToolConfirmations == nil, tc.name)
	}
}

// windowedHistoryDao returns at most k of its rows, newest first, like the
// real query's ORDER BY created_at DESC LIMIT k.
type windowedHistoryDao struct {
	IConversationDao
	rows []map[string]string // oldest first
}

func (d *windowedHistoryDao) LoadConversationMessages(_, _, _ string, _ MessageType, k int) ([]map[string]string, error) {
	out := []map[string]string{}
	for i := len(d.rows) - 1; i >= 0 && len(out) < k; i-- {
		out = append(out, d.rows[i])
	}
	return out, nil
}

// A history longer than the window says earlier messages were left out, and
// still shows only the window (#40199); one that fits gets no note.
func TestGetExistingHistory_MarksOmittedEarlierMessages(t *testing.T) {
	original := GetConversationDao()
	defer SetConversationDao(original)
	prevWindow := config.Config.ConversationHistoryWindowSize
	defer func() { config.Config.ConversationHistoryWindowSize = prevWindow }()
	config.Config.ConversationHistoryWindowSize = 2

	contents := func(rows []map[string]string) []string {
		SetConversationDao(&windowedHistoryDao{rows: rows})
		history, err := getExistingHistory(NBAgentRequest{ConversationId: "conv", MessageId: "current"}, security.NewRequestContextForSuperAdmin())
		require.NoError(t, err)
		var texts []string
		for _, f := range history {
			msgs, err := f.FormatMessages(map[string]any{})
			require.NoError(t, err)
			for _, m := range msgs {
				texts = append(texts, m.GetContent())
			}
		}
		return texts
	}
	turn := func(id string) map[string]string {
		return map[string]string{"id": id, "role": "human", "message_type": "generation", "content": id + "?", "response": id + "!"}
	}

	assert.Equal(t, []string{olderHistoryOmittedNote, "t2?", "t2!", "t3?", "t3!"},
		contents([]map[string]string{turn("t1"), turn("t2"), turn("t3")}))
	assert.Equal(t, []string{"t2?", "t2!", "t3?", "t3!"},
		contents([]map[string]string{turn("t2"), turn("t3")}))
}

// userChatTurnDao serves one turn on an existing conversation and records what the turn writes.
type userChatTurnDao struct {
	IConversationDao
	conversation Conversation
	// latestConfig is the previous message's stored message_config.
	latestConfig string
	// failMessageRead fails the agent run before it starts (its termination check reads the message).
	failMessageRead bool

	savedID        uuid.UUID
	savedConfig    string
	metadataWrites []metadataWrite
	finalStatus    ConversationStatus
}

type metadataWrite struct {
	id       string
	metadata map[string]any
}

func (d *userChatTurnDao) GetConversation(string) (Conversation, error) { return d.conversation, nil }

func (d *userChatTurnDao) LoadConversationMessages(_, _, _ string, _ MessageType, _ int) ([]map[string]string, error) {
	return nil, nil
}

func (d *userChatTurnDao) GetLatestMessageConfig(string) (string, error) { return d.latestConfig, nil }

func (d *userChatTurnDao) SaveConversationMessage(_, _, _, _ string, _ MessageRole, _ MessageType, _, _, _ string, _ uuid.UUID, messageConfig any, _, _, _ string, _ ConversationStatus) (uuid.UUID, error) {
	b, err := common.MarshalJson(messageConfig)
	if err != nil {
		return uuid.Nil, err
	}
	d.savedID, d.savedConfig = uuid.New(), string(b)
	return d.savedID, nil
}

func (d *userChatTurnDao) UpdateConversationMessageMetadata(id string, metadata map[string]any) error {
	d.metadataWrites = append(d.metadataWrites, metadataWrite{id: id, metadata: metadata})
	return nil
}

func (d *userChatTurnDao) UpdateConversationStatus(string, ConversationStatus) error { return nil }

func (d *userChatTurnDao) GetConversationMessage(id, _, _ string) (ConversationMessage, error) {
	if d.failMessageRead {
		return ConversationMessage{}, errors.New("message read failed")
	}
	return ConversationMessage{ID: uuid.MustParse(id), Status: ConversationStatusInProgress}, nil
}

func (d *userChatTurnDao) UpdateConversationMessage(_, _ string, status ConversationStatus) error {
	d.finalStatus = status
	return nil
}

// FinalizeConversationMessage is the save-back with queued messages on.
func (d *userChatTurnDao) FinalizeConversationMessage(_, _, _ string, status ConversationStatus) (bool, error) {
	d.finalStatus = status
	return true, nil
}

// ClaimNextQueuedMessage: nothing is queued.
func (d *userChatTurnDao) ClaimNextQueuedMessage(context.Context, string) (*ConversationMessage, error) {
	return nil, nil
}

// ListRunToolCallsByMessage: the turn started no automation run.
func (d *userChatTurnDao) ListRunToolCallsByMessage(string, []string, string) ([]ToolCallTrace, error) {
	return nil, nil
}

func userChatTurnConversation() Conversation {
	provider, model := "openai", "gpt-test"
	return Conversation{ID: uuid.New(), AccountID: uuid.New(), SessionID: "chat-session", Status: ConversationStatusCompleted, LlmProvider: &provider, LlmModel: &model}
}

// onlyNamesAnAgent is a message that only names an agent: it is answered without running the agent, so the turn
// completes without a model.
const onlyNamesAnAgent = "@nubi"

// runUserChatTurn runs one turn through HandleConversationSessionRequest on dao's conversation.
func runUserChatTurn(t *testing.T, dao *userChatTurnDao, query string, opts ...ConversationSessionRequestConfig) (NBAgentResponse, error) {
	t.Helper()
	original := PeekConversationDao()
	t.Cleanup(func() { SetConversationDao(original) })
	SetConversationDao(dao)
	// Named as the plain-LLM agent, the turn starts none of the background model work (acknowledgment, context
	// extraction, grading, answer evaluation) this fake has nothing to serve.
	agent := &resumeTestAgent{name: llmruntime.ToolLlm}
	opts = append([]ConversationSessionRequestConfig{ConversationSessionRequestWithConversationId(uuid.NullUUID{UUID: dao.conversation.ID, Valid: true})}, opts...)
	return HandleConversationSessionRequest(security.NewRequestContextForSuperAdmin(), agent, uuid.NewString(), dao.conversation.AccountID.String(), dao.conversation.SessionID, query, opts...)
}

func withAfterAnswerSaved(t *testing.T, hook func(*security.RequestContext, NBAgentRequest)) {
	t.Helper()
	original := AfterAnswerSaved
	t.Cleanup(func() { AfterAnswerSaved = original })
	AfterAnswerSaved = hook
}

// A person's chat message is marked on its row's metadata, never in its config, and its completed turn is announced
// once, with that message.
func TestUserChatTurn_MarkedOnTheRowAndAnnounced(t *testing.T) {
	var announced []NBAgentRequest
	withAfterAnswerSaved(t, func(_ *security.RequestContext, r NBAgentRequest) { announced = append(announced, r) })
	dao := &userChatTurnDao{conversation: userChatTurnConversation()}

	resp, err := runUserChatTurn(t, dao, onlyNamesAnAgent, ConversationSessionRequestWithUserChatOrigin(true))
	require.NoError(t, err)
	assert.Equal(t, ConversationStatusCompleted, resp.Status)
	assert.Equal(t, ConversationStatusCompleted, dao.finalStatus)

	require.Len(t, dao.metadataWrites, 1)
	assert.Equal(t, metadataWrite{id: dao.savedID.String(), metadata: map[string]any{"origin": MessageOriginUserChat}}, dao.metadataWrites[0])
	assert.NotContains(t, dao.savedConfig, MessageOriginUserChat, "never in message_config, which later turns inherit")

	require.Len(t, announced, 1)
	assert.Equal(t, dao.savedID.String(), announced[0].MessageId)
	assert.Equal(t, dao.conversation.ID.String(), announced[0].ConversationId)
	assert.Equal(t, dao.conversation.AccountID.String(), announced[0].AccountId)
	assert.Equal(t, dao.conversation.SessionID, announced[0].SessionId)
}

// A later turn that is not a person's message (an investigation stage, a planning turn, a follow-up check) inherits
// the marked turn's config but not its mark. Both turns are announced: the hook tells them apart by the row.
func TestUserChatTurn_LaterInternalTurnIsNotMarked(t *testing.T) {
	announced := 0
	withAfterAnswerSaved(t, func(*security.RequestContext, NBAgentRequest) { announced++ })
	conversation := userChatTurnConversation()

	person := &userChatTurnDao{conversation: conversation}
	_, err := runUserChatTurn(t, person, onlyNamesAnAgent, ConversationSessionRequestWithUserChatOrigin(true),
		ConversationSessionRequestWithConfig(toolcore.NBQueryConfig{ToolConfigs: map[string]string{"kubectl_execute": "cluster-1"}}))
	require.NoError(t, err)
	require.Len(t, person.metadataWrites, 1)

	internal := &userChatTurnDao{conversation: conversation, latestConfig: person.savedConfig}
	_, err = runUserChatTurn(t, internal, onlyNamesAnAgent)
	require.NoError(t, err)
	assert.Contains(t, internal.savedConfig, "cluster-1", "the config carried over")
	assert.Empty(t, internal.metadataWrites, "the mark did not")
	assert.Equal(t, 2, announced)
}

// A turn that fails is not announced: only a saved, completed answer is. Its message is still a person's.
func TestUserChatTurn_FailedTurnIsNotAnnounced(t *testing.T) {
	announced := 0
	withAfterAnswerSaved(t, func(*security.RequestContext, NBAgentRequest) { announced++ })
	dao := &userChatTurnDao{conversation: userChatTurnConversation(), failMessageRead: true}

	_, err := runUserChatTurn(t, dao, "why is checkout failing?", ConversationSessionRequestWithUserChatOrigin(true))
	require.Error(t, err)
	assert.Equal(t, ConversationStatusFailed, dao.finalStatus)
	assert.Len(t, dao.metadataWrites, 1)
	assert.Zero(t, announced)
}

// A panicking hook leaves the turn completed and answered.
func TestUserChatTurn_PanickingHookDoesNotBreakTheTurn(t *testing.T) {
	withAfterAnswerSaved(t, func(*security.RequestContext, NBAgentRequest) { panic("hook bug") })
	dao := &userChatTurnDao{conversation: userChatTurnConversation()}

	resp, err := runUserChatTurn(t, dao, onlyNamesAnAgent, ConversationSessionRequestWithUserChatOrigin(true))
	require.NoError(t, err)
	assert.Equal(t, ConversationStatusCompleted, resp.Status)
	assert.NotEmpty(t, resp.Response)
	assert.Equal(t, ConversationStatusCompleted, dao.finalStatus)
}

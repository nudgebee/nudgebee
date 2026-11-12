package core

import (
	"testing"

	"nudgebee/llm/common"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

// followupSyncDao captures what the update-in-place branch of
// syncAgentFollowupMessage writes, and reports one active followup for any agent.
type followupSyncDao struct {
	IConversationDao
	followupMessageID uuid.UUID
	gotRequest        FollowupRequest
	updateCalls       int
}

func (d *followupSyncDao) ListConversationAgents(_, agentId string) ([]ConversationAgent, error) {
	return []ConversationAgent{{
		ID:                uuid.MustParse(agentId),
		FollowupMessageID: d.followupMessageID,
		Status:            AgentExecutionStatusWaiting,
	}}, nil
}

func (d *followupSyncDao) GetConversationMessage(_, _, _ string) (ConversationMessage, error) {
	return ConversationMessage{ID: d.followupMessageID, Status: ConversationStatusWaiting}, nil
}

func (d *followupSyncDao) UpdateConversationMessageFollowupConfig(_ string, followupRequest FollowupRequest) error {
	d.gotRequest = followupRequest
	d.updateCalls++
	return nil
}

// The agent-level followup sync runs after the planner has already stored the
// confirmation followup's config, so it overwrites it. It must hand the DAO the
// whole request — dropping confirmationKey records a per-action approval under
// the bare tool name, and the approved apply then dies on the "config not
// resolved" fail-fast gate instead of executing.
func TestSyncAgentFollowupMessage_PreservesConfirmationKey(t *testing.T) {
	agentID := uuid.New()
	// Injected, not swapped into the package-global: SetConversationDao races
	// with fire-and-forget goroutines other tests in this package leave running.
	dao := &followupSyncDao{followupMessageID: uuid.New()}

	followUpRequest := FollowupRequest{
		Question:        "Apply this change via a direct deployment change?",
		FollowupType:    FollowupTypeToolConfirmation,
		FollowupOptions: []string{"yes", "no"},
		AgentName:       "finops",
		AgentId:         agentID,
		ToolName:        "recommendation_apply",
		ToolId:          "recommendation_apply-5e619698",
		ConfirmationKey: "recommendation_apply:0fa70de8d221",
	}

	syncAgentFollowupMessage(
		security.NewRequestContextForSuperAdmin(),
		dao,
		NBAgentRequest{AccountId: "acct-1", ConversationId: "conv-1", MessageId: "msg-1"},
		"finops",
		followUpRequest,
		agentID,
	)

	assert.Equal(t, 1, dao.updateCalls, "the active followup must be updated in place, not duplicated")
	assert.Equal(t, followUpRequest, dao.gotRequest,
		"the update path must hand the DAO the whole request so no field is dropped")

	// What the DAO then stores from it — the config the create path also writes.
	assert.Equal(t, "recommendation_apply:0fa70de8d221", followupMessageConfig(dao.gotRequest)["confirmationKey"])
}

// nestedFollowupDao keeps agents and followup messages in memory so a question
// can be raised by a sub-agent, passed up to its parent, and answered.
type nestedFollowupDao struct {
	IConversationDao
	agents          map[uuid.UUID]*ConversationAgent
	messages        map[uuid.UUID]*ConversationMessage
	answeredToolIds []string
}

func (d *nestedFollowupDao) ListConversationAgents(_, agentId string) ([]ConversationAgent, error) {
	if a, ok := d.agents[uuid.MustParse(agentId)]; ok {
		return []ConversationAgent{*a}, nil
	}
	return nil, nil
}

func (d *nestedFollowupDao) GetConversationMessage(id, _, _ string) (ConversationMessage, error) {
	return *d.messages[uuid.MustParse(id)], nil
}

func (d *nestedFollowupDao) SaveConversationMessage(id, _, _, _ string, _ MessageRole, _ MessageType, message, _, _ string, agentId uuid.UUID, messageConfig any, _, _, _ string, status ConversationStatus) (uuid.UUID, error) {
	cfg, err := common.MarshalJson(messageConfig)
	if err != nil {
		return uuid.Nil, err
	}
	config := string(cfg)
	messageId := uuid.MustParse(id)
	d.messages[messageId] = &ConversationMessage{ID: messageId, Message: message, ParentAgentID: agentId, MessageConfig: &config, Status: status}
	return messageId, nil
}

func (d *nestedFollowupDao) UpdateConversationMessage(id, response string, status ConversationStatus) error {
	if m, ok := d.messages[uuid.MustParse(id)]; ok {
		m.Response, m.Status = response, status
	}
	return nil
}

func (d *nestedFollowupDao) UpdateConversationAgentWithFollowup(agentId, followupMessageId string) error {
	a := d.agents[uuid.MustParse(agentId)]
	a.FollowupMessageID, a.Status = uuid.MustParse(followupMessageId), AgentExecutionStatusWaiting
	return nil
}

func (d *nestedFollowupDao) GetConversationAgentParentAgentIdAndPreviousState(agentId string) (string, string) {
	return d.agents[uuid.MustParse(agentId)].ParentAgentID.String(), ""
}

func (d *nestedFollowupDao) UpdateConversationMessageFollowupConfig(id string, followupRequest FollowupRequest) error {
	cfg, err := common.MarshalJson(followupMessageConfig(followupRequest))
	if err != nil {
		return err
	}
	config := string(cfg)
	d.messages[uuid.MustParse(id)].MessageConfig = &config
	return nil
}

func (d *nestedFollowupDao) UpdateConversationToolResponse(toolId, _, _, _, _ string, _ toolcore.NBToolResponseStatus) error {
	d.answeredToolIds = append(d.answeredToolIds, toolId)
	return nil
}

func (d *nestedFollowupDao) UpdateConversationAgentResponse(string, string, AgentExecutionStatus, string, string, string, string) error {
	return nil
}

// A sub-agent (tickets_v2) asks the user to pick a repository; the question
// passes up to the orchestrator that called it. The answer must be recorded as
// the result of the sub-agent's own ask_clarification call — whichever agent
// the answer is sent to. Recorded on the orchestrator's tickets_v2 call
// instead, the orchestrator reads the bare answer as the sub-agent's result,
// never sees the created ticket, and calls the sub-agent again, which asks the
// same questions a second time (#33492).
func TestSyncAgentFollowupMessage_SubAgentQuestionKeepsItsToolCall(t *testing.T) {
	for _, answeredVia := range []string{"sub-agent", "parent"} {
		t.Run(answeredVia, func(t *testing.T) {
			accountId, messageId := uuid.New(), uuid.New()
			parentId, childId := uuid.New(), uuid.New()
			dao := &nestedFollowupDao{
				agents: map[uuid.UUID]*ConversationAgent{
					parentId: {ID: parentId, ParentAgentID: parentId, AccountID: accountId, MessageID: messageId, Status: AgentExecutionStatusInProgress},
					childId:  {ID: childId, ParentAgentID: parentId, AccountID: accountId, MessageID: messageId, Status: AgentExecutionStatusInProgress},
				},
				messages: map[uuid.UUID]*ConversationMessage{},
			}
			// HandleFollowupResponse reads the package-global DAO.
			previousDao := GetConversationDao()
			SetConversationDao(dao)
			t.Cleanup(func() { SetConversationDao(previousDao) })
			ctx := security.NewRequestContextForTenantAccountAdmin(uuid.NewString(), uuid.NewString(), []string{accountId.String()})

			question := FollowupRequest{
				Question:        "Please select the GitHub repository for creating the ticket.",
				FollowupType:    FollowupTypeSingleSelect,
				FollowupOptions: []string{"nudgebee/nudgebee-enterprise", "nudgebee/docs"},
				ToolName:        "ask_clarification",
			}
			// The sub-agent pauses on its own ask_clarification call.
			childFollowup := question
			childFollowup.AgentId, childFollowup.AgentName, childFollowup.ToolId = childId, "tickets_v2", "ask_clarification-1"
			syncAgentFollowupMessage(ctx, dao,
				NBAgentRequest{AccountId: accountId.String(), MessageId: messageId.String(), AgentId: childId.String(), ParentAgentId: parentId.String()},
				"tickets_v2", childFollowup, childId)
			// The parent gets the pause back with its own tickets_v2 call id and its own agent id.
			parentFollowup := question
			parentFollowup.AgentId, parentFollowup.AgentName, parentFollowup.ToolId = parentId, "orchestrator", "tickets_v2-1"
			syncAgentFollowupMessage(ctx, dao,
				NBAgentRequest{AccountId: accountId.String(), MessageId: messageId.String(), AgentId: parentId.String(), ParentAgentId: parentId.String()},
				"orchestrator", parentFollowup, childId)

			answeredAgent := childId
			if answeredVia == "parent" {
				answeredAgent = parentId
			}
			_, err := HandleFollowupResponse(ctx, NBAgentRequest{AccountId: accountId.String(), MessageId: messageId.String(), AgentId: answeredAgent.String(), Query: "nudgebee/nudgebee-enterprise"})
			assert.NoError(t, err)

			assert.Len(t, dao.messages, 1, "the question is saved once")
			assert.Equal(t, []string{"ask_clarification-1"}, dao.answeredToolIds,
				"the answer is the result of the sub-agent's ask_clarification call, not of the parent's tickets_v2 call")
		})
	}
}

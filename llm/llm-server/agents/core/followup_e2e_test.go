//go:build e2e

package core

import (
	"nudgebee/llm/security"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

func TestFollowupFollowupOnMultipleResources(t *testing.T) {
	RequireEnv(t, "TEST_ACCOUNT", "TEST_USER")
	sc := security.NewRequestContextForSuperAdmin()

	testCases :=
		[]struct {
			SessionId         string
			Query             string
			AccountId         string
			UserId            string
			FollowupQuery     string
			AdditionalContext string
		}{
			{
				SessionId:         "ut-followup-chain-1",
				AccountId:         os.Getenv("TEST_ACCOUNT"),
				UserId:            os.Getenv("TEST_USER"),
				Query:             "show me logs of services-server",
				FollowupQuery:     "namespace: nudgebee",
				AdditionalContext: "",
			},
		}

	llmAgent := ClarificationAgent{}
	for _, tc := range testCases {
		err := DeleteConversationBySession(tc.SessionId, tc.AccountId, tc.UserId)
		assert.Nil(t, err)

		resp, err := HandleConversationSessionRequest(sc, llmAgent, tc.UserId, tc.AccountId, tc.SessionId, tc.Query)
		assert.Nil(t, err)

		// check response
		assert.Equal(t, llmAgent.GetName(), resp.AgentName)
		assert.Equal(t, ConversationStatusWaiting, resp.Status)

		// based on response return followup response and wait for processing
		messageId, err := uuid.Parse(resp.MessageId)
		assert.Nil(t, err)

		agentId, err := uuid.Parse(resp.AgentId)
		assert.Nil(t, err)

		resp, err = HandleConversationSessionRequest(sc, llmAgent, tc.UserId, tc.AccountId, tc.SessionId, tc.FollowupQuery, ConversationSessionRequestWithMessageId(uuid.NullUUID{
			UUID:  messageId,
			Valid: true,
		}), ConversationSessionRequestWithAgentId(uuid.NullUUID{
			UUID:  agentId,
			Valid: true,
		}))

		assert.Nil(t, err)
		assert.Equal(t, ConversationStatusCompleted, resp.Status)

		// review refiend question

		// review ui how it looks

	}
}

// An automation's AI step has nobody who could answer a question, so it must
// not finish WAITING: the step used to sit there until the unattended expiry
// ended the whole automation and skipped its later steps (#43047). The same
// request from a person still asks.
func TestAutomationStepDoesNotWaitForAnAnswer(t *testing.T) {
	RequireEnv(t, "TEST_ACCOUNT", "TEST_USER", "TEST_TENANT")
	account, user, tenant := os.Getenv("TEST_ACCOUNT"), os.Getenv("TEST_USER"), os.Getenv("TEST_TENANT")
	agent := ClarificationAgent{}
	// No namespace is given, so a person is asked which one they meant.
	const query = "show me logs of services-server"

	t.Run("an automation is not asked", func(t *testing.T) {
		// How an automation's run is built: admin authority, system user.
		sc := security.NewRequestContextForTenantAccountAdmin(tenant, security.GetSystemUserId(), []string{account})
		resp, err := HandleConversationSessionRequest(sc, agent, security.GetSystemUserId(), account,
			"ut-43047-automation-"+uuid.NewString(), query,
			ConversationSessionRequestWithSource(ConversationSourceAutomation))
		assert.Nil(t, err)
		t.Logf("automation: status=%s question=%q response=%.700s", resp.Status, resp.FollowupRequest.Question, strings.Join(resp.Response, " | "))
		assert.NotEqual(t, ConversationStatusWaiting, resp.Status,
			"an automation step cannot be answered, so it must end instead of waiting")
	})

	t.Run("a person is still asked", func(t *testing.T) {
		sc := security.NewRequestContextForSuperAdmin()
		resp, err := HandleConversationSessionRequest(sc, agent, user, account,
			"ut-43047-chat-"+uuid.NewString(), query)
		assert.Nil(t, err)
		t.Logf("chat: status=%s question=%q response=%.700s", resp.Status, resp.FollowupRequest.Question, strings.Join(resp.Response, " | "))
		assert.Equal(t, ConversationStatusWaiting, resp.Status, "a person is still asked which namespace")
	})
}

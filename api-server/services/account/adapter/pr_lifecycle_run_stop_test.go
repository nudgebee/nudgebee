package adapter

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"nudgebee/services/config"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type stopCall struct {
	Action struct {
		Name string `json:"name"`
	} `json:"action"`
	Input struct {
		Request struct {
			AccountID      string `json:"account_id"`
			ConversationID string `json:"conversation_id"`
		} `json:"request"`
	} `json:"input"`
}

// stubChatStop serves /v1/completions/chat_stop, answering with status, and
// records every call it gets.
func stubChatStop(t *testing.T, status *atomic.Int32) *[]stopCall {
	t.Helper()
	var calls []stopCall
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/completions/chat_stop", r.URL.Path)
		var call stopCall
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&call))
		calls = append(calls, call)
		w.WriteHeader(int(status.Load()))
		_, _ = w.Write([]byte(`{"data":{}}`))
	}))
	t.Cleanup(server.Close)
	old := config.Config.LLMServerEndpoint
	config.Config.LLMServerEndpoint = server.URL
	t.Cleanup(func() { config.Config.LLMServerEndpoint = old })
	return &calls
}

func newTestStopper() *followupRunStopper {
	tenantCtx := security.NewRequestContext(context.Background(), &security.SecurityContext{}, slog.Default(), nil, nil)
	return &followupRunStopper{tenantCtx: tenantCtx, accountID: "acct-1", logKey: "pr_url", logID: "https://example.com/o/r/pull/1"}
}

func TestFollowupRunStopper_StopsTheConversationOnce(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	calls := stubChatStop(t, &status)
	s := newTestStopper()

	s.stop()
	assert.Empty(t, *calls, "nothing is stopped before the run has submitted a conversation")

	s.setConversation("conv-1")
	s.stop()
	s.stop()
	require.Len(t, *calls, 1, "a later heartbeat does not stop the same conversation again")
	assert.Equal(t, "chat_stop", (*calls)[0].Action.Name)
	assert.Equal(t, "acct-1", (*calls)[0].Input.Request.AccountID)
	assert.Equal(t, "conv-1", (*calls)[0].Input.Request.ConversationID)
}

func TestFollowupRunStopper_RetriesAfterAFailedStop(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusInternalServerError)
	calls := stubChatStop(t, &status)
	s := newTestStopper()
	s.setConversation("conv-1")

	s.stop()
	status.Store(http.StatusOK)
	s.stop()
	s.stop()
	assert.Len(t, *calls, 2, "a stop llm-server refused is tried again on the next heartbeat, then not again")
}

func TestFollowupRunStopper_DoesNothingOnceTheRunHasItsAnswer(t *testing.T) {
	var status atomic.Int32
	status.Store(http.StatusOK)
	calls := stubChatStop(t, &status)
	s := newTestStopper()
	s.setConversation("conv-1")

	s.finish()
	s.stop()
	assert.Empty(t, *calls, "a finished conversation is not relabelled TERMINATED by a late heartbeat")
}

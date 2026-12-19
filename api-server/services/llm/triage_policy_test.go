package llm

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var policyFacts = TriagePolicyAlertFacts{Title: "Host unreachable on db-02", SubjectName: "db-02", Description: "see /runbook"}

// policyServer answers every request with handler and counts the requests.
func policyServer(t *testing.T, handler http.HandlerFunc) *int32 {
	t.Helper()
	var calls int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&calls, 1)
		handler(w, r)
	}))
	t.Cleanup(server.Close)
	prev := config.Config.LLMServerEndpoint
	config.Config.LLMServerEndpoint = server.URL
	t.Cleanup(func() { config.Config.LLMServerEndpoint = prev })
	return &calls
}

func policySC() *security.RequestContext {
	return security.NewRequestContext(context.Background(), &security.SecurityContext{}, slog.Default(), nil, nil)
}

func TestCheckTriagePolicy_SendsOneSynchronousTurnAndReadsTheReply(t *testing.T) {
	var got struct {
		Action struct {
			Name string `json:"name"`
		} `json:"action"`
		Input struct {
			Request map[string]any `json:"request"`
		} `json:"input"`
	}
	userHeader := ""
	calls := policyServer(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/v1/completions/chat", r.URL.Path)
		userHeader = r.Header.Get("x-user-id")
		require.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		decision, _ := json.Marshal(TriagePolicyResult{Status: "ok", Applies: true, Level: "P0", QuotedLine: "db-* down is Critical", PolicyVersion: "v1"})
		_ = json.NewEncoder(w).Encode(llmApiResponse{Data: &llmAgentResponse{
			ConversationId: "conv-1", Status: "COMPLETED", Response: []string{string(decision)},
		}})
	})

	res, err := CheckTriagePolicy(policySC(), "acct", "user-1", policyFacts, 5*time.Second)
	require.NoError(t, err)
	assert.Equal(t, TriagePolicyResult{Status: "ok", Applies: true, Level: "P0", QuotedLine: "db-* down is Critical", PolicyVersion: "v1"}, res)
	assert.EqualValues(t, 1, *calls, "a conversation id in the reply is not a reason to poll")

	assert.Equal(t, "chat", got.Action.Name)
	req := got.Input.Request
	assert.Equal(t, false, req["async"], "async is sent: a missing one means asynchronous")
	assert.Equal(t, TriagePolicyCheckSource, req["source"])
	assert.Equal(t, "acct", req["account_id"])
	assert.Equal(t, "user-1", userHeader)
	query, _ := req["query"].(string)
	require.True(t, strings.HasPrefix(query, "@event_triage {"), query)
	var facts TriagePolicyAlertFacts
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(query, "@event_triage ")), &facts))
	assert.Equal(t, policyFacts, facts, "the alert's text, including \"/runbook\", is sent as data")
}

func TestCheckTriagePolicy_MapsEachFailure(t *testing.T) {
	cases := []struct {
		name    string
		status  int
		body    string
		wantErr error
	}{
		{"budget gate", http.StatusTooManyRequests, `{"errors":[{"message":"budget exceeded"}]}`, ErrTriagePolicyBudgetExceeded},
		{"server fault", http.StatusInternalServerError, `{"errors":[{"message":"boom"}]}`, ErrTriagePolicyUnreachable},
		{"bad gateway", http.StatusBadGateway, ``, ErrTriagePolicyUnreachable},
		{"refused", http.StatusForbidden, `{"errors":[{"message":"no access"}]}`, ErrTriagePolicyRefused},
		{"not finished", http.StatusOK, `{"data":{"conversation_id":"c","status":"IN_PROGRESS","response":["queued"]}}`, ErrTriagePolicyNoReply},
		{"agent refused", http.StatusOK, `{"data":{"conversation_id":"c","status":"FAILED","response":["event_triage does not answer chat."]}}`, ErrTriagePolicyNoReply},
		{"not a decision", http.StatusOK, `{"data":{"conversation_id":"c","status":"COMPLETED","response":["P0"]}}`, ErrTriagePolicyNoReply},
		{"empty reply", http.StatusOK, `{"data":{"conversation_id":"c","status":"COMPLETED","response":[]}}`, ErrTriagePolicyNoReply},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls := policyServer(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			_, err := CheckTriagePolicy(policySC(), "acct", "user-1", policyFacts, 5*time.Second)
			assert.ErrorIs(t, err, tc.wantErr)
			assert.EqualValues(t, 1, *calls, "never retried")
		})
	}
}

func TestCheckTriagePolicy_UnreachableServer(t *testing.T) {
	prev := config.Config.LLMServerEndpoint
	config.Config.LLMServerEndpoint = "http://127.0.0.1:1"
	t.Cleanup(func() { config.Config.LLMServerEndpoint = prev })
	_, err := CheckTriagePolicy(policySC(), "acct", "user-1", policyFacts, 2*time.Second)
	assert.ErrorIs(t, err, ErrTriagePolicyUnreachable)
}

func TestCheckTriagePolicy_TimesOutAtTheDeadline(t *testing.T) {
	release := make(chan struct{})
	policyServer(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	// Registered after the server, so it runs first: server.Close waits for this handler.
	t.Cleanup(func() { close(release) })
	start := time.Now()
	_, err := CheckTriagePolicy(policySC(), "acct", "user-1", policyFacts, 300*time.Millisecond)
	assert.ErrorIs(t, err, ErrTriagePolicyTimeout)
	assert.False(t, errors.Is(err, ErrTriagePolicyUnreachable), "a slow model is not an llm-server outage")
	assert.Less(t, time.Since(start), 2*time.Second, "returns at the deadline")
}

// A server that never accepts the connection is unreachable, not a slow model,
// even when the deadline passes while dialling: it pauses every account.
func TestCheckTriagePolicy_ConnectTimeoutIsUnreachable(t *testing.T) {
	prev := config.Config.LLMServerEndpoint
	config.Config.LLMServerEndpoint = "http://192.0.2.1:9" // TEST-NET-1: never answers
	t.Cleanup(func() { config.Config.LLMServerEndpoint = prev })
	start := time.Now()
	_, err := CheckTriagePolicy(policySC(), "acct", "user-1", policyFacts, 300*time.Millisecond)
	assert.ErrorIs(t, err, ErrTriagePolicyUnreachable)
	assert.False(t, errors.Is(err, ErrTriagePolicyTimeout))
	assert.Less(t, time.Since(start), 2*time.Second)
}

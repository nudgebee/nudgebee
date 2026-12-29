package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"nudgebee/runbook/config"
	"nudgebee/runbook/services/security"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
)

// newTestSecurityContext builds a SecurityContext with freshly generated
// tenant/user UUIDs. Tests don't hit a real DB so any well-formed UUID works —
// generating per-test avoids hardcoded ids that could be mistaken for real
// fixtures.
func newTestSecurityContext(t *testing.T) (*security.SecurityContext, string, string) {
	t.Helper()
	tenantID := uuid.NewString()
	userID := uuid.NewString()
	sc := &security.SecurityContext{}
	scBytes, err := json.Marshal(map[string]any{"TenantId": tenantID, "UserId": userID})
	assert.NoError(t, err)
	assert.NoError(t, sc.UnmarshalJSON(scBytes))
	return sc, tenantID, userID
}

func TestProcessRequest_AsyncPolling(t *testing.T) {
	convID := "test-conv-123"
	sessionID := "test-sess-456"
	expectedMsg := "Hello from AI"
	callCount := 0

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		callCount++

		if r.URL.Path == "/v1/completions/chat" {
			// Initial call
			resp := llmChatResponse{
				Data: llmAgentResponse{
					ConversationId: convID,
					SessionId:      sessionID,
					Status:         "IN_PROGRESS",
					Response:       []string{"Your request has been received and will be processed asynchronously."},
				},
			}
			_ = json.NewEncoder(w).Encode(resp)
			return
		}

		if r.URL.Path == "/v1/completions/chat_get" {
			// Polling calls
			if callCount < 4 { // 1 initial + 2 polling "IN_PROGRESS"
				resp := llmChatResponse{
					Data: llmAgentResponse{
						ConversationId: convID,
						SessionId:      sessionID,
						Status:         "IN_PROGRESS",
					},
				}
				_ = json.NewEncoder(w).Encode(resp)
			} else {
				// Final completion
				resp := llmChatResponse{
					Data: llmAgentResponse{
						ConversationId: convID,
						SessionId:      sessionID,
						Status:         "COMPLETED",
						Messages: []llmMessage{
							{
								Id:             "msg-1",
								ConversationId: convID,
								Response:       expectedMsg,
								Status:         "COMPLETED",
							},
						},
					},
				}
				_ = json.NewEncoder(w).Encode(resp)
			}
			return
		}

		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer server.Close()

	// Setup config
	oldURL := config.Config.LlmServerUrl
	config.Config.LlmServerUrl = server.URL
	config.Config.RunbookServerLlmRetryAttempts = 5
	config.Config.RunbookServerLlmInitialBackoffSeconds = 1
	defer func() { config.Config.LlmServerUrl = oldURL }()

	// Setup context manually to avoid DB calls in NewSecurityContextForTenantAdmin
	sc, _, _ := newTestSecurityContext(t)
	ctx := security.NewRequestContext(context.Background(), sc, nil, nil, nil)

	req := LLMRequest{
		Message:   "hi",
		AccountId: uuid.NewString(),
	}

	start := time.Now()
	var resp LLMResponse
	resp, err := ProcessRequest(ctx, req)
	duration := time.Since(start)

	assert.NoError(t, err)
	assert.Equal(t, expectedMsg, resp.Message)
	assert.Equal(t, convID, resp.ConversationId)
	assert.Equal(t, "COMPLETED", resp.Status)
	assert.True(t, duration >= 2*time.Second, "Should have polled at least twice with 1s backoff")
	assert.Equal(t, 4, callCount, "Should have 1 initial call + 3 polling calls (2 progress, 1 complete)")
}

func TestProcessRequest_Timeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := llmChatResponse{
			Data: llmAgentResponse{
				ConversationId: "conv-1",
				Status:         "IN_PROGRESS",
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	oldURL := config.Config.LlmServerUrl
	config.Config.LlmServerUrl = server.URL
	config.Config.RunbookServerLlmRetryAttempts = 2
	config.Config.RunbookServerLlmInitialBackoffSeconds = 1
	defer func() { config.Config.LlmServerUrl = oldURL }()

	sc, _, _ := newTestSecurityContext(t)

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	reqCtx := security.NewRequestContext(ctx, sc, nil, nil, nil)

	req := LLMRequest{
		Message:   "hi",
		AccountId: "acc-1",
	}

	_, err := ProcessRequest(reqCtx, req)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), context.DeadlineExceeded.Error())
}

func TestProcessRequest_MaxRetries(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		resp := llmChatResponse{
			Data: llmAgentResponse{
				ConversationId: "conv-1",
				Status:         "IN_PROGRESS",
			},
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer server.Close()

	oldURL := config.Config.LlmServerUrl
	config.Config.LlmServerUrl = server.URL
	config.Config.RunbookServerLlmRetryAttempts = 2
	config.Config.RunbookServerLlmInitialBackoffSeconds = 1
	defer func() { config.Config.LlmServerUrl = oldURL }()

	sc, _, _ := newTestSecurityContext(t)

	reqCtx := security.NewRequestContext(context.Background(), sc, nil, nil, nil)

	req := LLMRequest{
		Message:   "hi",
		AccountId: "acc-1",
	}

	_, err := ProcessRequest(reqCtx, req)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "max retry attempts reached")
}

func TestProcessRequest_ForwardsModelOverride(t *testing.T) {
	var capturedInitialBody map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/v1/completions/chat" {
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &capturedInitialBody)
			_ = json.NewEncoder(w).Encode(llmChatResponse{
				Data: llmAgentResponse{ConversationId: "c1", SessionId: "s1", Status: "IN_PROGRESS"},
			})
			return
		}
		if r.URL.Path == "/v1/completions/chat_get" {
			_ = json.NewEncoder(w).Encode(llmChatResponse{
				Data: llmAgentResponse{
					ConversationId: "c1",
					SessionId:      "s1",
					Status:         "COMPLETED",
					Messages:       []llmMessage{{Id: "m1", ConversationId: "c1", Response: "ok", Status: "COMPLETED"}},
				},
			})
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer server.Close()

	oldURL := config.Config.LlmServerUrl
	config.Config.LlmServerUrl = server.URL
	config.Config.RunbookServerLlmRetryAttempts = 2
	config.Config.RunbookServerLlmInitialBackoffSeconds = 1
	defer func() { config.Config.LlmServerUrl = oldURL }()

	sc, _, _ := newTestSecurityContext(t)
	reqCtx := security.NewRequestContext(context.Background(), sc, nil, nil, nil)

	req := LLMRequest{
		Message:      "hi",
		AccountId:    "acc-1",
		LlmProvider:  "anthropic",
		LlmModelName: "claude-3-5-sonnet",
	}

	_, err := ProcessRequest(reqCtx, req)
	assert.NoError(t, err)
	assert.NotNil(t, capturedInitialBody)
	input, _ := capturedInitialBody["input"].(map[string]any)
	request, _ := input["request"].(map[string]any)
	cfg, _ := request["config"].(map[string]any)
	assert.Equal(t, "anthropic", cfg["llm_provider"])
	assert.Equal(t, "claude-3-5-sonnet", cfg["llm_model_name"])
}

func TestProcessRequest_OmitsConfigWhenNoModelOverride(t *testing.T) {
	var capturedInitialBody map[string]any

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/v1/completions/chat" {
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &capturedInitialBody)
			_ = json.NewEncoder(w).Encode(llmChatResponse{
				Data: llmAgentResponse{ConversationId: "c1", SessionId: "s1", Status: "IN_PROGRESS"},
			})
			return
		}
		if r.URL.Path == "/v1/completions/chat_get" {
			_ = json.NewEncoder(w).Encode(llmChatResponse{
				Data: llmAgentResponse{
					ConversationId: "c1",
					SessionId:      "s1",
					Status:         "COMPLETED",
					Messages:       []llmMessage{{Id: "m1", ConversationId: "c1", Response: "ok", Status: "COMPLETED"}},
				},
			})
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer server.Close()

	oldURL := config.Config.LlmServerUrl
	config.Config.LlmServerUrl = server.URL
	config.Config.RunbookServerLlmRetryAttempts = 2
	config.Config.RunbookServerLlmInitialBackoffSeconds = 1
	defer func() { config.Config.LlmServerUrl = oldURL }()

	sc, _, _ := newTestSecurityContext(t)
	reqCtx := security.NewRequestContext(context.Background(), sc, nil, nil, nil)

	_, err := ProcessRequest(reqCtx, LLMRequest{Message: "hi", AccountId: "acc-1"})
	assert.NoError(t, err)
	input, _ := capturedInitialBody["input"].(map[string]any)
	request, _ := input["request"].(map[string]any)
	_, hasConfig := request["config"]
	assert.False(t, hasConfig, "config key should be omitted when no provider/model override set")
}

func TestProcessRequest_ForwardsWorkflowTrace(t *testing.T) {
	var capturedInitialBody map[string]any
	var capturedHeaders http.Header

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")

		if r.URL.Path == "/v1/completions/chat" {
			body, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(body, &capturedInitialBody)
			capturedHeaders = r.Header.Clone()
			_ = json.NewEncoder(w).Encode(llmChatResponse{
				Data: llmAgentResponse{ConversationId: "c1", SessionId: "wf__wfid__runid", Status: "IN_PROGRESS"},
			})
			return
		}
		if r.URL.Path == "/v1/completions/chat_get" {
			_ = json.NewEncoder(w).Encode(llmChatResponse{
				Data: llmAgentResponse{
					ConversationId: "c1",
					SessionId:      "wf__wfid__runid",
					Status:         "COMPLETED",
					Messages:       []llmMessage{{Id: "m1", ConversationId: "c1", Response: "ok", Status: "COMPLETED"}},
				},
			})
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer server.Close()

	oldURL := config.Config.LlmServerUrl
	config.Config.LlmServerUrl = server.URL
	config.Config.RunbookServerLlmRetryAttempts = 2
	config.Config.RunbookServerLlmInitialBackoffSeconds = 1
	defer func() { config.Config.LlmServerUrl = oldURL }()

	sc, _, _ := newTestSecurityContext(t)
	reqCtx := security.NewRequestContext(context.Background(), sc, nil, nil, nil)

	req := LLMRequest{
		Message:        "hi",
		AccountId:      "acc-1",
		SessionId:      "wf__wfid__runid",
		WorkflowId:     "wfid",
		ExecutionId:    "runid",
		Bee:            "image_cve_fix",
		BeeDisplayName: "Image CVE Fix Bee [prod]\n#x",
		BeeRunId:       "bee-run-1",
		Labels:         map[string]any{"workflow_name": "my_wf", "task_id": "step-1"},
	}

	_, err := ProcessRequest(reqCtx, req)
	assert.NoError(t, err)
	assert.NotNil(t, capturedInitialBody)
	input, _ := capturedInitialBody["input"].(map[string]any)
	request, _ := input["request"].(map[string]any)
	assert.Equal(t, "wf__wfid__runid", request["session_id"])

	cfg, _ := request["config"].(map[string]any)
	assert.Equal(t, "wfid", cfg["workflow_id"])
	assert.Equal(t, "runid", cfg["execution_id"])
	// The bee goes in headers only, never in the body config a client could also send.
	assert.NotContains(t, cfg, "bee")
	assert.NotContains(t, cfg, "bee_display_name")
	assert.NotContains(t, cfg, "bee_run_id")
	assert.Equal(t, "image_cve_fix", capturedHeaders.Get(beeHeader))
	assert.Equal(t, "bee-run-1", capturedHeaders.Get(beeRunIdHeader))
	name, err := url.QueryUnescape(capturedHeaders.Get(beeDisplayNameHeader))
	assert.NoError(t, err)
	assert.Equal(t, "Image CVE Fix Bee [prod]\n#x", name)
	labels, _ := cfg["labels"].(map[string]any)
	assert.Equal(t, "my_wf", labels["workflow_name"])
	assert.Equal(t, "step-1", labels["task_id"])
}

func TestProcessRequest_E2E(t *testing.T) {
	if os.Getenv("TEST_TENANT_ID") == "" || os.Getenv("TEST_USER_ID") == "" || os.Getenv("TEST_ACCOUNT_ID") == "" {
		t.Skip("Skipping E2E test: missing environment variables")
	}
	reqCtx := security.NewRequestContextForTenantAccountAdmin(os.Getenv("TEST_TENANT_ID"), os.Getenv("TEST_USER_ID"), nil)

	req := LLMRequest{
		Message:   "hi",
		AccountId: os.Getenv("TEST_ACCOUNT_ID"),
	}

	var resp LLMResponse
	var err error
	resp, err = ProcessRequest(reqCtx, req)
	assert.NoError(t, err)
	assert.NotEmpty(t, resp.Message)
	assert.NotEmpty(t, resp.ConversationId)
	assert.NotEmpty(t, resp.SessionId)
	assert.NotEmpty(t, resp.Status)
}

// #36990: terminating an automation's Nubi conversation from the chat UI left the
// automation reporting "In Progress" until the whole retry budget ran out — 180
// polls, 15 minutes on the shipped defaults — because TERMINATED was not a status
// the poll loop recognised as final. It must stop on the first poll that sees it,
// with an error that names why.
func TestProcessRequest_StopsWhenConversationTerminated(t *testing.T) {
	for _, status := range []string{"TERMINATED", "KILLED"} {
		t.Run(status, func(t *testing.T) {
			callCount := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				callCount++
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/v1/completions/chat" {
					_ = json.NewEncoder(w).Encode(llmChatResponse{
						Data: llmAgentResponse{ConversationId: "conv-1", SessionId: "sess-1", Status: "IN_PROGRESS"},
					})
					return
				}
				_ = json.NewEncoder(w).Encode(llmChatResponse{
					Data: llmAgentResponse{ConversationId: "conv-1", SessionId: "sess-1", Status: status},
				})
			}))
			defer server.Close()

			oldURL := config.Config.LlmServerUrl
			config.Config.LlmServerUrl = server.URL
			config.Config.RunbookServerLlmRetryAttempts = 10
			config.Config.RunbookServerLlmInitialBackoffSeconds = 1
			defer func() { config.Config.LlmServerUrl = oldURL }()

			sc, _, _ := newTestSecurityContext(t)
			ctx := security.NewRequestContext(context.Background(), sc, nil, nil, nil)

			_, err := ProcessRequest(ctx, LLMRequest{Message: "hi", AccountId: uuid.NewString()})

			assert.Error(t, err)
			assert.Contains(t, err.Error(), "conversation was "+strings.ToLower(status)+" before it answered")
			assert.NotContains(t, err.Error(), "max retry attempts reached", "a stopped conversation must not be polled to the end of the budget")
			assert.Equal(t, 2, callCount, "one chat + one poll: the run ends on the first poll that sees the stop")
		})
	}
}

// chatGetServer answers chat_get with status and counts the polls.
func chatGetServer(t *testing.T, status int) (*int, func()) {
	t.Helper()
	polls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		polls++
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"errors":[{"message":"api: user does not have access"}]}`))
	}))
	oldURL := config.Config.LlmServerUrl
	config.Config.LlmServerUrl = server.URL
	return &polls, func() { config.Config.LlmServerUrl = oldURL; server.Close() }
}

// WaitForChat stops at the first 401 or 403: waiting does not grant access.
func TestWaitForChat_RefusalEndsTheWait(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		polls, done := chatGetServer(t, status)
		sc, _, _ := newTestSecurityContext(t)
		reqCtx := security.NewRequestContext(context.Background(), sc, nil, nil, nil)
		_, err := WaitForChat(reqCtx, "conv-1", "acc-1", time.Now().Add(time.Minute), time.Millisecond, nil)
		done()
		assert.ErrorIs(t, err, ErrChatRefused, status)
		assert.NotContains(t, err.Error(), "user does not have access", "llm-server's answer stays in the log")
		assert.Equal(t, 1, *polls, status)
	}
}

// ProcessRequest's polling (refusalEnds false) keeps going through a
// refusal, as it always has.
func TestPollChatWithoutRefusalEndsKeepsPolling(t *testing.T) {
	polls, done := chatGetServer(t, http.StatusForbidden)
	defer done()
	sc, _, _ := newTestSecurityContext(t)
	reqCtx := security.NewRequestContext(context.Background(), sc, nil, nil, nil)
	_, err := pollChat(reqCtx, "conv-1", "acc-1", time.Millisecond, false, func(attempt int) bool { return attempt < 2 })
	assert.ErrorIs(t, err, ErrChatStillRunning)
	assert.Equal(t, 2, *polls)
}

// Extra headers (a run claim) go on the chat request as headers, never in
// its body.
func TestStartChat_SendsExtraHeaders(t *testing.T) {
	var gotClaim string
	var gotBody string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotClaim = r.Header.Get("X-NB-Run-Ref")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(llmChatResponse{Data: llmAgentResponse{ConversationId: "conv-1", Status: "IN_PROGRESS"}})
	}))
	defer server.Close()
	oldURL := config.Config.LlmServerUrl
	config.Config.LlmServerUrl = server.URL
	defer func() { config.Config.LlmServerUrl = oldURL }()
	sc, _, _ := newTestSecurityContext(t)
	reqCtx := security.NewRequestContext(context.Background(), sc, nil, nil, nil)

	convID, err := StartChat(reqCtx, LLMRequest{Message: "@bee hi", AccountId: "acc-1", Headers: map[string]string{"X-NB-Run-Ref": "run-1"}})
	assert.NoError(t, err)
	assert.Equal(t, "conv-1", convID)
	assert.Equal(t, "run-1", gotClaim)
	assert.NotContains(t, gotBody, "run-1", "the claim is not in the body")
}

// A task with a deadline keeps polling past the attempt cap, and when the
// deadline passes it stops the conversation and says it gave up.
func TestProcessRequest_DeadlineOutlastsAttemptCapThenStopsChat(t *testing.T) {
	var polls, stops int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "chat_stop") {
			stops++
		} else if strings.HasSuffix(r.URL.Path, "chat_get") {
			polls++
		}
		_ = json.NewEncoder(w).Encode(llmChatResponse{Data: llmAgentResponse{ConversationId: "conv-1", Status: "IN_PROGRESS"}})
	}))
	defer server.Close()

	oldURL := config.Config.LlmServerUrl
	config.Config.LlmServerUrl = server.URL
	config.Config.RunbookServerLlmRetryAttempts = 2
	config.Config.RunbookServerLlmInitialBackoffSeconds = 1
	defer func() { config.Config.LlmServerUrl = oldURL }()

	sc, _, _ := newTestSecurityContext(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reqCtx := security.NewRequestContext(ctx, sc, nil, nil, nil)
	deadline, _ := ctx.Deadline()

	_, err := ProcessRequest(reqCtx, LLMRequest{Message: "hi", AccountId: "acc-1"})

	assert.Error(t, err)
	assert.True(t, time.Now().Before(deadline), "the task must give up before its deadline, or Temporal discards its error")
	assert.NoError(t, ctx.Err(), "the task's own context must still be live when it gives up")
	assert.NotContains(t, err.Error(), "max retry attempts reached")
	assert.Contains(t, err.Error(), "gave up waiting for the agent")
	assert.Contains(t, err.Error(), "conversation was stopped")
	assert.Greater(t, polls, 2, "the attempt cap must not apply under a deadline")
	assert.Equal(t, 1, stops)
}

func TestGiveUpMargin(t *testing.T) {
	assert.Equal(t, 15*time.Second, giveUpMargin(time.Hour), "long timeouts leave room for chat_stop")
	assert.Equal(t, 15*time.Second, giveUpMargin(2*time.Minute))
	assert.Equal(t, 5*time.Second, giveUpMargin(20*time.Second), "short timeouts give up a quarter early")
	assert.Equal(t, time.Duration(0), giveUpMargin(-time.Second), "a passed deadline gives no margin")
}

package relay

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"nudgebee/services/config"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// stubRelay answers every /request with body and marks accountID's agent connected.
func stubRelay(t *testing.T, accountID, body string) *atomic.Int32 {
	t.Helper()
	var attempts atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	endpoint := config.Config.RelayServerEndpoint
	config.Config.RelayServerEndpoint = server.URL
	agentStatusCache.Lock()
	agentStatusCache.entries[accountID] = agentStatusCacheEntry{connected: true, expiresAt: time.Now().Add(time.Minute)}
	agentStatusCache.Unlock()
	t.Cleanup(func() {
		server.Close()
		config.Config.RelayServerEndpoint = endpoint
		agentStatusCache.Lock()
		delete(agentStatusCache.entries, accountID)
		agentStatusCache.Unlock()
	})
	return &attempts
}

// The relay delivers an agent's failure with HTTP 200 and the agent's status in the
// body. Read as data, a "too large" reply used to come back as success with a string
// where callers expect a map (a panic in some, an empty result in others).
func TestExecuteReturnsTheAgentsFailureAsAnError(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		status   int
		message  string
		tooLarge bool
	}{
		{
			name:     "reply too large",
			body:     `{"status_code":413,"action":"error","data":"agent reply was 20.7 MiB, over the message broker's 16.0 MiB message limit, so it was discarded; ask for less data (a narrower query, a filter or a limit)"}`,
			status:   413,
			message:  "agent reply was 20.7 MiB, over the message broker's 16.0 MiB message limit, so it was discarded; ask for less data (a narrower query, a filter or a limit)",
			tooLarge: true,
		},
		{
			name:    "handler error",
			body:    `{"status_code":500,"action":"response","data":{"error":"pods is forbidden: User \"x\" cannot list resource"}}`,
			status:  500,
			message: `pods is forbidden: User "x" cannot list resource`,
		},
		{
			// The proxy agent JSON-encodes its error into data.
			name:    "proxy agent error",
			body:    `{"status_code":500,"action":"response","data":"{\"error\": \"ssh: handshake failed\"}"}`,
			status:  500,
			message: "ssh: handshake failed",
		},
		{
			name:    "message one data level down",
			body:    `{"status_code":500,"data":{"data":{"error":"index not found"}}}`,
			status:  500,
			message: "index not found",
		},
		{
			name:    "plain message one data level down",
			body:    `{"status_code":500,"data":{"data":"index not found"}}`,
			status:  500,
			message: "index not found",
		},
		{
			name:    "task timeout",
			body:    `{"status_code":504,"action":"response","data":{"error":"task timeout"}}`,
			status:  504,
			message: "task timeout",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			attempts := stubRelay(t, "agent-error-account", tc.body)
			response, err := Execute(RelayExecuteRequest{Body: ActionExecuteBody{AccountID: "agent-error-account", ActionName: "get_resource"}})

			var agentErr *AgentError
			if !errors.As(err, &agentErr) {
				t.Fatalf("err = %v, want an AgentError", err)
			}
			if agentErr.StatusCode != tc.status || agentErr.Message != tc.message || agentErr.TooLarge() != tc.tooLarge {
				t.Errorf("got %+v (too large %v), want status %d message %q too large %v",
					agentErr, agentErr.TooLarge(), tc.status, tc.message, tc.tooLarge)
			}
			if response["status_code"] != float64(tc.status) {
				t.Errorf("the agent's envelope is not returned with the error: %v", response)
			}
			if got := attempts.Load(); got != 1 {
				t.Errorf("relay got %d attempts, want 1: asking again gets the same answer", got)
			}
		})
	}
}

func TestAgentReplyErrorShortensAPayloadUsedAsTheMessage(t *testing.T) {
	err := agentReplyError(map[string]any{"status_code": float64(500), "data": map[string]any{"data": strings.Repeat("x", 5000)}})
	if err == nil {
		t.Fatal("no error for a 500 reply")
	}
	if len(err.Message) > maxAgentErrorMessage+len("…") {
		t.Errorf("message not shortened: %d bytes", len(err.Message))
	}
}

func TestExecuteStillReturnsASuccessfulReply(t *testing.T) {
	for name, body := range map[string]string{
		"go agent":     `{"status_code":200,"action":"response","data":{"findings":[]}}`,
		"legacy agent": `{"data":{"findings":[]}}`,
	} {
		t.Run(name, func(t *testing.T) {
			stubRelay(t, "agent-ok-account", body)
			response, err := Execute(RelayExecuteRequest{Body: ActionExecuteBody{AccountID: "agent-ok-account", ActionName: "get_resource"}})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if _, ok := response["data"].(map[string]any); !ok {
				t.Errorf("data missing from %v", response)
			}
		})
	}
}

// A proxy agent's own failure stays ErrProxyAgent, which callers use to blame the
// one VM rather than the whole account's agent.
func TestExecuteProxyKeepsAnAgentFailureAsAProxyAgentError(t *testing.T) {
	stubRelay(t, "proxy-error-account", `{"status_code":500,"action":"response","data":{"error":"ssh: handshake failed"}}`)
	_, err := executeProxy(t.Context(), "proxy-error-account", "ssh_command", "key", map[string]any{}, 10, "proxy", 1)
	if !errors.Is(err, ErrProxyAgent) {
		t.Fatalf("err = %v, want ErrProxyAgent", err)
	}
	if err.Error() != "proxy agent error: ssh: handshake failed" {
		t.Errorf("err = %q, want the agent's message without its JSON wrapping", err)
	}
}

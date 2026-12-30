package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"nudgebee/llm/config"
)

// TestExecuteSendsCallerTimeout checks the relay is told when this caller stops
// waiting, so it can pass that on and the agent stops working then too.
func TestExecuteSendsCallerTimeout(t *testing.T) {
	const accountID = "6f0c2a52-1d9e-4f0e-9a51-43344a000001"
	agentStatusCache.Lock()
	agentStatusCache.entries[accountID] = agentStatusCacheEntry{connected: true, expiresAt: time.Now().Add(time.Minute)}
	agentStatusCache.Unlock()
	endpoint := config.Config.RelayServerEndpoint
	defaultTimeout := config.Config.LlmServerRelayCommandExecutionTimeoutSeconds
	config.Config.LlmServerRelayCommandExecutionTimeoutSeconds = 120
	t.Cleanup(func() {
		config.Config.RelayServerEndpoint = endpoint
		config.Config.LlmServerRelayCommandExecutionTimeoutSeconds = defaultTimeout
		agentStatusCache.Lock()
		delete(agentStatusCache.entries, accountID)
		agentStatusCache.Unlock()
	})

	sent := make(chan float64, 1)
	ts, _ := MockRelayServer(func(request string) (int, string, error) {
		var body struct {
			TimeoutSeconds float64 `json:"timeout_seconds"`
		}
		_ = json.Unmarshal([]byte(request), &body)
		sent <- body.TimeoutSeconds
		return http.StatusOK, `{"status_code":200,"data":{}}`, nil
	})
	defer ts.Close()

	for _, tc := range []struct {
		name    string
		timeout time.Duration
		ctxWait time.Duration
		want    float64
	}{
		{name: "configured default", want: 120},
		{name: "per-call timeout", timeout: 45 * time.Second, want: 45},
		{name: "shorter ctx deadline wins", ctxWait: 10 * time.Second, want: 10},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.ctxWait > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.ctxWait)
				defer cancel()
			}
			_, _ = Execute(ctx, Platform("test"), ActionExecuteBody{AccountID: accountID, ActionName: "query_loki", Timeout: tc.timeout})
			if got := <-sent; got != tc.want {
				t.Errorf("timeout_seconds = %v, want %v", got, tc.want)
			}
		})
	}
}

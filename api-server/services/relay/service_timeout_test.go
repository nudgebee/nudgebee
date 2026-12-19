package relay

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"nudgebee/services/config"
	"testing"
	"time"
)

// TestExecuteSendsCallerTimeout checks the relay is told when this caller stops
// waiting, so it can pass that on and the agent stops working then too.
func TestExecuteSendsCallerTimeout(t *testing.T) {
	sent := make(chan float64, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			TimeoutSeconds float64 `json:"timeout_seconds"`
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &body)
		sent <- body.TimeoutSeconds
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"status_code":200,"data":{}}`))
	}))
	defer server.Close()

	endpoint := config.Config.RelayServerEndpoint
	config.Config.RelayServerEndpoint = server.URL
	const accountID = "caller-timeout-account"
	agentStatusCache.Lock()
	agentStatusCache.entries[accountID] = agentStatusCacheEntry{connected: true, expiresAt: time.Now().Add(time.Minute)}
	agentStatusCache.Unlock()
	t.Cleanup(func() {
		config.Config.RelayServerEndpoint = endpoint
		agentStatusCache.Lock()
		delete(agentStatusCache.entries, accountID)
		agentStatusCache.Unlock()
	})

	for _, tc := range []struct {
		name    string
		timeout int
		ctxWait time.Duration
		want    float64
	}{
		{name: "default", want: 180},
		{name: "caller timeout", timeout: 30, want: 30},
		{name: "shorter ctx deadline wins", timeout: 30, ctxWait: 10 * time.Second, want: 10},
		{name: "longer ctx deadline ignored", timeout: 30, ctxWait: time.Minute, want: 30},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			if tc.ctxWait > 0 {
				var cancel context.CancelFunc
				ctx, cancel = context.WithTimeout(ctx, tc.ctxWait)
				defer cancel()
			}
			_, _ = ExecuteContext(ctx, RelayExecuteRequest{
				Body:           ActionExecuteBody{AccountID: accountID, ActionName: "query_loki"},
				TimeoutSeconds: tc.timeout,
				MaxAttempts:    1,
			})
			if got := <-sent; got != tc.want {
				t.Errorf("timeout_seconds = %v, want %v", got, tc.want)
			}
		})
	}
}

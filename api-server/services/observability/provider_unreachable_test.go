package observability

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"testing"
	"time"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/common"
	"nudgebee/services/relay"
)

// closedPortURL returns a URL on localhost where nothing listens, so a GET is refused.
func closedPortURL(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	addr := l.Addr().String()
	require.NoError(t, l.Close())
	return "http://" + addr + "/api/v2/sessions/context?email=admin%40example.com"
}

// getErr makes a real HTTP call and wraps its error the way the SigNoz client does.
func getErr(t *testing.T, client *http.Client, rawURL string) error {
	t.Helper()
	resp, err := client.Get(rawURL)
	if resp != nil {
		_ = resp.Body.Close()
	}
	require.Error(t, err)
	return fmt.Errorf("failed to call SigNoz: signoz login: failed to connect to SigNoz at %s: %w", rawURL, err)
}

func TestUnreachableReason(t *testing.T) {
	slow := http.Client{Timeout: 50 * time.Millisecond}
	hang, err := net.Listen("tcp", "127.0.0.1:0") // accepts, never answers
	require.NoError(t, err)
	t.Cleanup(func() { _ = hang.Close() })

	tests := []struct {
		name   string
		err    error
		reason string
		ok     bool
	}{
		{"connection refused", getErr(t, http.DefaultClient, closedPortURL(t)), "the connection was refused", true},
		{"unknown host", getErr(t, http.DefaultClient, "http://provider.invalid/"), "its host name could not be resolved", true},
		{"timeout", getErr(t, &slow, "http://"+hang.Addr().String()+"/"), "the request timed out", true},
		{"agent not connected", getErr(t, agentDownClient(), "http://provider.internal/"), "the agent that connects Nudgebee to it is not connected", true},
		{"provider answered with an error", errors.New("signoz: 401 unauthorized"), "", false},
		{"database network error", fmt.Errorf("load integration: %w", &net.OpError{Op: "dial", Err: errors.New("refused")}), "", false},
		{"postgres error", &pq.Error{Code: "08006"}, "", false},
		{"client cancelled", fmt.Errorf("x: %w", context.Canceled), "", false},
		{"already typed", common.ErrorBadRequest("bad query"), "", false},
		{"nil", nil, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			reason, ok := unreachableReason(tt.err)
			assert.Equal(t, tt.ok, ok)
			assert.Equal(t, tt.reason, reason)
		})
	}
}

// The wrapped error must reach the user through RespondError: typed, >= 500 (so it
// is logged as a server-side failure), with a message that names the integration and
// the reason but not the URL, which can carry the login.
func TestUnreachableProviderErrorMessage(t *testing.T) {
	cause := getErr(t, http.DefaultClient, closedPortURL(t))
	err := unreachableProviderError("metrics", `"signoz latest" (signoz)`, cause)

	var typed common.Error
	require.True(t, errors.As(err, &typed))
	assert.Equal(t, 502, typed.Code)
	assert.Equal(t, `Could not reach the metrics provider "signoz latest" (signoz): the connection was refused. Check the integration's URL and that the provider is running.`, typed.Message)
	assert.NotContains(t, typed.Message, "example.com")
	assert.NotContains(t, typed.Message, "127.0.0.1")
	assert.True(t, common.IsInternal(err))
	assert.ErrorIs(t, err, cause, "the original cause stays in the chain for the log")

	plain := errors.New("signoz: 401 unauthorized")
	assert.Same(t, plain, unreachableProviderError("metrics", "signoz", plain))
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// agentDownClient is an agent-mode client (the forager transport) whose relay call
// is refused because the account's agent is not connected.
func agentDownClient() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, relay.ErrAgentNotConnected
	})}
}

// With the agent down, the message must send the user to the agent, not to the
// integration's URL, which is fine.
func TestUnreachableProviderErrorMessage_AgentNotConnected(t *testing.T) {
	cause := getErr(t, agentDownClient(), "http://provider.internal/")
	err := unreachableProviderError("traces", "grafana_tempo", cause)

	var typed common.Error
	require.True(t, errors.As(err, &typed))
	assert.Equal(t, 502, typed.Code)
	assert.Equal(t, "Could not reach the traces provider grafana_tempo: the agent that connects Nudgebee to it is not connected. Check that the agent is running and connected.", typed.Message)
	assert.ErrorIs(t, err, relay.ErrAgentNotConnected)
}

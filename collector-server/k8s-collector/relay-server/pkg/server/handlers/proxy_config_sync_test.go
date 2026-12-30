package handlers

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/metric/noop"
	tracer "go.opentelemetry.io/otel/trace/noop"

	"nudgebee/relay-server/pkg/config"
	"nudgebee/relay-server/pkg/mq"
)

// routeRPCClient records where each Call was published, and answers
// ErrUnroutable for the exchanges listed in unroutable.
type routeRPCClient struct {
	fakeRPCClient
	unroutable map[string]bool
	mu         sync.Mutex
	routes     [][2]string // {exchange, routing key}
	sessions   []int       // the session count each CallFanout expected
}

func (r *routeRPCClient) CallFanout(ctx context.Context, exchange, routingKey string, payload []byte, corrID string, sessions int) ([]byte, error) {
	r.mu.Lock()
	r.sessions = append(r.sessions, sessions)
	r.mu.Unlock()
	return r.Call(ctx, exchange, routingKey, payload, corrID)
}

func (r *routeRPCClient) Call(_ context.Context, exchange, routingKey string, _ []byte, _ string) ([]byte, error) {
	r.mu.Lock()
	r.routes = append(r.routes, [2]string{exchange, routingKey})
	r.mu.Unlock()
	if r.unroutable[exchange] {
		return nil, mq.ErrUnroutable
	}
	return []byte(`{"status":"ok"}`), nil
}

func pushConfig(t *testing.T, rpc mq.RPCClient) *httptest.ResponseRecorder {
	t.Helper()
	return pushConfigWith(t, rpc, &fakeStore{allowed: true})
}

func pushConfigWith(t *testing.T, rpc mq.RPCClient, store *fakeStore) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	cfg := &config.Config{}
	cfg.RabbitMQ.ExchangeName = "relay"
	tr := tracer.NewTracerProvider().Tracer("test")
	meter := noop.NewMeterProvider().Meter("test")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r.POST("/proxy/config/push", NewProxyConfigPushHandler(store, rpc, &fakeEnsurer{}, cfg, nil, &tr, &meter, logger))

	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/proxy/config/push", bytes.NewBufferString(`{"account_id":"acct-1","datasources":[]}`))
	req.Header.Set("Content-Type", "application/json")
	r.ServeHTTP(w, req)
	return w
}

// A config push goes through the sync exchange, so every session of the
// account — every replica of the forager — gets its own copy.
func TestProxyConfigPush_FansOutThroughSyncExchange(t *testing.T) {
	rpc := &routeRPCClient{}
	w := pushConfig(t, rpc)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, [][2]string{{"relay.sync", "sync.acct-1.proxy"}}, rpc.routes)
}

// The push expects an answer from every live session of the account, so a
// replica that failed to apply it fails the save.
func TestProxyConfigPush_ExpectsEveryLiveSession(t *testing.T) {
	rpc := &routeRPCClient{}
	w := pushConfigWith(t, rpc, &fakeStore{allowed: true, liveSessions: 3})

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, []int{3}, rpc.sessions)
}

// No session has a sync queue bound — every session is on a relay that
// predates them, mid rollout — so the push falls back to the shared queue,
// which reaches one session as before.
func TestProxyConfigPush_FallsBackToSharedQueueWhenNoSyncQueue(t *testing.T) {
	rpc := &routeRPCClient{unroutable: map[string]bool{"relay.sync": true}}
	w := pushConfig(t, rpc)

	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, [][2]string{
		{"relay.sync", "sync.acct-1.proxy"},
		{"relay", "relay_requests_acct-1_proxy"},
	}, rpc.routes)
}

// Unroutable both ways: nobody is consuming at all.
func TestProxyConfigPush_UnroutableEverywhereIsAgentNotConnected(t *testing.T) {
	rpc := &routeRPCClient{unroutable: map[string]bool{"relay.sync": true, "relay": true}}
	w := pushConfig(t, rpc)

	require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
	require.Len(t, rpc.routes, 2)
}

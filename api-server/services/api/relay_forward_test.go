package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"nudgebee/services/config"
	"nudgebee/services/security"
)

// TestForwardRelayRequestPassesReplyThrough pins that the relay's reply
// reaches the caller unchanged — status and body — now that it is streamed
// rather than read whole first.
func TestForwardRelayRequestPassesReplyThrough(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := strings.Repeat(`{"v":1},`, 1<<20)
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/request" {
			t.Errorf("relay path = %q, want /request", r.URL.Path)
		}
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		_, _ = w.Write([]byte(body))
	}))
	defer relay.Close()

	prev := config.Config.RelayServerEndpoint
	config.Config.RelayServerEndpoint = relay.URL
	defer func() { config.Config.RelayServerEndpoint = prev }()

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/relay/request", nil)
	reqCtx := security.NewRequestContext(context.Background(), nil, slog.Default(), nil, nil)
	forwardRelayRequest(c, "request", &relayProxyRequest{}, "user-1", "tenant-1", reqCtx)

	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want %d", w.Code, http.StatusRequestEntityTooLarge)
	}
	if w.Body.String() != body {
		t.Errorf("body = %d bytes, want the relay's %d bytes unchanged", w.Body.Len(), len(body))
	}
	if ct := w.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
}

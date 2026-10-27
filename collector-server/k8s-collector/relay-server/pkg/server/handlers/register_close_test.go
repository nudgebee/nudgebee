package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/sync/errgroup"
)

func TestSessionEndedCleanly(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"no error", nil, true},
		{"cancelled", context.Canceled, true},
		{"wrapped cancel", fmt.Errorf("get channel: %w", context.Canceled), true},
		{"ws closed", fmt.Errorf("%w: code %d", errWSClosed, websocket.CloseAbnormalClosure), true},
		{"ping failure", errors.New("ws ping error: broken pipe"), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := sessionEndedCleanly(tc.err); got != tc.want {
				t.Errorf("sessionEndedCleanly(%v) = %v, want %v", tc.err, got, tc.want)
			}
		})
	}
}

// TestAbnormalCloseEndsSession reproduces the dev incident: the agent's TCP
// connection drops without a close frame. gorilla reports that as a CloseError
// with code 1006 — the branch that used to return nil — and the close handler
// never runs, so the reader's return value is the only thing that can end the
// session. The sibling goroutine stands in for the writer, pinger and queue
// consumers, which exit only when the session context is cancelled.
func TestAbnormalCloseEndsSession(t *testing.T) {
	result := make(chan error, 1)
	closeHandlerRan := make(chan struct{}, 1)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			result <- err
			return
		}
		defer ws.Close() // nolint:errcheck
		ws.SetCloseHandler(func(int, string) error {
			closeHandlerRan <- struct{}{}
			return nil
		})

		eg, egCtx := errgroup.WithContext(context.Background())
		eg.Go(func() error {
			<-egCtx.Done()
			return egCtx.Err()
		})
		eg.Go(func() error {
			_, _, err := ws.ReadMessage()
			if ce, ok := err.(*websocket.CloseError); ok {
				if ce.Code != websocket.CloseAbnormalClosure {
					return fmt.Errorf("close code = %d, want %d", ce.Code, websocket.CloseAbnormalClosure)
				}
				return fmt.Errorf("%w: code %d", errWSClosed, ce.Code)
			}
			return fmt.Errorf("read returned %v, want a CloseError", err)
		})
		result <- eg.Wait()
	}))
	defer srv.Close()

	client, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	resp.Body.Close() // nolint:errcheck
	// Drop the TCP connection without sending a close frame.
	client.NetConn().Close() // nolint:errcheck

	select {
	case err := <-result:
		if !sessionEndedCleanly(err) {
			t.Fatalf("session ended with %v, want a clean end via errWSClosed", err)
		}
		if !errors.Is(err, errWSClosed) {
			t.Fatalf("session ended with %v, want errWSClosed", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session still running 5s after the agent's connection dropped")
	}
	select {
	case <-closeHandlerRan:
		t.Fatal("close handler ran on an abnormal close; this test no longer covers the frameless case")
	default:
	}
}

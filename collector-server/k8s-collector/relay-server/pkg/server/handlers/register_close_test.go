package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"golang.org/x/sync/errgroup"

	"nudgebee/relay-server/pkg/models"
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

// TestReadAgentMessageSkipsOversizedMessage pins the per-message limit on the
// agent's websocket: a reply over the limit is discarded and reported with its
// request_id, and the messages after it on the same connection still arrive.
// That is what lets the register reader fail one request instead of dropping
// the agent and every other request in flight to it.
func TestReadAgentMessageSkipsOversizedMessage(t *testing.T) {
	const limit = 1024
	big := strings.Repeat("x", 3*limit+oversizedTailBytes)
	messages := []string{
		`{"request_id":"small-1","data":"ok"}`,
		`{"request_id":"big-head","status_code":200,"data":"` + big + `"}`,
		`{"request_id":"small-2","data":"ok"}`,
		// request_id after the payload, and a decoy inside it.
		`{"data":"` + big + `\"request_id\":\"decoy\"","request_id":"big-tail"}`,
		// Go map key order: request_id after the payload, before status_code.
		`{"action":"run","data":"` + big + `","request_id":"big-middle","status_code":200}`,
		`{"data":"` + big + `"}`,
		// No envelope id; a nested one must not be taken for it.
		`{"action":"datasource_inventory","data":{"blob":"` + big + `","items":[{"request_id":"nested"}]}}`,
		`{"request_id":"small-3","data":"ok"}`,
	}

	type result struct {
		raw  []byte
		over *oversizedMessage
		err  error
	}
	results := make(chan result, len(messages))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			results <- result{err: err}
			return
		}
		defer ws.Close() // nolint:errcheck
		for range messages {
			raw, over, err := readAgentMessage(ws, limit, nil)
			results <- result{raw, over, err}
			if err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	client, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	resp.Body.Close()    // nolint:errcheck
	defer client.Close() // nolint:errcheck
	for _, m := range messages {
		if err := client.WriteMessage(websocket.TextMessage, []byte(m)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	wantOver := map[int]string{1: "big-head", 3: "big-tail", 4: "big-middle", 5: "", 6: ""}
	for i, m := range messages {
		var got result
		select {
		case got = <-results:
		case <-time.After(5 * time.Second):
			t.Fatalf("message %d: no result", i)
		}
		if got.err != nil {
			t.Fatalf("message %d: read error %v; the connection should survive an oversized message", i, got.err)
		}
		id, oversized := wantOver[i]
		if !oversized {
			if got.over != nil || string(got.raw) != m {
				t.Fatalf("message %d: got (%q, %+v), want it returned whole", i, got.raw, got.over)
			}
			continue
		}
		if got.over == nil || got.raw != nil {
			t.Fatalf("message %d: got (%d bytes, %+v), want it reported as oversized", i, len(got.raw), got.over)
		}
		if got.over.RequestID != id {
			t.Errorf("message %d: RequestID = %q, want %q", i, got.over.RequestID, id)
		}
		if got.over.Size != int64(len(m)) {
			t.Errorf("message %d: Size = %d, want %d", i, got.over.Size, len(m))
		}
	}
}

// TestSetReadLimitDropsConnection records why readAgentMessage does not use
// gorilla's SetReadLimit: one message over that limit closes the whole
// connection, so the next message — another request's reply — never arrives.
func TestSetReadLimitDropsConnection(t *testing.T) {
	errs := make(chan error, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			errs <- err
			return
		}
		defer ws.Close() // nolint:errcheck
		ws.SetReadLimit(1024)
		for range 2 {
			_, _, err := ws.ReadMessage()
			errs <- err
		}
	}))
	defer srv.Close()

	client, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	resp.Body.Close()    // nolint:errcheck
	defer client.Close() // nolint:errcheck
	_ = client.WriteMessage(websocket.TextMessage, []byte(strings.Repeat("x", 2048)))
	_ = client.WriteMessage(websocket.TextMessage, []byte(`{"request_id":"other"}`))

	for i := range 2 {
		select {
		case err := <-errs:
			if !errors.Is(err, websocket.ErrReadLimit) {
				t.Fatalf("read %d: err = %v, want ErrReadLimit on every read after the first oversized message", i, err)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("read %d: no result", i)
		}
	}
}

// TestOversizedReplyFailsRequest checks the reply handed to the waiting
// request: an AgentResponse with a 4xx status_code, which llm-server reports
// as the command's failure, naming the limit.
func TestOversizedReplyFailsRequest(t *testing.T) {
	raw := oversizedReply(&oversizedMessage{RequestID: "corr-1", Size: 484 << 20}, 32<<20)
	var ar models.AgentResponse
	if err := json.Unmarshal(raw, &ar); err != nil {
		t.Fatalf("unmarshal %s: %v", raw, err)
	}
	if ar.RequestID != "corr-1" || ar.StatusCode != http.StatusRequestEntityTooLarge || ar.Action != "error" {
		t.Errorf("reply = %+v, want request_id corr-1, status 413, action error", ar)
	}
	for _, want := range []string{"484.0 MiB", "32.0 MiB message limit"} {
		if !strings.Contains(ar.Data, want) {
			t.Errorf("data %q does not mention %q", ar.Data, want)
		}
	}
}

func TestTailWriterKeepsLastBytes(t *testing.T) {
	tw := &tailWriter{max: 4}
	for _, p := range []string{"ab", "cde", "", "fghijk", "l"} {
		if n, err := tw.Write([]byte(p)); n != len(p) || err != nil {
			t.Fatalf("Write(%q) = %d, %v", p, n, err)
		}
	}
	if got := string(tw.buf); got != "ijkl" {
		t.Errorf("tail = %q, want %q", got, "ijkl")
	}
}

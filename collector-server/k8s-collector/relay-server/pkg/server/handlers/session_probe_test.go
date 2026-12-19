package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/tidwall/gjson"
	"golang.org/x/sync/errgroup"
)

// fastProbe returns a sessionProbe with test-sized timings whose agent is
// answer: it is called with each probe's request ID and reports whether the
// agent replies to it.
func fastProbe(answer func(n int) bool) (*sessionProbe, *[]string) {
	var mu sync.Mutex
	var results []string
	replies := newReplyRouter()
	var n atomic.Int32
	p := &sessionProbe{
		interval:   10 * time.Millisecond,
		firstDelay: time.Millisecond,
		timeout:    20 * time.Millisecond,
		maxMisses:  3,
		replies:    replies,
		sign:       func(b []byte) []byte { return b },
		record: func(r string) {
			mu.Lock()
			results = append(results, r)
			mu.Unlock()
		},
	}
	p.send = func(msg []byte) {
		if answer(int(n.Add(1))) {
			id := gjson.GetBytes(msg, "request_id").String()
			replies.route(id, []byte(`{"request_id":"`+id+`","status_code":404}`))
		}
	}
	return p, &results
}

func TestSessionProbeEndsSessionAfterConsecutiveMisses(t *testing.T) {
	// Answers the first two probes, then nothing.
	p, results := fastProbe(func(n int) bool { return n <= 2 })
	err := p.run(context.Background())
	if !errors.Is(err, errSessionUnresponsive) {
		t.Fatalf("run = %v, want errSessionUnresponsive", err)
	}
	if got, want := strings.Join(*results, ","), "ok,ok,miss,miss,miss"; got != want {
		t.Errorf("results = %s, want %s", got, want)
	}
}

func TestSessionProbeMissStreakResetsOnAnswer(t *testing.T) {
	// Two misses, an answer (an error reply counts), two misses, an answer...
	// never three in a row.
	p, results := fastProbe(func(n int) bool { return n%3 == 0 })
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if err := p.run(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("run = %v, want it to keep running until the context ends", err)
	}
	if len(*results) < 6 {
		t.Fatalf("only %d probes ran: %v", len(*results), *results)
	}
}

func TestSessionProbeDisabled(t *testing.T) {
	p, _ := fastProbe(func(int) bool { return false })
	p.interval = 0
	if err := p.run(context.Background()); err != nil {
		t.Fatalf("run = %v, want nil when disabled", err)
	}
}

func TestProbePayloadIsHighPriorityPing(t *testing.T) {
	raw := probePayload("probe-1")
	if got := gjson.GetBytes(raw, "request_id").String(); got != "probe-1" {
		t.Errorf("request_id = %q", got)
	}
	if got := gjson.GetBytes(raw, "body.action_name").String(); got != "ping" {
		t.Errorf("action_name = %q, want ping", got)
	}
	if ts := gjson.GetBytes(raw, "body.timestamp").Int(); time.Since(time.Unix(ts, 0)) > time.Minute {
		t.Errorf("body.timestamp = %d, want now; the Python agent rejects a stale one", ts)
	}
	if !gjson.GetBytes(raw, "body.action_params.high_priority").Bool() {
		t.Error("probe is not high_priority; a busy normal pool on the agent would make it miss")
	}
}

// TestUnresponsiveSessionClosesSocket reproduces the shape of #43173 end to
// end over a real websocket: the agent keeps its socket alive with pings but
// answers no message. The probe must end the session AND close the socket —
// the reader is blocked in NextReader with its deadline refreshed by every
// agent ping, so only the closer goroutine (as in RegisterHandler) unblocks
// it. The agent seeing its read fail is what makes it redial.
func TestUnresponsiveSessionClosesSocket(t *testing.T) {
	result := make(chan error, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			result <- err
			return
		}
		defer ws.Close() // nolint:errcheck
		ws.SetPingHandler(func(data string) error {
			ws.SetReadDeadline(time.Now().Add(time.Second)) // nolint:errcheck
			return ws.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
		})

		var wsMu sync.Mutex
		replies := newReplyRouter()
		eg, egCtx := errgroup.WithContext(context.Background())
		eg.Go(func() error { // closer, as in RegisterHandler
			<-egCtx.Done()
			ws.Close() // nolint:errcheck
			return nil
		})
		eg.Go(func() error { // reader
			for {
				ws.SetReadDeadline(time.Now().Add(time.Second)) // nolint:errcheck
				_, raw, err := ws.ReadMessage()
				if err != nil {
					return fmt.Errorf("ws read error: %w", err)
				}
				replies.route(gjson.GetBytes(raw, "request_id").String(), raw)
			}
		})
		probe := &sessionProbe{
			interval:   20 * time.Millisecond,
			firstDelay: time.Millisecond,
			timeout:    50 * time.Millisecond,
			maxMisses:  3,
			replies:    replies,
			sign:       func(b []byte) []byte { return b },
			record:     func(string) {},
			send: func(msg []byte) {
				wsMu.Lock()
				defer wsMu.Unlock()
				_ = ws.WriteMessage(websocket.TextMessage, msg)
			},
		}
		eg.Go(func() error { return probe.run(egCtx) })
		result <- eg.Wait()
	}))
	defer srv.Close()

	agent, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	resp.Body.Close()   // nolint:errcheck
	defer agent.Close() // nolint:errcheck

	// The agent pings every 100ms — well inside the relay's read deadline —
	// and reads (so pongs are processed) but never answers a message.
	agentReadErr := make(chan error, 1)
	go func() {
		for {
			if _, _, err := agent.ReadMessage(); err != nil {
				agentReadErr <- err
				return
			}
		}
	}()
	stopPinging := make(chan struct{})
	defer close(stopPinging)
	go func() {
		ticker := time.NewTicker(100 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stopPinging:
				return
			case <-ticker.C:
				_ = agent.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second))
			}
		}
	}()

	select {
	case err := <-result:
		if !errors.Is(err, errSessionUnresponsive) {
			t.Fatalf("session ended with %v, want errSessionUnresponsive", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("session still open 5s after the agent stopped answering")
	}
	select {
	case err := <-agentReadErr:
		t.Logf("agent read ended: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("agent's socket still open after the session ended; it would never redial")
	}
}

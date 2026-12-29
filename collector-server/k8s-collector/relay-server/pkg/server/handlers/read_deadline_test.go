package handlers

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestReadTimeoutFor(t *testing.T) {
	const configured = 15 * time.Second
	for _, tc := range []struct {
		agentType, version string
		want               time.Duration
	}{
		{"k8s", "0.1.33-rc-4", configured},
		{"k8s", "v0.2.0", configured},
		{"k8s", "0.0.124", legacyReadTimeout},
		{"k8s", "", legacyReadTimeout},
		{"proxy", "0.1.5", configured},
		{"proxy", "", configured},
	} {
		if got := readTimeoutFor(tc.agentType, tc.version, configured); got != tc.want {
			t.Errorf("readTimeoutFor(%q, %q) = %s, want %s", tc.agentType, tc.version, got, tc.want)
		}
	}
}

// TestReadDeadlineBoundsSilenceNotMessageTime sends one message in frames
// spaced well inside the read timeout but taking several timeouts in all. With
// the deadline pushed out as bytes arrive the read succeeds; without it, it
// times out mid-message.
func TestReadDeadlineBoundsSilenceNotMessageTime(t *testing.T) {
	const (
		timeout = 300 * time.Millisecond
		gap     = 100 * time.Millisecond
		frames  = 10
	)
	chunk := bytes.Repeat([]byte("x"), 8192) // over gorilla's write buffer: one frame each

	for _, tc := range []struct {
		name     string
		progress bool
		wantErr  bool
	}{
		{"deadline extended on progress", true, false},
		{"fixed deadline", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			type result struct {
				n   int
				err error
			}
			done := make(chan result, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := upgrader.Upgrade(w, r, nil)
				if err != nil {
					done <- result{err: err}
					return
				}
				defer ws.Close()                                                 // nolint:errcheck
				extend := func() { ws.SetReadDeadline(time.Now().Add(timeout)) } // nolint:errcheck
				extend()
				var onProgress func()
				if tc.progress {
					onProgress = extend
				}
				raw, _, err := readAgentMessage(ws, 1<<20, onProgress)
				done <- result{len(raw), err}
			}))
			defer srv.Close()

			client, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
			if err != nil {
				t.Fatalf("dial: %v", err)
			}
			resp.Body.Close()    // nolint:errcheck
			defer client.Close() // nolint:errcheck

			go func() {
				wr, err := client.NextWriter(websocket.TextMessage)
				if err != nil {
					return
				}
				for i := 0; i < frames; i++ {
					if _, err := wr.Write(chunk); err != nil {
						return
					}
					time.Sleep(gap)
				}
				wr.Close() // nolint:errcheck
			}()

			select {
			case got := <-done:
				if tc.wantErr && got.err == nil {
					t.Fatalf("read succeeded after %d bytes; want a timeout", got.n)
				}
				if !tc.wantErr && (got.err != nil || got.n != frames*len(chunk)) {
					t.Fatalf("read = %d bytes, err %v; want %d bytes", got.n, got.err, frames*len(chunk))
				}
			case <-time.After(5 * time.Second):
				t.Fatal("no result")
			}
		})
	}
}

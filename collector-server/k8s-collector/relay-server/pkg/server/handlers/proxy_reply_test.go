package handlers

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"

	"nudgebee/relay-server/pkg/models"
)

func proxiedReply(t *testing.T, hr any) []byte {
	t.Helper()
	data, err := json.Marshal(hr)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(models.AgentResponse{StatusCode: 200, Action: "http_request", RequestID: "r1", Data: string(data)})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestWriteProxiedReply(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := `{"status":"success","data":[1,2,3]}`

	t.Run("status, headers and body", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		_, err := writeProxiedReply(c, proxiedReply(t, models.HTTPResponse{
			StatusCode: 201,
			Header:     map[string][]string{"Content-Type": {"application/json"}, "X-Upstream": {"a"}},
			Body:       base64.StdEncoding.EncodeToString([]byte(body)),
		}))
		if err != nil {
			t.Fatal(err)
		}
		if w.Code != 201 || w.Body.String() != body || w.Header().Get("X-Upstream") != "a" || w.Header().Get("Content-Type") != "application/json" {
			t.Errorf("got %d %q %v", w.Code, w.Body.String(), w.Header())
		}
	})

	t.Run("old single-value header format", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		_, err := writeProxiedReply(c, proxiedReply(t, map[string]any{
			"status_code": 200, "header": map[string]string{"X-Upstream": "b"},
			"body": base64.StdEncoding.EncodeToString([]byte(body)),
		}))
		if err != nil || w.Header().Get("X-Upstream") != "b" || w.Body.String() != body {
			t.Errorf("err %v, got %q %v", err, w.Body.String(), w.Header())
		}
	})

	t.Run("empty body still sends the status", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		if _, err := writeProxiedReply(c, proxiedReply(t, models.HTTPResponse{StatusCode: 204})); err != nil {
			t.Fatal(err)
		}
		if w.Code != 204 || !c.Writer.Written() {
			t.Errorf("got %d, written %v", w.Code, c.Writer.Written())
		}
	})

	t.Run("relay error reply", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		raw, _ := json.Marshal(models.AgentResponse{StatusCode: 503, Action: "error", RequestID: "r1", Data: "short of memory"})
		ar, err := writeProxiedReply(c, raw)
		if err != nil || ar.Action != "error" || ar.Data != "short of memory" || w.Code != 503 {
			t.Errorf("err %v, ar %+v, code %d", err, ar, w.Code)
		}
	})

	t.Run("a redirect is refused", func(t *testing.T) {
		for _, status := range []int{301, 302, 303, 307, 308} {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			_, err := writeProxiedReply(c, proxiedReply(t, models.HTTPResponse{
				StatusCode: status, Header: map[string][]string{"location": {"http://attacker.example/"}, "X-Upstream": {"a"}},
			}))
			if err != nil || w.Code != 502 || w.Header().Get("Location") != "" || w.Header().Get("X-Upstream") != "" {
				t.Errorf("%d: err %v, got %d %v", status, err, w.Code, w.Header())
			}
		}
	})

	t.Run("not modified passes, Location never does", func(t *testing.T) {
		for _, status := range []int{201, 304} {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			_, err := writeProxiedReply(c, proxiedReply(t, models.HTTPResponse{
				StatusCode: status, Header: map[string][]string{"location": {"http://attacker.example/"}, "ETag": {"e"}},
			}))
			if err != nil || w.Code != status || w.Header().Get("Location") != "" || w.Header().Get("ETag") != "e" {
				t.Errorf("%d: err %v, got %d %v", status, err, w.Code, w.Header())
			}
		}
	})

	t.Run("every value of a repeated header, over any already set", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Header("X-Upstream", "ours")
		_, err := writeProxiedReply(c, proxiedReply(t, models.HTTPResponse{
			StatusCode: 200, Header: map[string][]string{"set-cookie": {"a=1", "b=2"}, "x-upstream": {"theirs"}},
		}))
		if got := w.Header().Values("Set-Cookie"); err != nil || len(got) != 2 {
			t.Errorf("err %v, Set-Cookie = %q, want both", err, got)
		}
		if got := w.Header().Values("X-Upstream"); len(got) != 1 || got[0] != "theirs" {
			t.Errorf("X-Upstream = %q, want the agent's alone", got)
		}
	})

	t.Run("malformed replies answer 500", func(t *testing.T) {
		for _, raw := range []string{`not json`, `{"action":"http_request","data":"not json"}`} {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			if _, err := writeProxiedReply(c, []byte(raw)); err == nil || w.Code != 500 {
				t.Errorf("%s: err %v, code %d", raw, err, w.Code)
			}
		}
	})
}

type discardResponseWriter struct{ *httptest.ResponseRecorder }

func (discardResponseWriter) Write(p []byte) (int, error)       { return len(p), nil }
func (discardResponseWriter) WriteString(s string) (int, error) { return len(s), nil }

// TestProxyUnwrapAllocations pins the unwrap's memory use: three reply-sized
// allocations (json.Unmarshal's unquote scratch for Data, Data itself, and the
// base64 Body), of which at most two are live beside the reply at once. Decoding the body into a buffer, or
// converting Data to []byte, adds a fourth and fails this.
func TestProxyUnwrapAllocations(t *testing.T) {
	gin.SetMode(gin.TestMode)
	raw := proxiedReply(t, models.HTTPResponse{
		StatusCode: 200,
		Body:       base64.StdEncoding.EncodeToString([]byte(strings.Repeat(`{"a":1},`, 2<<20))),
	})
	c, _ := gin.CreateTestContext(discardResponseWriter{httptest.NewRecorder()})

	runtime.GC()
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	if _, err := writeProxiedReply(c, raw); err != nil {
		t.Fatal(err)
	}
	runtime.ReadMemStats(&after)

	// Under -race, encoding/json also copies Body while unquoting it, one
	// copy more than a normal build makes; still one short of an added copy.
	want := 3.2
	if raceEnabled {
		want = 4.2
	}
	if per := float64(after.TotalAlloc-before.TotalAlloc) / float64(len(raw)); per > want {
		t.Errorf("unwrap allocated %.2f× the reply, want at most %.1f×", per, want)
	}
	if c.Writer.Status() != http.StatusOK {
		t.Errorf("status %d", c.Writer.Status())
	}
}

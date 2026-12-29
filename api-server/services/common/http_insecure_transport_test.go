package common

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type recordingTransport struct{ calls int }

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.calls++
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("ok")), Request: req, Header: http.Header{}}, nil
}

// A caller's own transport survives InsecureSkipVerify: replacing it with a
// TLS-tweaked default would send the request straight to the target.
func TestInsecureSkipVerify_KeepsCallerTransport(t *testing.T) {
	rt := &recordingTransport{}
	resp, err := HttpGet("https://unreachable.invalid/x", HttpWithClient(&http.Client{Transport: rt}), HttpWithInsecureSkipVerify())
	if err != nil {
		t.Fatalf("request: %v", err)
	}
	_ = resp.Body.Close()
	if rt.calls != 1 {
		t.Fatalf("caller transport used %d times, want 1", rt.calls)
	}
}

// Without a caller transport, InsecureSkipVerify still reaches a self-signed server.
func TestInsecureSkipVerify_DefaultClientStillSkipsVerification(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }))
	defer srv.Close()

	resp, err := HttpGet(srv.URL, HttpWithInsecureSkipVerify())
	if err != nil {
		t.Fatalf("self-signed server with InsecureSkipVerify: %v", err)
	}
	_ = resp.Body.Close()
	resp, err = HttpGet(srv.URL)
	if err == nil {
		_ = resp.Body.Close()
		t.Fatal("without InsecureSkipVerify the self-signed certificate must be refused")
	}
}

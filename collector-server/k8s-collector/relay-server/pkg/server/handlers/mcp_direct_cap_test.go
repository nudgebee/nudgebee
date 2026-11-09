package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestExecuteMCPHTTPResponseCap pins the cap on an MCP server's response: a
// successful one over it fails as too large, while an error response over it
// keeps its status, cut short, so the caller still learns why it failed.
func TestExecuteMCPHTTPResponseCap(t *testing.T) {
	big := strings.Repeat("x", mcpMaxResponseBytes+10)
	for _, tc := range []struct {
		status  int
		wantErr bool
	}{{http.StatusOK, true}, {http.StatusUnauthorized, false}} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(tc.status)
			_, _ = w.Write([]byte(big))
		}))
		orig := mcpHTTPClient
		mcpHTTPClient = srv.Client() // the production client refuses loopback
		data, status, err := executeMCPHTTP(context.Background(), srv.URL, []byte(`{}`), "", []byte(`{}`))
		mcpHTTPClient = orig
		srv.Close()
		if tc.wantErr {
			if !errors.Is(err, errMCPResponseTooLarge) {
				t.Errorf("status %d: err = %v, want errMCPResponseTooLarge", tc.status, err)
			}
			continue
		}
		if err != nil || status != tc.status || len(data) != mcpMaxResponseBytes {
			t.Errorf("status %d: got (%d bytes, %d, %v), want the status and a body cut to the cap", tc.status, len(data), status, err)
		}
	}
}

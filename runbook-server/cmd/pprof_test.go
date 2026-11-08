package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// The profiler fetches /debug/pprof/heap?gc=1 for a Go heap profile.
func TestPprofMuxServesTheHeapProfile(t *testing.T) {
	rec := httptest.NewRecorder()
	pprofMux().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/debug/pprof/heap?gc=1", nil))
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
		t.Fatalf("heap profile: status %d, %d bytes", rec.Code, rec.Body.Len())
	}
}

func TestIsLoopback(t *testing.T) {
	for host, want := range map[string]bool{"127.0.0.1": true, "::1": true, "localhost": true, "": false, "0.0.0.0": false, "10.0.0.5": false} {
		if got := isLoopback(host); got != want {
			t.Errorf("isLoopback(%q) = %v, want %v", host, got, want)
		}
	}
}

// "off" is how an operator disables the listener: an empty env var cannot,
// because viper falls back to the default for empty values.
func TestStartPprofServerOff(t *testing.T) {
	for _, addr := range []string{"off", "OFF", ""} {
		startPprofServer(addr) // returns without starting anything; must not panic
	}
}

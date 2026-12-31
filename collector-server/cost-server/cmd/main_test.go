package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestServiceToken(t *testing.T) {
	const token = "s3cret-token"
	allocation := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }

	cases := []struct {
		name       string
		configured string
		path       string
		sent       string
		want       int
	}{
		{"allocation without token", token, "/allocation/compute", "", http.StatusUnauthorized},
		{"allocation with wrong token", token, "/allocation/compute", "wrong", http.StatusUnauthorized},
		{"allocation with token prefix", token, "/allocation/compute", token[:4], http.StatusUnauthorized},
		{"allocation with token", token, "/allocation/compute", token, http.StatusOK},
		{"pprof index without token", token, "/debug/pprof/", "", http.StatusUnauthorized},
		{"pprof heap without token", token, "/debug/pprof/heap", "", http.StatusUnauthorized},
		{"pprof cmdline without token", token, "/debug/pprof/cmdline", "", http.StatusUnauthorized},
		{"pprof cmdline with token", token, "/debug/pprof/cmdline", token, http.StatusOK},
		{"status without token", token, "/status", "", http.StatusOK},
		{"unknown path without token", token, "/nope", "", http.StatusUnauthorized},
		{"no token configured, none sent", "", "/allocation/compute", "", http.StatusUnauthorized},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.path, nil)
			if tc.sent != "" {
				req.Header.Set(serviceTokenHeader, tc.sent)
			}
			rec := httptest.NewRecorder()
			newHandler(tc.configured, allocation).ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Errorf("GET %s = %d, want %d", tc.path, rec.Code, tc.want)
			}
		})
	}
}

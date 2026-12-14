package main

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// pprof is served only with the service token, and not at all when no token is configured (SR-067).
func TestRegisterPprof(t *testing.T) {
	gin.SetMode(gin.TestMode)
	get := func(token, header string) int {
		r := gin.New()
		registerPprof(r, token)
		req := httptest.NewRequest(http.MethodGet, "/debug/pprof/cmdline", nil)
		if header != "" {
			req.Header.Set("X-ACTION-TOKEN", header)
		}
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec.Code
	}

	assert.Equal(t, http.StatusNotFound, get("", ""))
	assert.Equal(t, http.StatusNotFound, get("", "anything"))
	assert.Equal(t, http.StatusUnauthorized, get("secret", ""))
	assert.Equal(t, http.StatusUnauthorized, get("secret", "wrong"))
	assert.Equal(t, http.StatusOK, get("secret", "secret"))
}

package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nudgebee/tickets-server/common"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

const testServiceToken = "test-service-token"

func serve(t *testing.T, method, path, token string) int {
	t.Helper()
	gin.SetMode(gin.TestMode)
	req := httptest.NewRequest(method, path, strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("X-ACTION-TOKEN", token)
	}
	w := httptest.NewRecorder()
	newRouter().ServeHTTP(w, req)
	return w.Code
}

func setServiceToken(t *testing.T, token string) {
	t.Helper()
	old := common.Config.ServiceApiServerToken
	t.Cleanup(func() { common.Config.ServiceApiServerToken = old })
	common.Config.ServiceApiServerToken = token
}

// Every API route and the pprof endpoints need the service token; /health does
// not. Built with the same router main serves (#43649).
func TestServiceTokenIsRequired(t *testing.T) {
	setServiceToken(t, testServiceToken)
	for _, path := range []string{"/tickets/list", "/tickets/rpc/list-configs", "/tickets/add-configuration", "/tickets/rpc/get-attachment"} {
		assert.Equal(t, http.StatusUnauthorized, serve(t, http.MethodPost, path, ""), path)
		assert.Equal(t, http.StatusUnauthorized, serve(t, http.MethodPost, path, "wrong"), path)
	}
	assert.Equal(t, http.StatusUnauthorized, serve(t, http.MethodGet, "/debug/pprof/", ""), "pprof")
	assert.Equal(t, http.StatusOK, serve(t, http.MethodGet, "/health", ""), "health")
}

// With the token a request reaches its handler: an empty list request is the
// handler's own 400, not the middleware's 401.
func TestServiceTokenAdmitsTheCaller(t *testing.T) {
	setServiceToken(t, testServiceToken)
	assert.Equal(t, http.StatusBadRequest, serve(t, http.MethodPost, "/tickets/list", testServiceToken))
}

// Fail closed: an unset token must never mean "no check".
func TestEmptyConfiguredTokenRefusesEverything(t *testing.T) {
	setServiceToken(t, "")
	assert.Equal(t, http.StatusUnauthorized, serve(t, http.MethodPost, "/tickets/list", ""))
	assert.Equal(t, http.StatusOK, serve(t, http.MethodGet, "/health", ""))
}

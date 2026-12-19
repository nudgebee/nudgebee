package routes

import (
	"crypto/subtle"
	"net/http"

	"nudgebee/tickets-server/common"

	"github.com/gin-gonic/gin"
)

// serviceTokenHeader carries the shared service token, the same header the app
// gateway and the other services send.
const serviceTokenHeader = "X-ACTION-TOKEN"

// ServiceTokenMiddleware refuses every request that does not carry the service
// token (ACTION_API_SERVER_TOKEN), except GET /health. Before it, anything that
// could reach ticket-server inside the cluster could call it as any tenant.
// Every caller sends the token since #43810: the app gateway, and
// llm-server, runbook-server and api-server through their ticket-server
// helpers. main refuses to start without a token; if one is still unset here,
// everything is refused: it must never mean "no check".
//
// Install it before pprof.Register, or /debug/pprof stays open: gin binds
// middleware to the routes registered after Use.
func ServiceTokenMiddleware() gin.HandlerFunc {
	return func(c *gin.Context) {
		if c.Request.Method == http.MethodGet && c.Request.URL.Path == "/health" {
			c.Next()
			return
		}
		want := common.Config.ServiceApiServerToken
		got := c.GetHeader(serviceTokenHeader)
		if want == "" || subtle.ConstantTimeCompare([]byte(got), []byte(want)) != 1 {
			c.AbortWithStatusJSON(http.StatusUnauthorized, gin.H{"error": "missing or invalid service token"})
			return
		}
		c.Next()
	}
}

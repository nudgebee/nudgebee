package utils

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/relay-server/pkg/models"
)

// A redirect in an agent's reply is not passed on by the HTTP fallback either:
// the relay's caller would follow it with the relay secret.
func TestFallbacksRefuseAgentRedirects(t *testing.T) {
	const target = "http://redirect.example/"
	gin.SetMode(gin.TestMode)
	useFallbackAllowed(t, "127.0.0.1/32")

	redirector := httptest.NewServer(http.RedirectHandler(target, http.StatusTemporaryRedirect))
	defer redirector.Close()

	// The Grafana fallback gets the upstream's status and headers inside the
	// agent's own 200 reply.
	inner, err := json.Marshal(models.HTTPResponse{StatusCode: http.StatusFound, Header: map[string][]string{"Location": {target}}})
	require.NoError(t, err)
	outer, err := json.Marshal(models.AgentResponse{Data: string(inner)})
	require.NoError(t, err)
	wrapped := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(outer)
	}))
	defer wrapped.Close()

	for name, call := range map[string]func(c *gin.Context){
		"request": func(c *gin.Context) {
			FallbackPost(c, *slog.Default(), redirector.URL, map[string]string{})
		},
		"terminal": func(c *gin.Context) {
			FallbackWS(c, *slog.Default(), redirector.URL, models.InteractiveShellRequest{})
		},
		"grafana": func(c *gin.Context) {
			FallbackGrafana(c, slog.Default(), wrapped.URL, models.HTTPRequest{})
		},
	} {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
			call(c)
			assert.Equal(t, http.StatusBadGateway, rec.Code)
			assert.Empty(t, rec.Header().Get("Location"))
		})
	}
}

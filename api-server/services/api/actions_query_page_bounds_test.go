package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// A table query over RPC with a page size or offset above the caps is refused
// with 400 before it reaches the database (#43351). Numbers arrive as float64,
// as they do from a decoded JSON body.
func TestHandleQueryActionRejectsOversizedPages(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := map[string]map[string]any{
		"limit above the cap":  {"limit": float64(10001)},
		"offset above the cap": {"limit": float64(10), "offset": float64(100001)},
		"absurd limit":         {"limit": float64(1_000_000_000)},
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			input["columns"] = []any{"id"}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/rpc/test", nil)

			handleQueryAction(&ActionRequest{Action: ActionRequestAction{Name: "recommendations_v2"}, Input: input}, c, nil, nil, slog.Default())

			assert.Equal(t, http.StatusBadRequest, rec.Code)
			assert.Contains(t, rec.Body.String(), "maximum")
		})
	}
}

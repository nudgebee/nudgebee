package api

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
)

// A database failure answers 500 with a generic message; a caller's mistake
// keeps its 400 and its own message.
func TestRespondErrorStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := map[string]struct {
		err      error
		want     int
		wantBody string
	}{
		"caller mistake":   {errors.New("agents: agent name already exists"), 400, "agents: agent name already exists"},
		"database failure": {fmt.Errorf("create agent: %w", &pq.Error{Code: "08006", Message: "connection lost"}), 500, "agents: request failed"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			respondError(c, tc.err, "agents: request failed")
			assert.Equal(t, tc.want, rec.Code)
			assert.Contains(t, rec.Body.String(), tc.wantBody)
			assert.NotContains(t, rec.Body.String(), "connection lost")
		})
	}
}

// A client that went away makes Postgres cancel the statement and report a bare
// 57014; that is not a server failure, so it keeps the 400.
func TestRespondErrorAbandonedRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Request = httptest.NewRequest("POST", "/rpc/agents", nil).WithContext(ctx)
	respondError(c, &pq.Error{Code: "57014", Message: "canceling statement due to user request"}, "agents: request failed")
	assert.Equal(t, 400, rec.Code)
}

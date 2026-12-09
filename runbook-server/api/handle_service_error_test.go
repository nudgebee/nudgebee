package api

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"testing"

	"nudgebee/runbook/common"

	"github.com/gin-gonic/gin"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
)

// A database failure answers 500 with the generic message only; a typed error
// keeps its own code and message; anything else keeps the 400 with its text.
func TestHandleServiceErrorStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := map[string]struct {
		err      error
		want     int
		wantBody string
	}{
		"plain error":      {errors.New("auto optimize not found in account"), 400, "failed to list workflows: auto optimize not found in account"},
		"typed not found":  {common.ErrorNotFound("workflow not found"), 404, "workflow not found"},
		"typed internal":   {common.ErrorInternal("workflow store unavailable"), 500, "workflow store unavailable"},
		"database failure": {fmt.Errorf("list workflows: %w", &pq.Error{Code: "08006", Message: "connection lost"}), 500, "failed to list workflows"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			assert.True(t, handleServiceError(c, tc.err, "failed to list workflows"))
			assert.Equal(t, tc.want, rec.Code)
			assert.Contains(t, rec.Body.String(), tc.wantBody)
			assert.NotContains(t, rec.Body.String(), "connection lost")
		})
	}
}

// A client that went away makes Postgres cancel the statement and report a bare
// 57014; that is not a server failure, so it keeps the 400.
func TestHandleServiceErrorAbandonedRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Request = httptest.NewRequest("POST", "/rpc/workflows", nil).WithContext(ctx)
	handleServiceError(c, &pq.Error{Code: "57014", Message: "canceling statement due to user request"}, "failed to list workflows")
	assert.Equal(t, 400, rec.Code)
}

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

	"nudgebee/services/common"
)

// An internal cause answers a generic 500; every other error keeps its 400
// and its own text, as it did before RespondError existed.
func TestRespondErrorStatus(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := map[string]struct {
		err      error
		want     int
		wantBody string
	}{
		"caller mistake":   {errors.New("tenant_id is required"), 400, "tenant_id is required"},
		"database failure": {fmt.Errorf("get tenant: %w", &pq.Error{Code: "08006", Message: "connection lost"}), 500, "internal server error"},
		"timeout":          {fmt.Errorf("get tenant: %w", context.DeadlineExceeded), 500, "internal server error"},
		"typed internal":   {common.ErrorInternal("Error updating user role"), 500, "Error updating user role"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			RespondError(c, tc.err)
			assert.Equal(t, tc.want, rec.Code)
			assert.Contains(t, rec.Body.String(), tc.wantBody)
			assert.NotContains(t, rec.Body.String(), "connection lost")
		})
	}
}

// A request the client abandoned is not a server failure.
func TestRespondErrorAbandonedRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.Request = httptest.NewRequest("POST", "/rpc/x", nil).WithContext(ctx)
	RespondError(c, &pq.Error{Code: "57014", Message: "canceling statement due to user request"})
	assert.Equal(t, 400, rec.Code)
}

package handlers

import (
	"errors"
	"log/slog"
	"net/http"

	"nudgebee/relay-server/pkg/mq"
	"nudgebee/relay-server/pkg/utils"

	"github.com/gin-gonic/gin"
)

// refuseDuplicateRequestID answers 409 when the RPC client refused a call
// because another call with the same request ID is still waiting for its
// reply, and reports whether it did. Retrying with a fresh ID succeeds.
func refuseDuplicateRequestID(c *gin.Context, logger *slog.Logger, err error, requestID string) bool {
	if !errors.Is(err, mq.ErrDuplicateCorrID) {
		return false
	}
	logger.Warn("refused request: same request_id already in flight", "request_id", requestID)
	c.JSON(http.StatusConflict, utils.BuildError(http.StatusConflict, "a request with this request_id is already in flight"))
	return true
}

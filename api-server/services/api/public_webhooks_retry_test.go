package api

import (
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// A delivery that could not be checked or stored gets 503, so the sender retries
// it instead of dropping it as a bad request (Azure Monitor does not retry 400).
func TestWebhookAnswersUncheckedDeliveryWith503(t *testing.T) {
	gin.SetMode(gin.TestMode)
	mock := mockMetastore(t)
	mock.ExpectQuery("from integrations i").WillReturnError(errors.New("connection refused"))
	router := gin.New()
	router.POST("/api/webhooks/azure-monitor", genericWebhookHandler("azure_monitor", nil, nil, slog.Default()))
	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/webhooks/azure-monitor?token=abc", strings.NewReader(`{}`)))
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, rec.Body.String())
}

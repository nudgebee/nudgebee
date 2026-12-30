package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

// A webhook sender with a missing or unknown token gets 401, so it can tell a bad
// credential from a bad payload (which stays 400).
func TestWebhookRejectsMissingOrUnknownTokenWith401(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for name, url := range map[string]string{
		"missing token": "/api/webhooks/event",
		"unknown token": "/api/webhooks/event?token=nope",
	} {
		t.Run(name, func(t *testing.T) {
			mock := mockMetastore(t)
			mock.ExpectQuery("from integrations i").WillReturnRows(sqlmock.NewRows([]string{"id", "tenant_id", "cloud_account_id", "type"}))
			router := gin.New()
			router.POST("/api/webhooks/event", genericWebhookHandler("event_webhook", nil, nil, slog.Default()))
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, url, strings.NewReader(`{}`)))
			assert.Equal(t, http.StatusUnauthorized, rec.Code, rec.Body.String())
		})
	}
}

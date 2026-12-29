package api

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/internal/database"
	"nudgebee/services/recommendation"
)

// An export over the row cap is refused before any file is built (#44642), with
// the same shape as the other #44642 refusals: 400, a message, and a code a client
// can branch on.
func TestExportOverTheRowCapIsA400WithACode(t *testing.T) {
	gin.SetMode(gin.TestMode)
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(string, string) error { return nil })))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	database.RegisterDatabaseManagerHook(database.Metastore, func() (*database.DatabaseManager, error) {
		return &database.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}, nil
	})
	t.Cleanup(func() { database.RegisterDatabaseManagerHook(database.Metastore, nil) })

	rows := sqlmock.NewRows([]string{"recommendation", "estimated_savings", "status", "updated_at", "namespace", "account_name"})
	at := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	for i := 0; i < recommendation.MaxExportRows+1; i++ {
		rows.AddRow([]byte(`{"controller_name":"api","type":"Deployment"}`), 12.5, "Open", at, "default", "prod-cluster")
	}
	mock.ExpectQuery("").WillReturnRows(rows)

	body, _ := json.Marshal(map[string]any{
		"action":            map[string]any{"name": "recommendation_export"},
		"input":             map[string]any{"request": map[string]any{"account_id": "acc-1", "category": "K8sSpotRecommendation", "format": "csv"}},
		"session_variables": map[string]any{"role": "admin"},
	})
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/export/recommendations", bytes.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")

	handleExportRecommendations(c, nil, nil, slog.Default())

	require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
	var got struct {
		Message string `json:"message"`
		Code    string `json:"code"`
		MaxRows int    `json:"max_rows"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &got))
	assert.Equal(t, "export_too_many_rows", got.Code)
	assert.Equal(t, recommendation.MaxExportRows, got.MaxRows)
	assert.Contains(t, got.Message, "apply more filters")
}

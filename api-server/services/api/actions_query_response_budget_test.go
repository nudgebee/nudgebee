package api

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"nudgebee/services/config"
	"nudgebee/services/internal/database"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A table query whose rows come to more than the response byte budget is refused
// with 413 and a message that says how to narrow it (#44642), and nothing in the
// request body can raise the budget: it is not part of the decoded request.
func TestHandleQueryActionRefusesOversizedResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := config.Config.QueryMaxResponseBytes
	t.Cleanup(func() { config.Config.QueryMaxResponseBytes = prev })

	run := func(t *testing.T, budget int) *httptest.ResponseRecorder {
		t.Helper()
		config.Config.QueryMaxResponseBytes = budget

		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(string, string) error { return nil })))
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		hook := func() (*database.DatabaseManager, error) {
			return &database.DatabaseManager{Db: sqlx.NewDb(db, "postgresql")}, nil
		}
		for _, source := range []database.DatabaseManagerType{database.Metastore, database.MetastoreReadOnly} {
			database.RegisterDatabaseManagerHook(source, hook)
		}
		t.Cleanup(func() {
			database.RegisterDatabaseManagerHook(database.Metastore, nil)
			database.RegisterDatabaseManagerHook(database.MetastoreReadOnly, nil)
		})
		rows := sqlmock.NewRows([]string{"account_id"})
		for i := 0; i < 5; i++ {
			rows.AddRow(strings.Repeat("a", 1000))
		}
		mock.ExpectQuery("").WillReturnRows(rows)

		// Every spelling a body could use to name the budget, including "-",
		// which the decoder used to match against a `json:"-"` field.
		huge := float64(1 << 40)
		input := map[string]any{
			"columns":            []any{"account_id"},
			"limit":              float64(10),
			"MaxResponseBytes":   huge,
			"max_response_bytes": huge,
			"maxResponseBytes":   huge,
			"-":                  huge,
		}
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/rpc/test", nil)
		handleQueryAction(&ActionRequest{
			Action:           ActionRequestAction{Name: "events_v2"},
			Input:            input,
			SessionVariables: map[string]any{"role": "admin"},
		}, c, nil, nil, slog.Default())
		return rec
	}

	t.Run("over the budget: 413 with a way out", func(t *testing.T) {
		rec := run(t, 2500)
		assert.Equal(t, http.StatusRequestEntityTooLarge, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "Request fewer rows or columns")
		assert.NotContains(t, rec.Body.String(), "Unable to execute query")
	})

	t.Run("within the budget: answered", func(t *testing.T) {
		rec := run(t, 10_000)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

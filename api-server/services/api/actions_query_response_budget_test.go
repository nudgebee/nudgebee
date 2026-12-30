package api

import (
	"encoding/json"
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

// queryEventsV2 sends a query for events_v2.account_id through handleQueryAction,
// with sqlmock returning one row per cell, under the given response byte budget.
// The body names the budget every way it could, including "-", which the decoder
// used to match against a `json:"-"` field: none of them may raise it.
func queryEventsV2(t *testing.T, budget int, cells ...string) *httptest.ResponseRecorder {
	t.Helper()
	prev := config.Config.QueryMaxResponseBytes
	t.Cleanup(func() { config.Config.QueryMaxResponseBytes = prev })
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
	for _, cell := range cells {
		rows.AddRow(cell)
	}
	mock.ExpectQuery("").WillReturnRows(rows)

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

// A table query whose rows come to more than the response byte budget is refused
// with 400, code query_response_too_large and a message that says how to narrow it
// (#44642), and nothing in the request body can raise the budget: it is not part of
// the decoded request.
func TestHandleQueryActionRefusesOversizedResponses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	fiveCells := []string{strings.Repeat("a", 1000), strings.Repeat("a", 1000), strings.Repeat("a", 1000), strings.Repeat("a", 1000), strings.Repeat("a", 1000)}

	t.Run("over the budget: 400 with a code and a way out", func(t *testing.T) {
		rec := queryEventsV2(t, 2500, fiveCells...)
		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), `"code":"query_response_too_large"`)
		assert.Contains(t, rec.Body.String(), "Request fewer rows or columns")
		assert.NotContains(t, rec.Body.String(), "Unable to execute query")
	})

	t.Run("within the budget: answered", func(t *testing.T) {
		rec := queryEventsV2(t, 10_000, fiveCells...)
		assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	})
}

// The budget counts a row as the JSON this handler actually writes for it, not as
// json.Marshal would (#44794 review): at a budget of exactly the row's bytes in the
// body the page is answered, and one byte less refuses it. If the response encoder
// changes (c.PureJSON, another JSON library, HTML escaping off), the row's bytes
// stop matching the count and this fails instead of the budget drifting silently.
func TestQueryBudgetCountsTheRowAsTheHandlerWritesIt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cell := `<script>alert("x")</script> & "quoted" back\slash` + "\n\ttab \x01 \u2028 café 日本"

	rec := queryEventsV2(t, 1<<30, cell)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body struct {
		Rows []json.RawMessage `json:"rows"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body))
	require.Len(t, body.Rows, 1)
	written := len(body.Rows[0])

	assert.Equal(t, http.StatusOK, queryEventsV2(t, written, cell).Code, "a budget of exactly the row's written bytes answers")
	assert.Equal(t, http.StatusBadRequest, queryEventsV2(t, written-1, cell).Code, "one byte less refuses")
}

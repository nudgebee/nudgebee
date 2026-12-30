package query

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	sqlmock "github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The budget counts a row as the JSON the RPC sends, so it and the app gateway's
// 50 MiB upstream cap measure the same bytes (#44785 review).
func TestRowJSONBytes(t *testing.T) {
	exact := map[string]map[string]any{
		"plain text":       {"id": "abc", "title": "hello world"},
		"quotes and slash": {"raw": `{"a":"b\\c","d":["e"]}`},
		"html-escaped":     {"url": "http://p/graph?g0.expr=up%3E1&g0.tab=1 <b>x</b>"},
		"control chars":    {"log": "line1\nline2\r\tend\x00\x1f\b\f"},
		"unicode":          {"msg": "café — 日本 \u2028 \u2029 😀"},
		"invalid utf-8":    {"bad": "a\xffb\xc3"},
		"null and bool":    {"missing": nil, "ok": true},
		"bytes as base64":  {"blob": []byte(strings.Repeat("x", 100))},
		"empty row":        {},
	}
	for name, row := range exact {
		t.Run(name, func(t *testing.T) {
			want, err := json.Marshal(row)
			require.NoError(t, err)
			assert.Equal(t, len(want), rowJSONBytes(row), "%s", want)
		})
	}

	t.Run("numbers and times are never under-counted", func(t *testing.T) {
		row := map[string]any{"count": int64(-9223372036854775808), "ratio": 1.0 / 3, "started": time.Now()}
		want, err := json.Marshal(row)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, rowJSONBytes(row), len(want))
	})
}

func TestMaxResponseBytes(t *testing.T) {
	prev := config.Config.QueryMaxResponseBytes
	t.Cleanup(func() { config.Config.QueryMaxResponseBytes = prev })

	for _, unset := range []int{0, -1} {
		config.Config.QueryMaxResponseBytes = unset
		assert.Equal(t, DefaultMaxResponseBytes, MaxResponseBytes(), "unset or non-positive falls back to the default")
	}
	config.Config.QueryMaxResponseBytes = 8 << 20
	assert.Equal(t, 8<<20, MaxResponseBytes())

	assert.Equal(t, "Query result is larger than about 50 MiB. Request fewer rows or columns.", ResponseTooLargeMessage(DefaultMaxResponseBytes))
	assert.Contains(t, ResponseTooLargeMessage(1000), "about 1 MiB", "a budget under 1 MiB still names a size")
}

// wideRows returns n rows of one text column, each `size` bytes.
// wideRows returns n rows of one text cell of size bytes: as JSON, {"raw":"x…"} is
// size+10 bytes. The engine casts columns to text, so cells arrive as strings.
func wideRows(n, size int) *sqlmock.Rows {
	rows := sqlmock.NewRows([]string{"raw"})
	for i := 0; i < n; i++ {
		rows.AddRow(strings.Repeat("x", size))
	}
	return rows
}

func TestExecuteSqlQueryResponseBudget(t *testing.T) {
	newMock := func(t *testing.T) sqlmock.Sqlmock {
		t.Helper()
		db, mock, err := sqlmock.New()
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		useMetastore(t, sqlx.NewDb(db, "postgresql"))
		return mock
	}

	t.Run("rows past the budget are refused, not returned", func(t *testing.T) {
		mock := newMock(t)
		mock.ExpectQuery("select raw").WillReturnRows(wideRows(10, 1000))

		rows, err := executeSqlQueryWithBudget(context.Background(), database.Metastore, "select raw", nil, 10, 2500)

		assert.Nil(t, rows)
		require.ErrorIs(t, err, ErrResponseTooLarge)
		assert.NotErrorIs(t, err, ErrQueryCancelled, "going over budget is not the caller leaving")
		assert.Contains(t, err.Error(), "in 3 rows", "it stops at the first row over the budget")
	})

	t.Run("a result within the budget is returned whole", func(t *testing.T) {
		mock := newMock(t)
		mock.ExpectQuery("select raw").WillReturnRows(wideRows(10, 1000))

		rows, err := executeSqlQueryWithBudget(context.Background(), database.Metastore, "select raw", nil, 10, 10*1010)

		require.NoError(t, err)
		assert.Len(t, rows, 10)
	})

	t.Run("no budget (internal callers) reads everything", func(t *testing.T) {
		mock := newMock(t)
		mock.ExpectQuery("select raw").WillReturnRows(wideRows(10, 1000))

		rows, err := executeSqlQuery(context.Background(), database.Metastore, "select raw", nil, 10)

		require.NoError(t, err)
		assert.Len(t, rows, 10)
	})
}

// ExecuteQuery hands the refusal to its caller as ErrResponseTooLarge, with a
// response error that is a client error (400), never the generic 5xx that
// queryErrorsMessage would mask as "Unable to execute query".
func TestExecuteQueryReturnsResponseTooLarge(t *testing.T) {
	run := func(t *testing.T, budget int) (QueryResponse, error) {
		t.Helper()
		db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(string, string) error { return nil })))
		require.NoError(t, err)
		t.Cleanup(func() { _ = db.Close() })
		useMetastore(t, sqlx.NewDb(db, "postgresql"))
		rows := sqlmock.NewRows([]string{"account_id"})
		for i := 0; i < 5; i++ {
			rows.AddRow(strings.Repeat("a", 1000))
		}
		mock.ExpectQuery("").WillReturnRows(rows)

		reqCtx := security.NewRequestContext(context.Background(), security.NewSecurityContextForSuperAdmin(), nil, nil, nil)
		req := QueryRequest{
			Table:   "events_v2",
			Columns: fromStringColsToQueryCols([]string{"account_id"}),
			Limit:   10,
		}
		if budget == 0 {
			return ExecuteQuery(reqCtx, req)
		}
		return ExecuteQueryWithBudget(reqCtx, req, budget)
	}

	t.Run("over budget", func(t *testing.T) {
		resp, err := run(t, 2500)
		require.ErrorIs(t, err, ErrResponseTooLarge)
		require.Len(t, resp.Errors, 1)
		assert.Equal(t, http.StatusBadRequest, resp.Errors[0].Code)
		assert.Less(t, resp.Errors[0].Code, 500)
		assert.Contains(t, resp.Errors[0].Message, "Request fewer rows or columns")
		assert.Empty(t, resp.Rows)
	})

	t.Run("ExecuteQuery (internal callers) is unlimited", func(t *testing.T) {
		resp, err := run(t, 0)
		require.NoError(t, err)
		assert.Empty(t, resp.Errors)
		assert.Len(t, resp.Rows, 5)
	})
}

// TestExecuteSqlQueryBudgetStopsPostgres_DB checks what no mock can: that going
// over the budget cancels the statement on the server instead of rows.Close
// reading the rest of the result off the connection, and that the pool still
// serves the next query. The statement would stream 100,000 rows of 1 MiB
// (about 100 GB) if it were drained. DB-gated: skips when no database is reachable.
func TestExecuteSqlQueryBudgetStopsPostgres_DB(t *testing.T) {
	db := connectTestMetastore(t)

	marker := "nb44642_" + uuid.NewString()[:8]
	huge := fmt.Sprintf("select repeat('x', 1048576) as raw from generate_series(1, 100000) /* %s */", marker)
	stillRunning := func() int {
		var n int
		require.NoError(t, db.Get(&n,
			`select count(*) from pg_stat_activity where pid <> pg_backend_pid() and state = 'active' and query like '%' || $1 || '%'`, marker))
		return n
	}

	started := time.Now()
	rows, err := executeSqlQueryWithBudget(context.Background(), database.Metastore, huge, nil, 100000, 5*1024*1024)
	elapsed := time.Since(started)

	assert.Nil(t, rows)
	require.ErrorIs(t, err, ErrResponseTooLarge, "got: %v", err)
	assert.NotErrorIs(t, err, ErrQueryCancelled)
	assert.Less(t, elapsed, 10*time.Second, "the read must stop at the budget, not drain the result")
	t.Logf("refused after %s: %v", elapsed, err)

	assert.Eventually(t, func() bool { return stillRunning() == 0 }, 5*time.Second, 100*time.Millisecond,
		"Postgres is still running the statement after the budget was hit")

	again, err := executeSqlQuery(context.Background(), database.Metastore, "select 1 as n", nil, 1)
	require.NoError(t, err)
	assert.Len(t, again, 1)
}

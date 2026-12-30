package tools

import (
	"encoding/json"
	"nudgebee/llm/tools/core"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestPostgresErrorHint_Patterns pins the postgres-side hint discriminator —
// the same shape as kubectlErrorHint (issue #32240) but tuned to the postgres
// 30-day error distribution sampled 2026-06-22 (148/193 errors matched the
// 400-wrapped-in-500 shape) plus unrecoverable target-unavailable signals.
func TestPostgresErrorHint_Patterns(t *testing.T) {
	cases := []struct {
		name     string
		rawError string
		want     string // substring expected in hint; "" = no hint
	}{
		{
			name:     "relay 500 wraps a proxy db_query 400 Bad Request — dominant shape",
			rawError: `Error: Server returned 500: {"error":"proxy agent db_query failed: status: 400 Bad Request","result":null}`,
			want:     "relay rejected this postgres query",
		},
		{
			name:     "relay 500 wraps a different proxy db_query 400 phrasing",
			rawError: `Error: Server returned 500: {"error":"proxy db_query error: status: 400 Bad Request","result":""}`,
			want:     "relay rejected this postgres query",
		},
		{
			name:     "shim 500 wraps the legacy findings-not-found parser bail",
			rawError: `Error: Server returned 500: {"error":"findings field not found or is nil from data","result":null}`,
			want:     "response shape the parser didn't recognize",
		},
		{
			name:     "agent not connected reply — non-retryable target hint",
			rawError: "agent not connected: the Nudgebee agent that serves this target is not connected, so no command can run on it. Report that this target is unavailable for inspection.",
			want:     "Do not retry this target",
		},
		{
			name:     "missing integration on target account — non-retryable target hint",
			rawError: "GCP account gcp-prod has no integration for postgres_query_execute; it cannot be checked there",
			want:     "Do not retry this target",
		},
		{
			name: "real SQL execution error (column does not exist) — NO hint, the raw " +
				"message is already actionable for the LLM (e.g. 'column \"total_time\" does not exist')",
			rawError: `Error: Server returned 500: {"error":"proxy db_query error: query execution failed: ERROR: column \"total_time\" does not exist (SQLSTATE 42703)","result":""}`,
			want:     "",
		},
		{
			name:     "permission denied — NO hint, raw SQLSTATE 42501 is already specific",
			rawError: `Error: Server returned 500: {"error":"proxy db_query error: query execution failed: ERROR: permission denied for table schema_migrations (SQLSTATE 42501)","result":""}`,
			want:     "",
		},
		{
			name:     "empty raw — no hint",
			rawError: "",
			want:     "",
		},
		{
			name:     "case-insensitive match on the 400-wrap shim",
			rawError: `error: server returned 500: {"error":"proxy agent db_query failed: status: 400 bad request"}`,
			want:     "relay rejected this postgres query",
		},
		// Decoupling guard: the hint must fire whether the error reaches us
		// shim-wrapped or directly from a parser. Same shape as the
		// kubectl-side guard added in PR #32243's Gemini review pass.
		{
			name:     "direct 400-Bad-Request error (no shim wrapper) — hint still fires",
			rawError: "postgres query failed: status: 400 Bad Request",
			want:     "relay rejected this postgres query",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := postgresErrorHint(c.rawError)
			if c.want == "" {
				assert.Empty(t, got, "expected no hint, got: %s", got)
				return
			}
			assert.Contains(t, got, c.want)
		})
	}
}

// TestWrapPostgresError_EnvelopeShape pins the JSON envelope shape on
// patterns that hit + verifies pass-through on patterns that don't.
func TestWrapPostgresError_EnvelopeShape(t *testing.T) {
	t.Run("400 wrap: envelope contains both hint and original_error", func(t *testing.T) {
		raw := `Error: Server returned 500: {"error":"proxy agent db_query failed: status: 400 Bad Request","result":null}`
		wrapped := wrapPostgresError(raw)
		assert.Contains(t, wrapped, `"error_hint"`)
		assert.Contains(t, wrapped, `"original_error"`)
		assert.Contains(t, wrapped, "relay rejected this postgres query")
		// The raw error must round-trip verbatim under original_error.
		var env map[string]string
		err := json.Unmarshal([]byte(wrapped), &env)
		assert.NoError(t, err)
		assert.Equal(t, raw, env["original_error"])
	})

	t.Run("agent not connected: specific non-retryable hint wins over generic CLI fallback", func(t *testing.T) {
		raw := "agent not connected: the Nudgebee agent that serves this target is not connected, so no command can run on it. Report that this target is unavailable for inspection."
		wrapped := wrapPostgresError(raw)
		var env map[string]string
		require.NoError(t, json.Unmarshal([]byte(wrapped), &env))
		assert.Contains(t, env["error_hint"], "Do not retry this target")
		assert.NotContains(t, env["error_hint"], "Correct THIS command", "must not emit generic CLI retry hint when target agent is disconnected")
		assert.Equal(t, raw, env["original_error"])
	})

	t.Run("datasource not registered on the proxy agent: non-retryable hint, no psql --help", func(t *testing.T) {
		raw := `Error: Server returned 500: {"error":"proxy db_query error: datasource 3f2b9c1e-0000-4000-8000-000000000001 not found","result":""}`
		wrapped := wrapPostgresError(raw)
		var env map[string]string
		require.NoError(t, json.Unmarshal([]byte(wrapped), &env))
		assert.Contains(t, env["error_hint"], "isn't registered on its Nudgebee proxy agent")
		assert.Contains(t, env["error_hint"], "Do not call this tool again for this connection")
		assert.Contains(t, env["error_hint"], "`instance`")
		assert.NotContains(t, env["error_hint"], "psql --help")
		assert.NotContains(t, env["error_hint"], "Correct THIS command")
		assert.Equal(t, raw, env["original_error"])
	})

	t.Run("no specific pattern match: generic CLI-recovery fallback fires when raw has CLI signal", func(t *testing.T) {
		// After wiring the generic fallback into wrapPostgresError, an
		// unrecognized error that still carries CLI signal (`error:`, `not a
		// valid`, `syntax error`, etc.) gets the universal "re-read the raw
		// output before switching commands" nudge instead of raw-passthrough.
		// The raw error still round-trip verbatim under original_error.
		raw := `Error: Server returned 500: {"error":"proxy db_query error: query execution failed: ERROR: column \"total_time\" does not exist","result":""}`
		wrapped := wrapPostgresError(raw)
		var env map[string]string
		require.NoError(t, json.Unmarshal([]byte(wrapped), &env))
		assert.Contains(t, env["error_hint"], "re-read the raw output")
		assert.Contains(t, env["error_hint"], "psql --help", "postgres tool must point at psql --help for the help ref")
		assert.Equal(t, raw, env["original_error"])
	})

	t.Run("truly opaque error (no CLI signal): raw passthrough preserved", func(t *testing.T) {
		// When the raw error carries no CLI signal (no `error:`, `unknown`,
		// `invalid`, `usage`, etc.), neither the specific hint nor the generic
		// fallback fires — raw passthrough is intentional.
		raw := "connection reset by peer"
		wrapped := wrapPostgresError(raw)
		assert.Equal(t, raw, wrapped)
	})

	t.Run("empty raw: pass-through empty", func(t *testing.T) {
		wrapped := wrapPostgresError("")
		assert.Equal(t, "", wrapped)
	})
}

func TestPostgresExecuteTool_InputSchemaAndArgExtraction(t *testing.T) {
	tool := PostgresExecuteTool{}
	schema := tool.InputSchema()
	assert.Equal(t, instanceProperty, schema.Properties["instance"])
	assert.Equal(t, [][]string{{"command", "query"}}, schema.RequiredOneOf)

	t.Run("extracts command and database from JSON Command with leading whitespace", func(t *testing.T) {
		q, db, err := extractSqlCallArgs(core.NBToolCallRequest{
			Command: `  {"command": "SELECT 1", "database": "analytics"}`,
		})
		require.NoError(t, err)
		assert.Equal(t, "SELECT 1", q)
		assert.Equal(t, "analytics", db)
	})

	t.Run("extracts query and database from markdown-fenced JSON Command with query key", func(t *testing.T) {
		q, db, err := extractSqlCallArgs(core.NBToolCallRequest{
			Command: "```json\n{\"query\": \"SELECT 2\", \"database\": \"analytics\"}\n```",
		})
		require.NoError(t, err)
		assert.Equal(t, "SELECT 2", q)
		assert.Equal(t, "analytics", db)
	})

	t.Run("strips sql markdown fence and runs contents as SQL without taking JSON path", func(t *testing.T) {
		q, db, err := extractSqlCallArgs(core.NBToolCallRequest{
			Command:   "```sql\nSELECT 1\n```",
			Arguments: map[string]any{"database": "analytics"},
		})
		require.NoError(t, err)
		assert.Equal(t, "SELECT 1", q)
		assert.Equal(t, "analytics", db)
	})

	t.Run("strips sql markdown fence containing JSONB literal without hijacking inner JSON", func(t *testing.T) {
		sqlWithJSONB := `SELECT * FROM events WHERE payload @> '{"query": "inner", "database": "wrong"}'`
		q, db, err := extractSqlCallArgs(core.NBToolCallRequest{
			Command: "```sql\n" + sqlWithJSONB + "\n```",
		})
		require.NoError(t, err)
		assert.Equal(t, sqlWithJSONB, q)
		assert.Empty(t, db)
	})

	t.Run("preserves plain SQL containing JSONB literals without hijacking inner JSON", func(t *testing.T) {
		sqlWithJSONB := `SELECT * FROM events WHERE payload @> '{"query": "inner", "database": "wrong"}'`
		q, db, err := extractSqlCallArgs(core.NBToolCallRequest{
			Command: sqlWithJSONB,
		})
		require.NoError(t, err)
		assert.Equal(t, sqlWithJSONB, q)
		assert.Empty(t, db)
	})

	t.Run("falls back to Arguments query and ignores non-string database without panicking", func(t *testing.T) {
		q, db, err := extractSqlCallArgs(core.NBToolCallRequest{
			Arguments: map[string]any{
				"query":    "SELECT now()",
				"database": 12345,
			},
		})
		require.NoError(t, err)
		assert.Equal(t, "SELECT now()", q)
		assert.Empty(t, db)
	})
}

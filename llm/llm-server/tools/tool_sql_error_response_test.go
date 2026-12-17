package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A failed query's output is psql's / sqlplus's error text, not CSV. It must
// reach the model unchanged, not reshaped into rows (#30401).
func TestSQLToolResponsesKeepErrorTextOnFailure(t *testing.T) {
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin()}
	errText := "ERROR:  permission denied for table users\nHINT:  grant SELECT to the reporting role"
	failed := errors.New("workspace command failed")
	require.NotEqual(t, errText, convertCsvToJsonString(ctx, errText, ','), "the CSV conversion must change this text, or this test proves nothing")

	var envelope struct {
		OriginalError string `json:"original_error"`
	}

	pg, err := postgresToolResponse(ctx, errText, false, failed)
	require.ErrorIs(t, err, failed)
	assert.Equal(t, core.NBToolResponseStatusError, pg.Status)
	require.NoError(t, json.Unmarshal([]byte(fmt.Sprint(pg.Data)), &envelope))
	assert.Equal(t, errText, envelope.OriginalError)

	envelope.OriginalError = ""
	pgPlan, _ := postgresToolResponse(ctx, errText, true, failed)
	require.NoError(t, json.Unmarshal([]byte(fmt.Sprint(pgPlan.Data)), &envelope), "a failed EXPLAIN is not wrapped as a plan")
	assert.Equal(t, errText, envelope.OriginalError)

	envelope.OriginalError = ""
	ora, err := oracleToolResponse(ctx, errText, failed)
	require.ErrorIs(t, err, failed)
	assert.Equal(t, core.NBToolResponseStatusError, ora.Status)
	require.NoError(t, json.Unmarshal([]byte(fmt.Sprint(ora.Data)), &envelope))
	assert.Equal(t, errText, envelope.OriginalError)

	empty, _ := postgresToolResponse(ctx, "", false, failed)
	assert.Equal(t, failed.Error(), empty.Data, "no output falls back to the error")
}

func TestSQLToolResponsesConvertRowsOnSuccess(t *testing.T) {
	ctx := core.NbToolContext{Ctx: security.NewRequestContextForSuperAdmin()}
	csv := "id,name\n1,alpha\n"

	pg, err := postgresToolResponse(ctx, csv, false, nil)
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusSuccess, pg.Status)
	assert.Equal(t, convertCsvToJsonString(ctx, csv, ','), pg.Data)

	plan, err := postgresToolResponse(ctx, `"Seq Scan"`, true, nil)
	require.NoError(t, err)
	assert.Equal(t, `[{"plan": "Seq Scan"}]`, plan.Data)

	ora, err := oracleToolResponse(ctx, csv, nil)
	require.NoError(t, err)
	assert.Equal(t, convertCsvToJsonString(ctx, csv, ','), ora.Data)
}

func TestWrapDbErrorAndExtractSqlCallArgsAcrossTools(t *testing.T) {
	tools := []struct {
		toolName   string
		targetName string
		wantHelp   string
		isSQL      bool
	}{
		{ToolExecutePostgresQuery, "Postgres", "psql --help", true},
		{ToolExecuteMySQLQuery, "MySQL", "mysql --help", true},
		{ToolExecuteMSSQLQuery, "MSSQL", "sqlcmd -?", true},
		{ToolExecuteOracleQuery, "Oracle", "sqlplus -H", true},
		{ToolExecuteClickhouseQuery, "ClickHouse", "clickhouse-client --help", true},
		{ToolMongoServerStatus, "MongoDB", "mongosh --help", false},
		{ToolMongoReplSetStatus, "MongoDB", "mongosh --help", false},
		{ToolMongoCurrentOp, "MongoDB", "mongosh --help", false},
		{ToolExecuteRedisCommand, "Redis", "redis-cli --help", false},
	}

	disconnectedRaw := "agent not connected: the Nudgebee agent that serves this target is not connected, so no command can run on it. Report that this target is unavailable for inspection."
	notRegisteredRaw := `Error: Server returned 500: {"error":"proxy db_query error: datasource 3f2b9c1e-0000-4000-8000-000000000001 not found","result":""}`
	cliSignalRaw := "ERROR: syntax error near 'FROM'"
	opaqueRaw := "connection reset by peer"

	for _, tc := range tools {
		t.Run(tc.toolName, func(t *testing.T) {
			// 1. Disconnected agent / missing integration gets the non-retryable target hint
			wrappedDisconnected := wrapDbError(disconnectedRaw, tc.toolName)
			var env map[string]string
			require.NoError(t, json.Unmarshal([]byte(wrappedDisconnected), &env))
			assert.Contains(t, env["error_hint"], "Do not retry this target")
			assert.Contains(t, env["error_hint"], tc.targetName)
			assert.NotContains(t, env["error_hint"], "Correct THIS command")
			assert.Equal(t, disconnectedRaw, env["original_error"])

			wrappedNotRegistered := wrapDbError(notRegisteredRaw, tc.toolName)
			env = nil
			require.NoError(t, json.Unmarshal([]byte(wrappedNotRegistered), &env))
			assert.Contains(t, env["error_hint"], "isn't registered on its Nudgebee proxy agent")
			assert.Contains(t, env["error_hint"], tc.targetName)
			assert.NotContains(t, env["error_hint"], tc.wantHelp)
			assert.Equal(t, notRegisteredRaw, env["original_error"])

			// 2. CLI-signal error gets the tool's specific help syntax
			wrappedSignal := wrapDbError(cliSignalRaw, tc.toolName)
			env = nil
			require.NoError(t, json.Unmarshal([]byte(wrappedSignal), &env))
			assert.Contains(t, env["error_hint"], tc.wantHelp)
			assert.Equal(t, cliSignalRaw, env["original_error"])

			// 3. Opaque error passes through unchanged
			assert.Equal(t, opaqueRaw, wrapDbError(opaqueRaw, tc.toolName))

			// 4. SQL tools share extractSqlCallArgs (fenced SQL, fenced JSON, non-string database)
			if tc.isSQL {
				q, db, err := extractSqlCallArgs(core.NBToolCallRequest{
					Command:   "```sql\nSELECT 1\n```",
					Arguments: map[string]any{"database": 999},
				})
				require.NoError(t, err)
				assert.Equal(t, "SELECT 1", q)
				assert.Empty(t, db, "non-string database must not panic")
			}
		})
	}
}

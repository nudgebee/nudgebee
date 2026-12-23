package tools

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
)

func captureRelayCommandWithConfigs(t *testing.T, module RelayJob, command string, raw bool, configs map[string]any, values ...core.ToolConfigValue) string {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reqCtx := security.NewRequestContext(context.Background(), security.NewSecurityContextForSuperAdmin(), logger, nil, nil)
	var captured string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if body, ok := req["body"].(map[string]any); ok {
			if params, ok := body["action_params"].(map[string]any); ok {
				captured, _ = params["command"].(string)
			}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"response": "1", "exit_code": 0}})
	}))
	defer srv.Close()
	orig := config.Config.RelayServerEndpoint
	config.Config.RelayServerEndpoint = srv.URL
	defer func() { config.Config.RelayServerEndpoint = orig }()
	toolCtx := core.NbToolContext{AccountId: "test-account", Ctx: reqCtx, ToolConfig: core.ToolConfig{Name: "ds", Values: values}}
	_, err := ExecuteContainerJob(toolCtx, module, command, "test-account", configs, raw)
	require.NoError(t, err)
	require.NotEmpty(t, captured, "relay received no command")
	return captured
}

// A database name given with the request reaches the ClickHouse client as one
// quoted word: shell syntax in it is not run and $VARIABLES are not expanded.
// The default still expands the k8s secret's CLICKHOUSE_DATABASE.
func TestClickhouseDatabaseNameIsQuoted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     bool
		configs map[string]any
		values  []core.ToolConfigValue
		want    string
	}{
		{"shell syntax from request", false, map[string]any{"database": "x; id"}, nil, `--database 'x; id' `},
		{"command substitution from request", true, map[string]any{"database": "$(id)"}, nil, `--database '$(id)' `},
		{"variable from request", false, map[string]any{"database": "$CLICKHOUSE_PASSWORD"}, nil, `--database '$CLICKHOUSE_PASSWORD' `},
		{"name from tool config", false, nil, []core.ToolConfigValue{{Name: "database", Value: "analytics"}}, `--database 'analytics' `},
		{"default from k8s secret", false, nil, nil, `--database ${CLICKHOUSE_DATABASE:-default} `},
	} {
		t.Run(tc.name, func(t *testing.T) {
			command := "SELECT 1"
			if tc.raw {
				command = "clickhouse-client --query 'SELECT 1'"
			}
			got := captureRelayCommandWithConfigs(t, RelayJobClickhouse, command, tc.raw, tc.configs, tc.values...)
			assert.Contains(t, got, tc.want)
		})
	}
}

// An Oracle service name given with the request is quoted in the sqlplus
// connect string, so $ORACLE_PASSWORD in it is not expanded into an error
// message. The default still expands the k8s secret's ORACLE_SERVICE.
func TestOracleServiceNameIsQuoted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		raw     bool
		command string
		configs map[string]any
		want    string
	}{
		{"variable from request", false, "SELECT 1 FROM dual", map[string]any{"database": "$ORACLE_PASSWORD"}, `:${ORACLE_PORT:-1521}/'$ORACLE_PASSWORD' <<'EOF'`},
		{"variable from workspace -d", true, `sqlplus -d "$ORACLE_PASSWORD" -Q "SELECT 1 FROM dual"`, nil, `:${ORACLE_PORT:-1521}/'$ORACLE_PASSWORD' <<'EOF'`},
		{"plain name", false, "SELECT 1 FROM dual", map[string]any{"database": "ORCL"}, `:${ORACLE_PORT:-1521}/'ORCL' <<'EOF'`},
		{"default from k8s secret", false, "SELECT 1 FROM dual", nil, `:${ORACLE_PORT:-1521}/$ORACLE_SERVICE <<'EOF'`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := captureRelayCommandWithConfigs(t, RelayJobOracle, tc.command, tc.raw, tc.configs)
			assert.Contains(t, got, tc.want)
		})
	}
}

// psql reads a database name containing = or :// as a connection string and
// connects where it says, with the integration's password. It is refused
// before anything is sent, whatever the caller and connection mode.
func TestPostgresDatabaseNameCannotBeConnectionString(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	reqCtx := security.NewRequestContext(context.Background(), security.NewSecurityContextForSuperAdmin(), logger, nil, nil)
	sent := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		sent++
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"data": map[string]any{"response": "1", "exit_code": 0}})
	}))
	defer srv.Close()
	orig := config.Config.RelayServerEndpoint
	config.Config.RelayServerEndpoint = srv.URL
	defer func() { config.Config.RelayServerEndpoint = orig }()

	for _, name := range []string{"host=other port=5432", "port=6432", "postgresql://other/app", "postgres://other/app"} {
		for command, raw := range map[string]bool{"psql -c 'SELECT 1'": true, "SELECT 1": false} {
			toolCtx := core.NbToolContext{AccountId: "test-account", Ctx: reqCtx, ToolConfig: core.ToolConfig{Name: "ds"}}
			_, err := ExecuteContainerJob(toolCtx, RelayJobPostgres, command, "test-account", map[string]any{"database": name}, raw)
			var blocked *CommandBlockedError
			require.ErrorAs(t, err, &blocked, "%s with %s", name, command)
			require.ErrorContains(t, err, "a connection string is not allowed")
		}
	}
	require.Zero(t, sent, "a refused command reached the relay")

	for _, name := range []string{"analytics", "my-db", "db$1", "Sales Reports"} {
		command := captureRelayCommandWithConfigs(t, RelayJobPostgres, "psql -c 'SELECT 1'", true, map[string]any{"database": name})
		require.Contains(t, command, " --dbname "+common.ShellEscape(name)+" ")
	}
}

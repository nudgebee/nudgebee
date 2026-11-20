package handlers

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// workspaceSQLCommand is what the workspace shim sends for each tool: the
// client name first. A bare statement is accepted only for psql, which wraps it.
var workspaceSQLCommand = map[string]string{
	"psql":       "SELECT 1",
	"mysql":      "mysql -e 'SELECT 1'",
	"clickhouse": "clickhouse client --query 'SELECT 1'",
}

func TestBuildWorkspaceAction_DbNameSanitization(t *testing.T) {
	cases := []struct {
		name     string
		tool     string
		dbName   string
		notInCmd string
	}{
		{"postgres injection", "psql", `mydb"; rm -rf /; echo "`, `rm -rf`},
		{"mysql injection", "mysql", "mydb; cat /etc/passwd", "cat /etc/passwd"},
		{"clickhouse injection", "clickhouse", "db$(whoami)", "$(whoami)"},
		{"postgres backtick", "psql", "db`id`", "`id`"},
		{"mysql semicolon", "mysql", "db;ls", ";ls"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"database": tc.dbName}
			_, params, err := buildWorkspaceAction(tc.tool, workspaceSQLCommand[tc.tool], nil, args, "shell:latest")
			assert.NoError(t, err)
			cmd, _ := params["command"].(string)
			assert.NotContains(t, cmd, tc.notInCmd,
				"sanitizeNameRe must strip dangerous characters from database name")
		})
	}
}

func TestBuildWorkspaceAction_DbNameAllUnsafe(t *testing.T) {
	cases := []struct {
		name string
		tool string
	}{
		{"postgres", "psql"},
		{"mysql", "mysql"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := map[string]any{"database": ";!@#"}
			_, params, err := buildWorkspaceAction(tc.tool, workspaceSQLCommand[tc.tool], nil, args, "shell:latest")
			assert.NoError(t, err)
			cmd, _ := params["command"].(string)
			assert.NotContains(t, cmd, "--dbname ", "empty sanitized name must not produce a dangling --dbname flag")
			assert.NotContains(t, cmd, "--database=", "empty sanitized name must not produce a dangling --database flag")
		})
	}
}

// With no database configured or requested, ClickHouse reads the k8s secret's
// CLICKHOUSE_DATABASE in the pod and falls back to "default".
func TestBuildWorkspaceAction_ClickHouseDatabaseFromSecret(t *testing.T) {
	_, params, err := buildWorkspaceAction("clickhouse", "clickhouse client --query 'SELECT 1'", nil, map[string]any{}, "shell:latest")
	assert.NoError(t, err)
	cmd, _ := params["command"].(string)
	assert.Contains(t, cmd, "--database ${CLICKHOUSE_DATABASE:-default}")

	_, params, err = buildWorkspaceAction("clickhouse", "clickhouse client --query 'SELECT 1'", nil, map[string]any{"database": "analytics"}, "shell:latest")
	assert.NoError(t, err)
	cmd, _ = params["command"].(string)
	assert.Contains(t, cmd, "--database analytics")
}

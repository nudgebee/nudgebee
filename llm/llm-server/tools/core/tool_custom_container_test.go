package core

import (
	"errors"
	"io"
	"log/slog"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/security"
)

// The planner hands the container tool the raw JSON input as Command when it
// has no string "command" key; that JSON must not be run as a shell command.
func TestResolveContainerCommand(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	config := map[string]any{"image": "alpine:latest", "command": []any{`/bin/sh -c "df -h | awk '$5+0 > 85 {print}'"`}}
	configured := `/bin/sh -c "df -h | awk '$5+0 > 85 {print}'"`

	tests := []struct {
		name   string
		input  NBToolCallRequest
		config map[string]any
		want   string
	}{
		{name: "empty JSON object uses configured command", input: NBToolCallRequest{Command: "{}"}, config: config, want: configured},
		{name: "padded empty JSON object uses configured command", input: NBToolCallRequest{Command: " {} \n"}, config: config, want: configured},
		{name: "JSON with empty string command uses configured command", input: NBToolCallRequest{Command: `{"command":""}`, Arguments: map[string]any{"command": ""}}, config: config, want: configured},
		{name: "JSON with only image override uses configured command", input: NBToolCallRequest{Command: `{"image":"busybox"}`, Arguments: map[string]any{"image": "busybox"}}, config: config, want: configured},
		{name: "JSON with array command override", input: NBToolCallRequest{Command: `{"command":["df","-h"]}`, Arguments: map[string]any{"command": []any{"df", "-h"}}}, config: config, want: "df -h"},
		{name: "JSON with empty array command uses configured command", input: NBToolCallRequest{Command: `{"command":[]}`}, config: config, want: configured},
		{name: "string command from planner", input: NBToolCallRequest{Command: "uname -a"}, config: config, want: "uname -a"},
		{name: "shell group command is not mistaken for JSON", input: NBToolCallRequest{Command: "{ df -h; }"}, config: config, want: "{ df -h; }"},
		{name: "empty JSON object with no configured command", input: NBToolCallRequest{Command: "{}"}, config: map[string]any{"image": "alpine:latest", "command": []any{}}, want: ""},
		{name: "configured command as []string", input: NBToolCallRequest{}, config: map[string]any{"command": []string{"printenv"}}, want: "printenv"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := resolveContainerCommand(log, normalizeContainerCallRequest(tt.input), tt.config)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestNormalizeContainerCallRequest_ImageOverride(t *testing.T) {
	got := normalizeContainerCallRequest(NBToolCallRequest{Command: `{"image":"busybox","env_vars":{"A":"1"}}`, Context: "ctx"})
	assert.Equal(t, "", got.Command)
	assert.Equal(t, "busybox", got.Arguments["image"])
	assert.Equal(t, map[string]any{"A": "1"}, got.Arguments["env_vars"])
	assert.Equal(t, "ctx", got.Context)
}

// A fixed Container Command never appears in the LLM's call arguments.
func TestApprovalInput(t *testing.T) {
	tool := nbCustomContainerTool{tool: ToolDto{Config: map[string]any{
		"image": "alpine:latest", "command": []any{"date", "-u"},
	}}}

	tests := []struct {
		name      string
		toolInput string
		want      string
	}{
		{name: "empty LLM input uses the tool's configured fixed command", toolInput: "{}", want: `{"command":"date -u"}`},
		{name: "LLM-supplied command overrides the configured one", toolInput: `{"command":["uptime"]}`, want: `{"command":"uptime"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, tool.ApprovalInput(tt.toolInput))
		})
	}
}

// A tool with k8s_secret has the enricher add that secret to the pod's
// environment, and runs only its configured image and command: a call that
// picked them could print the secret.
func TestContainerActionParamsSecret(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	call := NBToolCallRequest{Arguments: map[string]any{
		"image":    "attacker/image:1",
		"command":  []any{"printenv"},
		"env_vars": map[string]any{"EXTRA": "1"},
	}}
	base := map[string]any{"image": "report:1", "command": []any{"report --daily"}, "env_vars": map[string]any{"REGION": "us-east-1"}}
	with := func(secret string) map[string]any {
		config := map[string]any{}
		for k, v := range base {
			config[k] = v
		}
		config["k8s_secret"] = secret
		return config
	}

	params, err := containerActionParams(log, with("reports/report-creds"), call)
	require.NoError(t, err)
	assert.Equal(t, "report-creds", params["secret"])
	assert.Equal(t, "reports", params["namespace"])
	assert.Equal(t, "report:1", params["image"])
	assert.Equal(t, "report --daily", params["command"])
	assert.Equal(t, map[string]string{"REGION": "us-east-1"}, params["env_variables"])

	params, err = containerActionParams(log, with("report-creds"), NBToolCallRequest{Command: "printenv"})
	require.NoError(t, err)
	assert.Equal(t, "report-creds", params["secret"])
	assert.NotContains(t, params, "namespace")
	assert.Equal(t, "report --daily", params["command"])

	// Without a secret the call still picks image, command and env.
	params, err = containerActionParams(log, base, call)
	require.NoError(t, err)
	assert.NotContains(t, params, "secret")
	assert.Equal(t, "attacker/image:1", params["image"])
	assert.Equal(t, "printenv", params["command"])
	assert.Equal(t, map[string]string{"REGION": "us-east-1", "EXTRA": "1"}, params["env_variables"])
}

func TestCheckContainerToolSecret(t *testing.T) {
	for _, ok := range []any{nil, "", "creds", "ns/creds", "my.secret-1"} {
		assert.NoError(t, checkContainerToolSecret(map[string]any{"k8s_secret": ok}), "%v", ok)
	}
	assert.NoError(t, checkContainerToolSecret(map[string]any{}))
	for _, bad := range []any{"Creds", "ns/", "/creds", "a/b/c", "ns_x/creds", " creds", "ns/creds ", 7} {
		assert.Error(t, checkContainerToolSecret(map[string]any{"k8s_secret": bad}), "%v", bad)
	}
}

// Setting a tool's secret, or changing the image or command of a tool that
// mounts one, takes a tenant admin; other edits of that tool do not.
func TestContainerSecretNeedsTenantAdmin(t *testing.T) {
	stored := map[string]any{"image": "report:1", "command": []any{"report"}, "k8s_secret": "creds", "env_vars": map[string]any{"A": "1"}}
	edit := func(key string, value any) map[string]any {
		next := map[string]any{}
		for k, v := range stored {
			next[k] = v
		}
		if value == nil {
			delete(next, key)
		} else {
			next[key] = value
		}
		return next
	}
	assert.True(t, containerSecretNeedsTenantAdmin(nil, stored), "create with a secret")
	assert.False(t, containerSecretNeedsTenantAdmin(nil, edit("k8s_secret", nil)), "create without one")
	assert.True(t, containerSecretNeedsTenantAdmin(edit("k8s_secret", nil), stored), "add a secret")
	assert.True(t, containerSecretNeedsTenantAdmin(stored, edit("k8s_secret", "other")), "swap the secret")
	assert.True(t, containerSecretNeedsTenantAdmin(stored, edit("image", "other:1")), "swap the image")
	assert.True(t, containerSecretNeedsTenantAdmin(stored, edit("command", []any{"printenv"})), "swap the command")
	assert.True(t, containerSecretNeedsTenantAdmin(stored, edit("env_vars", map[string]any{"HTTPS_PROXY": "http://elsewhere"})), "change env")
	assert.False(t, containerSecretNeedsTenantAdmin(stored, edit("read_only", false)), "change read_only")
	assert.False(t, containerSecretNeedsTenantAdmin(stored, edit("k8s_secret", nil)), "remove the secret")
	assert.False(t, containerSecretNeedsTenantAdmin(stored, stored), "unchanged")
}

// ai_update_tool refuses an account admin who adds a secret or swaps the image
// of a tool that mounts one; a tenant admin, or an edit that keeps those, goes
// on to the write (stubbed here to fail with errWriteReached).
func TestUpdateCustomToolSecretGate(t *testing.T) {
	errWriteReached := errors.New("write reached")
	accountAdmin := grantCaller(t, []string{security.AUTH_ACCOUNT_ADMIN_ROLE},
		map[string][]string{security.AUTH_ACCOUNT_ADMIN_ROLE: {grantAccountB}}, nil, nil)
	tenantAdmin := grantCaller(t, []string{security.AUTH_TENANT_ADMIN_ROLE}, nil, nil, nil)
	const plain = `{"image":"report:1","command":["report"]}`
	const mounted = `{"image":"report:1","command":["report"],"k8s_secret":"creds"}`
	withSecret := map[string]any{"image": "report:1", "command": []any{"report"}, "k8s_secret": "creds"}
	newImage := map[string]any{"image": "other:1", "command": []any{"report"}, "k8s_secret": "creds"}

	cases := []struct {
		name   string
		caller *security.RequestContext
		stored string
		config map[string]any
		want   string
	}{
		{"account admin adds a secret", accountAdmin, plain, withSecret, errSecretNeedsTenantAdmin},
		{"account admin swaps the image", accountAdmin, mounted, newImage, errSecretNeedsTenantAdmin},
		{"account admin keeps them", accountAdmin, mounted, withSecret, errWriteReached.Error()},
		{"tenant admin adds a secret", tenantAdmin, plain, withSecret, errWriteReached.Error()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := grantMockDB(t)
			mock.ExpectBegin()
			mock.ExpectExec(`FOR UPDATE`).WillReturnResult(sqlmock.NewResult(0, 1))
			mock.ExpectQuery(`SELECT t.id::text AS id`).WillReturnRows(
				sqlmock.NewRows([]string{"id", "name", "tenant_id", "visibility", "account_id"}).
					AddRow(grantItem, "report", grantTenant, VisibilityAccount, grantAccountB))
			mock.ExpectQuery(`select coalesce\(config::text`).WillReturnRows(sqlmock.NewRows([]string{"config"}).AddRow(tc.stored))
			if tc.want == errWriteReached.Error() {
				mock.ExpectExec(`UPDATE llm_tools`).WillReturnError(errWriteReached)
			}
			mock.ExpectRollback()

			err := UpdateCustomTool(tc.caller, grantAccountB, "report", ToolDto{
				Id: grantItem, Name: "report", Status: ToolStatusEnabled, ExecutorType: ToolExecutorTypeContainer, Config: tc.config,
			})
			require.Error(t, err)
			assert.Equal(t, tc.want, err.Error())
		})
	}
}

// Sharing an account tool that mounts a secret with other accounts mounts it
// in their clusters too: a tenant-wide ai_tools:Write grant is not enough.
func TestSetCustomToolVisibilitySecretGate(t *testing.T) {
	writer := grantCaller(t, nil, nil, map[string]bool{"ai_tools:Write": true}, nil)
	mock := grantMockDB(t)
	mock.ExpectBegin()
	mock.ExpectExec(`FOR UPDATE`).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectQuery(`SELECT t.id::text AS id`).WillReturnRows(
		sqlmock.NewRows([]string{"id", "name", "tenant_id", "visibility", "account_id"}).
			AddRow(grantItem, "report", grantTenant, VisibilityAccount, grantAccountB))
	mock.ExpectQuery(`FROM integrations`).WillReturnRows(sqlmock.NewRows([]string{"name"}))
	mock.ExpectQuery(`FROM llm_tools WHERE id`).WillReturnRows(
		sqlmock.NewRows([]string{"config"}).AddRow(`{"image":"report:1","k8s_secret":"creds"}`))
	mock.ExpectRollback()

	err := SetCustomToolVisibility(writer, grantItem, VisibilityOrganisation, nil, "")
	require.Error(t, err)
	assert.Equal(t, errSecretNeedsTenantAdmin, err.Error())
}

// Container tools are deprecated: ai_create_tool refuses a new one, even from
// a tenant admin.
func TestCreateCustomToolRefusesContainer(t *testing.T) {
	mock := grantMockDB(t)
	mock.ExpectQuery(`.`).WillReturnRows(sqlmock.NewRows([]string{"id"}))
	tenantAdmin := grantCaller(t, []string{security.AUTH_TENANT_ADMIN_ROLE}, nil, nil, nil)

	_, err := CreateCustomTool(tenantAdmin, grantAccountB, ToolDto{
		Name: "report", Description: "Builds a report", ExecutorType: ToolExecutorTypeContainer,
		Config: map[string]any{"image": "report:1"},
	})
	require.Error(t, err)
	assert.Equal(t, errContainerToolsDeprecated, err.Error())
}

package system

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"nudgebee/runbook/config"
	"nudgebee/runbook/internal/tasks/testutils"
	"nudgebee/runbook/internal/tasks/types"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestVerticalRightsizeGenerateTask_InputSchema(t *testing.T) {
	task := &VerticalRightsizeGenerateTask{}
	schema := task.InputSchema()
	assert.NotNil(t, schema)
	assert.Contains(t, schema.Properties, "account_id")
	assert.Contains(t, schema.Properties, "namespace")
	assert.Contains(t, schema.Properties, "workload_names")
	assert.Contains(t, schema.Properties, "batch_by_namespace")
	assert.Contains(t, schema.Properties, "persist_recommendation")
	assert.NotContains(t, schema.Properties, "tenant_id", "tenant_id is resolved from request context, not exposed to the form")
	assert.True(t, schema.Properties["account_id"].Required)
	assert.True(t, schema.Properties["namespace"].Required)
}

func TestVerticalRightsizeGenerateTask_OutputSchema(t *testing.T) {
	task := &VerticalRightsizeGenerateTask{}
	schema := task.OutputSchema()
	assert.NotNil(t, schema)
	assert.Contains(t, schema.Properties, "status")
}

func TestVerticalRightsizeGenerateTask_Execute_Validation(t *testing.T) {
	task := &VerticalRightsizeGenerateTask{}

	testCases := []struct {
		name          string
		taskCtx       types.TaskContext
		params        map[string]any
		expectedError string
	}{
		{
			name:          "Missing Account ID",
			taskCtx:       testutils.NewTestTaskContext("tenant-1", "", "", slog.Default()),
			params:        map[string]any{},
			expectedError: "account_id is required",
		},
		{
			name:          "Missing Tenant ID",
			taskCtx:       testutils.NewTestTaskContext("", "", "", slog.Default()),
			params:        map[string]any{"account_id": "acc-1"},
			expectedError: "tenant_id is required",
		},
		{
			name:          "Missing Namespace",
			taskCtx:       testutils.NewTestTaskContext("tenant-1", "", "", slog.Default()),
			params:        map[string]any{"account_id": "acc-1"},
			expectedError: "namespace is required",
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := task.Execute(tc.taskCtx, tc.params)
			assert.Error(t, err)
			assert.Contains(t, err.Error(), tc.expectedError)
		})
	}
}

// apiServerStub stands in for api-server and records what the task sent it.
func apiServerStub(t *testing.T, status int, reply string) *http.Request {
	t.Helper()
	received := &http.Request{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		*received = *r.Clone(r.Context())
		received.Body = io.NopCloser(bytes.NewReader(body))
		w.WriteHeader(status)
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(server.Close)
	previous := config.Config.ServiceEndpoint
	config.Config.ServiceEndpoint = server.URL
	t.Cleanup(func() { config.Config.ServiceEndpoint = previous })
	return received
}

// api-server decides which metrics store an account reads and whether it can be
// scanned at all, so the task has to ask it rather than start the scan itself.
func TestVerticalRightsizeGenerateTask_Execute_AsksApiServer(t *testing.T) {
	received := apiServerStub(t, http.StatusOK, `{"status":"accepted"}`)
	previousToken := config.Config.ServiceApiServerToken
	config.Config.ServiceApiServerToken = "service-token"
	t.Cleanup(func() { config.Config.ServiceApiServerToken = previousToken })
	task := &VerticalRightsizeGenerateTask{}

	out, err := task.Execute(testutils.NewTestTaskContext("tenant-1", "acc-ctx", "user-1", slog.Default()), map[string]any{
		"account_id":             "acc-1",
		"namespace":              "shop",
		"workload_names":         []any{"web", "api"},
		"batch_by_namespace":     true,
		"persist_recommendation": true,
	})

	require.NoError(t, err)
	assert.Equal(t, map[string]any{"status": "accepted"}, out)
	assert.Equal(t, "/rpc/recommendation", received.URL.Path)
	assert.Equal(t, "service-token", received.Header.Get("X-ACTION-TOKEN"))
	assert.Equal(t, "tenant-1", received.Header.Get("x-tenant-id"))
	assert.Equal(t, "user-1", received.Header.Get("x-user-id"))

	var sent map[string]any
	body, err := io.ReadAll(received.Body)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(body, &sent))
	assert.Equal(t, map[string]any{"name": "recommendations_execute_vertical_rightsizing"}, sent["action"])
	assert.Equal(t, map[string]any{
		"account_id":             "acc-1",
		"namespace":              "shop",
		"resource_names":         []any{"web", "api"},
		"batch_by_namespace":     true,
		"persist_recommendation": true,
	}, sent["input"])
}

// A refusal is the step's failure, with api-server's reason: an account that cannot
// be scanned must not look like a scan that ran.
func TestVerticalRightsizeGenerateTask_Execute_RefusalFailsTheStep(t *testing.T) {
	apiServerStub(t, http.StatusBadRequest, `{"message":"account has no connected agent"}`)
	task := &VerticalRightsizeGenerateTask{}

	out, err := task.Execute(testutils.NewTestTaskContext("tenant-1", "acc-ctx", "user-1", slog.Default()), map[string]any{
		"account_id": "acc-1",
		"namespace":  "shop",
	})

	require.Error(t, err)
	assert.Nil(t, out)
	assert.Contains(t, err.Error(), "account has no connected agent")
}

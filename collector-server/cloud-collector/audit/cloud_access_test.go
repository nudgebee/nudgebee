package audit

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/collector/cloud/security"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testTenant  = "6f1c2a52-9d7e-4a51-8f0e-2b4f7a6c1d10"
	testUser    = "0b8e5f3c-1a2d-4c6e-9f7a-3d5b8e1c2a40"
	testAccount = "acct-1"
)

func newTestContext(t *testing.T, user string) *security.RequestContext {
	t.Helper()
	sc, err := security.NewSecurityContext(testTenant, user)
	require.NoError(t, err)
	return security.NewRequestContext(context.Background(), sc, slog.Default(), nil, nil)
}

// captureRows swaps the database insert for one that keeps the rows.
func captureRows(t *testing.T) *[]ResourceActionAudit {
	t.Helper()
	rows := &[]ResourceActionAudit{}
	original := insertCloudAccess
	insertCloudAccess = func(row ResourceActionAudit) error {
		*rows = append(*rows, row)
		return nil
	}
	t.Cleanup(func() { insertCloudAccess = original })
	return rows
}

func TestRecordCloudAccess_WhichRequestsAreStored(t *testing.T) {
	cases := []struct {
		name   string
		access CloudAccess
		stored bool
	}{
		{"credentials without a run", CloudAccess{Route: RouteCliCredentials}, true},
		{"credentials with a run", CloudAccess{Route: RouteCliCredentials, WorkflowRunID: "run-1"}, true},
		// llm-server's agent commands: llm_conversation_tool_calls records them.
		{"workspace command", CloudAccess{Route: RouteExecuteCliV2, Commands: []string{"aws s3 ls"}}, false},
		{"workspace command from an automation run", CloudAccess{Route: RouteExecuteCliV2, WorkflowRunID: "run-1", Commands: []string{"aws s3 ls"}}, true},
		{"command from an automation run", CloudAccess{Route: RouteExecuteCli, WorkflowRunID: "run-1", Commands: []string{"aws s3 ls"}}, true},
		{"background command read", CloudAccess{Route: RouteExecuteCli, Commands: []string{"aws s3 ls"}}, false},
		// execute_cli_batch writes its own row in LogCliBatchCommand.
		{"batch", CloudAccess{Route: RouteExecuteCliBatch, Commands: []string{"aws s3 ls"}}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rows := captureRows(t)
			tc.access.AccountID = testAccount
			RecordCloudAccess(newTestContext(t, testUser), tc.access)
			if tc.stored {
				assert.Len(t, *rows, 1)
			} else {
				assert.Empty(t, *rows)
			}
		})
	}
}

func TestRecordCloudAccess_CredentialRecord(t *testing.T) {
	rows := captureRows(t)
	RecordCloudAccess(newTestContext(t, testUser), CloudAccess{
		Route:           RouteCliCredentials,
		Caller:          "runbook-server",
		WorkflowID:      "wf-1",
		WorkflowRunID:   "run-1",
		AccountID:       testAccount,
		DurationSeconds: 900,
	})

	require.Len(t, *rows, 1)
	row := (*rows)[0]
	assert.Equal(t, testUser, row.UserID)
	assert.Equal(t, testTenant, row.TenantID)
	assert.Equal(t, testAccount, row.AccountID)
	assert.Equal(t, EventCategoryCloudCommand, row.EventCategory)
	assert.Equal(t, EventTypeCliCredentials, row.EventType)
	assert.Equal(t, EventActionRead, row.EventAction)
	assert.Equal(t, EventStatusSuccess, row.EventStatus)
	// transaction_id keeps its meaning (a resolution id) for existing readers.
	assert.Empty(t, row.TransactionID)
	assert.Equal(t, "runbook-server", row.EventAttr["caller"])
	assert.Equal(t, "wf-1", row.EventAttr["workflow_id"])
	assert.Equal(t, "run-1", row.EventAttr["workflow_run_id"])
	assert.EqualValues(t, "900", fmt.Sprint(row.EventAttr["duration_seconds"]))
}

// The Audit Log reads commands as {command, status, error} objects, the shape
// execute_cli_batch stores, and shows event_state in its detail view.
func TestRecordCloudAccess_CommandRecordShapes(t *testing.T) {
	rows := captureRows(t)
	RecordCloudAccess(newTestContext(t, testUser), CloudAccess{
		Route:         RouteExecuteCli,
		Caller:        "runbook-server",
		WorkflowRunID: "run-1",
		AccountID:     testAccount,
		Commands:      []string{"aws s3 ls"},
		Err:           errors.New("exit status 1"),
	})

	require.Len(t, *rows, 1)
	row := (*rows)[0]
	commands, err := json.Marshal(row.EventAttr["commands"])
	require.NoError(t, err)
	assert.JSONEq(t, `[{"command":"aws s3 ls","status":"FAILED","error":"exit status 1"}]`, string(commands))

	var state map[string]any
	require.NoError(t, json.Unmarshal([]byte(row.EventState), &state))
	assert.Equal(t, "runbook-server", state["caller"])
	assert.Equal(t, "run-1", state["workflow_run_id"])
	assert.Equal(t, "exit status 1", state["error_message"])
	assert.NotContains(t, state, "commands")
}

func TestRecordCloudAccess_FailureAndClaimedUser(t *testing.T) {
	rows := captureRows(t)
	// A caller that names no user is recorded as "admin", which the uuid
	// user_id column cannot hold.
	RecordCloudAccess(newTestContext(t, "admin"), CloudAccess{
		Route:     RouteCliCredentials,
		AccountID: testAccount,
		Err:       errors.New("assume role denied"),
	})

	require.Len(t, *rows, 1)
	row := (*rows)[0]
	assert.Equal(t, EventStatusFailure, row.EventStatus)
	assert.Equal(t, "assume role denied", row.EventAttr["error_message"])
	assert.Equal(t, "admin", row.EventAttr["claimed_user_id"])
	assert.Nil(t, uuidOrNil(row.UserID))
	_, hasRun := row.EventAttr["workflow_run_id"]
	assert.False(t, hasRun)
}

func TestRecordCloudAccess_StoreFailureDoesNotPanic(t *testing.T) {
	original := insertCloudAccess
	insertCloudAccess = func(ResourceActionAudit) error { return errors.New("db down") }
	t.Cleanup(func() { insertCloudAccess = original })

	assert.NotPanics(t, func() {
		RecordCloudAccess(newTestContext(t, testUser), CloudAccess{Route: RouteCliCredentials, AccountID: testAccount})
	})
}

func TestRecordCloudAccess_TaskRunnerIsStoredWithTrigger(t *testing.T) {
	rows := captureRows(t)
	RecordCloudAccess(newTestContext(t, testUser), CloudAccess{
		Route:     RouteCliCredentials,
		Caller:    "runbook-server",
		Trigger:   TriggerTaskRunner,
		AccountID: testAccount,
	})

	require.Len(t, *rows, 1)
	assert.Equal(t, TriggerTaskRunner, (*rows)[0].EventAttr["trigger"])
}

func TestTriggerLabel(t *testing.T) {
	assert.Equal(t, "task_runner", TriggerLabel("task_runner"))
	assert.Equal(t, "other", TriggerLabel(""))
	// A caller cannot grow the metric's label set, or hide a request from the
	// alert, by inventing a trigger.
	assert.Equal(t, "other", TriggerLabel("anything-else"))
}

func TestCallerLabel(t *testing.T) {
	assert.Equal(t, "runbook-server", CallerLabel("runbook-server"))
	assert.Equal(t, "unknown", CallerLabel(""))
	// A caller cannot grow the metric's label set by inventing names.
	assert.Equal(t, "unknown", CallerLabel("evil-service-123"))
}

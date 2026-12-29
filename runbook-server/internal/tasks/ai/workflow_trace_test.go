package ai

import (
	"context"
	"errors"
	"log/slog"
	"nudgebee/runbook/internal/tasks/testutils"
	"nudgebee/runbook/internal/tasks/types"
	"nudgebee/runbook/services/llm"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSessionScopeParam(t *testing.T) {
	tests := []struct {
		name      string
		input     any
		want      string
		expectErr bool
	}{
		{name: "nil defaults to execution", input: nil, want: sessionScopeExecution},
		{name: "empty string defaults to execution", input: "", want: sessionScopeExecution},
		{name: "execution passes through", input: "execution", want: sessionScopeExecution},
		{name: "workflow passes through", input: "workflow", want: sessionScopeWorkflow},
		{name: "whitespace is trimmed", input: "  workflow  ", want: sessionScopeWorkflow},
		{name: "casing is normalised", input: "Workflow", want: sessionScopeWorkflow},
		{name: "unknown value errors", input: "run", expectErr: true},
		{name: "non-string errors", input: 42, expectErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseSessionScopeParam(tc.input)
			if tc.expectErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestWorkflowTraceFields_SessionScope(t *testing.T) {
	taskCtx := &testutils.MockTaskContext{
		WfID:          "wfid",
		WorkflowRunId: "runid",
		WfName:        "my-workflow",
		TskID:         "task-1",
	}

	t.Run("execution scope embeds the run id", func(t *testing.T) {
		sessionId, workflowId, executionId, labels := workflowTraceFields(taskCtx, sessionScopeExecution)
		assert.Equal(t, "wf__wfid__runid", sessionId)
		assert.Equal(t, "wfid", workflowId)
		assert.Equal(t, "runid", executionId)
		assert.Equal(t, map[string]any{"workflow_name": "my-workflow", "task_id": "task-1"}, labels)
	})

	t.Run("empty scope behaves like execution", func(t *testing.T) {
		sessionId, _, _, _ := workflowTraceFields(taskCtx, "")
		assert.Equal(t, "wf__wfid__runid", sessionId)
	})

	t.Run("workflow scope drops the run id", func(t *testing.T) {
		sessionId, workflowId, executionId, _ := workflowTraceFields(taskCtx, sessionScopeWorkflow)
		assert.Equal(t, "wf__wfid", sessionId)
		// Trace fields stay per-run — only the conversation identity is shared.
		assert.Equal(t, "wfid", workflowId)
		assert.Equal(t, "runid", executionId)
	})
}

// An isolated "Run Task" execution (Task Runner) carries no workflow id and no
// run id. Every such run used to get the constant session id `wf____`, so
// llm-server resumed one conversation for all of them (#39834).
func TestWorkflowTraceFields_IsolatedRunGetsOwnSession(t *testing.T) {
	taskCtx := &testutils.MockTaskContext{Account: "acct"}

	for _, scope := range []string{sessionScopeExecution, "", sessionScopeWorkflow} {
		t.Run("scope "+scope, func(t *testing.T) {
			first, workflowId, executionId, labels := workflowTraceFields(taskCtx, scope)
			second, _, _, _ := workflowTraceFields(taskCtx, scope)

			assert.NotEqual(t, first, second, "two isolated runs must not share a conversation")
			for _, sessionId := range []string{first, second} {
				id, found := strings.CutPrefix(sessionId, "wf__runtask__")
				require.True(t, found, "got %q", sessionId)
				require.NoError(t, uuid.Validate(id), "got %q", sessionId)
			}
			// No workflow identity is fabricated for the trace fields.
			assert.Empty(t, workflowId)
			assert.Empty(t, executionId)
			assert.Nil(t, labels)
		})
	}

	t.Run("request carries the unique session and no workflow identity", func(t *testing.T) {
		req := applyWorkflowTrace(taskCtx, sessionScopeExecution, llm.LLMRequest{})
		assert.True(t, strings.HasPrefix(req.SessionId, "wf__runtask__"), "got %q", req.SessionId)
		assert.Empty(t, req.WorkflowId)
		assert.Empty(t, req.ExecutionId)
	})

	t.Run("a run id alone is still a real run", func(t *testing.T) {
		sessionId, _, _, _ := workflowTraceFields(&testutils.MockTaskContext{WorkflowRunId: "runid"}, sessionScopeExecution)
		assert.Equal(t, "wf____runid", sessionId)
	})

	t.Run("workflow scope without a workflow id falls back to the run", func(t *testing.T) {
		sessionId, _, _, _ := workflowTraceFields(&testutils.MockTaskContext{WorkflowRunId: "runid"}, sessionScopeWorkflow)
		assert.Equal(t, "wf____runid", sessionId)
	})
}

func TestApplyWorkflowTrace_SessionScope(t *testing.T) {
	taskCtx := &testutils.MockTaskContext{WfID: "wfid", WorkflowRunId: "runid"}

	t.Run("workflow scope stamps the shared session id", func(t *testing.T) {
		req := applyWorkflowTrace(taskCtx, sessionScopeWorkflow, llm.LLMRequest{})
		assert.Equal(t, "wf__wfid", req.SessionId)
		assert.Equal(t, "wfid", req.WorkflowId)
		assert.Equal(t, "runid", req.ExecutionId)
	})

	t.Run("caller-supplied session id is preserved", func(t *testing.T) {
		req := applyWorkflowTrace(taskCtx, sessionScopeWorkflow, llm.LLMRequest{SessionId: "custom"})
		assert.Equal(t, "custom", req.SessionId)
	})
}

func TestApplyWorkflowTrace_BeeOrigin(t *testing.T) {
	prev := beeOrigin
	t.Cleanup(func() { beeOrigin = prev })
	taskCtx := &testutils.MockTaskContext{Ctx: context.Background(), Tenant: "t", WfID: "wfid", WorkflowRunId: "runid"}

	t.Run("a run a bee asked for names the bee and its run", func(t *testing.T) {
		var got [3]string
		RegisterBeeOrigin(func(_ context.Context, tenantID, workflowID, executionID string) (BeeOrigin, error) {
			got = [3]string{tenantID, workflowID, executionID}
			return BeeOrigin{Bee: "image_cve_fix", DisplayName: "Image CVE Fix Bee", RunID: "bee-run-1"}, nil
		})
		req := applyWorkflowTrace(taskCtx, sessionScopeExecution, llm.LLMRequest{})
		assert.Equal(t, [3]string{"t", "wfid", "runid"}, got)
		assert.Equal(t, "image_cve_fix", req.Bee)
		assert.Equal(t, "Image CVE Fix Bee", req.BeeDisplayName)
		assert.Equal(t, "bee-run-1", req.BeeRunId)
	})

	t.Run("a run no bee asked for names none", func(t *testing.T) {
		RegisterBeeOrigin(func(context.Context, string, string, string) (BeeOrigin, error) { return BeeOrigin{}, nil })
		req := applyWorkflowTrace(taskCtx, sessionScopeExecution, llm.LLMRequest{})
		assert.Empty(t, req.Bee)
		assert.Empty(t, req.BeeRunId)
	})

	t.Run("a caller that names the bee keeps it", func(t *testing.T) {
		RegisterBeeOrigin(func(context.Context, string, string, string) (BeeOrigin, error) {
			t.Fatal("not asked when the caller named the bee run")
			return BeeOrigin{}, nil
		})
		req := applyWorkflowTrace(taskCtx, sessionScopeExecution, llm.LLMRequest{Bee: "b", BeeRunId: "own"})
		assert.Equal(t, "own", req.BeeRunId)
	})

	t.Run("a failed lookup leaves the request without a bee", func(t *testing.T) {
		RegisterBeeOrigin(func(context.Context, string, string, string) (BeeOrigin, error) {
			return BeeOrigin{}, errors.New("db down")
		})
		ctx := &testutils.MockTaskContext{Ctx: context.Background(), Tenant: "t", WfID: "wfid", WorkflowRunId: "runid", Logger: slog.Default()}
		req := applyWorkflowTrace(ctx, sessionScopeExecution, llm.LLMRequest{})
		assert.Empty(t, req.BeeRunId)
		assert.Equal(t, "wfid", req.WorkflowId)
	})

	t.Run("a run outside a workflow is not looked up", func(t *testing.T) {
		RegisterBeeOrigin(func(context.Context, string, string, string) (BeeOrigin, error) {
			t.Fatal("not asked without a workflow run")
			return BeeOrigin{}, nil
		})
		req := applyWorkflowTrace(&testutils.MockTaskContext{}, sessionScopeExecution, llm.LLMRequest{})
		assert.Empty(t, req.BeeRunId)
	})
}

func TestLLMTasks_InputSchema_SessionScopeField(t *testing.T) {
	schemas := map[string]*types.Schema{
		"llm.investigate": (&LLMInvestigateTask{}).InputSchema(),
		"llm.summary":     (&LLMSummaryTask{}).InputSchema(),
		"llm.nubi":        (&LLMNubiTask{}).InputSchema(),
	}

	for name, schema := range schemas {
		t.Run(name, func(t *testing.T) {
			require.Contains(t, schema.Properties, sessionScopeParamFieldName)
			prop := schema.Properties[sessionScopeParamFieldName]
			assert.False(t, prop.Required, "session_scope should be optional")
			assert.Equal(t, sessionScopeExecution, prop.Default)
			assert.Equal(t, []string{sessionScopeExecution, sessionScopeWorkflow}, prop.Options)
		})
	}

	// The classifier is one-shot by design: sharing history across runs could
	// skew classifications, so it must not expose the knob.
	classify := (&LLMRouterClassifyTask{}).InputSchema()
	assert.NotContains(t, classify.Properties, sessionScopeParamFieldName)
}

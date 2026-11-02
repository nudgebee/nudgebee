package tools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dryRunToolContext() core.NbToolContext {
	return core.NbToolContext{
		AccountId: "acct-1",
		Ctx:       security.NewRequestContextForTenantAccountAdmin("tenant-1", "user-1", []string{"acct-1"}),
	}
}

// withRunbookServer points the workflow tools at an httptest server for the test.
func withRunbookServer(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	prev := config.Config.WorkflowServerEndpoint
	config.Config.WorkflowServerEndpoint = srv.URL
	t.Cleanup(func() {
		config.Config.WorkflowServerEndpoint = prev
		srv.Close()
	})
}

// The whole gating model hinges on tools declaring their request type; a tool that
// implements neither inference interface silently defaults to read and skips
// confirmation + RBAC. Guard the classifications.
func TestWorkflowTools_InferToolRequestType(t *testing.T) {
	cases := []struct {
		tool core.ToolRequestInference
		want core.ToolRequestType
	}{
		{WorkflowTriggerTool{}, core.ToolRequestTypeCreate},
		{WorkflowExecutionRetriggerTool{}, core.ToolRequestTypeCreate},
		{WorkflowUpdateTool{}, core.ToolRequestTypeUpdate},
		{WorkflowConfigSaveTool{}, core.ToolRequestTypeUpdate},
		{WorkflowDryRunTool{}, core.ToolRequestTypeCreate},
	}
	for _, tc := range cases {
		got, err := tc.tool.InferToolRequestType(nil, "", "")
		assert.NoError(t, err)
		assert.Equal(t, tc.want, got)
	}
}

func TestWorkflowDryRunTool_WithDefinition(t *testing.T) {
	var gotPath string
	var gotBody map[string]any
	withRunbookServer(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"status":"FAILED","tasks":[{"id":"a","type":"core.print","status":"COMPLETED"},{"id":"b","type":"core.http","status":"FAILED","error":"connection refused","rendered_params":{"url":"x"}}]}`))
	})

	def := map[string]any{"version": "v1", "triggers": []any{}, "tasks": []any{}}
	resp, err := WorkflowDryRunTool{}.Call(dryRunToolContext(), core.NBToolCallRequest{
		Arguments: map[string]any{"definition": def},
	})
	require.NoError(t, err)
	assert.Equal(t, "/workflows/dry-run", gotPath)
	assert.Equal(t, def, gotBody["definition"], "the inner definition must be forwarded under the definition key")

	// The summary surfaces overall status and the failing task's error, drops the noise.
	assert.Contains(t, resp.Data, `"status":"FAILED"`)
	assert.Contains(t, resp.Data, `"id":"b"`)
	assert.Contains(t, resp.Data, "connection refused")
}

func TestWorkflowDryRunTool_WithIdFetchesDefinition(t *testing.T) {
	var sawGet, sawDryRun bool
	withRunbookServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/workflows/wf-1"):
			sawGet = true
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"id":"wf-1","name":"n","definition":{"version":"v1","tasks":[]}}`))
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/workflows/dry-run"):
			sawDryRun = true
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			assert.NotNil(t, body["definition"], "definition resolved from the fetched workflow")
			assert.Equal(t, "wf-1", body["workflow_id"], "the saved automation is named so runbook-server can gate the run")
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"execution_id":"dry-run-1","status":"COMPLETED","tasks":[]}`))
		default:
			w.WriteHeader(404)
		}
	})

	resp, err := WorkflowDryRunTool{}.Call(dryRunToolContext(), core.NBToolCallRequest{
		Arguments: map[string]any{"id": "wf-1"},
	})
	require.NoError(t, err)
	assert.True(t, sawGet, "must fetch the workflow to resolve its definition")
	assert.True(t, sawDryRun, "must then dry-run")
	assert.Contains(t, resp.Data, `"status":"COMPLETED"`)
	assert.Contains(t, resp.Data, `"execution_id":"dry-run-1"`)
}

// A dry run executes the automation's steps, so runbook-server refuses one of
// an automation the assistant may not run, and the refusal reaches the model
// as "no run started" like a refused trigger.
func TestWorkflowDryRunTool_RefusedSavedAutomationIsNoRunStarted(t *testing.T) {
	withRunbookServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/workflows/wf-1"):
			w.WriteHeader(200)
			_, _ = w.Write([]byte(`{"id":"wf-1","name":"test-scale-down","definition":{"version":"v1","tasks":[]}}`))
		case r.Method == "POST" && strings.HasSuffix(r.URL.Path, "/workflows/dry-run"):
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(gateBody("not_opted_in")))
		default:
			w.WriteHeader(404)
		}
	})

	resp, err := WorkflowDryRunTool{}.Call(dryRunToolContext(), core.NBToolCallRequest{
		Arguments: map[string]any{"id": "wf-1"},
	})
	require.NoError(t, err)
	assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
	statement, ok := RunNotStartedStatement(resp.Data)
	require.True(t, ok, resp.Data)
	assert.Contains(t, statement, `"test-scale-down" was not run`)
	assert.Contains(t, statement, "not enabled for the AI assistant")
}

// A definition passed with an id is still a dry run of that automation, so
// the id goes along and runbook-server gates it.
func TestWorkflowDryRunTool_DefinitionWithIdSendsId(t *testing.T) {
	var gotBody map[string]any
	withRunbookServer(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"status":"COMPLETED","tasks":[]}`))
	})

	def := map[string]any{"version": "v1", "triggers": []any{}, "tasks": []any{}}
	_, err := WorkflowDryRunTool{}.Call(dryRunToolContext(), core.NBToolCallRequest{
		Arguments: map[string]any{"id": "wf-1", "definition": def},
	})
	require.NoError(t, err)
	assert.Equal(t, "wf-1", gotBody["workflow_id"])
	assert.Equal(t, def, gotBody["definition"])
}

func TestWorkflowDryRunTool_RequiresIdOrDefinition(t *testing.T) {
	_, err := WorkflowDryRunTool{}.Call(dryRunToolContext(), core.NBToolCallRequest{Arguments: map[string]any{}})
	assert.Error(t, err)
}

func TestSummarizeDryRunResponse_TrimsToDiagnostics(t *testing.T) {
	raw := []byte(`{"status":"FAILED","inputs":{"x":1},"output":"big","tasks":[{"id":"a","type":"t","status":"COMPLETED","output":"noise"},{"id":"b","type":"t","status":"FAILED","error":"boom","rendered_params":{"p":1}}]}`)
	out := SummarizeDryRunResponse(raw)
	assert.Contains(t, out, `"status":"FAILED"`)
	assert.Contains(t, out, `"error":"boom"`)
	assert.Contains(t, out, `"rendered_params"`)
	// Successful task keeps no error/rendered_params noise.
	var parsed map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &parsed))
	tasks := parsed["tasks"].([]any)
	a := tasks[0].(map[string]any)
	_, hasErr := a["error"]
	assert.False(t, hasErr, "completed task should not carry an error field")
}

// #42752: runbook-server refuses an AI dry run when the tenant has AI_WORKFLOW_DRY_RUN
// off; the assistant is told it did not run and why, not to retry.
func TestWorkflowDryRunTool_DryRunOffIsNoRunStarted(t *testing.T) {
	withRunbookServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":"workflow is not available to the AI assistant (dry_run_off)"}`))
	})

	resp, err := WorkflowDryRunTool{}.Call(dryRunToolContext(), core.NBToolCallRequest{
		Arguments: map[string]any{"definition": map[string]any{"tasks": []any{}}},
	})
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(resp.Data, runNotStartedPrefix))
	assert.Contains(t, resp.Data, "dry runs from the AI assistant are turned off in this tenant")
}

func TestAIDryRunEnabledFailsClosedWithoutTenant(t *testing.T) {
	assert.False(t, AIDryRunEnabled(security.NewRequestContextForTenantAccountAdmin("", "user-1", []string{"acct-1"})))
}

// #42751: the dry-run card names the automation, read as the person asked (on the account the call names),
// and says its steps run for real; an unreadable name keeps the id, a raw definition keeps the generic card.
func TestWorkflowDryRunConfirmationNamesTheAutomation(t *testing.T) {
	var gotPath, gotAccount string
	stubRunbookServer(t, "tenant-1", func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotAccount = r.URL.Path, r.Header.Get("X-Account-ID")
		if r.Header.Get("X-User-ID") != "" && strings.HasSuffix(r.URL.Path, "/wf-1") {
			_, _ = w.Write([]byte(`{"id":"wf-1","name":"scale-down-staging"}`))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	dryRun := WorkflowDryRunTool{}
	const forReal = "A dry run is not a simulation: most of its steps run for real, as in a real run (Kubernetes and cloud commands apply, messages send, scripts and HTTP calls run)."

	assert.Equal(t, `Dry-run the automation "scale-down-staging" (ID wf-1)? `+forReal,
		dryRun.ConfirmationQuestionFor("acct", "user-1", `{"id":"wf-1"}`))
	assert.True(t, strings.HasSuffix(gotPath, "/workflows/wf-1"), gotPath)

	dryRun.ConfirmationQuestionFor("acct", "user-1", `{"id":"wf-1","account_id":"acct-2"}`)
	assert.Equal(t, "acct-2", gotAccount, "named on the account the dry run is on")

	assert.Equal(t, "Dry-run the automation with ID wf-2? "+forReal,
		dryRun.ConfirmationQuestionFor("acct", "user-1", `{"id":"wf-2"}`), "a failed lookup keeps the id")
	assert.Empty(t, dryRun.ConfirmationQuestionFor("acct", "user-1", `{"definition":{"tasks":[]}}`))
}

// A runbook-server that does not answer does not hold up the card: it shows the id.
func TestWorkflowDryRunConfirmationDoesNotWaitOnAHungLookup(t *testing.T) {
	release := make(chan struct{})
	stubRunbookServer(t, "tenant-1", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	t.Cleanup(func() { close(release) })
	stubbed := automationNameTimeout
	automationNameTimeout = 50 * time.Millisecond
	t.Cleanup(func() { automationNameTimeout = stubbed })

	start := time.Now()
	q := WorkflowDryRunTool{}.ConfirmationQuestionFor("acct", "user-1", `{"id":"wf-1"}`)
	assert.True(t, strings.HasPrefix(q, "Dry-run the automation with ID wf-1?"), q)
	assert.Less(t, time.Since(start), 2*time.Second)
}

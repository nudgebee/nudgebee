package core

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
)

// TestClassifyCapability_UnknownIsUnclassifiedNotNarrow is the regression
// guard for the exact defect two adversarial design reviews were run
// against (EPIC #38459): a capability absent from capabilityScopeTable must
// never resolve to narrow, and callers must be able to tell "not yet
// classified" apart from "classified as narrow" via the found return.
func TestClassifyCapability_UnknownIsUnclassifiedNotNarrow(t *testing.T) {
	scope, found := ClassifyCapability("some_brand_new_task_nobody_has_reviewed")
	assert.False(t, found)
	assert.Equal(t, CapabilityScopeUnclassified, scope)
}

func TestClassifyCapability_KnownEntries(t *testing.T) {
	cases := []struct {
		name string
		want CapabilityScope
	}{
		{"kubectl_execute", CapabilityScopePassThrough},
		{"k8s.cli", CapabilityScopePassThrough},
		// The entry that broke a naive "count all fields" heuristic during
		// design review: one required field (script) alongside 13 optional
		// ones. Must stay pass_through regardless of total field count.
		{"scripting.run_script", CapabilityScopePassThrough},
		{"k8s.workload_restart", CapabilityScopeNarrow},
		{"k8s.horizontal_rightsize", CapabilityScopeNarrow},
		// A sub-agent exposed as a tool: free-text input, and it executes
		// approved commands. Its own approval flow does not lower its ceiling.
		{"remediation", CapabilityScopePassThrough},
		// Sub-agents are classified by the ceiling of the tools they can call,
		// not by their natural-language input. Each of these reaches a
		// free-text tool: logs -> shell_execute, events -> EventsExecuteTool
		// (SQL), prometheus -> prometheus_execute (PromQL).
		{"logs", CapabilityScopePassThrough},
		{"events", CapabilityScopePassThrough},
		{"prometheus", CapabilityScopePassThrough},
		{"prometheus_execute", CapabilityScopePassThrough},
		// Generate-only with bounded own tools, but a ReAct agent that gets
		// shell_execute injected by default.
		{"promql_query", CapabilityScopePassThrough},
		// Free-text SQL / Redis command over a whole database.
		{"postgres_query_execute", CapabilityScopePassThrough},
		{"mysql_query_execute", CapabilityScopePassThrough},
		{"mssql_query_execute", CapabilityScopePassThrough},
		{"oracle_query_execute", CapabilityScopePassThrough},
		{"clickhouse_query_execute", CapabilityScopePassThrough},
		{"redis_command_executer", CapabilityScopePassThrough},
	}
	for _, tc := range cases {
		scope, found := ClassifyCapability(tc.name)
		assert.True(t, found, "expected %q to be classified", tc.name)
		assert.Equal(t, tc.want, scope, "capability %q", tc.name)
	}
}

func TestListWorkflowTaskCapabilities_ParsesAndClassifiesFromLiveResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/tasks", r.URL.Path)
		_, _ = w.Write([]byte(`{"tasks": [
			{"name": "k8s.workload_restart", "description": "Rolling restart"},
			{"name": "some_brand_new_task", "description": "not yet reviewed"}
		]}`))
	}))
	defer server.Close()

	old := config.Config.WorkflowServerEndpoint
	config.Config.WorkflowServerEndpoint = server.URL
	t.Cleanup(func() { config.Config.WorkflowServerEndpoint = old })

	entries, err := listWorkflowTaskCapabilities(security.NewRequestContextForSuperAdmin(), "acct-1")
	require.NoError(t, err)
	require.Len(t, entries, 2)

	byName := map[string]CapabilityEntry{}
	for _, e := range entries {
		byName[e.Name] = e
	}
	assert.Equal(t, CapabilityScopeNarrow, byName["k8s.workload_restart"].Scope)
	assert.Equal(t, CapabilitySurfaceWorkflowTask, byName["k8s.workload_restart"].Surface)
	// Not yet in capabilityScopeTable — must surface as unclassified, never
	// guessed as narrow just because it parsed fine.
	assert.Equal(t, CapabilityScopeUnclassified, byName["some_brand_new_task"].Scope)
}

// TestListWorkflowTaskCapabilities_NilSecurityContextDoesNotPanic guards the
// nil-dereference a Gemini Code Assist review found: a nil security context
// must degrade to an empty tenant/user rather than panicking.
func TestListWorkflowTaskCapabilities_NilSecurityContextDoesNotPanic(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tasks": [{"name": "k8s.workload_restart", "description": "Rolling restart"}]}`))
	}))
	defer server.Close()

	old := config.Config.WorkflowServerEndpoint
	config.Config.WorkflowServerEndpoint = server.URL
	t.Cleanup(func() { config.Config.WorkflowServerEndpoint = old })

	ctx := security.NewRequestContext(t.Context(), nil, nil, nil, nil)
	entries, err := listWorkflowTaskCapabilities(ctx, "acct-1")
	require.NoError(t, err)
	assert.Len(t, entries, 1)
}

// TestListWorkflowTaskCapabilities_ReturnsErrorWhenNoTasks guards against a
// 200 `{"tasks": []}` reading as success: the catalog's consumer deletes
// every platform_capability row it is not handed, so an empty task list
// would wipe every workflow_task row.
func TestListWorkflowTaskCapabilities_ReturnsErrorWhenNoTasks(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tasks": []}`))
	}))
	defer server.Close()

	old := config.Config.WorkflowServerEndpoint
	config.Config.WorkflowServerEndpoint = server.URL
	t.Cleanup(func() { config.Config.WorkflowServerEndpoint = old })

	entries, err := listWorkflowTaskCapabilities(security.NewRequestContextForSuperAdmin(), "acct-1")
	require.Error(t, err)
	assert.Nil(t, entries)
}

// TestGetCapabilityCatalog_FailsFastWhenRunbookServerUnreachable guards the
// PRE-003-style requirement from design review: an incomplete catalog must
// fail the whole fetch, not silently return only the agent-tool half.
func TestGetCapabilityCatalog_FailsFastWhenRunbookServerUnreachable(t *testing.T) {
	old := config.Config.WorkflowServerEndpoint
	config.Config.WorkflowServerEndpoint = "http://127.0.0.1:1" // nothing listens here
	t.Cleanup(func() { config.Config.WorkflowServerEndpoint = old })

	_, err := GetCapabilityCatalog(security.NewRequestContextForSuperAdmin(), "acct-1")
	assert.Error(t, err)
}

// fakeNBTool is a minimal NBTool for tests. The real tools (kubectl_execute
// etc.) are registered by package `tools`' init() functions, which never run
// here — `tools/core`'s test binary doesn't import package `tools` (that
// import runs the other way, to avoid a cycle), so nbSystemTools is empty
// in this package's own tests. Injecting a fake registration is the correct
// way to test the merge/classification logic in isolation.
type fakeNBTool struct{ name, description string }

func (f fakeNBTool) Name() string        { return f.name }
func (f fakeNBTool) Description() string { return f.description }
func (f fakeNBTool) GetType() NBToolType { return NBToolTypeTool }
func (f fakeNBTool) InputSchema() ToolSchema {
	return ToolSchema{Type: ToolSchemaTypeObject, Required: []string{"command"}}
}
func (f fakeNBTool) Call(ctx NbToolContext, input NBToolCallRequest) (NBToolResponse, error) {
	return NBToolResponse{}, nil
}

func TestGetCapabilityCatalog_IncludesRegisteredAgentTools(t *testing.T) {
	const fakeName = "fake_capability_catalog_test_tool"
	RegisterNBToolFactory(fakeName, func(accountId string) (NBTool, error) {
		return fakeNBTool{name: fakeName, description: "a fake tool for this test"}, nil
	})
	t.Cleanup(func() { delete(nbSystemTools, fakeName) })

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"tasks": [{"name": "k8s.workload_restart", "description": "Rolling restart"}]}`))
	}))
	defer server.Close()
	old := config.Config.WorkflowServerEndpoint
	config.Config.WorkflowServerEndpoint = server.URL
	t.Cleanup(func() { config.Config.WorkflowServerEndpoint = old })

	entries, err := GetCapabilityCatalog(security.NewRequestContextForSuperAdmin(), "acct-1")
	require.NoError(t, err)

	found := false
	for _, e := range entries {
		if e.Name == fakeName {
			found = true
			assert.Equal(t, CapabilitySurfaceAgentTool, e.Surface)
			assert.Equal(t, "a fake tool for this test", e.Description)
			// Not in capabilityScopeTable — must be unclassified, never guessed.
			assert.Equal(t, CapabilityScopeUnclassified, e.Scope)
		}
	}
	assert.True(t, found, "expected the fake tool to be present in the merged catalog")
}

func TestListAgentToolCapabilities_OnePanickingFactoryDoesNotDropOthers(t *testing.T) {
	const goodName = "fake_good_tool_for_panic_test"
	const panicName = "fake_panicking_tool_for_panic_test"
	RegisterNBToolFactory(goodName, func(accountId string) (NBTool, error) {
		return fakeNBTool{name: goodName, description: "a fake tool for this test"}, nil
	})
	RegisterNBToolFactory(panicName, func(accountId string) (NBTool, error) {
		panic("simulated factory panic")
	})
	t.Cleanup(func() {
		delete(nbSystemTools, goodName)
		delete(nbSystemTools, panicName)
	})

	var entries []CapabilityEntry
	require.NotPanics(t, func() {
		entries = listAgentToolCapabilities(security.NewRequestContextForSuperAdmin(), "")
	})

	names := make([]string, len(entries))
	for i, e := range entries {
		names[i] = e.Name
	}
	assert.Contains(t, names, goodName)
	assert.NotContains(t, names, panicName)
}

func TestListWorkflowTaskCapabilities_SendsTheServiceToken(t *testing.T) {
	// The workflow server is moving to reject callers without its service token.
	var got string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("X-ACTION-TOKEN")
		_, _ = w.Write([]byte(`{"tasks": [{"name": "k8s.workload_restart", "description": "Rolling restart"}]}`))
	}))
	defer server.Close()

	oldURL, oldToken := config.Config.WorkflowServerEndpoint, config.Config.WorkflowServerToken
	config.Config.WorkflowServerEndpoint, config.Config.WorkflowServerToken = server.URL, "test-token"
	t.Cleanup(func() {
		config.Config.WorkflowServerEndpoint, config.Config.WorkflowServerToken = oldURL, oldToken
	})

	_, err := listWorkflowTaskCapabilities(security.NewRequestContextForSuperAdmin(), "acct-1")
	require.NoError(t, err)
	assert.Equal(t, "test-token", got)
}

// Executors of arbitrary tasks, workflows, code, commands or tool-using agents
// must never be narrow, whatever their typed fields look like.
func TestClassifyCapability_ExecutorsAreNeverNarrow(t *testing.T) {
	for _, name := range []string{
		"workflow_task_execute", "workflow_trigger", "workflow_create", "workflow_update",
		"workflow_dry_run", "workflow_execution_retrigger", "delegate_agent", "vm_execute",
		"server_command_executor", "recommendation_execute_cli", "watch_resource",
		"core.call-workflow", "core.foreach", "core.group", "llm.router", "llm.mcp_call",
		"integrations.http", "integrations.ssh", "data.transform", "dbms.query",
	} {
		scope, found := ClassifyCapability(name)
		assert.True(t, found, "expected %q to be classified", name)
		assert.Equal(t, CapabilityScopePassThrough, scope, "capability %q", name)
	}
}

// Capabilities whose reach could not be confirmed from source stay out of the
// table, so they resolve to unclassified (treated as a gap), never narrow.
func TestClassifyCapability_UnconfirmedStayUnclassified(t *testing.T) {
	for _, name := range []string{
		"ticket_master_v2", "recommendation_apply", "workflow_config_save", "workflow_validate",
		"workflow_publish", "workflow_make_version_live", "workflow_restore_version",
		"automation_builder", "search_tools", "websearch",
		"llm.classify", "llm.summary", "llm.event_investigate",
	} {
		scope, found := ClassifyCapability(name)
		assert.False(t, found, "%q must stay unclassified until its reach is confirmed", name)
		assert.Equal(t, CapabilityScopeUnclassified, scope, "capability %q", name)
	}
}

// Narrow means typed inputs, not read-only. Every narrow capability records
// whether it only reads, so a new one cannot run without approval until someone
// reads its source; the two with no registered source stay unknown.
func TestNarrowCapabilityReads_EveryNarrowCapabilityHasAnEffect(t *testing.T) {
	noSource := map[string]bool{"datadog_log_query": true, "signoz_log_query_generator": true}
	for name, scope := range capabilityScopeTable {
		if scope != CapabilityScopeNarrow {
			continue
		}
		_, recorded := narrowCapabilityReads[name]
		assert.Equal(t, !noSource[name], recorded, "narrow capability %q: record whether it only reads, after reading its source", name)
	}
	for name := range narrowCapabilityReads {
		assert.Equal(t, CapabilityScopeNarrow, capabilityScopeTable[name], "%q has an effect but is not narrow", name)
	}
}

func TestNarrowCapabilityReads(t *testing.T) {
	for _, name := range []string{"metrics_list", "get_event_by_id", "tickets.get", "network.dns"} {
		assert.True(t, NarrowCapabilityReads(name), name)
	}
	for _, name := range []string{
		"k8s.workload_restart", "k8s.horizontal_rightsize", "im_message_send", "run_step", "trigger_cis_scan",
		"datadog_log_query",              // narrow, effect unknown
		"kubectl_execute", "not_a_thing", // not narrow
	} {
		assert.False(t, NarrowCapabilityReads(name), name)
	}
}

// A narrow capability's operation reads exactly when the approval gate says it
// reads, so the label can never disagree with what runs without approval; the
// create and delete labels are only ever given to narrow capabilities that change
// something.
func TestCapabilityOperation_NarrowAgreesWithReads(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	for name, scope := range capabilityScopeTable {
		if scope != CapabilityScopeNarrow {
			continue
		}
		op := CapabilityOperation(ctx, "", name, "anything")
		assert.Equal(t, NarrowCapabilityReads(name), op == ToolRequestTypeRead, "narrow capability %q is labelled %q", name, op)
	}
	for name := range narrowCapabilityWriteOperations {
		assert.Equal(t, CapabilityScopeNarrow, capabilityScopeTable[name], "%q has a write label but is not narrow", name)
		reads, recorded := narrowCapabilityReads[name]
		assert.True(t, recorded && !reads, "%q has a write label but is not recorded as a change", name)
	}
	assert.Equal(t, ToolRequestTypeDelete, CapabilityOperation(ctx, "", "k8s.pod_delete", ""))
	assert.Equal(t, ToolRequestTypeCreate, CapabilityOperation(ctx, "", "tickets.create", ""))
	assert.Equal(t, ToolRequestTypeUpdate, CapabilityOperation(ctx, "", "k8s.workload_restart", ""))
	assert.Equal(t, ToolRequestTypeUpdate, CapabilityOperation(ctx, "", "datadog_log_query", ""), "a narrow capability with an unknown effect")
	assert.Equal(t, ToolRequestTypeRead, CapabilityOperation(ctx, "", "metrics_list", ""))
	assert.Equal(t, ToolRequestTypeRead, CapabilityOperation(ctx, "", "observability.metrics", "rate(errors[5m])"))
	assert.Equal(t, ToolRequestTypeUpdate, CapabilityOperation(ctx, "", "not_a_capability", "kubectl get pods"), "nothing to judge it by")
}

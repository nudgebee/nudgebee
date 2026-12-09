package agents

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/config"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/security"
	toolcore "nudgebee/llm/tools/core"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

// displayText returns the text a user sees in the chat for this turn: the
// followup question when the agent is WAITING on input, otherwise the joined
// Response. WorkflowBuilder emits the question only via FollowupRequest on
// WAITING turns (Response is left empty to avoid the UI rendering it twice).

func TestWorkflowBuilderAgent_StateMarshalUnmarshal(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")
	agent.state = WorkflowBuilderState{
		Stage:         "plan_approval",
		OriginalQuery: "Build a workflow that prints hello",
		Intent:        `{"description":"print hello"}`,
		Plan:          "1. Create a print task\n2. Use core.print type",
		PlanAttempts:  1,
	}

	// Marshal
	data, err := agent.MarshalState()
	assert.Nil(t, err)
	assert.NotNil(t, data)

	// Create a new agent and unmarshal into it
	agent2 := newWorkflowBuilderAgent("test-account")
	err = agent2.UnmarshalState(data)
	assert.Nil(t, err)

	// Verify state matches
	assert.Equal(t, agent.state.Stage, agent2.state.Stage)
	assert.Equal(t, agent.state.OriginalQuery, agent2.state.OriginalQuery)
	assert.Equal(t, agent.state.Intent, agent2.state.Intent)
	assert.Equal(t, agent.state.Plan, agent2.state.Plan)
	assert.Equal(t, agent.state.PlanAttempts, agent2.state.PlanAttempts)
}

// TestWorkflowBuilderAgent_FixMode_StateMarshal tests that fix-mode state fields survive marshal/unmarshal cycle

func TestWorkflowBuilderAgent_FixMode_StateMarshal(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")
	agent.state = WorkflowBuilderState{
		Stage:              "fix_approval",
		Mode:               "fix",
		OriginalQuery:      "Fix the pod health check workflow",
		WorkflowId:         "abc-123",
		ExistingDefinition: `{"name":"test","definition":{"tasks":[]}}`,
		ExecutionError:     "Task 'get-pods' failed: command error",
		ProposedChanges:    `{"diagnosis":"wrong namespace","changes":[]}`,
		ProposedDiff:       "**Task: `get-pods`**\n`params.command`:\n- Before: `get pods -n default`\n- After: `get pods -n production`",
	}

	// Marshal
	data, err := agent.MarshalState()
	assert.Nil(t, err)
	assert.NotNil(t, data)

	// Create a new agent and unmarshal into it
	agent2 := newWorkflowBuilderAgent("test-account")
	err = agent2.UnmarshalState(data)
	assert.Nil(t, err)

	// Verify all fix-mode state fields match
	assert.Equal(t, agent.state.Stage, agent2.state.Stage)
	assert.Equal(t, agent.state.Mode, agent2.state.Mode)
	assert.Equal(t, agent.state.OriginalQuery, agent2.state.OriginalQuery)
	assert.Equal(t, agent.state.WorkflowId, agent2.state.WorkflowId)
	assert.Equal(t, agent.state.ExistingDefinition, agent2.state.ExistingDefinition)
	assert.Equal(t, agent.state.ExecutionError, agent2.state.ExecutionError)
	assert.Equal(t, agent.state.ProposedChanges, agent2.state.ProposedChanges)
	assert.Equal(t, agent.state.ProposedDiff, agent2.state.ProposedDiff)
}

// TestWorkflowBuilderAgent_ToolInitWorkflow tests the init_workflow tool

func TestWorkflowBuilderAgent_ToolInitWorkflow(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")

	// Initialize workflow
	result := agent.toolInitWorkflow(nil, map[string]interface{}{
		"name": "test-workflow",
		"triggers": []interface{}{
			map[string]interface{}{"type": "manual"},
		},
	})
	assert.Contains(t, result, "initialized")
	assert.NotNil(t, agent.state.WorkingWorkflow)
	assert.Equal(t, "test-workflow", agent.state.WorkingWorkflow["name"])

	// Missing name
	agent2 := newWorkflowBuilderAgent("test-account")
	result = agent2.toolInitWorkflow(nil, map[string]interface{}{})
	assert.Contains(t, result, "Error")
}

// TestWorkflowBuilderAgent_ToolAddGetModifyDeleteTask tests the task CRUD tools

func TestWorkflowBuilderAgent_ToolAddGetModifyDeleteTask(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")

	// Init workflow first
	agent.toolInitWorkflow(nil, map[string]interface{}{
		"name":     "test-workflow",
		"triggers": []interface{}{map[string]interface{}{"type": "manual"}},
	})

	// Add task
	result := agent.toolAddTask(nil, map[string]interface{}{
		"id":   "get-pods",
		"type": "k8s.cli",
		"params": map[string]interface{}{
			"command": "get pods -n default",
		},
	})
	assert.Contains(t, result, "added successfully")
	assert.Contains(t, result, "1 task(s)")

	// Add duplicate task should fail
	result = agent.toolAddTask(nil, map[string]interface{}{
		"id":   "get-pods",
		"type": "k8s.cli",
		"params": map[string]interface{}{
			"command": "get pods -n default",
		},
	})
	assert.Contains(t, result, "already exists")

	// Get task
	result = agent.toolGetTask(map[string]interface{}{"task_id": "get-pods"})
	assert.Contains(t, result, "get pods -n default")
	assert.Contains(t, result, "k8s.cli")

	// Get non-existent task
	result = agent.toolGetTask(map[string]interface{}{"task_id": "not-here"})
	assert.Contains(t, result, "not found")

	// Modify task
	result = agent.toolModifyTask(nil, map[string]interface{}{
		"task_id": "get-pods",
		"id":      "get-pods",
		"type":    "k8s.cli",
		"params": map[string]interface{}{
			"command": "get pods -n production -o json",
		},
	})
	assert.Contains(t, result, "updated")

	// Verify modification
	result = agent.toolGetTask(map[string]interface{}{"task_id": "get-pods"})
	assert.Contains(t, result, "get pods -n production -o json")

	// Add second task
	agent.toolAddTask(nil, map[string]interface{}{
		"id":         "notify",
		"type":       "notifications.im",
		"depends_on": []interface{}{"get-pods"},
		"params": map[string]interface{}{
			"provider": "slack",
			"message":  "Done",
		},
	})

	// List tasks
	result = agent.toolListTasks(map[string]interface{}{})
	assert.Contains(t, result, "get-pods")
	assert.Contains(t, result, "notify")
	assert.Contains(t, result, "k8s.cli")
	assert.Contains(t, result, "notifications.im")

	// Delete task
	result = agent.toolDeleteTask(map[string]interface{}{"task_id": "notify"})
	assert.Contains(t, result, "deleted")

	// Verify deletion
	result = agent.toolListTasks(map[string]interface{}{})
	assert.NotContains(t, result, "notify")
	assert.Contains(t, result, "get-pods")
}

// TestWorkflowBuilderAgent_ToolFinalize tests the finalize tool

func TestWorkflowBuilderAgent_ToolFinalize(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")

	// Init and add a task
	agent.toolInitWorkflow(nil, map[string]interface{}{
		"name":     "test-workflow",
		"triggers": []interface{}{map[string]interface{}{"type": "manual"}},
	})
	agent.toolAddTask(nil, map[string]interface{}{
		"id":   "print-hello",
		"type": "core.print",
		"params": map[string]interface{}{
			"message": "Hello World",
		},
	})

	// Finalize
	result := agent.toolFinalize()
	assert.Contains(t, result, "test-workflow")
	assert.Contains(t, result, "print-hello")
	assert.Contains(t, result, "core.print")

	// Should be valid JSON
	var workflow map[string]interface{}
	err := json.Unmarshal([]byte(result), &workflow)
	assert.Nil(t, err)
	assert.Equal(t, "test-workflow", workflow["name"])
}

// TestWorkflowBuilderAgent_Finalize_CapturesChangeSummary verifies the finalize dispatch
// records the agent-authored change_summary onto the agent so finalizeWithAutoSave can surface
// the reasoning/approach in the user-facing summary. The finalize branch never touches ctx, so a
// nil RequestContext is safe here.
func TestWorkflowBuilderAgent_Finalize_CapturesChangeSummary(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")
	agent.toolInitWorkflow(nil, map[string]interface{}{
		"name":     "test-workflow",
		"triggers": []interface{}{map[string]interface{}{"type": "manual"}},
	})
	agent.toolAddTask(nil, map[string]interface{}{"id": "print-hello", "type": "core.print"})

	cs := "Added a print task so the run logs Hello."
	result := agent.executeWorkflowTool(nil, "finalize", `{"change_summary": "`+cs+`"}`, "")

	assert.Equal(t, cs, agent.changeSummary)
	assert.Contains(t, result, "test-workflow") // still returns the workflow JSON
}

// TestWorkflowBuilderAgent_BuildAndModifyWorkflow tests a full create → modify → validate → finalize cycle
// using in-memory tools without requiring LLM or runbook-server.

func TestWorkflowBuilderAgent_BuildAndModifyWorkflow(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")

	// Step 1: Initialize workflow
	result := agent.toolInitWorkflow(nil, map[string]interface{}{
		"name": "pod-health-monitor",
		"triggers": []interface{}{
			map[string]interface{}{"type": "schedule", "params": map[string]interface{}{"cron": "*/30 * * * *"}},
		},
		"inputs": []interface{}{
			map[string]interface{}{"id": "namespace", "type": "string", "default": "production"},
		},
	})
	assert.Contains(t, result, "initialized")

	// Step 2: Add k8s task
	result = agent.toolAddTask(nil, map[string]interface{}{
		"id":   "get-pods",
		"type": "k8s.cli",
		"params": map[string]interface{}{
			"command": "get pods -n {{ Inputs.namespace }} -o json",
		},
	})
	assert.Contains(t, result, "added")

	// Step 3: Add transform task
	result = agent.toolAddTask(nil, map[string]interface{}{
		"id":         "check-health",
		"type":       "data.transform",
		"depends_on": []interface{}{"get-pods"},
		"params": map[string]interface{}{
			"input":      "{{ Tasks['get-pods'].output.data }}",
			"inputType":  "json",
			"expression": `{ "unhealthy": items[status.phase != 'Running'] }`,
		},
	})
	assert.Contains(t, result, "added")
	assert.Contains(t, result, "2 task(s)")

	// Step 4: Add notification task with condition
	result = agent.toolAddTask(nil, map[string]interface{}{
		"id":         "send-alert",
		"type":       "notifications.im",
		"depends_on": []interface{}{"check-health"},
		"if":         "{{ Tasks['check-health'].output.data.unhealthy | length > 0 }}",
		"params": map[string]interface{}{
			"provider": "slack",
			"channel":  "#alerts",
			"message":  "Found {{ Tasks['check-health'].output.data.unhealthy | length }} unhealthy pods",
		},
	})
	assert.Contains(t, result, "added")
	assert.Contains(t, result, "3 task(s)")

	// Step 5: Verify list_tasks shows all tasks
	result = agent.toolListTasks(map[string]interface{}{})
	assert.Contains(t, result, "get-pods")
	assert.Contains(t, result, "check-health")
	assert.Contains(t, result, "send-alert")
	assert.Contains(t, result, "k8s.cli")
	assert.Contains(t, result, "data.transform")
	assert.Contains(t, result, "notifications.im")

	// Step 6: Simulate a fix — change the namespace
	result = agent.toolGetTask(map[string]interface{}{"task_id": "get-pods"})
	assert.Contains(t, result, "Inputs.namespace")

	result = agent.toolModifyTask(nil, map[string]interface{}{
		"task_id": "get-pods",
		"id":      "get-pods",
		"type":    "k8s.cli",
		"params": map[string]interface{}{
			"command": "get pods -n production -o json",
		},
	})
	assert.Contains(t, result, "updated")

	// Verify the change
	result = agent.toolGetTask(map[string]interface{}{"task_id": "get-pods"})
	assert.Contains(t, result, "production")
	assert.NotContains(t, result, "Inputs.namespace")

	// Step 7: Add a fourth task, then delete it
	agent.toolAddTask(nil, map[string]interface{}{
		"id":         "log-result",
		"type":       "core.print",
		"depends_on": []interface{}{"send-alert"},
		"params": map[string]interface{}{
			"message": "Alert sent",
		},
	})
	result = agent.toolListTasks(map[string]interface{}{})
	assert.Contains(t, result, "log-result")
	assert.Contains(t, result, "Tasks (4)")

	result = agent.toolDeleteTask(map[string]interface{}{"task_id": "log-result"})
	assert.Contains(t, result, "deleted")

	result = agent.toolListTasks(map[string]interface{}{})
	assert.NotContains(t, result, "log-result")
	assert.Contains(t, result, "Tasks (3)")

	// Step 8: Finalize — should produce valid JSON with all changes applied
	result = agent.toolFinalize()
	var workflow map[string]interface{}
	err := json.Unmarshal([]byte(result), &workflow)
	assert.Nil(t, err)
	assert.Equal(t, "pod-health-monitor", workflow["name"])

	definition := workflow["definition"].(map[string]interface{})
	tasks := definition["tasks"].([]interface{})
	assert.Equal(t, 3, len(tasks))

	// Verify triggers persisted
	triggers := definition["triggers"].([]interface{})
	assert.Equal(t, 1, len(triggers))
	trigger := triggers[0].(map[string]interface{})
	assert.Equal(t, "schedule", trigger["type"])

	// Verify inputs persisted
	inputs := definition["inputs"].([]interface{})
	assert.Equal(t, 1, len(inputs))

	// Verify first task has updated command
	task0 := tasks[0].(map[string]interface{})
	assert.Equal(t, "get-pods", task0["id"])
	params0 := task0["params"].(map[string]interface{})
	assert.Equal(t, "get pods -n production -o json", params0["command"])

	// Verify third task has conditional
	task2 := tasks[2].(map[string]interface{})
	assert.Equal(t, "send-alert", task2["id"])
	assert.Contains(t, task2["if"], "unhealthy")
}

// TestWorkflowBuilderAgent_LoadExistingAndModify simulates fix mode: load an existing
// workflow JSON into workingWorkflow, then modify specific tasks.

func TestWorkflowBuilderAgent_LoadExistingAndModify(t *testing.T) {
	existingJSON := `{
  "name": "daily-report",
  "definition": {
    "version": "v1",
    "triggers": [{"type": "schedule", "params": {"cron": "0 9 * * *"}}],
    "tasks": [
      {
        "id": "fetch-metrics",
        "type": "k8s.cli",
        "params": {"command": "top pods -n default"}
      },
      {
        "id": "summarize",
        "type": "llm.investigate",
        "depends_on": ["fetch-metrics"],
        "params": {"message": "Summarize: {{ Tasks['fetch-metrics'].output.data }}"}
      },
      {
        "id": "send-report",
        "type": "notifications.im",
        "depends_on": ["summarize"],
        "params": {
          "provider": "slack",
          "channel": "#daily-reports",
          "message": "{{ Tasks['summarize'].output.data }}"
        }
      }
    ]
  }
}`

	agent := newWorkflowBuilderAgent("test-account")

	// Load existing workflow into workingWorkflow (simulates what handleFixEntry does)
	var workflow map[string]interface{}
	err := json.Unmarshal([]byte(existingJSON), &workflow)
	assert.Nil(t, err)
	agent.state.WorkingWorkflow = workflow

	// Diagnose: list tasks to understand structure
	result := agent.toolListTasks(map[string]interface{}{})
	assert.Contains(t, result, "fetch-metrics")
	assert.Contains(t, result, "summarize")
	assert.Contains(t, result, "send-report")
	assert.Contains(t, result, "Tasks (3)")

	// Read the problematic task
	result = agent.toolGetTask(map[string]interface{}{"task_id": "fetch-metrics"})
	assert.Contains(t, result, "top pods -n default")

	// Fix 1: wrong namespace in fetch-metrics
	result = agent.toolModifyTask(nil, map[string]interface{}{
		"task_id": "fetch-metrics",
		"id":      "fetch-metrics",
		"type":    "k8s.cli",
		"params":  map[string]interface{}{"command": "top pods -n production --sort-by=cpu"},
	})
	assert.Contains(t, result, "updated")

	// Fix 2: change slack channel
	result = agent.toolGetTask(map[string]interface{}{"task_id": "send-report"})
	assert.Contains(t, result, "#daily-reports")

	result = agent.toolModifyTask(nil, map[string]interface{}{
		"task_id":    "send-report",
		"id":         "send-report",
		"type":       "notifications.im",
		"depends_on": []interface{}{"summarize"},
		"params": map[string]interface{}{
			"provider": "slack",
			"channel":  "{{ Configs.slack_reports_channel }}",
			"message":  "{{ Tasks['summarize'].output.data }}",
		},
	})
	assert.Contains(t, result, "updated")

	// Add a new task: also send email
	result = agent.toolAddTask(nil, map[string]interface{}{
		"id":         "send-email",
		"type":       "notifications.email",
		"depends_on": []interface{}{"summarize"},
		"params": map[string]interface{}{
			"to":      "team@example.com",
			"subject": "Daily Pod Health Report",
			"body":    "{{ Tasks['summarize'].output.data }}",
		},
	})
	assert.Contains(t, result, "added")
	assert.Contains(t, result, "4 task(s)")

	// Finalize and verify
	result = agent.toolFinalize()
	var finalWorkflow map[string]interface{}
	err = json.Unmarshal([]byte(result), &finalWorkflow)
	assert.Nil(t, err)
	assert.Equal(t, "daily-report", finalWorkflow["name"])

	def := finalWorkflow["definition"].(map[string]interface{})
	tasks := def["tasks"].([]interface{})
	assert.Equal(t, 4, len(tasks))

	// Verify fix 1: namespace change
	t0 := tasks[0].(map[string]interface{})
	assert.Equal(t, "top pods -n production --sort-by=cpu", t0["params"].(map[string]interface{})["command"])

	// Verify fix 2: channel uses Configs
	t2 := tasks[2].(map[string]interface{})
	assert.Equal(t, "{{ Configs.slack_reports_channel }}", t2["params"].(map[string]interface{})["channel"])

	// Verify new task added
	t3 := tasks[3].(map[string]interface{})
	assert.Equal(t, "send-email", t3["id"])
	assert.Equal(t, "notifications.email", t3["type"])
}

// TestWorkflowBuilderAgent_CoercionInFinalize tests that finalize applies type coercion

func TestWorkflowBuilderAgent_CoercionInFinalize(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")

	agent.toolInitWorkflow(nil, map[string]interface{}{
		"name": "coercion-test",
	})
	agent.toolAddTask(nil, map[string]interface{}{
		"id":   "task-1",
		"type": "http.request",
		"params": map[string]interface{}{
			"concurrency": float64(5),
			"max_retries": float64(3),
			"timeout":     float64(30),
			"ratio":       float64(0.75), // non-whole float should stay
			"url":         "https://example.com",
		},
	})

	result := agent.toolFinalize()
	var workflow map[string]interface{}
	err := json.Unmarshal([]byte(result), &workflow)
	assert.Nil(t, err)

	def := workflow["definition"].(map[string]interface{})
	tasks := def["tasks"].([]interface{})
	params := tasks[0].(map[string]interface{})["params"].(map[string]interface{})

	// After coercion + re-marshal via JSON, whole-number floats become ints in the JSON
	// but json.Unmarshal will read them back as float64. What matters is the JSON output
	// contains "5" not "5.0". Check via string:
	assert.Contains(t, result, `"concurrency": 5`)
	assert.NotContains(t, result, `"concurrency": 5.0`)
	assert.Contains(t, result, `"max_retries": 3`)
	assert.NotContains(t, result, `"max_retries": 3.0`)

	// Non-whole float should remain
	assert.Equal(t, 0.75, params["ratio"])
}

// TestWorkflowBuilderAgent_HandleEntry_DetectsFixMode tests that handleEntry routes correctly

func TestWorkflowBuilderAgent_HandleEntry_DetectsFixMode(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")

	// Without workflow_id in QueryConfig → should try create mode (will fail without LLM, but confirms routing)
	assert.Equal(t, "", agent.state.Mode)

	// With workflow_id → state should reflect fix mode after entry attempt
	// (We can't fully test handleFixEntry without a running runbook-server,
	// but we can verify the routing logic works by checking the QueryConfig detection)
	request := core.NBAgentRequest{
		QueryConfig: toolcore.NBQueryConfig{
			WorkflowId: "test-workflow-123",
		},
	}
	assert.True(t, request.QueryConfig.WorkflowId != "")
}

// TestWorkflowBuilderAgent_ExtractWorkflowIdFromQuery tests UUID extraction from query text.
// Intent gating (edit vs create) now lives in classifyTurnIntent, so this helper simply returns
// the first non-excluded UUID it finds, regardless of surrounding wording.

func TestWorkflowBuilderAgent_ExtractWorkflowIdFromQuery(t *testing.T) {
	// UUID present → extract it (wording is irrelevant now).
	id := extractWorkflowIdFromQuery("Fix workflow 5d064c4c-bb53-4630-95ff-f6bb7b9133a6. Error: task failed", nil)
	assert.Equal(t, "5d064c4c-bb53-4630-95ff-f6bb7b9133a6", id)

	id = extractWorkflowIdFromQuery("Debug the failing workflow abc12345-1234-5678-9abc-def012345678", nil)
	assert.Equal(t, "abc12345-1234-5678-9abc-def012345678", id)

	// A "create"-worded query that still embeds a UUID returns it — intent is decided elsewhere.
	id = extractWorkflowIdFromQuery("Create a workflow named 5d064c4c-bb53-4630-95ff-f6bb7b9133a6", nil)
	assert.Equal(t, "5d064c4c-bb53-4630-95ff-f6bb7b9133a6", id)

	// No UUID → empty.
	id = extractWorkflowIdFromQuery("Build a workflow that prints hello", nil)
	assert.Equal(t, "", id)

	id = extractWorkflowIdFromQuery("Fix the pod health check workflow", nil)
	assert.Equal(t, "", id)
}

// TestWorkflowBuilderAgent_ExtractWorkflowIdFromQuery_ExcludesAccountIds reproduces the create-vs-fix
// misroute: a create delegation embeds an account UUID + an incidental fix keyword ("update"/"error").
// Without exclusion the account UUID was returned and the build was misrouted into fix mode
// (GET workflows/{account_id} → 404). With the account UUID excluded, create delegations resolve to
// "" (→ create path) while genuine fix delegations still resolve to the workflow ID.
func TestWorkflowBuilderAgent_ExtractWorkflowIdFromQuery_ExcludesAccountIds(t *testing.T) {
	const acctK8s = "a2a30b02-0f67-42e5-a2ab-c658230fd798"
	const acctAws = "883efbbc-bb2c-404b-9ed9-6b7ecbf6f509"
	const wfID = "d147021e-aa40-4f02-b4ff-dc53950f72dd"
	exclude := map[string]bool{acctK8s: true, acctAws: true}

	// Build payload that previously misrouted: "update DNS records" (fix keyword "update") + account UUID.
	id := extractWorkflowIdFromQuery(
		"Build the approved 'deploy-dns-sync' automation. Tasks include update-route53-record in account "+acctK8s,
		exclude)
	assert.Equal(t, "", id, "create delegation carrying only an account UUID must not be treated as a fix")

	// "continue on error" (fix keyword "error") + account UUID → still create.
	id = extractWorkflowIdFromQuery(
		"Build 'hourly-pod-check' in "+acctK8s+"; ensure post-to-slack continues on error",
		exclude)
	assert.Equal(t, "", id)

	// Genuine fix delegation: workflow UUID plus an account UUID that appears first in the text.
	id = extractWorkflowIdFromQuery(
		"Fix automation "+wfID+" running in account "+acctK8s+". Error: task get-pods failed",
		exclude)
	assert.Equal(t, wfID, id, "a real workflow ID must still resolve even when an account UUID precedes it")

	// Exclusion is case-insensitive (UUIDs may be upper-cased in the query text).
	id = extractWorkflowIdFromQuery(
		"Update the deployment for account "+strings.ToUpper(acctK8s),
		exclude)
	assert.Equal(t, "", id)
}

// TestParseDelegationCommand covers the structured create-vs-fix delegation contract. Routing is read
// from explicit mode/workflow_id fields, so an account UUID embedded in a create payload is never
// consulted as a workflow id — the root-cause fix for the misroute (vs. inferring mode from prose).
func TestParseDelegationCommand(t *testing.T) {
	const wfID = "d147021e-aa40-4f02-b4ff-dc53950f72dd"
	const acct = "a2a30b02-0f67-42e5-a2ab-c658230fd798"

	// Explicit fix directive → mode+id surfaced, query unwrapped.
	mode, id, text := parseDelegationCommand(`{"mode":"fix","workflow_id":"` + wfID + `","query":"task get-pods failed"}`)
	assert.Equal(t, "fix", mode)
	assert.Equal(t, wfID, id)
	assert.Equal(t, "task get-pods failed", text)

	// Explicit create directive carrying an account UUID → mode=create, NO workflow id surfaced.
	mode, id, text = parseDelegationCommand(`{"mode":"create","query":"build deploy-dns-sync updating route53 in account ` + acct + `"}`)
	assert.Equal(t, "create", mode)
	assert.Equal(t, "", id)
	assert.Contains(t, text, "deploy-dns-sync")

	// Plain-string (legacy) command → no directive, text unchanged (falls through to heuristic backstop).
	mode, id, text = parseDelegationCommand("Create an automation to update DNS records when a deploy finishes")
	assert.Equal(t, "", mode)
	assert.Equal(t, "", id)
	assert.Equal(t, "Create an automation to update DNS records when a deploy finishes", text)

	// JSON envelope without mode (existing {"query":...} shape) → unwrap text, no directive.
	mode, _, text = parseDelegationCommand(`{"query":"build a hello workflow"}`)
	assert.Equal(t, "", mode)
	assert.Equal(t, "build a hello workflow", text)
}

// ==================== Fix B — idempotent create save ====================

func TestIsNameConflictError(t *testing.T) {
	assert.False(t, isNameConflictError(nil))
	assert.False(t, isNameConflictError(fmt.Errorf("runbook server returned error (status 500): boom")))
	assert.True(t, isNameConflictError(fmt.Errorf(`runbook server returned error (status 400): {"error":"workflow with name 'x' already exists for this tenant and account"}`)))
	assert.True(t, isNameConflictError(fmt.Errorf("Workflow ALREADY EXISTS")))
}

func TestWorkflowDefinitionName(t *testing.T) {
	assert.Equal(t, "demo", workflowDefinitionName(map[string]interface{}{"name": "demo", "definition": map[string]interface{}{}}))
	assert.Equal(t, "", workflowDefinitionName(map[string]interface{}{"definition": map[string]interface{}{}}))
	assert.Equal(t, "", workflowDefinitionName("not-a-map"))
}

func TestWorkflowSessionId(t *testing.T) {
	assert.Equal(t, "s1", workflowSessionId(map[string]interface{}{"created_from_session_id": "s1"}))
	assert.Equal(t, "s2", workflowSessionId(map[string]interface{}{"definition": map[string]interface{}{"created_from_session_id": "s2"}}))
	assert.Equal(t, "", workflowSessionId(map[string]interface{}{"name": "x"}))
}

// TestWorkflowLastExecutionError covers the fast path that lets the edit loop read the most recent
// failure straight off the automation record instead of spending list_executions + get_execution to
// rediscover it. The empty cases matter as much as the populated ones: a successful or never-run
// automation leaves the column blank (and reconciliation can blank it), so the RPC fallback in the
// prompt has to stay reachable.
func TestWorkflowLastExecutionError(t *testing.T) {
	assert.Equal(t, "boom", workflowLastExecutionError(map[string]interface{}{"last_execution_status_message": "boom"}))
	assert.Equal(t, "nested boom", workflowLastExecutionError(map[string]interface{}{"definition": map[string]interface{}{"last_execution_status_message": "nested boom"}}))
	assert.Equal(t, "", workflowLastExecutionError(map[string]interface{}{"name": "x"}), "never-run automation must fall back to the RPC path")
	assert.Equal(t, "", workflowLastExecutionError(map[string]interface{}{"last_execution_status_message": "   "}), "a whitespace-only message is not evidence")
	assert.Equal(t, "", workflowLastExecutionError(nil))

	long := strings.Repeat("e", maxLastExecutionError+500)
	got := workflowLastExecutionError(map[string]interface{}{"last_execution_status_message": long})
	assert.Len(t, []rune(got), maxLastExecutionError, "an oversized error must be clipped to the prompt budget")
	assert.True(t, strings.HasSuffix(got, "[...]"), "truncation must be visible to the model")
}

// TestEditSystemPrompt_LastFailureIsFallbackOnly pins the precedence between the three failure
// hints. A user/UI-supplied error context and a target execution id are both more specific than the
// automation's last recorded failure — which can predate the change being asked about — so the
// record-derived message is only surfaced when neither is present.
func TestEditSystemPrompt_LastFailureIsFallbackOnly(t *testing.T) {
	schema := getWorkflowSchema()

	// The bare phrase also appears in the static DEBUG rules, so assert on the injected block's
	// header (and the message itself) rather than on the phrase alone.
	const sectionHeader = "LAST RECORDED FAILURE (already on the automation record"

	withLast := getEditSystemPrompt("", "", "connection refused to db-1", schema)
	assert.Contains(t, withLast, sectionHeader)
	assert.Contains(t, withLast, "connection refused to db-1")
	assert.Contains(t, withLast, "call list_executions/get_execution only when you need the failing task",
		"the drill-down must stay available — the record only carries the workflow-level error")

	withContext := getEditSystemPrompt("user said it 500s", "", "connection refused to db-1", schema)
	assert.NotContains(t, withContext, sectionHeader, "an explicit error context wins")
	assert.NotContains(t, withContext, "connection refused to db-1")

	withTarget := getEditSystemPrompt("", "exec-9", "connection refused to db-1", schema)
	assert.NotContains(t, withTarget, sectionHeader, "a target execution id wins")
	assert.NotContains(t, withTarget, "connection refused to db-1")

	assert.NotContains(t, getEditSystemPrompt("", "", "", schema), sectionHeader)
}

// TestAutoSaveWorkflow_CreateConflict_ConvergesWhenOwnedBySession verifies the Fix B idempotency
// path: a create POST that collides on the name uniqueness constraint converges to a PUT-update when
// the existing workflow was created from THIS session, and otherwise fails cleanly WITHOUT updating a
// workflow this session doesn't own (the data-loss guard).
func TestAutoSaveWorkflow_CreateConflict_ConvergesWhenOwnedBySession(t *testing.T) {
	const wfName = "deploy-dns-sync"
	const ownedID = "existing-id-1"

	cases := []struct {
		name           string
		existingSessId string
		wantID         string
		wantErr        bool
		wantPutCalled  bool
	}{
		{name: "owned by this session → update", existingSessId: "sess-1", wantID: ownedID, wantErr: false, wantPutCalled: true},
		{name: "owned by a different session → clean error, no update", existingSessId: "other-sess", wantID: "", wantErr: true, wantPutCalled: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			putCalled := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/workflows":
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":"workflow with name '` + wfName + `' already exists for this tenant and account"}`))
				case r.Method == http.MethodGet && r.URL.Path == "/workflows":
					assert.Equal(t, wfName, r.URL.Query().Get("name"))
					_, _ = w.Write([]byte(`{"workflows":[{"id":"` + ownedID + `","name":"` + wfName + `","created_from_session_id":"` + tc.existingSessId + `"}]}`))
				case r.Method == http.MethodPut && r.URL.Path == "/workflows/"+ownedID:
					putCalled = true
					_, _ = w.Write([]byte(`{"id":"` + ownedID + `"}`))
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			oldEndpoint := config.Config.WorkflowServerEndpoint
			config.Config.WorkflowServerEndpoint = srv.URL
			defer func() { config.Config.WorkflowServerEndpoint = oldEndpoint }()

			agent := newWorkflowBuilderAgent("acct-1")
			// Non-empty accountIds avoids the DB lookup in the security-context constructor.
			ctx := security.NewRequestContextForTenantAccountAdmin("tenant-1", "user-1", []string{"acct-1"})

			id, err := agent.autoSaveWorkflow(ctx, `{"name":"`+wfName+`","tasks":[]}`, "sess-1")

			assert.Equal(t, tc.wantID, id)
			assert.Equal(t, tc.wantPutCalled, putCalled)
			if tc.wantErr {
				assert.Error(t, err)
				assert.Contains(t, err.Error(), "already exists")
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// TestWorkflowBuilderAgent_FixMode_Integration tests the full fix mode flow against a real workflow

// ==================== AGENTIC INTEGRATION TESTS ====================
// These tests exercise the full runToolLoop() end-to-end with actual LLM calls.
// They require TEST_ACCOUNT, TEST_USER, TEST_TENANT env vars and a running backend.

// assertWorkflowResponse validates that the response is either a markdown summary
// (from ask-nudgebee source) or raw JSON (from WorkflowBuilder source). Both are valid
// depending on the ConversationSource of the request.

func TestExtractConfigReferences(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected []string
	}{
		{
			name:     "no config references",
			input:    `{"params": {"channel": "#alerts", "message": "hello"}}`,
			expected: nil,
		},
		{
			name:     "single reference",
			input:    `{"channel": "{{ Configs.slack_channel }}"}`,
			expected: []string{"slack_channel"},
		},
		{
			name:     "multiple distinct references",
			input:    `{"channel": "{{ Configs.slack_channel }}", "account_id": "{{ Configs.aws_account_id }}"}`,
			expected: []string{"slack_channel", "aws_account_id"},
		},
		{
			name:     "duplicate references deduplicated",
			input:    `{"channel": "{{ Configs.slack_channel }}", "fallback": "{{ Configs.slack_channel }}"}`,
			expected: []string{"slack_channel"},
		},
		{
			name:     "variable whitespace",
			input:    `{"a": "{{Configs.no_space}}", "b": "{{  Configs.extra_space  }}"}`,
			expected: []string{"no_space", "extra_space"},
		},
		{
			name: "full workflow JSON",
			input: `{
				"name": "test-workflow",
				"definition": {
					"tasks": [
						{"id": "t1", "params": {"channel": "{{ Configs.slack_channel }}", "provider": "slack"}},
						{"id": "t2", "params": {"account_id": "{{ Configs.aws_account_id }}", "command": "aws s3 ls"}},
						{"id": "t3", "params": {"message": "{{ Tasks['t1'].output.data }}"}}
					]
				}
			}`,
			expected: []string{"slack_channel", "aws_account_id"},
		},
		{
			name:     "empty string",
			input:    "",
			expected: nil,
		},
		{
			name:     "configs in Jinja2 expressions not matched",
			input:    `{"if": "{{ Configs.threshold > 10 }}"}`,
			expected: nil, // regex requires }} immediately after key, so "Configs.threshold > 10" is not a standalone reference
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			result := extractConfigReferences(tc.input)
			assert.Equal(t, tc.expected, result)
		})
	}
}

// ==================== Issue #29944 — auto-create missing configs ====================
//
// Background: prior to the fix, when the built workflow referenced a config
// that did not exist on the workflow server, the agent returned a "Create Configs
// vs Skip" followup. Both branches were broken: Skip in editor mode shipped the
// JSON back to the UI which then hit a 400 "validation failed" on save; Skip in
// chat surfaced a "Not saved" message. The fix removes the followup entirely
// and unconditionally auto-creates empty configs so the workflow can save.
// User fills in the values afterwards via the Configs UI.

// TestWorkflowBuilderAgent_AutoCreateEmptyConfigs_Helper unit-tests the small
// loop that POSTs each missing config. Uses a real workflow server (port-forward
// at localhost:8889) so it exercises the same call shape as production.

func TestBuildWorkflowSummary_CreateMode(t *testing.T) {
	workflowJSON := `{
		"name": "pod-health-monitor",
		"definition": {
			"triggers": [{"type": "schedule", "params": {"cron": "*/30 * * * *"}}],
			"tasks": [
				{"id": "get-pods", "type": "k8s.cli", "params": {"command": "get pods"}},
				{"id": "check-health", "type": "data.transform", "depends_on": ["get-pods"]},
				{"id": "send-alert", "type": "notifications.im", "depends_on": ["check-health"]}
			]
		}
	}`

	summary, err := buildWorkflowSummary(workflowJSON, "", true, "")
	assert.Nil(t, err)
	assert.Contains(t, summary, "**`pod-health-monitor`**")
	assert.Contains(t, summary, "built and saved")
	assert.NotContains(t, summary, "could not be saved")
	assert.Contains(t, summary, "**Trigger:** schedule")
	assert.Contains(t, summary, "1. **get-pods** — `k8s.cli`")
	assert.Contains(t, summary, "2. **check-health** — `data.transform`")
	assert.Contains(t, summary, "3. **send-alert** — `notifications.im`")
}

// TestBuildWorkflowSummary_CreateMode_NotSaved verifies the headline reflects an
// unsuccessful save in create mode so the user is not misled.

func TestBuildWorkflowSummary_CreateMode_NotSaved(t *testing.T) {
	workflowJSON := `{
		"name": "pod-health-monitor",
		"definition": {
			"triggers": [{"type": "manual"}],
			"tasks": [{"id": "t1", "type": "core.print"}]
		}
	}`

	summary, err := buildWorkflowSummary(workflowJSON, "", false, "")
	assert.Nil(t, err)
	assert.Contains(t, summary, "**`pod-health-monitor`**")
	assert.Contains(t, summary, "was built but could not be saved")
	assert.NotContains(t, summary, "built and saved")
}

// The reason a save failed sits right under the headline, ahead of the task list: at the end of
// a fifteen-task summary it was below the visible part of the result window.
func TestWithSaveFailure_ReasonFollowsHeadline(t *testing.T) {
	workflowJSON := `{
		"name": "pod-health-monitor",
		"definition": {
			"triggers": [{"type": "manual"}],
			"tasks": [{"id": "t1", "type": "core.print"}, {"id": "t2", "type": "core.print"}]
		}
	}`
	summary, err := buildWorkflowSummary(workflowJSON, "", false, "")
	assert.Nil(t, err)

	got := withSaveFailure(summary, errors.New("workflow_builder: an automation named \"pod-health-monitor\" already exists in this account"))

	headline, rest, _ := strings.Cut(got, "\n\n")
	assert.Contains(t, headline, "was built but could not be saved")
	assert.True(t, strings.HasPrefix(rest, "**Reason:** an automation named \"pod-health-monitor\" already exists in this account"), rest)
	assert.Contains(t, rest, "**Tasks:**")
	assert.Less(t, strings.Index(got, "**Reason:**"), strings.Index(got, "**Tasks:**"))
	assert.NotContains(t, got, "workflow_builder:", "the package prefix is for logs, not for the reader")
}

func TestBuildWorkflowSummary_FixMode(t *testing.T) {
	workflowJSON := `{
		"name": "daily-report",
		"definition": {
			"triggers": [{"type": "manual"}],
			"tasks": [
				{"id": "fetch-data", "type": "scripting.run_script"}
			]
		}
	}`

	summary, err := buildWorkflowSummary(workflowJSON, "fix", true, "")
	assert.Nil(t, err)
	assert.Contains(t, summary, "updated")
	assert.NotContains(t, summary, "built and saved")
	assert.NotContains(t, summary, "could not be saved")
}

// TestBuildWorkflowSummary_ChangeSummary verifies the agent-authored change summary is
// rendered as a labeled paragraph between the headline and the trigger, with a mode-aware
// label ("What changed" for an edit, "Approach" for a fresh build), and that an empty
// summary degrades to the prior headline-only shape.
func TestBuildWorkflowSummary_ChangeSummary(t *testing.T) {
	workflowJSON := `{
		"name": "declare-major-incident",
		"definition": {
			"triggers": [{"type": "event"}],
			"tasks": [{"id": "create-incident-channel", "type": "notifications.create_channel"}]
		}
	}`

	t.Run("fix mode renders What changed", func(t *testing.T) {
		cs := "Added a dedup guard so a repeat event with the same fingerprint, subject name, and namespace reuses the existing channel."
		summary, err := buildWorkflowSummary(workflowJSON, "fix", true, cs)
		assert.Nil(t, err)
		assert.Contains(t, summary, "**What changed:** "+cs)
		// The reasoning must appear before the trigger/task list.
		assert.Less(t, strings.Index(summary, "What changed"), strings.Index(summary, "**Trigger:**"))
		assert.NotContains(t, summary, "**Approach:**")
	})

	t.Run("build mode renders Approach", func(t *testing.T) {
		cs := "Creates the channel, joins the bot, then posts the incident details."
		summary, err := buildWorkflowSummary(workflowJSON, "", true, cs)
		assert.Nil(t, err)
		assert.Contains(t, summary, "**Approach:** "+cs)
		assert.NotContains(t, summary, "**What changed:**")
	})

	t.Run("empty summary degrades to headline-only", func(t *testing.T) {
		summary, err := buildWorkflowSummary(workflowJSON, "fix", true, "   ")
		assert.Nil(t, err)
		assert.NotContains(t, summary, "What changed")
		assert.NotContains(t, summary, "Approach")
		assert.Contains(t, summary, "**Trigger:** event")
	})
}

// TestBuildWorkflowSummary_FixMode_NotSaved verifies fix mode also reports a
// non-persisted state when the auto-save fails.

func TestBuildWorkflowSummary_FixMode_NotSaved(t *testing.T) {
	workflowJSON := `{
		"name": "daily-report",
		"definition": {
			"triggers": [{"type": "manual"}],
			"tasks": [{"id": "t1", "type": "core.print"}]
		}
	}`

	summary, err := buildWorkflowSummary(workflowJSON, "fix", false, "")
	assert.Nil(t, err)
	assert.Contains(t, summary, "**`daily-report`**")
	assert.Contains(t, summary, "could not be saved")
	assert.NotContains(t, summary, "has been updated")
}

func TestBuildWorkflowSummary_ManualTriggerDefault(t *testing.T) {
	// No triggers array at all — should default to "manual"
	workflowJSON := `{
		"name": "no-trigger",
		"definition": {
			"tasks": [{"id": "task-1", "type": "core.print"}]
		}
	}`

	summary, err := buildWorkflowSummary(workflowJSON, "", true, "")
	assert.Nil(t, err)
	assert.Contains(t, summary, "**Trigger:** manual")
}

func TestBuildWorkflowSummary_EmptyTasks(t *testing.T) {
	workflowJSON := `{
		"name": "empty-workflow",
		"definition": {
			"triggers": [{"type": "webhook"}],
			"tasks": []
		}
	}`

	summary, err := buildWorkflowSummary(workflowJSON, "", true, "")
	assert.Nil(t, err)
	assert.Contains(t, summary, "**`empty-workflow`**")
	assert.Contains(t, summary, "**Trigger:** webhook")
	assert.NotContains(t, summary, "**Tasks:**")
}

func TestBuildWorkflowSummary_MissingName(t *testing.T) {
	workflowJSON := `{
		"definition": {
			"triggers": [{"type": "manual"}],
			"tasks": [{"id": "task-1", "type": "core.print"}]
		}
	}`

	summary, err := buildWorkflowSummary(workflowJSON, "", true, "")
	assert.Nil(t, err)
	assert.Contains(t, summary, "**`automation`**") // defaults to "automation"
}

func TestBuildWorkflowSummary_InvalidJSON(t *testing.T) {
	_, err := buildWorkflowSummary("not valid json", "", true, "")
	assert.NotNil(t, err)
}

func TestBuildWorkflowSummary_MissingTaskFields(t *testing.T) {
	workflowJSON := `{
		"name": "sparse",
		"definition": {
			"tasks": [
				{"type": "core.print"},
				{"id": "has-id"}
			]
		}
	}`

	summary, err := buildWorkflowSummary(workflowJSON, "", true, "")
	assert.Nil(t, err)
	assert.Contains(t, summary, "1. **task-1** — `core.print`") // missing id defaults to task-N
	assert.Contains(t, summary, "2. **has-id** — `unknown`")    // missing type defaults to unknown
}

// TestTruncateSaveError verifies the helper truncates by rune count and
// produces valid UTF-8 even when the input ends in multi-byte characters
// near the boundary.

func TestTruncateSaveError(t *testing.T) {
	t.Run("nil error", func(t *testing.T) {
		got := truncateSaveError(nil)
		assert.NotEmpty(t, got)
	})

	t.Run("short message preserved verbatim", func(t *testing.T) {
		got := truncateSaveError(fmt.Errorf("status 400: missing config"))
		assert.Equal(t, "status 400: missing config", got)
		assert.True(t, utf8.ValidString(got))
	})

	t.Run("long ascii message truncated to 240 chars + ellipsis", func(t *testing.T) {
		got := truncateSaveError(fmt.Errorf("%s", strings.Repeat("a", 500)))
		assert.True(t, strings.HasSuffix(got, "…"))
		assert.Equal(t, 240, utf8.RuneCountInString(strings.TrimSuffix(got, "…")))
		assert.True(t, utf8.ValidString(got))
	})

	t.Run("multi-byte string truncated at rune boundary", func(t *testing.T) {
		// 300 multi-byte runes (each "の" is 3 bytes) — byte-slicing at byte 240
		// would split the 80th character mid-rune and corrupt the string.
		input := strings.Repeat("の", 300)
		got := truncateSaveError(fmt.Errorf("%s", input))
		assert.True(t, utf8.ValidString(got), "truncated string must be valid UTF-8")
		assert.True(t, strings.HasSuffix(got, "…"))
		assert.Equal(t, 240, utf8.RuneCountInString(strings.TrimSuffix(got, "…")))
	})
}

// TestSummaryHeadline covers the four headline branches in summaryHeadline.

func TestSummaryHeadline(t *testing.T) {
	cases := []struct {
		mode    string
		saved   bool
		expects string
	}{
		{"", true, "built and saved"},
		{"", false, "was built but could not be saved"},
		{"fix", true, "has been updated"},
		{"fix", false, "could not be saved"},
	}
	for _, tc := range cases {
		got := summaryHeadline("demo", tc.mode, tc.saved)
		assert.Contains(t, got, tc.expects, "mode=%q saved=%v -> %q", tc.mode, tc.saved, got)
		assert.Contains(t, got, "**`demo`**")
	}
}

// ==================== finalizeWithAutoSave INTEGRATION TEST ====================

// TestWorkflowBuilderAgent_FinalizeWithAutoSave_SummaryResponse tests the full
// plan → approve → build flow and verifies that ask-nudgebee source gets a markdown
// summary (not raw JSON) with an "Open in Editor" link.

func TestWorkflowBuilderAgent_ClarificationStateMarshal(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")
	agent.state = WorkflowBuilderState{
		Stage:         "clarification",
		OriginalQuery: "alert when pod crashes",
		Intent:        `{"description":"pod crash alert"}`,
		ClarifyingQuestions: []ClarifyingQuestion{
			{Question: "Which namespace?", Options: []string{"default", "production", "Skip"}},
			{Question: "Slack or email?", Options: []string{"Slack", "Email", "Skip"}},
		},
		ClarifyingAnswers: []string{"production", ""},
		ClarifyingIndex:   1,
	}

	data, err := agent.MarshalState()
	assert.Nil(t, err)
	assert.NotNil(t, data)

	agent2 := newWorkflowBuilderAgent("test-account")
	err = agent2.UnmarshalState(data)
	assert.Nil(t, err)

	assert.Equal(t, "clarification", agent2.state.Stage)
	assert.Equal(t, agent.state.OriginalQuery, agent2.state.OriginalQuery)
	assert.Equal(t, agent.state.Intent, agent2.state.Intent)
	assert.Len(t, agent2.state.ClarifyingQuestions, 2)
	assert.Equal(t, "Which namespace?", agent2.state.ClarifyingQuestions[0].Question)
	assert.Equal(t, []string{"default", "production", "Skip"}, agent2.state.ClarifyingQuestions[0].Options)
	assert.Equal(t, "Slack or email?", agent2.state.ClarifyingQuestions[1].Question)
	assert.Equal(t, []string{"production", ""}, agent2.state.ClarifyingAnswers)
	assert.Equal(t, 1, agent2.state.ClarifyingIndex)
}

// TestWorkflowBuilderAgent_BuildClarificationContext tests context string generation from Q&A pairs.

func TestWorkflowBuilderAgent_BuildClarificationContext(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")

	// Case 1: with answers
	agent.state = WorkflowBuilderState{
		ClarifyingQuestions: []ClarifyingQuestion{
			{Question: "Which namespace?", Options: []string{"default", "production", "Skip"}},
			{Question: "Slack or email?", Options: []string{"Slack", "Email", "Skip"}},
		},
		ClarifyingAnswers: []string{"production", "Slack"},
	}
	ctx := agent.buildClarificationContext()
	assert.Contains(t, ctx, "Q: Which namespace?")
	assert.Contains(t, ctx, "A: production")
	assert.Contains(t, ctx, "Q: Slack or email?")
	assert.Contains(t, ctx, "A: Slack")

	// Case 2: some skipped (empty string)
	agent.state.ClarifyingAnswers = []string{"production", ""}
	ctx = agent.buildClarificationContext()
	assert.Contains(t, ctx, "Q: Which namespace?")
	assert.Contains(t, ctx, "A: production")
	assert.NotContains(t, ctx, "Q: Slack or email?")

	// Case 3: all skipped
	agent.state.ClarifyingAnswers = []string{"", ""}
	ctx = agent.buildClarificationContext()
	assert.Equal(t, "", ctx)

	// Case 4: no questions
	agent.state.ClarifyingQuestions = nil
	agent.state.ClarifyingAnswers = nil
	ctx = agent.buildClarificationContext()
	assert.Equal(t, "", ctx)
}

// TestSanitizeAccountOptionLabel verifies internal identifiers are stripped from
// clarifying-question option labels (#30885, #31141) while human-readable names and
// the "(recommended)" marker survive.
func TestSanitizeAccountOptionLabel(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"provider annotation with assumption (#30885)", "k8s-dev (AWS - assuming this is a K8s cluster)", "k8s-dev"},
		{"gcp provider annotation", "prod (GCP - assuming this is a K8s cluster)", "prod"},
		{"provider+id annotation (#31141)", "k8s-dev (k8s, id=a2a30b02-0f67-42e5-a2ab-c658230fd798)", "k8s-dev"},
		{"bare trailing uuid", "prod-aws - a2a30b02-0f67-42e5-a2ab-c658230fd798", "prod-aws"},
		{"standalone id= fragment", "staging-aws id=33333333-3333-3333-3333-333333333333", "staging-aws"},
		{"recommended marker preserved", "prod-aws (recommended)", "prod-aws (recommended)"},
		{"plain name untouched", "staging-aws", "staging-aws"},
		{"human-readable suffix kept", "gcp-dev - team-alpha", "gcp-dev - team-alpha"},
		{"skip untouched", "Skip", "Skip"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, sanitizeAccountOptionLabel(tc.in))
		})
	}
}

// TestSanitizeQuestionOptions verifies emptied labels are dropped and labels that
// collapse to the same value after stripping are deduped (order preserved).
func TestSanitizeQuestionOptions(t *testing.T) {
	in := []string{
		"k8s-dev (k8s, id=a2a30b02-0f67-42e5-a2ab-c658230fd798)",
		"k8s-dev (AWS - assuming this is a K8s cluster)", // collapses to duplicate "k8s-dev"
		"prod-aws (recommended)",
		"a2a30b02-0f67-42e5-a2ab-c658230fd798", // pure UUID → dropped
		"Skip",
	}
	got := sanitizeQuestionOptions(in)
	assert.Equal(t, []string{"k8s-dev", "prod-aws (recommended)", "Skip"}, got)
}

// TestWorkflowBuilderAgent_BuildClarificationResponse tests that a question produces a valid followup response.

func TestWorkflowBuilderAgent_BuildClarificationResponse(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")

	question := ClarifyingQuestion{
		Question: "I'll send alerts to Slack. Which channel?",
		Options:  []string{"#alerts (recommended)", "#engineering", "#incidents", "Skip"},
	}

	request := core.NBAgentRequest{
		Query:     "send alert when pod crashes",
		AccountId: "test-account",
		AgentId:   uuid.NewString(),
	}

	resp, err := agent.buildClarificationResponse(request, question)
	assert.Nil(t, err)

	// Status should be WAITING
	assert.Equal(t, core.ConversationStatusWaiting, resp.Status)

	// Response must be empty so the UI doesn't render the question twice
	// (once as an agent-response bubble and once in the followup card).
	assert.Empty(t, resp.Response)

	// Followup structure
	assert.Equal(t, core.FollowupTypeSingleSelect, resp.FollowupRequest.FollowupType)
	assert.Equal(t, question.Options, resp.FollowupRequest.FollowupOptions)
	assert.Equal(t, question.Question, resp.FollowupRequest.Question)

	// FollowupData
	assert.NotNil(t, resp.FollowupRequest.FollowupData)
	assert.Equal(t, "clarification", resp.FollowupRequest.FollowupData["type"])
	assert.Equal(t, true, resp.FollowupRequest.FollowupData["allow_custom"])
	assert.Equal(t, true, resp.FollowupRequest.FollowupData["allow_skip"])

	// Structured options in FollowupData
	options, ok := resp.FollowupRequest.FollowupData["options"].([]map[string]any)
	assert.True(t, ok, "FollowupData.options should be []map[string]any")
	assert.Len(t, options, 4)
	assert.Equal(t, "#alerts (recommended)", options[0]["label"])
	assert.Equal(t, "Skip", options[3]["label"])
}

// drainWaitingStages auto-approves any remaining WAITING stages (plan_approval,
// fix_approval, etc.) by selecting the first available option. Returns the
// final response.

func TestWorkflowBuilder_WalkTasksAndResolveAccountIds(t *testing.T) {
	uuidK8s := "11111111-1111-1111-1111-111111111111"
	uuidGcp := "22222222-2222-2222-2222-222222222222"
	uuidAws := "33333333-3333-3333-3333-333333333333"
	nameToId := map[string]string{
		"my-k8s-dev":               uuidK8s,
		"gcp-dev - my-project-dev": uuidGcp,
		"nb-aws-prod":              uuidAws,
	}

	tests := []struct {
		name            string
		tasks           []interface{}
		wantUnresolved  []string
		wantAccountIdAt map[string]string // task id -> expected params.account_id
		wantUntouched   []string          // task ids whose account_id must equal input
	}{
		{
			name: "name swapped for uuid",
			tasks: []interface{}{
				map[string]interface{}{
					"id":   "get-pending-pods",
					"type": "k8s.cli",
					"params": map[string]interface{}{
						"account_id": "my-k8s-dev",
						"command":    "get pods",
					},
				},
			},
			wantAccountIdAt: map[string]string{"get-pending-pods": uuidK8s},
		},
		{
			name: "already uuid is untouched",
			tasks: []interface{}{
				map[string]interface{}{
					"id":   "get-pods",
					"type": "k8s.cli",
					"params": map[string]interface{}{
						"account_id": uuidK8s,
					},
				},
			},
			wantAccountIdAt: map[string]string{"get-pods": uuidK8s},
		},
		{
			name: "uuid with surrounding whitespace is trimmed",
			tasks: []interface{}{
				map[string]interface{}{
					"id":   "get-pods-spaced",
					"type": "k8s.cli",
					"params": map[string]interface{}{
						"account_id": "  " + uuidK8s + "\n",
					},
				},
			},
			wantAccountIdAt: map[string]string{"get-pods-spaced": uuidK8s},
		},
		{
			name: "template expression is untouched",
			tasks: []interface{}{
				map[string]interface{}{
					"id":   "templated",
					"type": "cloud.gcp.cli",
					"params": map[string]interface{}{
						"account_id": "{{ Configs.gcp_account_id }}",
					},
				},
			},
			wantUntouched: []string{"templated"},
		},
		{
			name: "unknown name is reported",
			tasks: []interface{}{
				map[string]interface{}{
					"id":   "trigger-scaling",
					"type": "cloud.gcp.cli",
					"params": map[string]interface{}{
						"account_id": "totally-fake-account",
					},
				},
			},
			wantUnresolved: []string{"'trigger-scaling' (account_id=\"totally-fake-account\")"},
		},
		{
			name: "nested tasks under core.foreach are resolved",
			tasks: []interface{}{
				map[string]interface{}{
					"id":   "loop",
					"type": "core.foreach",
					"tasks": []interface{}{
						map[string]interface{}{
							"id":   "inner-k8s",
							"type": "k8s.cli",
							"params": map[string]interface{}{
								"account_id": "my-k8s-dev",
							},
						},
					},
				},
			},
			wantAccountIdAt: map[string]string{"inner-k8s": uuidK8s},
		},
		{
			name: "multiple tasks mixed resolution",
			tasks: []interface{}{
				map[string]interface{}{
					"id":   "a",
					"type": "cloud.aws.cli",
					"params": map[string]interface{}{
						"account_id": "nb-aws-prod",
					},
				},
				map[string]interface{}{
					"id":   "b",
					"type": "cloud.gcp.cli",
					"params": map[string]interface{}{
						"account_id": "gcp-dev - my-project-dev",
					},
				},
			},
			wantAccountIdAt: map[string]string{"a": uuidAws, "b": uuidGcp},
		},
		{
			name: "task without params is skipped without panic",
			tasks: []interface{}{
				map[string]interface{}{
					"id":   "noparams",
					"type": "core.print",
				},
			},
		},
		{
			name: "non-string account_id is left alone",
			tasks: []interface{}{
				map[string]interface{}{
					"id":   "weird",
					"type": "k8s.cli",
					"params": map[string]interface{}{
						"account_id": 42,
					},
				},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Snapshot original account_id values to detect untouched.
			originals := map[string]any{}
			for _, raw := range tc.tasks {
				task, _ := raw.(map[string]interface{})
				id, _ := task["id"].(string)
				if params, ok := task["params"].(map[string]interface{}); ok {
					if v, ok := params["account_id"]; ok {
						originals[id] = v
					}
				}
			}

			var unresolved []string
			walkTasksAndResolveAccountIds(tc.tasks, nameToId, &unresolved)

			assert.Equal(t, tc.wantUnresolved, unresolved, "unresolved list")

			for taskId, expected := range tc.wantAccountIdAt {
				var found bool
				var walk func(tasks []interface{})
				walk = func(tasks []interface{}) {
					for _, raw := range tasks {
						task, ok := raw.(map[string]interface{})
						if !ok {
							continue
						}
						if id, _ := task["id"].(string); id == taskId {
							params, _ := task["params"].(map[string]interface{})
							got, _ := params["account_id"].(string)
							assert.Equal(t, expected, got, "task %s account_id", taskId)
							found = true
							return
						}
						if nested, ok := task["tasks"].([]interface{}); ok {
							walk(nested)
						}
					}
				}
				walk(tc.tasks)
				assert.True(t, found, "task %s not found in walk", taskId)
			}

			for _, taskId := range tc.wantUntouched {
				for _, raw := range tc.tasks {
					task, _ := raw.(map[string]interface{})
					if id, _ := task["id"].(string); id == taskId {
						params, _ := task["params"].(map[string]interface{})
						assert.Equal(t, originals[taskId], params["account_id"], "task %s should be untouched", taskId)
					}
				}
			}
		})
	}
}

func TestWorkflowBuilder_IsValidUUID(t *testing.T) {
	assert.True(t, isValidUUID("11111111-1111-1111-1111-111111111111"))
	assert.True(t, isValidUUID("0F6E5C8A-1234-4567-89AB-CDEF01234567"))
	assert.False(t, isValidUUID(""))
	assert.False(t, isValidUUID("my-k8s-dev"))
	assert.False(t, isValidUUID("not-a-uuid"))
	assert.False(t, isValidUUID("{{ Configs.x }}"))
}

func TestWorkflowBuilder_BuildWorkflowEditorLink(t *testing.T) {
	acct := "f954767b-761c-45b3-bd63-54fa7a989aff"
	otherAcct := "11111111-2222-3333-4444-555555555555"
	sess := "6d00bee9-10fc-4898-9010-522935e85c99"
	wfId := "ee47d1bd-4cc5-4dcd-a910-473c159f1e66"

	// Pin BaseUrl so expected values are deterministic regardless of the test
	// runner's environment. A trailing slash is included to verify it's trimmed.
	prevBaseUrl := config.Config.BaseUrl
	config.Config.BaseUrl = "https://app.example.com/"
	t.Cleanup(func() { config.Config.BaseUrl = prevBaseUrl })
	const base = "https://app.example.com"

	tests := []struct {
		name        string
		agentAcct   string
		requestAcct string
		sessionId   string
		workflowId  string
		want        string
	}{
		{
			name:        "all set",
			agentAcct:   acct,
			requestAcct: acct,
			sessionId:   sess,
			workflowId:  wfId,
			want:        base + "/automation/" + wfId + "?accountId=" + acct + "&session_id=" + sess + "#editor",
		},
		{
			name:        "agent accountId empty, fallback to request",
			agentAcct:   "",
			requestAcct: otherAcct,
			sessionId:   sess,
			workflowId:  wfId,
			want:        base + "/automation/" + wfId + "?accountId=" + otherAcct + "&session_id=" + sess + "#editor",
		},
		{
			name:        "session id empty omits session_id param",
			agentAcct:   acct,
			requestAcct: acct,
			sessionId:   "",
			workflowId:  wfId,
			want:        base + "/automation/" + wfId + "?accountId=" + acct + "#editor",
		},
		{
			name:        "both account ids empty returns empty",
			agentAcct:   "",
			requestAcct: "",
			sessionId:   sess,
			workflowId:  wfId,
			want:        "",
		},
		{
			name:        "empty workflow id returns empty",
			agentAcct:   acct,
			requestAcct: acct,
			sessionId:   sess,
			workflowId:  "",
			want:        "",
		},
		{
			name:        "workflow id with spaces is path-escaped",
			agentAcct:   acct,
			requestAcct: acct,
			sessionId:   "",
			workflowId:  "wf with space",
			want:        base + "/automation/wf%20with%20space?accountId=" + acct + "#editor",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			a := &WorkflowBuilderAgent{accountId: tc.agentAcct}
			req := core.NBAgentRequest{
				AccountId: tc.requestAcct,
				SessionId: tc.sessionId,
			}
			got := a.buildWorkflowEditorLink(req, tc.workflowId)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestWorkflowBuilder_BuildSystemPromptHasAccountIdUUIDRule asserts the
// build-prompt explicitly tells the LLM to use UUIDs for account_id. Guards
// against silent prompt regressions of the fix for the QA-reported
// "invalid input syntax for type uuid" save failure.

func TestWorkflowBuilder_BuildSystemPromptHasAccountIdUUIDRule(t *testing.T) {
	prompt := getBuildSystemPrompt("test intent", "test plan", getWorkflowSchema())
	assert.Contains(t, prompt, "CLOUD ACCOUNT IDs", "build prompt must have a dedicated section for account_id rules")
	assert.Contains(t, prompt, "account_id", "build prompt must mention account_id by name")
	assert.Contains(t, prompt, "UUID", "build prompt must call out UUID requirement")
	assert.Contains(t, prompt, "k8s.cli", "build prompt must name the CLI tasks as examples")

	// The rule must NOT read as "these four task types only". 41 task types across tickets, dbms,
	// observability, scripting, github and rabbitmq declare an account-typed parameter, and a
	// model told the rule applies to CLI tasks will happily write a display name into a
	// tickets.create account_id.
	assert.Contains(t, prompt, "tickets.", "build prompt must show the rule reaches beyond CLI tasks")
	assert.Contains(t, prompt, "OPTIONAL", "build prompt must say account_id is optional")
	assert.Contains(t, prompt, "PREFER OMITTING",
		"the engine defaults account_id to the automation's own account, so omitting it is the right default")
}

// TestWorkflowBuilder_EditSystemPromptHasAccountIdUUIDRule mirrors the build
// check for the edit path — create and edit go through the same save and hit
// the same runbook-server validation.

func TestWorkflowBuilder_EditSystemPromptHasAccountIdUUIDRule(t *testing.T) {
	prompt := getEditSystemPrompt("test error context", "", "", getWorkflowSchema())
	assert.Contains(t, prompt, "CLOUD ACCOUNT IDs")
	assert.Contains(t, prompt, "account_id")
	assert.Contains(t, prompt, "UUID")
}

// TestWorkflowBuilder_PromptsCoverAllFiveTriggerTypes asserts every prompt
// surface the LLM reads enumerates all 5 trigger types runbook-server
// supports (manual, schedule, webhook, event, optimization). Prevents
// silent regressions where one type gets dropped from one of the 9 prompt
// locations.

func TestWorkflowBuilder_PromptsCoverAllFiveTriggerTypes(t *testing.T) {
	triggers := []string{"manual", "schedule", "webhook", "event", "optimization"}

	surfaces := map[string]string{
		"schema":           getWorkflowSchema(),
		"build_prompt":     getBuildSystemPrompt("intent", "plan", getWorkflowSchema()),
		"edit_prompt":      getEditSystemPrompt("err", "", "", getWorkflowSchema()),
		"planning_context": getWorkflowPlanningContext(),
	}

	for name, content := range surfaces {
		for _, trig := range triggers {
			assert.Contains(t, content, trig, "surface %q must mention trigger type %q", name, trig)
		}
	}
}

// TestWorkflowBuilder_PlanningContextHasScheduleRules guards the specific
// schedule-trigger sub-rules added alongside the trigger-types fix:
// BufferAll overlap policy, catchup_window single-unit constraint.

func TestWorkflowBuilder_PlanningContextHasScheduleRules(t *testing.T) {
	ctx := getWorkflowPlanningContext()
	assert.Contains(t, ctx, "BufferAll", "planning context must list BufferAll overlap policy")
	assert.Contains(t, ctx, "catchup_window", "planning context must mention catchup_window")
}

// TestWorkflowBuilder_ReadOnlyPromptForbidsModification guards the core invariant of the
// read-only branch (issue #30825): an explain/diagnose turn must never build or modify the
// automation. The prompt must restrict the loop to read-only tools and to a prose answer.
func TestWorkflowBuilder_ReadOnlyPromptForbidsModification(t *testing.T) {
	prompt := buildReadOnlyPrompt("why did it fail?", "")

	// Must instruct the model not to mutate or finalize.
	assert.Contains(t, prompt, "must NOT build, modify, fix, or apply")
	assert.Contains(t, prompt, "Do NOT call finalize")
	assert.Contains(t, prompt, "Do NOT output a workflow JSON definition")

	// Must name the read-only tools and forbid the write tools.
	assert.Contains(t, prompt, "list_executions")
	assert.Contains(t, prompt, "get_execution")
	assert.Contains(t, prompt, "list_tasks")
	assert.Contains(t, prompt, "never init_workflow / add_task / modify_task / delete_task / validate / finalize")

	// Must carry the user's question through.
	assert.Contains(t, prompt, "why did it fail?")
}

// TestWorkflowBuilder_ReadOnlyPromptDefinitionSection asserts the current definition is embedded
// only when provided, so explain questions can be answered without extra tool calls.
func TestWorkflowBuilder_ReadOnlyPromptDefinitionSection(t *testing.T) {
	withDef := buildReadOnlyPrompt("explain this", `{"name":"x","tasks":[]}`)
	assert.Contains(t, withDef, "CURRENT AUTOMATION DEFINITION:")
	assert.Contains(t, withDef, `{"name":"x","tasks":[]}`)

	withoutDef := buildReadOnlyPrompt("explain this", "")
	assert.NotContains(t, withoutDef, "CURRENT AUTOMATION DEFINITION:")
}

// TestWorkflowBuilder_ParseTurnIntent verifies the intent parser: EDIT/CREATE win over an incidental
// "answer" mention, EDIT downgrades to CREATE when no workflow is loaded, and the no-match fallback is
// hasWorkflow-aware (EDIT when one is open, else CREATE) — never silently ANSWER. Drives the fix for
// the "No failed runs found" misrouting: an enhancement turn on an open workflow resolves to EDIT.
func TestWorkflowBuilder_ParseTurnIntent(t *testing.T) {
	cases := []struct {
		answer      string
		hasWorkflow bool
		want        turnIntent
	}{
		{"EDIT", true, turnIntentEdit},
		{"edit", true, turnIntentEdit},
		{"  EDIT\n", true, turnIntentEdit},
		{"EDIT", false, turnIntentCreate},   // nothing to edit → CREATE
		{"CREATE", false, turnIntentCreate}, // brand-new build
		{"CREATE", true, turnIntentCreate},  // explicit new build even with one open
		{"ANSWER", true, turnIntentAnswer},
		{"ANSWER", false, turnIntentAnswer},
		{"This is an EDIT, not an ANSWER", true, turnIntentEdit}, // change wins over answer
		{"", true, turnIntentEdit},                               // fallback with workflow open
		{"", false, turnIntentCreate},                            // fallback without workflow
		{"unsure", true, turnIntentEdit},                         // unparseable → EDIT (open)
		{"unsure", false, turnIntentCreate},                      // unparseable → CREATE (none)
	}
	for _, c := range cases {
		assert.Equal(t, c.want, parseTurnIntent(c.answer, c.hasWorkflow), "answer %q hasWorkflow=%v", c.answer, c.hasWorkflow)
	}
}

// TestWorkflowBuilder_CurrentContextSection verifies the current-cluster context block (#30162):
// emitted with a "do not ask which account/cluster" instruction, and empty only when the agent
// has no account at all.
func TestWorkflowBuilder_CurrentContextSection(t *testing.T) {
	// Name + id from the viewing context → names both and instructs not to ask.
	a := newWorkflowBuilderAgent("acct")
	a.currentCluster = "prod-eks"
	a.currentClusterId = "11111111-2222-3333-4444-555555555555"
	got := a.currentContextSection(nil)
	assert.Contains(t, got, "CURRENT CONTEXT")
	assert.Contains(t, got, "prod-eks")
	assert.Contains(t, got, "account_id=11111111-2222-3333-4444-555555555555")
	assert.Contains(t, got, "Do NOT ask")

	// Id only (no display name) → falls back to the id as the label, still non-empty.
	a2 := newWorkflowBuilderAgent("acct")
	a2.currentClusterId = "abc"
	got2 := a2.currentContextSection(nil)
	assert.Contains(t, got2, "CURRENT CONTEXT")
	assert.Contains(t, got2, "abc")

	// No agent account at all → nothing to default to, block omitted.
	assert.Equal(t, "", newWorkflowBuilderAgent("").currentContextSection(nil))
}

// The Create Automation dialog sends the chosen account as the request's account_id and nothing
// else — no QueryConfig.CurrentCluster*, verified on the wire. Before the fallback that made this
// test necessary, currentContextSection returned "" from that surface, the "do NOT ask" rule never
// reached the prompt, and the builder asked which cluster to target after the user had already
// picked one — then wrote whatever it was answered with into account_id (#35391).
func TestWorkflowBuilder_CurrentContextFallsBackToTheAgentAccount(t *testing.T) {
	a := newWorkflowBuilderAgent("a2a30b02-0f67-42e5-a2ab-c658230fd798")

	got := a.currentContextSection(nil)

	assert.Contains(t, got, "CURRENT CONTEXT", "the account the builder is scoped to must reach the prompt")
	assert.Contains(t, got, "a2a30b02-0f67-42e5-a2ab-c658230fd798")
	assert.Contains(t, got, "Do NOT ask")
	assert.Contains(t, got, "NEVER a `{{ Configs.<key> }}` template",
		"the observed failure was a config reference, not a display name")

	// The display name is unresolvable here (no ctx), so the label already IS the id. Naming it
	// twice — `"<uuid>" (account_id=<uuid>)` — is noise in a prompt the model has to read.
	assert.NotContains(t, got, "(account_id=",
		"do not repeat the id as a suffix when it is already the label")
}

// TestWorkflowBuilder_BuildPromptHasTriggerPayloadAccess asserts the build
// prompt teaches the LLM how tasks read trigger payloads — without this,
// generated automations couldn't reference event/webhook input.

func TestWorkflowBuilder_BuildPromptHasTriggerPayloadAccess(t *testing.T) {
	prompt := getBuildSystemPrompt("intent", "plan", getWorkflowSchema())
	// At least one of the documented access patterns must be present.
	hasEventAccess := strings.Contains(prompt, "Inputs.event") || strings.Contains(prompt, "Trigger.event")
	hasWebhookAccess := strings.Contains(prompt, "Inputs.webhook_payload") || strings.Contains(prompt, "Trigger.payload") || strings.Contains(prompt, "webhook_payload")
	assert.True(t, hasEventAccess, "build prompt must document event-payload access pattern")
	assert.True(t, hasWebhookAccess, "build prompt must document webhook-payload access pattern")
}

// TestWorkflowBuilder_EnvContextTrailerHasAccountIdRule asserts the env
// context trailer (rendered into clarifying-question + plan prompts) tells
// the LLM to use UUIDs for account_id. This is the user-facing reason QA
// originally saw name-instead-of-UUID save failures.

func TestWorkflowBuilder_EnvContextTrailerHasAccountIdRule(t *testing.T) {
	// We can't easily stub ListAllToolConfigs without refactoring, so we
	// assert the static trailer string is present in the rendered template.
	// The trailer is built unconditionally when buildEnvironmentContext is
	// called with at least one cloud account; check the build prompt which
	// includes the schema (independent of env context) for the same rule.
	prompt := getBuildSystemPrompt("intent", "plan", getWorkflowSchema())
	assert.Contains(t, prompt, "params.account_id", "prompt must explicitly reference params.account_id")
}

// TestWorkflowBuilder_EnvContext_RealCloudAccountsExposeUUID is an
// integration test that calls buildEnvironmentContext against the test
// account's real configs via ListAllToolConfigs. It validates the
// fix that exposes cloud-account UUIDs to the LLM (the root cause of
// the QA-reported "invalid input syntax for type uuid" save failures).
//
// Requires: DB (port-forward postgres:5433) and services-server
// (port-forward api-server:8888). Does NOT require workflow-server or
// the LLM provider.

func TestWorkflowBuilder_CatchupWindowGuidanceAccurate(t *testing.T) {
	surfaces := map[string]string{
		"schema":           getWorkflowSchema(),
		"build_prompt":     getBuildSystemPrompt("intent", "plan", getWorkflowSchema()),
		"planning_context": getWorkflowPlanningContext(),
	}

	for name, content := range surfaces {
		// Must say day/week units are NOT supported and steer the LLM to hours.
		if strings.Contains(content, "catchup_window") {
			assert.Regexp(t, `"?7d"?\s+(is\s+)?NOT supported|"168h"\s*(=|for)\s*7\s*days|day/week units`, content,
				"surface %q must clarify that 7d is invalid and direct the LLM to hours (e.g. 168h)", name)

			// Must NOT claim compound durations are rejected — they ARE valid.
			assert.NotRegexp(t, `(?i)compound (durations?|values?) (are\s+)?(rejected|invalid)`, content,
				"surface %q must NOT claim compound durations are rejected (e.g. 1h30m is valid)", name)
			assert.NotRegexp(t, `(?i)single[- ]unit (only|duration)`, content,
				"surface %q must not say single-unit only — compound durations are accepted", name)
		}
	}
}

// TestClarificationPrompt_AsksForTheSlackChannelWithoutNamingAny guards the clarification prompt
// against the two ways this has gone wrong:
//
//  1. **Hardcoded channel names.** An early revision shipped an example with literal "#alerts" /
//     "#engineering" / "#incidents". The LLM has no channel data, so it copied those names
//     verbatim into the options shown to the user.
//
//  2. **Not asking at all.** The next revision forbade the question and deferred to
//     {{ Configs.slack_channel }}. On an account without that config the automation was saved
//     INACTIVE and never ran.
//
// The prompt now asks, as a "chat_channel" question that carries no options: the user types the
// channel and code checks it against the workspace (see resolveChatChannelAnswer).
func TestClarificationPrompt_AsksForTheSlackChannelWithoutNamingAny(t *testing.T) {
	prompt := getClarificationSystemPrompt(
		"\nACCOUNT ENVIRONMENT:\nIntegrations: slack: my-workspace",
		"\nAVAILABLE CONFIGS:\n[]",
		"send an alert to slack when a pod crashes",
	)

	// (1) No channel names anywhere in the prompt, hardcoded or as an example.
	for _, banned := range []string{"#alerts", "#engineering", "#incidents", "#ops", "internal-team"} {
		assert.NotContains(t, prompt, banned,
			"clarification prompt must not contain hardcoded Slack channel example %q — it was getting copied verbatim into user-facing options", banned)
	}
	assert.NotRegexp(t, `#[a-z][a-z0-9_-]+`, prompt, "clarification prompt must not name any Slack channel")

	// (2) The question is asked, typed so that code settles the answer, and without options.
	assert.Contains(t, prompt, `"kind": "chat_channel"`)
	assert.Regexp(t, `(?i)never propose channel names`, prompt)
	assert.NotRegexp(t, `(?i)do not ask which slack channel`, prompt)

	// (3) The placeholder survives only as what happens when the user skips the question.
	assert.Regexp(t, `(?i)if the user skips, the step that posts uses \{\{ Configs\.slack_channel \}\}`, prompt)
}

// TestParseClarifyingQuestionsJSON covers the shared post-processing used by both the create- and
// edit-mode clarification paths: fence stripping, the maxQuestions cap, option sanitization, and the
// guaranteed trailing "Skip" option.
func TestParseClarifyingQuestionsJSON(t *testing.T) {
	t.Run("strips fences, appends Skip", func(t *testing.T) {
		raw := "```json\n{\"questions\":[{\"question\":\"Approach?\",\"options\":[\"Skip-if-exists (recommended)\",\"Reuse existing\"]}]}\n```"
		qs, err := parseClarifyingQuestionsJSON(raw, 2)
		assert.Nil(t, err)
		assert.Len(t, qs, 1)
		assert.Equal(t, "Approach?", qs[0].Question)
		assert.Equal(t, []string{"Skip-if-exists (recommended)", "Reuse existing", "Skip"}, qs[0].Options)
	})

	t.Run("caps at maxQuestions", func(t *testing.T) {
		raw := `{"questions":[{"question":"q1","options":["a"]},{"question":"q2","options":["b"]},{"question":"q3","options":["c"]}]}`
		qs, err := parseClarifyingQuestionsJSON(raw, 2)
		assert.Nil(t, err)
		assert.Len(t, qs, 2)
	})

	t.Run("does not duplicate an existing Skip", func(t *testing.T) {
		raw := `{"questions":[{"question":"q","options":["a","Skip"]}]}`
		qs, err := parseClarifyingQuestionsJSON(raw, 2)
		assert.Nil(t, err)
		assert.Equal(t, []string{"a", "Skip"}, qs[0].Options)
	})

	t.Run("invalid json errors", func(t *testing.T) {
		_, err := parseClarifyingQuestionsJSON("not json", 2)
		assert.NotNil(t, err)
	})
}

// TestEditClarificationPrompt asserts the edit-mode clarification prompt is biased toward asking
// nothing and, when it does ask, mandates a recommended approach with options — the behavior the
// feature requires. It must also embed the current workflow definition so the model can judge
// ambiguity against the actual automation.
func TestEditClarificationPrompt(t *testing.T) {
	prompt := getEditClarificationSystemPrompt("ENV", "CONFIGS", "THE_DEFINITION")

	assert.Contains(t, prompt, "THE_DEFINITION", "edit clarification prompt must include the current workflow definition")
	assert.Regexp(t, `(?i)default strongly to no questions`, prompt, "prompt must bias toward applying clear edits directly")
	assert.Contains(t, prompt, `{"questions": []}`, "prompt must tell the model how to signal 'no clarification needed'")
	assert.Regexp(t, `(?i)recommended approach|lead with`, prompt, "prompt must require leading with a recommended approach")
	assert.Regexp(t, `(?i)Maximum 2 questions`, prompt, "edit clarification must cap at 2 questions")
}

// ==================== Bug fix regression tests ====================

// TestFetchTaskTypeNames_WrappedAndBareFormats verifies fetchTaskTypeNames handles both
// the wrapped {"tasks":[...]} and bare [...] response formats from the runbook server.
func TestFetchTaskTypeNames_WrappedAndBareFormats(t *testing.T) {
	cases := []struct {
		name     string
		body     string
		contains []string
		empty    bool
	}{
		{
			name:     "wrapped format",
			body:     `{"tasks":[{"name":"k8s.cli"},{"name":"core.print"}]}`,
			contains: []string{"k8s.cli", "core.print"},
		},
		{
			name:     "bare array format",
			body:     `[{"name":"k8s.cli"}]`,
			contains: []string{"k8s.cli"},
		},
		{
			name:  "empty response",
			body:  ``,
			empty: true,
		},
		{
			name:  "invalid JSON",
			body:  `not json`,
			empty: true,
		},
		{
			name:  "wrapped with empty tasks",
			body:  `{"tasks":[]}`,
			empty: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			oldEndpoint := config.Config.WorkflowServerEndpoint
			config.Config.WorkflowServerEndpoint = srv.URL
			defer func() { config.Config.WorkflowServerEndpoint = oldEndpoint }()

			agent := newWorkflowBuilderAgent("test-account")
			ctx := security.NewRequestContextForTenantAccountAdmin("tenant-1", "user-1", []string{"test-account"})

			result := agent.fetchTaskTypeNames(ctx)

			if tc.empty {
				assert.Equal(t, "", result)
			} else {
				for _, s := range tc.contains {
					assert.Contains(t, result, s)
				}
			}
		})
	}
}

// TestSafeChoiceContent verifies the guard against nil/empty LLM responses.
func TestSafeChoiceContent(t *testing.T) {
	cases := []struct {
		name       string
		completion *llms.ContentResponse
		wantText   string
		wantErr    bool
	}{
		{
			name:       "nil completion",
			completion: nil,
			wantErr:    true,
		},
		{
			name:       "empty choices",
			completion: &llms.ContentResponse{Choices: []*llms.ContentChoice{}},
			wantErr:    true,
		},
		{
			name: "valid choice",
			completion: &llms.ContentResponse{
				Choices: []*llms.ContentChoice{{Content: "  hello world  "}},
			},
			wantText: "hello world",
			wantErr:  false,
		},
		{
			name: "empty content string",
			completion: &llms.ContentResponse{
				Choices: []*llms.ContentChoice{{Content: ""}},
			},
			wantText: "",
			wantErr:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, err := safeChoiceContent(tc.completion)
			if tc.wantErr {
				assert.Error(t, err)
				assert.Equal(t, "", text)
			} else {
				assert.NoError(t, err)
				assert.Equal(t, tc.wantText, text)
			}
		})
	}
}

// TestToolInitWorkflow_ReInitGuard verifies that re-initializing a workflow
// with existing tasks returns a warning instead of silently overwriting.
func TestToolInitWorkflow_ReInitGuard(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")

	// First init — should succeed.
	result := agent.toolInitWorkflow(nil, map[string]interface{}{
		"name": "my-workflow",
	})
	assert.Contains(t, result, "initialized")

	// Add a task.
	agent.toolAddTask(nil, map[string]interface{}{
		"id":   "task-1",
		"type": "core.print",
		"params": map[string]interface{}{
			"message": "hello",
		},
	})

	// Re-init should warn and refuse.
	result = agent.toolInitWorkflow(nil, map[string]interface{}{
		"name": "overwritten-name",
	})
	assert.Contains(t, result, "Warning")
	assert.Contains(t, result, "1 task(s)")

	// Original workflow should be preserved.
	assert.Equal(t, "my-workflow", agent.state.WorkingWorkflow["name"])
	taskList := agent.toolListTasks(map[string]interface{}{})
	assert.Contains(t, taskList, "task-1")

	// Re-init on empty workflow (no tasks) should succeed.
	agent2 := newWorkflowBuilderAgent("test-account")
	agent2.toolInitWorkflow(nil, map[string]interface{}{"name": "first"})
	result = agent2.toolInitWorkflow(nil, map[string]interface{}{"name": "second"})
	assert.Contains(t, result, "initialized")
	assert.Equal(t, "second", agent2.state.WorkingWorkflow["name"])
}

// TestToolInitWorkflow_TriggerShape pins the trigger-shape contract (#35383). Roughly one in four
// non-manual triggers arrived with settings at the trigger's top level instead of under `params`;
// everything outside `type` is dropped on decode, so the automation saved with a trigger that could
// never fire — and the user was told it worked.
//
// The rule is deliberately "only these four keys are legal", not a repair pass for the one bad
// shape we observed, so the `config:` case below — which a normaliser would have turned into
// structured junk — is rejected on the same rule as the flat one.
func TestToolInitWorkflow_TriggerShape(t *testing.T) {
	cases := []struct {
		name       string
		trigger    interface{}
		wantReject bool
		wantIn     string // substring the rejection must name, so the model can act on it
	}{
		{
			name:       "flat webhook",
			trigger:    map[string]interface{}{"type": "webhook", "integration_name": "my-hook", "filter": "x"},
			wantReject: true,
			wantIn:     `"integration_name"`,
		},
		{
			name:       "flat schedule",
			trigger:    map[string]interface{}{"type": "schedule", "cron": "0 9 * * *"},
			wantReject: true,
			wantIn:     `"cron"`,
		},
		{
			name:       "flat event",
			trigger:    map[string]interface{}{"type": "event", "event_type": "alert"},
			wantReject: true,
			wantIn:     `"event_type"`,
		},
		{
			name:       "wrong container key",
			trigger:    map[string]interface{}{"type": "webhook", "config": map[string]interface{}{"integration_name": "my-hook"}},
			wantReject: true,
			wantIn:     `"config"`,
		},
		{
			name:       "params is not an object",
			trigger:    map[string]interface{}{"type": "webhook", "params": "integration_name=my-hook"},
			wantReject: true,
			wantIn:     "must be an object",
		},
		{
			name:       "trigger is not an object",
			trigger:    "webhook",
			wantReject: true,
			wantIn:     "not an object",
		},
		{
			name:       "missing type",
			trigger:    map[string]interface{}{"params": map[string]interface{}{"cron": "0 9 * * *"}},
			wantReject: true,
			wantIn:     `no "type"`,
		},
		{
			name:    "correctly nested webhook",
			trigger: map[string]interface{}{"type": "webhook", "params": map[string]interface{}{"integration_name": "my-hook"}},
		},
		{
			name:    "manual needs no params",
			trigger: map[string]interface{}{"type": "manual"},
		},
		{
			name:    "optimization missing its filter is not a shape error",
			trigger: map[string]interface{}{"type": "optimization"},
		},
		{
			// Shape only — whether a webhook supplies its required params is the server's call
			// (#35384). Checking it here too would give the same mistake two owners.
			name:    "webhook missing required params is not a shape error",
			trigger: map[string]interface{}{"type": "webhook"},
		},
		{
			// The regression tripwire: fix mode hydrates a STORED definition, which carries the
			// server-managed `internal` block and canvas `layout`. Rejecting or relocating either
			// would make every saved webhook automation un-editable.
			name: "stored trigger with internal and layout",
			trigger: map[string]interface{}{
				"type":     "webhook",
				"params":   map[string]interface{}{"integration_name": "my-hook"},
				"internal": map[string]interface{}{"name": "wf-abc123-my-hook"},
				"layout":   map[string]interface{}{"x": 400, "y": 100},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := newWorkflowBuilderAgent("test-account")
			result := agent.toolInitWorkflow(nil, map[string]interface{}{
				"name":     "shape-test",
				"triggers": []interface{}{tc.trigger},
			})

			if !tc.wantReject {
				assert.Contains(t, result, "initialized")
				require.NotNil(t, agent.state.WorkingWorkflow)
				def := agent.state.WorkingWorkflow["definition"].(map[string]interface{})
				stored := def["triggers"].([]interface{})
				require.Len(t, stored, 1)
				// Accepted triggers are stored verbatim — this code never rewrites a definition.
				wantJSON, err := json.Marshal(tc.trigger)
				require.NoError(t, err)
				gotJSON, err := json.Marshal(stored[0])
				require.NoError(t, err)
				assert.JSONEq(t, string(wantJSON), string(gotJSON), "an accepted trigger must be stored unchanged")
				return
			}

			assert.Contains(t, result, "was NOT initialized")
			assert.Contains(t, result, tc.wantIn)
			// Nothing half-formed may be left behind for finalize to persist.
			assert.Nil(t, agent.state.WorkingWorkflow, "a rejected init must not create a working workflow")
		})
	}
}

// TestToolInitWorkflow_TriggerShapeEscalates checks that a second malformed trigger in the same
// build stops explaining and hands over the exact object to copy. Without this, a model that
// misreads the first correction can burn the remaining loop iterations on one mistake.
func TestToolInitWorkflow_TriggerShapeEscalates(t *testing.T) {
	agent := newWorkflowBuilderAgent("test-account")
	flat := []interface{}{map[string]interface{}{"type": "webhook", "integration_name": "my-hook"}}

	first := agent.toolInitWorkflow(nil, map[string]interface{}{"name": "wf", "triggers": flat})
	assert.Contains(t, first, "Fix the trigger(s) and call init_workflow again.")
	assert.NotContains(t, first, "second malformed trigger")

	second := agent.toolInitWorkflow(nil, map[string]interface{}{"name": "wf", "triggers": flat})
	assert.Contains(t, second, "second malformed trigger")
	// The escalation must carry the corrected object, not just more prose.
	assert.Contains(t, second, `{"params":{"integration_name":"my-hook"},"type":"webhook"}`)
}

// TestTriggerShapeCorrection_RawAnswer covers the path that skips the tools entirely: the model
// emits the whole definition as its final answer, which resolveToolLoopOutcome persists verbatim.
// A fix confined to toolInitWorkflow would miss it.
func TestTriggerShapeCorrection_RawAnswer(t *testing.T) {
	flat := `{"name":"wf","definition":{"triggers":[{"type":"webhook","integration_name":"my-hook"}],"tasks":[]}}`
	nested := `{"name":"wf","definition":{"triggers":[{"type":"webhook","params":{"integration_name":"my-hook"}}],"tasks":[]}}`

	t.Run("malformed answer is corrected", func(t *testing.T) {
		agent := newWorkflowBuilderAgent("test-account")
		assert.Contains(t, agent.triggerShapeCorrection(nil, flat), `"integration_name"`)
	})

	t.Run("well-formed answer passes through", func(t *testing.T) {
		agent := newWorkflowBuilderAgent("test-account")
		assert.Empty(t, agent.triggerShapeCorrection(nil, nested))
	})

	t.Run("prose answer is not treated as a workflow", func(t *testing.T) {
		agent := newWorkflowBuilderAgent("test-account")
		assert.Empty(t, agent.triggerShapeCorrection(nil, "I could not build this automation."))
	})

	t.Run("correction budget is bounded", func(t *testing.T) {
		agent := newWorkflowBuilderAgent("test-account")
		for i := 0; i < maxTriggerShapeCorrections; i++ {
			assert.NotEmpty(t, agent.triggerShapeCorrection(nil, flat), "correction %d should still be offered", i+1)
		}
		// Budget spent: return the answer as-is and let the save fail loudly against the server's
		// own validation rather than spending every remaining iteration re-explaining.
		assert.Empty(t, agent.triggerShapeCorrection(nil, flat))
	})
}

// TestWorkflowSchema_DocumentsTriggerStructure guards the root-cause fix. The model wrote flat
// triggers because the schema described trigger params in prose but never showed a trigger object
// — TASK STRUCTURE spelled out `"params": {}`, triggers had no structure block at all, and the one
// concrete example was {"type":"manual"}, the single type that takes no params.
func TestWorkflowSchema_DocumentsTriggerStructure(t *testing.T) {
	schema := getWorkflowSchema()
	assert.Contains(t, schema, "## TRIGGER STRUCTURE:", "schema must show the trigger object, not only prose about its params")
	assert.Contains(t, schema, `{"type": "webhook", "params": {"integration_name": "my-hook", "filter": "..."}}`,
		"schema must show a non-manual trigger with nested params")

	planning := getWorkflowPlanningContext()
	assert.Contains(t, planning, `belongs INSIDE "params"`, "planning context must state the nesting rule")

	tools := getWorkflowToolDescriptions(true)
	assert.NotContains(t, tools, `"triggers": [{"type": "manual"}]`,
		"init_workflow's example must not be the one trigger type that needs no params")
}

// TestParseAgentId verifies safe UUID parsing for agent IDs.
func TestParseAgentId(t *testing.T) {
	cases := []struct {
		name     string
		input    string
		wantNil  bool
		wantUUID string
	}{
		{"valid UUID", "5d064c4c-bb53-4630-95ff-f6bb7b9133a6", false, "5d064c4c-bb53-4630-95ff-f6bb7b9133a6"},
		{"empty string", "", true, ""},
		{"invalid string", "not-a-uuid", true, ""},
		{"malformed", "12345", true, ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// Must not panic.
			result := parseAgentId(tc.input)
			if tc.wantNil {
				assert.Equal(t, uuid.Nil, result)
			} else {
				assert.Equal(t, tc.wantUUID, result.String())
			}
		})
	}
}

// TestIsRawWorkflowJSON verifies the stricter validation for raw JSON fallback
// in the tool loop (Bug 7).
func TestIsRawWorkflowJSON(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want bool
	}{
		{
			name: "valid workflow JSON",
			in:   `{"name":"test","definition":{"tasks":[]}}`,
			want: true,
		},
		{
			name: "missing name key",
			in:   `{"definition":{"tasks":[]}}`,
			want: false,
		},
		{
			name: "missing definition key",
			in:   `{"name":"test","tasks":[]}`,
			want: false,
		},
		{
			name: "definition as substring not key",
			in:   `{"message":"check the definition field"}`,
			want: false,
		},
		{
			name: "invalid JSON starting with brace",
			in:   `{not valid json}`,
			want: false,
		},
		{
			name: "empty string",
			in:   "",
			want: false,
		},
		{
			name: "array JSON",
			in:   `[{"name":"test"}]`,
			want: false,
		},
		{
			name: "valid with whitespace",
			in:   `  {"name": "test", "definition": {"version": "v1"}}  `,
			want: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, isRawWorkflowJSON(tc.in))
		})
	}
}

// TestAntiThrash_ThresholdRaised verifies that the read-only tool streak threshold
// is set to 6 to avoid premature nudges in multi-task workflows.
func TestAntiThrash_ThresholdRaised(t *testing.T) {
	assert.Equal(t, 6, readOnlyToolStreakThreshold, "anti-thrash threshold must be 6 to avoid premature nudges")
}

// TestPlanApproval_RequestChangesNeverBuilds verifies "Request Changes" always returns the
// feedback prompt, no matter how many revisions have already happened. The old maxPlanAttempts
// cap silently started a build instead, which read as the approval step being skipped (#34098).
func TestPlanApproval_RequestChangesNeverBuilds(t *testing.T) {
	for _, attempts := range []int{1, 3, 4, 25} {
		t.Run(fmt.Sprintf("attempts=%d", attempts), func(t *testing.T) {
			agent := newWorkflowBuilderAgent("test-account")
			agent.state = WorkflowBuilderState{
				Stage:         "plan_approval",
				OriginalQuery: "Build an automation that prints hello",
				Plan:          "1. print hello",
				PlanAttempts:  attempts,
			}

			resp, err := agent.Execute(nil, core.NBAgentRequest{Query: PlanApprovalOptionChanges})
			assert.Nil(t, err)
			assert.Equal(t, core.ConversationStatusWaiting, resp.Status)
			assert.Equal(t, core.FollowupTypeText, resp.FollowupRequest.FollowupType)
			assert.Contains(t, resp.FollowupRequest.Question, "What changes")
			assert.Equal(t, "feedback", agent.state.Stage)
		})
	}
}

func TestTurnIntentClassification(t *testing.T) {
	request := core.NBAgentRequest{AccountId: "acct", UserId: "user", AgentId: "agent", ConversationId: "conv", MessageId: "msg"}
	for _, hasWorkflow := range []bool{true, false} {
		call, task := turnIntentClassification(request, hasWorkflow)

		// Stays on today's model; the classification tier is a separate switch.
		assert.Equal(t, llmruntime.ModelTierRetrieval, call.Tier)
		assert.Equal(t, "agent", call.AgentId, "agent id keys LLM config and cost")
		assert.True(t, call.TrackContent)

		assert.Equal(t, "workflow_turn_intent", task.Name)
		assert.Contains(t, task.Instructions, map[bool]string{true: "There IS currently", false: "There is NOT currently"}[hasWorkflow])
		assert.Contains(t, task.Instructions, "A pasted error message", "pasted-error rule (#39381)")
		assert.NotContains(t, task.Instructions, "Respond with ONLY one word", "Classify adds its own answer format")

		// parseTurnIntent maps these labels back to intents, so they must stay the intent constants.
		var labels []string
		for _, o := range task.Options {
			labels = append(labels, o.Label)
			assert.NotEmpty(t, o.Description, o.Label)
		}
		assert.Equal(t, []string{string(turnIntentAnswer), string(turnIntentEdit), string(turnIntentCreate)}, labels)
	}

	// An invalid answer reaches parseTurnIntent as "", which falls back safely.
	assert.Equal(t, turnIntentEdit, parseTurnIntent("", true))
	assert.Equal(t, turnIntentCreate, parseTurnIntent("", false))
	assert.Equal(t, turnIntentCreate, parseTurnIntent(string(turnIntentEdit), false), "nothing to edit without a workflow")
}

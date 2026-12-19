package agents

import (
	"encoding/json"
	"nudgebee/llm/agents/core"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/services_server"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tmc/langchaingo/llms"
)

// TestLogAgent_BuildToolList: the LLM-visible tool surface must be uniform
// across providers, and must expose fetch_logs_direct plus the plain
// resource_search_execute tool (not
// the resource_search agent-as-tool, which fans out to Datadog/cloud
// unnecessarily for a Kubernetes-only agent).
func TestLogAgent_BuildToolList(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()

	mustHave := []string{tools.ToolResourceSearch, FetchLogsDirectToolName, toolcore.ToolExecuteShellCommand}
	mustNotHave := []string{
		"query_generator",
		"datadog_log_query",
		"kubectl_intent_generator",
		"kubectl_execute",
	}

	cases := []struct {
		name     string
		provider string
	}{
		{"loki provider", "loki"},
		{"signoz provider", "signoz"},
		{"es provider", "es"},
		{"datadog provider", "datadog"},
		{"no provider falls back to kubectl-only path", ""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent := newLogAgent("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
				services_server.ObservabilityProvider{Provider: tc.provider})
			names := toolNamesForTest(agent.GetSupportedTools(ctx))

			for _, expected := range mustHave {
				assert.Contains(t, names, expected,
					"provider %q must expose %q", tc.provider, expected)
			}
			for _, forbidden := range mustNotHave {
				assert.NotContains(t, names, forbidden,
					"provider %q must NOT expose %q", tc.provider, forbidden)
			}
		})
	}
}

// toolNamesForTest extracts plain tool names from a tool list, so a test can
// lock a resource-search split without standing up a populated tool registry.
func toolNamesForTest(ts []toolcore.NBTool) []string {
	out := make([]string, 0, len(ts))
	for _, t := range ts {
		out = append(out, strings.TrimSpace(t.Name()))
	}
	return out
}

// TestFetchLogsDirectTool_Registered ensures fetch_logs_direct is in the system tool
// registry so LogAgent.GetSupportedTools can resolve it by name.
func TestFetchLogsDirectTool_Registered(t *testing.T) {
	tool, ok := toolcore.GetNBTool("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", FetchLogsDirectToolName)
	require.True(t, ok, "fetch_logs_direct must be registered as a system tool")
	require.NotNil(t, tool)
	assert.Equal(t, FetchLogsDirectToolName, tool.Name())
	assert.Equal(t, toolcore.NBToolTypeTool, tool.GetType())
}

// TestFetchLogsV3Alias_ResolvesToFetchLogsDirect guards the back-compat alias:
// stored conversation history referencing the pre-rename tool name must keep
// resolving to the same tool as fetch_logs_direct.
func TestFetchLogsV3Alias_ResolvesToFetchLogsDirect(t *testing.T) {
	tool, ok := toolcore.GetNBTool("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "fetch_logs_v3")
	require.True(t, ok, "fetch_logs_v3 alias must still resolve")
	require.NotNil(t, tool)
	assert.Equal(t, FetchLogsDirectToolName, tool.Name())
}

// TestLogAgent_Registered mirrors TestFetchLogsAgent_Registered for the
// top-level agent.
func TestLogAgent_Registered(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	agent, ok := core.GetNBAgent(ctx, LogsAgentName, "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", "")
	assert.True(t, ok, "logs must be registered as a system agent")
	assert.NotNil(t, agent)
	assert.Equal(t, LogsAgentName, agent.GetName())
}

func TestLogAgent_RegisteredAsTool(t *testing.T) {
	tool, ok := toolcore.GetNBTool("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", LogsAgentName)
	require.True(t, ok, "logs must be registered as a system tool so other agents can delegate to it")
	require.NotNil(t, tool)
	assert.Equal(t, LogsAgentName, tool.Name())
}

func TestGetLogAgent(t *testing.T) {
	sc := security.NewRequestContextForSuperAdmin()
	agent, err := getLogAgent(sc, os.Getenv("TEST_ACCOUNT"))
	assert.Nil(t, err)
	assert.NotNil(t, agent)
	assert.Equal(t, LogsAgentName, agent.GetName())
}

// TestLogAgent_SystemPrompt_MatchesModeClassification confirms the mode
// classifier narrows the prompt to exactly one mode's workflow.
func TestLogAgent_SystemPrompt_MatchesModeClassification(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	agent := newLogAgent("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", services_server.ObservabilityProvider{Provider: "loki"})

	cases := []struct {
		name     string
		query    string
		wantMode string
	}{
		{"investigation wording", "why is checkout failing", "INVESTIGATION"},
		{"enumeration wording", "list all distinct errors in checkout", "ENUMERATION"},
		{"error search wording", "show error logs for namespace demo in the last 1 hour", "ENUMERATION"},
		{"issues wording", "show issues in checkout", "ENUMERATION"},
		{"failures wording", "list failures in checkout", "ENUMERATION"},
		{"exceptions wording", "summarize exceptions in checkout", "ENUMERATION"},
		{"asking why beats enumeration", "show errors in checkout, why is it failing", "INVESTIGATION"},
		{"asking what caused beats enumeration", "list errors in checkout and what caused them", "INVESTIGATION"},
		{"a namespace named diagnostics is not asking", "show errors in the diagnostics namespace", "ENUMERATION"},
		{"a service named after a cause word is not asking", "list errors from the investigation-service", "ENUMERATION"},
		{"a hyphenated why is not asking", "list errors for the why-not-app", "ENUMERATION"},
		{"crashing in an error list stays a list", "show errors in the crashing pod", "ENUMERATION"},
		{"were there in an error list stays a list", "what errors were there in checkout", "ENUMERATION"},
		{"crashing without an error list investigates", "checkout is crashing", "INVESTIGATION"},
		{"routine wording", "show me recent logs for checkout", "ROUTINE"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prompt := agent.GetSystemPrompt(ctx, core.NBAgentRequest{Query: tc.query})
			require.NotEmpty(t, prompt.Instructions)
			assert.Contains(t, prompt.Instructions[0], "MODE = "+tc.wantMode)
		})
	}
}

// The original question is per-request text (an event investigation carries the
// whole event payload). Everything before it must be identical across requests
// in the same mode so the provider can reuse the cached prompt across runs.
func TestLogAgent_SystemPrompt_OriginalQuestionIsLast(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	agent := newLogAgent("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", services_server.ObservabilityProvider{Provider: "loki"})
	req := func(orig string) core.NBAgentRequest {
		return core.NBAgentRequest{Query: "find errors in checkout logs", OriginalQuery: orig, ParentAgentId: "11111111-1111-1111-1111-111111111111", AgentId: "22222222-2222-2222-2222-222222222222"}
	}
	a := agent.GetSystemPrompt(ctx, req("Identify RootCause of the event with id 1: checkout 5xx spike at 06:02 UTC"))
	b := agent.GetSystemPrompt(ctx, req("Identify RootCause of the event with id 2: payments OOMKilled at 07:15 UTC"))

	require.NotEmpty(t, a.Instructions)
	assert.Contains(t, a.Instructions[len(a.Instructions)-1], "**Original user question:**")
	assert.Contains(t, a.Instructions[len(a.Instructions)-1], "checkout 5xx spike")
	assert.Equal(t, a.Instructions[:len(a.Instructions)-1], b.Instructions[:len(b.Instructions)-1], "everything before the original question is request-independent")
	assert.Equal(t, a.Constraints, b.Constraints)
	assert.Equal(t, a.Role, b.Role)

	// The rendered system prompt (what the provider sees) must also share
	// everything up to the original question.
	ra := core.GetPromptTemplate(a, req(""), core.AgentPlannerTypeReAct).Template
	rb := core.GetPromptTemplate(b, req(""), core.AgentPlannerTypeReAct).Template
	q := strings.Index(ra, "**Original user question:**")
	require.Positive(t, q)
	assert.Equal(t, ra[:q], rb[:q], "rendered prompt is identical up to the original question")
	assert.Greater(t, q, len(ra)*3/4, "the per-request text sits in the last part of the rendered prompt")

	same := agent.GetSystemPrompt(ctx, core.NBAgentRequest{Query: "find errors in checkout logs", OriginalQuery: "find errors in checkout logs"})
	assert.NotContains(t, strings.Join(same.Instructions, "\n"), "**Original user question:**", "not repeated when it equals the query")
}

func TestLogAgent_SystemPrompt_ReusesResolvedPodsAndExplainsArtifactFormat(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	agent := newLogAgent("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", services_server.ObservabilityProvider{Provider: "loki"})
	prompt := agent.GetSystemPrompt(ctx, core.NBAgentRequest{Query: "why is checkout failing"})
	body := strings.Join(prompt.Instructions, "\n")

	assert.Contains(t, body, "framework-generated `<resolved_targets>` block")
	assert.Contains(t, body, "A `candidate` target alone never suppresses discovery")
	assert.Contains(t, body, "Step 2a remains mandatory")
	assert.Contains(t, body, "logs_format_hint")
	assert.Contains(t, body, "never JSON-decode the whole file")
	assert.Contains(t, body, "kubectl_disclosure")
	assert.Contains(t, body, "read_coverage")
	assert.Contains(t, body, "all fetched lines are shown above", "the prompt quotes the marker the fetch response emits")
}

// TestLogAgent_FastPathAppAnchor_RoutineOnly pins that the app-anchor
// canonical-query guidance appears for ROUTINE mode only, never for
// investigation/enumeration, so resource_search still runs first for those
// modes exactly as sharedHeaderAndWorkflow's step 1 requires.
func TestLogAgent_FastPathAppAnchor_RoutineOnly(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	agent := newLogAgent("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", services_server.ObservabilityProvider{Provider: "loki"})

	cases := []struct {
		name      string
		query     string
		wantFound bool
	}{
		{"routine wording gets the override", "get me logs for relay_server", true},
		{"investigation wording does not", "why is relay_server failing", false},
		{"enumeration wording does not", "list all distinct errors in relay_server", false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prompt := agent.GetSystemPrompt(ctx, core.NBAgentRequest{Query: tc.query})
			found := false
			for _, line := range prompt.Instructions {
				if strings.Contains(line, "This refines workflow step 1c") {
					found = true
					break
				}
			}
			assert.Equal(t, tc.wantFound, found)
		})
	}
}

// TestBuildFetchLogsDirectToolResponse pins the NBAgentResponse -> NBToolResponse
// mapping fetchLogsDirectTool.Call() delegates to. In particular: a FAILED/
// TERMINATED/WAITING terminal status must propagate to the tool response
// status instead of being silently reported as success (the A2/A3 bug class
// from the v1 bespoke wrapper — see log_analysis_bugs notes).
func TestBuildFetchLogsDirectToolResponse(t *testing.T) {
	t.Run("Execute error maps to ERROR status and propagates the error", func(t *testing.T) {
		resp, err := buildFetchLogsDirectToolResponse(core.NBAgentResponse{}, assert.AnError)
		assert.ErrorIs(t, err, assert.AnError)
		assert.Equal(t, toolcore.NBToolResponseStatusError, resp.Status)
	})

	t.Run("ConversationStatusFailed maps to ERROR status with no Go error", func(t *testing.T) {
		agentResp := core.NBAgentResponse{Status: core.ConversationStatusFailed, Response: []string{"kubectl fetch failed: NotFound"}}
		resp, err := buildFetchLogsDirectToolResponse(agentResp, nil)
		require.NoError(t, err)
		assert.Equal(t, toolcore.NBToolResponseStatusError, resp.Status)
		assert.Equal(t, "kubectl fetch failed: NotFound", resp.Data)
	})

	t.Run("ConversationStatusTerminated propagates", func(t *testing.T) {
		agentResp := core.NBAgentResponse{Status: core.ConversationStatusTerminated}
		resp, err := buildFetchLogsDirectToolResponse(agentResp, nil)
		require.NoError(t, err)
		assert.Equal(t, toolcore.NBToolResponseStatusTerminated, resp.Status)
	})

	t.Run("ConversationStatusWaiting propagates", func(t *testing.T) {
		agentResp := core.NBAgentResponse{Status: core.ConversationStatusWaiting}
		resp, err := buildFetchLogsDirectToolResponse(agentResp, nil)
		require.NoError(t, err)
		assert.Equal(t, toolcore.NBToolResponseStatusWaiting, resp.Status)
	})

	t.Run("ConversationStatusCompleted maps to SUCCESS with data and references", func(t *testing.T) {
		agentResp := core.NBAgentResponse{
			Status:     core.ConversationStatusCompleted,
			Response:   []string{`{"query":"{app=\"x\"}","logs":"...","file_ref":"logs_loki_1.txt"}`},
			References: []toolcore.NBToolResponseReference{{Text: "logs_loki_1.txt", Url: "logs_loki_1.txt", Type: "file"}},
		}
		resp, err := buildFetchLogsDirectToolResponse(agentResp, nil)
		require.NoError(t, err)
		assert.Equal(t, toolcore.NBToolResponseStatusSuccess, resp.Status)
		assert.Equal(t, toolcore.NBToolResponseTypeJson, resp.Type)
		assert.Contains(t, resp.Data, "logs_loki_1.txt")
		require.Len(t, resp.References, 1)
		assert.Equal(t, "logs_loki_1.txt", resp.References[0].Url)
	})

	t.Run("empty Response does not panic, yields empty data", func(t *testing.T) {
		resp, err := buildFetchLogsDirectToolResponse(core.NBAgentResponse{Status: core.ConversationStatusCompleted}, nil)
		require.NoError(t, err)
		assert.Empty(t, resp.Data)
		assert.Equal(t, toolcore.NBToolResponseStatusSuccess, resp.Status)
	})
}

// buildLogIntentMessages depends on OriginalQuery/AccountPrompt reaching the
// translator call; this guards against silently dropping them again.
func TestBuildFetchLogsDirectRequest_PropagatesOriginalQueryAndAccountPrompt(t *testing.T) {
	nbCtx := toolcore.NbToolContext{
		AccountId:      "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa",
		ConversationId: "conv-1",
		ParentAgentId:  "parent-agent-1",
		MessageId:      "msg-1",
		UserId:         "user-1",
		SessionId:      "session-1",
		OriginalQuery:  "why is checkout-service throwing 500s",
		AccountContext: "cluster is prod-us-east-1",
		AccountPrompt:  "log field for pod name is k8s_pod_name, not pod",
	}
	input := toolcore.NBToolCallRequest{Command: "get recent logs for checkout-service"}

	request := buildFetchLogsDirectRequest(nbCtx, input)

	assert.Equal(t, "why is checkout-service throwing 500s", request.OriginalQuery)
	assert.Equal(t, "cluster is prod-us-east-1", request.AccountContext)
	assert.Equal(t, "log field for pod name is k8s_pod_name, not pod", request.AccountPrompt)
	assert.Equal(t, "get recent logs for checkout-service", request.Query)
	assert.Equal(t, "parent-agent-1", request.AgentId)
	assert.Equal(t, "parent-agent-1", request.ParentAgentId)
}

// TestFetchLogsDirectTool_InputSchema pins the tool's LLM-facing contract: a
// single required "command" string, matching the calling convention
// LogAgent's prompt (labelAnchorRules, sharedHeaderAndWorkflow) teaches.
func TestFetchLogsDirectTool_InputSchema(t *testing.T) {
	tool := &fetchLogsDirectTool{accountId: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"}
	schema := tool.InputSchema()
	assert.Equal(t, toolcore.ToolSchemaTypeObject, schema.Type)
	assert.Contains(t, schema.Properties, "command")
	assert.Contains(t, schema.Properties, "knowledge_context")
	assert.Equal(t, []string{"command"}, schema.Required)
}

// TestPreBuiltCanonicalQuery pins the canonical shape check used to validate
// planner output. A natural-language command is never valid JSON with a
// top-level "where" key.
func TestPreBuiltCanonicalQuery(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantOK  bool
		wantOut string
	}{
		{
			name:   "natural language command",
			input:  "all logs for app relay-server in namespace nudgebee",
			wantOK: false,
		},
		{
			name:    "canonical JSON with where clause",
			input:   `{"where": {"app": {"_eq": "relay-server"}}, "time_range": "30m", "limit": 1000}`,
			wantOK:  true,
			wantOut: `{"where": {"app": {"_eq": "relay-server"}}, "time_range": "30m", "limit": 1000}`,
		},
		{
			name:   "JSON object without a where key",
			input:  `{"time_range": "30m", "limit": 1000}`,
			wantOK: false,
		},
		{
			name:   "malformed JSON",
			input:  `{"where": {"app": {"_eq": "relay-server"}}`,
			wantOK: false,
		},
		{
			name:   "empty string",
			input:  "",
			wantOK: false,
		},
		{
			name:    "leading/trailing whitespace is trimmed",
			input:   "  " + `{"where": {"app": {"_eq": "relay-server"}}}` + "  ",
			wantOK:  true,
			wantOut: `{"where": {"app": {"_eq": "relay-server"}}}`,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			out, ok := preBuiltCanonicalQuery(tc.input)
			assert.Equal(t, tc.wantOK, ok)
			if tc.wantOK {
				assert.Equal(t, tc.wantOut, out)
			}
		})
	}
}

// TestCanonicalQueryAuthoringForRoutine checks the ROUTINE-mode canonical-query
// instructions carry the same correctness-critical rules
// buildCanonicalLogQueryPrompt enforces for the internal translator (field
// names come only from the advertised list, namespace vs workload isn't
// conflated); the unified planner also validates the generated query.
func TestCanonicalQueryAuthoringForRoutine(t *testing.T) {
	provider := services_server.ObservabilityProvider{
		Provider: "loki",
		Capabilities: services_server.ProviderCapabilities{
			LabelMappings: map[string]string{
				"app":       "deployment.keyword",
				"namespace": "k8s.namespace.keyword",
			},
		},
	}
	out := canonicalQueryAuthoringForRoutine("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", provider)

	assert.Contains(t, out, "this is the default for ROUTINE mode", "must state canonical JSON is the ROUTINE-mode default, not a hedged suggestion — hedged phrasing lost to the tool description's NL framing in live testing")
	assert.Contains(t, out, "runs it as written")
	assert.Contains(t, out, "  - app\n", "must advertise this account's real canonical names, not a generic placeholder")
	assert.Contains(t, out, "  - namespace\n")
	assert.NotContains(t, out, "deployment.keyword", "the backend field is services-server's business, not the model's")
	assert.Contains(t, out, "never invent a field name")
	assert.Contains(t, out, "not fully confident", "must tell the model it can still fall back to natural language")
}

func TestCanonicalQueryAuthoringForRoutine_NoLabelMappings_StillProducesGuidance(t *testing.T) {
	provider := services_server.ObservabilityProvider{Provider: "loki"}
	out := canonicalQueryAuthoringForRoutine("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", provider)
	assert.Contains(t, out, "this is the default for ROUTINE mode")
	assert.NotContains(t, out, "Canonical fields for this backend", "must not claim a canonical mapping when the provider has none")
}

// TestRoutinePromptAdvertisesCanonicalAndNativeQueries keeps the agent's
// instructions aligned with the unified planner's accepted inputs.
func TestRoutinePromptAdvertisesCanonicalAndNativeQueries(t *testing.T) {
	agent := newLogAgent("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", services_server.ObservabilityProvider{Provider: "loki"})
	ctx := security.NewRequestContextForSuperAdmin()
	prompt := agent.GetSystemPrompt(ctx, core.NBAgentRequest{Query: "recent logs for relay-server"})
	full := strings.Join(prompt.Instructions, "\n")
	assert.Contains(t, full, "canonical JSON")
	assert.Contains(t, full, "this is the default for ROUTINE mode")
	assert.Contains(t, full, "complete query matching the account's default log provider")
}

// TestFetchLogsDirectToolDescriptionsAdvertiseAllQueryForms verifies that the
// tool schema matches the unified planner's accepted inputs.
func TestFetchLogsDirectToolDescriptionsAdvertiseAllQueryForms(t *testing.T) {
	tool := &fetchLogsDirectTool{accountId: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"}
	assert.Contains(t, tool.Description(), "provider-native query")
	assert.Contains(t, tool.Description(), "canonical JSON")
	schema := tool.InputSchema()
	assert.Contains(t, schema.Properties["command"].Description, "provider-native query")
	assert.Contains(t, schema.Properties["command"].Description, "canonical JSON")
}

// TestBuildCanonicalLogQueryPromptV3 mirrors TestBuildCanonicalLogQueryPrompt
// (agent_logs_fetch_test.go) — same correctness-critical assertions,
// confirming the v3 copy didn't drop anything from the shared original —
// plus the duplicateLabelHeuristicHint addition this copy exists for.
func TestBuildCanonicalLogQueryPromptV3(t *testing.T) {
	t.Run("sparse label_mappings (this account's real shape): hint appears alongside the canonical-fields fallback list", func(t *testing.T) {
		provider := services_server.ObservabilityProvider{
			Provider: "loki",
			Capabilities: services_server.ProviderCapabilities{
				SupportedOperators: []string{"_eq", "_neq", "_ilike", "_contains"},
				LabelMappings:      map[string]string{"content": "log"},
			},
		}
		p := buildCanonicalLogQueryPromptV3(provider, []string{"app", "namespace", "pod", "k8s_deployment_name", "k8s_namespace_name", "k8s_pod_name"}, nil)

		assert.Contains(t, p, "Canonical fields for THIS backend")
		assert.Contains(t, p, "- content\n")
		assert.Contains(t, p, "Backend labels (use ONLY when NO canonical_name above fits the concept)")
		assert.Contains(t, p, "prefer the SHORT Kubernetes-native form", "the sparse-mapping fallback list must carry the ambiguity heuristic")
		assert.Contains(t, p, "k8s_deployment_name")
	})

	t.Run("no label_mappings at all: hint appears alongside the AVAILABLE FIELDS list", func(t *testing.T) {
		provider := services_server.ObservabilityProvider{Provider: "loki"}
		p := buildCanonicalLogQueryPromptV3(provider, []string{"app", "k8s_deployment_name"}, nil)

		assert.Contains(t, p, "AVAILABLE FIELDS for query building")
		assert.Contains(t, p, "prefer the SHORT Kubernetes-native form")
	})

	t.Run("preserves the shared original's correctness-critical rules", func(t *testing.T) {
		provider := services_server.ObservabilityProvider{
			Provider: "loki",
			Capabilities: services_server.ProviderCapabilities{
				SupportedOperators: []string{"_eq", "_neq", "_ilike", "_like"},
				LabelMappings: map[string]string{
					"app": "app", "namespace": "namespace", "pod": "pod",
					"container": "container", "content": "log",
				},
			},
		}
		p := buildCanonicalLogQueryPromptV3(provider, []string{"app", "namespace", "pod", "container", "level"}, nil)

		assert.Contains(t, p, "do NOT emit `service_name`")
		assert.Contains(t, p, "A window in the question is a HARD constraint")
		assert.Contains(t, p, "NEVER widen or shrink a window")
		assert.Contains(t, p, "values come from the QUESTION, never from the examples")
		assert.Contains(t, p, "VERBATIM")
		assert.Contains(t, p, "_ilike")
	})
}

// The parent owns knowledge loading. Its chosen constraints must reach the leaf
// unchanged, whether it authors canonical JSON or asks the translator to do so.
// This does not assert that a live model selects the right knowledge guidance.
func TestKnowledgeDerivedCommandHandoff(t *testing.T) {
	for _, command := range []string{
		"Read index checkout-preprod for host preprod-01 from 2026-09-06T10:00:00Z to 2026-09-06T10:15:00Z; filter service=checkout",
		`{"where":{"host":{"eq":"preprod-01"}},"index":"checkout-preprod","start_time":"2026-09-06T10:00:00Z","end_time":"2026-09-06T10:15:00Z","limit":200}`,
	} {
		t.Run(command, func(t *testing.T) {
			ctx := toolcore.NbToolContext{AccountId: "preprod-account", OriginalQuery: "Investigate checkout in PreProd", QueryContext: "environment=PreProd"}
			request := buildFetchLogsDirectRequest(ctx, toolcore.NBToolCallRequest{Command: command})
			require.Equal(t, command, request.Query)
			require.Equal(t, ctx.AccountId, request.AccountId)
			require.Equal(t, ctx.QueryContext, request.QueryContext)
			canonical, fast := preBuiltCanonicalQuery(request.Query)
			if strings.HasPrefix(command, "{") {
				require.True(t, fast)
				require.Equal(t, command, canonical)
			} else {
				require.False(t, fast)
				messages := buildLogIntentMessages("translator", request)
				var text strings.Builder
				for _, part := range messages[len(messages)-1].Parts {
					if content, ok := part.(llms.TextContent); ok {
						text.WriteString(content.Text)
					}
				}
				require.Contains(t, text.String(), command)
				require.Contains(t, text.String(), ctx.OriginalQuery)
			}
		})
	}
}

// Delegated scope must reach the translator used by both the primary and
// kubectl fallback paths, not just remain on the request for tool execution.
func TestDelegatedContextReachesTranslator(t *testing.T) {
	scope := "Use namespace payments-preprod and host preprod-01; last 15m limit 25"
	request := buildFetchLogsDirectRequest(toolcore.NbToolContext{QueryContext: scope}, toolcore.NBToolCallRequest{Command: "fetch checkout logs"})
	messages := buildLogIntentMessages("translator", request)
	var human strings.Builder
	for _, part := range messages[len(messages)-1].Parts {
		if content, ok := part.(llms.TextContent); ok {
			human.WriteString(content.Text)
		}
	}
	require.Contains(t, human.String(), scope)
	require.Contains(t, human.String(), "fetch checkout logs")
	require.Empty(t, request.KBPrestepContent)
	require.Empty(t, request.SkillsContext)
}

// providerWithCanonicalFields is the shape a current services-server returns: the
// vocabulary it will resolve (`canonical_fields`) plus the subset of it that needs a
// rename (`label_mappings`). The two are NOT the same list — Loki passes `namespace`,
// `pod` and `app` through unchanged and renames only the log-text field — which is
// why the prompt can no longer be built from the mapping keys alone (#39573).
func providerWithCanonicalFields(canonical []string, mappings map[string]string) services_server.ObservabilityProvider {
	return services_server.ObservabilityProvider{
		Provider: "loki",
		Capabilities: services_server.ProviderCapabilities{
			SupportedOperators: []string{"_eq", "_ilike"},
			LabelMappings:      mappings,
			CanonicalFields:    canonical,
		},
	}
}

// The regression this closes: `message` is resolvable on Loki but is not a mapping
// key for most providers, so a prompt built from the keys never advertised it and the
// model fell through to the invented `_body`.
func TestBuildCanonicalLogQueryPrompt_AdvertisesCanonicalFieldsBeyondTheMapping(t *testing.T) {
	p := buildCanonicalLogQueryPrompt(
		providerWithCanonicalFields(
			[]string{"app", "container", "message", "namespace", "pod"},
			map[string]string{"message": "log"},
		),
		[]string{"app", "namespace"}, nil)

	assert.Contains(t, p, "Canonical fields for THIS backend")
	// Names only, renamed or not: services-server translates each one, so the
	// backend field (`log`) is never shown to the model.
	assert.Contains(t, p, "- message\n")
	assert.Contains(t, p, "- namespace\n")
	assert.NotContains(t, p, "→ log")
	assert.NotContains(t, p, "_body")
}

// The gate used to be `len(labelMappings) > 0`, so a backend that advertises a
// vocabulary while renaming nothing (every canonical name is already its own field
// name) fell through to the provider-native branch and lost the vocabulary entirely.
func TestBuildCanonicalLogQueryPrompt_CanonicalFieldsAloneEnableTheCanonicalBlock(t *testing.T) {
	p := buildCanonicalLogQueryPrompt(
		providerWithCanonicalFields([]string{"message", "namespace", "pod"}, nil),
		[]string{"namespace", "pod", "message"}, nil)

	assert.Contains(t, p, "Canonical fields for THIS backend")
	assert.Contains(t, p, "- message\n")
	assert.NotContains(t, p, "AVAILABLE FIELDS for query building")
}

// Pre-capability services-server: no vocabulary advertised, so the mapping keys are
// still the best available answer. Deleting this fallback would break every install
// whose api-server image predates the capability, which is a normal pairing here.
func TestBuildCanonicalLogQueryPrompt_FallsBackToMappingKeys(t *testing.T) {
	p := buildCanonicalLogQueryPrompt(
		providerWithCanonicalFields(nil, map[string]string{"app": "app", "content": "log"}),
		[]string{"app", "namespace"}, nil)

	assert.Contains(t, p, "Canonical fields for THIS backend")
	assert.Contains(t, p, "- content\n")
	assert.NotContains(t, p, "- message")
}

// The same three properties for the V3 renderer, which is the one the `logs` agent
// uses. It had its own copy of the keys-based derivation.
func TestBuildCanonicalLogQueryPromptV3_UsesCanonicalFields(t *testing.T) {
	p := buildCanonicalLogQueryPromptV3(
		providerWithCanonicalFields([]string{"message", "namespace"}, map[string]string{"message": "log"}),
		[]string{"namespace", "pod"}, nil)

	assert.Contains(t, p, "Canonical fields for THIS backend")
	assert.Contains(t, p, "- message\n")
	assert.NotContains(t, p, "→ log")
	assert.NotContains(t, p, "AVAILABLE FIELDS for query building")

	t.Run("no vocabulary advertised keeps the mapping keys", func(t *testing.T) {
		legacy := buildCanonicalLogQueryPromptV3(
			providerWithCanonicalFields(nil, map[string]string{"content": "log"}),
			[]string{"namespace"}, nil)
		assert.Contains(t, legacy, "- content\n")
		assert.NotContains(t, legacy, "- message")
	})
}

// The count form is offered only where it runs: the backend says it can count
// (supports_log_count) and llm_server_fetch_logs_count_mode_enabled is on. Anywhere else the
// tool drops a `count` and reads lines, so offering it would mislead the model.
func TestCountFormOfferedOnlyWhenTheBackendCounts(t *testing.T) {
	prev := config.Config.LlmServerFetchLogsCountModeEnabled
	t.Cleanup(func() { config.Config.LlmServerFetchLogsCountModeEnabled = prev })
	counts := services_server.ObservabilityProvider{Provider: "otel_clickhouse", Capabilities: services_server.ProviderCapabilities{SupportsLogCount: true}}
	lines := services_server.ObservabilityProvider{Provider: "otel_clickhouse"}
	prompts := map[string]func(services_server.ObservabilityProvider) string{
		"query generator": func(p services_server.ObservabilityProvider) string {
			return buildCanonicalLogQueryPromptV3(p, nil, nil)
		},
		"routine authoring": func(p services_server.ObservabilityProvider) string {
			return canonicalQueryAuthoringForRoutine("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", p)
		},
		"planner forms": logQueryPlanForms,
	}
	for name, build := range prompts {
		t.Run(name, func(t *testing.T) {
			config.Config.LlmServerFetchLogsCountModeEnabled = true
			assert.Contains(t, build(counts), `"count":{"group_by":["pod"]}`)
			assert.NotContains(t, build(lines), `"count":`)

			config.Config.LlmServerFetchLogsCountModeEnabled = false
			assert.NotContains(t, build(counts), `"count":`, "the kill switch must take the form out of the prompt too")
		})
	}
	t.Run("how to read a count is taught only where one can come back", func(t *testing.T) {
		const reading, routine = "`\"mode\": \"count\"`", "use the `count` form"
		shared := func(p services_server.ObservabilityProvider) string {
			return strings.Join(sharedHeaderAndWorkflow(p), "\n")
		}
		step3 := func(p services_server.ObservabilityProvider) string {
			return strings.Join(routineInstructions(p), "\n")
		}

		config.Config.LlmServerFetchLogsCountModeEnabled = true
		assert.Contains(t, shared(counts), reading)
		assert.Contains(t, shared(counts), "`inline_note`", "a cut response is partial per-group detail with an exact total")
		assert.Contains(t, step3(counts), routine)
		assert.NotContains(t, shared(lines), reading)
		assert.NotContains(t, shared(lines), "inline_note")
		assert.NotContains(t, step3(lines), routine)

		config.Config.LlmServerFetchLogsCountModeEnabled = false
		assert.NotContains(t, shared(counts), reading)
		assert.NotContains(t, step3(counts), routine)
	})
	t.Run("a count drops the line limit and caps the groups", func(t *testing.T) {
		config.Config.LlmServerFetchLogsCountModeEnabled = true
		p := buildCanonicalLogQueryPromptV3(counts, nil, nil)
		assert.Contains(t, p, "NO `limit`")
		assert.Contains(t, p, "`count.limit`")
	})
}

func TestResolveCanonicalLogFields(t *testing.T) {
	cases := []struct {
		name            string
		canonicalFields []string
		labelMappings   map[string]string
		fields          []string
		want            []string
	}{
		{"advertised vocabulary wins", []string{"pod", "message"}, map[string]string{"content": "log"}, []string{"pod", "message"}, []string{"message", "pod"}},
		{"sorted and trimmed", []string{" pod ", "app"}, nil, []string{"app", "pod"}, []string{"app", "pod"}},
		{"blank entries dropped", []string{"", "  ", "message"}, nil, []string{"message"}, []string{"message"}},
		// The list comes from another service, so it is normalised rather than trusted:
		// a repeated name reads to the model as emphasis and costs tokens twice.
		{"duplicates removed", []string{"pod", "message", "pod", " pod "}, nil, []string{"pod", "message"}, []string{"message", "pod"}},
		// `canonical_fields` is what a caller may filter on, not what this backend
		// resolves: a name neither renamed nor in the label list is not advertised.
		{"unreported and unmapped is dropped", []string{"message", "node", "pod"}, nil, []string{"message", "pod", "node_name"}, []string{"message", "pod"}},
		{"renamed counts without being reported", []string{"message", "pod"}, map[string]string{"message": "log"}, []string{"pod"}, []string{"message", "pod"}},
		// Both sides are trimmed, so a padded label name still matches its canonical
		// name instead of dropping a name the backend does report.
		{"a padded label name still matches", []string{"message", "pod"}, nil, []string{" message ", "pod"}, []string{"message", "pod"}},
		{"no labels leaves only the renamed names", []string{"message", "namespace"}, map[string]string{"message": "log"}, nil, []string{"message"}},
		{"falls back to mapping keys", nil, map[string]string{"content": "log", "app": "app"}, nil, []string{"app", "content"}},
		{"nothing either way", nil, nil, nil, []string{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resolveCanonicalLogFields(tc.canonicalFields, tc.labelMappings, tc.fields))
		})
	}
}

// The review finding on #40357, with dev Loki's real shape: services-server lists all
// twelve canonical names, but `node`, `level`, `cluster`, `service` and `severity` are
// neither renamed nor Loki labels, so they reach Loki as-is and return 0 rows with a
// success status. QueryLabels has already dropped them from fields; the canonical
// block must not bring them back as "resolved automatically".
func TestBuildCanonicalLogQueryPrompt_OmitsCanonicalNamesTheBackendCannotResolve(t *testing.T) {
	provider := providerWithCanonicalFields(
		[]string{"app", "cluster", "container", "level", "message", "namespace", "node", "pod", "service", "severity", "timestamp", "trace_id"},
		map[string]string{"_body": "log", "content": "log", "message": "log"},
	)
	fields := []string{"namespace", "pod", "container", "app", "_body", "content", "node_name", "k8s_cluster_name", "service_name", "message"}

	for name, p := range map[string]string{
		"v2": buildCanonicalLogQueryPrompt(provider, fields, nil),
		"v3": buildCanonicalLogQueryPromptV3(provider, fields, nil),
	} {
		t.Run(name, func(t *testing.T) {
			for _, kept := range []string{"- app\n", "- container\n", "- message\n", "- namespace\n", "- pod\n"} {
				assert.Contains(t, p, kept)
			}
			for _, dead := range []string{"- node\n", "- level\n", "- cluster\n", "- service\n", "- severity\n"} {
				assert.NotContains(t, p, dead)
			}
			assert.Contains(t, p, "node_name", "the real backend label stays advertised")
		})
	}
}

func TestLogAnalysisInstructions_ExecutionAndEvidenceContract(t *testing.T) {
	instructions := strings.Join(logAnalysisExecutionInstructions(), "\n")
	for _, s := range []string{"one Python script", "one shell pipeline", "split on the first two TABs", "earliest/latest", "SAME execution", "malformed/skipped", "complete inline routine listing", "empty-result recovery"} {
		require.Contains(t, instructions, s)
	}
	shared := strings.Join(sharedHeaderAndWorkflow(services_server.ObservabilityProvider{}), "\n")
	require.NotContains(t, shared, "answer from the inline logs, and do NOT call shell_execute")
	enumeration := strings.Join(enumerationInstructions(services_server.ObservabilityProvider{Provider: "loki"}), "\n")
	require.NotContains(t, enumeration, "does NOT need a JSON-aware extractor")
	require.Contains(t, enumeration, "before applying a top-N display limit")
	for _, mode := range []logModeV3{logModeRoutineV3, logModeEnumerationV3, logModeInvestigationV3} {
		output := strings.Join(outputFormatInstructions(mode), "\n")
		require.Contains(t, output, "Show each log excerpt once")
		require.Contains(t, output, "never present rewritten JSON as the original raw record")
	}
}

func TestLogAnalysisInstructions_SubAgentFindings(t *testing.T) {
	agent := newLogAgent("", services_server.ObservabilityProvider{Provider: "loki"})
	for _, tc := range []struct {
		name, parent string
		delegated    bool
	}{
		{"direct", "", false}, {"top level self", "logs-agent", false},
		{"nil parent", uuid.Nil.String(), false}, {"delegated", "orchestrator", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prompt := agent.GetSystemPrompt(security.NewRequestContextForSuperAdmin(), core.NBAgentRequest{Query: "why is checkout failing", AgentId: "logs-agent", ParentAgentId: tc.parent})
			body := strings.Join(prompt.Instructions, "\n")
			require.Equal(t, tc.delegated, strings.Contains(body, "**Sub-agent response:**"))
			if tc.delegated {
				require.Contains(t, body, "artifact references")
				require.Contains(t, body, "limitations or unresolved questions")
				require.Contains(t, body, "Preserve requested detail and causal reasoning")
			}
		})
	}
}

func TestLogAnalysisInstructions_ModeAndCalculationBoundaries(t *testing.T) {
	shared := strings.Join(logAnalysisExecutionInstructions(), "\n")
	require.Contains(t, shared, "First reuse any requested result already fully supplied")
	require.Contains(t, shared, "Only INVESTIGATION mode requires")
	investigation := strings.Join(investigationInstructions(services_server.ObservabilityProvider{}), "\n")
	require.NotContains(t, investigation, "timestamp on the first matching line")
	require.NotContains(t, investigation, "FIRST and LAST matching error line")
	require.Contains(t, investigation, "earliest observed match as T")
	enumeration := strings.Join(enumerationInstructions(services_server.ObservabilityProvider{Provider: "loki"}), "\n")
	require.Contains(t, enumeration, `> "grouped-errors.txt"`)
	require.Contains(t, enumeration, "occurrences += $1")
	require.Less(t, strings.Index(enumeration, "occurrences += $1"), strings.Index(enumeration, `head -20 "grouped-errors.txt"`))
	require.Contains(t, investigation, "never by error keyword", "INVESTIGATION keeps its broad fetch")
}

// These check the prompt's wording. Whether the planner turns the wording into a
// query needs an LLM call, which no test here makes.
func TestEnumerationInstructions_FetchFilter(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	const words = "error, fail, warn, exception, fatal, timeout, refused, denied"
	prompt := func(provider string) string {
		agent := newLogAgent("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", services_server.ObservabilityProvider{Provider: provider})
		return strings.Join(agent.GetSystemPrompt(ctx, core.NBAgentRequest{Query: "show issues in checkout"}).Instructions, "\n")
	}

	t.Run("a log backend filters in the query", func(t *testing.T) {
		body := prompt("otel_clickhouse")
		require.Contains(t, body, "MODE = ENUMERATION")
		require.Contains(t, body, "ask for lines containing any of these words, ignoring case: "+words)
		require.Contains(t, body, "limit 5000")
		require.Contains(t, body, "replace those words with the filter")
		require.Contains(t, body, "`issues`")
		require.Contains(t, body, "**Per-signature aggregation pipeline (MANDATORY):** When step 3 filtered on one term the user named, replace `-iE '<word list>'` in this grep with `-iF '<that term>'`")
		for _, gone := range []string{"no error-keyword body filter", "limit 2000", "Do NOT include error keywords", "the user's own word", "`level`", "_ilike", "log-text"} {
			require.NotContains(t, body, gone)
		}
	})

	t.Run("no log backend keeps the broad fetch", func(t *testing.T) {
		body := prompt("")
		require.Contains(t, body, "MODE = ENUMERATION")
		require.Contains(t, body, "**Broad fetch (no error-keyword body filter).**")
		require.Contains(t, body, "limit 2000")
		require.Contains(t, body, "Do NOT include error keywords")
		require.NotContains(t, body, "limit 5000")
		require.NotContains(t, body, "lines containing any of")
		require.NotContains(t, body, "When step 3 filtered on one term")
	})

	t.Run("steps 3 and 4 share the list", func(t *testing.T) {
		require.Equal(t, words, strings.ReplaceAll(enumerationErrorWords, "|", ", "))
		for _, provider := range []string{"", "loki"} {
			require.Contains(t, strings.Join(enumerationInstructions(services_server.ObservabilityProvider{Provider: provider}), "\n"), "grep -iE 'error|fail|warn|exception|fatal|timeout|refused|denied' <file_ref>")
		}
	})
}

func TestLogAnalysisInstructions_EvidenceBeforeBounds(t *testing.T) {
	body := strings.Join(investigationInstructions(services_server.ObservabilityProvider{}), "\n")
	require.NotContains(t, body, "go straight to the WHEN report")
	require.NotContains(t, body, "Mandatory diagnostic sweep (NOT optional")
	require.Contains(t, body, "only AFTER computing counts and time bounds")
	require.Contains(t, body, "do not invent bounds")
}

// countingProvider is a log provider whose backend counts lines (supports_log_count),
// with count mode switched on for the test.
func countingProvider(t *testing.T, enabled bool) services_server.ObservabilityProvider {
	t.Helper()
	prev := config.Config.LlmServerFetchLogsCountModeEnabled
	t.Cleanup(func() { config.Config.LlmServerFetchLogsCountModeEnabled = prev })
	config.Config.LlmServerFetchLogsCountModeEnabled = enabled
	return services_server.ObservabilityProvider{Provider: "otel_clickhouse", Capabilities: services_server.ProviderCapabilities{SupportsLogCount: true}}
}

// After a count the model must not re-check it, but a question that also asks to see
// lines ("count errors per pod and show me the top error messages") keeps its second
// half: the rule once said "no further fetch" outright.
func TestLogCountResponseRule_KeepsTheSecondHalfOfAMixedQuestion(t *testing.T) {
	rule := logCountResponseRule(countingProvider(t, true))
	assert.Contains(t, rule, "do not re-count it with a shell pass or check it with another fetch")
	assert.Contains(t, rule, "fetch those separately with an ordinary line query after the count")
	assert.NotContains(t, rule, "no shell pass and no further fetch", "an unscoped ban drops the lines a mixed question asks for")
	assert.Contains(t, rule, "A count response with `\"counted\": false` is not an answer", "a diagnosed count is fixed and counted again, not reported")

	assert.Empty(t, logCountResponseRule(countingProvider(t, false)), "switched off: the prompt stays as it was")
}

// A count answer has no lines to cite. Where counting is on, the evidence rule says the
// count is the evidence; elsewhere it is unchanged.
func TestSharedConstraints_CountIsEvidenceOnlyWhereCounting(t *testing.T) {
	const lines = "MUST cite concrete log lines, timestamps, or error signatures as evidence. Never speculate beyond the data."
	for _, mode := range []logModeV3{logModeRoutineV3, logModeInvestigationV3, logModeEnumerationV3} {
		counting := sharedConstraints(mode, countingProvider(t, true))
		assert.Contains(t, counting[0], "for a count, the count response's `total`, `series` and `counted_window` are the evidence")

		assert.Equal(t, lines, sharedConstraints(mode, countingProvider(t, false))[0], "switched off")
		assert.Equal(t, lines, sharedConstraints(mode, services_server.ObservabilityProvider{Provider: "signoz"})[0], "a backend that cannot count")
	}
}

// Count questions phrased as a list or a comparison are not ROUTINE, so the canonical
// count form is not in their prompt: "list error counts per pod" is ENUMERATION and "were
// there more errors per pod" INVESTIGATION. Their prompts must still send per-label
// counts to the backend instead of a line fetch and a grep pipeline.
func TestLogAgent_CountQuestionsOutsideRoutineAskTheBackendToCount(t *testing.T) {
	ctx := security.NewRequestContextForSuperAdmin()
	const rule = "**Counts per label:**"
	cases := []struct {
		question string
		mode     string
	}{
		{"list error counts per pod in namespace nudgebee for the last hour", "ENUMERATION"},
		{"show error counts per pod in namespace nudgebee", "ENUMERATION"},
		{"were there more errors per pod in the last hour than usual", "INVESTIGATION"},
	}
	for _, tc := range cases {
		t.Run(tc.question, func(t *testing.T) {
			counting := newLogAgent("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", countingProvider(t, true))
			prompt := strings.Join(counting.GetSystemPrompt(ctx, core.NBAgentRequest{Query: tc.question}).Instructions, "\n")
			require.Contains(t, prompt, "MODE = "+tc.mode)
			assert.Contains(t, prompt, rule)

			plain := newLogAgent("aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", services_server.ObservabilityProvider{Provider: "signoz"})
			assert.NotContains(t, strings.Join(plain.GetSystemPrompt(ctx, core.NBAgentRequest{Query: tc.question}).Instructions, "\n"), rule,
				"a backend that cannot count keeps its prompt")
		})
	}

	// ENUMERATION's own pipeline groups by message signature, which a count cannot do,
	// so the rule leaves it for questions that also ask for the distinct errors.
	enumeration := strings.Join(enumerationInstructions(countingProvider(t, true)), "\n")
	assert.Contains(t, enumeration, "run them only when the question also asks for the distinct errors")
	assert.NotContains(t, enumeration, "the broad fetch and pipeline below", "ENUMERATION's fetch is filtered where the backend counts (#42716)")
	investigation := strings.Join(investigationInstructions(countingProvider(t, true)), "\n")
	assert.Contains(t, investigation, "Keep this broad fetch and the sweeps below for the evidence and the trigger.")
}

// The counting rules decide from the current question: the original one may ask for a
// count and for lines, and an event run's text is not a question at all.
func TestLogCountRules_DecideFromTheCurrentQuestion(t *testing.T) {
	provider := countingProvider(t, true)
	assert.Contains(t, logCountQueryRule(provider), "when the CURRENT question asks HOW MANY lines match")
	assert.Contains(t, logCountQueryRule(provider), "Decide whether to count from the current question alone")
	perLabel := strings.Join(logCountPerLabelRule(provider, ""), "")
	assert.Contains(t, perLabel, "Decide this from the current question")
	assert.Contains(t, perLabel, "in the last <window>", "the question's window, not a fixed hour")
	assert.NotContains(t, perLabel, "The ban on error keywords", "ENUMERATION's fetch is filtered: there is no ban to refer to")
	assert.Contains(t, strings.Join(investigationInstructions(provider), "\n"), "The ban on error keywords above is for the broad fetch", "INVESTIGATION keeps it, beside its broad fetch")
	assert.Contains(t, logCountResponseRule(provider), "`total_note` (`total` is a lower bound: say \"at least\")")
}

func TestGenerateLogQueryPlan_AgentCanonicalQueryRunsAsWritten(t *testing.T) {
	const query = `{"where": {"_and": [{"namespace": {"_eq": "nudgebee"}}, {"app": {"_eq": "llm-server"}}, {"message": {"_ilike": "%error%"}}]}, "time_range": "5h", "limit": 1000}`
	request := core.NBAgentRequest{
		Query:                 query,
		OriginalQuery:         "check logs for llm-server and rag-server for last 5 hrs",
		OriginalQueryFromUser: true,
	}

	// A nil context would panic if the planner model were called.
	plan, err := generateLogQueryPlan(nil, request, services_server.ObservabilityProvider{Provider: "loki"}, nil, nil)

	require.NoError(t, err)
	assert.Equal(t, "canonical", plan.QueryType)
	encoded, err := json.Marshal(plan.CanonicalQuery["where"])
	require.NoError(t, err)
	assert.Contains(t, string(encoded), `"namespace"`)
	assert.Contains(t, string(encoded), `"%error%"`)
	assert.NotContains(t, string(encoded), "rag-server")
}

//go:build e2e

package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"nudgebee/llm/agents/core"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
	toolcore "nudgebee/llm/tools/core"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGenerateCanonicalLogQuery_Live exercises ONLY the canonical query
// generation step of fetch_logs v2 — the LLM translating a natural-language log
// question into a provider-independent {"where": ...} JSON. It does NOT execute
// the query, so it is independent of backend/relay health (which is what makes
// the full chat path fall back to kubectl in this env).
//
// It builds the real FetchLogsAgent for TEST_ACCOUNT, so the prompt is fed the
// account's actual capabilities.label_mappings + supported_operators (from
// get_default_provider) and backend labels (from get_labels). For each question
// it asserts the generated query is valid JSON, has a `where`, and uses ONLY
// canonical entity names / backend labels and supported operators — i.e. the LLM
// did not invent fields or operators.
//
// Run:
//
//	set -a; source llm/llm-server/.env; set +a
//	cd llm/llm-server && go test -tags e2e -run TestGenerateCanonicalLogQuery_Live ./agents/ -v -count=1 -timeout 300s
func TestGenerateCanonicalLogQuery_Live(t *testing.T) {
	tenant := os.Getenv("TEST_TENANT")
	user := os.Getenv("TEST_USER")
	account := os.Getenv("TEST_ACCOUNT")
	if tenant == "" || user == "" || account == "" {
		t.Skip("set TEST_TENANT / TEST_USER / TEST_ACCOUNT to run")
	}
	sc := security.NewRequestContextForTenantAccountAdmin(tenant, user, nil)

	a := newFetchLogsAgent(account)
	fields, indices := fetchLabelsAndIndices(account, a.provider)
	t.Logf("provider=%q\n  label_mappings=%v\n  supported_operators=%v\n  backend_labels=%v\n  default_index=%q",
		a.provider.Provider, a.provider.Capabilities.LabelMappings,
		a.provider.Capabilities.SupportedOperators, fields, a.provider.DefaultIndex)

	if strings.TrimSpace(a.provider.Provider) == "" {
		t.Fatalf("account %s resolves to an empty log provider — canonical path is N/A (would route to kubectl)", account)
	}

	canonical := map[string]bool{}
	for k := range a.provider.Capabilities.LabelMappings {
		canonical[k] = true
	}
	backendLabels := map[string]bool{}
	for _, f := range fields {
		backendLabels[f] = true
	}
	allowedOps := map[string]bool{}
	for _, op := range resolveQueryOperators(a.provider.Capabilities.SupportedOperators) {
		allowedOps[op] = true
	}

	questions := []string{
		"show me recent logs for services-server in nudgebee namespace",
		"errors in services-server in the last 1 hour",
		"logs for pod services-server-67554f95d4-4ft2b in namespace nudgebee",
		"warn or error logs for services-server",
		"all logs for services-server in namespace nudgebee last 6h limit 2000",
	}

	for i, q := range questions {
		req := core.NBAgentRequest{UserId: user, AccountId: account, Query: q, OriginalQuery: q}
		raw, err := generateCanonicalLogQuery(sc, req, a.provider, fields, indices)
		if !assert.NoErrorf(t, err, "q[%d]=%q generation failed", i, q) {
			continue
		}

		var parsed map[string]any
		if !assert.NoErrorf(t, common.ExtractAndUnmarshalJSON([]byte(raw), &parsed),
			"q[%d]=%q produced non-JSON: %s", i, q, raw) {
			continue
		}
		t.Logf("\nQ%d: %s\n --> %s", i, q, compact(parsed))

		where, ok := parsed["where"].(map[string]any)
		if !assert.Truef(t, ok, "q[%d] missing/!object `where`: %s", i, compact(parsed)) {
			continue
		}
		validateWhereFieldsAndOps(t, i, where, canonical, backendLabels, allowedOps)
	}
}

// genericCanonicalAliases are the standard canonical names the OLD prompt
// hardcoded. Emitting one of these while it is NOT a key in the account's
// label_mappings is the specific "anchoring regression" this fix removed (the
// model used generic vocab instead of the account's actual canonical_name) — so
// that is a hard failure. A field that is simply absent from the mapping AND not
// a generic alias is a mapping GAP (no canonical key exists for that concept,
// e.g. this account has no `pod` mapping) — informative, not a prompt bug.
var genericCanonicalAliases = map[string]bool{"service": true, "message": true, "pod": true, "container": true}

// validateWhereFieldsAndOps walks a where clause asserting (a) operators are in
// the supported set, and (b) the model did not anchor on a generic canonical name
// that the account's mapping does not contain. Out-of-mapping non-generic fields
// are logged as mapping gaps, not failed. Recurses through _and / _or / _not.
func validateWhereFieldsAndOps(t *testing.T, qi int, where map[string]any, canonical, backendLabels, allowedOps map[string]bool) {
	var walk func(node map[string]any)
	walk = func(node map[string]any) {
		for k, v := range node {
			switch k {
			case "_and", "_or":
				if arr, ok := v.([]any); ok {
					for _, e := range arr {
						if m, ok := e.(map[string]any); ok {
							walk(m)
						}
					}
				}
			case "_not":
				if m, ok := v.(map[string]any); ok {
					walk(m)
				}
			default:
				if !canonical[k] && !backendLabels[k] {
					if genericCanonicalAliases[k] {
						assert.Failf(t, "anchoring regression",
							"q[%d] emitted generic canonical %q which is NOT a key in this account's label_mappings — the prompt should have steered to a listed canonical_name", qi, k)
					} else {
						t.Logf("q[%d] field %q has no canonical mapping key — mapping GAP (no canonical name for this concept), not a prompt regression", qi, k)
					}
				}
				if ops, ok := v.(map[string]any); ok {
					for op := range ops {
						assert.Truef(t, allowedOps[op], "q[%d] field %q uses unsupported operator %q", qi, k, op)
					}
				}
			}
		}
	}
	walk(where)
}

func compact(v map[string]any) string {
	b, err := common.MarshalJson(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// TestKubectlFallbackDisclosure_E2E runs the command the log agent's kubectl
// fallback builds against the live cluster, then assembles the response the
// way the fallback does, to confirm the cap and the missing time bound reach
// the model and not just a field beside it (issue #40196).
//
// The LLM intent-extraction step is skipped — the intent is given directly —
// because the command it produces is what this fix is about, not how it is
// chosen.
func TestKubectlFallbackDisclosure_E2E(t *testing.T) {
	tenant := os.Getenv("TEST_TENANT")
	account := os.Getenv("TEST_ACCOUNT")
	user := os.Getenv("TEST_USER")
	if tenant == "" || account == "" || user == "" {
		t.Skip("TEST_TENANT / TEST_ACCOUNT / TEST_USER not set; kubectl fallback e2e skipped")
	}

	tool := tools.KubectlExecuteTool{}
	ctx := security.NewRequestContextForTenantAccountAdmin(tenant, user, []string{account})
	configs, err := toolcore.ListToolConfigs(ctx, account, tool)
	require.NoError(t, err)
	require.NotEmpty(t, configs, "account has no cluster configured")

	intent := kubectlLogQuery{
		ResourceName: fmt.Sprintf("workspace-%s", strings.ToLower(account)),
		ResourceType: "pod",
		Namespace:    "nudgebee",
	}
	command, err := buildKubectlLogCommand(intent)
	require.NoError(t, err)
	t.Logf("fallback command: %s", command)

	resp, err := tool.Call(toolcore.NbToolContext{
		Ctx:            ctx,
		AccountId:      account,
		UserId:         user,
		ConversationId: fmt.Sprintf("e2e-kubectl-fallback-%d", time.Now().UnixNano()),
		ToolConfig:     configs[0],
	}, toolcore.NBToolCallRequest{Command: command})
	require.NoError(t, err)
	require.NotEqual(t, toolcore.NBToolResponseStatusError, resp.Status, "Data=%s", resp.Data)

	fetch := makeFetchResponse("fetch_logs", command, resp.Data, flattenLogsToTabSeparated(resp.Data), "", nil)
	disclosed := withKubectlDisclosure(fetch, kubectlDisclosureNote(intent, 0, ""))
	require.NotEmpty(t, disclosed.Response)

	var envelope map[string]any
	require.NoError(t, json.Unmarshal([]byte(disclosed.Response[0]), &envelope))
	note, _ := envelope["kubectl_disclosure"].(string)
	logs, _ := envelope["logs"].(string)
	t.Logf("kubectl_disclosure: %s", note)
	t.Logf("logs tail:\n%s", lastLines(logs, 3))

	assert.Contains(t, note, "last 100 lines", "the fallback's own cap must be named")
	assert.Contains(t, note, "no time bound")
	assert.Contains(t, logs, note, "the note must also sit where the model reads")
	assert.NotContains(t, logs, "complete — all fetched lines are shown above",
		"a capped read must not also be called complete")
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

type logQueryPlanProbeRun struct {
	dao            core.IConversationDao
	conversationID string
	sessionID      string
	accountID      string
	userID         string
}

func newLogQueryPlanProbeRun(t *testing.T) *logQueryPlanProbeRun {
	t.Helper()
	tenantID := os.Getenv("TEST_TENANT")
	accountID := os.Getenv("TEST_ACCOUNT")
	userID := os.Getenv("TEST_USER")
	require.NotEmpty(t, tenantID, "TEST_TENANT is required")
	require.NotEmpty(t, accountID, "TEST_ACCOUNT is required")
	require.NotEmpty(t, userID, "TEST_USER is required")

	dao := core.GetConversationDao()
	require.NotNil(t, dao, "conversation DAO is unavailable; verify the test database is running")
	sessionID := "log-query-probe-" + uuid.NewString()[:8]
	conversationID, err := dao.SaveConversation(
		uuid.NewString(), sessionID, tenantID, accountID, userID,
		"", "Logs query planner and execution probe", core.ConversationStatusInProgress,
		core.ConversationSourceUserInvestigation,
		config.Config.LlmProvider, config.Config.LlmModel, nil, "",
		nil,
	)
	require.NoError(t, err, "create persisted probe conversation")

	run := &logQueryPlanProbeRun{
		dao:            dao,
		conversationID: conversationID.String(),
		sessionID:      sessionID,
		accountID:      accountID,
		userID:         userID,
	}
	t.Logf("PRESERVED probe conversation_id=%s session_id=%s", run.conversationID, run.sessionID)
	t.Cleanup(func() {
		// This probe intentionally preserves its row chain for review. Only
		// make the parent row terminal; messages and agents are finalized after
		// each planning call below.
		if err := run.dao.UpdateConversationStatus(run.conversationID, core.ConversationStatusCompleted); err != nil {
			t.Logf("could not finalize preserved conversation %s: %v", run.conversationID, err)
		}
	})
	return run
}

// TestUnifiedLogQueryPlan_Probe exercises the production single-call
// Summary-tier planner without contacting the log backend.
func TestUnifiedLogQueryPlan_Probe(t *testing.T) {
	if os.Getenv("RUN_LOG_QUERY_NATIVE_EXEC_PROBE") == "" {
		t.Skip("gated: set RUN_LOG_QUERY_NATIVE_EXEC_PROBE=1 and the normal live log environment")
	}
	ctx := security.NewRequestContextForTenantAccountAdmin(
		os.Getenv("TEST_TENANT"), os.Getenv("TEST_USER"), []string{os.Getenv("TEST_ACCOUNT")},
	)
	run := newLogQueryPlanProbeRun(t)
	fetchAgent := newFetchLogsAgent(run.accountID)
	fields, indices := fetchLabelsAndIndices(run.accountID, fetchAgent.provider)
	cases := []struct {
		name, query, knowledge, wantType, wantQuery, wantTimeRange string
		wantLimit                                                  int
	}{
		{"complete native preserved", `Execute Query:\n{namespace="payments", app="payment-service"} |= "error"`, "", "native", `{namespace="payments", app="payment-service"} |= "error"`, "1h", 1000},
		{"native with outside constraints", `Run {namespace="payments", app="payment-service"} |= "error" for the last 30m, limit 100`, "", "native", `{namespace="payments", app="payment-service"} |= "error"`, "30m", 100},
		{"native template completed", `Get payment-service errors in payments last 30m limit 100 using {namespace="$namespace", app="$service"} |= "$term"`, "", "native", `{namespace="payments", app="payment-service"} |= "error"`, "30m", 100},
		{"unresolved template falls back", `Get payment-service errors using {namespace="$namespace", app="$service"} |= "$term"`, "", "canonical", "", "", 0},
		{"applicable KB native", "Show payment-service errors in payments last 30m limit 100", `<knowledge>{namespace="payments", app="payment-service"} |= "error"</knowledge>`, "native", `{namespace="payments", app="payment-service"} |= "error"`, "30m", 100},
		{"ordinary request canonical", "Show payment-service errors in payments last 30m limit 100", "", "canonical", "", "", 0},
		{"exact canonical remains canonical", `{"where":{"app":{"_eq":"payment-service"},"namespace":{"_eq":"payments"}},"time_range":"30m","limit":100}`, "", "canonical", "", "", 0},
		{"unrelated KB canonical", "Show payment-service errors in payments last 30m limit 100", `<knowledge>Migration only: {namespace="legacy", app="inventory"} |= "done"</knowledge>`, "canonical", "", "", 0},
		{"conflicting native candidate canonical", `Show payment-service errors, not this legacy query: {namespace="legacy", app="inventory"} |= "done"`, "", "canonical", "", "", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			messageID, err := run.dao.SaveConversationMessage(
				uuid.NewString(), run.conversationID, run.accountID, run.userID,
				core.MessageRoleHuman, core.MessageTypeGeneration, tc.query, "", LogsAgentName,
				uuid.Nil, nil, "", config.Config.LlmProvider, config.Config.LlmModel,
				core.ConversationStatusInProgress,
			)
			require.NoError(t, err)
			agentID, err := run.dao.SaveConversationAgentCall(
				run.conversationID, messageID.String(), run.accountID, run.userID,
				LogsAgentName, "", tc.query, "", "", "", toolcore.NBQueryConfig{},
			)
			require.NoError(t, err)
			request := core.NBAgentRequest{
				Query: tc.query, OriginalQuery: tc.query, AccountId: run.accountID, UserId: run.userID,
				ConversationId: run.conversationID, MessageId: messageID.String(), AgentId: agentID.String(),
				KBPrestepContent: tc.knowledge,
			}
			plan, err := generateLogQueryPlan(ctx, request, fetchAgent.provider, fields, indices)
			require.NoError(t, err)
			t.Logf("PRESERVED unified-plan conversation_id=%s message_id=%s agent_id=%s plan=%+v", run.conversationID, messageID, agentID, plan)
			require.Equal(t, tc.wantType, plan.QueryType)
			if tc.wantQuery != "" {
				require.Equal(t, tc.wantQuery, plan.Native.Query)
			}
			if tc.wantTimeRange != "" {
				require.Equal(t, tc.wantTimeRange, plan.Native.TimeRange)
			}
			if tc.wantLimit != 0 {
				require.Equal(t, tc.wantLimit, plan.Native.Limit)
			}
			encoded, err := json.Marshal(plan)
			require.NoError(t, err)
			require.NoError(t, run.dao.UpdateConversationMessage(messageID.String(), string(encoded), core.ConversationStatusCompleted))
			require.NoError(t, run.dao.UpdateConversationAgentResponse(agentID.String(), string(encoded), core.AgentExecutionStatusSuccess, "", "unified query plan probe", "", ""))
		})
	}
}

// TestFetchLogsDirectNativeQueryPrompts_Probe sends user-authored commands through
// the real fetch_logs_direct implementation, including provider resolution,
// translation/detection, services-server execution, and response shaping.
// It deliberately supplies no provider or query-language hint.
func TestFetchLogsDirectNativeQueryPrompts_Probe(t *testing.T) {
	if os.Getenv("RUN_LOG_QUERY_NATIVE_EXEC_PROBE") == "" {
		t.Skip("gated: set RUN_LOG_QUERY_NATIVE_EXEC_PROBE=1 and the normal live log environment")
	}

	ctx := security.NewRequestContextForTenantAccountAdmin(
		os.Getenv("TEST_TENANT"), os.Getenv("TEST_USER"), []string{os.Getenv("TEST_ACCOUNT")},
	)
	run := newLogQueryPlanProbeRun(t)
	queries := []struct {
		name        string
		command     string
		wantQuery   string
		knowledge   string
		wantRecords bool
		wantEmpty   bool
	}{
		{name: "native exact with records", command: "Execute this query for any logs from the last hour, limit 10:\n{job=~\".+\"}", wantQuery: `{job=~".+"}`, wantRecords: true},
		{name: "native exact empty", command: "Execute Query for Payments -\n{namespace=\"payments\", app=\"payment-service\"} |= \"error\"", wantQuery: `{namespace="payments", app="payment-service"} |= "error"`, wantEmpty: true},
		{name: "native conversational empty", command: "Can you get me error logs of payment-service using query =\n\n{namespace=\"payments\", app=\"payment-service\"} |= \"error\"", wantQuery: `{namespace="payments", app="payment-service"} |= "error"`, wantEmpty: true},
		{name: "native template completed empty", command: "Get error logs of payment-service in payments for the last 30m, limit 100, using query =\n{namespace=\"$namespace\", app=\"$service\"} |= \"$term\"", wantQuery: `{namespace="payments", app="payment-service"} |= "error"`, wantEmpty: true},
		{
			name:      "native from applicable knowledge empty",
			command:   "Show payment-service errors in namespace payments for the last 30m, limit 100",
			wantQuery: `{namespace="payments", app="payment-service"} |= "error"`,
			knowledge: `<knowledge name="payments-errors">For payment-service errors use: {namespace="payments", app="payment-service"} |= "error"</knowledge>`,
			wantEmpty: true,
		},
		{name: "canonical exact with records", command: `{"where":{"job":{"_neq":""}},"time_range":"1h","limit":10}`, wantRecords: true},
		{name: "canonical natural language with records", command: "Show any logs containing error from the last hour, limit 10", wantRecords: true},
		{
			name:        "canonical ignores unrelated native knowledge",
			command:     "Show any logs containing error from the last hour, limit 10",
			knowledge:   `<knowledge name="legacy-migration">Only for inventory migration checks: {namespace="legacy", app="inventory"} |= "migration complete"</knowledge>`,
			wantRecords: true,
		},
	}

	tool := &fetchLogsDirectTool{accountId: run.accountID}
	for _, tc := range queries {
		t.Run(tc.name, func(t *testing.T) {
			query := tc.command
			messageID, err := run.dao.SaveConversationMessage(
				uuid.NewString(), run.conversationID, run.accountID, run.userID,
				core.MessageRoleHuman, core.MessageTypeGeneration,
				query, "", LogsAgentName, uuid.Nil, nil, "",
				config.Config.LlmProvider, config.Config.LlmModel, core.ConversationStatusInProgress,
			)
			require.NoError(t, err)
			agentID, err := run.dao.SaveConversationAgentCall(
				run.conversationID, messageID.String(), run.accountID, run.userID,
				LogsAgentName, "", query, "", "", "", toolcore.NBQueryConfig{},
			)
			require.NoError(t, err)

			t.Logf("PRESERVED conversation_id=%s message_id=%s agent_id=%s", run.conversationID, messageID, agentID)
			started := time.Now()
			resp, callErr := tool.Call(toolcore.NbToolContext{
				AccountId:        run.accountID,
				UserId:           run.userID,
				Query:            query,
				ConversationId:   run.conversationID,
				ParentAgentId:    agentID.String(),
				MessageId:        messageID.String(),
				Ctx:              ctx,
				SessionId:        run.sessionID,
				OriginalQuery:    query,
				KBPrestepContent: tc.knowledge,
			}, toolcore.NBToolCallRequest{Command: query})

			result := resp.Data
			if callErr != nil {
				result = fmt.Sprintf("fetch_logs_direct error: %v\n%s", callErr, result)
			}
			t.Logf("actual fetch_logs_direct duration=%s status=%s response=%s", time.Since(started), resp.Status, result)
			if callErr == nil && resp.Status == toolcore.NBToolResponseStatusSuccess {
				var envelope map[string]any
				require.NoError(t, json.Unmarshal([]byte(resp.Data), &envelope))
				if tc.wantQuery != "" {
					require.Equal(t, tc.wantQuery, envelope["query"])
				}
				if tc.wantRecords {
					logs, ok := envelope["logs"].(string)
					require.True(t, ok, "logs response should be a string")
					require.NotContains(t, logs, `"logs":[]`, "live smoke query should return at least one record")
				}
				if tc.wantEmpty {
					logs, ok := envelope["logs"].(string)
					require.True(t, ok, "logs response should be a string")
					require.Contains(t, logs, `"logs":[]`, "known-empty query should retain the backend's empty result")
				}
			}
			status := core.AgentExecutionStatusSuccess
			messageStatus := core.ConversationStatusCompleted
			if callErr != nil || resp.Status == toolcore.NBToolResponseStatusError {
				status = core.AgentExecutionStatusFail
				messageStatus = core.ConversationStatusFailed
			}
			require.NoError(t, run.dao.UpdateConversationMessage(messageID.String(), result, messageStatus))
			require.NoError(t, run.dao.UpdateConversationAgentResponse(agentID.String(), result, status, "", "native-query execution probe", "", ""))
			require.NoError(t, callErr)
			require.Equal(t, toolcore.NBToolResponseStatusSuccess, resp.Status)
		})
	}
}

// TestFetchLogsDirectElasticsearchNativeQuery_Probe proves that an exact
// Elasticsearch DSL body is selected and executed as a native query for an
// Elasticsearch-backed account. The returned query must remain byte-for-byte
// equivalent after JSON decoding, which distinguishes this path from canonical
// query generation.
func TestFetchLogsDirectElasticsearchNativeQuery_Probe(t *testing.T) {
	if os.Getenv("RUN_LOG_QUERY_NATIVE_EXEC_PROBE") == "" {
		t.Skip("gated: set RUN_LOG_QUERY_NATIVE_EXEC_PROBE=1 and the normal live log environment")
	}

	ctx := security.NewRequestContextForTenantAccountAdmin(
		os.Getenv("TEST_TENANT"), os.Getenv("TEST_USER"), []string{os.Getenv("TEST_ACCOUNT")},
	)
	run := newLogQueryPlanProbeRun(t)
	tool := &fetchLogsDirectTool{accountId: run.accountID}
	providerName := newFetchLogsAgent(run.accountID).provider.Provider
	if !strings.EqualFold(providerName, "es") && !strings.EqualFold(providerName, "elasticsearch") {
		t.Skipf("account provider is %q, not Elasticsearch", providerName)
	}

	nativeQuery := `{"query":{"match_all":{}},"size":10}`
	command := "Execute this query and summarize the returned records:\n" + nativeQuery
	messageID, err := run.dao.SaveConversationMessage(
		uuid.NewString(), run.conversationID, run.accountID, run.userID,
		core.MessageRoleHuman, core.MessageTypeGeneration,
		command, "", LogsAgentName, uuid.Nil, nil, "",
		config.Config.LlmProvider, config.Config.LlmModel, core.ConversationStatusInProgress,
	)
	require.NoError(t, err)
	agentID, err := run.dao.SaveConversationAgentCall(
		run.conversationID, messageID.String(), run.accountID, run.userID,
		LogsAgentName, "", command, "", "", "", toolcore.NBQueryConfig{},
	)
	require.NoError(t, err)
	t.Logf("PRESERVED Elasticsearch conversation_id=%s message_id=%s agent_id=%s", run.conversationID, messageID, agentID)

	resp, callErr := tool.Call(toolcore.NbToolContext{
		AccountId: run.accountID, UserId: run.userID, Query: command,
		ConversationId: run.conversationID, ParentAgentId: agentID.String(),
		MessageId: messageID.String(), Ctx: ctx, SessionId: run.sessionID,
		OriginalQuery: command,
	}, toolcore.NBToolCallRequest{Command: command})
	require.NoError(t, callErr)
	require.Equal(t, toolcore.NBToolResponseStatusSuccess, resp.Status)

	var envelope map[string]any
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &envelope))
	var want, got any
	require.NoError(t, json.Unmarshal([]byte(nativeQuery), &want))
	executedQuery, ok := envelope["query"].(string)
	require.True(t, ok, "response should contain the executed query")
	require.NoError(t, json.Unmarshal([]byte(executedQuery), &got))
	require.Equal(t, want, got)
	logs, ok := envelope["logs"].(string)
	require.True(t, ok)
	require.NotContains(t, logs, `"logs":[]`, "Elasticsearch match_all query should return records")

	require.NoError(t, run.dao.UpdateConversationMessage(messageID.String(), resp.Data, core.ConversationStatusCompleted))
	require.NoError(t, run.dao.UpdateConversationAgentResponse(agentID.String(), resp.Data, core.AgentExecutionStatusSuccess, "", "native Elasticsearch execution probe", "", ""))
}

// TestKnowledgeAwareLogQueryPlan_UnrelatedNativeStaysCanonical_Probe verifies
// the safety boundary independently of backend data: an unrelated native
// example in retrieved knowledge must not become the executed query.
func TestKnowledgeAwareLogQueryPlan_UnrelatedNativeStaysCanonical_Probe(t *testing.T) {
	if os.Getenv("RUN_LOG_QUERY_NATIVE_EXEC_PROBE") == "" {
		t.Skip("gated: set RUN_LOG_QUERY_NATIVE_EXEC_PROBE=1 and the normal live log environment")
	}

	ctx := security.NewRequestContextForTenantAccountAdmin(
		os.Getenv("TEST_TENANT"), os.Getenv("TEST_USER"), []string{os.Getenv("TEST_ACCOUNT")},
	)
	run := newLogQueryPlanProbeRun(t)
	query := "Show payment-service errors in namespace payments for the last 30m, limit 100"
	legacyQuery := `{namespace="legacy", app="inventory"} |= "migration complete"`
	messageID, err := run.dao.SaveConversationMessage(
		uuid.NewString(), run.conversationID, run.accountID, run.userID,
		core.MessageRoleHuman, core.MessageTypeGeneration, query, "", LogsAgentName,
		uuid.Nil, nil, "", config.Config.LlmProvider, config.Config.LlmModel,
		core.ConversationStatusInProgress,
	)
	require.NoError(t, err)
	agentID, err := run.dao.SaveConversationAgentCall(
		run.conversationID, messageID.String(), run.accountID, run.userID,
		LogsAgentName, "", query, "", "", "", toolcore.NBQueryConfig{},
	)
	require.NoError(t, err)
	t.Logf("PRESERVED safety conversation_id=%s message_id=%s agent_id=%s", run.conversationID, messageID, agentID)

	fetchAgent := newFetchLogsAgent(run.accountID)
	fields, indices := fetchLabelsAndIndices(run.accountID, fetchAgent.provider)
	request := core.NBAgentRequest{
		Query: query, OriginalQuery: query, AccountId: run.accountID, UserId: run.userID,
		ConversationId: run.conversationID, MessageId: messageID.String(), AgentId: agentID.String(),
		KBPrestepContent: `<knowledge name="migration-example">Historical inventory migration verification only: ` + legacyQuery + `</knowledge>`,
	}
	plan, err := generateLogQueryPlan(ctx, request, fetchAgent.provider, fields, indices)
	require.NoError(t, err)
	require.Equal(t, "canonical", plan.QueryType)
	encoded, err := json.Marshal(plan.CanonicalQuery)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), legacyQuery)

	result := string(encoded)
	require.NoError(t, run.dao.UpdateConversationMessage(messageID.String(), result, core.ConversationStatusCompleted))
	require.NoError(t, run.dao.UpdateConversationAgentResponse(agentID.String(), result, core.AgentExecutionStatusSuccess, "", "unrelated native knowledge stayed canonical", "", ""))
}

// TestLogAgentNativeAndCanonical_E2E exercises the complete user-facing logs
// agent: ReAct planning, fetch_logs_direct, provider execution, record
// processing, and final answer composition. Conversations are intentionally
// preserved so the full row/tool-call chain can be reviewed in the UI.
func TestLogAgentNativeAndCanonical_E2E(t *testing.T) {
	if os.Getenv("RUN_LOG_AGENT_E2E") == "" {
		t.Skip("gated: set RUN_LOG_AGENT_E2E=1 and the normal live log environment")
	}

	tenantID := os.Getenv("TEST_TENANT")
	accountID := os.Getenv("TEST_ACCOUNT")
	userID := os.Getenv("TEST_USER")
	require.NotEmpty(t, tenantID, "TEST_TENANT is required")
	require.NotEmpty(t, accountID, "TEST_ACCOUNT is required")
	require.NotEmpty(t, userID, "TEST_USER is required")

	ctx := security.NewRequestContextForTenantAccountAdmin(tenantID, userID, []string{accountID})
	nativeQuery := "Execute this log query for the last hour with limit 10 and summarize the returned records:\n{job=~\".+\"}"
	providerName := newFetchLogsAgent(accountID).provider.Provider
	if strings.EqualFold(providerName, "es") || strings.EqualFold(providerName, "elasticsearch") {
		nativeQuery = `Execute this Elasticsearch query and summarize the returned records:
{"query":{"match_all":{}},"size":10}`
	}
	cases := []struct {
		name  string
		query string
	}{
		{
			name:  "native query",
			query: nativeQuery,
		},
		{
			name:  "canonical natural language",
			query: "Show and briefly summarize 10 log records containing error from the last hour.",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			agent, err := getLogAgent(ctx, accountID)
			require.NoError(t, err)
			sessionID := "logs-agent-e2e-" + uuid.NewString()[:8]
			started := time.Now()
			resp, err := core.HandleConversationSessionRequest(ctx, agent, userID, accountID, sessionID, tc.query)
			require.NoError(t, err)
			t.Logf("PRESERVED full-agent case=%q conversation_id=%s session_id=%s duration=%s response=%v",
				tc.name, resp.ConversationId, sessionID, time.Since(started), resp.Response)
			require.NotEmpty(t, resp.ConversationId)
			require.Equal(t, core.ConversationStatusCompleted, resp.Status)
			require.NotEmpty(t, resp.Response)
			require.NotEmpty(t, strings.TrimSpace(resp.Response[0]))
		})
	}
}

// Logs-page box (#42226): unanswerable questions -> reason & no query; "show me"
// questions -> query; a spaced name keeps every word.
func TestLogQueryAgent_Unanswerable_E2E(t *testing.T) {
	tenant, user, account := os.Getenv("TEST_TENANT"), os.Getenv("TEST_USER"), os.Getenv("TEST_ACCOUNT")
	if tenant == "" || user == "" || account == "" {
		t.Skip("set TEST_TENANT / TEST_USER / TEST_ACCOUNT to run")
	}
	ctx := security.NewRequestContextForTenantAccountAdmin(tenant, user, []string{account})
	for q, answerable := range map[string]bool{
		"show me the oldest log":                               false,
		"what was the trend of services-server this month?":    false,
		"how many error logs did services-server write today?": false,
		"show me errors from services-server in the last hour": true,
		"show me the latest logs in the nudgebee namespace":    true,
	} {
		resp, err := NewLogQueryAgent(account, "", "", 0).Execute(ctx, core.NBAgentRequest{UserId: user, AccountId: account, Query: q, OriginalQuery: q})
		require.NoError(t, err)
		require.Equal(t, core.ConversationStatusCompleted, resp.Status, "%q: %v", q, resp.Response)
		var got logQueryResult
		require.NoError(t, json.Unmarshal([]byte(resp.Response[0]), &got), "%q", q)
		t.Logf("%q -> query=%q unsupported=%q", q, got.Query, got.Unsupported)
		if answerable {
			assert.NotEmpty(t, got.Query, "%q should get a query", q)
			assert.Empty(t, got.Unsupported, "%q", q)
		} else {
			assert.Empty(t, got.Query, "%q should get no query", q)
			assert.NotEmpty(t, got.Unsupported, "%q should say why", q)
		}
	}

	q := "show me errors from notifications server"
	resp, err := NewLogQueryAgent(account, "", "", 0).Execute(ctx, core.NBAgentRequest{UserId: user, AccountId: account, Query: q, OriginalQuery: q})
	require.NoError(t, err)
	var got logQueryResult
	require.NoError(t, json.Unmarshal([]byte(resp.Response[0]), &got), "%v", resp.Response)
	where, _ := json.Marshal(got.Where)
	t.Logf("%q -> query=%q where=%s", q, got.Query, where)
	assert.Contains(t, string(where), "%notifications%server%")
}

// TestFetchLogsDirect_DiagnosisBudget_E2E sends a level otel_clickhouse never holds
// through the real code after planning: logs_execute_v2, services-server, its translator
// and the ValidateRequest diagnosis. The refusal comes back as a 200 whose suggestion is
// the translator's message, and goes back to the planner instead of kubectl, at most
// logDiagnosisRetries times per user message and never twice for one query.
//
// Run against an account whose default log provider is otel_clickhouse:
//
//	RUN_LOG_AGENT_E2E=1 TEST_TENANT=... TEST_ACCOUNT=... go test -tags e2e -run TestFetchLogsDirect_DiagnosisBudget_E2E ./agents/ -v
func TestFetchLogsDirect_DiagnosisBudget_E2E(t *testing.T) {
	if os.Getenv("RUN_LOG_AGENT_E2E") == "" {
		t.Skip("gated: set RUN_LOG_AGENT_E2E=1 and the normal live log environment")
	}
	tenantID, accountID := os.Getenv("TEST_TENANT"), os.Getenv("TEST_ACCOUNT")
	require.NotEmpty(t, tenantID, "TEST_TENANT is required")
	require.NotEmpty(t, accountID, "TEST_ACCOUNT is required")
	agent := newFetchLogsAgent(accountID)
	if agent.provider.Provider != "otel_clickhouse" {
		t.Skipf("account %s reads logs from %q; only otel_clickhouse refuses a level", accountID, agent.provider.Provider)
	}
	sec := security.NewRequestContextForTenantAccountAdmin(tenantID, "", []string{accountID}).GetSecurityContext()
	level := func(v string) string {
		return `{"where":{"namespace":{"_eq":"nudgebee"},"level":{"_eq":"` + v + `"}},"time_range":"15m","limit":10}`
	}
	message := "e2e-budget-" + uuid.NewString()[:8]
	// ask runs one planned fetch and reports what came back and whether the kubectl
	// fallback ran, from the line ExecuteDirect logs when it does.
	ask := func(query string) (core.NBAgentResponse, bool) {
		t.Helper()
		var logged bytes.Buffer
		ctx := security.NewRequestContext(context.Background(), sec, slog.New(slog.NewTextHandler(&logged, nil)), nil, nil)
		resp, err := agent.executeCanonicalPlan(ctx, core.NBAgentRequest{AccountId: accountID, MessageId: message}, agent.provider, query)
		require.NoError(t, err)
		fellBack := strings.Contains(logged.String(), "falling back to kubectl")
		t.Logf("query=%s status=%s fell_back=%v diagnosis=%q", query, resp.Status, fellBack, backendDiagnosis(resp))
		return resp, fellBack
	}

	first, fellBack := ask(level("err"))
	assert.Equal(t, core.ConversationStatusCompleted, first.Status)
	assert.Contains(t, backendDiagnosis(first), `level "err" is not one of critical, error`)
	assert.False(t, fellBack, "1st diagnosis goes back to the planner")

	_, fellBack = ask(level("err"))
	assert.True(t, fellBack, "the same query again: the diagnosis did not help")

	second, fellBack := ask(level("trace"))
	assert.Contains(t, backendDiagnosis(second), `level "trace" is not one of`)
	assert.False(t, fellBack, "2nd, different diagnosis still goes back")

	_, fellBack = ask(level("verbose"))
	assert.True(t, fellBack, "3rd diagnosis: budget spent, fallback as before")
}

// TestLogAgentCountMode_E2E asks the log agent the count question of #42561 on an
// account whose log backend counts (supports_log_count). The backend must do the
// counting: one fetch_logs_direct call whose logs_execute_v2 request carried a count
// and came back in count mode, and no kubectl. The logged counted_window and series are
// what a read-only `SELECT <pod>, count() ... GROUP BY` over that window, with the
// executed where, must equal.
func TestLogAgentCountMode_E2E(t *testing.T) {
	if os.Getenv("RUN_LOG_AGENT_E2E") == "" {
		t.Skip("gated: set RUN_LOG_AGENT_E2E=1 and the normal live log environment")
	}
	tenantID := os.Getenv("TEST_TENANT")
	accountID := os.Getenv("TEST_ACCOUNT")
	userID := os.Getenv("TEST_USER")
	require.NotEmpty(t, tenantID, "TEST_TENANT is required")
	require.NotEmpty(t, accountID, "TEST_ACCOUNT is required")
	require.NotEmpty(t, userID, "TEST_USER is required")
	if provider := newFetchLogsAgent(accountID).provider; !tools.LogCountEnabled(provider) {
		t.Skipf("log provider %q does not count (supports_log_count=false or llm_server_fetch_logs_count_mode_enabled off)", provider.Provider)
	}

	ctx := security.NewRequestContextForTenantAccountAdmin(tenantID, userID, []string{accountID})
	agent, err := getLogAgent(ctx, accountID)
	require.NoError(t, err)
	sessionID := "logs-count-e2e-" + uuid.NewString()[:8]
	started := time.Now()
	resp, err := core.HandleConversationSessionRequest(ctx, agent, userID, accountID, sessionID, "count error log lines per pod in namespace nudgebee in the last hour")
	require.NoError(t, err)
	elapsed := time.Since(started)
	t.Logf("PRESERVED count case conversation_id=%s session_id=%s duration=%s response=%v", resp.ConversationId, sessionID, elapsed, resp.Response)
	require.Equal(t, core.ConversationStatusCompleted, resp.Status)

	calls, err := core.GetConversationDao().ListRunToolCallsByMessage(resp.MessageId,
		[]string{FetchLogsDirectToolName, tools.ToolLogsExecuteV2, tools.ToolExecuteKubectlCommand}, "")
	require.NoError(t, err)
	byName := map[string]int{}
	for _, call := range calls {
		byName[call.ToolName]++
		switch call.ToolName {
		case tools.ToolLogsExecuteV2:
			t.Logf("logs_execute_v2 command: %s", call.Parameters)
			assert.Contains(t, call.Parameters, `"count"`, "the query must ask the backend to count")
			assert.Contains(t, call.Response, `"mode":"count"`, "the backend must answer in count mode")
		case FetchLogsDirectToolName:
			t.Logf("fetch_logs_direct response (compare counted_window and series with ClickHouse): %s", call.Response)
		}
	}
	assert.Equal(t, 1, byName[FetchLogsDirectToolName], "one count call answers the question")
	assert.Zero(t, byName[tools.ToolExecuteKubectlCommand], "a backend count must not be replaced or rebuilt with kubectl")
	assert.LessOrEqual(t, elapsed, 30*time.Second, "the issue's bar: one count in about 30 s, not 187 s of retries")
}

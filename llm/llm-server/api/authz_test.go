package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	llmruntime "nudgebee/llm/llms/runtime"
	"nudgebee/llm/memory"
	"nudgebee/llm/security"
	"nudgebee/llm/security/boundgranttest"
	"nudgebee/llm/watch"
)

const (
	authzAcctA   = "11111111-1111-1111-1111-111111111111"
	authzAcctB   = "22222222-2222-2222-2222-222222222222"
	authzForeign = "99999999-9999-9999-9999-999999999999"
)

func authzContext(t *testing.T, wire string) *security.SecurityContext {
	t.Helper()
	var sc security.SecurityContext
	if err := common.UnmarshalJson([]byte(wire), &sc); err != nil {
		t.Fatalf("unmarshal security context: %v", err)
	}
	return &sc
}

// The grant half of every llm-server gate. Built-in roles are unaffected by
// construction (call sites OR these in), so what matters is that a grant admits
// exactly its own module and class, on exactly the accounts it covers.
func TestGrantHelpers(t *testing.T) {
	kbWriter := authzContext(t, `{
		"TenantId":"t1","UserId":"u1","Roles":[],
		"AccountIds":["`+authzAcctA+`","`+authzAcctB+`"],
		"CustomPermissions":{"ai_kbs:Write":true}}`)

	if !grantedWrite(kbWriter, authzAcctA, moduleAiKbs) {
		t.Error("ai_kbs:Write should authorize a knowledge-base write")
	}
	if !granted(kbWriter, authzAcctA, moduleAiKbs, "Read", "Write") {
		t.Error("Write implies Read, as at the gateway")
	}
	if grantedRun(kbWriter, authzAcctA, moduleAiKbs) {
		t.Error("ai_kbs:Write must not authorize a sync (Execute class): Write does not imply Execute")
	}
	// Module isolation: a KB grant is not an agents/tools/RCA grant.
	for _, module := range []string{moduleAiAgents, moduleAiTools, moduleAiRca, moduleAiMisc, moduleAiGeneration} {
		if grantedWrite(kbWriter, authzAcctA, module) {
			t.Errorf("ai_kbs:Write must not authorize writes on %s", module)
		}
	}
	// Tenant boundary: a tenant-global grant stops at the tenant's accounts.
	if grantedWrite(kbWriter, authzForeign, moduleAiKbs) {
		t.Error("a tenant-global grant must not reach an account outside the tenant")
	}

	// Execute-only: may run, may not mutate.
	runner := authzContext(t, `{
		"TenantId":"t1","UserId":"u2","Roles":[],
		"AccountIds":["`+authzAcctA+`"],
		"CustomPermissions":{"ai_generation:Execute":true}}`)
	if !grantedRun(runner, authzAcctA, moduleAiGeneration) {
		t.Error("ai_generation:Execute should authorize query generation")
	}
	if grantedWrite(runner, authzAcctA, moduleAiGeneration) {
		t.Error("ai_generation:Execute must NOT authorize a write")
	}

	// Read-only: neither write nor run.
	reader := authzContext(t, `{
		"TenantId":"t1","UserId":"u3","Roles":[],
		"AccountIds":["`+authzAcctA+`"],
		"CustomPermissions":{"ai_conversations:Read":true}}`)
	if !granted(reader, authzAcctA, moduleAiConversations, "Read", "Write") {
		t.Error("ai_conversations:Read should authorize a conversation read")
	}
	if grantedWrite(reader, authzAcctA, moduleAiConversations) || grantedRun(reader, authzAcctA, moduleAiConversations) {
		t.Error("ai_conversations:Read must NOT authorize write or run")
	}

	// Account-scoped grant applies only where it is bound.
	scoped := authzContext(t, `{
		"TenantId":"t1","UserId":"u4","Roles":[],
		"AccountIds":["`+authzAcctA+`","`+authzAcctB+`"],
		"ScopedCustomPermissions":{"`+authzAcctA+`":{"ai_tools:Write":true}}}`)
	if !grantedWrite(scoped, authzAcctA, moduleAiTools) {
		t.Error("account-scoped grant should authorize its own account")
	}
	if grantedWrite(scoped, authzAcctB, moduleAiTools) {
		t.Error("account-scoped grant must not leak to another account")
	}

	// No grants: every helper is false, so each call site collapses to the
	// built-in HasAccountAccess check it always had.
	plain := authzContext(t, `{"TenantId":"t1","UserId":"u5","Roles":["account_admin"],
		"AccountIds":["`+authzAcctA+`"]}`)
	for _, module := range []string{moduleAiKbs, moduleAiAgents, moduleAiTools,
		moduleAiGuardrails, moduleAiMemory, moduleAiMisc, moduleAiRca, moduleAiGeneration, moduleAiConversations} {
		if granted(plain, authzAcctA, module, "Read", "Write", "Execute") {
			t.Errorf("a user with no custom grants must get nothing from %s", module)
		}
	}
}

// CanRunAI replaced the queued-dispatch check (read access or an ai_misc run
// grant); it must agree with that check for every kind of caller.
func TestCanRunAIMatchesReadOrAiMiscRun(t *testing.T) {
	callers := map[string]string{
		"tenant admin":     `{"TenantId":"t1","UserId":"u1","Roles":["tenant_admin"],"AccountIds":["` + authzAcctA + `"]}`,
		"read admin":       `{"TenantId":"t1","UserId":"u2","Roles":["tenant_admin_readonly"],"AccountIds":["` + authzAcctA + `"]}`,
		"ai_misc runner":   `{"TenantId":"t1","UserId":"u3","Roles":[],"AccountIds":["` + authzAcctA + `"],"CustomPermissions":{"ai_misc:Execute":true}}`,
		"ai_misc writer":   `{"TenantId":"t1","UserId":"u4","Roles":[],"AccountIds":["` + authzAcctA + `"],"CustomPermissions":{"ai_misc:Write":true}}`,
		"kb writer only":   `{"TenantId":"t1","UserId":"u5","Roles":[],"AccountIds":["` + authzAcctA + `"],"CustomPermissions":{"ai_kbs:Write":true}}`,
		"no roles, no acc": `{"TenantId":"t1","UserId":"u6","Roles":[],"AccountIds":[]}`,
	}
	for name, wire := range callers {
		sc := authzContext(t, wire)
		for _, acct := range []string{authzAcctA, authzForeign} {
			want := sc.HasAccountAccess(acct, security.SecurityAccessTypeRead) || grantedRun(sc, acct, moduleAiMisc)
			if got := sc.CanRunAI(acct); got != want {
				t.Errorf("%s on %s: CanRunAI = %v, read-or-ai_misc-run = %v", name, acct, got, want)
			}
		}
	}
	if !authzContext(t, callers["ai_misc runner"]).CanRunAI(authzAcctA) {
		t.Error("an ai_misc:Execute grant should allow running Nubi")
	}
	if authzContext(t, callers["kb writer only"]).CanRunAI(authzAcctA) {
		t.Error("an ai_kbs grant alone must not allow running Nubi")
	}
}

// Write and Execute are separate rights: running (sync a knowledge base, start
// Nubi) needs the module's Execute grant, and Write alone does not give it.
func TestRunNeedsExecuteNotWrite(t *testing.T) {
	runner := authzContext(t, `{"TenantId":"t1","UserId":"u1","Roles":[],"AccountIds":["`+authzAcctA+`"],
		"CustomPermissions":{"ai_kbs:Execute":true,"ai_misc:Execute":true}}`)
	writer := authzContext(t, `{"TenantId":"t1","UserId":"u2","Roles":[],"AccountIds":["`+authzAcctA+`"],
		"CustomPermissions":{"ai_kbs:Write":true,"ai_misc:Write":true}}`)
	if !grantedRun(runner, authzAcctA, moduleAiKbs) || !runner.CanRunAI(authzAcctA) {
		t.Error("an Execute grant should allow running")
	}
	if grantedRun(writer, authzAcctA, moduleAiKbs) || writer.CanRunAI(authzAcctA) {
		t.Error("a Write grant alone must not allow running")
	}
}

func init() {
	for name, wire := range map[string]string{
		"account_admin_readonly_b": grantsWire([]string{security.AUTH_ACCOUNT_READ_ADMIN_ROLE},
			`"ScopedEntityIds":{"account_admin_readonly":["`+authzAcctB+`"]}`),
		"misc_read_b":    grantsWire(nil, `"ScopedCustomPermissions":{"`+authzAcctB+`":{"ai_misc:Read":true}}`),
		"misc_write_b":   grantsWire(nil, `"ScopedCustomPermissions":{"`+authzAcctB+`":{"ai_misc:Write":true}}`),
		"misc_execute_b": grantsWire(nil, `"ScopedCustomPermissions":{"`+authzAcctB+`":{"ai_misc:Execute":true}}`),
		"misc_execute_a": grantsWire(nil, `"ScopedCustomPermissions":{"`+authzAcctA+`":{"ai_misc:Execute":true}}`),
	} {
		grantsCallers[name] = wire
	}
}

// noConversationDao knows no conversation, so /chat starts a new one.
type noConversationDao struct{ core.IConversationDao }

func (noConversationDao) GetConversation(string) (core.Conversation, error) {
	return core.Conversation{}, sql.ErrNoRows
}

func (noConversationDao) GetConversationBySession(string, string) (core.Conversation, error) {
	return core.Conversation{}, nil
}

func (noConversationDao) LoadConversationMessages(string, string, string, core.MessageType, int) ([]map[string]string, error) {
	return nil, nil
}

// /v1/completions/chat serves ai_execute_investigation and
// ai_get_followup_response, both ai_misc Execute. Starting an investigation, or
// answering its follow-up (which resumes the run), takes read access to the
// account or an ai_misc Execute grant there, as the queued dispatch does
// (CanRunAI); a Read or Write grant alone does neither. The check is the
// endpoint's, so a call naming no action, or the "chat" the internal callers
// send, gets it too.
func TestChatInvestigationNeedsRunAccess(t *testing.T) {
	tracer, meter := tracenoop.NewTracerProvider().Tracer("test"), metricnoop.NewMeterProvider().Meter("test")
	r := grantsServer(t, func(r *gin.Engine) { handleCompletionApis(r, tracer, meter) })
	prev := core.PeekConversationDao()
	core.SetConversationDao(noConversationDao{})
	t.Cleanup(func() { core.SetConversationDao(prev) })

	// The malformed message_id stops an admitted call with a 400 right after the
	// access checks, before any agent runs.
	request := map[string]any{"account_id": authzAcctB, "query": "why is checkout failing?", "message_id": "not-a-uuid"}
	for _, action := range []string{"ai_execute_investigation", "ai_get_followup_response", "chat", ""} {
		t.Run("action "+action, func(t *testing.T) {
			runGrantActionCases(t, r, "/v1/completions/chat", action, request, []grantCase{
				{"tenant_admin", true},
				{"account_admin_b", true},
				{"account_admin_readonly_b", true},
				{"misc_execute", true},
				{"misc_execute_b", true},
				{"misc_read", false},
				{"misc_write", false},
				{"misc_read_b", false},
				{"misc_write_b", false},
				{"misc_execute_a", false},
				{"account_admin_a", false},
				{"no_role", false},
			})
		})
	}
}

// boundGrantModules are the modules the bound-grant callers below hold grants
// of: "bound:<module>:<class>@a" holds module:class bound to authzAcctA, "@b" to
// authzAcctB.
var boundGrantModules = []string{moduleAiAgents, moduleAiConversations, moduleAiGeneration, moduleAiKbs,
	moduleAiMemory, moduleAiMisc, moduleAiModels, moduleAiRca, moduleAiTools}

func boundCaller(module, class, account string) string {
	suffix := "@a"
	if account == authzAcctB {
		suffix = "@b"
	}
	return "bound:" + module + ":" + class + suffix
}

func init() {
	for _, module := range boundGrantModules {
		for _, class := range []string{"Read", "Write", "Execute"} {
			for _, account := range []string{authzAcctA, authzAcctB} {
				grantsCallers[boundCaller(module, class, account)] = grantsWire(nil,
					`"ScopedCustomPermissions":{"`+account+`":{"`+module+`:`+class+`":true}}`)
			}
		}
	}
}

// handlerBoundGrantCase is an account_enforced action whose handler checks the
// account the request names (account B) with a bound-grant-aware check.
type handlerBoundGrantCase struct {
	path    string
	module  string
	class   string
	request map[string]any
}

var (
	boundConversation = uuid.MustParse("6196ea8e-bee1-4361-9329-0a1b2c3d4e5f")
	boundMessage      = uuid.MustParse("7196ea8e-bee1-4361-9329-0a1b2c3d4e5f")
	boundEvent        = uuid.MustParse("8196ea8e-bee1-4361-9329-0a1b2c3d4e5f")
	boundAgent        = uuid.MustParse("9196ea8e-bee1-4361-9329-0a1b2c3d4e5f")
)

// handlerBoundGrantCases: each request names account B. Whatever the handler
// runs after its account check fails (no database, boundGrantDao, a failing
// memory store), so an admitted call ends in an error that is not a 403 and no
// agent runs.
var handlerBoundGrantCases = map[string]handlerBoundGrantCase{
	"ai_list_memory": {"/v1/memory", moduleAiMemory, "Read", map[string]any{"account_id": authzAcctB}},
	"ai_delete_memory": {"/v1/memory", moduleAiMemory, "Write",
		map[string]any{"account_id": authzAcctB, "id": "m-1"}},
	"ai_list_agents": {"/v1/agents", moduleAiAgents, "Read", map[string]any{"account_id": authzAcctB}},
	"ai_update_agent_extension": {"/v1/agents", moduleAiAgents, "Write",
		map[string]any{"account_id": authzAcctB, "agent": map[string]any{"agent_name": "k8s_orchestrator"}}},
	"ai_list_tools": {"/v1/tools", moduleAiTools, "Read", map[string]any{"account_id": authzAcctB}},
	"ai_list_kb_retrieval": {"/v1/knowledgebases", moduleAiKbs, "Read",
		map[string]any{"account_id": authzAcctB, "query": "disk pressure"}},
	// The service reads an uploaded document's source before its own check, so
	// the handler's check is the one that refuses.
	"ai_get_kb_document_source": {"/v1/knowledgebases", moduleAiKbs, "Read",
		map[string]any{"account_id": authzAcctB, "kb_id": "kb-1", "content_hash": "h-1"}},
	"ai_get_kb_document_plan": {"/v1/knowledgebases", moduleAiKbs, "Read",
		map[string]any{"account_id": authzAcctB, "kb_id": "kb-1", "document_id": "d-1"}},
	"ai_list_sop_reviews": {"/v1/knowledgebases", moduleAiKbs, "Read",
		map[string]any{"account_id": authzAcctB}},
	"ai_delete_conversation_queued_message": {"/v1/completions/queued_message_delete", moduleAiConversations, "Write",
		map[string]any{"account_id": authzAcctB, "message_id": boundMessage.String()}},
	"ai_update_conversation_queued_message": {"/v1/completions/queued_message_update", moduleAiConversations, "Write",
		map[string]any{"account_id": authzAcctB, "message_id": boundMessage.String(), "message": "and now?"}},
	"ai_list_conversation_suggestions": {"/v1/completions/chat_suggestions", moduleAiConversations, "Read",
		map[string]any{"account_id": authzAcctB, "conversation_id": boundConversation.String(), "message_id": boundMessage.String()}},
	"ai_list_references": {"/v1/conversations/ai_list_references", moduleAiConversations, "Read",
		map[string]any{"account_id": authzAcctB, "conversation_id": boundConversation.String()}},
	"ai_execute_investigation": {"/v1/completions/chat", moduleAiMisc, "Execute",
		map[string]any{"account_id": authzAcctB, "query": "why is checkout failing?", "conversation_id": boundConversation.String()}},
	"ai_get_followup_response": {"/v1/completions/chat", moduleAiMisc, "Execute",
		map[string]any{"account_id": authzAcctB, "query": "yes, apply it", "conversation_id": boundConversation.String(),
			"agent_id": boundAgent.String()}},
	"ai_execute_queued_message": {"/v1/completions/queued_message_force", moduleAiMisc, "Execute",
		map[string]any{"account_id": authzAcctB, "conversation_id": boundConversation.String(), "message_id": boundMessage.String()}},
	"ai_cancel_investigation": {"/v1/completions/chat_stop", moduleAiMisc, "Execute",
		map[string]any{"account_id": authzAcctB, "conversation_id": boundConversation.String()}},
	"ai_generate_log_query": {"/v1/completions/log-query", moduleAiGeneration, "Execute",
		map[string]any{"account_id": authzAcctB, "query": "errors of checkout", "conversation_id": boundConversation.String()}},
	"ai_generate_metrics_query": {"/v1/completions/metrics-query", moduleAiGeneration, "Execute",
		map[string]any{"account_id": authzAcctB, "query": "p99 of checkout", "conversation_id": boundConversation.String()}},
	"ai_generate_workflow": {"/v1/completions/workflow-generate", moduleAiGeneration, "Execute",
		map[string]any{"account_id": authzAcctB, "query": "restart checkout nightly", "conversation_id": boundConversation.String()}},
	"ai_generate_dashboard": {"/v1/completions/dashboard-generate", moduleAiGeneration, "Execute",
		map[string]any{"account_id": authzAcctB, "query": "checkout latency"}},
	"ai_get_recommendation": {"/v1/analyze/event", moduleAiGeneration, "Read",
		map[string]any{"account_id": authzAcctB, "event_id": boundEvent.String()}},
	"ai_get_rca": {"/v1/analyze/event/rca", moduleAiRca, "Read",
		map[string]any{"account_id": authzAcctB, "event_id": boundEvent.String()}},
	"ai_get_rcaformat": {"/v1/analyze/event/rca/format_get", moduleAiRca, "Read", map[string]any{"account_id": authzAcctB}},
	"ai_upsert_rcaformat": {"/v1/analyze/event/rca/format_save", moduleAiRca, "Write",
		map[string]any{"account_id": authzAcctB, "format": "## Root cause"}},
	"ai_remediation_generate": {"/v1/analyze/remediation/generate", moduleAiMisc, "Execute",
		map[string]any{"account_id": authzAcctB, "event_id": boundEvent.String()}},
	"ai_remediation_get": {"/v1/analyze/remediation/get", moduleAiMisc, "Read",
		map[string]any{"account_id": authzAcctB, "event_id": boundEvent.String()}},
	"ai_generate_remediation_plan": {"/v1/analyze/remediation/plan", moduleAiMisc, "Execute",
		map[string]any{"account_id": authzAcctB, "event_id": boundEvent.String(), "mode": "plan"}},
	"ai_list_models": {"/v1/conversations/ai_list_models", moduleAiModels, "Read", map[string]any{"account_id": authzAcctB}},
	"ai_get_model_config": {"/v1/conversations/ai_get_model_config", moduleAiModels, "Read",
		map[string]any{"account_id": authzAcctB, "conversation_id": boundConversation.String()}},
}

// crossResourceRefusals: the actions whose handler compares the account of the
// resource it loads (boundGrantDao keeps every conversation on account B) with
// the account the request names. A grant bound to A, naming account A and B's
// conversation, gets this status. The other resource-keyed actions bind the
// resource to the account in SQL (WHERE id AND account_id); see impl notes.
var crossResourceRefusals = map[string]int{
	"ai_execute_investigation":  403,
	"ai_get_followup_response":  403,
	"ai_execute_queued_message": 403,
	"ai_generate_workflow":      403,
	"ai_get_model_config":       404,
}

// boundGrantTests names, for each account-enforced or account-agnostic action
// security.BoundGrantOwners gives to this package and not in
// handlerBoundGrantCases, its bound-grant test.
var boundGrantTests = map[string]func(*testing.T){
	"ai_cancel_watch":                 TestCancelWatchChecksTheWatchAccount,
	"ai_list_watches_by_conversation": TestListWatchesByConversationKeepsReadableAccounts,
	"ai_get_agent_defaults":           TestAccountAgnosticHandlersAdmitABoundGrant,
	"ai_get_kb_limits":                TestAccountAgnosticHandlersAdmitABoundGrant,
}

// errVisibilityReached stops a call let past the account check at its
// conversation visibility check.
var errVisibilityReached = errors.New("visibility check reached")

// boundGrantDao serves conversation boundConversation on account B and fails
// what a handler does with it after the account check.
type boundGrantDao struct{ core.IConversationDao }

func (boundGrantDao) GetConversation(id string) (core.Conversation, error) {
	return core.Conversation{ID: uuid.MustParse(id), AccountID: uuid.MustParse(authzAcctB), SessionID: "s-" + id,
		Status: core.ConversationStatusCompleted}, nil
}

func (boundGrantDao) GetConversationBySession(string, string) (core.Conversation, error) {
	return core.Conversation{}, nil
}

func (boundGrantDao) LoadConversationMessages(string, string, string, core.MessageType, int) ([]map[string]string, error) {
	return nil, nil
}

func (boundGrantDao) GetConversationMessage(string, string, string) (core.ConversationMessage, error) {
	stored := `[{"message":"what changed?"}]`
	return core.ConversationMessage{Status: core.ConversationStatusCompleted, Suggestions: &stored}, nil
}

func (boundGrantDao) IsConversationVisible(string, *core.ConversationVisibility) (bool, error) {
	return false, errVisibilityReached
}

func (boundGrantDao) DeleteQueuedMessage(string, string, string, bool) error {
	return core.ErrQueuedMessageNotFoundOrLocked
}

func (boundGrantDao) UpdateQueuedMessage(string, string, string, string, bool) error {
	return core.ErrQueuedMessageNotFoundOrLocked
}

func (boundGrantDao) ListAgentReferences(string, string, []string, string, int) ([]core.ConversationReference, error) {
	return nil, errVisibilityReached
}

func (boundGrantDao) GetLatestMessageConfig(string) (string, error) { return "", nil }

// SaveConversation fails, so a run a handler starts ends before its agent does.
func (boundGrantDao) SaveConversation(string, string, string, string, string, string, string, core.ConversationStatus,
	core.ConversationSource, string, string, *llmruntime.ConversationTierOverrides, string, *core.RunProfile) (uuid.UUID, error) {
	return uuid.Nil, errors.New("no conversation store in this test")
}

func (boundGrantDao) MarkMessageFailedOnPanic(context.Context, string, string, string) error {
	return nil
}

// failingMemoryStore fails the legacy memory reads and deletes.
type failingMemoryStore struct{ memory.Store }

func (failingMemoryStore) ListLongTermMemories(string, string, []string, string, string, int, int) ([]memory.LongTermMemory, error) {
	return nil, errors.New("no store in this test")
}

func (failingMemoryStore) DeleteLongTermMemory(string, string) error {
	return errors.New("no store in this test")
}

// boundGrantServer serves every llm-server handler of the bound-grant table.
func boundGrantServer(t *testing.T) *gin.Engine {
	t.Helper()
	tracer, meter := tracenoop.NewTracerProvider().Tracer("test"), metricnoop.NewMeterProvider().Meter("test")
	r := grantsServer(t, func(r *gin.Engine) {
		handleCompletionApis(r, tracer, meter)
		handleConversationApis(r, tracer, meter)
		handleAnalysisApis(r, tracer, meter)
		handleAgentsApis(r, tracer, meter)
		handleToolsApis(r, tracer, meter)
		handleMemoryApis(r, tracer, meter)
		handleKnowledgebaseApis(r, tracer, meter)
		handleWatchesApi(r, tracer, meter)
	})
	prevFlag := config.Config.FeatureConversationTargetVisibilityEnabled
	config.Config.FeatureConversationTargetVisibilityEnabled = true
	prevDao := core.PeekConversationDao()
	core.SetConversationDao(boundGrantDao{})
	prevStore := memory.SetStore(failingMemoryStore{})
	t.Cleanup(func() {
		config.Config.FeatureConversationTargetVisibilityEnabled = prevFlag
		core.SetConversationDao(prevDao)
		memory.SetStore(prevStore)
	})
	return r
}

// Each table action's handler checks the account the request names against the
// caller's grant of the action's module and class: the grant bound to that
// account gets past the check, the same grant bound to another account,
// another module's grant there, the module's Read grant for a write or a run,
// and no grant are refused (403).
func TestAccountEnforcedHandlersCheckTheBoundAccount(t *testing.T) {
	raw, err := os.ReadFile("../security/action_keys.json")
	require.NoError(t, err)
	var keys map[string]string
	require.NoError(t, json.Unmarshal(raw, &keys))
	r := boundGrantServer(t)
	for action, tc := range handlerBoundGrantCases {
		t.Run(action, func(t *testing.T) {
			require.Equal(t, keys[action], tc.module+":"+tc.class, "the case's grant is not the action's key")
			other := moduleAiMisc
			if tc.module == moduleAiMisc {
				other = moduleAiConversations
			}
			code := grantsCall(t, r, tc.path, action, boundCaller(tc.module, tc.class, authzAcctB), tc.request)
			assert.NotEqual(t, 403, code, "a %s:%s grant bound to the account is refused", tc.module, tc.class)
			refusals := []string{
				boundCaller(tc.module, tc.class, authzAcctA),
				boundCaller(other, tc.class, authzAcctB),
				"no_role",
			}
			if tc.class != "Read" {
				// A write or a run is not reached with the module's Read grant.
				refusals = append(refusals, boundCaller(tc.module, "Read", authzAcctB))
			}
			for _, refused := range refusals {
				assert.Equal(t, 403, grantsCall(t, r, tc.path, action, refused, tc.request), "%s is not refused", refused)
			}
			if want, ok := crossResourceRefusals[action]; ok {
				onA := map[string]any{}
				for k, v := range tc.request {
					onA[k] = v
				}
				onA["account_id"] = authzAcctA
				assert.Equal(t, want, grantsCall(t, r, tc.path, action, boundCaller(tc.module, tc.class, authzAcctA), onA),
					"a grant bound to A reaches B's resource by naming account A")
			}
		})
	}
	for action := range crossResourceRefusals {
		assert.Contains(t, handlerBoundGrantCases, action)
	}
}

// ai_get_agent_defaults (the server's agent limits) and ai_get_kb_limits (the
// knowledge-base size caps) read no account's data: a grant bound to any one
// account reads them.
func TestAccountAgnosticHandlersAdmitABoundGrant(t *testing.T) {
	r := boundGrantServer(t)
	for action, tc := range map[string]struct{ path, module string }{
		"ai_get_agent_defaults": {"/v1/agents", moduleAiAgents},
		"ai_get_kb_limits":      {"/v1/knowledgebases", moduleAiKbs},
	} {
		t.Run(action, func(t *testing.T) {
			assert.Equal(t, 200, grantsCall(t, r, tc.path, action, boundCaller(tc.module, "Read", authzAcctA), map[string]any{}))
		})
	}
}

// boundGrantWatches serves watches of account B from a mocked watch store.
func boundGrantWatches(t *testing.T) sqlmock.Sqlmock {
	t.Helper()
	rawDB, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	manager := watch.NewManagerForTesting(sqlx.NewDb(rawDB, "postgresql"))
	prev := SetWatchManagerFactory(func() *watch.Manager { return manager })
	t.Cleanup(func() { SetWatchManagerFactory(prev) })
	return mock
}

func watchRowOnB(id uuid.UUID) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"id", "conversation_id", "account_id", "tenant_id", "status"}).
		AddRow(id.String(), boundConversation.String(), authzAcctB, grantsTenant, "ACTIVE")
}

// ai_cancel_watch loads the watch and checks its account: an ai_misc Execute
// grant bound to the watch's account gets past the check (here to the cancel
// the mock does not expect), one bound to another account is refused.
func TestCancelWatchChecksTheWatchAccount(t *testing.T) {
	r := boundGrantServer(t)
	config.Config.FeatureConversationTargetVisibilityEnabled = false
	watchId := uuid.New()
	for _, tc := range []struct {
		caller string
		allow  bool
	}{
		{boundCaller(moduleAiMisc, "Execute", authzAcctB), true},
		{boundCaller(moduleAiMisc, "Execute", authzAcctA), false},
		{boundCaller(moduleAiMisc, "Read", authzAcctB), false},
		{boundCaller(moduleAiConversations, "Execute", authzAcctB), false},
		{"no_role", false},
	} {
		t.Run(tc.caller, func(t *testing.T) {
			mock := boundGrantWatches(t)
			mock.ExpectQuery(`FROM llm_watch_tasks`).WillReturnRows(watchRowOnB(watchId))
			code := grantsCall(t, r, "/v1/watches/cancel", "ai_cancel_watch", tc.caller, map[string]any{"watch_id": watchId.String()})
			assert.Equal(t, !tc.allow, code == 403, "got %d", code)
		})
	}
}

// ai_list_watches_by_conversation reads the conversation's watches of the
// tenant and keeps those of the accounts the caller reads: an ai_conversations
// grant bound to the watch's account lists it, one bound to another account
// lists nothing.
func TestListWatchesByConversationKeepsReadableAccounts(t *testing.T) {
	r := boundGrantServer(t)
	config.Config.FeatureConversationTargetVisibilityEnabled = false
	watchId := uuid.New()
	for _, tc := range []struct {
		caller string
		listed bool
	}{
		{boundCaller(moduleAiConversations, "Read", authzAcctB), true},
		{boundCaller(moduleAiConversations, "Read", authzAcctA), false},
		{boundCaller(moduleAiMisc, "Read", authzAcctB), false},
		{"no_role", false},
	} {
		t.Run(tc.caller, func(t *testing.T) {
			mock := boundGrantWatches(t)
			mock.ExpectQuery(`FROM llm_watch_tasks`).WillReturnRows(watchRowOnB(watchId))
			w := visibilityPost(t, r, "/v1/watches/list-by-conversation", tc.caller, map[string]any{"conversation_id": boundConversation.String()})
			require.Equal(t, 200, w.Code)
			assert.Equal(t, tc.listed, strings.Contains(w.Body.String(), watchId.String()), w.Body.String())
		})
	}
}

// The gateway admits an account-bound grant for a custom-handler action only
// when actions.yaml flags it `account_enforced` (the handler checks every
// account it touches) or `account_agnostic` (it touches none);
// security.BoundGrantOwners names the package whose test pins each llm-server
// one. Every action owned here must be a handler table case or name its test,
// and each of those tests runs here.
func TestBoundGrantActionsNameATest(t *testing.T) {
	tests := map[string]func(*testing.T){}
	for action := range handlerBoundGrantCases {
		require.NotContains(t, boundGrantTests, action, "%s is in both the handler table and boundGrantTests", action)
		tests[action] = TestAccountEnforcedHandlersCheckTheBoundAccount
	}
	for action, test := range boundGrantTests {
		tests[action] = test
	}
	boundgranttest.Run(t, "api", tests)
}

// Each handler checks a grant of the module constant it names, which must be the
// module the gateway classifies the action under (action_keys.json). A constant
// no action is classified under would check a grant nobody can be given.
func TestModuleConstantsAreClassifiedModules(t *testing.T) {
	raw, err := os.ReadFile("../security/action_keys.json")
	require.NoError(t, err)
	var keys map[string]string
	require.NoError(t, json.Unmarshal(raw, &keys))
	classified := map[string]bool{}
	for _, key := range keys {
		classified[strings.SplitN(key, ":", 2)[0]] = true
	}

	file, err := parser.ParseFile(token.NewFileSet(), "authz.go", nil, 0)
	require.NoError(t, err)
	found := 0
	ast.Inspect(file, func(n ast.Node) bool {
		spec, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range spec.Names {
			if !strings.HasPrefix(name.Name, "module") || i >= len(spec.Values) {
				continue
			}
			lit, ok := spec.Values[i].(*ast.BasicLit)
			require.True(t, ok, "%s is not a string literal", name.Name)
			module, err := strconv.Unquote(lit.Value)
			require.NoError(t, err)
			found++
			assert.True(t, classified[module], "%s = %q is not a module of any action in action_keys.json", name.Name, module)
		}
		return true
	})
	assert.NotZero(t, found, "no module constants found in authz.go")
}

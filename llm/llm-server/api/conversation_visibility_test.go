package api

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/watch"
	"nudgebee/llm/workspace"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metricnoop "go.opentelemetry.io/otel/metric/noop"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

var (
	hiddenConversation = uuid.MustParse("3196ea8e-bee1-4361-9329-0a1b2c3d4e5f")
	shownConversation  = uuid.MustParse("4296ea8e-bee1-4361-9329-0a1b2c3d4e5f")
)

// visibilityDao knows two conversations in account A and hides hiddenConversation.
type visibilityDao struct {
	core.IConversationDao
	checks   int
	listVis  *core.ConversationVisibility
	listCall bool
}

func (d *visibilityDao) IsConversationVisible(id string, _ *core.ConversationVisibility) (bool, error) {
	d.checks++
	return id != hiddenConversation.String(), nil
}

func (d *visibilityDao) GetConversation(id string) (core.Conversation, error) {
	return core.Conversation{ID: uuid.MustParse(id), AccountID: uuid.MustParse(authzAcctA), SessionID: "s-" + id, Status: core.ConversationStatusCompleted}, nil
}

func (d *visibilityDao) GetConversationBySession(string, sessionId string) (core.Conversation, error) {
	if sessionId == "hidden-session" {
		return core.Conversation{ID: hiddenConversation}, nil
	}
	return core.Conversation{}, nil
}

func (d *visibilityDao) GetConversationWithMessages(id, _ string) (*core.ConversationWithMessages, error) {
	if id != hiddenConversation.String() && id != shownConversation.String() {
		return nil, core.ErrConversationNotFound
	}
	return &core.ConversationWithMessages{Conversation: core.Conversation{ID: uuid.MustParse(id)}}, nil
}

func (d *visibilityDao) ListConversations(_, _, _, _ string, _, _ int, vis *core.ConversationVisibility) ([]core.Conversation, error) {
	d.listCall, d.listVis = true, vis
	return []core.Conversation{}, nil
}

func visibilityServer(t *testing.T, flag bool) (*gin.Engine, *visibilityDao) {
	t.Helper()
	tracer, meter := tracenoop.NewTracerProvider().Tracer("test"), metricnoop.NewMeterProvider().Meter("test")
	r := grantsServer(t, func(r *gin.Engine) {
		handleCompletionApis(r, tracer, meter)
		handleConversationApis(r, tracer, meter)
		handleWatchesApi(r, tracer, meter)
		handleWorkspaceApis(r, tracer, meter)
	})
	config.Config.FeatureConversationTargetVisibilityEnabled = flag
	dao := &visibilityDao{}
	core.SetConversationDao(dao)
	t.Cleanup(func() { core.SetConversationDao(nil) })
	return r, dao
}

func visibilityPost(t *testing.T, r *gin.Engine, path, caller string, request map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	body, err := json.Marshal(map[string]any{"action": map[string]any{"name": "ai_list_workspace_files"}, "input": map[string]any{"request": request}})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-tenant-id", grantsTenant)
	req.Header.Set("x-user-id", caller)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func chatGet(t *testing.T, r *gin.Engine, caller string, id any) *httptest.ResponseRecorder {
	t.Helper()
	return visibilityPost(t, r, "/v1/completions/chat_get", caller, map[string]any{"account_id": authzAcctA, "conversation_id": id})
}

func TestChatGet_Visibility(t *testing.T) {
	t.Run("flag off serves it without a check", func(t *testing.T) {
		r, dao := visibilityServer(t, false)
		assert.Equal(t, 200, chatGet(t, r, "account_admin_a", hiddenConversation.String()).Code)
		assert.Zero(t, dao.checks)
	})
	t.Run("a tenant-wide reader is unaffected", func(t *testing.T) {
		r, dao := visibilityServer(t, true)
		assert.Equal(t, 200, chatGet(t, r, "tenant_admin", hiddenConversation.String()).Code)
		assert.Zero(t, dao.checks)
	})
	t.Run("a visible conversation is served", func(t *testing.T) {
		r, _ := visibilityServer(t, true)
		assert.Equal(t, 200, chatGet(t, r, "account_admin_a", shownConversation.String()).Code)
	})
	t.Run("a hidden conversation answers exactly like a wrong id", func(t *testing.T) {
		r, _ := visibilityServer(t, true)
		hidden := chatGet(t, r, "account_admin_a", hiddenConversation.String())
		wrong := chatGet(t, r, "account_admin_a", uuid.NewString())
		assert.Equal(t, http.StatusNotFound, hidden.Code)
		assert.Equal(t, wrong.Code, hidden.Code)
		assert.JSONEq(t, wrong.Body.String(), hidden.Body.String())
	})
}

func TestConversationLists_PassTheReadersVisibility(t *testing.T) {
	for _, path := range []string{"/v1/completions/chat_list", "/v1/conversations/ai_list_conversations"} {
		t.Run(path, func(t *testing.T) {
			request := map[string]any{"account_id": authzAcctA}

			r, dao := visibilityServer(t, true)
			require.Equal(t, 200, visibilityPost(t, r, path, "account_admin_a", request).Code)
			assert.NotNil(t, dao.listVis)

			require.Equal(t, 200, visibilityPost(t, r, path, "tenant_admin", request).Code)
			assert.Nil(t, dao.listVis)

			r, dao = visibilityServer(t, false)
			require.Equal(t, 200, visibilityPost(t, r, path, "account_admin_a", request).Code)
			assert.True(t, dao.listCall)
			assert.Nil(t, dao.listVis)
		})
	}
}

func TestChat_FollowUpOnAHiddenConversationIsRefused(t *testing.T) {
	r, _ := visibilityServer(t, true)
	w := visibilityPost(t, r, "/v1/completions/chat", "account_admin_a", map[string]any{
		"account_id": authzAcctA, "conversation_id": hiddenConversation.String(), "query": "and now?",
	})
	assert.Equal(t, http.StatusForbidden, w.Code)
	assert.Contains(t, w.Body.String(), errorUserAccessMessage)
}

func TestChat_FollowUpBySessionOnAHiddenConversationIsRefused(t *testing.T) {
	r, _ := visibilityServer(t, true)
	dao := &sessionHistoryDao{visibilityDao: &visibilityDao{}}
	core.SetConversationDao(dao)
	w := visibilityPost(t, r, "/v1/completions/chat", "account_admin_a", map[string]any{
		"account_id": authzAcctA, "session_id": "hidden-session", "query": "and now?",
	})
	assert.Equal(t, http.StatusForbidden, w.Code)
}

// sessionHistoryDao adds the history preload the session path of /chat makes.
type sessionHistoryDao struct{ *visibilityDao }

func (d *sessionHistoryDao) LoadConversationMessages(string, string, string, core.MessageType, int) ([]map[string]string, error) {
	return nil, nil
}

func TestWatchesByConversation_HiddenListsNone(t *testing.T) {
	r, _ := visibilityServer(t, true)
	prev := SetWatchManagerFactory(func() *watch.Manager {
		t.Fatal("a hidden conversation's watches must not be read")
		return nil
	})
	t.Cleanup(func() { SetWatchManagerFactory(prev) })

	w := visibilityPost(t, r, "/v1/watches/list-by-conversation", "account_admin_a", map[string]any{"conversation_id": hiddenConversation.String()})

	assert.Equal(t, 200, w.Code)
	assert.JSONEq(t, `{"data":{"watches":[]}}`, w.Body.String())
}

// An RPC action without the service token is refused before the conversation is
// looked up, so it can't probe which conversations exist. The gateway's call,
// with the token, is covered below.
func TestWorkspaceFiles_ActionWithoutServiceTokenIsRefused(t *testing.T) {
	r, _ := visibilityServer(t, true)
	w := visibilityPost(t, r, "/api/v1/workspace/files", "account_admin_a", map[string]any{
		"account_id": authzAcctA, "conversation_id": hiddenConversation.String(), "path": "/",
	})
	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

// The gateway calls this route with the action token and the person's headers:
// the token's super-admin context must not stand in for the person.
func TestWorkspaceFiles_GatewayCallIsCheckedAsThePerson(t *testing.T) {
	r, _ := visibilityServer(t, true)
	config.Config.LlmServerToken = "action-token"
	config.Config.LlmServerTokenHeader = "X-ACTION-TOKEN"
	body, err := json.Marshal(map[string]any{"action": map[string]any{"name": "ai_list_workspace_files"}, "input": map[string]any{"request": map[string]any{
		"account_id": authzAcctA, "conversation_id": hiddenConversation.String(), "path": "/",
	}}})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/workspace/files", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-ACTION-TOKEN", "action-token")
	req.Header.Set("x-tenant-id", grantsTenant)
	req.Header.Set("x-user-id", "account_admin_a")
	w := httptest.NewRecorder()

	r.ServeHTTP(w, req)

	assert.Equal(t, http.StatusNotFound, w.Code)
}

// A workspace token may read the files of the conversation it was issued for,
// which is the run holding it, and is checked as its person for any other.
func TestWorkspaceFiles_TokenConversationIsExempt(t *testing.T) {
	r, _ := visibilityServer(t, true)
	config.Config.LlmServerJwtSecret = "test-secret"
	security.SetTenantIdCacheForTest(authzAcctA, grantsTenant)
	stubTenantAccounts(t, authzAcctA)
	var scoped security.SecurityContext
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"`+grantsTenant+`","UserId":"user","AccountIds":["`+authzAcctA+`"],"Roles":["account_admin_readonly"],"ScopedEntityIds":{"account_admin_readonly":["`+authzAcctA+`"]}}`), &scoped))
	person := security.NewRequestContext(context.Background(), &scoped, slog.Default(), nil, nil)
	post := func(tokenConversation string) int {
		token, err := workspace.ExecutionToken(person, authzAcctA, "", tokenConversation, time.Minute)
		require.NoError(t, err)
		body, err := json.Marshal(map[string]any{"account_id": authzAcctA, "conversation_id": hiddenConversation.String(), "path": "/"})
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/workspace/files", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Workspace-Token", token)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		return w.Code
	}

	assert.Equal(t, http.StatusBadRequest, post(hiddenConversation.String()), "past the gate: this request names no action")
	assert.Equal(t, http.StatusNotFound, post(uuid.NewString()), "another conversation's token is checked as its person")
}

func TestRefuseHiddenSession(t *testing.T) {
	_, dao := visibilityServer(t, true)
	sc := eventDigestCaller(t, grantsCallers["account_admin_a"]).GetSecurityContext()
	refused := func(sessionId string) (bool, int) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		return refuseHiddenSession(c, sc, authzAcctA, sessionId), w.Code
	}

	got, code := refused("hidden-session")
	assert.True(t, got)
	assert.Equal(t, http.StatusForbidden, code)

	got, _ = refused("unknown-session")
	assert.False(t, got, "a session with no conversation starts a new one")
	assert.Equal(t, 1, dao.checks)
}

func TestRefuseHiddenReference(t *testing.T) {
	visibilityServer(t, true)
	sc := eventDigestCaller(t, grantsCallers["account_admin_a"]).GetSecurityContext()
	refused := func(conversationId, sessionId string) bool {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		return refuseHiddenReference(c, sc, authzAcctA, conversationId, sessionId)
	}

	assert.False(t, refused("", ""), "a new conversation names nothing to check")
	assert.False(t, refused("", "new-session"))
	assert.False(t, refused(shownConversation.String(), ""))
	assert.True(t, refused(hiddenConversation.String(), ""))
	assert.True(t, refused(hiddenConversation.String(), hiddenConversation.String()), "one id used as both is checked as a conversation")
	assert.True(t, refused("", "hidden-session"))
}

func TestVisibleReferences(t *testing.T) {
	_, _ = visibilityServer(t, true)
	sc := eventDigestCaller(t, grantsCallers["account_admin_a"]).GetSecurityContext()
	refs := []core.ConversationReference{
		{ConversationID: hiddenConversation.String()},
		{ConversationID: shownConversation.String()},
		{ConversationID: hiddenConversation.String()},
	}

	kept, err := visibleReferences(sc, refs)

	require.NoError(t, err)
	require.Len(t, kept, 1)
	assert.Equal(t, shownConversation.String(), kept[0].ConversationID)
}

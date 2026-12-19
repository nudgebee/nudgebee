package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
	"nudgebee/llm/watch"
	"nudgebee/llm/workspace"

	"github.com/DATA-DOG/go-sqlmock"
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

// eventVisibilityDao resolves the sessions of hiddenEventFingerprint to the
// hidden conversation and of shownEventFingerprint to a visible one; any other
// session has no conversation.
type eventVisibilityDao struct {
	*visibilityDao
	sessionLookups int
	sessionErr     error
	terminated     int
}

const (
	hiddenEventFingerprint = "fp-hidden"
	shownEventFingerprint  = "fp-shown"
	visibilityEventId      = "5396ea8e-bee1-4361-9329-0a1b2c3d4e5f"
)

func (d *eventVisibilityDao) GetConversationBySession(_ string, sessionId string) (core.Conversation, error) {
	d.sessionLookups++
	switch {
	case d.sessionErr != nil:
		return core.Conversation{}, d.sessionErr
	case strings.HasSuffix(sessionId, hiddenEventFingerprint):
		return core.Conversation{ID: hiddenConversation}, nil
	case strings.HasSuffix(sessionId, shownEventFingerprint):
		return core.Conversation{ID: shownConversation}, nil
	}
	return core.Conversation{}, nil
}

func (d *eventVisibilityDao) TerminateConversation(*security.RequestContext, string, string) error {
	d.terminated++
	return nil
}

// eventVisibilityServer serves the event reads over mock, with no remediation loop.
func eventVisibilityServer(t *testing.T, flag bool) (*gin.Engine, *eventVisibilityDao, sqlmock.Sqlmock) {
	t.Helper()
	tracer, meter := tracenoop.NewTracerProvider().Tracer("test"), metricnoop.NewMeterProvider().Meter("test")
	r, _ := visibilityServer(t, flag)
	handleAnalysisApis(r, tracer, meter)
	dao := &eventVisibilityDao{visibilityDao: &visibilityDao{}}
	core.SetConversationDao(dao)
	stubLoopOn(t, false)
	db, mock := verdictDB(t)
	mock.MatchExpectationsInOrder(false)
	common.RegisterDatabaseManagerHook(common.Metastore, func() (*common.DatabaseManager, error) {
		return &common.DatabaseManager{Db: db}, nil
	})
	return r, dao, mock
}

// expectVisibilityEvent has the next read of the event find it, or find nothing when
// fingerprint is empty: a wrong id.
func expectVisibilityEvent(mock sqlmock.Sqlmock, fingerprint string) {
	rows := sqlmock.NewRows([]string{"id", "fingerprint", "aggregation_key", "created_at"})
	if fingerprint != "" {
		rows.AddRow(visibilityEventId, fingerprint, "KubePodNotReady", time.Now())
	}
	mock.ExpectQuery(regexp.QuoteMeta(`SELECT id, fingerprint, aggregation_key, created_at FROM events WHERE id = $1`)).WillReturnRows(rows)
}

func eventRead(t *testing.T, r *gin.Engine, path, caller string) *httptest.ResponseRecorder {
	t.Helper()
	return visibilityPost(t, r, path, caller, map[string]any{"account_id": authzAcctA, "event_id": visibilityEventId})
}

func TestChatStop_Visibility(t *testing.T) {
	stop := func(t *testing.T, flag bool, caller string, id uuid.UUID) (*httptest.ResponseRecorder, *eventVisibilityDao) {
		r, dao, _ := eventVisibilityServer(t, flag)
		return visibilityPost(t, r, "/v1/completions/chat_stop", caller, map[string]any{"account_id": authzAcctA, "conversation_id": id.String()}), dao
	}
	t.Run("flag off stops it without a check", func(t *testing.T) {
		w, dao := stop(t, false, "account_admin_a", hiddenConversation)
		assert.Equal(t, 200, w.Code)
		assert.Equal(t, 1, dao.terminated)
		assert.Zero(t, dao.checks)
	})
	t.Run("a tenant-wide reader is unaffected", func(t *testing.T) {
		w, dao := stop(t, true, "tenant_admin", hiddenConversation)
		assert.Equal(t, 200, w.Code)
		assert.Equal(t, 1, dao.terminated)
		assert.Zero(t, dao.checks)
	})
	t.Run("a visible conversation stops", func(t *testing.T) {
		w, dao := stop(t, true, "account_admin_a", shownConversation)
		assert.Equal(t, 200, w.Code)
		assert.Equal(t, 1, dao.terminated)
	})
	t.Run("a hidden conversation is refused like a follow-up, and keeps running", func(t *testing.T) {
		w, dao := stop(t, true, "account_admin_a", hiddenConversation)
		assert.Equal(t, http.StatusForbidden, w.Code)
		assert.Contains(t, w.Body.String(), errorUserAccessMessage)
		assert.Zero(t, dao.terminated)
	})
}

func TestEventRCA_Visibility(t *testing.T) {
	const path = "/v1/analyze/event/rca"
	expectHistory := func(mock sqlmock.Sqlmock) {
		mock.ExpectBegin()
		mock.ExpectQuery("analysis_type='rca_analysis'").WillReturnRows(sqlmock.NewRows([]string{"id", "analysis", "generated_at"}).AddRow("report-1", "the root cause", nil))
		mock.ExpectQuery("analysis_type IN").WillReturnRows(sqlmock.NewRows([]string{"id", "status", "status_reason", "updated_at"}))
		mock.ExpectCommit()
	}
	t.Run("flag off serves it without a check", func(t *testing.T) {
		r, dao, mock := eventVisibilityServer(t, false)
		expectVisibilityEvent(mock, hiddenEventFingerprint)
		expectHistory(mock)
		w := eventRead(t, r, path, "account_admin_a")
		assert.Equal(t, 200, w.Code)
		assert.Contains(t, w.Body.String(), "the root cause")
		assert.Zero(t, dao.sessionLookups)
	})
	t.Run("a tenant-wide reader is unaffected", func(t *testing.T) {
		r, dao, mock := eventVisibilityServer(t, true)
		expectVisibilityEvent(mock, hiddenEventFingerprint)
		expectHistory(mock)
		assert.Contains(t, eventRead(t, r, path, "tenant_admin").Body.String(), "the root cause")
		assert.Zero(t, dao.sessionLookups)
	})
	t.Run("a visible conversation is served", func(t *testing.T) {
		r, _, mock := eventVisibilityServer(t, true)
		expectVisibilityEvent(mock, shownEventFingerprint)
		expectHistory(mock)
		assert.Contains(t, eventRead(t, r, path, "account_admin_a").Body.String(), "the root cause")
	})
	t.Run("an event with no conversation is served", func(t *testing.T) {
		r, _, mock := eventVisibilityServer(t, true)
		expectVisibilityEvent(mock, "fp-other")
		expectHistory(mock)
		assert.Contains(t, eventRead(t, r, path, "account_admin_a").Body.String(), "the root cause")
	})
	t.Run("a hidden conversation answers exactly like a wrong id", func(t *testing.T) {
		r, _, mock := eventVisibilityServer(t, true)
		expectVisibilityEvent(mock, hiddenEventFingerprint)
		expectHistory(mock)
		hidden := eventRead(t, r, path, "account_admin_a")
		expectVisibilityEvent(mock, "")
		wrong := eventRead(t, r, path, "account_admin_a")
		assert.Equal(t, http.StatusNotFound, hidden.Code)
		assert.Equal(t, wrong.Code, hidden.Code)
		assert.JSONEq(t, wrong.Body.String(), hidden.Body.String())
	})
}

func TestRCASessions(t *testing.T) {
	assert.Equal(t, []string{"event-fp", "event-rca-fp", "event-rca-version-r1", "event-rca-version-a1"},
		rcaSessions("fp", []events.RCAReportVersion{{ID: "r1"}}, &events.RCAAttempt{ID: "a1"}))
}

// The investigation read also starts a run; past the visibility check these
// requests end at the mock database, which is not the wrong-id answer.
func TestEventInvestigation_Visibility(t *testing.T) {
	const path = "/v1/analyze/event"
	t.Run("flag off runs no check", func(t *testing.T) {
		r, dao, mock := eventVisibilityServer(t, false)
		expectVisibilityEvent(mock, hiddenEventFingerprint)
		assert.NotEqual(t, http.StatusNotFound, eventRead(t, r, path, "account_admin_a").Code)
		assert.Zero(t, dao.sessionLookups)
	})
	t.Run("a tenant-wide reader is unaffected", func(t *testing.T) {
		r, dao, mock := eventVisibilityServer(t, true)
		expectVisibilityEvent(mock, hiddenEventFingerprint)
		assert.NotEqual(t, http.StatusNotFound, eventRead(t, r, path, "tenant_admin").Code)
		assert.Zero(t, dao.sessionLookups)
	})
	t.Run("a visible conversation passes", func(t *testing.T) {
		r, dao, mock := eventVisibilityServer(t, true)
		expectVisibilityEvent(mock, shownEventFingerprint)
		assert.NotEqual(t, http.StatusNotFound, eventRead(t, r, path, "account_admin_a").Code)
		assert.Equal(t, 1, dao.checks)
	})
	t.Run("a hidden conversation answers exactly like a wrong id", func(t *testing.T) {
		r, _, mock := eventVisibilityServer(t, true)
		expectVisibilityEvent(mock, hiddenEventFingerprint)
		hidden := eventRead(t, r, path, "account_admin_a")
		expectVisibilityEvent(mock, "")
		wrong := eventRead(t, r, path, "account_admin_a")
		assert.Equal(t, http.StatusNotFound, hidden.Code)
		assert.JSONEq(t, wrong.Body.String(), hidden.Body.String())
	})
}

func TestRemediationGet_Visibility(t *testing.T) {
	const path = "/v1/analyze/remediation/get"
	expectPlan := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery("event_analysis_mapping").WillReturnRows(sqlmock.NewRows([]string{"analysis_id"}))
		mock.ExpectQuery("FROM event_log_analysis WHERE event_fingerprint").WillReturnRows(
			sqlmock.NewRows([]string{"id", "analysis", "status", "event_id", "summary", "status_reason", "updated_at"}).
				AddRow("plan-1", `{"root_cause":"bad image"}`, "COMPLETED", visibilityEventId, "", "", time.Now()))
	}
	t.Run("flag off serves it without a check", func(t *testing.T) {
		r, dao, mock := eventVisibilityServer(t, false)
		expectVisibilityEvent(mock, hiddenEventFingerprint)
		expectPlan(mock)
		assert.Contains(t, eventRead(t, r, path, "account_admin_a").Body.String(), "bad image")
		assert.Zero(t, dao.sessionLookups)
	})
	t.Run("a tenant-wide reader is unaffected", func(t *testing.T) {
		r, dao, mock := eventVisibilityServer(t, true)
		expectVisibilityEvent(mock, hiddenEventFingerprint)
		expectPlan(mock)
		assert.Contains(t, eventRead(t, r, path, "tenant_admin").Body.String(), "bad image")
		assert.Zero(t, dao.sessionLookups)
	})
	t.Run("a visible conversation is served", func(t *testing.T) {
		r, _, mock := eventVisibilityServer(t, true)
		expectVisibilityEvent(mock, shownEventFingerprint)
		expectPlan(mock)
		assert.Contains(t, eventRead(t, r, path, "account_admin_a").Body.String(), "bad image")
	})
	t.Run("a hidden conversation answers exactly like a wrong id", func(t *testing.T) {
		r, _, mock := eventVisibilityServer(t, true)
		expectVisibilityEvent(mock, hiddenEventFingerprint)
		expectPlan(mock)
		hidden := eventRead(t, r, path, "account_admin_a")
		expectVisibilityEvent(mock, "")
		wrong := eventRead(t, r, path, "account_admin_a")
		assert.Equal(t, 200, hidden.Code)
		assert.NotContains(t, hidden.Body.String(), "bad image")
		assert.JSONEq(t, wrong.Body.String(), hidden.Body.String())
	})
	t.Run("a duplicate is hidden by its main event's conversation", func(t *testing.T) {
		assert.Equal(t, []string{"event-fp", "event-main-fp"}, remediationSessions("dup", &events.EventInfo{Fingerprint: "fp"}, "main", &events.EventInfo{Fingerprint: "main-fp"}))
	})
}

// With the loop on an allowed request reads the stored plan, none here, and
// answers 200 without a model call.
func TestRemediationGenerate_Visibility(t *testing.T) {
	const path = "/v1/analyze/remediation/generate"
	t.Run("flag off runs no check", func(t *testing.T) {
		r, dao, _ := eventVisibilityServer(t, false)
		stubLoopOn(t, true)
		assert.Equal(t, 200, eventRead(t, r, path, "account_admin_a").Code)
		assert.Zero(t, dao.sessionLookups)
	})
	t.Run("a tenant-wide reader is unaffected", func(t *testing.T) {
		r, dao, _ := eventVisibilityServer(t, true)
		stubLoopOn(t, true)
		assert.Equal(t, 200, eventRead(t, r, path, "tenant_admin").Code)
		assert.Zero(t, dao.sessionLookups)
	})
	t.Run("a visible conversation passes", func(t *testing.T) {
		r, _, mock := eventVisibilityServer(t, true)
		stubLoopOn(t, true)
		expectVisibilityEvent(mock, shownEventFingerprint)
		assert.Equal(t, 200, eventRead(t, r, path, "account_admin_a").Code)
	})
	for _, loop := range []bool{true, false} {
		t.Run(fmt.Sprintf("a hidden conversation reads as no investigation, loop %v", loop), func(t *testing.T) {
			r, _, mock := eventVisibilityServer(t, true)
			stubLoopOn(t, loop)
			expectVisibilityEvent(mock, hiddenEventFingerprint)
			w := eventRead(t, r, path, "account_admin_a")
			assert.Equal(t, http.StatusBadRequest, w.Code)
			assert.Contains(t, w.Body.String(), "investigation context is required")
		})
	}
	t.Run("a check that fails refuses", func(t *testing.T) {
		r, _, _ := eventVisibilityServer(t, true)
		w := eventRead(t, r, path, "account_admin_a")
		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.Contains(t, w.Body.String(), errConversationVisibilityCheck.Error())
	})
}

func TestRemediationPlan_Visibility(t *testing.T) {
	const path = "/v1/analyze/remediation/plan"
	plan := func(t *testing.T, r *gin.Engine) *httptest.ResponseRecorder {
		return visibilityPost(t, r, path, "account_admin_a", map[string]any{"account_id": authzAcctA, "event_id": visibilityEventId, "mode": "plan"})
	}
	t.Run("a hidden conversation is refused and nothing is queued", func(t *testing.T) {
		r, _, mock := eventVisibilityServer(t, true)
		stubLoopOn(t, true)
		expectVisibilityEvent(mock, hiddenEventFingerprint)
		assert.Equal(t, http.StatusForbidden, plan(t, r).Code)
	})
	t.Run("a check that fails refuses", func(t *testing.T) {
		r, _, _ := eventVisibilityServer(t, true)
		w := plan(t, r)
		assert.Equal(t, http.StatusInternalServerError, w.Code)
		assert.Contains(t, w.Body.String(), errConversationVisibilityCheck.Error())
	})
}

func TestAnswerHiddenSessions_AFailedCheckRefuses(t *testing.T) {
	_, dao, _ := eventVisibilityServer(t, true)
	dao.sessionErr = errors.New("pq: connection refused to 10.0.0.1")
	sc := eventDigestCaller(t, grantsCallers["account_admin_a"]).GetSecurityContext()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	answered := answerHiddenSessions(c, sc, authzAcctA, []string{"event-fp"}, func() { t.Fatal("a failed check is not a hidden conversation") })

	assert.True(t, answered)
	assert.Equal(t, http.StatusInternalServerError, w.Code)
	assert.NotContains(t, w.Body.String(), "10.0.0.1")
}

// modelConfigDao adds the latest-message lookup ai_get_model_config makes.
type modelConfigDao struct{ *visibilityDao }

func (d *modelConfigDao) GetLatestMessageConfig(string) (string, error) { return "", nil }

// ai_get_model_config reads a conversation's model overrides by its id alone, so
// the conversation must belong to the account the caller was checked on:
// another account's conversation answers like a wrong id, and a hidden one is
// refused. visibilityDao keeps every conversation in account A.
func TestModelConfig_ConversationOfTheCheckedAccount(t *testing.T) {
	const path = "/v1/conversations/ai_get_model_config"
	modelConfig := func(t *testing.T, flag bool, caller, account string, conversation uuid.UUID) int {
		r, _ := visibilityServer(t, flag)
		core.SetConversationDao(&modelConfigDao{visibilityDao: &visibilityDao{}})
		return visibilityPost(t, r, path, caller, map[string]any{"account_id": account, "conversation_id": conversation.String()}).Code
	}
	assert.Equal(t, http.StatusOK, modelConfig(t, false, "account_admin_a", authzAcctA, shownConversation))
	assert.Equal(t, http.StatusNotFound, modelConfig(t, false, "account_admin_b", authzAcctB, shownConversation),
		"a conversation of another account than the one checked")
	assert.Equal(t, http.StatusNotFound, modelConfig(t, false, "tenant_admin", authzAcctB, shownConversation),
		"a tenant admin names the conversation's own account too")
	assert.Equal(t, http.StatusForbidden, modelConfig(t, true, "account_admin_a", authzAcctA, hiddenConversation))
	assert.Equal(t, http.StatusOK, modelConfig(t, true, "account_admin_a", authzAcctA, shownConversation))
}

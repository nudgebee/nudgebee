package analytics

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"nudgebee/llm/agents/core"
	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	visConversation = "3196ea8e-bee1-4361-9329-0a1b2c3d4e5f"
	visAccount      = "11111111-1111-1111-1111-111111111111"
	visUser         = "99999999-9999-9999-9999-999999999999"
	visSession      = "session-1"
)

func visibilityOn(t *testing.T) {
	t.Helper()
	prev := config.Config.FeatureConversationTargetVisibilityEnabled
	t.Cleanup(func() { config.Config.FeatureConversationTargetVisibilityEnabled = prev })
	config.Config.FeatureConversationTargetVisibilityEnabled = true
}

func accountReaderContext(t *testing.T) *security.RequestContext {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"TenantId":        "t",
		"UserId":          visUser,
		"AccountIds":      []string{visAccount},
		"Roles":           []string{security.AUTH_ACCOUNT_READ_ADMIN_ROLE},
		"ScopedEntityIds": map[string][]string{security.AUTH_ACCOUNT_READ_ADMIN_ROLE: {visAccount}},
	})
	require.NoError(t, err)
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal(raw, &sc))
	return security.NewRequestContext(context.Background(), &sc, nil, nil, nil)
}

func visibilityStore(t *testing.T) (*Store, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	return &Store{dbManager: &common.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}}, mock
}

func expectSessionVisible(mock sqlmock.Sqlmock, visible bool) {
	mock.ExpectQuery("SELECT NOT EXISTS \\(SELECT 1 FROM llm_conversations c WHERE c.session_id = \\$1 AND c.account_id = \\$2::uuid AND NOT").
		WithArgs(visSession, visAccount, "{\""+visAccount+"\"}", visUser).
		WillReturnRows(sqlmock.NewRows([]string{"visible"}).AddRow(visible))
}

func TestResolveConversationScope_Visibility(t *testing.T) {
	expectScope := func(mock sqlmock.Sqlmock) {
		mock.ExpectQuery("SELECT COALESCE\\(account_id::text").WithArgs(visConversation).
			WillReturnRows(sqlmock.NewRows([]string{"account_id", "session_id"}).AddRow(visAccount, visSession))
	}

	t.Run("flag off runs no visibility query", func(t *testing.T) {
		st, mock := visibilityStore(t)
		expectScope(mock)

		acct, session, err := st.resolveConversationScope(accountReaderContext(t), visConversation, "", "", "ai_conversations")

		require.NoError(t, err)
		assert.Equal(t, visAccount, acct)
		assert.Equal(t, visSession, session)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a hidden conversation id is not found", func(t *testing.T) {
		visibilityOn(t)
		st, mock := visibilityStore(t)
		expectScope(mock)
		expectSessionVisible(mock, false)

		_, _, err := st.resolveConversationScope(accountReaderContext(t), visConversation, "", "", "ai_conversations")

		assert.ErrorIs(t, err, ErrConversationNotFound)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a hidden session scopes to no account and keeps the session sent", func(t *testing.T) {
		visibilityOn(t)
		st, mock := visibilityStore(t)
		expectSessionVisible(mock, false)

		acct, session, err := st.resolveConversationScope(accountReaderContext(t), "", visSession, visAccount, "ai_conversations")

		require.NoError(t, err)
		assert.Equal(t, uuid.Nil.String(), acct)
		assert.Equal(t, visSession, session)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("a visible session is unchanged", func(t *testing.T) {
		visibilityOn(t)
		st, mock := visibilityStore(t)
		expectSessionVisible(mock, true)

		acct, _, err := st.resolveConversationScope(accountReaderContext(t), "", visSession, visAccount, "ai_conversations")

		require.NoError(t, err)
		assert.Equal(t, visAccount, acct)
	})
}

func TestUsageFilter_Visibility(t *testing.T) {
	visibilityOn(t)
	vis := core.ConversationVisibilityFor(accountReaderContext(t).GetSecurityContext())
	now := time.Now()
	base := UsageMetricsFilter{AccountIDs: []string{visAccount}, StartDate: now, EndDate: now, UserID: "someone"}
	shown := base
	shown.Visibility = vis

	for name, build := range map[string]func(UsageMetricsFilter) (string, []any){
		"buildWhere":     UsageMetricsFilter.buildWhere,
		"buildToolWhere": UsageMetricsFilter.buildToolWhere,
	} {
		t.Run(name, func(t *testing.T) {
			plainWhere, plainArgs := build(base)
			where, args := build(shown)

			assert.NotContains(t, plainWhere, "llm_conversation_targets", "no Visibility leaves the query alone")
			assert.Contains(t, where, "llm_conversation_targets")
			// The user filter takes $4, so the clause must start at $5.
			require.Len(t, plainArgs, 4)
			require.Len(t, args, 6)
			assert.Contains(t, where, "ANY($5::text[])")
			assert.Contains(t, where, "$6::text <> ''")
			assert.Equal(t, visUser, args[5])
		})
	}
}

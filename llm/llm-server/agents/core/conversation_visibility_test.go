package core

import (
	"database/sql/driver"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"testing"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	visConversation = "3196ea8e-bee1-4361-9329-0a1b2c3d4e5f"
	visAccount      = "11111111-1111-1111-1111-111111111111"
	visUser         = "99999999-9999-9999-9999-999999999999"
)

func visibilityFlag(t *testing.T, on bool) {
	t.Helper()
	prev := config.Config.FeatureConversationTargetVisibilityEnabled
	t.Cleanup(func() { config.Config.FeatureConversationTargetVisibilityEnabled = prev })
	config.Config.FeatureConversationTargetVisibilityEnabled = on
}

func visibilityContext(t *testing.T, fields map[string]any) *security.SecurityContext {
	t.Helper()
	fields["TenantId"] = "t"
	fields["UserId"] = visUser
	raw, err := json.Marshal(fields)
	require.NoError(t, err)
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal(raw, &sc))
	return &sc
}

func accountReader(t *testing.T) *security.SecurityContext {
	t.Helper()
	return visibilityContext(t, map[string]any{
		"Roles":           []string{security.AUTH_ACCOUNT_READ_ADMIN_ROLE},
		"ScopedEntityIds": map[string][]string{security.AUTH_ACCOUNT_READ_ADMIN_ROLE: {visAccount}},
	})
}

func visibilityDao(t *testing.T) (*ConversationDao, sqlmock.Sqlmock) {
	t.Helper()
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	dao := &ConversationDao{dbManager: &common.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}}
	prev := conversationDao
	t.Cleanup(func() { conversationDao = prev })
	conversationDao = dao
	return dao, mock
}

func visibleRow(visible bool) *sqlmock.Rows {
	return sqlmock.NewRows([]string{"visible"}).AddRow(visible)
}

func TestConversationVisibleTo_FlagOffRunsNoQuery(t *testing.T) {
	visibilityFlag(t, false)
	_, mock := visibilityDao(t)

	assert.Nil(t, ConversationVisibilityFor(accountReader(t)))
	visible, err := ConversationVisibleTo(accountReader(t), visConversation)

	require.NoError(t, err)
	assert.True(t, visible)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestConversationVisibleTo_TenantWideReadersRunNoQuery(t *testing.T) {
	visibilityFlag(t, true)
	_, mock := visibilityDao(t)

	for name, sc := range map[string]*security.SecurityContext{
		"server internal": security.NewSecurityContextForSuperAdmin(),
		"tenant admin":    visibilityContext(t, map[string]any{"Roles": []string{security.AUTH_TENANT_ADMIN_ROLE}}),
		"read-only super": visibilityContext(t, map[string]any{"Roles": []string{security.AUTH_SUPER_ADMIN_READONLY_ROLE}}),
		"tenant grant":    visibilityContext(t, map[string]any{"CustomPermissions": map[string]bool{"ai_conversations:Read": true}}),
	} {
		t.Run(name, func(t *testing.T) {
			visible, err := ConversationVisibleTo(sc, visConversation)
			require.NoError(t, err)
			assert.True(t, visible)
		})
	}
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestConversationVisibleTo_BindsTheReader(t *testing.T) {
	visibilityFlag(t, true)
	_, mock := visibilityDao(t)

	for name, visible := range map[string]bool{"home-only or owned": true, "unreadable target": false} {
		t.Run(name, func(t *testing.T) {
			mock.ExpectQuery(regexp.QuoteMeta("SELECT NOT EXISTS (SELECT 1 FROM llm_conversations c WHERE c.id = $1::uuid AND NOT")).
				WithArgs(visConversation, "{\""+visAccount+"\"}", visUser).WillReturnRows(visibleRow(visible))

			got, err := ConversationVisibleTo(accountReader(t), visConversation)

			require.NoError(t, err)
			assert.Equal(t, visible, got)
			require.NoError(t, mock.ExpectationsWereMet())
		})
	}
}

// An empty reader must bind an empty array: NULL would make ANY() hide nothing.
func TestConversationVisibleTo_NoAccountsBindsAnEmptyArray(t *testing.T) {
	visibilityFlag(t, true)
	_, mock := visibilityDao(t)

	mock.ExpectQuery("SELECT NOT EXISTS").WithArgs(visConversation, "{}", visUser).WillReturnRows(visibleRow(false))

	visible, err := ConversationVisibleTo(visibilityContext(t, map[string]any{}), visConversation)

	require.NoError(t, err)
	assert.False(t, visible)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestConversationVisibilityFor_NilContextFailsClosed(t *testing.T) {
	visibilityFlag(t, true)
	vis := ConversationVisibilityFor(nil)
	require.NotNil(t, vis)
	_, args := vis.Clause("c.id", "c.user_id", 1)
	value, err := args[0].(driver.Valuer).Value()
	require.NoError(t, err)
	assert.Equal(t, "{}", value)
	assert.Equal(t, "", args[1])
}

func TestConversationVisibleTo_MalformedIdIsNotVisible(t *testing.T) {
	visibilityFlag(t, true)
	_, mock := visibilityDao(t)

	visible, err := ConversationVisibleTo(accountReader(t), "event-abc")

	require.NoError(t, err)
	assert.False(t, visible)
	require.NoError(t, mock.ExpectationsWereMet())
}

func TestRequireConversationVisible(t *testing.T) {
	visibilityFlag(t, true)
	_, mock := visibilityDao(t)

	t.Run("hidden reads as not found", func(t *testing.T) {
		mock.ExpectQuery("SELECT NOT EXISTS").WillReturnRows(visibleRow(false))
		assert.ErrorIs(t, RequireConversationVisible(accountReader(t), visConversation), ErrConversationNotFound)
	})
	t.Run("a failed check refuses and is not reported as not found", func(t *testing.T) {
		mock.ExpectQuery("SELECT NOT EXISTS").WillReturnError(errors.New("db down"))
		err := RequireConversationVisible(accountReader(t), visConversation)
		require.Error(t, err)
		assert.NotErrorIs(t, err, ErrConversationNotFound)
	})
}

// The clause carries both halves of the rule, with no id in its text, and stays
// two-valued for an ownerless conversation: "NOT NULL" would hide nothing.
func TestConversationVisibilityClause(t *testing.T) {
	visibilityFlag(t, true)
	clause, args := ConversationVisibilityFor(accountReader(t)).Clause("c.id", "c.user_id", 7)

	assert.Contains(t, clause, "$8::text <> ''")
	assert.Contains(t, clause, "c.user_id::text IS NOT DISTINCT FROM $8::text")
	assert.Contains(t, clause, "lct.target_id::text = ANY($7::text[])")
	assert.Contains(t, clause, "lca.id::text = ANY($7::text[])")
	assert.Contains(t, clause, "lca.status = 'active'")
	assert.NotContains(t, clause, visAccount)
	assert.NotContains(t, clause, visUser)
	assert.Len(t, args, 2)
}

func TestListConversations_Visibility(t *testing.T) {
	cols := []string{"id", "user_id", "session_id", "account_id", "status", "tenant_id", "title", "source"}

	t.Run("nil changes nothing", func(t *testing.T) {
		dao, mock := visibilityDao(t)
		mock.ExpectQuery(regexp.QuoteMeta("FROM llm_conversations WHERE account_id = $1 ORDER BY updated_at DESC LIMIT $2 OFFSET $3")).
			WithArgs(visAccount, 20, 0).WillReturnRows(sqlmock.NewRows(cols))

		_, err := dao.ListConversations(visAccount, "", "", "", 20, 0, nil)

		require.NoError(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
	})

	t.Run("binds after the other filters", func(t *testing.T) {
		visibilityFlag(t, true)
		dao, mock := visibilityDao(t)
		mock.ExpectQuery("ORDER BY updated_at DESC LIMIT \\$5 OFFSET \\$6").
			WithArgs(visAccount, "other-user", "{\""+visAccount+"\"}", visUser, 20, 0).
			WillReturnRows(sqlmock.NewRows(cols))

		_, err := dao.ListConversations(visAccount, "other-user", "", "", 20, 0, ConversationVisibilityFor(accountReader(t)))

		require.NoError(t, err)
		require.NoError(t, mock.ExpectationsWereMet())
		clause, _ := ConversationVisibilityFor(accountReader(t)).Clause("llm_conversations.id", "llm_conversations.user_id", 3)
		assert.True(t, strings.HasPrefix(clause, "(($4::text"))
	})
}

func TestToolsUseThisRule(t *testing.T) {
	visibilityFlag(t, false)
	visible, err := tools.ConversationVisibleTo(accountReader(t), visConversation)
	require.NoError(t, err)
	assert.True(t, visible, "unset, the tools package refuses everything")
}

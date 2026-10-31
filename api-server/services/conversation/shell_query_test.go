package conversation

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Regression test for GH #37367.
func TestFetchShell_OrdersByUpdatedAtDesc(t *testing.T) {
	rawDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	db := sqlx.NewDb(rawDB, "postgres")

	now := time.Now()
	rows := sqlmock.NewRows([]string{
		"id", "session_id", "account_id", "tenant_id", "user_id", "user_display_name",
		"created_at", "updated_at", "source", "context", "status", "title",
	}).AddRow("conv-fuller", "event-abc123", "account-1", "tenant-1", nil, nil, now, now, nil, nil, nil, nil)

	mock.ExpectQuery(`(?s)SELECT.*FROM llm_conversations c.*ORDER BY c\.updated_at DESC.*LIMIT 1`).
		WithArgs("tenant-1", "account-1", nil, "event-abc123").
		WillReturnRows(rows)

	shell, err := fetchShell(context.Background(), db, "tenant-1", GetConversationDeltaRequest{
		AccountId: "account-1",
		SessionId: "event-abc123",
	}, nil)
	require.NoError(t, err)
	require.NotNil(t, shell)
	assert.Equal(t, "conv-fuller", shell.Id)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// A caller who is not a tenant-wide reader only gets a conversation they own or
// one that touched nothing outside their accounts; a hidden one is not found,
// exactly like a wrong id.
func TestFetchShell_VisibilityRestrictsByTouchedTargets(t *testing.T) {
	rawDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	db := sqlx.NewDb(rawDB, "postgres")

	mock.ExpectQuery(`(?s)FROM llm_conversations c.*c\.user_id::text = \$6::text\) OR NOT EXISTS \(SELECT 1 FROM llm_conversation_targets lct WHERE lct\.conversation_id = c\.id.*lct\.target_id::text = ANY\(\$5::text\[\]\).*ORDER BY c\.updated_at DESC.*LIMIT 1`).
		WithArgs("tenant-1", "account-1", "conv-1", nil, sqlmock.AnyArg(), "user-1").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))

	shell, err := fetchShell(context.Background(), db, "tenant-1", GetConversationDeltaRequest{
		AccountId:      "account-1",
		ConversationId: "conv-1",
	}, &shellVisibility{accountIds: []string{"account-1"}, userId: "user-1"})
	require.NoError(t, err)
	assert.Nil(t, shell)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// A caller with no readable accounts binds an empty array, not NULL: ANY(NULL)
// matches nothing, which would leave every touched target "readable".
func TestFetchShell_NoReadableAccountsBindsEmptyArray(t *testing.T) {
	rawDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	db := sqlx.NewDb(rawDB, "postgres")

	mock.ExpectQuery(`FROM llm_conversations c`).
		WithArgs("tenant-1", "account-1", "conv-1", nil, "{}", "user-1").
		WillReturnRows(sqlmock.NewRows([]string{"id"}))

	_, err = fetchShell(context.Background(), db, "tenant-1", GetConversationDeltaRequest{
		AccountId:      "account-1",
		ConversationId: "conv-1",
	}, &shellVisibility{accountIds: nil, userId: "user-1"})
	require.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestShellQuery_UnchangedWithoutVisibility(t *testing.T) {
	assert.NotContains(t, shellQuery, "llm_conversation_targets")
	assert.True(t, strings.HasSuffix(shellQuery, "  AND ($4::text IS NULL OR c.session_id = $4::text)\nORDER BY c.updated_at DESC\nLIMIT 1\n"))
}

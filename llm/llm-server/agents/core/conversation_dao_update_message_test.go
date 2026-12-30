package core

import (
	"database/sql"
	"regexp"
	"testing"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUpdateConversationMessage_QueryAndCasting(t *testing.T) {
	dao, mock := setupConversationDAOMock(t)
	messageID := uuid.New().String()

	// Ensure the query includes the explicit casts to public.llm_conversation_status
	expectedQuery := `UPDATE llm_conversation_messages SET response = $2, updated_at = now(), status = $3::public.llm_conversation_status, worker_name = $4, responded_at = CASE WHEN $5::boolean THEN COALESCE(responded_at, now()) ELSE NULL END WHERE id = $1 AND (status NOT IN ('TERMINATED', 'KILLED') OR $3::public.llm_conversation_status IN ('TERMINATED', 'KILLED'))`

	mock.ExpectExec(regexp.QuoteMeta(expectedQuery)).
		WithArgs(messageID, "some response", string(ConversationStatusCompleted), sqlmock.AnyArg(), true).
		WillReturnResult(sqlmock.NewResult(0, 1))

	err := dao.UpdateConversationMessage(messageID, "some response", ConversationStatusCompleted)
	require.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestUpdateConversationMessage_NonTerminalStatus(t *testing.T) {
	dao, mock := setupConversationDAOMock(t)
	messageID := uuid.New().String()

	expectedQuery := `UPDATE llm_conversation_messages SET response = $2, updated_at = now(), status = $3::public.llm_conversation_status, worker_name = $4, responded_at = CASE WHEN $5::boolean THEN COALESCE(responded_at, now()) ELSE NULL END WHERE id = $1 AND (status NOT IN ('TERMINATED', 'KILLED') OR $3::public.llm_conversation_status IN ('TERMINATED', 'KILLED'))`

	mock.ExpectExec(regexp.QuoteMeta(expectedQuery)).
		WithArgs(messageID, "", string(ConversationStatusInProgress), sqlmock.AnyArg(), false).
		WillReturnResult(sqlmock.NewResult(0, 1))

	err := dao.UpdateConversationMessage(messageID, "", ConversationStatusInProgress)
	require.NoError(t, err)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// A person's chat message is marked in the row's metadata, merged into what is there.
func TestMarkUserChatMessage_WritesOriginToMetadata(t *testing.T) {
	dao, mock := setupConversationDAOMock(t)
	original := PeekConversationDao()
	t.Cleanup(func() { SetConversationDao(original) })
	SetConversationDao(dao)
	messageID := uuid.New().String()

	mock.ExpectExec(`UPDATE llm_conversation_messages\s+SET metadata\s+= COALESCE\(metadata, '\{\}'::jsonb\) \|\| \$2::jsonb`).
		WithArgs(messageID, `{"origin":"user_chat"}`).
		WillReturnResult(sqlmock.NewResult(0, 1))

	require.NoError(t, MarkUserChatMessage(messageID))
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestMessageOrigin(t *testing.T) {
	dao, mock := setupConversationDAOMock(t)
	messageID := uuid.New().String()
	query := regexp.QuoteMeta(`SELECT COALESCE(metadata->>'origin', '') FROM llm_conversation_messages WHERE id = $1`)

	mock.ExpectQuery(query).WithArgs(messageID).WillReturnRows(sqlmock.NewRows([]string{"origin"}).AddRow(MessageOriginUserChat))
	origin, err := dao.MessageOrigin(messageID)
	require.NoError(t, err)
	assert.Equal(t, MessageOriginUserChat, origin)

	mock.ExpectQuery(query).WithArgs(messageID).WillReturnRows(sqlmock.NewRows([]string{"origin"}).AddRow(""))
	origin, err = dao.MessageOrigin(messageID)
	require.NoError(t, err)
	assert.Empty(t, origin, "a row with no origin recorded")

	mock.ExpectQuery(query).WithArgs(messageID).WillReturnError(sql.ErrNoRows)
	_, err = dao.MessageOrigin(messageID)
	assert.ErrorIs(t, err, sql.ErrNoRows)

	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestUpdateConversationMessageQuery(t *testing.T) {
	dao, mock := setupConversationDAOMock(t)
	messageID := uuid.New().String()
	updated := "investigate\n\n## Alert Metric History\n..."

	expectedQuery := `UPDATE llm_conversation_messages SET message = $2, updated_at = now() WHERE id = $1`
	mock.ExpectExec(regexp.QuoteMeta(expectedQuery)).
		WithArgs(messageID, updated).
		WillReturnResult(sqlmock.NewResult(0, 1))

	require.NoError(t, dao.UpdateConversationMessageQuery(messageID, updated))
	assert.NoError(t, mock.ExpectationsWereMet())
}

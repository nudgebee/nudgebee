package core

import (
	"testing"
	"time"

	"nudgebee/llm/common"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// OSS has no memory-v2 tables, so without the EE hook the references query must not name one.
func TestListAgentReferences_DefaultQueryNamesNoMemoryV2Table(t *testing.T) {
	var query string
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(_, actual string) error {
		query = actual
		return nil
	})))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	mock.ExpectQuery("").WillReturnRows(sqlmock.NewRows([]string{"id"}))
	dao := &ConversationDao{dbManager: &common.DatabaseManager{Db: sqlx.NewDb(db, "postgresql")}}

	_, err = dao.ListAgentReferences("account-1", "", nil, "", 10)

	require.NoError(t, err)
	assert.NotContains(t, query, "llm_memory_")
	assert.Contains(t, query, "'memory_patterns','memory_decisions','memory_collective','memory_preferences'")
}

// Each agent keeps its own memory row, so the panel merges them and keeps "used" if any agent used it.
func TestListAgentReferences_MergedMemoryRowKeepsUsed(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherFunc(func(_, _ string) error { return nil })))
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	cols := []string{"id", "account_id", "conversation_id", "message_id", "agent_id", "reference_id", "reference_type", "metadata", "created_at", "content", "used", "used_by_agent"}
	now := time.Now()
	mock.ExpectQuery("").WillReturnRows(sqlmock.NewRows(cols).
		AddRow("00000000-0000-0000-0000-000000000001", "a", "c", "m", "00000000-0000-0000-0000-0000000000a1", "p1", "memory_preferences", "{}", now, "Business impact first", false, "").
		AddRow("00000000-0000-0000-0000-000000000002", "a", "c", "m", "00000000-0000-0000-0000-0000000000a2", "p1", "memory_preferences", "{}", now.Add(-time.Second), "Business impact first", true, "k8s_orchestrator"))
	dao := &ConversationDao{dbManager: &common.DatabaseManager{Db: sqlx.NewDb(db, "postgresql")}}

	refs, err := dao.ListAgentReferences("a", "c", []string{"m"}, "", 10)

	require.NoError(t, err)
	require.Len(t, refs, 1)
	assert.True(t, refs[0].Used)
	assert.Equal(t, "k8s_orchestrator", refs[0].UsedByAgent)
}

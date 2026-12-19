package core

import (
	"strings"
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

// [mN] restarts at 1 for every agent on a message, so the tool-call branch of
// the "used" check has to be scoped to the reference's own agent — otherwise
// one agent's [m2] ticks another agent's row (#41574).
func TestListAgentReferences_ToolCallMatchIsScopedToItsAgent(t *testing.T) {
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
	// Cut rather than Index: a missing marker fails the assertion with a
	// readable message instead of panicking on a -1 slice.
	_, afterFrom, found := strings.Cut(query, "FROM llm_conversation_tool_calls tc")
	require.True(t, found, "references query no longer reads llm_conversation_tool_calls")
	// Bounded by the next branch of the CASE rather than by a bracket: the
	// tool-call EXISTS already contains nested calls, so counting parentheses
	// would break the moment another one is added.
	toolCallExists, _, found := strings.Cut(afterFrom, "OR EXISTS")
	require.True(t, found, "tool-call branch is no longer followed by the <memory_used> branch")
	assert.Contains(t, toolCallExists, "tc.agent_id = r.agent_id",
		"the tool-call branch must only match tool calls belonging to this reference's agent")
}

func TestFollowedProcedureTitles(t *testing.T) {
	ref := func(via, purpose, name, kbID, docID string) ConversationReference {
		return ConversationReference{
			Type: AgentReferenceTypeKB,
			Metadata: map[string]any{
				"kind": AgentReferenceKindKBDocument, "via": via, "purpose": purpose, "name": name,
				"kb_id": kbID, "document_id": docID,
			},
		}
	}
	// ListAgentReferences returns newest first.
	refs := []ConversationReference{
		ref("load_skills", "procedure", "Disk full runbook", "kb1", "doc1"),
		ref("search_skills", "procedure", "Offered only", "kb1", "doc2"),
		ref("load_skills", "reference", "Architecture notes", "kb1", "doc3"),
		{Type: AgentReferenceTypeMemory, Metadata: map[string]any{"via": "load_skills", "purpose": "procedure", "name": "not kb"}},
	}
	assert.Equal(t, []string{"Disk full runbook"}, FollowedProcedureTitles(refs),
		"only loaded procedures count")

	// One runbook loaded under its knowledge base name and again under its page title is one
	// procedure, not two.
	twice := []ConversationReference{
		ref("load_skills", "procedure", "Disk full runbook (page)", "kb1", "doc1"),
		ref("load_skills", "procedure", "Disk full KB", "kb1", "doc1"),
	}
	assert.Len(t, FollowedProcedureTitles(twice), 1, "the same document counts once")

	older := []ConversationReference{
		ref("load_skills", "procedure", "Second", "kb1", "doc2"),
		ref("load_skills", "procedure", "First", "kb1", "doc1"),
	}
	assert.Equal(t, []string{"First", "Second"}, FollowedProcedureTitles(older), "load order")
	assert.Empty(t, FollowedProcedureTitles(nil))

	// Six documents of one runbook that share a title are named once, whatever the case.
	var many []ConversationReference
	for _, doc := range []string{"d1", "d2", "d3", "d4", "d5", "d6"} {
		many = append(many, ref("load_skills", "procedure", "CrashLoopBackOff SOP", "kb1", doc))
	}
	many[3] = ref("load_skills", "procedure", "crashloopbackoff sop", "kb1", "d4")
	assert.Equal(t, []string{"CrashLoopBackOff SOP"}, FollowedProcedureTitles(many), "one name for one runbook")
}

package query

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// conversationListSQL is the full SELECT the engine sends for
// llm_conversation_list_v2 with the given filter tree.
func conversationListSQL(t *testing.T, where QueryWhereClause) string {
	t.Helper()
	req := QueryRequest{
		Table:   "llm_conversation_list_v2",
		Columns: cols("id", "title"),
		Where:   where,
		Limit:   10,
	}
	sql, err := generateSqlQuery(superAdminCtx(), "", req, table_metadata["llm_conversation_list_v2"], "")
	require.NoError(t, err)
	return sql
}

func messageSearch(v string) QueryWhereClause {
	return QueryWhereClause{Binary: BinaryWhereClause{"message_search": {ILike: v}}}
}

func titleSearch(v string) QueryWhereClause {
	return QueryWhereClause{Binary: BinaryWhereClause{"title": {ILike: v}}}
}

const messageMatch = "lc.id::uuid IN (SELECT ms.conversation_id FROM llm_conversation_messages ms WHERE ms.conversation_id IS NOT NULL AND ((left(ms.message, 1000) ILIKE '%foo%')))"

// The search box sends message_search OR'd with title
// (app/src/api1/ask-nudgebee/index.ts). It used to be split into its own
// EXISTS, which AND-ed it with the title match, so a conversation turned up
// only when both its title and a message matched (#43351).
func TestConversationListMessageSearch_KeepsOrWithTitle(t *testing.T) {
	sql := conversationListSQL(t, QueryWhereClause{
		Binary: BinaryWhereClause{},
		Or:     []QueryWhereClause{messageSearch("%foo%"), titleSearch("%foo%")},
	})

	assert.Contains(t, sql, ") lc WHERE (("+messageMatch+" = true) OR (title ILIKE '%foo%'))")
	assert.Equal(t, 1, strings.Count(sql, "left(ms.message, 1000) ILIKE"), "message search must appear once, inside the OR")
}

func TestConversationListMessageSearch_NotMeansNoMessageMatches(t *testing.T) {
	not := messageSearch("%foo%")
	sql := conversationListSQL(t, QueryWhereClause{Binary: BinaryWhereClause{}, Not: &not})

	assert.Contains(t, sql, ") lc WHERE NOT (("+messageMatch+" = true))")
}

// Sibling filters in the same tree stay AND-ed with the search, and are
// applied in the wrapper rather than dropped.
func TestConversationListMessageSearch_SiblingFiltersStayAnded(t *testing.T) {
	sql := conversationListSQL(t, QueryWhereClause{
		Binary: BinaryWhereClause{"status": {Eq: "WAITING"}},
		Or:     []QueryWhereClause{messageSearch("%foo%"), titleSearch("%foo%")},
	})

	assert.Contains(t, sql, ") lc WHERE ")
	assert.Contains(t, sql, "(title ILIKE '%foo%')")
	assert.Contains(t, sql, "(status = 'WAITING')")
}

func TestConversationListMessageSearch_QuotesSearchText(t *testing.T) {
	sql := conversationListSQL(t, QueryWhereClause{Binary: BinaryWhereClause{}, Or: []QueryWhereClause{messageSearch("%o'brien%")}})

	assert.Contains(t, sql, "left(ms.message, 1000) ILIKE '%o''brien%'")
}

// A request cannot name a generated column itself, which would let it override
// the EXISTS that carries its message_search filter.
func TestConversationListMessageSearch_RejectsGeneratedColumnNames(t *testing.T) {
	req := QueryRequest{
		Table:   "llm_conversation_list_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{Binary: BinaryWhereClause{
			"message_search":         {ILike: "%foo%"},
			"message_search_match_0": {Eq: false},
		}},
	}
	_, err := generateSqlQuery(superAdminCtx(), "", req, table_metadata["llm_conversation_list_v2"], "")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "message_search_match_0")
}

// The match must use the exact expression the trigram index is built on
// (migration V1102); any other spelling silently falls back to reading every
// message's text.
func TestConversationListMessageSearch_UsesIndexedExpression(t *testing.T) {
	sql := conversationListSQL(t, messageSearch("%foo%"))

	assert.Contains(t, sql, "left(ms.message, 1000) ILIKE '%foo%'")
	assert.NotContains(t, sql, "ms.message ILIKE")
}

// Without message_search the SQL keeps its old shape: no wrapper, filters on
// the outer query as before.
func TestConversationListMessageSearch_NoSearchNoWrapper(t *testing.T) {
	sql := conversationListSQL(t, titleSearch("%foo%"))

	assert.NotContains(t, sql, ") lc WHERE ")
	assert.NotContains(t, sql, "llm_conversation_messages ms")
	assert.Contains(t, sql, "title ILIKE '%foo%'")
}

package conversation

import (
	"context"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Proves the Go-side scan (sqlmock rows -> Message.FollowupWaitSeconds), not
// the CTE's SQL semantics or the real Postgres numeric->float64 conversion —
// both were verified live against dev Postgres; see the PR body for numbers.
func TestFetchMessages_ScansFollowupWaitSeconds(t *testing.T) {
	rawDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	db := sqlx.NewDb(rawDB, "postgres")

	now := time.Now()
	rows := sqlmock.NewRows([]string{
		"id", "user_id", "user_display_name", "created_at", "updated_at",
		"message", "message_type", "response", "role", "status",
		"parent_agent_id", "message_config", "ack_message", "metadata",
		"attachments", "followup_wait_seconds",
	}).AddRow(
		"msg-waited", nil, nil, now, now,
		"find the pvcs", "generation", "answer", "human", "COMPLETED",
		nil, nil, nil, nil,
		"[]", 1024.29,
	).AddRow(
		"msg-plain", nil, nil, now, now,
		"how many namespaces", "generation", "answer", "human", "COMPLETED",
		nil, nil, nil, nil,
		"[]", 0.0,
	)

	mock.ExpectQuery(`(?s)SELECT.*followup_wait_seconds.*FROM llm_conversation_messages m`).
		WithArgs("tenant-1", "conv-1", sqlmock.AnyArg(), sqlmock.AnyArg(), nil, nil).
		WillReturnRows(rows)

	messages, err := fetchMessages(context.Background(), db, "tenant-1", "conv-1", time.Time{}, epoch, nil, nil)
	require.NoError(t, err)
	require.Len(t, messages, 2)
	assert.Equal(t, 1024.29, messages[0].FollowupWaitSeconds)
	assert.Equal(t, 0.0, messages[1].FollowupWaitSeconds)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// The first load keeps the newest `limit` runs: the window starts at the
// limit-th newest, and a conversation with no more than `limit` is not windowed.
func TestFetchWindowStart(t *testing.T) {
	rawDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	db := sqlx.NewDb(rawDB, "postgres")

	t1 := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	t2, t3 := t1.Add(-time.Hour), t1.Add(-2*time.Hour)
	q := `(?s)SELECT created_at.*message_type = 'generation'.*ORDER BY created_at DESC.*LIMIT \$2`
	// Three runs, limit 2: the extra row says an older run exists.
	mock.ExpectQuery(q).WithArgs("conv-big", 3, nil).WillReturnRows(sqlmock.NewRows([]string{"created_at"}).AddRow(t1).AddRow(t2).AddRow(t3))
	// Exactly two runs, limit 2: nothing is left out.
	mock.ExpectQuery(q).WithArgs("conv-two", 3, nil).WillReturnRows(sqlmock.NewRows([]string{"created_at"}).AddRow(t1).AddRow(t2))
	mock.ExpectQuery(q).WithArgs("conv-empty", 3, nil).WillReturnRows(sqlmock.NewRows([]string{"created_at"}))

	from, err := fetchWindowStart(context.Background(), db, "conv-big", 2, nil)
	require.NoError(t, err)
	assert.Equal(t, t2, from)
	for _, id := range []string{"conv-two", "conv-empty"} {
		from, err = fetchWindowStart(context.Background(), db, id, 2, nil)
		require.NoError(t, err)
		assert.Equal(t, epoch, from, id)
	}
	// No query for a non-positive limit.
	from, err = fetchWindowStart(context.Background(), db, "conv-big", 0, nil)
	require.NoError(t, err)
	assert.Equal(t, epoch, from)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// An older page counts only the runs created before `before`: the bound reaches
// the query, the window starts at the limit-th newest of those, and a page that
// holds the oldest run is not windowed.
func TestFetchWindowStart_OlderPage(t *testing.T) {
	rawDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	db := sqlx.NewDb(rawDB, "postgres")

	before := time.Date(2026, 11, 17, 12, 0, 0, 123456000, time.UTC)
	t1, t2, t3 := before.Add(-time.Hour), before.Add(-2*time.Hour), before.Add(-3*time.Hour)
	q := `(?s)SELECT created_at.*message_type = 'generation'.*AND \(\$3::timestamp IS NULL OR created_at < \$3::timestamp\).*LIMIT \$2`
	mock.ExpectQuery(q).WithArgs("conv", 3, before).WillReturnRows(sqlmock.NewRows([]string{"created_at"}).AddRow(t1).AddRow(t2).AddRow(t3))
	mock.ExpectQuery(q).WithArgs("conv", 3, t2).WillReturnRows(sqlmock.NewRows([]string{"created_at"}).AddRow(t3))

	from, err := fetchWindowStart(context.Background(), db, "conv", 2, &before)
	require.NoError(t, err)
	assert.Equal(t, t2, from)
	from, err = fetchWindowStart(context.Background(), db, "conv", 2, &t2)
	require.NoError(t, err)
	assert.Equal(t, epoch, from)
	assert.NoError(t, mock.ExpectationsWereMet())
}

// Every delta query takes the window floor, and an older page's ceiling, on the
// message's created_at, so agents and tool calls of runs outside the window are
// left out with them.
func TestDeltaQueriesFilterByWindow(t *testing.T) {
	for name, q := range map[string]string{"messages": messagesQuery, "agents": agentsQuery, "tool_calls": toolCallsQuery} {
		assert.Contains(t, q, "AND m.created_at >= $4", name)
		assert.Contains(t, q, "AND ($5::uuid[] IS NULL OR m.id = ANY($5::uuid[]))", name)
		assert.Contains(t, q, "AND ($6::timestamp IS NULL OR m.created_at < $6::timestamp)", name)
	}
}

func TestBeforeArg(t *testing.T) {
	assert.Nil(t, beforeArg(nil))
	at := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	assert.Equal(t, at, beforeArg(&at))
}

// An older page is a window of the conversation, not a delta or a by-tool-call
// read; mixing them is refused before anything is read.
func TestGetConversationDelta_RejectsBeforeWithSinceOrToolCalls(t *testing.T) {
	at := time.Date(2026, 11, 17, 12, 0, 0, 0, time.UTC)
	for name, req := range map[string]GetConversationDeltaRequest{
		"since":         {AccountId: "a", ConversationId: "c", Since: &at, Before: &at},
		"tool_call_ids": {AccountId: "a", ToolCallIds: []string{"11111111-1111-1111-1111-111111111111"}, Before: &at},
	} {
		_, err := GetConversationDelta(nil, req)
		assert.EqualError(t, err, "before cannot be combined with since or tool_call_ids", name)
	}
}

// A runs-by-tool-call read resolves one conversation and the runs in it that
// hold the tool calls; ids that are not UUIDs never reach the query, and a
// second conversation's runs are dropped.
func TestFetchRunsOfToolCalls(t *testing.T) {
	rawDB, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	t.Cleanup(func() { _ = rawDB.Close() })
	db := sqlx.NewDb(rawDB, "postgres")

	tc1, tc2 := "11111111-1111-1111-1111-111111111111", "22222222-2222-2222-2222-222222222222"
	mock.ExpectQuery(`(?s)FROM llm_conversation_tool_calls t.*JOIN llm_conversation_agent a.*WHERE t.id = ANY\(\$1::uuid\[\]\)`).
		WithArgs(pq.Array([]string{tc1, tc2})).
		WillReturnRows(sqlmock.NewRows([]string{"conversation_id", "message_id"}).
			AddRow("conv-a", "run-1").AddRow("conv-a", "run-2").AddRow("conv-b", "run-9"))

	conv, runs, err := fetchRunsOfToolCalls(context.Background(), db, []string{tc1, "not-a-uuid", tc2})
	require.NoError(t, err)
	assert.Equal(t, "conv-a", conv)
	assert.Equal(t, []string{"run-1", "run-2"}, runs)

	// Nothing valid: no query, no conversation.
	conv, runs, err = fetchRunsOfToolCalls(context.Background(), db, []string{"x"})
	require.NoError(t, err)
	assert.Empty(t, conv)
	assert.Nil(t, runs)
	assert.NoError(t, mock.ExpectationsWereMet())
}

func TestRunIdsArg(t *testing.T) {
	assert.Nil(t, runIdsArg(nil))
	assert.NotNil(t, runIdsArg([]string{}))
}

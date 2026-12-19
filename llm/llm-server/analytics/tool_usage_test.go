package analytics

import (
	"encoding/json"
	"testing"
	"time"

	"nudgebee/llm/common"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestToolSortKeys_Whitelist documents the allowed rank metrics; anything else
// (including injection attempts) must fall through to "calls".
func TestToolSortKeys_Whitelist(t *testing.T) {
	for _, k := range []string{"calls", "errors", "duration", "cost"} {
		assert.True(t, toolSortKeys[k], "expected %s rankable", k)
	}
	assert.False(t, toolSortKeys["; DROP TABLE"])
}

// The two ListToolUsage scans run concurrently, so tests tell them apart by a
// fragment only one of them contains. sqlmock collapses whitespace (newlines
// included) before matching, so .* spans the multi-line SQL as is.
const (
	toolOpQueryPattern   = `AS distinct_conversations`
	toolCostQueryPattern = `INNER JOIN llm_conversation_token_usage`
)

var toolOpCols = []string{
	"tool_name", "tool_type", "calls", "success_count", "error_count", "in_progress_count",
	"avg_duration_seconds", "p90_duration_seconds", "max_duration_seconds",
	"distinct_agents", "distinct_conversations",
}

// TestListToolUsage_MergeAndCostAttribution verifies the two-query merge: the
// operational scan provides per-tool usage/reliability/latency, the downstream-cost
// scan attaches LLM cost ONLY to the sub-agent-spawn tool, and error rate is derived.
func TestListToolUsage_MergeAndCostAttribution(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	dao := &Store{dbManager: &common.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}}
	now := time.Now()

	// The two scans run concurrently, so match them by content, not order.
	mock.MatchExpectationsInOrder(false)

	// 1) Operational aggregates (one row per tool).
	mock.ExpectQuery(toolOpQueryPattern).WillReturnRows(
		sqlmock.NewRows(toolOpCols).
			AddRow("kubectl_get", "tool", 100, 95, 5, 0, 0.4, 1.1, 2.0, 8, 60).
			AddRow("k8s_debug", "agent", 20, 18, 2, 0, 8.2, 22.0, 30.0, 1, 15))

	// 2) Downstream LLM cost — only the agent-spawn tool appears.
	mock.ExpectQuery(toolCostQueryPattern).WillReturnRows(
		sqlmock.NewRows([]string{"tool_name", "downstream_cost_usd", "downstream_llm_calls"}).
			AddRow("k8s_debug", 4.10, 40))

	filter := UsageMetricsFilter{AccountIDs: []string{"acc-1"}, StartDate: now.Add(-24 * time.Hour), EndDate: now}

	out, err := dao.ListToolUsage(filter, "calls", 100)
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())

	assert.Equal(t, "calls", out.SortBy)
	require.Len(t, out.Rows, 2)

	// Ranked by calls desc → kubectl_get first.
	top := out.Rows[0]
	assert.Equal(t, "kubectl_get", top.ToolName)
	assert.Equal(t, 100, top.Calls)
	assert.InDelta(t, 5.0, top.ErrorRatePct, 0.001) // 5 / 100
	assert.Zero(t, top.DownstreamCostUsd)           // plain tool → no LLM cost

	spawn := out.Rows[1]
	assert.Equal(t, "k8s_debug", spawn.ToolName)
	assert.InDelta(t, 4.10, spawn.DownstreamCostUsd, 0.001)
	assert.Equal(t, 40, spawn.DownstreamLLMCalls)
	assert.InDelta(t, 10.0, spawn.ErrorRatePct, 0.001) // 2 / 20
}

// TestListToolUsage_SortByCost ranks by downstream cost regardless of call volume.
func TestListToolUsage_SortByCost(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	dao := &Store{dbManager: &common.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}}
	now := time.Now()

	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(toolOpQueryPattern).WillReturnRows(
		sqlmock.NewRows(toolOpCols).
			AddRow("kubectl_get", "tool", 100, 100, 0, 0, 0.4, 1.1, 2.0, 8, 60).
			AddRow("k8s_debug", "agent", 20, 20, 0, 0, 8.2, 22.0, 30.0, 1, 15))
	mock.ExpectQuery(toolCostQueryPattern).WillReturnRows(
		sqlmock.NewRows([]string{"tool_name", "downstream_cost_usd", "downstream_llm_calls"}).
			AddRow("k8s_debug", 4.10, 40))

	filter := UsageMetricsFilter{AccountIDs: []string{"acc-1"}, StartDate: now.Add(-24 * time.Hour), EndDate: now}

	out, err := dao.ListToolUsage(filter, "cost", 100)
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())

	require.Len(t, out.Rows, 2)
	assert.Equal(t, "k8s_debug", out.Rows[0].ToolName) // highest downstream cost first
	assert.Equal(t, "kubectl_get", out.Rows[1].ToolName)
}

// TestListToolUsage_UserFilter is a regression test for #35798: buildToolWhere
// used to ignore filter.UserID entirely, so picking a user on the Tools tab
// changed nothing. Both scans must now carry a c.user_id clause.
func TestListToolUsage_UserFilter(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	dao := &Store{dbManager: &common.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}}
	now := time.Now()

	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(toolOpQueryPattern + `.*c\.user_id = \$4`).WillReturnRows(sqlmock.NewRows(toolOpCols))
	mock.ExpectQuery(toolCostQueryPattern + `.*c\.user_id = \$4`).WillReturnRows(
		sqlmock.NewRows([]string{"tool_name", "downstream_cost_usd", "downstream_llm_calls"}))

	filter := UsageMetricsFilter{
		AccountIDs: []string{"acc-1"},
		StartDate:  now.Add(-24 * time.Hour),
		EndDate:    now,
		UserID:     "user-42",
	}

	_, err = dao.ListToolUsage(filter, "calls", 100)
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
}

// TestUsageMetricsFilter_BuildToolWhere_CallTime: the Tools tab counts tool
// calls that ran in the window, in conversations with LLM calls in the window
// for the account — the call-time scope every other analyser screen uses
// (#40241) — not conversations that started in the window.
func TestUsageMetricsFilter_BuildToolWhere_CallTime(t *testing.T) {
	f := UsageMetricsFilter{AccountIDs: []string{"acc-1"}, StartDate: time.Now(), EndDate: time.Now()}
	where, args := f.buildToolWhere()

	assert.Contains(t, where, "tu.conversation_account_id = ANY($1::uuid[]) AND tu.created_at >= $2 AND tu.created_at <= $3")
	assert.Contains(t, where, "tc.created_at >= $2 AND tc.created_at <= $3")
	assert.NotRegexp(t, `(^|[^a-z])c\.created_at`, where)
	assert.Len(t, args, 3)
}

// TestListToolUsage_ScansRunConcurrently: the operational and downstream-cost scans
// are independent, so the tab should wait for the slower one, not for both (#39745).
func TestListToolUsage_ScansRunConcurrently(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	dao := &Store{dbManager: &common.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}}
	now := time.Now()

	const each = 500 * time.Millisecond
	mock.MatchExpectationsInOrder(false)
	mock.ExpectQuery(toolOpQueryPattern).WillDelayFor(each).WillReturnRows(sqlmock.NewRows(toolOpCols))
	mock.ExpectQuery(toolCostQueryPattern).WillDelayFor(each).WillReturnRows(
		sqlmock.NewRows([]string{"tool_name", "downstream_cost_usd", "downstream_llm_calls"}))

	filter := UsageMetricsFilter{AccountIDs: []string{"acc-1"}, StartDate: now.Add(-24 * time.Hour), EndDate: now}
	start := time.Now()
	_, err = dao.ListToolUsage(filter, "calls", 100)
	elapsed := time.Since(start)
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())
	assert.Less(t, elapsed, 2*each, "the two scans ran one after the other")
}

// TestListToolUsage_NoAccounts short-circuits to an empty list (no query issued).
func TestListToolUsage_NoAccounts(t *testing.T) {
	dao := &Store{}
	out, err := dao.ListToolUsage(UsageMetricsFilter{}, "calls", 100)
	require.NoError(t, err)
	assert.Empty(t, out.Rows)
}

var toolCallCols = []string{
	"id", "tool_name", "tool_type", "status", "agent_id", "agent_name",
	"conversation_id", "session_id", "conversation_title", "account_id", "duration_seconds",
	"created_at", "parameters", "response", "stderr",
}

// TestListToolCalls_FailuresFilter returns one tool's recent invocations restricted
// to the failure statuses, each carrying its conversation cross-link + error snippet.
func TestListToolCalls_FailuresFilter(t *testing.T) {
	db, mock, err := sqlmock.New()
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	dao := &Store{dbManager: &common.DatabaseManager{Db: sqlx.NewDb(db, "postgres")}}
	now := time.Now()

	mock.ExpectQuery("FROM llm_conversation_tool_calls tc").WillReturnRows(
		sqlmock.NewRows(toolCallCols).
			AddRow("tcl-1", "shell", "tool", "fail", "ag-1", "Kubectl Agent",
				"row-A", "sess-A", "OOM killed pod", "acc-1", 2.8, now, "kubectl get pods", "", "exit 1: OOMKilled").
			AddRow("tcl-2", "shell", "tool", "error", "ag-2", "Kubectl Agent",
				"row-B", "sess-B", "Disk pressure", "acc-1", 3.1, now, "df -h", "timeout after 30s", ""))

	filter := UsageMetricsFilter{AccountIDs: []string{"acc-1"}, StartDate: now.Add(-24 * time.Hour), EndDate: now}

	out, err := dao.ListToolCalls(filter, "shell", []string{"fail", "error", "terminated"}, 100)
	require.NoError(t, err)
	require.NoError(t, mock.ExpectationsWereMet())

	assert.Equal(t, "shell", out.ToolName)
	require.Len(t, out.Rows, 2)
	assert.Equal(t, "row-A", out.Rows[0].ConversationID) // conversation id cross-link
	assert.Equal(t, "sess-A", out.Rows[0].SessionID)
	raw, err := json.Marshal(out.Rows[0])
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"conversation_id":"row-A"`)
	assert.Contains(t, string(raw), `"session_id":"sess-A"`)
	assert.Equal(t, "exit 1: OOMKilled", out.Rows[0].Stderr)
	assert.Equal(t, "timeout after 30s", out.Rows[1].Response)
}

// TestListToolCalls_NoToolName short-circuits without a query.
func TestListToolCalls_NoToolName(t *testing.T) {
	dao := &Store{}
	out, err := dao.ListToolCalls(UsageMetricsFilter{AccountIDs: []string{"acc-1"}}, "", nil, 100)
	require.NoError(t, err)
	assert.Empty(t, out.Rows)
}

func TestSortToolRows_ErrorsRanksByRateThenCount(t *testing.T) {
	rows := []ToolUsageRow{
		{ToolName: "kubectl_execute", Calls: 465, ErrorCount: 107, ErrorRatePct: 23},
		{ToolName: "shell_execute", Calls: 896, ErrorCount: 76, ErrorRatePct: 8},
		{ToolName: "gcloud_execute", Calls: 55, ErrorCount: 17, ErrorRatePct: 31},
		{ToolName: "helm_execute", Calls: 100, ErrorCount: 23, ErrorRatePct: 23},
	}
	sortToolRows(rows, "errors")
	got := []string{rows[0].ToolName, rows[1].ToolName, rows[2].ToolName, rows[3].ToolName}
	want := []string{"gcloud_execute", "kubectl_execute", "helm_execute", "shell_execute"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("order = %v, want %v", got, want)
		}
	}
}

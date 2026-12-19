package query

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func bin(col string, op BinaryWhereClauseType, v any) QueryWhereClause {
	return QueryWhereClause{Binary: BinaryWhereClause{col: {op: v}}}
}

func orOf(clauses ...QueryWhereClause) QueryWhereClause {
	return QueryWhereClause{Binary: BinaryWhereClause{}, Or: clauses}
}

func notOf(c QueryWhereClause) QueryWhereClause {
	return QueryWhereClause{Binary: BinaryWhereClause{}, Not: &c}
}

func splitTestSQL(t *testing.T, table string, columns []QueryColumn, where QueryWhereClause) (string, error) {
	t.Helper()
	req := QueryRequest{Table: table, Columns: columns, Where: where, Limit: 10}
	return generateSqlQuery(superAdminCtx(), "", req, table_metadata[table], "")
}

// --- the helper ---

func TestSplitWhereByColumns_MixedOrStaysWhole(t *testing.T) {
	where := orOf(bin("a", Eq, 1), bin("b", Eq, 2))
	matched, remaining := splitWhereByColumns(where, []string{"a"})

	assert.False(t, hasFilters(matched), "a OR b must not become a AND b")
	require.Len(t, remaining.Or, 2)
}

func TestSplitWhereByColumns_MixedNotStaysWhole(t *testing.T) {
	where := notOf(QueryWhereClause{Binary: BinaryWhereClause{"a": {Eq: 1}, "b": {Eq: 2}}})
	matched, remaining := splitWhereByColumns(where, []string{"a"})

	assert.False(t, hasFilters(matched), "NOT(a AND b) must not become NOT a AND NOT b")
	require.NotNil(t, remaining.Not)
	assert.Len(t, remaining.Not.Binary, 2)
}

func TestSplitWhereByColumns_PureOrAndNotMove(t *testing.T) {
	where := QueryWhereClause{
		Binary: BinaryWhereClause{"b": {Eq: 3}},
		Or:     []QueryWhereClause{bin("a", Eq, 1), bin("a", Eq, 2)},
		Not:    &QueryWhereClause{Binary: BinaryWhereClause{"a": {Eq: 9}}},
	}
	matched, remaining := splitWhereByColumns(where, []string{"a"})

	assert.Len(t, matched.Or, 2)
	assert.NotNil(t, matched.Not)
	assert.Equal(t, BinaryWhereClause{"b": {Eq: 3}}, remaining.Binary)
	assert.Empty(t, remaining.Or)
	assert.Nil(t, remaining.Not)
}

func TestSplitWhereByColumns_AndSplitsPerChild(t *testing.T) {
	where := QueryWhereClause{Binary: BinaryWhereClause{}, And: []QueryWhereClause{bin("a", Eq, 1), bin("b", Eq, 2)}}
	matched, remaining := splitWhereByColumns(where, []string{"a"})

	require.Len(t, matched.And, 1)
	assert.Contains(t, matched.And[0].Binary, "a")
	require.Len(t, remaining.And, 1)
	assert.Contains(t, remaining.And[0].Binary, "b")
}

// --- resource_details_v2: spend_date ---

// The outer spend_date is a constant placeholder, so a spend_date filter in a
// mixed _or can't be evaluated anywhere correctly. It used to be split into
// spend_date AND name.
func TestResourceDetails_RejectsSpendDateInMixedOr(t *testing.T) {
	_, err := splitTestSQL(t, "resource_details_v2", cols("id"),
		orOf(bin("spend_date", Gte, "2026-01-01"), bin("name", Eq, "x")))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "spend_date")
}

func TestResourceDetails_TopLevelSpendDateStillPushedDown(t *testing.T) {
	sql, err := splitTestSQL(t, "resource_details_v2", cols("id", "spend_amount"), QueryWhereClause{Binary: BinaryWhereClause{
		"id":         {Eq: "r1"},
		"spend_date": {Gte: "2026-01-01"},
	}})
	require.NoError(t, err)

	spendSub := sql[strings.Index(sql, "FROM (SELECT cloud_resource_id"):strings.Index(sql, "GROUP BY cloud_resource_id")]
	assert.Contains(t, spendSub, "spend_date >= '2026-01-01'")
	assert.Equal(t, 1, strings.Count(sql, "spend_date >= "), "spend_date must not also reach the outer WHERE")
}

// --- cloud_resources_list_v2: crColumns / metric ---

// name is pushed into cr_base; namespace is evaluated outside it. An OR of the
// two used to put name ILIKE in cr_base and namespace outside, ANDing them.
func TestCloudResourcesList_MixedOrKeptInOuterWhere(t *testing.T) {
	sql, err := splitTestSQL(t, "cloud_resources_list_v2", cols("id", "name"),
		orOf(bin("name", ILike, "%web%"), bin("namespace", Eq, "prod")))
	require.NoError(t, err)

	cte := sql[:strings.Index(sql, "FROM cr_base cr")]
	assert.NotContains(t, cte, "ILIKE '%web%'", "half of the OR must not be pushed into cr_base")
	assert.Regexp(t, `\(name ILIKE '%web%'\)\s*OR\s*\(namespace = 'prod'\)`, sql)
}

func TestCloudResourcesList_PureCrOrStillPushedDown(t *testing.T) {
	sql, err := splitTestSQL(t, "cloud_resources_list_v2", cols("id", "name"),
		orOf(bin("name", ILike, "%web%"), bin("resourse_id", ILike, "%web%")))
	require.NoError(t, err)

	cte := sql[:strings.Index(sql, "FROM cr_base cr")]
	assert.Contains(t, cte, "name ILIKE '%web%'")
	assert.Contains(t, cte, "resourse_id ILIKE '%web%'")
}

// ip_address lets a VM search do a partial match on the IP meta carries, under
// either naming generation. meta's own _contains/@> only matches a complete
// value, so a search for part of an IP returned no VMs (#43830).
func TestCloudResourcesList_IpAddressPartialMatchPushedDown(t *testing.T) {
	sql, err := splitTestSQL(t, "cloud_resources_list_v2", cols("id", "name"),
		orOf(bin("name", ILike, "%web%"), bin("ip_address", ILike, "%172.31.0%")))
	require.NoError(t, err)

	cte := sql[:strings.Index(sql, "FROM cr_base cr")]
	assert.Contains(t, cte, "concat_ws(' ', meta->>'PrivateIpAddress', meta->>'private_ip', meta->>'PublicIpAddress', meta->>'public_ip') ILIKE '%172.31.0%'")
}

func TestCloudResourcesList_RejectsMetricInMixedOr(t *testing.T) {
	_, err := splitTestSQL(t, "cloud_resources_list_v2", cols("id"),
		orOf(bin("metric", Eq, "cpu"), bin("name", Eq, "x")))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "metric")
}

// --- llm_conversation_list_v2: extract_event_ids_from_title / event_status ---

func TestConversationList_RejectsEventStatusInMixedOr(t *testing.T) {
	_, err := splitTestSQL(t, "llm_conversation_list_v2", cols("id", "title"),
		orOf(bin("event_status", Eq, "Open"), titleSearch("%foo%")))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "event_status")
}

// A flag the generator reads only from the top level used to be silently
// dropped when it arrived under _or (even with nothing else in the OR).
func TestConversationList_RejectsNestedFlag(t *testing.T) {
	_, err := splitTestSQL(t, "llm_conversation_list_v2", cols("id", "title"),
		orOf(bin("event_status", Eq, "Open"), bin("event_status", Eq, "Closed")))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "top-level")
}

func TestConversationList_TopLevelFlagsStillApply(t *testing.T) {
	sql, err := splitTestSQL(t, "llm_conversation_list_v2", cols("id", "title"), QueryWhereClause{Binary: BinaryWhereClause{
		"extract_event_ids_from_title": {Eq: true},
		"event_status":                 {Eq: "Open"},
	}})
	require.NoError(t, err)

	assert.Contains(t, sql, "AND c.title ~ '[0-9a-f]{8}")
	assert.Contains(t, sql, "AND e.status = 'Open'")
}

// --- llm_conversation_groupings_v2: message_created_at + flags ---

func TestConversationGroupings_RejectsMessageCreatedAtInMixedOr(t *testing.T) {
	_, err := splitTestSQL(t, "llm_conversation_groupings_v2", []QueryColumn{{Name: "count"}},
		orOf(bin("message_created_at", Gte, "2026-01-01"), titleSearch("%foo%")))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "message_created_at")
}

func TestConversationGroupings_PureMessageCreatedAtOrGoesIntoExists(t *testing.T) {
	sql, err := splitTestSQL(t, "llm_conversation_groupings_v2", []QueryColumn{{Name: "count"}},
		orOf(bin("message_created_at", Lte, "2026-01-01"), bin("message_created_at", Gte, "2026-06-01")))
	require.NoError(t, err)

	exists := sql[strings.Index(sql, "AND EXISTS (SELECT 1 FROM llm_conversation_messages m"):]
	assert.Regexp(t, `m\.created_at <= '2026-01-01'.*OR.*m\.created_at >= '2026-06-01'`, exists)
}

func TestConversationGroupings_RejectsEventStatusInMixedOr(t *testing.T) {
	_, err := splitTestSQL(t, "llm_conversation_groupings_v2", []QueryColumn{{Name: "count"}},
		orOf(bin("event_status", Eq, "Open"), titleSearch("%foo%")))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "event_status")
}

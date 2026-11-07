package query

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func recSearch(pattern string) QueryWhereClause {
	return QueryWhereClause{Binary: BinaryWhereClause{recommendationSearchColumn: {ILike: pattern}}}
}

func recSQL(t *testing.T, table string, req QueryRequest) string {
	t.Helper()
	req.Table = table
	sql, err := generateSqlQuery(superAdminCtx(), "", req, table_metadata[table], "")
	require.NoError(t, err)
	return sql
}

const (
	searchByObjectId = "SELECT rs.id FROM recommendation rs\n\t\t\t\tWHERE rs.account_object_id ILIKE '%pod%'"
	searchByName     = "WHERE crs.is_active = true AND crs.name ILIKE '%pod%'"
)

// The list page: no window, so the search narrows the scan itself and the
// cloud_resourses join is not needed to evaluate it (#43351).
func TestRecommendationSearch_ListLeanPathPushesDown(t *testing.T) {
	sql := recSQL(t, "recommendations_v2", QueryRequest{
		Columns: cols("id", "account_object_id", "resource_name"),
		Where:   recSearch("%pod%"),
		Limit:   10,
	})

	assert.Contains(t, sql, "AND r.id IN (")
	assert.Contains(t, sql, searchByObjectId)
	assert.Contains(t, sql, "UNION")
	assert.Contains(t, sql, searchByName)
	assert.NotContains(t, sql, "resource_name ILIKE", "the old join-dependent OR must be gone")
	assert.NotContains(t, sql, " search ", "the pseudo-column must not reach the outer WHERE")
}

// is_primary_recommendation is a window over the account's recommendations.
// Filtering before the window would rank only the matches and could crown a
// different primary, so the search goes on the outer select instead.
func TestRecommendationSearch_ListWindowPathFiltersAfterRanking(t *testing.T) {
	sql := recSQL(t, "recommendations_v2", QueryRequest{
		Columns: cols("id", "is_primary_recommendation"),
		Where:   recSearch("%pod%"),
		Limit:   10,
	})

	cte := sql[:strings.Index(sql, "FROM all_recommendations a")]
	assert.NotContains(t, cte, searchByObjectId, "search must not run inside the ranked CTE")
	assert.Contains(t, sql, "FROM all_recommendations a\n\t\t\t\t\tWHERE a.id IN (")
}

// The count query shares the list's WHERE. With search instead of the
// resource_name OR, it takes the fast path (no join, no window).
func TestRecommendationSearch_CountTakesFastPath(t *testing.T) {
	sql := recSQL(t, "recommendation_groupings_v2", QueryRequest{
		Columns: []QueryColumn{{Name: "count"}},
		Where:   recSearch("%pod%"),
	})

	assert.Contains(t, sql, "TRUE AS is_primary_recommendation", "fast path")
	assert.NotContains(t, sql, "ROW_NUMBER()")
	assert.NotContains(t, sql, "LEFT JOIN cloud_resourses cr")
	assert.Contains(t, sql, "AND r.id IN (")
}

func TestRecommendationSearch_GroupingsWindowPathFiltersAfterRanking(t *testing.T) {
	sql := recSQL(t, "recommendation_groupings_v2", QueryRequest{
		Columns: []QueryColumn{{Name: "sum_estimated_savings"}},
		Where:   recSearch("%pod%"),
	})

	cte := sql[:strings.Index(sql, "FROM all_recommendations a")]
	assert.NotContains(t, cte, searchByObjectId)
	assert.Contains(t, sql, "FROM all_recommendations a\n\t\tWHERE a.id IN (")
}

// The security layer and the frontend nest filters under _and; search is
// found there too, and sibling filters stay in place.
func TestRecommendationSearch_UnderAndKeepsSiblings(t *testing.T) {
	where := QueryWhereClause{Binary: BinaryWhereClause{}, And: []QueryWhereClause{
		recSearch("%pod%"),
		{Binary: BinaryWhereClause{"severity": {Eq: "High"}}},
	}}
	sql := recSQL(t, "recommendations_v2", QueryRequest{Columns: cols("id", "severity"), Where: where, Limit: 10})

	assert.Contains(t, sql, searchByObjectId)
	assert.Contains(t, sql, "severity = 'High'")
}

func TestRecommendationSearch_TenantScopesBothBranches(t *testing.T) {
	req := QueryRequest{Where: recSearch("%pod%")}
	search, err := extractRecommendationSearch(&req, nsTestTenant)
	require.NoError(t, err)
	got := search("r.id")

	assert.Contains(t, got, "rs.account_object_id ILIKE '%pod%' AND rs.tenant_id = '"+nsTestTenant+"'")
	assert.Contains(t, got, "crs.name ILIKE '%pod%' AND crs.tenant = '"+nsTestTenant+"' AND rs.tenant_id = '"+nsTestTenant+"'")
}

func TestRecommendationSearch_QuotesThePattern(t *testing.T) {
	req := QueryRequest{Where: recSearch("%a'; DROP TABLE recommendation; --%")}
	search, err := extractRecommendationSearch(&req, "")
	require.NoError(t, err)

	assert.Contains(t, search("r.id"), "ILIKE '%a''; DROP TABLE recommendation; --%'")
}

// OR-ing search with another filter can't be honoured by this rewrite. It is
// rejected, not silently turned into an AND (the bug class from #43351).
func TestRecommendationSearch_RejectsWhatItCannotHonour(t *testing.T) {
	cases := map[string]QueryWhereClause{
		"inside _or": {Binary: BinaryWhereClause{}, Or: []QueryWhereClause{
			recSearch("%pod%"), {Binary: BinaryWhereClause{"severity": {Eq: "High"}}},
		}},
		"inside _not":                  {Binary: BinaryWhereClause{}, Not: &QueryWhereClause{Binary: BinaryWhereClause{recommendationSearchColumn: {ILike: "%pod%"}}}},
		"operator other than _ilike":   {Binary: BinaryWhereClause{recommendationSearchColumn: {Eq: "pod"}}},
		"_ilike plus another operator": {Binary: BinaryWhereClause{recommendationSearchColumn: {ILike: "%pod%", NLike: "%x%"}}},
		"given twice": {Binary: BinaryWhereClause{recommendationSearchColumn: {ILike: "%a%"}}, And: []QueryWhereClause{
			recSearch("%b%"),
		}},
	}
	for name, where := range cases {
		t.Run(name, func(t *testing.T) {
			req := QueryRequest{Where: where}
			_, err := extractRecommendationSearch(&req, "")
			assert.Error(t, err)
		})
	}
}

func TestRecommendationSearch_AbsentIsNoop(t *testing.T) {
	req := QueryRequest{Where: QueryWhereClause{Binary: BinaryWhereClause{"severity": {Eq: "High"}}}}
	search, err := extractRecommendationSearch(&req, "")
	require.NoError(t, err)
	assert.Nil(t, search)
}

package query

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpendWindowsSQL(t *testing.T) {
	td, ok := GetTableMetadata("spend_windows_v2")
	require.True(t, ok)

	generate := func(columns []string, where QueryWhereClause) string {
		q, err := GenerateSqlQuery(superAdminCtx(), "", QueryRequest{
			Table:   "spend_windows_v2",
			Columns: cols(columns...),
			Where:   where,
		}, td)
		require.NoError(t, err)
		return q
	}
	securityScope := QueryWhereClause{And: []QueryWhereClause{
		{Binary: BinaryWhereClause{"tenant_id": {Eq: "t1"}}},
		{Binary: BinaryWhereClause{"account_id": {In: []string{"a1", "a2"}}}},
	}}

	t.Run("the account grain keeps the scan on the indexed columns", func(t *testing.T) {
		q := generate([]string{"account_id", "currency_type", "mtd_spend", "lm_full_spend", "projected_month_end"}, securityScope)
		assert.Equal(t, 1, strings.Count(q, "FROM spends"))
		assert.NotContains(t, q, "nb_service_name", "no service expression unless a service column is read")
		assert.Contains(t, q, "s.date >= p.lm_start", "two months scanned when year to date is not read")
		assert.Contains(t, q, "s.tenant = 't1'")
		assert.Contains(t, q, "s.cloud_account IN ('a1','a2')", "the security layer's []string account scope is pushed down")
		assert.Contains(t, q, "account_id IN ('a1','a2')", "and still enforced on the outer query")
	})

	t.Run("year to date adds one grouped sum of spend rows, only when read", func(t *testing.T) {
		q := generate([]string{"account_id", "ytd_spend"}, securityScope)
		assert.Equal(t, 2, strings.Count(q, "FROM spends"))
		assert.Contains(t, q, "s.exclude_aggregate = false AND s.date >= p.y_start AND s.date < p.lm_start")
		assert.Equal(t, 2, strings.Count(q, "s.cloud_account IN ('a1','a2')"), "both scans carry the account scope")
		assert.NotContains(t, generate([]string{"account_id", "mtd_spend"}, securityScope), "ytd_prior")
	})

	t.Run("the top mover adds a service scan only when read", func(t *testing.T) {
		q := generate([]string{"account_id", "top_mover_service", "top_mover_delta"}, securityScope)
		assert.Equal(t, 2, strings.Count(q, "FROM spends"))
		assert.Contains(t, q, "nb_service_name")
		assert.Contains(t, q, "LEFT JOIN mover mv")
	})

	t.Run("a service column switches to the service grain", func(t *testing.T) {
		byColumn := generate([]string{"account_id", "resource_service_name", "mtd_spend"}, securityScope)
		assert.Contains(t, byColumn, "row_number() OVER")
		assert.NotContains(t, byColumn, "p.y_start, p.lm_start")

		where := QueryWhereClause{And: append([]QueryWhereClause{}, securityScope.And...)}
		where.And = append(where.And, QueryWhereClause{Binary: BinaryWhereClause{"service_rank": {Lte: 5}}})
		byFilter := generate([]string{"account_id", "mtd_spend"}, where)
		assert.Contains(t, byFilter, "row_number() OVER")
	})

	t.Run("sorting without named columns stays on the account grain", func(t *testing.T) {
		q, err := GenerateSqlQuery(superAdminCtx(), "", QueryRequest{
			Table:   "spend_windows_v2",
			Where:   securityScope,
			OrderBy: []QueryOrderBy{{Column: "mtd_spend", Order: "desc"}},
		}, td)
		require.NoError(t, err)
		assert.NotContains(t, q, "row_number() OVER")
	})
}

func TestSpendWindowsMonthFilter(t *testing.T) {
	prevNow := spendWindowsNow
	spendWindowsNow = func() time.Time { return time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC) }
	defer func() { spendWindowsNow = prevNow }()

	td, ok := GetTableMetadata("spend_windows_v2")
	require.True(t, ok)
	generate := func(month any) (string, error) {
		return GenerateSqlQuery(superAdminCtx(), "", QueryRequest{
			Table:   "spend_windows_v2",
			Columns: cols("account_id", "mtd_spend"),
			Where: QueryWhereClause{And: []QueryWhereClause{
				{Binary: BinaryWhereClause{"tenant_id": {Eq: "t1"}}},
				{Binary: BinaryWhereClause{"month": {Eq: month}}},
			}},
		}, td)
	}

	q, err := generate("2026-09")
	require.NoError(t, err)
	assert.Contains(t, q, "SELECT DATE '2026-09-01' AS m")
	assert.NotContains(t, q, "month =", "the month is an anchor, not a column")

	request := QueryRequest{Table: "spend_windows_v2", Columns: cols("account_id"), Where: QueryWhereClause{And: []QueryWhereClause{
		{Binary: BinaryWhereClause{"month": {Eq: "2026-09"}}},
	}}}
	for range 2 {
		q, err := GenerateSqlQuery(superAdminCtx(), "", request, td)
		require.NoError(t, err)
		assert.Contains(t, q, "DATE '2026-09-01'", "the caller's request keeps its month")
	}

	for _, bad := range []any{"2026-9", "Sep 2026", "2026-09-01", 202609, "2026-09'; --", "0000-01"} {
		_, err := generate(bad)
		assert.Error(t, err, "%v", bad)
	}
	_, err = generate("2026-12")
	assert.ErrorContains(t, err, "has not started")

	for _, table := range []string{"spend_tag_keys_v2", "spend_tag_values_v2", "spend_tag_resources_v2"} {
		td, ok := GetTableMetadata(table)
		require.True(t, ok)
		where := QueryWhereClause{And: []QueryWhereClause{
			{Binary: BinaryWhereClause{"tenant_id": {Eq: "t1"}}},
			{Binary: BinaryWhereClause{"month": {Eq: "2026-09"}}},
		}}
		if table != "spend_tag_keys_v2" {
			where.And = append(where.And, QueryWhereClause{Binary: BinaryWhereClause{"tag_key": {Eq: "team"}}})
		}
		if table == "spend_tag_resources_v2" {
			where.And = append(where.And, QueryWhereClause{Binary: BinaryWhereClause{"resource_service_name": {Eq: "EC2"}}})
		}
		q, err := GenerateSqlQuery(superAdminCtx(), "", QueryRequest{Table: table, Columns: cols("account_id"), Where: where}, td)
		require.NoError(t, err, table)
		assert.Contains(t, q, "SELECT DATE '2026-09-01' AS m", table)
	}
}

func TestExtractFilterSQLAcceptsStringSlices(t *testing.T) {
	request := QueryRequest{Where: QueryWhereClause{And: []QueryWhereClause{
		{Binary: BinaryWhereClause{"account_id": {In: []string{"a1", "a2"}}}},
	}}}
	assert.Equal(t, " AND cloud_account IN ('a1','a2')", extractFilterSQL(&request, "account_id", "cloud_account"))
	assert.Len(t, request.Where.And[0].Binary, 1, "a filter found under _and stays on the outer query")
}

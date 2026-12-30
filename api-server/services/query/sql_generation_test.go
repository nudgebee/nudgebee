package query

import (
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---- Helpers ----

func superAdminCtx() *security.RequestContext {
	return security.NewRequestContextForSuperAdmin(nil, nil, nil)
}

func newNormalTable() TableDefinition {
	return TableDefinition{
		Type:                Normal,
		Source:              database.Metastore,
		Def:                 "users",
		Name:                "users_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"id":         {Type: ColumnDefinitionTypeString},
			"tenant_id":  {Type: ColumnDefinitionTypeString},
			"account_id": {Type: ColumnDefinitionTypeString},
			"name":       {Type: ColumnDefinitionTypeString},
			"age":        {Type: ColumnDefinitionTypeInt},
			"score":      {Type: ColumnDefinitionTypeFloat},
			"created_at": {Type: ColumnDefinitionTypeDatetime},
			"is_active":  {Type: ColumnDefinitionTypeBoolean},
			"tags":       {Type: ColumnDefinitionTypeJson},
		},
	}
}

func newAggregateTable() TableDefinition {
	return TableDefinition{
		Type:                Aggregate,
		Source:              database.Metastore,
		Def:                 "orders",
		Name:                "order_groupings_v2",
		TenantIdColumnName:  "tenant_id",
		AccountIdColumnName: "account_id",
		Columns: map[string]ColumnDefinition{
			"tenant_id":   {Type: ColumnDefinitionTypeString},
			"account_id":  {Type: ColumnDefinitionTypeString},
			"status":      {Type: ColumnDefinitionTypeString},
			"category":    {Type: ColumnDefinitionTypeString},
			"created_at":  {Type: ColumnDefinitionTypeDatetime},
			"order_count": {Type: ColumnDefinitionTypeInt, Def: "count(*)", IsAggregated: true},
			"total_value": {Type: ColumnDefinitionTypeFloat, Def: "sum(value)", IsAggregated: true},
			"avg_value":   {Type: ColumnDefinitionTypeFloat, Def: "avg(value)", IsAggregated: true},
			"max_value":   {Type: ColumnDefinitionTypeFloat, Def: "max(value)", IsAggregated: true},
			"min_value":   {Type: ColumnDefinitionTypeFloat, Def: "min(value)", IsAggregated: true},
		},
	}
}

func cols(names ...string) []QueryColumn {
	out := make([]QueryColumn, len(names))
	for i, n := range names {
		out[i] = QueryColumn{Name: n}
	}
	return out
}

// ---- Normal Table SELECT Tests ----

func TestSQLGen_NormalTable_BasicSelect(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id", "name"),
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	assert.Contains(t, sql, "SELECT")
	assert.Contains(t, sql, "AS id")
	assert.Contains(t, sql, "AS name")
	assert.Contains(t, sql, "FROM users")
	assert.Contains(t, sql, "LIMIT 10")
	// Normal table with no aggregated columns => no GROUP BY
	assert.NotContains(t, sql, "GROUP BY")
}

func TestSQLGen_NormalTable_DefaultLimit(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "LIMIT 1000")
}

func TestSQLGen_NormalTable_Offset(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Limit:   10,
		Offset:  20,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "LIMIT 10")
	assert.Contains(t, sql, "OFFSET 20")
}

// ---- WHERE Clause Tests ----

func TestSQLGen_Where_Eq(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"name": {Eq: "alice"},
			},
		},
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "name = 'alice'")
}

func TestSQLGen_Where_Neq(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"name": {Nq: "bob"},
			},
		},
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "name != 'bob'")
}

func TestSQLGen_Where_Lt_Gt_Lte_Gte(t *testing.T) {
	td := newNormalTable()
	tests := []struct {
		op       BinaryWhereClauseType
		expected string
	}{
		{Lt, "age < 30"},
		{Gt, "age > 10"},
		{Lte, "age <= 50"},
		{Gte, "age >= 18"},
	}
	for _, tt := range tests {
		t.Run(string(tt.op), func(t *testing.T) {
			var val any
			switch tt.op {
			case Lt:
				val = 30
			case Gt:
				val = 10
			case Lte:
				val = 50
			case Gte:
				val = 18
			}
			req := QueryRequest{
				Table:   "users_v2",
				Columns: cols("id"),
				Where: QueryWhereClause{
					Binary: BinaryWhereClause{
						"age": {tt.op: val},
					},
				},
			}
			sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
			require.NoError(t, err)
			assert.Contains(t, sql, tt.expected)
		})
	}
}

func TestSQLGen_Where_In(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"name": {In: []string{"alice", "bob", "charlie"}},
			},
		},
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "name IN ('alice','bob','charlie')")
}

func TestSQLGen_Where_NotIn(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"name": {NotIn: []string{"deleted", "banned"}},
			},
		},
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "name NOT IN ('deleted','banned')")
}

func TestSQLGen_Where_Like(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"name": {Like: "%alice%"},
			},
		},
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "name LIKE '%alice%'")
}

func TestSQLGen_Where_ILike(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"name": {ILike: "%alice%"},
			},
		},
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "name ILIKE '%alice%'")
}

func TestSQLGen_Where_IsNull(t *testing.T) {
	td := newNormalTable()
	t.Run("is_null_true", func(t *testing.T) {
		req := QueryRequest{
			Table:   "users_v2",
			Columns: cols("id"),
			Where: QueryWhereClause{
				Binary: BinaryWhereClause{
					"name": {IsNull: true},
				},
			},
		}
		sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
		require.NoError(t, err)
		assert.Contains(t, sql, "name IS NULL")
	})
	t.Run("is_null_false", func(t *testing.T) {
		req := QueryRequest{
			Table:   "users_v2",
			Columns: cols("id"),
			Where: QueryWhereClause{
				Binary: BinaryWhereClause{
					"name": {IsNull: false},
				},
			},
		}
		sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
		require.NoError(t, err)
		assert.Contains(t, sql, "name IS NOT NULL")
	})
}

func TestSQLGen_Where_Between(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"age": {Between: map[string]any{"_gte": 18, "_lte": 65}},
			},
		},
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "age >=")
	assert.Contains(t, sql, "age <=")
}

func TestSQLGen_Where_DatetimeComparison(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"created_at": {Gte: "2025-01-01T00:00:00Z"},
			},
		},
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "created_at >=")
	assert.Contains(t, sql, "2025-01-01T00:00:00Z")
}

func TestSQLGen_Where_EmptyInClause(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"name": {In: []string{}},
			},
		},
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	// Empty IN should produce "true" rather than an empty IN clause
	assert.Contains(t, sql, "true")
}

// ---- Composite WHERE (AND / OR / NOT) ----

func TestSQLGen_Where_And(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			And: []QueryWhereClause{
				{Binary: BinaryWhereClause{"name": {Eq: "alice"}}},
				{Binary: BinaryWhereClause{"age": {Gte: 18}}},
			},
		},
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "AND")
	assert.Contains(t, sql, "name = 'alice'")
	assert.Contains(t, sql, "age >= 18")
}

func TestSQLGen_Where_Or(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Or: []QueryWhereClause{
				{Binary: BinaryWhereClause{"name": {Eq: "alice"}}},
				{Binary: BinaryWhereClause{"name": {Eq: "bob"}}},
			},
		},
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "OR")
}

func TestSQLGen_Where_Not(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Not: &QueryWhereClause{
				Binary: BinaryWhereClause{"name": {Eq: "banned"}},
			},
		},
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "NOT")
	assert.Contains(t, sql, "name = 'banned'")
}

func TestSQLGen_Where_NestedAndOr(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			And: []QueryWhereClause{
				{Binary: BinaryWhereClause{"tenant_id": {Eq: "t1"}}},
				{
					Or: []QueryWhereClause{
						{Binary: BinaryWhereClause{"name": {Eq: "alice"}}},
						{Binary: BinaryWhereClause{"name": {Eq: "bob"}}},
					},
				},
			},
		},
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "AND")
	assert.Contains(t, sql, "OR")
}

// ---- Aggregate Table Tests ----

func TestSQLGen_AggregateTable_AutoGroupBy(t *testing.T) {
	td := newAggregateTable()
	req := QueryRequest{
		Table:   "order_groupings_v2",
		Columns: cols("status", "order_count", "total_value"),
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	assert.Contains(t, sql, "GROUP BY")
	assert.Contains(t, sql, "count(*) AS order_count")
	assert.Contains(t, sql, "sum(value) AS total_value")
	// status should be in GROUP BY (non-aggregated), but order_count/total_value should NOT
	groupByIdx := strings.Index(sql, "GROUP BY")
	groupByClause := sql[groupByIdx:]
	assert.Contains(t, groupByClause, "status")
	assert.NotContains(t, groupByClause, "count(*)")
	assert.NotContains(t, groupByClause, "sum(value)")
}

func TestSQLGen_AggregateTable_ExplicitGroupBy(t *testing.T) {
	td := newAggregateTable()
	req := QueryRequest{
		Table:   "order_groupings_v2",
		Columns: cols("status", "category", "order_count"),
		GroupBy: []string{"status", "category"},
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "GROUP BY")
}

func TestSQLGen_AggregateTable_OrderByAggregatedColumn(t *testing.T) {
	td := newAggregateTable()
	req := QueryRequest{
		Table:   "order_groupings_v2",
		Columns: cols("status", "order_count"),
		OrderBy: []QueryOrderBy{{Column: "order_count", Order: Desc}},
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "ORDER BY order_count")
	assert.Contains(t, sql, "DESC")
}

func TestSQLGen_AggregateTable_OrderByNonGroupedColumn(t *testing.T) {
	td := newAggregateTable()
	// When sorting by a column not in GROUP BY and not aggregated, it should be wrapped in MAX()
	req := QueryRequest{
		Table:   "order_groupings_v2",
		Columns: cols("status", "order_count"),
		OrderBy: []QueryOrderBy{{Column: "category", Order: Asc}},
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "MAX(category)")
}

func TestSQLGen_AggregateTable_Having(t *testing.T) {
	td := newAggregateTable()
	req := QueryRequest{
		Table:   "order_groupings_v2",
		Columns: cols("status", "order_count"),
		Having: QueryWhereClause{
			Binary: BinaryWhereClause{
				"status": {Eq: "active"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "HAVING")
	assert.Contains(t, sql, "status = 'active'")
}

func TestSQLGen_AggregateTable_Having_AggregatedColumn(t *testing.T) {
	td := newAggregateTable()
	req := QueryRequest{
		Table:   "order_groupings_v2",
		Columns: cols("status", "order_count"),
		Having: QueryWhereClause{
			Binary: BinaryWhereClause{
				"order_count": {Eq: 5},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "HAVING")
	assert.Contains(t, sql, "count(*)")
}

func TestSQLGen_AggregateTable_CountDistinct(t *testing.T) {
	td := newAggregateTable()
	req := QueryRequest{
		Table: "order_groupings_v2",
		Columns: []QueryColumn{
			{Name: "status"},
			{Name: "order_count", Expr: "distinct", Args: []string{"category"}},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "count(DISTINCT")
}

// ---- Column Def Mapping Tests ----

func TestSQLGen_ColumnDef_MapsVirtualToActual(t *testing.T) {
	td := TableDefinition{
		Type:   Normal,
		Source: database.Metastore,
		Def:    "cloud_resources",
		Name:   "test_v2",
		Columns: map[string]ColumnDefinition{
			"account_id": {Type: ColumnDefinitionTypeString, Def: "cloud_account_id"},
			"name":       {Type: ColumnDefinitionTypeString, Def: "resource_name"},
		},
	}
	req := QueryRequest{
		Table:   "test_v2",
		Columns: cols("account_id", "name"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"account_id": {Eq: "acc-123"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "cloud_account_id")
	assert.Contains(t, sql, "resource_name")
	assert.Contains(t, sql, "AS account_id")
	assert.Contains(t, sql, "AS name")
}

func TestSQLGen_ColumnDef_WhereDef(t *testing.T) {
	td := TableDefinition{
		Type:   Normal,
		Source: database.Metastore,
		Def:    "test_table",
		Name:   "test_v2",
		Columns: map[string]ColumnDefinition{
			"search": {Type: ColumnDefinitionTypeString, Def: "display_text", WhereDef: "lower(search_index)"},
		},
	}
	req := QueryRequest{
		Table:   "test_v2",
		Columns: cols("search"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"search": {Like: "%test%"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	// SELECT should use Def
	assert.Contains(t, sql, "display_text")
	// WHERE should use WhereDef
	assert.Contains(t, sql, "lower(search_index)")
}

// ---- Date Truncation Tests ----

func TestSQLGen_DateTruncation_InGroupBy(t *testing.T) {
	td := newAggregateTable()
	req := QueryRequest{
		Table: "order_groupings_v2",
		Columns: []QueryColumn{
			{Name: "created_at"},
			{Name: "order_count"},
		},
		GroupBy: []string{"created_at"},
		Limit:   10,
	}
	// When a datetime column is in GroupBy without explicit expr, it should default to date_unit=day
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "DATE_TRUNC")
}

func TestSQLGen_DateTruncation_ExplicitHour(t *testing.T) {
	td := newAggregateTable()
	req := QueryRequest{
		Table: "order_groupings_v2",
		Columns: []QueryColumn{
			{Name: "created_at", Expr: "date_unit", Args: []string{"hour"}},
			{Name: "order_count"},
		},
		GroupBy: []string{"created_at"},
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "DATE_TRUNC('hour'")
}

// ---- OrderBy Tests ----

func TestSQLGen_OrderBy_Asc(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id", "name"),
		OrderBy: []QueryOrderBy{{Column: "name", Order: Asc}},
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "ORDER BY name  ASC")
}

func TestSQLGen_OrderBy_DescNullsLast(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id", "name"),
		OrderBy: []QueryOrderBy{{Column: "name", Order: DescNullsLast}},
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "DESC")
	assert.Contains(t, sql, "NULLS LAST")
}

func TestSQLGen_OrderBy_MultipleColumns(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id", "name", "age"),
		OrderBy: []QueryOrderBy{
			{Column: "name", Order: Asc},
			{Column: "age", Order: Desc},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	nameIdx := strings.Index(sql, "name  ASC")
	ageIdx := strings.Index(sql, "age  DESC")
	assert.Greater(t, ageIdx, nameIdx, "name should appear before age in ORDER BY")
}

// ---- Error Cases ----

func TestSQLGen_Error_UnknownColumn(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id", "nonexistent_column"),
		Limit:   10,
	}
	_, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "nonexistent_column")
}

func TestSQLGen_Error_AggregatedColumnInWhere(t *testing.T) {
	td := newAggregateTable()
	req := QueryRequest{
		Table:   "order_groupings_v2",
		Columns: cols("status", "order_count"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"order_count": {Gt: 5},
			},
		},
		Limit: 10,
	}
	_, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "aggregated")
}

func TestSQLGen_Error_AggregatedColumnInGroupBy(t *testing.T) {
	td := newAggregateTable()
	req := QueryRequest{
		Table:   "order_groupings_v2",
		Columns: cols("status", "order_count"),
		GroupBy: []string{"order_count"},
		Limit:   10,
	}
	_, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "aggregated")
}

func TestSQLGen_Error_UnknownColumnInWhere(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"nonexistent": {Eq: "val"},
			},
		},
		Limit: 10,
	}
	_, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	assert.Error(t, err)
}

func TestSQLGen_Error_UnknownColumnInOrderBy(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		OrderBy: []QueryOrderBy{{Column: "nonexistent", Order: Asc}},
		Limit:   10,
	}
	_, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	assert.Error(t, err)
}

// ---- ClickHouse Dialect Tests ----

func TestSQLGen_ClickhouseDialect_StringQuoting(t *testing.T) {
	td := TableDefinition{
		Type:   Normal,
		Source: database.Warehouse,
		Def:    "events",
		Name:   "ch_test_v2",
		Columns: map[string]ColumnDefinition{
			"id":   {Type: ColumnDefinitionTypeString},
			"name": {Type: ColumnDefinitionTypeString},
		},
	}
	req := QueryRequest{
		Table:   "ch_test_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"name": {Eq: "it's a test"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	// ClickHouse uses backslash escaping for single quotes
	assert.Contains(t, sql, "it\\'s a test")
}

func TestSQLGen_PostgresDialect_StringQuoting(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"name": {Eq: "it's a test"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	// Postgres uses doubled single quotes
	assert.Contains(t, sql, "it''s a test")
}

// ---- Derived Table with DefGenerator Tests ----

func TestSQLGen_DerivedTable_DefGenerator(t *testing.T) {
	td := TableDefinition{
		Type:   Derived,
		Source: database.Metastore,
		Name:   "derived_test_v2",
		DefGenerator: func(ctx *security.RequestContext, accountId string, request QueryRequest) (string, QueryRequest, error) {
			return "(SELECT id, name, tenant_id FROM base_table WHERE active = true) AS derived", request, nil
		},
		TenantIdColumnName: "tenant_id",
		Columns: map[string]ColumnDefinition{
			"id":        {Type: ColumnDefinitionTypeString},
			"name":      {Type: ColumnDefinitionTypeString},
			"tenant_id": {Type: ColumnDefinitionTypeString},
			"count":     {Type: ColumnDefinitionTypeInt, Def: "count(*)", IsAggregated: true},
		},
	}
	req := QueryRequest{
		Table:   "derived_test_v2",
		Columns: cols("name", "count"),
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "FROM (SELECT id, name, tenant_id FROM base_table WHERE active = true) AS derived")
	assert.Contains(t, sql, "GROUP BY")
}

// ---- Real table_metadata SQL Generation Tests ----

func TestSQLGen_RealTable_DwQueryGroupings(t *testing.T) {
	td, ok := GetTableMetadata("dw_query_groupings_v2")
	require.True(t, ok)

	req := QueryRequest{
		Table:   "dw_query_groupings_v2",
		Columns: cols("tenant_id", "account_id", "database_name", "avg_query_exec_duration_micro"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"tenant_id": {Eq: "tenant_1"},
			},
		},
		OrderBy: []QueryOrderBy{{Column: "avg_query_exec_duration_micro", Order: Desc}},
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	assert.Contains(t, sql, "SELECT")
	assert.Contains(t, sql, "avg(query_exec_duration_micro) AS avg_query_exec_duration_micro")
	assert.Contains(t, sql, "FROM dw_queries")
	assert.Contains(t, sql, "tenant_id = 'tenant_1'")
	assert.Contains(t, sql, "GROUP BY")
	assert.Contains(t, sql, "ORDER BY avg_query_exec_duration_micro")
	assert.Contains(t, sql, "LIMIT 10")
}

func TestSQLGen_RealTable_EventGroupings(t *testing.T) {
	td, ok := GetTableMetadata("event_groupings_v2")
	require.True(t, ok)

	req := QueryRequest{
		Table:   "event_groupings_v2",
		Columns: cols("account_id", "status", "event_count"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"tenant_id": {Eq: "t1"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	assert.Contains(t, sql, "count(*) AS event_count")
	assert.Contains(t, sql, "GROUP BY")
	// Should NOT include event_duplicates JOIN since we don't reference fingerprint columns
	assert.NotContains(t, sql, "event_duplicates")
}

// events.subject_owner is written as the empty string (never NULL) when the
// subject has no owning workload, so the fallback to subject_name has to be
// NULL-ified first. A plain COALESCE over subject_owner stops at the empty
// string and the grouped-events view renders a blank Application column for
// every node, cloud resource, and owner-less alert.
func TestSQLGen_RealTable_EventGroupings_SubjectOwnerFallsBackOnEmptyString(t *testing.T) {
	td, ok := GetTableMetadata("event_groupings_v2")
	require.True(t, ok)

	req := QueryRequest{
		Table:   "event_groupings_v2",
		Columns: cols("subject_owner", "event_count"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"tenant_id": {Eq: "t1"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	assert.Contains(t, sql, "COALESCE(NULLIF(subject_owner, ''), subject_name, '')")
}

func TestSQLGen_RealTable_EventGroupings_WithFingerprintJoin(t *testing.T) {
	td, ok := GetTableMetadata("event_groupings_v2")
	require.True(t, ok)

	req := QueryRequest{
		Table:   "event_groupings_v2",
		Columns: cols("account_id", "fingerprint_event_count", "event_count"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"tenant_id": {Eq: "t1"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	// SHOULD include event_duplicates JOIN since we reference fingerprint_event_count
	assert.Contains(t, sql, "event_duplicates")
}

func TestSQLGen_RealTable_EventGroupings_WithAnalysisJoin(t *testing.T) {
	td, ok := GetTableMetadata("event_groupings_v2")
	require.True(t, ok)

	req := QueryRequest{
		Table:   "event_groupings_v2",
		Columns: cols("account_id", "event_count", "count_analysed_issues", "minutes_to_first_analysis"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"tenant_id": {Eq: "t1"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	// The analysis join is PRE-AGGREGATED. event_log_analysis holds one row per
	// analysis_type per event, so joining it raw multiplies every event row by
	// its stage count and inflates event_count alongside it. Assert on the
	// GROUP BY inside the subquery, not just the table name, because that is
	// the part that makes the join safe.
	assert.Contains(t, sql, "event_log_analysis")
	assert.Contains(t, sql, "GROUP BY event_id, cloud_account_id")
	// Work-queue rows (playbook updates, remediation planning requests) are
	// always COMPLETED and are not an analysis of the event.
	assert.Contains(t, sql, "WHERE status = 'COMPLETED' AND analysis_type NOT IN ('playbook_fold', 'remediation_planning')")
	assert.Contains(t, sql, "AS count_analysed_issues")
	assert.Contains(t, sql, "AS minutes_to_first_analysis")
	// Coverage numerator and denominator must share the issue unit, or callers
	// divide a per-event count by a per-chain count.
	assert.Contains(t, sql, "count(DISTINCT CASE WHEN ela.first_analysed_at IS NOT NULL THEN events.fingerprint END)")
}

func TestSQLGen_RealTable_EventGroupings_NoAnalysisJoinWhenUnreferenced(t *testing.T) {
	td, ok := GetTableMetadata("event_groupings_v2")
	require.True(t, ok)

	req := QueryRequest{
		Table:   "event_groupings_v2",
		Columns: cols("account_id", "status", "event_count"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"tenant_id": {Eq: "t1"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	// Every existing caller must keep the plan it had. The join is opt-in via
	// analysisDependentColumns precisely so adding these columns cannot change
	// the cost or the results of queries that never asked for them.
	assert.NotContains(t, sql, "event_log_analysis")
}

func TestSQLGen_RealTable_EventGroupings_IncidentGroupReadsNewestFiring(t *testing.T) {
	td, ok := GetTableMetadata("event_groupings_v2")
	require.True(t, ok)

	req := QueryRequest{
		Table:   "event_groupings_v2",
		Columns: cols("account_id", "latest_event_id", "incident_group_size", "is_incident_child", "incident_group_leader_id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"tenant_id": {Eq: "t1"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	// The Triage Inbox shows one row per fingerprint, timed and investigated
	// from latest_event_id. Each firing has its own group (the alerts that
	// fired with it), so the GROUPED badge, the child marker and the Grouped
	// Alerts panel must read that same newest firing. Taking the row's biggest
	// group instead showed members of a burst from hours earlier under the
	// newest firing's time.
	assert.Contains(t, sql, "(array_agg(events.id ORDER BY events.created_at DESC))[1] as TEXT) AS latest_event_id")
	assert.Contains(t, sql, "(array_agg(coalesce(ecc.incident_member_count, 0) ORDER BY events.created_at DESC))[1] AS incident_group_size")
	assert.Contains(t, sql, "(array_agg(ecl.related_event_id IS NOT NULL ORDER BY events.created_at DESC))[1] AS is_incident_child")
	// The panel opens on the newest firing when it leads, else on its leader.
	assert.Contains(t, sql, "(array_agg(CASE WHEN ecc.incident_member_count > 0 THEN events.id::text "+
		"ELSE ecl.related_event_id::text END ORDER BY events.created_at DESC))[1] as TEXT) AS incident_group_leader_id")
	// No aggregate over every firing of the row.
	assert.NotContains(t, sql, "max(coalesce(ecc.incident_member_count, 0))")
	assert.NotContains(t, sql, "bool_or(ecl.related_event_id IS NOT NULL)")
	assert.NotContains(t, sql, "ORDER BY ecc.incident_member_count DESC")
	// Both joins are required: the columns read member counts (ecc) as well as
	// the child link (ecl).
	assert.Contains(t, sql, ") ecl")
	assert.Contains(t, sql, ") ecc")
}

// eventsListSQL generates the events_v2 query for the columns the issues list
// reads, with the given filter on top of the tenant scope. Whitespace is
// collapsed so assertions do not depend on how the generator spaces clauses.
func eventsListSQL(t *testing.T, where QueryWhereClause, orderBy string) string {
	t.Helper()
	td, ok := GetTableMetadata("events_v2")
	require.True(t, ok)
	if where.Binary == nil {
		where.Binary = BinaryWhereClause{}
	}
	where.Binary["tenant_id"] = map[BinaryWhereClauseType]any{Eq: "t1"}
	req := QueryRequest{
		Table:   "events_v2",
		Columns: cols("id", "account_id", "created_at", "labels", "incident_leader_id", "incident_member_count", "is_investigated"),
		Where:   where,
		Limit:   20,
	}
	if orderBy != "" {
		req.OrderBy = []QueryOrderBy{{Column: orderBy, Order: "desc"}}
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	return strings.Join(strings.Fields(sql), " ")
}

// issuesByLatestRank is the request the Troubleshoot briefing sends for its rank
// tiles: distinct issues (account + fingerprint), grouped by the rank of each
// issue's newest event.
func issuesByLatestRank() QueryRequest {
	return QueryRequest{
		Table: "event_groupings_v2",
		Columns: []QueryColumn{
			{Name: "latest_computed_priority"},
			{Name: "event_count", Expr: "distinct", Args: []string{"account_id", "fingerprint"}},
		},
		Where:   QueryWhereClause{Binary: BinaryWhereClause{"tenant_id": {Eq: "t1"}}},
		GroupBy: []string{"latest_computed_priority"},
	}
}

func eventGroupingsSQL(t *testing.T, req QueryRequest, accountScope string) string {
	t.Helper()
	td, ok := GetTableMetadata("event_groupings_v2")
	require.True(t, ok)
	sql, err := generateSqlQuery(superAdminCtx(), "", req, td, accountScope)
	require.NoError(t, err)
	return strings.Join(strings.Fields(sql), " ")
}

// Grouping the events by their own rank and counting distinct issues counts an
// issue once under every rank its events carry, so the ranks add up to more
// issues than exist. Grouping by the aggregate has to make one row per issue
// first and count those rows.
func TestSQLGen_GroupCount_CountsEachGroupOnceByItsAggregate(t *testing.T) {
	sql := eventGroupingsSQL(t, issuesByLatestRank(), "")

	assert.Equal(t,
		"SELECT latest_computed_priority,count(*) AS event_count FROM ("+
			"SELECT cast((array_agg(computed_priority ORDER BY events.created_at DESC))[1] as TEXT) AS latest_computed_priority "+
			"FROM events WHERE (events.tenant = 't1') "+
			"GROUP BY cast(events.cloud_account_id as TEXT),cast(events.fingerprint as TEXT)"+
			") AS grouped GROUP BY latest_computed_priority LIMIT 1000",
		sql)
}

// The inner statement feeds the count, so it must return every group. A LIMIT
// there (the engine's default is 1000) would silently cap the totals.
func TestSQLGen_GroupCount_OnlyTheOuterStatementIsLimited(t *testing.T) {
	req := issuesByLatestRank()
	req.Limit = 5
	req.Offset = 10
	req.OrderBy = []QueryOrderBy{{Column: "event_count", Order: Desc}}
	sql := eventGroupingsSQL(t, req, "")

	assert.Equal(t, 1, strings.Count(sql, "LIMIT"))
	assert.True(t, strings.HasSuffix(sql, ") AS grouped GROUP BY latest_computed_priority ORDER BY event_count DESC LIMIT 5 OFFSET 10"), sql)
}

// The server's account scope and the request's HAVING both belong to the
// statement that reads the events: the scope so a scoped reader counts only
// their accounts, the HAVING so it is decided once per group.
func TestSQLGen_GroupCount_ScopeAndHavingStayInsideTheInnerStatement(t *testing.T) {
	req := issuesByLatestRank()
	req.Columns[1].Args = []string{"tenant_id", "account_id", "fingerprint"}
	req.Having = QueryWhereClause{Binary: BinaryWhereClause{"latest_computed_priority": {Eq: "P2"}}}
	sql := eventGroupingsSQL(t, req, "cloud_account_id IN ('acctA')")

	inner, outer, found := strings.Cut(sql, ") AS grouped ")
	require.True(t, found, sql)
	assert.Contains(t, inner, "WHERE ((events.tenant = 't1')) AND (cloud_account_id IN ('acctA'))")
	assert.Contains(t, inner, "GROUP BY cast(events.tenant as TEXT),cast(events.cloud_account_id as TEXT),cast(events.fingerprint as TEXT)")
	assert.True(t, strings.HasSuffix(inner, "HAVING ((array_agg(computed_priority ORDER BY events.created_at DESC))[1] = 'P2')"), inner)
	assert.Equal(t, "GROUP BY latest_computed_priority LIMIT 1000", outer)
}

// A column the request also groups by without aggregating splits the groups
// further, and keeps the transformation the request gave it.
func TestSQLGen_GroupCount_KeepsADateUnitOnAPlainGroupByColumn(t *testing.T) {
	req := issuesByLatestRank()
	req.Columns = append([]QueryColumn{{Name: "created_at", Expr: "date_unit", Args: []string{"hour"}}}, req.Columns...)
	req.GroupBy = []string{"created_at", "latest_computed_priority"}
	sql := eventGroupingsSQL(t, req, "")

	inner, outer, found := strings.Cut(sql, ") AS grouped ")
	require.True(t, found, sql)
	assert.Contains(t, inner, "DATE_TRUNC('hour', events.created_at) AS created_at")
	assert.Contains(t, inner, "GROUP BY cast(events.cloud_account_id as TEXT),cast(events.fingerprint as TEXT),DATE_TRUNC('hour', events.created_at)")
	assert.True(t, strings.HasPrefix(sql, "SELECT created_at,latest_computed_priority,count(*) AS event_count FROM ("), sql)
	assert.Equal(t, "GROUP BY created_at,latest_computed_priority LIMIT 1000", outer)
}

// Inside the inner statement event_count is events per group; outside it is
// groups per row. Anything but the group by columns would mean one thing where
// it is filtered and another where it is returned, so the request is refused
// with an error that names the shape.
func TestSQLGen_GroupCount_RefusesWhatItCannotAnswer(t *testing.T) {
	td, ok := GetTableMetadata("event_groupings_v2")
	require.True(t, ok)

	cases := map[string]func(*QueryRequest){
		"another aggregate selected": func(req *QueryRequest) {
			req.Columns = append(req.Columns, QueryColumn{Name: "max_created_at"})
		},
		"having on the count": func(req *QueryRequest) {
			req.Having = QueryWhereClause{Binary: BinaryWhereClause{"event_count": {Gt: 5}}}
		},
		"having on a column that is not grouped, nested": func(req *QueryRequest) {
			req.Having = QueryWhereClause{And: []QueryWhereClause{{Or: []QueryWhereClause{{Binary: BinaryWhereClause{"latest_nb_status": {Eq: "OPEN"}}}}}}}
		},
		"order by a column that is not grouped": func(req *QueryRequest) {
			req.OrderBy = []QueryOrderBy{{Column: "max_created_at", Order: Desc}}
		},
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			req := issuesByLatestRank()
			change(&req)
			_, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "a request that groups by an aggregated column counts distinct groups")
		})
	}
}

// Without a distinct count the request names no unit to evaluate the aggregate
// over, and stays the error it has always been.
func TestSQLGen_GroupCount_NeedsADistinctCount(t *testing.T) {
	td, ok := GetTableMetadata("event_groupings_v2")
	require.True(t, ok)
	req := issuesByLatestRank()
	req.Columns[1] = QueryColumn{Name: "event_count"}

	_, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is aggregated and cannot be used in grouping")
}

func TestSQLGen_RealTable_Events_ComputedColumnsAreScalarSubqueries(t *testing.T) {
	sql := eventsListSQL(t, QueryWhereClause{}, "created_at")

	// The leader, member count and investigated flag are select-list
	// subqueries, so a page of 20 rows costs 20 lookups. As joins they were
	// computed for every event in scope before the sort and limit.
	assert.Contains(t, sql, "LIMIT 1) as incident_leader_id")
	assert.Contains(t, sql, "as incident_member_count")
	assert.Contains(t, sql, "as is_investigated")
	assert.NotContains(t, sql, "JOIN LATERAL")
	// Grouped subqueries over the whole link table are what made the list slow.
	assert.NotContains(t, sql, "DISTINCT ON (event_id, cloud_account_id)")
	assert.NotContains(t, sql, "GROUP BY ec.related_event_id")
	// No incident filter, so nothing restricts the scan.
	assert.NotContains(t, sql, "EXISTS (")
}

func TestSQLGen_RealTable_Events_FoldedListIsAnAntiJoin(t *testing.T) {
	sql := eventsListSQL(t, QueryWhereClause{Binary: BinaryWhereClause{
		"incident_leader_id": {IsNull: true},
	}}, "created_at")

	// "Has no leader" is exactly "has no link row", so the filter becomes an
	// anti-join and leaves the outer WHERE: left there, the leader lookup would
	// run again for every surviving row.
	assert.Contains(t, sql, "WHERE NOT EXISTS (SELECT 1 FROM event_correlations ecf")
	assert.NotContains(t, sql, "incident_leader_id IS NULL")
}

func TestSQLGen_RealTable_Events_FoldFilterSurvivesASecondGeneration(t *testing.T) {
	td, ok := GetTableMetadata("events_v2")
	require.True(t, ok)
	// A caller's request shares its filter maps with the generator. The fold
	// filter leaves the outer WHERE, but it must not leave the caller's
	// request: a second generation from it would otherwise list every event.
	for name, where := range map[string]QueryWhereClause{
		"top level": {Binary: BinaryWhereClause{"incident_leader_id": {IsNull: true}}},
		"under and": {And: []QueryWhereClause{{Binary: BinaryWhereClause{"incident_leader_id": {IsNull: true}}}}},
	} {
		req := QueryRequest{Table: "events_v2", Columns: cols("id", "incident_leader_id"), Where: where, Limit: 20}
		first, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
		require.NoError(t, err, name)
		second, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
		require.NoError(t, err, name)
		assert.Contains(t, first, "NOT EXISTS", name)
		assert.Equal(t, first, second, name)
	}
}

func TestSQLGen_RealTable_Events_ChildrenOnlyIsASemiJoin(t *testing.T) {
	sql := eventsListSQL(t, QueryWhereClause{Binary: BinaryWhereClause{
		"incident_leader_id": {IsNull: false},
	}}, "created_at")

	assert.Contains(t, sql, "WHERE EXISTS (SELECT 1 FROM event_correlations ecf")
	assert.NotContains(t, sql, "NOT EXISTS")
	assert.NotContains(t, sql, "incident_leader_id IS NOT NULL")
}

func TestSQLGen_RealTable_Events_IncidentMembersStartFromTheLink(t *testing.T) {
	const leader = "11111111-1111-1111-1111-111111111111"
	// The frontend and the security layer both send filters as _and lists.
	sql := eventsListSQL(t, QueryWhereClause{And: []QueryWhereClause{
		{Binary: BinaryWhereClause{"incident_leader_id": {Eq: leader}}},
	}}, "created_at")

	assert.Contains(t, sql, "WHERE EXISTS (SELECT 1 FROM event_correlations ecf")
	assert.Contains(t, sql, "AND ecf.related_event_id = '"+leader+"'")
	// The outer filter stays: a child linked to two leaders reports only the
	// lowest, and must not be listed under the other.
	assert.Contains(t, sql, "incident_leader_id = '"+leader+"'")
}

func TestSQLGen_RealTable_Events_ConditionalIncidentFilterIsNotPushedDown(t *testing.T) {
	// Under an OR the filter is one alternative, not a requirement. Restricting
	// the scan to it would drop the rows the other branch matches.
	sql := eventsListSQL(t, QueryWhereClause{Or: []QueryWhereClause{
		{Binary: BinaryWhereClause{"incident_leader_id": {IsNull: true}}},
		{Binary: BinaryWhereClause{"priority": {Eq: "HIGH"}}},
	}}, "created_at")

	assert.NotContains(t, sql, "EXISTS (")
	assert.Contains(t, sql, "incident_leader_id IS NULL")
}

func TestSQLGen_RealTable_Events_PageIsPickedBeforeItIsProjected(t *testing.T) {
	sql := eventsListSQL(t, QueryWhereClause{}, "computed_score")

	// The json cast sits outside the page, so it runs for 20 rows. Inside it,
	// with no index to provide the order, Postgres would evaluate it for every
	// event in scope before sorting.
	page := strings.Index(sql, "FROM (SELECT * FROM ")
	require.NotEqual(t, -1, page, sql)
	assert.Less(t, strings.Index(sql, "cast(labels as TEXT) AS labels"), page)
	// Every filter, the ordering and the limit are inside the page; a filter
	// left outside would be applied after the limit and return a short page.
	pageEnd := strings.Index(sql, "ORDER BY computed_score DESC LIMIT 20) AS events ORDER BY computed_score DESC")
	require.NotEqual(t, -1, pageEnd, sql)
	tenantFilter := strings.Index(sql, "(tenant = 't1')")
	assert.Greater(t, tenantFilter, page)
	assert.Less(t, tenantFilter, pageEnd)
}

func TestSQLGen_RealTable_Events_ServerScopeStaysInsideThePage(t *testing.T) {
	td, ok := GetTableMetadata("events_v2")
	require.True(t, ok)
	req := QueryRequest{
		Table:   "events_v2",
		Columns: cols("id", "created_at"),
		Where:   QueryWhereClause{Binary: BinaryWhereClause{"tenant_id": {Eq: "t1"}}},
		OrderBy: []QueryOrderBy{{Column: "created_at", Order: "desc"}},
		Limit:   20,
	}
	// accountScope is the server-built predicate for account-scoped readers.
	sql, err := generateSqlQuery(superAdminCtx(), "", req, td, "cloud_account_id IN ('acctA')")
	require.NoError(t, err)
	sql = strings.Join(strings.Fields(sql), " ")

	scope := strings.Index(sql, "cloud_account_id IN ('acctA')")
	require.NotEqual(t, -1, scope, sql)
	assert.Less(t, scope, strings.Index(sql, "LIMIT 20) AS events"))
}

func TestSQLGen_RealTable_Events_NoLateProjectionWhenTheSortIsNotTheBareColumn(t *testing.T) {
	// ORDER BY names the output column. account_id is cast(cloud_account_id as
	// TEXT) there; inside a page of raw rows the name does not exist at all, and
	// for a column that does, the bare value can sort differently from its cast.
	sql := eventsListSQL(t, QueryWhereClause{}, "account_id")
	assert.NotContains(t, sql, "(SELECT * FROM")
	assert.Contains(t, sql, "ORDER BY account_id DESC LIMIT 20")

	// Nothing to pick a page by.
	assert.NotContains(t, eventsListSQL(t, QueryWhereClause{}, ""), "(SELECT * FROM")
}

func TestSQLGen_LateProjectionIsOptInAndSkipsAggregates(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   td.Name,
		Columns: cols("id"),
		OrderBy: []QueryOrderBy{{Column: "created_at", Order: "desc"}},
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.NotContains(t, sql, "(SELECT * FROM", "a table that did not opt in is generated as before")

	td.LateProjectionAlias = "users"
	sql, err = GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "(SELECT * FROM")

	// An aggregate over a page of rows is a different number from the same
	// aggregate over every matching row.
	td.Columns["row_count"] = ColumnDefinition{Type: ColumnDefinitionTypeInt, Def: "count(*)", IsAggregated: true}
	req.Columns = cols("row_count")
	sql, err = GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.NotContains(t, sql, "(SELECT * FROM")
}

func TestSQLGen_RealTable_SpendGroupings(t *testing.T) {
	td, ok := GetTableMetadata("spend_groupings_v2")
	require.True(t, ok)

	req := QueryRequest{
		Table:   "spend_groupings_v2",
		Columns: cols("tenant_id", "account_id", "spend_count"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"tenant_id": {Eq: "t1"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	assert.Contains(t, sql, "count(*) AS spend_count")
	assert.Contains(t, sql, "GROUP BY")
}

// The currency lookup must stop at the first spend row. Through
// spend_groupings_v2 it was GROUP BY unit, which reads the account's whole
// spend history before LIMIT applies.
func TestSQLGen_RealTable_SpendCurrency(t *testing.T) {
	td, ok := GetTableMetadata("spend_currency_v2")
	require.True(t, ok)

	req := QueryRequest{
		Table:   "spend_currency_v2",
		Columns: cols("currency_type"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"account_id":        {Eq: "a1"},
				"exclude_aggregate": {Eq: false},
			},
		},
		Limit: 1,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	assert.Contains(t, sql, "AS currency_type FROM spends")
	assert.Contains(t, sql, "cloud_account = 'a1'")
	assert.Contains(t, sql, "exclude_aggregate = false")
	assert.NotContains(t, sql, "GROUP BY")
	assert.True(t, strings.HasSuffix(strings.TrimSpace(sql), "LIMIT 1"), sql)
}

func TestSQLGen_RealTable_TicketGroupings(t *testing.T) {
	td, ok := GetTableMetadata("ticket_groupings_v2")
	require.True(t, ok)

	req := QueryRequest{
		Table:   "ticket_groupings_v2",
		Columns: cols("tenant_id", "status", "count"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"tenant_id": {Eq: "t1"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	assert.Contains(t, sql, "count(*) AS count")
	assert.Contains(t, sql, "GROUP BY")
}

// ---- SQL Injection Prevention ----

func TestSQLGen_Injection_WhereValue(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"name": {Eq: "'; DROP TABLE users; --"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	// The injection payload should be escaped — the leading ' is doubled
	// so it becomes a literal string value, not executable SQL.
	// Postgres escapes ' as '' → the value becomes '''; DROP TABLE users; --'
	assert.Contains(t, sql, "'''; DROP TABLE users; --'")
	// The key safety check: the single quote before DROP is escaped (doubled),
	// so the SQL parser treats the entire thing as a string literal.
	assert.NotContains(t, sql, "= '; DROP")
}

func TestSQLGen_Injection_InValues(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"name": {In: []string{"safe", "'; DROP TABLE users; --"}},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "IN ('safe','")
}

// ---- NLike operator test ----

func TestSQLGen_Where_NLike(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"name": {NLike: "%bot%"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "NOT LIKE")
}

// ---- Field-to-Field comparison tests ----

func TestSQLGen_Where_EqF(t *testing.T) {
	td := newNormalTable()
	req := QueryRequest{
		Table:   "users_v2",
		Columns: cols("id"),
		Where: QueryWhereClause{
			Binary: BinaryWhereClause{
				"name": {EqF: "account_id"},
			},
		},
		Limit: 10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)
	assert.Contains(t, sql, "name = account_id")
}

// ---- Cross-account security pushdown tests ----

// The cross-account Security tab queries these tables with an account _in list
// and a tenant filter that the security layer appends as an _and clause. The
// account and tenant copies must be pushed into the pod/recommendation
// subqueries as planner hints, while the outer WHERE keeps enforcing tenant.

func securityCrossAccountWhere() QueryWhereClause {
	return QueryWhereClause{
		Binary: BinaryWhereClause{
			"account_id": {In: []any{"acc-1", "acc-2"}},
			"status":     {Eq: "Open"},
		},
		And: []QueryWhereClause{
			{Binary: BinaryWhereClause{"tenant_id": {Eq: "t1"}}},
		},
	}
}

func TestSQLGen_RealTable_SecurityV2_CrossAccountPushdown(t *testing.T) {
	td, ok := GetTableMetadata("recommendation_security_v2")
	require.True(t, ok)

	req := QueryRequest{
		Table:   "recommendation_security_v2",
		Columns: cols("id", "severity", "status", "image", "account_id"),
		Where:   securityCrossAccountWhere(),
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	assert.Contains(t, sql, "pc.cloud_account_id IN ('acc-1','acc-2')")
	assert.Contains(t, sql, "rec.cloud_account_id IN ('acc-1','acc-2')")
	assert.Contains(t, sql, "pc.tenant_id = 't1'")
	assert.Contains(t, sql, "rec.tenant_id = 't1'")
	// Two pushed copies plus the outer WHERE: the _and tenant filter must survive.
	assert.GreaterOrEqual(t, strings.Count(sql, "tenant_id = 't1'"), 3,
		"outer tenant filter must still be enforced alongside the pushed-down hints")
}

// A dashboard panel on this table filters is_active = true ("findings on images
// that are still deployed"). The column was declared on the table while its SQL
// never selected it, so every request naming it — as a filter or as a column —
// died in Postgres with `column "is_active" does not exist`.
func TestSQLGen_RealTable_SecurityV2_IsActiveIsSelected(t *testing.T) {
	td, ok := GetTableMetadata("recommendation_security_v2")
	require.True(t, ok)
	_, declared := td.Columns["is_active"]
	require.True(t, declared, "is_active is part of the table's contract")

	where := securityCrossAccountWhere()
	where.Binary["is_active"] = map[BinaryWhereClauseType]any{Eq: true}
	req := QueryRequest{
		Table:   "recommendation_security_v2",
		Columns: cols("severity", "image", "is_active"),
		Where:   where,
		OrderBy: []QueryOrderBy{{Column: "created_at", Order: "desc"}},
		Limit:   25,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	// Selected by the table itself: true exactly when an active pod runs the image.
	assert.Regexp(t, `\(cr\.image IS NOT NULL\)\s+AS is_active`, sql)
	// And only active pods are joined, which is what makes "it joined" the test.
	assert.Contains(t, sql, "pc.is_active IS NOT FALSE")
	// The filter reaches the outer query as written.
	assert.Regexp(t, `is_active\s*=\s*true`, sql)
}

func TestSQLGen_RealTable_SecurityGroupings_HeavyPath_CrossAccountPushdown(t *testing.T) {
	td, ok := GetTableMetadata("recommendation_security_groupings_v2")
	require.True(t, ok)

	// image + count reference non-pod columns, forcing the pod_container LATERAL path.
	req := QueryRequest{
		Table:   "recommendation_security_groupings_v2",
		Columns: cols("account_id", "image", "count"),
		Where:   securityCrossAccountWhere(),
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	assert.Contains(t, sql, "pod_container")
	assert.Contains(t, sql, "cr.cloud_account_id IN ('acc-1','acc-2')")
	assert.Contains(t, sql, "cr.tenant_id = 't1'")
	assert.GreaterOrEqual(t, strings.Count(sql, "tenant_id = 't1'"), 2,
		"outer tenant filter must still be enforced alongside the pushed-down hint")
}

func TestSQLGen_RealTable_SecurityGroupings_LightPath_CrossAccountPushdown(t *testing.T) {
	td, ok := GetTableMetadata("recommendation_security_groupings_v2")
	require.True(t, ok)

	// Pod-level columns only, so the cheaper pod_images EXISTS path is taken.
	req := QueryRequest{
		Table:   "recommendation_security_groupings_v2",
		Columns: cols("namespace", "workload_name", "account_id"),
		Where:   securityCrossAccountWhere(),
		Limit:   10,
	}
	sql, err := GenerateSqlQuery(superAdminCtx(), "", req, td)
	require.NoError(t, err)

	assert.Contains(t, sql, "pod_images")
	assert.Contains(t, sql, "cr.cloud_account_id IN ('acc-1','acc-2')")
	assert.Contains(t, sql, "cr.tenant_id = 't1'")
}

// The Triage Inbox's "waiting to investigate": an uncorrelated IN, read once per
// query, only for rows that never started.
func TestSQLGen_EventGroupings_InvestigationQueued(t *testing.T) {
	req := QueryRequest{
		Table: "event_groupings_v2",
		Columns: []QueryColumn{
			{Name: "fingerprint"},
			{Name: "investigation_queued"},
		},
		Where:   QueryWhereClause{Binary: BinaryWhereClause{"tenant_id": {Eq: "t1"}}},
		GroupBy: []string{"fingerprint"},
	}
	sql := eventGroupingsSQL(t, req, "")
	assert.Contains(t, sql, "coalesce(bool_or((events.cloud_account_id, events.id::text) IN ( SELECT account_id, ref_id FROM llm_work_queue WHERE ref_type = 'event' AND source = 'investigation' AND status = 'waiting' AND claimed_at IS NULL)), false)")
	assert.NotContains(t, sql, "JOIN llm_work_queue")
	// A group whose analysis is already running is not shown as waiting.
	assert.Contains(t, sql, "AS is_running")
	assert.Contains(t, sql, "AND NOT coalesce(bool_or(eia.is_running), false)")
}

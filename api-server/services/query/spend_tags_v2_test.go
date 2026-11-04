package query

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSpendTagsSQL(t *testing.T) {
	securityScope := func(extra ...QueryWhereClause) QueryWhereClause {
		w := QueryWhereClause{And: []QueryWhereClause{
			{Binary: BinaryWhereClause{"tenant_id": {Eq: "t1"}}},
			{Binary: BinaryWhereClause{"account_id": {In: []string{"a1", "a2"}}}},
		}}
		w.And = append(w.And, extra...)
		return w
	}
	generate := func(table string, columns []string, where QueryWhereClause) (string, error) {
		td, ok := GetTableMetadata(table)
		require.True(t, ok)
		return GenerateSqlQuery(superAdminCtx(), "", QueryRequest{Table: table, Columns: cols(columns...), Where: where}, td)
	}
	key := func(k string) QueryWhereClause {
		return QueryWhereClause{Binary: BinaryWhereClause{"tag_key": {Eq: k}}}
	}

	t.Run("every table scopes every spends scan and leaves cluster accounts out", func(t *testing.T) {
		for table, where := range map[string]QueryWhereClause{
			"spend_tag_keys_v2":   securityScope(),
			"spend_tag_values_v2": securityScope(key("user:Team")),
			"spend_tag_resources_v2": securityScope(key("user:Team"),
				QueryWhereClause{Binary: BinaryWhereClause{"resource_service_name": {Eq: "AmazonEC2"}}}),
		} {
			q, err := generate(table, []string{"account_id", "currency_type"}, where)
			require.NoError(t, err, table)
			scans := strings.Count(q, "FROM spends s")
			assert.Equal(t, 2, scans, "%s: the D roll-up and the tag scan", table)
			assert.Equal(t, scans, strings.Count(q, "s.tenant = 't1'"), table)
			assert.Equal(t, scans, strings.Count(q, "s.cloud_account IN ('a1','a2')"), table)
			assert.Equal(t, scans, strings.Count(q, "ca.cloud_provider = 'K8s'"), table)
			assert.Contains(t, q, "account_id IN ('a1','a2')", "%s: the account scope is still enforced on the outer query", table)
		}
	})

	t.Run("a caller's own wider account filter is pushed beside the security layer's, never instead of it", func(t *testing.T) {
		where := securityScope()
		where.Binary = BinaryWhereClause{"account_id": {In: []any{"a1", "a2", "a3"}}}
		q, err := generate("spend_tag_keys_v2", []string{"account_id", "tag_key", "value_count"}, where)
		require.NoError(t, err)
		assert.Equal(t, 2, strings.Count(q, "s.cloud_account IN ('a1','a2','a3') AND s.cloud_account IN ('a1','a2')"),
			"both restrictions bind every scan, so the value count and the ranks stay inside the caller's accounts")
	})

	t.Run("an empty account list matches nothing in the scans", func(t *testing.T) {
		where := securityScope()
		where.And[1] = QueryWhereClause{Binary: BinaryWhereClause{"account_id": {In: []any{}}}}
		q, err := generate("spend_tag_keys_v2", []string{"account_id"}, where)
		require.NoError(t, err)
		assert.Equal(t, 2, strings.Count(q, "s.tenant = 't1' AND FALSE"))
	})

	t.Run("placeholder text in a filter value stays a literal", func(t *testing.T) {
		q, err := generate("spend_tag_resources_v2", []string{"account_id", "resource_id"}, securityScope(key("{today}{scope}"),
			QueryWhereClause{Binary: BinaryWhereClause{"resource_service_name": {Eq: "{key}"}}}))
		require.NoError(t, err)
		assert.Contains(t, q, "s.tags -> '{today}{scope}'")
		assert.Contains(t, q, "= '{key}'")
	})

	t.Run("coverage skips our own keys", func(t *testing.T) {
		q, err := generate("spend_tag_keys_v2", []string{"account_id", "tag_key", "covered_spend"}, securityScope())
		require.NoError(t, err)
		assert.Contains(t, q, `k.key NOT LIKE 'nb\_%'`)
	})

	t.Run("the split and the drawer refuse to run without their filters", func(t *testing.T) {
		_, err := generate("spend_tag_values_v2", []string{"account_id"}, securityScope())
		assert.ErrorContains(t, err, "spend_tag_values_v2 needs a tag_key filter with _eq")

		_, err = generate("spend_tag_values_v2", []string{"account_id"},
			securityScope(QueryWhereClause{Binary: BinaryWhereClause{"tag_key": {In: []any{"a", "b"}}}}))
		assert.ErrorContains(t, err, "needs a tag_key filter with _eq")

		_, err = generate("spend_tag_resources_v2", []string{"account_id"}, securityScope(key("user:Team")))
		assert.ErrorContains(t, err, "spend_tag_resources_v2 needs a resource_service_name filter with _eq")
	})

	t.Run("a filter under _or is not a filter on every row, so it is refused", func(t *testing.T) {
		where := securityScope()
		where.Or = []QueryWhereClause{key("user:Team"), key("user:Owner")}
		_, err := generate("spend_tag_values_v2", []string{"account_id"}, where)
		assert.ErrorContains(t, err, "needs a tag_key filter")
	})

	t.Run("the key and the service are quoted literals", func(t *testing.T) {
		q, err := generate("spend_tag_resources_v2", []string{"account_id", "resource_id"}, securityScope(key("user:it's"),
			QueryWhereClause{Binary: BinaryWhereClause{"resource_service_name": {Eq: "x'); DROP TABLE spends; --"}}}))
		require.NoError(t, err)
		assert.Contains(t, q, "s.tags -> 'user:it''s' ->> 0")
		assert.Contains(t, q, "= 'x''); DROP TABLE spends; --'")
	})

	t.Run("the split reads this month and the same days of last month in one scan", func(t *testing.T) {
		q, err := generate("spend_tag_values_v2", []string{"account_id", "row_kind", "tag_value", "mtd_spend", "lm_same_period_spend"}, securityScope(key("user:Team")))
		require.NoError(t, err)
		assert.Contains(t, q, "s.date >= p.lm_start AND s.date <= p.today", "one index range over both windows")
		assert.Contains(t, q, spendWindowsSamePeriodEnd)
		assert.Contains(t, q, "FROM vr WHERE rk <= 50")
		assert.Contains(t, q, "FROM sr WHERE rk <= 10")
		assert.NotContains(t, q, "JOIN vr", "the bill is estimated at one row, so a join here runs as a nested loop over every value")
		assert.NotContains(t, q, "JOIN sr", "same")
	})

	pair := func(key, value string) QueryWhereClause {
		return QueryWhereClause{Binary: BinaryWhereClause{"tag_filter_key": {Eq: key}, "tag_filter_value": {Eq: value}}}
	}
	filterBy := func(key, value string) []QueryWhereClause {
		return []QueryWhereClause{
			{Binary: BinaryWhereClause{"tag_filter_key": {Eq: key}}},
			{Binary: BinaryWhereClause{"tag_filter_value": {Eq: value}}},
		}
	}

	t.Run("a tag filter narrows the spend scan only, and the caller's request keeps it", func(t *testing.T) {
		td, ok := GetTableMetadata("spend_tag_values_v2")
		require.True(t, ok)
		request := QueryRequest{Table: "spend_tag_values_v2", Columns: cols("account_id", "mtd_spend"),
			Where: securityScope(key("user:Team"), pair("user:Env", "prod"))}
		for range 2 {
			q, err := GenerateSqlQuery(superAdminCtx(), "", request, td)
			require.NoError(t, err)
			assert.Equal(t, 1, strings.Count(q, "s.tags ->> 'user:Env' END = 'prod'"), "the bill scan, never the D roll-up")
			assert.NotContains(t, q, "tag_filter_key =", "not a column")
		}
	})

	t.Run("a tag filter needs both halves, in one filter object, and a value", func(t *testing.T) {
		_, err := generate("spend_tag_keys_v2", []string{"account_id"}, securityScope(filterBy("user:Env", "prod")[0]))
		assert.ErrorContains(t, err, "needs tag_filter_key and tag_filter_value together")
		_, err = generate("spend_tag_keys_v2", []string{"account_id"}, securityScope(filterBy("user:Env", "prod")...))
		assert.ErrorContains(t, err, "needs tag_filter_key and tag_filter_value together", "the halves sit in two objects")
		_, err = generate("spend_tag_keys_v2", []string{"account_id"}, securityScope(pair("user:Env", "")))
		assert.ErrorContains(t, err, "non-empty value")
	})

	t.Run("several filter pairs are ANDed, each a quoted literal", func(t *testing.T) {
		q, err := generate("spend_tag_values_v2", []string{"account_id"},
			securityScope(key("nb_service_name"), pair("user:Env", "prod"), pair("user:Team", "a'b")))
		require.NoError(t, err)
		assert.Contains(t, q, "s.tags ->> 'user:Env' END = 'prod' AND CASE")
		assert.Contains(t, q, "s.tags ->> 'user:Team' END = 'a''b'")
	})

	t.Run("placeholder text in a tag value stays a literal", func(t *testing.T) {
		q, err := generate("spend_tag_resources_v2", []string{"account_id", "resource_id"},
			securityScope(key("||(SELECT version())--"), QueryWhereClause{Binary: BinaryWhereClause{"tag_value": {Eq: "a{key}{scope}"}}}))
		require.NoError(t, err)
		assert.Contains(t, q, "= 'a{key}{scope}'")
		assert.NotContains(t, q, "'a'||(SELECT version())")
	})

	t.Run("a value's resources need no service; without a value they still do", func(t *testing.T) {
		q, err := generate("spend_tag_resources_v2", []string{"account_id", "resource_id"},
			securityScope(key("user:Team"), QueryWhereClause{Binary: BinaryWhereClause{"tag_value": {Eq: "payments"}}}))
		require.NoError(t, err)
		assert.Contains(t, q, "s.tags ->> 'user:Team' END = 'payments'")
		assert.NotContains(t, q, "s.tags ->> 'user:Team' END IS NULL", "carrying the value, not lacking the key")
	})

	t.Run("lines with no resource are their own row kind", func(t *testing.T) {
		q, err := generate("spend_tag_values_v2", []string{"account_id", "row_kind"}, securityScope(key("user:Team")))
		require.NoError(t, err)
		assert.Contains(t, q, "WHEN b.cloud_resource_id IS NULL THEN 'untagged_no_resource'")
	})
}

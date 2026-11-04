package query

import (
	"database/sql"
	"fmt"
	"math"
	"os"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSpendTags_DB runs the spend-by-tag SQL against a real Postgres with
// "today" pinned, and checks it against spend_windows_v2 on the same rows: the
// split must add up to the windows' totals, because both read one window.
// DB-gated: skips when no database is reachable.
func TestSpendTags_DB(t *testing.T) {
	url := os.Getenv("APP_DATABASE_URL")
	if url == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}
	db, err := sqlx.Connect("postgres", url)
	if err != nil {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatalf("REQUIRE_DB_TESTS is set but the database is not accessible: %v", err)
		}
		t.Skipf("skipping: database not accessible: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1)

	const schema = "zz_spend_tags_test"
	mustExec := func(q string, args ...any) {
		_, e := db.Exec(q, args...)
		require.NoError(t, e, q)
	}
	drop := func() { _, _ = db.Exec(`DROP SCHEMA IF EXISTS ` + schema + ` CASCADE`) }
	drop()
	t.Cleanup(drop)
	mustExec(`CREATE SCHEMA ` + schema)
	mustExec(`SET search_path TO ` + schema)
	mustExec(`CREATE TABLE spends (
		tenant uuid NOT NULL, cloud_account uuid NOT NULL, unit text, date timestamp without time zone NOT NULL,
		amount double precision NOT NULL, exclude_aggregate boolean NOT NULL DEFAULT false, tags jsonb, cloud_resource_id uuid)`)
	mustExec(`CREATE TABLE cloud_accounts (id uuid PRIMARY KEY, cloud_provider text)`)
	mustExec(`CREATE TABLE cloud_resourses (id uuid PRIMARY KEY, name text)`)

	const tenant = "00000000-0000-0000-0000-0000000000aa"
	id := func(prefix, n int) string { return fmt.Sprintf("00000000-0000-0000-%04d-%012d", prefix, n) }
	aws1, aws2, gcp, k8s, awsEUR, awsServices := id(1, 1), id(1, 2), id(1, 3), id(1, 4), id(1, 5), id(1, 6)
	for acct, provider := range map[string]string{aws1: "AWS", aws2: "AWS", gcp: "GCP", k8s: "K8s", awsEUR: "AWS", awsServices: "AWS"} {
		mustExec(`INSERT INTO cloud_accounts (id, cloud_provider) VALUES ($1, $2)`, acct, provider)
	}

	day := func(s string) time.Time {
		d, e := time.Parse("2006-01-02", s)
		require.NoError(t, e)
		return d
	}
	insert := func(acct, unit, date string, amount float64, credit bool, resource, tags string) {
		var res, tg any
		if resource != "" {
			res = resource
		}
		if tags != "" {
			tg = tags
		}
		mustExec(`INSERT INTO spends (tenant, cloud_account, unit, date, amount, exclude_aggregate, tags, cloud_resource_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)`, tenant, acct, unit, date, amount, credit, tg, res)
	}
	daily := func(acct, unit, from, to string, amount float64, resource, tags string) {
		for d := day(from); !d.After(day(to)); d = d.AddDate(0, 0, 1) {
			insert(acct, unit, d.Format("2006-01-02"), amount, false, resource, tags)
		}
	}
	resource := func(n int, name string) string {
		r := id(2, n)
		mustExec(`INSERT INTO cloud_resourses (id, name) VALUES ($1, $2)`, r, name)
		return r
	}

	// Today is 26 Oct and every account's newest row is 25 Oct, so D is 24 Oct
	// and the same period is 1–24 Sep.
	payments, untaggedVM, search := resource(1, "payments-api"), resource(2, "batch-vm"), resource(3, "search-api")
	daily(aws1, "USD", "2026-09-01", "2026-10-25", 10, payments, `{"user:Team": ["payments"], "nb_service_name": ["AmazonEC2"]}`)
	daily(aws1, "USD", "2026-09-01", "2026-10-25", 5, untaggedVM, `{"nb_service_name": ["AmazonEC2"]}`)
	daily(aws1, "USD", "2026-09-01", "2026-10-25", 2, "", `{"nb_service_name": ["AmazonRDS"]}`)
	insert(aws1, "USD", "2026-10-05", -3, true, "", `{"nb_service_name": ["AmazonEC2"]}`) // credit: out of the bill
	insert(aws1, "USD", "2026-10-06", -1, false, "", "")                                  // adjustment: in the bill, untagged
	daily(aws2, "USD", "2026-10-01", "2026-10-25", 4, search, `{"user:Team": "search", "nb_service_name": ["AmazonEC2"]}`)
	// A key with an empty array or a JSON null carries no value: untagged, and not covered.
	insert(aws1, "USD", "2026-10-07", 7, false, "", `{"user:Team": [], "nb_service_name": ["AmazonS3"]}`)
	insert(aws1, "USD", "2026-10-08", 9, false, "", `{"user:Team": null, "nb_service_name": ["AmazonS3"]}`)
	daily(k8s, "USD", "2026-09-01", "2026-10-25", 100, id(2, 99), `{"name": "node-1", "type": "node"}`)
	// 60 GCP resources, each with its own team label: more values than a split names.
	for i := 1; i <= 60; i++ {
		insert(gcp, "INR", fmt.Sprintf("2026-10-%02d", i%20+1), float64(i), false, id(3, i),
			fmt.Sprintf(`{"team": ["t%02d"], "nb_service_name": ["Compute Engine"]}`, i))
	}
	insert(gcp, "INR", "2026-10-25", 1, false, "", `{"nb_service_name": ["Invoice"]}`)
	// An AWS account billed in EUR whose lines carry no Team tag.
	daily(awsEUR, "EUR", "2026-10-01", "2026-10-25", 3, id(2, 50), `{"nb_service_name": ["AmazonEC2"]}`)
	// 12 untagged services: more than a split names.
	for i := 1; i <= 12; i++ {
		daily(awsServices, "USD", "2026-10-01", "2026-10-25", float64(i), id(4, i), fmt.Sprintf(`{"nb_service_name": ["S%02d"]}`, i))
	}

	type valueRow struct {
		AccountID string          `db:"account_id"`
		Currency  sql.NullString  `db:"currency_type"`
		RowKind   string          `db:"row_kind"`
		Value     sql.NullString  `db:"tag_value"`
		Service   sql.NullString  `db:"resource_service_name"`
		MTD       float64         `db:"mtd_spend"`
		LM        float64         `db:"lm_same_period_spend"`
		Resources sql.NullInt64   `db:"resource_count"`
		Through   sql.NullString  `db:"data_through"`
		Covered   sql.NullFloat64 `db:"covered_spend"`
	}
	type keyRow struct {
		AccountID  string         `db:"account_id"`
		Currency   sql.NullString `db:"currency_type"`
		Key        string         `db:"tag_key"`
		Covered    float64        `db:"covered_spend"`
		ValueCount int            `db:"value_count"`
	}
	type resourceRow struct {
		AccountID string         `db:"account_id"`
		Service   sql.NullString `db:"resource_service_name"`
		ID        string         `db:"resource_id"`
		Name      sql.NullString `db:"resource_name"`
		MTD       float64        `db:"mtd_spend"`
	}
	type windowRow struct {
		AccountID string         `db:"account_id"`
		Currency  sql.NullString `db:"currency_type"`
		MTD       float64        `db:"mtd_spend"`
		LM        float64        `db:"lm_same_period_spend"`
	}

	query := func(dest any, table string, columns []string, where QueryWhereClause) {
		prev := spendWindowsToday
		spendWindowsToday = "DATE '2026-10-26'"
		defer func() { spendWindowsToday = prev }()
		td, ok := GetTableMetadata(table)
		require.True(t, ok)
		generated, genErr := GenerateSqlQuery(superAdminCtx(), "", QueryRequest{Table: table, Columns: cols(columns...), Where: where, Limit: 10000}, td)
		require.NoError(t, genErr)
		require.NoError(t, db.Select(dest, generated), generated)
	}
	scoped := func(extra []QueryWhereClause, accounts ...string) QueryWhereClause {
		w := QueryWhereClause{And: []QueryWhereClause{
			{Binary: BinaryWhereClause{"tenant_id": {Eq: tenant}}},
			{Binary: BinaryWhereClause{"account_id": {In: accounts}}},
		}}
		w.And = append(w.And, extra...)
		return w
	}
	tagKey := func(k string) []QueryWhereClause {
		return []QueryWhereClause{{Binary: BinaryWhereClause{"tag_key": {Eq: k}}}}
	}
	valueCols := []string{"account_id", "currency_type", "row_kind", "tag_value", "resource_service_name", "mtd_spend",
		"lm_same_period_spend", "resource_count", "data_through"}
	split := func(key string, accounts ...string) []valueRow {
		var rows []valueRow
		query(&rows, "spend_tag_values_v2", valueCols, scoped(tagKey(key), accounts...))
		return rows
	}
	cents := func(f float64) float64 { return math.Round(f*100) / 100 }

	t.Run("a split adds up to spend_windows_v2 for each currency, this month and the same days last month", func(t *testing.T) {
		var windows []windowRow
		query(&windows, "spend_windows_v2", []string{"account_id", "currency_type", "mtd_spend", "lm_same_period_spend"},
			scoped(nil, aws1, aws2, gcp))
		want := map[string][2]float64{}
		for _, w := range windows {
			s := want[w.Currency.String]
			want[w.Currency.String] = [2]float64{s[0] + w.MTD, s[1] + w.LM}
		}
		for _, key := range []string{"user:Team", "team", "absent"} {
			got := map[string][2]float64{}
			for _, r := range split(key, aws1, aws2, gcp) {
				s := got[r.Currency.String]
				got[r.Currency.String] = [2]float64{s[0] + r.MTD, s[1] + r.LM}
			}
			require.Len(t, got, len(want), key)
			for currency, w := range want {
				assert.Equal(t, cents(w[0]), cents(got[currency][0]), "%s %s this month", key, currency)
				assert.Equal(t, cents(w[1]), cents(got[currency][1]), "%s %s same days last month", key, currency)
			}
		}
	})

	t.Run("values are read from arrays and plain strings, credits stay out, the rest is spend without the key", func(t *testing.T) {
		byLabel := map[string]valueRow{}
		for _, r := range split("user:Team", aws1, aws2) {
			label := r.RowKind + ":" + r.Value.String + r.Service.String
			if prev, ok := byLabel[label]; ok {
				r.MTD += prev.MTD
				r.LM += prev.LM
			}
			byLabel[label] = r
		}
		assert.InDelta(t, 240, byLabel["value:payments"].MTD, 1e-9, "1–24 Oct")
		assert.InDelta(t, 240, byLabel["value:payments"].LM, 1e-9, "1–24 Sep")
		assert.InDelta(t, 96, byLabel["value:search"].MTD, 1e-9, "a plain-string tag value")
		assert.InDelta(t, 120, byLabel["untagged:AmazonEC2"].MTD, 1e-9, "the credit on 5 Oct is not bill spend")
		// The RDS line, the adjustment and the S3 lines (an empty array and a
		// JSON null are no value) have no resource, so no tag can sit on them.
		assert.InDelta(t, 48-1+16, byLabel["untagged_no_resource:"].MTD, 1e-9)
		_, rds := byLabel["untagged:AmazonRDS"]
		assert.False(t, rds, "lines with no resource are never listed as taggable")
		assert.Equal(t, "2026-10-24", byLabel["value:payments"].Through.String)
	})

	t.Run("cluster accounts never appear, even when asked for", func(t *testing.T) {
		for _, r := range split("user:Team", aws1, k8s) {
			assert.NotEqual(t, k8s, r.AccountID)
		}
		var keys []keyRow
		query(&keys, "spend_tag_keys_v2", []string{"account_id", "currency_type", "tag_key", "covered_spend", "value_count"}, scoped(nil, k8s))
		assert.Empty(t, keys)
	})

	t.Run("a split names the top 50 values and folds the rest into other_values", func(t *testing.T) {
		rows := split("team", gcp)
		values, other, total := 0, 0.0, 0.0
		for _, r := range rows {
			total += r.MTD
			switch r.RowKind {
			case "value":
				values++
				assert.GreaterOrEqual(t, r.MTD, 11.0, "t01–t10 are the smallest and fall outside the top 50")
			case "other_values":
				other += r.MTD
				assert.False(t, r.Value.Valid)
			}
		}
		assert.Equal(t, 50, values)
		assert.InDelta(t, 55, other, 1e-9, "1 + 2 + … + 10")
		assert.InDelta(t, 60*61/2, total, 1e-9, "every row through D; the invoice line on 25 Oct is the newest day, after D")
	})

	t.Run("untagged spend names the top 10 services and folds the rest", func(t *testing.T) {
		named, other := 0, 0.0
		for _, r := range split("user:Team", awsServices) {
			switch r.RowKind {
			case "untagged":
				named++
				require.True(t, r.Service.Valid)
				assert.NotContains(t, []string{"S01", "S02"}, r.Service.String)
			case "untagged_other_services":
				other += r.MTD
				assert.False(t, r.Service.Valid)
			}
		}
		assert.Equal(t, 10, named)
		assert.InDelta(t, 24*3, other, 1e-9, "S01 and S02, 1–24 Oct")
	})

	t.Run("coverage per account, with the value count across accounts", func(t *testing.T) {
		var keys []keyRow
		query(&keys, "spend_tag_keys_v2", []string{"account_id", "currency_type", "tag_key", "covered_spend", "value_count"}, scoped(nil, aws1, aws2))
		covered, accounts := 0.0, 0
		for _, k := range keys {
			assert.NotEqual(t, "nb_service_name", k.Key, "our own keys are never listed")
			if k.Key == "user:Team" {
				covered += k.Covered
				accounts++
				assert.Equal(t, 2, k.ValueCount, "payments in one account, search in the other")
			}
		}
		assert.Equal(t, 2, accounts)
		assert.InDelta(t, 240+96, covered, 1e-9)
	})

	t.Run("a caller's own wider account filter does not widen the value count", func(t *testing.T) {
		where := scoped(nil, aws1)
		where.Binary = BinaryWhereClause{"account_id": {In: []any{aws1, aws2}}}
		var keys []keyRow
		query(&keys, "spend_tag_keys_v2", []string{"account_id", "currency_type", "tag_key", "covered_spend", "value_count"}, where)
		for _, k := range keys {
			assert.Equal(t, aws1, k.AccountID)
			if k.Key == "user:Team" {
				assert.Equal(t, 1, k.ValueCount, "search, in the other account, is not counted")
				assert.InDelta(t, 240, k.Covered, 1e-9, "the empty array and the null are not covered")
			}
		}
	})

	t.Run("the drawer lists one service's resources without the key", func(t *testing.T) {
		var rows []resourceRow
		query(&rows, "spend_tag_resources_v2", []string{"account_id", "resource_id", "resource_name", "mtd_spend"},
			scoped(append(tagKey("user:Team"), QueryWhereClause{Binary: BinaryWhereClause{"resource_service_name": {Eq: "AmazonEC2"}}}), aws1, aws2))
		require.Len(t, rows, 1, "payments and search carry the key; the RDS line has no resource")
		assert.Equal(t, untaggedVM, rows[0].ID)
		assert.Equal(t, "batch-vm", rows[0].Name.String)
		assert.InDelta(t, 120, rows[0].MTD, 1e-9)
	})

	filterBy := func(key, value string) QueryWhereClause {
		return QueryWhereClause{Binary: BinaryWhereClause{"tag_filter_key": {Eq: key}, "tag_filter_value": {Eq: value}}}
	}

	t.Run("a tag filter narrows the spend, never the window's final day", func(t *testing.T) {
		var rows []valueRow
		query(&rows, "spend_tag_values_v2", valueCols, scoped(append(tagKey("nb_service_name"), filterBy("user:Team", "payments")), aws1, aws2))
		total, lm := 0.0, 0.0
		for _, r := range rows {
			total += r.MTD
			lm += r.LM
			assert.Equal(t, aws1, r.AccountID, "search, in the other account, is filtered out")
			assert.Equal(t, "2026-10-24", r.Through.String, "D still comes from the whole bill, whose newest day is 25 Oct")
		}
		assert.InDelta(t, 240, total, 1e-9, "the filtered rows add up to the spend carrying payments")
		assert.InDelta(t, 240, lm, 1e-9)

		var keys []keyRow
		query(&keys, "spend_tag_keys_v2", []string{"account_id", "currency_type", "tag_key", "covered_spend", "value_count"},
			QueryWhereClause{And: append(scoped(nil, aws1, aws2).And, filterBy("user:Team", "payments"))})
		for _, k := range keys {
			if k.Key == "user:Team" {
				assert.InDelta(t, 240, k.Covered, 1e-9)
				assert.Equal(t, 1, k.ValueCount)
			}
		}
	})

	t.Run("a value's services under the view's filter: two pairs ANDed", func(t *testing.T) {
		var rows []valueRow
		query(&rows, "spend_tag_values_v2", valueCols,
			scoped(append(tagKey("nb_service_name"), filterBy("user:Team", "payments"), filterBy("nb_service_name", "AmazonEC2")), aws1, aws2))
		total := 0.0
		for _, r := range rows {
			total += r.MTD
		}
		assert.InDelta(t, 240, total, 1e-9)
		query(&rows, "spend_tag_values_v2", valueCols,
			scoped(append(tagKey("nb_service_name"), filterBy("user:Team", "payments"), filterBy("nb_service_name", "AmazonRDS")), aws1, aws2))
		assert.Empty(t, rows, "no line carries both")
	})

	type scopeRow struct {
		AccountID string          `db:"account_id"`
		Currency  sql.NullString  `db:"currency_type"`
		Key       string          `db:"tag_key"`
		Providers sql.NullString  `db:"providers"`
		Spend     sql.NullFloat64 `db:"scope_spend"`
		Accounts  sql.NullInt64   `db:"scope_accounts"`
		Through   sql.NullString  `db:"scope_data_through"`
	}
	scopeCols := []string{"account_id", "currency_type", "tag_key", "providers", "scope_spend", "scope_accounts", "scope_data_through"}
	scopeOf := func(where QueryWhereClause) map[string]scopeRow {
		var rows []scopeRow
		query(&rows, "spend_tag_keys_v2", scopeCols, where)
		byKey := map[string]scopeRow{}
		for _, r := range rows {
			if prev, ok := byKey[r.Key+"|"+r.Currency.String]; ok {
				assert.Equal(t, prev.Spend, r.Spend, "every row of a key and currency carries one scope")
			}
			byKey[r.Key+"|"+r.Currency.String] = r
		}
		return byKey
	}

	t.Run("a key is measured against the bill of the clouds that carry it", func(t *testing.T) {
		var windows []windowRow
		query(&windows, "spend_windows_v2", []string{"account_id", "currency_type", "mtd_spend", "lm_same_period_spend"},
			scoped(nil, aws1, aws2, gcp))
		awsBill := 0.0
		for _, w := range windows {
			if w.AccountID != gcp {
				awsBill += w.MTD
			}
		}
		keys := scopeOf(scoped(nil, aws1, aws2, gcp, k8s))
		team := keys["user:Team|USD"]
		assert.Equal(t, "AWS", team.Providers.String, "a GCP label never splits an AWS bill")
		assert.InDelta(t, awsBill, team.Spend.Float64, 1e-9, "the AWS bill, as spend_windows_v2 reads it")
		assert.Equal(t, int64(2), team.Accounts.Int64)
		assert.Equal(t, "2026-10-24", team.Through.String)
		gcpTeam := keys["team|INR"]
		assert.Equal(t, "GCP", gcpTeam.Providers.String)
		assert.InDelta(t, 60*61/2, gcpTeam.Spend.Float64, 1e-9)
		assert.Equal(t, int64(1), gcpTeam.Accounts.Int64)
	})

	t.Run("a currency of the key's clouds with no line carrying it reads as untagged, not missing", func(t *testing.T) {
		var rows []scopeRow
		query(&rows, "spend_tag_keys_v2", scopeCols, scoped(nil, aws1, aws2, awsEUR, gcp))
		var eur []scopeRow
		for _, r := range rows {
			if r.Key == "user:Team" && r.Currency.String == "EUR" {
				eur = append(eur, r)
			}
		}
		require.Len(t, eur, 1)
		assert.Equal(t, awsEUR, eur[0].AccountID)
		assert.InDelta(t, 24*3, eur[0].Spend.Float64, 1e-9, "1–24 Oct")
		assert.Equal(t, "AWS", eur[0].Providers.String)
		var covered []keyRow
		query(&covered, "spend_tag_keys_v2", []string{"account_id", "currency_type", "tag_key", "covered_spend", "value_count"},
			scoped(tagKey("user:Team"), awsEUR))
		require.Len(t, covered, 0, "alone, the EUR account carries no key, so it has no keys at all")
	})

	t.Run("under a tag filter the scope is the filtered spend of the key's clouds", func(t *testing.T) {
		keys := scopeOf(QueryWhereClause{And: append(scoped(nil, aws1, aws2, gcp).And, filterBy("user:Team", "payments"))})
		team := keys["user:Team|USD"]
		assert.InDelta(t, 240, team.Spend.Float64, 1e-9)
		assert.Equal(t, int64(1), team.Accounts.Int64, "only the account with filtered spend")
		_, gcpKey := keys["team|INR"]
		assert.False(t, gcpKey, "no GCP line carries the filter")

		// A filter on one of our own keys still reads its bill, and never lists the key.
		keys = scopeOf(QueryWhereClause{And: append(scoped(nil, aws1, aws2).And, filterBy("nb_service_name", "AmazonEC2"))})
		team = keys["user:Team|USD"]
		assert.InDelta(t, 240+96+120, team.Spend.Float64, 1e-9, "every EC2 line through D: payments, search and the untagged VM")
		_, ours := keys["nb_service_name|USD"]
		assert.False(t, ours)
	})

	t.Run("a value's resources, across services, with their service", func(t *testing.T) {
		var rows []resourceRow
		query(&rows, "spend_tag_resources_v2", []string{"account_id", "resource_service_name", "resource_id", "resource_name", "mtd_spend"},
			scoped(append(tagKey("user:Team"), QueryWhereClause{Binary: BinaryWhereClause{"tag_value": {Eq: "payments"}}}), aws1, aws2))
		require.Len(t, rows, 1)
		assert.Equal(t, payments, rows[0].ID)
		assert.Equal(t, "AmazonEC2", rows[0].Service.String)
		assert.InDelta(t, 240, rows[0].MTD, 1e-9)
	})
}

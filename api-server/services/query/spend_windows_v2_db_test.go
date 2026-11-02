package query

import (
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestSpendWindows_DB runs the spend_windows_v2 SQL against a real Postgres with
// "today" pinned, because the window maths (which day is final, the same-period
// clamp, the run rate) lives in the SQL. DB-gated: skips when no database is
// reachable.
func TestSpendWindows_DB(t *testing.T) {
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

	const schema = "zz_spend_windows_test"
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
		amount double precision NOT NULL, exclude_aggregate boolean NOT NULL DEFAULT false, tags jsonb)`)

	const (
		tenant      = "00000000-0000-0000-0000-0000000000aa"
		otherTenant = "00000000-0000-0000-0000-0000000000bb"
	)
	account := func(n int) string { return fmt.Sprintf("00000000-0000-0000-0000-%012d", n) }

	type spendRow struct {
		tenant, account, unit, service string
		date                           time.Time
		amount                         float64
		credit                         bool
	}
	insert := func(r spendRow) {
		var tags any
		if r.service != "" {
			tags = fmt.Sprintf(`{"nb_service_name": [%q]}`, r.service)
		}
		mustExec(`INSERT INTO spends (tenant, cloud_account, unit, date, amount, exclude_aggregate, tags) VALUES ($1, $2, $3, $4, $5, $6, $7)`,
			r.tenant, r.account, r.unit, r.date.Format("2006-01-02"), r.amount, r.credit, tags)
	}
	day := func(s string) time.Time {
		d, e := time.Parse("2006-01-02", s)
		require.NoError(t, e)
		return d
	}
	// daily inserts amount on every day from..to inclusive.
	daily := func(acct, unit, service, from, to string, amount float64) {
		for d := day(from); !d.After(day(to)); d = d.AddDate(0, 0, 1) {
			insert(spendRow{tenant: tenant, account: acct, unit: unit, service: service, date: d, amount: amount})
		}
	}

	td, ok := GetTableMetadata("spend_windows_v2")
	require.True(t, ok)

	type row struct {
		AccountID        string          `db:"account_id"`
		Currency         sql.NullString  `db:"currency_type"`
		Service          sql.NullString  `db:"resource_service_name"`
		DataThrough      sql.NullString  `db:"data_through"`
		MTD              sql.NullFloat64 `db:"mtd_spend"`
		MTDCharges       sql.NullFloat64 `db:"mtd_charges"`
		MTDAdjustments   sql.NullFloat64 `db:"mtd_adjustments"`
		MTDCredits       sql.NullFloat64 `db:"mtd_credits"`
		LMSamePeriod     sql.NullFloat64 `db:"lm_same_period_spend"`
		LMFull           sql.NullFloat64 `db:"lm_full_spend"`
		YTD              sql.NullFloat64 `db:"ytd_spend"`
		RunRate          sql.NullFloat64 `db:"run_rate_daily"`
		Projected        sql.NullFloat64 `db:"projected_month_end"`
		Change           sql.NullFloat64 `db:"change_vs_same_period_pct"`
		TopMover         sql.NullString  `db:"top_mover_service"`
		TopMoverDelta    sql.NullFloat64 `db:"top_mover_delta"`
		ServiceRank      sql.NullInt64   `db:"service_rank"`
		ShareOfAccountPc sql.NullFloat64 `db:"share_of_account_pct"`
		MTDChange        sql.NullFloat64 `db:"mtd_change"`
		MoverRank        sql.NullInt64   `db:"mover_rank"`
	}
	allCols := []string{"account_id", "currency_type", "resource_service_name", "data_through", "mtd_spend", "mtd_charges",
		"mtd_adjustments", "mtd_credits", "lm_same_period_spend", "lm_full_spend", "ytd_spend", "run_rate_daily",
		"projected_month_end", "change_vs_same_period_pct", "top_mover_service", "top_mover_delta", "service_rank",
		"share_of_account_pct", "mtd_change", "mover_rank"}
	accountCols := []string{"account_id", "currency_type", "data_through", "mtd_spend", "mtd_charges", "mtd_adjustments",
		"mtd_credits", "lm_same_period_spend", "lm_full_spend", "ytd_spend", "run_rate_daily", "projected_month_end",
		"change_vs_same_period_pct", "top_mover_service", "top_mover_delta"}

	run := func(today string, columns []string, where QueryWhereClause) []row {
		prev, prevNow := spendWindowsToday, spendWindowsNow
		spendWindowsToday = "DATE '" + today + "'"
		spendWindowsNow = func() time.Time { return day(today) }
		defer func() { spendWindowsToday, spendWindowsNow = prev, prevNow }()
		generated, genErr := GenerateSqlQuery(superAdminCtx(), "", QueryRequest{
			Table:   "spend_windows_v2",
			Columns: cols(columns...),
			Where:   where,
		}, td)
		require.NoError(t, genErr)
		var rows []row
		require.NoError(t, db.Select(&rows, generated), generated)
		return rows
	}
	// scoped mirrors what the security layer appends: the tenant and the
	// caller's accounts as _and clauses, the account list as a []string.
	scoped := func(accounts ...string) QueryWhereClause {
		return QueryWhereClause{And: []QueryWhereClause{
			{Binary: BinaryWhereClause{"tenant_id": {Eq: tenant}}},
			{Binary: BinaryWhereClause{"account_id": {In: accounts}}},
		}}
	}
	one := func(rows []row) row {
		require.Len(t, rows, 1)
		return rows[0]
	}

	t.Run("the newest stored day is provisional; windows end the day before it", func(t *testing.T) {
		a := account(1)
		daily(a, "USD", "", "2026-09-01", "2026-09-30", 10)
		daily(a, "USD", "", "2026-10-01", "2026-10-25", 12)
		insert(spendRow{tenant: tenant, account: a, unit: "USD", date: day("2026-10-10"), amount: -5})                // adjustment
		insert(spendRow{tenant: tenant, account: a, unit: "USD", date: day("2026-10-12"), amount: -20, credit: true}) // credit
		for m := 1; m <= 8; m++ {
			insert(spendRow{tenant: tenant, account: a, unit: "USD", date: day(fmt.Sprintf("2026-%02d-15", m)), amount: 100})
		}

		r := one(run("2026-10-26", accountCols, scoped(a)))
		assert.Equal(t, "2026-10-24", r.DataThrough.String)
		assert.InDelta(t, 24*12-5, r.MTD.Float64, 1e-9, "spend is charges plus adjustments")
		assert.InDelta(t, 24*12, r.MTDCharges.Float64, 1e-9)
		assert.InDelta(t, -5, r.MTDAdjustments.Float64, 1e-9)
		assert.InDelta(t, -20, r.MTDCredits.Float64, 1e-9, "credits are reported, never subtracted from spend")
		assert.InDelta(t, 24*10, r.LMSamePeriod.Float64, 1e-9, "1–24 Sep")
		assert.InDelta(t, 300, r.LMFull.Float64, 1e-9)
		assert.InDelta(t, 800+300+283, r.YTD.Float64, 1e-9)
		assert.InDelta(t, 12, r.RunRate.Float64, 1e-9, "18–24 Oct")
		assert.InDelta(t, 283+12*7, r.Projected.Float64, 1e-9)
		assert.InDelta(t, (283.0-240)/240*100, r.Change.Float64, 1e-9)
	})

	t.Run("a two-day billing lag moves the windows with it", func(t *testing.T) {
		a := account(2)
		daily(a, "USD", "", "2026-09-01", "2026-09-30", 4)
		daily(a, "USD", "", "2026-10-01", "2026-10-24", 5)

		r := one(run("2026-10-26", accountCols, scoped(a)))
		assert.Equal(t, "2026-10-23", r.DataThrough.String)
		assert.InDelta(t, 23*5, r.MTD.Float64, 1e-9)
		assert.InDelta(t, 23*4, r.LMSamePeriod.Float64, 1e-9)
		assert.InDelta(t, 23*5+5*8, r.Projected.Float64, 1e-9)
	})

	t.Run("a new account's run rate counts only the days that have rows", func(t *testing.T) {
		a := account(3)
		daily(a, "USD", "", "2026-10-21", "2026-10-23", 30)

		r := one(run("2026-10-26", accountCols, scoped(a)))
		assert.Equal(t, "2026-10-22", r.DataThrough.String)
		assert.InDelta(t, 60, r.MTD.Float64, 1e-9)
		assert.InDelta(t, 30, r.RunRate.Float64, 1e-9, "two days with rows, not seven")
		assert.InDelta(t, 60+30*9, r.Projected.Float64, 1e-9)
		assert.False(t, r.Change.Valid, "no spend in the same days last month")
	})

	t.Run("one large day in the last 7 is not repeated over the rest of the month", func(t *testing.T) {
		a := account(15)
		daily(a, "USD", "", "2026-08-25", "2026-08-31", 4000)
		insert(spendRow{tenant: tenant, account: a, unit: "USD", date: day("2026-09-01"), amount: 50000})
		insert(spendRow{tenant: tenant, account: a, unit: "USD", date: day("2026-09-02"), amount: 28000})
		daily(a, "USD", "", "2026-09-03", "2026-09-04", 3000)

		r := one(run("2026-09-05", accountCols, scoped(a)))
		assert.Equal(t, "2026-09-03", r.DataThrough.String)
		assert.InDelta(t, 81000, r.MTD.Float64, 1e-9, "the large days still count in the month so far")
		assert.InDelta(t, 4000, r.RunRate.Float64, 1e-9, "median of 28 Aug – 3 Sep")
		assert.InDelta(t, 81000+4000*27, r.Projected.Float64, 1e-9)
	})

	t.Run("each billing currency of an account is its own row", func(t *testing.T) {
		a := account(4)
		daily(a, "USD", "", "2026-10-01", "2026-10-25", 1)
		daily(a, "INR", "", "2026-10-01", "2026-10-24", 80)

		rows := run("2026-10-26", accountCols, scoped(a))
		require.Len(t, rows, 2)
		byCurrency := map[string]row{rows[0].Currency.String: rows[0], rows[1].Currency.String: rows[1]}
		assert.Equal(t, "2026-10-24", byCurrency["USD"].DataThrough.String)
		assert.Equal(t, "2026-10-23", byCurrency["INR"].DataThrough.String, "each currency has its own final day")
		assert.InDelta(t, 23*80, byCurrency["INR"].MTD.Float64, 1e-9)
	})

	t.Run("with no final day this month, month figures are empty and year to date runs to last month's end", func(t *testing.T) {
		a := account(5)
		daily(a, "USD", "", "2026-10-01", "2026-10-31", 10)
		insert(spendRow{tenant: tenant, account: a, unit: "USD", date: day("2026-11-01"), amount: 50})
		insert(spendRow{tenant: tenant, account: a, unit: "USD", date: day("2026-01-15"), amount: 100})

		r := one(run("2026-11-02", accountCols, scoped(a)))
		assert.False(t, r.DataThrough.Valid)
		assert.InDelta(t, 0, r.MTD.Float64, 1e-9)
		assert.InDelta(t, 0, r.LMSamePeriod.Float64, 1e-9)
		assert.InDelta(t, 310, r.LMFull.Float64, 1e-9)
		assert.InDelta(t, 410, r.YTD.Float64, 1e-9)
		assert.False(t, r.Projected.Valid)
		assert.False(t, r.RunRate.Valid)
		assert.False(t, r.Change.Valid)
	})

	t.Run("an account whose only spend this year is older still has its year to date", func(t *testing.T) {
		a := account(16)
		insert(spendRow{tenant: tenant, account: a, unit: "USD", date: day("2026-03-10"), amount: 100})
		insert(spendRow{tenant: tenant, account: a, unit: "USD", date: day("2026-03-11"), amount: -20, credit: true})
		insert(spendRow{tenant: tenant, account: a, unit: "USD", service: "pod", date: day("2026-03-12"), amount: 40, credit: true})

		r := one(run("2026-10-26", accountCols, scoped(a)))
		assert.False(t, r.DataThrough.Valid)
		assert.InDelta(t, 0, r.MTD.Float64, 1e-9)
		assert.InDelta(t, 0, r.LMFull.Float64, 1e-9)
		assert.InDelta(t, 100, r.YTD.Float64, 1e-9, "credits and excluded rows never count toward spend")
	})

	t.Run("a group with no spend this year and no rows in the last two months has no row", func(t *testing.T) {
		a := account(18)
		insert(spendRow{tenant: tenant, account: a, unit: "USD", date: day("2026-03-10"), amount: -20, credit: true})

		assert.Empty(t, run("2026-10-26", accountCols, scoped(a)), "it would be all zeros")
	})

	t.Run("in January, year to date leaves last December out", func(t *testing.T) {
		a := account(17)
		insert(spendRow{tenant: tenant, account: a, unit: "USD", date: day("2025-12-10"), amount: 50})
		daily(a, "USD", "", "2026-01-05", "2026-01-10", 10)

		r := one(run("2026-01-12", accountCols, scoped(a)))
		assert.Equal(t, "2026-01-09", r.DataThrough.String)
		assert.InDelta(t, 50, r.LMFull.Float64, 1e-9)
		assert.InDelta(t, 50, r.MTD.Float64, 1e-9)
		assert.InDelta(t, 50, r.YTD.Float64, 1e-9, "5–9 Jan; December is last year")
	})

	t.Run("an account with only credit rows has no final day", func(t *testing.T) {
		a := account(11)
		insert(spendRow{tenant: tenant, account: a, unit: "USD", date: day("2026-10-20"), amount: -30, credit: true})

		r := one(run("2026-10-26", accountCols, scoped(a)))
		assert.False(t, r.DataThrough.Valid)
		assert.InDelta(t, 0, r.MTDCredits.Float64, 1e-9, "without a final day no month window is open")
		assert.False(t, r.Projected.Valid)
	})

	t.Run("the change keeps its direction when last month's spend is negative", func(t *testing.T) {
		a := account(14)
		daily(a, "USD", "", "2026-09-01", "2026-09-30", -4)
		daily(a, "USD", "", "2026-10-01", "2026-10-25", 2)

		r := one(run("2026-10-26", accountCols, scoped(a)))
		assert.InDelta(t, 48, r.MTD.Float64, 1e-9)
		assert.InDelta(t, -96, r.LMSamePeriod.Float64, 1e-9)
		assert.InDelta(t, 150, r.Change.Float64, 1e-9, "spend went up, so the change is positive")
	})

	t.Run("the same-period window is clamped to the end of a shorter month", func(t *testing.T) {
		a := account(6)
		daily(a, "USD", "", "2026-02-01", "2026-02-28", 10)
		daily(a, "USD", "", "2026-03-01", "2026-03-31", 20)

		r := one(run("2026-03-31", accountCols, scoped(a)))
		assert.Equal(t, "2026-03-30", r.DataThrough.String)
		assert.InDelta(t, 600, r.MTD.Float64, 1e-9)
		assert.InDelta(t, 280, r.LMSamePeriod.Float64, 1e-9, "1–30 Mar compares with all of February")
		assert.InDelta(t, 620, r.Projected.Float64, 1e-9)
	})

	t.Run("rows outside the tenant and the caller's accounts stay out", func(t *testing.T) {
		mine, notMine := account(7), account(8)
		daily(mine, "USD", "", "2026-10-01", "2026-10-25", 1)
		daily(notMine, "USD", "", "2026-10-01", "2026-10-25", 1)
		insert(spendRow{tenant: otherTenant, account: mine, unit: "USD", date: day("2026-10-05"), amount: 1000})

		r := one(run("2026-10-26", accountCols, scoped(mine)))
		assert.Equal(t, mine, r.AccountID)
		assert.InDelta(t, 24, r.MTD.Float64, 1e-9, "another tenant's row on the same account id is not counted")

		tenantWide := run("2026-10-26", accountCols, QueryWhereClause{Binary: BinaryWhereClause{"tenant_id": {Eq: tenant}}})
		ids := map[string]bool{}
		for _, r := range tenantWide {
			ids[r.AccountID] = true
		}
		assert.True(t, ids[mine] && ids[notMine], "a tenant-wide read returns every account of the tenant")
	})

	t.Run("the service grain ranks services and adds up to the account", func(t *testing.T) {
		a := account(9)
		services := map[string]float64{"AmazonEC2": 10, "AmazonRDS": 5, "AmazonS3": 2, "AWSLambda": 1.5, "AmazonCloudWatch": 1, "AmazonDynamoDB": 0.5}
		for svc, amount := range services {
			daily(a, "USD", svc, "2026-09-01", "2026-09-30", amount)
			daily(a, "USD", svc, "2026-10-01", "2026-10-25", amount)
		}
		daily(a, "USD", "", "2026-10-01", "2026-10-25", 0.25)

		acct := one(run("2026-10-26", accountCols, scoped(a)))
		rows := run("2026-10-26", allCols, scoped(a))
		require.Len(t, rows, 7, "six services and Untagged")
		var mtd, share float64
		ranks := map[int64]string{}
		for _, r := range rows {
			mtd += r.MTD.Float64
			share += r.ShareOfAccountPc.Float64
			ranks[r.ServiceRank.Int64] = r.Service.String
			assert.Equal(t, "2026-10-24", r.DataThrough.String, "services use their account's final day")
			assert.False(t, r.YTD.Valid, "year to date is account-level only")
		}
		assert.InDelta(t, acct.MTD.Float64, mtd, 1e-9)
		assert.InDelta(t, 100, share, 1e-9)
		assert.Equal(t, "AmazonEC2", ranks[1])
		assert.Equal(t, "AmazonRDS", ranks[2])
		assert.Contains(t, ranks, int64(7))

		where := scoped(a)
		where.And = append(where.And, QueryWhereClause{Binary: BinaryWhereClause{"service_rank": {Lte: 5}}})
		assert.Len(t, run("2026-10-26", allCols, where), 5)
	})

	t.Run("rows with no currency still count, under a missing currency", func(t *testing.T) {
		a := account(12)
		for d := day("2026-10-01"); !d.After(day("2026-10-25")); d = d.AddDate(0, 0, 1) {
			mustExec(`INSERT INTO spends (tenant, cloud_account, unit, date, amount) VALUES ($1, $2, NULL, $3, 2)`, tenant, a, d.Format("2006-01-02"))
		}

		r := one(run("2026-10-26", accountCols, scoped(a)))
		assert.False(t, r.Currency.Valid, "reported as missing, not as an empty string")
		assert.InDelta(t, 48, r.MTD.Float64, 1e-9)
	})

	t.Run("services with only excluded rows are left out of the service grain", func(t *testing.T) {
		a := account(13)
		daily(a, "USD", "node", "2026-10-01", "2026-10-25", 100)
		for d := day("2026-10-01"); !d.After(day("2026-10-25")); d = d.AddDate(0, 0, 1) {
			insert(spendRow{tenant: tenant, account: a, unit: "USD", service: "pod", date: d, amount: 40, credit: true})
		}

		rows := run("2026-10-26", allCols, scoped(a))
		require.Len(t, rows, 1)
		assert.Equal(t, "node", rows[0].Service.String)
	})

	t.Run("the top mover is the largest change either way", func(t *testing.T) {
		a := account(10)
		daily(a, "USD", "Up", "2026-09-01", "2026-09-24", 25)
		daily(a, "USD", "Up", "2026-10-01", "2026-10-25", 30)
		daily(a, "USD", "Down", "2026-09-01", "2026-09-24", 20)
		daily(a, "USD", "Down", "2026-10-01", "2026-10-25", 10)

		r := one(run("2026-10-26", accountCols, scoped(a)))
		assert.Equal(t, "Down", r.TopMover.String)
		assert.InDelta(t, -240, r.TopMoverDelta.Float64, 1e-9, "Down fell 240 over 1–24 Oct; Up rose 120")
	})

	t.Run("the service grain ranks movers in the top mover's order", func(t *testing.T) {
		a := account(21)
		daily(a, "USD", "Up", "2026-09-01", "2026-09-24", 25)
		daily(a, "USD", "Up", "2026-10-01", "2026-10-25", 30)
		daily(a, "USD", "Down", "2026-09-01", "2026-09-24", 20)
		daily(a, "USD", "Down", "2026-10-01", "2026-10-25", 10)
		daily(a, "USD", "TieB", "2026-10-01", "2026-10-25", 4)
		daily(a, "USD", "TieA", "2026-10-01", "2026-10-25", 4)
		daily(a, "USD", "Flat", "2026-09-01", "2026-09-24", 3)
		daily(a, "USD", "Flat", "2026-10-01", "2026-10-25", 3)

		acct := one(run("2026-10-26", accountCols, scoped(a)))
		rows := run("2026-10-26", allCols, scoped(a))
		require.Len(t, rows, 5)
		byRank := map[int64]row{}
		for _, r := range rows {
			if r.Service.String == "Flat" {
				assert.False(t, r.MoverRank.Valid, "a service that did not change is not a mover")
				assert.InDelta(t, 0, r.MTDChange.Float64, 1e-9)
				continue
			}
			assert.InDelta(t, r.MTD.Float64-r.LMSamePeriod.Float64, r.MTDChange.Float64, 1e-9)
			byRank[r.MoverRank.Int64] = r
		}
		assert.Equal(t, acct.TopMover.String, byRank[1].Service.String, "rank 1 is the account's top mover")
		assert.InDelta(t, acct.TopMoverDelta.Float64, byRank[1].MTDChange.Float64, 1e-9)
		assert.Equal(t, "Up", byRank[2].Service.String)
		assert.Equal(t, "TieA", byRank[3].Service.String, "equal changes rank by service name")
		assert.Equal(t, "TieB", byRank[4].Service.String)

		where := scoped(a)
		where.And = append(where.And, QueryWhereClause{Binary: BinaryWhereClause{"mover_rank": {Lte: 2}}})
		assert.Len(t, run("2026-10-26", []string{"account_id", "resource_service_name", "mtd_change", "mover_rank"}, where), 2)
		changes := []float64{}
		for _, r := range run("2026-10-26", []string{"account_id", "currency_type", "mtd_change"}, scoped(a)) {
			changes = append(changes, r.MTDChange.Float64)
		}
		assert.ElementsMatch(t, []float64{-240, 120, 96, 0}, changes, "naming mtd_change alone reads the service grain")
	})

	t.Run("one request reads each account's top movers and top spend", func(t *testing.T) {
		a, other := account(31), account(32)
		for i, amount := range []float64{100, 90, 80, 70, 60} {
			svc := fmt.Sprintf("Big%d", i+1)
			daily(a, "USD", svc, "2026-09-01", "2026-09-30", amount)
			daily(a, "USD", svc, "2026-10-01", "2026-10-25", amount)
		}
		daily(a, "USD", "Rising", "2026-10-01", "2026-10-25", 10)
		daily(a, "USD", "Falling", "2026-09-01", "2026-09-30", 20)
		daily(a, "USD", "Falling", "2026-10-01", "2026-10-25", 5)
		daily(a, "USD", "Small", "2026-09-01", "2026-09-30", 1)
		daily(a, "USD", "Small", "2026-10-01", "2026-10-25", 1)
		daily(other, "USD", "Elsewhere", "2026-10-01", "2026-10-25", 1000)

		// The shape the app sends once fixWhereClause has run: its account
		// filter beside an _or, inside the security layer's _and.
		where := scoped(a, other)
		where.And = append(where.And, QueryWhereClause{
			Binary: BinaryWhereClause{"account_id": {In: []string{a}}},
			Or: []QueryWhereClause{
				{Binary: BinaryWhereClause{"mover_rank": {Lte: 5}}},
				{Binary: BinaryWhereClause{"service_rank": {Lte: 5}}},
			},
		})
		services := map[string]row{}
		for _, r := range run("2026-10-26", allCols, where) {
			assert.Equal(t, a, r.AccountID, "the _or stays inside the account filter")
			services[r.Service.String] = r
		}
		names := []string{}
		for name := range services {
			names = append(names, name)
		}
		assert.ElementsMatch(t, []string{"Big1", "Big2", "Big3", "Big4", "Big5", "Rising", "Falling"}, names)
		assert.Equal(t, int64(1), services["Big1"].ServiceRank.Int64)
		assert.False(t, services["Big1"].MoverRank.Valid, "a service that did not change is top spend only")
		assert.Equal(t, int64(1), services["Falling"].MoverRank.Int64, "fell 360 over 1–24 Oct")
		assert.Equal(t, int64(2), services["Rising"].MoverRank.Int64, "rose 240")
	})
	inMonth := func(where QueryWhereClause, month string) QueryWhereClause {
		where.And = append(where.And, QueryWhereClause{Binary: BinaryWhereClause{"month": {Eq: month}}})
		return where
	}

	t.Run("a closed month reads through its last day, against the whole month before", func(t *testing.T) {
		a := account(41)
		daily(a, "USD", "", "2026-08-01", "2026-08-31", 3)
		daily(a, "USD", "", "2026-09-01", "2026-09-30", 4)
		daily(a, "USD", "", "2026-10-01", "2026-10-25", 5)
		for m := 1; m <= 7; m++ {
			insert(spendRow{tenant: tenant, account: a, unit: "USD", date: day(fmt.Sprintf("2026-%02d-15", m)), amount: 100})
		}

		r := one(run("2026-10-26", accountCols, inMonth(scoped(a), "2026-09")))
		assert.Equal(t, "2026-09-30", r.DataThrough.String)
		assert.InDelta(t, 120, r.MTD.Float64, 1e-9)
		assert.InDelta(t, 93, r.LMSamePeriod.Float64, 1e-9, "all of August, not 1-30 Aug")
		assert.InDelta(t, 93, r.LMFull.Float64, 1e-9)
		assert.InDelta(t, 120, r.Projected.Float64, 1e-9, "nothing left to project")
		assert.InDelta(t, (120.0-93)/93*100, r.Change.Float64, 1e-9)
		assert.InDelta(t, 700+93+120, r.YTD.Float64, 1e-9, "year to date ends with the month")
	})

	t.Run("February compares with all of January", func(t *testing.T) {
		a := account(42)
		daily(a, "USD", "", "2026-01-01", "2026-01-31", 2)
		daily(a, "USD", "", "2026-02-01", "2026-02-28", 3)
		daily(a, "USD", "", "2026-03-01", "2026-03-02", 3)

		r := one(run("2026-10-26", accountCols, inMonth(scoped(a), "2026-02")))
		assert.Equal(t, "2026-02-28", r.DataThrough.String)
		assert.InDelta(t, 62, r.LMSamePeriod.Float64, 1e-9)
	})

	t.Run("a month whose last day is the newest stored day is not complete", func(t *testing.T) {
		a := account(43)
		daily(a, "USD", "", "2026-08-01", "2026-08-31", 3)
		daily(a, "USD", "", "2026-09-01", "2026-09-30", 4)

		r := one(run("2026-10-26", accountCols, inMonth(scoped(a), "2026-09")))
		assert.Equal(t, "2026-09-29", r.DataThrough.String, "30 Sep is restated by the next sync")
		assert.InDelta(t, 29*3, r.LMSamePeriod.Float64, 1e-9, "1-29 Aug")
	})

	t.Run("naming the current month reads exactly as no month", func(t *testing.T) {
		a := account(44)
		daily(a, "USD", "", "2026-09-01", "2026-09-30", 7)
		daily(a, "USD", "", "2026-10-01", "2026-10-25", 9)

		assert.Equal(t, run("2026-10-26", accountCols, scoped(a)), run("2026-10-26", accountCols, inMonth(scoped(a), "2026-10")))
	})

	t.Run("the service grain follows the month", func(t *testing.T) {
		a := account(45)
		daily(a, "USD", "Up", "2026-08-01", "2026-08-31", 1)
		daily(a, "USD", "Up", "2026-09-01", "2026-09-30", 2)
		daily(a, "USD", "Up", "2026-10-01", "2026-10-25", 50)

		r := one(run("2026-10-26", allCols, inMonth(scoped(a), "2026-09")))
		assert.Equal(t, "Up", r.Service.String)
		assert.InDelta(t, 60, r.MTD.Float64, 1e-9)
		assert.InDelta(t, 60-31, r.MTDChange.Float64, 1e-9)
	})

	t.Run("a month before an account's first bill is final with no spend, or has no row", func(t *testing.T) {
		a, later := account(46), account(47)
		daily(a, "USD", "", "2026-10-01", "2026-10-25", 9)
		daily(later, "USD", "", "2026-10-05", "2026-10-25", 9)

		r := one(run("2026-10-26", accountCols, inMonth(scoped(a, later), "2026-09")))
		assert.Equal(t, a, r.AccountID, "nothing in Aug, Sep or on 1 Oct: no row")
		assert.Equal(t, "2026-09-30", r.DataThrough.String, "a bill on 1 Oct settles September")
		assert.InDelta(t, 0, r.MTD.Float64, 1e-9)
		assert.False(t, r.Change.Valid)
	})
}

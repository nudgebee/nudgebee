package query

import (
	"fmt"
	"strings"
	"time"
)

// spendWindowsToday is the SQL date the windows are computed for. spends.date is
// a UTC calendar day stored as a midnight timestamp, so "today" is taken in UTC
// rather than the session's zone, and the scans cast it to a date.
// Tests replace it with a fixed date.
var spendWindowsToday = "(now() AT TIME ZONE 'UTC')::date"

// spendWindowsNow is the clock a month filter is checked against. Tests
// replace it with a fixed time.
var spendWindowsNow = func() time.Time { return time.Now().UTC() }

// spendWindowsMonth reads the optional month filter ("YYYY-MM", _eq) and
// returns the SQL date of that month's first day, or the current month's when
// there is none. The month replaces "this month": a closed month is read
// through its last final day, so every window, the projection and the change
// are computed for it exactly as for the current month. The filter is not a
// column; it is removed from a copy of the request's filters, which are shared
// with the caller, so generating SQL from the same request again still sees it.
func spendWindowsMonth(request *QueryRequest) (string, error) {
	current := "date_trunc('month', " + spendWindowsToday + ")::date"
	f, holder := locateBinaryFilter(&request.Where, "month")
	if holder == nil {
		return current, nil
	}
	request.Where = cloneWhereClause(request.Where)
	_, holder = locateBinaryFilter(&request.Where, "month")
	delete(holder, "month")
	v, ok := f[Eq].(string)
	if !ok || len(f) != 1 {
		return "", fmt.Errorf("spend month filter needs _eq with a YYYY-MM value")
	}
	month, err := time.Parse("2006-01", v)
	if err != nil || month.Year() < 2000 {
		return "", fmt.Errorf("spend month filter needs a YYYY-MM value, got %q", v)
	}
	now := spendWindowsNow()
	if month.After(time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, time.UTC)) {
		return "", fmt.Errorf("spend month %s has not started", v)
	}
	return "DATE '" + month.Format("2006-01-02") + "'", nil
}

// spendWindowsReplacer fills the window parameters shared by every spend
// table, plus the table's own placeholders, in one pass.
func spendWindowsReplacer(month string, oldnew ...string) *strings.Replacer {
	return strings.NewReplacer(append([]string{"{today}", spendWindowsToday, "{month}", month}, oldnew...)...)
}

const spendWindowsServiceExpr = "COALESCE(s.tags -> 'nb_service_name' ->> 0, 'Untagged')"

// spendWindowsUnitExpr groups rows with no currency together; equality joins
// would otherwise drop them. The output turns ” back into NULL.
const spendWindowsUnitExpr = "COALESCE(s.unit, '')"

var (
	spendWindowsServiceCols = map[string]bool{"resource_service_name": true, "service_rank": true, "share_of_account_pct": true, "mtd_change": true, "mover_rank": true}
	spendWindowsMoverCols   = map[string]bool{"top_mover_service": true, "top_mover_delta": true}
	spendWindowsYTDCols     = map[string]bool{"ytd_spend": true}
)

// spendWindowsDef builds the spend_windows_v2 subquery: one row per (account,
// billing currency), or per (account, currency, service) when the request reads
// a service column. Every window ends on D, the day before the newest stored
// row, because the newest day is restated by the next billing sync.
func spendWindowsDef(request QueryRequest) (string, QueryRequest, error) {
	month, err := spendWindowsMonth(&request)
	if err != nil {
		return "", request, err
	}
	scope := extractFilterSQL(&request, "tenant_id", "s.tenant") +
		extractFilterSQL(&request, "account_id", "s.cloud_account")

	var sql string
	if spendWindowsNamesColumns(request, spendWindowsServiceCols) {
		sql = spendWindowsServiceSQL(scope, month)
	} else {
		sql = spendWindowsAccountSQL(scope, month,
			requestReferencesColumns(request, spendWindowsYTDCols),
			requestReferencesColumns(request, spendWindowsMoverCols))
	}
	return "(" + sql + ") AS spend_windows_v2", request, nil
}

// spendWindowsNamesColumns is requestNamesColumns without its "no columns
// means every column" shortcut: the service grain changes the row shape, so it
// is chosen only when the request names a service column.
func spendWindowsNamesColumns(request QueryRequest, cols map[string]bool) bool {
	for _, col := range request.Columns {
		if cols[col.Name] {
			return true
		}
	}
	for _, ob := range request.OrderBy {
		if cols[ob.Column] {
			return true
		}
	}
	for _, gb := range request.GroupBy {
		if cols[gb] {
			return true
		}
	}
	return whereReferencesColumns(request.Where, cols) || whereReferencesColumns(request.Having, cols)
}

// spendWindowsParams anchors the windows on month M ({month}). today is capped
// at the first day of M+1, so a closed month reads through its last day and the
// day after it, which settles its last day as final.
const spendWindowsParams = `p AS (
	SELECT t.today,
		t.m AS m_start,
		(t.m - interval '1 month')::date AS lm_start,
		(t.m + interval '1 month')::date AS next_m_start,
		date_trunc('year', t.m)::date AS y_start
	FROM (SELECT least({today}, (m.m + interval '1 month')::date) AS today, m.m FROM (SELECT {month} AS m) m) t
)`

// spendWindowsDailySums rolls spends up to one row per group and day. spend is
// every non-credit row (charges plus adjustments such as discounts and Savings
// Plan negations); credits are the rows flagged out of the aggregate.
const spendWindowsDailySums = `COALESCE(sum(s.amount) FILTER (WHERE s.exclude_aggregate = false), 0) AS spend,
		COALESCE(sum(s.amount) FILTER (WHERE s.exclude_aggregate = false AND s.amount >= 0), 0) AS charges,
		COALESCE(sum(s.amount) FILTER (WHERE s.exclude_aggregate = false AND s.amount < 0), 0) AS adjustments,
		COALESCE(sum(s.amount) FILTER (WHERE s.exclude_aggregate = true AND s.amount < 0), 0) AS credits,
		bool_or(s.exclude_aggregate = false) AS has_spend`

// spendWindowsD is the last day treated as final for a group: the day before
// its newest row (capped at today), or NULL when that is not in this month.
// least() skips NULLs, so a group with no spend rows is guarded explicitly.
const spendWindowsD = `CASE WHEN max(x.date) FILTER (WHERE x.has_spend) IS NOT NULL
			AND least(max(x.date) FILTER (WHERE x.has_spend), (SELECT today FROM p)) - 1 >= (SELECT m_start FROM p)
			THEN least(max(x.date) FILTER (WHERE x.has_spend), (SELECT today FROM p)) - 1 END`

// spendWindowsSamePeriodEnd is the last day of the same-period window: day(D)
// of last month, clamped to its last day. A complete month (D is its last
// day) is compared with the whole of last month, so February is not measured
// against 1-28 January. NULL without a D, which least() would otherwise turn
// into the whole of last month.
const spendWindowsSamePeriodEnd = `CASE WHEN a.d = p.next_m_start - 1 THEN p.m_start - 1
		WHEN a.d IS NOT NULL THEN least(p.lm_start + (extract(day FROM a.d)::int - 1), p.m_start - 1) END`

// spendWindowsSums are the window totals over daily rows x for a group whose
// final day is a.d.
const spendWindowsSums = `COALESCE(sum(x.spend) FILTER (WHERE x.date >= p.m_start AND x.date <= a.d), 0) AS mtd_spend,
		COALESCE(sum(x.charges) FILTER (WHERE x.date >= p.m_start AND x.date <= a.d), 0) AS mtd_charges,
		COALESCE(sum(x.adjustments) FILTER (WHERE x.date >= p.m_start AND x.date <= a.d), 0) AS mtd_adjustments,
		COALESCE(sum(x.credits) FILTER (WHERE x.date >= p.m_start AND x.date <= a.d), 0) AS mtd_credits,
		COALESCE(sum(x.spend) FILTER (WHERE x.date >= p.lm_start AND x.date <= ` + spendWindowsSamePeriodEnd + `), 0) AS lm_same_period_spend,
		COALESCE(sum(x.spend) FILTER (WHERE x.date >= p.lm_start AND x.date < p.m_start), 0) AS lm_full_spend,
		percentile_cont(0.5) WITHIN GROUP (ORDER BY x.spend) FILTER (WHERE x.has_spend AND x.date > a.d - 7 AND x.date <= a.d) AS last7_median`

// spendWindowsDerived are the columns computed from the sums: the run rate is
// the median day of the trailing 7 days ending D, among the days that have
// rows, so one large day (a monthly fee, a usage spike) is not repeated over
// the rest of the month; it falls back to the month-to-date average.
const spendWindowsDerived = `to_char(w.d, 'YYYY-MM-DD') AS data_through,
		w.mtd_spend::float AS mtd_spend,
		w.mtd_charges::float AS mtd_charges,
		w.mtd_adjustments::float AS mtd_adjustments,
		w.mtd_credits::float AS mtd_credits,
		w.lm_same_period_spend::float AS lm_same_period_spend,
		w.lm_full_spend::float AS lm_full_spend,
		rr.run_rate_daily::float AS run_rate_daily,
		CASE WHEN w.d IS NULL THEN NULL
			ELSE (w.mtd_spend + rr.run_rate_daily * (extract(day FROM p.next_m_start - 1)::int - extract(day FROM w.d)::int))::float
		END AS projected_month_end,
		CASE WHEN w.lm_same_period_spend <> 0
			THEN ((w.mtd_spend - w.lm_same_period_spend) / abs(w.lm_same_period_spend) * 100)::float
		END AS change_vs_same_period_pct`

const spendWindowsRunRate = `CROSS JOIN LATERAL (
		SELECT CASE WHEN w.d IS NULL THEN NULL
			WHEN w.last7_median IS NOT NULL THEN w.last7_median
			ELSE w.mtd_spend / extract(day FROM w.d)::int
		END AS run_rate_daily
	) rr`

func spendWindowsAccountSQL(scope, month string, withYTD, withMover bool) string {
	// Without year to date, a group exists only if it has rows in the two months
	// the windows read.
	ytd, ytdCTE, ytdJoin, ytdGroup := "NULL::float", "", "", ""
	acct := `acct AS (
	SELECT x.tenant, x.cloud_account, x.unit, ` + spendWindowsD + ` AS d
	FROM daily x GROUP BY x.tenant, x.cloud_account, x.unit
)`
	if withYTD {
		// Year to date before last month is one grouped sum of spend rows, not a
		// per-day roll-up of every row since 1 January; the two months the
		// windows already read add the rest, through D. A group whose only spend
		// this year is older still gets its row, with no month figures; one with
		// no spend at all this year and nothing in the last two months has none.
		ytdCTE = `ytd_prior AS (
	SELECT s.tenant, s.cloud_account, ` + spendWindowsUnitExpr + ` AS unit, sum(s.amount) AS spend
	FROM spends s, p
	WHERE s.exclude_aggregate = false AND s.date >= p.y_start AND s.date < p.lm_start{scope}
	GROUP BY 1, 2, 3
),
`
		acct = `grp AS (
	SELECT tenant, cloud_account, unit FROM daily
	UNION
	SELECT tenant, cloud_account, unit FROM ytd_prior
),
acct AS (
	SELECT k.tenant, k.cloud_account, k.unit, ` + spendWindowsD + ` AS d
	FROM grp k
	LEFT JOIN daily x ON x.tenant = k.tenant AND x.cloud_account = k.cloud_account AND x.unit = k.unit
	GROUP BY k.tenant, k.cloud_account, k.unit
)`
		ytd = "COALESCE(yp.spend, 0) + COALESCE(sum(x.spend) FILTER (WHERE x.date >= p.y_start AND x.date <= COALESCE(a.d, p.m_start - 1)), 0)"
		ytdJoin = "\n\tLEFT JOIN ytd_prior yp ON yp.tenant = a.tenant AND yp.cloud_account = a.cloud_account AND yp.unit = a.unit"
		ytdGroup = ", yp.spend"
	}
	moverCTE, moverCols, moverJoin := "", "NULL::text AS top_mover_service, NULL::float AS top_mover_delta", ""
	if withMover {
		moverCTE = `,
svc_daily AS (
	SELECT s.tenant, s.cloud_account, ` + spendWindowsUnitExpr + ` AS unit, ` + spendWindowsServiceExpr + ` AS service, s.date::date AS date,
		COALESCE(sum(s.amount) FILTER (WHERE s.exclude_aggregate = false), 0) AS spend
	FROM spends s, p
	WHERE s.date >= p.lm_start AND s.date <= p.today{scope}
	GROUP BY 1, 2, 3, 4, 5
),
svc_delta AS (
	SELECT v.tenant, v.cloud_account, v.unit, v.service,
		COALESCE(sum(v.spend) FILTER (WHERE v.date >= p.m_start AND v.date <= a.d), 0)
		- COALESCE(sum(v.spend) FILTER (WHERE v.date >= p.lm_start AND v.date <= ` + spendWindowsSamePeriodEnd + `), 0) AS delta
	FROM svc_daily v JOIN acct a USING (tenant, cloud_account, unit) CROSS JOIN p
	GROUP BY v.tenant, v.cloud_account, v.unit, v.service
),
mover AS (
	SELECT DISTINCT ON (tenant, cloud_account, unit) tenant, cloud_account, unit, service, delta
	FROM svc_delta WHERE delta <> 0
	ORDER BY tenant, cloud_account, unit, abs(delta) DESC, service
)`
		moverCols = "mv.service AS top_mover_service, mv.delta::float AS top_mover_delta"
		moverJoin = "\n\tLEFT JOIN mover mv ON mv.tenant = w.tenant AND mv.cloud_account = w.cloud_account AND mv.unit = w.unit"
	}

	sql := `WITH ` + spendWindowsParams + `,
daily AS (
	SELECT s.tenant, s.cloud_account, ` + spendWindowsUnitExpr + ` AS unit, s.date::date AS date,
		` + spendWindowsDailySums + `
	FROM spends s, p
	WHERE s.date >= p.lm_start AND s.date <= p.today{scope}
	GROUP BY 1, 2, 3, 4
),
` + ytdCTE + acct + `,
sums AS (
	SELECT a.tenant, a.cloud_account, a.unit, a.d,
		` + spendWindowsSums + `,
		{ytd} AS ytd_spend
	FROM acct a
	LEFT JOIN daily x ON x.tenant = a.tenant AND x.cloud_account = a.cloud_account AND x.unit = a.unit` + ytdJoin + `
	CROSS JOIN p
	GROUP BY a.tenant, a.cloud_account, a.unit, a.d` + ytdGroup + `
)` + moverCTE + `
SELECT cast(w.tenant AS text) AS tenant_id, cast(w.cloud_account AS text) AS account_id, NULLIF(w.unit, '') AS currency_type,
		NULL::text AS resource_service_name,
		` + spendWindowsDerived + `,
		w.ytd_spend::float AS ytd_spend,
		` + moverCols + `,
		NULL::int AS service_rank,
		NULL::float AS share_of_account_pct,
		NULL::float AS mtd_change,
		NULL::int AS mover_rank
	FROM sums w CROSS JOIN p
	` + spendWindowsRunRate + moverJoin

	return spendWindowsReplacer(month, "{scope}", scope, "{ytd}", ytd).Replace(sql)
}

// spendWindowsServiceSQL is the service grain: the month windows per service,
// each measured against its account's D, ranked by spend this month and by the
// size of its change (mover_rank, in top_mover_*'s order; a service that did
// not change is not ranked). It scans two months only; year to date exists at
// the account grain.
func spendWindowsServiceSQL(scope, month string) string {
	sql := `WITH ` + spendWindowsParams + `,
daily AS (
	SELECT s.tenant, s.cloud_account, ` + spendWindowsUnitExpr + ` AS unit, ` + spendWindowsServiceExpr + ` AS service, s.date::date AS date,
		` + spendWindowsDailySums + `
	FROM spends s, p
	WHERE s.date >= p.lm_start AND s.date <= p.today{scope}
	GROUP BY 1, 2, 3, 4, 5
),
acct AS (
	SELECT x.tenant, x.cloud_account, x.unit, ` + spendWindowsD + ` AS d
	FROM daily x GROUP BY x.tenant, x.cloud_account, x.unit
),
sums AS (
	SELECT a.tenant, a.cloud_account, a.unit, x.service, a.d,
		` + spendWindowsSums + `
	FROM acct a
	JOIN daily x ON x.tenant = a.tenant AND x.cloud_account = a.cloud_account AND x.unit = a.unit
	CROSS JOIN p
	GROUP BY a.tenant, a.cloud_account, a.unit, x.service, a.d
	HAVING bool_or(x.has_spend)
)
SELECT cast(w.tenant AS text) AS tenant_id, cast(w.cloud_account AS text) AS account_id, NULLIF(w.unit, '') AS currency_type,
		w.service AS resource_service_name,
		` + spendWindowsDerived + `,
		NULL::float AS ytd_spend,
		NULL::text AS top_mover_service,
		NULL::float AS top_mover_delta,
		row_number() OVER (PARTITION BY w.tenant, w.cloud_account, w.unit ORDER BY w.mtd_spend DESC, w.service) AS service_rank,
		CASE WHEN sum(w.mtd_spend) OVER (PARTITION BY w.tenant, w.cloud_account, w.unit) <> 0
			THEN (w.mtd_spend / sum(w.mtd_spend) OVER (PARTITION BY w.tenant, w.cloud_account, w.unit) * 100)::float
		END AS share_of_account_pct,
		(w.mtd_spend - w.lm_same_period_spend)::float AS mtd_change,
		CASE WHEN w.mtd_spend - w.lm_same_period_spend <> 0
			THEN row_number() OVER (PARTITION BY w.tenant, w.cloud_account, w.unit
				ORDER BY w.mtd_spend - w.lm_same_period_spend = 0, abs(w.mtd_spend - w.lm_same_period_spend) DESC, w.service)
		END AS mover_rank
	FROM sums w CROSS JOIN p
	` + spendWindowsRunRate

	return spendWindowsReplacer(month, "{scope}", scope).Replace(sql)
}

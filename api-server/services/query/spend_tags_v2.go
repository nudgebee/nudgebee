package query

import (
	"fmt"
	"strings"
)

// The spend-by-tag tables read the same window as spend_windows_v2: this month
// through each account's D, against the same days of last month, over bill rows
// (exclude_aggregate = false). D comes from the same fragments over the same
// scope, so a currency's rows add up to spend_windows_v2's mtd_spend for the
// same accounts.
//
// Kubernetes cluster accounts are left out: their rows estimate compute that
// the cloud account's bill already holds.
//
// Each row still names its account, so the engine's account restriction applies
// to the outer query as it does to every spend table. Per-currency figures (the
// value count, the top values, the top services) are computed in the SQL over
// the rows the pushed-down scope admits, which already carries the caller's
// tenant and account restriction.

const (
	// spendTagsTopValues is how many values a split names per currency; the rest
	// share one other_values row, so the rows still add up.
	spendTagsTopValues = 50
	// spendTagsTopServices is how many services the spend without the key is
	// broken into per currency; the rest share one untagged_other_services row.
	spendTagsTopServices = 10
	// spendTagsTopResources is how many resources the drawer lists.
	spendTagsTopResources = 100
)

const spendTagsCloudOnly = " AND s.cloud_account NOT IN (SELECT ca.id FROM cloud_accounts ca WHERE ca.cloud_provider = 'K8s')"

// spendTagsScope is the pushed-down tenant and account restriction plus the
// cluster exclusion, for every scan of spends. Every tenant and account filter
// on the and-chain is pushed, not only the first: the per-currency figures are
// computed inside the scan, so a caller's own wider account filter must not
// replace the security layer's.
func spendTagsScope(request QueryRequest) string {
	return spendTagsAllFilters(request.Where, "tenant_id", "s.tenant") +
		spendTagsAllFilters(request.Where, "account_id", "s.cloud_account") +
		spendTagsCloudOnly
}

// spendTagsAllFilters renders every _eq/_in filter on filterName found in where
// and its and-chain (never under _or or _not, which do not bind every row). An
// empty _in matches nothing. Filters are left in place for the outer WHERE.
func spendTagsAllFilters(where QueryWhereClause, filterName, sqlColumn string) string {
	dialect := &postgresDialect{}
	var sql string
	if f, ok := where.Binary[filterName]; ok {
		if v, ok := f[Eq]; ok {
			sql += " AND " + sqlColumn + " = " + dialect.QuoteLiteral(v)
		}
		if in, ok := f[In]; ok {
			vals, _ := in.([]any)
			if ids, isStrings := in.([]string); isStrings {
				vals = make([]any, len(ids))
				for i, id := range ids {
					vals[i] = id
				}
			}
			if len(vals) == 0 {
				sql += " AND FALSE"
			} else {
				quoted := make([]string, len(vals))
				for i, v := range vals {
					quoted[i] = dialect.QuoteLiteral(v)
				}
				sql += " AND " + sqlColumn + " IN (" + strings.Join(quoted, ",") + ")"
			}
		}
	}
	for _, and := range where.And {
		sql += spendTagsAllFilters(and, filterName, sqlColumn)
	}
	return sql
}

// spendTagsRequiredEq returns the quoted value of a filter the table cannot run
// without. It must be a single _eq on the and-chain, where it constrains every
// row; anything else is refused, naming the filter.
func spendTagsRequiredEq(request QueryRequest, table, filter string) (string, error) {
	f, holder := locateBinaryFilter(&request.Where, filter)
	if holder == nil {
		return "", fmt.Errorf("%s needs a %s filter with _eq", table, filter)
	}
	v, ok := f[Eq].(string)
	if !ok || v == "" {
		return "", fmt.Errorf("%s needs a %s filter with _eq and a non-empty value", table, filter)
	}
	return (&postgresDialect{}).QuoteLiteral(v), nil
}

// spendTagsValueExpr reads one tag's value from the key expression keyExpr:
// provider tags are stored as one-element arrays, a few writers store a plain
// string. An empty array, a JSON null or any other shape is no value.
func spendTagsValueExpr(keyExpr string) string {
	return "CASE jsonb_typeof(s.tags -> " + keyExpr + ")" +
		" WHEN 'array' THEN s.tags -> " + keyExpr + " ->> 0" +
		" WHEN 'string' THEN s.tags ->> " + keyExpr + " END"
}

// spendTagsWindow is the CTE prefix every table shares: the window parameters,
// the daily roll-up and each group's D, exactly as spend_windows_v2 builds them.
func spendTagsWindow() string {
	return `WITH ` + spendWindowsParams + `,
daily AS (
	SELECT s.tenant, s.cloud_account, ` + spendWindowsUnitExpr + ` AS unit, s.date::date AS date,
		` + spendWindowsDailySums + `
	FROM spends s, p
	WHERE s.date >= p.lm_start AND s.date <= p.today{scope}
	GROUP BY 1, 2, 3, 4
),
acct AS (
	SELECT x.tenant, x.cloud_account, x.unit, ` + spendWindowsD + ` AS d
	FROM daily x GROUP BY x.tenant, x.cloud_account, x.unit
)`
}

// spendTagsJoinAcct joins a spends scan to its group's D.
const spendTagsJoinAcct = `JOIN acct a ON a.tenant = s.tenant AND a.cloud_account = s.cloud_account AND a.unit = ` + spendWindowsUnitExpr

// spendTagsReplace fills the template's placeholders in one pass, so text from
// the request (the quoted key and service) is never read as a placeholder.
func spendTagsReplace(sql, month, scope, key, service string) string {
	return spendWindowsReplacer(month, "{scope}", scope, "{key}", key, "{service}", service).Replace(sql)
}

// spendTagKeysDef builds spend_tag_keys_v2: per (account, currency, key), the
// spend this month that carries the key, and how many values the key has across
// every account in scope. Keys starting nb_ are ours and never listed.
func spendTagKeysDef(request QueryRequest) (string, QueryRequest, error) {
	month, err := spendWindowsMonth(&request)
	if err != nil {
		return "", request, err
	}
	scope := spendTagsScope(request)
	sql := spendTagsWindow() + `,
kv AS (
	SELECT s.tenant, s.cloud_account, ` + spendWindowsUnitExpr + ` AS unit, k.key, s.amount,
		` + spendTagsValueExpr("k.key") + ` AS value
	FROM spends s ` + spendTagsJoinAcct + `
	CROSS JOIN p
	CROSS JOIN LATERAL jsonb_object_keys(CASE WHEN jsonb_typeof(s.tags) = 'object' THEN s.tags END) AS k(key)
	WHERE s.exclude_aggregate = false AND s.date >= p.m_start AND s.date < a.d + 1{scope}
		AND k.key NOT LIKE 'nb\_%'
		AND ` + spendTagsValueExpr("k.key") + ` IS NOT NULL
),
vc AS (
	SELECT tenant, unit, key, count(DISTINCT value) AS value_count FROM kv GROUP BY 1, 2, 3
)
SELECT cast(kv.tenant AS text) AS tenant_id, cast(kv.cloud_account AS text) AS account_id, NULLIF(kv.unit, '') AS currency_type,
		kv.key AS tag_key,
		sum(kv.amount)::float AS covered_spend,
		max(vc.value_count)::int AS value_count,
		to_char(max(a.d), 'YYYY-MM-DD') AS data_through
	FROM kv
	JOIN vc ON vc.tenant = kv.tenant AND vc.unit = kv.unit AND vc.key = kv.key
	JOIN acct a ON a.tenant = kv.tenant AND a.cloud_account = kv.cloud_account AND a.unit = kv.unit
	GROUP BY kv.tenant, kv.cloud_account, kv.unit, kv.key`
	return "(" + spendTagsReplace(sql, month, scope, "", "") + ") AS spend_tag_keys_v2", request, nil
}

// spendTagValuesDef builds spend_tag_values_v2 for one key: per account and
// currency, the spend of each of the currency's top values (row_kind value), of
// the rest (other_values), and of the bill without the key, broken into the
// currency's top services (untagged) and the rest (untagged_other_services).
// The rows of a currency add up to its bill.
func spendTagValuesDef(request QueryRequest) (string, QueryRequest, error) {
	key, err := spendTagsRequiredEq(request, "spend_tag_values_v2", "tag_key")
	if err != nil {
		return "", request, err
	}
	month, err := spendWindowsMonth(&request)
	if err != nil {
		return "", request, err
	}
	scope := spendTagsScope(request)
	sql := spendTagsWindow() + `,
bill AS (
	SELECT s.tenant, s.cloud_account, ` + spendWindowsUnitExpr + ` AS unit, s.cloud_resource_id,
		` + spendTagsValueExpr("{key}") + ` AS value,
		` + spendWindowsServiceExpr + ` AS service,
		CASE WHEN s.date >= p.m_start THEN s.amount ELSE 0 END AS mtd,
		CASE WHEN s.date < p.m_start THEN s.amount ELSE 0 END AS lm,
		s.date >= p.m_start AS this_month
	FROM spends s ` + spendTagsJoinAcct + `
	CROSS JOIN p
	WHERE s.exclude_aggregate = false AND s.date >= p.lm_start AND s.date <= p.today{scope}
		AND ((s.date >= p.m_start AND s.date < a.d + 1)
			OR (s.date < p.m_start AND s.date < ` + spendWindowsSamePeriodEnd + ` + 1))
),
vr AS (
	SELECT tenant, unit, value, row_number() OVER (PARTITION BY tenant, unit ORDER BY sum(mtd) DESC, value) AS rk
	FROM bill WHERE value IS NOT NULL GROUP BY tenant, unit, value
),
sr AS (
	SELECT tenant, unit, service, row_number() OVER (PARTITION BY tenant, unit ORDER BY sum(mtd) DESC, service) AS rk
	FROM bill WHERE value IS NULL GROUP BY tenant, unit, service
),
labeled AS (
	SELECT b.tenant, b.cloud_account, b.unit, b.cloud_resource_id, b.mtd, b.lm, b.this_month,
		CASE
			WHEN b.value IS NOT NULL AND vr.rk <= ` + fmt.Sprint(spendTagsTopValues) + ` THEN 'value'
			WHEN b.value IS NOT NULL THEN 'other_values'
			WHEN sr.rk <= ` + fmt.Sprint(spendTagsTopServices) + ` THEN 'untagged'
			ELSE 'untagged_other_services'
		END AS row_kind,
		CASE WHEN b.value IS NOT NULL AND vr.rk <= ` + fmt.Sprint(spendTagsTopValues) + ` THEN b.value END AS tag_value,
		CASE WHEN b.value IS NULL AND sr.rk <= ` + fmt.Sprint(spendTagsTopServices) + ` THEN b.service END AS service
	FROM bill b
	LEFT JOIN vr ON b.value IS NOT NULL AND vr.tenant = b.tenant AND vr.unit = b.unit AND vr.value = b.value
	LEFT JOIN sr ON b.value IS NULL AND sr.tenant = b.tenant AND sr.unit = b.unit AND sr.service = b.service
)
SELECT cast(l.tenant AS text) AS tenant_id, cast(l.cloud_account AS text) AS account_id, NULLIF(l.unit, '') AS currency_type,
		{key}::text AS tag_key,
		l.row_kind,
		l.tag_value,
		l.service AS resource_service_name,
		sum(l.mtd)::float AS mtd_spend,
		sum(l.lm)::float AS lm_same_period_spend,
		count(DISTINCT l.cloud_resource_id) FILTER (WHERE l.this_month)::int AS resource_count,
		to_char(a.d, 'YYYY-MM-DD') AS data_through
	FROM labeled l
	JOIN acct a ON a.tenant = l.tenant AND a.cloud_account = l.cloud_account AND a.unit = l.unit
	GROUP BY l.tenant, l.cloud_account, l.unit, l.row_kind, l.tag_value, l.service, a.d`
	return "(" + spendTagsReplace(sql, month, scope, key, "") + ") AS spend_tag_values_v2", request, nil
}

// spendTagResourcesDef builds spend_tag_resources_v2: the top resources of one
// service, this month, on bill rows without one key, across the accounts in
// scope.
func spendTagResourcesDef(request QueryRequest) (string, QueryRequest, error) {
	key, err := spendTagsRequiredEq(request, "spend_tag_resources_v2", "tag_key")
	if err != nil {
		return "", request, err
	}
	service, err := spendTagsRequiredEq(request, "spend_tag_resources_v2", "resource_service_name")
	if err != nil {
		return "", request, err
	}
	month, err := spendWindowsMonth(&request)
	if err != nil {
		return "", request, err
	}
	scope := spendTagsScope(request)
	sql := spendTagsWindow() + `,
top AS (
	SELECT s.tenant, s.cloud_account, ` + spendWindowsUnitExpr + ` AS unit, s.cloud_resource_id, sum(s.amount) AS mtd,
		row_number() OVER (PARTITION BY s.tenant, ` + spendWindowsUnitExpr + ` ORDER BY sum(s.amount) DESC, s.cloud_resource_id) AS rk
	FROM spends s ` + spendTagsJoinAcct + `
	CROSS JOIN p
	WHERE s.exclude_aggregate = false AND s.date >= p.m_start AND s.date < a.d + 1{scope}
		AND s.cloud_resource_id IS NOT NULL
		AND ` + spendTagsValueExpr("{key}") + ` IS NULL
		AND ` + spendWindowsServiceExpr + ` = {service}
	GROUP BY s.tenant, s.cloud_account, ` + spendWindowsUnitExpr + `, s.cloud_resource_id
)
SELECT cast(t.tenant AS text) AS tenant_id, cast(t.cloud_account AS text) AS account_id, NULLIF(t.unit, '') AS currency_type,
		{key}::text AS tag_key,
		{service}::text AS resource_service_name,
		cast(t.cloud_resource_id AS text) AS resource_id,
		cr.name AS resource_name,
		t.mtd::float AS mtd_spend
	FROM top t
	LEFT JOIN cloud_resourses cr ON cr.id = t.cloud_resource_id
	WHERE t.rk <= ` + fmt.Sprint(spendTagsTopResources)
	return "(" + spendTagsReplace(sql, month, scope, key, service) + ") AS spend_tag_resources_v2", request, nil
}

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
func spendTagsReplace(sql, month, scope, tagFilter, key, service, value string) string {
	return spendWindowsReplacer(month, "{scope}", scope, "{tagfilter}", tagFilter, "{key}", key, "{service}", service, "{value}", value).Replace(sql)
}

// spendTagsOptionalEq returns the quoted value of an optional single-_eq
// filter that is not a column, removing it from a copy of the request's
// filters, or "" when the request has none.
func spendTagsOptionalEq(request *QueryRequest, table, filter string) (string, error) {
	f, holder := locateBinaryFilter(&request.Where, filter)
	if holder == nil {
		return "", nil
	}
	request.Where = cloneWhereClause(request.Where)
	_, holder = locateBinaryFilter(&request.Where, filter)
	delete(holder, filter)
	v, ok := f[Eq].(string)
	if !ok || v == "" || len(f) != 1 {
		return "", fmt.Errorf("%s needs %s as a single _eq with a non-empty value", table, filter)
	}
	return (&postgresDialect{}).QuoteLiteral(v), nil
}

// spendTagsFilter narrows the bill rows a table reads to those carrying every
// tag_filter_key = tag_filter_value pair in the request. Each pair sits in one
// filter object, so several pairs can be ANDed (a view's filter and a drawer's
// value). It applies to the scans that sum spend, never to the window, so each
// account's final day D stays the day of its whole bill. The pairs are not
// columns; they are removed from a copy of the request's filters.
func spendTagsFilter(request *QueryRequest, table string) (string, error) {
	if _, holder := locateBinaryFilter(&request.Where, "tag_filter_value"); holder == nil {
		if _, holder := locateBinaryFilter(&request.Where, "tag_filter_key"); holder == nil {
			return "", nil
		}
	}
	request.Where = cloneWhereClause(request.Where)
	dialect := &postgresDialect{}
	var sql string
	for {
		keyFilter, holder := locateBinaryFilter(&request.Where, "tag_filter_key")
		if holder == nil {
			break
		}
		valueFilter, paired := holder["tag_filter_value"]
		key, keyOK := keyFilter[Eq].(string)
		value, valueOK := valueFilter[Eq].(string)
		if !paired || !keyOK || !valueOK || key == "" || value == "" || len(keyFilter) != 1 || len(valueFilter) != 1 {
			return "", fmt.Errorf("%s needs tag_filter_key and tag_filter_value together, each a single _eq with a non-empty value", table)
		}
		delete(holder, "tag_filter_key")
		delete(holder, "tag_filter_value")
		sql += " AND " + spendTagsValueExpr(dialect.QuoteLiteral(key)) + " = " + dialect.QuoteLiteral(value)
	}
	if _, holder := locateBinaryFilter(&request.Where, "tag_filter_value"); holder != nil {
		return "", fmt.Errorf("%s needs tag_filter_key and tag_filter_value together, each a single _eq with a non-empty value", table)
	}
	return sql, nil
}

// spendTagKeysDef builds spend_tag_keys_v2: per (account, currency, key), the
// spend this month that carries the key, and how many values the key has across
// every account in scope. Keys starting nb_ are ours and never listed.
//
// Each row also carries the bill the key is measured against, so every reader
// gets one coverage figure: providers are the clouds whose accounts carry the
// key, and scope_spend, scope_accounts and scope_data_through cover the in-scope
// accounts of those clouds in the row's currency. Under a tag filter the bill
// is the filtered spend, which the filter key's own rows hold, since every
// filtered line carries it.
//
// A currency of those clouds where no line carries the key still has a bill to
// split: each of its accounts gets a row with no coverage, so the key reads as
// untagged there instead of dropping the currency.
func spendTagKeysDef(request QueryRequest) (string, QueryRequest, error) {
	month, err := spendWindowsMonth(&request)
	if err != nil {
		return "", request, err
	}
	filterKey := "NULL"
	if f, holder := locateBinaryFilter(&request.Where, "tag_filter_key"); holder != nil {
		if k, ok := f[Eq].(string); ok {
			filterKey = (&postgresDialect{}).QuoteLiteral(k)
		}
	}
	tagFilter, err := spendTagsFilter(&request, "spend_tag_keys_v2")
	if err != nil {
		return "", request, err
	}
	bill := `SELECT a.tenant, a.cloud_account, a.unit, a.d,
		COALESCE(sum(x.spend) FILTER (WHERE x.date >= p.m_start AND x.date <= a.d), 0) AS amount
	FROM acct a CROSS JOIN p
	JOIN daily x ON x.tenant = a.tenant AND x.cloud_account = a.cloud_account AND x.unit = a.unit
	GROUP BY a.tenant, a.cloud_account, a.unit, a.d`
	if tagFilter != "" {
		bill = `SELECT kv.tenant, kv.cloud_account, kv.unit, a.d, sum(kv.amount) AS amount
	FROM kv JOIN acct a ON a.tenant = kv.tenant AND a.cloud_account = kv.cloud_account AND a.unit = kv.unit
	WHERE kv.key = {key}
	GROUP BY kv.tenant, kv.cloud_account, kv.unit, a.d`
	}
	scope := spendTagsScope(request)
	// {key} is the first filter key: kept in kv even when it is one of ours, so
	// the filtered bill can be read from its rows.
	sql := spendTagsWindow() + `,
kv AS (
	SELECT s.tenant, s.cloud_account, ` + spendWindowsUnitExpr + ` AS unit, k.key, s.amount,
		` + spendTagsValueExpr("k.key") + ` AS value
	FROM spends s ` + spendTagsJoinAcct + `
	CROSS JOIN p
	CROSS JOIN LATERAL jsonb_object_keys(CASE WHEN jsonb_typeof(s.tags) = 'object' THEN s.tags END) AS k(key)
	WHERE s.exclude_aggregate = false AND s.date >= p.m_start AND s.date < a.d + 1{scope}{tagfilter}
		AND (k.key NOT LIKE 'nb\_%' OR k.key = {key})
		AND ` + spendTagsValueExpr("k.key") + ` IS NOT NULL
),
vc AS (
	SELECT tenant, unit, key, count(DISTINCT value) AS value_count FROM kv GROUP BY 1, 2, 3
),
prov AS (
	SELECT x.tenant, x.key, string_agg(DISTINCT ca.cloud_provider, ',' ORDER BY ca.cloud_provider) AS providers
	FROM (SELECT DISTINCT tenant, cloud_account, key FROM kv) x
	JOIN cloud_accounts ca ON ca.id = x.cloud_account AND COALESCE(ca.cloud_provider, '') <> ''
	GROUP BY x.tenant, x.key
),
bill AS (
	` + bill + `
),
sb AS MATERIALIZED (
	SELECT k.tenant, k.key, pr.providers, b.cloud_account, b.unit, b.d, b.amount
	FROM (SELECT DISTINCT tenant, key FROM vc) k
	LEFT JOIN prov pr ON pr.tenant = k.tenant AND pr.key = k.key
	JOIN bill b ON b.tenant = k.tenant
	LEFT JOIN cloud_accounts ca ON ca.id = b.cloud_account
	WHERE pr.providers IS NULL OR ca.cloud_provider = ANY(string_to_array(pr.providers, ','))
),
sc AS MATERIALIZED (
	SELECT tenant, unit, key, max(providers) AS providers,
		sum(amount) AS scope_spend, count(DISTINCT cloud_account) AS scope_accounts, max(d) AS scope_d
	FROM sb GROUP BY tenant, unit, key
),
cov AS MATERIALIZED (
	SELECT tenant, cloud_account, unit, key, sum(amount) AS covered
	FROM kv WHERE key NOT LIKE 'nb\_%' GROUP BY 1, 2, 3, 4
)
SELECT cast(c.tenant AS text) AS tenant_id, cast(c.cloud_account AS text) AS account_id, NULLIF(c.unit, '') AS currency_type,
		c.key AS tag_key,
		c.covered::float AS covered_spend,
		vc.value_count::int AS value_count,
		to_char(a.d, 'YYYY-MM-DD') AS data_through,
		sc.providers,
		sc.scope_spend::float AS scope_spend,
		sc.scope_accounts::int AS scope_accounts,
		to_char(sc.scope_d, 'YYYY-MM-DD') AS scope_data_through
	FROM cov c
	JOIN vc ON vc.tenant = c.tenant AND vc.unit = c.unit AND vc.key = c.key
	JOIN acct a ON a.tenant = c.tenant AND a.cloud_account = c.cloud_account AND a.unit = c.unit
	LEFT JOIN sc ON sc.tenant = c.tenant AND sc.unit = c.unit AND sc.key = c.key
UNION ALL
SELECT cast(sb.tenant AS text), cast(sb.cloud_account AS text), NULLIF(sb.unit, ''),
		sb.key,
		0::float,
		0,
		to_char(sb.d, 'YYYY-MM-DD'),
		sc.providers,
		sc.scope_spend::float,
		sc.scope_accounts::int,
		to_char(sc.scope_d, 'YYYY-MM-DD')
	FROM sb
	JOIN sc ON sc.tenant = sb.tenant AND sc.unit = sb.unit AND sc.key = sb.key
	WHERE sb.key NOT LIKE 'nb\_%'
		AND NOT EXISTS (SELECT 1 FROM cov c WHERE c.tenant = sb.tenant AND c.unit = sb.unit AND c.key = sb.key)`
	return "(" + spendTagsReplace(sql, month, scope, tagFilter, filterKey, "", "") + ") AS spend_tag_keys_v2", request, nil
}

// spendTagValuesDef builds spend_tag_values_v2 for one key: per account and
// currency, the spend of each of the currency's top values (row_kind value), of
// the rest (other_values), and of the bill without the key, broken into the
// currency's top services (untagged), the rest (untagged_other_services) and
// the lines with no resource, which no tag can sit on (untagged_no_resource).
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
	tagFilter, err := spendTagsFilter(&request, "spend_tag_values_v2")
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
	WHERE s.exclude_aggregate = false AND s.date >= p.lm_start AND s.date <= p.today{scope}{tagfilter}
		AND ((s.date >= p.m_start AND s.date < a.d + 1)
			OR (s.date < p.m_start AND s.date < ` + spendWindowsSamePeriodEnd + ` + 1))
),
vr AS (
	SELECT tenant, unit, value, row_number() OVER (PARTITION BY tenant, unit ORDER BY sum(mtd) DESC, value) AS rk
	FROM bill WHERE value IS NOT NULL GROUP BY tenant, unit, value
),
sr AS (
	SELECT tenant, unit, service, row_number() OVER (PARTITION BY tenant, unit ORDER BY sum(mtd) DESC, service) AS rk
	FROM bill WHERE value IS NULL AND cloud_resource_id IS NOT NULL GROUP BY tenant, unit, service
),
labeled AS (
	SELECT b.tenant, b.cloud_account, b.unit, b.cloud_resource_id, b.mtd, b.lm, b.this_month,
		CASE
			WHEN b.value IS NOT NULL AND vr.rk <= ` + fmt.Sprint(spendTagsTopValues) + ` THEN 'value'
			WHEN b.value IS NOT NULL THEN 'other_values'
			WHEN b.cloud_resource_id IS NULL THEN 'untagged_no_resource'
			WHEN sr.rk <= ` + fmt.Sprint(spendTagsTopServices) + ` THEN 'untagged'
			ELSE 'untagged_other_services'
		END AS row_kind,
		CASE WHEN b.value IS NOT NULL AND vr.rk <= ` + fmt.Sprint(spendTagsTopValues) + ` THEN b.value END AS tag_value,
		CASE WHEN b.value IS NULL AND b.cloud_resource_id IS NOT NULL AND sr.rk <= ` + fmt.Sprint(spendTagsTopServices) + ` THEN b.service END AS service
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
	return "(" + spendTagsReplace(sql, month, scope, tagFilter, key, "", "") + ") AS spend_tag_values_v2", request, nil
}

// spendTagResourcesDef builds spend_tag_resources_v2: the top resources of one
// service, this month, on bill rows without one key, across the accounts in
// scope.
func spendTagResourcesDef(request QueryRequest) (string, QueryRequest, error) {
	key, err := spendTagsRequiredEq(request, "spend_tag_resources_v2", "tag_key")
	if err != nil {
		return "", request, err
	}
	// With tag_value the resources are those carrying key = value, across
	// every service unless one is named; without it, those of one service
	// whose bill carries no key.
	value, err := spendTagsOptionalEq(&request, "spend_tag_resources_v2", "tag_value")
	if err != nil {
		return "", request, err
	}
	service := ""
	if _, holder := locateBinaryFilter(&request.Where, "resource_service_name"); value == "" || holder != nil {
		service, err = spendTagsRequiredEq(request, "spend_tag_resources_v2", "resource_service_name")
		if err != nil {
			return "", request, err
		}
	}
	month, err := spendWindowsMonth(&request)
	if err != nil {
		return "", request, err
	}
	tagFilter, err := spendTagsFilter(&request, "spend_tag_resources_v2")
	if err != nil {
		return "", request, err
	}
	scope := spendTagsScope(request)
	match := spendTagsValueExpr("{key}") + ` IS NULL`
	if value != "" {
		match = spendTagsValueExpr("{key}") + ` = {value}`
	}
	serviceMatch := ""
	if service != "" {
		serviceMatch = `
		AND ` + spendWindowsServiceExpr + ` = {service}`
	}
	sql := spendTagsWindow() + `,
top AS (
	SELECT s.tenant, s.cloud_account, ` + spendWindowsUnitExpr + ` AS unit, s.cloud_resource_id, ` + spendWindowsServiceExpr + ` AS service, sum(s.amount) AS mtd,
		row_number() OVER (PARTITION BY s.tenant, ` + spendWindowsUnitExpr + ` ORDER BY sum(s.amount) DESC, s.cloud_resource_id) AS rk
	FROM spends s ` + spendTagsJoinAcct + `
	CROSS JOIN p
	WHERE s.exclude_aggregate = false AND s.date >= p.m_start AND s.date < a.d + 1{scope}{tagfilter}
		AND s.cloud_resource_id IS NOT NULL
		AND ` + match + serviceMatch + `
	GROUP BY s.tenant, s.cloud_account, ` + spendWindowsUnitExpr + `, s.cloud_resource_id, ` + spendWindowsServiceExpr + `
)
SELECT cast(t.tenant AS text) AS tenant_id, cast(t.cloud_account AS text) AS account_id, NULLIF(t.unit, '') AS currency_type,
		{key}::text AS tag_key,
		t.service AS resource_service_name,
		cast(t.cloud_resource_id AS text) AS resource_id,
		cr.name AS resource_name,
		t.mtd::float AS mtd_spend
	FROM top t
	LEFT JOIN cloud_resourses cr ON cr.id = t.cloud_resource_id
	WHERE t.rk <= ` + fmt.Sprint(spendTagsTopResources)
	return "(" + spendTagsReplace(sql, month, scope, tagFilter, key, service, value) + ") AS spend_tag_resources_v2", request, nil
}

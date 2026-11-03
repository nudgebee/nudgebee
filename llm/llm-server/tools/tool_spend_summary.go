package tools

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
)

func init() {
	core.RegisterNBToolFactory(ToolSpendSummary, func(accountId string) (core.NBTool, error) {
		return SpendSummaryTool{}, nil
	})
}

const ToolSpendSummary = "spend_summary"

// SpendSummaryTool provides pre-aggregated cloud spend data grouped by account or service.
// Unlike SQL-executor tools, it runs fixed parameterized queries — no LLM-generated SQL.
type SpendSummaryTool struct{}

func (t SpendSummaryTool) Name() string             { return ToolSpendSummary }
func (t SpendSummaryTool) GetType() core.NBToolType { return core.NBToolTypeTool }

func (t SpendSummaryTool) Description() string {
	return "Retrieves pre-aggregated cloud spend summary. Returns spend amounts, period-over-period changes, and estimated savings. " +
		"Savings count each opportunity once (alternative purchase options for the same commitment are collapsed to the best one), so they match the recommendations tool and the Optimise page. " +
		"Spend amounts are gross usage cost — provider credits/refunds are excluded; the separate top-level 'credits' field carries the window's credit total (negative or zero). " +
		"Spend amounts are in the account's billing currency (currency_type); estimated savings are USD (savings_currency). " +
		"Covers one account: the current one, or another account passed as target. " +
		"Optional group_by parameter: 'cloud_account' (default) for the account's total or 'service' for per-service breakdown. " +
		"Optional window parameter: any '{N}d' value from 1 to 365 days (e.g. '7d', '15d', '30d', '90d'). Defaults to '30d'. " +
		"It reads a rolling window, not a calendar month, so its figures are not comparable to the FinOps tab; for a calendar month use spend_forecast."
}

func (t SpendSummaryTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"group_by": {
				Type:        core.ToolSchemaTypeString,
				Description: "How to group spend data. 'cloud_account' for the account's total, 'service' for per-service breakdown.",
				Enum:        []any{"cloud_account", "service"},
				Default:     "cloud_account",
			},
			"window": {
				Type:        core.ToolSchemaTypeString,
				Description: "Time window for spend data as '{N}d' (e.g. '7d', '15d', '30d', '90d'). Range: 1–365 days.",
				Default:     "30d",
			},
			"filter": {
				Type:        core.ToolSchemaTypeString,
				Description: "Optional case-insensitive substring to scope results to a specific entity. With group_by='service' it matches the service name (e.g. 'elasticsearch'); with group_by='cloud_account' it matches the account name. Use this when the user asks about ONE service/account so only the relevant rows are returned instead of the top-N.",
			},
		},
		Required: []string{},
	}
}

// InferToolRequestType classifies this tool as read-only so it can be parallelized safely.
func (t SpendSummaryTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeRead, nil
}

func (t SpendSummaryTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	nbCtx = nbCtx.ForTarget()
	if v, _ := input.Arguments["account_id"].(string); v != "" {
		return core.NBToolResponse{Data: spendAccountIDRefusal(ToolSpendSummary), Status: core.NBToolResponseStatusError}, nil
	}
	groupBy := "cloud_account"
	window := "30d"
	filter := ""

	if v, ok := input.Arguments["group_by"].(string); ok && v != "" {
		groupBy = v
	}
	if v, ok := input.Arguments["window"].(string); ok && v != "" {
		window = v
	}
	if v, ok := input.Arguments["filter"].(string); ok && v != "" {
		filter = strings.TrimSpace(v)
	}

	windowDays, err := parseWindowDays(window)
	if err != nil {
		return core.NBToolResponse{
			Data:   err.Error(),
			Status: core.NBToolResponseStatusError,
		}, nil
	}
	window = fmt.Sprintf("%dd", windowDays)

	// One account: the conversation's or the access-checked target's. Several
	// cloud_accounts can share one billing source, so a tenant-wide sum would
	// double-count.
	accountId := nbCtx.AccountId

	// Resolve tenant from account
	tenantId, err := security.GetTenantIdFromAccountId(accountId)
	if err != nil {
		return core.NBToolResponse{
			Data:   fmt.Sprintf("Error resolving tenant: %s", err.Error()),
			Status: core.NBToolResponseStatusError,
		}, nil
	}
	if tenantId == "" {
		return core.NBToolResponse{
			Data:   "No tenant found for this account.",
			Status: core.NBToolResponseStatusError,
		}, nil
	}

	// Calculate time window. Use start-of-today as the upper bound so the query
	// includes all of windowEnd's data (date >= windowStart AND date < windowEnd).
	now := time.Now().UTC()
	windowEnd := now.Truncate(24 * time.Hour) // start of today
	windowStart := windowEnd.AddDate(0, 0, -windowDays)

	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return core.NBToolResponse{
			Data:   fmt.Sprintf("Database error: %s", err.Error()),
			Status: core.NBToolResponseStatusError,
		}, nil
	}

	currencies, err := spendCurrencies(dbManager, tenantId, accountId, "", windowStart.AddDate(0, 0, -windowDays), windowEnd)
	if err != nil {
		slog.Error("spend_summary: currency query failed", "error", err, "account_id", accountId)
		return core.NBToolResponse{
			Data:   fmt.Sprintf("Error querying spend data: %s", err.Error()),
			Status: core.NBToolResponseStatusError,
		}, nil
	}

	responseMap, err := spendByCurrency(currencies, " estimated_savings are USD and repeat in every entry: quote them once.", func(currency *string, split bool) (map[string]any, error) {
		return spendSummaryResponse(dbManager, tenantId, accountId, groupBy, filter, currency, split, windowStart, windowEnd)
	})
	if err != nil {
		slog.Error("spend_summary: query failed", "error", err, "group_by", groupBy, "window", window, "account_id", accountId)
		return core.NBToolResponse{
			Data:   fmt.Sprintf("Error querying spend data: %s", err.Error()),
			Status: core.NBToolResponseStatusError,
		}, nil
	}
	responseMap["window"] = window
	responseMap["account_id"] = accountId

	jsonBytes, err := json.Marshal(responseMap)
	if err != nil {
		return core.NBToolResponse{
			Data:   fmt.Sprintf("Error formatting response: %s", err.Error()),
			Status: core.NBToolResponseStatusError,
		}, nil
	}

	return core.NBToolResponse{
		Data:   string(jsonBytes),
		Type:   core.NBToolResponseTypeJson,
		Status: core.NBToolResponseStatusSuccess,
	}, nil
}

// spendSummaryResponse is the response for spend billed in currency (nil: no
// rows); split filters the queries to that currency.
func spendSummaryResponse(dbManager *common.DatabaseManager, tenantId, accountId, groupBy, filter string, currency *string, split bool, windowStart, windowEnd time.Time) (map[string]any, error) {
	unit := currency
	if !split {
		unit = nil
	}
	var result any
	var grandTotal float64
	var rowCount, shownCount int
	var totalSavings float64
	comparable := savingsComparable(currency)

	switch groupBy {
	case "service":
		rows, err := querySpendByService(dbManager, tenantId, accountId, filter, unit, windowStart, windowEnd)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			rows[i].IsNew = rows[i].AmountLast == 0 && rows[i].Amount > 0
			rows[i].SavingsExceedsSpend = comparable && savingsExceedSpend(rows[i].EstimatedSaving, rows[i].Amount)
			totalSavings += rows[i].EstimatedSaving
		}
		result = rows
		shownCount = len(rows)
		if len(rows) > 0 {
			grandTotal = rows[0].GrandTotal
			rowCount = rows[0].RowCount
		}
	default:
		rows, err := querySpendByCloudAccount(dbManager, tenantId, accountId, filter, unit, windowStart, windowEnd)
		if err != nil {
			return nil, err
		}
		for i := range rows {
			rows[i].IsNew = rows[i].AmountLast == 0 && rows[i].Amount > 0
			rows[i].SavingsExceedsSpend = comparable && savingsExceedSpend(rows[i].Saving, rows[i].Amount)
			totalSavings += rows[i].Saving
		}
		result = rows
		shownCount = len(rows)
		if len(rows) > 0 {
			grandTotal = rows[0].GrandTotal
			rowCount = rows[0].RowCount
		}
	}

	// Credit/refund rows are excluded from all spend figures above; report their
	// total separately so gross spend and credits are visible side by side.
	credits, creditsErr := queryCreditsTotal(dbManager, tenantId, accountId, unit, windowStart, windowEnd)

	responseMap := map[string]any{
		"group_by":     groupBy,
		"window_start": windowStart.Format("2006-01-02"),
		"window_end":   windowEnd.Format("2006-01-02"),
		"total_spend":  roundCents(grandTotal),
		"data":         result,
	}
	if creditsErr != nil {
		slog.Warn("spend_summary: credits query failed", "error", creditsErr, "account_id", accountId)
	} else {
		responseMap["credits"] = roundCents(credits)
	}
	// Savings that exceed the spend they would reduce are impossible. Emit the
	// contradiction as data with the instruction attached: the equivalent prose
	// constraint in the agent prompt was observed being ignored on its first
	// live trigger ($3,517/mo of savings reported against $863.61/mo of spend,
	// unremarked).
	addSavingsCheck(responseMap, currency, totalSavings, grandTotal)
	// When the result is truncated (more groups exist than were returned), tell the
	// agent so it reports "top N of M" with the true total instead of implying the
	// shown rows are everything.
	if rowCount > shownCount {
		responseMap["group_count"] = rowCount
		responseMap["shown_count"] = shownCount
		responseMap["note"] = fmt.Sprintf("Showing the top %d of %d %s groups by spend; total_spend (%s) is the sum across ALL of them.",
			shownCount, rowCount, groupBy, spendAmount(grandTotal, currency))
	}
	if filter != "" {
		responseMap["filter"] = filter
	}
	return responseMap, nil
}

type spendByAccountRow struct {
	AccountID        string  `json:"account_id" db:"id"`
	AccountName      string  `json:"account_name" db:"account_name"`
	Amount           float64 `json:"amount" db:"amount"`
	Saving           float64 `json:"estimated_savings" db:"saving"`
	AmountLast       float64 `json:"amount_previous_period" db:"amount_last"`
	PercentageChange float64 `json:"percentage_change" db:"percentage_change"`
	// IsNew disambiguates "no prior-period spend" (a NEW entity) from a genuine
	// 0% change: percentage_change is 0 in both cases, and the "<5% = stable"
	// reading would otherwise mislabel a brand-new spender as stable.
	IsNew bool `json:"is_new,omitempty" db:"-"`
	// SavingsExceedsSpend marks a row whose open savings exceed the spend they
	// would reduce — impossible, so the estimate is unreliable. Emitted as data
	// because the equivalent prose constraint was observed being ignored: the
	// agent reported $3,517/mo of savings against $863.61/mo of spend without
	// remark.
	SavingsExceedsSpend bool `json:"savings_exceeds_spend,omitempty" db:"-"`
	// Window aggregates over the full result set (before LIMIT); identical on every
	// row, read once into the response envelope, excluded from per-row JSON.
	GrandTotal float64 `json:"-" db:"grand_total"`
	RowCount   int     `json:"-" db:"row_count"`
}

type spendByServiceRow struct {
	ServiceName      string  `json:"service_name" db:"service_name"`
	ResourceCount    int     `json:"resource_count" db:"resource_count"`
	Amount           float64 `json:"amount" db:"spend_amount"`
	AmountLast       float64 `json:"amount_previous_period" db:"spend_amount_last"`
	PercentageChange float64 `json:"percentage_change" db:"percentage_change"`
	EstimatedSaving  float64 `json:"estimated_savings" db:"resource_estimated_saving"`
	// IsNew disambiguates "no prior-period spend" (a NEW entity) from a genuine
	// 0% change; see spendByAccountRow.IsNew.
	IsNew bool `json:"is_new,omitempty" db:"-"`
	// SavingsExceedsSpend — see spendByAccountRow.SavingsExceedsSpend.
	SavingsExceedsSpend bool `json:"savings_exceeds_spend,omitempty" db:"-"`
	// Window aggregates over the full result set (before LIMIT); identical on every
	// row, read once into the response envelope, excluded from per-row JSON.
	GrandTotal float64 `json:"-" db:"grand_total"`
	RowCount   int     `json:"-" db:"row_count"`
}

func querySpendByCloudAccount(dbManager *common.DatabaseManager, tenantId string, accountId string, filter string, currency *string, windowStart, windowEnd time.Time) ([]spendByAccountRow, error) {
	// When accountId is provided, filter to that single account.
	// Otherwise show all accounts for the tenant.
	accountFilter := ""
	args := []any{tenantId, windowStart, windowEnd}
	if accountId != "" {
		accountFilter = " AND spends.cloud_account = $4"
		args = append(args, accountId)
	}
	accountFilter += spendCurrencyFilter(currency, &args)

	// Optional case-insensitive name scope so a question about one account
	// returns just that account's row instead of the top-10.
	nameFilter := ""
	if filter != "" {
		args = append(args, "%"+filter+"%")
		nameFilter = fmt.Sprintf(" WHERE ca.account_name ILIKE $%d", len(args))
	}

	// Scope the savings roll-up as narrowly as the outer query: the ROW_NUMBER
	// window is an optimisation fence, so the outer ca.id = r.cloud_account_id
	// join cannot be pushed in and the rank would otherwise be computed across
	// every recommendation in the tenant.
	savingsScope := " AND r2.tenant_id = $1"
	if accountId != "" {
		savingsScope += " AND r2.cloud_account_id = $4"
	}

	query := fmt.Sprintf(`
		SELECT
			ca.id,
			ca.account_name,
			ROUND(COALESCE(s.amount, 0)::numeric, 2)::float AS amount,
			ROUND(COALESCE(r.estimated_savings, 0)::numeric, 2)::float AS saving,
			ROUND(COALESCE(s1.amount, 0)::numeric, 2)::float AS amount_last,
			CASE WHEN COALESCE(s1.amount, 0) > 0
				THEN ROUND(((s.amount - s1.amount) / s1.amount * 100)::numeric, 2)::float
				ELSE 0
			END AS percentage_change,
			ROUND(SUM(COALESCE(s.amount, 0)) OVER ()::numeric, 2)::float AS grand_total,
			COUNT(*) OVER ()::int AS row_count
		FROM cloud_accounts ca
		INNER JOIN (
			SELECT SUM(spends.amount) AS amount, spends.cloud_account
			FROM spends
			WHERE spends.date >= $2 AND spends.date < $3 AND tenant = $1 AND spends.exclude_aggregate = false%s
			GROUP BY spends.cloud_account
		) s ON ca.id = s.cloud_account
		LEFT JOIN (
			SELECT SUM(spends.amount) AS amount, spends.cloud_account
			FROM spends
			WHERE spends.date >= $2 - ($3 - $2) AND spends.date < $2 AND tenant = $1 AND spends.exclude_aggregate = false%s
			GROUP BY spends.cloud_account
		) s1 ON ca.id = s1.cloud_account
		LEFT JOIN `+PrimarySavingsSubquery("cloud_account_id", savingsScope)+` r ON ca.id = r.cloud_account_id%s
		ORDER BY s.amount DESC
		LIMIT 10`, accountFilter, accountFilter, nameFilter)

	rows := []spendByAccountRow{}
	err := dbManager.Db.Select(&rows, query, args...)
	return rows, err
}

// queryCreditsTotal sums the credit/refund rows for the window, so gross spend
// and credits can be reported side by side instead of netted into one figure.
// exclude_aggregate alone is not enough: the k8s collector also flags its
// per-pod allocation rows (positive amounts) to avoid double-counting the cloud
// bill, so credits are the excluded rows with negative amounts.
func queryCreditsTotal(dbManager *common.DatabaseManager, tenantId string, accountId string, currency *string, windowStart, windowEnd time.Time) (float64, error) {
	args := []any{tenantId, windowStart, windowEnd}
	accountFilter := ""
	if accountId != "" {
		accountFilter = " AND cloud_account = $4"
		args = append(args, accountId)
	}
	accountFilter += spendCurrencyFilter(currency, &args)

	var credits float64
	query := fmt.Sprintf(`
		SELECT COALESCE(SUM(amount), 0)
		FROM spends
		WHERE tenant = $1 AND date >= $2 AND date < $3 AND exclude_aggregate = true AND amount < 0%s`, accountFilter)
	err := dbManager.Db.Get(&credits, query, args...)
	return credits, err
}

func querySpendByService(dbManager *common.DatabaseManager, tenantId string, accountId string, filter string, currency *string, windowStart, windowEnd time.Time) ([]spendByServiceRow, error) {
	// accountId scopes both spends and the resource set. resource_count is
	// COUNT(DISTINCT resourse_id) below, not a row count, so the same
	// resourse_id sharing several cloud_resourses rows (GCP sub-projects on one
	// billing account, or repeated crawls that insert a new row instead of
	// updating in place) still counts once. Deliberately NOT collapsed to one
	// row per resourse_id upstream of the spend/savings joins: each duplicate
	// row can carry its own spends rows (a new crawl row starts a new
	// cloud_resource_id, and cost data keeps landing against whichever id was
	// current that day), so joining spend against a single chosen row silently
	// dropped whatever spend landed on the others.
	accountFilter := ""
	resourceAccountFilter := ""
	args := []any{tenantId, windowStart, windowEnd}
	if accountId != "" {
		accountFilter = " AND spends.cloud_account = $4"
		resourceAccountFilter = " AND cr.account = $4"
		args = append(args, accountId)
	}
	accountFilter += spendCurrencyFilter(currency, &args)

	// Optional case-insensitive service-name scope, applied early in the resource
	// subquery so a question about one service narrows the resource set instead of
	// returning the top-20.
	nameFilter := ""
	if filter != "" {
		args = append(args, "%"+filter+"%")
		nameFilter = fmt.Sprintf(" AND cr.service_name ILIKE $%d", len(args))
	}

	// Same window-fence reasoning as querySpendByCloudAccount: push the account
	// scope into the savings subquery instead of leaving it on the outer join.
	savingsScope := " AND r2.tenant_id = $1"
	if accountId != "" {
		savingsScope += " AND r2.cloud_account_id = $4"
	}

	// The previous-period aggregate is computed per SERVICE over that service's
	// full resource set, not per current-window resource. Joining the prior
	// window through resources that also spent in the current window (the old
	// shape) silently dropped every dollar attached to a resource that has since
	// churned out — on a K8s account that undercounted the prior period by ~5x
	// while the account-level query reported the true figure.
	query := fmt.Sprintf(`
		WITH resources AS (
			SELECT cr.id, cr.resourse_id, cr.service_name
			FROM cloud_resourses cr
			WHERE cr.tenant = $1 AND cr.service_name IS NOT NULL%s%s
		),
		cur AS (
			SELECT resources.service_name,
				COUNT(DISTINCT resources.resourse_id)::int AS resource_count,
				SUM(s.amount) AS amount,
				SUM(r.estimated_savings) AS estimated_savings
			FROM resources
			INNER JOIN (
				SELECT spends.cloud_resource_id, SUM(spends.amount) AS amount
				FROM spends
				WHERE spends.date >= $2 AND spends.date < $3 AND tenant = $1 AND spends.exclude_aggregate = false%s
				GROUP BY spends.cloud_resource_id
			) s ON s.cloud_resource_id = resources.id
			LEFT JOIN `+PrimarySavingsSubquery("resource_id", savingsScope)+` r ON resources.id = r.resource_id
			WHERE s.amount > 0
			GROUP BY resources.service_name
		),
		prev AS (
			SELECT resources.service_name, SUM(s1.amount) AS amount
			FROM resources
			INNER JOIN (
				SELECT spends.cloud_resource_id, SUM(spends.amount) AS amount
				FROM spends
				WHERE spends.date >= $2 - ($3 - $2) AND spends.date < $2 AND tenant = $1 AND spends.exclude_aggregate = false%s
				GROUP BY spends.cloud_resource_id
			) s1 ON s1.cloud_resource_id = resources.id
			GROUP BY resources.service_name
		)
		SELECT
			cur.service_name,
			cur.resource_count,
			ROUND(cur.amount::numeric, 2)::float AS spend_amount,
			ROUND(COALESCE(prev.amount, 0)::numeric, 2)::float AS spend_amount_last,
			CASE WHEN COALESCE(prev.amount, 0) > 0
				THEN ROUND(((cur.amount - prev.amount) / prev.amount * 100)::numeric, 2)::float
				ELSE 0
			END AS percentage_change,
			ROUND(COALESCE(cur.estimated_savings, 0)::numeric, 2)::float AS resource_estimated_saving,
			ROUND(SUM(cur.amount) OVER ()::numeric, 2)::float AS grand_total,
			COUNT(*) OVER ()::int AS row_count
		FROM cur
		LEFT JOIN prev ON prev.service_name = cur.service_name
		ORDER BY cur.amount DESC
		LIMIT 20`, resourceAccountFilter, nameFilter, accountFilter, accountFilter)

	rows := []spendByServiceRow{}
	err := dbManager.Db.Select(&rows, query, args...)
	return rows, err
}

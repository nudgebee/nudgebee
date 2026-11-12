package tools

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
)

func init() {
	core.RegisterNBToolFactory(ToolSpendForecast, func(accountId string) (core.NBTool, error) {
		return SpendForecastTool{}, nil
	})
}

const ToolSpendForecast = "spend_forecast"

const (
	spendForecastScopeAccount     = "account"
	spendForecastScopeAllAccounts = "all_accounts"
	// spendForecastTopServices is how many services per account by_service
	// returns by spend and by change, and how many movers it ranks per
	// currency: the same cuts the Optimize Spend tab uses.
	spendForecastTopServices = 5
)

// SpendForecastTool answers this month's spend, the same days last month, last
// month, the daily run rate and the projected month end from spend_windows_v2,
// the query-engine table every spend screen in the app reads, so a chat answer
// and the screen agree. One row per account and billing currency; currencies
// are never added together. Read-only.
type SpendForecastTool struct{}

func (t SpendForecastTool) Name() string             { return ToolSpendForecast }
func (t SpendForecastTool) GetType() core.NBToolType { return core.NBToolTypeTool }

func (t SpendForecastTool) Description() string {
	return "This month's cloud spend so far, the same days last month, last month's total, the daily run rate and the projected month-end, " +
		"from the same figures the app's spend screens show. Use for 'what will the bill be this month?', 'are we on track?', " +
		"'which accounts went up most this month?' (scope=all_accounts) and 'top services this month' or 'which services grew most?' (by_service=true). " +
		"For a past calendar month ('what did we spend in October?') pass month; for year to date pass with_ytd. " +
		"Returns one row per account and billing currency, each with data_through (the last day whose billing is final)."
}

func (t SpendForecastTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"scope": {
				Type: core.ToolSchemaTypeString,
				Description: "'account' (default): the conversation's account, or the account named by target. " +
					"'all_accounts': every cloud account the user can read, one row per account and currency.",
				Enum: []any{spendForecastScopeAccount, spendForecastScopeAllAccounts},
			},
			"by_service": {
				Type: core.ToolSchemaTypeBoolean,
				Description: "true: each account's top 5 services this month by spend and its 5 biggest changes against the same days last month, " +
					"plus movers, the 5 biggest changes per currency across the accounts read, and account_totals, each account's own figures.",
			},
			"month": {
				Type: core.ToolSchemaTypeString,
				Description: "A calendar month, YYYY-MM (for example 2026-10), as the FinOps tab's month picker reads it: that month's spend through its last final day, " +
					"against the month before. Omit for this month.",
			},
			"with_ytd": {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "true: add ytd_spend, spend from 1 January through the month read, per account (and per currency in totals).",
			},
		},
		Required: []string{},
	}
}

// InferToolRequestType classifies this tool as read-only so it can be parallelized safely.
func (t SpendForecastTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeRead, nil
}

func (t SpendForecastTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	nbCtx = nbCtx.ForTarget()
	if v, _ := input.Arguments["account_id"].(string); v != "" {
		return spendForecastError("spend_forecast takes no account_id: pass another account as target, or scope=all_accounts to compare every account"), nil
	}
	scope, _ := input.Arguments["scope"].(string)
	if scope == "" {
		scope = spendForecastScopeAccount
	}
	if scope != spendForecastScopeAccount && scope != spendForecastScopeAllAccounts {
		return spendForecastError(fmt.Sprintf("scope must be %q or %q", spendForecastScopeAccount, spendForecastScopeAllAccounts)), nil
	}
	byService, _ := input.Arguments["by_service"].(bool)
	withYTD, _ := input.Arguments["with_ytd"].(bool)
	month, monthErr := finopsMonth(input.Arguments)
	if monthErr != "" {
		return spendForecastError(monthErr), nil
	}
	if month == time.Now().UTC().Format("2006-01") {
		month = ""
	}

	note := ""
	if scope == spendForecastScopeAllAccounts {
		pinned, err := spendForecastPinnedToOwnAccount(nbCtx)
		if err != nil {
			return spendForecastError(err.Error()), nil
		}
		if pinned {
			scope = spendForecastScopeAccount
			note = "This run has no person behind it (an alert investigation or a background task), so it reads only its own account. "
		} else if allowed, err := crossAccountAllowed(nbCtx.Ctx, nbCtx.AccountId); err != nil || !allowed {
			scope = spendForecastScopeAccount
			note = "Cross-account access is turned off for this tenant, so this reads only this conversation's account. "
		}
	}
	accountID := ""
	names := map[string]string{}
	var accountIDs []string
	if scope == spendForecastScopeAccount {
		accountID = nbCtx.DataAccountID()
		if accountID == "" {
			return spendForecastError("no account to read: this conversation has no account; pass scope=all_accounts or a target"), nil
		}
		accountIDs = []string{accountID}
	} else {
		// The tab lists active accounts; a disabled one keeps its old billing rows.
		accounts, err := finopsAccounts(nbCtx, "")
		if err != nil {
			return spendForecastError(fmt.Sprintf("could not read the accounts: %s", err.Error())), nil
		}
		if len(accounts) == 0 {
			return spendForecastError("the user can read no active account"), nil
		}
		for _, a := range accounts {
			names[a.ID] = a.Name
		}
		accountIDs = finopsAccountIDs(accounts)
	}

	withYearToDate := withYTD || accountID != ""
	rows, hasMore, readErr := spendForecastRead(nbCtx, spendForecastQuery(accountIDs, byService, month, withYearToDate), scope)
	if readErr != "" {
		return spendForecastError(readErr), nil
	}
	// accountRows are each account's own figures. By service they are a second
	// read at account grain, so an answer quotes the account's projection and
	// last month instead of adding up its services or borrowing one's change.
	accountRows := rows
	if byService {
		var accountHasMore bool
		accountRows, accountHasMore, readErr = spendForecastRead(nbCtx, spendForecastQuery(accountIDs, false, month, withYearToDate), scope)
		if readErr != "" {
			return spendForecastError(readErr), nil
		}
		hasMore = hasMore || accountHasMore
	}

	out := spendForecastResult{
		Scope:        scope,
		Grain:        "account",
		Rows:         make([]map[string]any, 0, len(rows)),
		AccountsRead: []spendForecastAccount{},
		Note:         note + spendForecastNote,
		Account:      accountID,
	}
	if hasMore {
		out.Note += " The list was cut at " + fmt.Sprint(len(rows)) + " rows and is not complete, and neither are the totals or movers: name the accounts you need with target, or drop by_service."
	}
	if byService {
		out.Grain = "service"
		out.Note += " " + spendForecastServiceNote
	}
	if month != "" {
		out.Month = month
		out.Note += " " + fmt.Sprintf(spendForecastClosedMonthNote, month)
	}
	listed := map[string]bool{}
	accountOf := func(row map[string]any) string {
		id, _ := row["account_id"].(string)
		if !listed[id] {
			listed[id] = true
			if names[id] == "" {
				names[id] = spendForecastAccountName(id)
			}
			out.AccountsRead = append(out.AccountsRead, spendForecastAccount{AccountID: id, AccountName: names[id]})
		}
		if month != "" {
			// A closed month has nothing left to project.
			delete(row, "projected_month_end")
			delete(row, "run_rate_daily")
		}
		return id
	}
	for _, row := range rows {
		id := accountOf(row)
		out.Rows = append(out.Rows, spendForecastRow(row, names[id], byService))
	}
	if byService {
		out.AccountTotals = make([]map[string]any, 0, len(accountRows))
		for _, row := range accountRows {
			id := accountOf(row)
			out.AccountTotals = append(out.AccountTotals, spendForecastRow(row, names[id], false))
		}
		out.Movers = spendForecastRankMovers(rows, out.Rows)
		if len(out.Movers) == 0 && len(out.Rows) > 0 {
			out.Note += " No service changed against the same days last month, so there are no movers: say so."
		}
	}
	for _, row := range accountRows {
		if _, ok := row["projected_month_end"].(float64); month == "" && !ok {
			out.Note += " " + spendForecastNoProjectionNote
			break
		}
	}
	if len(accountRows) == 0 {
		out.Note = note + "No billing rows for this scope: the account may have no billing data connected yet. Do not read this as zero spend."
	}
	earliest, latest, undated := spendForecastDataThroughRange(accountRows)
	switch {
	case earliest == "":
	case earliest == latest && !undated:
		out.DataThrough = latest
	case undated:
		out.Note += fmt.Sprintf(" data_through differs by account (%s to %s, and some accounts have no billing this month): give each account its own date, never one date for all.", earliest, latest)
	default:
		out.Note += fmt.Sprintf(" data_through differs by account (%s to %s): give each account its own date, never one date for all.", earliest, latest)
	}
	if scope == spendForecastScopeAllAccounts {
		out.Totals = spendForecastTotals(accountRows)
		for _, t := range out.Totals {
			if month == "" && t.AccountsProjected < t.Accounts {
				out.Note += " " + spendForecastPartialProjectionNote
				break
			}
		}
	}

	body, err := json.Marshal(out)
	if err != nil {
		return spendForecastError(fmt.Sprintf("could not format spend: %s", err.Error())), nil
	}
	return core.NBToolResponse{Data: string(body), Type: core.NBToolResponseTypeJson, Status: core.NBToolResponseStatusSuccess}, nil
}

// spendForecastRead runs one spend_windows_v2 query and returns its rows,
// whether the engine cut the list, and an error message for the model.
func spendForecastRead(nbCtx core.NbToolContext, query map[string]any, scope string) ([]map[string]any, bool, string) {
	data, err := doRPCQueryRequest(nbCtx, "spend_windows_v2", query)
	if err != nil {
		if nbCtx.Ctx != nil {
			nbCtx.Ctx.GetLogger().Warn("spend_forecast: spend_windows_v2 query failed", "error", err, "scope", scope)
		}
		return nil, false, fmt.Sprintf("could not read spend: %s. If it says the user lacks permission, tell the user that spend needs the Spend permission.", err.Error())
	}
	var parsed struct {
		Rows    []map[string]any `json:"rows"`
		HasMore bool             `json:"has_more"`
	}
	if err := json.Unmarshal([]byte(data), &parsed); err != nil {
		return nil, false, fmt.Sprintf("could not read spend: unexpected response: %s", err.Error())
	}
	return parsed.Rows, parsed.HasMore, ""
}

const spendForecastNote = "Figures run through data_through, the last day whose billing is final; the newest day is still being restated. " +
	"Each row is one billing currency: never add rows with different currency_type. " +
	"projected_month_end = month to date + run_rate_daily (the median day of the last 7) × days left."

const spendForecastServiceNote = "Each account's service rows are its top 5 by spend (service_rank 1-5) and its 5 biggest changes " +
	"(mover_rank 1-5, by the size of mtd_change, this month minus the same days last month); a row can be both. " +
	"For which services grew, fell or changed most, quote movers as given, never rank the rows yourself. " +
	"A service row's mtd_spend, lm_full_spend, projected_month_end and projected_vs_last_month_pct are that service's own. " +
	"The account's own figures are in account_totals, one row per account and currency (and summed per currency in totals across accounts): " +
	"quote only those for the account's spend, last month, projection or change, never a sum of service rows and never one service's change."

const spendForecastClosedMonthNote = "These are the figures for %s, a closed month: mtd_spend is the month's spend through data_through, " +
	"lm_same_period_spend is the whole month before when data_through is the month's last day (else its same days), and nothing is projected. " +
	"Call the month by its name, never \"this month\"."

const spendForecastNoProjectionNote = "projected_month_end is null for an account with no final day this month yet " +
	"(usually the first day or two of a month): say it is too early to project that account, never call it 0."

const spendForecastPartialProjectionNote = "A total's projected_month_end covers only accounts_projected of its accounts, " +
	"and is null when none of them can be projected yet: say which accounts it leaves out when you quote it."

type spendForecastAccount struct {
	AccountID   string `json:"account_id"`
	AccountName string `json:"account_name,omitempty"`
}

type spendForecastResult struct {
	Scope       string `json:"scope"`
	Grain       string `json:"grain"`
	Month       string `json:"month,omitempty"`
	Account     string `json:"account_id,omitempty"`
	DataThrough string `json:"data_through,omitempty"`
	// AccountTotals are each account's own figures when Rows are its services.
	AccountTotals []map[string]any       `json:"account_totals,omitempty"`
	Totals        []spendForecastTotal   `json:"totals,omitempty"`
	Movers        []spendForecastMovers  `json:"movers,omitempty"`
	Rows          []map[string]any       `json:"rows"`
	AccountsRead  []spendForecastAccount `json:"accounts_read"`
	Note          string                 `json:"note"`
}

// spendForecastTotal is one billing currency's sum across the accounts read,
// so the model quotes a total instead of adding rows itself.
type spendForecastTotal struct {
	CurrencyType            string   `json:"currency_type"`
	Accounts                int      `json:"accounts"`
	MtdSpend                float64  `json:"mtd_spend"`
	LmSamePeriodSpend       float64  `json:"lm_same_period_spend"`
	ChangeVsSamePeriodPct   *float64 `json:"change_vs_same_period_pct"`
	LmFullSpend             float64  `json:"lm_full_spend"`
	YtdSpend                *float64 `json:"ytd_spend,omitempty"`
	ProjectedMonthEnd       *float64 `json:"projected_month_end"`
	AccountsProjected       int      `json:"accounts_projected"`
	ProjectedVsLastMonthPct *float64 `json:"projected_vs_last_month_pct,omitempty"`
	DataThroughEarliest     string   `json:"data_through_earliest,omitempty"`
	DataThroughLatest       string   `json:"data_through_latest,omitempty"`
}

// spendForecastMovers is one billing currency's biggest service changes
// across the accounts read, ranked by the tool so the model never sorts rows.
type spendForecastMovers struct {
	CurrencyType string           `json:"currency_type"`
	Services     []map[string]any `json:"services"`
}

// spendForecastPinnedToOwnAccount reports whether an all-accounts request must
// stay on the run's own account. With no requesting user the query engine
// answers as tenant admin, so a run without a person (an alert investigation, a
// background task) reads only the account it was started for; a request that
// carries no user at all is refused rather than read tenant-wide.
func spendForecastPinnedToOwnAccount(nbCtx core.NbToolContext) (bool, error) {
	if nbCtx.QueryConfig.ReadOnlyRun {
		return true, nil
	}
	if nbCtx.Ctx == nil || nbCtx.Ctx.GetSecurityContext() == nil {
		return false, errors.New("spend_forecast: the requesting user is unknown; ask for one account instead")
	}
	sc := nbCtx.Ctx.GetSecurityContext()
	if sc.GetUserId() == security.GetSystemUserId() {
		return true, nil
	}
	if strings.TrimSpace(sc.EffectiveUserIdForRPC()) == "" {
		return false, errors.New("spend_forecast: the requesting user is unknown; ask for one account instead")
	}
	return false, nil
}

var (
	spendForecastWindowColumns = []string{
		"account_id", "currency_type", "data_through", "mtd_spend", "lm_same_period_spend", "lm_full_spend",
		"change_vs_same_period_pct", "run_rate_daily", "projected_month_end",
	}
	spendForecastServiceColumns = []string{"resource_service_name", "service_rank", "share_of_account_pct", "mtd_change", "mover_rank"}
)

// spendForecastQuery builds the /rpc/query input for the accounts read, and a
// month when one is named. Columns are always named, so the engine never
// computes the account grain's biggest-mover scan; year to date is read when
// asked for (always for one account, where it is cheap), never by service.
func spendForecastQuery(accountIDs []string, byService bool, month string, withYTD bool) map[string]any {
	columns := append([]string{}, spendForecastWindowColumns...)
	where := map[string]any{"account_id": finopsAccountFilter(accountIDs)}
	if month != "" {
		where["month"] = map[string]any{"_eq": month}
	}
	orderBy := []map[string]any{{"column": "mtd_spend", "order": "desc"}}
	if byService {
		columns = append(columns, spendForecastServiceColumns...)
		where["_or"] = []map[string]any{
			{"mover_rank": map[string]any{"_lte": spendForecastTopServices}},
			{"service_rank": map[string]any{"_lte": spendForecastTopServices}},
		}
		orderBy = []map[string]any{{"column": "account_id", "order": "asc"}, {"column": "service_rank", "order": "asc"}}
	} else if withYTD {
		columns = append(columns, "ytd_spend")
	}
	return map[string]any{"columns": columns, "where": where, "order_by": orderBy}
}

// spendForecastRow keeps the engine's figures, rounded, adds the account's
// name and the projection against last month's close (the comparison the Home
// card shows).
func spendForecastRow(row map[string]any, accountName string, byService bool) map[string]any {
	out := map[string]any{"account_name": accountName}
	keep := append([]string{"ytd_spend"}, spendForecastWindowColumns...)
	if byService {
		keep = append(keep, spendForecastServiceColumns...)
	}
	for _, key := range keep {
		v, present := row[key]
		if !present {
			continue
		}
		if f, ok := v.(float64); ok {
			v = math.Round(f*100) / 100
		}
		out[key] = v
	}
	projected, okP := row["projected_month_end"].(float64)
	lastMonth, okL := row["lm_full_spend"].(float64)
	if okP && okL && lastMonth != 0 {
		out["projected_vs_last_month_pct"] = math.Round((projected-lastMonth)/math.Abs(lastMonth)*1000) / 10
	}
	return out
}

// spendForecastTotals sums the account rows per billing currency, in the order
// each currency first appears. Percentages are taken from the sums, never
// averaged across rows, and the projection sums, and is compared with last
// month for, only the accounts that have one; it stays null when none do.
func spendForecastTotals(rows []map[string]any) []spendForecastTotal {
	byCurrency := map[string]*spendForecastTotal{}
	projectedSum := map[string]float64{}
	ytdSum := map[string]float64{}
	lastMonthProjected := map[string]float64{}
	order := []string{}
	for _, row := range rows {
		currency, _ := row["currency_type"].(string)
		t, seen := byCurrency[currency]
		if !seen {
			t = &spendForecastTotal{CurrencyType: currency}
			byCurrency[currency] = t
			order = append(order, currency)
		}
		t.Accounts++
		t.MtdSpend += spendForecastFloat(row, "mtd_spend")
		t.LmSamePeriodSpend += spendForecastFloat(row, "lm_same_period_spend")
		t.LmFullSpend += spendForecastFloat(row, "lm_full_spend")
		if ytd, ok := row["ytd_spend"].(float64); ok {
			ytdSum[currency] += ytd
			t.YtdSpend = new(float64)
		}
		if projected, ok := row["projected_month_end"].(float64); ok {
			t.AccountsProjected++
			projectedSum[currency] += projected
			lastMonthProjected[currency] += spendForecastFloat(row, "lm_full_spend")
		}
		if d, _ := row["data_through"].(string); d != "" {
			if t.DataThroughEarliest == "" || d < t.DataThroughEarliest {
				t.DataThroughEarliest = d
			}
			if d > t.DataThroughLatest {
				t.DataThroughLatest = d
			}
		}
	}
	out := make([]spendForecastTotal, 0, len(order))
	for _, currency := range order {
		t := *byCurrency[currency]
		if t.LmSamePeriodSpend != 0 {
			pct := math.Round((t.MtdSpend-t.LmSamePeriodSpend)/math.Abs(t.LmSamePeriodSpend)*10000) / 100
			t.ChangeVsSamePeriodPct = &pct
		}
		if t.AccountsProjected > 0 {
			projected := projectedSum[currency]
			if base := lastMonthProjected[currency]; base != 0 {
				pct := math.Round((projected-base)/math.Abs(base)*1000) / 10
				t.ProjectedVsLastMonthPct = &pct
			}
			projected = math.Round(projected*100) / 100
			t.ProjectedMonthEnd = &projected
		}
		t.MtdSpend = math.Round(t.MtdSpend*100) / 100
		t.LmSamePeriodSpend = math.Round(t.LmSamePeriodSpend*100) / 100
		t.LmFullSpend = math.Round(t.LmFullSpend*100) / 100
		if t.YtdSpend != nil {
			ytd := math.Round(ytdSum[currency]*100) / 100
			t.YtdSpend = &ytd
		}
		out = append(out, t)
	}
	return out
}

// spendForecastRankMovers ranks the service rows that are among their account's
// biggest changes, per billing currency in the order each first appears, by
// the size of the change and then by service (ignoring case) and account, as
// the Spend tab does. Each account sends its own top changes, so a currency's top ones are
// always among them. raw and shown are the engine's rows and the rows as the
// tool returns them, index for index.
func spendForecastRankMovers(raw, shown []map[string]any) []spendForecastMovers {
	byCurrency := map[string][]int{}
	order := []string{}
	for i, row := range raw {
		change, ok := row["mtd_change"].(float64)
		if _, ranked := row["mover_rank"].(float64); !ranked || !ok || change == 0 {
			continue
		}
		currency, _ := row["currency_type"].(string)
		if _, seen := byCurrency[currency]; !seen {
			order = append(order, currency)
		}
		byCurrency[currency] = append(byCurrency[currency], i)
	}
	out := make([]spendForecastMovers, 0, len(order))
	for _, currency := range order {
		idx := byCurrency[currency]
		sort.SliceStable(idx, func(a, b int) bool {
			ra, rb := raw[idx[a]], raw[idx[b]]
			ca, cb := math.Abs(spendForecastFloat(ra, "mtd_change")), math.Abs(spendForecastFloat(rb, "mtd_change"))
			if ca != cb {
				return ca > cb
			}
			sa, _ := ra["resource_service_name"].(string)
			sb, _ := rb["resource_service_name"].(string)
			if la, lb := strings.ToLower(sa), strings.ToLower(sb); la != lb {
				return la < lb
			}
			if sa != sb {
				return sa < sb
			}
			aa, _ := ra["account_id"].(string)
			ab, _ := rb["account_id"].(string)
			return aa < ab
		})
		if len(idx) > spendForecastTopServices {
			idx = idx[:spendForecastTopServices]
		}
		services := make([]map[string]any, 0, len(idx))
		for _, i := range idx {
			services = append(services, shown[i])
		}
		out = append(out, spendForecastMovers{CurrencyType: currency, Services: services})
	}
	return out
}

// spendForecastDataThroughRange returns the earliest and latest data_through
// across the rows, both empty when no row carries one, and whether any row has
// none (an account with no billing this month).
func spendForecastDataThroughRange(rows []map[string]any) (string, string, bool) {
	earliest, latest, undated := "", "", false
	for _, row := range rows {
		d, _ := row["data_through"].(string)
		if d == "" {
			undated = true
			continue
		}
		if earliest == "" || d < earliest {
			earliest = d
		}
		if d > latest {
			latest = d
		}
	}
	return earliest, latest, undated
}

func spendForecastFloat(row map[string]any, key string) float64 {
	f, _ := row[key].(float64)
	return f
}

func spendForecastAccountName(accountID string) string {
	if accountID == "" {
		return ""
	}
	if target := AccountTarget(accountID); target != nil {
		return target.Name
	}
	return ""
}

func spendForecastError(message string) core.NBToolResponse {
	return core.NBToolResponse{Data: message, Status: core.NBToolResponseStatusError}
}

package tools

import (
	"fmt"
	"math"
	"sort"

	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"
)

func init() {
	core.RegisterNBToolFactory(ToolFinopsSavings, func(accountId string) (core.NBTool, error) {
		return FinopsSavingsTool{}, nil
	})
}

const ToolFinopsSavings = "finops_savings"

// finopsSavingsRowLimit matches the tab's read: a full page means the answer was cut.
const finopsSavingsRowLimit = 10000

// FinopsSavingsTool answers the FinOps tab's Savings and Results bands: open
// savings in the Cost scope (the server's cost_view filter), split into safe,
// needs review and not assessed and by category, and resolutions by status.
// Rows are summed the way the tab sums them. Read-only.
type FinopsSavingsTool struct{}

func (t FinopsSavingsTool) Name() string             { return ToolFinopsSavings }
func (t FinopsSavingsTool) GetType() core.NBToolType { return core.NBToolTypeTool }

func (t FinopsSavingsTool) Description() string {
	return "The FinOps tab's Savings and Results bands: open savings per month in USD (open, safe to apply now, needs review, the share not assessed yet, " +
		"and by category: RightSizing, InfraUpgrade, K8sSpotRecommendation), and resolutions by status (Success = resolved, InProgress, Failed) with their savings. " +
		"Use for 'how much can we save?', 'how much is safe?', 'what have we resolved?'. Savings are open now and results are all time, whatever month is asked about. " +
		"by_account=true adds each account's open and safe savings and its critical findings."
}

func (t FinopsSavingsTool) InputSchema() core.ToolSchema {
	return core.ToolSchema{
		Type: core.ToolSchemaTypeObject,
		Properties: map[string]core.ToolSchemaProperty{
			"scope": {
				Type: core.ToolSchemaTypeString,
				Description: "'account' (default): the conversation's account, or the account named by target. " +
					"'all_accounts': every account the user can read, as the tab shows them.",
				Enum: []any{spendForecastScopeAccount, spendForecastScopeAllAccounts},
			},
			"by_account": {
				Type:        core.ToolSchemaTypeBoolean,
				Description: "true: also each account's open savings, safe savings and critical findings, largest open savings first.",
			},
		},
		Required: []string{},
	}
}

// InferToolRequestType classifies this tool as read-only so it can be parallelized safely.
func (t FinopsSavingsTool) InferToolRequestType(_ *security.RequestContext, _, _ string) (core.ToolRequestType, error) {
	return core.ToolRequestTypeRead, nil
}

type finopsSavingsBand struct {
	Count   int     `json:"count"`
	Savings float64 `json:"monthly_savings_usd"`
}

type finopsSavingsCategory struct {
	Category string  `json:"category"`
	Savings  float64 `json:"monthly_savings_usd"`
}

type finopsSavingsAccount struct {
	AccountID   string  `json:"account_id"`
	AccountName string  `json:"account_name,omitempty"`
	Open        float64 `json:"open_usd"`
	Safe        float64 `json:"safe_usd"`
	Critical    int     `json:"critical"`
}

type finopsSavingsResult struct {
	Scope          string                       `json:"scope"`
	AccountID      string                       `json:"account_id,omitempty"`
	OpenSavings    float64                      `json:"open_monthly_savings_usd"`
	Safe           finopsSavingsBand            `json:"safe_to_apply_now"`
	NeedsReview    finopsSavingsBand            `json:"needs_review"`
	NotAssessedPct int                          `json:"not_assessed_pct"`
	ByCategory     []finopsSavingsCategory      `json:"by_category"`
	Results        map[string]finopsSavingsBand `json:"results"`
	ByAccount      []finopsSavingsAccount       `json:"by_account,omitempty"`
	Note           string                       `json:"note"`
}

const finopsSavingsNote = "Savings are USD per month, open now (Open and InProgress findings in the Cost scope), de-duplicated across alternative purchase options; quote them as given, never re-sum. " +
	"needs_review is the review and risky safety bands (dependents found in the blast radius); not_assessed_pct is the share of open savings with no safety assessment yet. " +
	"results are all time: Success is resolved (with the monthly savings estimated for it), InProgress is being applied, Failed are failed attempts."

func (t FinopsSavingsTool) Call(nbCtx core.NbToolContext, input core.NBToolCallRequest) (core.NBToolResponse, error) {
	nbCtx = nbCtx.ForTarget()
	scope, msg := finopsResolveScope(nbCtx, input.Arguments, ToolFinopsSavings)
	if msg != "" {
		return finopsError(msg), nil
	}
	byAccount, _ := input.Arguments["by_account"].(bool)

	// As the tab reads "all": no account filter, so the engine applies the
	// user's access and active accounts.
	savingsWhere := map[string]any{"cost_view": map[string]any{"_eq": true}}
	resultsWhere := map[string]any{}
	if scope.AccountID != "" {
		savingsWhere["account_id"] = map[string]any{"_eq": scope.AccountID}
		resultsWhere["account_id"] = map[string]any{"_eq": scope.AccountID}
	}
	savings, err := finopsRows(nbCtx, "recommendation_groupings_v2", map[string]any{
		"where":    savingsWhere,
		"group_by": []string{"account_id", "safety_band", "category", "severity"},
		"columns":  []string{"account_id", "safety_band", "category", "severity", "count", "sum_estimated_savings"},
		"limit":    finopsSavingsRowLimit,
	})
	if err != nil {
		return finopsError(fmt.Sprintf("could not read savings: %s. If it says the user lacks permission, tell the user that savings need the Recommendations permission.", err.Error())), nil
	}
	results, err := finopsRows(nbCtx, "recommendation_resolution_groupings_v2", map[string]any{
		"where":    resultsWhere,
		"group_by": []string{"status"},
		"columns":  []string{"status", "count", "sum_rec_estimated_savings"},
	})
	if err != nil {
		return finopsError(fmt.Sprintf("could not read results: %s. If it says the user lacks permission, tell the user that results need the Recommendations permission.", err.Error())), nil
	}

	out := finopsSavingsRollUp(savings)
	out.Scope = scope.Scope
	out.AccountID = scope.AccountID
	out.Note = scope.Note + finopsSavingsNote
	out.Results = map[string]finopsSavingsBand{}
	for _, row := range results {
		status := finopsString(row, "status")
		if status == "" {
			continue
		}
		b := out.Results[status]
		b.Count += int(spendForecastFloat(row, "count"))
		b.Savings = finopsRound(b.Savings + spendForecastFloat(row, "sum_rec_estimated_savings"))
		out.Results[status] = b
	}
	if byAccount {
		accounts, err := finopsAccounts(nbCtx, scope.AccountID)
		if err != nil {
			return finopsError(fmt.Sprintf("could not read the accounts: %s", err.Error())), nil
		}
		out.ByAccount = finopsSavingsByAccount(savings, accounts)
	}
	return finopsJSON(out)
}

// finopsSavingsRollUp sums the rows as the tab's Savings band does: open is
// every row, safe the safe band, needs review the review and risky bands, and
// the rest is not assessed.
func finopsSavingsRollUp(rows []map[string]any) finopsSavingsResult {
	var out finopsSavingsResult
	open, notAssessed := 0.0, 0.0
	byCategory := map[string]float64{}
	for _, row := range rows {
		savings := spendForecastFloat(row, "sum_estimated_savings")
		count := int(spendForecastFloat(row, "count"))
		open += savings
		byCategory[finopsString(row, "category")] += savings
		switch finopsString(row, "safety_band") {
		case "safe":
			out.Safe.Count += count
			out.Safe.Savings += savings
		case "review", "risky":
			out.NeedsReview.Count += count
			out.NeedsReview.Savings += savings
		default:
			notAssessed += savings
		}
	}
	out.OpenSavings = finopsRound(open)
	out.Safe.Savings = finopsRound(out.Safe.Savings)
	out.NeedsReview.Savings = finopsRound(out.NeedsReview.Savings)
	if open > 0 {
		out.NotAssessedPct = int(math.Round(notAssessed / open * 100))
	}
	out.ByCategory = make([]finopsSavingsCategory, 0, len(byCategory))
	for category, v := range byCategory {
		out.ByCategory = append(out.ByCategory, finopsSavingsCategory{Category: category, Savings: finopsRound(v)})
	}
	sort.Slice(out.ByCategory, func(a, b int) bool {
		if out.ByCategory[a].Savings != out.ByCategory[b].Savings {
			return out.ByCategory[a].Savings > out.ByCategory[b].Savings
		}
		return out.ByCategory[a].Category < out.ByCategory[b].Category
	})
	return out
}

// finopsSavingsByAccount is the tab's By account table: every active account
// in scope, with its open and safe savings and critical findings, largest open
// savings first, then by name.
func finopsSavingsByAccount(rows []map[string]any, accounts []finopsAccount) []finopsSavingsAccount {
	byID := map[string]*finopsSavingsAccount{}
	for _, acct := range accounts {
		byID[acct.ID] = &finopsSavingsAccount{AccountID: acct.ID, AccountName: acct.Name}
	}
	for _, row := range rows {
		a := byID[finopsString(row, "account_id")]
		if a == nil {
			continue
		}
		savings := spendForecastFloat(row, "sum_estimated_savings")
		a.Open += savings
		if finopsString(row, "safety_band") == "safe" {
			a.Safe += savings
		}
		if finopsString(row, "severity") == "Critical" {
			a.Critical += int(spendForecastFloat(row, "count"))
		}
	}
	out := make([]finopsSavingsAccount, 0, len(byID))
	for _, a := range byID {
		a.Open, a.Safe = finopsRound(a.Open), finopsRound(a.Safe)
		out = append(out, *a)
	}
	sort.Slice(out, func(a, b int) bool {
		if out[a].Open != out[b].Open {
			return out[a].Open > out[b].Open
		}
		return out[a].AccountName < out[b].AccountName
	})
	return out
}

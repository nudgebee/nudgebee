package tools

import (
	"encoding/json"
	"fmt"
	"math"
	"regexp"
	"strings"

	"nudgebee/llm/tools/core"
)

// The FinOps tab's tools read the tab's own tables for the same accounts and
// month, so a chat answer and the tab agree. These helpers are the scope rules
// they share with spend_forecast.

// finopsAccountsLimit caps the account list read for scope=all_accounts; a
// tenant has tens of accounts, so a full page means the list was cut.
const finopsAccountsLimit = 2000

var finopsMonthPattern = regexp.MustCompile(`^\d{4}-(0[1-9]|1[0-2])$`)

type finopsAccount struct {
	ID       string `json:"account_id"`
	Name     string `json:"account_name"`
	Provider string `json:"cloud_provider"`
}

// finopsIsCloud reports whether an account is a cloud account rather than a
// cluster, as the tab tells them apart: only cloud bills carry tags.
func finopsIsCloud(provider string) bool {
	switch strings.ToLower(provider) {
	case "aws", "amazon", "azure", "microsoft", "gcp", "google":
		return true
	}
	return false
}

// finopsTagsNotRead reports a cloud whose bill tags are not read yet, so its
// spend never reads as untagged.
func finopsTagsNotRead(provider string) bool {
	return strings.Contains(strings.ToLower(provider), "azure")
}

// finopsScope is what a FinOps tool reads: one account, or every active
// account the user can read.
type finopsScope struct {
	Scope string
	// AccountID is set for scope=account.
	AccountID string
	// Note is prepended to the tool's note (a pinned unattended run).
	Note string
}

// finopsResolveScope applies spend_forecast's scope rules: the conversation's
// account (or a target), or all_accounts, which a run with no person behind it
// may not use. The error is a message for the model.
func finopsResolveScope(nbCtx core.NbToolContext, args map[string]any, tool string) (finopsScope, string) {
	if v, _ := args["account_id"].(string); v != "" {
		return finopsScope{}, tool + " takes no account_id: pass another account as target, or scope=all_accounts to read every account"
	}
	scope, _ := args["scope"].(string)
	if scope == "" {
		scope = spendForecastScopeAccount
	}
	if scope != spendForecastScopeAccount && scope != spendForecastScopeAllAccounts {
		return finopsScope{}, fmt.Sprintf("scope must be %q or %q", spendForecastScopeAccount, spendForecastScopeAllAccounts)
	}
	out := finopsScope{Scope: scope}
	if scope == spendForecastScopeAllAccounts {
		pinned, err := spendForecastPinnedToOwnAccount(nbCtx)
		if err != nil {
			return finopsScope{}, strings.Replace(err.Error(), "spend_forecast", tool, 1)
		}
		if pinned {
			out.Scope = spendForecastScopeAccount
			out.Note = "This run has no person behind it (an alert investigation or a background task), so it reads only its own account. "
		}
	}
	if out.Scope == spendForecastScopeAccount {
		out.AccountID = nbCtx.DataAccountID()
		if out.AccountID == "" {
			return finopsScope{}, "no account to read: this conversation has no account; pass scope=all_accounts or a target"
		}
	}
	return out, ""
}

// finopsMonth reads the optional month argument, "YYYY-MM", the tab's month
// picker. The server refuses a month that has not started.
func finopsMonth(args map[string]any) (string, string) {
	month, _ := args["month"].(string)
	month = strings.TrimSpace(month)
	if month == "" || finopsMonthPattern.MatchString(month) {
		return month, ""
	}
	return "", fmt.Sprintf("month must be YYYY-MM (for example 2026-10), got %q", month)
}

// finopsAccounts reads the active accounts in scope, as the tab lists them:
// one account, or every active account the user can read. A disabled account
// keeps its old billing rows, so reading without this list would count it.
func finopsAccounts(nbCtx core.NbToolContext, accountID string) ([]finopsAccount, error) {
	where := map[string]any{"status": map[string]any{"_eq": "active"}}
	if accountID != "" {
		where["id"] = map[string]any{"_eq": accountID}
	}
	data, err := doRPCQueryRequest(nbCtx, "accounts_list", map[string]any{
		"columns":  []string{"id", "account_name", "cloud_provider"},
		"where":    where,
		"limit":    finopsAccountsLimit,
		"order_by": []map[string]any{{"column": "account_name", "order": "asc"}},
	})
	if err != nil {
		return nil, fmt.Errorf("%w (the account list needs the Accounts permission)", err)
	}
	var parsed struct {
		Rows []struct {
			ID            string `json:"id"`
			AccountName   string `json:"account_name"`
			CloudProvider string `json:"cloud_provider"`
		} `json:"rows"`
	}
	if err := json.Unmarshal([]byte(data), &parsed); err != nil {
		return nil, fmt.Errorf("unexpected accounts response: %w", err)
	}
	if len(parsed.Rows) >= finopsAccountsLimit {
		return nil, fmt.Errorf("more than %d accounts: name one with target", finopsAccountsLimit-1)
	}
	out := make([]finopsAccount, 0, len(parsed.Rows))
	for _, r := range parsed.Rows {
		if r.ID != "" {
			out = append(out, finopsAccount{ID: r.ID, Name: r.AccountName, Provider: r.CloudProvider})
		}
	}
	return out, nil
}

func finopsAccountIDs(accounts []finopsAccount) []string {
	ids := make([]string, 0, len(accounts))
	for _, a := range accounts {
		ids = append(ids, a.ID)
	}
	return ids
}

// finopsAccountFilter is the where clause for a list of accounts.
func finopsAccountFilter(ids []string) map[string]any {
	if len(ids) == 1 {
		return map[string]any{"_eq": ids[0]}
	}
	return map[string]any{"_in": ids}
}

// finopsRows reads one query-engine table, refusing a cut list: a partial
// answer would not add up to the tab's figures.
func finopsRows(nbCtx core.NbToolContext, table string, input map[string]any) ([]map[string]any, error) {
	data, err := doRPCQueryRequest(nbCtx, table, input)
	if err != nil {
		return nil, err
	}
	var parsed struct {
		Rows    []map[string]any `json:"rows"`
		HasMore bool             `json:"has_more"`
	}
	if err := json.Unmarshal([]byte(data), &parsed); err != nil {
		return nil, fmt.Errorf("unexpected response: %w", err)
	}
	if parsed.HasMore {
		return nil, fmt.Errorf("%s returned more rows than one read holds; narrow the scope with target", table)
	}
	return parsed.Rows, nil
}

func finopsError(message string) core.NBToolResponse {
	return core.NBToolResponse{Data: message, Status: core.NBToolResponseStatusError}
}

func finopsJSON(v any) (core.NBToolResponse, error) {
	body, err := json.Marshal(v)
	if err != nil {
		return finopsError(fmt.Sprintf("could not format the answer: %s", err.Error())), nil
	}
	return core.NBToolResponse{Data: string(body), Type: core.NBToolResponseTypeJson, Status: core.NBToolResponseStatusSuccess}, nil
}

func finopsString(row map[string]any, key string) string {
	s, _ := row[key].(string)
	return s
}

func finopsRound(f float64) float64 {
	return math.Round(f*100) / 100
}

package tools

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"nudgebee/llm/common"
)

// spendWindowDefaultDays is the fallback lookback window (in days) used by the
// spend tools when the caller does not specify a window.
const spendWindowDefaultDays = 30

// spendWindowMaxDays bounds the lookback window. Spend data is retained well
// beyond a year, but a 365-day cap keeps a single ad-hoc query from scanning an
// unbounded range; anything larger should use a dedicated reporting path.
const spendWindowMaxDays = 365

// parseWindowDays parses a "{N}d" window string (e.g. "7d", "15d", "90d") and
// returns the number of days. An empty window returns the default (30) with no
// error. Invalid formats and out-of-range values (outside 1–365) return an
// error so the tool can surface it to the LLM for self-correction rather than
// silently falling back to a different window.
func parseWindowDays(window string) (int, error) {
	if window == "" {
		return spendWindowDefaultDays, nil
	}
	if !strings.HasSuffix(window, "d") {
		return 0, fmt.Errorf("invalid window %q: must be in the form {N}d (e.g. '15d', '30d')", window)
	}
	n, err := strconv.Atoi(strings.TrimSuffix(window, "d"))
	if err != nil || n < 1 || n > spendWindowMaxDays {
		return 0, fmt.Errorf("invalid window %q: days must be an integer between 1 and %d", window, spendWindowMaxDays)
	}
	return n, nil
}

// savingsExceedSpend reports whether an open-savings figure exceeds the spend
// it would reduce — an impossible claim that means the estimate is unreliable.
// A small floor keeps trivial rows (a $0.02 resource with a $0.03 estimate)
// from tripping the warning.
func savingsExceedSpend(savings, spend float64) bool {
	const minSpendForComparison = 1.0
	return spend >= minSpendForComparison && savings > spend
}

// SpendCurrencyLabel names a billing currency; rows with none recorded keep
// their own group, as they do in spend_windows_v2, rather than being called USD.
func SpendCurrencyLabel(currency string) string {
	if currency == "" {
		return "(currency not recorded)"
	}
	return currency
}

// spendCurrencies lists the billing currencies of one account's spend rows
// in [from, to) that view (a spends predicate, "" for every row) keeps; ""
// stands for rows with no currency recorded.
func spendCurrencies(dbManager *common.DatabaseManager, tenantId, accountId, view string, from, to time.Time) ([]string, error) {
	currencies := []string{}
	err := dbManager.Db.Select(&currencies, `
		SELECT DISTINCT COALESCE(unit, '')
		FROM spends
		WHERE tenant = $1 AND cloud_account = $2 AND date >= $3 AND date < $4`+view+`
		ORDER BY 1`, tenantId, accountId, from, to)
	return currencies, err
}

// spendCurrencyFilter appends currency to args and returns the predicate that
// keeps one billing currency's spends rows; "" with no currency.
func spendCurrencyFilter(currency *string, args *[]any) string {
	if currency == nil {
		return ""
	}
	*args = append(*args, *currency)
	return fmt.Sprintf(" AND COALESCE(spends.unit, '') = $%d", len(*args))
}

// spendAmount formats a spend figure in its billing currency.
func spendAmount(v float64, currency *string) string {
	if currency == nil {
		return fmt.Sprintf("%.2f", v)
	}
	return fmt.Sprintf("%.2f %s", v, SpendCurrencyLabel(*currency))
}

// savingsComparable reports whether open savings can be set against spend:
// savings are USD from every producer, so only USD spend compares.
func savingsComparable(currency *string) bool {
	return currency == nil || strings.EqualFold(*currency, "USD")
}

// addSavingsCheck labels the savings currency and flags open savings that
// exceed the spend they would reduce, or says why that was not checked.
func addSavingsCheck(resp map[string]any, currency *string, savings, spend float64) {
	resp["savings_currency"] = "USD"
	if !savingsComparable(currency) {
		if savings > 0 {
			resp["savings_check"] = fmt.Sprintf("not made: estimated_savings are USD and spend is %s, so the two cannot be compared", SpendCurrencyLabel(*currency))
		}
		return
	}
	if savingsExceedSpend(savings, spend) {
		resp["savings_exceeds_spend"] = true
		resp["savings_warning"] = fmt.Sprintf(
			"Open savings ($%.2f) exceed this window's spend ($%.2f), which is impossible — the estimates are unreliable. "+
				"Surface the discrepancy with both figures (⚠) instead of presenting the savings as achievable, and never describe them as 'offsetting' the bill.",
			roundCents(savings), roundCents(spend))
	}
}

// spendByCurrency builds a spend tool's response once per billing currency,
// so amounts in different currencies are never added. No currency (no rows)
// or one keeps the flat response and its queries unfiltered; several return
// one entry each under by_currency, each read with split set, with splitNote
// appended to the note.
func spendByCurrency(currencies []string, splitNote string, build func(currency *string, split bool) (map[string]any, error)) (map[string]any, error) {
	if len(currencies) == 0 {
		return build(nil, false)
	}
	entries := make([]map[string]any, 0, len(currencies))
	labels := make([]string, 0, len(currencies))
	for i := range currencies {
		resp, err := build(&currencies[i], len(currencies) > 1)
		if err != nil {
			return nil, err
		}
		resp["currency_type"] = SpendCurrencyLabel(currencies[i])
		entries = append(entries, resp)
		labels = append(labels, SpendCurrencyLabel(currencies[i]))
	}
	if len(entries) == 1 {
		return entries[0], nil
	}
	return map[string]any{
		"by_currency": entries,
		"note": fmt.Sprintf("This account's spend is billed in %s. Each by_currency entry covers one currency: never add amounts across entries.%s",
			strings.Join(labels, " and "), splitNote),
	}, nil
}

// spendAccountIDRefusal is the error for a call that still names an account
// by id: the account comes from the access-checked target.
func spendAccountIDRefusal(tool string) string {
	return tool + " takes no account_id: pass another account as target"
}

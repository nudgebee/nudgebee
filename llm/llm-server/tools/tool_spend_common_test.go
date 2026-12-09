package tools

import (
	"errors"
	"testing"

	"nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseWindowDays(t *testing.T) {
	tests := []struct {
		name    string
		window  string
		want    int
		wantErr bool
	}{
		{name: "empty defaults to 30", window: "", want: 30},
		{name: "7d", window: "7d", want: 7},
		{name: "15d arbitrary", window: "15d", want: 15},
		{name: "30d", window: "30d", want: 30},
		{name: "90d", window: "90d", want: 90},
		{name: "45d arbitrary", window: "45d", want: 45},
		{name: "1d lower bound", window: "1d", want: 1},
		{name: "365d upper bound", window: "365d", want: 365},
		{name: "0d below bound", window: "0d", wantErr: true},
		{name: "366d above bound", window: "366d", wantErr: true},
		{name: "negative", window: "-5d", wantErr: true},
		{name: "missing suffix", window: "30", wantErr: true},
		{name: "non-numeric", window: "abcd", wantErr: true},
		{name: "wrong unit", window: "30h", wantErr: true},
		{name: "float", window: "1.5d", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseWindowDays(tt.window)
			if tt.wantErr {
				if err == nil {
					t.Fatalf("parseWindowDays(%q): expected error, got nil (days=%d)", tt.window, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseWindowDays(%q): unexpected error: %v", tt.window, err)
			}
			if got != tt.want {
				t.Errorf("parseWindowDays(%q) = %d, want %d", tt.window, got, tt.want)
			}
		})
	}
}

// A call that names an account by id is refused before anything is read: the
// id would bypass the access and spend grant checks the target goes through.
func TestSpendTools_RefuseAccountID(t *testing.T) {
	for _, tool := range []core.NBTool{SpendSummaryTool{}, SpendAllocationTool{}} {
		t.Run(tool.Name(), func(t *testing.T) {
			_, inSchema := tool.InputSchema().Properties["account_id"]
			assert.False(t, inSchema, "account_id must not be offered to the model")

			resp, err := tool.Call(core.NbToolContext{AccountId: "acc-1"}, core.NBToolCallRequest{
				Arguments: map[string]any{"account_id": "acc-other"},
			})
			require.NoError(t, err)
			assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
			assert.Equal(t, tool.Name()+" takes no account_id: pass another account as target", resp.Data)
		})
	}
}

func TestSpendByCurrency(t *testing.T) {
	built := func(currency *string, split bool) (map[string]any, error) {
		resp := map[string]any{"total_spend": 10.0, "split": split}
		if currency != nil {
			resp["built_for"] = *currency
		}
		return resp, nil
	}

	t.Run("no rows reads unfiltered and names no currency", func(t *testing.T) {
		resp, err := spendByCurrency(nil, "", built)
		require.NoError(t, err)
		assert.NotContains(t, resp, "built_for")
		assert.NotContains(t, resp, "currency_type")
	})

	t.Run("one currency stays flat and is labelled", func(t *testing.T) {
		resp, err := spendByCurrency([]string{"INR"}, "", built)
		require.NoError(t, err)
		assert.Equal(t, "INR", resp["built_for"])
		assert.Equal(t, "INR", resp["currency_type"])
		assert.Equal(t, false, resp["split"], "one currency reads the same rows unfiltered")
		assert.NotContains(t, resp, "by_currency")
	})

	t.Run("several currencies are never added", func(t *testing.T) {
		resp, err := spendByCurrency([]string{"", "USD"}, " savings note.", built)
		require.NoError(t, err)
		assert.NotContains(t, resp, "total_spend")
		entries, ok := resp["by_currency"].([]map[string]any)
		require.True(t, ok)
		require.Len(t, entries, 2)
		assert.Equal(t, "", entries[0]["built_for"])
		assert.Equal(t, "(currency not recorded)", entries[0]["currency_type"])
		assert.Equal(t, "USD", entries[1]["currency_type"])
		assert.Equal(t, true, entries[0]["split"])
		assert.Equal(t, true, entries[1]["split"])
		assert.Equal(t, "This account's spend is billed in (currency not recorded) and USD. "+
			"Each by_currency entry covers one currency: never add amounts across entries. savings note.", resp["note"])
	})

	t.Run("a failed currency fails the call", func(t *testing.T) {
		_, err := spendByCurrency([]string{"USD", "INR"}, "", func(currency *string, _ bool) (map[string]any, error) {
			if *currency == "INR" {
				return nil, errors.New("boom")
			}
			return map[string]any{}, nil
		})
		assert.EqualError(t, err, "boom")
	})
}

func TestSpendCurrencyFilter(t *testing.T) {
	args := []any{"tenant", "from", "to"}
	assert.Equal(t, "", spendCurrencyFilter(nil, &args))
	assert.Len(t, args, 3)

	notRecorded := ""
	assert.Equal(t, " AND COALESCE(spends.unit, '') = $4", spendCurrencyFilter(&notRecorded, &args))
	assert.Equal(t, []any{"tenant", "from", "to", ""}, args)
}

// Savings are USD from every producer, so the impossible-savings check only
// runs against USD spend; elsewhere the response says it was not made.
func TestAddSavingsCheck(t *testing.T) {
	usd, inr, lowerUSD := "USD", "INR", "usd"

	resp := map[string]any{}
	addSavingsCheck(resp, &usd, 3517, 863.61)
	assert.Equal(t, "USD", resp["savings_currency"])
	assert.Equal(t, true, resp["savings_exceeds_spend"])
	assert.Contains(t, resp["savings_warning"], "Open savings ($3517.00) exceed this window's spend ($863.61)")

	resp = map[string]any{}
	addSavingsCheck(resp, &lowerUSD, 3517, 863.61)
	assert.Equal(t, true, resp["savings_exceeds_spend"])

	resp = map[string]any{}
	addSavingsCheck(resp, &inr, 3517, 863.61)
	assert.Equal(t, "USD", resp["savings_currency"])
	assert.NotContains(t, resp, "savings_exceeds_spend")
	assert.NotContains(t, resp, "savings_warning")
	assert.Equal(t, "not made: estimated_savings are USD and spend is INR, so the two cannot be compared", resp["savings_check"])

	resp = map[string]any{}
	addSavingsCheck(resp, &inr, 0, 863.61)
	assert.NotContains(t, resp, "savings_check")

	resp = map[string]any{}
	addSavingsCheck(resp, nil, 0, 0)
	assert.Equal(t, map[string]any{"savings_currency": "USD"}, resp)
}

func TestSpendAmount(t *testing.T) {
	inr, notRecorded := "INR", ""
	assert.Equal(t, "12184.31 INR", spendAmount(12184.31, &inr))
	assert.Equal(t, "5.00 (currency not recorded)", spendAmount(5, &notRecorded))
	assert.Equal(t, "0.00", spendAmount(0, nil))
}

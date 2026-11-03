package tools

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"os"
	"strings"
	"testing"

	"nudgebee/llm/config"
	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestFinopsTabParity calls each FinOps tab tool against a real api-server and
// checks its figures, to the cent, against independent reads of the tables
// the tab reads: the requests the app sends, summed. Run it against dev with
// the api-server forwarded (kubectl -n nudgebee port-forward svc/services-server 8000:8000):
//
//	FINOPS_PARITY_API=http://localhost:8000 FINOPS_PARITY_TOKEN=<the api-server's action token> \
//	FINOPS_PARITY_TENANT=<tenant id> FINOPS_PARITY_USER=<user id> FINOPS_PARITY_MONTH=2026-10 \
//	go test ./tools/ -run TestFinopsTabParity -v
//
// It prints each tool's headline figures, for the PR or a QA check.
func TestFinopsTabParity(t *testing.T) {
	api, tenant, user := os.Getenv("FINOPS_PARITY_API"), os.Getenv("FINOPS_PARITY_TENANT"), os.Getenv("FINOPS_PARITY_USER")
	if api == "" || tenant == "" || user == "" {
		t.Skip("FINOPS_PARITY_API, FINOPS_PARITY_TENANT and FINOPS_PARITY_USER not set")
	}
	month := os.Getenv("FINOPS_PARITY_MONTH")
	prevAPI, prevToken := config.Config.ServiceEndpoint, config.Config.ServiceApiServerToken
	config.Config.ServiceEndpoint, config.Config.ServiceApiServerToken = api, os.Getenv("FINOPS_PARITY_TOKEN")
	t.Cleanup(func() { config.Config.ServiceEndpoint, config.Config.ServiceApiServerToken = prevAPI, prevToken })

	secCtx := &security.SecurityContext{}
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"`+tenant+`","UserId":"`+user+`"}`), secCtx))
	nbCtx := core.NbToolContext{Ctx: security.NewRequestContext(context.Background(), secCtx, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil)}

	call := func(tool core.NBTool, args map[string]any, out any) {
		t.Helper()
		resp, err := tool.Call(nbCtx, core.NBToolCallRequest{Arguments: args})
		require.NoError(t, err)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		require.NoError(t, json.Unmarshal([]byte(resp.Data), out))
	}
	rows := func(table string, input map[string]any) []map[string]any {
		t.Helper()
		r, err := finopsRows(nbCtx, table, input)
		require.NoError(t, err, table)
		return r
	}
	cents := func(v float64) float64 { return math.Round(v*100) / 100 }

	accounts, err := finopsAccounts(nbCtx, "")
	require.NoError(t, err)
	require.NotEmpty(t, accounts)
	provider := map[string]string{}
	for _, a := range accounts {
		provider[a.ID] = strings.ToUpper(a.Provider)
	}
	monthWhere := func(where map[string]any) map[string]any {
		if month != "" {
			where["month"] = map[string]any{"_eq": month}
		}
		return where
	}
	// The Spend cards: spend_windows_v2 over every active account, per currency.
	windows := rows("spend_windows_v2", map[string]any{
		"columns": []string{"account_id", "currency_type", "mtd_spend", "lm_same_period_spend", "ytd_spend"},
		"where":   monthWhere(map[string]any{"account_id": finopsAccountFilter(finopsAccountIDs(accounts))}),
	})
	cardSpend := map[string]float64{}
	cardYTD := map[string]float64{}
	for _, w := range windows {
		cardSpend[finopsString(w, "currency_type")] += spendForecastFloat(w, "mtd_spend")
		cardYTD[finopsString(w, "currency_type")] += spendForecastFloat(w, "ytd_spend")
	}

	t.Run("spend_forecast totals equal the Spend cards and the Table view's year to date", func(t *testing.T) {
		var out spendForecastResult
		call(SpendForecastTool{}, map[string]any{"scope": "all_accounts", "month": month, "with_ytd": true}, &out)
		require.Len(t, out.Totals, len(cardSpend))
		for _, total := range out.Totals {
			assert.Equal(t, cents(cardSpend[total.CurrencyType]), total.MtdSpend, total.CurrencyType)
			require.NotNil(t, total.YtdSpend)
			assert.Equal(t, cents(cardYTD[total.CurrencyType]), *total.YtdSpend, total.CurrencyType)
			t.Logf("spend %s %s: %.2f, year to date %.2f, %d accounts", out.Month, total.CurrencyType, total.MtdSpend, *total.YtdSpend, total.Accounts)
		}
	})

	t.Run("spend_tags measures each key against its clouds' spend, and each split adds up to it", func(t *testing.T) {
		var keys spendTagsKeysResult
		call(SpendTagsTool{}, map[string]any{"scope": "all_accounts", "month": month}, &keys)
		require.NotEmpty(t, keys.Keys)
		for i, k := range keys.Keys {
			for _, c := range k.ByCurrency {
				bill := 0.0
				for _, w := range windows {
					if finopsString(w, "currency_type") == c.CurrencyType && spendTagsHasCloud(k.Clouds, provider[finopsString(w, "account_id")]) {
						bill += spendForecastFloat(w, "mtd_spend")
					}
				}
				assert.Equal(t, cents(bill), c.Bill, "%s %s", k.Key, c.CurrencyType)
				if i < 5 {
					t.Logf("key %s %s: %.1f%% (%.2f of %.2f, %d accounts) %s", k.Label, c.CurrencyType, c.CoveredPct, c.Tagged, c.Bill, c.Accounts, k.LeftOut)
				}
			}
			if i >= 2 {
				continue
			}
			var split spendTagsSplitResult
			call(SpendTagsTool{}, map[string]any{"scope": "all_accounts", "month": month, "mode": "split", "tag_key": k.Key}, &split)
			for _, b := range split.Blocks {
				sum := 0.0
				for _, r := range b.Rows {
					sum += r.Spend
				}
				assert.InDelta(t, b.Bill, sum, 0.01*float64(len(b.Rows)), "%s %s: the split adds up to the bill", k.Key, b.CurrencyType)
				t.Logf("split %s %s: %d rows, covered %.1f%%, can't be tagged %.2f", k.Label, b.CurrencyType, len(b.Rows), b.CoveredPct, b.CannotBeTagged)
			}
		}
	})

	t.Run("finops_savings equals the Cost scope's three lists, summed", func(t *testing.T) {
		var out finopsSavingsResult
		call(FinopsSavingsTool{}, map[string]any{"scope": "all_accounts"}, &out)
		lists := rows("recommendation_groupings_v2", map[string]any{
			"where": map[string]any{
				"category":  map[string]any{"_in": recommendationCostCategoriesForParity},
				"status":    map[string]any{"_in": []string{"Open", "InProgress"}},
				"rule_name": map[string]any{"_not_in": recommendationUpgradePlannerRulesForParity},
			},
			"group_by": []string{"account_id", "safety_band", "category", "severity"},
			"columns":  []string{"account_id", "safety_band", "category", "severity", "count", "sum_estimated_savings"},
			"limit":    finopsSavingsRowLimit,
		})
		want := finopsSavingsRollUp(lists)
		assert.Equal(t, want.OpenSavings, out.OpenSavings)
		assert.Equal(t, want.Safe, out.Safe)
		assert.Equal(t, want.NeedsReview, out.NeedsReview)
		assert.Equal(t, want.ByCategory, out.ByCategory)
		t.Logf("savings: open %.2f, safe %.2f (%d), review %.2f (%d), not assessed %d%%; results %v",
			out.OpenSavings, out.Safe.Savings, out.Safe.Count, out.NeedsReview.Savings, out.NeedsReview.Count, out.NotAssessedPct, out.Results)
	})

	t.Run("spend_anomalies lists every marker the tab reads", func(t *testing.T) {
		var out spendAnomaliesResult
		call(SpendAnomaliesTool{}, map[string]any{"scope": "all_accounts"}, &out)
		markers := rows("anomaly_spend_markers_v2", map[string]any{
			"columns": []string{"id"},
			"where":   map[string]any{"account_id": finopsAccountFilter(finopsAccountIDs(accounts))},
			"limit":   spendAnomaliesLimit,
		})
		assert.Len(t, out.Markers, len(markers))
		t.Logf("anomalies: %d open, %d expected", out.Open, out.Expected)
	})
}

// The Cost scope as the app sent it before cost_view (optimise-new/utils.ts).
var (
	recommendationCostCategoriesForParity      = []string{"RightSizing", "InfraUpgrade", "K8sSpotRecommendation"}
	recommendationUpgradePlannerRulesForParity = []string{
		"k8s_api_deprecated", "k8s_api_deleted", "kube_proxy_version", "eks_add_ons_version", "eks_cluster_upgrade",
		"cluster_upgrade_confidence", "k8s_helm_compatibility", "helm_chart_upgrade", "pre_flight", "post_flight",
	}
)

package tools

import (
	"encoding/json"
	"net/http"
	"testing"

	"nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// stubFinopsTables answers accounts_list with the active accounts and every
// other table from tables, recording each table's input.
func stubFinopsTables(t *testing.T, tables map[string]string) (map[string]map[string]any, func()) {
	t.Helper()
	inputs := map[string]map[string]any{}
	cleanup := startQueryStub(t, func(table string, input map[string]any) (int, string) {
		if table == "accounts_list" {
			return http.StatusOK, finopsActiveAccountsStub
		}
		inputs[table] = input
		rows, ok := tables[table]
		if !ok {
			t.Errorf("unexpected table %s", table)
			return http.StatusOK, `{"rows":[]}`
		}
		return http.StatusOK, `{"rows":` + rows + `}`
	})
	return inputs, cleanup
}

func callFinopsTool(t *testing.T, tool core.NBTool, args map[string]any, tables map[string]string) (core.NBToolResponse, map[string]map[string]any) {
	t.Helper()
	inputs, cleanup := stubFinopsTables(t, tables)
	defer cleanup()
	resp, err := tool.Call(spendForecastContext(t, "user-1", false), core.NBToolCallRequest{Arguments: args})
	require.NoError(t, err)
	return resp, inputs
}

func whereOf(input map[string]any) map[string]any {
	w, _ := input["where"].(map[string]any)
	return w
}

// The savings roll-up on the fixture the tab's Jest test uses (spendTab.test.tsx).
func TestFinopsSavingsRollUpMatchesTab(t *testing.T) {
	row := func(band any, savings float64, count int, category string) map[string]any {
		return map[string]any{"account_id": "aws-a", "safety_band": band, "category": category, "severity": "High", "count": float64(count), "sum_estimated_savings": savings}
	}
	out := finopsSavingsRollUp([]map[string]any{
		row("safe", 60, 2, "RightSizing"),
		row("risky", 20, 1, "InfraUpgrade"),
		row("review", 10, 1, "RightSizing"),
		row(nil, 10, 1, "K8sSpotRecommendation"),
	})
	assert.Equal(t, 100.0, out.OpenSavings)
	assert.Equal(t, finopsSavingsBand{Count: 2, Savings: 60}, out.Safe)
	assert.Equal(t, finopsSavingsBand{Count: 2, Savings: 30}, out.NeedsReview)
	assert.Equal(t, 10, out.NotAssessedPct)
	cats := []string{}
	for _, c := range out.ByCategory {
		cats = append(cats, c.Category)
	}
	assert.Equal(t, []string{"RightSizing", "InfraUpgrade", "K8sSpotRecommendation"}, cats)
}

func TestFinopsSavings(t *testing.T) {
	tables := map[string]string{
		"recommendation_groupings_v2": `[
			{"account_id":"acc-1","safety_band":"safe","category":"RightSizing","severity":"Critical","count":3,"sum_estimated_savings":120.5},
			{"account_id":"acc-2","safety_band":"review","category":"InfraUpgrade","severity":"High","count":1,"sum_estimated_savings":300},
			{"account_id":"acc-9","safety_band":"safe","category":"RightSizing","severity":"High","count":1,"sum_estimated_savings":7}
		]`,
		"recommendation_resolution_groupings_v2": `[
			{"status":"Success","count":12,"sum_rec_estimated_savings":45.25},
			{"status":"Failed","count":4,"sum_rec_estimated_savings":0}
		]`,
	}

	t.Run("all_accounts reads the Cost scope as the tab does, with no account filter", func(t *testing.T) {
		resp, inputs := callFinopsTool(t, FinopsSavingsTool{}, map[string]any{"scope": "all_accounts", "by_account": true}, tables)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		assert.Equal(t, map[string]any{"cost_view": map[string]any{"_eq": true}}, whereOf(inputs["recommendation_groupings_v2"]))
		assert.Empty(t, whereOf(inputs["recommendation_resolution_groupings_v2"]))

		var out finopsSavingsResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		assert.Equal(t, 427.5, out.OpenSavings, "the total sums every row, as the band does")
		assert.Equal(t, finopsSavingsBand{Count: 4, Savings: 127.5}, out.Safe)
		assert.Equal(t, finopsSavingsBand{Count: 12, Savings: 45.25}, out.Results["Success"])
		assert.Equal(t, 4, out.Results["Failed"].Count)
		require.Len(t, out.ByAccount, 4, "every active account, as the By account table lists them; never the disabled acc-9")
		assert.Equal(t, finopsSavingsAccount{AccountID: "acc-2", AccountName: "gcp-dev", Open: 300}, out.ByAccount[0], "largest open savings first")
		assert.Equal(t, 3, out.ByAccount[1].Critical)
		assert.Equal(t, "aws-dev", out.ByAccount[2].AccountName, "accounts with no savings follow, by name")
	})

	t.Run("one account filters both reads", func(t *testing.T) {
		resp, inputs := callFinopsTool(t, FinopsSavingsTool{}, map[string]any{}, tables)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		assert.Equal(t, map[string]any{"_eq": "acc-1"}, whereOf(inputs["recommendation_groupings_v2"])["account_id"])
		assert.Equal(t, map[string]any{"_eq": "acc-1"}, whereOf(inputs["recommendation_resolution_groupings_v2"])["account_id"])
		assert.NotContains(t, resp.Data, `"by_account"`)
	})
}

func TestSpendAnomalies(t *testing.T) {
	resp, inputs := callFinopsTool(t, SpendAnomaliesTool{}, map[string]any{"scope": "all_accounts"}, map[string]string{
		"anomaly_spend_markers_v2": `[
			{"id":"a1","account_id":"acc-1","anomaly_type":"CloudSpendService","name":"AmazonEC2","marker":"expected","start_date":"2026-10-20","accepted_at":"2026-10-22T10:00:00Z","accept_reason":"load test"},
			{"id":"a2","account_id":"acc-2","anomaly_type":"CloudSpendAccount","name":"gcp-dev","marker":"anomaly","start_date":"2026-10-28","event_id":"ev-9"}
		]`,
	})
	require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
	assert.Equal(t, map[string]any{"_in": []any{"acc-1", "acc-2", "acc-3", "acc-4"}}, whereOf(inputs["anomaly_spend_markers_v2"])["account_id"])

	var out spendAnomaliesResult
	require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
	assert.Equal(t, 1, out.Open)
	assert.Equal(t, 1, out.Expected)
	require.Len(t, out.Markers, 2)
	assert.Equal(t, spendAnomalyMarker{AccountID: "acc-2", AccountName: "gcp-dev", Level: "account", Name: "gcp-dev", Marker: "anomaly", StartDate: "2026-10-28", EventID: "ev-9"}, out.Markers[0], "open first")
	assert.Equal(t, "load test", out.Markers[1].AcceptReason)
}

// The split's fixture from the tab's Jest test (spendAllocation.test.tsx).
const spendTagsJestValues = `[
	{"account_id":"acc-1","currency_type":"USD","row_kind":"value","tag_value":"production","mtd_spend":1479,"lm_same_period_spend":1465,"resource_count":53},
	{"account_id":"acc-1","currency_type":"USD","row_kind":"value","tag_value":"dev","mtd_spend":52,"lm_same_period_spend":38,"resource_count":5},
	{"account_id":"acc-1","currency_type":"USD","row_kind":"untagged","resource_service_name":"AmazonRDS","mtd_spend":1444,"lm_same_period_spend":1494,"resource_count":47},
	{"account_id":"acc-1","currency_type":"USD","row_kind":"untagged_no_resource","mtd_spend":468,"lm_same_period_spend":468},
	{"account_id":"acc-1","currency_type":"USD","row_kind":"untagged_other_services","mtd_spend":3421.99,"lm_same_period_spend":4128.87},
	{"account_id":"acc-2","currency_type":"INR","row_kind":"untagged","resource_service_name":"Vertex AI","mtd_spend":4227424.77,"lm_same_period_spend":5047821.73}
]`

func TestSpendTagsSplitMatchesTab(t *testing.T) {
	var rows []map[string]any
	require.NoError(t, json.Unmarshal([]byte(spendTagsJestValues), &rows))
	usd := spendTagsBuildBlock(rows, spendTagsCurrency{CurrencyType: "USD", Bill: 6864.99, Accounts: 1}, "Environment", map[string]string{"acc-1": "aws-prod"})
	labels, sum, lm := []string{}, 0.0, 0.0
	for _, r := range usd.Rows {
		labels = append(labels, r.Label)
		sum += r.Spend
		lm += r.Previous
	}
	assert.Equal(t, []string{"production", "dev", "No Environment tag"}, labels)
	assert.InDelta(t, 6864.99, sum, 0.01, "the rows add up to the bill")
	assert.InDelta(t, 7593.87, lm, 0.01)
	assert.Equal(t, 22.3, usd.CoveredPct, "(1479 + 52) / 6864.99")
	require.Len(t, usd.UntaggedByService, 2)
	assert.Equal(t, "AmazonRDS", usd.UntaggedByService[0].Service)
	assert.Equal(t, "Other services", usd.UntaggedByService[1].Service)
	assert.Equal(t, 468.0, usd.CannotBeTagged)
	assert.Equal(t, 4865.99, usd.CouldCarryTag)
	assert.Equal(t, []spendTagsAccountSpend{{AccountID: "acc-1", AccountName: "aws-prod", Spend: 5333.99}}, usd.UntaggedByAccount)

	inr := spendTagsBuildBlock(rows, spendTagsCurrency{CurrencyType: "INR", Bill: 4227424.77, Accounts: 1}, "Environment", nil)
	assert.Equal(t, 0.0, inr.CoveredPct)
	require.Len(t, inr.Rows, 1)
	assert.Equal(t, "No Environment tag", inr.Rows[0].Label)
}

func TestSpendTags(t *testing.T) {
	keys := `[
		{"account_id":"acc-1","currency_type":"USD","tag_key":"user:Environment","covered_spend":1000,"value_count":2,"providers":"AWS","scope_spend":4000,"scope_accounts":2,"scope_data_through":"2026-10-31"},
		{"account_id":"acc-3","currency_type":"USD","tag_key":"user:Environment","covered_spend":200,"value_count":2,"providers":"AWS","scope_spend":4000,"scope_accounts":2,"scope_data_through":"2026-10-31"},
		{"account_id":"acc-1","currency_type":"USD","tag_key":"aws:createdBy","covered_spend":3000,"value_count":9,"providers":"AWS","scope_spend":4000,"scope_accounts":2},
		{"account_id":"acc-2","currency_type":"INR","tag_key":"team","covered_spend":0,"value_count":1,"providers":"GCP","scope_spend":0,"scope_accounts":1}
	]`

	t.Run("keys reads the cloud accounts only and measures each key against its clouds' bill", func(t *testing.T) {
		resp, inputs := callFinopsTool(t, SpendTagsTool{}, map[string]any{"scope": "all_accounts", "month": "2026-10"}, map[string]string{"spend_tag_keys_v2": keys})
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		where := whereOf(inputs["spend_tag_keys_v2"])
		assert.Equal(t, map[string]any{"_in": []any{"acc-1", "acc-2", "acc-3"}}, where["account_id"], "the cluster acc-4 is left out")
		assert.Equal(t, map[string]any{"_eq": "2026-10"}, where["month"])

		var out spendTagsKeysResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		require.Len(t, out.Keys, 3)
		env := out.Keys[0]
		assert.Equal(t, "Environment", env.Label, "a key people set comes before the provider's, however covered")
		assert.Equal(t, []spendTagsCurrency{{CurrencyType: "USD", Tagged: 1200, Bill: 4000, CoveredPct: 30, Accounts: 2, DataThrough: "2026-10-31"}}, env.ByCurrency)
		assert.Equal(t, "AWS accounts only; GCP has no line with this key", env.LeftOut)
		assert.Equal(t, "cloud provider", out.Keys[2].SetBy)
	})

	t.Run("a filtered key is not offered as a key to split by", func(t *testing.T) {
		resp, inputs := callFinopsTool(t, SpendTagsTool{}, map[string]any{"scope": "all_accounts", "filters": []any{map[string]any{"key": "user:Environment", "value": "production"}}},
			map[string]string{"spend_tag_keys_v2": keys})
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		assert.Equal(t, []any{map[string]any{"tag_filter_key": map[string]any{"_eq": "user:Environment"}, "tag_filter_value": map[string]any{"_eq": "production"}}},
			whereOf(inputs["spend_tag_keys_v2"])["_and"])
		assert.NotContains(t, resp.Data, `"tag_key":"user:Environment"`)
	})

	t.Run("split reads only the accounts on the key's clouds", func(t *testing.T) {
		resp, inputs := callFinopsTool(t, SpendTagsTool{}, map[string]any{"scope": "all_accounts", "mode": "split", "tag_key": "user:Environment"}, map[string]string{
			"spend_tag_keys_v2":   `[{"account_id":"acc-1","currency_type":"USD","tag_key":"user:Environment","covered_spend":1531,"providers":"AWS","scope_spend":6864.99,"scope_accounts":1}]`,
			"spend_tag_values_v2": spendTagsJestValues,
		})
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		assert.Equal(t, map[string]any{"_in": []any{"acc-1", "acc-3"}}, whereOf(inputs["spend_tag_values_v2"])["account_id"])
		assert.Equal(t, map[string]any{"_eq": "user:Environment"}, whereOf(inputs["spend_tag_keys_v2"])["tag_key"])

		var out spendTagsSplitResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		require.Len(t, out.Blocks, 1, "INR has no bill for this key, so nothing to split")
		assert.Equal(t, 22.3, out.Blocks[0].CoveredPct)
		assert.Equal(t, []string{"AWS"}, out.Clouds)
	})

	t.Run("value reads its services under key = value and its top resources", func(t *testing.T) {
		resp, inputs := callFinopsTool(t, SpendTagsTool{}, map[string]any{"scope": "all_accounts", "mode": "value", "tag_key": "user:Environment", "tag_value": "production"}, map[string]string{
			"spend_tag_keys_v2": `[{"account_id":"acc-1","currency_type":"USD","tag_key":"user:Environment","covered_spend":1479,"providers":"AWS","scope_spend":4000,"scope_accounts":2}]`,
			"spend_tag_values_v2": `[
				{"account_id":"acc-1","currency_type":"USD","row_kind":"value","tag_value":"AmazonEC2","mtd_spend":900,"resource_count":3},
				{"account_id":"acc-1","currency_type":"USD","row_kind":"value","tag_value":"AmazonRDS","mtd_spend":500,"resource_count":1},
				{"account_id":"acc-1","currency_type":"USD","row_kind":"other_values","mtd_spend":79,"resource_count":4}
			]`,
			"spend_tag_resources_v2": `[
				{"account_id":"acc-1","currency_type":"USD","resource_service_name":"AmazonRDS","resource_id":"db-1","mtd_spend":500},
				{"account_id":"acc-1","currency_type":"USD","resource_service_name":"AmazonEC2","resource_id":"i-1","resource_name":"web","mtd_spend":600},
				{"account_id":"acc-3","currency_type":"EUR","resource_service_name":"AmazonEC2","resource_id":"i-9","mtd_spend":90000}
			]`,
		})
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		services := whereOf(inputs["spend_tag_values_v2"])
		assert.Equal(t, map[string]any{"_in": []any{"acc-1", "acc-3"}}, services["account_id"], "only the accounts on the key's clouds")
		assert.Equal(t, map[string]any{"_eq": "nb_service_name"}, services["tag_key"])
		assert.Equal(t, []any{map[string]any{"tag_filter_key": map[string]any{"_eq": "user:Environment"}, "tag_filter_value": map[string]any{"_eq": "production"}}}, services["_and"])
		assert.Equal(t, map[string]any{"_eq": "production"}, whereOf(inputs["spend_tag_resources_v2"])["tag_value"])

		var out spendTagsValueResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		require.Len(t, out.ByCurrency, 1)
		assert.Equal(t, 1479.0, out.ByCurrency[0].Spend)
		assert.Equal(t, "AmazonEC2", out.ByCurrency[0].ByService[0].Service)
		assert.Equal(t, "Other services", out.ByCurrency[0].ByService[2].Service)
		require.Len(t, out.TopResources, 3)
		assert.Equal(t, "i-1", out.TopResources[0]["resource_id"], "USD first, largest first: a large EUR amount does not outrank it")
		assert.Equal(t, "i-9", out.TopResources[2]["resource_id"])
	})

	t.Run("refuses a split without a key and a filter without a value", func(t *testing.T) {
		for _, args := range []map[string]any{
			{"mode": "split"},
			{"mode": "value", "tag_key": "user:Environment"},
			{"filters": []any{map[string]any{"key": "user:Environment"}}},
			{"mode": "bogus"},
		} {
			resp, err := SpendTagsTool{}.Call(spendForecastContext(t, "user-1", false), core.NBToolCallRequest{Arguments: args})
			require.NoError(t, err)
			assert.Equal(t, core.NBToolResponseStatusError, resp.Status, args)
		}
	})
}

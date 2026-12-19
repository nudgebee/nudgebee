package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"nudgebee/llm/security"
	"nudgebee/llm/tools/core"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// spendForecastContext is a tool context for account acc-1 in tenant-123,
// requested by userID; readOnly marks an alert investigation's run.
func spendForecastContext(t *testing.T, userID string, readOnly bool) core.NbToolContext {
	t.Helper()
	secCtx := &security.SecurityContext{}
	require.NoError(t, json.Unmarshal([]byte(`{"TenantId":"tenant-123","UserId":"`+userID+`","Roles":["tenant_admin"],"AccountIds":["acc-1"]}`), secCtx))
	ctx := core.NbToolContext{
		AccountId: "acc-1",
		Ctx:       security.NewRequestContext(context.Background(), secCtx, slog.New(slog.NewTextHandler(io.Discard, nil)), nil, nil),
	}
	ctx.QueryConfig.ReadOnlyRun = readOnly
	return ctx
}

func callSpendForecast(t *testing.T, ctx core.NbToolContext, args map[string]any, rows string) (core.NBToolResponse, map[string]any) {
	t.Helper()
	var gotInput map[string]any
	cleanup := startQueryStub(t, func(table string, input map[string]any) (int, string) {
		if table == "accounts_list" {
			return http.StatusOK, finopsActiveAccountsStub
		}
		assert.Equal(t, "spend_windows_v2", table)
		gotInput = input
		return http.StatusOK, `{"rows":` + rows + `}`
	})
	defer cleanup()
	resp, err := SpendForecastTool{}.Call(ctx, core.NBToolCallRequest{Arguments: args})
	require.NoError(t, err)
	return resp, gotInput
}

// callSpendForecastByService answers the service read with serviceRows and the
// account-grain read with accountRows, and returns both queries.
func callSpendForecastByService(t *testing.T, ctx core.NbToolContext, args map[string]any, serviceRows, accountRows string) (core.NBToolResponse, map[string]any, map[string]any) {
	t.Helper()
	var serviceInput, accountInput map[string]any
	cleanup := startQueryStub(t, func(table string, input map[string]any) (int, string) {
		if table == "accounts_list" {
			return http.StatusOK, finopsActiveAccountsStub
		}
		assert.Equal(t, "spend_windows_v2", table)
		if columns, _ := input["columns"].([]any); slices.Contains(columns, any("resource_service_name")) {
			serviceInput = input
			return http.StatusOK, `{"rows":` + serviceRows + `}`
		}
		accountInput = input
		return http.StatusOK, `{"rows":` + accountRows + `}`
	})
	defer cleanup()
	args["by_service"] = true
	resp, err := SpendForecastTool{}.Call(ctx, core.NBToolCallRequest{Arguments: args})
	require.NoError(t, err)
	return resp, serviceInput, accountInput
}

// finopsActiveAccountsStub is the user's active accounts; a disabled acc-9
// still has billing rows but is never listed.
const finopsActiveAccountsStub = `{"rows":[
	{"id":"acc-1","account_name":"aws-prod","cloud_provider":"AWS"},
	{"id":"acc-2","account_name":"gcp-dev","cloud_provider":"GCP"},
	{"id":"acc-3","account_name":"aws-dev","cloud_provider":"AWS"},
	{"id":"acc-4","account_name":"k8s-prod","cloud_provider":"K8s"}
]}`

func TestSpendForecast(t *testing.T) {
	accountTargets.Add("acc-1", core.ExecutionTarget{Name: "aws-prod", AccountID: "acc-1"})
	accountTargets.Add("acc-2", core.ExecutionTarget{Name: "gcp-dev", AccountID: "acc-2"})

	t.Run("reads the conversation's account from spend_windows_v2, one row per currency", func(t *testing.T) {
		resp, input := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{}, `[
			{"account_id":"acc-1","currency_type":"USD","data_through":"2026-10-25","mtd_spend":4058.7502,"lm_same_period_spend":4584.86,
			 "lm_full_spend":5395.607,"change_vs_same_period_pct":-11.4749,"run_rate_daily":166.5055,"projected_month_end":5057.7834,"ytd_spend":48026.8242},
			{"account_id":"acc-1","currency_type":"EUR","data_through":"2026-10-25","mtd_spend":10,"lm_same_period_spend":0,"lm_full_spend":0,
			 "change_vs_same_period_pct":null,"run_rate_daily":1,"projected_month_end":16,"ytd_spend":10}
		]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)

		assert.Equal(t, map[string]any{"account_id": map[string]any{"_eq": "acc-1"}}, input["where"])
		assert.Contains(t, input["columns"], "ytd_spend", "year to date is cheap for one account")
		assert.NotContains(t, input["columns"], "top_mover_service", "the mover scan is never asked for")

		var out spendForecastResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		require.Len(t, out.Rows, 2, "currencies stay separate rows")
		usd := out.Rows[0]
		assert.Equal(t, "aws-prod", usd["account_name"])
		assert.Equal(t, 5057.78, usd["projected_month_end"])
		assert.Equal(t, "2026-10-25", usd["data_through"])
		assert.Equal(t, -6.3, usd["projected_vs_last_month_pct"])
		assert.NotContains(t, out.Rows[1], "projected_vs_last_month_pct", "no comparison with an empty last month")
		assert.Equal(t, []spendForecastAccount{{AccountID: "acc-1", AccountName: "aws-prod"}}, out.AccountsRead)
		assert.Contains(t, out.Note, "never add rows with different currency_type")
		assert.Equal(t, "2026-10-25", out.DataThrough, "one date to quote when every row agrees")
		assert.Empty(t, out.Totals, "totals are for all_accounts only")
	})

	t.Run("all_accounts returns one total per currency, summed by the tool", func(t *testing.T) {
		resp, _ := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{"scope": "all_accounts"}, `[
			{"account_id":"acc-1","currency_type":"USD","data_through":"2026-10-26","mtd_spend":4235.74,"lm_same_period_spend":4744.99,
			 "lm_full_spend":5395.61,"projected_month_end":5068.27},
			{"account_id":"acc-2","currency_type":"INR","data_through":"2026-10-25","mtd_spend":165740.5,"lm_same_period_spend":45169.16,
			 "lm_full_spend":55922.87,"projected_month_end":208787.12},
			{"account_id":"acc-3","currency_type":"USD","data_through":"2026-10-13","mtd_spend":336.54,"lm_same_period_spend":629.16,
			 "lm_full_spend":1185.77,"projected_month_end":832.69},
			{"account_id":"acc-4","currency_type":"USD","data_through":"2026-10-25","mtd_spend":675.58,"lm_same_period_spend":0,
			 "lm_full_spend":0,"projected_month_end":844.62}
		]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)

		var out spendForecastResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		require.Len(t, out.Totals, 2)
		usd, inr := out.Totals[0], out.Totals[1]
		assert.Equal(t, "USD", usd.CurrencyType)
		assert.Equal(t, 3, usd.Accounts)
		assert.Equal(t, 5247.86, usd.MtdSpend)
		require.NotNil(t, usd.ProjectedMonthEnd)
		assert.Equal(t, 6745.58, *usd.ProjectedMonthEnd)
		assert.Equal(t, 3, usd.AccountsProjected)
		require.NotNil(t, usd.ChangeVsSamePeriodPct)
		assert.Equal(t, -2.35, *usd.ChangeVsSamePeriodPct, "taken from the sums, not averaged across rows")
		require.NotNil(t, usd.ProjectedVsLastMonthPct)
		assert.Equal(t, 2.5, *usd.ProjectedVsLastMonthPct)
		assert.Equal(t, "2026-10-13", usd.DataThroughEarliest)
		assert.Equal(t, "2026-10-26", usd.DataThroughLatest)
		assert.Equal(t, "INR", inr.CurrencyType)
		require.NotNil(t, inr.ProjectedMonthEnd)
		assert.Equal(t, 208787.12, *inr.ProjectedMonthEnd)

		assert.Empty(t, out.DataThrough, "no single date when accounts differ")
		assert.Contains(t, out.Note, "data_through differs by account (2026-10-13 to 2026-10-26)")
	})

	t.Run("an account with no billing this month keeps the date from collapsing to one", func(t *testing.T) {
		resp, _ := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{"scope": "all_accounts"}, `[
			{"account_id":"acc-1","currency_type":"USD","data_through":"2026-10-25","mtd_spend":100},
			{"account_id":"acc-2","currency_type":"USD","data_through":null,"lm_full_spend":500}
		]`)
		var out spendForecastResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		assert.Empty(t, out.DataThrough)
		assert.Contains(t, out.Note, "some accounts have no billing this month")
	})

	t.Run("a currency with no last month has no change percentage", func(t *testing.T) {
		totals := spendForecastTotals([]map[string]any{{"currency_type": "INR", "mtd_spend": 12513.41, "projected_month_end": 16466.52}})
		require.Len(t, totals, 1)
		assert.Nil(t, totals[0].ChangeVsSamePeriodPct)
		assert.Nil(t, totals[0].ProjectedVsLastMonthPct)
	})

	t.Run("an account with no billing this month is left out of the projection's comparison", func(t *testing.T) {
		totals := spendForecastTotals([]map[string]any{
			{"currency_type": "USD", "data_through": "2026-10-25", "lm_full_spend": 1000.0, "projected_month_end": 1100.0},
			{"currency_type": "USD", "data_through": nil, "lm_full_spend": 500.0, "projected_month_end": nil},
		})
		require.Len(t, totals, 1)
		assert.Equal(t, 1500.0, totals[0].LmFullSpend, "last month still counts every account")
		require.NotNil(t, totals[0].ProjectedMonthEnd)
		assert.Equal(t, 1100.0, *totals[0].ProjectedMonthEnd)
		assert.Equal(t, 1, totals[0].AccountsProjected)
		require.NotNil(t, totals[0].ProjectedVsLastMonthPct)
		assert.Equal(t, 10.0, *totals[0].ProjectedVsLastMonthPct, "1,100 against the same account's 1,000, not against 1,500")
	})

	t.Run("all_accounts reads the user's active accounts, as the tab lists them", func(t *testing.T) {
		resp, input := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{"scope": "all_accounts"}, `[
			{"account_id":"acc-1","currency_type":"USD","mtd_spend":100},
			{"account_id":"acc-2","currency_type":"INR","mtd_spend":9000}
		]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		assert.Equal(t, map[string]any{"account_id": map[string]any{"_in": []any{"acc-1", "acc-2", "acc-3", "acc-4"}}}, input["where"],
			"a disabled account keeps its billing rows, so the engine is never asked for every account")
		assert.NotContains(t, input["columns"], "ytd_spend", "year to date across every account is read only when asked for")

		var out spendForecastResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		assert.Equal(t, "all_accounts", out.Scope)
		assert.Len(t, out.AccountsRead, 2)
	})

	t.Run("by_service asks for each account's top five services by spend and by change", func(t *testing.T) {
		resp, input, _ := callSpendForecastByService(t, spendForecastContext(t, "user-1", false), map[string]any{},
			`[{"account_id":"acc-1","currency_type":"USD","resource_service_name":"AmazonEC2","service_rank":1,"share_of_account_pct":38.2}]`, `[]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		where := input["where"].(map[string]any)
		assert.Equal(t, []any{
			map[string]any{"mover_rank": map[string]any{"_lte": float64(5)}},
			map[string]any{"service_rank": map[string]any{"_lte": float64(5)}},
		}, where["_or"], "the same rows the Spend tab reads")
		assert.Equal(t, map[string]any{"_eq": "acc-1"}, where["account_id"])
		assert.Contains(t, input["columns"], "resource_service_name")
		assert.Contains(t, input["columns"], "mtd_change")
		assert.Contains(t, input["columns"], "mover_rank")

		var out spendForecastResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		assert.Equal(t, "service", out.Grain)
		assert.Equal(t, "AmazonEC2", out.Rows[0]["resource_service_name"])

		out = spendForecastResult{}
		resp, _, _ = callSpendForecastByService(t, spendForecastContext(t, "user-1", false), map[string]any{"scope": "all_accounts"},
			`[{"account_id":"acc-1","currency_type":"USD","resource_service_name":"AmazonEC2","service_rank":1,"mtd_spend":10}]`,
			`[{"account_id":"acc-1","currency_type":"USD","mtd_spend":40}]`)
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		require.Len(t, out.Totals, 1)
		assert.Equal(t, 40.0, out.Totals[0].MtdSpend, "totals add up the accounts, never the top services")
	})

	t.Run("by_service returns the account's own figures, read at account grain, ahead of its services", func(t *testing.T) {
		resp, _, accountInput := callSpendForecastByService(t, spendForecastContext(t, "user-1", false), map[string]any{}, `[
			{"account_id":"acc-1","currency_type":"INR","data_through":"2026-11-06","resource_service_name":"Gemini API","service_rank":1,"mover_rank":3,
			 "mtd_spend":115763.97,"lm_full_spend":602906.92,"projected_month_end":493756.26,"mtd_change":17311.2},
			{"account_id":"acc-1","currency_type":"INR","data_through":"2026-11-06","resource_service_name":"Vertex AI","service_rank":2,"mover_rank":1,
			 "mtd_spend":86634.41,"lm_full_spend":860312.15,"projected_month_end":433122.02,"mtd_change":-189490.1}
		]`, `[
			{"account_id":"acc-1","currency_type":"INR","data_through":"2026-11-06","mtd_spend":333335.5196,"lm_same_period_spend":638466.3858,
			 "lm_full_spend":2265285.7562,"change_vs_same_period_pct":-47.7912,"run_rate_daily":50000,"projected_month_end":1545615.7899,"ytd_spend":9000000}
		]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)

		require.NotNil(t, accountInput, "the account's own figures are read")
		assert.NotContains(t, accountInput["columns"], "resource_service_name")
		assert.Contains(t, accountInput["columns"], "ytd_spend", "year to date is cheap for one account")
		where := accountInput["where"].(map[string]any)
		assert.NotContains(t, where, "_or")
		assert.Equal(t, map[string]any{"_eq": "acc-1"}, where["account_id"])

		var out spendForecastResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		require.Len(t, out.AccountTotals, 1)
		account := out.AccountTotals[0]
		assert.Equal(t, 1545615.79, account["projected_month_end"], "the Spend tab's account projection, not a sum of its services")
		assert.Equal(t, 2265285.76, account["lm_full_spend"])
		assert.Equal(t, -31.8, account["projected_vs_last_month_pct"], "compared with the account's own last month")
		assert.Equal(t, 9000000.0, account["ytd_spend"])
		assert.Equal(t, "aws-prod", account["account_name"])
		assert.NotContains(t, account, "resource_service_name")
		assert.Equal(t, -18.1, out.Rows[0]["projected_vs_last_month_pct"], "a service row keeps its own change")
		assert.Empty(t, out.Totals, "totals are for all_accounts only")
		assert.Len(t, out.AccountsRead, 1)
		assert.Contains(t, out.Note, "never a sum of service rows and never one service's change")
		assert.Less(t, strings.Index(resp.Data, `"account_totals"`), strings.Index(resp.Data, `"rows"`), "the account's figures are read first")
	})

	t.Run("by_service fails rather than answer without the account's own figures", func(t *testing.T) {
		cleanup := startQueryStub(t, func(_ string, input map[string]any) (int, string) {
			if columns, _ := input["columns"].([]any); slices.Contains(columns, any("resource_service_name")) {
				return http.StatusOK, `{"rows":[{"account_id":"acc-1","currency_type":"USD","resource_service_name":"AmazonEC2","service_rank":1,"mtd_spend":10}]}`
			}
			return http.StatusInternalServerError, `{"message":"engine timeout"}`
		})
		defer cleanup()
		resp, err := SpendForecastTool{}.Call(spendForecastContext(t, "user-1", false), core.NBToolCallRequest{Arguments: map[string]any{"by_service": true}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
		assert.Contains(t, resp.Data, "could not read spend")
	})

	t.Run("by_service for a past month projects nothing for the account either", func(t *testing.T) {
		resp, _, accountInput := callSpendForecastByService(t, spendForecastContext(t, "user-1", false), map[string]any{"month": "2026-09"},
			`[{"account_id":"acc-1","currency_type":"USD","resource_service_name":"AmazonEC2","service_rank":1,"projected_month_end":5}]`,
			`[{"account_id":"acc-1","currency_type":"USD","mtd_spend":900,"lm_full_spend":800,"run_rate_daily":30,"projected_month_end":900}]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		assert.Equal(t, map[string]any{"_eq": "2026-09"}, accountInput["where"].(map[string]any)["month"])
		var out spendForecastResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		require.Len(t, out.AccountTotals, 1)
		assert.NotContains(t, out.AccountTotals[0], "projected_month_end")
		assert.NotContains(t, out.AccountTotals[0], "run_rate_daily")
		assert.NotContains(t, out.Note, "too early to project")
	})

	t.Run("movers name a service that grew most even when it is not among the top spenders", func(t *testing.T) {
		resp, _, _ := callSpendForecastByService(t, spendForecastContext(t, "user-1", false), map[string]any{"scope": "all_accounts"}, `[
			{"account_id":"acc-1","currency_type":"USD","resource_service_name":"AmazonEC2","service_rank":1,"mover_rank":2,"mtd_spend":3000,"mtd_change":-120.5},
			{"account_id":"acc-1","currency_type":"USD","resource_service_name":"AmazonRDS","service_rank":2,"mover_rank":null,"mtd_spend":900,"mtd_change":0},
			{"account_id":"acc-1","currency_type":"USD","resource_service_name":"AWSLambda","service_rank":9,"mover_rank":1,"mtd_spend":410,"mtd_change":395.25},
			{"account_id":"acc-2","currency_type":"USD","resource_service_name":"AmazonS3","service_rank":1,"mover_rank":1,"mtd_spend":200,"mtd_change":120.5},
			{"account_id":"acc-2","currency_type":"INR","resource_service_name":"Gemini API","service_rank":1,"mover_rank":1,"mtd_spend":310700,"mtd_change":310700}
		]`, `[
			{"account_id":"acc-1","currency_type":"USD","mtd_spend":4310},
			{"account_id":"acc-2","currency_type":"USD","mtd_spend":200},
			{"account_id":"acc-2","currency_type":"INR","mtd_spend":310700}
		]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)

		var out spendForecastResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		require.Len(t, out.Movers, 2, "one list per billing currency")
		usd := out.Movers[0]
		assert.Equal(t, "USD", usd.CurrencyType)
		services := []string{}
		for _, row := range usd.Services {
			services = append(services, row["resource_service_name"].(string)+"@"+row["account_id"].(string))
		}
		assert.Equal(t, []string{"AWSLambda@acc-1", "AmazonEC2@acc-1", "AmazonS3@acc-2"}, services,
			"by the size of the change across accounts, ties by service; an unchanged service is not a mover")
		assert.Equal(t, "aws-prod", usd.Services[0]["account_name"])
		assert.Equal(t, "INR", out.Movers[1].CurrencyType)
		assert.Len(t, out.Rows, 5, "rows still carry every service read")
		assert.Contains(t, out.Note, "quote movers as given")
	})

	t.Run("a tie on the change is ordered by service name ignoring case, as the Spend tab orders it", func(t *testing.T) {
		rows := []map[string]any{
			{"account_id": "acc-1", "currency_type": "USD", "resource_service_name": "AWS Lambda", "mover_rank": 1.0, "mtd_change": 50.0},
			{"account_id": "acc-1", "currency_type": "USD", "resource_service_name": "Amazon EC2", "mover_rank": 2.0, "mtd_change": -50.0},
		}
		movers := spendForecastRankMovers(rows, rows)
		require.Len(t, movers, 1)
		assert.Equal(t, "Amazon EC2", movers[0].Services[0]["resource_service_name"])
	})

	t.Run("says so when no service changed, rather than leaving movers to be guessed", func(t *testing.T) {
		resp, _, _ := callSpendForecastByService(t, spendForecastContext(t, "user-1", false), map[string]any{},
			`[{"account_id":"acc-1","currency_type":"USD","resource_service_name":"AmazonEC2","service_rank":1,"mover_rank":null,"mtd_change":0}]`,
			`[{"account_id":"acc-1","currency_type":"USD","mtd_spend":100}]`)
		assert.NotContains(t, resp.Data, `"movers"`)
		assert.Contains(t, resp.Data, "there are no movers")
	})

	t.Run("movers stop at five per currency", func(t *testing.T) {
		rows := []map[string]any{}
		for i := 1; i <= 7; i++ {
			rows = append(rows, map[string]any{"account_id": "acc-1", "currency_type": "USD", "resource_service_name": fmt.Sprintf("svc-%d", i),
				"mover_rank": float64(i), "mtd_change": float64(100 - i)})
		}
		movers := spendForecastRankMovers(rows, rows)
		require.Len(t, movers, 1)
		require.Len(t, movers[0].Services, 5)
		assert.Equal(t, "svc-1", movers[0].Services[0]["resource_service_name"])
	})

	t.Run("on the first of the month a total with no projected account is null, never 0", func(t *testing.T) {
		resp, _ := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{"scope": "all_accounts"}, `[
			{"account_id":"acc-1","currency_type":"USD","data_through":null,"mtd_spend":0,"lm_full_spend":5395.61,"projected_month_end":null},
			{"account_id":"acc-2","currency_type":"USD","data_through":null,"mtd_spend":0,"lm_full_spend":1185.77,"projected_month_end":null}
		]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		assert.Contains(t, resp.Data, `"projected_month_end":null,"accounts_projected":0`)

		var out spendForecastResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		require.Len(t, out.Totals, 1)
		assert.Nil(t, out.Totals[0].ProjectedMonthEnd)
		assert.Nil(t, out.Totals[0].ProjectedVsLastMonthPct)
		assert.Contains(t, out.Note, "too early to project")
		assert.Contains(t, out.Note, "covers only accounts_projected")
	})

	t.Run("one account with no final day yet is told apart from zero spend", func(t *testing.T) {
		resp, _ := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{},
			`[{"account_id":"acc-1","currency_type":"USD","data_through":null,"mtd_spend":0,"lm_full_spend":5395.61,"projected_month_end":null}]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		assert.Contains(t, resp.Data, "too early to project that account, never call it 0")
		assert.NotContains(t, resp.Data, "covers only accounts_projected", "no totals for one account")
	})

	t.Run("a fully projected scope carries no projection caveat", func(t *testing.T) {
		resp, _ := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{"scope": "all_accounts"},
			`[{"account_id":"acc-1","currency_type":"USD","data_through":"2026-10-25","mtd_spend":100,"projected_month_end":130}]`)
		assert.NotContains(t, resp.Data, "too early to project")
		assert.NotContains(t, resp.Data, "covers only accounts_projected")
	})

	t.Run("a run with no person behind it reads only its own account", func(t *testing.T) {
		for name, ctx := range map[string]core.NbToolContext{
			"system user":         spendForecastContext(t, security.GetSystemUserId(), false),
			"alert investigation": spendForecastContext(t, "user-1", true),
		} {
			resp, input := callSpendForecast(t, ctx, map[string]any{"scope": "all_accounts"}, `[]`)
			require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, name)
			assert.Equal(t, map[string]any{"account_id": map[string]any{"_eq": "acc-1"}}, input["where"], name)
			assert.Contains(t, resp.Data, "reads only its own account", name)
		}
	})

	t.Run("refuses all_accounts when the requesting user is unknown", func(t *testing.T) {
		resp, err := SpendForecastTool{}.Call(spendForecastContext(t, "", false), core.NBToolCallRequest{Arguments: map[string]any{"scope": "all_accounts"}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
		assert.Contains(t, resp.Data, "requesting user is unknown")
	})

	t.Run("an engine refusal comes back as an error the model can relay, never as zero", func(t *testing.T) {
		cleanup := startQueryStub(t, func(string, map[string]any) (int, string) {
			return http.StatusForbidden, `{"message":"permission denied for spend"}`
		})
		defer cleanup()
		resp, err := SpendForecastTool{}.Call(spendForecastContext(t, "user-1", false), core.NBToolCallRequest{Arguments: map[string]any{}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
		assert.Contains(t, resp.Data, "Spend permission")
	})

	t.Run("says when the engine cut the list", func(t *testing.T) {
		cleanup := startQueryStub(t, func(table string, _ map[string]any) (int, string) {
			if table == "accounts_list" {
				return http.StatusOK, finopsActiveAccountsStub
			}
			return http.StatusOK, `{"rows":[{"account_id":"acc-1","currency_type":"USD","mtd_spend":1}],"has_more":true}`
		})
		defer cleanup()
		resp, err := SpendForecastTool{}.Call(spendForecastContext(t, "user-1", false), core.NBToolCallRequest{Arguments: map[string]any{"scope": "all_accounts"}})
		require.NoError(t, err)
		assert.Contains(t, resp.Data, "is not complete")
	})

	t.Run("an empty result lists no accounts read and is not read as zero", func(t *testing.T) {
		resp, _ := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{}, `[]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status)
		assert.Contains(t, resp.Data, `"accounts_read":[]`)
		assert.Contains(t, resp.Data, "Do not read this as zero spend")
	})

	t.Run("refuses the old account_id input and points to target", func(t *testing.T) {
		resp, err := SpendForecastTool{}.Call(spendForecastContext(t, "user-1", false), core.NBToolCallRequest{Arguments: map[string]any{"account_id": "acc-2"}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
		assert.Contains(t, resp.Data, "target")
	})

	t.Run("a past month reads that month and projects nothing", func(t *testing.T) {
		resp, input := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{"scope": "all_accounts", "month": "2026-09"}, `[
			{"account_id":"acc-1","currency_type":"USD","data_through":"2026-09-30","mtd_spend":900,"lm_same_period_spend":800,
			 "lm_full_spend":800,"run_rate_daily":30,"projected_month_end":900}
		]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		where, _ := input["where"].(map[string]any)
		assert.Equal(t, map[string]any{"_eq": "2026-09"}, where["month"])

		var out spendForecastResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		assert.Equal(t, "2026-09", out.Month)
		assert.NotContains(t, out.Rows[0], "projected_month_end", "a closed month has nothing left to project")
		assert.NotContains(t, out.Rows[0], "run_rate_daily")
		require.Len(t, out.Totals, 1)
		assert.Nil(t, out.Totals[0].ProjectedMonthEnd)
		assert.Contains(t, out.Note, "2026-09, a closed month")
		assert.NotContains(t, out.Note, spendForecastPartialProjectionNote, "no projection caveat for a closed month")
	})

	t.Run("the current month reads as no month", func(t *testing.T) {
		_, input := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{"month": time.Now().UTC().Format("2006-01")}, `[]`)
		where, _ := input["where"].(map[string]any)
		assert.NotContains(t, where, "month")
	})

	t.Run("with_ytd adds year to date for every account and sums it per currency", func(t *testing.T) {
		resp, input := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{"scope": "all_accounts", "with_ytd": true}, `[
			{"account_id":"acc-1","currency_type":"USD","mtd_spend":100,"ytd_spend":1000.004},
			{"account_id":"acc-3","currency_type":"USD","mtd_spend":50,"ytd_spend":500}
		]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		assert.Contains(t, input["columns"], "ytd_spend")
		var out spendForecastResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		require.Len(t, out.Totals, 1)
		require.NotNil(t, out.Totals[0].YtdSpend)
		assert.Equal(t, 1500.0, *out.Totals[0].YtdSpend)
		assert.Equal(t, 1000.0, out.Rows[0]["ytd_spend"])
	})

	t.Run("refuses a month that is not YYYY-MM", func(t *testing.T) {
		resp, err := SpendForecastTool{}.Call(spendForecastContext(t, "user-1", false), core.NBToolCallRequest{Arguments: map[string]any{"month": "October"}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
		assert.Contains(t, resp.Data, "YYYY-MM")
	})

	t.Run("rejects an unknown scope", func(t *testing.T) {
		resp, err := SpendForecastTool{}.Call(spendForecastContext(t, "user-1", false), core.NBToolCallRequest{Arguments: map[string]any{"scope": "tenant"}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
	})
}

func TestSpendForecastAllAccountsReadsOnlyOwnAccountWhenCrossAccountIsOff(t *testing.T) {
	stubCrossAccount(t, false)
	resp, input := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{"scope": "all_accounts"}, `[]`)
	require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
	assert.Equal(t, map[string]any{"account_id": map[string]any{"_eq": "acc-1"}}, input["where"])
	assert.Contains(t, resp.Data, "Cross-account access is turned off")
}

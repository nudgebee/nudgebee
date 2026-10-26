package tools

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"testing"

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
		assert.Equal(t, "spend_windows_v2", table)
		gotInput = input
		return http.StatusOK, `{"rows":` + rows + `}`
	})
	defer cleanup()
	resp, err := SpendForecastTool{}.Call(ctx, core.NBToolCallRequest{Arguments: args})
	require.NoError(t, err)
	return resp, gotInput
}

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
	})

	t.Run("all_accounts sends no account filter, so the engine limits rows to what the user can read", func(t *testing.T) {
		resp, input := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{"scope": "all_accounts"}, `[
			{"account_id":"acc-1","currency_type":"USD","mtd_spend":100},
			{"account_id":"acc-2","currency_type":"INR","mtd_spend":9000}
		]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		assert.Empty(t, input["where"])
		assert.NotContains(t, input["columns"], "ytd_spend", "year to date across every account is the slow scan")

		var out spendForecastResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		assert.Equal(t, "all_accounts", out.Scope)
		assert.Len(t, out.AccountsRead, 2)
	})

	t.Run("by_service asks for the top five services of each account", func(t *testing.T) {
		resp, input := callSpendForecast(t, spendForecastContext(t, "user-1", false), map[string]any{"by_service": true},
			`[{"account_id":"acc-1","currency_type":"USD","resource_service_name":"AmazonEC2","service_rank":1,"share_of_account_pct":38.2}]`)
		require.Equal(t, core.NBToolResponseStatusSuccess, resp.Status, resp.Data)
		where := input["where"].(map[string]any)
		assert.Equal(t, map[string]any{"_lte": float64(5)}, where["service_rank"])
		assert.Contains(t, input["columns"], "resource_service_name")

		var out spendForecastResult
		require.NoError(t, json.Unmarshal([]byte(resp.Data), &out))
		assert.Equal(t, "service", out.Grain)
		assert.Equal(t, "AmazonEC2", out.Rows[0]["resource_service_name"])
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
		cleanup := startQueryStub(t, func(string, map[string]any) (int, string) {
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

	t.Run("rejects an unknown scope", func(t *testing.T) {
		resp, err := SpendForecastTool{}.Call(spendForecastContext(t, "user-1", false), core.NBToolCallRequest{Arguments: map[string]any{"scope": "tenant"}})
		require.NoError(t, err)
		assert.Equal(t, core.NBToolResponseStatusError, resp.Status)
	})
}

package api

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/services/common"
	"nudgebee/services/recommendation"
	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const executeRightsizingTenant = "22222222-2222-2222-2222-222222222222"

type queuedRightsizing struct {
	scan   recommendation.VerticalRightsizingScan
	policy recommendation.LookupFailurePolicy
}

// stubRightsizingQueue records what each trigger asks for and answers with outcome.
func stubRightsizingQueue(t *testing.T, outcome func(accountId string) error) *[]queuedRightsizing {
	t.Helper()
	queued := &[]queuedRightsizing{}
	previous := queueVerticalRightsizing
	t.Cleanup(func() { queueVerticalRightsizing = previous })
	queueVerticalRightsizing = func(_ *security.RequestContext, scan recommendation.VerticalRightsizingScan, policy recommendation.LookupFailurePolicy) error {
		*queued = append(*queued, queuedRightsizing{scan, policy})
		return outcome(scan.AccountId)
	}
	return queued
}

func expectTenantAccounts(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("cloud_accounts").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(miscGrantAccount))
}

func callExecuteRightsizing(input map[string]any) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/rpc/recommendation", nil)
	c.Request.Header.Set("x-tenant-id", executeRightsizingTenant)
	handleRecommendationAction(&ActionRequest{
		Action: ActionRequestAction{Name: "recommendations_execute_vertical_rightsizing"},
		Input:  input,
	}, c, nil, nil, slog.Default())
	return rec
}

// The workflow step has someone waiting on it, so a failed provider lookup is refused.
func TestHandleVerticalRightsizing_AsksToBeRefused(t *testing.T) {
	gin.SetMode(gin.TestMode)
	expectTenantAccounts(mockMetastore(t))
	queued := stubRightsizingQueue(t, func(string) error { return nil })

	rec := callExecuteRightsizing(map[string]any{
		"account_id": miscGrantAccount, "namespace": "shop", "resource_names": []any{"web"},
		"persist_recommendation": true, "batch_by_namespace": true,
	})

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Len(t, *queued, 1)
	assert.Equal(t, recommendation.RefuseOnLookupFailure, (*queued)[0].policy)
	assert.Equal(t, recommendation.VerticalRightsizingScan{
		AccountId:             miscGrantAccount,
		Namespace:             "shop",
		ResourceNames:         []string{"web"},
		PersistRecommendation: true,
		BatchByNamespace:      true,
	}, (*queued)[0].scan)
}

// runbook-server fails the step on anything but a 200, so a refusal has to arrive as one.
func TestHandleVerticalRightsizing_ResponseCarriesTheOutcome(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name    string
		outcome error
		code    int
		body    string
	}{
		{name: "queued", code: http.StatusOK, body: `"accepted"`},
		{name: "refused", outcome: common.ErrorBadRequest("no connected agent"), code: http.StatusBadRequest, body: "connected agent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			expectTenantAccounts(mockMetastore(t))
			stubRightsizingQueue(t, func(string) error { return tc.outcome })

			rec := callExecuteRightsizing(map[string]any{"account_id": miscGrantAccount, "namespace": "shop"})

			assert.Equal(t, tc.code, rec.Code, rec.Body.String())
			assert.Contains(t, rec.Body.String(), tc.body)
		})
	}
}

// Without a namespace the scan would cover the whole account, and the account id is
// compared with a uuid column.
func TestHandleVerticalRightsizing_RefusesABadRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := map[string]map[string]any{
		"no namespace":      {"account_id": miscGrantAccount},
		"malformed account": {"account_id": "not-a-uuid", "namespace": "shop"},
	}
	for name, input := range cases {
		t.Run(name, func(t *testing.T) {
			// A working context, so a request that got past validation would be
			// answered by the access check rather than by a missing database.
			expectTenantAccounts(mockMetastore(t))
			queued := stubRightsizingQueue(t, func(string) error { return nil })

			rec := callExecuteRightsizing(input)

			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Empty(t, *queued)
		})
	}
}

// Nobody reads the daily run's errors, so it scans through a failed provider lookup, and
// one account's failure must not cost the others their scan.
func TestTriggerVerticalRightsizing_ScansEveryAccountAndKeepsGoing(t *testing.T) {
	const first, second = "11111111-1111-1111-1111-111111111111", "33333333-3333-3333-3333-333333333333"
	mock := mockMetastore(t)
	mock.ExpectQuery("FROM cloud_accounts ca").WillReturnRows(sqlmock.NewRows([]string{"cloud_account_id", "tenant"}).
		AddRow(first, executeRightsizingTenant).AddRow(second, executeRightsizingTenant))
	queued := stubRightsizingQueue(t, func(accountId string) error {
		if accountId == first {
			return common.ErrorBadRequest("cognito")
		}
		return nil
	})
	limit := 5

	ctx := security.NewRequestContext(context.Background(), security.NewSecurityContextForSuperAdmin(), slog.Default(), nil, nil)
	err := triggerVerticalRightsizing(ctx, nil, "shop", true, true, &limit)

	require.NoError(t, err)
	require.Len(t, *queued, 2)
	assert.Equal(t, second, (*queued)[1].scan.AccountId)
	for _, call := range *queued {
		assert.Equal(t, recommendation.ScanOnLookupFailure, call.policy)
		assert.Equal(t, "shop", call.scan.Namespace)
		assert.True(t, call.scan.PersistRecommendation)
		assert.True(t, call.scan.BatchByNamespace)
		assert.Equal(t, &limit, call.scan.MaxRecommendations)
	}
}

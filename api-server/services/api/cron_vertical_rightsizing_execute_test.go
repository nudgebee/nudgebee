package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/services/config"
	"nudgebee/services/recommendation"
	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const executeRightsizingTenant = "22222222-2222-2222-2222-222222222222"

func stubRightsizingDecisions(t *testing.T, provider string, resolveErr, checkErr error) {
	t.Helper()
	previousResolve, previousCheck := resolveMetricsProvider, checkAccountRightsizing
	t.Cleanup(func() { resolveMetricsProvider, checkAccountRightsizing = previousResolve, previousCheck })
	resolveMetricsProvider = func(*security.RequestContext, string, string, string, string) (string, string, error) {
		return provider, "user", resolveErr
	}
	checkAccountRightsizing = func(*security.RequestContext, string, string) error { return checkErr }
}

// stubMlServer records the bodies ml-k8s-server receives.
func stubMlServer(t *testing.T) *[]map[string]any {
	t.Helper()
	bodies := &[]map[string]any{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		body := map[string]any{}
		assert.NoError(t, json.Unmarshal(raw, &body))
		*bodies = append(*bodies, body)
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	}))
	t.Cleanup(server.Close)
	previous := config.Config.MlServiceUrl
	config.Config.MlServiceUrl = server.URL
	t.Cleanup(func() { config.Config.MlServiceUrl = previous })
	return bodies
}

func expectTenantAccounts(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("cloud_accounts").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(miscGrantAccount))
}

func expectEligibleAccount(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("FROM cloud_accounts ca").WillReturnRows(
		sqlmock.NewRows([]string{"cloud_account_id", "tenant"}).AddRow(miscGrantAccount, executeRightsizingTenant))
	expectTenantAccounts(mock)
}

func executeRightsizingCtx(t *testing.T, mock sqlmock.Sqlmock) *security.RequestContext {
	t.Helper()
	expectTenantAccounts(mock)
	ctx := security.NewRequestContext(context.Background(), security.NewSecurityContextForTenantAdmin(executeRightsizingTenant), slog.Default(), nil, nil)
	require.NotNil(t, ctx.GetSecurityContext())
	return ctx
}

func TestExecuteVerticalRightsizing_NamesTheProviderAndCarriesNoCredentials(t *testing.T) {
	// Empty with no error is a cluster only its agent can serve: an agent with a working
	// Prometheus and no linked integration row resolves that way, and must still scan.
	for _, provider := range []string{"datadog", "ES", "prometheus", ""} {
		t.Run("provider "+provider, func(t *testing.T) {
			mock := mockMetastore(t)
			ctx := executeRightsizingCtx(t, mock)
			expectEligibleAccount(mock)
			stubRightsizingDecisions(t, provider, nil, nil)
			bodies := stubMlServer(t)

			err := executeVerticalRightsizing(ctx, recommendation.VerticalRightsizingExecuteRequest{
				AccountId:             miscGrantAccount,
				Namespace:             "shop",
				ResourceNames:         []string{"web"},
				PersistRecommendation: true,
				BatchByNamespace:      true,
			})

			require.NoError(t, err)
			require.Len(t, *bodies, 1)
			want := map[string]any{
				"account_id":             miscGrantAccount,
				"tenant_id":              executeRightsizingTenant,
				"namespace":              "shop",
				"resource_names":         []any{"web"},
				"persist_recommendation": true,
				"batch_by_namespace":     true,
			}
			if provider != "" {
				want["metrics_provider"] = provider
			}
			assert.Equal(t, want, (*bodies)[0])
		})
	}
}

// Each of these used to reach ml-k8s-server as a scan that could read nothing, and a
// persisted scan with no metrics replaces the account's recommendations.
func TestExecuteVerticalRightsizing_RefusesWhatItCannotScan(t *testing.T) {
	cases := []struct {
		name       string
		eligible   bool
		provider   string
		resolveErr error
		checkErr   error
		reason     string
	}{
		{name: "no connected agent", reason: "connected agent"},
		{name: "provider cannot be resolved", eligible: true, resolveErr: errors.New("none is marked as default"), reason: "none is marked as default"},
		{name: "elasticsearch refused", eligible: true, provider: "ES", checkErr: errors.New("cognito"), reason: "cognito"},
		{name: "datadog config unreadable", eligible: true, provider: "datadog", checkErr: errors.New("no datadog keys"), reason: "no datadog keys"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockMetastore(t)
			ctx := executeRightsizingCtx(t, mock)
			if tc.eligible {
				expectEligibleAccount(mock)
			} else {
				mock.ExpectQuery("FROM cloud_accounts ca").WillReturnRows(sqlmock.NewRows([]string{"cloud_account_id", "tenant"}))
			}
			stubRightsizingDecisions(t, tc.provider, tc.resolveErr, tc.checkErr)
			bodies := stubMlServer(t)

			err := executeVerticalRightsizing(ctx, recommendation.VerticalRightsizingExecuteRequest{AccountId: miscGrantAccount, Namespace: "shop"})

			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.reason)
			assert.Empty(t, *bodies, "nothing may reach ml-k8s-server")
		})
	}
}

// runbook-server fails the step on anything but a 200, so a refusal has to arrive as one.
func TestHandleVerticalRightsizing_ResponseCarriesTheOutcome(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name     string
		eligible bool
		code     int
		body     string
	}{
		{name: "queued", eligible: true, code: http.StatusOK, body: `"accepted"`},
		{name: "refused", code: http.StatusBadRequest, body: "connected agent"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockMetastore(t)
			expectTenantAccounts(mock)
			if tc.eligible {
				expectEligibleAccount(mock)
			} else {
				mock.ExpectQuery("FROM cloud_accounts ca").WillReturnRows(sqlmock.NewRows([]string{"cloud_account_id", "tenant"}))
			}
			stubRightsizingDecisions(t, "datadog", nil, nil)
			stubMlServer(t)

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/rpc/recommendation", nil)
			c.Request.Header.Set("x-tenant-id", executeRightsizingTenant)

			handleRecommendationAction(&ActionRequest{
				Action: ActionRequestAction{Name: "recommendations_execute_vertical_rightsizing"},
				Input:  map[string]any{"account_id": miscGrantAccount, "namespace": "shop"},
			}, c, nil, nil, slog.Default())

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
			bodies := stubMlServer(t)

			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/rpc/recommendation", nil)
			c.Request.Header.Set("x-tenant-id", executeRightsizingTenant)

			handleRecommendationAction(&ActionRequest{
				Action: ActionRequestAction{Name: "recommendations_execute_vertical_rightsizing"},
				Input:  input,
			}, c, nil, nil, slog.Default())

			assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			assert.Empty(t, *bodies)
		})
	}
}

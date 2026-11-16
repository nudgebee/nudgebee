package recommendation

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/observability"
	"nudgebee/services/security"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	rightsizingAccount = "11111111-1111-1111-1111-111111111111"
	rightsizingTenant  = "22222222-2222-2222-2222-222222222222"
)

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

// expectAccount is the active Kubernetes account and the read behind its tenant context.
func expectAccount(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`FROM cloud_accounts ca\s+WHERE`).WithArgs(rightsizingAccount).WillReturnRows(
		sqlmock.NewRows([]string{"cloud_account_id", "tenant"}).AddRow(rightsizingAccount, rightsizingTenant))
	mock.ExpectQuery("cloud_accounts").WillReturnRows(sqlmock.NewRows([]string{"id"}).AddRow(rightsizingAccount))
}

func expectEligibleAccount(mock sqlmock.Sqlmock) {
	expectAccount(mock)
	mock.ExpectQuery("INNER JOIN agent").WillReturnRows(
		sqlmock.NewRows([]string{"cloud_account_id", "tenant"}).AddRow(rightsizingAccount, rightsizingTenant))
}

func expectAccountWithoutAgent(mock sqlmock.Sqlmock) {
	expectAccount(mock)
	mock.ExpectQuery("INNER JOIN agent").WillReturnRows(sqlmock.NewRows([]string{"cloud_account_id", "tenant"}))
}

func expectNoAccount(mock sqlmock.Sqlmock) {
	mock.ExpectQuery(`FROM cloud_accounts ca\s+WHERE`).WillReturnRows(sqlmock.NewRows([]string{"cloud_account_id", "tenant"}))
}

func expectRightsizingK8sAccount(mock sqlmock.Sqlmock) {
	mock.ExpectQuery("FROM cloud_accounts WHERE id = \\$1").
		WithArgs(rightsizingAccount).
		WillReturnRows(sqlmock.NewRows([]string{"id", "tenant", "status", "account_type"}).
			AddRow(rightsizingAccount, rightsizingTenant, "active", "kubernetes"))
}

func rightsizingCtx() *security.RequestContext {
	return security.NewRequestContextForSuperAdmin(nil, nil, nil)
}

func TestQueueVerticalRightsizing_NamesTheProviderAndCarriesNoCredentials(t *testing.T) {
	// Empty with no error is a cluster only its agent can serve: an agent with a working
	// Prometheus and no linked integration row resolves that way, and must still scan.
	for _, provider := range []string{"datadog", "ES", "prometheus", ""} {
		for name, policy := range map[string]LookupFailurePolicy{"refuse": RefuseOnLookupFailure, "scan": ScanOnLookupFailure} {
			t.Run(name+" provider "+provider, func(t *testing.T) {
				mock := mockMetastore(t)
				expectEligibleAccount(mock)
				stubRightsizingDecisions(t, provider, nil, nil)
				bodies := stubMlServer(t)
				limit := 5

				err := QueueVerticalRightsizing(rightsizingCtx(), VerticalRightsizingScan{
					AccountId:             rightsizingAccount,
					Namespace:             "shop",
					ResourceNames:         []string{"web"},
					PersistRecommendation: true,
					BatchByNamespace:      true,
					MaxRecommendations:    &limit,
				}, policy)

				require.NoError(t, err)
				require.Len(t, *bodies, 1)
				want := map[string]any{
					"account_id":             rightsizingAccount,
					"tenant_id":              rightsizingTenant,
					"namespace":              "shop",
					"resource_names":         []any{"web"},
					"persist_recommendation": true,
					"batch_by_namespace":     true,
					"max_recommendations":    float64(5),
				}
				if provider != "" {
					want["metrics_provider"] = provider
				}
				assert.Equal(t, want, (*bodies)[0])
			})
		}
	}
}

// Each of these used to reach ml-k8s-server as a scan that could read nothing. None
// depends on who is asking, so the daily run and first connect are refused them too.
func TestQueueVerticalRightsizing_RefusesWhatItCannotScan(t *testing.T) {
	cases := []struct {
		name     string
		expect   func(sqlmock.Sqlmock)
		provider string
		checkErr error
		reason   string
	}{
		{name: "not an active kubernetes account", expect: expectNoAccount, reason: "not an active Kubernetes account"},
		{name: "no connected agent", expect: expectAccountWithoutAgent, provider: "prometheus", reason: "no connected agent"},
		// The provider's reason wins over the agent's: the account has no agent here, and
		// the agent query is never reached (it is not mocked).
		{name: "sciencelogic without an agent", expect: expectAccount, provider: "sciencelogic",
			checkErr: observability.ErrSL1NoContainerMetrics, reason: "no per-pod or per-container metrics"},
		{name: "elasticsearch refused", expect: expectAccount, provider: "ES", checkErr: errors.New("cognito"), reason: "cognito"},
		{name: "datadog config unreadable", expect: expectAccount, provider: "datadog", checkErr: errors.New("no datadog keys"), reason: "no datadog keys"},
	}
	for _, tc := range cases {
		for name, policy := range map[string]LookupFailurePolicy{"refuse": RefuseOnLookupFailure, "scan": ScanOnLookupFailure} {
			t.Run(tc.name+" "+name, func(t *testing.T) {
				mock := mockMetastore(t)
				tc.expect(mock)
				stubRightsizingDecisions(t, tc.provider, nil, tc.checkErr)
				bodies := stubMlServer(t)

				err := QueueVerticalRightsizing(rightsizingCtx(), VerticalRightsizingScan{AccountId: rightsizingAccount}, policy)

				var refusal common.Error
				require.ErrorAs(t, err, &refusal)
				assert.Equal(t, 400, refusal.Code)
				assert.Contains(t, err.Error(), tc.reason)
				assert.Empty(t, *bodies, "nothing may reach ml-k8s-server")
				assert.NoError(t, mock.ExpectationsWereMet())
			})
		}
	}
}

func TestQueueVerticalRightsizing_LookupFailure(t *testing.T) {
	lookupErr := errors.New("none is marked as default")

	t.Run("a trigger someone is waiting on is told why", func(t *testing.T) {
		mock := mockMetastore(t)
		expectAccount(mock)
		stubRightsizingDecisions(t, "", lookupErr, nil)
		bodies := stubMlServer(t)

		err := QueueVerticalRightsizing(rightsizingCtx(), VerticalRightsizingScan{AccountId: rightsizingAccount}, RefuseOnLookupFailure)

		var refusal common.Error
		require.ErrorAs(t, err, &refusal)
		assert.Equal(t, 400, refusal.Code)
		assert.Contains(t, err.Error(), "none is marked as default")
		assert.Empty(t, *bodies)
	})

	t.Run("an unattended trigger still scans, naming no provider", func(t *testing.T) {
		mock := mockMetastore(t)
		expectEligibleAccount(mock)
		stubRightsizingDecisions(t, "datadog", lookupErr, nil)
		bodies := stubMlServer(t)

		err := QueueVerticalRightsizing(rightsizingCtx(), VerticalRightsizingScan{AccountId: rightsizingAccount}, ScanOnLookupFailure)

		require.NoError(t, err)
		require.Len(t, *bodies, 1)
		assert.NotContains(t, (*bodies)[0], "metrics_provider")
	})
}

func TestQueueVerticalRightsizing_NoTenantContextQueuesNothing(t *testing.T) {
	mock := mockMetastore(t)
	mock.ExpectQuery("FROM cloud_accounts ca").WillReturnRows(
		sqlmock.NewRows([]string{"cloud_account_id", "tenant"}).AddRow(rightsizingAccount, rightsizingTenant))
	mock.ExpectQuery("cloud_accounts").WillReturnError(errors.New("connection refused"))
	stubRightsizingDecisions(t, "prometheus", nil, nil)
	bodies := stubMlServer(t)

	err := QueueVerticalRightsizing(rightsizingCtx(), VerticalRightsizingScan{AccountId: rightsizingAccount}, ScanOnLookupFailure)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "tenant context")
	assert.Empty(t, *bodies)
}

func TestCreateRecommendationJob_KrrScanQueuesThroughTheSharedPath(t *testing.T) {
	mock := mockMetastore(t)
	expectRightsizingK8sAccount(mock)
	expectEligibleAccount(mock)
	stubRightsizingDecisions(t, "prometheus", nil, nil)
	bodies := stubMlServer(t)

	_, err := CreateRecommendationJob(rightsizingCtx(), RecommendationJobCreateRequest{AccountId: rightsizingAccount, JobName: "krr_scan"})

	require.NoError(t, err)
	require.Len(t, *bodies, 1)
	assert.Equal(t, map[string]any{
		"account_id":             rightsizingAccount,
		"tenant_id":              rightsizingTenant,
		"persist_recommendation": true,
		"batch_by_namespace":     true,
		"metrics_provider":       "prometheus",
	}, (*bodies)[0])
}

// The Refresh button used to queue these and report success.
func TestCreateRecommendationJob_KrrScanRefuses(t *testing.T) {
	cases := []struct {
		name       string
		expect     func(sqlmock.Sqlmock)
		resolveErr error
		reason     string
	}{
		{name: "dead agent", expect: expectAccountWithoutAgent, reason: "no connected agent"},
		{name: "provider lookup failed", expect: expectAccount, resolveErr: errors.New("not reachable right now"), reason: "not reachable right now"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			mock := mockMetastore(t)
			expectRightsizingK8sAccount(mock)
			tc.expect(mock)
			stubRightsizingDecisions(t, "", tc.resolveErr, nil)
			bodies := stubMlServer(t)

			_, err := CreateRecommendationJob(rightsizingCtx(), RecommendationJobCreateRequest{AccountId: rightsizingAccount, JobName: "krr_scan"})

			var refusal common.Error
			require.ErrorAs(t, err, &refusal)
			assert.Equal(t, 400, refusal.Code)
			assert.Contains(t, err.Error(), tc.reason)
			assert.Empty(t, *bodies)
		})
	}
}

// First connect reaches rightsizing through krr_scan, but nobody reads its error and the
// once-ever marker is written regardless, so a refusal here would not be retried.
func TestTriggerInitialScans_RightsizingScansOnLookupFailure(t *testing.T) {
	mock := mockMetastore(t)
	mock.ExpectQuery("SELECT value FROM cloud_account_attrs").
		WithArgs(rightsizingAccount, initialScanMarkerName).
		WillReturnRows(sqlmock.NewRows([]string{"value"}))
	expectRightsizingK8sAccount(mock)
	expectRightsizingK8sAccount(mock)
	expectEligibleAccount(mock)
	mock.ExpectExec("cloud_account_attrs").WillReturnResult(sqlmock.NewResult(0, 1))
	stubRightsizingDecisions(t, "", errors.New("not reachable right now"), nil)
	bodies := stubMlServer(t)

	require.NoError(t, TriggerInitialScans(rightsizingCtx(), rightsizingAccount, rightsizingTenant))

	require.Len(t, *bodies, 1)
	assert.NotContains(t, (*bodies)[0], "metrics_provider")
	require.NoError(t, mock.ExpectationsWereMet())
}

// SL1 has no per-container series: a scan would read nothing and replace the
// account's recommendations, so it is refused with the reason.
func TestCheckRightsizingProvider_RefusesScienceLogic(t *testing.T) {
	err := checkRightsizingProvider(nil, "acct", "sciencelogic")
	require.ErrorIs(t, err, observability.ErrSL1NoContainerMetrics)
	assert.NoError(t, checkRightsizingProvider(nil, "acct", "prometheus"))
}

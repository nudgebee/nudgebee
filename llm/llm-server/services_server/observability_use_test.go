package services_server

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"nudgebee/llm/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// grantContext is a request context in tenant t (accounts acct-a, acct-b)
// whose principal holds only the given grants on acct-a.
func grantContext(t *testing.T, grants map[string]bool) *security.RequestContext {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"TenantId": "t", "UserId": "u", "AccountIds": []string{"acct-a", "acct-b"},
		"ScopedCustomPermissions": map[string]any{"acct-a": grants},
	})
	require.NoError(t, err)
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal(raw, &sc))
	return security.NewRequestContext(t.Context(), &sc, nil, nil, nil)
}

func stubProviderForUse(t *testing.T, provider ObservabilityProvider, err error) *int {
	t.Helper()
	calls := 0
	orig := resolveProviderForUse
	t.Cleanup(func() { resolveProviderForUse = orig })
	resolveProviderForUse = func(string, string, string, string) (ObservabilityProvider, error) {
		calls++
		return provider, err
	}
	return &calls
}

// A person with a built-in role on the account keeps the built-in path: no
// provider lookup and no grant check. A person whose access there comes from
// custom roles is checked like a bee.
func TestObservabilityUseIsCheckedOnlyInAGrantCheckedRun(t *testing.T) {
	calls := stubProviderForUse(t, ObservabilityProvider{Provider: "datadog", IntegrationSource: "user"}, nil)
	raw, err := json.Marshal(map[string]any{
		"TenantId": "t", "UserId": "u", "AccountIds": []string{"acct-a"},
		"Roles": []string{"account_admin"}, "ScopedEntityIds": map[string]any{"account_admin": []string{"acct-a"}},
	})
	require.NoError(t, err)
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal(raw, &sc))
	admin := security.NewRequestContext(t.Context(), &sc, nil, nil, nil)
	assert.NoError(t, checkObservabilityUse(*admin, "acct-a", "logs", "", ""))
	assert.Zero(t, *calls, "no lookup for a built-in role")

	person := grantContext(t, nil)
	err = checkObservabilityUse(*person, "acct-a", "logs", "", "")
	require.Error(t, err, "a person with no built-in role and no logs grant is refused")
	assert.Contains(t, err.Error(), "logs:Read")
}

// The same module services-server's query actions check: logs, metrics or
// traces Read on the account.
func TestObservabilityUseFromTheAgentsOwnBackendNeedsTheDataModule(t *testing.T) {
	stubProviderForUse(t, ObservabilityProvider{Provider: "loki", IntegrationSource: "agent"}, nil)
	bee := security.WithGrantScopedRun(grantContext(t, map[string]bool{"logs:Read": true}))
	assert.NoError(t, checkObservabilityUse(*bee, "acct-a", "logs", "", ""))
	err := checkObservabilityUse(*bee, "acct-b", "logs", "", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "logs:Read on account acct-b")
	err = checkObservabilityUse(*bee, "acct-a", "metrics", "", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "metrics:Read on account acct-a")

	k8sOnly := security.WithGrantScopedRun(grantContext(t, map[string]bool{"k8s:Read": true}))
	assert.ErrorContains(t, checkObservabilityUse(*k8sOnly, "acct-a", "logs", "", ""), "logs:Read", "a cluster grant is not a logs grant")
}

func TestObservabilityUseFromAnIntegrationNeedsItsTypesGrant(t *testing.T) {
	// A typed tool names its provider; the integration that answers decides.
	calls := stubProviderForUse(t, ObservabilityProvider{Provider: "signoz", IntegrationSource: "user"}, nil)
	bee := security.WithGrantScopedRun(grantContext(t, map[string]bool{"logs:Read": true, "traces:Read": true}))
	err := checkObservabilityUse(*bee, "acct-a", "logs", "signoz", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "integrations.signoz:Read on account acct-a")
	assert.Equal(t, 1, *calls)

	bee = security.WithGrantScopedRun(grantContext(t, map[string]bool{"logs:Read": true, "traces:Read": true, "integrations.signoz:Read": true}))
	assert.NoError(t, checkObservabilityUse(*bee, "acct-a", "logs", "signoz", ""))
	assert.ErrorContains(t, checkObservabilityUse(*security.WithGrantScopedRun(grantContext(t, map[string]bool{"integrations.signoz:Read": true})), "acct-a", "logs", "signoz", ""),
		"logs:Read", "an integration grant alone does not read logs")

	// A caller that already resolved the source is not asked again when the
	// holder has no entry-scoped grant at all to resolve an id for — bee's
	// grants here are account-scoped (integrations.signoz, not datadog), so
	// nothing could use an id even if one were fetched.
	*calls = 0
	err = checkObservabilityUse(*bee, "acct-a", "traces", "datadog", "user")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "integrations.datadog:Read")
	assert.Zero(t, *calls)
}

// A caller that already names provider+source is asked again when the holder
// carries an entry-scoped (per-integration) grant for that module on some
// entry — the id is needed to check it. Resolving to the one entry the grant
// names is what lets this succeed; failing to resolve, or resolving to a
// different entry, is refused like any other missing grant.
func TestObservabilityUseWithKnownSourceResolvesForAnEntryScopedGrant(t *testing.T) {
	const integrationId = "6f1c2a3e-0000-4000-8000-00000000da7a"
	calls := stubProviderForUse(t, ObservabilityProvider{Provider: "datadog", IntegrationSource: "user", IntegrationId: integrationId}, nil)
	raw, err := json.Marshal(map[string]any{
		"TenantId": "t", "UserId": "u", "AccountIds": []string{"acct-a"},
		"ScopedCustomPermissions":      map[string]any{"acct-a": map[string]bool{"traces:Read": true}},
		"ScopedIntegrationPermissions": map[string]any{integrationId: map[string]bool{"integrations.datadog:Read": true}},
	})
	require.NoError(t, err)
	var sc security.SecurityContext
	require.NoError(t, json.Unmarshal(raw, &sc))
	bee := security.WithGrantScopedRun(security.NewRequestContext(t.Context(), &sc, nil, nil, nil))

	assert.NoError(t, checkObservabilityUse(*bee, "acct-a", "traces", "datadog", "user"))
	assert.Equal(t, 1, *calls, "the id had to be resolved to check the entry-scoped grant")

	// A different entry's grant does not cover this one, even once resolved.
	stubProviderForUse(t, ObservabilityProvider{Provider: "datadog", IntegrationSource: "user", IntegrationId: "a-different-entry"}, nil)
	err = checkObservabilityUse(*bee, "acct-a", "traces", "datadog", "user")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "integrations.datadog:Read")
}

func TestObservabilityUseFromCloudMonitoringNeedsOnlyTheDataModule(t *testing.T) {
	stubProviderForUse(t, ObservabilityProvider{Provider: "gcp", IntegrationSource: "user"}, nil)
	bee := security.WithGrantScopedRun(grantContext(t, map[string]bool{"k8s:Read": true}))
	assert.ErrorContains(t, checkObservabilityUse(*bee, "acct-a", "traces", "", ""), "traces:Read on account acct-a")
	bee = security.WithGrantScopedRun(grantContext(t, map[string]bool{"traces:Read": true}))
	assert.NoError(t, checkObservabilityUse(*bee, "acct-a", "traces", "", ""), "no integration behind a cloud provider's monitoring")
}

func TestObservabilityUseIsRefusedWhenTheProviderCannotBeResolved(t *testing.T) {
	stubProviderForUse(t, ObservabilityProvider{}, errors.New("services-server down"))
	bee := security.WithGrantScopedRun(grantContext(t, map[string]bool{"k8s:Read": true}))
	err := checkObservabilityUse(*bee, "acct-a", "metrics", "", "")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not be resolved")
}

// Series and label names come from the same source as the data, and are held
// to the same grant.
func TestObservabilityMetadataIsHeldToTheSameGrant(t *testing.T) {
	stubProviderForUse(t, ObservabilityProvider{Provider: "datadog", IntegrationSource: "user"}, nil)
	bee := security.WithGrantScopedRun(grantContext(t, map[string]bool{"logs:Read": true, "metrics:Read": true, "traces:Read": true}))
	_, err := ListMetricsSeries(*bee, "acct-a", "datadog", "")
	assert.ErrorContains(t, err, "integrations.datadog:Read")
	_, err = ListMetricsSeriesLabels(*bee, "acct-a", "datadog", "up")
	assert.ErrorContains(t, err, "integrations.datadog:Read")
	_, err = ListMetricsSeriesLabelValues(*bee, "acct-a", "datadog", "pod")
	assert.ErrorContains(t, err, "integrations.datadog:Read")
	_, err = QueryLogLabels(*bee, "acct-a", ObservabilityProvider{Provider: "datadog", IntegrationSource: "user"})
	assert.ErrorContains(t, err, "integrations.datadog:Read")
	_, err = QueryTraceLabels(*bee, "acct-a", ObservabilityProvider{Provider: "datadog", IntegrationSource: "user"})
	assert.ErrorContains(t, err, "integrations.datadog:Read")
}

// Whether an account has a provider of a kind is read only from a successful
// answer: a refused request decodes to an empty provider, which must not read
// as "this account has no metrics tool".
func TestAccountHasObservabilityProvider(t *testing.T) {
	ctx := security.NewRequestContextForTenantAccountAdmin("tenant-1", "user-1", []string{"acc-1"})
	for _, tc := range []struct {
		status  int
		body    string
		want    bool
		wantErr bool
	}{
		{http.StatusOK, `{"provider":"prometheus","integration_source":"agent"}`, true, false},
		{http.StatusOK, `{"provider":"","available_providers":[]}`, false, false},
		{http.StatusBadRequest, `{"message":"choose a default metrics provider"}`, false, true},
		{http.StatusInternalServerError, `{"message":"boom"}`, false, true},
	} {
		forecastServer(t, tc.status, tc.body)
		has, err := AccountHasObservabilityProvider(*ctx, "acc-1", "metrics")
		assert.Equal(t, tc.wantErr, err != nil, "status %d", tc.status)
		assert.Equal(t, tc.want, has, "status %d", tc.status)
	}
}

package gcloud

import (
	"context"
	"errors"
	"maps"
	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/providers"
	"strings"
	"testing"

	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// storedAfterSync is the resource as a recommendation sync reads it back: the
// listing's outcome attached, then meta through the JSON the upsert stores.
func storedAfterSync(t *testing.T, resource providers.Resource, policies []*monitoringpb.AlertPolicy, listErr error) providers.Resource {
	t.Helper()
	ctx := providers.NewCloudProviderContext(context.Background())
	resource.Meta = maps.Clone(resource.Meta)
	resources := []providers.Resource{resource}
	attachListedAlertPolicies(ctx, resources, policies, listErr)

	metaJson, err := common.MarshalJson(resources[0].Meta)
	require.NoError(t, err)
	stored := resources[0]
	stored.Meta = map[string]any{}
	require.NoError(t, common.UnmarshalJson(metaJson, &stored.Meta))
	return stored
}

func TestIsAlarmMissingWithoutPolicyListingIsUnknown(t *testing.T) {
	template := providers.AlarmTemplate{}

	_, err := IsAlarmMissing(providers.Resource{Meta: map[string]any{}}, template, "")
	assert.ErrorIs(t, err, ErrAlertPoliciesUnknown)

	_, err = IsAlarmMissing(providers.Resource{Meta: map[string]any{"AlertPolicies": nil}}, template, "")
	assert.ErrorIs(t, err, ErrAlertPoliciesUnknown)

	missing, err := IsAlarmMissing(providers.Resource{Meta: map[string]any{"AlertPolicies": []any{}}}, template, "")
	require.NoError(t, err)
	assert.True(t, missing, "an empty listing means no alarm exists")
}

func TestAttachListedAlertPolicies(t *testing.T) {
	bucket := func() providers.Resource {
		return providers.Resource{Id: "orders", Name: "orders", Type: "storage.googleapis.com/Bucket", ServiceName: ServiceNameStorage}
	}
	otherResourcePolicy := &monitoringpb.AlertPolicy{Conditions: []*monitoringpb.AlertPolicy_Condition{{
		Condition: &monitoringpb.AlertPolicy_Condition_ConditionThreshold{ConditionThreshold: &monitoringpb.AlertPolicy_Condition_MetricThreshold{
			Filter: `resource.type="cloudsql_database" AND resource.labels.database_id="acme:other"`,
		}},
	}}}

	t.Run("a failed listing leaves the outcome unknown", func(t *testing.T) {
		stored := storedAfterSync(t, bucket(), nil, errors.New("listing failed"))
		assert.NotContains(t, stored.Meta, "AlertPolicies")
	})

	t.Run("a project with no policies is a listing, not an unknown", func(t *testing.T) {
		stored := storedAfterSync(t, bucket(), nil, nil)
		assert.Equal(t, []any{}, stored.Meta["AlertPolicies"])
	})

	t.Run("no policy for this resource is a listing, not an unknown", func(t *testing.T) {
		stored := storedAfterSync(t, bucket(), []*monitoringpb.AlertPolicy{otherResourcePolicy}, nil)
		assert.Equal(t, []any{}, stored.Meta["AlertPolicies"])
	})
}

// TestFailedPolicyListingLeavesAlarmFindingsAlone runs every service with an
// alarm-missing rule. A site that only logged the unknown would report nothing
// for the resource, which reads as "no longer applies" and archives its findings.
func TestFailedPolicyListingLeavesAlarmFindingsAlone(t *testing.T) {
	account := providers.Account{AccountNumber: "acme-project"}
	services := []struct {
		name     string
		service  gcloudService
		resource providers.Resource
	}{
		{"compute", &computeEngineService{}, providers.Resource{Id: "1234", Name: "web", Type: "instance", ServiceName: ServiceNameCompute, Region: "us-central1", Meta: map[string]any{"id": float64(1234)}}},
		{"gke", &gkeService{}, providers.Resource{Id: "main", Name: "main", Type: "cluster", ServiceName: ServiceNameGKE, Region: "us-central1", Meta: map[string]any{}}},
		{"sql", &cloudSQLService{}, providers.Resource{Id: "acme-project:orders-pg", Name: "orders-pg", Type: "instance", ServiceName: ServiceNameSQL, Region: "us-central1", Meta: map[string]any{}}},
		{"storage", &cloudStorageService{}, storageTestBucket("orders")},
		{"run", &cloudRunService{}, providers.Resource{Id: "orders", Name: "orders", Type: "service", ServiceName: ServiceNameRun, Region: "us-central1", Meta: map[string]any{}}},
		{"functions", &cloudFunctionsService{}, functionsTestResource("orders")},
		{"pubsub", &pubSubService{}, pubsubTestSubscription("orders-sub", "")},
		{"memorystore", &memorystoreService{}, memorystoreTestInstance("orders")},
		{"load balancing", &cloudLoadBalancingService{}, lbTestForwardingRule("web-rule", "https://www.googleapis.com/compute/v1/projects/acme-project/global/targetHttpsProxies/web-proxy")},
	}

	// The uptime rule reads checks and policies itself rather than from this listing.
	judgedFromListing := func(rule string) bool {
		return strings.HasSuffix(rule, "_alarm_missing") && rule != computeUptimeTemplateName
	}

	type finding struct{ rule, service, id, kind, region string }
	identity := func(r providers.Recommendation) finding {
		return finding{r.RuleName, r.ResourceServiceName, r.ResourceId, r.ResourceType, r.ResourceRegion}
	}

	for _, tt := range services {
		t.Run(tt.name, func(t *testing.T) {
			ctx := providers.NewCloudProviderContext(context.Background())
			delete(tt.resource.Meta, "AlertPolicies")

			listed, err := tt.service.GetRecommendations(ctx, account, providers.ListRecommendationsRequest{},
				[]providers.Resource{storedAfterSync(t, tt.resource, nil, nil)})
			require.NoError(t, err)
			var findings []finding
			for _, r := range listed {
				if !judgedFromListing(r.RuleName) {
					continue
				}
				assert.False(t, r.Unevaluated, "rule %s", r.RuleName)
				findings = append(findings, identity(r))
			}
			require.NotEmpty(t, findings, "the good sync must raise this service's alarm findings")

			failed, err := tt.service.GetRecommendations(ctx, account, providers.ListRecommendationsRequest{},
				[]providers.Resource{storedAfterSync(t, tt.resource, nil, errors.New("listing failed"))})
			require.NoError(t, err)
			var protected []finding
			for _, r := range failed {
				if !judgedFromListing(r.RuleName) {
					continue
				}
				assert.True(t, r.Unevaluated, "rule %s opened a finding on an unknown listing", r.RuleName)
				protected = append(protected, identity(r))
			}
			assert.ElementsMatch(t, findings, protected, "each finding must keep a placeholder under the identity its row is stored by")
		})
	}
}

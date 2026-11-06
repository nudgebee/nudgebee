package gcloud

import (
	"context"
	"encoding/json"
	"testing"

	monitoringpb "cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/encoding/protojson"

	"nudgebee/collector/cloud/providers"
)

func thresholdPolicy(filter string) *monitoringpb.AlertPolicy {
	return &monitoringpb.AlertPolicy{Conditions: []*monitoringpb.AlertPolicy_Condition{{
		Condition: &monitoringpb.AlertPolicy_Condition_ConditionThreshold{
			ConditionThreshold: &monitoringpb.AlertPolicy_Condition_MetricThreshold{Filter: filter},
		},
	}}}
}

// storedPolicies renders policies the way attachAlertPoliciesToResourcesWithCache
// stores them in resource meta.
func storedPolicies(t *testing.T, policies ...*monitoringpb.AlertPolicy) []interface{} {
	t.Helper()
	stored := make([]interface{}, 0, len(policies))
	for _, policy := range policies {
		raw, err := protojson.Marshal(policy)
		require.NoError(t, err)
		var asMap map[string]interface{}
		require.NoError(t, json.Unmarshal(raw, &asMap))
		stored = append(stored, asMap)
	}
	return stored
}

// isCovered runs a policy through both stages a real scan uses: attaching it
// to the resource, then checking it against the template.
func isCovered(t *testing.T, resource providers.Resource, template providers.AlarmTemplate, resourceFilter, policyFilter string) bool {
	t.Helper()
	policy := thresholdPolicy(policyFilter)
	if !policyMatchesResource(policy, &resource) {
		return false
	}
	resource.Meta = map[string]interface{}{"AlertPolicies": storedPolicies(t, policy)}
	missing, err := IsAlarmMissing(resource, template, resourceFilter)
	require.NoError(t, err)
	return !missing
}

// TestEveryTemplateRecognisesTheAlertItCreates feeds what Create Alarm builds
// for every template back through a scan, so the creator and the checker
// cannot drift apart.
func TestEveryTemplateRecognisesTheAlertItCreates(t *testing.T) {
	memorystorePath := "projects/acme-project/locations/us-central1/instances/orders-cache"
	cases := []struct {
		service   string
		resource  providers.Resource
		dimension providers.AlarmDimension
	}{
		{ServiceNameCompute, providers.Resource{Id: "1020227973377891447", Name: "web-1", Type: "compute.googleapis.com/Instance"}, providers.AlarmDimension{Name: "instance_id", Value: "1020227973377891447"}},
		{ServiceNameSQL, providers.Resource{Id: "acme-project:orders-db", Name: "orders-db", Type: "sqladmin.googleapis.com/Instance"}, providers.AlarmDimension{Name: "database_id", Value: "acme-project:orders-db"}},
		{ServiceNameRun, providers.Resource{Id: "payments-api", Name: "payments-api", Type: "run.googleapis.com/Service"}, providers.AlarmDimension{Name: "service_name", Value: "payments-api"}},
		{ServiceNameGKE, providers.Resource{Id: "main-cluster", Name: "main-cluster", Type: "container.googleapis.com/Cluster"}, providers.AlarmDimension{Name: "cluster_name", Value: "main-cluster"}},
		{ServiceNameGKE, providers.Resource{Id: "auto-cluster", Name: "auto-cluster", Type: "container.googleapis.com/Cluster/Autopilot"}, providers.AlarmDimension{Name: "cluster_name", Value: "auto-cluster"}},
		{ServiceNameStorage, providers.Resource{Id: "orders-bucket", Name: "orders-bucket", Type: "storage.googleapis.com/Bucket"}, providers.AlarmDimension{Name: "bucket_name", Value: "orders-bucket"}},
		{ServiceNameFunctions, providers.Resource{Id: "resize-images", Name: "resize-images", Type: "cloudfunctions.googleapis.com/Function"}, providers.AlarmDimension{Name: "function_name", Value: "resize-images"}},
		{ServiceNameCloudLoadBalancing, providers.Resource{Id: "acme-project/global/forwardingRules/web", Name: "web", Type: "forwarding-rule"}, providers.AlarmDimension{Name: "forwarding_rule_name", Value: "web"}},
		{ServiceNamePubSub, providers.Resource{Id: "projects/acme-project/subscriptions/orders-sub", Name: "orders-sub", Type: "pubsub.googleapis.com/Subscription"}, providers.AlarmDimension{Name: "subscription_id", Value: "orders-sub"}},
		{ServiceNameMemorystore, providers.Resource{Id: "orders-cache", Name: "orders-cache", Type: "memorystore", Meta: map[string]interface{}{"selfLink": memorystorePath}}, providers.AlarmDimension{Name: "instance_id", Value: memorystorePath}},
	}

	for _, tc := range cases {
		templates, err := LoadGCPAlarmTemplates(tc.service)
		require.NoError(t, err)
		require.NotEmpty(t, templates)

		for _, template := range templates {
			t.Run(tc.resource.Type+"/"+template.Name, func(t *testing.T) {
				// An uptime alert names a check, not the instance, and never
				// attaches to one; the scan reads it from the project's policies.
				if template.Name == computeUptimeTemplateName {
					check := instanceCheck(tc.resource.Id)
					condition, err := buildSimpleCondition(computeUptimeAlarmConfig(tc.resource, template, 1, check))
					require.NoError(t, err)
					coverage := computeUptimeCoverage{checks: []uptimeCheck{check}, policies: []*monitoringpb.AlertPolicy{
						thresholdPolicy(condition.GetConditionThreshold().GetFilter()),
					}}
					assert.True(t, coverage.alerted(check, template))
					return
				}

				condition, err := buildSimpleCondition(providers.AlarmCreationConfig{
					AlarmName:          template.Name,
					MetricName:         template.Configuration.MetricName,
					Namespace:          template.Configuration.Namespace,
					MetricTypeFilter:   template.Configuration.MetricTypeFilter,
					ResourceType:       template.Configuration.ResourceType,
					MetricLabelFilters: template.Configuration.MetricLabelFilters,
					Statistic:          template.Configuration.Statistic,
					Period:             300,
					EvaluationPeriods:  1,
					Dimensions:         []providers.AlarmDimension{tc.dimension},
				})
				require.NoError(t, err)

				resourceFilter := GetResourceFilterForService(tc.service, tc.dimension.Value)
				assert.True(t, isCovered(t, tc.resource, template, resourceFilter, condition.GetConditionThreshold().GetFilter()))
			})
		}
	}
}

func sqlDiskTemplate() providers.AlarmTemplate {
	return providers.AlarmTemplate{
		Name: "gcp_cloudsql_disk_utilization_alarm_missing",
		Configuration: providers.AlarmConfiguration{
			Namespace:        "cloudsql.googleapis.com",
			MetricName:       "DiskUtilization",
			MetricTypeFilter: "cloudsql.googleapis.com/database/disk/utilization",
			ResourceType:     "cloudsql_database",
		},
	}
}

func TestAlertCoverageForCloudSQLInstance(t *testing.T) {
	const metric = `metric.type="cloudsql.googleapis.com/database/disk/utilization"`
	const spacedMetric = `metric.type = "cloudsql.googleapis.com/database/disk/utilization"`
	const instance = `resource.labels.database_id="acme-project:orders-db"`
	const sqlType = `resource.type="cloudsql_database"`

	tests := []struct {
		name    string
		filter  string
		covered bool
	}{
		{"created by Nudgebee", sqlType + ` AND ` + metric + ` AND ` + instance, true},
		{"console form with spaces", `resource.type = "cloudsql_database" AND resource.labels.database_id = "acme-project:orders-db" AND ` + spacedMetric, true},
		{"metric first", metric + ` AND ` + instance + ` AND ` + sqlType, true},
		{"line breaks between terms", sqlType + "\n  AND " + metric + "\n  AND " + instance, true},
		{"singular label selector", sqlType + ` AND ` + metric + ` AND resource.label.database_id="acme-project:orders-db"`, true},
		{"quoted label key", sqlType + ` AND ` + metric + ` AND resource.label."database_id"="acme-project:orders-db"`, true},
		{"no resource type", metric + ` AND ` + instance, true},
		{"whole project", sqlType + ` AND ` + metric, true},

		{"replica's alert", sqlType + ` AND ` + metric + ` AND resource.labels.database_id="acme-project:orders-db-replica"`, false},
		{"another instance", sqlType + ` AND ` + metric + ` AND resource.labels.database_id="acme-project:billing-db"`, false},
		{"another metric", sqlType + ` AND metric.type="cloudsql.googleapis.com/database/cpu/utilization" AND ` + instance, false},
		{"longer metric name", sqlType + ` AND metric.type="cloudsql.googleapis.com/database/disk/utilization_total" AND ` + instance, false},
		{"excludes this instance", sqlType + ` AND ` + metric + ` AND resource.labels.database_id!="acme-project:orders-db"`, false},

		{"this instance, one metric label value", sqlType + ` AND ` + metric + ` AND ` + instance + ` AND metric.labels.state="used"`, false},
		{"this instance, one region", sqlType + ` AND ` + metric + ` AND ` + instance + ` AND resource.labels.region="us-central1"`, false},
		{"this instance, system label", sqlType + ` AND ` + metric + ` AND ` + instance + ` AND metadata.system_labels.name="orders-db"`, false},
		{"contradictory instances", sqlType + ` AND ` + metric + ` AND ` + instance + ` AND resource.labels.database_id="acme-project:billing-db"`, false},
		{"narrowed to one region", sqlType + ` AND ` + metric + ` AND resource.labels.region="us-central1"`, false},
		{"narrowed by system label", sqlType + ` AND ` + metric + ` AND metadata.system_labels.name="orders-db"`, false},
		{"narrowed by metric label", sqlType + ` AND ` + metric + ` AND metric.labels.state="used"`, false},

		{"OR", sqlType + ` AND ` + metric + ` AND ` + instance + ` OR resource.labels.region="us-central1"`, false},
		{"NOT", sqlType + ` AND ` + metric + ` AND NOT ` + instance, false},
		{"parentheses", `(` + sqlType + ` AND ` + metric + ` AND ` + instance + `)`, false},
		{"one_of", sqlType + ` AND ` + metric + ` AND resource.labels.database_id=one_of("acme-project:orders-db","acme-project:billing-db")`, false},
		{"starts_with", sqlType + ` AND ` + metric + ` AND resource.labels.database_id=starts_with("acme-project:orders")`, false},
		{"regex", sqlType + ` AND ` + metric + ` AND resource.labels.database_id=~"acme-project:.*"`, false},
		{"has-substring operator", sqlType + ` AND ` + metric + ` AND resource.labels.database_id:"orders-db"`, false},
		{"AND inside a value is not a separator", sqlType + ` AND metric.type="x AND ` + metric[len(`metric.type="`):] + ` AND ` + instance, false},
	}

	resource := providers.Resource{Id: "acme-project:orders-db", Name: "orders-db", Type: "sqladmin.googleapis.com/Instance"}
	resourceFilter := GetResourceFilterForService(ServiceNameSQL, resource.Id)
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.covered, isCovered(t, resource, sqlDiskTemplate(), resourceFilter, tt.filter))
		})
	}
}

// One VM's alert carries its identity in a metric label, so it says nothing
// about the other VMs in the project.
func TestAlertScopedToOneVMByMetricLabelDoesNotCoverOthers(t *testing.T) {
	template := providers.AlarmTemplate{Configuration: providers.AlarmConfiguration{
		Namespace:        "compute.googleapis.com",
		MetricName:       "CPUUtilization",
		MetricTypeFilter: "compute.googleapis.com/instance/cpu/utilization",
		ResourceType:     "gce_instance",
	}}
	resource := providers.Resource{Id: "1020227973377891447", Name: "web-2", Type: "compute.googleapis.com/Instance"}
	filter := `resource.type = "gce_instance" AND metric.type = "compute.googleapis.com/instance/cpu/utilization" AND metric.labels.instance_name = "web-1"`

	assert.False(t, isCovered(t, resource, template, GetResourceFilterForService(ServiceNameCompute, resource.Id), filter))
}

func TestPinnedMetricLabels(t *testing.T) {
	template := providers.AlarmTemplate{Configuration: providers.AlarmConfiguration{
		MetricTypeFilter:   "loadbalancing.googleapis.com/https/request_count",
		ResourceType:       "https_lb_rule",
		MetricLabelFilters: map[string]string{"response_code_class": "500"},
	}}
	negated := providers.AlarmTemplate{Configuration: providers.AlarmConfiguration{
		MetricTypeFilter:   "storage.googleapis.com/api/request_count",
		ResourceType:       "gcs_bucket",
		MetricLabelFilters: map[string]string{"response_code": "!OK"},
	}}
	const lb = `resource.type="https_lb_rule" AND metric.type="loadbalancing.googleapis.com/https/request_count"`
	const rule = ` AND resource.labels.forwarding_rule_name="web"`
	const bucket = `resource.type="gcs_bucket" AND metric.type="storage.googleapis.com/api/request_count" AND resource.labels.bucket_name="orders-bucket"`

	tests := []struct {
		name     string
		template providers.AlarmTemplate
		service  string
		id       string
		filter   string
		covered  bool
	}{
		{"exact number", template, ServiceNameCloudLoadBalancing, "web", lb + rule + ` AND metric.labels.response_code_class=500`, true},
		{"spaced number", template, ServiceNameCloudLoadBalancing, "web", lb + rule + ` AND metric.labels.response_code_class = 500`, true},
		{"quoted number", template, ServiceNameCloudLoadBalancing, "web", lb + rule + ` AND metric.labels.response_code_class="500"`, true},
		{"longer number", template, ServiceNameCloudLoadBalancing, "web", lb + rule + ` AND metric.labels.response_code_class=5000`, false},
		{"label absent", template, ServiceNameCloudLoadBalancing, "web", lb + rule, false},
		{"whole project with the pin", template, ServiceNameCloudLoadBalancing, "web", lb + ` AND metric.labels.response_code_class=500`, true},
		{"negated pin", negated, ServiceNameStorage, "orders-bucket", bucket + ` AND metric.labels.response_code!="OK"`, true},
		{"negated pin, spaced", negated, ServiceNameStorage, "orders-bucket", bucket + ` AND metric.labels.response_code != "OK"`, true},
		{"pin plus a narrower value", negated, ServiceNameStorage, "orders-bucket", bucket + ` AND metric.labels.response_code!="OK" AND metric.labels.response_code="NOT_FOUND"`, false},
		{"negation is not equality", negated, ServiceNameStorage, "orders-bucket", bucket + ` AND metric.labels.response_code="OK"`, false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resource := providers.Resource{Id: tt.id, Name: tt.id, Type: "forwarding-rule"}
			if tt.service == ServiceNameStorage {
				resource.Type = "storage.googleapis.com/Bucket"
			}
			assert.Equal(t, tt.covered, isCovered(t, resource, tt.template, GetResourceFilterForService(tt.service, tt.id), tt.filter))
		})
	}
}

// Instance ids overflow float64's exact integer range, so reading one back
// from decoded meta would point the check and the created alert at another id.
func TestComputeAlarmUsesExactInstanceID(t *testing.T) {
	const instanceID = "1020227973377891447"
	var decodedID float64
	require.NoError(t, json.Unmarshal([]byte(instanceID), &decodedID))

	resource := providers.Resource{
		Id:          instanceID,
		Name:        "web-1",
		Type:        "compute.googleapis.com/Instance",
		ServiceName: ServiceNameCompute,
		Meta:        map[string]interface{}{"id": decodedID, "machineType": "zones/us-central1-a/machineTypes/e2-medium"},
	}

	ctx := providers.NewCloudProviderContext(context.Background())
	recs, err := (&computeEngineService{}).GetRecommendations(ctx, providers.Account{AccountNumber: "acme-project"},
		providers.ListRecommendationsRequest{}, []providers.Resource{storedAfterSync(t, resource, nil, nil)})
	require.NoError(t, err)

	checked := 0
	for _, rec := range recs {
		config, ok := rec.Data["alarm_config"].(providers.AlarmCreationConfig)
		if !ok {
			continue
		}
		require.Len(t, config.Dimensions, 1)
		assert.Equal(t, instanceID, config.Dimensions[0].Value, rec.RuleName)
		checked++
	}
	assert.NotZero(t, checked)
}

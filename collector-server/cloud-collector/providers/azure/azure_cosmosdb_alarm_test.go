package azure

import (
	"context"
	"nudgebee/collector/cloud/providers"
	"testing"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/monitor/armmonitor"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	cosmosNamespace     = "Microsoft.DocumentDB/databaseAccounts"
	cosmosRURule        = "azure_cosmosdb_normalized_ru_consumption_alarm_missing"
	cosmosThrottleRule  = "azure_cosmosdb_throttled_requests_alarm_missing"
	cosmosAvailableRule = "azure_cosmosdb_service_availability_alarm_missing"
)

func cosmosAccountWithAlerts(alerts []AzureAlertInfo) providers.Resource {
	return cosmosAccount(alerts, []interface{}{})
}

// cosmosAccount builds an account whose Meta matches structToMap(armcosmos
// DatabaseAccountGetResults): capabilities is a list of {"name": ...}
func cosmosAccount(alerts []AzureAlertInfo, capabilities []interface{}) providers.Resource {
	meta := map[string]interface{}{
		"properties": map[string]interface{}{
			"enableAutomaticFailover": true,
			"capabilities":            capabilities,
			"locations": []interface{}{
				map[string]interface{}{"locationName": "East US"},
				map[string]interface{}{"locationName": "West US"},
			},
		},
	}
	if alerts != nil {
		meta["AlertDetails"] = alerts
	}
	return providers.Resource{
		Id:          "/subscriptions/sub-123/resourcegroups/rg/providers/microsoft.documentdb/databaseaccounts/orders-db",
		Name:        "orders-db",
		Type:        "databaseaccounts",
		Region:      "eastus",
		ServiceName: "microsoft.documentdb/databaseaccounts",
		Meta:        meta,
	}
}

func alarmRuleNames(recs []providers.Recommendation) map[string]providers.Recommendation {
	byRule := map[string]providers.Recommendation{}
	for _, rec := range recs {
		if _, ok := rec.Data["alarm_config"]; ok {
			byRule[rec.RuleName] = rec
		}
	}
	return byRule
}

func TestLoadAzureAlarmTemplates_CosmosDB(t *testing.T) {
	templates, err := LoadAzureAlarmTemplates("cosmosdb")
	require.NoError(t, err)

	names := map[string]providers.AlarmTemplate{}
	for _, tmpl := range templates {
		names[tmpl.Name] = tmpl
		assert.Equal(t, cosmosNamespace, tmpl.Configuration.Namespace, tmpl.Name)
		assert.NoError(t, ValidateAzureAlarmConfig(buildAzureAlarmConfig(cosmosAccountWithAlerts(nil), tmpl, tmpl.ThresholdRules.Default)), tmpl.Name)
	}
	assert.Len(t, names, 3)
	for _, rule := range []string{cosmosRURule, cosmosThrottleRule, cosmosAvailableRule} {
		assert.Contains(t, names, rule)
	}
	assert.Equal(t, map[string]string{"StatusCode": "429"}, names[cosmosThrottleRule].Configuration.MetricLabelFilters)
}

func TestCosmosDBService_GetRecommendations_Alarms(t *testing.T) {
	svc := &cosmosDBService{}
	ctx := providers.NewCloudProviderContext(context.Background())

	allCovered := []AzureAlertInfo{
		{MetricNamespace: cosmosNamespace, MetricName: "NormalizedRUConsumption", Enabled: true},
		{MetricNamespace: cosmosNamespace, MetricName: "TotalRequests", Enabled: true, Dimensions: map[string][]string{"StatusCode": {"429"}}},
		{MetricNamespace: cosmosNamespace, MetricName: "ServiceAvailability", Enabled: true},
	}

	tests := []struct {
		name          string
		alerts        []AzureAlertInfo
		expectedRules []string
	}{
		{
			name:          "account with no alerts gets all three",
			alerts:        nil,
			expectedRules: []string{cosmosRURule, cosmosThrottleRule, cosmosAvailableRule},
		},
		{
			name:          "account with all alerts gets none",
			alerts:        allCovered,
			expectedRules: nil,
		},
		{
			name: "unfiltered TotalRequests alert does not cover throttling",
			alerts: []AzureAlertInfo{
				allCovered[0],
				{MetricNamespace: cosmosNamespace, MetricName: "TotalRequests", Enabled: true},
				allCovered[2],
			},
			expectedRules: []string{cosmosThrottleRule},
		},
		{
			name: "TotalRequests alert on a different status code does not cover throttling",
			alerts: []AzureAlertInfo{
				allCovered[0],
				{MetricNamespace: cosmosNamespace, MetricName: "TotalRequests", Enabled: true, Dimensions: map[string][]string{"StatusCode": {"500"}}},
				allCovered[2],
			},
			expectedRules: []string{cosmosThrottleRule},
		},
		{
			name: "disabled alert does not count",
			alerts: []AzureAlertInfo{
				{MetricNamespace: cosmosNamespace, MetricName: "NormalizedRUConsumption", Enabled: false},
				allCovered[1],
				allCovered[2],
			},
			expectedRules: []string{cosmosRURule},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recs, err := svc.GetRecommendations(ctx, providers.Account{}, providers.ListRecommendationsRequest{}, []providers.Resource{cosmosAccountWithAlerts(tt.alerts)})
			require.NoError(t, err)

			byRule := alarmRuleNames(recs)
			assert.Len(t, byRule, len(tt.expectedRules))
			for _, rule := range tt.expectedRules {
				rec, ok := byRule[rule]
				require.True(t, ok, "expected %s", rule)
				assert.Equal(t, providers.RecommendationCategoryConfiguration, rec.CategoryName)
				assert.Equal(t, "/subscriptions/sub-123/resourcegroups/rg/providers/microsoft.documentdb/databaseaccounts/orders-db", rec.ResourceId)
			}
		})
	}
}

func TestCosmosDBService_GetRecommendations_ServerlessSkipsRUAlarm(t *testing.T) {
	svc := &cosmosDBService{}
	ctx := providers.NewCloudProviderContext(context.Background())

	tests := []struct {
		name         string
		capabilities []interface{}
		expectRU     bool
	}{
		{name: "provisioned account with no capabilities", capabilities: []interface{}{}, expectRU: true},
		{name: "provisioned account with other capabilities", capabilities: []interface{}{map[string]interface{}{"name": "EnableMongo"}}, expectRU: true},
		{name: "serverless account", capabilities: []interface{}{map[string]interface{}{"name": "EnableServerless"}}, expectRU: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recs, err := svc.GetRecommendations(ctx, providers.Account{}, providers.ListRecommendationsRequest{}, []providers.Resource{cosmosAccount(nil, tt.capabilities)})
			require.NoError(t, err)

			byRule := alarmRuleNames(recs)
			_, hasRU := byRule[cosmosRURule]
			assert.Equal(t, tt.expectRU, hasRU)
			// The other alerts apply to serverless accounts too
			assert.Contains(t, byRule, cosmosThrottleRule)
			assert.Contains(t, byRule, cosmosAvailableRule)
		})
	}
}

func TestCosmosDBService_GetRecommendations_ThrottleAlarmConfig(t *testing.T) {
	svc := &cosmosDBService{}
	ctx := providers.NewCloudProviderContext(context.Background())

	recs, err := svc.GetRecommendations(ctx, providers.Account{}, providers.ListRecommendationsRequest{}, []providers.Resource{cosmosAccountWithAlerts(nil)})
	require.NoError(t, err)

	rec, ok := alarmRuleNames(recs)[cosmosThrottleRule]
	require.True(t, ok)
	config, ok := rec.Data["alarm_config"].(providers.AlarmCreationConfig)
	require.True(t, ok)
	assert.Equal(t, "TotalRequests", config.MetricName)
	assert.Equal(t, "Count", config.Statistic)
	assert.Equal(t, 100.0, config.Threshold)
	assert.Equal(t, 3, config.EvaluationPeriods)
	assert.Equal(t, map[string]string{"StatusCode": "429"}, config.MetricLabelFilters)

	dims := buildAzureMetricDimensions(config.MetricLabelFilters)
	require.Len(t, dims, 1)
	assert.Equal(t, "StatusCode", *dims[0].Name)
	assert.Equal(t, "Include", *dims[0].Operator)
	require.Len(t, dims[0].Values, 1)
	assert.Equal(t, "429", *dims[0].Values[0])
}

func TestBuildAzureMetricDimensions(t *testing.T) {
	assert.Nil(t, buildAzureMetricDimensions(nil))

	dims := buildAzureMetricDimensions(map[string]string{"StatusCode": "429", "Region": "East US"})
	require.Len(t, dims, 2)
	// Sorted by name so the payload is stable
	assert.Equal(t, "Region", *dims[0].Name)
	assert.Equal(t, "StatusCode", *dims[1].Name)
}

func TestExtractMetricCriteriaFromAlert_Dimensions(t *testing.T) {
	odataType := armmonitor.OdatatypeMicrosoftAzureMonitorSingleResourceMultipleMetricCriteria
	alert := &armmonitor.MetricAlertResource{
		Properties: &armmonitor.MetricAlertProperties{
			Criteria: &armmonitor.MetricAlertSingleResourceMultipleMetricCriteria{
				ODataType: &odataType,
				AllOf: []*armmonitor.MetricCriteria{
					{
						Name:            to.Ptr("metric1"),
						MetricName:      to.Ptr("TotalRequests"),
						MetricNamespace: to.Ptr(cosmosNamespace),
						Dimensions: []*armmonitor.MetricDimension{
							{Name: to.Ptr("StatusCode"), Operator: to.Ptr("Include"), Values: []*string{to.Ptr("429"), to.Ptr("503")}},
							{Name: to.Ptr("Region"), Operator: to.Ptr("Exclude"), Values: []*string{to.Ptr("West US")}},
						},
					},
					{
						Name:            to.Ptr("metric2"),
						MetricName:      to.Ptr("ServerSideLatency"),
						MetricNamespace: to.Ptr(cosmosNamespace),
					},
				},
			},
		},
	}

	infos := extractMetricCriteriaFromAlert(alert)
	require.Len(t, infos, 2)
	assert.Equal(t, "TotalRequests", infos[0].metricName)
	assert.Equal(t, map[string][]string{"StatusCode": {"429", "503"}}, infos[0].dimensions)
	assert.Nil(t, infos[1].dimensions)
}

func TestDoesAzureAlertMatchTemplate_MapDimensions(t *testing.T) {
	template := providers.AlarmTemplate{
		Configuration: providers.AlarmConfiguration{
			Namespace:          cosmosNamespace,
			MetricName:         "TotalRequests",
			MetricLabelFilters: map[string]string{"StatusCode": "429"},
		},
	}

	matching := map[string]interface{}{
		"metric_namespace": "microsoft.documentdb/databaseaccounts",
		"metric_name":      "totalrequests",
		"enabled":          true,
		"dimensions":       map[string]interface{}{"statuscode": []interface{}{"429"}},
	}
	assert.True(t, doesAzureAlertMatchTemplate(matching, template))

	unfiltered := map[string]interface{}{
		"metric_namespace": cosmosNamespace,
		"metric_name":      "TotalRequests",
		"enabled":          true,
	}
	assert.False(t, doesAzureAlertMatchTemplate(unfiltered, template))
}

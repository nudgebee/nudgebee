package gcloud

import (
	"context"
	"errors"
	"testing"

	"cloud.google.com/go/compute/apiv1/computepb"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/genproto/googleapis/api/monitoredres"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/durationpb"

	"nudgebee/collector/cloud/providers"
)

const (
	uptimeMetric  = `metric.type="monitoring.googleapis.com/uptime_check/check_passed"`
	webVMID       = "1020227973377891447"
	webVMIP       = "203.0.113.10"
	uptimeCheckID = "web-check-a1b2"
)

func uptimeTemplate(t *testing.T) providers.AlarmTemplate {
	t.Helper()
	templates, err := LoadGCPAlarmTemplates(ServiceNameCompute)
	require.NoError(t, err)
	for _, template := range templates {
		if template.Name == computeUptimeTemplateName {
			return template
		}
	}
	require.Fail(t, "uptime template not loaded")
	return providers.AlarmTemplate{}
}

// computeVM stores an instance the way a scan does, so meta keys are real.
func computeVM(id, externalIP string, instance *computepb.Instance) providers.Resource {
	if externalIP != "" {
		instance.NetworkInterfaces = []*computepb.NetworkInterface{{
			AccessConfigs: []*computepb.AccessConfig{{NatIP: proto.String(externalIP)}},
		}}
	}
	return providers.Resource{
		Id:          id,
		Name:        "vm-" + id,
		Type:        "compute.googleapis.com/Instance",
		ServiceName: ServiceNameCompute,
		Meta:        structToMap(instance),
	}
}

func webVM() providers.Resource {
	return computeVM(webVMID, webVMIP, &computepb.Instance{})
}

func instanceCheck(instanceID string) uptimeCheck {
	return uptimeCheck{id: uptimeCheckID, resourceType: uptimeInstanceType, instanceID: instanceID, periodSeconds: 60}
}

func urlCheck(host string) uptimeCheck {
	return uptimeCheck{id: uptimeCheckID, resourceType: uptimeURLResourceType, host: host, periodSeconds: 60}
}

func scanUptime(t *testing.T, coverage computeUptimeCoverage, resources ...providers.Resource) []providers.Recommendation {
	t.Helper()
	ctx := providers.NewCloudProviderContext(context.Background())
	return computeUptimeRecommendations(ctx, providers.Account{AccountNumber: "acme-project"}, uptimeTemplate(t), resources,
		func() (computeUptimeCoverage, error) { return coverage, nil })
}

func TestUptimeCheckRecognisedForItsVM(t *testing.T) {
	policy := thresholdPolicy(uptimeMetric + ` AND metric.labels.check_id="` + uptimeCheckID + `"`)
	hostnamed := computeVM(webVMID, "", &computepb.Instance{Hostname: proto.String("web.acme.example")})

	tests := []struct {
		name  string
		vm    providers.Resource
		check uptimeCheck
	}{
		{"instance target", webVM(), instanceCheck(webVMID)},
		{"url target on the external ip", webVM(), urlCheck(webVMIP)},
		{"url target on the custom hostname", hostnamed, urlCheck("WEB.acme.example")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			coverage := computeUptimeCoverage{checks: []uptimeCheck{tc.check}, policies: []*monitoringpb.AlertPolicy{policy}}
			assert.Empty(t, scanUptime(t, coverage, tc.vm))
		})
	}
}

func TestUptimeCheckDoesNotCoverUnrelatedVMs(t *testing.T) {
	other := computeVM("99", "203.0.113.99", &computepb.Instance{})
	policy := thresholdPolicy(uptimeMetric + ` AND metric.labels.check_id="` + uptimeCheckID + `"`)

	tests := []struct {
		name  string
		check uptimeCheck
	}{
		{"instance target", instanceCheck(webVMID)},
		{"url target", urlCheck(webVMIP)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recs := scanUptime(t, computeUptimeCoverage{checks: []uptimeCheck{tc.check}, policies: []*monitoringpb.AlertPolicy{policy}}, webVM(), other)
			require.Len(t, recs, 1)
			assert.Equal(t, "99", recs[0].ResourceId)
			assert.NotContains(t, recs[0].Data, "alarm_config")
		})
	}
}

func TestUptimeCheckNeedsAnAlertOnThatCheck(t *testing.T) {
	check := `metric.labels.check_id="` + uptimeCheckID + `"`
	tests := []struct {
		name    string
		filter  string
		covered bool
	}{
		{"alert on this check", uptimeMetric + " AND " + check, true},
		{"console spelling", `metric.type = "monitoring.googleapis.com/uptime_check/check_passed" AND metric.label."check_id" = "` + uptimeCheckID + `" AND resource.type = "uptime_url"`, true},
		{"alert on every check", uptimeMetric, true},
		{"alert on another check", uptimeMetric + ` AND metric.labels.check_id="other-check"`, false},
		{"alert narrowed to one location", uptimeMetric + " AND " + check + ` AND metric.labels.checker_location="eur-belgium"`, false},
		{"unreadable alert", uptimeMetric + ` AND metric.labels.check_id=one_of("` + uptimeCheckID + `")`, false},
		{"alert on another metric", `metric.type="compute.googleapis.com/instance/uptime" AND ` + check, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			coverage := computeUptimeCoverage{checks: []uptimeCheck{instanceCheck(webVMID)}, policies: []*monitoringpb.AlertPolicy{thresholdPolicy(tc.filter)}}
			recs := scanUptime(t, coverage, webVM())
			if tc.covered {
				assert.Empty(t, recs)
				return
			}
			require.Len(t, recs, 1)
			assert.Contains(t, recs[0].Data, "alarm_config")
		})
	}
}

func TestVMWithoutAnUptimeCheck(t *testing.T) {
	gkeNode := computeVM("7", webVMIP, &computepb.Instance{})
	gkeNode.Tags = map[string][]string{gkeNodeLabel: {""}}

	t.Run("external vm is reported without Create Alarm", func(t *testing.T) {
		recs := scanUptime(t, computeUptimeCoverage{}, webVM())
		require.Len(t, recs, 1)
		assert.Equal(t, providers.RecommendationSeverityMedium, recs[0].Severity)
		assert.Equal(t, computeUptimeNoCheckMsg, recs[0].Data["reason"])
		assert.NotContains(t, recs[0].Data, "alarm_config")
	})
	t.Run("internal vm is not reported", func(t *testing.T) {
		assert.Empty(t, scanUptime(t, computeUptimeCoverage{}, computeVM("5", "", &computepb.Instance{})))
	})
	t.Run("gke node is not reported", func(t *testing.T) {
		assert.Empty(t, scanUptime(t, computeUptimeCoverage{}, gkeNode))
	})
	t.Run("a dns name is not resolved to a vm", func(t *testing.T) {
		recs := scanUptime(t, computeUptimeCoverage{checks: []uptimeCheck{urlCheck("www.acme.example")}}, webVM())
		require.Len(t, recs, 1)
		assert.NotContains(t, recs[0].Data, "alarm_config")
	})
}

func TestInternalVMWithACheckButNoAlertIsReported(t *testing.T) {
	internal := computeVM(webVMID, "", &computepb.Instance{})
	recs := scanUptime(t, computeUptimeCoverage{checks: []uptimeCheck{instanceCheck(webVMID)}}, internal)
	require.Len(t, recs, 1)
	assert.Contains(t, recs[0].Data, "alarm_config")
}

func TestUptimeRuleNotEvaluatedWhenChecksCannotBeRead(t *testing.T) {
	ctx := providers.NewCloudProviderContext(context.Background())
	bucket := providers.Resource{Id: "orders", ServiceName: ServiceNameStorage}

	recs := computeUptimeRecommendations(ctx, providers.Account{}, uptimeTemplate(t), []providers.Resource{webVM(), bucket},
		func() (computeUptimeCoverage, error) { return computeUptimeCoverage{}, errors.New("PermissionDenied") })

	require.Len(t, recs, 1)
	assert.True(t, recs[0].Unevaluated)
	assert.Equal(t, computeUptimeTemplateName, recs[0].RuleName)
	assert.Equal(t, webVMID, recs[0].ResourceId)
}

func TestUptimeCheckFromConfig(t *testing.T) {
	config := &monitoringpb.UptimeCheckConfig{
		Name:   "projects/acme-project/uptimeCheckConfigs/" + uptimeCheckID,
		Period: durationpb.New(300_000_000_000),
		Resource: &monitoringpb.UptimeCheckConfig_MonitoredResource{MonitoredResource: &monitoredres.MonitoredResource{
			Type:   uptimeURLResourceType,
			Labels: map[string]string{"host": webVMIP, "project_id": "acme-project"},
		}},
	}
	check, ok := uptimeCheckFromConfig(config)
	require.True(t, ok)
	assert.Equal(t, uptimeCheck{id: uptimeCheckID, resourceType: uptimeURLResourceType, host: webVMIP, periodSeconds: 300}, check)

	_, ok = uptimeCheckFromConfig(&monitoringpb.UptimeCheckConfig{
		Name:     "projects/acme-project/uptimeCheckConfigs/group-check",
		Resource: &monitoringpb.UptimeCheckConfig_ResourceGroup_{ResourceGroup: &monitoringpb.UptimeCheckConfig_ResourceGroup{GroupId: "1"}},
	})
	assert.False(t, ok)
}

func TestCreateAlarmBuildsAnUptimePolicyOnTheCheck(t *testing.T) {
	template := uptimeTemplate(t)
	check := urlCheck(webVMIP)
	check.periodSeconds = 300

	config := computeUptimeAlarmConfig(webVM(), template, 1, check)
	condition, err := buildSimpleCondition(config)
	require.NoError(t, err)

	threshold := condition.GetConditionThreshold()
	assert.Equal(t, `resource.type="uptime_url" AND metric.type="monitoring.googleapis.com/uptime_check/check_passed" AND metric.labels.check_id="`+uptimeCheckID+`"`, threshold.GetFilter())
	require.Len(t, threshold.GetAggregations(), 1)
	aggregation := threshold.GetAggregations()[0]
	assert.Equal(t, monitoringpb.Aggregation_ALIGN_NEXT_OLDER, aggregation.GetPerSeriesAligner())
	assert.Equal(t, monitoringpb.Aggregation_REDUCE_COUNT_FALSE, aggregation.GetCrossSeriesReducer())
	assert.Equal(t, []string{"resource.label.*"}, aggregation.GetGroupByFields())
	assert.EqualValues(t, 300, aggregation.GetAlignmentPeriod().GetSeconds())
	assert.Equal(t, monitoringpb.ComparisonType_COMPARISON_GT, convertComparisonOperator(config.ComparisonOperator))
}

func TestReducerStaysOffAlarmsThatDoNotAskForIt(t *testing.T) {
	condition, err := buildSimpleCondition(providers.AlarmCreationConfig{
		AlarmName: "cpu", MetricName: "CPU", MetricTypeFilter: "compute.googleapis.com/instance/cpu/utilization",
		ResourceType: "gce_instance", Statistic: "ALIGN_MEAN", Period: 60, EvaluationPeriods: 1,
	})
	require.NoError(t, err)
	aggregation := condition.GetConditionThreshold().GetAggregations()[0]
	assert.Equal(t, monitoringpb.Aggregation_REDUCE_NONE, aggregation.GetCrossSeriesReducer())
	assert.Empty(t, aggregation.GetGroupByFields())
}

func TestUnknownReducerIsRefused(t *testing.T) {
	_, err := buildSimpleCondition(providers.AlarmCreationConfig{
		AlarmName: "cpu", MetricName: "CPU", MetricTypeFilter: "compute.googleapis.com/instance/cpu/utilization",
		ResourceType: "gce_instance", CrossSeriesReducer: "REDUCE_NOPE", Period: 60, EvaluationPeriods: 1,
	})
	assert.Error(t, err)
}

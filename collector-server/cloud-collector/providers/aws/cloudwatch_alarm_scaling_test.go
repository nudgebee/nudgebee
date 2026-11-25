package aws

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"nudgebee/collector/cloud/providers"

	"github.com/aws/aws-sdk-go-v2/aws"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	ttAlarmName        = "TargetTracking-service/web-cluster/web-AlarmLow-229f987a-3c66-4cef-ace9-5e132eb68b08"
	ttAlarmDescription = "DO NOT EDIT OR DELETE. For TargetTrackingScaling policy arn:aws:autoscaling:us-east-1:111122223333:scalingPolicy:748bfc3b-28dd-42e1-a247-880d96afbcb5:resource/ecs/service/web-cluster/web:policyName/web-cpu."

	ebScaleDownName        = "awseb-e-2j4h7xisn3-stack-AWSEBCloudwatchAlarmLow-XE1NLSnPGi30"
	ebScaleDownDescription = "ElasticBeanstalk Default Scale Down alarm"
)

func TestIsAWSScalingAlarm(t *testing.T) {
	cases := []struct {
		name, alarm, description string
		want                     bool
	}{
		{"target-tracking scale-in alarm", ttAlarmName, ttAlarmDescription, true},
		{"target-tracking scale-out alarm", "TargetTracking-table/orders-ProvisionedCapacityHigh-0a1b", ttAlarmDescription, true},
		{"Beanstalk scale-down alarm", ebScaleDownName, ebScaleDownDescription, true},
		{"Beanstalk scale-up alarm", "awseb-e-2j4h7xisn3-stack-AWSEBCloudwatchAlarmHigh-1Q2W3E4R5T6Y", "ElasticBeanstalk Default Scale Up alarm", true},
		{"user alarm on a Beanstalk environment", "awseb-e-2j4h7xisn3-5xx-errors", "Too many 5xx", false},
		{"Beanstalk-like name, own description", "awseb-e-2j4h7xisn3-stack-AWSEBCloudwatchAlarmLow-X", "low traffic", false},
		{"user alarm named like one, own description", "TargetTracking-my-cpu-alarm", "CPU too high", false},
		{"user alarm named like one, no description", "TargetTracking-my-cpu-alarm", "", false},
		{"description copied onto an ordinary alarm", "web-cpu-high", ttAlarmDescription, false},
		{"ordinary alarm", "web-cpu-high", "CPU above 80%", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, isAWSScalingAlarm(c.alarm, c.description))
		})
	}
}

func ecsCPUAlarm(name, description string) cwtypes.MetricAlarm {
	return cwtypes.MetricAlarm{
		AlarmName:        aws.String(name),
		AlarmArn:         aws.String("arn:aws:cloudwatch:us-east-1:111122223333:alarm:" + name),
		AlarmDescription: aws.String(description),
		StateValue:       cwtypes.StateValueAlarm,
		StateReason:      aws.String("Threshold Crossed: 15 datapoints were less than the threshold (54.0)."),
		Namespace:        aws.String("AWS/ECS"),
		MetricName:       aws.String("CPUUtilization"),
		Statistic:        cwtypes.StatisticAverage,
		Threshold:        aws.Float64(54),
		Dimensions: []cwtypes.Dimension{
			{Name: aws.String("ClusterName"), Value: aws.String("web-cluster")},
			{Name: aws.String("ServiceName"), Value: aws.String("web")},
		},
	}
}

// The poll stores an AWS scaling alarm as INFO and record-only, so the event
// service neither enriches (fetches logs for) nor investigates it.
func TestMetricAlarmEvent_AWSScalingAlarm(t *testing.T) {
	ctx := providers.NewCloudProviderContext(context.Background())
	account := providers.Account{AccountNumber: "111122223333"}

	t.Run("target-tracking alarm is INFO and record-only", func(t *testing.T) {
		event := metricAlarmEvent(ctx, ecsCPUAlarm(ttAlarmName, ttAlarmDescription), nil, account, "us-east-1", MetricFilterCache{})
		assert.Equal(t, providers.EventSeverityInfo, event.EventSeverity)
		assert.Equal(t, "true", event.Labels[providers.RecordOnlyLabel])
		assert.Equal(t, "web-cluster/web", event.ResourceId, "still filed under the service it scales")
	})

	t.Run("Beanstalk scale-down alarm is INFO and record-only", func(t *testing.T) {
		alarm := ecsCPUAlarm(ebScaleDownName, ebScaleDownDescription)
		alarm.Namespace = aws.String("AWS/EC2")
		alarm.Dimensions = []cwtypes.Dimension{{Name: aws.String("AutoScalingGroupName"), Value: aws.String("awseb-e-2j4h7xisn3-stack-AWSEBAutoScalingGroup-ABC")}}
		event := metricAlarmEvent(ctx, alarm, nil, account, "us-east-1", MetricFilterCache{})
		assert.Equal(t, providers.EventSeverityInfo, event.EventSeverity)
		assert.Equal(t, "true", event.Labels[providers.RecordOnlyLabel])
	})

	t.Run("ordinary alarm is unchanged", func(t *testing.T) {
		event := metricAlarmEvent(ctx, ecsCPUAlarm("web-cpu-high", "CPU above 80%"), nil, account, "us-east-1", MetricFilterCache{})
		assert.Equal(t, providers.EventSeverityHigh, event.EventSeverity)
		assert.NotContains(t, event.Labels, providers.RecordOnlyLabel)
	})
}

// The push path reads the description from the state-change notification, so a
// pushed AWS scaling alarm is recognised the same way as a polled one.
func TestExtractCloudWatchAlarmInfoFromEB_Description(t *testing.T) {
	detail := map[string]any{
		"alarmName": ttAlarmName,
		"alarmArn":  "arn:aws:cloudwatch:us-east-1:111122223333:alarm:" + ttAlarmName,
		"state":     map[string]any{"value": "ALARM", "timestamp": "2026-11-20T11:50:14.000+0000"},
		"configuration": map[string]any{
			"description": ttAlarmDescription,
			"metrics": []any{map[string]any{"id": "m1", "metricStat": map[string]any{
				"stat": "Average", "period": 60,
				"metric": map[string]any{"namespace": "AWS/ECS", "name": "CPUUtilization", "dimensions": map[string]any{"ClusterName": "web-cluster", "ServiceName": "web"}},
			}}},
		},
	}
	raw, err := json.Marshal(detail)
	require.NoError(t, err)

	info, ok := extractCloudWatchAlarmInfoFromEB(EventBridgeEvent{
		DetailType: "CloudWatch Alarm State Change", Source: "aws.cloudwatch",
		Account: "111122223333", Region: "us-east-1", Detail: raw,
	})
	require.True(t, ok)
	assert.Equal(t, ttAlarmDescription, info.AlarmDescription)

	enrichment := EnrichCloudWatchAlarm(context.Background(), info, false, nil, nil)
	assert.True(t, enrichment.ScalingAlarm)
	assert.Equal(t, "true", enrichment.Labels[providers.RecordOnlyLabel])
}

// A pushed AWS scaling alarm goes through the whole EventBridge processor
// and is stored as the poll stores it: INFO and record-only.
func TestPushedAlarm_AWSScalingAlarm(t *testing.T) {
	seedAccountTenantForTest(t)
	rules, err := GetEventRules("")
	require.NoError(t, err)

	withDescription := func(body, description string) string {
		return strings.Replace(body, `"configuration": {`, fmt.Sprintf(`"configuration": {"description": %q, `, description), 1)
	}
	cases := []struct {
		name         string
		body         string
		wantSeverity providers.EventSeverity
		wantLabel    bool
	}{
		{"target-tracking alarm",
			withDescription(alarmSample(ttAlarmName, "ALARM", "AWS/ECS", "CPUUtilization", `"ClusterName": "web-cluster", "ServiceName": "web"`), ttAlarmDescription),
			providers.EventSeverityInfo, true},
		{"Beanstalk scale-down alarm",
			withDescription(alarmSample(ebScaleDownName, "ALARM", "AWS/EC2", "NetworkOut", `"AutoScalingGroupName": "awseb-e-2j4h7xisn3-stack-AWSEBAutoScalingGroup-ABC"`), ebScaleDownDescription),
			providers.EventSeverityInfo, true},
		{"ordinary alarm",
			withDescription(alarmSample("web-cpu-high", "ALARM", "AWS/ECS", "CPUUtilization", `"ClusterName": "web-cluster", "ServiceName": "web"`), "CPU above 80%"),
			"", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			processor := NewTemplatedEventBridgeProcessor(rules, &dummyAwsProvider{})
			pCtx := providers.NewCloudProviderContext(context.Background())
			ev, _, err := processSQSMessageBodyForEventBridgeEvent(pCtx, tc.body, processor, &dummyProcessedEventHandler{})
			require.NoError(t, err)
			require.NotEmpty(t, ev.EventId, "no emitting rule matched")
			if tc.wantLabel {
				assert.Equal(t, tc.wantSeverity, ev.EventSeverity)
				assert.Equal(t, "true", ev.Labels[providers.RecordOnlyLabel])
			} else {
				assert.NotEqual(t, providers.EventSeverityInfo, ev.EventSeverity, "the rule's own severity is kept")
				assert.NotContains(t, ev.Labels, providers.RecordOnlyLabel)
			}
		})
	}
}

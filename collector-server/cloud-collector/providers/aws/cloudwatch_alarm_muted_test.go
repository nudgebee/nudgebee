package aws

import (
	"context"
	"errors"
	"testing"
	"time"

	"nudgebee/collector/cloud/config"
	"nudgebee/collector/cloud/providers"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	cwtypes "github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func withSkipMutedAlarms(t *testing.T, on bool) {
	prev := config.Config.CloudCollectorSkipMutedAlarms
	config.Config.CloudCollectorSkipMutedAlarms = on
	t.Cleanup(func() { config.Config.CloudCollectorSkipMutedAlarms = prev })
}

func TestAlarmMuted(t *testing.T) {
	withSkipMutedAlarms(t, true)
	assert.True(t, alarmMuted(aws.Bool(false)))
	assert.False(t, alarmMuted(aws.Bool(true)))
	assert.False(t, alarmMuted(nil), "an alarm that does not say is not muted")

	withSkipMutedAlarms(t, false)
	assert.False(t, alarmMuted(aws.Bool(false)), "off: muted alarms are stored as before")
}

// A muted alarm in ALARM gets no event, but stays in the snapshot of what is
// on, so a firing stored before it was muted is not ended as cleared.
func TestListCloudwatchAlarmEvents_SkipsMutedAlarms(t *testing.T) {
	withSkipMutedAlarms(t, true)
	since := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	client := &fakeDescribeAlarms{
		errAt: -1,
		pages: []*cloudwatch.DescribeAlarmsOutput{{
			MetricAlarms: []cwtypes.MetricAlarm{
				{AlarmName: aws.String("web-cpu-high"), AlarmArn: alarmArn("web-cpu-high"), ActionsEnabled: aws.Bool(true),
					Namespace: aws.String("AWS/EC2"), MetricName: aws.String("CPUUtilization"),
					StateValue: cwtypes.StateValueAlarm, StateTransitionedTimestamp: &since},
				{AlarmName: aws.String("web-reboot"), AlarmArn: alarmArn("web-reboot"), ActionsEnabled: aws.Bool(false),
					Namespace: aws.String("AWS/EC2"), MetricName: aws.String("StatusCheckFailed"),
					StateValue: cwtypes.StateValueAlarm, StateTransitionedTimestamp: &since},
			},
		}},
	}

	resp, err := listCloudwatchAlarmEvents(providers.NewCloudProviderContext(context.Background()), client, nil,
		providers.Account{AccountNumber: "123456789012"}, AlarmsFilter{Status: AlarmStatusAlarm, Region: "us-east-1"}, "us-east-1")
	require.NoError(t, err)

	names := []string{}
	for _, ev := range resp.Items {
		names = append(names, ev.EventName)
	}
	assert.Equal(t, []string{"web-cpu-high"}, names)
	require.NotNil(t, resp.Ongoing)
	assert.Contains(t, resp.Ongoing.Since, "us-east-1/123456789012/web-reboot")
}

// A listing of every state feeds the resource inventory (AlarmDetails), where a
// muted alarm still exists: it keeps its event there.
func TestListCloudwatchAlarmEvents_AllStatesKeepsMutedAlarms(t *testing.T) {
	withSkipMutedAlarms(t, true)
	client := &fakeDescribeAlarms{
		errAt: -1,
		pages: []*cloudwatch.DescribeAlarmsOutput{{
			MetricAlarms: []cwtypes.MetricAlarm{
				{AlarmName: aws.String("db-reboot"), AlarmArn: alarmArn("db-reboot"), ActionsEnabled: aws.Bool(false),
					Namespace: aws.String("AWS/RDS"), MetricName: aws.String("CPUUtilization"), StateValue: cwtypes.StateValueOk},
			},
		}},
	}

	resp, err := listCloudwatchAlarmEvents(providers.NewCloudProviderContext(context.Background()), client, nil,
		providers.Account{AccountNumber: "123456789012"}, AlarmsFilter{Region: "us-east-1"}, "us-east-1")
	require.NoError(t, err)
	require.Len(t, resp.Items, 1)
	assert.Equal(t, "db-reboot", resp.Items[0].EventName)
}

type fakeDescribeOneAlarm struct {
	alarms     []cwtypes.MetricAlarm
	composites []cwtypes.CompositeAlarm
	err        error
	names      []string
}

func (f *fakeDescribeOneAlarm) DescribeAlarms(_ context.Context, in *cloudwatch.DescribeAlarmsInput, _ ...func(*cloudwatch.Options)) (*cloudwatch.DescribeAlarmsOutput, error) {
	f.names = in.AlarmNames
	if f.err != nil {
		return nil, f.err
	}
	return &cloudwatch.DescribeAlarmsOutput{MetricAlarms: f.alarms, CompositeAlarms: f.composites}, nil
}

func TestPushedAlarmMuted(t *testing.T) {
	withSkipMutedAlarms(t, true)
	ctx := context.Background()

	muted := &fakeDescribeOneAlarm{alarms: []cwtypes.MetricAlarm{{AlarmName: aws.String("web-reboot"), ActionsEnabled: aws.Bool(false)}}}
	got, err := pushedAlarmMuted(ctx, muted, "web-reboot")
	require.NoError(t, err)
	assert.True(t, got)
	assert.Equal(t, []string{"web-reboot"}, muted.names)

	enabled := &fakeDescribeOneAlarm{alarms: []cwtypes.MetricAlarm{{AlarmName: aws.String("web-cpu-high"), ActionsEnabled: aws.Bool(true)}}}
	got, err = pushedAlarmMuted(ctx, enabled, "web-cpu-high")
	require.NoError(t, err)
	assert.False(t, got)

	composite := &fakeDescribeOneAlarm{composites: []cwtypes.CompositeAlarm{{AlarmName: aws.String("web-degraded"), ActionsEnabled: aws.Bool(false)}}}
	got, err = pushedAlarmMuted(ctx, composite, "web-degraded")
	require.NoError(t, err)
	assert.True(t, got, "a muted composite alarm is muted too")

	gone := &fakeDescribeOneAlarm{}
	got, err = pushedAlarmMuted(ctx, gone, "deleted-alarm")
	require.NoError(t, err)
	assert.False(t, got, "an alarm that cannot be found is not muted")

	failing := &fakeDescribeOneAlarm{err: errors.New("throttled")}
	got, err = pushedAlarmMuted(ctx, failing, "web-reboot")
	require.Error(t, err)
	assert.False(t, got, "a failed read stores the firing")

	withSkipMutedAlarms(t, false)
	untouched := &fakeDescribeOneAlarm{alarms: muted.alarms}
	got, err = pushedAlarmMuted(ctx, untouched, "web-reboot")
	require.NoError(t, err)
	assert.False(t, got)
	assert.Nil(t, untouched.names, "off: AWS is not called")
}

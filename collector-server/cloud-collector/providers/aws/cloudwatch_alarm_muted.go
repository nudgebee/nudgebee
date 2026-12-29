package aws

import (
	"context"
	"time"

	"nudgebee/collector/cloud/config"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
)

// A customer mutes a CloudWatch alarm by disabling its actions
// (ActionsEnabled=false), for example reboot alarms during a patch window. The
// alarm still changes state and EventBridge still delivers the change, but the
// customer has said no one should act on it, so its firings are not stored:
// storing them opened incidents, ran investigations and advised adding the
// suppression the customer already had (#46816).
//
// A firing stored before the alarm was muted is left as it is: the poll keeps
// listing the alarm as on (see listCloudwatchAlarmEvents), so the row is
// neither ended nor duplicated. A firing that begins after the alarm is
// unmuted is stored as usual.

// alarmMuted reports whether a firing of an alarm with this ActionsEnabled
// value is dropped. An alarm that does not say is not muted.
func alarmMuted(actionsEnabled *bool) bool {
	return config.Config.CloudCollectorSkipMutedAlarms && actionsEnabled != nil && !*actionsEnabled
}

// pushedAlarmMutedTimeout bounds the lookup a pushed alarm firing waits on.
const pushedAlarmMutedTimeout = 5 * time.Second

// pushedAlarmMuted reports whether the alarm a push names is muted. The
// EventBridge state change does not carry ActionsEnabled, so the alarm is read
// once. Any failure to read it counts as not muted: the firing is stored, as it
// was before alarms could be muted here.
func pushedAlarmMuted(ctx context.Context, client cloudwatch.DescribeAlarmsAPIClient, alarmName string) (bool, error) {
	if !config.Config.CloudCollectorSkipMutedAlarms || alarmName == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, pushedAlarmMutedTimeout)
	defer cancel()
	out, err := client.DescribeAlarms(ctx, &cloudwatch.DescribeAlarmsInput{
		AlarmNames: []string{alarmName},
		AlarmTypes: []types.AlarmType{types.AlarmTypeMetricAlarm, types.AlarmTypeCompositeAlarm},
		MaxRecords: aws.Int32(1),
	})
	if err != nil {
		return false, err
	}
	for _, alarm := range out.MetricAlarms {
		if aws.ToString(alarm.AlarmName) == alarmName {
			return alarmMuted(alarm.ActionsEnabled), nil
		}
	}
	for _, alarm := range out.CompositeAlarms {
		if aws.ToString(alarm.AlarmName) == alarmName {
			return alarmMuted(alarm.ActionsEnabled), nil
		}
	}
	return false, nil
}

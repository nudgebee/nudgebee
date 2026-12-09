package aws

import "strings"

// Some alarms exist only to drive auto scaling, and AWS creates them itself.
// Their only action is a scaling policy, and the scale-in alarm stays in ALARM
// for as long as the resource sits at its minimum capacity, so neither is a
// condition anyone has to act on. Users cannot create or rename them: AWS sets
// both the name and the description.
//
//   - Target-tracking scaling policies (ECS, EC2 Auto Scaling, DynamoDB, Aurora
//     replicas, Spot Fleet, ...): TargetTracking-<resource>-AlarmHigh|AlarmLow-<uuid>,
//     "DO NOT EDIT OR DELETE. For TargetTrackingScaling policy ...".
//   - Elastic Beanstalk environment scaling triggers:
//     awseb-<env>-stack-AWSEBCloudwatchAlarmHigh|AlarmLow-<suffix>,
//     "ElasticBeanstalk Default Scale Up alarm" / "... Scale Down alarm".
const (
	targetTrackingAlarmNamePrefix        = "TargetTracking-"
	targetTrackingAlarmDescriptionPrefix = "DO NOT EDIT OR DELETE. For TargetTrackingScaling policy "

	beanstalkScalingAlarmNamePrefix        = "awseb-"
	beanstalkScalingAlarmDescriptionPrefix = "ElasticBeanstalk Default Scale "
)

var beanstalkScalingAlarmNameMarkers = []string{"-AWSEBCloudwatchAlarmHigh-", "-AWSEBCloudwatchAlarmLow-"}

// isAWSScalingAlarm reports an alarm AWS created to drive auto scaling. Both the
// name and the description must match, so an alarm a user merely named like one
// is not caught.
func isAWSScalingAlarm(name, description string) bool {
	if strings.HasPrefix(name, targetTrackingAlarmNamePrefix) &&
		strings.HasPrefix(description, targetTrackingAlarmDescriptionPrefix) {
		return true
	}
	if strings.HasPrefix(name, beanstalkScalingAlarmNamePrefix) &&
		strings.HasPrefix(description, beanstalkScalingAlarmDescriptionPrefix) {
		for _, marker := range beanstalkScalingAlarmNameMarkers {
			if strings.Contains(name, marker) {
				return true
			}
		}
	}
	return false
}

package account

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

// The rows below are shaped like real inventory rows that share one resource
// id; the expected pick is the row that is the event's resource.
func TestChooseEventResource(t *testing.T) {
	ec2Key := eventResourceKey{
		externalId:   "arn:aws:ec2:us-east-1:111122223333:compute-instance:i-0abc",
		ids:          []string{"i-0abc"},
		serviceName:  "AmazonEC2",
		resourceType: "compute-instance",
		region:       "us-east-1",
	}
	ec2Rows := []resourceCandidate{
		{ID: "ssm", ResourceId: "i-0abc", ServiceName: "AWSSystemsManager", Type: "managedinstance", Region: "us-east-1",
			ExternalId: "arn:aws:systemsmanager:us-east-1:111122223333:managedinstance:i-0abc"},
		{ID: "optimizer", ResourceId: "i-0abc", ServiceName: "AWSComputeOptimizer", Type: "instance", Region: "us-east-1", Source: "billing"},
		{ID: "inspector", ResourceId: "i-0abc", ServiceName: "AmazonInspectorV2", Type: "instance", Region: "us-east-1", Source: "billing"},
		{ID: "transfer", ResourceId: "i-0abc", ServiceName: "AmazonEC2", Type: "data-transfer", Region: "us-east-1", Source: "billing",
			ExternalId: "arn:aws:ec2:us-east-1:111122223333:data-transfer:i-0abc"},
		{ID: "ec2", ResourceId: "i-0abc", ServiceName: "AmazonEC2", Type: "compute-instance", Region: "us-east-1", Source: "api",
			ExternalId: "arn:aws:ec2:us-east-1:111122223333:compute-instance:i-0abc"},
	}

	tests := []struct {
		name     string
		key      eventResourceKey
		rows     []resourceCandidate
		wantID   string
		wantTie  bool
		wantNone bool
	}{
		{
			name:   "EC2 alarm picks the EC2 row over Systems Manager, Compute Optimizer, Inspector and cost rows",
			key:    ec2Key,
			rows:   ec2Rows,
			wantID: "ec2",
		},
		{
			name:   "EC2 alarm with no exact key still picks the EC2 row of its own type",
			key:    eventResourceKey{ids: []string{"i-0abc"}, serviceName: "AmazonEC2", resourceType: "compute-instance", region: "us-east-1"},
			rows:   ec2Rows,
			wantID: "ec2",
		},
		{
			name: "EventBridge ec2-instance event picks the API EC2 row over the billed one",
			key: eventResourceKey{
				externalId: "arn:aws:ec2:us-east-1:111122223333:ec2-instance:i-0abc",
				ids:        []string{"i-0abc"}, serviceName: "AmazonEC2", resourceType: "ec2-instance", region: "us-east-1",
			},
			rows:   ec2Rows,
			wantID: "ec2",
		},
		{
			name: "Lambda alarm picks its own region's row over rows of other regions",
			key: eventResourceKey{
				externalId: "arn:aws:lambda:us-east-1:111122223333:function:poller",
				ids:        []string{"poller"}, serviceName: "AWSLambda", resourceType: "function", region: "us-east-1",
			},
			rows: []resourceCandidate{
				{ID: "logs", ResourceId: "/aws/lambda/poller", Name: "poller", ServiceName: "AmazonCloudWatch", Type: "log-group", Region: "us-east-1"},
				{ID: "eu", ResourceId: "poller", ServiceName: "AWSLambda", Type: "function", Region: "eu-west-1",
					ExternalId: "arn:aws:lambda:eu-west-1:111122223333:function:poller"},
				{ID: "use1", ResourceId: "poller", ServiceName: "AWSLambda", Type: "function", Region: "us-east-1",
					ExternalId: "arn:aws:lambda:us-east-1:111122223333:function:poller"},
			},
			wantID: "use1",
		},
		{
			name: "Lambda alarm whose region's row is billed still picks it over another region's API row",
			key:  eventResourceKey{ids: []string{"poller"}, serviceName: "AWSLambda", resourceType: "function", region: "us-east-1"},
			rows: []resourceCandidate{
				{ID: "eu", ResourceId: "poller", ServiceName: "AWSLambda", Type: "function", Region: "eu-west-1", Source: "api"},
				{ID: "use1", ResourceId: "poller", ServiceName: "AWSLambda", Type: "function", Region: "us-east-1", Source: "billing"},
			},
			wantID: "use1",
		},
		{
			name: "Load balancer alarm finds the ARN row through its lookup id, not an unrelated row named alike",
			key: eventResourceKey{
				externalId: "arn:aws:elb:us-east-1:111122223333:loadbalancer:app/web/abc123",
				ids: []string{"app/web/abc123",
					"arn:aws:elasticloadbalancing:us-east-1:111122223333:loadbalancer/app/web/abc123"},
				serviceName: "AWSELB", resourceType: "loadbalancer", region: "us-east-1",
			},
			rows: []resourceCandidate{
				{ID: "inspector", ResourceId: "account", Name: "app/web/abc123", ServiceName: "AmazonInspector", Type: "account", Region: "us-east-1"},
				{ID: "alb", ResourceId: "arn:aws:elasticloadbalancing:us-east-1:111122223333:loadbalancer/app/web/abc123", Name: "web",
					ServiceName: "AWSELB", Type: "application_loadbalancer", Region: "us-east-1", Source: "api"},
			},
			wantID: "alb",
		},
		{
			name: "ECS service alarm links the service by its ARN, not a cluster named like it or its Fargate row",
			key: eventResourceKey{
				ids:         []string{"web/web", "arn:aws:ecs:us-east-1:111122223333:service/web/web", "web"},
				serviceName: "AmazonECS", resourceType: "service", region: "us-east-1",
			},
			rows: []resourceCandidate{
				{ID: "cluster", ResourceId: "web", Name: "web", ServiceName: "AmazonECS", Type: "cluster", Region: "us-east-1"},
				{ID: "service", ResourceId: "web", Name: "web", ServiceName: "AmazonECS", Type: "service", Region: "us-east-1",
					Arn: "arn:aws:ecs:us-east-1:111122223333:service/web/web"},
				{ID: "fargate", ResourceId: "web", Name: "web", ServiceName: "AWSFargate", Type: "service", Region: "us-east-1",
					Arn: "arn:aws:ecs:us-east-1:111122223333:service/web/web"},
			},
			wantID: "service",
		},
		{
			name: "ECS service alarm whose service row has another cluster's ARN is a tie, not a link to the cluster",
			key: eventResourceKey{
				ids:         []string{"web/web", "arn:aws:ecs:us-east-1:111122223333:service/web/web", "web"},
				serviceName: "AmazonECS", resourceType: "service", region: "us-east-1",
			},
			rows: []resourceCandidate{
				{ID: "cluster", ResourceId: "web", Name: "web", ServiceName: "AmazonECS", Type: "cluster", Region: "us-east-1"},
				{ID: "service", ResourceId: "web", Name: "web", ServiceName: "AmazonECS", Type: "service", Region: "us-east-1",
					Arn: "arn:aws:ecs:us-east-1:111122223333:service/other/web"},
			},
			wantTie: true,
		},
		{
			name: "EventBridge ECS event named by its service ARN links the AmazonECS row, not the AWSFargate row with the same ARN",
			key: eventResourceKey{
				externalId:  "arn:aws:ecs:us-west-2:111122223333:service:arn:aws:ecs:us-west-2:111122223333:service/prod/worker",
				ids:         []string{"arn:aws:ecs:us-west-2:111122223333:service/prod/worker"},
				serviceName: "AmazonECS", resourceType: "service", region: "us-west-2",
			},
			rows: []resourceCandidate{
				{ID: "fargate", ResourceId: "worker", Name: "worker", ServiceName: "AWSFargate", Type: "service", Region: "us-west-2", Source: "api",
					ExternalId: "arn:aws:fargate:us-west-2:111122223333:service:worker", Arn: "arn:aws:ecs:us-west-2:111122223333:service/prod/worker"},
				{ID: "ecs", ResourceId: "worker", Name: "worker", ServiceName: "AmazonECS", Type: "service", Region: "us-west-2", Source: "api",
					ExternalId: "arn:aws:ecs:us-west-2:111122223333:service:worker", Arn: "arn:aws:ecs:us-west-2:111122223333:service/prod/worker"},
			},
			wantID: "ecs",
		},
		{
			name: "old-format ECS service ARN (no cluster) is never a link",
			key: eventResourceKey{
				ids:         []string{"arn:aws:ecs:us-west-2:111122223333:service/worker"},
				serviceName: "AmazonECS", resourceType: "service", region: "us-west-2",
			},
			rows: []resourceCandidate{
				{ID: "ecs", ResourceId: "worker", Name: "worker", ServiceName: "AmazonECS", Type: "service", Region: "us-west-2",
					Arn: "arn:aws:ecs:us-west-2:111122223333:service/worker"},
			},
			wantNone: true,
		},
		{
			name: "ARN match never picks a billing row",
			key: eventResourceKey{
				ids:         []string{"arn:aws:ecs:us-west-2:111122223333:service/prod/worker"},
				serviceName: "AmazonECS", resourceType: "service", region: "us-west-2",
			},
			rows: []resourceCandidate{
				{ID: "bill", ResourceId: "x", ServiceName: "AmazonECS", Type: "service", Region: "us-west-2", Source: "billing",
					Arn: "arn:aws:ecs:us-west-2:111122223333:service/prod/worker"},
			},
			wantNone: true,
		},
		{
			name: "GCP alert links within its service although type and region are spelled differently",
			key: eventResourceKey{
				externalId: "arn:gcp:cloud sql:us-central:proj:cloudsql_database:proj:db1",
				ids:        []string{"proj:db1"}, serviceName: "Cloud SQL", resourceType: "cloudsql_database", region: "us-central",
			},
			rows: []resourceCandidate{
				{ID: "gemini", ResourceId: "proj:db1", ServiceName: "Gemini API", Type: "gemini-api", Region: "global"},
				{ID: "sql", ResourceId: "proj:db1", ServiceName: "Cloud SQL", Type: "sqladmin.googleapis.com/Instance", Region: "us-central1"},
			},
			wantID: "sql",
		},
		{
			name: "custom-metric alarm with no row of its own service keeps today's match by name",
			key:  eventResourceKey{ids: []string{"checkout"}, serviceName: "CloudWatch", resourceType: "alarm", region: "us-east-1"},
			rows: []resourceCandidate{
				{ID: "fn", ResourceId: "checkout", Name: "checkout", ServiceName: "AWSLambda", Type: "function", Region: "us-east-1"},
			},
			wantID: "fn",
		},
		{
			name: "a name that is an ECS service's name is a tie: the name does not say which cluster",
			key:  eventResourceKey{ids: []string{"checkout"}, serviceName: "CloudWatch", resourceType: "alarm", region: "us-east-1"},
			rows: []resourceCandidate{
				{ID: "svc", ResourceId: "checkout", Name: "checkout", ServiceName: "AmazonECS", Type: "service", Region: "us-east-1"},
			},
			wantTie: true,
		},
		{
			name: "event with a service name the inventory spells differently keeps today's match by id",
			key:  eventResourceKey{ids: []string{"orders"}, serviceName: "AmazonSqs", resourceType: "queue", region: "us-east-1"},
			rows: []resourceCandidate{
				{ID: "q", ResourceId: "orders", ServiceName: "AWSQueueService", Type: "queue", Region: "us-east-1"},
			},
			wantID: "q",
		},
		{
			name: "two different rows that fit equally well link nothing",
			key:  eventResourceKey{ids: []string{"orders"}, serviceName: "AWSQueueService", resourceType: "queue", region: "us-east-1"},
			rows: []resourceCandidate{
				{ID: "a", ResourceId: "orders", ServiceName: "AWSQueueService", Type: "queue", Region: "us-east-1"},
				{ID: "b", ResourceId: "orders", ServiceName: "AWSQueueService", Type: "queue", Region: "us-east-1"},
			},
			wantTie: true,
		},
		{
			name:     "no row with the id links nothing",
			key:      eventResourceKey{ids: []string{"i-0zzz"}, serviceName: "AmazonEC2", resourceType: "compute-instance", region: "us-east-1"},
			rows:     ec2Rows,
			wantNone: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// These rows are all live: the query returned only active rows
			// before inactive ones were considered (TestChooseEventResourceInactiveRows).
			rows := make([]resourceCandidate, len(tc.rows))
			for i, r := range tc.rows {
				r.IsActive = true
				rows[i] = r
			}
			id, ok, tie := chooseEventResource(tc.key, rows)
			assert.Equal(t, tc.wantTie, tie, "tie")
			if tc.wantTie || tc.wantNone {
				assert.False(t, ok)
				assert.Empty(t, id)
				return
			}
			assert.True(t, ok)
			assert.Equal(t, tc.wantID, id)
		})
	}
}

func TestEventResourceKeyFromMapReadsLookupIds(t *testing.T) {
	e := map[string]any{
		"subject_name":       "app/web/abc123",
		"subject_namespace":  "AWSELB",
		"subject_type":       "loadbalancer",
		"subject_node":       "us-east-1",
		"service_key":        "arn:aws:elb:us-east-1:111122223333:loadbalancer:app/web/abc123",
		resourceLookupIdsKey: []string{"arn:aws:elasticloadbalancing:us-east-1:111122223333:loadbalancer/app/web/abc123", "app/web/abc123", ""},
	}
	key := eventResourceKeyFromMap(e)
	assert.Equal(t, []string{"app/web/abc123", "arn:aws:elasticloadbalancing:us-east-1:111122223333:loadbalancer/app/web/abc123"}, key.ids)
	assert.Equal(t, "AWSELB", key.serviceName)
}

// An EventBridge termination event is linked after the realtime resource sync
// for that same event has marked the instance inactive.
func TestChooseEventResourceInactiveRows(t *testing.T) {
	fired := time.Date(2026, 11, 30, 7, 26, 47, 0, time.UTC)
	at := func(t time.Time) *time.Time { return &t }
	key := eventResourceKey{
		externalId:  "arn:aws:ec2:us-east-1:111122223333:ec2-instance:i-0abc",
		ids:         []string{"i-0abc"},
		serviceName: "AmazonEC2", resourceType: "ec2-instance", region: "us-east-1",
		startsAt: fired,
	}
	instance := resourceCandidate{ID: "ec2", ResourceId: "i-0abc", ServiceName: "AmazonEC2", Type: "compute-instance", Region: "us-east-1",
		ExternalId: "arn:aws:ec2:us-east-1:111122223333:compute-instance:i-0abc", LastSeen: at(fired)}
	billedInstance := resourceCandidate{ID: "billed", ResourceId: "i-0abc", ServiceName: "AmazonEC2", Type: "compute-instance", Region: "us-east-1",
		Source: "billing", IsActive: true}
	transfer := resourceCandidate{ID: "transfer", ResourceId: "i-0abc", ServiceName: "AmazonEC2", Type: "data-transfer", Region: "us-east-1",
		Source: "billing", IsActive: true, ExternalId: "arn:aws:ec2:us-east-1:111122223333:data-transfer:i-0abc"}

	tests := []struct {
		name     string
		key      eventResourceKey
		rows     []resourceCandidate
		wantID   string
		wantTie  bool
		wantNone bool
	}{
		{
			name:   "termination event links the instance row deactivated at the event, through the aliased key",
			key:    key,
			rows:   []resourceCandidate{instance, transfer},
			wantID: "ec2",
		},
		{
			name:   "inactive instance row outranks an active billing row of the same type",
			key:    eventResourceKey{ids: []string{"i-0abc"}, serviceName: "AmazonEC2", resourceType: "ec2-instance", region: "us-east-1", startsAt: fired},
			rows:   []resourceCandidate{instance, billedInstance, transfer},
			wantID: "ec2",
		},
		{
			name: "an active API row still beats an inactive one",
			key:  eventResourceKey{ids: []string{"i-0abc"}, serviceName: "AmazonEC2", resourceType: "ec2-instance", region: "us-east-1", startsAt: fired},
			rows: []resourceCandidate{instance, func() resourceCandidate {
				r := instance
				r.ID, r.IsActive, r.ExternalId = "live", true, ""
				return r
			}()},
			wantID: "live",
		},
		{
			name: "a row that went inactive before the event fired is not the resource",
			key:  key,
			rows: []resourceCandidate{func() resourceCandidate {
				r := instance
				r.LastSeen = at(fired.Add(-24 * time.Hour))
				return r
			}()},
			wantNone: true,
		},
		{
			name: "an inactive billing row is never the resource",
			key:  eventResourceKey{ids: []string{"i-0abc"}, serviceName: "AmazonEC2", resourceType: "ec2-instance", region: "us-east-1", startsAt: fired},
			rows: []resourceCandidate{func() resourceCandidate {
				r := instance
				r.Source = "billing"
				r.ExternalId = ""
				return r
			}()},
			wantNone: true,
		},
		{
			name:     "an inactive row of another region is not the resource",
			key:      eventResourceKey{ids: []string{"i-0abc"}, serviceName: "AmazonEC2", resourceType: "ec2-instance", region: "us-west-2", startsAt: fired},
			rows:     []resourceCandidate{instance},
			wantNone: true,
		},
		{
			name:     "an inactive row of another service is not the resource",
			key:      eventResourceKey{ids: []string{"i-0abc"}, serviceName: "AWSSystemsManager", resourceType: "managedinstance", region: "us-east-1", startsAt: fired},
			rows:     []resourceCandidate{instance},
			wantNone: true,
		},
		{
			name: "an inactive row matched only by name is not the resource",
			key:  eventResourceKey{ids: []string{"web-1"}, serviceName: "AmazonEC2", resourceType: "compute-instance", region: "us-east-1", startsAt: fired},
			rows: []resourceCandidate{func() resourceCandidate {
				r := instance
				r.Name, r.ExternalId = "web-1", ""
				return r
			}()},
			wantNone: true,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			id, ok, tie := chooseEventResource(tc.key, tc.rows)
			assert.Equal(t, tc.wantTie, tie, "tie")
			if tc.wantTie || tc.wantNone {
				assert.False(t, ok)
				assert.Empty(t, id)
				return
			}
			assert.True(t, ok)
			assert.Equal(t, tc.wantID, id)
		})
	}
}

func TestEventResourceKeyFromMapAlarmNameSubject(t *testing.T) {
	e := map[string]any{
		"subject_name":      "stage",
		"subject_namespace": "CloudWatch",
		"subject_type":      "alarm",
		"labels":            map[string]string{"aws_event_instance_type": "AlarmName"},
	}
	key := eventResourceKeyFromMap(e)
	assert.True(t, key.namesNoResource)
	assert.Empty(t, key.ids, "an alarm's own name is not looked up as a resource id")
}

func TestEventResourceKeyExternalIdsAliasType(t *testing.T) {
	key := eventResourceKey{externalId: "arn:aws:ec2:us-east-1:111122223333:ec2-instance:i-0abc", resourceType: "ec2-instance"}
	assert.Equal(t, []string{
		"arn:aws:ec2:us-east-1:111122223333:ec2-instance:i-0abc",
		"arn:aws:ec2:us-east-1:111122223333:compute-instance:i-0abc",
	}, key.externalIds())
	assert.Equal(t, []string{"arn:aws:lambda:us-east-1:1:function:f"},
		eventResourceKey{externalId: "arn:aws:lambda:us-east-1:1:function:f", resourceType: "function"}.externalIds())
}

func TestSetResourceLinkOutcome(t *testing.T) {
	nilLabels := map[string]any{"labels": map[string]string(nil)}
	setResourceLinkOutcome(nilLabels, resourceLinkTie)
	assert.Equal(t, map[string]string{resourceLinkLabel: resourceLinkTie}, nilLabels["labels"])

	noLabels := map[string]any{}
	setResourceLinkOutcome(noLabels, resourceLinkNone)
	assert.Equal(t, map[string]string{resourceLinkLabel: resourceLinkNone}, noLabels["labels"])

	existing := map[string]any{"labels": map[string]string{"aws_region": "us-east-1"}}
	setResourceLinkOutcome(existing, resourceLinkLinked)
	assert.Equal(t, map[string]string{"aws_region": "us-east-1", resourceLinkLabel: resourceLinkLinked}, existing["labels"])
}

func TestIsSharedEcsServiceArn(t *testing.T) {
	assert.True(t, isSharedEcsServiceArn("arn:aws:ecs:us-west-2:111122223333:service/worker"))
	assert.False(t, isSharedEcsServiceArn("arn:aws:ecs:us-west-2:111122223333:service/prod/worker"))
	assert.False(t, isSharedEcsServiceArn("arn:aws-cn:ecs:cn-north-1:111122223333:service/prod/worker"))
	assert.True(t, isSharedEcsServiceArn("arn:aws-cn:ecs:cn-north-1:111122223333:service/worker"))
	assert.False(t, isSharedEcsServiceArn("arn:aws:elasticloadbalancing:us-east-1:1:loadbalancer/app/web/abc"))
}

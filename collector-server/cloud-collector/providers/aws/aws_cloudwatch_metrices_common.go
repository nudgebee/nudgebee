package aws

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/providers"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/ec2"
	ec2types "github.com/aws/aws-sdk-go-v2/service/ec2/types"
	"github.com/aws/aws-sdk-go-v2/service/ecs"
	"github.com/aws/aws-sdk-go-v2/service/elasticache"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/kafka"
	"github.com/aws/aws-sdk-go-v2/service/lambda"
	"github.com/aws/aws-sdk-go-v2/service/rds"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/samber/lo"
)

// maxMetricDataQueries is the maximum number of MetricDataQuery entries CloudWatch
// GetMetricData accepts in a single request. Queries beyond this are split into
// separate requests (see getAwsCloudwatchMetrics).
const maxMetricDataQueries = 500

type serviceNamespace struct {
	Name                          string
	ResourceDimensionName         string
	ServiceName                   string
	ResourceType                  string
	Metrices                      map[string][]string
	MetricsStats                  map[string][]string
	AdditionalDimensions          map[string]map[string]string
	Instances                     func(cfg aws.Config, resourceType string) []string
	PrepareDimensionsAndNamespace func(
		ctx context.Context,
		cfg aws.Config,
		baseNamespaceName string, // The default namespace from the map (e.g., "AWS/ECS")
		resourceType string, // The requested resource type (e.g., "cluster", "service", "task")
		resourceIdentifiers []string, // The list of resource names or ARNs
		logger *slog.Logger,
	) (
		targetNamespace string, // The actual CloudWatch namespace to use for the query
		dimensionsByResourceID map[string][]types.Dimension, // Map: original resourceId -> its dimensions
		finalResourceIDs []string, // List of resource IDs for which dimensions were successfully prepared
		err error,
	)
}

func getEc2Instances(cfg aws.Config, resourceType string) []string {
	svc := ec2.NewFromConfig(cfg)
	paginator := ec2.NewDescribeInstancesPaginator(svc, &ec2.DescribeInstancesInput{
		Filters: []ec2types.Filter{
			{
				Name:   aws.String("instance-state-name"),
				Values: []string{"running"},
			},
		},
	})
	var instanceIds []string
	for paginator.HasMorePages() {
		output, err := paginator.NextPage(context.TODO())
		if err != nil {
			return nil
		}
		for _, reservation := range output.Reservations {
			for _, instance := range reservation.Instances {
				instanceIds = append(instanceIds, *instance.InstanceId)
			}
		}
	}
	return instanceIds
}

func getRdsInstances(cfg aws.Config, resourceType string) []string {
	svc := rds.NewFromConfig(cfg)
	paginator := rds.NewDescribeDBInstancesPaginator(svc, &rds.DescribeDBInstancesInput{})
	var instanceIds []string
	for paginator.HasMorePages() {
		output, err := paginator.NextPage(context.TODO())
		if err != nil {
			return nil
		}
		for _, dbInstance := range output.DBInstances {
			instanceIds = append(instanceIds, *dbInstance.DBInstanceIdentifier)
		}
	}
	return instanceIds
}

func getS3Buckets(cfg aws.Config, resourceType string) []string {
	svc := s3.NewFromConfig(cfg)
	output, err := svc.ListBuckets(context.TODO(), &s3.ListBucketsInput{})
	if err != nil {
		return nil
	}
	var bucketNames []string
	for _, bucket := range output.Buckets {
		bucketNames = append(bucketNames, *bucket.Name)
	}
	return bucketNames
}

func getLambdaFunctions(cfg aws.Config, resourceType string) []string {
	svc := lambda.NewFromConfig(cfg)
	paginator := lambda.NewListFunctionsPaginator(svc, &lambda.ListFunctionsInput{})
	var functionNames []string
	for paginator.HasMorePages() {
		output, err := paginator.NextPage(context.TODO())
		if err != nil {
			return nil
		}
		for _, function := range output.Functions {
			functionNames = append(functionNames, *function.FunctionName)
		}
	}
	return functionNames
}

func getElastiCacheClusters(cfg aws.Config, resourceType string) []string {
	svc := elasticache.NewFromConfig(cfg)
	paginator := elasticache.NewDescribeCacheClustersPaginator(svc, &elasticache.DescribeCacheClustersInput{})
	var clusterIds []string
	for paginator.HasMorePages() {
		output, err := paginator.NextPage(context.TODO())
		if err != nil {
			return nil
		}
		for _, cluster := range output.CacheClusters {
			clusterIds = append(clusterIds, *cluster.CacheClusterId)
		}
	}
	return clusterIds
}

func getIAMUsers(cfg aws.Config, resourceType string) []string {
	svc := iam.NewFromConfig(cfg)
	paginator := iam.NewListUsersPaginator(svc, &iam.ListUsersInput{})
	var userNames []string
	for paginator.HasMorePages() {
		output, err := paginator.NextPage(context.TODO())
		if err != nil {
			return nil
		}
		for _, user := range output.Users {
			userNames = append(userNames, *user.UserName)
		}
	}
	return userNames
}

func getMSKClusters(cfg aws.Config, resourceType string) []string {
	svc := kafka.NewFromConfig(cfg)
	paginator := kafka.NewListClustersPaginator(svc, &kafka.ListClustersInput{})
	var clusterNames []string
	for paginator.HasMorePages() {
		output, err := paginator.NextPage(context.TODO())
		if err != nil {
			return nil
		}
		for _, cluster := range output.ClusterInfoList {
			clusterNames = append(clusterNames, *cluster.ClusterName)
		}
	}
	return clusterNames
}

func getECSServices(cfg aws.Config, resourceType string) []string {
	ecsSvc := ecs.NewFromConfig(cfg)
	var serviceArns []string

	clustersPaginator := ecs.NewListClustersPaginator(ecsSvc, &ecs.ListClustersInput{})
	for clustersPaginator.HasMorePages() {
		clustersOutput, err := clustersPaginator.NextPage(context.TODO())
		if err != nil {
			// A failed NextPage does not advance the paginator, so retrying
			// with continue would spin on the same page forever.
			slog.Warn("ecs metrics: failed to list clusters", "region", cfg.Region, "error", err)
			break
		}

		for _, clusterArn := range clustersOutput.ClusterArns {
			servicesPaginator := ecs.NewListServicesPaginator(ecsSvc, &ecs.ListServicesInput{
				Cluster: aws.String(clusterArn),
			})
			for servicesPaginator.HasMorePages() {
				servicesOutput, err := servicesPaginator.NextPage(context.TODO())
				if err != nil {
					slog.Warn("ecs metrics: failed to list services", "region", cfg.Region, "cluster", clusterArn, "error", err)
					break
				}
				serviceArns = append(serviceArns, servicesOutput.ServiceArns...)
			}
		}
	}
	return serviceArns
}

var serviceCloudwatchNamespaceMap = map[string]serviceNamespace{
	"amazonec2": {
		Name:                  "AWS/EC2",
		ResourceDimensionName: "InstanceId",
		ServiceName:           ServiceNameEc2,
		ResourceType:          "compute-instance",
		Metrices:              map[string][]string{"compute-instance": {"CPUUtilization", "DiskReadOps", "DiskWriteOps", "DiskReadBytes", "DiskWriteBytes", "NetworkIn", "NetworkOut"}},
		Instances:             getEc2Instances,
	},
	"amazonrds": {
		Name:                  "AWS/RDS",
		ResourceDimensionName: "DBInstanceIdentifier",
		ServiceName:           ServiceNameRDS,
		ResourceType:          "db",
		Metrices:              map[string][]string{"db": {"CPUUtilization", "FreeableMemory", "DatabaseConnections", "FreeStorageSpace", "ReadIOPS", "WriteIOPS", "ReadLatency", "WriteLatency", "ReadThroughput", "WriteThroughput"}},
		Instances:             getRdsInstances,
	},
	"amazonrdspi": {
		Name:                  "AWS/PI",
		ResourceDimensionName: "DBInstanceIdentifier",
		ServiceName:           ServiceNameRDS,
		ResourceType:          "db",
		Metrices:              map[string][]string{"db": {"db.load.avg", "db.load.cpu", "db.load.io", "db.load.lock"}},
		Instances:             getRdsInstances,
	},
	"amazons3": {
		Name:                  "AWS/S3",
		ResourceDimensionName: "BucketName",
		ServiceName:           ServiceNameS3,
		ResourceType:          "storage",
		Metrices:              map[string][]string{"storage": {"BucketSizeBytes", "NumberOfObjects"}},
		AdditionalDimensions:  map[string]map[string]string{"NumberOfObjects": {"StorageType": "AllStorageTypes"}, "BucketSizeBytes": {"StorageType": "StandardStorage"}},
		Instances:             getS3Buckets,
	},
	"awslambda": {
		Name:                  "AWS/Lambda",
		ResourceDimensionName: "FunctionName",
		ServiceName:           ServiceNameLambda,
		ResourceType:          "function",
		Metrices:              map[string][]string{"function": {"Invocations", "Errors", "Duration", "Throttles"}},
		Instances:             getLambdaFunctions,
	},
	"amazonelasticache": {
		Name:                  "AWS/ElastiCache",
		ResourceDimensionName: "CacheClusterId",
		ServiceName:           ServiceNameElastiCache,
		ResourceType:          "cluster",
		Metrices:              map[string][]string{"cluster": {"CPUUtilization", "FreeableMemory", "NetworkBytesIn", "NetworkBytesOut", "EngineCPUUtilization", "Evictions", "CurrConnections", "NewConnections", "ReplicationLag", "CacheHitRate", "CacheMisses", "CacheHits", "BytesUsedForCache"}},
		Instances:             getElastiCacheClusters,
	},
	"awsiam": {
		Name:                  "AWS/IAM",
		ResourceDimensionName: "UserName",
		ServiceName:           ServiceNameIAM,
		ResourceType:          "user",
		Metrices:              map[string][]string{"user": {"UsersWithMFAEnabled", "UsersWithoutMFA"}},
		Instances:             getIAMUsers,
	},
	"amazonmsk": {
		Name:                  "AWS/Kafka",
		ResourceDimensionName: "Cluster Name",
		ServiceName:           ServiceNameMSK,
		ResourceType:          "cluster",
		Metrices:              map[string][]string{"cluster": {}},
		Instances:             getMSKClusters,
	},
	"amazonecs": {
		Name:                  "AWS/ECS",
		ResourceDimensionName: "ClusterName",
		ServiceName:           ServiceNameECS,
		ResourceType:          "cluster",
		Metrices: map[string][]string{
			"cluster": {
				"CPUUtilization",
				"MemoryUtilization",
				"CPUReservation",
				"MemoryReservation",
			},
			"service": {
				"CPUUtilization",
				"MemoryUtilization",
				"RunningTaskCount",
				"DesiredTaskCount",
				"PendingTaskCount",
			},
			"task": {"CpuUtilized", "MemoryUtilized", "NetworkRxBytes", "NetworkTxBytes", "StorageReadBytes", "StorageWriteBytes"},
		},
		MetricsStats: map[string][]string{
			"CPUUtilization":    {"Maximum"},
			"MemoryUtilization": {"Maximum"},
			"CpuUtilized":       {"Maximum"},
			"MemoryUtilized":    {"Maximum"},
			"RunningTaskCount":  {"Average"},
			"DesiredTaskCount":  {"Average"},
			"PendingTaskCount":  {"Average"},
			"NetworkRxBytes":    {"Sum"},
			"NetworkTxBytes":    {"Sum"},
			"StorageReadBytes":  {"Sum"},
			"StorageWriteBytes": {"Sum"},
		},
		Instances: getECSServices,
		PrepareDimensionsAndNamespace: func(
			ctx context.Context,
			cfg aws.Config,
			baseNamespaceName string,
			resourceType string,
			resourceIdentifiers []string,
			logger *slog.Logger,
		) (
			targetNamespace string,
			dimensionsByResourceID map[string][]types.Dimension,
			finalResourceIDs []string,
			err error,
		) {
			dimensionsByResourceID = make(map[string][]types.Dimension)
			ecsSvc := ecs.NewFromConfig(cfg)

			switch strings.ToLower(resourceType) {
			case "cluster":
				// For "cluster" resourceType, we aim to provide an aggregated view.
				// For Fargate, direct cluster CPU/Memory is less relevant than service/task utilization.
				// For EC2, direct cluster CPU/Memory reflects EC2 capacity.
				// Here, we will fetch metrics for all services within the specified cluster(s)
				// and rely on the downstream aggregation logic in getAwsCloudwatchMetrics
				// to average them out, giving a "cluster-wide average service utilization".
				// This provides a consistent approach for both Fargate and EC2 from a service perspective.
				// If direct EC2 capacity metrics are needed, a more specific resourceType or query
				// targeting AWS/EC2 namespace with appropriate tags might be necessary.

				targetNamespace = "AWS/ECS"
				// `resourceIdentifiers` here are cluster names/ARNs.
				for _, clusterIdentifier := range resourceIdentifiers {
					var nextTokenServices *string
					for {
						listServicesOutput, errListServices := ecsSvc.ListServices(ctx, &ecs.ListServicesInput{
							Cluster:   aws.String(clusterIdentifier), // Use cluster name/ARN
							NextToken: nextTokenServices,
						})
						if errListServices != nil {
							logger.Warn("Failed to list services for cluster, skipping for cluster metrics aggregation", "cluster", clusterIdentifier, "error", errListServices)
							break // Stop trying to list services for this cluster
						}

						for _, serviceArn := range listServicesOutput.ServiceArns {
							if serviceArn == "" {
								logger.Warn("Empty ECS service ARN encountered during cluster metrics prep", "cluster", clusterIdentifier)
							}
							// Parse service ARN to get ClusterName and ServiceName for dimensions
							arnParts := strings.Split(serviceArn, "/")
							if len(arnParts) < 2 {
								logger.Warn("Invalid ECS service ARN format for dimension parsing during cluster metrics prep", "arn", serviceArn)
								continue
							}
							parsedClusterName := arnParts[len(arnParts)-2] // This should match clusterIdentifier or its name part
							parsedServiceName := arnParts[len(arnParts)-1]

							dimensionsByResourceID[serviceArn] = []types.Dimension{
								{Name: aws.String("ClusterName"), Value: aws.String(parsedClusterName)}, // Use parsed cluster name
								{Name: aws.String("ServiceName"), Value: aws.String(parsedServiceName)},
							}
							finalResourceIDs = append(finalResourceIDs, serviceArn)
						}

						nextTokenServices = listServicesOutput.NextToken
						if nextTokenServices == nil {
							break
						}
					}
				}
			case "service":
				targetNamespace = "AWS/ECS" // Default for basic service metrics
				// For ContainerInsights, it would be "AWS/ECS/ContainerInsights"
				// This example uses AWS/ECS. If ContainerInsights is preferred, change targetNamespace
				// and ensure metrics in serviceCloudwatchNamespaceMap["amazonecs"].Metrices["service"] are compatible.
				// If using ContainerInsights, metrics like "CpuUtilized", "MemoryUtilized" are available.
				// If using AWS/ECS, metrics like "CPUUtilization", "MemoryUtilization" are available.
				// The current `Metrices` map for "service" lists "CPUUtilization", "MemoryUtilization", etc. which are AWS/ECS.

				for _, serviceArn := range resourceIdentifiers {
					// ARN: arn:aws:ecs:region:account-id:service/cluster-name/service-name
					arnParts := strings.Split(serviceArn, "/")
					if len(arnParts) < 2 { // Simplified check
						logger.Warn("Invalid ECS service ARN format for dimension parsing", "arn", serviceArn)
						continue
					}
					clusterName := arnParts[len(arnParts)-2]
					serviceName := arnParts[len(arnParts)-1]
					dimensionsByResourceID[serviceArn] = []types.Dimension{
						{Name: aws.String("ClusterName"), Value: aws.String(clusterName)},
						{Name: aws.String("ServiceName"), Value: aws.String(serviceName)},
					}
					finalResourceIDs = append(finalResourceIDs, serviceArn)
				}
			case "task": // Assumes Container Insights metrics
				targetNamespace = "ECS/ContainerInsights"
				// Group task ARNs by cluster for efficient DescribeTasks calls
				tasksByCluster := lo.GroupBy(resourceIdentifiers, func(arn string) string {
					// arn:aws:ecs:region:account-id:task/cluster-name/task-id
					parts := strings.Split(arn, "/")
					if len(parts) >= 2 {
						return parts[len(parts)-2] // cluster-name
					}
					return "" // Invalid ARN
				})

				for clusterName, taskArnsInCluster := range tasksByCluster {
					if clusterName == "" {
						logger.Warn("Skipping tasks with invalid ARNs or unparsable cluster name", "arns", taskArnsInCluster)
						continue
					}
					// DescribeTasks to get ServiceName (as TaskId alone isn't enough for all CI metrics)
					descTasksInput := &ecs.DescribeTasksInput{
						Cluster: aws.String(clusterName),
						Tasks:   taskArnsInCluster,
					}
					descTasksOutput, descErr := ecsSvc.DescribeTasks(ctx, descTasksInput)
					if descErr != nil {
						logger.Warn("Failed to describe ECS tasks for metrics", "error", descErr, "cluster", clusterName, "taskArns", taskArnsInCluster)
						continue // Skip this cluster's tasks
					}

					for _, task := range descTasksOutput.Tasks {
						if task.TaskArn == nil {
							continue
						}
						taskID := strings.Split(*task.TaskArn, "/")[len(strings.Split(*task.TaskArn, "/"))-1]
						serviceName := "UNKNOWN_SERVICE" // Default if not associated with a service
						if task.Group != nil && strings.HasPrefix(*task.Group, "service:") {
							serviceName = strings.TrimPrefix(*task.Group, "service:")
						}

						dimensionsByResourceID[*task.TaskArn] = []types.Dimension{
							{Name: aws.String("ClusterName"), Value: aws.String(clusterName)},
							{Name: aws.String("ServiceName"), Value: aws.String(serviceName)},
							{Name: aws.String("TaskId"), Value: aws.String(taskID)},
						}
						finalResourceIDs = append(finalResourceIDs, *task.TaskArn)
					}
				}
			default:
				return "", nil, nil, fmt.Errorf("unsupported ECS resource type for metrics: %s", resourceType)
			}
			return targetNamespace, dimensionsByResourceID, lo.Uniq(finalResourceIDs), nil
		},
	},
	"awsfargate": {
		Name:                  "AWS/ECS",
		ResourceDimensionName: "ServiceName",
		ServiceName:           ServiceNameFargate,
		ResourceType:          "service",
		Metrices: map[string][]string{
			"service": {
				"CPUUtilization",
				"MemoryUtilization",
				"RunningTaskCount",
				"DesiredTaskCount",
				"PendingTaskCount",
			},
			"task": {"CpuUtilized", "MemoryUtilized", "NetworkRxBytes", "NetworkTxBytes", "StorageReadBytes", "StorageWriteBytes"},
		},
		MetricsStats: map[string][]string{
			"CPUUtilization":    {"Maximum"},
			"MemoryUtilization": {"Maximum"},
			"CpuUtilized":       {"Maximum"},
			"MemoryUtilized":    {"Maximum"},
			"RunningTaskCount":  {"Average"},
			"DesiredTaskCount":  {"Average"},
			"PendingTaskCount":  {"Average"},
			"NetworkRxBytes":    {"Sum"},
			"NetworkTxBytes":    {"Sum"},
			"StorageReadBytes":  {"Sum"},
			"StorageWriteBytes": {"Sum"},
		},
		Instances: getECSServices,
		PrepareDimensionsAndNamespace: func(
			ctx context.Context,
			cfg aws.Config,
			baseNamespaceName string,
			resourceType string,
			resourceIdentifiers []string,
			logger *slog.Logger,
		) (
			targetNamespace string,
			dimensionsByResourceID map[string][]types.Dimension,
			finalResourceIDs []string,
			err error,
		) {
			dimensionsByResourceID = make(map[string][]types.Dimension)
			ecsSvc := ecs.NewFromConfig(cfg)

			switch strings.ToLower(resourceType) {
			case "service":
				targetNamespace = "AWS/ECS"
				for _, serviceArn := range resourceIdentifiers { // Expected format: arn:partition:service:region:account-id:service/cluster-name/service-name
					arnParts := strings.Split(serviceArn, "/")
					if len(arnParts) < 3 { // Need at least 3 parts to extract cluster-name and service-name
						logger.Warn("Invalid Fargate service ARN format for dimension parsing", "arn", serviceArn)
						continue
					}
					clusterName := arnParts[len(arnParts)-2]
					serviceName := arnParts[len(arnParts)-1]
					dimensionsByResourceID[serviceArn] = []types.Dimension{
						{Name: aws.String("ClusterName"), Value: aws.String(clusterName)},
						{Name: aws.String("ServiceName"), Value: aws.String(serviceName)},
					}
					finalResourceIDs = append(finalResourceIDs, serviceArn)
				}
			case "task":
				targetNamespace = "ECS/ContainerInsights"
				tasksByCluster := lo.GroupBy(resourceIdentifiers, func(arn string) string {
					parts := strings.Split(arn, "/") // Expected format: arn:partition:service:region:account-id:task/cluster-name/task-id
					if len(parts) >= 3 {             // Need at least 3 parts to extract cluster-name
						return parts[len(parts)-2]
					}
					return ""
				})

				for clusterName, taskArnsInCluster := range tasksByCluster {
					if clusterName == "" {
						logger.Warn("Skipping Fargate tasks with invalid ARNs", "arns", taskArnsInCluster)
						continue
					}
					descTasksInput := &ecs.DescribeTasksInput{
						Cluster: aws.String(clusterName),
						Tasks:   taskArnsInCluster,
					}
					descTasksOutput, descErr := ecsSvc.DescribeTasks(ctx, descTasksInput)
					if descErr != nil {
						logger.Warn("Failed to describe Fargate tasks for metrics", "error", descErr, "cluster", clusterName)
						continue
					}

					for _, task := range descTasksOutput.Tasks {
						if task.TaskArn == nil {
							continue
						}
						taskArnParts := strings.Split(*task.TaskArn, "/")
						taskID := taskArnParts[len(taskArnParts)-1]
						serviceName := "UNKNOWN_SERVICE"
						if task.Group != nil && strings.HasPrefix(*task.Group, "service:") {
							serviceName = strings.TrimPrefix(*task.Group, "service:")
						}

						dimensionsByResourceID[*task.TaskArn] = []types.Dimension{
							{Name: aws.String("ClusterName"), Value: aws.String(clusterName)},
							{Name: aws.String("ServiceName"), Value: aws.String(serviceName)},
							{Name: aws.String("TaskId"), Value: aws.String(taskID)},
						}
						finalResourceIDs = append(finalResourceIDs, *task.TaskArn)
					}
				}
			default:
				return "", nil, nil, fmt.Errorf("unsupported Fargate resource type for metrics: %s", resourceType)
			}
			return targetNamespace, dimensionsByResourceID, lo.Uniq(finalResourceIDs), nil
		},
	},
	"awselb": {
		Name:                  "AWS/ELB",
		ResourceDimensionName: "LoadBalancerName",
		ServiceName:           ServiceNameELB,
		ResourceType:          "loadbalancer",
		Metrices: map[string][]string{"loadbalancer": {
			"RequestCount", "HealthyHostCount", "UnHealthyHostCount",
			"Latency", "HTTPCode_Backend_2XX", "HTTPCode_Backend_4XX", "HTTPCode_Backend_5XX",
			"SurgeQueueLength", "SpilloverCount",
		}},
	},
	"awsqueueservice": {
		Name:                  "AWS/SQS",
		ResourceDimensionName: "QueueName",
		ServiceName:           ServiceNameSQS,
		ResourceType:          "queue",
		Metrices: map[string][]string{"queue": {
			"ApproximateNumberOfMessagesVisible", "ApproximateNumberOfMessagesNotVisible",
			"ApproximateAgeOfOldestMessage", "NumberOfMessagesSent",
			"NumberOfMessagesReceived", "NumberOfMessagesDeleted", "SentMessageSize",
		}},
	},
	"amazonsns": {
		Name:                  "AWS/SNS",
		ResourceDimensionName: "TopicName",
		ServiceName:           ServiceNameSNS,
		ResourceType:          "topic",
		Metrices: map[string][]string{"topic": {
			"NumberOfMessagesPublished", "NumberOfNotificationsDelivered",
			"NumberOfNotificationsFailed", "PublishSize",
		}},
	},
	"amazoneks": {
		Name:                  "AWS/EKS",
		ResourceDimensionName: "ClusterName",
		ServiceName:           ServiceNameEKS,
		ResourceType:          "cluster",
		Metrices: map[string][]string{"cluster": {
			"cluster_failed_node_count", "cluster_node_count",
		}},
	},
	"amazondynamodb": {
		Name:                  "AWS/DynamoDB",
		ResourceDimensionName: "TableName",
		ServiceName:           ServiceNameDynamoDB,
		ResourceType:          "table",
		Metrices: map[string][]string{"table": {
			"ConsumedReadCapacityUnits", "ConsumedWriteCapacityUnits",
			"ProvisionedReadCapacityUnits", "ProvisionedWriteCapacityUnits",
			"ReadThrottleEvents", "WriteThrottleEvents",
			"ThrottledRequests", "SystemErrors", "UserErrors",
		}},
	},
	"amazonredshift": {
		Name:                  "AWS/Redshift",
		ResourceDimensionName: "ClusterIdentifier",
		ServiceName:           ServiceNameRedshift,
		ResourceType:          "cluster",
		Metrices: map[string][]string{"cluster": {
			"CPUUtilization", "PercentageDiskSpaceUsed", "DatabaseConnections",
			"ReadIOPS", "WriteIOPS", "ReadLatency", "WriteLatency", "ReadThroughput", "WriteThroughput",
		}},
	},
	"amazoncloudfront": {
		Name:                  "AWS/CloudFront",
		ResourceDimensionName: "DistributionId",
		ServiceName:           ServiceNameCloudFront,
		ResourceType:          "distribution",
		Metrices: map[string][]string{"distribution": {
			"Requests", "BytesDownloaded", "BytesUploaded",
			"4xxErrorRate", "5xxErrorRate", "TotalErrorRate",
		}},
	},
	"amazonefs": {
		Name:                  "AWS/EFS",
		ResourceDimensionName: "FileSystemId",
		ServiceName:           ServiceNameEFS,
		ResourceType:          "filesystem",
		Metrices: map[string][]string{"filesystem": {
			"BurstCreditBalance", "ClientConnections",
			"DataReadIOBytes", "DataWriteIOBytes",
			"TotalIOBytes", "PercentIOLimit",
		}},
	},
	"amazones": {
		Name:                  "AWS/ES",
		ResourceDimensionName: "DomainName",
		ServiceName:           ServiceNameES,
		ResourceType:          "domain",
		Metrices: map[string][]string{"domain": {
			"CPUUtilization", "FreeStorageSpace", "ClusterUsedSpace",
			"SearchableDocuments", "Nodes", "SearchRate", "IndexingRate",
			"JVMMemoryPressure", "ThreadpoolSearchQueue",
		}},
	},
}

var metricsFunctions = map[string]func(vals []float64) float64{
	"Average": func(vals []float64) float64 {
		sum := 0.0
		for _, val := range vals {
			sum += val
		}
		return sum / float64(len(vals))
	},
	"Sum": func(vals []float64) float64 {
		sum := 0.0
		for _, val := range vals {
			sum += val
		}
		return sum
	},
	"Maximum": func(vals []float64) float64 {
		return lo.Max(vals)
	},
	"Minimum": func(vals []float64) float64 {
		return lo.Min(vals)
	},
	"Count": func(vals []float64) float64 {
		return float64(len(vals))
	},
}

// elbALBConfig / elbNLBConfig hold the CloudWatch namespace, dimension name and
// metric list for Application and Network load balancers.
//
// AWS bills all three load-balancer generations under one service code
// (AWSELB, see ServiceNameELB) but publishes them to three different CloudWatch
// namespaces with different metric names. serviceCloudwatchNamespaceMap["awselb"]
// describes Classic ELB only, so an ALB queried with those defaults asks
// AWS/ELB for Classic metric names (Latency, HTTPCode_Backend_5XX,
// SurgeQueueLength) dimensioned by LoadBalancerName — a combination that exists
// for no ALB, so CloudWatch returns a result per query with zero datapoints.
//
// The resource id discriminates: "app/<name>/<id>" is an ALB, "net/<name>/<id>"
// an NLB, anything else Classic. That id is also the value CloudWatch expects
// for the LoadBalancer dimension, so no extra lookup is needed.
var (
	elbALBConfig = serviceNamespace{
		Name:                  "AWS/ApplicationELB",
		ResourceDimensionName: "LoadBalancer",
		ServiceName:           ServiceNameELB,
		ResourceType:          "loadbalancer",
		Metrices: map[string][]string{"loadbalancer": {
			"RequestCount", "TargetResponseTime",
			"HTTPCode_Target_2XX_Count", "HTTPCode_Target_4XX_Count", "HTTPCode_Target_5XX_Count",
			"HTTPCode_ELB_4XX_Count", "HTTPCode_ELB_5XX_Count",
			"HealthyHostCount", "UnHealthyHostCount",
			"ActiveConnectionCount", "TargetConnectionErrorCount", "RejectedConnectionCount",
		}},
		// Counts must be summed — averaging them reports "1" for a minute that
		// served 142 errors, which reads as healthy.
		MetricsStats: map[string][]string{
			"RequestCount":               {"Sum"},
			"HTTPCode_Target_2XX_Count":  {"Sum"},
			"HTTPCode_Target_4XX_Count":  {"Sum"},
			"HTTPCode_Target_5XX_Count":  {"Sum"},
			"HTTPCode_ELB_4XX_Count":     {"Sum"},
			"HTTPCode_ELB_5XX_Count":     {"Sum"},
			"ActiveConnectionCount":      {"Sum"},
			"TargetConnectionErrorCount": {"Sum"},
			"RejectedConnectionCount":    {"Sum"},
		},
	}
	elbNLBConfig = serviceNamespace{
		Name:                  "AWS/NetworkELB",
		ResourceDimensionName: "LoadBalancer",
		ServiceName:           ServiceNameELB,
		ResourceType:          "loadbalancer",
		Metrices: map[string][]string{"loadbalancer": {
			"ActiveFlowCount", "NewFlowCount", "ProcessedBytes",
			"TCP_Client_Reset_Count", "TCP_ELB_Reset_Count", "TCP_Target_Reset_Count",
			"HealthyHostCount", "UnHealthyHostCount",
		}},
		MetricsStats: map[string][]string{
			"NewFlowCount":           {"Sum"},
			"ProcessedBytes":         {"Sum"},
			"TCP_Client_Reset_Count": {"Sum"},
			"TCP_ELB_Reset_Count":    {"Sum"},
			"TCP_Target_Reset_Count": {"Sum"},
		},
	}
)

// refineELBServiceConfig returns the ALB/NLB variant of the Classic-ELB config
// when the resource id identifies one. Non-ELB configs are returned unchanged.
// resourceIds and dimensions are both consulted because callers supply the load
// balancer id through either one.
func refineELBServiceConfig(config serviceNamespace, resourceIds []string, dimensions []map[string]string) serviceNamespace {
	if config.ServiceName != ServiceNameELB {
		return config
	}
	for _, id := range elbCandidateIDs(resourceIds, dimensions) {
		switch {
		case strings.HasPrefix(id, "app/"):
			return elbALBConfig
		case strings.HasPrefix(id, "net/"):
			return elbNLBConfig
		}
	}
	return config
}

// elbCandidateIDs collects the strings that might carry a load-balancer id,
// from explicit resource ids first and then from dimension values.
func elbCandidateIDs(resourceIds []string, dimensions []map[string]string) []string {
	candidates := make([]string, 0, len(resourceIds)+len(dimensions))
	candidates = append(candidates, resourceIds...)
	for _, dimension := range dimensions {
		if value, ok := dimension["Value"]; ok {
			candidates = append(candidates, value)
			continue
		}
		for _, value := range dimension {
			candidates = append(candidates, value)
		}
	}
	return candidates
}

// getNamespaceForService returns the CloudWatch namespace for a given service name.
// Returns empty string if service is not recognized.
func getNamespaceForService(serviceName string) string {
	if config, ok := serviceCloudwatchNamespaceMap[strings.ToLower(serviceName)]; ok {
		return config.Name
	}
	// A namespace we don't have a service code for is still a namespace the
	// account publishes to. Returning "" here skipped the dynamic lister and
	// left the static one — which reads the same map — to return an empty list,
	// so every custom namespace looked to us like a service with no metrics at
	// all. Observed on an AWS account publishing PixelPulse/portals with
	// properly InstanceId-dimensioned host metrics: list_metrics returned
	// nothing for it while the CloudWatch API returned three metrics.
	//
	// Gated on the "/" because that is what separates a namespace from a
	// service code: no key in serviceCloudwatchNamespaceMap contains one, and
	// no AWS service code does either, so this cannot shadow a known service.
	// A miss costs one ListMetrics call that comes back empty and falls through
	// to the static path exactly as before.
	//
	// Returned verbatim rather than lowercased: CloudWatch namespaces are
	// case-sensitive, so "PixelPulse/AppHealth" and "pixelpulse/apphealth" are
	// different namespaces and only the first one exists.
	if strings.Contains(serviceName, "/") {
		return serviceName
	}
	return ""
}

// listAwsCloudwatchMetricsDynamic calls the CloudWatch ListMetrics API to discover metrics dynamically.
// maxDimensionSetsPerMetric bounds the dimension sets carried per metric so a
// high-cardinality metric (e.g. one combo per instance) can't bloat the
// list-metrics response. Discovery only needs a representative sample.
const maxDimensionSetsPerMetric = 100

func listAwsCloudwatchMetricsDynamic(ctx context.Context, cwClient *cloudwatch.Client, namespace string) (providers.ListMetricsResponse, error) {
	var allMetrics []types.Metric
	paginator := cloudwatch.NewListMetricsPaginator(cwClient, &cloudwatch.ListMetricsInput{
		Namespace: aws.String(namespace),
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return providers.ListMetricsResponse{}, err
		}
		allMetrics = append(allMetrics, page.Metrics...)
	}

	return providers.ListMetricsResponse{Metrics: buildAvailableMetricsWithDimensions(allMetrics, namespace, maxDimensionSetsPerMetric)}, nil
}

// buildAvailableMetricsWithDimensions groups CloudWatch metrics by name and
// attaches the deduped (capped) dimension sets observed for each. Pure so the
// grouping/dedup/cap logic is unit-testable without an AWS client.
func buildAvailableMetricsWithDimensions(metrics []types.Metric, namespace string, maxSets int) []providers.AvailableMetric {
	type acc struct {
		sets []map[string]string
		seen map[string]struct{}
	}
	byName := map[string]*acc{}
	order := []string{}
	for _, m := range metrics {
		if m.MetricName == nil {
			continue
		}
		name := *m.MetricName
		a, ok := byName[name]
		if !ok {
			a = &acc{seen: map[string]struct{}{}}
			byName[name] = a
			order = append(order, name)
		}
		dims := cloudwatchDimensionMap(m)
		if len(dims) == 0 {
			continue
		}
		key := dimensionSetKey(dims)
		if _, dup := a.seen[key]; dup {
			continue
		}
		if len(a.sets) >= maxSets {
			continue
		}
		a.seen[key] = struct{}{}
		a.sets = append(a.sets, dims)
	}

	out := make([]providers.AvailableMetric, 0, len(order))
	for _, name := range order {
		out = append(out, providers.AvailableMetric{
			Name:       name,
			Namespace:  namespace,
			Dimensions: byName[name].sets,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// cloudwatchDimensionMap converts a metric's dimensions into a name->value map.
func cloudwatchDimensionMap(m types.Metric) map[string]string {
	out := map[string]string{}
	for _, d := range m.Dimensions {
		if d.Name != nil && d.Value != nil {
			out[*d.Name] = *d.Value
		}
	}
	return out
}

// dimensionSetKey produces a stable key for a dimension set for dedup.
func dimensionSetKey(dims map[string]string) string {
	keys := make([]string, 0, len(dims))
	for k := range dims {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%s", k, dims[k]))
	}
	return strings.Join(parts, "\x00")
}

func listAwsCloudwatchMetrics(request providers.ListMetricsRequest) (providers.ListMetricsResponse, error) {
	serviceName := strings.ToLower(request.ServiceName)
	serviceConfig, ok := serviceCloudwatchNamespaceMap[serviceName]
	if !ok {
		return providers.ListMetricsResponse{Metrics: []providers.AvailableMetric{}}, nil
	}

	resourceType := strings.ToLower(request.ResourceType)
	if resourceType == "" && len(serviceConfig.Metrices) > 0 {
		for rt := range serviceConfig.Metrices {
			resourceType = rt
			break
		}
	}

	metricNames := serviceConfig.Metrices[resourceType]
	metrics := make([]providers.AvailableMetric, 0, len(metricNames))
	for _, name := range metricNames {
		info := providers.AvailableMetric{
			Name:      name,
			Namespace: serviceConfig.Name,
		}
		if stats, ok := serviceConfig.MetricsStats[name]; ok {
			info.Statistics = stats
		}
		metrics = append(metrics, info)
	}

	return providers.ListMetricsResponse{Metrics: metrics}, nil
}

// queryMeta records what a GetMetricData query id (e.g. "m0" or, for a metric-
// math request, the alarm's own "m1"/"e1") actually refers to, so the result-
// reading loop in getAwsCloudwatchMetrics can label each returned series.
type queryMeta struct {
	resourceId string
	metricName string
	stat       string
}

// buildMetricDataQueriesFromMetricQueries converts an alarm's metric-math query
// set (raw sub-metrics plus an expression referencing them) into the
// MetricDataQuery list GetMetricData needs, and a matching queryIdMap keyed by
// each entry's own id — never renumbered, unlike the single-metric path below,
// because the expression string references these ids by name (e.g.
// "m1 - m2 - m3" only resolves if this same request also contains queries
// with those exact ids).
func buildMetricDataQueriesFromMetricQueries(metricQueries []providers.CloudWatchMetricEntry, accountNumber string) ([]types.MetricDataQuery, map[string]queryMeta) {
	queries := make([]types.MetricDataQuery, 0, len(metricQueries))
	queryIdMap := make(map[string]queryMeta, len(metricQueries))

	for _, mq := range metricQueries {
		q := types.MetricDataQuery{
			Id:        aws.String(mq.Id),
			AccountId: aws.String(accountNumber),
			// Always true here, regardless of mq.ReturnData: that flag reflects
			// what the alarm itself needed back for its own evaluation (only the
			// expression, typically — raw inputs are usually returnData:false
			// since the alarm doesn't need their values, only the formula's
			// result). This is a separate, evidence-display request: we want
			// every series' data back, inputs included, not just the alarm's own
			// narrower requirement.
			ReturnData: aws.Bool(true),
		}
		if mq.Label != "" {
			q.Label = aws.String(mq.Label)
		}
		metricName := mq.Label
		var stat string
		if mq.Expression != "" {
			q.Expression = aws.String(mq.Expression)
			if mq.Period > 0 {
				// Only meaningful (and only present in the source data) for an
				// expression with no MetricStat to inherit timing from — a
				// Metrics Insights (SELECT ...) query. A metric math expression
				// referencing other entries doesn't set this; it uses their
				// periods instead.
				q.Period = aws.Int32(int32(mq.Period))
			}
			if metricName == "" {
				// An expression with no Label would otherwise surface as an
				// empty-named series in the evidence.
				metricName = mq.Id
			}
		} else if mq.MetricStat != nil {
			var dims []types.Dimension
			for k, v := range mq.MetricStat.Metric.Dimensions {
				dims = append(dims, types.Dimension{Name: aws.String(k), Value: aws.String(v)})
			}
			q.MetricStat = &types.MetricStat{
				Period: aws.Int32(int32(mq.MetricStat.Period)),
				Stat:   aws.String(mq.MetricStat.Stat),
				Metric: &types.Metric{
					Namespace:  aws.String(mq.MetricStat.Metric.Namespace),
					MetricName: aws.String(mq.MetricStat.Metric.Name),
					Dimensions: dims,
				},
			}
			stat = mq.MetricStat.Stat
			if metricName == "" {
				metricName = mq.MetricStat.Metric.Name
			}
		}
		queries = append(queries, q)
		// Keyed by the alarm's own id, so the result-reading loop can label
		// every series correctly — including the expression's result, which
		// would otherwise come back with an id ("e1") this map has no entry
		// for, and get silently dropped as unmapped.
		queryIdMap[mq.Id] = queryMeta{metricName: metricName, stat: stat}
	}

	return queries, queryIdMap
}

// combineMetricItemsAcrossResources merges MetricItems that share the same
// Name+Statistics (e.g. the same metric queried across several resources)
// into one aggregated series, applying the named statistic function
// (metricsFunctions) across all items reporting at each shared timestamp.
// Extracted from getAwsCloudwatchMetrics so it can be exercised directly in a
// test — the bug this guards against (an unrecognised Statistics key, such as
// the empty string on an expression's result, silently zeroing every value)
// only reproduces once real MetricItems reach this code, which a test that
// mocks QueryMetrices at the interface level never does.
func combineMetricItemsAcrossResources(ctx providers.CloudProviderContext, metrics []providers.MetricItem, region, serviceName string) []providers.MetricItem {
	groupedResources := lo.GroupBy(metrics, func(item providers.MetricItem) string {
		return item.Name + "::" + item.Statistics
	})

	return lo.MapToSlice(groupedResources, func(key string, items []providers.MetricItem) providers.MetricItem {
		keyParts := strings.Split(key, "::")
		resourceId := ""

		//merge timestamp and values
		timestampedDataArray := map[time.Time][]float64{}

		for _, item := range items {
			resourceId = item.ResourceId
			for i, timestamp := range item.Timestamps {
				if _, ok := timestampedDataArray[timestamp]; !ok {
					timestampedDataArray[timestamp] = []float64{}
				}
				timestampedDataArray[timestamp] = append(timestampedDataArray[timestamp], item.Values[i])
			}
		}

		timestampedData := map[time.Time]float64{}

		timestamps := []time.Time{}
		values := []float64{}
		if len(timestampedDataArray) > 0 {
			for timestamp, values := range timestampedDataArray {
				value := 0.0
				if f, ok := metricsFunctions[keyParts[1]]; ok {
					value = f(values)
				} else {
					ctx.GetLogger().Error("invalid statistics", "statistics", keyParts[1])
				}
				timestampedData[timestamp] = value
			}

			// sort timestamps and values in arrays
			timestamps = slices.Collect(maps.Keys(timestampedData))
			sort.Slice(timestamps, func(i, j int) bool {
				return timestamps[i].Before(timestamps[j])
			})
			for _, timestamp := range timestamps {
				values = append(values, timestampedData[timestamp])
			}
		}

		return providers.MetricItem{
			Name:        keyParts[0],
			Values:      values,
			Timestamps:  timestamps,
			Statistics:  keyParts[1],
			ResourceId:  resourceId,
			Region:      region,
			ServiceName: serviceName,
		}
	})
}

func getAwsCloudwatchMetrics(ctx providers.CloudProviderContext, account providers.Account, filter providers.QueryMetricsRequest) (providers.QueryMetricsResponse, error) {
	err := common.ValidateStruct(filter)
	if err != nil {
		ctx.GetLogger().Error("invalid filter", "error", err)
		return providers.QueryMetricsResponse{}, err
	}
	// Create an AWS session
	cfg, err := getAwsConfigFromAccount(ctx.GetContext(), account)
	if err != nil {
		ctx.GetLogger().Error("failed to create aws config", "error", err, "accountNumber", account.AccountNumber)
		return providers.QueryMetricsResponse{}, err
	}
	region := filter.Region
	if region == "" {
		return providers.QueryMetricsResponse{}, fmt.Errorf("region is required for CloudWatch metrics query")
	}
	// Global AWS services (CloudFront, Route53, IAM, etc.) store resources with
	// region "global" but their CloudWatch metrics are only in us-east-1.
	if region == "global" {
		region = "us-east-1"
	}
	cfg.Region = region
	svc := cloudwatch.NewFromConfig(cfg)

	// Define the time period for metrics
	startTime := time.Now().UTC().Add(-time.Hour)
	if filter.StartDate != nil {
		startTime = *filter.StartDate
	}
	endTime := time.Now().UTC()
	if filter.EndDate != nil {
		endTime = *filter.EndDate
	}

	step := 60 * time.Second
	if filter.Step > 0 {
		step = filter.Step
	}

	queries := []types.MetricDataQuery{}
	queryIdMap := map[string]queryMeta{}

	if len(filter.MetricQueries) > 0 {
		// Metric-math alarm: filter.MetricQueries already carries every raw
		// sub-metric plus the expression, each tagged with its own real id (the
		// same ids CloudWatch itself assigned when the alarm was created) — build
		// queries straight from that, skipping the resource/dimension-resolution
		// logic in the else branch entirely, since each entry already carries its
		// own namespace/dimensions and doesn't need resolving from a resource id.
		// Extracted to its own function (rather than inlined here, like the else
		// branch's loop) so it can be unit-tested without a live AWS call.
		queries, queryIdMap = buildMetricDataQueriesFromMetricQueries(filter.MetricQueries, account.AccountNumber)
	} else {
		var serviceConfig serviceNamespace
		metricsNames := filter.MetricNames
		resourceType := strings.ToLower(filter.ResourceType)

		if filter.MetricNamespace != "" {
			serviceConfig = serviceNamespace{
				Name: filter.MetricNamespace,
			}
			if filter.ServiceName != "" {
				if serviceConfig1, ok := serviceCloudwatchNamespaceMap[strings.ToLower(filter.ServiceName)]; ok {
					serviceConfig = refineELBServiceConfig(serviceConfig1, filter.ResourceIds, filter.Dimensions)
					serviceConfig.Name = filter.MetricNamespace
				}
			}
		} else {
			// Get base service namespace configuration
			serviceConfig = refineELBServiceConfig(
				serviceCloudwatchNamespaceMap[strings.ToLower(filter.ServiceName)],
				filter.ResourceIds, filter.Dimensions,
			)
			if serviceConfig.Name == "" {
				ctx.GetLogger().Info("cloudwatch: service not supported, skipping metrics", "service", filter.ServiceName)
				return providers.QueryMetricsResponse{}, nil
			}
			if resourceType == "" && len(serviceConfig.Metrices) > 0 {
				resourceType = slices.Collect(maps.Keys(serviceConfig.Metrices))[0]
			}
		}

		// try detect metrics
		if len(metricsNames) == 0 && resourceType != "" {
			metricsNames = serviceConfig.Metrices[strings.ToLower(resourceType)]
			if len(metricsNames) == 0 {
				ctx.GetLogger().Info("invalid resource type for service, or no metrics defined", "service", filter.ServiceName, "resourceType", resourceType)
				return providers.QueryMetricsResponse{}, nil
			}
		}

		// Get initial resource identifiers. If filter.ResourceIds is empty, use the Instances function.
		resourceIds := filter.ResourceIds
		if len(resourceIds) == 0 && len(filter.Dimensions) == 0 && serviceConfig.Instances != nil {
			resourceIds = serviceConfig.Instances(cfg, resourceType)
		}
		if len(resourceIds) > 0 {
			resourceIds = lo.Uniq(resourceIds)
		}

		// Prepare dimensions and namespace
		var targetNamespaceName string
		var dimensionsByResourceID map[string][]types.Dimension
		var finalResourceIDsForQuery []string

		if len(filter.Dimensions) > 0 {
			dimensionsByResourceID = make(map[string][]types.Dimension)
			dimensions := []types.Dimension{}
			resourceId := ""

			for _, dimension := range filter.Dimensions {
				if dimension["Name"] != "" && dimension["Value"] != "" {
					if resourceId == "" {
						resourceId = dimension["Value"]
					}
					dimensions = append(dimensions, types.Dimension{
						Name:  aws.String(dimension["Name"]),
						Value: aws.String(dimension["Value"]),
					})
				} else {
					for k, v := range dimension {
						if resourceId == "" {
							resourceId = v
						}
						resourceId2 := v
						dimension := k
						if resourceId2 == "" || dimension == "" {
							continue
						}
						dimensions = append(dimensions, types.Dimension{
							Name:  aws.String(dimension),
							Value: aws.String(resourceId2),
						})
					}
				}
			}
			dimensionsByResourceID[resourceId] = append(dimensionsByResourceID[resourceId], dimensions...)
			finalResourceIDsForQuery = slices.Collect(maps.Keys(dimensionsByResourceID))
			targetNamespaceName = serviceConfig.Name
		} else if serviceConfig.PrepareDimensionsAndNamespace != nil {
			targetNamespaceName, dimensionsByResourceID, finalResourceIDsForQuery, err = serviceConfig.PrepareDimensionsAndNamespace(ctx.GetContext(), cfg, serviceConfig.Name, resourceType, resourceIds, ctx.GetLogger())
			if err != nil {
				ctx.GetLogger().Error("failed to prepare custom dimensions and namespace", "error", err, "service", filter.ServiceName)
				return providers.QueryMetricsResponse{}, err
			}
		} else {
			if serviceConfig.ResourceDimensionName == "" {
				return providers.QueryMetricsResponse{}, errors.New("cloudwatch: unable to identify resource-dimension-name, please provide dimensions explicitly")
			}
			// Default behavior for services without custom preparation
			targetNamespaceName = serviceConfig.Name
			dimensionsByResourceID = make(map[string][]types.Dimension)
			for _, id := range resourceIds {
				dimensionsByResourceID[id] = []types.Dimension{
					{Name: aws.String(serviceConfig.ResourceDimensionName), Value: aws.String(id)},
				}
			}
			finalResourceIDsForQuery = resourceIds
		}

		if len(finalResourceIDsForQuery) == 0 {
			ctx.GetLogger().Info("No final resource IDs after dimension preparation", "service", filter.ServiceName, "resourceType", resourceType)
			return providers.QueryMetricsResponse{}, nil
		}

		queryIndex := 0
		for _, originalResourceID := range finalResourceIDsForQuery {
			for _, metricName := range metricsNames {
				stats := []string{"Average"}
				if serviceConfig.MetricsStats != nil && len(serviceConfig.MetricsStats[metricName]) > 0 {
					stats = serviceConfig.MetricsStats[metricName]
				}
				if len(filter.Statistics) > 0 {
					stats = filter.Statistics
				}
				for _, stat := range stats {
					queryId := fmt.Sprintf("m%d", queryIndex)
					queryIndex++
					queryIdMap[queryId] = queryMeta{resourceId: originalResourceID, metricName: metricName, stat: stat}
					// Get dimensions for the current originalResourceID
					currentDimensions := dimensionsByResourceID[originalResourceID]
					if currentDimensions == nil {
						// This shouldn't happen if finalResourceIDsForQuery is derived correctly
						ctx.GetLogger().Warn("No dimensions found for resource ID, skipping metric query", "resourceId", originalResourceID, "metric", metricName)
						continue
					}

					// Make a copy to add additional dimensions without modifying the shared map
					queryDimensions := make([]types.Dimension, len(currentDimensions))
					copy(queryDimensions, currentDimensions)

					if additionalDimensions, ok := serviceConfig.AdditionalDimensions[metricName]; ok {
						for key, value := range additionalDimensions {
							queryDimensions = append(queryDimensions, types.Dimension{
								Name:  aws.String(key),
								Value: aws.String(value),
							})
						}
					}

					queries = append(queries,
						types.MetricDataQuery{
							Id:         aws.String(queryId),
							AccountId:  aws.String(account.AccountNumber),
							ReturnData: aws.Bool(true),
							MetricStat: &types.MetricStat{
								Period: aws.Int32(int32(step.Seconds())),
								Stat:   aws.String(stat),
								Metric: &types.Metric{
									Namespace:  aws.String(targetNamespaceName),
									MetricName: aws.String(metricName),
									Dimensions: queryDimensions,
								},
							},
						},
					)
				}
			}
		}
	}

	// get results. GetMetricData accepts at most maxMetricDataQueries per request, so
	// split the queries into chunks — this lets callers batch many resources into one
	// getAwsCloudwatchMetrics call (e.g. all instances in a region) instead of one
	// call per resource. For a single chunk (every current caller) behaviour is
	// unchanged.
	metrics := make([]providers.MetricItem, 0, len(queries))
	for start := 0; start < len(queries); start += maxMetricDataQueries {
		end := start + maxMetricDataQueries
		if end > len(queries) {
			end = len(queries)
		}
		chunk := queries[start:end]

		var token *string
		for {
			result, err := svc.GetMetricData(ctx.GetContext(), &cloudwatch.GetMetricDataInput{
				StartTime:         aws.Time(startTime),
				EndTime:           aws.Time(endTime),
				MetricDataQueries: chunk,
				NextToken:         token,
			})

			if err != nil {
				jsonQuery, _ := common.MarshalJson(chunk)
				ctx.GetLogger().Error("failed to fetch metrics", "error", err, "accountNumber", account.AccountNumber, "region", filter.Region, "query", string(jsonQuery))
				return providers.QueryMetricsResponse{}, err
			}

			for _, result := range result.MetricDataResults {
				meta, ok := queryIdMap[*result.Id]
				if !ok {
					ctx.GetLogger().Warn("Could not map query ID back to metric metadata", "id", *result.Id)
					continue
				}
				metrics = append(metrics, providers.MetricItem{
					Name:        meta.metricName,
					Values:      result.Values,
					ResourceId:  meta.resourceId,
					Timestamps:  result.Timestamps,
					Statistics:  meta.stat,
					Region:      filter.Region,
					ServiceName: filter.ServiceName,
				})
			}

			if result.NextToken == nil {
				break
			}
			token = result.NextToken
		}
	}

	// Combine data for services that have multiple metrics — merges several
	// resources' MetricItems that share the same Name+Statistics into one
	// aggregated series. Skipped for the metric-math path: each entry there is
	// already exactly one distinct series (never multiple resources reporting
	// the same metric), so grouping doesn't apply — and the expression's own
	// item has no Statistics (it's not an aggregation like Average/Sum), so
	// the metricsFunctions[""] lookup inside would silently fail and zero out
	// its values if this ran.
	if len(filter.ResourceIds) == 0 && len(filter.MetricQueries) == 0 {
		metrics = combineMetricItemsAcrossResources(ctx, metrics, filter.Region, filter.ServiceName)
	}

	return providers.QueryMetricsResponse{
		Items:     metrics,
		StartDate: startTime,
		EndDate:   endTime,
		Step:      step,
	}, nil
}

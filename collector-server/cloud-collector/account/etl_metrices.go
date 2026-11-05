package account

import (
	"context"
	"errors"
	"fmt"
	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/config"
	"nudgebee/collector/cloud/providers"
	"nudgebee/collector/cloud/security"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/samber/lo"
)

type CloudAccountMetricsJob struct {
	JobId           string   `json:"job_id"`
	AccountId       string   `json:"account_id"`
	TenantId        string   `json:"tenant_id"`
	ServiceName     string   `json:"service_name"`
	Regions         []string `json:"regions"`
	StartDate       string   `json:"start_date"`
	EndDate         string   `json:"end_date"`
	TargetAccountId string   `json:"target_account_id,omitempty"`
}

// metriclessServiceNames lists cloud service_names whose resources have no
// time-series metrics to collect (governance / IAM / policy / security-plan /
// alerting-config control-plane objects). Enqueuing a metrics job for these
// wastes an MQ message, a worker slot, and a per-resource provider round-trip
// only to log "no metrics map found for service" and insert nothing — e.g. an
// Azure account with 250 policy assignments produced 250 empty QueryMetrics
// calls per run. Service names are matched case-insensitively. This mirrors the
// "no topology value" governance/observability-config denylist the knowledge
// graph already maintains (DefaultAzureServiceTypeFilter). It deliberately does
// NOT include types that DO expose metrics (e.g. microsoft.insights/components,
// microsoft.network/privateendpoints) — those are missing-mapping gaps, not
// metricless services.
var metriclessServiceNames = map[string]struct{}{
	// Azure governance / IAM / policy — control plane, no metrics
	"microsoft.authorization/policyassignments":    {},
	"microsoft.authorization/roleassignments":      {},
	"microsoft.authorization/policydefinitions":    {},
	"microsoft.authorization/policysetdefinitions": {},
	// Azure security plan / compliance — no metrics
	"microsoft.security/pricings": {},
	// Azure alerting / monitoring configuration objects — config, not monitored resources
	"microsoft.insights/metricalerts":        {},
	"microsoft.insights/actiongroups":        {},
	"microsoft.insights/scheduledqueryrules": {},
	"microsoft.insights/diagnosticsettings":  {},
	"microsoft.insights/datacollectionrules": {},
	"microsoft.monitor/accounts":             {},
	// Azure network control-plane — no metrics
	"microsoft.network/networkwatchers":          {},
	"microsoft.network/networkwatchers/flowlogs": {},
}

func isMetriclessService(serviceName string) bool {
	// Fast path: service_name values are already stored lowercase and trimmed, so
	// the raw lookup hits in the common case with zero allocations.
	if _, ok := metriclessServiceNames[serviceName]; ok {
		return true
	}
	_, ok := metriclessServiceNames[strings.ToLower(strings.TrimSpace(serviceName))]
	return ok
}

// metricIdentifierFor picks the identifier used to query CloudWatch metrics for a
// resource. For ECS/Fargate tasks and services, dimension building needs the full
// ARN (to derive ClusterName/ServiceName/TaskId), whereas resourse_id holds only the
// bare id/name — so return the ARN when available. Every other resource keeps using
// the bare resourse_id, unchanged.
func metricIdentifierFor(serviceName, resourceType, resourseId, arn string) string {
	if arn == "" {
		return resourseId
	}
	switch strings.ToLower(serviceName) {
	case "amazonecs", "awsfargate":
		switch strings.ToLower(resourceType) {
		case "task", "service":
			return arn
		}
	}
	return resourseId
}

func StoreMetricesForAllAccounts(ctx *security.RequestContext, targetAccountId string) {
	t0 := time.Now()
	ctx.GetLogger().Info("metrics: starting metrics job enqueuing for accounts", "targetAccountId", lo.Ternary(targetAccountId != "", targetAccountId, "all"))

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		ctx.GetLogger().Error("metrics: unable to get database manager", "error", err)
		return
	}

	accountTenantIds := map[string]string{}
	if targetAccountId != "" {
		// Fetch tenant for the target account
		var tenantId string
		err := dbms.QueryRowAndScan(&tenantId, "select tenant from cloud_accounts where id = $1 and status = 'active' and lower(cloud_provider) IN ('aws', 'azure', 'gcp', 'cloudfoundry')", targetAccountId)
		if err != nil {
			ctx.GetLogger().Error("metrics: unable to fetch tenant for target account", "accountId", targetAccountId, "error", err)
			return
		}
		accountTenantIds[targetAccountId] = tenantId
	} else {
		// Fetch all active cloud accounts (AWS, Azure, GCP)
		queryResponse := []map[string]any{}
		err := dbms.QueryAndScan(&queryResponse, "select id::text, tenant::text from cloud_accounts where status = 'active' and lower(cloud_provider) IN ('aws', 'azure', 'gcp', 'cloudfoundry')")
		if err != nil {
			ctx.GetLogger().Error("metrics: unable to fetch active accounts", "error", err)
			return
		}
		for _, qr := range queryResponse {
			accountTenantIds[qr["id"].(string)] = qr["tenant"].(string)
		}
	}

	if len(accountTenantIds) == 0 {
		ctx.GetLogger().Info("metrics: no active accounts found")
		return
	}
	ctx.GetLogger().Info("metrics: fetched active accounts", "count", len(accountTenantIds), "time", time.Since(t0).String())

	currentDate := time.Now().UTC()
	startDate := time.Date(currentDate.Year(), currentDate.Month(), currentDate.Day()-1, 0, 0, 0, 0, currentDate.Location())
	endDate := time.Date(currentDate.Year(), currentDate.Month(), currentDate.Day(), 0, 0, 0, 0, currentDate.Location())

	// Publish jobs to RabbitMQ
	publishedCount := 0
	failedCount := 0

	for accountId, tenantId := range accountTenantIds {
		// Fetch service-region combinations for this account
		queryResponse := []map[string]any{}
		err := dbms.QueryAndScan(&queryResponse, `select distinct cr.region, cr.service_name
		from cloud_resourses cr
		where cr.account = $1 and cr.is_active = true and cr.resourse_id is not null and cr.resourse_id != ''
		`, accountId)
		if err != nil {
			ctx.GetLogger().Error("metrics: unable to fetch resources", "error", err, "accountId", accountId)
			failedCount++
			continue
		}

		serviceRegions := map[string][]string{}
		skippedServices := map[string]struct{}{}
		for _, qr := range queryResponse {
			// Safe assertions: a NULL column comes back as a nil interface, and a
			// single-value assertion on that would panic.
			serviceName, okSvc := qr["service_name"].(string)
			region, okRegion := qr["region"].(string)
			if !okSvc || !okRegion || serviceName == "" || region == "" {
				continue
			}
			// Skip control-plane / governance service types that have no metrics to
			// collect, so we never publish a metrics job that can only insert nothing.
			if isMetriclessService(serviceName) {
				skippedServices[serviceName] = struct{}{}
				continue
			}
			if _, ok := serviceRegions[serviceName]; !ok {
				serviceRegions[serviceName] = []string{}
			}
			serviceRegions[serviceName] = append(serviceRegions[serviceName], region)
		}
		if len(skippedServices) > 0 {
			ctx.GetLogger().Debug("metrics: skipped metricless service types",
				"accountId", accountId, "count", len(skippedServices), "services", lo.Keys(skippedServices))
		}

		// Publish one job per service
		for serviceName, regions := range serviceRegions {
			job := CloudAccountMetricsJob{
				JobId:           uuid.New().String(),
				AccountId:       accountId,
				TenantId:        tenantId,
				ServiceName:     serviceName,
				Regions:         regions,
				StartDate:       startDate.Format(time.RFC3339),
				EndDate:         endDate.Format(time.RFC3339),
				TargetAccountId: targetAccountId,
			}
			err = common.MqPublish(config.Config.RabbitMqCloudAccountMetricsExchange, config.Config.RabbitMqCloudAccountMetricsQueue, job, common.MqPublishWithContext(ctx.GetContext()))
			if err != nil {
				ctx.GetLogger().Error("metrics: failed to publish job", "error", err, "accountId", accountId, "service", serviceName, "job_id", job.JobId)
				failedCount++
			} else {
				ctx.GetLogger().Debug("metrics: published job", "accountId", accountId, "service", serviceName, "job_id", job.JobId)
				publishedCount++
			}
		}
	}

	ctx.GetLogger().Info("metrics: finished enqueuing metrics jobs", "total_time", time.Since(t0).String(), "published", publishedCount, "failed", failedCount)
}

// ConsumeCloudAccountMetricsJobs starts a RabbitMQ consumer that processes cloud account metrics jobs
func ConsumeCloudAccountMetricsJobs(ctx *security.RequestContext, concurrency int) error {
	if concurrency <= 0 {
		concurrency = config.Config.CloudCollectorServerCostProcessingWorkersMax
		if concurrency <= 0 {
			concurrency = 1 // fallback default
		}
	}

	ctx.GetLogger().Info("metrics: starting cloud account metrics consumer", "concurrency", concurrency, "queue", config.Config.RabbitMqCloudAccountMetricsQueue, "exchange", config.Config.RabbitMqCloudAccountMetricsExchange)

	// Declare and bind the DLQ so failed/malformed messages routed via sendToDLQWithConfig
	// are retained for inspection instead of being silently discarded by the broker.
	if err := common.MqDeclareDLQ(config.Config.RabbitMqCloudAccountMetricsDLQExchange, config.Config.RabbitMqCloudAccountMetricsDLQQueue); err != nil {
		ctx.GetLogger().Error("metrics: failed to declare DLQ", "error", err)
	}

	processor := func(msgCtx context.Context, data []byte) error {
		var job CloudAccountMetricsJob
		err := common.UnmarshalJson(data, &job)
		if err != nil {
			// Permanent error - malformed message. Route to DLQ for inspection, then
			// ACK to prevent a poison-message loop.
			ctx.GetLogger().Error("metrics: failed to unmarshal job - sending to DLQ", "error", err, "data", string(data))
			sendToDLQWithConfig(ctx, data, "unmarshal_error", err,
				config.Config.RabbitMqCloudAccountMetricsDLQExchange,
				config.Config.RabbitMqCloudAccountMetricsDLQQueue,
			)
			return nil // Return nil to ACK and drop the message
		}

		// Create a new request context for this specific account. msgCtx carries
		// the trace context extracted from the consumed message's headers, so the
		// trace continues from the publisher into metrics ETL. Build it before any
		// job-level logging so those lines carry the stamped trace_id too.
		jobCtx := security.NewRequestContext(msgCtx, security.NewSecurityContextForSuperAdminWithTenant(job.TenantId), ctx.GetLogger().With("accountId", job.AccountId, "service", job.ServiceName, "job_id", job.JobId), ctx.GetTracer(), ctx.GetMeter())
		logger := jobCtx.GetLogger()
		logger.Info("metrics: processing metrics job")

		// Execute StoreMetrices logic
		_, err = StoreMetrices(jobCtx, job.AccountId, StoreMetricesRequest{
			ServiceName: job.ServiceName,
			Regions:     job.Regions,
			StartDate:   job.StartDate,
			EndDate:     job.EndDate,
		})
		if err != nil {
			// Send to DLQ instead of retrying indefinitely to prevent infinite retry loops
			// that accumulate memory from repeated CloudWatch API responses
			logger.Error("metrics: failed to store metrics - sending to DLQ", "error", err)
			sendToDLQWithConfig(jobCtx, data, "metrics_processing_error", err,
				config.Config.RabbitMqCloudAccountMetricsDLQExchange,
				config.Config.RabbitMqCloudAccountMetricsDLQQueue,
			)
			return nil // Return nil to ACK and remove from main queue
		}

		logger.Info("metrics: successfully processed metrics job")
		return nil
	}

	return common.MqConsume(
		config.Config.RabbitMqCloudAccountMetricsExchange,
		config.Config.RabbitMqCloudAccountMetricsQueue,
		config.Config.RabbitMqCloudAccountMetricsQueue,
		concurrency,
		processor,
	)
}

// normalizeMetricName converts cloud provider metric names to AWS-compatible format
// This ensures Azure and GCP metrics can be queried using the same GraphQL filters as AWS
func normalizeMetricName(provider, statistics, metricName string) string {
	if provider == "Azure" {
		// Azure-specific metric name mappings to match AWS naming conventions
		azureToAwsMetricMap := map[string]string{
			"percentage cpu":              "cpuutilization",
			"available memory bytes":      "memoryutilization",
			"available memory percentage": "memoryutilization",
			"network in total":            "networkin",
			"network out total":           "networkout",
			"disk read bytes":             "diskreadbytes",
			"disk write bytes":            "diskwritebytes",
			"disk read operations/sec":    "diskreadops",
			"disk write operations/sec":   "diskwriteops",
		}

		metricKey := strings.ToLower(metricName)
		if mappedName, ok := azureToAwsMetricMap[metricKey]; ok {
			return strings.ToLower(statistics) + "_" + mappedName
		}
	}

	if strings.EqualFold(provider, "gcp") {
		// GCP-specific metric name mappings to match AWS naming conventions
		gcpToAwsMetricMap := map[string]string{
			"cpu/utilization":              "cpuutilization",
			"uptime":                       "uptime",
			"disk/read_bytes_count":        "diskreadbytes",
			"disk/write_bytes_count":       "diskwritebytes",
			"network/received_bytes_count": "networkin",
			"network/sent_bytes_count":     "networkout",
			"memory/utilization":           "memoryutilization",
			"disk/bytes_used":              "diskbytesused",
			"disk/utilization":             "diskutilization",
			"network/connections":          "networkconnections",
		}

		metricKey := strings.ToLower(metricName)
		if mappedName, ok := gcpToAwsMetricMap[metricKey]; ok {
			return strings.ToLower(statistics) + "_" + mappedName
		}
	}

	// Fallback for unmapped metrics: normalize the name
	normalized := strings.ToLower(statistics + "_" + metricName)
	normalized = strings.ReplaceAll(normalized, " ", "")
	normalized = strings.ReplaceAll(normalized, "/", "")
	normalized = strings.ReplaceAll(normalized, "-", "")
	normalized = strings.ReplaceAll(normalized, "_", "")
	return normalized
}

func StoreMetrices(ctx *security.RequestContext, accountId string, query StoreMetricesRequest) (StoreMetricesResponse, error) {
	t0 := time.Now()
	account, provider, err := getAccount(ctx, accountId)
	if err != nil {
		ctx.GetLogger().Error("unable to fetch account", "error", err)
		return StoreMetricesResponse{
			Duration: time.Since(t0),
		}, err
	}
	cloudProvider, ok := providers.GetProvider(provider)
	if !ok {
		return StoreMetricesResponse{
			Duration: time.Since(t0),
		}, fmt.Errorf("provider not found")
	}

	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return StoreMetricesResponse{}, err
	}

	queryResponse := []map[string]any{}

	err = dbms.QueryAndScan(&queryResponse, `select cr.region, cr.service_name, cr.resourse_id::text, cr.type, cr.id::text, cr.meta::text, coalesce(cr.arn, '') as arn
	from cloud_resourses cr
	join cloud_accounts ca on cr.account = ca.id and ca.status = 'active' and cr.is_active = true
	where cr.account = $1 and lower(cr.service_name) = $2 and cr.resourse_id is not null and cr.resourse_id != ''
	`, accountId, strings.ToLower(query.ServiceName),
	)
	if err != nil {
		return StoreMetricesResponse{}, err
	}

	serviceResourceMap := map[string][]string{}
	resourceIdMap := map[string]string{}
	resourceMetaMap := map[string]map[string]any{} // Store metadata for each resource

	for _, qr := range queryResponse {
		region := qr["region"].(string)
		serviceName := qr["service_name"].(string)
		resourceId := qr["resourse_id"].(string)
		resourceType := qr["type"].(string)
		id := qr["id"].(string)
		arn := ""
		if a, ok := qr["arn"].(string); ok {
			arn = a
		}

		// Parse metadata JSON
		var meta map[string]any
		if metaStr, ok := qr["meta"].(string); ok && metaStr != "" {
			if err := common.UnmarshalJson([]byte(metaStr), &meta); err != nil {
				ctx.GetLogger().Warn("failed to unmarshal resource meta", "resourceId", resourceId, "error", err)
			} else {
				resourceMetaMap[resourceId] = meta
			}
		}

		// For ECS/Fargate tasks & services, CloudWatch dimension building requires the
		// full ARN (to derive ClusterName/ServiceName/TaskId), whereas resourse_id holds
		// only the bare id/name. Query metrics by ARN for those, but keep the DB join
		// keyed on both the ARN and the bare resourse_id so the provider's echoed
		// ResourceId maps back to the internal cloud_resource_id either way.
		identifier := metricIdentifierFor(serviceName, resourceType, resourceId, arn)

		key := serviceName + "::" + region + "::" + resourceType
		if _, ok := serviceResourceMap[key]; !ok {
			serviceResourceMap[key] = []string{}
		}
		serviceResourceMap[key] = append(serviceResourceMap[key], identifier)
		resourceIdMap[resourceId] = id
		if arn != "" {
			resourceIdMap[arn] = id
		}
	}

	currentDate := time.Now().UTC()
	// Default: Use last 24 hours of data
	startDate := time.Date(currentDate.Year(), currentDate.Month(), currentDate.Day()-1, 0, 0, 0, 0, currentDate.Location())
	endDate := time.Date(currentDate.Year(), currentDate.Month(), currentDate.Day(), 0, 0, 0, 0, currentDate.Location())
	if query.StartDate != "" {
		startDate, err = time.Parse(time.RFC3339, query.StartDate)
		if err != nil {
			return StoreMetricesResponse{}, err
		}
	}

	if query.EndDate != "" {
		endDate, err = time.Parse(time.RFC3339, query.EndDate)
		if err != nil {
			return StoreMetricesResponse{}, err
		}
	}

	// Use a map to deduplicate metrics by (cloud_resource_id, metric, timestamp)
	// This prevents PostgreSQL error: "ON CONFLICT DO UPDATE command cannot affect row a second time"
	//
	// Why duplicates occur:
	// 1. Cloud provider APIs may return the same metric point multiple times
	// 2. Multiple metric queries (e.g., different statistics) may overlap
	// 3. Batching logic may process the same resource multiple times
	//
	// PostgreSQL's ON CONFLICT DO UPDATE requires unique keys within a single INSERT batch.
	// By deduplicating first, we ensure each (resource_id, metric, timestamp) appears only once.
	dbDataMap := make(map[string]map[string]any)

	for service, resources := range serviceResourceMap {
		//split resources in batches of 10
		batches := lo.Chunk(resources, 10)
		serviceAndRegionAndType := strings.Split(service, "::")
		for _, batch := range batches {
			// Use 1-hour step for GCP to avoid query timeout (7-day range with 1-min step = too much data)
			// AWS/Azure can use 24-hour step for daily aggregates
			step := time.Hour * 24
			if strings.EqualFold(provider, "gcp") {
				step = time.Hour * 1 // 1-hour aggregation for GCP
			}

			metrices, err := cloudProvider.QueryMetrices(ctx, account, providers.QueryMetricsRequest{
				ResourceIds:  batch,
				ResourceType: serviceAndRegionAndType[2],
				ServiceName:  serviceAndRegionAndType[0],
				Region:       serviceAndRegionAndType[1],
				Step:         step,
				StartDate:    &startDate,
				EndDate:      &endDate,
			})
			if err != nil {
				// A service the collector has no metrics for is not a failure.
				if errors.Is(err, errors.ErrUnsupported) {
					ctx.GetLogger().Debug("metrics not supported for service", "service", serviceAndRegionAndType[0], "error", err)
					continue
				}
				ctx.GetLogger().Error("unable to fetch metrices", "error", err)
				continue
			}

			ctx.GetLogger().Info("metrics: received from provider",
				"service", serviceAndRegionAndType[0],
				"region", serviceAndRegionAndType[1],
				"resourceCount", len(batch),
				"metricsCount", len(metrices.Items))

			for _, m := range metrices.Items {
				if len(m.Timestamps) == 0 {
					continue
				}

				// Look up the cloud_resource_id from our database
				var resourceId *string
				if id, ok := resourceIdMap[m.ResourceId]; ok {
					resourceId = &id
				}

				// Skip metrics without a matching resource in our database
				if resourceId == nil {
					ctx.GetLogger().Debug("skipping metric for unknown resource",
						"resourceId", m.ResourceId,
						"metric", m.Name,
						"service", serviceAndRegionAndType[0])
					continue
				}

				tags := map[string]string{
					"service_name": serviceAndRegionAndType[0],
					"region":       serviceAndRegionAndType[1],
					"resource_id":  m.ResourceId,
				}
				tagsStr, err := common.MarshalJson(tags)
				if err != nil {
					return StoreMetricesResponse{}, err
				}

				// Check if this is Azure Available Memory Bytes metric - convert to utilization percentage
				isAzureMemoryBytes := provider == "Azure" && strings.Contains(strings.ToLower(m.Name), "available memory bytes")

				for i, t := range m.Timestamps {
					// Normalize metric name to match AWS format for GraphQL compatibility
					metricName := normalizeMetricName(provider, m.Statistics, m.Name)
					value := m.Values[i]

					// For Azure: Convert "Available Memory Bytes" to "Memory Utilization %"
					if isAzureMemoryBytes {
						var utilizationCalculated bool
						// Get total memory from VM metadata (InstanceTypeDetails matches AWS format)
						if meta, ok := resourceMetaMap[m.ResourceId]; ok {
							if instanceTypeDetails, ok := meta["InstanceTypeDetails"].(map[string]any); ok {
								if memInfo, ok := instanceTypeDetails["MemoryInfo"].(map[string]any); ok {
									if sizeInMiB, ok := memInfo["SizeInMiB"].(float64); ok && sizeInMiB > 0 {
										// Convert total memory from MiB to bytes
										totalMemoryBytes := sizeInMiB * 1024 * 1024

										// Calculate memory utilization percentage
										// Utilization % = (Total - Available) / Total * 100
										usedMemoryBytes := totalMemoryBytes - value
										memoryUtilizationPercent := (usedMemoryBytes / totalMemoryBytes) * 100

										// Store as percentage (0-100)
										value = memoryUtilizationPercent
										utilizationCalculated = true

										ctx.GetLogger().Debug("azure: converted memory bytes to percentage",
											"resourceId", m.ResourceId,
											"totalMemoryMiB", sizeInMiB,
											"availableBytes", m.Values[i],
											"utilizationPercent", value)
									}
								}
							}
						}

						if !utilizationCalculated {
							ctx.GetLogger().Warn("azure: could not calculate memory utilization due to missing or invalid metadata", "resourceId", m.ResourceId)
							continue // Skip this metric point as it cannot be correctly calculated
						}
					}

					// Create unique key for deduplication: resource_id + metric + timestamp
					timestampStr := t.Format(time.RFC3339)
					dedupeKey := fmt.Sprintf("%s|%s|%s", *resourceId, metricName, timestampStr)

					// Only keep the latest value if there are duplicates
					dbDataMap[dedupeKey] = map[string]any{
						"timestamp":         timestampStr,
						"metric":            metricName,
						"value":             value,
						"metric_type":       "g",
						"tags":              string(tagsStr),
						"id":                uuid.New().String(),
						"cloud_resource_id": resourceId,
						"cloud_account_id":  accountId,
						"tenant_id":         ctx.GetSecurityContext().GetTenantId(),
					}
				}
			}
		}
	}

	// Collect Performance Insights metrics for RDS instances
	for service, resources := range serviceResourceMap {
		serviceAndRegionAndType := strings.Split(service, "::")
		serviceName := serviceAndRegionAndType[0]
		region := serviceAndRegionAndType[1]
		resourceType := serviceAndRegionAndType[2]

		// Only collect PI metrics for RDS database instances
		if serviceName != "AmazonRDS" || resourceType != "db" {
			continue
		}

		// Split resources in batches of 10 (same as CloudWatch)
		batches := lo.Chunk(resources, 10)
		for _, batch := range batches {
			// Query Performance Insights metrics using the same QueryMetrices API
			// The AWS/PI namespace routes to the PI implementation via aws_rds.go
			piMetrics, err := cloudProvider.QueryMetrices(ctx, account, providers.QueryMetricsRequest{
				ResourceIds:     batch,
				ResourceType:    resourceType,
				ServiceName:     serviceName,
				MetricNamespace: "AWS/PI", // Routes to getAwsPerformanceInsightsMetrics()
				MetricNames:     []string{"db.load.avg"},
				Region:          region,
				Step:            time.Hour,
				StartDate:       &startDate,
				EndDate:         &endDate,
			})

			if err != nil {
				// PI might not be enabled on all instances - log but don't fail
				if strings.Contains(err.Error(), "Performance Insights not enabled") {
					ctx.GetLogger().Debug("Performance Insights not enabled", "service", service, "resources", batch)
				} else {
					ctx.GetLogger().Error("unable to fetch Performance Insights metrics", "error", err, "service", service)
				}
				continue
			}

			// Transform PI metrics to database format (same as CloudWatch)
			for _, m := range piMetrics.Items {
				if len(m.Timestamps) == 0 {
					continue
				}

				tags := map[string]string{
					"service_name": serviceName,
					"region":       region,
					"resource_id":  m.ResourceId,
				}
				tagsStr, err := common.MarshalJson(tags)
				if err != nil {
					ctx.GetLogger().Error("unable to marshal tags", "error", err)
					continue
				}

				var resourceId *string
				if id, ok := resourceIdMap[m.ResourceId]; ok {
					resourceId = &id
				}
				// Skip PI metrics whose resource isn't in our DB yet (mirrors CloudWatch guard above).
				if resourceId == nil {
					ctx.GetLogger().Debug("skipping PI metric for unknown resource",
						"resourceId", m.ResourceId,
						"metric", m.Name,
						"service", service)
					continue
				}

				// Add PI metric data points
				for i, t := range m.Timestamps {
					// Normalize metric name for consistency
					metricName := normalizeMetricName(provider, m.Statistics, m.Name)

					// Create unique key for deduplication: resource_id + metric + timestamp
					timestampStr := t.Format(time.RFC3339)
					dedupeKey := fmt.Sprintf("%s|%s|%s", *resourceId, metricName, timestampStr)

					// Only keep the latest value if there are duplicates
					dbDataMap[dedupeKey] = map[string]any{
						"timestamp":         timestampStr,
						"metric":            metricName,
						"value":             m.Values[i],
						"metric_type":       "g",
						"tags":              string(tagsStr),
						"id":                uuid.New().String(),
						"cloud_resource_id": resourceId,
						"cloud_account_id":  accountId,
						"tenant_id":         ctx.GetSecurityContext().GetTenantId(),
					}
				}
			}
		}
	}

	// Convert deduplicated map to slice for batch insert
	dbData := make([]map[string]any, 0, len(dbDataMap))
	for _, data := range dbDataMap {
		dbData = append(dbData, data)
	}

	if len(dbData) > 0 {
		ctx.GetLogger().Info("metrics: inserting data into database", "count", len(dbData), "deduplicated_from", len(dbDataMap))

		// Log sample data for debugging
		if len(dbData) > 0 {
			ctx.GetLogger().Debug("metrics: sample data", "first_row", dbData[0])
		}

		_, err = dbms.NamedExec(`insert into cloud_resource_metrics (timestamp, metric, value, metric_type, tags, id, cloud_resource_id, cloud_account_id, tenant_id)
			values (:timestamp, :metric, :value, :metric_type, :tags, :id, :cloud_resource_id, :cloud_account_id, :tenant_id)
			on conflict (cloud_resource_id, metric, timestamp)
				do update set value = excluded.value
			`, dbData)
		if err != nil {
			ctx.GetLogger().Error("unable to insert metrices", "error", err)
			return StoreMetricesResponse{}, err
		}

		ctx.GetLogger().Info("metrics: successfully inserted data into database", "count", len(dbData))
	} else {
		ctx.GetLogger().Warn("metrics: no data to insert", "reason", "dbData is empty")
	}

	return StoreMetricesResponse{
		Duration: time.Since(t0),
		Count:    len(dbData),
	}, nil
}

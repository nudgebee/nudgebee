package gcloud

import (
	"errors"
	"fmt"
	"nudgebee/collector/cloud/providers"
	"nudgebee/collector/cloud/providers/constants"
	"regexp"
	"strings"

	run "cloud.google.com/go/run/apiv2"
	"cloud.google.com/go/run/apiv2/runpb"
	"google.golang.org/api/iterator"
)

const ServiceNameRun = "Cloud Run"

// redisHostPattern validates a normalized Redis endpoint host (IPv4 or DNS name),
// filtering out non-host env values (booleans, numbers) that happen to sit on a
// REDIS/CACHE-named variable.
var redisHostPattern = regexp.MustCompile(`^[a-zA-Z0-9]([a-zA-Z0-9.\-]*[a-zA-Z0-9])?$`)

type cloudRunService struct{}

func (s *cloudRunService) GetMetrices(ctx providers.CloudProviderContext, account providers.Account, filter providers.QueryMetricsRequest) (providers.QueryMetricsResponse, error) {
	// Query Cloud Monitoring metrics for Cloud Run
	return getGcloudMonitoringMetrics(ctx, account, filter)
}

func (s *cloudRunService) GetResources(ctx providers.CloudProviderContext, account providers.Account, region string) ([]providers.Resource, error) {
	session, err := getGcloudSessionFromAccount(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("failed to get gcloud session: %w", err)
	}

	client, err := run.NewServicesClient(ctx.GetContext(), session.Opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create Cloud Run client: %w", err)
	}
	defer func() {
		if cerr := client.Close(); cerr != nil {
			ctx.GetLogger().Error("failed to close Cloud Run client", "error", cerr)
		}
	}()

	var resources []providers.Resource

	// List all Cloud Run services in the project
	req := &runpb.ListServicesRequest{
		Parent: fmt.Sprintf("projects/%s/locations/-", session.ProjectId),
	}

	it := client.ListServices(ctx.GetContext(), req)
	for {
		service, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			RecordGCPPermissionError(ctx, err)
			if isGCPPermissionOrNotFoundError(err) {
				ctx.GetLogger().Warn("skipping Cloud Run — API disabled or permission denied", "error", err)
				break
			}
			ctx.GetLogger().Error("failed to list Cloud Run services", "error", err)
			break
		}

		resource := runServiceToResource(service, session.ProjectId)
		resources = append(resources, resource)
	}

	ctx.GetLogger().Info("retrieved Cloud Run services", "count", len(resources), "projectId", session.ProjectId)
	return resources, nil
}

func runServiceToResource(service *runpb.Service, projectId string) providers.Resource {
	// Extract location from service name (format: projects/{project}/locations/{location}/services/{service})
	parts := strings.Split(service.Name, "/")
	location := "global"
	serviceName := service.Name
	if len(parts) >= 6 {
		location = parts[3]
		serviceName = parts[5]
	}

	// Get service URL
	serviceUrl := service.Uri

	// Get container image
	containerImage := ""
	if service.Template != nil && len(service.Template.Containers) > 0 {
		containerImage = service.Template.Containers[0].Image
	}

	// Get resource limits
	cpuLimit := ""
	memoryLimit := ""
	if service.Template != nil && len(service.Template.Containers) > 0 {
		resources := service.Template.Containers[0].Resources
		if resources != nil {
			// ResourceRequirements has Limits map
			if resources.Limits != nil {
				if cpu, ok := resources.Limits["cpu"]; ok {
					cpuLimit = cpu
				}
				if mem, ok := resources.Limits["memory"]; ok {
					memoryLimit = mem
				}
			}
		}
	}

	// Get scaling configuration
	minInstances := int32(0)
	maxInstances := int32(100)
	if service.Template != nil && service.Template.Scaling != nil {
		minInstances = service.Template.Scaling.MinInstanceCount
		maxInstances = service.Template.Scaling.MaxInstanceCount
	}

	// Get ingress settings
	ingress := "INGRESS_TRAFFIC_ALL"
	if service.Ingress != runpb.IngressTraffic_INGRESS_TRAFFIC_UNSPECIFIED {
		ingress = service.Ingress.String()
	}

	// Get traffic allocation
	trafficInfo := make(map[string]interface{})
	for i, traffic := range service.Traffic {
		trafficInfo[fmt.Sprintf("target_%d", i)] = map[string]interface{}{
			"revision": traffic.Revision,
			"percent":  traffic.Percent,
			"type":     traffic.Type.String(),
		}
	}

	// Use service name only as resource ID (matches GCP Monitoring service_name label)
	// The full path is like: projects/my-project/locations/us-central1/services/my-service
	resourceId := serviceName
	selfLink := service.Name

	// Tags/Labels
	tags := make(map[string][]string)
	for key, value := range service.Labels {
		tags[key] = []string{value}
	}

	// Runtime service account (the identity the service runs as)
	serviceAccount := ""
	if service.Template != nil {
		serviceAccount = service.Template.ServiceAccount
	}

	// Secret Manager secrets referenced by the service (env secretKeyRef + volume secrets)
	secretRefs := extractRunSecretRefs(service)

	// Plain-value Redis/Memorystore endpoints from env (host of REDIS/CACHE-named
	// or :6379 env vars). Lets the KG link this service to the Memorystore Cache
	// node with the matching host. Secret-bound endpoints are unavailable here.
	redisEndpoints := extractRunRedisEndpoints(service)

	// Meta information
	meta := map[string]interface{}{
		"url":              serviceUrl,
		"container_image":  containerImage,
		"service_account":  serviceAccount,
		"secrets":          secretRefs,
		"redis_endpoints":  redisEndpoints,
		"cpu_limit":        cpuLimit,
		"memory_limit":     memoryLimit,
		"min_instances":    minInstances,
		"max_instances":    maxInstances,
		"ingress":          ingress,
		"traffic":          trafficInfo,
		"generation":       service.Generation,
		"latest_ready_rev": service.LatestReadyRevision,
		"latest_created":   service.LatestCreatedRevision,
		"selfLink":         selfLink,
	}

	// Determine status
	status := providers.ResourceStatusUnknown
	if service.TerminalCondition != nil {
		conditionState := service.TerminalCondition.State.String()
		if conditionState == "CONDITION_SUCCEEDED" || conditionState == "READY" {
			status = providers.ResourceStatusActive
		} else {
			status = providers.ResourceStatusInactive
		}
	}

	return providers.Resource{
		Id:          resourceId, // Service name only (matches GCP Monitoring service_name)
		Name:        serviceName,
		Type:        "run.googleapis.com/Service",
		Arn:         selfLink, // Full path for ARN
		ServiceName: ServiceNameRun,
		Status:      status,
		Region:      location,
		Tags:        tags,
		Meta:        meta,
		CreatedAt:   service.CreateTime.AsTime(),
	}
}

func (s *cloudRunService) GetRecommendations(ctx providers.CloudProviderContext, account providers.Account, filter providers.ListRecommendationsRequest, existingResources []providers.Resource) ([]providers.Recommendation, error) {
	recommendations := []providers.Recommendation{}

	// Load GCP alarm templates for Cloud Run
	runAlarmTemplates, err := LoadGCPAlarmTemplates(ServiceNameRun)
	if err != nil {
		ctx.GetLogger().Warn("Failed to load GCP Cloud Run alarm templates", "error", err)
		runAlarmTemplates = []providers.AlarmTemplate{} // Continue with other recommendations
	}

	for _, resource := range existingResources {
		if resource.ServiceName != ServiceNameRun {
			continue
		}

		// resource.Id is the plain service name, matching the GCP Monitoring
		// service_name label on cloud_run_revision (see runServiceToResource)
		resourceFilter := GetResourceFilterForService(ServiceNameRun, resource.Id)

		// Check for missing Cloud Monitoring alert policies
		for _, template := range runAlarmTemplates {
			isMissing, err := IsAlarmMissing(resource, template, resourceFilter)
			if errors.Is(err, ErrAlertPoliciesUnknown) {
				recommendations = append(recommendations, providers.UnevaluatedRecommendation(template.Name, providers.RecommendationCategoryConfiguration, resource))
				continue
			}
			if err != nil {
				ctx.GetLogger().Warn("Failed to check if alarm is missing", "error", err, "template", template.Name)
				continue
			}

			if !isMissing {
				// Alarm already exists, skip
				continue
			}

			threshold := calculateGCPRunThreshold(resource, template)

			// Build alarm configuration for the recommendation data
			alarmConfig := buildGCPAlarmConfig(resource, template, threshold, []providers.AlarmDimension{
				{Name: "service_name", Value: resource.Id},
			})

			recommendations = append(recommendations, providers.Recommendation{
				CategoryName: providers.RecommendationCategoryConfiguration,
				RuleName:     template.Name,
				Severity:     providers.RecommendationSeverityFromString(template.Severity),
				Savings:      0,
				Data: map[string]any{
					"service_id":     resource.Id,
					"service_name":   resource.Name,
					"service_region": resource.Region,
					"max_instances":  resource.Meta["max_instances"],
					"metric_name":    template.Configuration.MetricName,
					"threshold":      threshold,
					"alarm_config":   alarmConfig,
					"alarm_type":     template.AlarmType,
					"reason":         template.Description,
					"metric_type":    template.MetricType,
					"project_id":     account.AccountNumber,
				},
				Action:              providers.RecommendationActionModify,
				ResourceServiceName: resource.ServiceName,
				ResourceId:          resource.Id,
				ResourceType:        resource.Type,
				ResourceRegion:      resource.Region,
			})
		}

		// Recommendation 1: Check if service has no labels
		if len(resource.Tags) == 0 {
			recommendations = append(recommendations, providers.Recommendation{
				CategoryName:        providers.RecommendationCategoryConfiguration,
				RuleName:            constants.GCPRunNoLabels,
				Severity:            providers.RecommendationSeverityLow,
				Savings:             0,
				Action:              providers.RecommendationActionModify,
				Data:                map[string]any{"service_id": resource.Id},
				ResourceServiceName: resource.ServiceName,
				ResourceId:          resource.Id,
				ResourceType:        resource.Type,
				ResourceRegion:      resource.Region,
			})
		}

		// Recommendation 2: Check for min_instances > 0 (always running)
		if minInstances, ok := resource.Meta["min_instances"].(int32); ok && minInstances > 0 {
			estimatedSavings := float64(minInstances) * 30.0 // Rough estimate: $30/month per idle instance
			recommendations = append(recommendations, providers.Recommendation{
				CategoryName:        providers.RecommendationCategoryRightSizing,
				RuleName:            "gcp_run_always_on",
				Severity:            providers.RecommendationSeverityMedium,
				Savings:             estimatedSavings,
				Action:              providers.RecommendationActionModify,
				Data:                map[string]any{"service_id": resource.Id, "min_instances": minInstances, "recommended": 0},
				ResourceServiceName: resource.ServiceName,
				ResourceId:          resource.Id,
				ResourceType:        resource.Type,
				ResourceRegion:      resource.Region,
			})
		}

		// Recommendation 3: Check for public ingress
		if ingress, ok := resource.Meta["ingress"].(string); ok && ingress == "INGRESS_TRAFFIC_ALL" {
			recommendations = append(recommendations, providers.Recommendation{
				CategoryName:        providers.RecommendationCategorySecurity,
				RuleName:            "gcp_run_public_ingress",
				Severity:            providers.RecommendationSeverityMedium,
				Savings:             0,
				Action:              providers.RecommendationActionModify,
				Data:                map[string]any{"service_id": resource.Id, "current_ingress": ingress},
				ResourceServiceName: resource.ServiceName,
				ResourceId:          resource.Id,
				ResourceType:        resource.Type,
				ResourceRegion:      resource.Region,
			})
		}

		// Recommendation 4: Check for high memory allocation
		if memLimit, ok := resource.Meta["memory_limit"].(string); ok && memLimit != "" {
			// Parse memory (e.g., "512Mi", "2Gi") and check if > 1024 MB (1 GB)
			memMB, err := parseMemoryToMB(memLimit)
			if err == nil && memMB > 1024 {
				recommendations = append(recommendations, providers.Recommendation{
					CategoryName:        providers.RecommendationCategoryRightSizing,
					RuleName:            "gcp_run_high_memory",
					Severity:            providers.RecommendationSeverityLow,
					Savings:             10.0,
					Action:              providers.RecommendationActionModify,
					Data:                map[string]any{"service_id": resource.Id, "current_memory": memLimit, "current_memory_mb": memMB, "recommended_size": "Review actual usage"},
					ResourceServiceName: resource.ServiceName,
					ResourceId:          resource.Id,
					ResourceType:        resource.Type,
					ResourceRegion:      resource.Region,
				})
			}
		}

		// Recommendation 5: Check if service is not serving traffic
		if resource.Status != providers.ResourceStatusActive {
			recommendations = append(recommendations, providers.Recommendation{
				CategoryName:        providers.RecommendationCategoryConfiguration,
				RuleName:            "gcp_run_not_ready",
				Severity:            providers.RecommendationSeverityHigh,
				Savings:             0,
				Action:              providers.RecommendationActionModify,
				Data:                map[string]any{"service_id": resource.Id, "state": resource.Status},
				ResourceServiceName: resource.ServiceName,
				ResourceId:          resource.Id,
				ResourceType:        resource.Type,
				ResourceRegion:      resource.Region,
			})
		}
	}

	return recommendations, nil
}

// calculateGCPRunThreshold calculates the alarm threshold for a Cloud Run service.
// When the template carries default_percentage, the threshold is that fraction of
// the service's own max_instances (instance-count ceiling alert) — a fixed number
// would be wrong for both a max_instances=10 and a max_instances=1000 service.
// Falls back to the template default when max_instances is unavailable.
func calculateGCPRunThreshold(resource providers.Resource, template providers.AlarmTemplate) float64 {
	rules := template.ThresholdRules
	if rules.DefaultPercentage > 0 {
		if maxInstances, ok := metaNumber(resource.Meta, "max_instances"); ok && maxInstances > 0 {
			return maxInstances * rules.DefaultPercentage
		}
	}
	return rules.Default
}

// metaNumber reads a numeric Meta value regardless of the concrete type it
// arrived as: int32 fresh from the GCP SDK, float64 after a JSON round-trip
// through the resource store.
func metaNumber(meta map[string]interface{}, key string) (float64, bool) {
	switch v := meta[key].(type) {
	case int32:
		return float64(v), true
	case int64:
		return float64(v), true
	case int:
		return float64(v), true
	case float64:
		return v, true
	}
	return 0, false
}

func (s *cloudRunService) ApplyRecommendation(ctx providers.CloudProviderContext, account providers.Account, recommendation providers.Recommendation) error {
	session, err := getGcloudSessionFromAccount(ctx, account)
	if err != nil {
		return fmt.Errorf("failed to get gcloud session: %w", err)
	}

	client, err := run.NewServicesClient(ctx.GetContext(), session.Opts...)
	if err != nil {
		return fmt.Errorf("failed to create Cloud Run client: %w", err)
	}
	defer func() {
		if cerr := client.Close(); cerr != nil {
			ctx.GetLogger().Error("failed to close Cloud Run client", "error", cerr)
		}
	}()

	switch recommendation.RuleName {
	case constants.GCPRunNoLabels:
		return fmt.Errorf("automatic label addition not yet implemented - please add labels manually via GCP console or gcloud CLI")

	case "gcp_run_always_on":
		return fmt.Errorf("automatic scaling configuration not yet implemented - please adjust min_instances manually via GCP console")

	case "gcp_run_public_ingress":
		return fmt.Errorf("ingress configuration changes require manual review - please configure via GCP console")

	case "gcp_run_high_memory":
		return fmt.Errorf("automatic memory adjustment not yet implemented - please adjust memory allocation manually via GCP console")

	case "gcp_run_not_ready":
		return fmt.Errorf("service state issues require manual investigation - check deployment logs in GCP console")

	default:
		return fmt.Errorf("unknown recommendation rule: %s", recommendation.RuleName)
	}
}

func (s *cloudRunService) ApplyCommand(ctx providers.CloudProviderContext, account providers.Account, command providers.ApplyCommandRequest) (providers.ApplyCommandResponse, error) {
	session, err := getGcloudSessionFromAccount(ctx, account)
	if err != nil {
		return providers.ApplyCommandResponse{}, fmt.Errorf("failed to get gcloud session: %w", err)
	}

	client, err := run.NewServicesClient(ctx.GetContext(), session.Opts...)
	if err != nil {
		return providers.ApplyCommandResponse{}, fmt.Errorf("failed to create Cloud Run client: %w", err)
	}
	defer func() {
		if cerr := client.Close(); cerr != nil {
			ctx.GetLogger().Error("failed to close Cloud Run client", "error", cerr)
		}
	}()

	switch command.Command {
	case "delete":
		serviceName, ok := command.Args["service_name"].(string)
		if !ok || serviceName == "" {
			return providers.ApplyCommandResponse{}, fmt.Errorf("service_name arg required")
		}

		// Check if location is provided, otherwise use default
		location, ok := command.Args["location"].(string)
		if !ok || location == "" {
			location = "us-central1" // default location
		}

		fullName := fmt.Sprintf("projects/%s/locations/%s/services/%s", session.ProjectId, location, serviceName)

		req := &runpb.DeleteServiceRequest{
			Name: fullName,
		}

		op, err := client.DeleteService(ctx.GetContext(), req)
		if err != nil {
			return providers.ApplyCommandResponse{}, fmt.Errorf("failed to initiate service deletion: %w", err)
		}

		// Wait for operation to complete
		_, err = op.Wait(ctx.GetContext())
		if err != nil {
			return providers.ApplyCommandResponse{}, fmt.Errorf("service deletion failed: %w", err)
		}

		return providers.ApplyCommandResponse{
			Success: true,
			Message: fmt.Sprintf("Successfully deleted service %s", serviceName),
		}, nil

	default:
		return providers.ApplyCommandResponse{}, fmt.Errorf("unknown command: %s", command.Command)
	}
}

func (s *cloudRunService) GetLogFilter(_ providers.CloudProviderContext, _ providers.Account, resourceId string) string {
	if resourceId == "" {
		return `resource.type="cloud_run_revision"`
	}
	return fmt.Sprintf(`resource.type="cloud_run_revision" resource.labels.service_name="%s"`, resourceId)
}

// extractRunSecretRefs returns the short names of Secret Manager secrets a Cloud Run
// service references — via env vars (valueSource.secretKeyRef) and secret volumes.
func extractRunSecretRefs(service *runpb.Service) []string {
	if service.GetTemplate() == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	add := func(secret string) {
		if secret == "" {
			return
		}
		parts := strings.Split(secret, "/")
		name := parts[len(parts)-1] // full path "projects/p/secrets/NAME" → NAME
		if name != "" && !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, c := range service.GetTemplate().GetContainers() {
		for _, e := range c.GetEnv() {
			if skr := e.GetValueSource().GetSecretKeyRef(); skr != nil {
				add(skr.GetSecret())
			}
		}
	}
	for _, v := range service.GetTemplate().GetVolumes() {
		if sv := v.GetSecret(); sv != nil {
			add(sv.GetSecret())
		}
	}
	return out
}

// extractRunRedisEndpoints returns the unique host(s) of Redis/Memorystore
// endpoints configured as *plain* env values on a Cloud Run service (e.g.
// "10.40.243.4:6379" on CBP_RESPONSE_CACHE_REDIS_URL). Only env vars whose name
// mentions REDIS/CACHE or whose value carries the default Redis port are
// considered, and only plain values — secret-bound endpoints (secretKeyRef) are
// unreadable and skipped. Hosts are normalized (scheme/creds/port/path stripped)
// so they match the Memorystore instance host captured by the memorystore lister.
func extractRunRedisEndpoints(service *runpb.Service) []string {
	if service.GetTemplate() == nil {
		return nil
	}
	seen := make(map[string]bool)
	var out []string
	for _, c := range service.GetTemplate().GetContainers() {
		for _, e := range c.GetEnv() {
			host := redisHostFromEnv(e.GetName(), e.GetValue())
			if host != "" && !seen[host] {
				seen[host] = true
				out = append(out, host)
			}
		}
	}
	return out
}

// redisHostFromEnv returns the normalized Redis host for a single env var, or ""
// when it is not a plain Redis/Memorystore endpoint we can use.
func redisHostFromEnv(name, val string) string {
	if val == "" {
		return "" // empty or secretKeyRef-backed → host unavailable
	}
	upper := strings.ToUpper(name)
	if !strings.Contains(upper, "REDIS") && !strings.Contains(upper, "CACHE") && !strings.Contains(val, ":6379") {
		return ""
	}
	host := normalizeRedisHost(val)
	if host == "" || !redisHostPattern.MatchString(host) || !strings.Contains(host, ".") {
		return "" // reject non-host values (booleans, bare numbers)
	}
	return host
}

// normalizeRedisHost reduces a Redis connection string to its bare host by
// stripping any scheme, credentials, port and path. Assumes IPv4/DNS hosts
// (Memorystore endpoints), not bracketed IPv6.
func normalizeRedisHost(val string) string {
	v := strings.TrimSpace(val)
	if i := strings.Index(v, "://"); i >= 0 {
		v = v[i+3:]
	}
	if at := strings.LastIndex(v, "@"); at >= 0 {
		v = v[at+1:]
	}
	if i := strings.IndexAny(v, "/?"); i >= 0 {
		v = v[:i]
	}
	if i := strings.LastIndex(v, ":"); i >= 0 {
		v = v[:i]
	}
	return strings.TrimSpace(v)
}

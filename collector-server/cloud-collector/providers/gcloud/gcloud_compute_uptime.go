package gcloud

import (
	"fmt"
	"nudgebee/collector/cloud/providers"
	"path"
	"slices"
	"strings"

	monitoring "cloud.google.com/go/monitoring/apiv3/v2"
	"cloud.google.com/go/monitoring/apiv3/v2/monitoringpb"
	"google.golang.org/api/iterator"
)

const (
	computeUptimeTemplateName = "gcp_compute_uptime_check_alarm_missing"

	uptimeURLResourceType   = "uptime_url"
	uptimeInstanceType      = "gce_instance"
	uptimeCheckIDLabel      = "check_id"
	uptimeFailedCheckCount  = "REDUCE_COUNT_FALSE"
	uptimeGroupByResource   = "resource.label.*"
	gkeNodeLabel            = "goog-gke-node"
	computeUptimeNoCheckMsg = "No uptime check targets this instance. Create one in Cloud Monitoring so its availability is verified from outside; an alert can then be added from here."
)

// uptimeCheck is an uptime check aimed at one monitored resource. Checks aimed
// at a group or a private service have no single target and are not listed.
type uptimeCheck struct {
	id            string
	resourceType  string
	instanceID    string
	host          string
	periodSeconds int
}

// computeUptimeCoverage is what a scan needs to judge every instance.
type computeUptimeCoverage struct {
	checks   []uptimeCheck
	policies []*monitoringpb.AlertPolicy
}

type computeUptimeCoverageQuery func() (computeUptimeCoverage, error)

func listComputeUptimeCoverage(ctx providers.CloudProviderContext, account providers.Account) (computeUptimeCoverage, error) {
	checks, err := listUptimeChecks(ctx, account)
	if err != nil {
		return computeUptimeCoverage{}, err
	}
	policies, err := fetchAlertPoliciesOnce(ctx, account)
	if err != nil {
		return computeUptimeCoverage{}, err
	}
	return computeUptimeCoverage{checks: checks, policies: policies}, nil
}

func listUptimeChecks(ctx providers.CloudProviderContext, account providers.Account) ([]uptimeCheck, error) {
	session, err := getGcloudSessionFromAccount(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("failed to get gcloud session: %w", err)
	}

	client, err := monitoring.NewUptimeCheckClient(ctx.GetContext(), session.Opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create uptime check client: %w", err)
	}
	defer func() {
		if cerr := client.Close(); cerr != nil {
			ctx.GetLogger().Warn("failed to close uptime check client", "error", cerr)
		}
	}()

	var checks []uptimeCheck
	it := client.ListUptimeCheckConfigs(ctx.GetContext(), &monitoringpb.ListUptimeCheckConfigsRequest{
		Parent: fmt.Sprintf("projects/%s", session.ProjectId),
	})
	for {
		config, err := it.Next()
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("failed to list uptime checks: %w", err)
		}
		if check, ok := uptimeCheckFromConfig(config); ok {
			checks = append(checks, check)
		}
	}
	// Create Alarm uses the first check, so its choice must not change between scans.
	slices.SortFunc(checks, func(a, b uptimeCheck) int { return strings.Compare(a.id, b.id) })
	return checks, nil
}

func uptimeCheckFromConfig(config *monitoringpb.UptimeCheckConfig) (uptimeCheck, bool) {
	target := config.GetMonitoredResource()
	if target == nil {
		return uptimeCheck{}, false
	}
	return uptimeCheck{
		id:            path.Base(config.GetName()),
		resourceType:  target.GetType(),
		instanceID:    target.GetLabels()["instance_id"],
		host:          target.GetLabels()["host"],
		periodSeconds: int(config.GetPeriod().GetSeconds()),
	}, true
}

// targets matches on exact identity only. A DNS name is not resolved: one name
// can front many instances, and matching it would cover unrelated ones.
func (c uptimeCheck) targets(resource providers.Resource) bool {
	switch c.resourceType {
	case uptimeInstanceType:
		return c.instanceID != "" && c.instanceID == resource.Id
	case uptimeURLResourceType:
		if c.host == "" {
			return false
		}
		hostname, _ := resource.Meta["hostname"].(string)
		return strings.EqualFold(c.host, hostname) || slices.Contains(computeExternalIPs(resource), c.host)
	default:
		return false
	}
}

func (c computeUptimeCoverage) checksFor(resource providers.Resource) []uptimeCheck {
	var matched []uptimeCheck
	for _, check := range c.checks {
		if check.targets(resource) {
			matched = append(matched, check)
		}
	}
	return matched
}

// alerted reports whether an enabled policy watches the check. matchCondition
// accepts a policy naming this check or none at all, and refuses any other
// selector, so a policy on a different check does not count.
func (c computeUptimeCoverage) alerted(check uptimeCheck, template providers.AlarmTemplate) bool {
	checkFilter := metricLabelClause(uptimeCheckIDLabel, check.id)
	for _, policy := range c.policies {
		for _, condition := range policy.GetConditions() {
			if matchCondition(condition, template, checkFilter) {
				return true
			}
		}
	}
	return false
}

// computeExternalIPs reads the external IPv4 addresses from resource meta, whose
// keys come from the Go JSON tags on computepb.Instance.
func computeExternalIPs(resource providers.Resource) []string {
	var ips []string
	interfaces, _ := resource.Meta["network_interfaces"].([]interface{})
	for _, rawInterface := range interfaces {
		networkInterface, _ := rawInterface.(map[string]interface{})
		accessConfigs, _ := networkInterface["access_configs"].([]interface{})
		for _, rawConfig := range accessConfigs {
			accessConfig, _ := rawConfig.(map[string]interface{})
			if ip, _ := accessConfig["nat_i_p"].(string); ip != "" {
				ips = append(ips, ip)
			}
		}
	}
	return ips
}

// shouldHaveUptimeCheck limits the "no check" finding to instances an outside
// probe can reach and whose availability is not managed for them.
func shouldHaveUptimeCheck(resource providers.Resource) bool {
	if _, isGKENode := resource.Tags[gkeNodeLabel]; isGKENode {
		return false
	}
	return len(computeExternalIPs(resource)) > 0
}

func computeUptimeAlarmConfig(resource providers.Resource, template providers.AlarmTemplate, threshold float64, check uptimeCheck) providers.AlarmCreationConfig {
	config := buildGCPAlarmConfig(resource, template, threshold, nil)
	config.ResourceType = check.resourceType
	config.MetricLabelFilters = map[string]string{uptimeCheckIDLabel: check.id}
	// A window shorter than the check's own period would hold no data.
	config.Period = max(config.Period, check.periodSeconds)
	config.CrossSeriesReducer = uptimeFailedCheckCount
	config.GroupByFields = []string{uptimeGroupByResource}
	return config
}

// computeUptimeRecommendations judges every instance against the project's
// uptime checks. If they cannot be read, each instance gets an unevaluated
// placeholder so the findings it already has are left as they are.
func computeUptimeRecommendations(ctx providers.CloudProviderContext, account providers.Account, template providers.AlarmTemplate, resources []providers.Resource, query computeUptimeCoverageQuery) []providers.Recommendation {
	instances := slices.DeleteFunc(slices.Clone(resources), func(r providers.Resource) bool {
		return r.ServiceName != ServiceNameCompute
	})
	if len(instances) == 0 {
		return nil
	}

	var recommendations []providers.Recommendation
	coverage, err := query()
	if err != nil {
		RecordGCPPermissionError(ctx, err)
		ctx.GetLogger().Warn("gcp: unable to read uptime checks, uptime rule not evaluated", "error", err, "instances", len(instances))
		for _, instance := range instances {
			recommendations = append(recommendations, providers.UnevaluatedRecommendation(
				template.Name, providers.RecommendationCategoryConfiguration, instance))
		}
		return recommendations
	}

	for _, instance := range instances {
		threshold := calculateGCPThreshold(instance, template)
		checks := coverage.checksFor(instance)
		if len(checks) == 0 {
			if shouldHaveUptimeCheck(instance) {
				recommendation := computeAlarmRecommendation(instance, account, template, threshold)
				recommendation.Data["reason"] = computeUptimeNoCheckMsg
				recommendations = append(recommendations, recommendation)
			}
			continue
		}
		if slices.ContainsFunc(checks, func(check uptimeCheck) bool { return coverage.alerted(check, template) }) {
			continue
		}
		recommendation := computeAlarmRecommendation(instance, account, template, threshold)
		recommendation.Data["alarm_config"] = computeUptimeAlarmConfig(instance, template, threshold, checks[0])
		recommendations = append(recommendations, recommendation)
	}
	return recommendations
}

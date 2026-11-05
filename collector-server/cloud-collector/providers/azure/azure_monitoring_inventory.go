package azure

import (
	"errors"
	"fmt"
	"nudgebee/collector/cloud/config"
	"nudgebee/collector/cloud/providers"
	"sort"
	"strings"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/monitor/armmonitor"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/network/armnetwork"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/resources/armresources"
)

// Monitoring inventory: the Azure resources the Knowledge Graph follows telemetry
// through — flow logs, data collection rules (with the resources associated with
// them), App Insights components and Azure Monitor workspaces.
//
// Every one is gated by azure_monitoring_inventory_enabled. Off, GetResources
// returns errors.ErrUnsupported — what an unregistered service returns — so
// StoreResources neither upserts nor archives: rows (including billing rows of
// the same type) stay exactly as they are. Removing a service from
// providerDefaultServices is no rollback, because every sync re-runs the service
// names already in the account's rows.
//
// Each lists its whole subscription in one pass (ServiceScopeGlobal). A failed
// sub-call (one watcher's flow logs, one rule's associations) fails the service:
// StoreResources then skips archival, so rows go stale on error but are never
// archived because a listing was incomplete.

// errMonitoringInventoryDisabled reports the flag is off.
var errMonitoringInventoryDisabled = fmt.Errorf("azure monitoring inventory disabled (azure_monitoring_inventory_enabled=false): %w", errors.ErrUnsupported)

func monitoringInventoryEnabled() bool { return config.Config.AzureMonitoringInventoryEnabled }

// monitoringInventoryBase holds the methods the four services share. They shadow
// a parent service the provider's GetAzureService used to fall back to, so the
// per-resource operations keep going to that parent.
type monitoringInventoryBase struct {
	parent azureService
}

func (b monitoringInventoryBase) Scope() ServiceScope { return ServiceScopeGlobal }

func (b monitoringInventoryBase) QueryMetrices(ctx providers.CloudProviderContext, account providers.Account, filter providers.QueryMetricsRequest) (providers.QueryMetricsResponse, error) {
	return getAzureMonitorMetrics(ctx, account, filter)
}

func (b monitoringInventoryBase) GetRecommendations(ctx providers.CloudProviderContext, account providers.Account, filter providers.ListRecommendationsRequest, existingResources []providers.Resource) ([]providers.Recommendation, error) {
	return nil, nil
}

func (b monitoringInventoryBase) ApplyRecommendation(ctx providers.CloudProviderContext, account providers.Account, recommendation providers.Recommendation) error {
	if b.parent == nil {
		return errors.ErrUnsupported
	}
	return b.parent.ApplyRecommendation(ctx, account, recommendation)
}

func (b monitoringInventoryBase) ApplyCommand(ctx providers.CloudProviderContext, account providers.Account, command providers.ApplyCommandRequest) (providers.ApplyCommandResponse, error) {
	if b.parent == nil {
		return providers.ApplyCommandResponse{}, errors.ErrUnsupported
	}
	return b.parent.ApplyCommand(ctx, account, command)
}

func (b monitoringInventoryBase) GetLogGroupName(ctx providers.CloudProviderContext, account providers.Account, region, resourceId string) (string, error) {
	if b.parent == nil {
		return "", errors.ErrUnsupported
	}
	return b.parent.GetLogGroupName(ctx, account, region, resourceId)
}

// GetServiceMap returns an empty map, never an error, so a service-map request
// that includes one of these resources is not failed by it.
func (b monitoringInventoryBase) GetServiceMap(ctx providers.CloudProviderContext, account providers.Account, resource providers.Resource) (providers.ServiceMapApplication, error) {
	return providers.ServiceMapApplication{
		Id:          providers.ServiceApplicationId{Name: resource.Name, Kind: "monitoring", Namespace: resource.Region},
		Upstreams:   []providers.UpstreamLink{},
		Downstreams: []providers.DownstreamLink{},
	}, nil
}

func subscriptionIDs(session azureAuthSession) []string {
	var ids []string
	for _, id := range strings.Split(session.SubscriptionID, ",") {
		if id = strings.TrimSpace(id); id != "" {
			ids = append(ids, id)
		}
	}
	return ids
}

func strOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func provisioningStatus(state *string) providers.ResourceStatus {
	if state != nil {
		if val, ok := nbStatusFromAzureProvisioningState[*state]; ok {
			return val
		}
	}
	return providers.ResourceStatusUnknown
}

// ---- Flow logs -------------------------------------------------------------

type flowLogService struct{ monitoringInventoryBase }

func newFlowLogService() *flowLogService {
	return &flowLogService{monitoringInventoryBase{parent: &networkWatcherService{}}}
}

func (s *flowLogService) Name() string { return "microsoft.network/networkwatchers/flowlogs" }

func (s *flowLogService) GetResources(ctx providers.CloudProviderContext, account providers.Account, region string) ([]providers.Resource, error) {
	if !monitoringInventoryEnabled() {
		return nil, errMonitoringInventoryDisabled
	}
	cred, session, err := getAzureCredsForAccount(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("failed to create azure credential: %w", err)
	}
	var out []providers.Resource
	for _, subID := range subscriptionIDs(session) {
		watchers, err := armnetwork.NewWatchersClient(subID, cred, getAzureAuditOpts(ctx))
		if err != nil {
			return nil, fmt.Errorf("failed to create network watcher client: %w", err)
		}
		flowLogs, err := armnetwork.NewFlowLogsClient(subID, cred, getAzureAuditOpts(ctx))
		if err != nil {
			return nil, fmt.Errorf("failed to create flow logs client: %w", err)
		}
		pager := watchers.NewListAllPager(nil)
		for pager.More() {
			page, err := pager.NextPage(ctx.GetContext())
			if err != nil {
				return nil, fmt.Errorf("failed to list network watchers: %w", err)
			}
			for _, watcher := range page.Value {
				id, err := arm.ParseResourceID(strOr(watcher.ID))
				if err != nil {
					return nil, fmt.Errorf("unparseable network watcher id %q: %w", strOr(watcher.ID), err)
				}
				flPager := flowLogs.NewListPager(id.ResourceGroupName, id.Name, nil)
				for flPager.More() {
					flPage, err := flPager.NextPage(ctx.GetContext())
					if err != nil {
						return nil, fmt.Errorf("failed to list flow logs of network watcher %s: %w", strOr(watcher.ID), err)
					}
					for _, fl := range flPage.Value {
						var state *string
						if fl.Properties != nil && fl.Properties.ProvisioningState != nil {
							stateStr := string(*fl.Properties.ProvisioningState)
							state = &stateStr
						}
						out = append(out, providers.Resource{
							Id: strOr(fl.ID), Arn: strOr(fl.ID), Name: strOr(fl.Name), Type: strOr(fl.Type),
							Region: normalizeAzureRegion(strOr(fl.Location)), Tags: toAzureTags(fl.Tags), Meta: structToMap(fl),
							Status: provisioningStatus(state), CreatedAt: time.Time{}, ServiceName: s.Name(),
						})
					}
				}
			}
		}
	}
	return out, nil
}

// ---- Data collection rules -------------------------------------------------

type dataCollectionRuleService struct{ monitoringInventoryBase }

func newDataCollectionRuleService() *dataCollectionRuleService {
	return &dataCollectionRuleService{monitoringInventoryBase{parent: &monitorService{}}}
}

func (s *dataCollectionRuleService) Name() string { return "microsoft.insights/datacollectionrules" }

// associatedResourceID returns the monitored resource an association belongs to:
// an association is an extension resource,
// <resource id>/providers/Microsoft.Insights/dataCollectionRuleAssociations/<name>.
func associatedResourceID(associationID string) string {
	const marker = "/providers/microsoft.insights/datacollectionruleassociations/"
	lower := strings.ToLower(associationID)
	if i := strings.Index(lower, marker); i > 0 {
		return lower[:i]
	}
	return ""
}

// dataCollectionRuleMeta is the rule's ARM object plus nb_associations, the
// lowercased ids of the resources associated with it. The Knowledge Graph reads
// that key (api-server/services/knowledge_graph/sources/azure/classify.go); its
// Tier A fixture test/testdata/e2e/azure_monitoring uses this exact shape.
func dataCollectionRuleMeta(rule any, associationIDs []string) map[string]any {
	meta := structToMap(rule)
	if meta == nil {
		meta = map[string]any{}
	}
	seen := map[string]bool{}
	resources := []string{}
	for _, assoc := range associationIDs {
		if id := associatedResourceID(assoc); id != "" && !seen[id] {
			seen[id] = true
			resources = append(resources, id)
		}
	}
	sort.Strings(resources)
	meta["nb_associations"] = resources
	return meta
}

func (s *dataCollectionRuleService) GetResources(ctx providers.CloudProviderContext, account providers.Account, region string) ([]providers.Resource, error) {
	if !monitoringInventoryEnabled() {
		return nil, errMonitoringInventoryDisabled
	}
	cred, session, err := getAzureCredsForAccount(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("failed to create azure credential: %w", err)
	}
	var out []providers.Resource
	for _, subID := range subscriptionIDs(session) {
		rules, err := armmonitor.NewDataCollectionRulesClient(subID, cred, getAzureAuditOpts(ctx))
		if err != nil {
			return nil, fmt.Errorf("failed to create data collection rules client: %w", err)
		}
		associations, err := armmonitor.NewDataCollectionRuleAssociationsClient(subID, cred, getAzureAuditOpts(ctx))
		if err != nil {
			return nil, fmt.Errorf("failed to create data collection rule associations client: %w", err)
		}
		pager := rules.NewListBySubscriptionPager(nil)
		for pager.More() {
			page, err := pager.NextPage(ctx.GetContext())
			if err != nil {
				return nil, fmt.Errorf("failed to list data collection rules: %w", err)
			}
			for _, rule := range page.Value {
				id, err := arm.ParseResourceID(strOr(rule.ID))
				if err != nil {
					return nil, fmt.Errorf("unparseable data collection rule id %q: %w", strOr(rule.ID), err)
				}
				var assocIDs []string
				aPager := associations.NewListByRulePager(id.ResourceGroupName, id.Name, nil)
				for aPager.More() {
					aPage, err := aPager.NextPage(ctx.GetContext())
					if err != nil {
						return nil, fmt.Errorf("failed to list associations of data collection rule %s: %w", strOr(rule.ID), err)
					}
					for _, a := range aPage.Value {
						assocIDs = append(assocIDs, strOr(a.ID))
					}
				}
				var state *string
				if rule.Properties != nil && rule.Properties.ProvisioningState != nil {
					stateStr := string(*rule.Properties.ProvisioningState)
					state = &stateStr
				}
				out = append(out, providers.Resource{
					Id: strOr(rule.ID), Arn: strOr(rule.ID), Name: strOr(rule.Name), Type: strOr(rule.Type),
					Region: normalizeAzureRegion(strOr(rule.Location)), Tags: toAzureTags(rule.Tags), Meta: dataCollectionRuleMeta(rule, assocIDs),
					Status: provisioningStatus(state), CreatedAt: time.Time{}, ServiceName: s.Name(),
				})
			}
		}
	}
	return out, nil
}

// ---- App Insights components and Azure Monitor workspaces ------------------

// genericListService lists one resource type through the generic resources API,
// optionally reading each resource's properties with GetByID. Used where the
// collector has no typed SDK client: App Insights components (properties needed
// for the workspace link) and Azure Monitor workspaces (an edge target only).
type genericListService struct {
	monitoringInventoryBase
	name            string
	armType         string
	propsAPIVersion string // empty: no per-resource read
}

func newAppInsightsService() *genericListService {
	return &genericListService{monitoringInventoryBase: monitoringInventoryBase{parent: &monitorService{}},
		name: "microsoft.insights/components", armType: "Microsoft.Insights/components", propsAPIVersion: "2020-02-02"}
}

func newMonitorAccountService() *genericListService {
	return &genericListService{name: "microsoft.monitor/accounts", armType: "Microsoft.Monitor/accounts"}
}

func (s *genericListService) Name() string { return s.name }

func (s *genericListService) GetResources(ctx providers.CloudProviderContext, account providers.Account, region string) ([]providers.Resource, error) {
	if !monitoringInventoryEnabled() {
		return nil, errMonitoringInventoryDisabled
	}
	cred, session, err := getAzureCredsForAccount(ctx, account)
	if err != nil {
		return nil, fmt.Errorf("failed to create azure credential: %w", err)
	}
	filter := fmt.Sprintf("resourceType eq '%s'", s.armType)
	var out []providers.Resource
	for _, subID := range subscriptionIDs(session) {
		client, err := armresources.NewClient(subID, cred, getAzureAuditOpts(ctx))
		if err != nil {
			return nil, fmt.Errorf("failed to create resources client: %w", err)
		}
		pager := client.NewListPager(&armresources.ClientListOptions{Filter: &filter})
		for pager.More() {
			page, err := pager.NextPage(ctx.GetContext())
			if err != nil {
				return nil, fmt.Errorf("failed to list %s: %w", s.armType, err)
			}
			for _, res := range page.Value {
				var meta map[string]any
				if s.propsAPIVersion != "" {
					full, err := client.GetByID(ctx.GetContext(), strOr(res.ID), s.propsAPIVersion, nil)
					if err != nil {
						return nil, fmt.Errorf("failed to read %s: %w", strOr(res.ID), err)
					}
					meta = structToMap(full.GenericResource)
				} else {
					meta = structToMap(res)
				}
				out = append(out, providers.Resource{
					Id: strOr(res.ID), Arn: strOr(res.ID), Name: strOr(res.Name), Type: strOr(res.Type),
					Region: normalizeAzureRegion(strOr(res.Location)), Tags: toAzureTags(res.Tags), Meta: meta,
					Status: provisioningStatus(res.ProvisioningState), CreatedAt: time.Time{}, ServiceName: s.name,
				})
			}
		}
	}
	return out, nil
}

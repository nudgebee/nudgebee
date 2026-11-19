package azure

import (
	"context"
	"errors"
	"nudgebee/collector/cloud/providers"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/arm"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/monitor/armmonitor"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/storage/armstorage"
	"golang.org/x/sync/semaphore"
)

// Diagnostic log categories of a storage account's blob service.
const (
	blobLogCategoryRead     = "StorageRead"
	blobLogCategoryWrite    = "StorageWrite"
	blobLogCategoryDelete   = "StorageDelete"
	diagCategoryGroupAllLog = "allLogs"
)

// blobServiceSecurityConfig holds the blob-service settings the soft delete,
// versioning and logging checks need. None of them are in the storage account
// list response, so they are fetched separately. A nil field means the data
// could not be read, and the matching check is skipped rather than guessed.
type blobServiceSecurityConfig struct {
	softDeleteEnabled *bool
	versioningEnabled *bool
	logCategories     map[string]bool
}

// blobServiceConfigFetcher returns the blob-service config per storage account,
// keyed by lowercased resource ID. Accounts that could not be read are absent.
type blobServiceConfigFetcher func(ctx providers.CloudProviderContext, account providers.Account, resources []providers.Resource) map[string]blobServiceSecurityConfig

const (
	blobConfigFetchConcurrency = 8
	blobConfigCallTimeout      = 30 * time.Second
)

// errBlobConfigSourceUnavailable means a client could not be created; it is
// handled like a permission error, once per subscription.
var errBlobConfigSourceUnavailable = errors.New("client unavailable")

// blobConfigSource is the pair of Azure reads the blob-service checks need.
type blobConfigSource interface {
	getBlobServiceProperties(ctx context.Context, subID, resourceGroup, accountName string) (*armstorage.BlobServicePropertiesProperties, error)
	listDiagnosticSettings(ctx context.Context, resourceURI string) ([]*armmonitor.DiagnosticSettingsResource, error)
}

// fetchBlobServiceSecurityConfigs reads blob service properties and blob
// diagnostic settings for each storage account. It runs at recommendation time,
// on the stored (deduplicated) resources, instead of in GetResources, which
// ListResources calls once per region. Failures are logged and skipped.
func fetchBlobServiceSecurityConfigs(ctx providers.CloudProviderContext, account providers.Account, resources []providers.Resource) map[string]blobServiceSecurityConfig {
	if len(resources) == 0 {
		return map[string]blobServiceSecurityConfig{}
	}
	cred, _, err := getAzureCredsForAccount(ctx, account)
	if err != nil {
		ctx.GetLogger().Warn("azure: skipping blob service checks for storage accounts, no credentials", "error", err)
		return map[string]blobServiceSecurityConfig{}
	}
	src := &azureBlobConfigSource{
		cred:        cred,
		opts:        getAzureAuditOpts(ctx),
		blobClients: make(map[string]*armstorage.BlobServicesClient),
	}
	src.diagClient, err = armmonitor.NewDiagnosticSettingsClient(cred, src.opts)
	if err != nil {
		ctx.GetLogger().Warn("azure: failed to create diagnostic settings client, storage logging checks skipped", "error", err)
		src.diagClient = nil
	}
	return collectBlobServiceSecurityConfigs(ctx, src, resources)
}

// collectBlobServiceSecurityConfigs fetches each account's config with bounded
// concurrency and a per-call timeout. After a permission error (or a missing
// client) for one call type in a subscription, that call type is skipped for
// the rest of the subscription, so a missing role logs one warning, not one
// per account. Up to blobConfigFetchConcurrency calls may already be in flight
// when the first error lands.
func collectBlobServiceSecurityConfigs(ctx providers.CloudProviderContext, src blobConfigSource, resources []providers.Resource) map[string]blobServiceSecurityConfig {
	logger := ctx.GetLogger()
	var (
		mu      sync.Mutex
		configs = make(map[string]blobServiceSecurityConfig)
		denied  = make(map[string]bool) // "<call>|<subscription>"
	)
	// skip reports whether the call type is known to be unavailable for subID.
	skip := func(call, subID string) bool {
		mu.Lock()
		defer mu.Unlock()
		return denied[call+"|"+subID]
	}
	// handleErr logs err, marking the call type unavailable for the
	// subscription when it is a permission or client error.
	handleErr := func(call, subID, resourceID string, err error) {
		_, code, _, isPermission := IsAzurePermissionError(err)
		if !isPermission && !errors.Is(err, errBlobConfigSourceUnavailable) {
			logger.Warn("azure: storage account "+call+" failed", "storageAccount", resourceID, "error", err)
			return
		}
		mu.Lock()
		first := !denied[call+"|"+subID]
		denied[call+"|"+subID] = true
		mu.Unlock()
		if first {
			logger.Warn("azure: storage account "+call+" unavailable for subscription, skipping its checks",
				"subscriptionId", subID, "errorCode", code, "error", err)
		}
	}

	sem := semaphore.NewWeighted(blobConfigFetchConcurrency)
	var wg sync.WaitGroup
	for _, resource := range resources {
		// FileStorage accounts have no blob service.
		if kind, _ := resource.Meta["kind"].(string); strings.EqualFold(kind, "FileStorage") {
			continue
		}
		subID, resourceGroup, _, _, accountName := parseAzureResourceID(resource.Id)
		if subID == "" || resourceGroup == "" || accountName == "" {
			continue
		}
		if err := sem.Acquire(ctx.GetContext(), 1); err != nil {
			break // context cancelled
		}
		wg.Add(1)
		go func(resourceID, subID, resourceGroup, accountName string) {
			defer wg.Done()
			defer sem.Release(1)

			var cfg blobServiceSecurityConfig
			if !skip("blob service properties", subID) {
				callCtx, cancel := context.WithTimeout(ctx.GetContext(), blobConfigCallTimeout)
				props, err := src.getBlobServiceProperties(callCtx, subID, resourceGroup, accountName)
				cancel()
				if err != nil {
					handleErr("blob service properties", subID, resourceID, err)
				} else if props != nil {
					softDelete, versioning := blobServiceProtectionFlags(props)
					cfg.softDeleteEnabled = &softDelete
					cfg.versioningEnabled = &versioning
				}
			}
			if !skip("blob diagnostic settings", subID) {
				callCtx, cancel := context.WithTimeout(ctx.GetContext(), blobConfigCallTimeout)
				settings, err := src.listDiagnosticSettings(callCtx, resourceID+"/blobServices/default")
				cancel()
				if err != nil {
					handleErr("blob diagnostic settings", subID, resourceID, err)
				} else {
					cfg.logCategories = enabledBlobLogCategories(settings)
				}
			}

			mu.Lock()
			configs[strings.ToLower(resourceID)] = cfg
			mu.Unlock()
		}(resource.Id, subID, resourceGroup, accountName)
	}
	wg.Wait()
	return configs
}

// azureBlobConfigSource is the ARM-backed blobConfigSource. Blob service
// clients are per subscription and created on first use.
type azureBlobConfigSource struct {
	cred       azcore.TokenCredential
	opts       *arm.ClientOptions
	diagClient *armmonitor.DiagnosticSettingsClient

	mu          sync.Mutex
	blobClients map[string]*armstorage.BlobServicesClient // nil value: creation failed
}

func (a *azureBlobConfigSource) getBlobServiceProperties(ctx context.Context, subID, resourceGroup, accountName string) (*armstorage.BlobServicePropertiesProperties, error) {
	a.mu.Lock()
	client, ok := a.blobClients[subID]
	if !ok {
		var err error
		client, err = armstorage.NewBlobServicesClient(subID, a.cred, a.opts)
		if err != nil {
			client = nil
		}
		a.blobClients[subID] = client
	}
	a.mu.Unlock()
	if client == nil {
		return nil, errBlobConfigSourceUnavailable
	}
	resp, err := client.GetServiceProperties(ctx, resourceGroup, accountName, nil)
	if err != nil {
		return nil, err
	}
	return resp.BlobServiceProperties.BlobServiceProperties, nil
}

func (a *azureBlobConfigSource) listDiagnosticSettings(ctx context.Context, resourceURI string) ([]*armmonitor.DiagnosticSettingsResource, error) {
	if a.diagClient == nil {
		return nil, errBlobConfigSourceUnavailable
	}
	var settings []*armmonitor.DiagnosticSettingsResource
	pager := a.diagClient.NewListPager(resourceURI, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		settings = append(settings, page.Value...)
	}
	return settings, nil
}

// blobServiceProtectionFlags reports whether blob soft delete and versioning are
// on. Azure omits both fields when they were never enabled, so absent = off.
func blobServiceProtectionFlags(props *armstorage.BlobServicePropertiesProperties) (softDelete bool, versioning bool) {
	if props == nil {
		return false, false
	}
	if p := props.DeleteRetentionPolicy; p != nil && p.Enabled != nil {
		softDelete = *p.Enabled
	}
	if props.IsVersioningEnabled != nil {
		versioning = *props.IsVersioningEnabled
	}
	return softDelete, versioning
}

// enabledBlobLogCategories returns the blob log categories enabled by any
// diagnostic setting. The "allLogs" category group covers all three. Other
// category groups are not expanded, since their membership is not fixed.
func enabledBlobLogCategories(settings []*armmonitor.DiagnosticSettingsResource) map[string]bool {
	categories := make(map[string]bool)
	for _, setting := range settings {
		if setting == nil || setting.Properties == nil {
			continue
		}
		for _, log := range setting.Properties.Logs {
			if log == nil || log.Enabled == nil || !*log.Enabled {
				continue
			}
			if log.Category != nil {
				categories[*log.Category] = true
			}
			if log.CategoryGroup != nil && strings.EqualFold(*log.CategoryGroup, diagCategoryGroupAllLog) {
				categories[blobLogCategoryRead] = true
				categories[blobLogCategoryWrite] = true
				categories[blobLogCategoryDelete] = true
			}
		}
	}
	return categories
}

// storageAccountDataProtectionRecommendations runs the eight checks carried over
// from the removed blobStorageService, which shared this service's name and was
// overwritten in servicesMap, so they never ran. Rule names, severities and
// categories are unchanged. cfg is the zero value when blob-service data could
// not be fetched; the soft delete, versioning and logging checks then skip.
func storageAccountDataProtectionRecommendations(resource providers.Resource, meta map[string]any, props map[string]any, cfg blobServiceSecurityConfig) []providers.Recommendation {
	var recs []providers.Recommendation
	add := func(category providers.RecommendationCategory, ruleName string, severity providers.RecommendationSeverity, reason string, extra map[string]any) {
		data := map[string]any{
			"resource_id":     resource.Id,
			"resource_name":   resource.Name,
			"resource_type":   resource.Type,
			"resource_region": resource.Region,
			"service_name":    resource.ServiceName,
			"reason":          reason,
		}
		for k, v := range extra {
			data[k] = v
		}
		recs = append(recs, providers.Recommendation{
			CategoryName:        category,
			RuleName:            ruleName,
			Severity:            severity,
			Savings:             0,
			Data:                data,
			Action:              providers.RecommendationActionModify,
			ResourceServiceName: resource.ServiceName,
			ResourceId:          resource.Id,
			ResourceType:        resource.Type,
			ResourceRegion:      resource.Region,
		})
	}

	// Customer-managed keys. keySource is case-insensitive per the Azure API.
	if encryption, ok := props["encryption"].(map[string]any); ok {
		if keySource, ok := encryption["keySource"].(string); ok && !strings.EqualFold(keySource, "Microsoft.Keyvault") {
			add(providers.RecommendationCategorySecurity, "azure_storage_cmk_disabled", providers.RecommendationSeverityHigh,
				"Storage account should use Customer-Managed Keys (CMK) for enhanced security",
				map[string]any{"key_source": keySource})
		}
	}

	// Geo-redundancy. GRS, RAGRS, GZRS and RAGZRS are geo-redundant. Premium SKUs
	// cannot use geo-redundant replication, so they are skipped.
	if sku, ok := meta["sku"].(map[string]any); ok {
		if skuName, ok := sku["name"].(string); ok {
			lower := strings.ToLower(skuName)
			geoRedundant := strings.Contains(lower, "grs") || strings.Contains(lower, "gzrs")
			if !strings.HasPrefix(lower, "premium") && !geoRedundant {
				add(providers.RecommendationCategoryConfiguration, "azure_storage_geo_redundant_storage_disabled", providers.RecommendationSeverityHigh,
					"Storage account should use Geo-Redundant Storage (GRS) for better durability",
					map[string]any{"sku_name": skuName})
			}
		}
	}

	// Public network access. The account is open only when public access is on
	// (Azure omits the field when it was never set, which means Enabled) AND the
	// firewall default is Allow. Enabled with a Deny default is "selected
	// networks" mode, which is locked down. SecuredByPerimeter is left to the
	// network security perimeter. A missing firewall setting is unknown: skipped.
	publicNetworkAccess, _ := props["publicNetworkAccess"].(string)
	var defaultAction string
	if networkAcls, ok := props["networkAcls"].(map[string]any); ok {
		defaultAction, _ = networkAcls["defaultAction"].(string)
	}
	publicAccessOn := publicNetworkAccess == "" || strings.EqualFold(publicNetworkAccess, "Enabled")
	if publicAccessOn && strings.EqualFold(defaultAction, "Allow") {
		if publicNetworkAccess == "" {
			publicNetworkAccess = "Enabled (default)"
		}
		add(providers.RecommendationCategorySecurity, "azure_storage_public_network_access_enabled", providers.RecommendationSeverityCritical,
			"Storage account allows public network access from all networks",
			map[string]any{"public_network_access": publicNetworkAccess, "network_default_action": defaultAction})
	}

	// Blob soft delete.
	if cfg.softDeleteEnabled != nil && !*cfg.softDeleteEnabled {
		add(providers.RecommendationCategoryConfiguration, "azure_storage_soft_delete_disabled", providers.RecommendationSeverityMedium,
			"Enable soft delete to protect blobs from accidental deletion", nil)
	}

	// Blob versioning. Not supported on hierarchical-namespace (Data Lake Gen2)
	// accounts, so those are skipped.
	isHnsEnabled, _ := props["isHnsEnabled"].(bool)
	if !isHnsEnabled && cfg.versioningEnabled != nil && !*cfg.versioningEnabled {
		add(providers.RecommendationCategoryConfiguration, "azure_storage_versioning_disabled", providers.RecommendationSeverityMedium,
			"Enable versioning to protect blobs from accidental overwrites and deletions", nil)
	}

	// Blob read/write/delete logging, via diagnostic settings on the blob service.
	if cfg.logCategories != nil {
		for _, check := range []struct{ category, ruleName, reason string }{
			{blobLogCategoryRead, "azure_storage_logging_for_read_access_disabled", "Storage account should have logging enabled for read access"},
			{blobLogCategoryWrite, "azure_storage_logging_for_write_access_disabled", "Storage account should have logging enabled for write access"},
			{blobLogCategoryDelete, "azure_storage_logging_for_delete_access_disabled", "Storage account should have logging enabled for delete access"},
		} {
			if !cfg.logCategories[check.category] {
				add(providers.RecommendationCategoryConfiguration, check.ruleName, providers.RecommendationSeverityMedium,
					check.reason, map[string]any{"missing_log_category": check.category})
			}
		}
	}

	return recs
}

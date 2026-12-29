package azure

import (
	"context"
	"fmt"
	"nudgebee/collector/cloud/providers"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore"
	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/monitor/armmonitor"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/storage/armstorage"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testStorageAccountID = "/subscriptions/sub-123/resourcegroups/rg/providers/microsoft.storage/storageaccounts/acct"

// securePropsMeta is a storage account that passes every security check.
func secureStorageMeta() map[string]any {
	return map[string]any{
		"kind": "StorageV2",
		"sku":  map[string]any{"name": "Standard_RAGRS"},
		"properties": map[string]any{
			"supportsHttpsTrafficOnly": true,
			"minimumTlsVersion":        "TLS1_2",
			"allowBlobPublicAccess":    false,
			"allowSharedKeyAccess":     false,
			"publicNetworkAccess":      "Disabled",
			"encryption": map[string]any{
				"keySource":                       "Microsoft.Keyvault",
				"requireInfrastructureEncryption": true,
			},
			"networkAcls": map[string]any{"defaultAction": "Deny"},
		},
	}
}

func secureBlobConfig() blobServiceSecurityConfig {
	return blobServiceSecurityConfig{
		softDeleteEnabled: to.Ptr(true),
		versioningEnabled: to.Ptr(true),
		logCategories:     map[string]bool{blobLogCategoryRead: true, blobLogCategoryWrite: true, blobLogCategoryDelete: true},
	}
}

func storageResource(meta map[string]any) providers.Resource {
	return providers.Resource{
		Id:          testStorageAccountID,
		Name:        "acct",
		Type:        "storageaccounts",
		Region:      "eastus",
		ServiceName: "microsoft.storage/storageaccounts",
		Tags:        map[string][]string{"env": {"prod"}},
		Meta:        meta,
	}
}

func props(meta map[string]any) map[string]any { return meta["properties"].(map[string]any) }

// setNetwork sets publicNetworkAccess ("" removes it) and the firewall default action.
func setNetwork(meta map[string]any, publicNetworkAccess, defaultAction string) {
	if publicNetworkAccess == "" {
		delete(props(meta), "publicNetworkAccess")
	} else {
		props(meta)["publicNetworkAccess"] = publicNetworkAccess
	}
	props(meta)["networkAcls"] = map[string]any{"defaultAction": defaultAction}
}

func fixedBlobConfig(cfg blobServiceSecurityConfig) blobServiceConfigFetcher {
	return func(providers.CloudProviderContext, providers.Account, []providers.Resource) map[string]blobServiceSecurityConfig {
		return map[string]blobServiceSecurityConfig{testStorageAccountID: cfg}
	}
}

func noBlobConfig(providers.CloudProviderContext, providers.Account, []providers.Resource) map[string]blobServiceSecurityConfig {
	return map[string]blobServiceSecurityConfig{}
}

func runStorageRecs(t *testing.T, meta map[string]any, fetch blobServiceConfigFetcher) map[string][]providers.Recommendation {
	t.Helper()
	svc := &storageAccountService{fetchBlobConfig: fetch}
	recs, err := svc.GetRecommendations(providers.NewCloudProviderContext(context.Background()), providers.Account{},
		providers.ListRecommendationsRequest{}, []providers.Resource{storageResource(meta)})
	require.NoError(t, err)
	byRule := map[string][]providers.Recommendation{}
	for _, r := range recs {
		byRule[r.RuleName] = append(byRule[r.RuleName], r)
	}
	return byRule
}

var migratedStorageRules = []string{
	"azure_storage_cmk_disabled",
	"azure_storage_geo_redundant_storage_disabled",
	"azure_storage_public_network_access_enabled",
	"azure_storage_soft_delete_disabled",
	"azure_storage_versioning_disabled",
	"azure_storage_logging_for_read_access_disabled",
	"azure_storage_logging_for_write_access_disabled",
	"azure_storage_logging_for_delete_access_disabled",
}

func TestStorageAccountSecurityChecks_SecureAccountHasNoMigratedFindings(t *testing.T) {
	byRule := runStorageRecs(t, secureStorageMeta(), fixedBlobConfig(secureBlobConfig()))
	for _, rule := range migratedStorageRules {
		assert.Empty(t, byRule[rule], "secure account must not trigger %s", rule)
	}
}

func TestStorageAccountSecurityChecks(t *testing.T) {
	tests := []struct {
		name     string
		rule     string
		mutate   func(meta map[string]any, cfg *blobServiceSecurityConfig)
		wantFire bool
		severity providers.RecommendationSeverity
		category providers.RecommendationCategory
	}{
		// CMK
		{"cmk: microsoft-managed keys fire", "azure_storage_cmk_disabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) {
				props(m)["encryption"].(map[string]any)["keySource"] = "Microsoft.Storage"
			}, true, providers.RecommendationSeverityHigh, providers.RecommendationCategorySecurity},
		{"cmk: key vault in other casing does not fire", "azure_storage_cmk_disabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) {
				props(m)["encryption"].(map[string]any)["keySource"] = "microsoft.keyvault"
			}, false, "", ""},
		{"cmk: missing encryption does not fire", "azure_storage_cmk_disabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) { delete(props(m), "encryption") }, false, "", ""},

		// Geo-redundancy
		{"geo: Standard_LRS fires", "azure_storage_geo_redundant_storage_disabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) {
				m["sku"] = map[string]any{"name": "Standard_LRS"}
			},
			true, providers.RecommendationSeverityHigh, providers.RecommendationCategoryConfiguration},
		{"geo: Standard_ZRS fires", "azure_storage_geo_redundant_storage_disabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) {
				m["sku"] = map[string]any{"name": "Standard_ZRS"}
			},
			true, providers.RecommendationSeverityHigh, providers.RecommendationCategoryConfiguration},
		{"geo: Standard_GZRS does not fire", "azure_storage_geo_redundant_storage_disabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) {
				m["sku"] = map[string]any{"name": "Standard_GZRS"}
			},
			false, "", ""},
		{"geo: Standard_RAGZRS does not fire", "azure_storage_geo_redundant_storage_disabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) {
				m["sku"] = map[string]any{"name": "Standard_RAGZRS"}
			},
			false, "", ""},
		{"geo: Premium_LRS is skipped", "azure_storage_geo_redundant_storage_disabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) { m["sku"] = map[string]any{"name": "Premium_LRS"} },
			false, "", ""},
		{"geo: Premium_ZRS is skipped", "azure_storage_geo_redundant_storage_disabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) { m["sku"] = map[string]any{"name": "Premium_ZRS"} },
			false, "", ""},
		{"geo: missing sku does not fire", "azure_storage_geo_redundant_storage_disabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) { delete(m, "sku") }, false, "", ""},

		// Public network access
		{"pna: Enabled with firewall Allow fires", "azure_storage_public_network_access_enabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) { setNetwork(m, "Enabled", "Allow") },
			true, providers.RecommendationSeverityCritical, providers.RecommendationCategorySecurity},
		{"pna: missing (Azure default Enabled) with firewall Allow fires", "azure_storage_public_network_access_enabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) { setNetwork(m, "", "Allow") },
			true, providers.RecommendationSeverityCritical, providers.RecommendationCategorySecurity},
		{"pna: Enabled with firewall Deny (selected networks) does not fire", "azure_storage_public_network_access_enabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) { setNetwork(m, "Enabled", "Deny") }, false, "", ""},
		{"pna: missing with firewall Deny does not fire", "azure_storage_public_network_access_enabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) { setNetwork(m, "", "Deny") }, false, "", ""},
		{"pna: Disabled with firewall Allow does not fire", "azure_storage_public_network_access_enabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) { setNetwork(m, "Disabled", "Allow") }, false, "", ""},
		{"pna: SecuredByPerimeter does not fire", "azure_storage_public_network_access_enabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) { setNetwork(m, "SecuredByPerimeter", "Allow") }, false, "", ""},
		{"pna: missing firewall setting does not fire", "azure_storage_public_network_access_enabled",
			func(m map[string]any, _ *blobServiceSecurityConfig) {
				props(m)["publicNetworkAccess"] = "Enabled"
				delete(props(m), "networkAcls")
			}, false, "", ""},

		// Soft delete
		{"soft delete: disabled fires", "azure_storage_soft_delete_disabled",
			func(_ map[string]any, c *blobServiceSecurityConfig) { c.softDeleteEnabled = to.Ptr(false) },
			true, providers.RecommendationSeverityMedium, providers.RecommendationCategoryConfiguration},
		{"soft delete: unknown does not fire", "azure_storage_soft_delete_disabled",
			func(_ map[string]any, c *blobServiceSecurityConfig) { c.softDeleteEnabled = nil }, false, "", ""},

		// Versioning
		{"versioning: disabled fires", "azure_storage_versioning_disabled",
			func(_ map[string]any, c *blobServiceSecurityConfig) { c.versioningEnabled = to.Ptr(false) },
			true, providers.RecommendationSeverityMedium, providers.RecommendationCategoryConfiguration},
		{"versioning: hierarchical namespace account is skipped", "azure_storage_versioning_disabled",
			func(m map[string]any, c *blobServiceSecurityConfig) {
				props(m)["isHnsEnabled"] = true
				c.versioningEnabled = to.Ptr(false)
			}, false, "", ""},
		{"versioning: unknown does not fire", "azure_storage_versioning_disabled",
			func(_ map[string]any, c *blobServiceSecurityConfig) { c.versioningEnabled = nil }, false, "", ""},

		// Logging
		{"logging read: missing category fires", "azure_storage_logging_for_read_access_disabled",
			func(_ map[string]any, c *blobServiceSecurityConfig) { delete(c.logCategories, blobLogCategoryRead) },
			true, providers.RecommendationSeverityMedium, providers.RecommendationCategoryConfiguration},
		{"logging write: missing category fires", "azure_storage_logging_for_write_access_disabled",
			func(_ map[string]any, c *blobServiceSecurityConfig) { delete(c.logCategories, blobLogCategoryWrite) },
			true, providers.RecommendationSeverityMedium, providers.RecommendationCategoryConfiguration},
		{"logging delete: missing category fires", "azure_storage_logging_for_delete_access_disabled",
			func(_ map[string]any, c *blobServiceSecurityConfig) { delete(c.logCategories, blobLogCategoryDelete) },
			true, providers.RecommendationSeverityMedium, providers.RecommendationCategoryConfiguration},
		{"logging: unknown diagnostic settings do not fire", "azure_storage_logging_for_read_access_disabled",
			func(_ map[string]any, c *blobServiceSecurityConfig) { c.logCategories = nil }, false, "", ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			meta := secureStorageMeta()
			cfg := secureBlobConfig()
			tt.mutate(meta, &cfg)
			byRule := runStorageRecs(t, meta, fixedBlobConfig(cfg))

			if !tt.wantFire {
				assert.Empty(t, byRule[tt.rule])
				return
			}
			require.Len(t, byRule[tt.rule], 1, "expected exactly one %s finding", tt.rule)
			rec := byRule[tt.rule][0]
			assert.Equal(t, testStorageAccountID, rec.ResourceId)
			assert.Equal(t, "microsoft.storage/storageaccounts", rec.ResourceServiceName)
			assert.Equal(t, tt.severity, rec.Severity)
			assert.Equal(t, tt.category, rec.CategoryName)
			assert.Equal(t, providers.RecommendationActionModify, rec.Action)
			assert.Equal(t, "acct", rec.Data["resource_name"])

			// Only the targeted migrated rule fires.
			for _, other := range migratedStorageRules {
				if other != tt.rule {
					assert.Empty(t, byRule[other], "unexpected %s", other)
				}
			}
		})
	}
}

// When the blob-service fetch fails, only the three checks based on the
// storage account itself can run; nothing is guessed for the other five.
func TestStorageAccountSecurityChecks_BlobFetchFailureSkipsBlobChecks(t *testing.T) {
	meta := secureStorageMeta()
	setNetwork(meta, "Enabled", "Allow")
	byRule := runStorageRecs(t, meta, noBlobConfig)

	assert.Len(t, byRule["azure_storage_public_network_access_enabled"], 1)
	for _, rule := range migratedStorageRules[3:] {
		assert.Empty(t, byRule[rule], "%s must not fire without blob-service data", rule)
	}
}

func TestStorageAccountSecurityChecks_MissingPropertiesDoNotPanic(t *testing.T) {
	for name, meta := range map[string]map[string]any{
		"empty meta":            {},
		"properties wrong type": {"properties": "oops", "sku": "oops"},
		"empty properties":      {"properties": map[string]any{}},
	} {
		t.Run(name, func(t *testing.T) {
			assert.NotPanics(t, func() { runStorageRecs(t, meta, noBlobConfig) })
		})
	}
}

// Regression: the five checks storageAccountService already had keep firing,
// alongside all eight migrated ones, each exactly once.
func TestStorageAccountSecurityChecks_AllChecksOnFullyInsecureAccount(t *testing.T) {
	meta := map[string]any{
		"kind": "StorageV2",
		"sku":  map[string]any{"name": "Standard_LRS"},
		"properties": map[string]any{
			"supportsHttpsTrafficOnly": false,
			"minimumTlsVersion":        "TLS1_0",
			"allowBlobPublicAccess":    true,
			"allowSharedKeyAccess":     true,
			"publicNetworkAccess":      "Enabled",
			"networkAcls":              map[string]any{"defaultAction": "Allow"},
			"encryption":               map[string]any{"keySource": "Microsoft.Storage"},
		},
	}
	res := storageResource(meta)
	res.Tags = nil

	svc := &storageAccountService{fetchBlobConfig: fixedBlobConfig(blobServiceSecurityConfig{
		softDeleteEnabled: to.Ptr(false),
		versioningEnabled: to.Ptr(false),
		logCategories:     map[string]bool{},
	})}
	recs, err := svc.GetRecommendations(providers.NewCloudProviderContext(context.Background()), providers.Account{},
		providers.ListRecommendationsRequest{}, []providers.Resource{res})
	require.NoError(t, err)

	counts := map[string]int{}
	for _, r := range recs {
		counts[r.RuleName]++
		assert.Equal(t, testStorageAccountID, r.ResourceId)
	}
	existing := []string{
		"azure_storage_missing_tags",
		"azure_storage_https_only_disabled",
		"azure_storage_minimum_tls_version",
		"azure_storage_blob_public_access_enabled",
		"azure_storage_shared_key_access_enabled",
	}
	for _, rule := range append(existing, migratedStorageRules...) {
		assert.Equal(t, 1, counts[rule], "expected exactly one %s", rule)
	}
	for rule, n := range counts {
		assert.Equal(t, 1, n, "%s emitted %d times", rule, n)
	}
}

func TestStorageAccountSecurityChecks_UsesFetchedConfigPerAccount(t *testing.T) {
	other := storageResource(secureStorageMeta())
	other.Id = strings.Replace(testStorageAccountID, "/acct", "/other", 1)

	svc := &storageAccountService{fetchBlobConfig: func(_ providers.CloudProviderContext, _ providers.Account, rs []providers.Resource) map[string]blobServiceSecurityConfig {
		require.Len(t, rs, 2)
		insecure := secureBlobConfig()
		insecure.versioningEnabled = to.Ptr(false)
		return map[string]blobServiceSecurityConfig{testStorageAccountID: insecure, other.Id: secureBlobConfig()}
	}}
	recs, err := svc.GetRecommendations(providers.NewCloudProviderContext(context.Background()), providers.Account{},
		providers.ListRecommendationsRequest{}, []providers.Resource{storageResource(secureStorageMeta()), other})
	require.NoError(t, err)

	var versioning []string
	for _, r := range recs {
		if r.RuleName == "azure_storage_versioning_disabled" {
			versioning = append(versioning, r.ResourceId)
		}
	}
	assert.Equal(t, []string{testStorageAccountID}, versioning)
}

func TestFetchBlobServiceSecurityConfigs_NoCredentialsReturnsEmpty(t *testing.T) {
	for _, k := range []string{"AZURE_CLIENT_ID", "AZURE_CLIENT_SECRET", "AZURE_TENANT_ID", "AZURE_SUBSCRIPTION_ID"} {
		t.Setenv(k, "")
	}
	got := fetchBlobServiceSecurityConfigs(providers.NewCloudProviderContext(context.Background()), providers.Account{},
		[]providers.Resource{storageResource(secureStorageMeta())})
	assert.Empty(t, got)
}

func TestBlobServiceProtectionFlags(t *testing.T) {
	tests := []struct {
		name                   string
		props                  *armstorage.BlobServicePropertiesProperties
		wantSoft, wantVersions bool
	}{
		{"nil properties", nil, false, false},
		{"fields omitted means disabled", &armstorage.BlobServicePropertiesProperties{}, false, false},
		{"both enabled", &armstorage.BlobServicePropertiesProperties{
			DeleteRetentionPolicy: &armstorage.DeleteRetentionPolicy{Enabled: to.Ptr(true)},
			IsVersioningEnabled:   to.Ptr(true),
		}, true, true},
		{"both explicitly disabled", &armstorage.BlobServicePropertiesProperties{
			DeleteRetentionPolicy: &armstorage.DeleteRetentionPolicy{Enabled: to.Ptr(false)},
			IsVersioningEnabled:   to.Ptr(false),
		}, false, false},
		{"policy without enabled flag", &armstorage.BlobServicePropertiesProperties{
			DeleteRetentionPolicy: &armstorage.DeleteRetentionPolicy{},
		}, false, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			soft, versions := blobServiceProtectionFlags(tt.props)
			assert.Equal(t, tt.wantSoft, soft)
			assert.Equal(t, tt.wantVersions, versions)
		})
	}
}

func TestEnabledBlobLogCategories(t *testing.T) {
	setting := func(logs ...*armmonitor.LogSettings) *armmonitor.DiagnosticSettingsResource {
		return &armmonitor.DiagnosticSettingsResource{Properties: &armmonitor.DiagnosticSettings{Logs: logs}}
	}
	cat := func(name string, enabled bool) *armmonitor.LogSettings {
		return &armmonitor.LogSettings{Category: to.Ptr(name), Enabled: to.Ptr(enabled)}
	}

	t.Run("no settings", func(t *testing.T) {
		assert.Empty(t, enabledBlobLogCategories(nil))
	})
	t.Run("individual categories, disabled ones ignored", func(t *testing.T) {
		got := enabledBlobLogCategories([]*armmonitor.DiagnosticSettingsResource{
			setting(cat(blobLogCategoryRead, true), cat(blobLogCategoryWrite, false)),
			setting(cat(blobLogCategoryDelete, true)),
			nil,
			{},
		})
		assert.Equal(t, map[string]bool{blobLogCategoryRead: true, blobLogCategoryDelete: true}, got)
	})
	t.Run("allLogs group covers all three", func(t *testing.T) {
		got := enabledBlobLogCategories([]*armmonitor.DiagnosticSettingsResource{
			setting(&armmonitor.LogSettings{CategoryGroup: to.Ptr("allLogs"), Enabled: to.Ptr(true)}),
		})
		assert.True(t, got[blobLogCategoryRead] && got[blobLogCategoryWrite] && got[blobLogCategoryDelete])
	})
	t.Run("audit group is not expanded", func(t *testing.T) {
		got := enabledBlobLogCategories([]*armmonitor.DiagnosticSettingsResource{
			setting(&armmonitor.LogSettings{CategoryGroup: to.Ptr("audit"), Enabled: to.Ptr(true)}),
		})
		assert.Empty(t, got)
	})
}

// Two services with the same Name() silently overwrite each other in
// servicesMap; that is how the storage checks were lost.
func TestAzureServiceNamesAreUnique(t *testing.T) {
	seen := map[string]string{}
	for _, svc := range defaultAzureProvider.services {
		key := strings.ToLower(svc.Name())
		typ := fmt.Sprintf("%T", svc)
		if prev, dup := seen[key]; dup {
			t.Errorf("service name %q registered by both %s and %s", key, prev, typ)
		}
		seen[key] = typ
	}
}

// fakeBlobConfigSource records calls and returns per-subscription errors.
type fakeBlobConfigSource struct {
	mu                    sync.Mutex
	blobCalls, diagCalls  map[string]int          // per subscription
	blobErr, diagErr      map[string]func() error // fresh error per call, as from the real SDK
	inFlight, maxInFlight int
	delay                 time.Duration
	missingDeadline       bool
}

func newFakeBlobConfigSource() *fakeBlobConfigSource {
	return &fakeBlobConfigSource{
		blobCalls: map[string]int{}, diagCalls: map[string]int{},
		blobErr: map[string]func() error{}, diagErr: map[string]func() error{},
	}
}

func (f *fakeBlobConfigSource) enter(ctx context.Context) {
	f.mu.Lock()
	if _, ok := ctx.Deadline(); !ok {
		f.missingDeadline = true
	}
	f.inFlight++
	if f.inFlight > f.maxInFlight {
		f.maxInFlight = f.inFlight
	}
	f.mu.Unlock()
	time.Sleep(f.delay)
}

func (f *fakeBlobConfigSource) leave() {
	f.mu.Lock()
	f.inFlight--
	f.mu.Unlock()
}

func (f *fakeBlobConfigSource) getBlobServiceProperties(ctx context.Context, subID, _, _ string) (*armstorage.BlobServicePropertiesProperties, error) {
	f.enter(ctx)
	defer f.leave()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.blobCalls[subID]++
	if newErr := f.blobErr[subID]; newErr != nil {
		return nil, newErr()
	}
	return &armstorage.BlobServicePropertiesProperties{IsVersioningEnabled: to.Ptr(true)}, nil
}

func (f *fakeBlobConfigSource) listDiagnosticSettings(ctx context.Context, resourceURI string) ([]*armmonitor.DiagnosticSettingsResource, error) {
	f.enter(ctx)
	defer f.leave()
	subID, _, _, _, _ := parseAzureResourceID(resourceURI)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.diagCalls[subID]++
	if newErr := f.diagErr[subID]; newErr != nil {
		return nil, newErr()
	}
	return nil, nil
}

func storageAccountsIn(subID string, n int) []providers.Resource {
	var rs []providers.Resource
	for i := 0; i < n; i++ {
		rs = append(rs, providers.Resource{
			Id:   fmt.Sprintf("/subscriptions/%s/resourcegroups/rg/providers/microsoft.storage/storageaccounts/acct%d", subID, i),
			Meta: map[string]any{"kind": "StorageV2"},
		})
	}
	return rs
}

func TestCollectBlobServiceSecurityConfigs_BoundedConcurrencyAndTimeout(t *testing.T) {
	src := newFakeBlobConfigSource()
	src.delay = 5 * time.Millisecond
	resources := storageAccountsIn("sub-a", 40)

	got := collectBlobServiceSecurityConfigs(providers.NewCloudProviderContext(context.Background()), src, resources)

	assert.Len(t, got, 40)
	assert.Equal(t, 40, src.blobCalls["sub-a"])
	assert.Equal(t, 40, src.diagCalls["sub-a"])
	assert.LessOrEqual(t, src.maxInFlight, blobConfigFetchConcurrency)
	assert.Greater(t, src.maxInFlight, 1, "fetches should run concurrently")
	assert.False(t, src.missingDeadline, "every Azure call must carry a timeout")
	for _, cfg := range got {
		require.NotNil(t, cfg.versioningEnabled)
		assert.True(t, *cfg.versioningEnabled)
		assert.NotNil(t, cfg.logCategories)
	}
}

func TestCollectBlobServiceSecurityConfigs_StopsCallTypeAfterPermissionError(t *testing.T) {
	src := newFakeBlobConfigSource()
	src.blobErr["sub-a"] = func() error { return &azcore.ResponseError{StatusCode: 403, ErrorCode: "AuthorizationFailed"} }
	resources := append(storageAccountsIn("sub-a", 30), storageAccountsIn("sub-b", 5)...)

	got := collectBlobServiceSecurityConfigs(providers.NewCloudProviderContext(context.Background()), src, resources)

	// sub-a: blob properties stop after the 403 (at most the calls already in
	// flight); diagnostic settings, a different permission, keep going.
	assert.LessOrEqual(t, src.blobCalls["sub-a"], blobConfigFetchConcurrency)
	assert.Equal(t, 30, src.diagCalls["sub-a"])
	// sub-b is unaffected.
	assert.Equal(t, 5, src.blobCalls["sub-b"])
	assert.Equal(t, 5, src.diagCalls["sub-b"])

	for id, cfg := range got {
		if strings.Contains(id, "/sub-a/") {
			assert.Nil(t, cfg.versioningEnabled, "no blob data means the check is skipped, not guessed")
			assert.NotNil(t, cfg.logCategories)
		} else {
			assert.NotNil(t, cfg.versioningEnabled)
		}
	}
}

func TestCollectBlobServiceSecurityConfigs_OtherErrorsDoNotStopTheSubscription(t *testing.T) {
	src := newFakeBlobConfigSource()
	src.diagErr["sub-a"] = func() error { return &azcore.ResponseError{StatusCode: 404, ErrorCode: "ResourceNotFound"} }

	got := collectBlobServiceSecurityConfigs(providers.NewCloudProviderContext(context.Background()), src, storageAccountsIn("sub-a", 10))

	assert.Equal(t, 10, src.diagCalls["sub-a"])
	for _, cfg := range got {
		assert.Nil(t, cfg.logCategories)
		assert.NotNil(t, cfg.versioningEnabled)
	}
}

func TestCollectBlobServiceSecurityConfigs_UnavailableClientCountsAsDenied(t *testing.T) {
	src := newFakeBlobConfigSource()
	src.diagErr["sub-a"] = func() error { return errBlobConfigSourceUnavailable }

	collectBlobServiceSecurityConfigs(providers.NewCloudProviderContext(context.Background()), src, storageAccountsIn("sub-a", 30))

	assert.LessOrEqual(t, src.diagCalls["sub-a"], blobConfigFetchConcurrency)
}

func TestCollectBlobServiceSecurityConfigs_SkipsFileStorageAndBadIDs(t *testing.T) {
	src := newFakeBlobConfigSource()
	resources := []providers.Resource{
		{Id: "/subscriptions/sub-a/resourcegroups/rg/providers/microsoft.storage/storageaccounts/files", Meta: map[string]any{"kind": "FileStorage"}},
		{Id: "not-an-arm-id", Meta: map[string]any{}},
	}
	got := collectBlobServiceSecurityConfigs(providers.NewCloudProviderContext(context.Background()), src, resources)
	assert.Empty(t, got)
	assert.Zero(t, src.blobCalls["sub-a"]+src.diagCalls["sub-a"])
}

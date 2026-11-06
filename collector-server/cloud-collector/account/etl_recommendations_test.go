package account

import (
	"errors"
	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/providers"
	"nudgebee/collector/cloud/security"
	"os"
	"strings"
	"testing"
	"time"

	_ "nudgebee/collector/cloud/providers/aws"
	"nudgebee/collector/cloud/providers/gcloud"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestStoreRecommendationsRecordsProviderFailure(t *testing.T) {
	providerErr := errors.New("provider permission denied")
	var recorded map[string]any
	deps := storeRecommendationsDeps{
		getDB: func(common.DatabaseManagerType) (*common.DatabaseManager, error) {
			return &common.DatabaseManager{}, nil
		},
		fetch: func(*security.RequestContext, string, providers.ListRecommendationsRequest) (providers.ListRecommendationsResponse, providers.Account, error) {
			return providers.ListRecommendationsResponse{}, providers.Account{AccountNumber: "123"}, providerErr
		},
		update: func(_ *security.RequestContext, accountID string, status AgentStatus, message string, synced bool, connectionStatus map[string]any) error {
			assert.Equal(t, "acc-1", accountID)
			assert.Equal(t, AgentStatusConnected, status)
			assert.Equal(t, providerErr.Error(), message)
			assert.True(t, synced)
			recorded = connectionStatus
			return nil
		},
	}

	ctx := security.NewRequestContextForTenantAdmin("tenant-1")
	_, err := storeRecommendations(ctx, "acc-1", providers.ListRecommendationsRequest{ServiceName: "AmazonEC2"}, deps)
	require.ErrorIs(t, err, providerErr)
	recommendations := recorded["recommendations"].(map[string]any)
	assert.Equal(t, providerErr.Error(), recommendations["err"])
	assert.NotEmpty(t, recommendations["updated_at"])
}

func TestStoreRecommendationsAwsRDS(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreRecommendations(ctx, os.Getenv("TEST_ACCOUNT"), providers.ListRecommendationsRequest{
		ServiceName: "AmazonRDS",
	})
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreRecommendationsAwsEc2(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreRecommendations(ctx, os.Getenv("TEST_ACCOUNT"), providers.ListRecommendationsRequest{
		ServiceName: "AmazonEc2",
	})
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreRecommendationsAwsLambda(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreRecommendations(ctx, os.Getenv("TEST_ACCOUNT"), providers.ListRecommendationsRequest{
		ServiceName: "AWSLambda",
	})
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreRecommendationsAWsECS(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreRecommendations(ctx, os.Getenv("TEST_ACCOUNT"), providers.ListRecommendationsRequest{
		ServiceName: "AmazonECS",
	})
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreRecommendationsForAwsAllServices(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreRecommendationsAll(ctx, os.Getenv("TEST_ACCOUNT"))
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreRecommendationAwsIam(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreRecommendations(ctx, os.Getenv("TEST_ACCOUNT"), providers.ListRecommendationsRequest{
		ServiceName: "AWSIAM",
	})
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreRecommendationsAwsS3(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreRecommendations(ctx, os.Getenv("TEST_ACCOUNT"), providers.ListRecommendationsRequest{
		ServiceName: "AmazonS3",
	})
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreRecommendationsAwsSecurityHub(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreRecommendations(ctx, os.Getenv("TEST_ACCOUNT"), providers.ListRecommendationsRequest{
		ServiceName: "SecurityHub",
	})
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreRecommendationsAwsCloudTrail(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreRecommendations(ctx, os.Getenv("TEST_ACCOUNT"), providers.ListRecommendationsRequest{
		ServiceName: "CloudTrail",
	})
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreRecommendationsAzureAll(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreRecommendationsAll(ctx, "c3a2d91d-17b7-4df4-93a0-7a777a399e29")
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreRecommendationsGCloudAll(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreRecommendationsAll(ctx, os.Getenv("TEST_ACCOUNT"))
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreRecommendationGCloudStorage(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreRecommendations(ctx, os.Getenv("TEST_ACCOUNT"), providers.ListRecommendationsRequest{
		ServiceName: "storage",
	})
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestResourceCreatedAtPrefersCloudCreationTime(t *testing.T) {
	cloudCreated := time.Date(2025, 9, 26, 10, 0, 0, 0, time.UTC)
	firstStored := time.Date(2026, 9, 17, 9, 0, 0, 0, time.UTC)
	zero := time.Time{}
	epoch := time.UnixMilli(0).UTC()

	cases := []struct {
		name           string
		cloudCreatedOn *time.Time
		firstStored    *time.Time
		want           *time.Time
	}{
		{"cloud creation time wins over first stored", &cloudCreated, &firstStored, &cloudCreated},
		{"zero creation time falls back to first stored", &zero, &firstStored, &firstStored},
		{"epoch creation time falls back to first stored", &epoch, &firstStored, &firstStored},
		{"missing creation time falls back to first stored", nil, &firstStored, &firstStored},
		{"both missing stays missing", nil, nil, nil},
		{"zero first stored stays missing", nil, &zero, nil},
		{"epoch first stored stays missing", nil, &epoch, nil},
		{"zero creation time and zero first stored stays missing", &zero, &zero, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, resourceCreatedAt(tc.cloudCreatedOn, tc.firstStored))
		})
	}
}

func TestSplitUnevaluatedRecommendations(t *testing.T) {
	account := providers.Account{CloudProvider: "AWS", AccountNumber: "123456789012"}
	stored := providers.Recommendation{
		RuleName: "orphaned_volume", ResourceServiceName: "AmazonEC2", ResourceType: "storage", ResourceId: "vol-1", ResourceRegion: "us-east-1", Savings: 10,
	}
	placeholder := providers.Recommendation{
		RuleName: "disk_performance_overprovisioned", Unevaluated: true,
		ResourceServiceName: "AmazonEC2", ResourceType: "storage", ResourceId: "vol-2", ResourceRegion: "us-east-1",
	}

	t.Run("placeholders are taken out and turned into keys", func(t *testing.T) {
		toStore, keys, _ := splitUnevaluatedRecommendations(account, []providers.Recommendation{stored, placeholder})

		assert.Equal(t, []providers.Recommendation{stored}, toStore)
		// The key is the rule name joined to the account object id the row for this
		// rule and resource is stored under.
		accountObjectId := buildExternalResourceId("AWS", "123456789012", "us-east-1", "AmazonEC2", "storage", "vol-2", "")
		assert.Equal(t, []string{"disk_performance_overprovisioned\x1f" + accountObjectId}, keys)
	})

	t.Run("without placeholders nothing changes", func(t *testing.T) {
		items := []providers.Recommendation{stored}
		toStore, keys, _ := splitUnevaluatedRecommendations(account, items)
		assert.Equal(t, items, toStore)
		assert.Nil(t, keys)

		toStore, keys, _ = splitUnevaluatedRecommendations(account, nil)
		assert.Nil(t, toStore)
		assert.Nil(t, keys)
	})

	t.Run("only placeholders leaves nothing to store", func(t *testing.T) {
		toStore, keys, _ := splitUnevaluatedRecommendations(account, []providers.Recommendation{placeholder})
		assert.Empty(t, toStore)
		assert.Len(t, keys, 1)
	})

	t.Run("the same resource under another rule gets a different key", func(t *testing.T) {
		other := placeholder
		other.RuleName = "orphaned_volume"
		_, keys, _ := splitUnevaluatedRecommendations(account, []providers.Recommendation{placeholder, other})
		require.Len(t, keys, 2)
		assert.NotEqual(t, keys[0], keys[1])
	})
}

// A GCP resource stored by a sync that could not list alert policies: nothing is
// opened for it, and the rows its alarm rules raised earlier stay out of the archive.
func TestSplitKeepsGcpAlarmFindingsOnFailedPolicyList(t *testing.T) {
	account := providers.Account{CloudProvider: "GCP", AccountNumber: "acme-project"}
	service, ok := gcloud.GetGcloudService(gcloud.ServiceNameSQL)
	require.True(t, ok)
	resource := func(meta map[string]any) providers.Resource {
		return providers.Resource{Id: "acme-project:orders-pg", Name: "orders-pg", Type: "instance", ServiceName: gcloud.ServiceNameSQL, Region: "us-central1", Meta: meta}
	}
	ctx := security.NewRequestContextForTenantAdmin("tenant-1")
	sync := func(meta map[string]any) []providers.Recommendation {
		response, err := service.GetRecommendations(ctx, account, providers.ListRecommendationsRequest{}, []providers.Resource{resource(meta)})
		require.NoError(t, err)
		return response
	}

	var storedRows []string
	for _, r := range sync(map[string]any{"AlertPolicies": []any{}}) {
		if _, ok := r.Data["alarm_config"]; ok {
			storedRows = append(storedRows, r.RuleName+unevaluatedKeySeparator+buildExternalResourceId(account.CloudProvider, account.AccountNumber, r.ResourceRegion, r.ResourceServiceName, r.ResourceType, r.ResourceId, ""))
		}
	}
	require.NotEmpty(t, storedRows)

	toStore, protectedKeys, _ := splitUnevaluatedRecommendations(account, sync(map[string]any{}))

	assert.ElementsMatch(t, storedRows, protectedKeys)
	for _, r := range toStore {
		assert.NotContains(t, r.Data, "alarm_config", "rule %s", r.RuleName)
	}
}

func TestArchiveOpenRecommendationsQuery(t *testing.T) {
	// The statement every sync has always run, kept byte for byte when no rule
	// reported an unevaluated resource.
	const unchanged = `update recommendation set status = 'Archive' where cloud_account_id = $1 and status = 'Open' and ((resource_id in (select id from cloud_resourses where lower(service_name) = $2 and account = $1) and (recommendation ->> 'service_name') is null) or lower(recommendation ->> 'service_name') = $2)`

	t.Run("no protected rows", func(t *testing.T) {
		query, args := archiveOpenRecommendationsQuery("acc-1", "AmazonEC2", nil, nil)
		assert.Equal(t, unchanged, query)
		assert.Equal(t, []any{"acc-1", "amazonec2"}, args)
	})

	t.Run("protected rows are excluded from the archive", func(t *testing.T) {
		keys := []string{"disk_performance_overprovisioned\x1fobj-1", "disk_performance_overprovisioned\x1fobj-2"}
		query, args := archiveOpenRecommendationsQuery("acc-1", "AmazonEC2", keys, nil)

		assert.Equal(t, unchanged+` and not ((rule_name || chr(31) || coalesce(account_object_id, '')) = ANY($3::text[]))`, query)
		require.Len(t, args, 3)
		assert.Equal(t, "acc-1", args[0])
		assert.Equal(t, "amazonec2", args[1])
		assert.Equal(t, pq.Array(keys), args[2])
	})

	t.Run("a placeholder for a resource's children protects every row under it", func(t *testing.T) {
		prefixes := []string{"azure_cosmosdb_manual_throughput_oversized\x1f/subscriptions/s/resourcegroups/rg/providers/microsoft.documentdb/databaseaccounts/my_acct/"}
		query, args := archiveOpenRecommendationsQuery("acc-1", "microsoft.documentdb/databaseaccounts", nil, prefixes)

		assert.Equal(t, unchanged+` and not ((rule_name || chr(31) || coalesce(account_object_id, '')) LIKE ANY($3::text[]))`, query)
		require.Len(t, args, 3)
		// The prefix is matched literally — "_" is a LIKE wildcard, in the rule name as
		// much as in the id — then anything.
		assert.Equal(t, pq.Array([]string{`azure\_cosmosdb\_manual\_throughput\_oversized` + "\x1f" + `/subscriptions/s/resourcegroups/rg/providers/microsoft.documentdb/databaseaccounts/my\_acct/%`}), args[2])
	})

	t.Run("exact keys and prefixes together", func(t *testing.T) {
		query, args := archiveOpenRecommendationsQuery("acc-1", "AmazonEC2", []string{"r\x1fobj"}, []string{"r\x1fparent/"})
		assert.Equal(t, unchanged+` and not ((rule_name || chr(31) || coalesce(account_object_id, '')) = ANY($3::text[]))`+
			` and not ((rule_name || chr(31) || coalesce(account_object_id, '')) LIKE ANY($4::text[]))`, query)
		require.Len(t, args, 4)
	})
}

func TestSplitUnevaluatedRecommendationsChildren(t *testing.T) {
	account := providers.Account{CloudProvider: "Azure", AccountNumber: "s"}
	accountID := "/subscriptions/s/resourceGroups/rg/providers/Microsoft.DocumentDB/databaseAccounts/acct"
	placeholder := providers.Recommendation{
		RuleName: "azure_cosmosdb_manual_throughput_oversized", Unevaluated: true, UnevaluatedChildren: true,
		ResourceServiceName: "microsoft.documentdb/databaseaccounts", ResourceType: "databaseaccounts", ResourceId: accountID, ResourceRegion: "eastus",
	}
	toStore, keys, prefixes := splitUnevaluatedRecommendations(account, []providers.Recommendation{placeholder})
	assert.Empty(t, toStore)
	assert.Empty(t, keys)
	require.Len(t, prefixes, 1)

	// A container's row is stored under its own id, which starts with the prefix.
	containerObjectId := buildExternalResourceId("Azure", "s", "eastus", "microsoft.documentdb/databaseaccounts", "databaseaccounts", accountID+"/sqlDatabases/db/containers/orders", "")
	assert.True(t, strings.HasPrefix("azure_cosmosdb_manual_throughput_oversized\x1f"+containerObjectId, prefixes[0]))
	// The account's own row (none is raised there) and another account's are not covered.
	other := buildExternalResourceId("Azure", "s", "eastus", "microsoft.documentdb/databaseaccounts", "databaseaccounts", accountID+"2/sqlDatabases/db", "")
	assert.False(t, strings.HasPrefix("azure_cosmosdb_manual_throughput_oversized\x1f"+other, prefixes[0]))
}

func TestRecommendationResourcesQuery(t *testing.T) {
	const base = `select resourse_created_on, created_at, resourse_id, name, type, status, region, arn, tags::text, meta::text, service_name
	from cloud_resourses
	where account = $1`

	tests := []struct {
		name     string
		provider string
		service  string
		where    string
		args     []any
	}{
		{
			// An unattached disk is stored Inactive and is what the
			// remove-disk rule is about, so only deleted disks are left out.
			name:     "azure disks keep inactive rows",
			provider: "Azure",
			service:  "microsoft.compute/disks",
			where:    ` and lower(status) != 'deleted' and lower(service_name) = $2`,
			args:     []any{"acc-1", "microsoft.compute/disks"},
		},
		{
			name:     "other azure services stay active only",
			provider: "Azure",
			service:  "microsoft.compute/virtualmachines",
			where:    ` and lower(status) = 'active' and lower(service_name) = $2`,
			args:     []any{"acc-1", "microsoft.compute/virtualmachines"},
		},
		{
			name:     "a disk service on another provider stays active only",
			provider: "AWS",
			service:  "microsoft.compute/disks",
			where:    ` and lower(status) = 'active' and lower(service_name) = $2`,
			args:     []any{"acc-1", "microsoft.compute/disks"},
		},
		{
			name:     "aws services stay active only",
			provider: "AWS",
			service:  "AmazonEC2",
			where:    ` and lower(status) = 'active' and lower(service_name) = $2`,
			args:     []any{"acc-1", "amazonec2"},
		},
		{
			name:     "gcp recommender reads every non-deleted row",
			provider: "GCP",
			service:  "recommender",
			where:    ` and lower(status) != 'deleted'`,
			args:     []any{"acc-1"},
		},
		{
			name:     "recommender on another provider stays scoped to its service",
			provider: "Azure",
			service:  "recommender",
			where:    ` and lower(status) = 'active' and lower(service_name) = $2`,
			args:     []any{"acc-1", "recommender"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			query, args := recommendationResourcesQuery("acc-1", tt.provider, tt.service)
			assert.Equal(t, base+tt.where, query)
			assert.Equal(t, tt.args, args)
		})
	}
}

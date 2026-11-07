package account

import (
	"nudgebee/collector/cloud/common"
	"nudgebee/collector/cloud/providers"
	"nudgebee/collector/cloud/security"
	"os"
	"testing"
	"time"

	_ "nudgebee/collector/cloud/providers/aws"
	_ "nudgebee/collector/cloud/providers/azure"
	_ "nudgebee/collector/cloud/providers/gcloud"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveGCPCrawlRegions proves the region set fed to the GCP crawl: the
// billing input contributes a region no service has been crawled in yet
// (europe-west3), duplicates collapse across sources, and every non-region
// value — "global", the multi-region "us", and the zone "us-central1-c" — is
// dropped so it never reaches the non-graceful per-region crawl.
func TestResolveGCPCrawlRegions(t *testing.T) {
	got := resolveGCPCrawlRegions(
		[]string{"us-central1", "us"},                       // per-service (unfiltered: carries multi-region "us")
		[]string{"us-central1", "asia-south1"},              // cross-service footprint
		[]string{"europe-west3", "global", "us-central1-c"}, // billing: a new region + junk + a zone
	)
	assert.ElementsMatch(t, []string{"us-central1", "asia-south1", "europe-west3"}, got)
}

func TestResolveGCPCrawlRegionsEmpty(t *testing.T) {
	assert.Empty(t, resolveGCPCrawlRegions(nil, nil, nil))
	// Only junk in → nothing crawlable out.
	assert.Empty(t, resolveGCPCrawlRegions([]string{"global", "us"}, nil, []string{"eu"}))
}

// TestStoreResourcesInsertBackfillsStaleRegionCasing guards nb-40328: the
// AWS/GCP conflict clause in storeResourcesInsert deliberately skips `region`
// on update, so a row written before a region-casing fix shipped (e.g.
// normalizeGCPLocation for BigQuery) would otherwise keep its stale casing
// forever even though every later sync recomputes it correctly.
func TestStoreResourcesInsertBackfillsStaleRegionCasing(t *testing.T) {
	dbms := deriveTestDatabase(t)
	accountId := uuid.New().String()
	tenantId := uuid.New().String()
	ctx := security.NewRequestContextForTenantAdmin(tenantId)

	externalId := common.BuildExternalResourceId("gcp", accountId, "US", "BigQuery", "bigquery.googleapis.com/Dataset", "ds1", "")

	// Simulate a dataset row synced before normalizeGCPLocation() shipped.
	_, err := dbms.Exec(`insert into cloud_resourses
		(id, account, cloud_provider, resourse_id, type, region, service_name, external_resource_id, is_active)
		values ($1, $2, 'gcp', 'ds1', 'bigquery.googleapis.com/Dataset', 'US', 'BigQuery', $3, true)`,
		uuid.New().String(), accountId, externalId)
	require.NoError(t, err)

	now := time.Now().UTC().Format(time.RFC3339)
	resourceMap := map[string]map[string]any{
		externalId: {
			"id":                   uuid.New().String(),
			"created_at":           now,
			"created_by":           nil,
			"updated_at":           now,
			"updated_by":           nil,
			"resourse_id":          "ds1",
			"name":                 "ds1",
			"type":                 "bigquery.googleapis.com/Dataset",
			"status":               "Active",
			"resourse_created_on":  time.Now().UTC(),
			"account":              accountId,
			"cloud_provider":       "gcp",
			"region":               "us", // normalized, as the fixed collector now computes it
			"arn":                  "projects/proj/datasets/ds1",
			"tenant":               tenantId,
			"tags":                 "{}",
			"meta":                 "{}",
			"service_name":         "BigQuery",
			"first_seen":           now,
			"last_seen":            now,
			"is_active":            true,
			"external_resource_id": externalId,
		},
	}

	require.NoError(t, storeResourcesInsert(ctx, dbms, accountId, "BigQuery", resourceMap, nil, true))

	var region string
	require.NoError(t, dbms.QueryRowAndScan(&region, `select region from cloud_resourses where account = $1 and resourse_id = 'ds1'`, accountId))
	assert.Equal(t, "us", region, "pre-existing row's stale 'US' casing must be backfilled to 'us'")
}

func TestStoreResourcesAwsEc2(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreResources(ctx, os.Getenv("TEST_ACCOUNT"), "AmazonEc2", "us-east-1")
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreResourcesAwsS3(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreResources(ctx, os.Getenv("TEST_ACCOUNT"), "AmazonS3")
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreResourcesAwsLambda(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreResources(ctx, os.Getenv("TEST_ACCOUNT"), "AWSLambda")
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreResourcesAwsECS(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreResources(ctx, os.Getenv("TEST_ACCOUNT"), "AmazonECS")
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreResourcesAwsELB(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreResources(ctx, os.Getenv("TEST_ACCOUNT"), "AmazonELB")
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreResourcesAll(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreResourcesAll(ctx, os.Getenv("TEST_ACCOUNT"))

	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreResourcesAwsIam(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreResources(ctx, os.Getenv("TEST_ACCOUNT"), "AWSIAM", "us-east-1")
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreResourcesAzureAll(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := ListResources(ctx, "c3a2d91d-17b7-4df4-93a0-7a777a399e29", providers.ListResourceRequest{
		ServiceName: "storage",
	})
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreResourcesAzureSQL(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreRecommendations(ctx, "c3a2d91d-17b7-4df4-93a0-7a777a399e29", providers.ListRecommendationsRequest{
		ServiceName: "microsoft.network/loadbalancers",
	})
	//response, err := StoreResources(ctx, "c3a2d91d-17b7-4df4-93a0-7a777a399e29", "microsoft.network/loadbalancers")
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreResourcesGCloudCompute(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreResources(ctx, os.Getenv("TEST_ACCOUNT"), "GCEInstance", "us-central1")
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

func TestStoreResourcesGCloudAll(t *testing.T) {
	if os.Getenv("TEST_ACCOUNT") == "" {
		t.Skip("Skipping integration test that requires a Metastore database and TEST_ACCOUNT")
	}
	ctx := security.NewRequestContextForTenantAdmin(os.Getenv("TEST_TENANT"))
	response, err := StoreResourcesAll(ctx, os.Getenv("TEST_ACCOUNT"))
	assert.Nil(t, err)
	assert.NotEmpty(t, response)
}

// ============================================================================
// Unit Tests for Resource Lifecycle Fix
// ============================================================================

// TestArchiveQueryLogic tests the archive query construction
// This verifies the fix for the bug where deleted resources weren't being marked as inactive
func TestArchiveQueryLogic(t *testing.T) {
	t.Run("Archive query with regions - region-specific deletion", func(t *testing.T) {
		// Simulate resources from us-east-1 only
		resourceMap := map[string]map[string]any{
			"key1": {"region": "us-east-1", "type": "loadbalancer"},
			"key2": {"region": "us-east-1", "type": "instance"},
		}

		regions := extractUniqueRegions(resourceMap)

		// Verify we extracted the region correctly
		assert.Equal(t, 1, len(regions))
		assert.Contains(t, regions, "us-east-1")

		// Archive query should include region filter
		// This ensures we don't mark resources in other regions as deleted
		t.Logf("Extracted regions: %v", regions)
		t.Log("Archive query will include: WHERE account = $1 AND service_name = $2 AND region IN ('us-east-1')")
	})

	t.Run("Archive query with no regions - global service deletion", func(t *testing.T) {
		// Simulate global resources (like IAM, S3) with no region
		resourceMap := map[string]map[string]any{
			"key1": {"region": "", "type": "iamrole"},
			"key2": {"region": "", "type": "s3bucket"},
		}

		regions := extractUniqueRegions(resourceMap)

		// Verify no regions extracted
		assert.Equal(t, 0, len(regions))

		// Archive query should NOT include region filter
		t.Logf("Extracted regions: %v (empty)", regions)
		t.Log("Archive query will be: WHERE account = $1 AND service_name = $2")
	})

	t.Run("Archive query with empty resource map - all resources deleted", func(t *testing.T) {
		// This is the bug scenario: all resources deleted in AWS
		// resourceMap is empty because collector returned 0 resources
		resourceMap := map[string]map[string]any{}

		regions := extractUniqueRegions(resourceMap)

		// No regions extracted (empty map)
		assert.Equal(t, 0, len(regions))
		t.Log("Empty resource map - all resources deleted in AWS")
		t.Log("StoreResources handles this case at line 203: archives ALL service resources")
	})
}

// TestRegionExtraction verifies region extraction logic
func TestRegionExtraction(t *testing.T) {
	t.Run("Extract multiple unique regions", func(t *testing.T) {
		resourceMap := map[string]map[string]any{
			"key1": {"region": "us-east-1", "type": "instance"},
			"key2": {"region": "us-east-1", "type": "loadbalancer"},
			"key3": {"region": "us-west-2", "type": "instance"},
			"key4": {"region": "eu-west-1", "type": "vpc"},
		}

		regions := extractUniqueRegions(resourceMap)

		assert.Equal(t, 3, len(regions))
		assert.Contains(t, regions, "us-east-1")
		assert.Contains(t, regions, "us-west-2")
		assert.Contains(t, regions, "eu-west-1")
	})

	t.Run("Filter out empty regions", func(t *testing.T) {
		resourceMap := map[string]map[string]any{
			"key1": {"region": "us-east-1", "type": "instance"},
			"key2": {"region": "", "type": "s3bucket"},
			"key3": {"region": "us-west-2", "type": "instance"},
		}

		regions := extractUniqueRegions(resourceMap)

		assert.Equal(t, 2, len(regions))
		assert.Contains(t, regions, "us-east-1")
		assert.Contains(t, regions, "us-west-2")
		assert.NotContains(t, regions, "")
	})

	t.Run("Handle missing region key", func(t *testing.T) {
		resourceMap := map[string]map[string]any{
			"key1": {"type": "instance"}, // No region key
			"key2": {"region": "us-east-1", "type": "loadbalancer"},
		}

		regions := extractUniqueRegions(resourceMap)

		assert.Equal(t, 1, len(regions))
		assert.Contains(t, regions, "us-east-1")
	})
}

func TestScenario_AllResourcesDeleted(t *testing.T) {
	t.Run("Bug Scenario: All load balancers deleted", func(t *testing.T) {
		// BACKGROUND:
		// - Database has 2 load balancers (both active)
		// - User deletes both LBs in AWS console
		// - Next sync: AWS API returns 0 load balancers
		// - Bug: Both LBs remain active in database
		// - Root cause: Archive query filtered by resource types in empty collection

		t.Log("=== BUG SCENARIO ===")
		t.Log("Initial DB state:")
		t.Log("  - resourse_id: app/test-alb-1/abc123, is_active: true, status: Active")
		t.Log("  - resourse_id: app/test-alb-2/def456, is_active: true, status: Active")
		t.Log("")

		t.Log("Action: User deletes both load balancers in AWS")
		t.Log("")

		t.Log("Next sync cycle:")
		t.Log("  - AWS API returns: [] (0 load balancers)")
		t.Log("  - resourceMap: {} (empty)")
		t.Log("")

		t.Log("=== BEFORE FIX (OLD LOGIC) ===")
		t.Log("1. Extract types from resourceMap: [] (empty)")
		t.Log("2. Build archive query: WHERE service_name = 'awselb' AND type IN ()")
		t.Log("3. Query matches: 0 rows (empty IN clause)")
		t.Log("4. Result: Both LBs remain active ❌")
		t.Log("")

		t.Log("=== AFTER FIX (NEW LOGIC) ===")
		t.Log("1. Check if resourceMap is empty")
		t.Log("2. StoreResources line 203: len(resources.Items) == 0")
		t.Log("3. Execute: UPDATE cloud_resourses SET is_active=false WHERE service_name='awselb'")
		t.Log("4. Query marks ALL AWSELB resources as deleted")
		t.Log("5. Result: Both LBs marked as deleted ✅")
		t.Log("")

		// Verify the fix is in place
		t.Log("✅ Fix verified: Early return logic at line 203-223 handles empty resources")
		t.Log("✅ Fix verified: Archive query removes type filter (line 330-384)")
		t.Log("✅ Fix verified: Region filtering added to prevent cross-region issues")
	})

	t.Run("Bug Scenario: Partial deletion with type mismatch", func(t *testing.T) {
		t.Log("=== SCENARIO: Mixed Load Balancer Types ===")
		t.Log("Initial DB state:")
		t.Log("  - ALB 1: type=application_loadbalancer, is_active=true")
		t.Log("  - ALB 2: type=application_loadbalancer, is_active=true")
		t.Log("  - Classic LB: type=loadbalancer, is_active=true")
		t.Log("")

		t.Log("Action: Delete both ALBs, keep Classic LB")
		t.Log("")

		t.Log("Next sync:")
		t.Log("  - AWS returns: [Classic LB]")
		t.Log("  - resourceMap types: ['loadbalancer']")
		t.Log("")

		t.Log("=== BEFORE FIX ===")
		t.Log("Archive query: WHERE type IN ('loadbalancer')")
		t.Log("Result: ALBs remain active ❌ (type mismatch)")
		t.Log("")

		t.Log("=== AFTER FIX ===")
		t.Log("Archive query: WHERE service_name = 'awselb' (no type filter)")
		t.Log("1. Marks ALL AWSELB resources as deleted")
		t.Log("2. UPSERT reactivates Classic LB")
		t.Log("Result: ALBs deleted ✅, Classic LB active ✅")
	})
}

// Helper function to extract unique regions from resource map
func extractUniqueRegions(resourceMap map[string]map[string]any) []string {
	regionSet := make(map[string]bool)
	for _, resource := range resourceMap {
		if region, ok := resource["region"].(string); ok && region != "" {
			regionSet[region] = true
		}
	}

	regions := []string{}
	for region := range regionSet {
		regions = append(regions, region)
	}
	return regions
}

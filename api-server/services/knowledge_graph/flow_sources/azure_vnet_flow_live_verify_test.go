package flow_sources

import (
	"context"
	"database/sql"
	"log/slog"
	"os"
	"testing"

	"nudgebee/services/config"
	"nudgebee/services/security"
)

// TestVerifyAzureVNetFlowDiscovery_Live is an offline verification harness, NOT a
// CI unit test. It runs one account's discovery for real: VNets from the live
// inventory, `az network watcher flow-log list` and the read probes through a
// real cloud collector. It prints the same counts the "azure vnet flow
// discovery" log line carries.
//
// Skipped unless KG_VERIFY_DB_URL is set, so `make test` / CI never touch a DB
// or a cloud account:
//
//	KG_VERIFY_DB_URL='postgresql://postgres:...@localhost:5432/nudgebee?sslmode=disable' \
//	KG_VERIFY_TENANT='<tenant-uuid>' KG_VERIFY_AZURE_ACCOUNT='<cloud-account-uuid>' \
//	KG_VERIFY_COLLECTOR_URL='http://localhost:8031' KG_VERIFY_COLLECTOR_TOKEN='<X-ACTION-TOKEN>' \
//	go test ./knowledge_graph/flow_sources/ -run TestVerifyAzureVNetFlowDiscovery_Live -v
func TestVerifyAzureVNetFlowDiscovery_Live(t *testing.T) {
	dbURL := os.Getenv("KG_VERIFY_DB_URL")
	if dbURL == "" {
		t.Skip("KG_VERIFY_DB_URL not set — skipping live Azure discovery harness")
	}
	tenantID, accountID := os.Getenv("KG_VERIFY_TENANT"), os.Getenv("KG_VERIFY_AZURE_ACCOUNT")
	if tenantID == "" || accountID == "" || os.Getenv("KG_VERIFY_COLLECTOR_URL") == "" {
		t.Fatal("KG_VERIFY_TENANT, KG_VERIFY_AZURE_ACCOUNT and KG_VERIFY_COLLECTOR_URL are required")
	}

	prevURL, prevToken := config.Config.CloudCollectorServerUrl, config.Config.CloudCollectorServerToken
	config.Config.CloudCollectorServerUrl = os.Getenv("KG_VERIFY_COLLECTOR_URL")
	config.Config.CloudCollectorServerToken = os.Getenv("KG_VERIFY_COLLECTOR_TOKEN")
	defer func() {
		config.Config.CloudCollectorServerUrl, config.Config.CloudCollectorServerToken = prevURL, prevToken
	}()

	db, err := sql.Open("postgres", dbURL)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	defer func() { _ = db.Close() }()

	s := NewAzureVNetFlowSource(slog.Default())
	// Same query as listAzureVNetsFromInventory, on the harness's own connection.
	s.listVNets = func(tenant, account string) ([]azureVNetRow, error) {
		rows, err := db.Query(`
			SELECT DISTINCT resourse_id, COALESCE(region, '')
			FROM cloud_resourses
			WHERE tenant = $1 AND account = $2 AND cloud_provider = 'Azure'
			  AND type = 'virtualnetworks' AND is_active = true`, tenant, account)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		var out []azureVNetRow
		for rows.Next() {
			var r azureVNetRow
			if err := rows.Scan(&r.ResourceID, &r.Region); err != nil {
				return nil, err
			}
			out = append(out, r)
		}
		return out, rows.Err()
	}

	// Only the tenant id is read (the collector's x-tenant-id header); this
	// constructor needs no database manager, unlike the tenant-admin one.
	reqCtx := security.NewRequestContext(context.Background(), security.NewSecurityContextForAuditRelay(tenantID, ""), slog.Default(), nil, nil)
	st, ok := s.discoverAccount(reqCtx, tenantID, accountID)
	t.Logf("discovery for %s (ok=%v): %+v", accountID, ok, st)
}

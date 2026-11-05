package flow_sources

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"sort"
	"strings"
	"testing"
	"time"

	"nudgebee/services/cloud"
	"nudgebee/services/config"
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/security"
)

// Offline verification harnesses, NOT CI unit tests. They run the Azure flow
// source for real against one account: VNets and graph nodes from the live
// database (read-only), and the cloud calls through a real cloud collector.
// Nothing is written: discovery logs, and the edge harness returns the edges to
// the test instead of saving them.
//
// Skipped unless KG_VERIFY_DB_URL is set, so `make test` / CI never touch a DB
// or a cloud account:
//
//	KG_VERIFY_DB_URL='postgresql://postgres:...@localhost:5432/nudgebee?sslmode=disable' \
//	KG_VERIFY_TENANT='<tenant-uuid>' KG_VERIFY_AZURE_ACCOUNT='<cloud-account-uuid>' \
//	KG_VERIFY_COLLECTOR_URL='http://localhost:8031' KG_VERIFY_COLLECTOR_TOKEN='<X-ACTION-TOKEN>' \
//	go test ./knowledge_graph/flow_sources/ -run 'TestVerifyAzureVNetFlow.*_Live' -v
//
// The edge harness also takes KG_VERIFY_WINDOW_END (RFC 3339): the end of the
// hour of Traffic Analytics data to read, instead of 30 minutes ago.

type azureLiveVerify struct {
	s        *AzureVNetFlowSource
	reqCtx   *security.RequestContext
	db       *sql.DB
	tenantID string
	account  string
}

func newAzureLiveVerify(t *testing.T) *azureLiveVerify {
	t.Helper()
	dbURL := os.Getenv("KG_VERIFY_DB_URL")
	if dbURL == "" {
		t.Skip("KG_VERIFY_DB_URL not set — skipping live Azure flow harness")
	}
	tenantID, accountID := os.Getenv("KG_VERIFY_TENANT"), os.Getenv("KG_VERIFY_AZURE_ACCOUNT")
	if tenantID == "" || accountID == "" || os.Getenv("KG_VERIFY_COLLECTOR_URL") == "" {
		t.Fatal("KG_VERIFY_TENANT, KG_VERIFY_AZURE_ACCOUNT and KG_VERIFY_COLLECTOR_URL are required")
	}

	prevURL, prevToken := config.Config.CloudCollectorServerUrl, config.Config.CloudCollectorServerToken
	config.Config.CloudCollectorServerUrl = os.Getenv("KG_VERIFY_COLLECTOR_URL")
	config.Config.CloudCollectorServerToken = os.Getenv("KG_VERIFY_COLLECTOR_TOKEN")
	t.Cleanup(func() {
		config.Config.CloudCollectorServerUrl, config.Config.CloudCollectorServerToken = prevURL, prevToken
	})

	db, err := sql.Open("postgres", dbURL)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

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
	return &azureLiveVerify{s: s, reqCtx: reqCtx, db: db, tenantID: tenantID, account: accountID}
}

func TestVerifyAzureVNetFlowDiscovery_Live(t *testing.T) {
	v := newAzureLiveVerify(t)
	st, ok := v.s.discoverAccount(v.reqCtx, v.tenantID, v.account)
	t.Logf("discovery for %s (ok=%v): %+v", v.account, ok, st)
}

// TestVerifyAzureVNetFlowEdges_Live runs the edge path (edges mode) for one
// account over the account's active graph nodes and prints the edges it would
// write.
func TestVerifyAzureVNetFlowEdges_Live(t *testing.T) {
	v := newAzureLiveVerify(t)
	v.s.mode = azureVNetFlowModeEdges
	v.s.listAccounts = func(string) ([]string, error) { return []string{v.account}, nil }
	if os.Getenv("KG_VERIFY_LOCAL_AZ") == "1" {
		useLocalAzureCLI(t, v.s)
	}
	if end := os.Getenv("KG_VERIFY_WINDOW_END"); end != "" {
		at, err := time.Parse(time.RFC3339, end)
		if err != nil {
			t.Fatalf("KG_VERIFY_WINDOW_END: %v", err)
		}
		v.s.now = func() time.Time { return at.Add(azureFlowWindowLag) }
	}

	rows, err := v.db.Query(`
		SELECT id, node_type, COALESCE(cloud_account_id::text, ''), tenant_id, COALESCE(properties::text, '{}')
		FROM public.knowledge_graph_node
		WHERE tenant_id = $1 AND cloud_account_id = $2 AND is_active = true`, v.tenantID, v.account)
	if err != nil {
		t.Fatalf("query nodes: %v", err)
	}
	defer func() { _ = rows.Close() }()
	var nodes []*core.DbNode
	byID := map[string]string{}
	for rows.Next() {
		var id, nodeType, acct, tid, propsJSON string
		if err := rows.Scan(&id, &nodeType, &acct, &tid, &propsJSON); err != nil {
			t.Fatalf("scan: %v", err)
		}
		props := map[string]any{}
		_ = json.Unmarshal([]byte(propsJSON), &props)
		nodes = append(nodes, &core.DbNode{ID: id, NodeType: core.NodeType(nodeType), CloudAccountID: acct, TenantID: tid, Properties: props})
		byID[id], _ = props["name"].(string)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows: %v", err)
	}
	t.Logf("loaded %d active nodes for %s", len(nodes), v.account)

	edges, newNodes := v.s.buildAccountEdges(v.reqCtx, &core.FlowSourceBuildRequest{TenantID: v.tenantID, ExistingNodes: nodes}, v.account)
	for _, n := range newNodes {
		byID[n.ID], _ = n.Properties["name"].(string)
	}
	sort.Slice(edges, func(i, j int) bool { return edges[i].RelationshipType < edges[j].RelationshipType })
	for _, e := range edges {
		t.Logf("edge %s -%s-> %s dst_ports=%v connection_count=%v total_bytes=%v src_res=%v dst_res=%v",
			byID[e.SourceNodeID], e.RelationshipType, byID[e.DestinationNodeID],
			e.Properties["dst_ports"], e.Properties["connection_count"], e.Properties["total_bytes"],
			e.Properties["resolution_source_src"], e.Properties["resolution_source_dst"])
	}
	t.Logf("%d edges, %d new nodes", len(edges), len(newNodes))
}

// useLocalAzureCLI routes the source's Azure calls through the local `az` login
// instead of a cloud collector (KG_VERIFY_LOCAL_AZ=1): the flow-log listing as
// the same CLI command, and the Traffic Analytics query through
// `az monitor log-analytics query`, its rows turned into the labels the
// collector would return. For when no collector is reachable.
func useLocalAzureCLI(t *testing.T, s *AzureVNetFlowSource) {
	t.Helper()
	s.runCli = func(_ *security.RequestContext, _, command string) (string, error) {
		args := strings.Fields(command)
		out, err := exec.Command(args[0], args[1:]...).Output()
		return string(out), err
	}
	s.queryTA = func(_ *security.RequestContext, _, workspaceResourceID, kql string, start, end time.Time, _ int64) ([]cloud.LogMessage, error) {
		ws, err := exec.Command("az", "monitor", "log-analytics", "workspace", "show", "--ids", workspaceResourceID, "--query", "customerId", "-o", "tsv").Output()
		if err != nil {
			return nil, err
		}
		span := start.UTC().Format(time.RFC3339) + "/" + end.UTC().Format(time.RFC3339)
		out, err := exec.Command("az", "monitor", "log-analytics", "query", "-w", strings.TrimSpace(string(ws)), "--timespan", span, "--analytics-query", kql, "-o", "json").Output()
		if err != nil {
			return nil, err
		}
		var rows []map[string]any
		if err := json.Unmarshal(out, &rows); err != nil {
			return nil, err
		}
		msgs := make([]cloud.LogMessage, 0, len(rows))
		for _, r := range rows {
			var m cloud.LogMessage
			for k, val := range r {
				m.Labels = append(m.Labels, cloud.LogLabel{Label: k, Value: fmt.Sprintf("%v", val)})
			}
			msgs = append(msgs, m)
		}
		return msgs, nil
	}
}

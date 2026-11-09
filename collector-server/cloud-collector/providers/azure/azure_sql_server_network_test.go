package azure

import (
	"errors"
	"os"
	"reflect"
	"regexp"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/azcore/to"
	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/sql/armsql"

	"nudgebee/collector/cloud/providers"
)

const testSQLServerID = "/subscriptions/sub-1/resourceGroups/rg/providers/Microsoft.Sql/servers/sql-app"

func resetSQLServerRulesCache() {
	sqlServerRulesCacheMu.Lock()
	sqlServerRulesCache = map[string]sqlServerRulesEntry{}
	sqlServerRulesCacheMu.Unlock()
}

// The map carries the server's public access and private endpoint connections
// as ARM returns them, plus the rules with their state.
func TestSQLServerNetwork_FromARMServer(t *testing.T) {
	server := armsql.Server{
		ID: to.Ptr(testSQLServerID),
		Properties: &armsql.ServerProperties{
			PublicNetworkAccess: to.Ptr(armsql.ServerNetworkAccessFlagDisabled),
			PrivateEndpointConnections: []*armsql.ServerPrivateEndpointConnection{{
				ID: to.Ptr(testSQLServerID + "/privateEndpointConnections/pe1"),
				Properties: &armsql.PrivateEndpointConnectionProperties{
					PrivateEndpoint: &armsql.PrivateEndpointProperty{ID: to.Ptr("/subscriptions/sub-1/resourceGroups/rg/providers/Microsoft.Network/privateEndpoints/pe-sql")},
					PrivateLinkServiceConnectionState: &armsql.PrivateLinkServiceConnectionStateProperty{
						Status: to.Ptr(armsql.PrivateLinkServiceConnectionStateStatusApproved),
					},
				},
			}},
		},
	}
	rules := []map[string]any{{"subnet_id": "/subscriptions/sub-1/resourcegroups/rg/providers/microsoft.network/virtualnetworks/v/subnets/s", "state": "Ready"}}

	got := sqlServerNetwork(testSQLServerID, structToMap(server), rules, nil)

	if got["server_id"] != testSQLServerID || got["public_network_access"] != "Disabled" || got["virtual_network_rules_error"] != false {
		t.Errorf("network = %v", got)
	}
	if !reflect.DeepEqual(got["virtual_network_rules"], rules) {
		t.Errorf("rules = %v", got["virtual_network_rules"])
	}
	pecs, _ := got["private_endpoint_connections"].([]any)
	if len(pecs) != 1 {
		t.Fatalf("private_endpoint_connections = %v", got["private_endpoint_connections"])
	}
	// The KG reads this shape (sources/azure approvedPrivateEndpointIDs).
	props, _ := pecs[0].(map[string]any)["properties"].(map[string]any)
	pe, _ := props["privateEndpoint"].(map[string]any)
	state, _ := props["privateLinkServiceConnectionState"].(map[string]any)
	if pe["id"] == nil || state["status"] != "Approved" {
		t.Errorf("connection shape = %v", pecs[0])
	}
}

// A failed rules listing is flagged, never reported as "no rules".
func TestSQLServerNetwork_RulesError(t *testing.T) {
	got := sqlServerNetwork(testSQLServerID, map[string]any{}, nil, errors.New("429"))
	if got["virtual_network_rules_error"] != true {
		t.Errorf("error flag = %v", got["virtual_network_rules_error"])
	}
	if rules, _ := got["virtual_network_rules"].([]map[string]any); len(rules) != 0 {
		t.Errorf("rules = %v, want none", rules)
	}
	if pecs, _ := got["private_endpoint_connections"].([]any); pecs == nil || len(pecs) != 0 {
		t.Errorf("private_endpoint_connections = %v, want an empty list", got["private_endpoint_connections"])
	}
}

// The region goroutines of one sync list the same server; they share one call.
func TestCachedSQLServerRules_ConcurrentCallsShareOneFetch(t *testing.T) {
	resetSQLServerRulesCache()
	var calls atomic.Int32
	release := make(chan struct{})
	fetch := func() ([]map[string]any, error) {
		calls.Add(1)
		<-release
		return []map[string]any{{"subnet_id": "s"}}, nil
	}
	key := sqlServerRulesCacheKey("acct-1", testSQLServerID)
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if rules, err := cachedSQLServerRules(key, time.Now(), fetch); err != nil || len(rules) != 1 {
				t.Errorf("rules = %v, %v", rules, err)
			}
		}()
	}
	time.Sleep(50 * time.Millisecond) // let all three join the flight
	close(release)
	wg.Wait()
	if _, err := cachedSQLServerRules(key, time.Now(), fetch); err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("fetches = %d, want 1", n)
	}
}

// Two accounts can see one server through different credentials: separate entries.
func TestCachedSQLServerRules_KeyedByAccount(t *testing.T) {
	resetSQLServerRulesCache()
	var calls atomic.Int32
	fetch := func() ([]map[string]any, error) { calls.Add(1); return []map[string]any{}, nil }
	now := time.Now()
	for _, acct := range []string{"acct-1", "acct-2", "acct-1"} {
		if _, err := cachedSQLServerRules(sqlServerRulesCacheKey(acct, testSQLServerID), now, fetch); err != nil {
			t.Fatal(err)
		}
	}
	if n := calls.Load(); n != 2 {
		t.Errorf("fetches = %d, want 2 (one per account)", n)
	}
	if sqlServerRulesCacheKey("a", "/X/Y") != sqlServerRulesCacheKey("a", "/x/y") {
		t.Error("server id must be case-insensitive in the key")
	}
}

// An error is not cached, and an entry expires after the TTL.
func TestCachedSQLServerRules_ErrorsRetryAndTTL(t *testing.T) {
	resetSQLServerRulesCache()
	key := sqlServerRulesCacheKey("acct-1", testSQLServerID)
	now := time.Now()
	var calls atomic.Int32
	failing := func() ([]map[string]any, error) { calls.Add(1); return nil, errors.New("throttled") }
	if _, err := cachedSQLServerRules(key, now, failing); err == nil {
		t.Fatal("want the fetch error")
	}
	ok := func() ([]map[string]any, error) { calls.Add(1); return []map[string]any{}, nil }
	if _, err := cachedSQLServerRules(key, now, ok); err != nil {
		t.Fatalf("retry after an error: %v", err)
	}
	if _, err := cachedSQLServerRules(key, now.Add(time.Minute), ok); err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("fetches = %d, want 2 (error not cached, then a hit)", n)
	}
	if _, err := cachedSQLServerRules(key, now.Add(sqlServerRulesCacheTTL+time.Second), ok); err != nil {
		t.Fatal(err)
	}
	if n := calls.Load(); n != 3 {
		t.Errorf("fetches = %d after the TTL, want 3", n)
	}
}

// The cache stays bounded in a long-lived process.
func TestCachedSQLServerRules_Bounded(t *testing.T) {
	resetSQLServerRulesCache()
	now := time.Now()
	fetch := func() ([]map[string]any, error) { return []map[string]any{}, nil }
	for i := 0; i < sqlServerRulesCacheMax+10; i++ {
		key := sqlServerRulesCacheKey("acct", testSQLServerID+"-"+time.Duration(i).String())
		if _, err := cachedSQLServerRules(key, now, fetch); err != nil {
			t.Fatal(err)
		}
	}
	sqlServerRulesCacheMu.Lock()
	n := len(sqlServerRulesCache)
	sqlServerRulesCacheMu.Unlock()
	if n > sqlServerRulesCacheMax {
		t.Errorf("cache size = %d, want <= %d", n, sqlServerRulesCacheMax)
	}
}

// The new top-level key must not change any SQL recommendation. The checks in
// azure_sql.go read only meta.properties and meta.sku, and the alarm templates
// only Meta.properties.*; this pins both, and runs every SQL alarm template with
// and without the key.
func TestSQLRecommendationsIgnoreServerNetwork(t *testing.T) {
	src, err := os.ReadFile("azure_sql.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range regexp.MustCompile(`\.Meta\["([a-zA-Z_]+)"\]`).FindAllStringSubmatch(string(src), -1) {
		if m[1] != "properties" && m[1] != "sku" {
			t.Errorf("azure_sql.go reads meta key %q; check it against %s", m[1], nbServerNetworkKey)
		}
	}

	templates, err := LoadAzureAlarmTemplates("sql")
	if err != nil || len(templates) == 0 {
		t.Fatalf("sql alarm templates: %d, %v", len(templates), err)
	}
	base := providers.Resource{
		Id:          testSQLServerID + "/databases/orders",
		Type:        "Microsoft.Sql/servers/databases",
		ServiceName: "microsoft.sql/servers",
		Meta: map[string]any{"properties": map[string]any{
			"currentServiceObjectiveName": "S1", "requestedServiceObjectiveName": "S1", "status": "Online",
		}, "sku": map[string]any{"name": "Standard", "tier": "Standard"}},
	}
	with := base
	with.Meta = map[string]any{"properties": base.Meta["properties"], "sku": base.Meta["sku"],
		nbServerNetworkKey: sqlServerNetwork(testSQLServerID, map[string]any{}, nil, nil)}
	for _, tmpl := range templates {
		if ShouldRecommendAzureAlarm(base, tmpl) != ShouldRecommendAzureAlarm(with, tmpl) {
			t.Errorf("template %s decides differently with %s present", tmpl.Name, nbServerNetworkKey)
		}
	}
}

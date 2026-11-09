package azure

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/Azure/azure-sdk-for-go/sdk/resourcemanager/sql/armsql"
	"golang.org/x/sync/singleflight"
)

// An Azure SQL database's network reach is set on its logical server: VNet
// rules, private endpoints and public network access. The knowledge graph's SQL
// caller source (#43477) needs them on the database node, so every database row
// carries its server's settings under the top-level meta key nbServerNetworkKey
// (#43476). No server rows are emitted: recommendations, metrics, the account
// summary and the database lists all treat every microsoft.sql/servers row as a
// database.
//
// VNet rules are a sub-resource and need their own call. sqlDatabaseService is
// regional but lists every server in the subscription for each crawled region
// (that repeat is what lets a server in a new region join the crawl set), so the
// call goes through a per-account cache with singleflight: the region
// goroutines of one sync share one call per server.
const nbServerNetworkKey = "nb_server_network"

const (
	sqlServerRulesCacheTTL = 10 * time.Minute
	sqlServerRulesCacheMax = 5000
)

type sqlServerRulesEntry struct {
	rules     []map[string]any
	expiresAt time.Time
}

var (
	sqlServerRulesFlight  singleflight.Group
	sqlServerRulesCacheMu sync.Mutex
	sqlServerRulesCache   = map[string]sqlServerRulesEntry{}
)

// sqlServerRulesCacheKey includes the account: one collector serves every
// tenant, and two accounts can see the same server through different
// credentials.
func sqlServerRulesCacheKey(accountID, serverID string) string {
	return accountID + "|" + strings.ToLower(serverID)
}

// cachedSQLServerRules returns a server's VNet rules, fetching them at most once
// per key per TTL. Concurrent callers share one in-flight fetch; an error is
// returned to that flight's callers and not cached, so the next sync retries.
func cachedSQLServerRules(key string, now time.Time, fetch func() ([]map[string]any, error)) ([]map[string]any, error) {
	sqlServerRulesCacheMu.Lock()
	if e, ok := sqlServerRulesCache[key]; ok && now.Before(e.expiresAt) {
		sqlServerRulesCacheMu.Unlock()
		return e.rules, nil
	}
	sqlServerRulesCacheMu.Unlock()

	v, err, _ := sqlServerRulesFlight.Do(key, func() (any, error) {
		rules, err := fetch()
		if err != nil {
			return nil, err
		}
		sqlServerRulesCacheMu.Lock()
		defer sqlServerRulesCacheMu.Unlock()
		if len(sqlServerRulesCache) >= sqlServerRulesCacheMax {
			for k, e := range sqlServerRulesCache {
				if !now.Before(e.expiresAt) {
					delete(sqlServerRulesCache, k)
				}
			}
			if len(sqlServerRulesCache) >= sqlServerRulesCacheMax {
				sqlServerRulesCache = map[string]sqlServerRulesEntry{}
			}
		}
		sqlServerRulesCache[key] = sqlServerRulesEntry{rules: rules, expiresAt: now.Add(sqlServerRulesCacheTTL)}
		return rules, nil
	})
	if err != nil {
		return nil, err
	}
	rules, ok := v.([]map[string]any)
	if !ok {
		return nil, fmt.Errorf("sql server rules cache: unexpected value %T", v)
	}
	return rules, nil
}

// listSQLServerVNetRules lists a server's VNet rules as {subnet_id, state}.
// Every rule is kept with its state; the knowledge graph decides which count.
func listSQLServerVNetRules(ctx context.Context, client *armsql.VirtualNetworkRulesClient, resourceGroup, serverName string) ([]map[string]any, error) {
	rules := []map[string]any{}
	pager := client.NewListByServerPager(resourceGroup, serverName, nil)
	for pager.More() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range page.Value {
			if r == nil || r.Properties == nil || r.Properties.VirtualNetworkSubnetID == nil {
				continue
			}
			rule := map[string]any{"subnet_id": strings.ToLower(*r.Properties.VirtualNetworkSubnetID)}
			if r.Properties.State != nil {
				rule["state"] = string(*r.Properties.State)
			}
			rules = append(rules, rule)
		}
	}
	return rules, nil
}

// sqlServerNetwork builds the nbServerNetworkKey value for one server.
// serverMeta is structToMap(server): its ARM properties carry
// publicNetworkAccess and privateEndpointConnections as Azure returns them.
func sqlServerNetwork(serverID string, serverMeta map[string]any, rules []map[string]any, rulesErr error) map[string]any {
	network := map[string]any{
		"server_id":                   serverID,
		"virtual_network_rules":       []map[string]any{},
		"virtual_network_rules_error": rulesErr != nil,
	}
	if rulesErr == nil && rules != nil {
		network["virtual_network_rules"] = rules
	}
	props, _ := serverMeta["properties"].(map[string]any)
	if v, ok := props["publicNetworkAccess"].(string); ok && v != "" {
		network["public_network_access"] = v
	}
	if pecs, ok := props["privateEndpointConnections"].([]any); ok {
		network["private_endpoint_connections"] = pecs
	} else {
		network["private_endpoint_connections"] = []any{}
	}
	return network
}

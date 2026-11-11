package azure

import (
	"strings"

	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/knowledge_graph/sources"
)

// databaseProperties is the shared concrete-property set for Azure managed
// databases — both roll up to NodeTypeDatabase and are populated by
// extractDatabaseMetadata + extractCommonNetworkIDs. Universal base keys
// (name/region/subtype/...) are implicit.
var databaseProperties = []core.PropertyDef{
	{Name: "dns_name", Indexed: true}, // ~ endpoint (fqdn / endpoint)
	{Name: "port", Indexed: true},
	{Name: "resource_group", Indexed: true},
	{Name: "vnet_id"},
	{Name: "subnet_id"},
	{Name: "nsg_id"},
}

// azureSQLDatabaseSchema / azureCosmosDBSchema are the concrete per-specific_type
// property schemas for the two Azure database specific_types azureDatabaseLabel
// resolves (below). azureSQLDatabaseParityProps /
// azureCosmosDBParityProps document the remaining provider fields not yet emitted
// by our extractor. They are appended per-specific_type because the two database
// models diverge — kept out of the shared databaseProperties for that reason.
// Additional provider fields (not yet emitted by our extractor):
var azureSQLDatabaseParityProps = []core.PropertyDef{
	{Name: "kind"},
	{Name: "creation_date"},
	{Name: "database_id"},
	{Name: "max_size_bytes"},
	{Name: "license_type"},
	{Name: "default_secondary_location"},
	{Name: "elastic_pool_id"},
	{Name: "collation"},
	{Name: "failover_group_id"},
	{Name: "zone_redundant"},
	{Name: "restorable_dropped_database_id"},
	{Name: "recoverable_database_id"},
}

// Additional provider fields (not yet emitted by our extractor):
// (document_endpoint is represented by the declared dns_name field)
var azureCosmosDBParityProps = []core.PropertyDef{
	{Name: "kind"},
	{Name: "ipruleslist"},
	{Name: "capabilities"},
	{Name: "enable_automatic_failover"},
	{Name: "provisioning_state"},
	{Name: "enable_multiple_write_locations"},
	{Name: "database_account_offer_type"},
	{Name: "public_network_access"},
	{Name: "enable_cassandra_connector"},
	{Name: "connector_offer"},
	{Name: "disable_key_based_metadata_write_access"},
	{Name: "key_vault_key_uri"},
	{Name: "enable_free_tier"},
	{Name: "enable_analytical_storage"},
	{Name: "default_consistency_level"}, // consistency_policy.default_consistency_level
	{Name: "max_staleness_prefix"},      // consistency_policy.max_staleness_prefix
	{Name: "max_interval_in_seconds"},   // consistency_policy.max_interval_in_seconds
}

// azureSQLDatabaseNetworkProps are the database's server network settings
// (extractSQLServerNetwork). The SQL caller flow source resolves private client
// IPs inside them.
var azureSQLDatabaseNetworkProps = []core.PropertyDef{
	// MySQL flexible servers, labelled AzureSQLDatabase today: the delegated
	// subnet of a private-access server.
	{Name: "delegated_subnet_id"},
	{Name: "sql_server_id"},
	{Name: "allowed_subnet_ids"},
	{Name: "private_endpoint_ids"},
	{Name: "public_network_access"},
	{Name: "server_network_incomplete"},
}

var azureSQLDatabaseSchema = core.SpecificTypeSchema{
	SpecificType: "AzureSQLDatabase",
	NodeType:     core.NodeTypeDatabase,
	Properties: append(append(append([]core.PropertyDef{}, databaseProperties...),
		azureSQLDatabaseNetworkProps...), azureSQLDatabaseParityProps...),
}

// azureCosmosDBNetworkProps say which networks can reach a Cosmos account
// privately: its firewall's VNet rules and its approved private endpoints. The
// Cosmos caller flow source resolves private client IPs inside them.
var azureCosmosDBNetworkProps = []core.PropertyDef{
	{Name: "is_virtual_network_filter_enabled"},
	{Name: "allowed_subnet_ids"},
	{Name: "private_endpoint_ids"},
}

var azureCosmosDBSchema = core.SpecificTypeSchema{
	SpecificType: "AzureCosmosDB",
	NodeType:     core.NodeTypeDatabase,
	Properties: append(append(append([]core.PropertyDef{}, databaseProperties...),
		azureCosmosDBNetworkProps...), azureCosmosDBParityProps...),
}

func init() {
	core.RegisterSpecificTypeSchema(azureSQLDatabaseSchema)
	core.RegisterSpecificTypeSchema(azureCosmosDBSchema)
}

// createSQLServerDatabaseEdges links each Azure SQL database to its parent SQL server
// (the parent SQL server contains the SQL database). Both are collected as
// NodeTypeDatabase nodes; a database's ARM ID is its server's ARM ID + "/databases/<db>",
// so the child is matched to its parent by ARM-ID prefix. Emitted as
// database -BELONGS_TO(azure_sql_server)-> server (child→parent, like the RDS
// cluster-membership edge). Generic on the "/databases/" segment, so it also links
// MySQL/MariaDB server→db where both are collected; Cosmos (no separate db nodes) is
// unaffected.
func (s *AzureSource) createSQLServerDatabaseEdges(nodes []*core.DbNode, req *core.SourceBuildRequest) []*core.DbEdge {
	edges := make([]*core.DbEdge, 0)

	// Index the database-family nodes by lowercased ARM ID (Azure IDs are case-insensitive).
	byARN := make(map[string]*core.DbNode)
	for _, n := range nodes {
		if arn, ok := n.Properties["arn"].(string); ok && arn != "" {
			byARN[strings.ToLower(arn)] = n
		}
	}

	const dbSeg = "/databases/"
	for _, node := range nodes {
		arn, ok := node.Properties["arn"].(string)
		if !ok || arn == "" {
			continue
		}
		lower := strings.ToLower(arn)
		idx := strings.Index(lower, dbSeg)
		if idx < 0 {
			continue // server nodes (and non-server-scoped DBs) carry no "/databases/" segment
		}
		serverARN := lower[:idx]
		if server, exists := byARN[serverARN]; exists && server.ID != node.ID {
			edges = append(edges, s.createEdge(node, server, core.RelationshipBelongsTo,
				map[string]interface{}{"connection_type": "azure_sql_server"}, req))
		}
	}

	return edges
}

func (s *AzureSource) extractDatabaseMetadata(properties map[string]interface{}, metaMap map[string]interface{}) {
	if fqdn, ok := metaMap["fullyQualifiedDomainName"].(string); ok && fqdn != "" {
		properties["dns_name"] = fqdn
	}
	if endpoint, ok := metaMap["endpoint"].(string); ok && endpoint != "" {
		properties["dns_name"] = endpoint
	}
	if port, ok := metaMap["port"]; ok {
		properties["port"] = port
	}
	if properties["specific_type"] == "AzureCosmosDB" {
		extractCosmosNetworkMetadata(properties, metaMap)
	}
	// A MySQL or PostgreSQL flexible server with private access lives in a
	// delegated subnet (properties.network); their caller sources reach it from
	// that VNet.
	if svc := strings.ToLower(stringValue(properties["service_name"])); svc == "microsoft.dbformysql/flexibleservers" ||
		svc == "microsoft.dbforpostgresql/flexibleservers" {
		network, _ := metaMap["network"].(map[string]interface{})
		if id, _ := network["delegatedSubnetResourceId"].(string); id != "" {
			properties["delegated_subnet_id"] = strings.ToLower(id)
		}
	}
}

func stringValue(v interface{}) string {
	s, _ := v.(string)
	return s
}

// extractCosmosNetworkMetadata reads a Cosmos account's network access (metaMap
// is its `properties`): whether the firewall limits it to VNet rules, the subnets
// those rules allow, and its private endpoints. Only approved private endpoint
// connections count; a pending or rejected one carries no traffic. IDs are
// lowercased to match node resource ids.
func extractCosmosNetworkMetadata(properties map[string]interface{}, metaMap map[string]interface{}) {
	if enabled, ok := metaMap["isVirtualNetworkFilterEnabled"].(bool); ok {
		properties["is_virtual_network_filter_enabled"] = enabled
	}
	var subnets []string
	rules, _ := metaMap["virtualNetworkRules"].([]interface{})
	for _, raw := range rules {
		rule, _ := raw.(map[string]interface{})
		if id, _ := rule["id"].(string); id != "" {
			subnets = append(subnets, strings.ToLower(id))
		}
	}
	if len(subnets) > 0 {
		properties["allowed_subnet_ids"] = subnets
	}
	if endpoints := approvedPrivateEndpointIDs(metaMap); len(endpoints) > 0 {
		properties["private_endpoint_ids"] = endpoints
	}
}

// nbServerNetworkKey is the top-level meta key the collector puts an Azure SQL
// database's server network settings under (collector azure_sql_server_network.go).
const nbServerNetworkKey = "nb_server_network"

// extractSQLServerNetwork reads an Azure SQL database's server network
// settings: the VNet rules in state Ready (or with no state), the approved
// private endpoints, public network access, and the server id that groups the
// server's databases. A failed rules listing marks the reach incomplete, so the
// caller source treats it as unknown rather than "no rule". A row without the
// key (an older collector, a billing-only row) gets none of these properties.
func extractSQLServerNetwork(properties map[string]interface{}, raw interface{}) {
	network, ok := raw.(map[string]interface{})
	if !ok {
		return
	}
	serverID, _ := network["server_id"].(string)
	if serverID == "" {
		return
	}
	properties["sql_server_id"] = strings.ToLower(serverID)
	if access, _ := network["public_network_access"].(string); access != "" {
		properties["public_network_access"] = access
	}
	if failed, _ := network["virtual_network_rules_error"].(bool); failed {
		properties["server_network_incomplete"] = true
	}
	var subnets []string
	rules, _ := network["virtual_network_rules"].([]interface{})
	for _, raw := range rules {
		rule, _ := raw.(map[string]interface{})
		if state, _ := rule["state"].(string); state != "" && !strings.EqualFold(state, "Ready") {
			continue
		}
		if id, _ := rule["subnet_id"].(string); id != "" {
			subnets = append(subnets, strings.ToLower(id))
		}
	}
	if len(subnets) > 0 {
		properties["allowed_subnet_ids"] = subnets
	}
	if endpoints := approvedPrivateEndpointIDs(map[string]interface{}{
		"privateEndpointConnections": network["private_endpoint_connections"],
	}); len(endpoints) > 0 {
		properties["private_endpoint_ids"] = endpoints
	}
}

// approvedPrivateEndpointIDs lists a resource's approved private endpoint
// connections (metaMap is its `properties`), lowercased. A pending or rejected
// connection carries no traffic.
func approvedPrivateEndpointIDs(metaMap map[string]interface{}) []string {
	var endpoints []string
	connections, _ := metaMap["privateEndpointConnections"].([]interface{})
	for _, raw := range connections {
		connection, _ := raw.(map[string]interface{})
		props, _ := connection["properties"].(map[string]interface{})
		state, _ := props["privateLinkServiceConnectionState"].(map[string]interface{})
		if status, _ := state["status"].(string); !strings.EqualFold(status, "Approved") {
			continue
		}
		endpoint, _ := props["privateEndpoint"].(map[string]interface{})
		if id, _ := endpoint["id"].(string); id != "" {
			endpoints = append(endpoints, strings.ToLower(id))
		}
	}
	return endpoints
}

// azureDatabaseLabel tells a Cosmos DB account from a SQL one. Both arrive as
// Database rows and only the provider that reported them says which engine it
// is, so this reads the row rather than the kind.
func azureDatabaseLabel(resource *sources.CloudResourceRow) string {
	service := strings.ToLower(resource.ServiceName)
	if strings.Contains(service, "cosmos") || strings.Contains(service, "documentdb") {
		return "AzureCosmosDB"
	}
	return "AzureSQLDatabase"
}

// The inventory rows this file's resources claim: what each row's node
// type, concrete label and metadata extraction are (see kinds.go).
func init() {
	registerKind(resourceKind{
		Types:    []string{"cosmosdbaccount", "databaseaccounts", "databases", "flexibleservers", "servers", "sqldatabase", "sqlserver"},
		NodeType: core.NodeTypeDatabase,
		Label:    azureDatabaseLabel,
		Extract:  (*AzureSource).extractDatabaseMetadata,
	})
	registerKind(resourceKind{
		Service:  "microsoft.dbformariadb",
		NodeType: core.NodeTypeDatabase,
		Label:    azureDatabaseLabel,
		Extract:  (*AzureSource).extractDatabaseMetadata,
	})
	registerKind(resourceKind{
		Service:  "microsoft.dbformysql",
		NodeType: core.NodeTypeDatabase,
		Label:    azureDatabaseLabel,
		Extract:  (*AzureSource).extractDatabaseMetadata,
	})
	registerKind(resourceKind{
		Service:  "microsoft.dbforpostgresql",
		NodeType: core.NodeTypeDatabase,
		Label:    azureDatabaseLabel,
		Extract:  (*AzureSource).extractDatabaseMetadata,
	})
	registerKind(resourceKind{
		Service:  "microsoft.documentdb",
		NodeType: core.NodeTypeDatabase,
		Label:    azureDatabaseLabel,
		Extract:  (*AzureSource).extractDatabaseMetadata,
	})
	registerKind(resourceKind{
		Service:  "microsoft.sql",
		NodeType: core.NodeTypeDatabase,
		Label:    azureDatabaseLabel,
		Extract:  (*AzureSource).extractDatabaseMetadata,
	})
}

// The edges the account build asks this file's resources for (see dispatch.go).
func init() {
	// Databases get the default VNet attachment, plus the containment edge from
	// the SQL server that holds them.
	registerEdgeStep(edgeStep{NodeType: core.NodeTypeDatabase, Name: "default_vnet",
		Build: func(s *AzureSource, nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
			return s.createDefaultVNetEdges(nodes, lookup, req)
		}})
	registerEdgeStep(edgeStep{NodeType: core.NodeTypeDatabase, Name: "sql_server_database",
		Build: func(s *AzureSource, nodes []*core.DbNode, lookup *sources.NodeLookup, req *core.SourceBuildRequest) []*core.DbEdge {
			return s.createSQLServerDatabaseEdges(nodes, req)
		}})
}

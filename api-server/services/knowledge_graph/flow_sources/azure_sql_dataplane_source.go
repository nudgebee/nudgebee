package flow_sources

import (
	"log/slog"
	"strconv"
	"strings"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/knowledge_graph/core"
)

// Azure SQL auditing logs → CALLS edges to the database (issue #43477).
//
// SQL auditing writes each event to AzureDiagnostics (Category
// SQLSecurityAuditEvents) with the client IP. Measured on a test bed: with
// server-level auditing every row is filed under the server's master database
// and a database-scoped query returns nothing, so the query runs once per
// **server** (the unit) and rows are routed to the database named in
// database_name_s (the target). With both server- and database-level auditing
// each event is logged twice, under master and under the database, with
// different event ids: the count is taken per copy and the larger kept.
//
// Reach: service-endpoint traffic needs a VNet rule on the server, so only the
// rule's subnets (and private endpoints) reach the databases. The settings come
// from the collector's nb_server_network key (#43476); a database row without
// it isn't a target. Managed Instance databases never carry it.
//
// request_count = audited successful events: statements when the server audits
// BATCH_COMPLETED_GROUP (the default), else logins. Not comparable with Cosmos or
// Storage request counts.
//
// Switched off by config kg_azure_sql_callers_enabled=false (default true).

const azureSQLDataPlaneSourceName = "azure-sql-dataplane"

// defaultSQLWindow is shorter than the other services': audit logs a row per
// statement, and a caller quieter than the window drops off until it calls again.
const defaultSQLWindow = 6 * time.Hour

// sqlCallerQuery is scoped to the server. column_ifexists keeps it valid in a
// workspace that has AzureDiagnostics but no SQL audit columns yet; the print
// leg keeps it valid with no AzureDiagnostics at all.
var sqlCallerQuery = `union isfuzzy=true
 (AzureDiagnostics | where Category == "SQLSecurityAuditEvents"
  | project res=tolower(_ResourceId), db=tolower(tostring(column_ifexists("database_name_s", ""))),
            ip=tostring(column_ifexists("client_ip_s", "")), ok=tostring(column_ifexists("succeeded_s", "")),
            action=tostring(column_ifexists("action_name_s", "")), app=tostring(column_ifexists("application_name_s", "")), t=TimeGenerated),
 (print probe=1 | where false | project res="", db="", ip="", ok="", action="", app="", t=now())
| where ok == "true" and action in ("BATCH COMPLETED", "RPC COMPLETED", "DATABASE AUTHENTICATION SUCCEEDED") and db != "" and ip != ""
| extend rid=strcat(tostring(split(res, "/databases/")[0]), "/databases/", db),
         copy=iff(res endswith "/databases/master", "server", "database")
| summarize n=count(), last_seen=max(t), user_agent=take_any(app) by copy, rid, ip
| summarize request_count=max(n), last_seen=max(last_seen), user_agent=take_any(user_agent) by rid, ip
| extend failed_request_count=0
| sort by rid asc, request_count desc
| extend rk=row_number(1, prev(rid) != rid)
| where rk <= ` + strconv.Itoa(dataPlaneTopCallersPerTarget)

var sqlCallerService = callerService{
	source:         azureSQLDataPlaneSourceName,
	label:          "Azure SQL",
	connectionType: "sql_data_plane",
	target:         callerTarget{prefix: "sql"},
	query:          sqlCallerQuery,
	isTarget: func(n *core.DbNode) bool {
		return n.SpecificType == "AzureSQLDatabase" && stringProp(n, "sql_server_id") != "" &&
			!strings.HasSuffix(lowerResourceID(n), "/databases/master")
	},
	unitOf:    func(n *core.DbNode) string { return stringProp(n, "sql_server_id") },
	reachSpec: sqlReachSpec,
}

// sqlReachSpec reads a database's server network keys (sources/azure/database.go
// extractSQLServerNetwork). A VNet rule is always required for service-endpoint
// traffic, so the filter is always on.
func sqlReachSpec(n *core.DbNode) reachSpec {
	incomplete, _ := n.Properties["server_network_incomplete"].(bool)
	return reachSpec{
		filterOn:           true,
		allowedSubnetIDs:   stringSliceProp(n, "allowed_subnet_ids"),
		privateEndpointIDs: stringSliceProp(n, "private_endpoint_ids"),
		publicDisabled:     strings.EqualFold(stringProp(n, "public_network_access"), "Disabled"),
		region:             core.NormalizeRegion(stringProp(n, "region")),
		incomplete:         incomplete,
	}
}

func init() {
	registerCallerService(sqlCallerService,
		"Azure SQL auditing logs (CALLS from the app or VM behind each private client IP to the database)",
		func(logger *slog.Logger) core.FlowSourceInterface { return NewAzureSQLDataPlaneSource(logger) })
}

// AzureSQLDataPlaneSource turns Azure SQL auditing logs into CALLS edges.
type AzureSQLDataPlaneSource struct {
	*azureCallerSource
}

// NewAzureSQLDataPlaneSource creates the source; kg_azure_sql_callers_enabled
// (default true) switches it off.
func NewAzureSQLDataPlaneSource(logger *slog.Logger) *AzureSQLDataPlaneSource {
	window := defaultSQLWindow
	if h := config.Config.KGAzureSQLCallersWindowHours; h > 0 {
		window = time.Duration(h) * time.Hour
	}
	return &AzureSQLDataPlaneSource{newAzureCallerSource(sqlCallerService,
		config.Config.KGAzureSQLCallersEnabled, window, logger)}
}

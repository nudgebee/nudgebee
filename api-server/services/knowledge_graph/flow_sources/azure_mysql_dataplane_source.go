package flow_sources

import (
	"log/slog"
	"regexp"
	"strconv"

	"nudgebee/services/config"
	"nudgebee/services/knowledge_graph/core"
)

// Azure Database for MySQL flexible server audit logs → CALLS edges to the
// server (issue #43478).
//
// The server's audit log (AzureDiagnostics, Category MySqlAuditLogs) records
// each connection with the client IP, and each statement when the GENERAL class
// is on. Measured on a test bed:
//   - with the default CONNECTION class a failed login is a plain CONNECT row,
//     indistinguishable from a success; CONNECTION_V2 adds status_d (0 ok,
//     1045 refused) and writes the IP IPv4-mapped (::ffff:10.30.1.4);
//   - a held-open connection logs one CONNECT and then nothing unless GENERAL
//     is on, so a pool appears only when it (re)connects within the window.
//
// Reach: MySQL has no service endpoints, so a private client IP proves a
// private path. A private-access server lives in a delegated subnet: its VNet
// and peers are known paths (delegated_vnet). A public-access server's private
// endpoints are found from the endpoint side (the SDK the collector uses can't
// list them). With neither found in the build, reach is incomplete, never a veto.
//
// request_count = successful audit rows per client IP: CONNECT rows (status 0,
// or no status under CONNECTION) plus query rows (error 0); count_kind says
// whether query rows were seen. Not comparable with Cosmos or Storage request
// counts.
//
// Switched off by config kg_azure_mysql_callers_enabled=false (default true).

const azureMySQLDataPlaneSourceName = "azure-mysql-dataplane"

// mysqlCallerQuery is scoped to the server. When both CONNECTION and
// CONNECTION_V2 are on (or the window spans a switch between them), each
// connection is logged twice under two IP spellings: if any CONNECT row carries
// status_d the status-less ones are ignored. IPv4-mapped IPs are unwrapped
// before grouping. column_ifexists and the print leg keep the query valid in a
// workspace without MySQL audit columns.
var mysqlCallerQuery = `let src = union isfuzzy=true
 (AzureDiagnostics | where Category == "MySqlAuditLogs"
  | project cls=tostring(column_ifexists("event_class_s", "")), sub=tostring(column_ifexists("event_subclass_s", "")),
            ip0=tostring(column_ifexists("ip_s", "")), usr=tostring(column_ifexists("user_s", "")),
            status=todouble(column_ifexists("status_d", real(null))), err=todouble(column_ifexists("error_code_d", real(null))), t=TimeGenerated),
 (print probe=1 | where false | project cls="", sub="", ip0="", usr="", status=real(null), err=real(null), t=now());
let has_v2 = toscalar(src | where cls == "connection_log" and sub == "CONNECT" and isnotnull(status) | count) > 0;
src
| where (cls == "connection_log" and sub == "CONNECT") or cls == "general_log"
| where cls != "connection_log" or (has_v2 and isnotnull(status)) or (not(has_v2) and isnull(status))
| extend ip=iff(tolower(ip0) startswith "::ffff:", substring(ip0, 7), ip0)
| where ip != ""
| extend is_failed=(cls == "connection_log" and coalesce(status, 0.0) > 0) or (cls == "general_log" and coalesce(err, 0.0) > 0)
| summarize request_count=countif(not(is_failed)), failed_request_count=countif(is_failed), query_rows=countif(cls == "general_log"),
            last_seen=max(t), user_agent=take_any(usr) by ip
| where request_count > 0
| extend rid="", count_kind=iff(query_rows > 0, "audit_events", "connections")
| project-away query_rows
| top ` + strconv.Itoa(dataPlaneTopCallersPerTarget) + ` by request_count desc`

// mysqlServerID matches a MySQL flexible server's own ARM id. Its databases and
// configurations are not targets.
var mysqlServerID = regexp.MustCompile(`/providers/microsoft\.dbformysql/flexibleservers/[^/]+$`)

var mysqlCallerService = callerService{
	source:         azureMySQLDataPlaneSourceName,
	label:          "Azure MySQL",
	connectionType: "mysql_data_plane",
	target:         callerTarget{prefix: "mysql"},
	query:          mysqlCallerQuery,
	// Today these nodes are labelled AzureSQLDatabase; the id is the stable test.
	isTarget:  func(n *core.DbNode) bool { return mysqlServerID.MatchString(lowerResourceID(n)) },
	reachSpec: flexibleServerReachSpec,
}

// flexibleServerReachSpec is the reach of an Azure Database flexible server (MySQL and
// PostgreSQL): a delegated subnet (private access) or private endpoints found
// from the endpoint side; neither → incomplete.
func flexibleServerReachSpec(n *core.DbNode) reachSpec {
	spec := reachSpec{
		filterOn:            true, // no service endpoints exist for MySQL
		privateLinkTargetID: lowerResourceID(n),
		noPathIsUnknown:     true,
		region:              core.NormalizeRegion(stringProp(n, "region")),
	}
	if subnet := stringProp(n, "delegated_subnet_id"); subnet != "" {
		spec.injectedSubnetIDs = []string{subnet}
	}
	return spec
}

func init() {
	registerCallerService(mysqlCallerService,
		"Azure Database for MySQL audit logs (CALLS from the app or VM behind each private client IP to the server)",
		func(logger *slog.Logger) core.FlowSourceInterface { return NewAzureMySQLDataPlaneSource(logger) })
}

// AzureMySQLDataPlaneSource turns MySQL flexible server audit logs into CALLS edges.
type AzureMySQLDataPlaneSource struct {
	*azureCallerSource
}

// NewAzureMySQLDataPlaneSource creates the source; kg_azure_mysql_callers_enabled
// (default true) switches it off.
func NewAzureMySQLDataPlaneSource(logger *slog.Logger) *AzureMySQLDataPlaneSource {
	return &AzureMySQLDataPlaneSource{newAzureCallerSource(mysqlCallerService,
		config.Config.KGAzureMySQLCallersEnabled, dataPlaneWindow(0), logger)}
}

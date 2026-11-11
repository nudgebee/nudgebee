package flow_sources

import (
	"log/slog"
	"regexp"
	"strconv"
	"time"

	"nudgebee/services/config"
	"nudgebee/services/knowledge_graph/core"
)

// Azure Database for PostgreSQL flexible server connection logs → CALLS edges to
// the server (issue #43479).
//
// PostgreSQL logs carry no client-IP column: with log_connections=on (the
// Azure default, as is log_line_prefix=%t-%c-) each connection logs
//
//	2026-11-10 09:13:59 UTC-6af2e057.918b-LOG:  connection received: host=10.30.1.4 port=59394
//	2026-11-10 09:13:59 UTC-6af2e057.918b-LOG:  connection authorized: user=… database=… application_name=…
//
// and a wrong password logs a FATAL "password authentication failed" line with
// the same session id (%c, unique across pid reuse). Measured on a test bed
// (PostgreSQL 16): one session per connection, so the query groups per session,
// then per client IP. PostgreSQL 18 changed connection logging (log_connections
// became a list), so a PG 18 server's lines must be checked when it ships.
//
//   - Both table modes (PGSQLServerLogs, AzureDiagnostics PostgreSQLLogs) are
//     read and counted separately; the larger count is kept, so a server sending
//     to both isn't double-counted (their ingestion lags differ).
//   - The built-in PgBouncer connects from 127.0.0.1, hiding the caller: it
//     becomes one postgres_ip_loopback near-miss ("pooled", not "no traffic").
//     A wrong password through PgBouncer never reaches the server log.
//   - [local] and 169.254.0.0/16 are Azure's own housekeeping: dropped.
//   - A customer log_line_prefix without %c: each received line is its own
//     group and counts as one attempt (failures not separable), count_kind
//     connection_attempts.
//
// Reach is MySQL's (flexibleServerReachSpec): delegated subnet, private endpoints
// from the endpoint side, or incomplete. Switched off by
// kg_azure_postgres_callers_enabled=false (default true).

const azurePostgresDataPlaneSourceName = "azure-postgres-dataplane"

// defaultPostgresWindow: a busy unpooled server logs a line per connection.
const defaultPostgresWindow = 6 * time.Hour

// The extraction patterns (RE2: Go regexp and KQL share the syntax). Tests run
// the captured Azure lines through them.
const (
	pgSessionIDPattern    = `^\S+ \S+ \S+-([0-9a-f]+\.[0-9a-f]+)-`
	pgReceivedHostPattern = `connection received: host=(\S+)`
	pgAppNamePattern      = `application_name=(\S*)`
)

var postgresCallerQuery = `let lines = union isfuzzy=true
 (PGSQLServerLogs | project t=TimeGenerated, msg=tostring(Message), lvl=tostring(ErrorLevel), tbl="dedicated"),
 (AzureDiagnostics | where Category == "PostgreSQLLogs"
  | project t=TimeGenerated, msg=tostring(column_ifexists("Message", "")), lvl=tostring(column_ifexists("errorLevel_s", "")), tbl="azdiag"),
 (print probe=1 | where false | project t=now(), msg="", lvl="", tbl="");
lines
| where msg has "connection received" or msg has "connection authorized" or (lvl == "FATAL" and msg has "authentication failed")
| where not(msg has "replication connection")
| extend sid=extract(@"` + pgSessionIDPattern + `", 1, msg), rhost=extract(@"` + pgReceivedHostPattern + `", 1, msg),
         app=extract(@"` + pgAppNamePattern + `", 1, msg)
| extend grp=iff(sid != "", sid, strcat("line:", tostring(new_guid())))
| summarize rhost=take_anyif(rhost, rhost != ""), app=take_anyif(app, app != ""), ok=countif(msg has "connection authorized"),
            bad=countif(lvl == "FATAL"), nosid=countif(sid == ""), last_seen=max(t) by tbl, grp
| extend ip=iff(tolower(rhost) startswith "::ffff:", substring(rhost, 7), rhost)
| where ip != "" and ip != "[local]" and not(ip startswith "169.254.")
| summarize request_count=countif(ok > 0 or nosid > 0), failed_request_count=countif(ok == 0 and bad > 0 and nosid == 0),
            attempts=countif(nosid > 0), last_seen=max(last_seen), user_agent=take_any(app) by tbl, ip
| summarize request_count=max(request_count), failed_request_count=max(failed_request_count), attempts=max(attempts),
            last_seen=max(last_seen), user_agent=take_any(user_agent) by ip
| where request_count > 0
| extend rid="", count_kind=iff(attempts > 0, "connection_attempts", "connections")
| project-away attempts
| top ` + strconv.Itoa(dataPlaneTopCallersPerTarget) + ` by request_count desc`

// postgresServerID matches a PostgreSQL flexible server's own ARM id.
var postgresServerID = regexp.MustCompile(`/providers/microsoft\.dbforpostgresql/flexibleservers/[^/]+$`)

var postgresCallerService = callerService{
	source:         azurePostgresDataPlaneSourceName,
	label:          "Azure PostgreSQL",
	connectionType: "postgres_data_plane",
	target:         callerTarget{prefix: "postgres", loopbackIsPooler: true},
	query:          postgresCallerQuery,
	// Labelled AzureSQLDatabase today, like MySQL; the id is the stable test.
	isTarget:  func(n *core.DbNode) bool { return postgresServerID.MatchString(lowerResourceID(n)) },
	reachSpec: flexibleServerReachSpec,
}

func init() {
	registerCallerService(postgresCallerService,
		"Azure Database for PostgreSQL connection logs (CALLS from the app or VM behind each private client IP to the server)",
		func(logger *slog.Logger) core.FlowSourceInterface { return NewAzurePostgresDataPlaneSource(logger) })
}

// AzurePostgresDataPlaneSource turns PostgreSQL flexible server connection logs
// into CALLS edges.
type AzurePostgresDataPlaneSource struct {
	*azureCallerSource
}

// NewAzurePostgresDataPlaneSource creates the source; kg_azure_postgres_callers_enabled
// (default true) switches it off.
func NewAzurePostgresDataPlaneSource(logger *slog.Logger) *AzurePostgresDataPlaneSource {
	window := defaultPostgresWindow
	if h := config.Config.KGAzurePostgresCallersWindowHours; h > 0 {
		window = time.Duration(h) * time.Hour
	}
	return &AzurePostgresDataPlaneSource{newAzureCallerSource(postgresCallerService,
		config.Config.KGAzurePostgresCallersEnabled, window, logger)}
}

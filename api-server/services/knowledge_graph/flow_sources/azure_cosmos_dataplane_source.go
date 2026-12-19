package flow_sources

import (
	"log/slog"
	"strconv"

	"nudgebee/services/config"
	"nudgebee/services/knowledge_graph/core"
)

// Azure Cosmos DB data-plane logs → CALLS edges (issue #43099).
//
// Cosmos records each request's client IP in its DataPlaneRequests diagnostic
// logs; the shared caller source (azure_dataplane_caller_source.go) queries
// them per Cosmos account and resolves private IPs to the app or VM that sent
// them. A Cosmos service endpoint reaches an account in any region.
//
// Switched off by config kg_azure_cosmos_callers_enabled=false (default true).

const azureCosmosDataPlaneSourceName = "azure-cosmos-dataplane"

// cosmosCallerQuery counts distinct requests per client IP. A resource sending
// to two workspaces reports each request in both, hence dcount on the activity
// id. Rejected callers (401/403) are not callers; throttled (429) and other
// failed requests are, and are counted separately. The empty print leg keeps
// the union valid when neither table exists yet (SEM0529). Aliases avoid
// first/last, which KQL reserves.
var cosmosCallerQuery = `union isfuzzy=true
 (CDBDataPlaneRequests | project aid=tostring(ActivityId), rid=tolower(_ResourceId), ip=tostring(ClientIpAddress), st=tostring(StatusCode), ua=tostring(UserAgent), t=TimeGenerated),
 (AzureDiagnostics | where Category == "DataPlaneRequests" | project aid=tostring(activityId_g), rid=tolower(_ResourceId), ip=tostring(clientIpAddress_s), st=tostring(statusCode_s), ua=tostring(userAgent_s), t=TimeGenerated),
 (print probe=1 | where false | project aid="", rid="", ip="", st="", ua="", t=now())
| where st !in ("401", "403", "")
| extend ip=tostring(split(ip, ",")[0])
| summarize request_count=dcount(aid), failed_request_count=dcountif(aid, toint(st) >= 400), last_seen=max(t), user_agent=take_any(ua) by rid, ip
| sort by rid asc, request_count desc
| extend rk=row_number(1, prev(rid) != rid)
| where rk <= ` + strconv.Itoa(dataPlaneTopCallersPerTarget)

var cosmosCallerService = callerService{
	source:         azureCosmosDataPlaneSourceName,
	label:          "Cosmos DB",
	connectionType: "cosmos_data_plane",
	target: callerTarget{
		prefix:          "cosmos",
		globalEndpoints: []string{"microsoft.azurecosmosdb"},
	},
	query:     cosmosCallerQuery,
	isTarget:  func(n *core.DbNode) bool { return n.SpecificType == "AzureCosmosDB" },
	reachSpec: cosmosReachSpec,
}

// cosmosReachSpec reads a Cosmos account's network keys
// (sources/azure/database.go). Public network access isn't read: Cosmos
// behaviour stays as shipped in #43401.
func cosmosReachSpec(n *core.DbNode) reachSpec {
	filterOn, _ := n.Properties["is_virtual_network_filter_enabled"].(bool)
	return reachSpec{
		filterOn:           filterOn,
		allowedSubnetIDs:   stringSliceProp(n, "allowed_subnet_ids"),
		privateEndpointIDs: stringSliceProp(n, "private_endpoint_ids"),
	}
}

func init() {
	registerCallerService(cosmosCallerService,
		"Azure Cosmos DB data-plane logs (CALLS from the app or VM behind each private client IP)",
		func(logger *slog.Logger) core.FlowSourceInterface { return NewAzureCosmosDataPlaneSource(logger) })
}

// AzureCosmosDataPlaneSource turns Cosmos data-plane logs into CALLS edges.
type AzureCosmosDataPlaneSource struct {
	*azureCallerSource
}

// NewAzureCosmosDataPlaneSource creates the source; kg_azure_cosmos_callers_enabled
// (default true) switches it off.
func NewAzureCosmosDataPlaneSource(logger *slog.Logger) *AzureCosmosDataPlaneSource {
	return &AzureCosmosDataPlaneSource{newAzureCallerSource(cosmosCallerService,
		config.Config.KGAzureCosmosCallersEnabled, dataPlaneWindow(config.Config.KGAzureCosmosCallersWindowHours), logger)}
}

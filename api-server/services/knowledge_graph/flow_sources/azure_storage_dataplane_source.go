package flow_sources

import (
	"log/slog"
	"regexp"
	"strconv"
	"strings"

	"nudgebee/services/config"
	"nudgebee/services/knowledge_graph/core"
)

// Azure Storage request logs → CALLS edges (issue #43474).
//
// Storage logs each request's caller in StorageBlobLogs / StorageQueueLogs /
// StorageTableLogs / StorageFileLogs, set per service sub-resource
// (…/blobServices/default and so on). A query scoped to the storage account
// returns its children's rows (measured on the test bed), so the target is the
// account: one query per account, rows folded back to it. The shared caller
// source (azure_dataplane_caller_source.go) resolves private IPs to the app or
// VM that sent them.
//
// Reach: Microsoft.Storage.Global service endpoints reach any region,
// Microsoft.Storage only the account's region (and its pair; see the resolver).
// Public network access disabled leaves private endpoints only.
//
// Switched off by config kg_azure_storage_callers_enabled=false (default true).

const azureStorageDataPlaneSourceName = "azure-storage-dataplane"

// storageCallerQuery counts distinct requests per client IP for one storage
// account, across its blob, queue, table and file logs.
//   - CallerIpAddress carries a port (10.20.2.4:52311); IPv6 comes bracketed
//     ([2001:db8::1]:443). An unbracketed address with several colons is kept
//     whole, so IPv6 never splits into a fake IPv4 prefix.
//   - Child rows are folded to the account before summarize, so top-50 is per
//     account.
//   - Rejected callers (401/403) and requests with no status are not callers.
//   - The print leg projects every referenced column, so the union stays valid
//     when no Storage table exists in the workspace (SEM0529/SEM0100).
var storageCallerQuery = `union isfuzzy=true StorageBlobLogs, StorageQueueLogs, StorageTableLogs, StorageFileLogs,
 (print probe=1 | where false | project CallerIpAddress="", CorrelationId="", StatusCode="", UserAgentHeader="", TimeGenerated=now(), _ResourceId="")
| where StatusCode !in ("401", "403", "", "Unknown")
| extend rid=replace_regex(tolower(_ResourceId), @"/(blob|queue|table|file)services/.*$", "")
| extend ip=iff(CallerIpAddress startswith "[", extract(@"^\[([^\]]+)\]", 1, CallerIpAddress), iff(countof(CallerIpAddress, ":") > 1, CallerIpAddress, tostring(split(CallerIpAddress, ":")[0])))
| summarize request_count=dcount(CorrelationId), failed_request_count=dcountif(CorrelationId, toint(StatusCode) >= 400), last_seen=max(TimeGenerated), user_agent=take_any(UserAgentHeader) by rid, ip
| sort by rid asc, request_count desc
| extend rk=row_number(1, prev(rid) != rid)
| where rk <= ` + strconv.Itoa(dataPlaneTopCallersPerTarget)

// storageAccountID matches an account's own ARM id. File-share and other
// sub-resource rows also become AzureStorageAccount nodes; they aren't targets.
var storageAccountID = regexp.MustCompile(`/providers/microsoft\.storage/storageaccounts/[^/]+$`)

var storageCallerService = callerService{
	source:         azureStorageDataPlaneSourceName,
	label:          "Storage",
	connectionType: "storage_data_plane",
	target: callerTarget{
		prefix:            "storage",
		globalEndpoints:   []string{"microsoft.storage.global"},
		regionalEndpoints: []string{"microsoft.storage"},
	},
	query: storageCallerQuery,
	isTarget: func(n *core.DbNode) bool {
		return n.SpecificType == "AzureStorageAccount" && storageAccountID.MatchString(lowerResourceID(n))
	},
	reachSpec: storageReachSpec,
}

// storageReachSpec reads a storage account's network keys
// (sources/azure/storage.go).
func storageReachSpec(n *core.DbNode) reachSpec {
	return reachSpec{
		filterOn:           strings.EqualFold(stringProp(n, "network_default_action"), "Deny"),
		allowedSubnetIDs:   stringSliceProp(n, "allowed_subnet_ids"),
		privateEndpointIDs: stringSliceProp(n, "private_endpoint_ids"),
		publicDisabled:     strings.EqualFold(stringProp(n, "public_network_access"), "Disabled"),
		region:             core.NormalizeRegion(stringProp(n, "region")),
	}
}

func init() {
	registerCallerService(storageCallerService,
		"Azure Storage request logs (CALLS from the app or VM behind each private client IP)",
		func(logger *slog.Logger) core.FlowSourceInterface { return NewAzureStorageDataPlaneSource(logger) })
}

// AzureStorageDataPlaneSource turns Storage request logs into CALLS edges.
type AzureStorageDataPlaneSource struct {
	*azureCallerSource
}

// NewAzureStorageDataPlaneSource creates the source; kg_azure_storage_callers_enabled
// (default true) switches it off.
func NewAzureStorageDataPlaneSource(logger *slog.Logger) *AzureStorageDataPlaneSource {
	return &AzureStorageDataPlaneSource{newAzureCallerSource(storageCallerService,
		config.Config.KGAzureStorageCallersEnabled, dataPlaneWindow(0), logger)}
}

package flow_sources

import "nudgebee/services/knowledge_graph/core"

// EdgeSourcePriority defines the priority level for edge sources.
// Lower number = higher priority (wins in conflicts when same edge is created by multiple sources).
// Note: This is separate from FlowSourcePriority which defines execution order.
type EdgeSourcePriority int

// TODO: collapse the duplication between this table and the canonical one at
// core/helpers.go:edgeTypePriorities. core.DeduplicateEdgesWithPriority uses
// the core/helpers.go table; this one only stamps the source_priority property
// on edges via BaseFlowSource.CreateEdge. Both must stay in sync until merged.
const (
	EdgePriority1  EdgeSourcePriority = 1  // Highest priority (k8s)
	EdgePriority2  EdgeSourcePriority = 2  // manual (user-declared dependencies)
	EdgePriority3  EdgeSourcePriority = 3  // aws
	EdgePriority4  EdgeSourcePriority = 4  // ebpf
	EdgePriority5  EdgeSourcePriority = 5  // traces
	EdgePriority6  EdgeSourcePriority = 6  // datadog-apm
	EdgePriority7  EdgeSourcePriority = 7  // newrelic-apm
	EdgePriority8  EdgeSourcePriority = 8  // elastic-apm
	EdgePriority9  EdgeSourcePriority = 9  // aws-vpc-flow (VPC Flow Logs — coarsest network observation: no L7, no latency, IP-derived)
	EdgePriority10 EdgeSourcePriority = 10 // Lowest priority (unknown sources)
	// EdgePriorityManualDeclared: see core.EdgePriorityManualDeclared.
	EdgePriorityManualDeclared EdgeSourcePriority = 11
)

// Aliases for readability
const (
	EdgePriorityHighest = EdgePriority1
	EdgePriorityLowest  = EdgePriority10
)

// EdgeTypePriorities defines source priority for each edge type.
// When multiple flow sources create the same edge (same source node, dest node, and edge type),
// the source with the highest priority (lowest number) becomes the primary source.
// Properties from lower priority sources are merged with source prefix (e.g., traces_latency_ms).
//
// Priority order: k8s > manual > aws > ebpf > traces > datadog-apm > newrelic-apm
// Rationale: Infrastructure sources (k8s) are most authoritative for their own
// resources. Human-declared edges (manual) reflect intent and override
// inferred observability sources, but never structural k8s topology. AWS
// (structural cloud resources) follows. Observability sources (ebpf, traces,
// APM) come last — they capture observed behaviour, which manual overrides
// only when the operator explicitly declares it.
//
// The manual flow source may emit CALLS, PUBLISHES_TO and SUBSCRIBES_TO
// anywhere, at priority 2. CONNECTED_TO, DEPENDS_ON, RUNS_ON, HOSTED_ON,
// ROUTES_TO and BELONGS_TO only on links touching a node declared outside any
// account, at EdgePriorityManualDeclared: below every other source, so such an
// edge never displaces another source's edge on the same node pair.
var EdgeTypePriorities = map[core.RelationshipType]map[string]EdgeSourcePriority{
	core.RelationshipCalls: {
		"k8s":              EdgePriority1, // K8s has authoritative service-to-service data
		"manual":           EdgePriority2, // User-declared dependency (intent)
		"aws":              EdgePriority3, // AWS has authoritative cloud resource data
		"ebpf":             EdgePriority4, // eBPF has accurate network-level data
		"traces":           EdgePriority5, // Traces has rich application-level data
		"gcp-cloud-traces": EdgePriority5, // GCP Cloud Trace (disjoint from K8s "traces" accounts)
		"datadog-apm":      EdgePriority6, // External APM source (instrumentation-derived)
		"newrelic-apm":     EdgePriority7, // External APM source (NRQL Span aggregation)
		"elastic-apm":      EdgePriority8, // External APM source (Elastic APM service_destination metrics + parent.id join)
		"aws-vpc-flow":     EdgePriority9, // VPC Flow Logs: sees cloud-managed edges others miss, but coarsest (no L7/latency) — loses to any richer source that corroborates
		"azure-vnet-flow":  EdgePriority9, // Azure VNet flow logs via Traffic Analytics: same coarseness as aws-vpc-flow
		// Cosmos DB data-plane logs: IP-derived like the flow-log sources. It can
		// share a node pair with azure-vnet-flow (a VM reaching Cosmos through a
		// private endpoint); at equal priority the second merges in as a
		// contributor, so neither loses data.
		"azure-cosmos-dataplane": EdgePriority9,
		// Storage request logs: the same evidence class as Cosmos. An app whose
		// settings name the account also gets an app_config edge; on a pair
		// with both, this observed edge wins and the config edge contributes.
		"azure-storage-dataplane": EdgePriority9,
		// Azure SQL auditing logs: the same evidence class as Cosmos and Storage.
		"azure-sql-dataplane": EdgePriority9,
		// MySQL flexible server audit logs: the same evidence class.
		"azure-mysql-dataplane": EdgePriority9,
		// PostgreSQL flexible server connection logs: the same evidence class.
		"azure-postgres-dataplane": EdgePriority9,
	},
	core.RelationshipResolvesTo: {
		"k8s":              EdgePriority1, // K8s DNS resolution
		"aws":              EdgePriority2, // AWS Route53/DNS
		"dns_resolver":     EdgePriority3, // DNS resolution
		"cloud_enrichment": EdgePriority4, // Cloud API-based resolution
		"ip_mapper":        EdgePriority5, // IP-based resolution
	},
	core.RelationshipRoutesTo: {
		"k8s":              EdgePriority1, // K8s ingress/service routing
		"aws":              EdgePriority2, // AWS ALB/NLB routing
		"cloud_enrichment": EdgePriority3, // Cloud API routing data
		"dns_resolver":     EdgePriority4, // DNS-based discovery
		"manual":           EdgePriorityManualDeclared,
	},
	core.RelationshipConnectedTo: {"manual": EdgePriorityManualDeclared},
	core.RelationshipDependsOn:   {"manual": EdgePriorityManualDeclared},
	core.RelationshipRunsOn:      {"manual": EdgePriorityManualDeclared},
	core.RelationshipHostedOn:    {"manual": EdgePriorityManualDeclared},
	core.RelationshipBelongsTo:   {"manual": EdgePriorityManualDeclared},
	core.RelationshipRoutesToBackend: {
		"k8s":              EdgePriority1,
		"aws":              EdgePriority2,
		"cloud_enrichment": EdgePriority3,
		"dns_resolver":     EdgePriority4,
	},
	core.RelationshipRoutesToService: {
		"k8s":              EdgePriority1,
		"aws":              EdgePriority2,
		"cloud_enrichment": EdgePriority3,
		"dns_resolver":     EdgePriority4,
	},
	core.RelationshipRoutesThrough: {
		"k8s":              EdgePriority1,
		"aws":              EdgePriority2,
		"cloud_enrichment": EdgePriority3,
	},
	core.RelationshipPublishesTo: {
		"k8s":          EdgePriority1,
		"manual":       EdgePriority2, // User-declared pub/sub
		"aws":          EdgePriority3, // AWS SNS/SQS/Kinesis
		"ebpf":         EdgePriority4,
		"traces":       EdgePriority5,
		"datadog-apm":  EdgePriority6,
		"newrelic-apm": EdgePriority7,
	},
	core.RelationshipSubscribesTo: {
		"k8s":          EdgePriority1,
		"manual":       EdgePriority2, // User-declared pub/sub
		"aws":          EdgePriority3, // AWS SQS/Kinesis consumers
		"ebpf":         EdgePriority4,
		"traces":       EdgePriority5,
		"datadog-apm":  EdgePriority6,
		"newrelic-apm": EdgePriority7,
	},
	// CONNECTION_REJECTED is produced only by the flow-log sources (the security
	// view of blocked traffic), one per cloud, so priority is nominal.
	core.RelationshipConnectionRejected: {
		"aws-vpc-flow":    EdgePriority1,
		"azure-vnet-flow": EdgePriority1,
	},
}

// GetEdgeSourcePriority returns the priority for a source creating a specific edge type.
// If the source or edge type is not in the priority map, returns EdgePriorityLowest.
func GetEdgeSourcePriority(source string, edgeType core.RelationshipType) EdgeSourcePriority {
	if priorities, ok := EdgeTypePriorities[edgeType]; ok {
		if priority, ok := priorities[source]; ok {
			return priority
		}
	}
	return EdgePriorityLowest // Unknown sources get lowest priority
}

// IsHigherPriority returns true if priority1 is higher than priority2.
// Remember: lower number = higher priority.
func IsHigherPriority(priority1, priority2 EdgeSourcePriority) bool {
	return priority1 < priority2
}

// MetricsToMerge defines which edge properties should be merged with source prefix
// when edges from multiple sources are deduplicated.
// These are typically metrics that may have different values from different sources.
// manual_declared / manual_dependency_id / declared_by_user_id are intentionally
// here as well: when k8s wins the dedup over a manual edge, we still want the
// merged property bag to retain "this edge is also declared by a user" so the
// UI diff view can render the corroboration without re-querying.
var MetricsToMerge = []string{
	"latency_ms",
	"request_count",
	"failure_count",
	"bytes_sent",
	"bytes_received",
	"error_rate",
	"throughput",
	"response_time",
	"manual_declared",
	"manual_dependency_id",
	"declared_by_user_id",
	// VPC-flow traffic volumes: preserved (source-prefixed) when aws-vpc-flow
	// loses dedup to a richer source, so byte/packet counts aren't lost.
	"total_bytes",
	"total_packets",
	"connection_count",
}

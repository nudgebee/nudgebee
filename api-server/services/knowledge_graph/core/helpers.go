package core

import (
	"fmt"
	"nudgebee/services/cloud"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// GenerateNodeID generates a unique ID for a node based on its unique key
func GenerateNodeID(uniqueKey string) string {
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(uniqueKey)).String()
}

// NodeIDFor derives a node's deterministic ID from the natural key the
// knowledge_graph_node unique constraint is built on (unique_key +
// cloud_account_id + tenant_id).
//
// Every node-creation site must use this. A random uuid.New() ID hands the same
// logical node a different primary key on every build, so the node upsert's
// ON CONFLICT arm never matches and Postgres falls through to a plain INSERT,
// which then trips the unique constraint and aborts the entire graph save.
func NodeIDFor(uniqueKey, tenantID, cloudAccountID string) string {
	return GenerateNodeID(uniqueKey + tenantID + cloudAccountID)
}

// GenerateEdgeID generates a unique ID for an edge based on source, destination, and relationship.
//
// Deprecated for anything that reaches the database: it hashes only three of the
// five columns knowledge_graph_edge is keyed on, so two rows that the unique
// constraint considers distinct can collide on the primary key. Use EdgeIDFor.
// Still correct for synthetic, never-persisted edges (see pod_synthesizer.go).
func GenerateEdgeID(sourceNodeID, destinationNodeID string, relationshipType RelationshipType) string {
	key := fmt.Sprintf("%s->%s:%s", sourceNodeID, destinationNodeID, relationshipType)
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
}

// EdgeIDFor derives an edge's primary key from the FULL natural key that
// knowledge_graph_edge's unique constraint is built on (migration V578):
// (source_node_id, destination_node_id, relationship_type, cloud_account_id,
// tenant_id). Because the PK is a function of exactly the ON CONFLICT tuple
// SaveEdges arbitrates on, a primary-key collision now implies a natural-key
// collision, which the upsert's DO UPDATE arm always absorbs.
//
// The rule this exists to enforce: anything that rewrites one of those five
// columns on an edge — Go or SQL — MUST rewrite id along with it. Migration
// V864 repointed source_node_id/destination_node_id without touching id, which
// left primary keys squatting the value a later, correctly-built edge derives.
// Those rows miss the conflict arm, fall through to a plain INSERT, and abort
// the single transaction covering every edge — freezing a tenant's graph for
// good. See issue #38046 (and #36139 for the node-side version).
//
// The "@" and "/" separators keep this hash space disjoint from
// GenerateEdgeID's, so the two schemes can coexist on one table.
func EdgeIDFor(sourceNodeID, destinationNodeID string, relationshipType RelationshipType, cloudAccountID, tenantID string) string {
	// Concatenated rather than fmt.Sprintf'd: this runs once per edge per build,
	// and Sprintf costs ~35% of the whole call (302ns/11 allocs vs 195ns/6).
	// The separators are part of the hash — changing any of them re-keys every
	// edge written from here on, so TestEdgeIDFor_KeyFormatIsStable pins the
	// output.
	key := sourceNodeID + "->" + destinationNodeID + ":" + string(relationshipType) + "@" + cloudAccountID + "/" + tenantID
	return uuid.NewSHA1(uuid.NameSpaceOID, []byte(key)).String()
}

// canonicalWorkloadKinds maps case-insensitive Kubernetes workload kind names to
// their canonical PascalCase form — the casing Kubernetes itself uses, and what
// sources/k8s/workload.go's "Kubernetes"+Kind specific_type convention expects.
var canonicalWorkloadKinds = map[string]string{
	"deployment":  "Deployment",
	"statefulset": "StatefulSet",
	"daemonset":   "DaemonSet",
	"job":         "Job",
	"cronjob":     "CronJob",
	"replicaset":  "ReplicaSet",
}

// CanonicalWorkloadKind normalizes a Kubernetes workload kind string to its
// canonical PascalCase form (e.g. "statefulset" -> "StatefulSet") so
// "Kubernetes"+kind always matches sources/k8s/workload.go's specific_type
// convention regardless of the casing an upstream observer (eBPF agent, traces
// exporter, Prometheus label) happens to send. Kinds outside this table (e.g.
// eBPF's custom "Runner" category) pass through unchanged.
func CanonicalWorkloadKind(kind string) string {
	if canonical, ok := canonicalWorkloadKinds[strings.ToLower(kind)]; ok {
		return canonical
	}
	return kind
}

// CanonicalWorkloadKinds returns the canonical PascalCase Kubernetes kinds this
// package normalizes to. sources/k8s checks it against the kinds it declares:
// a kind here that k8s does not build would normalize observed traffic to a
// specific_type no node carries.
func CanonicalWorkloadKinds() []string {
	out := make([]string, 0, len(canonicalWorkloadKinds))
	for _, canonical := range canonicalWorkloadKinds {
		out = append(out, canonical)
	}
	sort.Strings(out)
	return out
}

// NewNode creates a new node with generated ID and timestamps.
//
// uniqueKey must be a fully-built 6-part key whose position-0 is the
// cloud_provider (aws/k8s/gcp/azure/external) — NOT the observer. The
// observer is recorded separately as `source` on the node and in
// properties["source"]; it is not part of the key.
func NewNode(nodeType NodeType, uniqueKey string, properties map[string]interface{}, tenantID, cloudAccountID, source string) *DbNode {
	now := time.Now()
	properties["source"] = source
	sanitizeNodeAnnotations(nodeType, properties)

	// Extract labels from properties to populate the dedicated Labels field
	labels := make(map[string]string)
	if labelsInterface, ok := properties["labels"]; ok {
		if labelsMap, ok := labelsInterface.(map[string]interface{}); ok {
			for k, v := range labelsMap {
				labels[k] = fmt.Sprintf("%v", v)
			}
		}
	}

	// Resolve the concrete "specific type" (the cloud/native label, e.g.
	// EC2Instance). A resource declares it via properties["specific_type"];
	// default to the ontology NodeType when unset so no node is ever blank.
	// The value lives only in the dedicated column, not in properties. Resolved
	// before query_attributes because the per-specific_type concrete schema
	// drives which properties are hoisted into query_attributes.
	specificType := string(nodeType)
	if st, ok := properties["specific_type"].(string); ok && st != "" {
		specificType = st
	}
	delete(properties, "specific_type")

	// Canonical spellings first, so the maps derived below carry them too.
	normalizeAttributes(properties)

	// Extract queryable properties (per-specific_type schema, falling back to the
	// per-NodeType allowlist) to populate QueryAttributes field.
	queryAttributes := ExtractQueryAttributes(nodeType, specificType, properties)

	// Build the cross-cloud-normalized ontology field schema for this node's
	// concept (every ComputeInstance exposes the same keys regardless of cloud).
	ontologyAttributes := BuildOntologyAttributes(specificType, nodeType, properties)

	return &DbNode{
		ID:                 NodeIDFor(uniqueKey, tenantID, cloudAccountID),
		NodeType:           nodeType,
		SpecificType:       specificType,
		UniqueKey:          uniqueKey,
		Properties:         properties,
		Labels:             labels,
		QueryAttributes:    queryAttributes,
		OntologyAttributes: ontologyAttributes,
		TenantID:           tenantID,
		CloudAccountID:     cloudAccountID,
		Source:             source,
		CreatedAt:          now,
		UpdatedAt:          now,
	}
}

// NewEdge creates a new edge with generated ID and timestamps
func NewEdge(sourceNodeID, destinationNodeID string, relationshipType RelationshipType,
	properties map[string]interface{}, tenantID, cloudAccountID, source string) *DbEdge {
	now := time.Now()
	return &DbEdge{
		ID:                EdgeIDFor(sourceNodeID, destinationNodeID, relationshipType, cloudAccountID, tenantID),
		SourceNodeID:      sourceNodeID,
		DestinationNodeID: destinationNodeID,
		RelationshipType:  relationshipType,
		Properties:        properties,
		TenantID:          tenantID,
		CloudAccountID:    cloudAccountID,
		Source:            source,
		CreatedAt:         now,
		UpdatedAt:         now,
	}
}

// MergeProperties merges two property maps, with new properties overwriting existing ones
func MergeProperties(existing, new map[string]interface{}) map[string]interface{} {
	merged := make(map[string]interface{})

	// Copy existing properties
	for k, v := range existing {
		merged[k] = v
	}

	// Overwrite with new properties
	for k, v := range new {
		merged[k] = v
	}

	return merged
}

// DeduplicateNodes removes duplicate nodes based on unique key
func DeduplicateNodes(nodes []*DbNode) []*DbNode {
	seen := make(map[string]*DbNode, len(nodes))
	result := make([]*DbNode, 0, len(nodes))

	for _, node := range nodes {
		if existing, exists := seen[node.UniqueKey]; exists {
			// Merge properties from duplicate node
			existing.Properties = MergeProperties(existing.Properties, node.Properties)
			// Update timestamp to the latest
			if node.UpdatedAt.After(existing.UpdatedAt) {
				existing.UpdatedAt = node.UpdatedAt
			}
		} else {
			seen[node.UniqueKey] = node
			result = append(result, node)
		}
	}

	return result
}

// DeduplicateNodesWithIDMapping removes duplicate nodes based on unique key and returns
// a mapping from all node IDs (including duplicates) to the surviving node ID.
// This is useful when edges reference node IDs that may be deduplicated away.
func DeduplicateNodesWithIDMapping(nodes []*DbNode) ([]*DbNode, map[string]string) {
	seen := make(map[string]*DbNode, len(nodes))     // UniqueKey -> surviving node
	idMapping := make(map[string]string, len(nodes)) // any node ID -> surviving node ID
	result := make([]*DbNode, 0, len(nodes))

	for _, node := range nodes {
		if existing, exists := seen[node.UniqueKey]; exists {
			// Map duplicate node's ID to the surviving node's ID
			idMapping[node.ID] = existing.ID
			// Merge properties from duplicate node
			existing.Properties = MergeProperties(existing.Properties, node.Properties)
			// Update timestamp to the latest
			if node.UpdatedAt.After(existing.UpdatedAt) {
				existing.UpdatedAt = node.UpdatedAt
			}
		} else {
			seen[node.UniqueKey] = node
			// idMapping[node.ID] = node.ID // Self-mapping for surviving nodes
			result = append(result, node)
		}
	}

	return result, idMapping
}

// DeduplicateEdges removes duplicate edges based on edge ID
func DeduplicateEdges(edges []*DbEdge) []*DbEdge {
	seen := make(map[string]*DbEdge)
	result := make([]*DbEdge, 0)

	for _, edge := range edges {
		if existing, exists := seen[edge.ID]; exists {
			// Merge properties from duplicate edge
			existing.Properties = MergeProperties(existing.Properties, edge.Properties)
			// Update timestamp to the latest
			if edge.UpdatedAt.After(existing.UpdatedAt) {
				existing.UpdatedAt = edge.UpdatedAt
			}
		} else {
			seen[edge.ID] = edge
			result = append(result, edge)
		}
	}

	return result
}

// EdgeSourcePriority defines the priority level for edge sources.
// Lower number = higher priority (wins in conflicts when same edge is created by multiple sources).
type EdgeSourcePriority int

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
	// EdgePriorityManualDeclared is below every other source, unknown ones
	// included: a manual edge of a type only users declare (CONNECTED_TO,
	// RUNS_ON, …) never displaces another source's edge on the same node pair
	// (the dedup keys on the pair, not the relationship).
	EdgePriorityManualDeclared EdgeSourcePriority = 11
)

// Aliases for readability
const (
	EdgePriorityHighest = EdgePriority1
	EdgePriorityLowest  = EdgePriority10
)

// edgeTypePriorities defines source priority for each edge type.
// When multiple flow sources create the same edge (same source node, dest node, and edge type),
// the source with the highest priority (lowest number) becomes the primary source.
//
// Priority order: k8s > aws > ebpf > traces > datadog-apm > newrelic-apm
// Rationale: Infrastructure sources (k8s, aws) have most authoritative data about
// their own resources, followed by observability sources (ebpf, traces, datadog, newrelic).
// Datadog APM ranks above newrelic-apm because Datadog's service map carries
// instrumentation-derived edges directly, whereas newrelic-apm is reconstructed
// via NRQL Span aggregation. Distinct (not tied) priority is required: tied
// priority makes provenance non-deterministic under the strict-< dedup at L296.
var edgeTypePriorities = map[RelationshipType]map[string]EdgeSourcePriority{
	RelationshipCalls: {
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
	RelationshipResolvesTo: {
		"k8s":              EdgePriority1, // K8s DNS resolution
		"aws":              EdgePriority2, // AWS Route53/DNS
		"dns_resolver":     EdgePriority3, // DNS resolution
		"cloud_enrichment": EdgePriority4, // Cloud API-based resolution
		"ip_mapper":        EdgePriority5, // IP-based resolution
	},
	RelationshipRoutesTo: {
		"k8s":              EdgePriority1, // K8s ingress/service routing
		"aws":              EdgePriority2, // AWS ALB/NLB routing
		"cloud_enrichment": EdgePriority3, // Cloud API routing data
		"dns_resolver":     EdgePriority4, // DNS-based discovery
		"manual":           EdgePriorityManualDeclared,
	},
	RelationshipRoutesToBackend: {
		"k8s":              EdgePriority1,
		"aws":              EdgePriority2,
		"cloud_enrichment": EdgePriority3,
		"dns_resolver":     EdgePriority4,
	},
	RelationshipRoutesToService: {
		"k8s":              EdgePriority1,
		"aws":              EdgePriority2,
		"cloud_enrichment": EdgePriority3,
		"dns_resolver":     EdgePriority4,
	},
	RelationshipRoutesThrough: {
		"k8s":              EdgePriority1,
		"aws":              EdgePriority2,
		"cloud_enrichment": EdgePriority3,
	},
	RelationshipPublishesTo: {
		"k8s":          EdgePriority1,
		"manual":       EdgePriority2, // User-declared pub/sub
		"aws":          EdgePriority3, // AWS SNS/SQS/Kinesis
		"ebpf":         EdgePriority4,
		"traces":       EdgePriority5,
		"datadog-apm":  EdgePriority6,
		"newrelic-apm": EdgePriority7,
	},
	RelationshipSubscribesTo: {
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
	RelationshipConnectionRejected: {
		"aws-vpc-flow":    EdgePriority1,
		"azure-vnet-flow": EdgePriority1,
	},
	// Types users may declare only on links touching a node declared outside
	// any account. Keep in step with flow_sources.EdgeTypePriorities.
	// (ROUTES_TO carries its manual entry above.)
	RelationshipConnectedTo: {"manual": EdgePriorityManualDeclared},
	RelationshipDependsOn:   {"manual": EdgePriorityManualDeclared},
	RelationshipRunsOn:      {"manual": EdgePriorityManualDeclared},
	RelationshipHostedOn:    {"manual": EdgePriorityManualDeclared},
	RelationshipBelongsTo:   {"manual": EdgePriorityManualDeclared},
}

// metricsToMerge defines which edge properties should be merged with source prefix
// when edges from multiple sources are deduplicated.
// manual_declared / manual_dependency_id / declared_by_user_id are intentionally
// here as well: when k8s wins the dedup over a manual edge, we still want the
// merged property bag to retain "this edge is also declared by a user" so the
// UI diff view can render the corroboration without re-querying.
var metricsToMerge = []string{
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

// GetEdgeSourcePriority returns the priority for a source creating a specific edge type.
// If the source or edge type is not in the priority map, returns EdgePriorityLowest.
func GetEdgeSourcePriority(source string, edgeType RelationshipType) EdgeSourcePriority {
	if priorities, ok := edgeTypePriorities[edgeType]; ok {
		if priority, ok := priorities[source]; ok {
			return priority
		}
	}
	return EdgePriorityLowest
}

// DeduplicateEdgesWithPriority deduplicates edges using source priority and composite key.
// When multiple sources create the same edge (same source node, dest node, and edge type),
// the source with the highest priority becomes the primary source.
// Properties from lower priority sources are merged with source prefix (e.g., traces_latency_ms).
//
// This ensures:
// 1. Only one edge exists per (source_node, dest_node, tenant) tuple
// 2. The primary source is determined by priority (eBPF > Traces > Datadog for CALLS)
// 3. Metrics from all sources are preserved with source prefixes
// 4. All contributing sources are tracked in the "contributing_sources" property
func DeduplicateEdgesWithPriority(edges []*DbEdge) []*DbEdge {
	edgeMap := make(map[string]*DbEdge)

	for _, edge := range edges {
		// Create composite key for deduplication
		compositeKey := buildEdgeCompositeKey(edge)

		if existing, exists := edgeMap[compositeKey]; exists {
			existingPriority := GetEdgeSourcePriority(existing.Source, existing.RelationshipType)
			newPriority := GetEdgeSourcePriority(edge.Source, edge.RelationshipType)

			if newPriority < existingPriority { // Lower number = higher priority
				// New edge has higher priority - it becomes primary
				mergeEdgePropertiesWithSourcePrefix(edge, existing)
				edgeMap[compositeKey] = edge
			} else {
				// Existing edge has higher or equal priority - merge new into existing
				mergeEdgePropertiesWithSourcePrefix(existing, edge)
			}
		} else {
			// Seed the first-class field for new edges; the legacy
			// properties["contributing_sources"] slot is derived from this
			// field at the end so the two views can never drift.
			if edge.Properties == nil {
				edge.Properties = make(map[string]interface{})
			}
			if len(edge.ContributingSources) == 0 && edge.Source != "" {
				edge.ContributingSources = []EdgeContributingSource{
					{Source: edge.Source, LastSeenAt: time.Now()},
				}
			}
			syncContributingSourcesProperty(edge)
			edgeMap[compositeKey] = edge
		}
	}

	// Convert map back to slice
	result := make([]*DbEdge, 0, len(edgeMap))
	for _, edge := range edgeMap {
		result = append(result, edge)
	}

	return result
}

// buildEdgeCompositeKey builds the composite key for edge deduplication
func buildEdgeCompositeKey(edge *DbEdge) string {
	return edge.SourceNodeID + ":" + edge.DestinationNodeID + ":" + edge.TenantID
}

// mergeEdgePropertiesWithSourcePrefix merges properties from a secondary edge into the primary edge.
// Metrics from the secondary edge are prefixed with its source name to preserve data from both sources.
func mergeEdgePropertiesWithSourcePrefix(primary, secondary *DbEdge) {
	if primary.Properties == nil {
		primary.Properties = make(map[string]interface{})
	}

	sourcePrefix := secondary.Source + "_"

	// Merge metrics with source prefix
	for _, metric := range metricsToMerge {
		if val, ok := secondary.Properties[metric]; ok {
			primary.Properties[sourcePrefix+metric] = val
		}
	}

	// Track contributing sources on the first-class field, persisted to the
	// contributing_sources jsonb column. One entry per source; LastSeenAt is
	// refreshed every time that source re-asserts the edge. Seed primary's
	// own source first so the swap path (where a higher-priority edge
	// displaces a lower-priority existing one) doesn't lose the new winner's
	// identity in the contributors list. Then pull through any contributors
	// the secondary already accumulated (e.g. an edge that dedup-merged in a
	// previous build cycle and was re-read from DB before this pass). The
	// legacy properties["contributing_sources"] slot is then derived from the
	// field so the two views cannot drift.
	now := time.Now()
	mergeContributingSourceField(primary, primary.Source, now)
	mergeContributingSourceField(primary, secondary.Source, now)
	for _, cs := range secondary.ContributingSources {
		mergeContributingSourceField(primary, cs.Source, cs.LastSeenAt)
	}
	syncContributingSourcesProperty(primary)

	primary.UpdatedAt = time.Now()
}

// syncContributingSourcesProperty projects the first-class
// ContributingSources field down to the legacy properties slot so any
// downstream consumer reading from edge.Properties["contributing_sources"]
// sees the same list as the JSONB column. Field is the source of truth.
func syncContributingSourcesProperty(edge *DbEdge) {
	if edge == nil {
		return
	}
	if edge.Properties == nil {
		edge.Properties = make(map[string]interface{})
	}
	sources := make([]string, 0, len(edge.ContributingSources))
	for _, cs := range edge.ContributingSources {
		if cs.Source == "" {
			continue
		}
		sources = append(sources, cs.Source)
	}
	if len(sources) == 0 && edge.Source != "" {
		sources = []string{edge.Source}
	}
	edge.Properties["contributing_sources"] = sources
}

// mergeContributingSourceField inserts or refreshes one contributor entry on
// the edge's first-class ContributingSources field. Empty source names are
// ignored. When the source already exists in the list, its LastSeenAt is
// updated to the later of the two timestamps so cycle-to-cycle re-stamps move
// the timestamp forward without ever moving it backward.
func mergeContributingSourceField(edge *DbEdge, source string, seenAt time.Time) {
	if source == "" {
		return
	}
	for i := range edge.ContributingSources {
		if edge.ContributingSources[i].Source == source {
			if seenAt.After(edge.ContributingSources[i].LastSeenAt) {
				edge.ContributingSources[i].LastSeenAt = seenAt
			}
			return
		}
	}
	edge.ContributingSources = append(edge.ContributingSources, EdgeContributingSource{
		Source:     source,
		LastSeenAt: seenAt,
	})
}

// ValidateNode validates that a node has required fields
func ValidateNode(node *DbNode) error {
	if node == nil {
		return fmt.Errorf("node is nil")
	}
	if node.NodeType == "" {
		return fmt.Errorf("node type is required")
	}
	if node.UniqueKey == "" {
		return fmt.Errorf("unique key is required")
	}
	if node.TenantID == "" {
		return fmt.Errorf("tenant ID is required")
	}
	return nil
}

// ValidateEdge validates that an edge has required fields
func ValidateEdge(edge *DbEdge) error {
	if edge == nil {
		return fmt.Errorf("edge is nil")
	}
	if edge.SourceNodeID == "" {
		return fmt.Errorf("source node ID is required")
	}
	if edge.DestinationNodeID == "" {
		return fmt.Errorf("destination node ID is required")
	}
	if edge.RelationshipType == "" {
		return fmt.Errorf("relationship type is required")
	}
	if edge.TenantID == "" {
		return fmt.Errorf("tenant ID is required")
	}
	return nil
}

// GetNodeProperty safely retrieves a property from a node
func GetNodeProperty(node *DbNode, key string) (interface{}, bool) {
	if node == nil || node.Properties == nil {
		return nil, false
	}
	val, ok := node.Properties[key]
	return val, ok
}

// GetNodePropertyString retrieves a string property from a node
func GetNodePropertyString(node *DbNode, key string) (string, bool) {
	val, ok := GetNodeProperty(node, key)
	if !ok {
		return "", false
	}
	str, ok := val.(string)
	return str, ok
}

// GetEdgeProperty safely retrieves a property from an edge
func GetEdgeProperty(edge *DbEdge, key string) (interface{}, bool) {
	if edge == nil || edge.Properties == nil {
		return nil, false
	}
	val, ok := edge.Properties[key]
	return val, ok
}

// SetNodeProperty safely sets a property on a node
func SetNodeProperty(node *DbNode, key string, value interface{}) {
	if node == nil {
		return
	}
	if node.Properties == nil {
		node.Properties = make(map[string]interface{})
	}
	node.Properties[key] = value
}

// SetEdgeProperty safely sets a property on an edge
func SetEdgeProperty(edge *DbEdge, key string, value interface{}) {
	if edge == nil {
		return
	}
	if edge.Properties == nil {
		edge.Properties = make(map[string]interface{})
	}
	edge.Properties[key] = value
}

// nodeTypeLogoMap maps NodeType to its logo identifier (fallback when no property-based match is found).
var nodeTypeLogoMap = map[NodeType]string{
	NodeTypeExternalService:    "externalservice",
	NodeTypeHelmChart:          "helmchart",
	NodeTypeHelmRelease:        "helmchart",
	NodeTypeRepository:         "repository",
	NodeTypeCluster:            "cluster",
	NodeTypeManagedCluster:     "cluster",
	NodeTypeNamespace:          "namespace",
	NodeTypeServerlessFunction: "serverlessfunction",
	NodeTypeCDN:                "cdn",
	NodeTypeRouteTable:         "routetable",
	NodeTypeK8sService:         "k8sservice",
	NodeTypePVC:                "persistentvolumeclaim",
	NodeTypePV:                 "persistentvolume",
	NodeTypeLoadBalancer:       "loadbalancer",
	NodeTypeNode:               "node",
	NodeTypePod:                "pod",
	NodeTypeK8sServiceAccount:  "k8sserviceaccount",
	NodeTypeIngress:            "ingress",
	NodeTypeK8sSecret:          "k8ssecret",
	NodeTypeConfigMap:          "configmap",
	NodeTypeCRD:                "crd",
	NodeTypeSourceControlOrg:   "sourcecontrolorg",
	NodeTypeUserAccount:        "useraccount",
	NodeTypeUserGroup:          "usergroup",
	NodeTypeOnCallService:      "pagerduty",
}

// azureServiceLogoMap maps an Azure resource-provider type (the lowercased `service_name`
// property, e.g. "microsoft.compute/virtualmachines") to a canonical logo id consumed by
// LangTypeIcon.jsx. Azure provider strings match none of the AWS/GCP/language heuristics in
// ComputeLogoID, so without this table every Azure node falls through to the raw service_name
// (which the frontend can't render) and shows no logo. Unmapped Azure resources fall back to
// the generic "azure-resource" id so no Azure node is ever left blank.
var azureServiceLogoMap = map[string]string{
	// Compute
	"microsoft.compute/virtualmachines":         "azure-vm",
	"microsoft.compute/virtualmachinescalesets": "azure-vmss",
	"microsoft.compute/disks":                   "azure-disk",
	"microsoft.compute/snapshots":               "azure-snapshot",
	"microsoft.compute/images":                  "azure-image",
	"microsoft.compute/galleries":               "azure-compute-gallery",
	"virtual machines":                          "azure-vm", // reservation-order entries carry a friendly name
	// Networking
	"microsoft.network/virtualnetworks":         "azure-vnet",
	"microsoft.network/virtualnetworks/subnets": "azure-subnet",
	"microsoft.network/networksecuritygroups":   "azure-nsg",
	"microsoft.network/networkinterfaces":       "azure-nic",
	"microsoft.network/publicipaddresses":       "azure-public-ip",
	"microsoft.network/privateendpoints":        "azure-private-endpoint",
	"microsoft.network/privatednszones":         "azure-dns",
	"microsoft.network/dnszones":                "azure-dns",
	"microsoft.network/loadbalancers":           "azure-lb",
	"microsoft.network/applicationgateways":     "azure-appgw",
	// Storage
	"microsoft.storage/storageaccounts":              "azure-storage",
	"microsoft.storage/storageaccounts/fileservices": "azure-files",
	"storage": "azure-storage", // reservation-order entries carry a friendly name
	// Web / App Service
	"microsoft.web/sites":       "azure-app-service",
	"microsoft.web/serverfarms": "azure-app-service-plan",
	"microsoft.web/staticsites": "azure-static-app",
	// Identity / Security
	"microsoft.keyvault/vaults":                        "azure-key-vault",
	"microsoft.managedidentity/userassignedidentities": "azure-managed-identity",
	"microsoft.recoveryservices/vaults":                "azure-recovery-vault",
	// Integration / Messaging
	"microsoft.servicebus/namespaces": "azure-service-bus",
	"microsoft.eventhub/namespaces":   "azure-event-hub",
	"microsoft.eventgrid/topics":      "azure-event-grid",
	"microsoft.logic/workflows":       "azure-logic-app",
	// Containers
	"microsoft.containerregistry/registries":     "azure-acr",
	"microsoft.containerservice/managedclusters": "azure-aks",
	// Databases / Cache
	"microsoft.dbforpostgresql/flexibleservers": "azure-postgresql",
	"microsoft.dbformysql/flexibleservers":      "azure-mysql",
	"microsoft.documentdb/databaseaccounts":     "azure-cosmos-db",
	"microsoft.sql/servers":                     "azure-sql",
	"microsoft.cache/redis":                     "azure-cache-redis",
	// Analytics / AI / Automation
	"microsoft.databricks/workspaces":              "azure-databricks",
	"microsoft.cognitiveservices/accounts":         "azure-cognitive-services",
	"microsoft.datafactory/factories":              "azure-data-factory",
	"microsoft.machinelearningservices/workspaces": "azure-machine-learning",
	"microsoft.automation/automationaccounts":      "azure-automation",
	"microsoft.synapse/workspaces":                 "azure-synapse",
	"microsoft.search/searchservices":              "azure-search",
	"microsoft.monitor/accounts":                   "azure-monitor",
	// Hybrid / Misc
	"microsoft.hybridcompute/machines":              "azure-arc",
	"microsoft.communication/communicationservices": "azure-communication",
	"microsoft.saas/resources":                      "azure-marketplace",
}

// azureLogoID resolves an Azure node's logo id from its service_name property, falling back to
// the generic "azure-resource" id for any Azure resource type not in azureServiceLogoMap. It
// always returns a non-empty id so Azure nodes never render without a logo.
func azureLogoID(properties map[string]interface{}) string {
	serviceName := strings.ToLower(getNodeProp(properties, "service_name"))
	if id, ok := azureServiceLogoMap[serviceName]; ok {
		return id
	}
	return "azure-resource"
}

// getNodeProp safely retrieves a string property value from a node's properties map.
// Returns "" if the map is nil, the key is absent, or the value is nil.
func getNodeProp(properties map[string]interface{}, key string) string {
	if properties == nil {
		return ""
	}
	if v, ok := properties[key]; ok && v != nil {
		return fmt.Sprintf("%v", v)
	}
	return ""
}

// getScalarNodeProp is getNodeProp restricted to scalars: it returns "" for a list or an
// object instead of its Go print form. Some properties legitimately hold composites — an
// AWS load balancer stores its AvailabilityZones under availability_zone as a list of
// records (ZoneName, SubnetId, LoadBalancerAddresses, …), declared that way by its schema.
// Formatting one of those with %v yields `[map[LoadBalancerAddresses:[] … ZoneName:us-east-1c] …]`,
// which is internal detail, not a value to show a user.
func getScalarNodeProp(properties map[string]interface{}, key string) string {
	if properties == nil {
		return ""
	}
	v, ok := properties[key]
	if !ok || v == nil {
		return ""
	}
	// Indirect so a pointer is judged, and printed, by what it points at: a typed nil
	// pointer becomes invalid here rather than printing "<nil>", a pointer to a list is
	// skipped like the list itself, and a *string prints its value rather than an address.
	// A struct is skipped too — it has no meaningful one-line form either.
	val := reflect.Indirect(reflect.ValueOf(v))
	if !val.IsValid() {
		return ""
	}
	switch val.Kind() {
	case reflect.Map, reflect.Slice, reflect.Array, reflect.Struct:
		return ""
	}
	return fmt.Sprintf("%v", val.Interface())
}

// extractNodeLocation returns the most specific region/zone/AZ available for a cloud
// resource, used by the UI to disambiguate identically-named nodes (e.g. many "default"
// subnets across zones). Different sources store it under different keys — zone (GCP
// compute), availability_zone (AWS), region (subnets, Azure, GKE, global services) — so we
// probe them most-specific first. Returns "" for nodes with no location (e.g. K8s workloads).
//
// A key holding a composite is skipped rather than printed, so a resource whose
// availability_zone is a list of records (AWS load balancers) falls through to its region
// instead of showing the raw records where a location belongs.
func extractNodeLocation(properties map[string]interface{}) string {
	for _, key := range []string{"zone", "availability_zone", "region", "location"} {
		if v := getScalarNodeProp(properties, key); v != "" {
			return v
		}
	}
	return ""
}

// externalNamespaceSentinel is the placeholder the flow producers (eBPF, traces) stamp on
// endpoints that live outside the cluster — it is not a real K8s namespace, so it must never
// be surfaced as one.
const externalNamespaceSentinel = "external"

// extractNodeNamespace returns the K8s namespace of a namespaced resource, used by the UI as
// the K8s counterpart of extractNodeLocation (K8s nodes have no region/zone, so their location
// is blank). Returns "" for cluster-scoped resources (Cluster, Namespace, Node, PV), for
// non-K8s nodes, and for the "external" sentinel the flow producers use for out-of-cluster
// endpoints.
func extractNodeNamespace(properties map[string]interface{}) string {
	ns := getNodeProp(properties, "namespace")
	if ns == externalNamespaceSentinel {
		return ""
	}
	return ns
}

// knownLanguageLogoIDs are the language keys LangTypeIcon.jsx actually renders. Anything
// outside this set is not a language — most commonly a non-language app.Type tag (e.g. "http",
// "Service") that GetPrimaryLanguage falls back to returning verbatim when it can't classify it,
// which then lands in properties["language"] on the node. Passing that through unchecked used to
// collide with an unrelated icon key (languageLogoID("http") == "http", which LangTypeIcon
// renders as the external-service globe) — the "wrong logo" failure mode.
var knownLanguageLogoIDs = map[string]bool{
	"go": true, "golang": true, "python": true, "java": true,
	"nodejs": true, "ruby": true, "dotnet": true, "php": true,
}

// languageLogoID normalizes a backend canonical language name to the logo_id expected by
// LangTypeIcon.jsx, or "" if lang isn't a language LangTypeIcon has an icon for (see
// knownLanguageLogoIDs) — callers must treat "" as "no match" and fall through, the same
// contract as engineLogoID.
func languageLogoID(lang string) string {
	normalized := strings.ToLower(lang)
	switch normalized {
	case "javascript", "typescript", "js", "ts":
		return "nodejs" // LangTypeIcon has 'nodejs', not 'javascript'
	case "c#", "csharp":
		return "dotnet" // LangTypeIcon has 'dotnet', not 'c#'
	}
	if knownLanguageLogoIDs[normalized] {
		return normalized
	}
	return ""
}

// resolveServiceLogoID resolves the logo_id from service_name, handling AWS special cases where
// multiple node types share the same service_name or where the LangTypeIcon key differs.
// Returns "" when serviceName is empty so callers can fall through to the next priority.
func resolveServiceLogoID(nodeType NodeType, source, serviceName, propType string) string {
	// EC2-based resources that need a different icon than the generic EC2 one
	if serviceName == "AmazonEC2" && propType == "storage" {
		return "AmazonEBS"
	}
	if serviceName == "AmazonEC2" && propType == "natgateway" {
		return "natgateway"
	}
	// AWS VPC: use source field (top-level) because service_name may be absent for VPC nodes
	if source == "aws" && nodeType == NodeTypeVPC {
		return "AmazonVPC"
	}
	// ELB: AWSELB is the service_name but LangTypeIcon expects 'aws-elb'
	if nodeType == NodeTypeLoadBalancer && serviceName == "AWSELB" {
		return "aws-elb"
	}
	// ElastiCache: backend sets "AmazonElastiCache"; LangTypeIcon expects 'aws-elasticache'
	if serviceName == "AmazonElastiCache" {
		return "aws-elasticache"
	}
	return serviceName // "" when absent; all other service_name values pass through to LangTypeIcon
}

// engineLogoID maps a datastore engine string to a LangTypeIcon-compatible logo id.
// Accepts both managed-DB engine strings (e.g. "aurora-postgresql", "POSTGRES_17") and
// the canonical in-cluster engines set by the K8s source (e.g. "valkey", "mongodb").
// Returns "" when there's no matching icon, so callers fall through to other rules.
func engineLogoID(engine string) string {
	switch {
	case strings.Contains(engine, "postgres"), strings.Contains(engine, "cockroach"):
		return "postgres"
	case strings.Contains(engine, "mysql"), strings.Contains(engine, "mariadb"), strings.Contains(engine, "percona"):
		return "mysql"
	case strings.Contains(engine, "sqlserver"), strings.Contains(engine, "sql_server"):
		return "sqlserver"
	case strings.Contains(engine, "mongo"):
		return "mongodb"
	case strings.Contains(engine, "clickhouse"):
		return "clickhouse"
	case strings.Contains(engine, "scylla"), strings.Contains(engine, "cassandra"):
		return "cassandra"
	case strings.Contains(engine, "opensearch"):
		return "opensearch"
	case strings.Contains(engine, "elasticsearch"):
		return "elasticsearch"
	case strings.Contains(engine, "valkey"), strings.Contains(engine, "keydb"),
		strings.Contains(engine, "dragonfly"), strings.Contains(engine, "redis"):
		return "redis"
	case strings.Contains(engine, "memcached"):
		return "memcached"
	case strings.Contains(engine, "rabbitmq"):
		return "rabbitmq"
	case strings.Contains(engine, "kafka"):
		return "kafka"
	case strings.Contains(engine, "pulsar"):
		return "pulsar"
	case strings.Contains(engine, "nats"):
		return "nats"
	case strings.Contains(engine, "zookeeper"):
		return "zookeeper"
	}
	return ""
}

// specificTypeLogoMap overrides nodeTypeLogoMap for concrete specific_types that need a
// different icon than their NodeType's generic fallback — e.g. GitHubUser/GitHubOrganization
// get the GitHub glyph, while other specific_types under the same NodeType (NudgebeeUser under
// UserAccount) keep the generic icon from nodeTypeLogoMap.
var specificTypeLogoMap = map[string]string{
	"GitHubUser":         "github",
	"GitHubOrganization": "github",
	"GitLabUser":         "gitlab",
	"GitLabOrganization": "gitlab",
	"GitLabGroup":        "gitlab",
	"PagerDutyUser":      "pagerduty",
	"PagerDutyTeam":      "pagerduty",
	// Hosts scanned through a self-hosted VM account (sources/selfhosted).
	SpecificTypeSelfHostedVM: "selfhosted",
}

// ComputeLogoID returns the icon identifier for a KG node so the frontend can render the correct logo.
// source is the node's top-level source field (e.g. "aws", "gcp", "k8s", "trace") — not from properties.
func ComputeLogoID(nodeType NodeType, specificType string, source string, properties map[string]interface{}) string {
	// 0. specific_type override — takes priority over every property-based heuristic below,
	// since it's the most concrete signal available.
	if logo, ok := specificTypeLogoMap[specificType]; ok {
		return logo
	}

	// 1. Database/cache/queue engine — handles managed-DB strings ("POSTGRES_17",
	// "aurora-postgresql") and in-cluster canonical engines ("redis", "valkey", "mongodb").
	if engine := strings.ToLower(getNodeProp(properties, "engine")); engine != "" {
		if logo := engineLogoID(engine); logo != "" {
			return logo
		}
	}

	// 1.2 K8s Workload resolution — handled entirely here, before service_name, so a Workload
	// node never falls through to an AWS/GCP-oriented heuristic below that has no legitimate
	// reason to match a k8s node in the first place. A known runtime language (set by
	// trace/eBPF enrichment, e.g. a Deployment observed running a Python app) still wins over
	// the generic kind icon, matching this function's original priority. Otherwise, recognized
	// kinds map to their own icon; anything else — an uncommon kind like ReplicaSet, or a
	// missing kind — falls back to the generic Deployment icon
	// (github.com/kubernetes/community icons/svg/resources/labeled/deploy.svg) so a Workload
	// node is never left without a logo.
	if nodeType == NodeTypeWorkload {
		if lang := getNodeProp(properties, "language"); lang != "" {
			if logo := languageLogoID(lang); logo != "" {
				return logo
			}
		}
		switch kind := strings.ToLower(getNodeProp(properties, "kind")); kind {
		case "deployment", "statefulset", "daemonset", "job", "cronjob":
			return kind
		default:
			return "deployment"
		}
	}

	// 1.5 Azure resource-provider types ("microsoft.compute/virtualmachines", ...) match none of
	// the AWS/GCP/language heuristics below, so resolve them explicitly. azureLogoID always
	// returns a non-empty id (generic "azure-resource" fallback), so Azure nodes never fall
	// through to the raw service_name string the frontend can't render.
	if strings.EqualFold(source, "azure") {
		return azureLogoID(properties)
	}

	// 2. Node-type overrides — checked before service_name because RouteTable and SecurityGroup
	// both carry service_name="AmazonVPC" and need their own distinct icons.
	switch nodeType {
	case NodeTypeSecurityGroup:
		return "securitygroup"
	case NodeTypeRouteTable:
		return "routetable"
	case NodeTypeNetworkGateway:
		return "natgateway"
	}

	// 3. Service name (AWS / GCP / Azure) with special-case normalization
	propType := strings.ToLower(getNodeProp(properties, "type"))
	if id := resolveServiceLogoID(nodeType, source, getNodeProp(properties, "service_name"), propType); id != "" {
		return id
	}

	// 4. Programming language — normalize to LangTypeIcon-compatible keys
	if lang := getNodeProp(properties, "language"); lang != "" {
		if logo := languageLogoID(lang); logo != "" {
			return logo
		}
	}

	// 5. Node-type fallback
	return nodeTypeLogoMap[nodeType]
}

// ConvertDbNodeToKgNode converts a DbNode to a KgNode
func ConvertDbNodeToKgNode(dbNode *DbNode) KgNode {
	if dbNode == nil {
		return KgNode{}
	}

	// Check if Properties contains a "labels" field
	labels := make(map[string]string)
	properties := dbNode.Properties

	if dbNode.Properties != nil {
		if labelsValue, exists := dbNode.Properties["labels"]; exists {
			// Try to convert labels to map[string]string
			if labelsMap, ok := labelsValue.(map[string]string); ok {
				labels = labelsMap
			} else if labelsInterface, ok := labelsValue.(map[string]interface{}); ok {
				// Convert map[string]interface{} to map[string]string
				for k, v := range labelsInterface {
					labels[k] = fmt.Sprintf("%v", v)
				}
			}

			// Remove labels from properties to avoid duplication
			properties = make(map[string]interface{})
			for k, v := range dbNode.Properties {
				if k != "labels" {
					properties[k] = v
				}
			}
		} else {
			// If no labels property, convert all properties to labels
			labels = map[string]string{}
		}
	}

	return KgNode{
		ID:                 dbNode.ID,
		NodeType:           dbNode.NodeType,
		SpecificType:       dbNode.SpecificType,
		Category:           dbNode.NodeType.GetCategory(),
		OntologyAttributes: dbNode.OntologyAttributes,
		UniqueKey:          dbNode.UniqueKey,
		CloudAccountID:     dbNode.CloudAccountID,
		TenantID:           dbNode.TenantID,
		Level:              dbNode.Level,
		Source:             dbNode.Source,
		CreatedAt:          dbNode.CreatedAt,
		UpdatedAt:          dbNode.UpdatedAt,
		Properties:         properties,
		Labels:             labels,
		LastUpdated:        dbNode.UpdatedAt,
		LogoID:             ComputeLogoID(dbNode.NodeType, dbNode.SpecificType, dbNode.Source, properties),
	}
}

// ConvertDbEdgeToKgEdge converts a DbEdge to a KgEdge
func ConvertDbEdgeToKgEdge(dbEdge *DbEdge) KgEdge {
	if dbEdge == nil {
		return KgEdge{}
	}
	return KgEdge{
		ID:                dbEdge.ID,
		SourceNodeID:      dbEdge.SourceNodeID,
		DestinationNodeID: dbEdge.DestinationNodeID,
		RelationshipType:  dbEdge.RelationshipType,
		Properties:        dbEdge.Properties,
		CloudAccountID:    dbEdge.CloudAccountID,
		TenantID:          dbEdge.TenantID,
		Level:             dbEdge.Level,
		CreatedAt:         dbEdge.CreatedAt,
		UpdatedAt:         dbEdge.UpdatedAt,
	}
}

// ConvertDbNodesToKgNodes converts a slice of DbNode pointers to a slice of KgNodes
func ConvertDbNodesToKgNodes(dbNodes []*DbNode) []KgNode {
	kgNodes := make([]KgNode, 0, len(dbNodes))
	for _, dbNode := range dbNodes {
		kgNodes = append(kgNodes, ConvertDbNodeToKgNode(dbNode))
	}
	return kgNodes
}

// ConvertDbNodesToKgNodesWithAccountNames converts DbNodes to KgNodes and replaces
// account_id (UUID) with account_name in unique_key for user-readable display
func ConvertDbNodesToKgNodesWithAccountNames(dbNodes []*DbNode, accountMappings map[string]string) []KgNode {
	kgNodes := make([]KgNode, 0, len(dbNodes))
	for _, dbNode := range dbNodes {
		kgNode := ConvertDbNodeToKgNode(dbNode)

		// Replace account_id with account_name in unique_key for UI display
		// Unique key format: {source}:{account}:{location}:{NodeType}:{hierarchy}:{name}
		if len(accountMappings) > 0 && kgNode.UniqueKey != "" {
			parts := strings.Split(kgNode.UniqueKey, ":")
			if len(parts) == 6 { // Ensure it's the 6-part format
				accountID := parts[1]
				if accountName, exists := accountMappings[accountID]; exists && accountName != "" {
					// Replace account_id with account_name
					parts[1] = accountName
					kgNode.UniqueKey = strings.Join(parts, ":")
				}
			}
		}

		kgNodes = append(kgNodes, kgNode)
	}
	return kgNodes
}

// ConvertDbEdgesToKgEdges converts a slice of DbEdge pointers to a slice of KgEdges
func ConvertDbEdgesToKgEdges(dbEdges []*DbEdge) []KgEdge {
	kgEdges := make([]KgEdge, 0, len(dbEdges))
	for _, dbEdge := range dbEdges {
		kgEdges = append(kgEdges, ConvertDbEdgeToKgEdge(dbEdge))
	}
	return kgEdges
}

// ConvertKgNodeToKgNodeSlim converts a KgNode to KgNodeSlim with only essential fields
func ConvertKgNodeToKgNodeSlim(kgNode KgNode) KgNodeSlim {
	name := ""
	role := ""
	engine := ""
	location := ""
	namespace := ""
	if kgNode.Properties != nil {
		if nameVal, ok := kgNode.Properties["name"]; ok {
			name = fmt.Sprintf("%v", nameVal)
		}
		role, _, _ = NodeRoleOf(kgNode.Properties) // "" unless it is a role
		engine = getNodeProp(kgNode.Properties, "engine")
		location = extractNodeLocation(kgNode.Properties)
		namespace = extractNodeNamespace(kgNode.Properties)
	}
	return KgNodeSlim{
		ID:           kgNode.ID,
		Kind:         kgNode.NodeType,
		SpecificType: kgNode.SpecificType,
		Name:         name,
		Source:       kgNode.Source,
		AccountID:    kgNode.CloudAccountID,
		TenantID:     kgNode.TenantID,
		UniqueKey:    kgNode.UniqueKey,
		LogoID:       kgNode.LogoID,
		Role:         role,
		Engine:       engine,
		Location:     location,
		Namespace:    namespace,
	}
}

// ConvertKgEdgeToKgEdgeSlim converts a KgEdge to KgEdgeSlim with only essential fields
func ConvertKgEdgeToKgEdgeSlim(kgEdge KgEdge) KgEdgeSlim {
	return KgEdgeSlim{
		ID:                kgEdge.ID,
		SourceNodeID:      kgEdge.SourceNodeID,
		DestinationNodeID: kgEdge.DestinationNodeID,
		RelationshipType:  kgEdge.RelationshipType,
	}
}

// ConvertKnowledgeGraphToSlim converts a full KnowledgeGraph to KnowledgeGraphSlim
func ConvertKnowledgeGraphToSlim(kg KnowledgeGraph) KnowledgeGraphSlim {
	nodes := make([]KgNodeSlim, 0, len(kg.Nodes))
	for _, n := range kg.Nodes {
		nodes = append(nodes, ConvertKgNodeToKgNodeSlim(n))
	}
	edges := make([]KgEdgeSlim, 0, len(kg.Edges))
	for _, e := range kg.Edges {
		edges = append(edges, ConvertKgEdgeToKgEdgeSlim(e))
	}
	return KnowledgeGraphSlim{
		Nodes:       nodes,
		Edges:       edges,
		TenantID:    kg.TenantID,
		AccountID:   kg.AccountID,
		GeneratedAt: kg.GeneratedAt,
	}
}

// ConvertGraphToKnowledgeGraph converts a Graph to a KnowledgeGraph
func ConvertGraphToKnowledgeGraph(graph *Graph) KnowledgeGraph {
	if graph == nil {
		return KnowledgeGraph{}
	}
	return KnowledgeGraph{
		Nodes:       ConvertDbNodesToKgNodes(graph.Nodes),
		Edges:       ConvertDbEdgesToKgEdges(graph.Edges),
		GeneratedAt: graph.GeneratedAt,
		TenantID:    graph.TenantID,
		AccountID:   graph.CloudAccountID,
	}
}

// GetK8sCloudAccountMapping maps K8s account IDs to their corresponding cloud account IDs.
// One K8s account can be mapped to multiple cloud accounts.
// Returns a map where k8s_account_id -> []cloud_account_id
// cloudProvider: optional filter (e.g., "AWS", "Azure", "GCP"). Pass empty string for no filter.
func GetK8sCloudAccountMapping(ctx *security.RequestContext, tenantID string, cloudProvider string) (map[string][]string, error) {
	databaseManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}

	// Query to get all K8s accounts with k8s_provider_account_number for the tenant
	// and their corresponding cloud account IDs
	// Optionally filter by cloud provider
	query := `
		SELECT
			caa.cloud_account_id as k8s_account_id,
			ca.id as cloud_account_id
		FROM
			cloud_account_attrs caa
		INNER JOIN
			cloud_accounts ca ON ` + cloud.K8sProviderAccountMatchSQL("ca", "caa.value") + `
		WHERE
			caa.name = 'k8s_provider_account_number'
			AND ca.tenant = $1
			AND ca.status = 'active'
	`

	args := []interface{}{tenantID}

	// Add optional cloud provider filter
	if cloudProvider != "" {
		query += `
			AND ca.cloud_provider = $2`
		args = append(args, cloudProvider)
	}

	rows, err := databaseManager.Db.Queryx(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query cloud account mappings: %w", err)
	}
	defer func() {
		if err := rows.Close(); err != nil {
			ctx.GetLogger().Error("Failed to close rows", "error", err)
		}
	}()

	// Build the mapping: k8s_account_id -> []cloud_account_id
	// One K8s account can be mapped to multiple cloud accounts
	mapping := make(map[string][]string)
	for rows.Next() {
		var k8sAccountID, cloudAccountID string
		err := rows.Scan(&k8sAccountID, &cloudAccountID)
		if err != nil {
			return nil, fmt.Errorf("failed to scan cloud account mapping: %w", err)
		}
		mapping[k8sAccountID] = append(mapping[k8sAccountID], cloudAccountID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating cloud account mapping rows: %w", err)
	}

	return mapping, nil
}

// GetAWSAccountsForTenant retrieves all active AWS cloud account IDs for a tenant
// This is used to query Route 53 across multiple AWS accounts
// Native implementation that queries the database directly
func GetAWSAccountsForTenant(tenantID string) ([]string, error) {
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}

	query := `
		SELECT id
		FROM cloud_accounts
		WHERE tenant = $1
		  AND cloud_provider = 'AWS'
		  AND status = 'active'
	`

	var accountIDs []string
	err = dbManager.Db.Select(&accountIDs, query, tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to query AWS accounts: %w", err)
	}

	return accountIDs, nil
}

// GetAzureAccountsForTenant retrieves all active Azure cloud account IDs for a tenant.
func GetAzureAccountsForTenant(tenantID string) ([]string, error) {
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}

	query := `
		SELECT id
		FROM cloud_accounts
		WHERE tenant = $1
		  AND cloud_provider = 'Azure'
		  AND status = 'active'
	`

	var accountIDs []string
	err = dbManager.Db.Select(&accountIDs, query, tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to query Azure accounts: %w", err)
	}

	return accountIDs, nil
}

// K8sAccount represents a Kubernetes cloud account
type K8sAccount struct {
	CloudAccountID string `db:"cloud_account_id"`
	Name           string `db:"name"`
	Tenant         string `db:"tenant"`
}

// GetK8sAccountsForTenant retrieves all K8s accounts with connected agents for a tenant
// Optionally filters by specific cloud account IDs
func GetK8sAccountsForTenant(tenantID string, cloudAccountIDs []string) ([]K8sAccount, error) {
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}

	// Build query with optional cloud account IDs filter
	query := `
		SELECT ca.id as cloud_account_id, ca.account_name as name, ca.tenant as tenant
		FROM cloud_accounts ca
		INNER JOIN agent a ON ca.id = a.cloud_account_id
		WHERE ca.cloud_provider = 'K8s'
		  AND ca.status = 'active'
		  AND a.status = 'CONNECTED'
		  AND ca.tenant = ?`

	args := []interface{}{tenantID}

	// Add cloud account IDs filter if provided
	if len(cloudAccountIDs) > 0 {
		query += `
		  AND ca.id IN (?)`
		args = append(args, cloudAccountIDs)
	}

	query += `
		GROUP BY ca.tenant, ca.id`

	// Expand the query using sqlx.In to handle the slice
	var queryErr error
	query, args, queryErr = sqlx.In(query, args...)
	if queryErr != nil {
		return nil, fmt.Errorf("failed to expand query with IN clause: %w", queryErr)
	}

	// Rebind the query to use PostgreSQL's $1, $2, ... placeholder format
	query = dbManager.Db.Rebind(query)

	rows, err := dbManager.Db.Queryx(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query K8s accounts with connected agents: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var k8sAccounts []K8sAccount
	for rows.Next() {
		var account K8sAccount
		if err := rows.StructScan(&account); err != nil {
			continue
		}
		k8sAccounts = append(k8sAccounts, account)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating K8s account rows: %w", err)
	}

	return k8sAccounts, nil
}

// GetActiveK8sAccountsForTenant retrieves every active K8s account for a tenant,
// whatever its agent's connection state. Optionally filters by specific cloud
// account IDs.
//
// Use this for a flow source whose data does NOT arrive through the agent — one
// that reads the customer's own observability backend (Elasticsearch, a trace
// provider) and only needs graph nodes to attach its edges to. Those nodes can
// come from inventory the agent wrote earlier, or from nodes a user declared by
// hand (see Manual Nodes & Dependencies), neither of which requires the agent to
// be connected right now.
//
// GetK8sAccountsForTenant, which additionally requires agent.status = 'CONNECTED',
// stays the right call for a flow source fed BY the agent (ebpf): with no agent
// there is nothing for it to read.
//
// Why this exists: a transient agent disconnect used to blank every behavioural
// edge an account had. The flow source returned before querying its backend, so
// the graph silently kept serving the last edges it built — stale, and
// indistinguishable from live ones. Gating on live agent state punished sources
// that never needed the agent for their data.
func GetActiveK8sAccountsForTenant(tenantID string, cloudAccountIDs []string) ([]K8sAccount, error) {
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}

	query := `
		SELECT ca.id as cloud_account_id, ca.account_name as name, ca.tenant as tenant
		FROM cloud_accounts ca
		WHERE ca.cloud_provider = 'K8s'
		  AND ca.status = 'active'
		  AND ca.tenant = ?`

	args := []interface{}{tenantID}

	if len(cloudAccountIDs) > 0 {
		query += `
		  AND ca.id IN (?)`
		args = append(args, cloudAccountIDs)
	}

	// No GROUP BY: unlike GetK8sAccountsForTenant there is no join here, so a
	// cloud account cannot produce more than one row.

	var queryErr error
	query, args, queryErr = sqlx.In(query, args...)
	if queryErr != nil {
		return nil, fmt.Errorf("failed to expand query with IN clause: %w", queryErr)
	}

	query = dbManager.Db.Rebind(query)

	rows, err := dbManager.Db.Queryx(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query active K8s accounts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var k8sAccounts []K8sAccount
	for rows.Next() {
		var account K8sAccount
		// Fail rather than skip. A swallowed scan error here drops accounts from
		// the list, which is exactly the silent empty-account-list failure this
		// change exists to remove — a flow source would do nothing and say
		// nothing. Both callers surface the error and count it.
		if err := rows.StructScan(&account); err != nil {
			return nil, fmt.Errorf("failed to scan K8s account row: %w", err)
		}
		k8sAccounts = append(k8sAccounts, account)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating K8s account rows: %w", err)
	}

	return k8sAccounts, nil
}

// GCPAccount represents an active GCP cloud account for a tenant.
type GCPAccount struct {
	CloudAccountID string `db:"cloud_account_id"`
	AccountNumber  string `db:"account_number"`
	Name           string `db:"name"`
	Tenant         string `db:"tenant"`
}

// GetGCPAccountsForTenant retrieves all active GCP cloud accounts for a tenant,
// optionally filtered to specific cloud account IDs. Mirrors GetK8sAccountsForTenant
// but for GCP (no agent join — GCP traces are pulled via the cloud-collector, not an
// in-cluster agent). The CloudAccountID is the UUID passed to cloud.QueryTraces.
func GetGCPAccountsForTenant(tenantID string, cloudAccountIDs []string) ([]GCPAccount, error) {
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}

	query := `
		SELECT ca.id as cloud_account_id, ca.account_number as account_number,
		       ca.account_name as name, ca.tenant as tenant
		FROM cloud_accounts ca
		WHERE ca.cloud_provider = 'GCP'
		  AND ca.status = 'active'
		  AND ca.tenant = ?`

	args := []interface{}{tenantID}

	if len(cloudAccountIDs) > 0 {
		query += `
		  AND ca.id IN (?)`
		args = append(args, cloudAccountIDs)
	}

	// Expand the IN clause, then rebind to PostgreSQL placeholders.
	var queryErr error
	query, args, queryErr = sqlx.In(query, args...)
	if queryErr != nil {
		return nil, fmt.Errorf("failed to expand query with IN clause: %w", queryErr)
	}
	query = dbManager.Db.Rebind(query)

	rows, err := dbManager.Db.Queryx(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query GCP accounts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var gcpAccounts []GCPAccount
	for rows.Next() {
		var account GCPAccount
		if err := rows.StructScan(&account); err != nil {
			continue
		}
		gcpAccounts = append(gcpAccounts, account)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating GCP account rows: %w", err)
	}

	return gcpAccounts, nil
}

// VMAccount represents an active self-hosted VM cloud account.
type VMAccount struct {
	CloudAccountID string `db:"cloud_account_id"`
	Name           string `db:"name"`
	Tenant         string `db:"tenant"`
}

// GetVMAccountsForTenant retrieves all active self-hosted VM accounts for a
// tenant, optionally filtered to specific cloud account IDs. Mirrors
// GetGCPAccountsForTenant (no agent join — a VM account's forager is reached
// through its Prometheus/Loki integration, resolved separately per account by
// vmservicemap.ResolveStore).
func GetVMAccountsForTenant(tenantID string, cloudAccountIDs []string) ([]VMAccount, error) {
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}

	query := `
		SELECT ca.id as cloud_account_id, ca.account_name as name, ca.tenant as tenant
		FROM cloud_accounts ca
		WHERE ca.cloud_provider = 'SelfHosted'
		  AND ca.status = 'active'
		  AND ca.tenant = ?`

	args := []interface{}{tenantID}

	if len(cloudAccountIDs) > 0 {
		query += `
		  AND ca.id IN (?)`
		args = append(args, cloudAccountIDs)
	}

	// Expand the IN clause, then rebind to PostgreSQL placeholders.
	var queryErr error
	query, args, queryErr = sqlx.In(query, args...)
	if queryErr != nil {
		return nil, fmt.Errorf("failed to expand query with IN clause: %w", queryErr)
	}
	query = dbManager.Db.Rebind(query)

	rows, err := dbManager.Db.Queryx(query, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to query VM accounts: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var vmAccounts []VMAccount
	for rows.Next() {
		var account VMAccount
		if err := rows.StructScan(&account); err != nil {
			continue
		}
		vmAccounts = append(vmAccounts, account)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("error iterating VM account rows: %w", err)
	}

	return vmAccounts, nil
}

// GetDiscoveryLinkedCloudAccounts returns the cloud accounts accountID's
// discovery datasources are scoped to: accountID itself, plus the
// discovery_target account of each discovery integration accountID owns.
// cloudProvider optionally filters the result ("AWS", "Azure", "GCP"); pass ""
// for no filter.
//
// Mirrors the scope CTE in sources/selfhosted's hostRowsQuery: a forager's
// vmpackage/scan rows for a VM account's hosts can land in either account
// depending on where a discovery datasource was pointed, and so can the cloud
// resources those hosts call — an unresolved destination must be checked
// against the same account set the hosts themselves can live in, not the
// VM account alone and not every account in the tenant.
func GetDiscoveryLinkedCloudAccounts(tenantID, accountID, cloudProvider string) ([]string, error) {
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("failed to get database manager: %w", err)
	}

	query := `
		WITH scope AS (
			SELECT $2::uuid AS account_id
			UNION
			SELECT target.cloud_account_id
			FROM integrations i
			JOIN integrations_cloud_accounts own
			  ON own.integration_id = i.id AND own.link_role = 'own'
			 AND own.cloud_account_id = $2::uuid AND own.tenant_id = $1::uuid
			JOIN LATERAL (
				SELECT ica.cloud_account_id
				FROM integrations_cloud_accounts ica
				WHERE ica.integration_id = i.id AND ica.link_role = 'discovery_target'
				ORDER BY ica.id DESC
				LIMIT 1
			) target ON true
			WHERE i.tenant_id = $1::uuid AND i.type = 'discovery'
		)
		SELECT s.account_id::text
		FROM scope s
		JOIN cloud_accounts ca ON ca.id = s.account_id AND ca.tenant = $1::uuid AND ca.status = 'active'
		WHERE ($3 = '' OR ca.cloud_provider = $3)`

	var accountIDs []string
	if err := dbManager.Db.Select(&accountIDs, query, tenantID, accountID, cloudProvider); err != nil {
		return nil, fmt.Errorf("failed to query discovery-linked cloud accounts: %w", err)
	}
	return accountIDs, nil
}

// ExtractDeploymentFromReplicaSet extracts the Deployment name from a ReplicaSet name
// ReplicaSet naming pattern: {deployment-name}-{hash}
// Example: manoj-shipper-759b8c597f → manoj-shipper
func ExtractDeploymentFromReplicaSet(replicaSetName string) string {
	parts := strings.Split(replicaSetName, "-")
	if len(parts) < 2 {
		return replicaSetName
	}

	// Remove last part if it looks like a ReplicaSet hash (typically 9-10 alphanumeric chars)
	lastPart := parts[len(parts)-1]
	if len(lastPart) >= 8 && len(lastPart) <= 10 && IsAlphanumeric(lastPart) {
		return strings.Join(parts[:len(parts)-1], "-")
	}

	return replicaSetName
}

// ExtractPodOwner extracts the owner kind and name from a Kubernetes pod name
//
// Returns (ownerKind, ownerName)
// Pod naming patterns:
//   - Deployment: {name}-{deployment-hash}-{pod-id}
//     Example: tracking-service-external-5844c67545-kgqsg → ("Deployment", "tracking-service-external")
//   - Job/CronJob: {name}-{job-hash}-{pod-id} (both hashes are 5 chars)
//     Example: k8s-action-runner-nudgebee-brdzm-29kp9 → ("Job", "k8s-action-runner-nudgebee")
//   - StatefulSet: {name}-{ordinal}
//     Example: kafka-0 → ("StatefulSet", "kafka")
//   - DaemonSet: {name}-{pod-id}
//     Example: fluentd-abc12 → ("DaemonSet", "fluentd")
func ExtractPodOwner(podName string) (string, string) {
	parts := strings.Split(podName, "-")
	if len(parts) < 2 {
		return "Deployment", podName
	}

	// Check if last part is a number (StatefulSet pattern)
	lastPart := parts[len(parts)-1]
	if _, err := strconv.Atoi(lastPart); err == nil {
		// StatefulSet: remove last part (ordinal number)
		ownerName := strings.Join(parts[:len(parts)-1], "-")
		return "StatefulSet", ownerName
	}

	// Check if last part is a 5-char alphanumeric (pod ID)
	if len(lastPart) == 5 && IsAlphanumeric(lastPart) {
		parts = parts[:len(parts)-1]
	}

	// Check if new last part is a hash (deployment or job)
	if len(parts) > 1 {
		lastPart = parts[len(parts)-1]

		// Deployment hash: 8-10 char alphanumeric
		if len(lastPart) >= 8 && len(lastPart) <= 10 && IsAlphanumeric(lastPart) {
			ownerName := strings.Join(parts[:len(parts)-1], "-")
			return "Deployment", ownerName
		}

		// Job/CronJob hash: 5 char alphanumeric (same as pod ID)
		// e.g., k8s-action-runner-nudgebee-brdzm-29kp9 → k8s-action-runner-nudgebee
		if len(lastPart) == 5 && IsAlphanumeric(lastPart) {
			ownerName := strings.Join(parts[:len(parts)-1], "-")
			return "Job", ownerName
		}
	}

	// Fallback: assume DaemonSet (or unknown pattern)
	ownerName := strings.Join(parts, "-")
	return "Deployment", ownerName
}

// IsAlphanumeric checks if a string contains only lowercase alphanumeric characters
func IsAlphanumeric(s string) bool {
	for _, r := range s {
		if (r < 'a' || r > 'z') && (r < '0' || r > '9') {
			return false
		}
	}
	return true
}

// IsKubernetesInternalDNS checks if a hostname is a Kubernetes internal DNS name
func IsKubernetesInternalDNS(hostname string) bool {
	if hostname == "" {
		return false
	}
	return strings.HasSuffix(hostname, ".svc.cluster.local") ||
		strings.HasSuffix(hostname, ".pod.cluster.local") ||
		hostname == "localhost" ||
		hostname == "127.0.0.1"
}

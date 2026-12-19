package triage

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"nudgebee/services/internal/database/models"
)

// ServiceNode represents a service in the dependency graph
type ServiceNode struct {
	ID struct {
		Namespace string `json:"namespace"`
		Kind      string `json:"kind"`
		Name      string `json:"name"`
	} `json:"Id"`
	Upstreams   []ServiceLink `json:"Upstreams"`
	Downstreams []ServiceLink `json:"Downstreams"`
}

// ServiceLink represents a dependency link between services
type ServiceLink struct {
	ID     interface{} `json:"Id"` // Can be string or object
	Status int         `json:"Status"`
}

// nodeAliasPriority ranks node types for alias-registration order so that when
// the same namespace+name appears as multiple node types (e.g. a Workload and a
// K8sService both named "flagd"), the node with CALLS edges wins the alias.
// Lower = higher priority. Unknown types fall through to the default below.
// Shared between buildDependencyGraph and parseKnowledgeGraphEvidence — the
// ordering rule is the same regardless of which evidence shape the graph came
// from.
var nodeAliasPriority = map[string]int{
	"Workload":        0,
	"Service":         1,
	"K8sService":      2,
	"ExternalService": 3,
}

// nodeAliasPriorityDefault is returned for node types absent from
// nodeAliasPriority. Set above any known priority so known types win.
const nodeAliasPriorityDefault = 100

// dependencyRelationshipTypes are the KG edge relationship types that express a
// directional runtime dependency, i.e. the ones that may produce a
// dependency_distance greater than 0.
//
// CALLS is what k8s/traces/ebpf emit and was previously the only accepted type.
// ROUTES_TO carries traffic the same way but is emitted by the infrastructure
// enrichers instead: load balancer -> backend pool / instance target / K8s
// service (aws, gcp), SQS queue -> dead-letter queue (aws), and workload ->
// ingress (k8s). It is the ONLY dependency type AWS cloud resources ever emit,
// so rejecting it meant no AWS event could resolve a dependency hop and AWS
// produced zero upstream_dependency / downstream_impact / likely_root_cause
// correlations. Admitting it also connects the GCP and k8s-ingress routing
// paths, which is the same class of real dependency.
//
// Containment and plumbing relations stay out: EXPOSES (Service -> Workload)
// would put a hop between a Service and its own Workload, and MOUNTS,
// RUNS_ON, BELONGS_TO and friends are not traffic paths at all.
var dependencyRelationshipTypes = map[string]bool{
	"CALLS":     true,
	"ROUTES_TO": true,
}

// aliasPriorityFor returns the registration priority for a node type.
func aliasPriorityFor(nodeType string) int {
	if p, ok := nodeAliasPriority[nodeType]; ok {
		return p
	}
	return nodeAliasPriorityDefault
}

// pendingAlias holds the (canonical, namespace, kind, name) tuple needed to
// register aliases for a node once all nodes have been added to the graph.
// Kept as a package-level type so both graph-building paths share the slice
// shape and sort order.
type pendingAlias struct {
	key, namespace, kind, name string
	// resourceID and arn are the provider's own identifiers. A cloud event
	// names its subject by those, while the node is named from its Name tag, so
	// without them nothing bridges "i-0b079820a95b1517a" to a node keyed
	// ":ComputeInstance:orders-api" and the event can never reach its own
	// dependencies.
	resourceID, arn string
	priority        int
}

// sortAliasesByPriority sorts pending alias registrations in priority order
// (stable) so that higher-priority node types win alias conflicts.
func sortAliasesByPriority(pending []pendingAlias) {
	sort.SliceStable(pending, func(i, j int) bool {
		return pending[i].priority < pending[j].priority
	})
}

// DependencyGraph represents the service dependency graph
type DependencyGraph struct {
	Nodes        map[string]*ServiceNode // key: "namespace:kind:name"
	Edges        map[string][]string     // key: node -> []downstream nodes
	ReverseEdges map[string][]string     // key: node -> []upstream nodes
	// nodeAliases maps alternative key representations to their canonical graph
	// key. Events and graph use divergent conventions: graph keys are built from
	// the OTel node_type ("Workload", "Service") with ":" separators, while event
	// collectors often write "Deployment" with "/" separators (e.g. k8s_api_server
	// writes "demo/Deployment/flagd" for the same resource the graph stores as
	// "demo:Workload:flagd"). Without this indirection every graph lookup against
	// an event-sourced key silently returns no path, so the correlation engine
	// scores ServiceMap-adjacent events at time-only (0.30) and drops them below
	// the 0.50 threshold.
	nodeAliases map[string]string // alias key → canonical key

	// edgeContributors maps a directed edge ("src→dst") to the set of sources
	// that asserted it (k8s, traces, aws, manual, ...). Populated by
	// parseKnowledgeGraphEvidence when the KG evidence carries source /
	// contributing_sources fields; remains nil when evidence is silent on
	// source (e.g. legacy traces_dependency_map evidence). When non-empty,
	// correlation uses it to weight manual-only paths lower so a single
	// user-declared edge cannot single-handedly cross CorrelationScoreThreshold.
	edgeContributors map[string]map[string]bool
}

// observedSourcesForWeighting names the source identifiers that count as
// "observed reality" for the corroboration weight. Any one of these
// asserting an edge upgrades that edge to full weight; a path whose every
// edge is in this set always weights 1.0. Every source in the priority table in
// flow_sources/edge_priority.go other than "manual" must be here; a test holds
// the two together, because the comment alone did not: aws-vpc-flow and
// gcp-cloud-traces were missing, so an edge seen in VPC flow logs scored as a
// user-declared one and its links read "manual-only edge".
var observedSourcesForWeighting = map[string]bool{
	"k8s":              true,
	"aws":              true,
	"ebpf":             true,
	"traces":           true,
	"gcp-cloud-traces": true,
	"datadog-apm":      true,
	"newrelic-apm":     true,
	"elastic-apm":      true,
	"aws-vpc-flow":     true,
	"azure-vnet-flow":  true,
	"cloud":            true, // CentralizedExternalServiceEnricher edges
	"cloud_enrichment": true,
	"dns_resolver":     true,
	"ip_mapper":        true,

	// Cosmos DB data-plane logs: requests observed by the database itself.
	"azure-cosmos-dataplane": true,
	// Storage request logs: requests observed by the storage account itself.
	"azure-storage-dataplane": true,
	// Azure SQL auditing logs: connections observed by the database itself.
	"azure-sql-dataplane": true,
	// MySQL flexible server audit logs: connections observed by the server itself.
	"azure-mysql-dataplane": true,
	// PostgreSQL flexible server connection logs: connections observed by the server itself.
	"azure-postgres-dataplane": true,
}

// unresolvedVPCAddressSubtype is the subtype of the node the VPC flow source
// collects every unidentified address of a VPC into
// (core.UnresolvedVPCAddressSubtype; a test holds the two equal).
const unresolvedVPCAddressSubtype = "vpc-unresolved-ip"

// manualOnlySourceWeight is applied to the dependency-distance score when the
// shortest path between two events has no observed-source corroboration —
// every edge along the way was asserted only by the user-declared `manual`
// flow source. 0.7 keeps a distance=1 path scoring 0.40*0.7 + 0.15 causality
// = 0.43, below CorrelationScoreThreshold (0.50): manual-only edges must
// combine with another signal (time proximity, trace co-participation, or a
// corroborating observed edge) to qualify.
const manualOnlySourceWeight = 0.7

// edgeContributorKey returns the canonical key used in DependencyGraph.edgeContributors.
func edgeContributorKey(src, dst string) string {
	return src + "\x00" + dst
}

// recordEdgeContributors stores the set of sources that asserted a given
// directed edge. Called by the KG evidence parser; safe to call repeatedly
// (sources accumulate). The empty-source case is a no-op.
func (g *DependencyGraph) recordEdgeContributors(src, dst string, sources []string) {
	if len(sources) == 0 {
		return
	}
	if g.edgeContributors == nil {
		g.edgeContributors = make(map[string]map[string]bool)
	}
	key := edgeContributorKey(src, dst)
	bucket := g.edgeContributors[key]
	if bucket == nil {
		bucket = make(map[string]bool, len(sources))
		g.edgeContributors[key] = bucket
	}
	for _, s := range sources {
		if s == "" {
			continue
		}
		bucket[s] = true
	}
}

// dependencyHopWeight returns the multiplier to apply to the dependency-
// distance score for the (src,dst) pair. Returns 1.0 (no penalty) when:
//   - the parser didn't populate edge contributors (legacy evidence shape)
//   - the direct edge has any observed-source contributor
//   - the pair has distance > 1 (multi-hop paths already get smaller base
//     contributions and we don't currently walk per-hop sources)
//
// Returns manualOnlySourceWeight when the direct edge is asserted ONLY by
// the manual flow source.
func (g *DependencyGraph) dependencyHopWeight(srcKey, dstKey string, distance int) float64 {
	if g == nil || len(g.edgeContributors) == 0 || distance != 1 {
		return 1.0
	}
	srcKey = g.resolveKey(srcKey)
	dstKey = g.resolveKey(dstKey)
	// Direction-agnostic: a CALLS edge a→b matters for both upstream/downstream
	// scoring, mirroring the bidirectional getDependencyDistance walk.
	for _, key := range []string{
		edgeContributorKey(srcKey, dstKey),
		edgeContributorKey(dstKey, srcKey),
	} {
		bucket, ok := g.edgeContributors[key]
		if !ok {
			continue
		}
		for src := range bucket {
			if observedSourcesForWeighting[src] {
				return 1.0
			}
		}
	}
	return manualOnlySourceWeight
}

// resolveKey returns the canonical graph key for a caller-supplied service key.
// If the key is already canonical (present in Nodes) it is returned unchanged.
// If it matches a registered alias, the canonical form is returned. Otherwise
// the input is returned as-is so downstream lookups still fail predictably.
func (g *DependencyGraph) resolveKey(key string) string {
	if key == "" {
		return ""
	}
	if _, ok := g.Nodes[key]; ok {
		return key
	}
	if canonical, ok := g.nodeAliases[key]; ok {
		return canonical
	}
	// Cloud events key on an ARN, and the ARN the event carries is not the one
	// the graph node carries: a CloudWatch alarm on an ALB arrives as
	// "arn:aws:elb:<region>:<acct>:loadbalancer:app/<name>/<id>" while the node
	// is "arn:aws:elasticloadbalancing:<region>:<acct>:loadbalancer/app/<name>/<id>"
	// — different service segment, different separator. Both reduce to the same
	// resource id, which is what registerCloudResourceAliases indexed.
	if resourceID := cloudResourceIDFromARN(key); resourceID != "" {
		if canonical, ok := g.nodeAliases[resourceID]; ok {
			return canonical
		}
	}
	return key
}

// cloudResourceIDFromARN returns the resource-id portion of an ARN — the part
// after the resource-type token — or "" when the input is not an ARN.
//
//	arn:aws:elasticloadbalancing:us-east-1:1234:loadbalancer/app/lb/9f → app/lb/9f
//	arn:aws:elb:us-east-1:1234:loadbalancer:app/lb/9f                 → app/lb/9f
//	arn:aws:ec2:us-east-1:1234:instance/i-0abc                        → i-0abc
//	arn:aws:s3:::my-bucket                                            → my-bucket
func cloudResourceIDFromARN(arn string) string {
	if !strings.HasPrefix(arn, "arn:") {
		return ""
	}
	parts := strings.SplitN(arn, ":", 6)
	if len(parts) < 6 || parts[5] == "" {
		return ""
	}
	resource := parts[5]
	if i := strings.IndexAny(resource, ":/"); i >= 0 {
		return resource[i+1:]
	}
	return resource
}

// k8sAliasKinds are the kinds registerNodeAliases already fans out over. Nodes
// of any other kind are cloud resources, whose identity is the resource id
// rather than a namespace/kind/name triple.
var k8sAliasKinds = map[string]bool{
	"Deployment": true, "StatefulSet": true, "DaemonSet": true, "Rollout": true,
	"Pod": true, "Service": true, "Workload": true, "K8sService": true,
}

// registerCloudResourceAliases indexes a cloud node under its bare resource
// identifier so events that reference it by ARN or by id resolve to it.
// K8s-kinded nodes are left to registerNodeAliases: their names ("flagd") are
// only unique within a namespace, so registering them unqualified would let a
// workload in one namespace answer for a same-named workload in another.
func (g *DependencyGraph) registerCloudResourceAliases(canonical, kind, name, resourceID, arn string) {
	if k8sAliasKinds[kind] {
		return
	}
	if name != "" {
		g.addAlias(name, canonical)
		if id := cloudResourceIDFromARN(name); id != "" {
			g.addAlias(id, canonical)
		}
	}
	// The provider's identifiers, which is how events name their subject. A
	// CloudWatch alarm arrives as "i-0b079820a95b1517a" or as an alarm ARN
	// ending in it, while the node is keyed by its Name tag - registering only
	// the display name left the two unable to meet, so every AWS instance event
	// scored dependency_distance 0 no matter how correct the graph was.
	if resourceID != "" {
		g.addAlias(resourceID, canonical)
	}
	if arn != "" {
		g.addAlias(arn, canonical)
		if id := cloudResourceIDFromARN(arn); id != "" {
			g.addAlias(id, canonical)
		}
	}
}

// addAlias records alias→canonical, first-wins, without letting an alias shadow
// a real node.
func (g *DependencyGraph) addAlias(alias, canonical string) {
	if alias == "" || alias == canonical {
		return
	}
	if g.nodeAliases == nil {
		g.nodeAliases = make(map[string]string)
	}
	if _, isCanonical := g.Nodes[alias]; isCanonical {
		return
	}
	if _, already := g.nodeAliases[alias]; already {
		return
	}
	g.nodeAliases[alias] = canonical
}

// registerNodeAliases records non-canonical key forms that should resolve to
// `canonical`. For a Workload node "demo:Workload:flagd" it registers the event
// writers' forms "demo:Deployment:flagd", "demo/Workload/flagd",
// "demo/Deployment/flagd", and so on.
//
// Registration is first-wins: when the same alias could point at two different
// canonical nodes (e.g. a namespace contains both a Workload and a K8sService
// named "flagd"), the first registration keeps the alias. Callers should
// therefore register nodes in order of correlation preference (Workload before
// K8sService / Service) so the alias lands on the node that carries CALLS edges.
func (g *DependencyGraph) registerNodeAliases(canonical, namespace, nodeType, name string) {
	if g.nodeAliases == nil {
		g.nodeAliases = make(map[string]string)
	}
	// Event-side kind synonyms. nodeType is the canonical form (from the graph
	// source); the rest are what different event collectors typically write.
	// Lowercase variants included because k8s enrichers write kinds lowercase
	// ("deployment") while graph sources capitalize.
	base := []string{nodeType, "Deployment", "StatefulSet", "DaemonSet", "Rollout", "Pod", "Service", "Workload"}
	kinds := make([]string, 0, len(base)*2)
	for _, kind := range base {
		kinds = append(kinds, kind)
		if lower := strings.ToLower(kind); lower != kind {
			kinds = append(kinds, lower)
		}
	}
	seen := make(map[string]struct{}, len(kinds)*2+2)
	register := func(key string) {
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		if key == canonical {
			return
		}
		if _, isCanonical := g.Nodes[key]; isCanonical {
			// Don't shadow a real canonical node with an alias.
			return
		}
		if _, already := g.nodeAliases[key]; already {
			return
		}
		g.nodeAliases[key] = canonical
	}
	for _, kind := range kinds {
		if kind == "" {
			continue
		}
		for _, sep := range []string{":", "/"} {
			register(fmt.Sprintf("%s%s%s%s%s", namespace, sep, kind, sep, name))
		}
	}
	// Two-part form: k8s collectors write events.service_key as "ns/name"
	// with no kind at all (e.g. "nudgebee-on-prem-test/temporal-frontend").
	// Without this alias every graph lookup keyed on a real service_key
	// silently misses — which no-ops both incident topology grouping and the
	// legacy correlation engine's cross-service scoring. Priority ordering at
	// the call site still applies: Workload nodes register first and are not
	// overwritten by same-named Service/K8sService nodes. Guarded so an empty
	// namespace or name can't mint malformed "/name" or "ns/" aliases.
	if namespace != "" && name != "" {
		register(namespace + "/" + name)
		register(namespace + ":" + name)
	}
}

// parseServiceMapFromEvent extracts and parses service map from event evidences
func parseServiceMapFromEvent(event *models.Event) (*DependencyGraph, error) {
	if event.Evidences == nil {
		return nil, fmt.Errorf("no evidences in event")
	}

	if !event.Evidences.IsArray() {
		return nil, fmt.Errorf("evidences is not an array")
	}

	evidences := event.Evidences.Array()

	// Collect both evidence shapes before choosing one. Returning on the first
	// match made the result depend on array order, and AWS cloud events are the
	// only source that carries both: their cloud_service_map card (a single
	// isolated node, empty Upstreams/Downstreams) is written BEFORE the
	// knowledge_graph card, so every AWS event built its graph from the empty one
	// and could never score a dependency hop. Sources that emit only one of the
	// two are unaffected.
	var kgGraph, serviceMapGraph *DependencyGraph
	var serviceMapErr error

	for _, ev := range evidences {
		evidence, ok := ev.(map[string]interface{})
		if !ok {
			continue
		}
		evidenceType, _ := evidence["type"].(string)
		additionalInfo, _ := evidence["additional_info"].(map[string]interface{})

		// Knowledge graph format (from knowledge_graph_service_map action)
		if evidenceType == "knowledge_graph" {
			if kgGraph == nil {
				kgGraph = parseKnowledgeGraphEvidence(evidence)
			}
			continue
		}

		// Service map format (from traces_dependency_map / cloud_service_map)
		isServiceMap := evidenceType == "service_map"

		// Legacy format: type=json with action_name=service_map_enricher (from k8s agent)
		if !isServiceMap && evidenceType == "json" && additionalInfo != nil {
			actionName, _ := additionalInfo["action_name"].(string)
			isServiceMap = actionName == "service_map_enricher"
		}

		if !isServiceMap || serviceMapGraph != nil {
			continue
		}

		dataStr, ok := evidence["data"].(string)
		if !ok {
			continue
		}

		var serviceMapData struct {
			Data []ServiceNode `json:"data"`
		}

		if err := json.Unmarshal([]byte(dataStr), &serviceMapData); err != nil {
			// Keep scanning: a malformed service_map must not hide a usable
			// knowledge_graph card later in the array. The error is only
			// returned when no graph could be built at all.
			serviceMapErr = fmt.Errorf("failed to unmarshal service map: %w", err)
			continue
		}

		serviceMapGraph = buildDependencyGraph(serviceMapData.Data)
	}

	// Prefer whichever graph actually carries edges. An edgeless graph can only
	// ever yield dependency_distance 0, which is exactly what the AWS
	// cloud_service_map card produces. A node-only graph is still returned as a
	// fallback so same-service / same-resource scoring keeps resolving keys
	// through its aliases.
	switch {
	case graphHasEdges(kgGraph):
		return kgGraph, nil
	case graphHasEdges(serviceMapGraph):
		return serviceMapGraph, nil
	case kgGraph != nil:
		return kgGraph, nil
	case serviceMapGraph != nil:
		return serviceMapGraph, nil
	case serviceMapErr != nil:
		return nil, serviceMapErr
	}

	return nil, fmt.Errorf("service_map evidence not found")
}

// graphHasEdges reports whether the graph carries at least one dependency edge,
// i.e. whether it can produce a dependency_distance greater than 0.
func graphHasEdges(g *DependencyGraph) bool {
	return g != nil && len(g.Edges) > 0
}

// buildDependencyGraph constructs a dependency graph from service nodes
func buildDependencyGraph(nodes []ServiceNode) *DependencyGraph {
	graph := &DependencyGraph{
		Nodes:        make(map[string]*ServiceNode),
		Edges:        make(map[string][]string),
		ReverseEdges: make(map[string][]string),
	}

	// First pass: Add all nodes and collect alias registrations in priority order
	// so higher-priority node types (e.g. Workload) win alias conflicts with
	// lower-priority ones (e.g. K8sService) when the same namespace+name appears
	// under multiple types.
	pending := make([]pendingAlias, 0, len(nodes))
	for i := range nodes {
		node := &nodes[i]
		nodeKey := formatNodeKey(node.ID.Namespace, node.ID.Kind, node.ID.Name)
		graph.Nodes[nodeKey] = node
		pending = append(pending, pendingAlias{
			key:       nodeKey,
			namespace: node.ID.Namespace,
			kind:      node.ID.Kind,
			name:      node.ID.Name,
			priority:  aliasPriorityFor(node.ID.Kind),
		})
	}
	sortAliasesByPriority(pending)
	for _, p := range pending {
		graph.registerNodeAliases(p.key, p.namespace, p.kind, p.name)
		graph.registerCloudResourceAliases(p.key, p.kind, p.name, "", "")
	}

	// Second pass: Build edges
	for i := range nodes {
		node := &nodes[i]
		nodeKey := formatNodeKey(node.ID.Namespace, node.ID.Kind, node.ID.Name)

		// Process downstreams
		for _, downstream := range node.Downstreams {
			downstreamKey := extractNodeKeyFromLink(downstream.ID)
			if downstreamKey != "" {
				graph.Edges[nodeKey] = append(graph.Edges[nodeKey], downstreamKey)
				graph.ReverseEdges[downstreamKey] = append(graph.ReverseEdges[downstreamKey], nodeKey)
			}
		}

		// Process upstreams (for reverse edges)
		for _, upstream := range node.Upstreams {
			upstreamKey := extractNodeKeyFromLink(upstream.ID)
			if upstreamKey != "" {
				graph.ReverseEdges[nodeKey] = append(graph.ReverseEdges[nodeKey], upstreamKey)
				graph.Edges[upstreamKey] = append(graph.Edges[upstreamKey], nodeKey)
			}
		}
	}

	return graph
}

// getDependencyDistance calculates the shortest path distance between two services
// Returns -1 if no path exists, 0 if same service, positive number for hops
func (g *DependencyGraph) getDependencyDistance(service1Key, service2Key string) int {
	service1Key = g.resolveKey(service1Key)
	service2Key = g.resolveKey(service2Key)
	if service1Key == service2Key {
		return 0
	}

	// BFS to find shortest path
	queue := []struct {
		node string
		dist int
	}{{service1Key, 0}}

	visited := make(map[string]bool)
	visited[service1Key] = true

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		// Check downstream neighbors
		for _, neighbor := range g.Edges[current.node] {
			if neighbor == service2Key {
				return current.dist + 1
			}

			if !visited[neighbor] {
				visited[neighbor] = true
				queue = append(queue, struct {
					node string
					dist int
				}{neighbor, current.dist + 1})
			}
		}

		// Also check upstream neighbors (bidirectional search)
		for _, neighbor := range g.ReverseEdges[current.node] {
			if neighbor == service2Key {
				return current.dist + 1
			}

			if !visited[neighbor] {
				visited[neighbor] = true
				queue = append(queue, struct {
					node string
					dist int
				}{neighbor, current.dist + 1})
			}
		}
	}

	return -1 // No path found
}

// dependsOnDistance is how many hops service1 is from service2 following
// dependencies only — a service to what it calls or routes to — or -1 when
// service1 does not depend on service2 within maxHops.
//
// getDependencyDistance searches both directions, so it answers "are these two
// connected", which is what deciding membership needs. It cannot say which of the
// two needs the other, and that is the question a leader election asks.
func (g *DependencyGraph) dependsOnDistance(service1Key, service2Key string, maxHops int) int {
	service1Key = g.resolveKey(service1Key)
	service2Key = g.resolveKey(service2Key)
	if service1Key == service2Key {
		return 0
	}

	type hop struct {
		node string
		dist int
	}
	queue := []hop{{service1Key, 0}}
	visited := map[string]bool{service1Key: true}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		if current.dist >= maxHops {
			continue
		}
		for _, neighbor := range g.Edges[current.node] {
			if neighbor == service2Key {
				return current.dist + 1
			}
			if !visited[neighbor] {
				visited[neighbor] = true
				queue = append(queue, hop{neighbor, current.dist + 1})
			}
		}
	}
	return -1
}

// isUpstream checks if service1 is an upstream dependency of service2
func (g *DependencyGraph) isUpstream(service1Key, service2Key string) bool {
	service1Key = g.resolveKey(service1Key)
	service2Key = g.resolveKey(service2Key)
	if service1Key == service2Key {
		return false
	}

	// Check if service1 is in service2's upstream list
	for _, upstream := range g.ReverseEdges[service2Key] {
		if upstream == service1Key {
			return true
		}
	}

	return false
}

// isDownstream checks if service1 is a downstream dependent of service2
func (g *DependencyGraph) isDownstream(service1Key, service2Key string) bool {
	service1Key = g.resolveKey(service1Key)
	service2Key = g.resolveKey(service2Key)
	if service1Key == service2Key {
		return false
	}

	// Check if service1 is in service2's downstream list
	for _, downstream := range g.Edges[service2Key] {
		if downstream == service1Key {
			return true
		}
	}

	return false
}

// formatNodeKey creates a consistent key format for a service node
func formatNodeKey(namespace, kind, name string) string {
	return fmt.Sprintf("%s:%s:%s", namespace, kind, name)
}

// extractNodeKeyFromLink extracts node key from a service link
func extractNodeKeyFromLink(linkID interface{}) string {
	switch v := linkID.(type) {
	case string:
		// Link is already a string key like "namespace:kind:name"
		return v
	case map[string]interface{}:
		// Link is an object with namespace, kind, name fields
		namespace, _ := v["namespace"].(string)
		kind, _ := v["kind"].(string)
		name, _ := v["name"].(string)
		return formatNodeKey(namespace, kind, name)
	default:
		return ""
	}
}

// parseKnowledgeGraphEvidence builds a DependencyGraph from knowledge_graph evidence.
// KG evidence has nodes (with properties.name, properties.namespace, node_type) and
// edges (with source_node_id, dest_node_id, relationship_type).
func parseKnowledgeGraphEvidence(evidence map[string]interface{}) *DependencyGraph {
	// Two payload shapes exist. The current KG evidence writer puts nodes/edges
	// at the evidence TOP LEVEL; an older shape nested them under "data" (as a
	// map or a JSON string). This parser only knowing the old shape meant every
	// current event failed to parse, which silently killed the correlation
	// engine's cross-service (ServiceMap) scoring — events scored at time-only
	// (0.30) and fell below the 0.50 threshold, the "cross-service path is
	// dead" symptom noted in actions_triage_impact.go.
	var dataMap map[string]interface{}
	switch dataRaw := evidence["data"].(type) {
	case map[string]interface{}:
		dataMap = dataRaw
	case string:
		if err := json.Unmarshal([]byte(dataRaw), &dataMap); err != nil {
			return nil
		}
	}
	if dataMap == nil {
		dataMap = evidence // current shape: nodes/edges at the top level
	}

	nodesRaw, _ := dataMap["nodes"].([]interface{})
	edgesRaw, _ := dataMap["edges"].([]interface{})

	if len(nodesRaw) == 0 {
		return nil
	}

	graph := &DependencyGraph{
		Nodes:        make(map[string]*ServiceNode),
		Edges:        make(map[string][]string),
		ReverseEdges: make(map[string][]string),
	}

	// Map node IDs to node keys for edge resolution
	nodeIDToKey := make(map[string]string)

	// Collect alias registrations so we can sort by node-type priority before
	// applying them. Workload nodes carry the caller/callee CALLS edges from
	// ebpf and traces, so aliases (e.g. the "demo:Deployment:flagd" form used by
	// event collectors) should resolve to the Workload node rather than a
	// same-named K8sService that has no outbound CALLS edges.
	var pending []pendingAlias

	for _, nodeRaw := range nodesRaw {
		node, ok := nodeRaw.(map[string]interface{})
		if !ok {
			continue
		}

		nodeID, _ := node["id"].(string)
		nodeType, _ := node["node_type"].(string)
		properties, _ := node["properties"].(map[string]interface{})
		if properties == nil {
			continue
		}

		name, _ := properties["name"].(string)
		namespace, _ := properties["namespace"].(string)
		if name == "" {
			continue
		}
		// One node stands for every address the VPC flow source could not
		// identify, with flow edges to and from each instance that talked to one.
		// Walking through it made every instance of a VPC two hops from every
		// other, which is not a dependency. No alert is ever about it, so it is
		// left out of the graph; its edges go with it.
		if subtype, _ := properties["subtype"].(string); subtype == unresolvedVPCAddressSubtype {
			continue
		}

		kind := nodeType
		if kind == "" {
			kind = "Service"
		}

		nodeKey := formatNodeKey(namespace, kind, name)
		nodeIDToKey[nodeID] = nodeKey

		graph.Nodes[nodeKey] = &ServiceNode{
			ID: struct {
				Namespace string `json:"namespace"`
				Kind      string `json:"kind"`
				Name      string `json:"name"`
			}{
				Namespace: namespace,
				Kind:      kind,
				Name:      name,
			},
		}

		resourceID, _ := properties["resource_id"].(string)
		arn, _ := properties["arn"].(string)

		pending = append(pending, pendingAlias{
			key:        nodeKey,
			namespace:  namespace,
			kind:       kind,
			name:       name,
			resourceID: resourceID,
			arn:        arn,
			priority:   aliasPriorityFor(kind),
		})
	}

	// Register aliases in priority order so Workload nodes win when the same
	// namespace/name appears as both a Workload and a Service / K8sService.
	sortAliasesByPriority(pending)
	for _, p := range pending {
		graph.registerNodeAliases(p.key, p.namespace, p.kind, p.name)
		graph.registerCloudResourceAliases(p.key, p.kind, p.name, p.resourceID, p.arn)
	}

	// Build edges from KG edges (directional dependency relationships only)
	for _, edgeRaw := range edgesRaw {
		edge, ok := edgeRaw.(map[string]interface{})
		if !ok {
			continue
		}

		relType, _ := edge["relationship_type"].(string)
		if !dependencyRelationshipTypes[relType] {
			continue
		}

		sourceID, _ := edge["source_node_id"].(string)
		destID, _ := edge["dest_node_id"].(string)

		sourceKey := nodeIDToKey[sourceID]
		destKey := nodeIDToKey[destID]

		if sourceKey == "" || destKey == "" {
			continue
		}

		// source CALLS dest → source is upstream of dest
		graph.Edges[sourceKey] = append(graph.Edges[sourceKey], destKey)
		graph.ReverseEdges[destKey] = append(graph.ReverseEdges[destKey], sourceKey)

		// Capture which sources asserted this edge so correlation can apply
		// per-source weights. Two payload shapes are supported: the
		// post-V742 first-class fields (source / contributing_sources) and
		// the legacy properties-based fields populated before this
		// migration. Until KG evidence consistently carries either, the
		// resulting contributor map may be empty for older evidence — in
		// that case dependencyHopWeight falls back to 1.0 (no behavior
		// change).
		graph.recordEdgeContributors(sourceKey, destKey, extractEdgeContributors(edge))
	}

	return graph
}

// extractEdgeContributors pulls the source-list from a KG edge payload.
// Priority order:
//  1. edge.contributing_sources (jsonb array of {source, last_seen_at})
//  2. edge.properties.contributing_sources (legacy string array)
//  3. edge.source / edge.properties.created_by_flow_source (single value)
//
// Returning the union avoids penalizing manual edges that any observed
// source also corroborates.
func extractEdgeContributors(edge map[string]interface{}) []string {
	sources := make([]string, 0, 4)
	addUnique := func(name string) {
		if name == "" {
			return
		}
		for _, existing := range sources {
			if existing == name {
				return
			}
		}
		sources = append(sources, name)
	}

	// First-class field (post-migration V742).
	if rawArr, ok := edge["contributing_sources"].([]interface{}); ok {
		for _, item := range rawArr {
			if obj, ok := item.(map[string]interface{}); ok {
				if s, _ := obj["source"].(string); s != "" {
					addUnique(s)
				}
			} else if s, ok := item.(string); ok {
				addUnique(s)
			}
		}
	}

	// Legacy properties slot.
	if props, ok := edge["properties"].(map[string]interface{}); ok {
		if rawArr, ok := props["contributing_sources"].([]interface{}); ok {
			for _, item := range rawArr {
				if s, ok := item.(string); ok {
					addUnique(s)
				}
			}
		}
		if v, _ := props["created_by_flow_source"].(string); v != "" {
			addUnique(v)
		}
	}

	// First-class single-source field.
	if v, _ := edge["source"].(string); v != "" {
		addUnique(v)
	}

	return sources
}

// getServiceKeyFromEvent returns the service key for correlation matching.
// It prefers the pre-computed service_key from the DB (populated by collectors for
// K8s workloads, AWS ARNs, GCP resource paths, Azure resource IDs, etc.).
// Falls back to constructing a key from K8s subject fields when service_key is empty.
//
// All non-nil checks on optional subject fields are paired with an empty-string check:
// sqlx scans an empty TEXT column into a non-nil *string pointing at "", so a bare
// `!= nil` check would accept the empty string and either overwrite a default
// ("Deployment" → "") or short-circuit the SubjectOwner→SubjectName fallback to
// return "". In production this happened on every pagerduty webhook (subject_owner
// and subject_owner_kind both empty strings), blocking ServiceMap correlation for
// pagerduty-sourced events.
func getServiceKeyFromEvent(event *models.Event) string {
	// Use the DB service_key if available — this is the general-purpose resource identifier
	// set by collectors across all sources (K8s, AWS, GCP, Azure, CloudFoundry, etc.)
	if event.ServiceKey != nil && *event.ServiceKey != "" {
		return *event.ServiceKey
	}

	// Fallback: construct from K8s subject fields (for sources that don't set service_key)
	namespace := ""
	if event.SubjectNamespace != nil && *event.SubjectNamespace != "" {
		namespace = *event.SubjectNamespace
	}

	kind := "Deployment" // Default
	if event.SubjectOwnerKind != nil && *event.SubjectOwnerKind != "" {
		kind = *event.SubjectOwnerKind
	}

	name := ""
	if event.SubjectOwner != nil && *event.SubjectOwner != "" {
		name = *event.SubjectOwner
	} else if event.SubjectName != nil && *event.SubjectName != "" {
		name = *event.SubjectName
	}

	if name == "" {
		return ""
	}

	return formatNodeKey(namespace, kind, name)
}

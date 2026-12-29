package flow_sources

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"nudgebee/services/internal/database"
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/relay"
	"nudgebee/services/security"
	"slices"
	"strconv"
	"strings"
	"time"
)

func init() {
	// Register the eBPF flow source factory in the global registry
	RegisterFlowSourceFactory(
		"ebpf",
		func(logger *slog.Logger) (core.FlowSourceInterface, error) {
			return NewEbpfFlowSource(logger), nil
		},
		"eBPF-based service map flow source that fetches network flow data from relay server",
		string(core.FlowSourceCategoryTracing),
	)
}

// EbpfFlowSource creates flow relationships from eBPF service map data
// It fetches service-to-service network flow data from the relay server and creates
// both nodes (for external services and missing entities) and edges in the knowledge graph
// NOTE: External service enrichment is done centrally in core/service.go after all flow sources complete
type EbpfFlowSource struct {
	*BaseFlowSource
	IgnoreIPAddresses bool // If true, skip nodes whose name is a raw IP address (default: true)
}

// NewEbpfFlowSource creates a new eBPF flow source
func NewEbpfFlowSource(logger *slog.Logger) *EbpfFlowSource {
	base := NewBaseFlowSource(
		"ebpf",
		core.FlowSourceCategoryTracing,
		true,
		logger,
	)

	return &EbpfFlowSource{
		BaseFlowSource:    base,
		IgnoreIPAddresses: true,
	}
}

// isIPAddress returns true if the given name is a raw IP address (or IP:port).
// When IgnoreIPAddresses is false this always returns false.
func (s *EbpfFlowSource) isIPAddress(name string) bool {
	if !s.IgnoreIPAddresses || name == "" {
		return false
	}
	host := name
	if h, _, err := net.SplitHostPort(name); err == nil {
		host = h
	}
	return net.ParseIP(host) != nil
}

// isIgnoredKind returns true for K8s resource kinds that should be skipped entirely.
// These are ephemeral or intermediate controller resources that are already represented
// by higher-level workload nodes (Deployment, StatefulSet, DaemonSet).
func (s *EbpfFlowSource) isIgnoredKind(kind string) bool {
	return strings.EqualFold(kind, "pod") ||
		strings.EqualFold(kind, "replicaset") ||
		strings.EqualFold(kind, "staticpods")
}

// isK8sAuthoritativeType reports whether the node type is one for which
// k8s_source is the single source of truth. eBPF observations of these types
// must match an existing k8s_source node; if no match is found the edge is
// dropped rather than creating a stand-alone eBPF-source node. Otherwise
// observation residue (terminated nodes, pod names mislabelled as kind="node"
// by the agent, etc.) leaks into the topology as orphans that no infra sync
// can clean up.
//
// This set is UNCONDITIONAL. Workload/Job/CronJob are refused too, but only
// for accounts that actually have an inventory — see inventoryOwnedWorkloadTypes
// and flowMayCreate, which callers use instead of calling this directly.
func isK8sAuthoritativeType(t core.NodeType) bool {
	switch t {
	case core.NodeTypeNode,
		core.NodeTypeNamespace,
		core.NodeTypeCluster:
		return true
	}
	return false
}

// flowProducedInfraTypes are infra-authoritative types that a flow source is
// nonetheless the legitimate producer of, so isK8sAuthoritativeType must NOT
// gate them.
//
// The two concepts are easy to conflate and #41619's first fix attempt did:
// core.InfraAuthoritativeNodeTypes answers "may the sync-version sweep retire
// a row of this type?" (lifecycle), while this gate answers "is a static
// source the only thing allowed to create one?" (existence). They usually
// agree. CustomResource is where they part company: k8s_source emits only
// Karpenter CRDs, so the long-lived operator CRDs in ebpfKindMap
// (Elasticsearch, Kibana, OpenTelemetryCollector, AutoscalingRunnerSet, …)
// have no producer but the flow sources — every CustomResource node in the
// graph is flow-created. Gating it would delete all of them and undo the
// deliberate change that gave those kinds nodes instead of letting them fall
// through to Service. They stay sweepable, which is the correct lifecycle: a
// successful flow source that stops reporting one retires it.
//
// TestK8sAuthoritativeGateClassifiesEverySynthesisableInfraType requires every
// reachable infra-authoritative type to be in exactly one of this map or the
// gate, so a new kind forces that decision rather than defaulting to "may be
// created and may never be retired".
var flowProducedInfraTypes = map[core.NodeType]bool{
	core.NodeTypeCRD: true,
}

// recordK8sInventoryMiss records an observation of a workload-shaped
// k8s-authoritative type that matched no k8s_source node, so the signal is
// not lost when the edge is dropped. Without it the two situations the gate
// collapses — a workload genuinely deleted from the cluster, and one still
// serving traffic that the k8s collector failed to report — would be
// indistinguishable and invisible.
//
// Scoped to Workload/Job/CronJob on purpose. Node/Namespace/Cluster keep
// their existing silent drop: a pod name the agent mislabelled as
// kind="node" is unbounded in cardinality and means nothing to the
// inventory, so recording it would fill the review table with the same
// residue the gate exists to refuse. Workload names are bounded — the
// caller has already collapsed pod replicas via getWorkloadName.
//
// Recorded at most once per object per account per build. `seen` is the
// caller's per-account dedupe set (nil disables deduplication). This matters:
// the creation paths are called from inside the per-link loops, so a deleted
// workload that 50 services still call is refused 50 times in one build, and
// without the set that is 50 synchronous round-trips all colliding onto the
// same review row — inside a build that already holds the tenant's lock. Once
// per object per build is also what keeps occurrence_count meaningful as "how
// many rebuilds still saw this", matching the traces near-miss flush.
//
// Fire-and-forget by construction, per core.RecordUncertainClassification's
// contract: short timeout off context.Background(), never the build's
// request context, and no error returned to the caller.
func recordK8sInventoryMiss(
	logger *slog.Logger,
	seen map[string]bool,
	observer, tenantID string,
	nodeType core.NodeType,
	kind, name, namespace, cluster string,
) {
	switch nodeType {
	case core.NodeTypeWorkload, core.NodeTypeJob, core.NodeTypeCronJob:
	default:
		return
	}
	if tenantID == "" || name == "" {
		return
	}
	if seen != nil {
		key := string(nodeType) + "/" + namespace + "/" + name
		if seen[key] {
			return
		}
		seen[key] = true
	}
	dbManager, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		logger.Warn("skipping k8s-inventory-miss record: no db manager", "error", err)
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	core.RecordUncertainClassification(ctx, dbManager, core.UncertainClassificationCandidate{
		TenantID:           tenantID,
		Source:             observer,
		ClassificationKind: "node_match",
		CandidateType:      string(nodeType),
		CandidateName:      name,
		CandidateNamespace: namespace,
		CandidateCluster:   cluster,
		ReasonCode:         "k8s_inventory_no_active_row",
		ReasonDescription:  "observed traffic for a K8s workload the inventory has no active row for; edge dropped rather than creating a node no sweep can retire",
		Evidence: map[string]interface{}{
			"observed_kind": kind,
			"node_type":     string(nodeType),
		},
	})
}

// Validate validates the eBPF flow source configuration
func (s *EbpfFlowSource) Validate() error {
	if err := s.BaseFlowSource.Validate(); err != nil {
		return err
	}

	// No additional validation needed for eBPF
	return nil
}

// BuildFlowRelationships builds flow relationships from eBPF service map data
func (s *EbpfFlowSource) BuildFlowRelationships(
	reqCtx *security.RequestContext,
	req *core.FlowSourceBuildRequest,
) ([]*core.DbEdge, []*core.DbNode, error) {
	ctx := reqCtx.GetContext()
	startTime := TimeNow()
	defer s.TrackBuildTime(startTime)

	s.logger.Info("building flow relationships from eBPF",
		"source", s.GetName(),
		"tenant_id", req.TenantID,
		"existing_nodes", len(req.ExistingNodes))

	// Initialize node matcher
	s.InitializeNodeMatcher(req.ExistingNodes)

	edges := make([]*core.DbEdge, 0)
	nodes := make([]*core.DbNode, 0)
	externalServiceNodesByAccount := make(map[string]map[string]*core.DbNode) // Track external services by account_id

	// Build the ClusterIP resolver once per build (not per account). req.ExistingNodes
	// is constant across the per-account loop below, so rebuilding inside processK8sAccount
	// would be wasted work.
	ipResolver := NewK8sServiceIPResolver(req.ExistingNodes)

	// Build the Node-IP resolver once per build for the same reason. Unlike
	// PodIPResolver (which queries kube_pod_info per-account), Node nodes are
	// already in req.ExistingNodes via K8sSource — no relay call needed.
	nodeIPResolver := NewK8sNodeIPResolver(req.ExistingNodes)

	k8sAccounts, err := core.GetK8sAccountsForTenant(req.TenantID, req.CloudAccountIDs)
	if err != nil {
		s.IncrementErrorCount()
		return nil, nil, fmt.Errorf("failed to get K8s accounts: %w", err)
	}

	if len(k8sAccounts) == 0 {
		s.logger.Info("no K8s accounts with connected agents found", "tenant_id", req.TenantID)
		return edges, nodes, nil
	}

	s.logger.Info("found K8s accounts with connected agents",
		"count", len(k8sAccounts),
		"tenant_id", req.TenantID)

	// Process each K8s account
	for _, account := range k8sAccounts {
		s.logger.Info("processing K8s account for eBPF flow source",
			"cloud_account_id", account.CloudAccountID,
			"tenant", account.Tenant)

		// Initialize external service map for this account if it doesn't exist
		if _, exists := externalServiceNodesByAccount[account.CloudAccountID]; !exists {
			externalServiceNodesByAccount[account.CloudAccountID] = make(map[string]*core.DbNode)
		}

		accountEdges, accountNewNodes, accountExternalNodes, err := s.processK8sAccount(ctx, reqCtx, req, account, externalServiceNodesByAccount[account.CloudAccountID], ipResolver, nodeIPResolver)
		if err != nil {
			s.logger.Error("failed to process K8s account",
				"cloud_account_id", account.CloudAccountID,
				"error", err)
			s.IncrementErrorCount()
			continue
		}

		edges = append(edges, accountEdges...)
		// Add new nodes created for unmatched K8s services/workloads
		nodes = append(nodes, accountNewNodes...)
		// Merge external service nodes for this account
		for key, node := range accountExternalNodes {
			nodes = append(nodes, node)
			externalServiceNodesByAccount[account.CloudAccountID][key] = node
		}
	}

	// Count external services for logging
	// after ALL flow sources have been executed, allowing cross-source node matching
	totalExternalServices := 0
	for _, accountExternalServices := range externalServiceNodesByAccount {
		totalExternalServices += len(accountExternalServices)
	}

	if totalExternalServices > 0 {
		s.logger.Info("external services will be enriched centrally after all flow sources complete",
			"total_external_services_count", totalExternalServices,
			"accounts_with_external_services", len(externalServiceNodesByAccount))
	}

	s.LogMetrics()

	s.logger.Info("completed building flow relationships from eBPF",
		"total_edges_created", len(edges),
		"k8s_accounts_processed", len(k8sAccounts),
		"external_services_enriched", totalExternalServices,
		"accounts_with_external_services", len(externalServiceNodesByAccount))

	return edges, nodes, nil
}

// enrichNodeWithLanguage adds language information to a node from application Type data
// This enriches matched nodes that may not have language information
func (s *EbpfFlowSource) enrichNodeWithLanguage(node *core.DbNode, app *core.ServiceApplication) {
	if node == nil || app == nil || len(app.Type) == 0 {
		return
	}

	// Check if node already has language, if not add it
	if _, hasLanguage := node.Properties["language"]; !hasLanguage {
		if language := core.GetPrimaryLanguage(app.Type); language != "" {
			node.Properties["language"] = language
		}
	}
}

// processK8sAccount processes a single K8s account and returns edges, new nodes, and external service nodes.
// ipResolver and nodeIPResolver are both built once per BuildFlowRelationships
// invocation (they read req.ExistingNodes which is account-invariant) and
// shared across accounts. The pod-IP resolver, by contrast, is built per
// account because it queries kube_pod_info via the per-account Prometheus relay.
func (s *EbpfFlowSource) processK8sAccount(
	ctx context.Context,
	reqCtx *security.RequestContext,
	req *core.FlowSourceBuildRequest,
	account core.K8sAccount,
	globalExternalServiceNodes map[string]*core.DbNode,
	ipResolver *K8sServiceIPResolver,
	nodeIPResolver *K8sNodeIPResolver,
) ([]*core.DbEdge, []*core.DbNode, map[string]*core.DbNode, error) {
	edges := make([]*core.DbEdge, 0)
	newNodes := make([]*core.DbNode, 0)
	externalServiceNodes := make(map[string]*core.DbNode)
	// Agent-reported kinds refused by ebpfKindMap, counted for one summary
	// line at the end of the account (see createNodeForApplication).
	// Resolved once per account: whether k8s_source owns which workloads exist
	// here, plus the per-account counters the creation paths report through.
	cc := newK8sCreationContext(s.logger, account.CloudAccountID)

	// Extract account ID for use throughout the function
	K8sAccountID := account.CloudAccountID

	s.logger.Info("fetching service map from relay server",
		"cloud_account_id", K8sAccountID,
		"tenant_id", req.TenantID)

	// Execute relay request to get service map
	relayRequest := relay.RelayExecuteRequest{
		NoSinks: false,
		Cache:   false,
		Body: relay.ActionExecuteBody{
			AccountID:    K8sAccountID,
			ActionName:   relay.ServiceMapActionName,
			ActionParams: map[string]any{
				// Add any additional params here if needed
			},
		},
	}

	// Execute the relay request
	relayResponse, err := relay.Execute(relayRequest)
	if err != nil {
		s.IncrementErrorCount()
		return nil, nil, nil, fmt.Errorf("failed to execute relay request for service map: %w", err)
	}

	// Parse the service map from relay response
	serviceMap, err := s.parseServiceMapFromRelay(relayResponse)
	if err != nil {
		s.IncrementErrorCount()
		return nil, nil, nil, fmt.Errorf("failed to parse service map from relay response: %w", err)
	}

	if serviceMap == nil {
		s.logger.Warn("service map is nil, no data found")
		return edges, newNodes, externalServiceNodes, nil
	}

	s.logger.Info("fetched service map from eBPF",
		"cloud_account_id", K8sAccountID,
		"applications_count", len(serviceMap.Applications),
		"generated_at", serviceMap.GeneratedAt.Format(time.RFC3339))

	// ipResolver is built once per BuildFlowRelationships invocation and
	// passed in — used by the `:ExternalService:<ip>` bypass branch below
	// to short-circuit raw-IP destinations into K8sService CALLS edges.
	//
	// podIPResolver is the pod-IP counterpart: built per-account because
	// kube_pod_info comes from the per-account Prometheus relay. Same bypass
	// branch consults it after ResolveIPToK8sService misses, so traffic to a
	// raw pod IP (e.g. a headless-service backend like rabbitmq-0) becomes a
	// CALLS edge to the owning Workload instead of an orphan ExternalService.
	podIPResolver := NewPodIPResolver(reqCtx, K8sAccountID, req.ExistingNodes, s.logger)

	// Track unmatched services for analysis
	unmatchedSources := make(map[string]int)
	unmatchedDestinations := make(map[string]int)

	// Index applications by ID for O(1) lookups in the edge-processing loops below.
	// Without this, findApplicationByID scans the full slice per edge — O(N*E) total.
	appByID := make(map[core.ServiceApplicationId]*core.ServiceApplication, len(serviceMap.Applications))
	for i := range serviceMap.Applications {
		id := serviceMap.Applications[i].Id
		if _, exists := appByID[id]; !exists {
			appByID[id] = &serviceMap.Applications[i]
		}
	}

	// Process each application and its connections
	for i := range serviceMap.Applications {
		app := &serviceMap.Applications[i]

		// Skip ephemeral/intermediate K8s resource kinds (pods, ReplicaSets, StaticPods)
		if s.isIgnoredKind(app.Id.Kind) {
			continue
		}
		// Skip apps whose name is a raw IP address
		if s.isIPAddress(app.Id.Name) {
			continue
		}
		// Skip the eBPF source's "catch-all external" bucket: an application
		// with empty Name and many Instances whose actual endpoints live in
		// labels rather than separate ServiceApplications. As a single node
		// it has no topology signal (every workload with any external traffic
		// gets one bogus edge to it pointing at a bag of 1k+ IPs), so dropping
		// it removes graph noise without losing usable information. Per-IP
		// resolution still happens via the :ExternalService:<ip> bypass branch
		// downstream.
		if app.Id.Name == "" {
			continue
		}

		// Try to match the source application to an existing node
		sourceNode, sourceErr := s.matchApplicationToNode(app, K8sAccountID)
		if sourceErr != nil {
			// Create new node for unmatched source
			sourceName := s.getApplicationName(app)
			s.logger.Debug("source service not found in knowledge graph, creating new node",
				"service", sourceName,
				"kind", app.Id.Kind,
				"namespace", app.Id.Namespace)

			sourceNode = s.createNodeForApplication(app, req.TenantID, account, cc)
			if sourceNode == nil {
				// k8s-authoritative type with no match — skip this application
				// entirely so we don't emit edges to/from a phantom node.
				continue
			}
			newNodes = append(newNodes, sourceNode)
			unmatchedSources[sourceName]++
			s.logger.Debug("created NEW node for unmatched application",
				"node_id", sourceNode.ID,
				"node_unique_key", sourceNode.UniqueKey,
				"app_name", sourceName)
		} else {
			// Enrich matched node with language information from eBPF data
			s.enrichNodeWithLanguage(sourceNode, app)
			s.logger.Debug("MATCHED existing node for application",
				"node_id", sourceNode.ID,
				"node_unique_key", sourceNode.UniqueKey,
				"app_name", s.getApplicationName(app))
		}

		// Process downstream connections (services calling this service —
		// each downstream entry is a caller/dependent, app is the callee).
		for j := range app.Downstreams {
			downstream := &app.Downstreams[j]

			// Find the destination application (O(1) indexed lookup)
			destApp := appByID[downstream.Id]
			var downstreamNode *core.DbNode
			var destErr error

			if destApp != nil {
				// Skip ephemeral/intermediate K8s resource kinds, raw IP names,
				// and the empty-name catch-all aggregate (see outer-loop skip).
				if s.isIgnoredKind(destApp.Id.Kind) || s.isIPAddress(destApp.Id.Name) || destApp.Id.Name == "" {
					continue
				}
				// Try to match destination application to existing node
				downstreamNode, destErr = s.matchApplicationToNode(destApp, K8sAccountID)
				if destErr != nil {
					// Create new node for unmatched destination
					destName := s.getApplicationName(destApp)
					s.logger.Debug("destination service not found in knowledge graph, creating new node",
						"service", destName,
						"kind", destApp.Id.Kind,
						"namespace", destApp.Id.Namespace)

					downstreamNode = s.createNodeForApplication(destApp, req.TenantID, account, cc)
					if downstreamNode == nil {
						// k8s-authoritative type with no match — drop this edge.
						continue
					}
					newNodes = append(newNodes, downstreamNode)
					unmatchedDestinations[destName]++
				} else {
					// Enrich matched node with language information from eBPF data
					s.enrichNodeWithLanguage(downstreamNode, destApp)
				}
			} else {
				// Destination not found in service map — try to match/create by ID.
				// Skip ephemeral kinds, raw IP addresses, and the empty-name
				// catch-all aggregate (see outer-loop skip).
				if s.isIgnoredKind(downstream.Id.Kind) || s.isIPAddress(downstream.Id.Name) || downstream.Id.Name == "" {
					continue
				}
				var matchErr error
				downstreamNode, matchErr = s.matchByApplicationID(downstream.Id, K8sAccountID)
				if matchErr != nil {
					downstreamNode = s.createNodeForApplicationID(downstream.Id, req.TenantID, account, cc)
					if downstreamNode == nil {
						// k8s-authoritative type with no match — drop this edge.
						continue
					}
					newNodes = append(newNodes, downstreamNode)
				}
				if downstream.Id.Name != "" {
					unmatchedDestinations[downstream.Id.Name]++
					// Only track ExternalService nodes for external enrichment
					if downstreamNode.NodeType == core.NodeTypeExternalService {
						externalServiceNodes[downstream.Id.Name] = downstreamNode
					}
				}
			}

			// Create edge with eBPF metadata
			properties := s.buildEdgeProperties(downstream, app, destApp)

			edge := s.CreateEdge(
				downstreamNode,
				sourceNode,
				core.RelationshipCalls,
				properties,
				req.TenantID,
				K8sAccountID,
			)

			if edge != nil {
				edges = append(edges, edge)
			}
		}

		// Process upstream connections (calls from this service to others —
		// each upstream entry is a dependency/callee, app is the caller).
		for k := range app.Upstreams {
			skipNodeSearch := false
			upstream := &app.Upstreams[k]

			// Parse upstream ID (string format like "namespace:kind:name")
			upstreamID := s.parseUpstreamID(upstream.Id)
			var upstreamNode *core.DbNode
			// Provenance for the edge below when we resolve an IP-named
			// ExternalService directly to a K8s node (Service ClusterIP or
			// owning Workload via pod IP).
			var resolvedFromIP, resolvedReason, resolutionSource string
			var resolvedOK bool
			if strings.Contains(upstream.Id, ":ExternalService:") {
				upstreamID = &core.ServiceApplicationId{
					Name:      strings.TrimPrefix(upstream.Id, ":ExternalService:"),
					Kind:      "ExternalService",
					Namespace: "",
				}
				// Source-level short-circuit: if the bypass branch's name is a
				// raw IP, try to resolve it to an existing K8s node before
				// falling back to an orphan ExternalService.
				//
				// Two ordered attempts:
				//   1. K8sServiceIPResolver — matches K8s Service ClusterIPs
				//   2. PodIPResolver — matches pod IPs to their owning Workload
				//      (covers headless services, direct pod-IP traffic, etc.)
				//
				// Caller cluster is unknown here (the bypass branch has no
				// source-node cluster context) — pass "" and rely on the
				// resolvers' global-unique fallback. K8sAccountID still scopes
				// that fallback to this account, which is the only guard left
				// once the cluster is unknown.
				upstreamNode, resolvedFromIP, resolvedReason, resolutionSource, resolvedOK =
					resolveIPNamedExternalService(upstreamID.Name, K8sAccountID, "", ipResolver, podIPResolver, nodeIPResolver)
				switch {
				case resolvedOK:
					skipNodeSearch = true
				case IsSpecialIPName(upstreamID.Name):
					// Loopback / link-local / metadata IPs carry no topology signal.
					// Drop the edge entirely instead of creating an orphan
					// ExternalService that bloats "what does this workload call?".
					continue
				default:
					// Bare pod hostname (e.g. a StatefulSet ordinal like
					// "redis-master-0") -> its owning Workload, scoped to the
					// calling app's namespace, before falling back to an orphan
					// ExternalService. A namespace miss is fail-safe:
					// ResolvePodName returns false and we create the external
					// node as before (never a wrong-namespace merge).
					if node, ok := podIPResolver.ResolvePodName(stringProp(sourceNode, "namespace"), upstreamID.Name); ok {
						upstreamNode = node
						skipNodeSearch = true
						break
					}
					upstreamNode = s.createExternalServiceNode(*upstreamID, req.TenantID, account)
					if upstreamNode == nil {
						// Empty name, raw IP, or pod-like name — drop the edge so
						// we don't materialise a node whose existence implies a
						// real external destination.
						continue
					}
					newNodes = append(newNodes, upstreamNode)
					externalServiceNodes[upstreamID.Name] = upstreamNode // Track for enrichment
					unmatchedSources[upstreamID.Name]++
					skipNodeSearch = true
				}
			}
			if upstreamID == nil {
				s.logger.Debug("failed to parse upstream ID",
					"upstream_id", upstream.Id)
				continue
			}

			// Find the upstream application (O(1) indexed lookup)
			upstreamApp := appByID[*upstreamID]

			if upstreamApp != nil && !skipNodeSearch {
				// Skip ephemeral kinds, raw IP names, and the empty-name
				// catch-all aggregate (see outer-loop skip).
				if s.isIgnoredKind(upstreamApp.Id.Kind) || s.isIPAddress(upstreamApp.Id.Name) || upstreamApp.Id.Name == "" {
					continue
				}
				// Try to match upstream application to existing node
				var upstreamErr error
				upstreamNode, upstreamErr = s.matchApplicationToNode(upstreamApp, K8sAccountID)
				if upstreamErr != nil {
					// Create new node for unmatched upstream
					upstreamName := s.getApplicationName(upstreamApp)
					s.logger.Debug("upstream service not found in knowledge graph, creating new node",
						"service", upstreamName,
						"kind", upstreamApp.Id.Kind,
						"namespace", upstreamApp.Id.Namespace)

					upstreamNode = s.createNodeForApplication(upstreamApp, req.TenantID, account, cc)
					if upstreamNode == nil {
						// k8s-authoritative type with no match — drop this edge.
						continue
					}
					newNodes = append(newNodes, upstreamNode)
					unmatchedSources[upstreamName]++
				} else {
					// Enrich matched node with language information from eBPF data
					s.enrichNodeWithLanguage(upstreamNode, upstreamApp)
				}
			} else if !skipNodeSearch {
				// Upstream not found in service map — try to match/create by ID.
				// Skip ephemeral kinds, raw IP names, and the empty-name
				// catch-all aggregate (see outer-loop skip).
				if s.isIgnoredKind(upstreamID.Kind) || s.isIPAddress(upstreamID.Name) || upstreamID.Name == "" {
					continue
				}
				var matchErr error
				upstreamNode, matchErr = s.matchByApplicationID(*upstreamID, K8sAccountID)
				if matchErr != nil {
					upstreamNode = s.createNodeForApplicationID(*upstreamID, req.TenantID, account, cc)
					if upstreamNode == nil {
						// k8s-authoritative type with no match — drop this edge.
						continue
					}
					newNodes = append(newNodes, upstreamNode)
				}
				if upstreamID.Name != "" {
					unmatchedSources[upstreamID.Name]++
					// Only track ExternalService nodes for external enrichment
					if upstreamNode.NodeType == core.NodeTypeExternalService {
						externalServiceNodes[upstreamID.Name] = upstreamNode
					}
				}
			}

			// Create edge from upstream to current app
			properties := s.buildUpstreamEdgeProperties(upstream, upstreamApp, app)
			if resolvedOK {
				properties["resolved_from_ip"] = resolvedFromIP
				properties["resolution_source"] = resolutionSource
				properties["resolution_reason"] = resolvedReason
			}

			edge := s.CreateEdge(
				sourceNode,
				upstreamNode,
				core.RelationshipCalls,
				properties,
				req.TenantID,
				K8sAccountID,
			)

			if edge != nil {
				edges = append(edges, edge)
			}
		}
	}

	// Log unmatched services for analysis
	if len(unmatchedSources) > 0 || len(unmatchedDestinations) > 0 {
		s.logger.Info("created new nodes for unmatched services in eBPF",
			"cloud_account_id", K8sAccountID,
			"new_nodes_count", len(newNodes),
			"unmatched_sources_count", len(unmatchedSources),
			"unmatched_destinations_count", len(unmatchedDestinations))
	}

	// One line per account naming every kind we refused and how many
	// observations it covered. This is the only signal that a long-lived kind
	// is missing from ebpfKindMap, so it is WARN rather than Info — a real
	// operator CRD showing up here means its topology is being dropped.
	if len(cc.skippedKinds) > 0 {
		s.logger.Warn("eBPF: skipped node creation for kinds not in ebpfKindMap",
			"cloud_account_id", K8sAccountID,
			"kinds", cc.skippedKinds)
	}

	return edges, newNodes, externalServiceNodes, nil
}

// validateServiceApplicationsJSON validates the JSON structure before unmarshaling,
// converting any string-valued numeric fields (e.g. Latency sent as "123.4") to actual
// numbers. It returns the corrected JSON bytes so callers use the fixed data for
// the final unmarshal instead of the original bytes.
func (s *EbpfFlowSource) validateServiceApplicationsJSON(dataBytes []byte) ([]byte, error) {
	var rawData []map[string]interface{}
	if err := json.Unmarshal(dataBytes, &rawData); err != nil {
		return nil, fmt.Errorf("failed to parse JSON for validation: %w", err)
	}

	numericFields := []string{"Weight", "Latency", "RequestCount", "FailureCount", "BytesSent", "BytesReceived"}

	for appIdx, app := range rawData {
		if err := s.validateLinkArray(app, "Upstreams", appIdx, numericFields); err != nil {
			return nil, err
		}
		if err := s.validateLinkArray(app, "Downstreams", appIdx, numericFields); err != nil {
			return nil, err
		}
	}

	// Re-marshal the corrected data so the caller gets type-fixed bytes.
	corrected, err := json.Marshal(rawData)
	if err != nil {
		return nil, fmt.Errorf("failed to re-marshal corrected service map: %w", err)
	}
	return corrected, nil
}

// validateLinkArray validates numeric fields in Upstreams or Downstreams arrays
func (s *EbpfFlowSource) validateLinkArray(app map[string]interface{}, arrayName string, appIdx int, numericFields []string) error {
	links, ok := app[arrayName].([]interface{})
	if !ok {
		return nil
	}

	for linkIdx, link := range links {
		linkMap, ok := link.(map[string]interface{})
		if !ok {
			continue
		}

		if err := s.validateNumericFields(linkMap, numericFields, appIdx, linkIdx, arrayName); err != nil {
			return err
		}
	}

	return nil
}

// validateNumericFields checks that numeric fields are not strings
func (s *EbpfFlowSource) validateNumericFields(data map[string]interface{}, fields []string, appIdx, linkIdx int, arrayName string) error {
	for _, field := range fields {
		value, exists := data[field]
		if !exists || value == nil {
			continue
		}

		if strVal, isString := value.(string); isString {
			// Try to convert the string to a float64
			// usage: import "strconv"
			if numVal, err := strconv.ParseFloat(strVal, 64); err == nil {
				// SUCCESS: Update the map with the numeric value
				data[field] = numVal
			} else {
				// FAILURE: The string was not a valid number, return the error
				return fmt.Errorf("application[%d].%s[%d].%s has string value '%s' which could not be converted to numeric",
					appIdx, arrayName, linkIdx, field, strVal)
			}
		}
	}
	return nil
}

// parseServiceMapFromRelay parses the service map from the relay response
func (s *EbpfFlowSource) parseServiceMapFromRelay(relayResponse map[string]any) (*core.EBPFServiceMap, error) {
	// Extract data field
	dataAny, ok := relayResponse["data"]
	if !ok {
		return nil, fmt.Errorf("relay response missing 'data' field")
	}

	dataMap, ok := dataAny.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("relay response 'data' is not a map")
	}

	// Check success field
	if success, ok := dataMap["success"].(bool); ok && !success {
		return nil, fmt.Errorf("relay request was not successful")
	}

	// Extract data array
	dataArrayAny, ok := dataMap["data"]
	if !ok {
		// Agent-side failures never trip the `success` check above: the Go
		// k8s-agent answers an unregistered action, a handler error, a task
		// timeout or an auth reject with
		// {"status_code": N, "data": {"error": "..."}} (pkg/dispatch/dispatch.go),
		// a map carrying neither `success` nor `data`. Repeating the agent's own
		// message here is the difference between "action not registered:
		// service_map" (PROMETHEUS_URL unset on that cluster, so the agent never
		// registers the handler) and an opaque "missing 'data.data'" that tells
		// the reader nothing without pulling the agent's logs.
		statusCode := "unknown"
		if sc := relayResponse["status_code"]; sc != nil {
			statusCode = fmt.Sprintf("%v", sc)
		}
		if agentErr, isStr := dataMap["error"].(string); isStr {
			return nil, fmt.Errorf("relay agent returned an error (status_code %s): %s", statusCode, agentErr)
		}
		return nil, fmt.Errorf("relay response missing 'data.data' field (status_code %s, 'data' keys: %v)",
			statusCode, slices.Sorted(maps.Keys(dataMap)))
	}

	// Marshal and unmarshal to convert to ServiceApplication slice
	dataBytes, err := json.Marshal(dataArrayAny)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal service map data: %w", err)
	}

	// Pre-validate JSON structure and fix string-typed numeric fields.
	correctedBytes, err := s.validateServiceApplicationsJSON(dataBytes)
	if err != nil {
		s.logger.Error("JSON validation failed before unmarshal",
			"error", err,
			"data_preview", string(dataBytes[:min(len(dataBytes), 500)]))
		return nil, fmt.Errorf("invalid service applications JSON structure: %w", err)
	}

	var applications []core.ServiceApplication
	if err := json.Unmarshal(correctedBytes, &applications); err != nil {
		// Enhanced error reporting for unmarshal failures
		if typeErr, ok := err.(*json.UnmarshalTypeError); ok {
			s.logger.Error("type mismatch during unmarshal",
				"field", typeErr.Field,
				"expected_type", typeErr.Type.String(),
				"actual_value", typeErr.Value,
				"offset", typeErr.Offset)
			return nil, fmt.Errorf("type mismatch in field '%s': expected %s but got %s at offset %d",
				typeErr.Field, typeErr.Type.String(), typeErr.Value, typeErr.Offset)
		}
		return nil, fmt.Errorf("failed to unmarshal service applications: %w", err)
	}

	serviceMap := &core.EBPFServiceMap{
		Applications: applications,
		GeneratedAt:  time.Now(),
	}

	return serviceMap, nil
}

// getApplicationName returns a readable name for the application
// If the application is a Pod or the name looks like a pod name, it extracts the workload name
func (s *EbpfFlowSource) getApplicationName(app *core.ServiceApplication) string {
	if app.Id.Name != "" {
		// If the kind is Pod or the name looks like a pod name, extract the workload name
		if app.Id.Kind == "Pod" || isPodName(app.Id.Name) {
			_, workloadName := core.ExtractPodOwner(app.Id.Name)
			return workloadName
		}
		return app.Id.Name
	}
	return fmt.Sprintf("%s/%s", app.Id.Namespace, app.Id.Kind)
}

// isPodName checks if a name looks like a Kubernetes pod name
// This is used ONLY when Kind is not "Pod" to detect pod names by pattern.
//
// Detects these patterns:
//   - Deployment: {name}-{8-10 char hash}-{5 char pod-id} (e.g., nginx-5d8b7c9f5-abc12)
//   - Job/CronJob: {name}-{5 char job-hash}-{5 char pod-id} (e.g., k8s-action-runner-nudgebee-brdzm-29kp9)
//
// Note: We intentionally DON'T detect:
//   - StatefulSet pattern ({name}-{ordinal}) - too many false positives like "service-8080", "redis-3"
//   - DaemonSet pattern ({name}-{pod-id}) - too many false positives like "konnectivity-agent"
//
// For StatefulSet and DaemonSet pods, the Kind should be "Pod" which triggers extraction directly.
func isPodName(name string) bool {
	parts := strings.Split(name, "-")

	// Must have at least 3 parts to avoid false positives
	if len(parts) < 3 {
		return false
	}

	podID := parts[len(parts)-1]
	hash := parts[len(parts)-2]

	// Pod ID is typically 5 lowercase alphanumeric characters
	if len(podID) != 5 || !core.IsAlphanumeric(podID) {
		return false
	}

	// Check for Deployment pattern: hash is 8-10 chars
	if len(hash) >= 8 && len(hash) <= 10 && core.IsAlphanumeric(hash) {
		return true
	}

	// Check for Job/CronJob pattern: both job-hash and pod-id are 5 chars
	// e.g., k8s-action-runner-nudgebee-brdzm-29kp9
	if len(hash) == 5 && core.IsAlphanumeric(hash) {
		return true
	}

	return false
}

// getWorkloadName extracts the workload name from an application
// For pods or names that look like pod names, it extracts the owner workload name
// This is used for node creation and matching to ensure all replicas map to the same workload
func (s *EbpfFlowSource) getWorkloadName(app *core.ServiceApplication) string {
	if app.Id.Name == "" {
		return ""
	}
	if app.Id.Kind == "Pod" || isPodName(app.Id.Name) {
		_, workloadName := core.ExtractPodOwner(app.Id.Name)
		return workloadName
	}
	return app.Id.Name
}

// matchApplicationToNode matches a service application to a knowledge graph node
func (s *EbpfFlowSource) matchApplicationToNode(
	app *core.ServiceApplication,
	K8sAccountId string,
) (*core.DbNode, error) {
	matcher := s.GetNodeMatcher()
	if matcher == nil {
		return nil, fmt.Errorf("node matcher not initialized")
	}

	appName := s.getApplicationName(app)

	// Get workload name for matching (extracts from pod name if applicable)
	// This ensures pod replicas match to the same workload node
	workloadName := s.getWorkloadName(app)

	// from focus to loose search.
	//
	// Same-account strategies (1, 2) probe across nodeTypesToTry so the same
	// eBPF observation can land on a K8sService (canonical), Workload (covers
	// pod-direct traffic the agent labelled as service), or NodeTypeService
	// (a prior eBPF observation of the same logical entity).
	//
	// Cross-account strategies (3, 4) intentionally narrow to a single
	// inferredType. Multi-type cross-account probes invite false matches:
	// two K8s accounts both have `kube-dns` in `kube-system`, eBPF in
	// cluster A loses its same-account match (sync lag) and falls back to
	// cluster B's `kube-dns`. Keeping cross-account strict (only the
	// canonical type) preserves multi-cluster topology resolution for the
	// common case (same Service object name across clusters) without
	// inviting Workload/Service-typed collisions.
	//
	// Strategies 2 and 4 drop the namespace filter entirely, so they only
	// run when app.Id.Namespace == "". When the namespace IS known and
	// strategy 1/3 miss (e.g. k8s_source hasn't re-synced that namespace
	// yet), name-only matching must not silently land on a same-named node
	// in a *different* namespace — that's how cross-namespace false CALLS
	// edges get minted (nudgebee-enterprise#34639). Falling through to
	// createNodeForApplication instead is safe here: for Workload/K8sService
	// kinds it builds a unique_key with cloud_provider="k8s", so the
	// placeholder node it creates shares k8s_source's own UUID for that
	// resource and merges cleanly once the namespace re-syncs.
	nodeTypesToTry := s.nodeTypesToTryFor(app.Id.Kind)
	inferredType := s.inferNodeType(app.Id.Kind)

	// Strategy 1: namespace + name (same account, multi-type probe)
	if app.Id.Namespace != "" && workloadName != "" {
		for _, nt := range nodeTypesToTry {
			result, err := matcher.FindNode(MatchCriteria{
				AccountID: K8sAccountId,
				NodeType:  nt,
				PropertyMatches: []PropertyMatch{
					{PropertyPath: "namespace", Value: app.Id.Namespace, MatchType: core.MatchTypeExact, CaseSensitive: false},
					{PropertyPath: "name", Value: workloadName, MatchType: core.MatchTypeExact, CaseSensitive: false},
				},
			})
			if err == nil && result.Matched {
				s.logger.Debug("matched application by namespace and name (strategy 1)",
					"namespace", app.Id.Namespace, "name", workloadName,
					"node_type", nt, "node", result.Node.UniqueKey, "confidence", result.Confidence)
				return result.Node, nil
			}
		}
	}

	// Strategy 2: name (same account, multi-type probe). Only when the
	// observation carries no namespace — if it does, a namespace-qualified
	// miss must not be papered over by matching a same-named node in a
	// different namespace (see matchApplicationToNode doc comment).
	if app.Id.Namespace == "" && workloadName != "" {
		for _, nt := range nodeTypesToTry {
			result, err := matcher.FindNode(MatchCriteria{
				NamespaceAgnostic: true, // strategy runs only when the observation has no namespace
				AccountID:         K8sAccountId,
				NodeType:          nt,
				PropertyMatches: []PropertyMatch{
					{PropertyPath: "name", Value: workloadName, MatchType: core.MatchTypeExact, CaseSensitive: false},
				},
			})
			if err == nil && result.Matched {
				s.logger.Debug("matched application by name (strategy 2)",
					"app_name", workloadName, "node_type", nt,
					"node", result.Node.UniqueKey, "confidence", result.Confidence)
				return result.Node, nil
			}
		}
	}

	// Strategy 3: namespace + name (any account, inferred type only)
	if app.Id.Namespace != "" && workloadName != "" {
		result, err := matcher.FindNode(MatchCriteria{
			NodeType: inferredType,
			PropertyMatches: []PropertyMatch{
				{PropertyPath: "namespace", Value: app.Id.Namespace, MatchType: core.MatchTypeExact, CaseSensitive: false},
				{PropertyPath: "name", Value: workloadName, MatchType: core.MatchTypeExact, CaseSensitive: false},
			},
		})
		if err == nil && result.Matched {
			s.logger.Debug("matched application by namespace and name (strategy 3)",
				"namespace", app.Id.Namespace, "name", workloadName,
				"node_type", inferredType, "node", result.Node.UniqueKey, "confidence", result.Confidence)
			return result.Node, nil
		}
	}

	// Strategy 4: name (any account, inferred type only). Same namespace
	// guard as strategy 2 — see rationale there.
	if app.Id.Namespace == "" && workloadName != "" {
		result, err := matcher.FindNode(MatchCriteria{
			NamespaceAgnostic: true, // strategy runs only when the observation has no namespace
			NodeType:          inferredType,
			PropertyMatches: []PropertyMatch{
				{PropertyPath: "name", Value: workloadName, MatchType: core.MatchTypeExact, CaseSensitive: false},
			},
		})
		if err == nil && result.Matched {
			s.logger.Debug("matched application by name (strategy 4)",
				"app_name", workloadName, "node_type", inferredType,
				"node", result.Node.UniqueKey, "confidence", result.Confidence)
			return result.Node, nil
		}
	}

	// Strategy 5: Match by service name in labels. The label has no
	// namespace of its own, so the observed one keeps it from binding to a
	// same-labelled workload in another known namespace.
	if serviceName, ok := app.Labels["service"]; ok && serviceName != "" {
		result, err := matcher.FindNode(MatchCriteria{
			ObservedNamespace:  app.Id.Namespace,
			ObservingAccountID: K8sAccountId,
			PropertyMatches: []PropertyMatch{
				{
					PropertyPath:  "service_name",
					Value:         serviceName,
					MatchType:     core.MatchTypeExact,
					CaseSensitive: false,
				},
			},
		})
		if err == nil && result.Matched {
			s.logger.Debug("matched application by service label (strategy 5)",
				"service", serviceName,
				"node", result.Node.UniqueKey,
				"confidence", result.Confidence)
			return result.Node, nil
		}
	}

	// // Strategy 6: Fuzzy match by name (contains)
	// if app.Id.Name != "" {
	// 	result, err := matcher.FindNode(MatchCriteria{
	// 		PropertyMatches: []PropertyMatch{
	// 			{
	// 				PropertyPath:  "name",
	// 				Value:         app.Id.Name,
	// 				MatchType:     core.MatchTypeContains,
	// 				CaseSensitive: false,
	// 			},
	// 		},
	// 	})
	// 	if err == nil && result.Matched {
	// 		s.logger.Debug("matched application by name (contains) (strategy 6)",
	// 			"app_name", app.Id.Name,
	// 			"node", result.Node.UniqueKey,
	// 			"confidence", result.Confidence)
	// 		return result.Node, nil
	// 	}
	// }

	return nil, fmt.Errorf("no matching node found for application: %s (kind: %s)", appName, app.Id.Kind)
}

// createNodeForApplication creates a new node for an application
func (s *EbpfFlowSource) createNodeForApplication(
	app *core.ServiceApplication,
	tenantID string,
	cloudAccount core.K8sAccount,
	cc *k8sCreationContext,
) *core.DbNode {
	if cc == nil {
		cc = strictCreationContext()
	}
	nodeType := s.inferNodeType(app.Id.Kind)

	// k8s_source owns Node/Namespace/Cluster. If matching didn't find one,
	// don't fabricate it here — caller drops the edge. Prevents pod names
	// upstream-mislabelled as kind="node" from showing up as Node nodes.
	if !flowMayCreate(nodeType, cc.inventoryAuthoritative) {
		s.logger.Debug("skipping eBPF node creation for k8s-authoritative type",
			"node_type", nodeType,
			"name", app.Id.Name,
			"kind", app.Id.Kind)
		recordK8sInventoryMiss(s.logger, cc.inventoryMisses, "ebpf", tenantID, nodeType,
			app.Id.Kind, s.getWorkloadName(app), app.Id.Namespace, cloudAccount.Name)
		return nil
	}

	// An unrecognised kind is not materialised — see ebpfKindMap. Counted per
	// account and logged once, not per observation: the kinds this catches are
	// by nature high-cardinality (one object per CI job), so a line each would
	// bury the build log in the exact traffic we are refusing.
	if !isMaterialisableKind(app.Id.Kind) {
		cc.skippedKinds[app.Id.Kind]++
		return nil
	}

	// Get workload name (extracts from pod name if applicable)
	// This ensures all pod replicas map to the same workload node
	workloadName := s.getWorkloadName(app)

	// Build unique key using the 6-part format keyed on cloud_provider (not observer):
	// {cloud_provider}:{cloud_account_id}:{region}:{NodeType}:{namespace}:{name}
	// For eBPF-observed K8s workloads cloud_provider is "k8s" so the same node merges
	// with the k8s_source's view of the resource. The observer ("ebpf") is recorded
	// separately on node.Source.
	uniqueKey := core.BuildUniqueKey(
		core.DeriveCloudProvider("ebpf", nodeType),
		cloudAccount.CloudAccountID, // Use cloud account ID (UUID) for stability
		"",                          // eBPF doesn't have region info
		nodeType,
		app.Id.Namespace,
		workloadName, // Use workload name, not pod name
	)

	properties := make(map[string]interface{})
	properties["name"] = workloadName // Use workload name for consistency
	properties["kind"] = app.Id.Kind

	if app.Id.Namespace != "" {
		properties["namespace"] = app.Id.Namespace
	}

	if app.Category.Category != "" {
		properties["category"] = app.Category.Category
	}

	// Add labels
	for k, v := range app.Labels {
		properties[fmt.Sprintf("label_%s", k)] = v
	}

	// Add instance information
	if len(app.Instances) > 0 {
		properties["instance_count"] = len(app.Instances)
	}

	if app.DesiredInstances > 0 {
		properties["desired_instances"] = app.DesiredInstances
	}

	if app.FailedInstances > 0 {
		properties["failed_instances"] = app.FailedInstances
	}

	// Add health information
	properties["is_healthy"] = app.IsHealthy
	if app.HealthReason != "" {
		properties["health_reason"] = app.HealthReason
	}

	if len(app.Type) > 0 {
		// Extract and normalize primary language
		if language := core.GetPrimaryLanguage(app.Type); language != "" {
			properties["language"] = language
		}
	}

	// Add subtype property for eBPF application
	properties["subtype"] = app.Id.Kind

	// Created because this account has no K8s inventory: a flow source is the
	// only thing that can say this workload exists, so the sweep must not
	// retire it on silence (see flowAuthoritativeProperty).
	if flowAuthoritativeOnCreate(nodeType, cc.inventoryAuthoritative) {
		properties[flowAuthoritativeProperty] = true
	}

	// Concrete native label (specific_type), e.g. KubernetesStatefulSet, mirroring
	// sources/k8s/workload.go's "Kubernetes"+Kind convention. Without it
	// core.NewNode defaults specific_type to the literal NodeType string
	// ("Workload"), which has no registered schema, so the node also loses its
	// ontology_attributes.
	//
	// This path is LIVE, not dead: #41619 gated Workload creation for accounts
	// that have a K8s inventory, which briefly made this unreachable and it was
	// removed as dead code — but the gate is per account, so an eBPF-only
	// install still creates Workload nodes here. Removing it again regresses
	// exactly the accounts the per-account policy exists to serve.
	// TestFlowCreatedWorkloadKeepsConcreteSpecificType locks it.
	if nodeType == core.NodeTypeWorkload && app.Id.Kind != "" {
		properties["specific_type"] = "Kubernetes" + core.CanonicalWorkloadKind(app.Id.Kind)
	}

	node := core.NewNode(
		nodeType,
		uniqueKey,
		properties,
		tenantID,
		cloudAccount.CloudAccountID,
		"ebpf",
	)

	s.logger.Debug("created new node for application",
		"node_type", nodeType,
		"unique_key", uniqueKey,
		"name", app.Id.Name)

	return node
}

// createExternalServiceNode creates a node for an external service.
// Returns nil for any name that does not represent a meaningful external
// endpoint (empty name, raw IP/port, or a name that pattern-matches a
// Kubernetes pod). These would otherwise create:
//   - opaque IP-named external leaves that pollute the graph and aren't
//     matchable against real cloud resources during enrichment;
//   - synthetic externals that are actually cluster-internal pods upstream
//     mislabelled by the eBPF agent as kind="external".
//
// Callers must handle a nil return by skipping the corresponding edge.
func (s *EbpfFlowSource) createExternalServiceNode(
	id core.ServiceApplicationId,
	tenantID string,
	cloudAccount core.K8sAccount,
) *core.DbNode {
	if id.Name == "" {
		return nil
	}
	if s.isIPAddress(id.Name) {
		s.logger.Debug("skipping ExternalService creation for raw-IP name",
			"name", id.Name)
		return nil
	}
	if isPodName(id.Name) {
		// The eBPF agent occasionally labels in-cluster pods as kind="external".
		// Don't persist them as ExternalService — leave matching to the
		// existing matchApplicationToNode/Workload paths which will resolve
		// them to the owning Workload via ExtractPodOwner.
		s.logger.Debug("skipping ExternalService creation for pod-like name",
			"name", id.Name)
		return nil
	}

	// External services key on cloud_provider="external" so eBPF and traces
	// observations of the same external endpoint merge into a single node.
	uniqueKey := core.BuildUniqueKey(
		core.DeriveCloudProvider("ebpf", core.NodeTypeExternalService),
		cloudAccount.CloudAccountID, // Use cloud account ID (UUID) for stability
		"",                          // External services have no region
		core.NodeTypeExternalService,
		id.Namespace,
		id.Name,
	)

	properties := make(map[string]interface{})
	properties["name"] = id.Name
	properties["kind"] = "ExternalService"
	properties["is_external"] = true
	properties["subtype"] = "ExternalService"

	if id.Namespace != "" {
		properties["namespace"] = id.Namespace
	}

	node := core.NewNode(
		core.NodeTypeExternalService,
		uniqueKey,
		properties,
		tenantID,
		cloudAccount.CloudAccountID,
		"ebpf",
	)

	s.logger.Debug("created external service node",
		"unique_key", uniqueKey,
		"name", id.Name)

	return node
}

// matchByApplicationID attempts to match a ServiceApplicationId against existing graph nodes
// using the same 4-strategy approach as matchApplicationToNode, but without requiring a full
// ServiceApplication. Used when an upstream/downstream is not found in the eBPF service map.
func (s *EbpfFlowSource) matchByApplicationID(
	id core.ServiceApplicationId,
	K8sAccountID string,
) (*core.DbNode, error) {
	matcher := s.GetNodeMatcher()
	if matcher == nil {
		return nil, fmt.Errorf("node matcher not initialized")
	}

	// Same-account strategies probe multi-type; cross-account strategies stay
	// strict on the inferred type to avoid false Workload/Service collisions
	// across clusters (see matchApplicationToNode for the rationale).
	nodeTypesToTry := s.nodeTypesToTryFor(id.Kind)
	inferredType := s.inferNodeType(id.Kind)

	// For non-node kinds, apply workload name extraction (strips pod hash suffixes)
	name := id.Name
	if strings.ToLower(id.Kind) != "node" {
		tmpApp := &core.ServiceApplication{Id: id}
		name = s.getWorkloadName(tmpApp)
	}
	if name == "" {
		return nil, fmt.Errorf("empty name for application ID: %v", id)
	}

	// Strategy 1: namespace + name, same account (multi-type probe)
	if id.Namespace != "" {
		for _, nt := range nodeTypesToTry {
			result, err := matcher.FindNode(MatchCriteria{
				AccountID: K8sAccountID,
				NodeType:  nt,
				PropertyMatches: []PropertyMatch{
					{PropertyPath: "namespace", Value: id.Namespace, MatchType: core.MatchTypeExact, CaseSensitive: false},
					{PropertyPath: "name", Value: name, MatchType: core.MatchTypeExact, CaseSensitive: false},
				},
			})
			if err == nil && result.Matched {
				return result.Node, nil
			}
		}
	}

	// Strategy 2: name, same account (multi-type probe). Only when the
	// application ID carries no namespace — see matchApplicationToNode's
	// strategy 2 for the rationale.
	if id.Namespace == "" {
		for _, nt := range nodeTypesToTry {
			result, err := matcher.FindNode(MatchCriteria{
				NamespaceAgnostic: true, // strategy runs only when the application ID has no namespace
				AccountID:         K8sAccountID,
				NodeType:          nt,
				PropertyMatches: []PropertyMatch{
					{PropertyPath: "name", Value: name, MatchType: core.MatchTypeExact, CaseSensitive: false},
				},
			})
			if err == nil && result.Matched {
				return result.Node, nil
			}
		}
	}

	// Strategy 3: namespace + name, any account (inferred type only)
	if id.Namespace != "" {
		result, err := matcher.FindNode(MatchCriteria{
			NodeType: inferredType,
			PropertyMatches: []PropertyMatch{
				{PropertyPath: "namespace", Value: id.Namespace, MatchType: core.MatchTypeExact, CaseSensitive: false},
				{PropertyPath: "name", Value: name, MatchType: core.MatchTypeExact, CaseSensitive: false},
			},
		})
		if err == nil && result.Matched {
			return result.Node, nil
		}
	}

	// Strategy 4: name, any account (inferred type only). Same namespace
	// guard as strategy 2.
	if id.Namespace == "" {
		result, err := matcher.FindNode(MatchCriteria{
			NamespaceAgnostic: true, // strategy runs only when the application ID has no namespace
			NodeType:          inferredType,
			PropertyMatches: []PropertyMatch{
				{PropertyPath: "name", Value: name, MatchType: core.MatchTypeExact, CaseSensitive: false},
			},
		})
		if err == nil && result.Matched {
			return result.Node, nil
		}
	}

	return nil, fmt.Errorf("no matching node found for application ID: %s (kind: %s)", name, id.Kind)
}

// createNodeForApplicationID creates a properly-typed node from a ServiceApplicationId
// when no full ServiceApplication is available (e.g., upstream/downstream not in service map).
func (s *EbpfFlowSource) createNodeForApplicationID(
	id core.ServiceApplicationId,
	tenantID string,
	cloudAccount core.K8sAccount,
	cc *k8sCreationContext,
) *core.DbNode {
	if cc == nil {
		cc = strictCreationContext()
	}
	nodeType := s.inferNodeType(id.Kind)

	// k8s_source owns these types — see createNodeForApplication.
	if !flowMayCreate(nodeType, cc.inventoryAuthoritative) {
		s.logger.Debug("skipping eBPF node creation for k8s-authoritative type",
			"node_type", nodeType,
			"name", id.Name,
			"kind", id.Kind)
		recordK8sInventoryMiss(s.logger, cc.inventoryMisses, "ebpf", tenantID, nodeType,
			id.Kind, s.getWorkloadName(&core.ServiceApplication{Id: id}), id.Namespace, cloudAccount.Name)
		return nil
	}

	// An unrecognised kind is not materialised — see createNodeForApplication.
	if !isMaterialisableKind(id.Kind) {
		cc.skippedKinds[id.Kind]++
		return nil
	}

	// For non-node kinds apply workload name extraction
	name := id.Name
	if strings.ToLower(id.Kind) != "node" {
		tmpApp := &core.ServiceApplication{Id: id}
		name = s.getWorkloadName(tmpApp)
	}

	uniqueKey := core.BuildUniqueKey(
		core.DeriveCloudProvider("ebpf", nodeType),
		cloudAccount.CloudAccountID,
		"",
		nodeType,
		id.Namespace,
		name,
	)

	properties := make(map[string]interface{})
	properties["name"] = name
	properties["kind"] = id.Kind
	properties["subtype"] = id.Kind
	if id.Namespace != "" {
		properties["namespace"] = id.Namespace
	}
	// Store the original CRD kind for filtering
	if nodeType == core.NodeTypeCRD {
		properties["crd_kind"] = id.Kind
	}

	// Created because this account has no K8s inventory: a flow source is the
	// only thing that can say this workload exists, so the sweep must not
	// retire it on silence (see flowAuthoritativeProperty).
	if flowAuthoritativeOnCreate(nodeType, cc.inventoryAuthoritative) {
		properties[flowAuthoritativeProperty] = true
	}

	// Concrete native label (specific_type), e.g. KubernetesStatefulSet, mirroring
	// sources/k8s/workload.go's "Kubernetes"+Kind convention. Without it
	// core.NewNode defaults specific_type to the literal NodeType string
	// ("Workload"), which has no registered schema, so the node also loses its
	// ontology_attributes.
	//
	// This path is LIVE, not dead: #41619 gated Workload creation for accounts
	// that have a K8s inventory, which briefly made this unreachable and it was
	// removed as dead code — but the gate is per account, so an eBPF-only
	// install still creates Workload nodes here. Removing it again regresses
	// exactly the accounts the per-account policy exists to serve.
	// TestFlowCreatedWorkloadKeepsConcreteSpecificType locks it.
	if nodeType == core.NodeTypeWorkload && id.Kind != "" {
		properties["specific_type"] = "Kubernetes" + core.CanonicalWorkloadKind(id.Kind)
	}

	node := core.NewNode(
		nodeType,
		uniqueKey,
		properties,
		tenantID,
		cloudAccount.CloudAccountID,
		"ebpf",
	)

	s.logger.Debug("created new node for application ID",
		"node_type", nodeType,
		"unique_key", uniqueKey,
		"kind", id.Kind,
		"name", name)

	return node
}

// inferNodeType infers the knowledge graph node type from the application kind.
//
// kind="service" stays as NodeTypeService (the logical "observed-service"
// identifier). The eBPF agent's `kind="service"` claim is strong — it
// usually corresponds to a K8s Service object — but not infallible:
// VictoriaMetrics-style operator CRDs, FQDN-form names
// (`kubernetes.default.svc.cluster.local`), and third-party namespaces
// can carry the label without a matching K8s Service object existing.
// nodeTypesToTryFor returns the cross-type probe list and
// matchApplicationToNode tries each one before falling back to creating a
// stand-alone Service node.
func (s *EbpfFlowSource) inferNodeType(kind string) core.NodeType {
	if nodeType, ok := ebpfKindMap[strings.ToLower(kind)]; ok {
		return nodeType
	}

	// Default for unknown kinds: NodeTypeService (logical service).
	// Match strategies will still try Workload and K8sService before
	// materialising a stand-alone Service node.
	return core.NodeTypeService
}

// ebpfKindMap maps the agent's `kind` label to the node type it becomes.
//
// Membership is an existence policy, not only a type mapping. A kind that is
// absent is never materialised as a stand-alone node: createNodeForApplication
// and createNodeForApplicationID return nil for it and the caller drops the
// edge. That is deliberate. The agent labels every observed application with a
// kind, including one per *instance* of short-lived operator objects — GitHub
// ARC's EphemeralRunner (one per CI job) and cert-manager's Challenge (one per
// certificate renewal) — and because each instance carries a fresh random pod
// name, every one of them used to mint its own permanent node that no sweep
// could retire: NodeTypeService is not in core.InfraAuthoritativeNodeTypes, so
// markInactiveNodes skips it. On the dev cluster that reached 10,063 finished
// CI runners against 87 real services (#41003).
//
// So adding a kind here grants its objects permission to exist in the graph
// indefinitely. Only add a kind whose objects are long-lived — one per
// installation, not one per event. TestEbpfKindMapExistencePolicy locks this.
var ebpfKindMap = map[string]core.NodeType{
	"service":                core.NodeTypeService, // logical service; multi-type match in matchApplicationToNode
	"deployment":             core.NodeTypeWorkload,
	"statefulset":            core.NodeTypeWorkload,
	"daemonset":              core.NodeTypeWorkload,
	"runner":                 core.NodeTypeWorkload,
	"external":               core.NodeTypeExternalService, // outbound destinations leaving the cluster
	"job":                    core.NodeTypeJob,
	"cronjob":                core.NodeTypeCronJob,
	"database":               core.NodeTypeDatabase,
	"externalservice":        core.NodeTypeExternalService,
	"node":                   core.NodeTypeNode, // K8s worker nodes
	"dynakube":               core.NodeTypeCRD,  // Dynatrace operator CRD
	"vmalert":                core.NodeTypeCRD,  // VictoriaMetrics CRD
	"opentelemetrycollector": core.NodeTypeCRD,  // OTel operator CRD

	// Long-lived operator CRDs: one object per installation. Observed on the
	// dev cluster as kind labels that previously fell through to Service.
	"elasticsearch":          core.NodeTypeCRD, // ECK
	"kibana":                 core.NodeTypeCRD, // ECK
	"apmserver":              core.NodeTypeCRD, // ECK
	"agent":                  core.NodeTypeCRD, // Elastic/Datadog operator Agent
	"datadogagentinternal":   core.NodeTypeCRD, // Datadog operator
	"alertmanager":           core.NodeTypeCRD, // Prometheus operator
	"vmsingle":               core.NodeTypeCRD, // VictoriaMetrics operator
	"clickhouseinstallation": core.NodeTypeCRD, // Altinity operator
	"autoscalingrunnerset":   core.NodeTypeCRD, // GitHub ARC scale set (NOT EphemeralRunner)
	"autoscalinglistener":    core.NodeTypeCRD, // GitHub ARC listener, one per scale set
}

// isMaterialisableKind reports whether a stand-alone node may be created for an
// agent-reported kind. See ebpfKindMap for why absence means "never".
//
// Matching is deliberately unaffected: an observation whose kind is unknown is
// still probed against the existing graph by matchApplicationToNode, so traffic
// to a real Workload or Kubernetes Service keeps its edges. Only the fallback
// that invents a new node is withheld.
func isMaterialisableKind(kind string) bool {
	_, ok := ebpfKindMap[strings.ToLower(kind)]
	return ok
}

// nodeTypesToTryFor returns the priority-ordered list of NodeTypes to probe
// when matching an eBPF observation against existing nodes. The agent's
// kind label is taken as a hint, not as ground truth:
//
//   - "service" — probe K8sService first (the canonical interpretation
//     when the agent observes ClusterIP traffic), then Workload (covers
//     pod-direct traffic that the agent happened to label as service),
//     then Service (covers prior eBPF observations of the same logical
//     entity).
//   - "job" / "cronjob" — probe Workload first: k8s_source files both
//     inventory kinds as NodeTypeWorkload (specific_type KubernetesJob /
//     KubernetesCronJob), so that is where a running one lives. Probing only
//     Job/CronJob found nothing static and minted a parallel node beside the
//     collector's (#42923). This probe is what makes it safe for
//     inventoryOwnedWorkloadTypes to gate the two types.
//   - Anything else — probe only the inferred type.
//
// If no probe matches, the caller falls back to createNodeForApplication
// which uses inferNodeType (not this function) to decide the new node's
// type — for "service" that's the logical NodeTypeService, which is the
// honest representation when the observation does not correspond to any
// known K8s entity.
func (s *EbpfFlowSource) nodeTypesToTryFor(kind string) []core.NodeType {
	inferred := s.inferNodeType(kind)
	switch inferred {
	case core.NodeTypeService:
		return []core.NodeType{
			core.NodeTypeK8sService,
			core.NodeTypeWorkload,
			core.NodeTypeService,
		}
	case core.NodeTypeJob, core.NodeTypeCronJob:
		return []core.NodeType{core.NodeTypeWorkload, inferred}
	}
	return []core.NodeType{inferred}
}

// ebpfLatencyToMs converts a service-map link latency to milliseconds.
//
// The in-cluster agent reports link Latency in SECONDS: it is computed as
// rate(container_*_duration_seconds_total_sum[$RANGE]) /
// rate(container_*_duration_seconds_total_count[$RANGE])
// (k8s-agent runner/pkg/servicemap/queries.go). Every other flow source writes
// the latency_ms edge property in milliseconds, so the value is converted here,
// where it becomes a KG property, and nowhere else. The raw service map keeps
// seconds — the service-map UI reads it as seconds.
func ebpfLatencyToMs(seconds float64) float64 {
	return seconds * 1000
}

// buildEdgeProperties builds edge properties from downstream link
func (s *EbpfFlowSource) buildEdgeProperties(
	downstream *core.DownstreamLink,
	sourceApp *core.ServiceApplication,
	destApp *core.ServiceApplication,
) map[string]interface{} {
	properties := make(map[string]interface{})

	// Add performance metrics
	if downstream.Latency > 0 {
		properties["latency_ms"] = ebpfLatencyToMs(downstream.Latency)
	}

	// Add protocol information
	if downstream.Protocol != "" && downstream.Protocol != "Unknown" {
		properties["protocol"] = downstream.Protocol
	}

	// downstream.Id/destApp is the caller (a dependent of sourceApp — see the
	// Downstreams loop above), sourceApp is the callee. source_*/dest_*
	// properties describe caller/callee, matching source_node_id/
	// destination_node_id on the edge itself.

	// Add source metadata (the caller)
	if destApp != nil {
		properties["source_service"] = destApp.Id.Name
		properties["source_kind"] = destApp.Id.Kind
		if destApp.Id.Namespace != "" {
			properties["source_namespace"] = destApp.Id.Namespace
		}

		// Add service category if available
		if destApp.Category.Category != "" {
			properties["source_category"] = destApp.Category.Category
		}
	} else {
		properties["source_service"] = downstream.Id.Name
		properties["source_kind"] = downstream.Id.Kind
		if downstream.Id.Namespace != "" {
			properties["source_namespace"] = downstream.Id.Namespace
		}
	}

	// Add destination metadata (the callee)
	properties["dest_service"] = sourceApp.Id.Name
	properties["dest_kind"] = sourceApp.Id.Kind
	if sourceApp.Id.Namespace != "" {
		properties["dest_namespace"] = sourceApp.Id.Namespace
	}

	// Add destination category if available
	if sourceApp.Category.Category != "" {
		properties["dest_category"] = sourceApp.Category.Category
	}

	// Add status if available
	if downstream.Status > 0 {
		properties["status"] = downstream.Status
	}

	return properties
}

// buildUpstreamEdgeProperties builds edge properties from upstream link
func (s *EbpfFlowSource) buildUpstreamEdgeProperties(
	upstream *core.UpstreamLink,
	upstreamApp *core.ServiceApplication,
	destApp *core.ServiceApplication,
) map[string]interface{} {
	properties := make(map[string]interface{})

	// Add performance metrics
	if upstream.Latency > 0 {
		properties["latency_ms"] = ebpfLatencyToMs(upstream.Latency)
	}

	if upstream.Weight > 0 {
		properties["weight"] = upstream.Weight
	}

	// Add protocol information
	if upstream.Protocol != "" && upstream.Protocol != "Unknown" {
		properties["protocol"] = upstream.Protocol
	}

	// destApp is the caller (this app — see the Upstreams loop above), the
	// upstream link is the callee it depends on. source_*/dest_* properties
	// describe caller/callee, matching source_node_id/destination_node_id
	// on the edge itself.

	// Add source metadata (the caller)
	properties["source_service"] = destApp.Id.Name
	properties["source_kind"] = destApp.Id.Kind
	if destApp.Id.Namespace != "" {
		properties["source_namespace"] = destApp.Id.Namespace
	}

	// Add source category if available
	if destApp.Category.Category != "" {
		properties["source_category"] = destApp.Category.Category
	}

	// Add destination metadata (the callee, from upstream ID string)
	upstreamID := s.parseUpstreamID(upstream.Id)
	if upstreamID != nil {
		properties["dest_service"] = upstreamID.Name
		properties["dest_kind"] = upstreamID.Kind
		if upstreamID.Namespace != "" {
			properties["dest_namespace"] = upstreamID.Namespace
		}
	}

	// Add upstream app metadata if available
	if upstreamApp != nil {
		if upstreamApp.Category.Category != "" {
			properties["dest_category"] = upstreamApp.Category.Category
		}
	}

	// Add status if available
	if upstream.Status > 0 {
		properties["status"] = upstream.Status
	}

	return properties
}

// parseUpstreamID parses the upstream ID string (format: "namespace:kind:name" or ":kind:name")
func (s *EbpfFlowSource) parseUpstreamID(id string) *core.ServiceApplicationId {
	parts := strings.Split(id, ":")
	if len(parts) < 2 {
		return nil
	}

	if len(parts) == 2 {
		// Format: "kind:name"
		return &core.ServiceApplicationId{
			Kind: parts[0],
			Name: parts[1],
		}
	}

	// Format: "namespace:kind:name"
	return &core.ServiceApplicationId{
		Namespace: parts[0],
		Kind:      parts[1],
		Name:      parts[2],
	}
}

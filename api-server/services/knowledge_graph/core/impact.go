package core

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lib/pq"
)

// CoverageConfidence expresses how much to trust an ImpactSummary, so callers
// never mistake "we couldn't observe dependents" for "there are none". Deriving a
// user-facing safety band from a summary is the recommendation layer's job; the
// graph core stays policy-free on purpose.
type CoverageConfidence string

const (
	// CoverageNone — the resource was not found in the graph; impact is unknown
	// (must not be read as "safe").
	CoverageNone CoverageConfidence = "none"
	// CoverageLow — the resource is present, but nothing establishes an active
	// signal was watching: dependents (if any) came from a single source and no
	// flow evidence touches the resource or its account. Absence of evidence.
	CoverageLow CoverageConfidence = "low"
	// CoverageObserved — no multi-source corroboration, but the resource sits
	// inside an active traffic signal's watched perimeter (eBPF / traces / APM
	// asserted an edge touching it, or produced edges in its cloud account this
	// build). The signal's silence about the resource is evidence of absence.
	CoverageObserved CoverageConfidence = "observed"
	// CoverageHigh — at least one dependency edge is corroborated by multiple
	// discovery sources (e.g. traces + Datadog).
	CoverageHigh CoverageConfidence = "high"
)

// flowObservationSources are the discovery sources that constitute active
// traffic observation (as opposed to declared/structural metadata) — the
// signals whose silence about a resource is meaningful.
var flowObservationSources = map[string]bool{
	"ebpf":             true,
	"traces":           true,
	"gcp-cloud-traces": true,
	"datadog-apm":      true,
	"newrelic-apm":     true,
	"elastic-apm":      true,
}

// ImpactedService is one dependent of a resource: an application-level node that
// relies on it and could be affected if the resource is rightsized or removed.
type ImpactedService struct {
	NodeID   string   `json:"node_id"`
	Name     string   `json:"name"`
	NodeType NodeType `json:"node_type"`
	// ResourceID is the provider's own id for the node (an EC2 instance id, an
	// ARN tail). Cloud alarms name their subject by it — a CPU alarm's subject is
	// "i-0f568ef22d52139bb" — while the graph node is named by its Name tag, so
	// callers matching alerts to dependents need both spellings or the two never
	// meet. Empty for nodes that have no provider id (every Kubernetes one).
	ResourceID  string `json:"resource_id,omitempty"`
	Namespace   string `json:"namespace,omitempty"`
	Environment string `json:"environment,omitempty"`
	HopsAway    int    `json:"hops_away"`
	// AppHopsAway is the same distance counted in APPLICATION hops: crossing an
	// infrastructure intermediate the graph models (a k8s Node, a PV, a PVC) is
	// free, landing on an application costs one. It is what "direct" means to an
	// operator — a workload mounting a volume through its PVC consumes it
	// directly though three edges separate them, while a caller of a caller is
	// two applications away however few edges that takes. Internal to the
	// traversal (see RetainDirectDependents); never serialized.
	AppHopsAway int `json:"-"`
	// Relationship is the edge type linking this node one hop toward the seed
	// (its own edge when direct, its first walked edge when multi-hop); Sources
	// is the union of discovery sources asserting any such edge — the provenance
	// behind the dependency claim.
	Relationship RelationshipType `json:"relationship,omitempty"`
	Sources      []string         `json:"sources,omitempty"`
	// PodCount is set only on HostedWorkloads entries: how many of the
	// workload's pods are scheduled on the seed instance/node right now.
	PodCount int `json:"pod_count,omitempty"`
	// Criticality is the workload's curated business-criticality tier
	// (workload_criticality): 'critical', 'high' or 'low'. Empty means no tier
	// is stated — an ordinary ('medium') workload, or a node that cannot carry
	// one at all. Informational: it does not feed DependentCount or the safety
	// band.
	Criticality string `json:"criticality,omitempty"`
	// LastObservedAt is when an active traffic signal (eBPF / traces / APM)
	// last asserted the edge between this dependent and the seed. Set only on
	// direct (hop-1) dependents: a deeper node's connecting edge points at an
	// intermediate, so its freshness says nothing about the seed-adjacent hop.
	// Taken from contributing_sources[].last_seen_at, not the edge's
	// updated_at, which any source (a k8s re-assertion) bumps. Zero when no
	// flow source has vouched for the edge.
	LastObservedAt time.Time `json:"last_observed_at,omitzero"`
}

// ImpactSummary is the blast-radius rollup for a single resource node.
type ImpactSummary struct {
	SeedNodeID           string             `json:"seed_node_id"`
	SeedNodeType         NodeType           `json:"seed_node_type"`
	DependentCount       int                `json:"dependent_count"` // application-level dependents only
	ProductionDependents int                `json:"production_dependents"`
	DependentsByType     map[NodeType]int   `json:"dependents_by_type"`
	Dependents           []ImpactedService  `json:"dependents"`
	CoverageConfidence   CoverageConfidence `json:"coverage_confidence"`
	Truncated            bool               `json:"truncated"`
	// EnvironmentResolved marks that per-dependent environments were resolved
	// against the tenant's account tiers (cloud_accounts.account_env), so
	// ProductionDependents == 0 is a real "nothing production" claim. False on
	// summaries persisted before environment resolution existed, and when the
	// account lookup failed — consumers must render those as "environment
	// unknown", not as a verified zero.
	EnvironmentResolved bool `json:"environment_resolved"`
	// CriticalityResolved marks that the curated criticality tiers were read
	// successfully, so an absent tier on a dependent means "not stated" rather
	// than "not looked up". True even when no workload carries a tier — the
	// common case, since only non-medium tiers are stored. False on summaries
	// persisted before criticality existed, and when the lookup failed.
	CriticalityResolved bool `json:"criticality_resolved,omitempty"`
	// DownstreamDependencies is the reverse direction: what the seed itself
	// calls, publishes to, or subscribes to (one hop). Operator context —
	// deliberately excluded from DependentCount and the safety band, which
	// grade risk to callers only.
	DownstreamDependencies []ImpactedService `json:"downstream_dependencies,omitempty"`
	DownstreamCount        int               `json:"downstream_count,omitempty"`
	// DownstreamTruncated reports that downstreamDependencyCap stopped the list
	// short, so a consumer can say "and more" rather than present a bounded
	// slice as the whole answer. DownstreamCount is the number returned, not the
	// number found — a truncated list is a floor.
	DownstreamTruncated bool `json:"downstream_truncated,omitempty"`
	// InfrastructureDependents are traversed dependents that are not
	// application-level types — the intermediates DependentCount deliberately
	// omits (a Node, a Namespace, a PV). They are reported because "not a service
	// that breaks" is a Kubernetes-shaped judgement: on a VM deployment the
	// ComputeInstance calling a database *is* the application, so a blast radius
	// that hid it would read as "nothing impacted" when something plainly is.
	//
	// Kept out of DependentCount, ProductionDependents and the safety band on
	// purpose — those grade risk to application callers, and widening them would
	// change FinOps recommendation scoring for every tenant.
	InfrastructureDependents []ImpactedService `json:"infrastructure_dependents,omitempty"`
	InfrastructureCount      int               `json:"infrastructure_count,omitempty"`
	// HostedWorkloads are the workloads scheduled on a ComputeInstance/Node
	// seed, rolled up from live pod placement (k8s_pods) with per-workload pod
	// counts. Deliberately a separate list: a hosted workload reschedules when
	// its node changes — it is not a caller that breaks — so folding it into
	// DependentCount would grade every node rec on a prod account risky and
	// repeal the callers-only contract above. The safety band consults the
	// count only for destructive changes (removal strands what is scheduled
	// here); see recommendation/safety_band.go and docs/architecture-decisions.md.
	HostedWorkloads     []ImpactedService `json:"hosted_workloads,omitempty"`
	HostedWorkloadCount int               `json:"hosted_workload_count,omitempty"`
}

// impactRelationshipDefaults maps a resource node type to the relationship types
// whose source is the dependent. Traversal is always upstream (destination →
// source), so for a Database (Service CALLS Database) the upstream neighbour is
// the calling Service; for a ComputeInstance (Node/Pod RUNS_ON Instance) it is
// the hosted workloads, etc. Callers may override.
var impactRelationshipDefaults = map[NodeType][]RelationshipType{
	NodeTypeDatabase: {RelationshipCalls},
	NodeTypeCache:    {RelationshipCalls},
	// Storage lists the whole k8s consumption chain, not just the first hop:
	// the relationship filter re-applies at every BFS level, so reaching the
	// mounting workload (Storage ← PROVIDES_STORAGE ← PV ← IS_BOUND_TO ← PVC
	// ← MOUNTS ← Workload) needs all three k8s edge types listed here — and
	// impactDepthDefaults gives Storage seeds the three levels the chain spans.
	NodeTypeStorage:      {RelationshipCalls, RelationshipProvidesStorage, RelationshipIsBoundTo, RelationshipMounts},
	NodeTypeMessageQueue: {RelationshipCalls, RelationshipPublishesTo, RelationshipSubscribesTo},
	NodeTypeQueue:        {RelationshipCalls, RelationshipPublishesTo, RelationshipSubscribesTo},
	NodeTypeTopic:        {RelationshipCalls, RelationshipPublishesTo, RelationshipSubscribesTo},
	// CALLS on an instance is the VM-as-application case: on a VM stack the
	// meaningful dependency is whoever talks to the machine (VPC flow logs /
	// eBPF), not a workload layer that doesn't exist. App-typed callers count
	// as dependents; instance-typed callers (sibling VMs, k8s node ENI noise)
	// are not app types and therefore surface in InfrastructureDependents
	// with hop distance, never in the band.
	//
	// CONNECTED_TO / DEPENDS_ON are user-declared links to nodes declared outside
	// any account (a switch cabled to the instance, a job that depends on it).
	// CONNECTED_TO is undirected, so the walk follows it from either end.
	NodeTypeComputeInstance: {RelationshipRunsOn, RelationshipManages, RelationshipOwns, RelationshipCalls, RelationshipConnectedTo, RelationshipDependsOn},
	NodeTypeNode:            {RelationshipRunsOn, RelationshipManages, RelationshipOwns},
	NodeTypePV:              {RelationshipProvidesStorage, RelationshipIsBoundTo, RelationshipMounts},
	NodeTypePVC:             {RelationshipMounts, RelationshipIsBoundTo},
	NodeTypeK8sService:      {RelationshipExposes, RelationshipRoutesToService},
	NodeTypeLoadBalancer:    {RelationshipRoutesToBackend, RelationshipRoutesToService},
	NodeTypeWorkload:        {RelationshipCalls},
	NodeTypeService:         {RelationshipCalls},
}

// notImpactableTypes are node types that can be attached to a resource but can
// never be *impacted* by it failing. An instance's inbound edges include its
// owner (OWNS, from the ownership enricher) and the IaC stack that declares it
// (MANAGES), and both were reported as dependents — a live blast radius listed
// a person and a CloudFormation stack under "calls this directly", beside the
// two instances that genuinely do.
//
// Filtered by node type rather than by relationship: OWNS and MANAGES are
// meaningful inbound edges for a Kubernetes Node, where they reach the pods it
// runs. It is the destination type that is wrong here, not the edge.
//
// These stay in DependentsByType — the ownership and stack links are real and
// worth knowing — they are simply not blast radius.
var notImpactableTypes = map[NodeType]bool{
	NodeTypeUserAccount:     true, // a human owner
	NodeTypeUserGroup:       true, // an owning team
	NodeTypeInfraStack:      true, // the CloudFormation/Terraform stack that declares it
	NodeTypeServiceIdentity: true, // the IAM role it assumes
}

func canBeImpacted(t NodeType) bool { return !notImpactableTypes[t] }

// impactDepthDefaults overrides the default traversal depth (2) per seed type,
// used when the caller passes maxDepth <= 0. Storage needs three levels to
// cross PV and PVC before reaching the mounting workload.
var impactDepthDefaults = map[NodeType]int{
	NodeTypeStorage: 3,
}

// ImpactSeedNodeTypes returns the node types that have a defined blast-radius
// traversal, sorted for deterministic iteration.
//
// This is the authoritative answer to "what can be a blast-radius seed": a type
// is listed in impactRelationshipDefaults precisely because traversing from it
// means something. Plumbing (SecurityGroup, Subnet, VPC) is absent by design —
// seeding on a security group would report every instance attached to it as
// impacted. Callers that need to resolve an event onto a seed node should derive
// their candidate types from here rather than keeping a parallel list, so adding
// a traversal above is enough to make that type resolvable.
// The order is computed once: impactRelationshipDefaults is static, and callers
// sit on the event-resolution path. A copy is returned because the type is
// exported — a caller that sorted or truncated the shared slice would corrupt
// every later resolution.
var impactSeedNodeTypes = func() []NodeType {
	out := make([]NodeType, 0, len(impactRelationshipDefaults))
	for nodeType := range impactRelationshipDefaults {
		out = append(out, nodeType)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}()

func ImpactSeedNodeTypes() []NodeType {
	out := make([]NodeType, len(impactSeedNodeTypes))
	copy(out, impactSeedNodeTypes)
	return out
}

// fallbackImpactRelationships is used when the seed's node type has no specific
// mapping — the common dependency edges without traversing noise.
var fallbackImpactRelationships = []RelationshipType{
	RelationshipCalls, RelationshipRunsOn, RelationshipMounts, RelationshipConnectedTo, RelationshipDependsOn,
}

// downstreamRelationshipDefaults maps seed node types to the edge types whose
// source is the seed — what the seed itself depends on. Only application seeds
// get a downstream pass: for data-plane resources (databases, queues, compute)
// the blast radius is their callers, and what they depend on adds no context
// to a change recommendation.
var downstreamRelationshipDefaults = map[NodeType][]RelationshipType{
	NodeTypeWorkload:           {RelationshipCalls, RelationshipPublishesTo, RelationshipSubscribesTo},
	NodeTypeService:            {RelationshipCalls, RelationshipPublishesTo, RelationshipSubscribesTo},
	NodeTypePod:                {RelationshipCalls, RelationshipPublishesTo, RelationshipSubscribesTo},
	NodeTypeJob:                {RelationshipCalls, RelationshipPublishesTo, RelationshipSubscribesTo},
	NodeTypeCronJob:            {RelationshipCalls, RelationshipPublishesTo, RelationshipSubscribesTo},
	NodeTypeServerlessFunction: {RelationshipCalls, RelationshipPublishesTo, RelationshipSubscribesTo},
	// A load balancer is the one seed whose useful neighbourhood is entirely
	// downstream: nothing routes *to* it (its clients are outside the graph),
	// while everything it fronts hangs off its outgoing edges. Without this a
	// load-balancer alarm reports no topology at all — the upstream pass returns
	// nothing by construction.
	//
	// RelationshipRoutesTo is listed alongside the two K8s-shaped ingress types
	// because it is the edge AWS actually emits for ALB/NLB → EC2 target-group
	// membership (see sources/aws/loadbalancer.go buildLBTargetEdges); the
	// ROUTES_TO_BACKEND / ROUTES_TO_SERVICE pair alone never matches a cloud
	// load balancer.
	//
	// RelationshipCalls is here so the walk reaches the tier behind the front
	// door: an ALB alarm used to name the one instance it routes to and stop,
	// while the graph held that instance calling three more.
	//
	// It was excluded for a real reason — a balancer's backend calls back
	// through the balancer's own ENIs, which arrived as unresolved
	// ExternalService IP nodes, and an ALB was reported as depending on its own
	// two private IPs. That is fixed at the source now: the ENI resolver
	// classifies amazon-elb and nat_gateway interfaces, so those addresses
	// collapse onto the balancer and the NAT gateway instead of standing as bare
	// IPs. Re-excluding CALLS here is not the fix if they come back — check that
	// resolver first.
	//
	// Bounded by downstreamDependencyCap: one hop of routing plus one of calls
	// reaches 69 real resources on the busiest balancer measured, which is a
	// wall rather than a list of causes.
	NodeTypeLoadBalancer: {RelationshipRoutesTo, RelationshipRoutesToBackend, RelationshipRoutesToService, RelationshipCalls},
}

// downstreamDependencyTypes are the node types worth naming as something the
// seed depends on: the application set plus the data-plane resources a
// workload commonly calls into.
var downstreamDependencyTypes = func() map[NodeType]bool {
	m := map[NodeType]bool{
		NodeTypeDatabase:     true,
		NodeTypeCache:        true,
		NodeTypeMessageQueue: true,
		NodeTypeQueue:        true,
		NodeTypeTopic:        true,
		NodeTypeStorage:      true,
		// A VM is a dependency worth naming, not plumbing: on a cloud stack the
		// instance a load balancer fronts *is* the tier that serves the request,
		// and omitting it leaves an ALB alarm reporting nothing it depends on.
		// Safe to widen here because this set gates only what gets *named* as a
		// downstream dependency — DownstreamDependencies never feeds
		// DependentCount or ProductionDependents (the upstream/dependent side
		// that does uses appDependentTypes, deliberately left alone). The one
		// band interaction is deliberate and count-only: a DESTRUCTIVE change
		// refuses to soften while DownstreamCount > 0 (see safety_band.go and
		// docs/architecture-decisions.md).
		NodeTypeComputeInstance: true,
		// K8sService is the most common landing type for an AWS-LB → EKS
		// routing edge (aws_lb_k8s_enricher and both cross-account LB rules
		// target it); without it an ALB fronting a cluster names nothing at
		// all. Same band-safety argument as ComputeInstance above.
		NodeTypeK8sService: true,
	}
	for t := range appDependentTypes {
		m[t] = true
	}
	return m
}()

// appDependentTypes are the node types that count as an application-level
// dependent for the headline blast-radius count. Infrastructure intermediates
// (Node, Namespace, PV) may be traversed to reach these but are not themselves
// "services that break".
var appDependentTypes = map[NodeType]bool{
	NodeTypeService:            true,
	NodeTypeWorkload:           true,
	NodeTypePod:                true,
	NodeTypeServerlessFunction: true,
	NodeTypeExternalService:    true,
	NodeTypeJob:                true,
	NodeTypeCronJob:            true,
}

// defaultImpactRelationshipStrings returns the default dependency relationship
// types for a seed node type, as strings for the traversal API.
func defaultImpactRelationshipStrings(nodeType NodeType) []string {
	rels, ok := impactRelationshipDefaults[nodeType]
	if !ok {
		rels = fallbackImpactRelationships
	}
	out := make([]string, len(rels))
	for i, r := range rels {
		out[i] = string(r)
	}
	return out
}

// downstreamRelationshipStrings returns the downstream relationship types for
// a seed node type, empty when the type gets no downstream pass.
func downstreamRelationshipStrings(nodeType NodeType) []string {
	rels := downstreamRelationshipDefaults[nodeType]
	out := make([]string, len(rels))
	for i, r := range rels {
		out[i] = string(r)
	}
	return out
}

// maxImpactNodes caps how many discovered nodes a single impact traversal
// processes (either direction); the upstream pass reports overflow via
// Truncated.
const maxImpactNodes = 500

// downstreamDependencyCap bounds what gets NAMED as something the seed depends
// on. The traversal is already bounded by maxImpactNodes; this bounds the
// answer, which is a different problem: "possible cause to check" is a list an
// operator reads during an incident, and past a screenful it stops being a
// shortlist. Measured across the load balancers on one tenant, a routing hop
// plus a calls hop reaches 6, 6, 47 and 69 real resources — the last two being
// a shared ingress and a busy ALB. sortImpactedServices already puts internal
// before external and closest first, so the kept slice is the useful end.
const downstreamDependencyCap = 15

// GetImpactedServices computes the blast radius of a resource node: the
// application-level dependents that rely on it and could be affected if it is
// rightsized, moved, or removed. It is the structural primitive behind
// recommendation safety scoring — core returns dependents plus an honest coverage
// signal, and the recommendation layer derives the user-facing safety band from
// it (kept out of core on purpose).
//
// Traversal is always upstream: a dependent is the source of a CALLS / RUNS_ON /
// MOUNTS / ... edge whose destination is the resource. relationshipTypes defaults
// per seed type when empty; maxDepth defaults to 2 and is clamped to 3.
// Application seeds additionally get a one-hop downstream pass (what the seed
// itself calls / publishes to / subscribes to), surfaced as
// DownstreamDependencies — context that never feeds DependentCount or the
// safety band.
//
// Known limitation (tracked for follow-up): reaching workloads behind a
// ComputeInstance/Node depends on persisted RUNS_ON/OWNS edges; synthesized pods
// are not walked here, so ComputeInstance coverage can be partial — which the
// CoverageConfidence signal reflects rather than hides.
func (s *Service) GetImpactedServices(tenantID, nodeID string, relationshipTypes []string, maxDepth int) (*ImpactSummary, error) {
	if tenantID == "" || nodeID == "" {
		return nil, fmt.Errorf("tenantID and nodeID are required")
	}
	// Depth defaulting is seed-aware (impactDepthDefaults), so it waits for the
	// seed fetch below; the clamp applies to caller-supplied values right away.
	if maxDepth > 3 {
		maxDepth = 3
	}

	// Resolve the seed first: an absent node means impact is unknown, not zero —
	// callers must not read that as "safe".
	seedNodes, err := s.fetchNodesByIDs(tenantID, []string{nodeID})
	if err != nil {
		return nil, fmt.Errorf("fetch seed node %s: %w", nodeID, err)
	}
	if len(seedNodes) == 0 {
		return &ImpactSummary{
			SeedNodeID:         nodeID,
			DependentsByType:   map[NodeType]int{},
			Dependents:         []ImpactedService{},
			CoverageConfidence: CoverageNone,
		}, nil
	}
	seed := seedNodes[0]

	// Defense in depth: the traversal helpers resolve by globally-unique node ID,
	// but enforce the caller's tenant explicitly so this entry point can never
	// surface another tenant's resource.
	if seed.TenantID != tenantID {
		return &ImpactSummary{
			SeedNodeID:         nodeID,
			DependentsByType:   map[NodeType]int{},
			Dependents:         []ImpactedService{},
			CoverageConfidence: CoverageNone,
		}, nil
	}

	if maxDepth <= 0 {
		maxDepth = 2
		if d, ok := impactDepthDefaults[seed.NodeType]; ok {
			maxDepth = d
		}
	}

	relTypes := relationshipTypes
	if len(relTypes) == 0 {
		relTypes = defaultImpactRelationshipStrings(seed.NodeType)
	}

	// Per-account environment tiers, the fallback for dependents whose node
	// carries no environment attribute of its own. Fail open: environment is an
	// enrichment, so a lookup failure degrades to "environment unknown"
	// (EnvironmentResolved stays false) rather than killing the traversal.
	accountEnv, err := s.loadAccountEnvs(tenantID)
	if err != nil {
		s.logger.Warn("account environment lookup failed; blast radius proceeds without environment resolution",
			"tenant_id", tenantID, "error", err)
		accountEnv = map[string]string{}
	}

	// Curated criticality tiers for the same accounts. Fails open like the
	// environment lookup: an enrichment miss must not cost the caller its blast
	// radius, and criticalityResolved records whether the tiers were actually
	// read so an absent tier is never mistaken for a curated "ordinary".
	accountIDs := make([]string, 0, len(accountEnv))
	for id := range accountEnv {
		accountIDs = append(accountIDs, id)
	}
	criticality, err := s.loadWorkloadCriticality(accountIDs)
	criticalityResolved := err == nil
	if err != nil {
		s.logger.Warn("workload criticality lookup failed; blast radius proceeds without criticality",
			"tenant_id", tenantID, "error", err)
		criticality = map[string]string{}
	}

	// A host's SAME_AS twins (a self-hosted VM and its cloud instance) are one
	// machine, so they all seed the walk at depth 0: a blast radius started on
	// any of them reaches the same dependents, and none of them is reported as
	// a dependent of itself.
	seeds := []string{nodeID}
	if seed.NodeType == NodeTypeComputeInstance {
		seeds = s.sameAsClosure(tenantID, nodeID)
	}

	discoveredIDs, _, nodeMinDepth, err := s.discoverBFS(seeds, traverseOptions{
		Direction:         TraverseDirectionUpstream,
		Levels:            maxDepth,
		RelationshipTypes: relTypes,
	})
	if err != nil {
		return nil, fmt.Errorf("impact traversal for %s: %w", nodeID, err)
	}

	truncated := false
	if len(discoveredIDs) > maxImpactNodes {
		discoveredIDs = discoveredIDs[:maxImpactNodes]
		truncated = true
	}

	nodes, err := s.fetchNodesByIDs(tenantID, discoveredIDs)
	if err != nil {
		return nil, fmt.Errorf("fetch impacted nodes: %w", err)
	}
	// Keep only same-tenant nodes and re-scope the edge fetch to them, so a node
	// ID that somehow resolves cross-tenant cannot leak into the result.
	nodes = filterNodesByTenant(nodes, tenantID)
	discoveredIDs = nodeIDsOf(nodes)

	edges, err := s.fetchEdgesBetweenNodesFiltered(discoveredIDs, relTypes)
	if err != nil {
		return nil, fmt.Errorf("fetch impact edges: %w", err)
	}

	summary := summarizeImpact(nodeID, seed.NodeType, nodes, edges, nodeMinDepth, accountEnv, criticality)
	summary.Truncated = truncated
	summary.EnvironmentResolved = len(accountEnv) > 0
	summary.CriticalityResolved = criticalityResolved

	if downRels := downstreamRelationshipStrings(seed.NodeType); len(downRels) > 0 {
		downstream, err := s.traverseDownstreamDependencies(tenantID, nodeID, downRels, maxDepth, accountEnv, criticality)
		if err != nil {
			return nil, err
		}
		if len(downstream) > downstreamDependencyCap {
			// Sorted by summarizeDownstream, so this keeps the closest and the
			// named ones and drops the tail.
			downstream = downstream[:downstreamDependencyCap]
			summary.DownstreamTruncated = true
		}
		summary.DownstreamDependencies = downstream
		summary.DownstreamCount = len(downstream)
	}

	// A volume's dependent instance sits on an OUTGOING edge (Storage
	// --HOSTED_ON--> ComputeInstance is how both EBS and GCP-PD model
	// attachment), invisible to the upstream walk. Resolve it with a targeted
	// one-hop fetch into InfrastructureDependents — reported, never counted in
	// the band's DependentCount (an instance is not an app caller), but the
	// destructive-change floor in the recommendation layer refuses to soften
	// while anything at all is attached. Depth is deliberately 1: HOSTED_ON is
	// a non-selective legacy type (instances are HOSTED_ON subnets/VPCs too),
	// so one more hop would drag networking plumbing into the report.
	if seed.NodeType == NodeTypeStorage {
		attached, err := s.attachedInstanceDependents(tenantID, nodeID, accountEnv, criticality)
		if err != nil {
			return nil, err
		}
		if len(attached) > 0 {
			summary.InfrastructureDependents = append(summary.InfrastructureDependents, attached...)
			sortImpactedServices(summary.InfrastructureDependents)
			summary.InfrastructureCount = len(summary.InfrastructureDependents)
		}
	}

	// Instance/Node seeds get a hosted-workload rollup from live pod placement:
	// workloads (with pod counts), not raw replicas. A separate list by design —
	// a hosted workload reschedules rather than breaks, so it must not inflate
	// DependentCount (see the HostedWorkloads field comment).
	if seed.NodeType == NodeTypeComputeInstance || seed.NodeType == NodeTypeNode {
		hosted, err := s.hostedWorkloadDependents(seed, nodes, nodeMinDepth, accountEnv, criticality)
		if err != nil {
			return nil, err
		}
		summary.HostedWorkloads = hosted
		summary.HostedWorkloadCount = len(hosted)
	}

	// Upgrade low → observed when an active traffic signal demonstrably watches
	// this resource: an edge touching the seed, or — for cluster-scoped seeds
	// only — any flow-asserted edge in its cloud account. This is what lets a
	// single-source tenant reach an honest "no callers" verdict instead of a
	// permanent "low".
	if summary.CoverageConfidence == CoverageLow {
		observed := false
		for _, id := range seeds {
			if hasSeedFlowEvidence(id, edges, summary.DownstreamDependencies) {
				observed = true
				break
			}
		}
		if !observed && seedAccountIsClusterScoped(seed) {
			observed, err = s.accountHasFlowObservedEdges(tenantID, seed.CloudAccountID)
			if err != nil {
				return nil, err
			}
		}
		if observed {
			summary.CoverageConfidence = CoverageObserved
		}
	}
	return &summary, nil
}

// sameAsClosureCap bounds the twins added per seed. A host has one cloud
// instance node per account it is onboarded in, plus one self-hosted VM node per
// VM account that scanned it; anything near this size is a data problem.
const sameAsClosureCap = 16

// sameAsClosure returns the seed and every ComputeInstance joined to it by
// SAME_AS, transitively: the self-hosted VM node and each cloud instance node
// for the same machine (sources/selfhosted). The seed comes first.
func (s *Service) sameAsClosure(tenantID, seedID string) []string {
	return s.withSameAsTwins(tenantID, []string{seedID})
}

// withSameAsTwins returns the seeds, in order, followed by every ComputeInstance
// joined to any of them by SAME_AS, transitively — a host's self-hosted VM node
// and its cloud instance nodes are one machine, so a walk from any of them
// starts from all of them. One batched walk for all seeds; a seed with no twins
// costs one indexed edge lookup. A lookup failure degrades to the seeds alone,
// the walk they had before twins.
func (s *Service) withSameAsTwins(tenantID string, seeds []string) []string {
	if len(seeds) == 0 {
		return seeds
	}
	ids, _, depth, err := s.discoverBFS(seeds, traverseOptions{
		Direction:         TraverseDirectionBoth,
		Levels:            3,
		RelationshipTypes: []string{string(RelationshipSameAs)},
		IncludeNodeTypes:  []NodeType{NodeTypeComputeInstance},
		TenantID:          tenantID,
		ExpandSameAsTwins: true,
	})
	if err != nil {
		s.logger.Warn("same-as closure failed; walking from the seeds alone",
			"seed_count", len(seeds), "error", err)
		return seeds
	}
	isSeed := make(map[string]bool, len(seeds))
	for _, id := range seeds {
		isSeed[id] = true
	}
	twins := make([]string, 0, len(ids))
	for _, id := range ids {
		if !isSeed[id] {
			twins = append(twins, id)
		}
	}
	if len(twins) == 0 {
		return seeds
	}
	sort.Slice(twins, func(i, j int) bool {
		if depth[twins[i]] != depth[twins[j]] {
			return depth[twins[i]] < depth[twins[j]]
		}
		return twins[i] < twins[j]
	})
	if limit := sameAsClosureCap * len(seeds); len(twins) > limit {
		twins = twins[:limit]
	}
	return append(append(make([]string, 0, len(seeds)+len(twins)), seeds...), twins...)
}

// isTraversalSeed reports whether discoverBFS started from id: seeds, and only
// seeds, sit at depth 0.
func isTraversalSeed(nodeMinDepth map[string]int, id string) bool {
	d, ok := nodeMinDepth[id]
	return ok && d == 0
}

// seedAccountIsClusterScoped reports whether the seed's cloud account maps to
// a single observable scope. k8s-sourced nodes live in per-cluster accounts
// (one cluster == one account row), so account-level flow evidence means the
// seed's own cluster is watched. Cloud-sourced resources live in provider
// accounts that may span several clusters plus uninstrumented callers (VMs,
// external apps) — account-level evidence there could vouch for resources the
// signal never watched, so they get no fallback and rely on seed-adjacent
// evidence alone.
func seedAccountIsClusterScoped(seed *DbNode) bool {
	return seed != nil && seed.Source == "k8s"
}

// hasSeedFlowEvidence reports whether an active traffic signal asserted any
// edge touching the seed — an upstream dependency edge incident to it, or a
// downstream dependency attributed to a flow source. Either way the signal
// demonstrably watches this resource, so finding no callers is evidence of
// absence rather than absence of evidence.
func hasSeedFlowEvidence(seedID string, upstreamEdges []*DbEdge, downstream []ImpactedService) bool {
	for _, e := range upstreamEdges {
		if e == nil || (e.SourceNodeID != seedID && e.DestinationNodeID != seedID) {
			continue
		}
		if edgeHasFlowSource(e) {
			return true
		}
	}
	for _, d := range downstream {
		// Only dependencies one hop away vouch for the seed: their attributed
		// edge touches it. Deeper entries exist since the downstream walk went
		// multi-hop, and a flow-asserted edge between hop 1 and hop 2 (e.g.
		// product-catalog -> postgres) says nothing about whether the seed's
		// own edges are watched.
		if d.HopsAway != 1 {
			continue
		}
		for _, s := range d.Sources {
			if flowObservationSources[s] {
				return true
			}
		}
	}
	return false
}

// edgeHasFlowSource reports whether any asserting source of the edge is an
// active traffic signal, falling back to the winning Source for edges
// predating the contributing_sources column.
func edgeHasFlowSource(e *DbEdge) bool {
	for _, cs := range e.ContributingSources {
		if flowObservationSources[cs.Source] {
			return true
		}
	}
	return len(e.ContributingSources) == 0 && flowObservationSources[e.Source]
}

// accountHasFlowObservedEdges reports whether any active flow signal produced
// an edge in this tenant+account — the scope-level fallback: with the account
// under observation, a resource nothing points at is meaningfully
// unreferenced. Account-scoped on purpose: a monitored cluster in one account
// must not vouch for resources in an unmonitored one.
func (s *Service) accountHasFlowObservedEdges(tenantID, accountID string) (bool, error) {
	if accountID == "" {
		return false, nil
	}
	sources := make([]string, 0, len(flowObservationSources))
	for src := range flowObservationSources {
		sources = append(sources, src)
	}
	sort.Strings(sources)
	// `source` holds only the winning source after dedup (k8s outranks flow
	// sources), so contributing_sources is probed too — as one explicit @>
	// clause per source rather than `@> ANY(...)`, which GIN indexes cannot
	// serve (no ScalarArrayOpExpr support; ANY would decay to scanning the
	// tenant's edges).
	conds := []string{"source = ANY($3::text[])"}
	args := []interface{}{tenantID, accountID, pq.Array(sources)}
	for _, src := range sources {
		conds = append(conds, fmt.Sprintf("contributing_sources @> $%d::jsonb", len(args)+1))
		args = append(args, fmt.Sprintf(`[{"source": %q}]`, src))
	}
	query := fmt.Sprintf(`
		SELECT EXISTS (
			SELECT 1 FROM knowledge_graph_edge
			WHERE tenant_id = $1
			  AND cloud_account_id = $2
			  AND is_active = true
			  AND level = 'Tenant'
			  AND (%s)
		)`, strings.Join(conds, " OR "))
	row, err := s.dbManager.QueryRow(query, args...)
	if err != nil {
		return false, fmt.Errorf("flow-observation probe for account %s: %w", accountID, err)
	}
	var exists bool
	if err := row.Scan(&exists); err != nil {
		return false, fmt.Errorf("scan flow-observation probe for account %s: %w", accountID, err)
	}
	return exists, nil
}

// attachedInstanceDependents resolves the compute instance(s) a volume seed is
// attached to — one hop over the seed's outgoing HOSTED_ON edges — as
// InfrastructureDependents entries. Attribution is set directly (the edges are
// fetched here, not through the BFS attribution layer) and these edges are
// deliberately kept out of coverage grading: attachment is static metadata and
// must not mint "well-observed".
func (s *Service) attachedInstanceDependents(tenantID, seedID string, accountEnv, criticality map[string]string) ([]ImpactedService, error) {
	relTypes := []string{string(RelationshipHostedOn)}
	discoveredIDs, _, depths, err := s.discoverBFS([]string{seedID}, traverseOptions{
		Direction:         TraverseDirectionDownstream,
		Levels:            1,
		RelationshipTypes: relTypes,
	})
	if err != nil {
		return nil, fmt.Errorf("attachment traversal for %s: %w", seedID, err)
	}
	nodes, err := s.fetchNodesByIDs(tenantID, discoveredIDs)
	if err != nil {
		return nil, fmt.Errorf("fetch attached nodes: %w", err)
	}
	nodes = filterNodesByTenant(nodes, tenantID)
	edges, err := s.fetchEdgesBetweenNodesFiltered(nodeIDsOf(nodes), relTypes)
	if err != nil {
		return nil, fmt.Errorf("fetch attachment edges: %w", err)
	}
	attribution := attributeConnectingEdges(edges, depths, TraverseDirectionDownstream)

	var out []ImpactedService
	for _, n := range nodes {
		if n == nil || n.ID == seedID || n.NodeType != NodeTypeComputeInstance {
			continue
		}
		att := attribution[n.ID]
		out = append(out, ImpactedService{
			NodeID:       n.ID,
			Name:         impactNodeName(n),
			ResourceID:   impactNodeAttr(n, "resource_id"),
			NodeType:     n.NodeType,
			Environment:  resolveNodeEnvironment(n, accountEnv),
			Criticality:  resolveNodeCriticality(n, criticality),
			HopsAway:     1,
			AppHopsAway:  1,
			Relationship: att.relationship,
			Sources:      att.sources,
		})
	}
	return out, nil
}

// hostedWorkloadDependents rolls live pod placement (k8s_pods) up to workloads
// for an instance/node seed: for the seed itself when it is a k8s Node, or for
// every k8s Node discovered by the upstream traversal when the seed is a cloud
// instance. Two batched queries total (one placement GROUP BY, one workload
// entity lookup) regardless of node count. Workload groups whose entity is not
// in the graph (unsupported owner kinds) still surface by identity; standalone
// pods (no owning workload) are not rolled up — they remain visible through
// the regular traversal wherever they exist as graph nodes.
func (s *Service) hostedWorkloadDependents(seed *DbNode, traversed []*DbNode, nodeMinDepth map[string]int, accountEnv, criticality map[string]string) ([]ImpactedService, error) {
	if s.podSynth == nil {
		return nil, nil
	}
	// Collect the k8s Node entities to roll up, with their hop distance from
	// the seed (a workload sits one hop past its node).
	type nodeRef struct {
		node *DbNode
		hops int
	}
	var nodeRefs []nodeRef
	if seed.NodeType == NodeTypeNode {
		nodeRefs = append(nodeRefs, nodeRef{node: seed, hops: 0})
	}
	for _, n := range traversed {
		if n != nil && n.ID != seed.ID && n.NodeType == NodeTypeNode {
			nodeRefs = append(nodeRefs, nodeRef{node: n, hops: nodeMinDepth[n.ID]})
		}
	}
	if len(nodeRefs) == 0 {
		return nil, nil
	}

	// k8s Nodes live in per-cluster accounts; group per (tenant, account) so
	// the placement query stays correctly scoped (a cloud-instance seed's own
	// account differs from its cluster's).
	type scopeKey struct{ tenantID, accountID string }
	byScope := map[scopeKey][]nodeRef{}
	for _, ref := range nodeRefs {
		if ref.node.TenantID == "" || ref.node.CloudAccountID == "" {
			continue
		}
		k := scopeKey{ref.node.TenantID, ref.node.CloudAccountID}
		byScope[k] = append(byScope[k], ref)
	}

	var out []ImpactedService
	for scope, refs := range byScope {
		names := make([]string, 0, len(refs))
		hopsByNodeName := map[string]int{}
		for _, ref := range refs {
			name, _ := ref.node.Properties["name"].(string)
			if name == "" {
				continue
			}
			names = append(names, name)
			if prev, ok := hopsByNodeName[name]; !ok || ref.hops < prev {
				hopsByNodeName[name] = ref.hops
			}
		}
		if len(names) == 0 {
			continue
		}
		rollups, err := s.podSynth.WorkloadRollupForNodes(scope.tenantID, scope.accountID, names)
		if err != nil {
			return nil, fmt.Errorf("hosted workload rollup: %w", err)
		}
		if len(rollups) == 0 {
			continue
		}
		entities, err := s.podSynth.WorkloadEntitiesByIdentity(scope.tenantID, scope.accountID, rollups)
		if err != nil {
			return nil, fmt.Errorf("hosted workload entity lookup: %w", err)
		}
		for _, r := range rollups {
			entry := ImpactedService{
				Name:      r.WorkloadName,
				NodeType:  NodeTypeWorkload,
				Namespace: r.Namespace,
				HopsAway:  hopsByNodeName[r.NodeName] + 1,
				// A workload sits on its node, and a node is infrastructure: the
				// rollup is one application hop whichever seed reached it.
				AppHopsAway:  1,
				Relationship: RelationshipRunsOn,
				Sources:      []string{"k8s"},
				PodCount:     r.PodCount,
				Environment:  accountEnv[scope.accountID],
			}
			if wl := entities[r.identityKey()]; wl != nil {
				entry.NodeID = wl.ID
				entry.Name = impactNodeName(wl)
				entry.ResourceID = impactNodeAttr(wl, "resource_id")
				entry.Environment = resolveNodeEnvironment(wl, accountEnv)
				entry.Criticality = resolveNodeCriticality(wl, criticality)
			}
			out = append(out, entry)
		}
	}
	sortImpactedServices(out)
	return out, nil
}

// traverseDownstreamDependencies walks in the opposite direction — edges whose
// source is the seed — to name what the seed itself depends on. It walks to the
// same maxDepth as the dependents traversal: for change-safety a dependency's
// own dependencies are unaffected by changing the seed, but for cause
// attribution the propagation is real in this direction too — a failing
// transitive dependency (frontend → product-catalog → postgres) breaks the
// seed, and a depth-1 list hid exactly those roots from the incident cause
// lane while the depth-2 dependents walk showed the seed from the root's side.
func (s *Service) traverseDownstreamDependencies(tenantID, nodeID string, relTypes []string, maxDepth int, accountEnv, criticality map[string]string) ([]ImpactedService, error) {
	discoveredIDs, _, nodeMinDepth, err := s.discoverBFS([]string{nodeID}, traverseOptions{
		Direction:         TraverseDirectionDownstream,
		Levels:            maxDepth,
		RelationshipTypes: relTypes,
	})
	if err != nil {
		return nil, fmt.Errorf("downstream traversal for %s: %w", nodeID, err)
	}
	if len(discoveredIDs) > maxImpactNodes {
		discoveredIDs = discoveredIDs[:maxImpactNodes]
	}
	nodes, err := s.fetchNodesByIDs(tenantID, discoveredIDs)
	if err != nil {
		return nil, fmt.Errorf("fetch downstream nodes: %w", err)
	}
	nodes = filterNodesByTenant(nodes, tenantID)
	edges, err := s.fetchEdgesBetweenNodesFiltered(nodeIDsOf(nodes), relTypes)
	if err != nil {
		return nil, fmt.Errorf("fetch downstream edges: %w", err)
	}
	return summarizeDownstream(nodeID, nodes, edges, nodeMinDepth, accountEnv, criticality), nil
}

// summarizeImpact is the pure (DB-free) aggregation behind GetImpactedServices:
// given the traversed nodes/edges it rolls up the application-level dependents,
// production exposure, and a coverage-confidence signal. Kept separate so the
// logic is unit-testable without a live graph. accountEnv is required (pass an
// empty map for no fallback) so no caller can silently opt out of environment
// resolution — the always-zero prod count this replaces came from exactly that.
func summarizeImpact(seedID string, seedType NodeType, nodes []*DbNode, edges []*DbEdge, nodeMinDepth map[string]int, accountEnv, criticality map[string]string) ImpactSummary {
	summary := ImpactSummary{
		SeedNodeID:       seedID,
		SeedNodeType:     seedType,
		DependentsByType: map[NodeType]int{},
		Dependents:       []ImpactedService{},
	}

	attribution := attributeConnectingEdges(edges, nodeMinDepth, TraverseDirectionUpstream)
	appHops := appHopDistances(seedID, nodes, edges, nodeMinDepth, TraverseDirectionUpstream, appDependentTypes)
	for _, n := range nodes {
		if n == nil || n.ID == seedID || isTraversalSeed(nodeMinDepth, n.ID) || !canBeImpacted(n.NodeType) {
			continue
		}
		summary.DependentsByType[n.NodeType]++
		if !appDependentTypes[n.NodeType] {
			att := attribution[n.ID]
			summary.InfrastructureDependents = append(summary.InfrastructureDependents, ImpactedService{
				NodeID:       n.ID,
				Name:         impactNodeName(n),
				ResourceID:   impactNodeAttr(n, "resource_id"),
				NodeType:     n.NodeType,
				Namespace:    impactNodeAttr(n, "namespace"),
				Environment:  resolveNodeEnvironment(n, accountEnv),
				Criticality:  resolveNodeCriticality(n, criticality),
				HopsAway:     nodeMinDepth[n.ID],
				AppHopsAway:  appHops[n.ID],
				Relationship: att.relationship,
				Sources:      att.sources,
			})
			continue
		}
		env := resolveNodeEnvironment(n, accountEnv)
		att := attribution[n.ID]
		var lastObserved time.Time
		if nodeMinDepth[n.ID] == 1 {
			lastObserved = att.lastObserved
		}
		summary.Dependents = append(summary.Dependents, ImpactedService{
			NodeID:         n.ID,
			Name:           impactNodeName(n),
			ResourceID:     impactNodeAttr(n, "resource_id"),
			NodeType:       n.NodeType,
			Namespace:      impactNodeAttr(n, "namespace"),
			Environment:    env,
			Criticality:    resolveNodeCriticality(n, criticality),
			LastObservedAt: lastObserved,
			HopsAway:       nodeMinDepth[n.ID],
			AppHopsAway:    appHops[n.ID],
			Relationship:   att.relationship,
			Sources:        att.sources,
		})
		summary.DependentCount++
		if isProdEnv(env) {
			summary.ProductionDependents++
		}
	}

	sortImpactedServices(summary.Dependents)
	sortImpactedServices(summary.InfrastructureDependents)
	summary.InfrastructureCount = len(summary.InfrastructureDependents)
	summary.CoverageConfidence = coverageFromEdges(edges)
	return summary
}

// summarizeDownstream is the pure aggregation for the downstream pass: the
// one-hop nodes the seed depends on, with edge attribution. No coverage or
// production rollup — downstream is context only. accountEnv follows the same
// required-argument contract as summarizeImpact.
func summarizeDownstream(seedID string, nodes []*DbNode, edges []*DbEdge, nodeMinDepth map[string]int, accountEnv, criticality map[string]string) []ImpactedService {
	attribution := attributeConnectingEdges(edges, nodeMinDepth, TraverseDirectionDownstream)
	// The downstream list names a wider set than the upstream one (a database a
	// workload calls is a dependency worth naming), so that set is what counts
	// as an application hop here.
	appHops := appHopDistances(seedID, nodes, edges, nodeMinDepth, TraverseDirectionDownstream, downstreamDependencyTypes)
	deps := []ImpactedService{}
	for _, n := range nodes {
		if n == nil || n.ID == seedID || !downstreamDependencyTypes[n.NodeType] {
			continue
		}
		if isUnresolvedVPCAddress(n) {
			continue
		}
		att := attribution[n.ID]
		deps = append(deps, ImpactedService{
			NodeID:       n.ID,
			Name:         impactNodeName(n),
			ResourceID:   impactNodeAttr(n, "resource_id"),
			NodeType:     n.NodeType,
			Namespace:    impactNodeAttr(n, "namespace"),
			Environment:  resolveNodeEnvironment(n, accountEnv),
			Criticality:  resolveNodeCriticality(n, criticality),
			HopsAway:     nodeMinDepth[n.ID],
			AppHopsAway:  appHops[n.ID],
			Relationship: att.relationship,
			Sources:      att.sources,
		})
	}
	sortImpactedServices(deps)
	return deps
}

// UnresolvedVPCAddressSubtype marks an ExternalService the VPC flow source
// minted for an address it could not identify (set alongside is_sync_gap in
// flow_sources/vpc_flowlogs_flow_source.go).
const UnresolvedVPCAddressSubtype = "vpc-unresolved-ip"

// isUnresolvedVPCAddress reports whether a node is an address we failed to put a
// name to, rather than something the operator can act on.
//
// These are kept in the graph deliberately — they are evidence that traffic
// exists, and the ENI resolver turns some of them into real resources on a later
// build — but naming one under "possible cause to check" asks an operator to
// investigate a bare private IP. The resolver reclaims only the addresses that
// still have an ENI behind them: of 223 such nodes on one tenant, 210 match no
// interface at all, so this is not a gap that closes on its own.
//
// Downstream only. The dependents side feeds DependentCount, ProductionDependents
// and the FinOps safety band, and an unresolved caller there is still a caller —
// hiding it would understate a blast radius rather than tidy a list.
func isUnresolvedVPCAddress(n *DbNode) bool {
	if n == nil || n.NodeType != NodeTypeExternalService {
		return false
	}
	return impactNodeAttr(n, "subtype") == UnresolvedVPCAddressSubtype
}

// sortImpactedServices orders internal dependents before unresolved external
// callers (ExternalService nodes are bare IPs nobody can act on), then
// closest-first, then by name — so bounded consumers keep the most relevant
// slice and the UI leads with named services.
//
// "Closest" is application hops first and edge count only as a tiebreak. Every
// consumer that keeps a prefix of this list — the downstream cap below, the 50
// the recommendation layer persists — would otherwise measure closeness in
// edges and could drop a dependent that relies on the resource directly in
// favour of a transitive one that happens to sit fewer edges away.
func sortImpactedServices(deps []ImpactedService) {
	sort.Slice(deps, func(i, j int) bool {
		iExternal := deps[i].NodeType == NodeTypeExternalService
		jExternal := deps[j].NodeType == NodeTypeExternalService
		if iExternal != jExternal {
			return !iExternal
		}
		if deps[i].AppHopsAway != deps[j].AppHopsAway {
			return deps[i].AppHopsAway < deps[j].AppHopsAway
		}
		if deps[i].HopsAway != deps[j].HopsAway {
			return deps[i].HopsAway < deps[j].HopsAway
		}
		return deps[i].Name < deps[j].Name
	})
}

// connectingEdgeAttribution is the per-node provenance rollup derived from the
// edge(s) linking a discovered node one hop toward the seed.
type connectingEdgeAttribution struct {
	relationship RelationshipType
	sources      []string
	// lastObserved is the freshest flow-source last_seen_at across the
	// connecting edges; zero when only static sources assert them.
	lastObserved time.Time
}

// attributeConnectingEdges maps each discovered node to the relationship and
// discovery sources of its connecting edge(s) — for upstream traversal the
// node is the edge's source stepping to a destination one BFS layer closer to
// the seed; downstream is the mirror. Sibling edges (same-depth endpoints) are
// ignored. When several edges connect the same node, the best-corroborated one
// names the relationship (ties broken lexically so attribution is
// deterministic) and sources are unioned across all of them.
// orientTowardSeed returns the edge's endpoint farther from the seed and the
// one a BFS layer closer to it, for an edge that connects consecutive layers
// in the walk's direction. An undirected edge (CONNECTED_TO) may connect them
// either way round.
func orientTowardSeed(e *DbEdge, direction TraverseDirection, nodeMinDepth map[string]int) (nodeID, towardSeedID string, ok bool) {
	nodeID, towardSeedID = e.SourceNodeID, e.DestinationNodeID
	if direction == TraverseDirectionDownstream {
		nodeID, towardSeedID = e.DestinationNodeID, e.SourceNodeID
	}
	layered := func(far, near string) bool {
		farDepth, ok := nodeMinDepth[far]
		if !ok {
			return false
		}
		nearDepth, ok := nodeMinDepth[near]
		return ok && nearDepth == farDepth-1
	}
	if layered(nodeID, towardSeedID) {
		return nodeID, towardSeedID, true
	}
	if IsUndirectedRelationship(e.RelationshipType) && layered(towardSeedID, nodeID) {
		return towardSeedID, nodeID, true
	}
	return "", "", false
}

func attributeConnectingEdges(edges []*DbEdge, nodeMinDepth map[string]int, direction TraverseDirection) map[string]connectingEdgeAttribution {
	best := map[string]*DbEdge{}
	sourceSets := map[string]map[string]struct{}{}
	lastObserved := map[string]time.Time{}
	for _, e := range edges {
		if e == nil {
			continue
		}
		nodeID, _, ok := orientTowardSeed(e, direction, nodeMinDepth)
		if !ok {
			continue
		}
		set := sourceSets[nodeID]
		if set == nil {
			set = map[string]struct{}{}
			sourceSets[nodeID] = set
		}
		for _, cs := range e.ContributingSources {
			if cs.Source != "" {
				set[cs.Source] = struct{}{}
			}
			if flowObservationSources[cs.Source] && cs.LastSeenAt.After(lastObserved[nodeID]) {
				lastObserved[nodeID] = cs.LastSeenAt
			}
		}
		// Edges predating the contributing_sources column fall back to the
		// winning source so provenance is never silently empty.
		if len(e.ContributingSources) == 0 && e.Source != "" {
			set[e.Source] = struct{}{}
		}
		if cur, ok := best[nodeID]; !ok || betterConnectingEdge(e, cur) {
			best[nodeID] = e
		}
	}
	out := make(map[string]connectingEdgeAttribution, len(best))
	for id, e := range best {
		sources := make([]string, 0, len(sourceSets[id]))
		for s := range sourceSets[id] {
			sources = append(sources, s)
		}
		sort.Strings(sources)
		out[id] = connectingEdgeAttribution{relationship: e.RelationshipType, sources: sources, lastObserved: lastObserved[id]}
	}
	return out
}

// appHopDistances measures every discovered node's distance from the seed in
// application hops rather than graph edges: a step onto a node in hopTypes costs
// one, a step through anything else — the infrastructure intermediates the graph
// models, a Node or a PV or a PVC — costs nothing. hopTypes is the caller's
// definition of "an application" for this direction, which differs between the
// two passes (see downstreamDependencyTypes).
//
// Edge pairing matches attributeConnectingEdges: a node connects through edges
// whose other endpoint sits exactly one BFS layer closer to the seed, so
// processing nodes shallowest-first means a node's neighbours are always
// resolved before it. A node no such edge reaches — possible when the edge fetch
// is capped — falls back to its raw BFS depth, which never understates how far
// away it is.
func appHopDistances(seedID string, nodes []*DbNode, edges []*DbEdge, nodeMinDepth map[string]int, direction TraverseDirection, hopTypes map[NodeType]bool) map[string]int {
	typeByID := make(map[string]NodeType, len(nodes))
	for _, n := range nodes {
		if n != nil {
			typeByID[n.ID] = n.NodeType
		}
	}

	toward := map[string][]string{}
	for _, e := range edges {
		if e == nil {
			continue
		}
		nodeID, towardSeedID, ok := orientTowardSeed(e, direction, nodeMinDepth)
		if !ok {
			continue
		}
		toward[nodeID] = append(toward[nodeID], towardSeedID)
	}

	ordered := make([]string, 0, len(nodeMinDepth))
	for id := range nodeMinDepth {
		ordered = append(ordered, id)
	}
	sort.Slice(ordered, func(i, j int) bool { return nodeMinDepth[ordered[i]] < nodeMinDepth[ordered[j]] })

	dist := map[string]int{seedID: 0}
	for _, id := range ordered {
		if id == seedID {
			continue
		}
		nearest := -1
		for _, towardID := range toward[id] {
			d, ok := dist[towardID]
			if !ok {
				continue
			}
			if nearest < 0 || d < nearest {
				nearest = d
			}
		}
		if nearest < 0 {
			dist[id] = nodeMinDepth[id]
			continue
		}
		if hopTypes[typeByID[id]] {
			nearest++
		}
		dist[id] = nearest
	}
	return dist
}

// RetainDirectDependents narrows a blast radius to what depends on the resource
// directly, dropping everything reached through another application, and
// recomputes the rollups graded off it.
//
// It exists for the FinOps recommendation surface, which asks "what breaks if I
// change this resource": a caller of a caller does not break — it sees whatever
// its own dependency chooses to absorb — so naming it as impacted overstates the
// change. The incident/triage surface keeps the full multi-hop picture, where a
// transitive path is exactly how a failure propagates; that is why this is a
// projection the recommendation layer applies rather than a narrower traversal.
//
// Distance is application hops (AppHopsAway), so the infrastructure chains the
// graph models are never mistaken for indirection: a workload mounting a volume
// through its PV and PVC stays, a caller of a caller goes. Retained entries
// carry that distance in HopsAway too, so a consumer reading a hop count sees
// dependency steps rather than the edge count it took to reach them.
//
// InfrastructureDependents, HostedWorkloads and Truncated are deliberately left
// alone: the first two are seed-adjacent by construction, and a traversal that
// hit the node cap stays flagged because trimming a list cannot un-truncate what
// was never walked.
func (s *ImpactSummary) RetainDirectDependents() {
	if s == nil {
		return
	}
	s.Dependents = directDependentsOnly(s.Dependents)
	s.DownstreamDependencies = directDependentsOnly(s.DownstreamDependencies)
	s.DependentCount = len(s.Dependents)
	s.DownstreamCount = len(s.DownstreamDependencies)

	s.ProductionDependents = 0
	byType := map[NodeType]int{}
	for _, d := range s.Dependents {
		if isProdEnv(d.Environment) {
			s.ProductionDependents++
		}
		byType[d.NodeType]++
	}
	// DependentsByType counts every impactable node the traversal kept, which
	// after the trim is the direct dependents plus the infrastructure list.
	for _, d := range s.InfrastructureDependents {
		byType[d.NodeType]++
	}
	s.DependentsByType = byType
}

// directDependentsOnly keeps the entries exactly one application hop from the
// seed, restating that distance as their hop count. Order is preserved: the
// list is already sorted on application hops first (sortImpactedServices), so
// dropping entries cannot disturb it.
// RetainNodes drops every listed node keep rejects and recounts what is left,
// like RetainDirectDependents. Truncated is left alone. A summary keep rejects
// nothing from is not touched.
func (s *ImpactSummary) RetainNodes(keep func(nodeID string) bool) {
	if s == nil {
		return
	}
	dropped := false
	// Copies a list only once it loses a node; the common case drops nothing.
	filter := func(in []ImpactedService) []ImpactedService {
		for i, d := range in {
			if keep(d.NodeID) {
				continue
			}
			dropped = true
			out := append(make([]ImpactedService, 0, len(in)-1), in[:i]...)
			for _, rest := range in[i+1:] {
				if keep(rest.NodeID) {
					out = append(out, rest)
				}
			}
			return out
		}
		return in
	}
	s.Dependents = filter(s.Dependents)
	s.DownstreamDependencies = filter(s.DownstreamDependencies)
	s.InfrastructureDependents = filter(s.InfrastructureDependents)
	s.HostedWorkloads = filter(s.HostedWorkloads)
	if !dropped {
		return
	}
	s.DependentCount = len(s.Dependents)
	s.DownstreamCount = len(s.DownstreamDependencies)
	s.InfrastructureCount = len(s.InfrastructureDependents)
	s.HostedWorkloadCount = len(s.HostedWorkloads)
	s.ProductionDependents = 0
	byType := map[NodeType]int{}
	for _, d := range s.Dependents {
		if isProdEnv(d.Environment) {
			s.ProductionDependents++
		}
		byType[d.NodeType]++
	}
	for _, d := range s.InfrastructureDependents {
		byType[d.NodeType]++
	}
	s.DependentsByType = byType
}

func directDependentsOnly(deps []ImpactedService) []ImpactedService {
	out := make([]ImpactedService, 0, len(deps))
	for _, d := range deps {
		if d.AppHopsAway != 1 {
			continue
		}
		d.HopsAway = d.AppHopsAway
		out = append(out, d)
	}
	return out
}

// betterConnectingEdge prefers the better-corroborated edge; ties break on the
// lexically smaller relationship type.
func betterConnectingEdge(a, b *DbEdge) bool {
	if len(a.ContributingSources) != len(b.ContributingSources) {
		return len(a.ContributingSources) > len(b.ContributingSources)
	}
	return a.RelationshipType < b.RelationshipType
}

// coverageFromEdges grades trust in the dependency picture: high when at least
// one dependency edge is corroborated by multiple discovery sources, otherwise
// low. (Seed-absent → CoverageNone is decided before traversal, by the caller.)
func coverageFromEdges(edges []*DbEdge) CoverageConfidence {
	for _, e := range edges {
		if e != nil && len(e.ContributingSources) >= 2 {
			return CoverageHigh
		}
	}
	return CoverageLow
}

// impactNodeName prefers the indexed name, falling back to the unique key.
func impactNodeName(n *DbNode) string {
	if v := impactNodeAttr(n, "name"); v != "" {
		return v
	}
	return n.UniqueKey
}

// impactNodeAttr reads a string attribute, preferring query_attributes (indexed)
// and falling back to the full properties map.
func impactNodeAttr(n *DbNode, key string) string {
	if n.QueryAttributes != nil {
		if v, ok := n.QueryAttributes[key].(string); ok && v != "" {
			return v
		}
	}
	if n.Properties != nil {
		if v, ok := n.Properties[key].(string); ok {
			return v
		}
	}
	return ""
}

func isProdEnv(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "prod", "production", "prd":
		return true
	default:
		return false
	}
}

// resolveNodeEnvironment returns a node's environment: its own environment
// attribute when set (the specific claim — a workload label — wins), otherwise
// the environment tier of the cloud account it belongs to. ExternalService is
// excluded from the account fallback: those nodes are unresolved callers whose
// CloudAccountID records the account that *observed* them, not where they run,
// so stamping them with the observer's tier would let a dev batch job's IP
// count as a production dependent of a prod database.
func resolveNodeEnvironment(n *DbNode, accountEnv map[string]string) string {
	if env := impactNodeAttr(n, "environment"); env != "" {
		return env
	}
	if n.NodeType == NodeTypeExternalService {
		return ""
	}
	return accountEnv[n.CloudAccountID]
}

// loadAccountEnvs returns the tenant's per-account environment tiers
// (cloud_accounts.account_env — 'prod'/'non_prod', NOT NULL with a 'non_prod'
// default) keyed by account id. Deliberately uncached: the tenant's account
// list is tiny, the finops recompute already memoizes per resource, and the
// triage panel issues one call per render. (triage/scoring.go keeps its own
// cached single-account variant; the query is not worth sharing across that
// package boundary.)
func (s *Service) loadAccountEnvs(tenantID string) (map[string]string, error) {
	rows, err := s.dbManager.Query(`SELECT id, account_env FROM cloud_accounts WHERE tenant = $1`, tenantID)
	if err != nil {
		return nil, fmt.Errorf("query account environments: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			s.logger.Warn("failed to close account environment rows", "error", closeErr)
		}
	}()
	envs := map[string]string{}
	for rows.Next() {
		var id, env string
		if err := rows.Scan(&id, &env); err != nil {
			return nil, fmt.Errorf("scan account environment: %w", err)
		}
		envs[id] = env
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate account environments: %w", err)
	}
	return envs, nil
}

// resolveNodeCriticality returns a node's curated business-criticality tier
// (workload_criticality — 'critical' / 'high' / 'low'; 'medium' is the implicit
// default and is never stored). Empty means the node has no tier: either an
// ordinary workload, or a node that cannot carry one at all — only k8s-sourced
// workloads have the nb_resource_id the tier is keyed on, so a caller
// contributed by traces or eBPF is never tierable. Consumers must read empty as
// "not stated", never as "unimportant".
func resolveNodeCriticality(n *DbNode, criticality map[string]string) string {
	if n == nil {
		return ""
	}
	resourceID := impactNodeAttr(n, "nb_resource_id")
	if resourceID == "" {
		return ""
	}
	return criticality[n.CloudAccountID+"|"+resourceID]
}

// loadWorkloadCriticality returns the curated criticality tiers for the given
// cloud accounts, keyed "<account>|<cloud_resource_id>". Scoped by account
// rather than tenant so it rides uq_workload_criticality_resource
// (cloud_account_id, cloud_resource_id) — the same key every other reader uses;
// tenant_id carries no index. Only 'active' rows count, matching triage's
// reader: a 'proposed' tier is awaiting review and must not present as curated
// fact. Rows are overwhelmingly non-medium (medium is the implicit default and
// is only stored when an operator sets it explicitly), so the result is tens of
// rows per account; a stored 'medium' resolves like an absent tier downstream.
func (s *Service) loadWorkloadCriticality(accountIDs []string) (map[string]string, error) {
	out := map[string]string{}
	if len(accountIDs) == 0 {
		return out, nil
	}
	rows, err := s.dbManager.Query(`
		SELECT cloud_account_id::text, cloud_resource_id::text, criticality
		FROM workload_criticality
		WHERE cloud_account_id = ANY($1::uuid[]) AND status = 'active'`,
		pq.Array(accountIDs))
	if err != nil {
		return nil, fmt.Errorf("query workload criticality: %w", err)
	}
	defer func() {
		if closeErr := rows.Close(); closeErr != nil {
			s.logger.Warn("failed to close workload criticality rows", "error", closeErr)
		}
	}()
	for rows.Next() {
		var accountID, resourceID, tier string
		if err := rows.Scan(&accountID, &resourceID, &tier); err != nil {
			return nil, fmt.Errorf("scan workload criticality: %w", err)
		}
		out[accountID+"|"+resourceID] = tier
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate workload criticality: %w", err)
	}
	return out, nil
}

// filterNodesByTenant drops any node not belonging to tenantID — a defensive
// re-scoping on top of the node-ID lookup the traversal helpers use.
func filterNodesByTenant(nodes []*DbNode, tenantID string) []*DbNode {
	filtered := make([]*DbNode, 0, len(nodes))
	for _, n := range nodes {
		if n != nil && n.TenantID == tenantID {
			filtered = append(filtered, n)
		}
	}
	return filtered
}

// nodeIDsOf returns the IDs of the given nodes, preserving order.
func nodeIDsOf(nodes []*DbNode) []string {
	ids := make([]string, 0, len(nodes))
	for _, n := range nodes {
		ids = append(ids, n.ID)
	}
	return ids
}

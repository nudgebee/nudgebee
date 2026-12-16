package api

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"regexp"
	"runtime/debug"
	"sort"
	"strings"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/event"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/knowledge_graph/core"
	"nudgebee/services/security"
	"nudgebee/services/triage"

	"github.com/gin-gonic/gin"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// podHashSuffix matches a Deployment pod's "-<replicaset-hash>-<pod-suffix>" tail and
// rsHashSuffix a bare ReplicaSet "-<hash>" tail. Stripping them recovers the workload
// name a knowledge-graph Workload node is keyed by, for pod/replicaset subjects whose
// owner reference is missing.
var (
	podHashSuffix = regexp.MustCompile(`-[a-f0-9]{6,10}-[a-z0-9]{5}$`)
	rsHashSuffix  = regexp.MustCompile(`-[a-f0-9]{6,10}$`)
)

// retainReadableImpact drops dependents the reader may not see: the blast
// radius walks every account of the tenant, while this view shows only
// accounts the reader can read and the event's account may reach. The FinOps
// safety band calls GetImpactedServices directly and keeps counting them all.
func retainReadableImpact(db *sqlx.DB, tenantID, eventAccountID string, scope kgAccountScope, impact *core.ImpactSummary) error {
	var ids []string
	for _, list := range [][]core.ImpactedService{impact.Dependents, impact.DownstreamDependencies, impact.InfrastructureDependents, impact.HostedWorkloads} {
		for _, d := range list {
			if d.NodeID != "" {
				ids = append(ids, d.NodeID)
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	var rows []struct {
		ID        string `db:"id"`
		AccountID string `db:"account_id"`
	}
	if err := db.Select(&rows, `SELECT id::text AS id, COALESCE(cloud_account_id::text, '') AS account_id
		FROM knowledge_graph_node WHERE id = ANY($1::uuid[]) AND tenant_id = $2::uuid`, pq.Array(ids), tenantID); err != nil {
		return err
	}
	accountOf := make(map[string]string, len(rows))
	for _, r := range rows {
		accountOf[r.ID] = r.AccountID
	}
	from := scope.account(eventAccountID)
	impact.RetainNodes(func(nodeID string) bool {
		// A hosted workload with no graph node comes from pod placement on the
		// seed itself, so it is in the event's own account.
		if nodeID == "" {
			return true
		}
		acc, found := accountOf[nodeID]
		if !found {
			return false
		}
		acc = scope.account(acc)
		return acc == "" || (scope.canRead(acc) && scope.mayCross(from, acc))
	})
	return nil
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// alertRef is a downstream incident correlated to the root by topology + time.
type alertRef struct {
	EventID  string `json:"event_id"`
	Title    string `json:"title"`
	Priority string `json:"priority"`
	Source   string `json:"source"`
	StartsAt string `json:"starts_at"`
}

// impactedNode is a topological dependent of the root, annotated with whether it is
// actively alerting in the incident window. `alerting` dependents are the correlated
// downstream incidents; the rest are potential (topology-only) impact.
type impactedNode struct {
	core.ImpactedService
	Alerting     bool       `json:"alerting"`
	ActiveAlerts []alertRef `json:"active_alerts,omitempty"`
}

// scopeAndNormalize prepares a knowledge-graph dependency list for correlation:
//
//  1. Namespace scoping — drop the cross-namespace dependents #34569's name-only graph
//     matching invents (a "postgresql" in one stack picking up every other stack's
//     callers). An empty seed namespace scopes nothing away.
//  2. ReplicaSet normalization — the graph holds the SAME workload under two names,
//     the bare one and the ReplicaSet-suffixed one (observed together in one response:
//     "load-generator" and "load-generator-86b88dd659", "product-reviews" and
//     "product-reviews-76cf66f66b"). Events, by contrast, always carry the bare owning
//     workload in subject_owner, so the suffixed copy can never match an alert: it is
//     reported as a second, permanently non-alerting dependent, and its topology key
//     never lines up with any alert identity, so a genuine downstream alert cannot
//     reach the impact tier through it.
//  3. Dedup — after normalization the two copies collapse to one, keeping the shallowest
//     hop count (the closest path is the one worth reporting).
//
// Normalization routes through triage.WorkloadName, the same rule the event side uses,
// so there is one definition of "which workload is this" on both sides of the match.
func scopeAndNormalize(services []core.ImpactedService, namespace string) []core.ImpactedService {
	var out []core.ImpactedService
	seen := map[string]int{} // normalized key -> index in out
	for _, s := range services {
		if namespace != "" && !strings.EqualFold(s.Namespace, namespace) {
			continue
		}
		s.Name = triage.WorkloadName(s.Name)
		if s.Name == "" {
			continue
		}
		k := impactKey(s.Namespace, s.Name)
		if i, ok := seen[k]; ok {
			if s.HopsAway < out[i].HopsAway {
				out[i] = s
			}
			continue
		}
		seen[k] = len(out)
		out = append(out, s)
	}
	return out
}

func impactKey(ns, name string) string {
	return strings.ToLower(strings.TrimSpace(ns)) + "\x00" + strings.ToLower(strings.TrimSpace(name))
}

// topologyLostItsDependents reports the shape every identity bug in this
// subsystem has taken: the graph returned dependents, and none of them survived
// into the map the tiers are assembled against. No error, an empty list, and a
// believable explanation on screen. Four of those were found by a person reading
// a screenshot; this is so the fifth arrives as data.
//
// It compares against the RAW graph result, not the scoped lists the map is
// built from. Comparing against those is a tautology — they are the map's own
// input, so an empty map implies they were empty too and the condition can never
// fire. The first version of this guard did exactly that and was dead code,
// which is the same silent no-op it exists to catch.
//
// What survives between the two is namespace scoping (scopeAndNormalize) and
// keying, so this fires when a resource has dependents in the graph that were
// all scoped away or all keyed under identities no alert can carry.
func topologyLostItsDependents(dependsOnMap map[string][]string, impact *core.ImpactSummary) bool {
	if impact == nil || len(dependsOnMap) > 0 {
		return false
	}
	return len(impact.Dependents) > 0 || len(impact.InfrastructureDependents) > 0
}

// resolveEventSubjectNodeID maps an event's subject to a single knowledge-graph
// Workload/Service node. Pod and ReplicaSet subjects resolve to their owning workload —
// owner reference first, then the hash-stripped subject name. A non-unique or absent
// match returns ok=false so the caller reports "coverage unknown" rather than guessing a
// blast radius. Resolution robustness (namespace-blind collapse, empty service_key) is
// tracked separately in #34569 / #34570 and deliberately not solved here.
//
// namespaced reports whether the seed was matched inside the event's namespace.
// It is false for every cloud seed, because a cloud event carries the provider's
// service code (AmazonRDS, AWSELB) where a namespace would go and cloud nodes
// carry no namespace at all. Callers need it for the same reason this function
// does: filtering a cloud seed's neighbours by that value discards all of them.
func resolveEventSubjectNodeID(kg *core.Service, tenantID, accountID, name, namespace, subjType, owner, ownerKind string) (nodeID string, namespaced bool, ok bool) {
	candidates := make([]string, 0, 3)
	add := func(s string) {
		s = strings.TrimSpace(s)
		if s == "" {
			return
		}
		for _, c := range candidates {
			if c == s {
				return
			}
		}
		candidates = append(candidates, s)
	}

	// The owner reference is the most reliable workload identity for pod/replicaset subjects.
	switch strings.ToLower(ownerKind) {
	case "deployment", "statefulset", "daemonset", "replicaset":
		add(owner)
	}
	// The subject name, and — for pods/replicasets — its hash-stripped workload form.
	if t := strings.ToLower(subjType); t == "pod" || t == "replicaset" {
		add(podHashSuffix.ReplaceAllString(name, ""))
		add(rsHashSuffix.ReplaceAllString(name, ""))
	}
	// A load-balancer alarm names its subject with the CloudWatch dimension
	// ("app/my-lb/1a2b3c") while the node is "my-lb".
	add(core.ELBV2LoadBalancerName(name))
	add(name)

	// Try node types in priority order (Workload first). A workload and its K8sService /
	// Service share the same name+namespace, so searching all types at once returns >1 and
	// resolves nothing — the workload is the right seed for a blast radius.
	//
	// Each group holds a single type for that reason, and the same applies to cloud
	// resources: an AWS resource routinely shares its name with a security group
	// (`nb-demo-db` is both a Database and a SecurityGroup), so a combined group
	// would return 2 and resolve nothing.
	if nodeID, namespaced, ok := searchSeedByName(kg, tenantID, accountID, namespace, candidates); ok {
		return nodeID, namespaced, true
	}

	// Every candidate above is a name. A cloud alarm names its subject by the
	// provider's identifier - i-0dcee3621b8456783 - while the node is named from
	// its Name tag, so none of them can match and the blast radius came back
	// "we don't have a service map for this one" for any resource whose tag
	// differs from its id, which is most of them. Measured on dev: 0 nodes are
	// named by instance id, 3 carry it as properties.resource_id.
	//
	// Last resort, after every name attempt, so a resource that genuinely is
	// named by its id still resolves through the cheaper indexed path first.
	// namespaced is false: cloud nodes carry no namespace, and claiming one
	// makes the seed key disagree with the topology map keyed without it.
	for _, cand := range candidates {
		if nodeID, ok := kg.ResolveNodeByProviderIdentifier(tenantID, accountID, cand); ok {
			return nodeID, false, true
		}
	}

	// Services and databases declared by hand are not stored in any account:
	// a VM account can only hold VMs, so they are declared at the tenant level
	// and stored with cloud_account_id = tenant id. An alert on such a service
	// arrives on the VM account, so every lookup above misses it and the panel
	// said the service was not in the service map while the Service
	// Dependencies card on the same page listed its dependencies (#44523).
	//
	// Searched only after the account itself, so a same-named node in the
	// alert's own account still wins, and only the tenant-level scope, never
	// other accounts, which can hold an unrelated node of the same name.
	if accountID != "" && accountID != tenantID {
		if nodeID, namespaced, ok := searchSeedByName(kg, tenantID, tenantID, namespace, candidates); ok {
			return nodeID, namespaced, true
		}
	}
	return "", false, false
}

// searchSeedByName tries each candidate name against each seed node type, in
// priority order, within one account scope (empty scope means tenant-wide).
func searchSeedByName(kg *core.Service, tenantID, scopeAccountID, namespace string, candidates []string) (nodeID string, namespaced bool, ok bool) {
	groups := seedNodeTypeGroups()
	for _, cand := range candidates {
		for _, group := range groups {
			params := core.SearchNodesParams{
				Name: cand,
				// Kubernetes names are unique only within a namespace, so the
				// namespace must be part of the match. Cloud events carry the
				// provider's service code there instead (AmazonRDS, AWSELB) while
				// cloud nodes carry no namespace at all, so matching on it could
				// only ever fail — those groups are searched namespace-blind, and
				// the node-type filter keeps that from reaching K8s nodes.
				Namespace: group.namespace(namespace),
				NodeTypes: []core.NodeType{group.nodeType},
				Limit:     2,
			}
			if scopeAccountID != "" {
				params.AccountIDs = []string{scopeAccountID}
			}
			res, err := kg.SearchNodes(tenantID, params)
			if err == nil && res != nil && len(res.Nodes) == 1 {
				return res.Nodes[0].ID, group.namespaced, true
			}
		}
	}
	return "", false, false
}

// seedNodeTypeGroup is one attempt at resolving a subject: a node type plus
// whether the event's namespace applies to it.
type seedNodeTypeGroup struct {
	nodeType   core.NodeType
	namespaced bool
}

func (g seedNodeTypeGroup) namespace(eventNamespace string) string {
	if g.namespaced {
		return eventNamespace
	}
	return ""
}

// k8sSeedPriority is the order Kubernetes types are tried in, and the set that is
// matched with the event's namespace. It is explicit because the ordering encodes
// a real preference — a workload is a better blast-radius seed than the service
// in front of it — which no generic rule would reproduce.
var k8sSeedPriority = []core.NodeType{
	core.NodeTypeWorkload,
	core.NodeTypeService,
	core.NodeTypeK8sService,
}

// seedNodeTypeGroups lists every resolvable seed type: the Kubernetes ones in
// preference order, then every other type the knowledge graph defines a
// blast-radius traversal for. Deriving the remainder from
// core.ImpactSeedNodeTypes keeps this from becoming a second list that drifts —
// a node type gains a traversal and becomes resolvable in the same edit.
// Built once at init: both inputs are static, and this sits on the event
// resolution path. The slice is shared rather than copied per call — it is
// unexported, read-only at every use, and the elements are value types.
var seedGroups = func() []seedNodeTypeGroup {
	seen := make(map[core.NodeType]bool, len(k8sSeedPriority))
	groups := make([]seedNodeTypeGroup, 0, len(k8sSeedPriority))
	for _, nodeType := range k8sSeedPriority {
		seen[nodeType] = true
		groups = append(groups, seedNodeTypeGroup{nodeType: nodeType, namespaced: true})
	}
	for _, nodeType := range core.ImpactSeedNodeTypes() {
		if seen[nodeType] {
			continue
		}
		groups = append(groups, seedNodeTypeGroup{nodeType: nodeType})
	}
	return groups
}()

func seedNodeTypeGroups() []seedNodeTypeGroup { return seedGroups }

// annotateImpactedWithActiveAlerts is the topology-driven correlation step: it cross-
// references the root's topological dependents against events that actually fired in the
// incident window, marking each dependent that is alerting. This is what today's
// event-correlation engine cannot produce — it links the root to the *actual* downstream
// alerts it caused, using the knowledge graph (which works) instead of the dead topology-
// walk in the correlation scorer. Dependents with no alert remain as potential impact.
// namespaceBlind says the dependents were resolved from a namespace-blind (cloud)
// seed, so they carry no namespace. Alerts still record one — a cloud alarm puts
// the provider's service code in subject_namespace (AWSELB, AmazonRDS) — so
// without indexing them under the empty namespace too, the lookup key
// ("\x00nb-demo-web") could never match the index key
// ("amazonec2\x00nb-demo-web") and a cloud dependent could never be reported as
// alerting, whatever it was doing.
func annotateImpactedWithActiveAlerts(db *sqlx.DB, accountID, rootEventID string, rootTime time.Time, impacted []core.ImpactedService, namespaceBlind bool) ([]impactedNode, int) {
	out := make([]impactedNode, len(impacted))
	for i, s := range impacted {
		out[i] = impactedNode{ImpactedService: s}
	}
	if db == nil || accountID == "" || len(impacted) == 0 {
		return out, 0
	}

	// Alerts on a caused-by cascade fire at or shortly after the root; a small lead-in
	// tolerates clock skew and slightly-earlier related alerts.
	const q = `
		SELECT id::text, COALESCE(subject_name,''), COALESCE(subject_namespace,''), COALESCE(subject_owner,''),
		       COALESCE(title,''), COALESCE(NULLIF(computed_priority,''), priority, ''), COALESCE(source,''),
		       starts_at
		FROM events
		WHERE cloud_account_id = $1::uuid
		  AND starts_at >= $2 AND starts_at <= $3
		  AND id <> $4::uuid
		  -- Correlate real alerts only — configuration-change audit rows are not incidents.
		  AND COALESCE(finding_type, '') <> 'configuration_change'
		ORDER BY starts_at DESC
		LIMIT 1000`
	rows, err := db.Query(q, accountID, rootTime.Add(-30*time.Minute), rootTime.Add(2*time.Hour), rootEventID)
	if err != nil {
		return out, 0
	}
	defer func() { _ = rows.Close() }()

	byKey := map[string][]alertRef{}
	// index files an alert under the event's own namespace and, for a
	// namespace-blind seed, under the empty namespace the graph nodes use.
	// Defined once outside the loop and taking the alert as an argument: closing
	// over a per-row variable would force a fresh closure allocation on each of
	// the up-to-1000 rows.
	index := func(ns, key string, ref alertRef) {
		byKey[impactKey(ns, key)] = append(byKey[impactKey(ns, key)], ref)
		if namespaceBlind && ns != "" {
			byKey[impactKey("", key)] = append(byKey[impactKey("", key)], ref)
		}
	}
	for rows.Next() {
		var id, sname, sns, sowner, title, prio, source string
		var startsAt sql.NullTime
		if err := rows.Scan(&id, &sname, &sns, &sowner, &title, &prio, &source, &startsAt); err != nil {
			continue
		}
		ref := alertRef{EventID: id, Title: title, Priority: prio, Source: source}
		if startsAt.Valid {
			ref.StartsAt = startsAt.Time.UTC().Format(time.RFC3339)
		}
		if sname != "" {
			index(sns, sname, ref)
			// Dependent names arrive workload-normalized (scopeAndNormalize), so an
			// ownerless event whose subject is itself a ReplicaSet must be indexed under
			// its workload too, or it can never be matched back.
			if wn := triage.WorkloadName(sname); wn != strings.ToLower(strings.TrimSpace(sname)) {
				index(sns, wn, ref)
			}
		}
		if sowner != "" && !strings.EqualFold(sowner, sname) {
			index(sns, sowner, ref)
		}
	}
	if err := rows.Err(); err != nil {
		return out, 0
	}

	correlated := 0
	for i := range out {
		alerts := byKey[impactKey(out[i].Namespace, out[i].Name)]
		// Fall back to the provider's own id. A cloud alarm names its subject by
		// that — an EC2 CPU alarm fires on "i-0f568ef22d52139bb" — while the graph
		// node is named by its Name tag ("nb-demo-web"), so matching on name alone
		// can never connect an instance's alarm to the instance the graph says is
		// a dependent.
		if len(alerts) == 0 && out[i].ResourceID != "" {
			alerts = byKey[impactKey(out[i].Namespace, out[i].ResourceID)]
		}
		if len(alerts) == 0 {
			continue
		}
		if len(alerts) > 3 {
			alerts = alerts[:3]
		}
		out[i].Alerting = true
		out[i].ActiveAlerts = alerts
		correlated++
	}
	return out, correlated
}

// handleEventGetImpact returns the topology-inferred blast radius for an event's subject
// AND the subset of it that is actively alerting — i.e. the downstream incidents this root
// caused, grouped under it. This is the "correlate related alerts into one incident +
// identify the root" the customer asked for, delivered via the knowledge graph (which
// works) rather than the correlation engine (whose cross-service path is dead). It reuses
// the same core.GetImpactedServices primitive the FinOps safety band is built on. See #34627.
func handleEventGetImpact(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	eventID, ok := h.Input["event_id"].(string)
	if !ok || eventID == "" {
		c.JSON(400, common.ErrorActionBadRequest("event_id is required"))
		return
	}

	ev, err := event.GetEvent(ctx, eventID)
	if err != nil {
		ctx.GetLogger().Error("Failed to get event", "error", err, "event_id", eventID)
		c.JSON(400, common.ErrorActionBadRequest("event not found"))
		return
	}
	if ev.CloudAccountId == nil || *ev.CloudAccountId == "" {
		c.JSON(400, common.ErrorActionBadRequest("event has no account ID"))
		return
	}
	if !requireTriageAccountAccess(c, ctx, *ev.CloudAccountId, "events", security.SecurityAccessTypeRead) {
		return
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(500, common.ErrorActionInternal("database connection failed"))
		return
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()
	accountID := derefStr(ev.CloudAccountId)
	name := derefStr(ev.SubjectName)
	namespace := derefStr(ev.SubjectNamespace)

	rootTime := time.Now().UTC()
	if ev.StartsAt != nil {
		rootTime = *ev.StartsAt
	} else if ev.CreatedAt != nil {
		rootTime = *ev.CreatedAt
	}

	seed := gin.H{
		"name":      name,
		"namespace": namespace,
		"type":      derefStr(ev.SubjectType),
	}
	seedIdentity := triage.AlertIdentity{
		ID:               eventID,
		SubjectType:      derefStr(ev.SubjectType),
		SubjectName:      name,
		SubjectNamespace: namespace,
		SubjectOwner:     derefStr(ev.SubjectOwner),
		AggregationKey:   derefStr(ev.AggregationKey),
		NodeMemory: triage.NodeMemoryNode(derefStr(ev.AggregationKey), derefStr(ev.SubjectType),
			name, derefStr(ev.SubjectNode), ev.Evidences),
	}
	dependsOnMap := map[string][]string{}

	kg := core.NewService(ctx, ctx.GetLogger(), dbms)
	nodeID, seedNamespaced, ok := resolveEventSubjectNodeID(kg, tenantID, accountID, name, namespace,
		derefStr(ev.SubjectType), derefStr(ev.SubjectOwner), derefStr(ev.SubjectOwnerKind))
	// The seed identity keys the incident assembly's topology map, and the other
	// side of that map is built from graph nodes — which carry no namespace for a
	// cloud resource. Leaving the event's service code (AmazonRDS) on the seed
	// makes triage.SubjectKey produce "amazonrds|nb-demo-db" against a topology
	// keyed "|nb-demo-db", so the seed can never find its own dependencies and the
	// cause/impact tiers come back empty. Same normalisation the response scoping
	// below applies, for the same reason.
	// Outside a Kubernetes account the event's namespace is not a namespace: an
	// email-ingested alert carries the customer tag there, and VM nodes carry
	// none. Scoping by it dropped the subject's VM dependencies, so the backend
	// alert behind a portal outage never reached the cause tier.
	if ok && seedNamespaced && !isKubernetesAccount(dbms.Db, accountID) {
		seedNamespaced = false
	}
	if ok && !seedNamespaced {
		seedIdentity.SubjectNamespace = ""
	}
	if !ok {
		// Subject not resolvable to a single graph node: report unknown coverage rather
		// than an empty blast radius that would read as "nothing impacted". The
		// same-subject and seed-deploy tiers still resolve from the window alone.
		c.JSON(http.StatusOK, gin.H{
			"event_id":            eventID,
			"seed":                seed,
			"resolved":            false,
			"impacted":            []impactedNode{},
			"correlated_count":    0,
			"dependent_count":     0,
			"coverage_confidence": string(core.CoverageNone),
			"assembly":            buildIncidentAssembly(ctx.GetLogger(), dbms.Db, accountID, eventID, rootTime, seedIdentity, dependsOnMap, false),
		})
		return
	}
	seed["node_id"] = nodeID

	impact, err := kg.GetImpactedServices(tenantID, nodeID, nil, 0)
	if err == nil && impact != nil {
		err = retainReadableImpact(dbms.Db, tenantID, accountID, newKGAccountScope(ctx), impact)
	}
	if err != nil || impact == nil {
		ctx.GetLogger().Error("Failed to compute blast radius", "error", err, "event_id", eventID, "node_id", nodeID)
		c.JSON(500, common.ErrorActionInternal("failed to compute blast radius"))
		return
	}

	// Scope to the subject's namespace and collapse the graph's duplicate ReplicaSet-named
	// copies onto the workload identity the event side uses — see scopeAndNormalize.
	//
	// Only a Kubernetes seed gets namespace-scoped. A cloud seed carries the
	// provider's service code (AmazonRDS, AWSELB) where the namespace would be
	// while its neighbours carry no namespace at all, so scoping by it discards
	// every one of them — which is why a load-balancer alarm reported nothing it
	// depends on even once the graph traversal found the backend. Same reasoning
	// as infrastructure_impacted below, which has always passed "".
	scopeNamespace := ""
	if seedNamespaced {
		scopeNamespace = namespace
	}
	deps := scopeAndNormalize(impact.Dependents, scopeNamespace)
	dependsOn := scopeAndNormalize(impact.DownstreamDependencies, scopeNamespace)

	// Topology for the tiering: the subject depends on its downstream dependencies
	// (cause side); its dependents depend on it (impact side). Keys go through
	// SubjectKey so they match the candidate identities (same lowercasing/normalization).
	// SubjectName, not SubjectOwner: the owner branch is taken verbatim, so a name that
	// still carried a ReplicaSet hash would key the topology under an identity no alert
	// can ever have. scopeAndNormalize has already stripped it; this keeps the two in
	// agreement even if a caller passes an unnormalized list.
	seedKey := triage.SubjectKey(seedIdentity)

	// A cloud resource has two spellings and the tiers are matched on the one the
	// EVENT carries. An alarm's subject is the provider id (i-0dcee3621b8456783);
	// the graph node is named from its Name tag (nudgebee-scenario-services-order).
	// Keying the topology by name alone left AssembleTiers comparing
	// "|nudgebee-scenario-services-order" against candidates keyed
	// "|i-0dcee3621b8456783", so the impact tier came back empty on every cloud
	// event — and the UI, which reads that tier rather than the alerting flags,
	// said "none of them alerted" on the same response that reported two
	// dependents alerting.
	//
	// Both spellings are registered so a k8s node (where the two are the same) is
	// unaffected and a cloud node matches whichever the alert used.
	topoKeys := func(s core.ImpactedService) []string {
		keys := []string{triage.SubjectKey(triage.AlertIdentity{SubjectNamespace: s.Namespace, SubjectName: s.Name})}
		if s.ResourceID != "" && !strings.EqualFold(s.ResourceID, s.Name) {
			keys = append(keys, triage.SubjectKey(triage.AlertIdentity{
				SubjectNamespace: s.Namespace, SubjectName: s.ResourceID}))
		}
		return keys
	}

	// Infrastructure dependents belong in the topology map, not only in the
	// alerting annotation below. On a VM stack every dependent is a
	// ComputeInstance and so lands in this list rather than in deps, which left
	// the map empty for exactly the topology being investigated. The same
	// omission was already found and fixed for the alerting path a few lines
	// down; the map was missed.
	infraDeps := scopeAndNormalize(impact.InfrastructureDependents, "")

	for _, u := range dependsOn {
		dependsOnMap[seedKey] = append(dependsOnMap[seedKey], topoKeys(u)...)
	}
	for _, group := range [][]core.ImpactedService{deps, infraDeps} {
		for _, d := range group {
			for _, dk := range topoKeys(d) {
				dependsOnMap[dk] = append(dependsOnMap[dk], seedKey)
			}
		}
	}

	// Topology-driven correlation: which dependents are actually alerting in the window.
	impacted, correlatedCount := annotateImpactedWithActiveAlerts(dbms.Db, accountID, eventID, rootTime, deps, !seedNamespaced)
	// Infrastructure dependents get the same treatment. Skipping them made the
	// alerting count structurally zero on a VM stack, where every dependent is a
	// ComputeInstance and so lands here rather than in deps: the database's callers
	// could be alarming loudly and the incident still reported nothing impacted.
	infrastructure, infraCorrelated := annotateImpactedWithActiveAlerts(dbms.Db, accountID, eventID, rootTime,
		infraDeps, !seedNamespaced)
	correlatedCount += infraCorrelated
	assembly := buildIncidentAssembly(ctx.GetLogger(), dbms.Db, accountID, eventID, rootTime, seedIdentity, dependsOnMap, !seedNamespaced)

	if topologyLostItsDependents(dependsOnMap, impact) {
		tenantForRec, accountForRec := tenantID, accountID
		seedName, seedNs := derefStr(ev.SubjectName), derefStr(ev.SubjectNamespace)
		// A panic here takes the process down: gin's recovery middleware wraps
		// the request's own stack, not one spawned off it. This runs on the
		// investigate path, so a subject that panicked the recorder would crash
		// services-server every time anyone opened that event.
		//
		// The logger is resolved before the goroutine starts. ctx is
		// request-scoped, and reading it after the handler has returned is
		// exactly the kind of thing that would panic inside the handler meant to
		// report a panic.
		recLogger := ctx.GetLogger()
		if recLogger == nil {
			recLogger = slog.Default()
		}
		go func() {
			defer func() {
				if r := recover(); r != nil {
					recLogger.Error("panic recording uncertain classification",
						"recover", r, "stack", string(debug.Stack()), "event_id", eventID)
				}
			}()
			recCtx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			core.RecordUncertainClassification(recCtx, dbms, core.UncertainClassificationCandidate{
				TenantID:           tenantForRec,
				Source:             "event_get_impact",
				ClassificationKind: "node_match",
				CandidateName:      seedName,
				CandidateNamespace: seedNs,
				ReasonCode:         "topology_empty_for_resolved_seed",
				ReasonDescription: "the event's subject resolved to a graph node and that node has " +
					"dependents, but none of them keyed into the topology map, so every tier is " +
					"empty and the UI reports nothing was affected",
				Evidence: map[string]interface{}{"account_id": accountForRec, "event_id": eventID},
			})
		}()
	}

	c.JSON(http.StatusOK, gin.H{
		"event_id":              eventID,
		"seed":                  seed,
		"resolved":              true,
		"impacted":              impacted,        // dependents, each flagged alerting or potential
		"correlated_count":      correlatedCount, // dependents that are actively alerting = the incident
		"depends_on":            dependsOn,       // what the subject depends on = possible cause
		"dependent_count":       impact.DependentCount,
		"production_dependents": impact.ProductionDependents,
		"environment_resolved":  impact.EnvironmentResolved,
		// Dependents that were traversed but are not application-level types.
		// Reported separately because "not a service that breaks" assumes a
		// Kubernetes-shaped split between infrastructure and workloads: on a VM
		// deployment the ComputeInstance calling the database is the application,
		// and omitting it makes a real blast radius read as "nothing impacted".
		// Deliberately not folded into dependent_count — that feeds the FinOps
		// safety band.
		// Normalised but deliberately NOT namespace-scoped: infrastructure nodes
		// are cluster- or account-scoped and carry no namespace (a cloud resource
		// has none at all, a k8s Node is cluster-wide), so scoping them by the
		// event's namespace discards every one of them.
		"infrastructure_impacted": infrastructure,
		"infrastructure_count":    impact.InfrastructureCount,
		// Live pod-placement rollup for instance/node seeds: the workloads
		// scheduled on the machine, with per-workload pod counts. Reported
		// separately from impacted for the same reason the KG keeps them out
		// of DependentCount — hosted workloads reschedule rather than break.
		"hosted_workloads":      impact.HostedWorkloads,
		"hosted_workload_count": impact.HostedWorkloadCount,
		"coverage_confidence":   string(impact.CoverageConfidence),
		"truncated":             impact.Truncated,
		// Distinct from "truncated" above, which is the dependents walk. This one
		// says the "possible cause to check" list is a floor, not the whole set.
		"depends_on_truncated": impact.DownstreamTruncated,
		"assembly":             assembly, // four-tier incident story (#34658)
	})
}

// tierItem is one logical alert placed in an incident tier — collapsed across its
// in-window firings and cross-source copies — with its offset from the root and,
// for the rarity-gated tiers, how unusual the alert is for its subject.
type tierItem struct {
	EventID         string        `json:"event_id"`
	Title           string        `json:"title,omitempty"`
	Subject         string        `json:"subject,omitempty"`
	SubjectType     string        `json:"subject_type,omitempty"` // lets the UI say "ConfigMap changed" rather than "was deployed"
	AggregationKey  string        `json:"aggregation_key,omitempty"`
	Priority        string        `json:"priority,omitempty"`
	Sources         []string      `json:"sources,omitempty"`          // unioned across cross-source copies
	OccurrenceCount int           `json:"occurrence_count,omitempty"` // firings collapsed into this item, in-window
	Relation        string        `json:"relation,omitempty"`         // how it's wired to the seed (triage.Relation*)
	StartsAt        string        `json:"starts_at,omitempty"`
	DtSeconds       int           `json:"dt_seconds"`
	Evidence        *tierEvidence `json:"evidence,omitempty"`
	// Changes says what a cause-tier config change changed (triage.ChangeLines).
	// Without it the item is a title — "ConfigMap demo/x was changed" — and an
	// investigation that does not open the event cannot weigh it.
	Changes []string `json:"changes,omitempty"`
}

// changeSpan collects the edits a config-change item folds, fed newest-first,
// so the item can say what the run of edits changed rather than what its newest
// edit did — a later edit can be the revert of the one that broke things.
// Edits after the alert are left out: they did not cause it.
type changeSpan struct {
	earliestID, latestID string // among edits at or before the alert
	edits                int
	earliestAnyID        string // the earliest edit overall
	all                  int
}

func (s *changeSpan) add(r windowRow, rootTime time.Time) {
	s.all++
	s.earliestAnyID = r.id.ID
	if r.startsAt.After(rootTime) {
		return
	}
	if s.edits == 0 {
		s.latestID = r.id.ID
	}
	s.earliestID = r.id.ID
	s.edits++
}

// changeBounds names the edits whose recorded objects bound a run's net change.
type changeBounds struct {
	earliestID, latestID string
	edits                int
}

// bounds falls back to the whole run when every edit came after the alert.
func (s changeSpan) bounds(repID string) changeBounds {
	if s.edits > 0 {
		return changeBounds{s.earliestID, s.latestID, s.edits}
	}
	return changeBounds{s.earliestAnyID, repID, s.all}
}

const (
	// maxChangeItems bounds the evidence read to the config changes nearest the
	// alert (the list is newest-first); the byte budget is spent by then.
	maxChangeItems = 8
	// maxChangesBytes is the total the Changes lines may add to the assembly.
	// The investigation prompt inlines the assembly under an 8 KB cap with the
	// cause tier ahead of impact, so unbounded change lines would push the
	// impact tier out of the prompt.
	maxChangesBytes = 1500
	// maxChangeEvidenceBytes skips events whose stored evidence is larger than
	// this (as stored, so after compression).
	maxChangeEvidenceBytes = 2 << 20
)

// attachConfigChangeLines fills Changes on the cause-tier config changes from
// what their events recorded. Additive like the rest of the assembly: on any
// error the items keep their titles and nothing else changes.
func attachConfigChangeLines(log *slog.Logger, db *sqlx.DB, accountID string, items []tierItem, bounds []changeBounds) {
	n := min(len(items), len(bounds), maxChangeItems)
	if db == nil || n == 0 {
		return
	}
	ids := make([]string, 0, 2*n)
	for _, b := range bounds[:n] {
		ids = append(ids, b.latestID)
		if b.earliestID != b.latestID {
			ids = append(ids, b.earliestID)
		}
	}
	// Only the two blocks ParseRecordedChange reads, and nothing from an event
	// whose evidence is too large to be worth parsing on a panel load: a
	// ConfigMap can hold 1 MiB a side, recorded twice.
	rows, err := db.Query(`
		SELECT id::text,
		       (SELECT jsonb_agg(e) FROM jsonb_array_elements(evidences) e WHERE e->>'type' IN ('json', 'diff'))
		FROM events
		WHERE cloud_account_id = $1::uuid AND id = ANY($2::uuid[])
		  AND jsonb_typeof(evidences) = 'array'
		  AND pg_column_size(evidences) <= $3`,
		accountID, pq.Array(ids), maxChangeEvidenceBytes)
	if err != nil {
		if log != nil {
			log.Warn("incident assembly: config change evidence query failed", "error", err, "account", accountID)
		}
		return
	}
	defer func() { _ = rows.Close() }()
	recorded := make(map[string]triage.RecordedChange, len(ids))
	for rows.Next() {
		var id string
		var ev []byte
		if err := rows.Scan(&id, &ev); err != nil {
			continue
		}
		if rc, ok := triage.ParseRecordedChange(ev); ok {
			recorded[id] = rc
		}
	}
	if err := rows.Err(); err != nil {
		if log != nil {
			log.Warn("incident assembly: config change evidence scan failed", "error", err, "account", accountID)
		}
		return
	}
	applyChangeLines(items[:n], bounds[:n], recorded)
}

// applyChangeLines sets each item's Changes from the recorded edits that bound
// it, nearest-the-alert first, until maxChangesBytes is spent.
func applyChangeLines(items []tierItem, bounds []changeBounds, recorded map[string]triage.RecordedChange) {
	budget := maxChangesBytes
	for i, b := range bounds {
		latest, ok := recorded[b.latestID]
		if !ok {
			continue
		}
		earliest, edits := latest, 1
		if e, ok := recorded[b.earliestID]; ok {
			earliest, edits = e, b.edits
		}
		lines := triage.ChangeLines(earliest, latest, edits)
		size := 0
		for _, l := range lines {
			size += len(l)
		}
		if size == 0 {
			continue
		}
		if size > budget {
			break
		}
		budget -= size
		items[i].Changes = lines
	}
}

// tierEvidence is the rarity fact behind a chronic fold or a kept impact: how many
// firings the subject's own history predicted for the window vs how many occurred.
type tierEvidence struct {
	ExpectedInWindow float64 `json:"expected_in_window"`
	ObservedInWindow float64 `json:"observed_in_window"`
}

// windowRow is a fetched window event plus the identity the tiering keys on.
type windowRow struct {
	id       triage.AlertIdentity
	title    string
	priority string
	source   string
	startsAt time.Time
	fp       string
}

// buildIncidentAssembly computes the deterministic four-tier incident story for the
// seed (#34658). It fetches the incident window once, computes each candidate's
// trailing firing rate, runs the pure triage.AssembleTiers (the same function the
// replay harness scores), then collapses each tier so a recurring alert appears once
// with an occurrence count rather than as N near-identical rows. It is additive: on
// any DB error it returns an empty-but-valid assembly so the rest of the panel
// response is unaffected. Runs for unresolved seeds too (empty topology →
// same_incident + seed config-changes only).
func buildIncidentAssembly(log *slog.Logger, db *sqlx.DB, accountID, rootEventID string, rootTime time.Time, seed triage.AlertIdentity, dependsOn map[string][]string, namespaceBlind bool) gin.H {
	windowMeta := gin.H{"lead_in_s": 7200, "core_s": 7200, "impact_s": 7200}
	empty := gin.H{
		"root_identity":    triage.SubjectKey(seed),
		"same_incident":    []tierItem{},
		"cause":            gin.H{"config_changes": []tierItem{}, "upstream": []tierItem{}},
		"impact":           []tierItem{},
		"chronic":          []tierItem{},
		"same_node":        []tierItem{},
		"co_firing":        []tierItem{},
		"window":           windowMeta,
		"truncated":        false,
		"seed_occurrences": 1,
	}
	if db == nil || accountID == "" {
		return empty
	}

	wr, truncated := fetchWindowRows(log, db, accountID, rootEventID, rootTime, namespaceBlind)
	if seed.NodeMemory != "" {
		wr = mergeNodeMemoryPeers(wr, fetchNodeMemoryPeers(log, db, accountID, rootEventID, rootTime, seed.NodeMemory, namespaceBlind))
	}
	if len(wr) == 0 {
		return empty
	}

	rates := computeCandidateRates(log, db, accountID, rootTime, wr)

	cands := make([]triage.AlertIdentity, len(wr))
	for i := range wr {
		cands[i] = wr[i].id
	}
	tiers := triage.AssembleTiers(seed, cands, dependsOn, rates)

	// Collapse: one item per (tier, SubjectKey, aggregation_key). Rows arrive newest-
	// first (ORDER BY starts_at DESC), so the first row of each group is its newest and
	// stays the representative; occurrence_count is the in-window firing count and
	// sources unions cross-source copies (Prometheus + PagerDuty of one alert). Without
	// this, a recurring alert on a noisy subject would list many near-identical rows.
	type ckey struct{ tier, subj, agg string }
	type citem struct {
		tier  string
		rep   windowRow
		count int
		src   map[string]bool
		edits changeSpan // config changes only
	}
	seedOccurrences := 1 // the seed row itself, which is never part of wr

	seen := map[ckey]int{}
	var items []citem
	for _, r := range wr {
		tier, ok := tiers[r.id.ID]
		if !ok {
			continue
		}
		if tier == triage.TierCore && isSeedRefiring(seed, r.id) {
			seedOccurrences++
			continue
		}
		k := ckey{tier, triage.SubjectKey(r.id), r.id.AggregationKey}
		if r.id.IsConfigChange {
			// Config changes deliberately share a SubjectKey: the owning
			// workload is what attaches a ConfigMap or Ingress edit to the
			// seed at all (AssembleTiers requires ek == sk). They also share
			// one aggregation key. Folding on those alone therefore merges an
			// edit to a ConfigMap with the workload's own rollout into a
			// single "was deployed / changed · happened 3 times" row, and the
			// reader cannot see that a different object changed. Keep the
			// changed object in the fold so distinct objects stay distinct
			// while repeat edits to one object still collapse with a count.
			k.subj += "|" + strings.ToLower(strings.TrimSpace(r.id.SubjectName))
		}
		i, ok2 := seen[k]
		if !ok2 {
			i = len(items)
			seen[k] = i
			items = append(items, citem{tier: tier, rep: r, src: map[string]bool{}})
		}
		items[i].count++
		if r.source != "" {
			items[i].src[r.source] = true
		}
		if r.id.IsConfigChange {
			items[i].edits.add(r, rootTime)
		}
	}

	sameIncident, configChanges, upstream, impact, chronic := []tierItem{}, []tierItem{}, []tierItem{}, []tierItem{}, []tierItem{}
	sameNode := []tierItem{}
	var configBounds []changeBounds // parallel to configChanges
	for _, ci := range items {
		item := toTierItem(ci.rep, rates)
		item.OccurrenceCount = ci.count
		item.Relation = triage.RelationTo(seed, ci.rep.id, dependsOn)
		for s := range ci.src {
			item.Sources = append(item.Sources, s)
		}
		sort.Strings(item.Sources)
		switch ci.tier {
		case triage.TierCore:
			sameIncident = append(sameIncident, item)
		case triage.TierCause:
			if ci.rep.id.IsConfigChange {
				configChanges = append(configChanges, item)
				configBounds = append(configBounds, ci.edits.bounds(ci.rep.id.ID))
			} else {
				upstream = append(upstream, item)
			}
		case triage.TierImpact:
			impact = append(impact, item)
		case triage.TierChronic:
			chronic = append(chronic, item)
		case triage.TierSameNode:
			if item.Relation == "" {
				item.Relation = triage.RelationSameNode
			}
			sameNode = append(sameNode, item)
		}
	}
	attachConfigChangeLines(log, db, accountID, configChanges, configBounds)

	return gin.H{
		"root_identity":    triage.SubjectKey(seed),
		"same_incident":    sameIncident,
		"cause":            gin.H{"config_changes": configChanges, "upstream": upstream},
		"impact":           impact,
		"chronic":          chronic,
		"same_node":        sameNode,
		"co_firing":        collapseCoFiring(wr, triage.CoFiring(seed, cands, tiers, rates), rates),
		"window":           windowMeta,
		"truncated":        truncated,
		"seed_occurrences": seedOccurrences,
	}
}

// collapseCoFiring renders triage.CoFiring's candidates (nearest first) as tier items,
// one per (subject, aggregation_key) with an occurrence count, capped at
// triage.MaxCoFiring. Relation is triage.RelationCoFiring: the only link is the shared window.
func collapseCoFiring(wr []windowRow, coFiring []triage.AlertIdentity, rates map[string]triage.Rate) []tierItem {
	rowByID := make(map[string]windowRow, len(wr))
	for _, r := range wr {
		rowByID[r.id.ID] = r
	}
	type group struct {
		item tierItem
		src  map[string]bool
	}
	index := map[string]int{}
	var groups []group
	for _, id := range coFiring {
		r, ok := rowByID[id.ID]
		if !ok {
			continue
		}
		key := triage.SubjectKey(id) + "|" + id.AggregationKey
		if id.IsConfigChange {
			// Same reason as the tier fold in buildIncidentAssembly: config changes
			// share their owner's SubjectKey and aggregation key, so without the
			// changed object's name distinct edits would merge into one row.
			key += "|" + strings.ToLower(strings.TrimSpace(id.SubjectName))
		}
		i, seen := index[key]
		if !seen {
			if len(groups) == triage.MaxCoFiring {
				continue
			}
			item := toTierItem(r, rates)
			item.Relation = triage.RelationCoFiring
			i = len(groups)
			index[key] = i
			groups = append(groups, group{item: item, src: map[string]bool{}})
		}
		groups[i].item.OccurrenceCount++
		if r.source != "" {
			groups[i].src[r.source] = true
		}
	}
	out := make([]tierItem, 0, len(groups))
	for _, g := range groups {
		for src := range g.src {
			g.item.Sources = append(g.item.Sources, src)
		}
		sort.Strings(g.item.Sources)
		out = append(out, g.item)
	}
	return out
}

// isSeedRefiring reports whether a window row is a later firing of the seed's OWN alert
// rather than a different alert on the same subject.
//
// The seed's row is excluded from the window fetch by id, but a re-firing an hour later
// is a separate row with a separate id. Left in, it renders under "more alerts on
// <service>" carrying the exact title of the alert the viewer already has open — the
// panel claims two more alerts on checkout, and one of them IS checkout's alert.
//
// Identity is (subject, aggregation_key): the aggregation key is the alert rule, so the
// same rule on the same workload is the same alert. A row is NOT matched when the seed
// has no aggregation key — that would swallow every core row on the seed's subject.
func isSeedRefiring(seed, cand triage.AlertIdentity) bool {
	return seed.AggregationKey != "" && cand.AggregationKey == seed.AggregationKey &&
		triage.SubjectKey(cand) == triage.SubjectKey(seed)
}

// windowFetchLimit bounds the window fetch; hitting it sets assembly.truncated.
const windowFetchLimit = 1000

// fetchWindowRows loads the incident window [root-2h, root+2h] once. Unlike the
// legacy annotate query it keeps configuration-change rows (the cause tier consumes
// them) and returns each row's fingerprint (for the rarity count) and its offset
// from the root. Errors are logged and yield an empty slice so assembly degrades to
// empty, not a failed response. The bool reports whether the LIMIT was hit.
// namespaceBlind drops the namespace from every candidate identity, and must be
// set whenever the seed's was dropped. The three identifier spaces the assembly
// joins — the seed, these candidates, and the topology map built from graph
// nodes — have to agree, and a cloud resource has no namespace in the graph.
// Normalising only the seed makes it match the topology and stop matching the
// alerts, which silently empties the same-subject tier.
func fetchWindowRows(log *slog.Logger, db *sqlx.DB, accountID, rootEventID string, rootTime time.Time, namespaceBlind bool) ([]windowRow, bool) {
	const winQ = `
		SELECT id::text, COALESCE(fingerprint,''), COALESCE(subject_name,''), COALESCE(subject_namespace,''),
		       COALESCE(subject_owner,''), COALESCE(subject_type,''), COALESCE(aggregation_key,''),
		       COALESCE(title,''), COALESCE(NULLIF(computed_priority,''), priority, ''), COALESCE(source,''),
		       starts_at, COALESCE(finding_type,'')
		FROM events
		WHERE cloud_account_id = $1::uuid
		  AND starts_at >= $2 AND starts_at <= $3
		  AND id <> $4::uuid
		ORDER BY starts_at DESC
		LIMIT 1000`
	rows, err := db.Query(winQ, accountID, rootTime.Add(-2*time.Hour), rootTime.Add(2*time.Hour), rootEventID)
	if err != nil {
		if log != nil {
			log.Warn("incident assembly: window query failed", "error", err, "account", accountID)
		}
		return nil, false
	}
	defer func() { _ = rows.Close() }()

	var wr []windowRow
	for rows.Next() {
		var id, fp, sname, sns, sowner, stype, aggk, title, prio, source, ftype string
		var startsAt sql.NullTime
		if err := rows.Scan(&id, &fp, &sname, &sns, &sowner, &stype, &aggk, &title, &prio, &source, &startsAt, &ftype); err != nil {
			// A schema/driver mismatch would otherwise fail every row silently and
			// return an empty assembly that looks like "nothing related".
			if log != nil {
				log.Warn("incident assembly: window row scan failed", "error", err, "account", accountID)
			}
			continue
		}
		var sa time.Time
		dt := 0
		if startsAt.Valid {
			sa = startsAt.Time
			dt = int(sa.Sub(rootTime).Seconds())
		}
		if namespaceBlind {
			sns = ""
		}
		wr = append(wr, windowRow{
			id: triage.AlertIdentity{
				ID: id, SubjectType: stype, SubjectName: sname, SubjectNamespace: sns,
				SubjectOwner: sowner, AggregationKey: aggk, TsOffsetS: dt,
				IsConfigChange: ftype == "configuration_change",
				FindingType:    ftype,
			},
			title: title, priority: prio, source: source, startsAt: sa, fp: fp,
		})
	}
	if err := rows.Err(); err != nil {
		if log != nil {
			log.Warn("incident assembly: window scan failed", "error", err, "account", accountID)
		}
		return nil, false
	}
	return wr, len(wr) >= windowFetchLimit
}

// fetchNodeMemoryPeers returns the other memory failures of the node the seed ran
// out of memory on, within triage.NodeMemoryWindowSeconds of the root.
//
// They are fetched on their own rather than picked out of the window rows. That
// fetch keeps only the newest windowFetchLimit rows of a four-hour window, and a
// node running out of memory is exactly when a window overflows — the peers
// nearest the root would be the ones cut, with nothing to say they were missing.
// The evidence each peer is judged on comes with the row, so only alerts that
// pass the same rule as the seed (triage.NodeMemoryNode) are returned. The LIMIT
// only stops a pathological node from flooding the lane: one node kills a
// handful of pods at a time.
func fetchNodeMemoryPeers(log *slog.Logger, db *sqlx.DB, accountID, rootEventID string, rootTime time.Time, node string, namespaceBlind bool) []windowRow {
	const peerQ = `
		SELECT id::text, COALESCE(fingerprint,''), COALESCE(subject_name,''), COALESCE(subject_namespace,''),
		       COALESCE(subject_owner,''), COALESCE(subject_type,''), COALESCE(aggregation_key,''),
		       COALESCE(title,''), COALESCE(NULLIF(computed_priority,''), priority, ''), COALESCE(source,''),
		       starts_at, COALESCE(finding_type,''), COALESCE(subject_node,''), evidences
		FROM events
		WHERE cloud_account_id = $1::uuid
		  AND starts_at >= $2 AND starts_at <= $3
		  AND id <> $4::uuid
		  AND aggregation_key = ANY($5)
		  AND (lower(btrim(subject_node)) = $6
		       OR (lower(btrim(subject_type)) = 'node' AND lower(btrim(subject_name)) = $6))
		ORDER BY starts_at DESC
		LIMIT 200`
	window := time.Duration(triage.NodeMemoryWindowSeconds) * time.Second
	rows, err := db.Query(peerQ, accountID, rootTime.Add(-window), rootTime.Add(window), rootEventID,
		pq.Array(triage.NodeMemoryAggregationKeys()), node)
	if err != nil {
		if log != nil {
			log.Warn("incident assembly: node peer query failed", "error", err, "account", accountID)
		}
		return nil
	}
	defer func() { _ = rows.Close() }()

	var peers []windowRow
	for rows.Next() {
		var id, fp, sname, sns, sowner, stype, aggk, title, prio, source, ftype, snode string
		var startsAt sql.NullTime
		var evidences models.Json
		if err := rows.Scan(&id, &fp, &sname, &sns, &sowner, &stype, &aggk, &title, &prio, &source, &startsAt, &ftype, &snode, &evidences); err != nil {
			if log != nil {
				log.Warn("incident assembly: node peer row scan failed", "error", err, "account", accountID)
			}
			continue
		}
		if triage.NodeMemoryNode(aggk, stype, sname, snode, &evidences) != node {
			continue
		}
		var sa time.Time
		dt := 0
		if startsAt.Valid {
			sa = startsAt.Time
			dt = int(sa.Sub(rootTime).Seconds())
		}
		if namespaceBlind {
			sns = ""
		}
		peers = append(peers, windowRow{
			id: triage.AlertIdentity{
				ID: id, SubjectType: stype, SubjectName: sname, SubjectNamespace: sns,
				SubjectOwner: sowner, AggregationKey: aggk, TsOffsetS: dt,
				FindingType: ftype, NodeMemory: node,
			},
			title: title, priority: prio, source: source, startsAt: sa, fp: fp,
		})
	}
	if err := rows.Err(); err != nil && log != nil {
		log.Warn("incident assembly: node peer scan failed", "error", err, "account", accountID)
	}
	return peers
}

// mergeNodeMemoryPeers marks the window rows that are node memory peers and adds
// the peers the window fetch did not return, keeping the rows newest-first as the
// collapse below expects.
func mergeNodeMemoryPeers(wr, peers []windowRow) []windowRow {
	if len(peers) == 0 {
		return wr
	}
	index := make(map[string]int, len(wr))
	for i, r := range wr {
		index[r.id.ID] = i
	}
	added := false
	for _, p := range peers {
		if i, ok := index[p.id.ID]; ok {
			wr[i].id.NodeMemory = p.id.NodeMemory
			continue
		}
		wr = append(wr, p)
		added = true
	}
	if added {
		sort.SliceStable(wr, func(i, j int) bool { return wr[i].startsAt.After(wr[j].startsAt) })
	}
	return wr
}

// computeCandidateRates returns each candidate's trailing firing rate keyed by
// triage.RateKey. It counts firings per fingerprint over the 7 days BEFORE the
// incident (one batched query, covered by events_fingerprint_account_starts_idx — no
// new index) and sums them into (SubjectKey|aggregation_key) buckets so ReplicaSet-name
// rotation is absorbed (rotation undercounts, the safe direction — less suppression).
// Observed is the count actually in the current window.
func computeCandidateRates(log *slog.Logger, db *sqlx.DB, accountID string, rootTime time.Time, wr []windowRow) map[string]triage.Rate {
	observed := map[string]float64{}
	fpBucket := map[string]string{}
	fps := []string{}
	for _, r := range wr {
		observed[triage.RateKey(r.id)]++
		if r.fp == "" {
			continue
		}
		if _, ok := fpBucket[r.fp]; !ok {
			fpBucket[r.fp] = triage.RateKey(r.id)
			fps = append(fps, r.fp)
		}
	}

	sum7d := queryFingerprintCounts(log, db, accountID, rootTime, fps, fpBucket)

	const windowDays = 4.0 / 24.0 // the [root-2h, root+2h] fetch window
	rates := make(map[string]triage.Rate, len(observed))
	for bucket, o := range observed {
		rates[bucket] = triage.Rate{Expected: (float64(sum7d[bucket]) / 7.0) * windowDays, Observed: o}
	}
	return rates
}

// queryFingerprintCounts sums each fingerprint's firing count over the 7 days BEFORE
// the incident into the caller's (SubjectKey|aggregation_key) buckets. One batched
// query covered by events_fingerprint_account_starts_idx.
//
// The window is anchored to rootTime, NOT to now(): "how unusual is this alert" has to
// mean "as of the incident", otherwise opening a month-old incident would measure it
// against the last 7 days of today. A service that has since gone quiet would look
// rare in hindsight and its noise would be promoted to real impact. Anchoring also
// keeps the incident's own burst out of its baseline, which sharpens burst detection.
// The $3::timestamptz cast is required — an untyped parameter minus an interval fails
// at runtime.
//
// Errors are logged; a partial/empty result just means less chronic suppression (the
// safe direction).
func queryFingerprintCounts(log *slog.Logger, db *sqlx.DB, accountID string, rootTime time.Time, fps []string, fpBucket map[string]string) map[string]int {
	sum7d := map[string]int{}
	if accountID == "" || len(fps) == 0 {
		return sum7d
	}
	const q = `
		SELECT fingerprint, count(*)
		FROM events
		WHERE cloud_account_id = $1::uuid
		  AND fingerprint = ANY($2)
		  AND starts_at >  $3::timestamptz - interval '7 days'
		  AND starts_at <= $3::timestamptz
		GROUP BY fingerprint`
	rows, err := db.Query(q, accountID, pq.Array(fps), rootTime)
	if err != nil {
		if log != nil {
			log.Warn("incident assembly: rarity query failed", "error", err, "account", accountID)
		}
		return sum7d
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var fp string
		var c int
		if err := rows.Scan(&fp, &c); err != nil {
			if log != nil {
				log.Warn("incident assembly: rarity row scan failed", "error", err, "account", accountID)
			}
			continue
		}
		sum7d[fpBucket[fp]] += c
	}
	if err := rows.Err(); err != nil {
		if log != nil {
			log.Warn("incident assembly: rarity scan failed", "error", err, "account", accountID)
		}
		return sum7d
	}
	return sum7d
}

// toTierItem builds the display item from a group's representative row; the caller
// fills OccurrenceCount and Sources from the collapse.
func toTierItem(r windowRow, rates map[string]triage.Rate) tierItem {
	item := tierItem{
		EventID:        r.id.ID,
		Title:          r.title,
		Subject:        triage.SubjectKey(r.id),
		SubjectType:    r.id.SubjectType,
		AggregationKey: r.id.AggregationKey,
		Priority:       r.priority,
		DtSeconds:      r.id.TsOffsetS,
	}
	// The row is named from Subject, which for a config change is the OWNING
	// workload — correct for attaching it to the incident, wrong as a label:
	// it renders a ConfigMap edit as the workload being redeployed. Name the
	// object that actually changed.
	if r.id.IsConfigChange && strings.TrimSpace(r.id.SubjectName) != "" {
		item.Subject = strings.ToLower(strings.TrimSpace(r.id.SubjectNamespace)) + "|" + r.id.SubjectName
	}
	if !r.startsAt.IsZero() {
		item.StartsAt = r.startsAt.UTC().Format(time.RFC3339)
	}
	if rt, ok := rates[triage.RateKey(r.id)]; ok && (rt.Expected > 0 || rt.Observed > 0) {
		item.Evidence = &tierEvidence{ExpectedInWindow: rt.Expected, ObservedInWindow: rt.Observed}
	}
	return item
}

// isKubernetesAccount reports whether accountID is a Kubernetes account. A
// lookup failure counts as Kubernetes, which keeps the namespace scoping this
// handler always applied.
func isKubernetesAccount(db *sqlx.DB, accountID string) bool {
	var accountType string
	if err := db.Get(&accountType, `SELECT COALESCE(account_type, '') FROM cloud_accounts WHERE id = $1`, accountID); err != nil {
		return true
	}
	return accountType == "kubernetes"
}

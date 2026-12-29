package core

import (
	"database/sql"
	"encoding/json"
	"errors"
	"nudgebee/services/common"
	"nudgebee/services/internal/database"
	"nudgebee/services/llm"
	"nudgebee/services/security"
	"nudgebee/services/tenant"
	"regexp"
	"sort"
	"strings"

	"github.com/lib/pq"
	"github.com/prometheus/prometheus/promql/parser"
)

const (
	// workloadLookupSelect is the SELECT/WHERE prefix (through `AND `) for a
	// k8s_workloads match; the caller appends a per-strategy predicate.
	workloadLookupSelect = `SELECT name, namespace, kind, cloud_resource_id FROM k8s_workloads WHERE tenant_id = $1 AND cloud_account_id = $2 AND `
	// workloadLookupFilter is the trailing activeness/kind filter shared by the
	// match lookup and the namespace-ambiguity COUNT query.
	workloadLookupFilter = ` AND is_active = true AND kind NOT IN ('Job','CronJob')`
)

// buildWorkloadLookupQuery assembles the k8s_workloads lookup for one match
// strategy. `predicate` is the strategy's WHERE fragment ($3 = candidate). When
// namespaceScoped is true an `AND namespace = $4` clause is added so a workload
// name present in multiple namespaces resolves to the row for the event's own
// namespace rather than an arbitrary LIMIT 1 pick.
func buildWorkloadLookupQuery(predicate string, namespaceScoped bool) string {
	q := workloadLookupSelect + predicate
	if namespaceScoped {
		q += ` AND namespace = $4`
	}
	return q + workloadLookupFilter + ` LIMIT 1`
}

// MatchWorkloadAndEnrich validates EventSubjectName against the k8s_workloads
// inventory for the given account and enriches the event with namespace, kind,
// cloud_resource_id, and matching labels.
//
// Strategies tried in order per candidate: exact name, app.kubernetes.io/name
// label, app label, tags.datadoghq.com/service label. All four require an
// exact match — there is intentionally no substring/ILIKE fallback because it
// risks overwriting a correct subject with an unrelated workload whose name
// happens to contain the candidate as a substring.
//
// EventSubjectOwner (e.g. the deployment/daemonset a bare pod subject was
// resolved to) is tried next when set and distinct from EventSubjectName — a
// pod name rarely matches k8s_workloads directly since that table stores
// owning workloads, not individual pod instances.
//
// When labels[WorkloadCandidatesLabel] is set (comma-separated list, e.g. the
// dynatrace impacted-entity list), each entry is also tried after the above
// fail — first match wins. The label is consumed before persistence.
//
// When a webhook opts out via labels["nb_skip_workload_match"]="true" (e.g.
// solarwinds title-as-subject events that would false-positive on ILIKE), the
// function returns without querying the workloads table. The opt-out label is
// consumed on its way out so it doesn't leak into the persisted event.
func MatchWorkloadAndEnrich(sc *security.RequestContext, e *EventIncomingWebhook, accountId string) {
	if e.EventSubjectName == "" && e.Investigation.Labels[WorkloadCandidatesLabel] == "" {
		return
	}
	if e.Investigation.Labels[SkipWorkloadMatchLabel] == "true" {
		delete(e.Investigation.Labels, SkipWorkloadMatchLabel)
		delete(e.Investigation.Labels, WorkloadCandidatesLabel)
		return
	}

	candidates := []string{e.EventSubjectName}
	seen := map[string]bool{e.EventSubjectName: true}
	if e.EventSubjectOwner != "" && !seen[e.EventSubjectOwner] {
		seen[e.EventSubjectOwner] = true
		candidates = append(candidates, e.EventSubjectOwner)
	}
	if extra := e.Investigation.Labels[WorkloadCandidatesLabel]; extra != "" {
		for _, c := range strings.Split(extra, ",") {
			c = strings.TrimSpace(c)
			if c == "" || seen[c] {
				continue
			}
			seen[c] = true
			candidates = append(candidates, c)
		}
	}
	delete(e.Investigation.Labels, WorkloadCandidatesLabel)

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		sc.GetLogger().Error("subject_resolution: failed to get database manager", "error", err)
		return
	}

	tenantId := sc.GetSecurityContext().GetTenantId()

	type workloadResult struct {
		Name            string `db:"name"`
		Namespace       string `db:"namespace"`
		Kind            string `db:"kind"`
		CloudResourceId string `db:"cloud_resource_id"`
	}
	var workload workloadResult

	// Namespace-qualify the lookup whenever the event already knows its namespace
	// (the common case). Without it, a workload NAME present in several namespaces
	// of the same account resolves every event to one arbitrary LIMIT 1 row, so a
	// single cloud_resource_id gets shared across namespaces and triage then emits
	// false same_resource correlations across independent deployments.
	ns := e.EventSubjectNamespace

	// Per-strategy WHERE predicate ($3 = candidate). Exact name first, then the
	// three label conventions. Order is significant (first match wins).
	predicates := []string{
		`name = $3`,
		`labels->>'app.kubernetes.io/name' = $3`,
		`labels->>'app' = $3`,
		// Datadog convention — workloads tagged with tags.datadoghq.com/service.
		`labels->>'tags.datadoghq.com/service' = $3`,
	}
	matched := false
	matchedCandidate := ""
	matchedPredicate := ""
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		for _, pred := range predicates {
			q := buildWorkloadLookupQuery(pred, ns != "")
			args := []interface{}{tenantId, accountId, candidate}
			if ns != "" {
				args = append(args, ns)
			}
			if err := dbms.Db.Get(&workload, q, args...); err == nil {
				matched = true
				matchedCandidate = candidate
				matchedPredicate = pred
				break
			}
		}
		if matched {
			break
		}
	}

	// Namespace-unknown fallback: the name-only match returned an arbitrary row.
	// If the same predicate matches workloads in more than one namespace, the
	// resource identity is ambiguous — do NOT trust the row's cloud_resource_id /
	// service_key (either would fabricate a cross-namespace same_resource edge).
	ambiguous := false
	if matched && ns == "" {
		// Count distinct namespaces, not cloud_resource_id: unresolved workloads
		// often have NULL/empty cloud_resource_id, which would collapse to 0/1 and
		// hide a genuine cross-namespace name collision.
		var distinctNamespaces int
		countQ := `SELECT COUNT(DISTINCT namespace) FROM k8s_workloads WHERE tenant_id = $1 AND cloud_account_id = $2 AND ` + matchedPredicate + workloadLookupFilter
		if err := dbms.Db.Get(&distinctNamespaces, countQ, tenantId, accountId, matchedCandidate); err != nil {
			// Can't verify uniqueness — fail safe and treat as ambiguous so a DB
			// error can't cause a fabricated cross-namespace identity.
			sc.GetLogger().Error("subject_resolution: namespace ambiguity check failed", "error", err, "candidate", matchedCandidate)
			ambiguous = true
		} else if distinctNamespaces > 1 {
			ambiguous = true
		}
	}

	if e.Investigation.Labels == nil {
		e.Investigation.Labels = map[string]string{}
	}

	if !matched {
		sc.GetLogger().Info("subject_resolution: no workload match", "candidates", candidates, "account_id", accountId)
		e.Investigation.Labels["nb_matched_workload"] = "false"
		return
	}
	// Capture the pre-update name so we can keep EventSubjectOwner consistent
	// with EventSubjectName when the webhook had set them in lockstep
	// (datadog/dynatrace/newrelic pattern). Webhooks that intentionally use
	// EventSubjectOwner for a different purpose (e.g. servicenow's AssignedTo
	// user) won't satisfy this equality check, so they're left alone.
	priorSubjectName := e.EventSubjectName

	e.EventSubjectName = workload.Name
	kindLower := strings.ToLower(workload.Kind)
	e.EventSubjectKind = kindLower

	// Namespace-identifying enrichment (namespace, cloud_resource_id, service_key)
	// is only trustworthy when the match was namespace-qualified. In the ambiguous
	// name-only case the row is one arbitrary namespace's — writing it would forge
	// a cross-namespace identity, so skip those fields. Kind/owner are the same
	// across namespaces, so they stay.
	if !ambiguous {
		if e.EventSubjectNamespace == "" {
			e.EventSubjectNamespace = workload.Namespace
		}
		e.CloudResourceId = workload.CloudResourceId
		// Canonical KG-aligned service key (namespace:Kind:name, capitalized kind to
		// match the knowledge-graph node/alias format) so triage correlation's
		// dependency path can key-match. Guarded on empty so cloud webhooks
		// (GCP/PagerDuty) that already set an ARN-style service_key keep it.
		if e.ServiceKey == "" && e.EventSubjectNamespace != "" {
			e.ServiceKey = e.EventSubjectNamespace + ":" + workload.Kind + ":" + workload.Name
		}
	}

	if e.EventSubjectOwner == "" || e.EventSubjectOwner == priorSubjectName {
		e.EventSubjectOwner = workload.Name
	}
	if e.EventSubjectOwnerKind == "" {
		e.EventSubjectOwnerKind = kindLower
	}

	keepAlertPod(e.Investigation.Labels, workload.Name)
	e.Investigation.Labels["pod"] = workload.Name
	e.Investigation.Labels["kind"] = workload.Kind
	e.Investigation.Labels["nb_matched_workload"] = "true"
	if ambiguous {
		e.Investigation.Labels["nb_workload_ambiguous_namespace"] = "true"
	} else {
		if workload.Namespace != "" {
			e.Investigation.Labels["namespace"] = workload.Namespace
		}
		e.Investigation.Labels["cloud_resource_id"] = workload.CloudResourceId
	}
}

// keepAlertPod records the pod the alert named, before the matched workload's name
// replaces it in labels["pod"]. Metric series carry the pod, so it is what tells
// this alert's series from the rule's other breaching objects
// (common.SeriesMatchLabels). The first value kept wins: a second match must not
// overwrite it with the workload name the first one wrote.
func keepAlertPod(labels map[string]string, workloadName string) {
	if pod := labels["pod"]; pod != "" && pod != workloadName && labels[common.AlertPodLabel] == "" {
		labels[common.AlertPodLabel] = pod
	}
}

// SkipWorkloadMatchLabel marks an event whose EventSubjectName is display-only
// (e.g. an alert title) or a non-workload identity (e.g. a PostgreSQL database
// name) and should not be matched against the k8s_workloads inventory. Exported
// so producing webhooks (e.g. the Prometheus datname path) can set it. The
// label is consumed by MatchWorkloadAndEnrich so it never reaches the persisted
// event payload.
const SkipWorkloadMatchLabel = "nb_skip_workload_match"

// WorkloadCandidatesLabel carries a comma-separated list of additional workload
// names a webhook would like MatchWorkloadAndEnrich to try after EventSubjectName
// (e.g. dynatrace's impacted-entity list). The label is consumed during matching.
const WorkloadCandidatesLabel = "nb_workload_candidates"

// podTemplateHashSuffix matches the pod-template-hash a Deployment appends to its
// ReplicaSet names. Kubernetes renders that hash with rand.SafeEncodeString, whose
// alphabet has no vowels and no 0/1/3, so a real workload-name segment such as
// "-backend" or "-v2" does not match.
var podTemplateHashSuffix = regexp.MustCompile(`^(.+)-[bcdfghjklmnpqrstvwxz2456789]{8,10}$`)

// TrimPodTemplateHash returns the Deployment name behind a ReplicaSet name
// ("checkout-6f665f49dd" -> "checkout"), or the name unchanged when it carries no
// pod-template-hash. It is a naming heuristic: callers that act on the result
// should still let MatchWorkloadAndEnrich confirm it against the inventory.
func TrimPodTemplateHash(name string) string {
	if m := podTemplateHashSuffix.FindStringSubmatch(name); len(m) == 2 {
		return m[1]
	}
	return name
}

const (
	// webhookSubjectAgentMention pins the dedicated single-shot classifier agent in
	// llm-server, bypassing the LLM router.
	webhookSubjectAgentMention = "@webhook_subject_name_extractor"
	// webhookSubjectAgentSource tags the request origin for observability/budgeting.
	webhookSubjectAgentSource = "webhook_subject_name_extractor"
	// webhookSubjectAgentNotFound is the sentinel the agent returns when it declines.
	webhookSubjectAgentNotFound = "Not Found"
)

// clusterScopePromQLParser is a shared, stateless PromQL parser used to classify
// an alert's scope from its rule expression. ParseExpr builds a fresh internal
// parser per call, so one package-level instance is concurrency-safe.
var clusterScopePromQLParser = parser.NewParser(parser.Options{})

// objectDimensionLabels are the Prometheus label names that identify a concrete
// k8s/cloud object an alert is about. When an alert's PromQL references any of
// these (as a selector matcher, an aggregation `by (…)` grouping label, or an
// `on (…)` matching label), it has a per-object subject — so it is NOT cluster
// scoped. `job`, `cluster`, `resource`, `severity`, etc. are intentionally absent:
// `job` is the scrape target, not the alert's subject.
var objectDimensionLabels = map[string]bool{
	"namespace": true, "pod": true, "pod_name": true, "node": true, "instance": true,
	"container": true, "container_name": true, "deployment": true, "statefulset": true,
	"daemonset": true, "replicaset": true, "cronjob": true, "job_name": true,
	"persistentvolumeclaim": true, "horizontalpodautoscaler": true, "hpa": true,
	"service": true, "workload": true, "destination_workload_name": true,
	"source_workload_name": true, "ingress": true, "endpoint": true,
}

// clusterScopedAlertNames is a guaranteed floor of well-known kube-prometheus /
// kubernetes-mixin alerts that are cluster- or control-plane-scoped and name NO
// object. It is the fallback for when the alert's rule expression isn't available
// in event_rules (e.g. the rule sync hasn't run for the tenant, or the very first
// occurrence races rule creation) — the primary, data-driven classifier is
// isClusterScopedByExpr, which reads event_rules.expr. Their PromQL aggregates
// `by (cluster)` or uses `absent(up{job="…"})`, so the firing series carries no
// object-identifying label — there is nothing for the subject extractor to
// resolve. Sending them to the LLM wastes a call and, worse, invites a
// hallucinated subject (observed in prod: KubeSchedulerDown →
// "newrelic-bundle-nrk8s-controlplane", KubeVersionMismatch →
// "prometheus-…-kube-prometheus-prometheus").
//
// Deliberately CONSERVATIVE: only alerts with genuinely no object dimension are
// listed. Alerts that carry a resolvable subject are intentionally excluded even
// when they are "infrastructure" — e.g. TargetDown (job/instance), KubeClientErrors
// (instance), KubeAggregatedAPIDown (name/namespace), AlertmanagerClusterDown
// (namespace/service), etcd* (instance) — because a false skip would HIDE a real
// subject, which is worse than a wasted LLM call.
var clusterScopedAlertNames = map[string]bool{
	// Cluster capacity / quota overcommit — aggregate `by (cluster)`.
	"KubeCPUOvercommit":         true,
	"KubeMemoryOvercommit":      true,
	"KubeCPUQuotaOvercommit":    true,
	"KubeMemoryQuotaOvercommit": true,
	// Control-plane component down — `absent(up{job="…"})`, no object label.
	"KubeSchedulerDown":         true,
	"KubeControllerManagerDown": true,
	"KubeAPIDown":               true,
	"KubeProxyDown":             true,
	"KubeletDown":               true,
	// Cluster-wide apiserver / version / cert health — no object dimension.
	"KubeVersionMismatch":             true,
	"KubeAPIErrorBudgetBurn":          true,
	"KubeAPITerminatedRequests":       true,
	"KubeClientCertificateExpiration": true,
	// Always-firing watchdog — no subject by construction.
	"Watchdog": true,
}

// alertNameFromLabels returns the canonical alert name for an event, using the
// same precedence the playbook lookup uses: `nb_alert_name` (set during webhook
// enrichment, e.g. the real prometheus alert name extracted from a PagerDuty
// title) then the raw `alertname` label. This is path-independent — it survives
// Prometheus → PagerDuty/Datadog relays that flatten the original labels.
func alertNameFromLabels(labels map[string]string) string {
	if labels == nil {
		return ""
	}
	if n := labels["nb_alert_name"]; n != "" {
		return n
	}
	return labels["alertname"]
}

// classifyPromExprClusterScoped parses a Prometheus rule expression and reports
// whether the alert it defines is cluster-scoped — i.e. it produces a series with
// no object-identifying label, so there is nothing to resolve a subject to.
//
// An alert is cluster-scoped iff (a) there is a positive cluster signal — an
// aggregation grouped `by (cluster)` / `by ()` (collapsing to the cluster or a
// global scalar), or an `absent()` — AND (b) no object-dimension label appears
// anywhere in the expression (selector matchers, `by (…)` groupings, or `on (…)`
// matching labels). Requiring the positive signal is what makes this safe: a bare
// per-instance alert like `up{job="x"} == 0` carries a natural `instance` label
// that isn't in any matcher, so it has no cluster signal and is NOT skipped.
//
// The AST is used deliberately: recording-rule metric NAMES such as
// `namespace_cpu:kube_pod_container_resource_requests:sum` contain "namespace" as
// a substring but expose it as `__name__`, not a label — a text scan would
// misclassify; the parser does not. `parsed` is false when expr is not valid
// PromQL (e.g. a Datadog/chronosphere expression), so the caller falls through.
func classifyPromExprClusterScoped(expr string) (isCluster bool, parsed bool) {
	node, err := clusterScopePromQLParser.ParseExpr(expr)
	if err != nil {
		return false, false
	}
	objectSeen := false
	clusterSignal := false
	parser.Inspect(node, func(n parser.Node, _ []parser.Node) error {
		switch e := n.(type) {
		case *parser.VectorSelector:
			for _, m := range e.LabelMatchers {
				if m.Name != "__name__" && objectDimensionLabels[m.Name] {
					objectSeen = true
				}
			}
		case *parser.AggregateExpr:
			// `without (…)` keeps the unlisted labels (unknown, possibly object) and
			// gives no cluster collapse — no signal either way.
			if !e.Without {
				onlyCluster := true
				for _, g := range e.Grouping {
					if objectDimensionLabels[g] {
						objectSeen = true
					}
					if g != "cluster" {
						onlyCluster = false
					}
				}
				if onlyCluster {
					clusterSignal = true
				}
			}
		case *parser.Call:
			if e.Func != nil && (e.Func.Name == "absent" || e.Func.Name == "absent_over_time") {
				clusterSignal = true
			}
		case *parser.BinaryExpr:
			// Only `on (…)` matching labels are carried into the result; `ignoring (…)`
			// labels are dropped, so they don't indicate an object subject.
			if e.VectorMatching != nil && e.VectorMatching.On {
				for _, l := range e.VectorMatching.MatchingLabels {
					if objectDimensionLabels[l] {
						objectSeen = true
					}
				}
			}
		}
		return nil
	})
	return clusterSignal && !objectSeen, true
}

// FetchEventRuleExpr returns the Prometheus rule expression for an alert from the
// event_rules catalog (the per-tenant source of truth, synced from the cluster's
// PrometheusRule CRDs). Returns "" on any miss/error so the caller falls back to
// the curated set.
func FetchEventRuleExpr(sc *security.RequestContext, accountId, alert string) string {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return ""
	}
	var expr string
	err = dbms.Db.Get(&expr,
		`SELECT expr FROM event_rules WHERE alert = $1 AND tenant_id = $2 AND account_id = $3 AND enabled = true AND expr IS NOT NULL AND expr != '' ORDER BY (right(source, 8) = '_webhook'), updated_at DESC LIMIT 1`,
		alert, sc.GetSecurityContext().GetTenantId(), accountId)
	if err != nil {
		return ""
	}
	return expr
}

// isClusterScopedAlert reports whether an alert is cluster-/control-plane-scoped
// with no object subject, so the LLM subject extractor can only return not_found
// or hallucinate. Primary signal is data-driven — the alert's PromQL from
// event_rules (covers custom cluster rules for prometheus/grafana). The curated
// clusterScopedAlertNames set is a floor for when the expression isn't available.
func isClusterScopedAlert(sc *security.RequestContext, accountId string, labels map[string]string) bool {
	alert := alertNameFromLabels(labels)
	if alert == "" {
		return false
	}
	if clusterScopedAlertNames[alert] {
		return true
	}
	if expr := FetchEventRuleExpr(sc, accountId, alert); expr != "" {
		if isCluster, parsed := classifyPromExprClusterScoped(expr); parsed && isCluster {
			return true
		}
	}
	return false
}

// webhookSubjectMappingAttrKeys are the per-source attr_key values that
// integrations.LearnSubjectMapping writes learned title→service mappings under.
// They are re-declared here rather than imported because the consts live in the
// parent integrations package, which imports this one. A key missing from this
// list costs a short-circuit — the alert falls through to the agent — never a
// wrong answer.
var webhookSubjectMappingAttrKeys = []string{
	"DATADOG_INCIDENT_TITLE_SERVICE_MAPPING",
	"PAGERDUTY_INCIDENT_TITLE_SERVICE_MAPPING",
	"ZENDUTY_INCIDENT_TITLE_SERVICE_MAPPING",
}

// lookupLearnedSubject returns the service that this exact alert title has
// already resolved to across every webhook source, or "" when the title is
// unknown or its learned mappings name more than one service. Matching is
// case-insensitive on title, mirroring the unique index the mappings are
// upserted against.
func lookupLearnedSubject(sc *security.RequestContext, title string) string {
	if strings.TrimSpace(title) == "" {
		return ""
	}
	tenantId := sc.GetSecurityContext().GetTenantId()
	if tenantId == "" {
		sc.GetLogger().Warn("subject_resolution: tenantId is empty")
		return ""
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		sc.GetLogger().Warn("subject_resolution: failed to get database manager for learned-mapping lookup", "error", err)
		return ""
	}
	var serviceLists []string
	if err := dbms.Db.Select(&serviceLists,
		`SELECT services FROM webhook_subject_mappings
		 WHERE tenant_id = $1 AND attr_key = ANY($2) AND lower(title) = lower($3)`,
		tenantId, pq.Array(webhookSubjectMappingAttrKeys), title,
	); err != nil {
		sc.GetLogger().Error("subject_resolution: learned-mapping lookup failed", "error", err)
		return ""
	}
	return singleLearnedService(serviceLists)
}

// singleLearnedService collapses the comma-separated services columns of the rows
// learned for one title into a single service name, or "" when they disagree. A
// title that has legitimately fired for several services carries no answer on its
// own, so it is left to the agent.
func singleLearnedService(serviceLists []string) string {
	var only string
	for _, list := range serviceLists {
		for _, svc := range strings.Split(list, ",") {
			svc = strings.TrimSpace(svc)
			if svc == "" {
				continue
			}
			if only == "" {
				only = svc
				continue
			}
			if svc != only {
				return ""
			}
		}
	}
	return only
}

// ResolveSubjectNameViaAgent asks the webhook_subject_name_extractor agent to map
// an alert to a single running-service name. The agent owns the running-services
// inventory and the historical title→service patterns (fetched and cached
// server-side), so this sends only the alert itself — no inventory is embedded in
// the request, which is what keeps webhook token cost bounded.
//
// It returns the matched service name, or "" when the agent declines ("Not Found"),
// and records the nb_llm_match label (and a default service label) on labels.
//
// Every exit records nb_llm_match, so an absent label means only one thing: the
// agent was never asked. The values are the matched service name, "not_found"
// (agent declined), "skipped_cluster_scoped" (alert names no object),
// "skipped_learned_mapping" (this exact title has resolved before), "error"
// (the call failed), "empty" (the call returned nothing) and "region_conflict"
// (every name the agent gave is another region's copy, see dropRegionConflicts).
// They are diagnostic — nothing parses them; the sole reader is the presence
// check in enrichEventsWithSubjectResolution.
//
// alertID is the source's id for the alert; the call runs in its subject session (subjectSessionID). Empty for a
// call that is not about one alert, which then runs in a fresh session as before.
func ResolveSubjectNameViaAgent(sc *security.RequestContext, accountId, alertID, title, description, sourceURL string, labels map[string]string) string {
	if labels == nil {
		labels = map[string]string{}
	}

	// Skip the LLM for cluster-/control-plane-scoped alerts that carry no object
	// subject: the extractor has nothing to resolve and would only waste a call or
	// hallucinate. Scope is classified from the alert's PromQL in event_rules (with a
	// curated floor). Deterministic resolution has already run and come up empty by
	// the time we reach here, so nothing is lost. Runs at this single choke point so
	// it covers every ingestion path (prometheus, pagerduty, datadog, zenduty, …).
	if isClusterScopedAlert(sc, accountId, labels) {
		labels["nb_llm_match"] = "skipped_cluster_scoped"
		labels["nb_subject_resolution"] = "cluster-scoped"
		return ""
	}

	// Skip the LLM when this exact title has already been resolved and every mapping
	// learned for it agrees on one service. For a repeat title the agent's entire job
	// is to find that same line in the "Historical Title -> Service Patterns" block of
	// its own prompt — a call carrying the whole running-service inventory and the
	// learned history just to hand back a row we already hold. The answer still goes
	// through the caller's workload validation, so a mapping that has gone stale is
	// caught exactly as an LLM pick would be. Titles whose history disagrees fall
	// through on purpose: choosing between them is what the agent is for.
	//
	// A learned service in another region than the alert is not used: it is a past
	// wrong pick, and reusing it would repeat that pick on every firing without asking.
	alertRegions := alertRegionCodes(title, description, sourceURL, labels)
	if learned := lookupLearnedSubject(sc, title); learned != "" {
		if kept, _ := dropRegionConflicts(learned, alertRegions); kept != "" {
			labels["nb_llm_match"] = "skipped_learned_mapping"
			labels["nb_subject_resolution"] = "learned-mapping"
			if labels["service"] == "" {
				labels["service"] = learned
			}
			return learned
		}
		sc.GetLogger().Warn("subject_resolution: learned service is in another region than the alert, asking the agent",
			"learned", learned, "alert_regions", sortedKeys(alertRegions))
	}

	payload, _ := json.Marshal(map[string]any{
		"title":       title,
		"description": description,
		"source_url":  sourceURL,
		"labels":      labels,
	})

	chatRequest := llm.ConversationApiRequest{
		Query:     webhookSubjectAgentMention + "\n" + string(payload),
		AccountId: accountId,
		UserId:    sc.GetSecurityContext().GetUserId(),
		SessionId: subjectSessionID(alertID),
		Async:     false,
		Source:    webhookSubjectAgentSource,
	}

	// Both failure exits record the attempt. Without a label an extraction that
	// blew up is indistinguishable from one that never ran (absent = deterministic
	// resolution won), and the alreadyTried guard in enrichEventsWithSubjectResolution
	// — a presence check — would let a failed call be retried immediately by the
	// next stage, doubling the retry cost ChatCompletion has already paid. The error
	// text itself stays out of the label: event labels are rendered in the UI's
	// Alert-labels table, and #35130 was exactly that leak.
	response, err := llm.ChatCompletion(sc, chatRequest)
	if err != nil {
		sc.GetLogger().Error("subject_resolution: webhook_subject_name_extractor call failed", "error", err)
		labels["nb_llm_match"] = "error"
		return ""
	}
	if response == nil || len(response.Response) == 0 {
		sc.GetLogger().Warn("subject_resolution: webhook_subject_name_extractor returned empty response")
		labels["nb_llm_match"] = "empty"
		return ""
	}

	answer := strings.TrimSpace(response.Response[0])
	if answer == "" {
		labels["nb_llm_match"] = "not_found"
		return ""
	}
	// Check the sentinel against the primary name, not the raw answer: a malformed
	// reply like "Not Found, cart-service" doesn't equal "Not Found" whole, but its
	// primary name is the sentinel, which must not be treated as a real subject.
	primary := primarySubjectName(answer)
	if strings.EqualFold(primary, webhookSubjectAgentNotFound) {
		labels["nb_llm_match"] = "not_found"
		return ""
	}
	// Guards against a pipeline error (e.g. an expired Google AI CachedContent
	// slot's 403) landing as response text instead of a Go error.
	if !looksLikePlausibleSubject(answer) {
		sc.GetLogger().Warn("subject_resolution: rejecting implausible extractor answer", "answer", answer)
		labels["nb_llm_match"] = "not_found"
		return ""
	}
	kept, dropped := dropRegionConflicts(answer, alertRegions)
	if len(dropped) > 0 {
		sc.GetLogger().Warn("subject_resolution: dropping extractor names in another region than the alert",
			"dropped", dropped, "alert_regions", sortedKeys(alertRegions))
	}
	if kept == "" {
		labels["nb_llm_match"] = "region_conflict"
		return ""
	}
	answer = kept
	primary = primarySubjectName(answer)
	labels["nb_llm_match"] = answer
	// The full answer goes on the `service` label so an alert spanning several
	// services records all of them; only the primary one becomes the subject below.
	if labels["service"] == "" {
		labels["service"] = answer
	}
	return primary
}

// primarySubjectName reduces the extractor's answer to the single name that becomes
// the event's subject. The agent may answer with several comma-separated services,
// most relevant first (see AllowsMultipleOptions in llm-server), but subject_name is
// one column with workload matching bolted to it: the comma-joined string matches no
// workload, so the event would land with no namespace, kind or cloud_resource_id and
// enrichers would query a workload that does not exist. Taking the first name keeps
// the subject matchable while the `service` label retains the full list.
//
// Single-name answers — every answer before multi-select, and still the normal case —
// contain no comma, and strings.Cut returns them whole.
func primarySubjectName(answer string) string {
	primary, _, _ := strings.Cut(answer, ",")
	return strings.TrimSpace(primary)
}

// regionCodes are the region codes an application that runs once per region
// carries in its names: prod_ca_shop-web, shop-web-eu, us-east-1. Only country and
// bloc codes that never stand for one another are listed. Broader or spelled-out
// names (apac, europe, northamerica, AWS's ap-) can cover one of them, and some
// codes are also ordinary name parts: "in" (sign-in), "de" (de-register) and "sg"
// (AWS security-group ids such as sg-0a1b2c3d). All of those are left out: a code
// missing from the list only means a conflict goes unnoticed, never that a right
// answer is refused.
var regionCodes = map[string]bool{
	"us": true, "eu": true, "uk": true, "ca": true, "au": true, "nz": true,
	"jp": true, "br": true, "fr": true,
}

// nameLikeWord matches name characters joined by at least one separator, the shape
// of a service, workload or cloud-region name. Region codes are read only out of
// such names, never out of prose, where "us" and "ca" are ordinary words.
var nameLikeWord = regexp.MustCompile(`[A-Za-z0-9]+(?:[-_.][A-Za-z0-9]+)+`)

var nameSeparator = regexp.MustCompile(`[-_.]`)

// addRegionCodes adds to into each region code that text carries inside a name.
func addRegionCodes(into map[string]bool, text string) {
	for _, word := range nameLikeWord.FindAllString(text, -1) {
		for _, part := range nameSeparator.Split(strings.ToLower(word), -1) {
			if regionCodes[part] {
				into[part] = true
			}
		}
	}
}

// alertRegionCodes returns the region codes an alert names in its title,
// description, source URL and labels. Labels Nudgebee adds (nb_*) are left out:
// they record what resolution did, not what the alert said.
func alertRegionCodes(title, description, sourceURL string, labels map[string]string) map[string]bool {
	regions := map[string]bool{}
	for _, text := range []string{title, description, sourceURL} {
		addRegionCodes(regions, text)
	}
	for key, value := range labels {
		if !strings.HasPrefix(key, "nb_") {
			addRegionCodes(regions, value)
		}
	}
	return regions
}

// dropRegionConflicts removes from answer (the extractor's comma-separated reply)
// each name that carries region codes the alert does not name, and returns the
// remaining names joined as the agent joins them, with the names it removed.
//
// The agent chooses among the workloads of the one account the alert was routed
// to. When an alert about prod_ca_shop-web is routed to the account of the EU
// cluster, the CA workload is not on that list and the closest name left is the EU
// copy, shop-web-eu. That is another deployment, and naming it sends the
// investigation to the wrong cluster. A name with no region code, or an alert with
// none, is never a conflict.
func dropRegionConflicts(answer string, alertRegions map[string]bool) (kept string, dropped []string) {
	if len(alertRegions) == 0 {
		return answer, nil
	}
	var names []string
	for _, name := range strings.Split(answer, ",") {
		if name = strings.TrimSpace(name); name == "" {
			continue
		}
		if namesOtherRegion(name, alertRegions) {
			dropped = append(dropped, name)
			continue
		}
		names = append(names, name)
	}
	if len(dropped) == 0 {
		return answer, nil
	}
	return strings.Join(names, ", "), dropped
}

// namesOtherRegion reports whether name carries a region code and none of them is
// one the alert names.
func namesOtherRegion(name string, alertRegions map[string]bool) bool {
	nameRegions := map[string]bool{}
	addRegionCodes(nameRegions, name)
	if len(nameRegions) == 0 {
		return false
	}
	for region := range nameRegions {
		if alertRegions[region] {
			return false
		}
	}
	return true
}

// sortedKeys returns set's keys in order, for a stable log line.
func sortedKeys(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// implausibleSubjectNameChars matches characters no real k8s name has but prose does.
var implausibleSubjectNameChars = regexp.MustCompile(`[\s:\[\]]`)

// looksLikePlausibleSubject checks per-token, not the raw string — the multi-match
// separator (", ") itself contains a space.
func looksLikePlausibleSubject(answer string) bool {
	for _, tok := range strings.Split(answer, ",") {
		tok = strings.TrimSpace(tok)
		if tok == "" {
			continue // a trailing/stray comma, same as primarySubjectName tolerates
		}
		if implausibleSubjectNameChars.MatchString(tok) {
			return false
		}
	}
	return true
}

// ResolveSubjectViaLLM resolves an event's subject via the
// webhook_subject_name_extractor agent and validates the result against the
// k8s_workloads inventory. The caller should only invoke this when
// EventSubjectName is empty.
func ResolveSubjectViaLLM(sc *security.RequestContext, e *EventIncomingWebhook, accountId string) {
	if e.Investigation.Labels == nil {
		e.Investigation.Labels = map[string]string{}
	}

	name := ResolveSubjectNameViaAgent(sc, accountId, e.EventId, e.EventTitle, e.EventDescription, e.Investigation.SourceUrl, e.Investigation.Labels)
	if name == "" {
		return
	}

	e.EventSubjectName = name
	MatchWorkloadAndEnrich(sc, e, accountId)
}

// subjectSessionID is the session a subject lookup for alertID runs in. Its event-subject- prefix charges the call
// to the investigation budget's cost, without counting it as an investigation (llm-server budget.CostOnlySession).
func subjectSessionID(alertID string) string {
	if alertID == "" {
		return ""
	}
	return "event-subject-" + alertID
}

// titleWordSplitter isolates hyphen-containing tokens from free text (a pod
// name is itself hyphen-separated, so hyphens must survive the split).
var titleWordSplitter = regexp.MustCompile(`[^a-zA-Z0-9-]+`)

// generatedPodNameReplicaSetRegex: Deployment/DaemonSet (and, incidentally,
// CronJob) shape <workload>-<hash>-<suffix>. Hash must contain a digit
// (generatedPodNameHashDigit) so a word like "monitoring-daemonset-xyz12"
// isn't mistaken for a hash. Mirrors podDeploymentRegex in
// traces/knowledge_graph_service.go.
var generatedPodNameReplicaSetRegex = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?-([a-z0-9]{5,10})-[a-z0-9]{5}$`)

// generatedPodNameJobRegex: Job shape <workload>-<hash>, one trailing segment.
var generatedPodNameJobRegex = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?-([a-z0-9]{5,10})$`)

var generatedPodNameHashDigit = regexp.MustCompile(`[0-9]`)

// generatedPodNameStatefulSetRegex: StatefulSet shape <workload>-<ordinal>.
// No leading zero — k8s never zero-pads ordinals — since unlike the
// hash-bearing shapes, "word-number" alone is common in ordinary text.
var generatedPodNameStatefulSetRegex = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?-(?:0|[1-9][0-9]*)$`)

// looksLikeGeneratedPodName reports whether word has the shape of a
// Kubernetes pod name. Pod names are DNS-1123 labels (always lowercase).
func looksLikeGeneratedPodName(word string) bool {
	if word == "" || word != strings.ToLower(word) {
		return false
	}
	if m := generatedPodNameReplicaSetRegex.FindStringSubmatch(word); m != nil && generatedPodNameHashDigit.MatchString(m[1]) {
		return true
	}
	if m := generatedPodNameJobRegex.FindStringSubmatch(word); m != nil && generatedPodNameHashDigit.MatchString(m[1]) {
		return true
	}
	return generatedPodNameStatefulSetRegex.MatchString(word)
}

// lookupPodOwnerByName resolves podName to its owning workload via k8s_pods,
// which the k8s-collector already resolves to the top-level controller.
// namespace may be empty. A no-rows result isn't logged as an error — a title
// word that merely looks like a pod name but isn't a real one is expected.
func lookupPodOwnerByName(sc *security.RequestContext, dbms *database.DatabaseManager, tenantId, accountId, namespace, podName string) (ownerName, ownerKind, ns string, ok bool) {
	var row struct {
		WorkloadName string  `db:"workload_name"`
		WorkloadType *string `db:"workload_type"`
		Namespace    string  `db:"namespace"`
	}
	query := `
		SELECT workload_name, workload_type, namespace
		FROM k8s_pods
		WHERE tenant_id = $1
		  AND cloud_account_id = $2
		  AND name = $3
		  AND workload_name IS NOT NULL AND workload_name <> ''`
	args := []any{tenantId, accountId, podName}
	if namespace != "" {
		query += " AND namespace = $4"
		args = append(args, namespace)
	}
	query += " ORDER BY last_seen DESC NULLS LAST LIMIT 1"
	if err := dbms.Db.Get(&row, query, args...); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			sc.GetLogger().Error("subject_resolution: title pod-owner lookup failed", "error", err, "pod", podName)
		}
		return "", "", "", false
	}
	var workloadType string
	if row.WorkloadType != nil {
		workloadType = *row.WorkloadType
	}
	return row.WorkloadName, strings.ToLower(workloadType), row.Namespace, true
}

// ResolveSubjectFromTitlePodName scans an alert title for a bare pod name and
// resolves it via k8s_pods — tried before the LLM extractor since it's a
// cheap, exact lookup. Covers titles with no "pod=" structure to anchor a
// regex on (e.g. Alertmanager's default title). Returns true on a match, so
// callers can skip the LLM fallback; call only when EventSubjectName is empty.
func ResolveSubjectFromTitlePodName(sc *security.RequestContext, e *EventIncomingWebhook, accountId string) bool {
	if sc == nil || sc.GetSecurityContext() == nil || e.EventTitle == "" || accountId == "" {
		return false
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		sc.GetLogger().Error("subject_resolution: failed to get database manager", "error", err)
		return false
	}
	tenantId := sc.GetSecurityContext().GetTenantId()

	for _, word := range titleWordSplitter.Split(e.EventTitle, -1) {
		if !looksLikeGeneratedPodName(word) {
			continue
		}
		owner, kind, ns, ok := lookupPodOwnerByName(sc, dbms, tenantId, accountId, e.EventSubjectNamespace, word)
		if !ok {
			continue
		}
		if e.Investigation.Labels == nil {
			e.Investigation.Labels = map[string]string{}
		}
		e.Investigation.Labels["pod"] = word
		e.Investigation.Labels["nb_subject_resolution"] = "title_pod_name"
		e.EventSubjectName = owner
		e.EventSubjectKind = kind
		if e.EventSubjectNamespace == "" {
			e.EventSubjectNamespace = ns
		}
		MatchWorkloadAndEnrich(sc, e, accountId)
		return true
	}
	return false
}

// lookupPodOwnerInOnlyNamespace is lookupPodOwnerByName for a pod whose namespace
// is unknown. A name present in more than one namespace of the account ("redis-0")
// is a miss: picking the most recently seen one would link the alert to a workload
// in a namespace the alert never named.
func lookupPodOwnerInOnlyNamespace(sc *security.RequestContext, dbms *database.DatabaseManager, tenantId, accountId, podName string) (ownerName, ownerKind, ns string, ok bool) {
	var rows []struct {
		WorkloadName string  `db:"workload_name"`
		WorkloadType *string `db:"workload_type"`
		Namespace    string  `db:"namespace"`
	}
	query := `
		SELECT DISTINCT ON (namespace) workload_name, workload_type, namespace
		FROM k8s_pods
		WHERE tenant_id = $1
		  AND cloud_account_id = $2
		  AND name = $3
		  AND workload_name IS NOT NULL AND workload_name <> ''
		ORDER BY namespace, last_seen DESC NULLS LAST
		LIMIT 2`
	if err := dbms.Db.Select(&rows, query, tenantId, accountId, podName); err != nil {
		sc.GetLogger().Error("subject_resolution: pod-candidate owner lookup failed", "error", err, "pod", podName)
		return "", "", "", false
	}
	if len(rows) != 1 {
		return "", "", "", false
	}
	var workloadType string
	if rows[0].WorkloadType != nil {
		workloadType = *rows[0].WorkloadType
	}
	return rows[0].WorkloadName, strings.ToLower(workloadType), rows[0].Namespace, true
}

// ResolveSubjectFromPodCandidates resolves the subject from e.PodNameCandidates:
// the first candidate that is a pod in the inventory names the alert's pod, and its
// owning workload becomes the subject, as ResolveSubjectFromTitlePodName does for a
// pod named in the title. A candidate is matched by exact name, so a value that is
// not a pod (a container or service name in the same group id) is simply a miss.
// Returns true on a match.
func ResolveSubjectFromPodCandidates(sc *security.RequestContext, e *EventIncomingWebhook, accountId string) bool {
	if sc == nil || sc.GetSecurityContext() == nil || e == nil || len(e.PodNameCandidates) == 0 || accountId == "" {
		return false
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		sc.GetLogger().Error("subject_resolution: failed to get database manager", "error", err)
		return false
	}
	tenantId := sc.GetSecurityContext().GetTenantId()

	for _, pod := range e.PodNameCandidates {
		if pod == "" {
			continue
		}
		var owner, kind, ns string
		var ok bool
		if e.EventSubjectNamespace != "" {
			owner, kind, ns, ok = lookupPodOwnerByName(sc, dbms, tenantId, accountId, e.EventSubjectNamespace, pod)
		} else {
			owner, kind, ns, ok = lookupPodOwnerInOnlyNamespace(sc, dbms, tenantId, accountId, pod)
		}
		if !ok {
			continue
		}
		if e.Investigation.Labels == nil {
			e.Investigation.Labels = map[string]string{}
		}
		e.Investigation.Labels["pod"] = pod
		e.Investigation.Labels["nb_subject_resolution"] = "pod_candidate"
		e.EventSubjectName = owner
		e.EventSubjectKind = kind
		if e.EventSubjectNamespace == "" {
			e.EventSubjectNamespace = ns
		}
		MatchWorkloadAndEnrich(sc, e, accountId)
		return true
	}
	return false
}

// hasWorkloadValidationInput reports whether an event carries anything the
// k8s_workloads inventory can be asked about: a subject the webhook resolved
// itself, or candidate names it offered via nb_workload_candidates (e.g. the
// elasticsearch container name, the dynatrace impacted-entity list). A
// candidate-only event is a legitimate input — MatchWorkloadAndEnrich promotes
// a candidate to the subject only on an exact match, which is what makes it
// safe for a name that may or may not be a workload.
func hasWorkloadValidationInput(e *EventIncomingWebhook) bool {
	return e.EventSubjectName != "" || e.Investigation.Labels[WorkloadCandidatesLabel] != ""
}

// enrichEventsWithSubjectResolution runs on every webhook event after account
// mapping. When a subject is already identified, it validates against the
// workloads inventory. When one isn't, it falls back to the LLM extractor if
// the feature flag is enabled.
func enrichEventsWithSubjectResolution(sc *security.RequestContext, events []EventIncomingWebhook) {
	if len(events) == 0 {
		return
	}
	tenantId := sc.GetSecurityContext().GetTenantId()
	llmEnabled := tenant.IsFeatureEnabled(sc, tenantId, tenant.FEATURE_WEBHOOK_LLM_RESOLUTION)

	for i := range events {
		accountId := events[i].AccountId
		if accountId == "" {
			continue
		}
		if events[i].Investigation.Labels == nil {
			events[i].Investigation.Labels = map[string]string{}
		}
		// Pod candidates go first: a pod names its workload and namespace exactly,
		// and resolving it here keeps the pod on the event. Only parsers that set
		// PodNameCandidates take this path.
		if ResolveSubjectFromPodCandidates(sc, &events[i], accountId) {
			continue
		}
		if hasWorkloadValidationInput(&events[i]) {
			MatchWorkloadAndEnrich(sc, &events[i], accountId)
			// Candidate-only events whose candidates matched nothing still have no
			// subject; fall through to the remaining resolvers instead of giving up.
			if events[i].EventSubjectName != "" {
				continue
			}
		}
		// An integration-specific resolver (datadog/pagerduty/zenduty) already ran
		// the extractor agent when it set nb_llm_match. Don't fire a second, redundant
		// call here — the agent would just reproduce the prior not_found.
		if _, alreadyTried := events[i].Investigation.Labels["nb_llm_match"]; alreadyTried {
			continue
		}
		if ResolveSubjectFromTitlePodName(sc, &events[i], accountId) {
			continue
		}
		if ResolveSubjectFromTitleNodeName(sc, &events[i], accountId) {
			continue
		}
		if llmEnabled {
			ResolveSubjectViaLLM(sc, &events[i], accountId)
		} else {
			events[i].Investigation.Labels["nb_llm_match"] = "disabled"
		}
	}
}

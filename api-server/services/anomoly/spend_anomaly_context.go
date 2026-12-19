package anomoly

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"nudgebee/services/cloud"
	"nudgebee/services/internal/database"
	"nudgebee/services/ownership"
	"nudgebee/services/security"

	"github.com/lib/pq"
	"k8s.io/apimachinery/pkg/api/resource"
)

// The context of a spend anomaly: what we and its clusters changed around the
// day it began, which clusters bill to the account, and who may own it. Each
// fact is found, none or could_not_check, so a source we lack never reads as
// "nothing changed". None of it is a cause: changes are listed as being in the
// window, and the reader decides.

const (
	factFound         = "found"
	factNone          = "none"
	factCouldNotCheck = "could_not_check"

	// The window around the start that changes are looked for in.
	contextDaysBefore = 3
	contextDaysAfter  = 1
	// A linked cluster with no change events in this many days does not track
	// changes, so its changes could not be checked.
	changeTrackingDays = 7
	// Cluster changes listed by name; the rest are counted.
	clusterChangesShown = 5
	// Our own changes read per anomaly.
	ourChangesLimit = 50

	k8sChangeAggregationKey = "ConfigurationChange/KubernetesResource/Change"
)

type contextStatus struct {
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

type linkedCluster struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ourChange is a recommendation we applied that raises spend.
type ourChange struct {
	Date             string `json:"date"`
	Rule             string `json:"rule"`
	Resource         string `json:"resource"`
	Account          string `json:"account"`
	AccountID        string `json:"account_id"`
	OnTopContributor bool   `json:"on_top_contributor,omitempty"`
}

// clusterChange is a workload on a linked cluster whose requested capacity rose
// over the window: compared from before its first change in the window to
// after its last, so an autoscaler that scales up and back down counts for
// nothing.
type clusterChange struct {
	Cluster      string `json:"cluster"`
	Namespace    string `json:"namespace"`
	Workload     string `json:"workload"`
	Kind         string `json:"kind"`
	Date         string `json:"date"`
	Created      bool   `json:"created,omitempty"`
	ReplicasFrom *int64 `json:"replicas_from,omitempty"`
	ReplicasTo   *int64 `json:"replicas_to,omitempty"`
	CPUFrom      string `json:"cpu_from,omitempty"`
	CPUTo        string `json:"cpu_to,omitempty"`
	MemoryFrom   string `json:"memory_from,omitempty"`
	MemoryTo     string `json:"memory_to,omitempty"`
	// Requested CPU (millicores) and memory (bytes) added across all replicas.
	AddedCPUMillis   int64 `json:"added_cpu_millis"`
	AddedMemoryBytes int64 `json:"added_memory_bytes"`
}

type possibleOwner struct {
	Name string `json:"name"`
	// assigned | rule | account | tag
	Source string `json:"source"`
	TagKey string `json:"tag_key,omitempty"`
}

type spendContext struct {
	From               string          `json:"from"`
	To                 string          `json:"to"`
	LinkedClusters     []linkedCluster `json:"linked_clusters"`
	Linked             contextStatus   `json:"linked"`
	OurChanges         []ourChange     `json:"our_changes"`
	Ours               contextStatus   `json:"ours"`
	ClusterChanges     []clusterChange `json:"cluster_changes"`
	MoreClusterChanges int             `json:"more_cluster_changes,omitempty"`
	// Linked clusters that record no changes, when others do.
	UntrackedClusters []string       `json:"untracked_clusters,omitempty"`
	Cluster           contextStatus  `json:"cluster"`
	Owner             *possibleOwner `json:"owner,omitempty"`
	OwnerStatus       contextStatus  `json:"owner_status"`
}

// statuses are what the anomaly row keeps of the context, so how often each
// fact is found or could not be checked can be counted.
func (c *spendContext) statuses() map[string]contextStatus {
	return map[string]contextStatus{
		"linked_cluster":  c.Linked,
		"our_changes":     c.Ours,
		"cluster_changes": c.Cluster,
		"possible_owner":  c.OwnerStatus,
	}
}

// resolveOwner finds the effective owner of one resource; a variable so the
// DB tests, which have no ownership tables, can stand in for it.
var resolveOwner = func(tenant, resourceType, resourceKey string) (ownership.OwnerResult, error) {
	ctx := security.NewRequestContextForTenantAdmin(tenant, nil, nil, nil)
	results, err := ownership.Resolve(ctx, ownership.ResolveRequest{Resources: []ownership.ResourceRef{{ResourceType: resourceType, ResourceKey: resourceKey}}})
	if err != nil {
		return ownership.OwnerResult{}, err
	}
	for _, r := range results {
		if r.ResourceType == resourceType && r.ResourceKey == resourceKey {
			return r, nil
		}
	}
	return ownership.OwnerResult{}, nil
}

// buildSpendContext computes the context facts of an anomaly that began on
// start, given its facts (for the top contributor).
func buildSpendContext(dbms *database.DatabaseManager, anomaly *Anomaly, accountId string, facts *spendFacts, start time.Time) *spendContext {
	from := start.AddDate(0, 0, -contextDaysBefore)
	to := start.AddDate(0, 0, contextDaysAfter)
	c := &spendContext{
		From:           from.Format("2006-01-02"),
		To:             to.Format("2006-01-02"),
		LinkedClusters: []linkedCluster{},
		OurChanges:     []ourChange{},
		ClusterChanges: []clusterChange{},
	}
	tenant := anomaly.Tenant
	if tenant == "" {
		_ = dbms.Db.Get(&tenant, `SELECT tenant::text FROM cloud_accounts WHERE id = $1`, accountId)
	}

	linkedErr := dbms.Db.Select(&c.LinkedClusters, `
		SELECT k.id::text AS id, COALESCE(NULLIF(k.account_name, ''), k.id::text) AS name
		FROM cloud_accounts c
		JOIN cloud_account_attrs a ON a.name = 'k8s_provider_account_number' AND `+cloud.K8sProviderAccountMatchSQL("c", "a.value")+`
		JOIN cloud_accounts k ON k.id = a.cloud_account_id AND k.tenant = c.tenant
		WHERE c.id = $1 AND COALESCE(c.account_number, '') <> ''
		ORDER BY 2
	`, accountId)
	switch {
	case linkedErr != nil:
		slog.Error("spend-anomaly: context: linked clusters failed", "error", linkedErr, "anomaly", anomaly.Id)
		c.LinkedClusters = []linkedCluster{}
		c.Linked = contextStatus{Status: factCouldNotCheck, Reason: "the cluster link could not be read"}
	case len(c.LinkedClusters) == 0:
		c.Linked = contextStatus{Status: factNone}
	default:
		c.Linked = contextStatus{Status: factFound}
	}

	c.OurChanges, c.Ours = ourChangesAround(dbms, anomaly.Id, accountId, c.LinkedClusters, facts, from, to)

	switch {
	case linkedErr != nil:
		c.Cluster = contextStatus{Status: factCouldNotCheck, Reason: "the cluster link could not be read"}
	case len(c.LinkedClusters) == 0:
		c.Cluster = contextStatus{Status: factCouldNotCheck, Reason: "no cluster is linked to this account"}
	default:
		c.ClusterChanges, c.MoreClusterChanges, c.UntrackedClusters, c.Cluster = clusterChangesAround(dbms, anomaly.Id, tenant, c.LinkedClusters, c.OurChanges, from, to)
	}

	c.Owner, c.OwnerStatus = possibleOwnerOf(dbms, anomaly.Id, tenant, accountId, facts)
	return c
}

func ourChangesAround(dbms *database.DatabaseManager, anomalyId, accountId string, linked []linkedCluster, facts *spendFacts, from, to time.Time) ([]ourChange, contextStatus) {
	accounts := []string{accountId}
	for _, l := range linked {
		accounts = append(accounts, l.ID)
	}
	var top *spendContributor
	topResource, topService := "", ""
	if facts != nil && len(facts.Contributors) > 0 {
		top = &facts.Contributors[0]
		if facts.ContributorKind == "resource" {
			topResource = top.ResourceID
		} else {
			topService = top.Name
		}
	}
	var rows []struct {
		Date       string `db:"d"`
		Rule       string `db:"rule_name"`
		Resource   string `db:"resource"`
		Service    string `db:"service"`
		ResourceID string `db:"resource_id"`
		Account    string `db:"account"`
		AccountID  string `db:"account_id"`
	}
	// A negative estimate is a change that costs more: the rightsizing that
	// raises a request. Applies are dated by created_at; updated_at moves on
	// every pull-request poll. A change on the top contributor sorts first, so
	// the limit never drops it.
	err := dbms.Db.Select(&rows, `
		SELECT rr.created_at::date::text AS d, r.rule_name,
		       COALESCE(NULLIF(cr.name, ''), cr.resourse_id, '') AS resource,
		       COALESCE(cr.service_name, '') AS service,
		       COALESCE(r.resource_id::text, '') AS resource_id,
		       COALESCE(NULLIF(ca.account_name, ''), '') AS account,
		       r.cloud_account_id::text AS account_id
		FROM recommendation_resolution rr
		JOIN recommendation r ON r.id = rr.recommendation_id
		LEFT JOIN cloud_resourses cr ON cr.id = r.resource_id
		LEFT JOIN cloud_accounts ca ON ca.id = r.cloud_account_id
		WHERE r.cloud_account_id = ANY($1::uuid[]) AND rr.status IN ('Success', 'InProgress')
		  AND r.estimated_savings < 0
		  AND rr.created_at >= $2::date AND rr.created_at < $3::date + 1
		ORDER BY (COALESCE(r.resource_id::text, '') = $5 AND $5 <> '') OR (COALESCE(cr.service_name, '') = $6 AND $6 <> '') DESC,
		         rr.created_at
		LIMIT $4
	`, pq.Array(accounts), from.Format("2006-01-02"), to.Format("2006-01-02"), ourChangesLimit, topResource, topService)
	if err != nil {
		slog.Error("spend-anomaly: context: our changes failed", "error", err, "anomaly", anomalyId)
		return []ourChange{}, contextStatus{Status: factCouldNotCheck, Reason: "our changes could not be read"}
	}
	changes := make([]ourChange, 0, len(rows))
	for _, r := range rows {
		ch := ourChange{Date: r.Date, Rule: r.Rule, Resource: r.Resource, Account: r.Account, AccountID: r.AccountID}
		if top != nil {
			if facts.ContributorKind == "resource" {
				ch.OnTopContributor = top.ResourceID != "" && r.ResourceID == top.ResourceID
			} else {
				ch.OnTopContributor = r.Service != "" && r.Service == top.Name
			}
		}
		changes = append(changes, ch)
	}
	// The change on the top contributor is named first.
	sort.SliceStable(changes, func(i, j int) bool { return changes[i].OnTopContributor && !changes[j].OnTopContributor })
	if len(changes) == 0 {
		return changes, contextStatus{Status: factNone}
	}
	return changes, contextStatus{Status: factFound}
}

// k8sObject is the part of a recorded workload object the rule reads.
type k8sObject struct {
	Spec struct {
		Replicas *int64 `json:"replicas"`
		Template struct {
			Spec struct {
				Containers []struct {
					Resources struct {
						Requests map[string]string `json:"requests"`
					} `json:"resources"`
				} `json:"containers"`
			} `json:"spec"`
		} `json:"template"`
	} `json:"spec"`
}

type k8sChange struct {
	Operation string     `json:"operation"`
	Kind      string     `json:"kind"`
	Obj       *k8sObject `json:"obj"`
	OldObj    *k8sObject `json:"oldObj"`
}

// readK8sChange finds the recorded change in a change event's evidence: the
// item whose data is the agent's change object, as a JSON string. It reports
// false when none can be read.
func readK8sChange(evidences json.RawMessage) (k8sChange, bool) {
	var items []struct {
		Data any `json:"data"`
	}
	if err := json.Unmarshal(evidences, &items); err != nil {
		return k8sChange{}, false
	}
	for _, it := range items {
		raw, ok := it.Data.(string)
		if !ok {
			continue
		}
		var ch k8sChange
		if err := json.Unmarshal([]byte(raw), &ch); err == nil && ch.Operation != "" && ch.Obj != nil {
			return ch, true
		}
	}
	return k8sChange{}, false
}

// podRequests sums a pod's CPU (millicores) and memory (bytes) requests.
func podRequests(o *k8sObject) (cpu, memory int64) {
	if o == nil {
		return 0, 0
	}
	for _, c := range o.Spec.Template.Spec.Containers {
		if q, err := resource.ParseQuantity(c.Resources.Requests["cpu"]); err == nil {
			cpu += q.MilliValue()
		}
		if q, err := resource.ParseQuantity(c.Resources.Requests["memory"]); err == nil {
			memory += q.Value()
		}
	}
	return cpu, memory
}

// replicasOf is a workload's replica count; unset means one (a DaemonSet has
// none, and is counted per pod).
func replicasOf(o *k8sObject) int64 {
	if o == nil {
		return 0
	}
	if o.Spec.Replicas == nil {
		return 1
	}
	return *o.Spec.Replicas
}

func clusterChangesAround(dbms *database.DatabaseManager, anomalyId, tenant string, linked []linkedCluster, ours []ourChange, from, to time.Time) ([]clusterChange, int, []string, contextStatus) {
	ids := make([]string, 0, len(linked))
	names := map[string]string{}
	for _, l := range linked {
		ids = append(ids, l.ID)
		names[l.ID] = l.Name
	}
	var tracked []string
	if err := dbms.Db.Select(&tracked, `
		SELECT DISTINCT cloud_account_id::text FROM events
		WHERE tenant = $1 AND cloud_account_id = ANY($2::uuid[]) AND aggregation_key = $3
		  AND created_at >= $4::date + 1 - $5::int AND created_at < $4::date + 1
	`, tenant, pq.Array(ids), k8sChangeAggregationKey, to.Format("2006-01-02"), changeTrackingDays); err != nil {
		slog.Error("spend-anomaly: context: change tracking failed", "error", err, "anomaly", anomalyId)
		return []clusterChange{}, 0, nil, contextStatus{Status: factCouldNotCheck, Reason: "cluster changes could not be read"}
	}
	if len(tracked) == 0 {
		reason := "the linked cluster records no changes"
		if len(linked) > 1 {
			reason = "the linked clusters record no changes"
		}
		return []clusterChange{}, 0, nil, contextStatus{Status: factCouldNotCheck, Reason: reason}
	}

	var rows []struct {
		Cluster   string          `db:"cluster"`
		Kind      string          `db:"subject_type"`
		Name      string          `db:"subject_name"`
		Namespace string          `db:"subject_namespace"`
		At        time.Time       `db:"created_at"`
		Evidences json.RawMessage `db:"evidences"`
	}
	// Only each workload's first and last change in the window are read: the
	// comparison needs nothing between them, and an autoscaling workload can
	// change hundreds of times.
	if err := dbms.Db.Select(&rows, `
		SELECT w.cluster, w.subject_type, w.subject_name, w.subject_namespace, w.created_at, e.evidences
		FROM (
			SELECT cloud_account_id::text AS cluster, subject_type, COALESCE(subject_name, '') AS subject_name,
			       COALESCE(subject_namespace, '') AS subject_namespace, created_at, id,
			       ROW_NUMBER() OVER (PARTITION BY cloud_account_id, subject_namespace, subject_name, subject_type ORDER BY created_at, id) AS first_n,
			       ROW_NUMBER() OVER (PARTITION BY cloud_account_id, subject_namespace, subject_name, subject_type ORDER BY created_at DESC, id DESC) AS last_n
			FROM events
			WHERE tenant = $1 AND cloud_account_id = ANY($2::uuid[]) AND aggregation_key = $3
			  AND subject_type IN ('deployment', 'statefulset', 'daemonset')
			  AND created_at >= $4::date AND created_at < $5::date + 1
		) w
		JOIN events e ON e.id = w.id
		WHERE first_n = 1 OR last_n = 1
		ORDER BY w.created_at, w.id
	`, tenant, pq.Array(tracked), k8sChangeAggregationKey, from.Format("2006-01-02"), to.Format("2006-01-02")); err != nil {
		slog.Error("spend-anomaly: context: cluster changes failed", "error", err, "anomaly", anomalyId)
		return []clusterChange{}, 0, nil, contextStatus{Status: factCouldNotCheck, Reason: "cluster changes could not be read"}
	}

	type span struct {
		first, last k8sChange
		lastAt      time.Time
		created     bool
	}
	spans := map[[4]string]*span{}
	var keys [][4]string
	read := 0
	for _, r := range rows {
		ch, ok := readK8sChange(r.Evidences)
		if !ok {
			continue
		}
		read++
		key := [4]string{r.Cluster, r.Namespace, r.Name, r.Kind}
		s := spans[key]
		if s == nil {
			s = &span{first: ch, created: ch.OldObj == nil || ch.Operation == "create"}
			spans[key] = s
			keys = append(keys, key)
		}
		s.last, s.lastAt = ch, r.At
	}
	if len(rows) > 0 && read == 0 {
		return []clusterChange{}, 0, nil, contextStatus{Status: factCouldNotCheck, Reason: "the cluster's change events could not be read"}
	}

	// A workload we changed is already listed among our changes.
	oursByCluster := map[string]bool{}
	for _, o := range ours {
		oursByCluster[o.AccountID+"/"+o.Resource] = true
	}
	var changes []clusterChange
	for _, key := range keys {
		s := spans[key]
		if oursByCluster[key[0]+"/"+key[2]] {
			continue
		}
		before, after := s.first.OldObj, s.last.Obj
		if s.created {
			before = nil
		}
		repFrom, repTo := replicasOf(before), replicasOf(after)
		cpuFrom, memFrom := podRequests(before)
		cpuTo, memTo := podRequests(after)
		addedCPU := repTo*cpuTo - repFrom*cpuFrom
		addedMem := repTo*memTo - repFrom*memFrom
		if !s.created && repTo <= repFrom && addedCPU <= 0 && addedMem <= 0 {
			continue
		}
		ch := clusterChange{
			Cluster: names[key[0]], Namespace: key[1], Workload: key[2], Kind: key[3],
			Date: s.lastAt.Format("2006-01-02"), Created: s.created,
			AddedCPUMillis: addedCPU, AddedMemoryBytes: addedMem,
		}
		if key[3] != "daemonset" && !s.created && repTo != repFrom {
			ch.ReplicasFrom, ch.ReplicasTo = &repFrom, &repTo
		}
		if !s.created && cpuTo != cpuFrom {
			ch.CPUFrom, ch.CPUTo = millis(cpuFrom), millis(cpuTo)
		}
		if !s.created && memTo != memFrom {
			ch.MemoryFrom, ch.MemoryTo = bytesQuantity(memFrom), bytesQuantity(memTo)
		}
		changes = append(changes, ch)
	}
	sort.SliceStable(changes, func(i, j int) bool {
		if changes[i].AddedCPUMillis != changes[j].AddedCPUMillis {
			return changes[i].AddedCPUMillis > changes[j].AddedCPUMillis
		}
		return changes[i].AddedMemoryBytes > changes[j].AddedMemoryBytes
	})
	more := 0
	if len(changes) > clusterChangesShown {
		more = len(changes) - clusterChangesShown
		changes = changes[:clusterChangesShown]
	}
	status := contextStatus{Status: factNone}
	if len(changes) > 0 {
		status.Status = factFound
	}
	var untracked []string
	if len(tracked) < len(linked) {
		seen := map[string]bool{}
		for _, id := range tracked {
			seen[id] = true
		}
		for _, l := range linked {
			if !seen[l.ID] {
				untracked = append(untracked, l.Name)
			}
		}
		if len(untracked) == 1 {
			status.Reason = untracked[0] + " records no changes"
		} else {
			status.Reason = fmt.Sprintf("%d linked clusters record no changes: %s", len(untracked), strings.Join(untracked, ", "))
		}
	}
	if changes == nil {
		changes = []clusterChange{}
	}
	return changes, more, untracked, status
}

func millis(m int64) string {
	return resource.NewMilliQuantity(m, resource.DecimalSI).String()
}

func bytesQuantity(b int64) string {
	return resource.NewQuantity(b, resource.BinarySI).String()
}

// ownerTagKeys are the tag keys read as a possible owner, in order, compared
// case-insensitively with separators removed.
var ownerTagKeys = []string{"owner", "owneremail", "team", "createdby", "usercreatedby", "awscreatedby"}

// possibleOwnerOf is the top resource's owner (or the account's, for an
// account anomaly) from ownership, then an owner-style tag on the resource.
func possibleOwnerOf(dbms *database.DatabaseManager, anomalyId, tenant, accountId string, facts *spendFacts) (*possibleOwner, contextStatus) {
	resourceType, resourceKey := "cloud_account", accountId
	resourceID := ""
	if facts != nil && facts.ContributorKind == "resource" && len(facts.Contributors) > 0 && facts.Contributors[0].ResourceID != "" {
		resourceID = facts.Contributors[0].ResourceID
		resourceType, resourceKey = "cloud_resource", resourceID
	}
	failed := false
	if tenant != "" {
		r, err := resolveOwner(tenant, resourceType, resourceKey)
		if err != nil {
			slog.Error("spend-anomaly: context: owner lookup failed", "error", err, "anomaly", anomalyId)
			failed = true
		} else if r.Found && r.OwnerName != "" {
			source := "assigned"
			switch {
			case r.Via == "cluster" && resourceType == "cloud_resource":
				source = "account"
			case r.Source == "rule":
				source = "rule"
			}
			return &possibleOwner{Name: r.OwnerName, Source: source}, contextStatus{Status: factFound}
		}
	}
	if resourceID != "" {
		var raw json.RawMessage
		if err := dbms.Db.Get(&raw, `SELECT COALESCE(tags, 'null'::jsonb) FROM cloud_resourses WHERE id = $1`, resourceID); err != nil {
			slog.Error("spend-anomaly: context: resource tags failed", "error", err, "anomaly", anomalyId)
			failed = true
		} else if key, value := ownerTag(raw); value != "" {
			return &possibleOwner{Name: value, Source: "tag", TagKey: key}, contextStatus{Status: factFound}
		}
	}
	if failed {
		return nil, contextStatus{Status: factCouldNotCheck, Reason: "the owner could not be read"}
	}
	return nil, contextStatus{Status: factNone}
}

// ownerTag reads the first owner-style tag from a resource's tags, which are an
// object (values a string or a list of strings) or a list of such objects.
func ownerTag(raw json.RawMessage) (key, value string) {
	var objects []map[string]any
	var one map[string]any
	if err := json.Unmarshal(raw, &one); err == nil && one != nil {
		objects = []map[string]any{one}
	} else if err := json.Unmarshal(raw, &objects); err != nil {
		return "", ""
	}
	found := map[string][2]string{}
	for _, o := range objects {
		for k, v := range o {
			norm := strings.Map(func(r rune) rune {
				if r >= 'A' && r <= 'Z' {
					return r + ('a' - 'A')
				}
				if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
					return r
				}
				return -1
			}, k)
			var s string
			switch t := v.(type) {
			case string:
				s = t
			case []any:
				if len(t) > 0 {
					s, _ = t[0].(string)
				}
			}
			if s = strings.TrimSpace(s); s != "" {
				if _, ok := found[norm]; !ok {
					found[norm] = [2]string{k, s}
				}
			}
		}
	}
	for _, want := range ownerTagKeys {
		if kv, ok := found[want]; ok {
			return kv[0], kv[1]
		}
	}
	return "", ""
}

// saveContextStatuses keeps the context's statuses on the anomaly row.
func saveContextStatuses(dbms *database.DatabaseManager, anomalyId string, c *spendContext) {
	if c == nil || anomalyId == "" {
		return
	}
	raw, err := json.Marshal(map[string]any{"context_facts": c.statuses()})
	if err != nil {
		return
	}
	if _, err := dbms.Db.Exec(`UPDATE anomaly SET reference_value = reference_value || $1::jsonb WHERE id = $2`, string(raw), anomalyId); err != nil {
		slog.Error("spend-anomaly: context: saving statuses failed", "error", err, "anomaly", anomalyId)
	}
}

// ourChangeText is how a change of ours reads in the digest.
func ourChangeText(c ourChange) string {
	if c.Rule == "pod_right_sizing" {
		return fmt.Sprintf("Rightsizing raised %s's requests", c.Resource)
	}
	return fmt.Sprintf("%s applied to %s", c.Rule, c.Resource)
}

// clusterChangeText is how a cluster change reads in the digest.
func clusterChangeText(c clusterChange) string {
	what := []string{}
	switch {
	case c.Created:
		what = append(what, "created")
	default:
		if c.ReplicasFrom != nil && c.ReplicasTo != nil {
			what = append(what, fmt.Sprintf("replicas %d → %d", *c.ReplicasFrom, *c.ReplicasTo))
		}
		if c.CPUTo != "" {
			what = append(what, fmt.Sprintf("CPU request %s → %s", c.CPUFrom, c.CPUTo))
		}
		if c.MemoryTo != "" {
			what = append(what, fmt.Sprintf("memory request %s → %s", c.MemoryFrom, c.MemoryTo))
		}
	}
	if len(what) == 0 {
		what = append(what, "requests raised")
	}
	return fmt.Sprintf("%s in %s: %s", c.Workload, c.Cluster, strings.Join(what, ", "))
}

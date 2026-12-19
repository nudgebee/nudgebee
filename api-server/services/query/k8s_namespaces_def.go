package query

import (
	"nudgebee/services/security"
	"strings"

	"github.com/google/uuid"
)

// k8sNamespacesDef is the DefGenerator of k8s_namespaces_v2. pod_count and
// workload_count used to be correlated subqueries in the SELECT list. The
// namespaces page sorts by pod_count, so Postgres ran one count per namespace
// before it could apply LIMIT: 1,783 namespaces at ~4ms each took 7.8s on dev
// (#43351). Here each count is one grouped pass over the account's active pods
// or workloads, joined by namespace name, and only when the request reads it
// (same approach as pod_count on k8s_nodes_v2, #39743).
//
// k8s_namespaces stores tenant_id and cloud_account_id as text while k8s_pods
// and k8s_workloads use uuid. Postgres can't carry an outer account filter
// across that cast into the grouped subquery, so the tenant and account scope
// are written into each subquery here. Without them a pass would group every
// pod the database holds.
func k8sNamespacesDef(ctx *security.RequestContext, _ string, request QueryRequest) (string, QueryRequest, error) {
	needPods := requestReferencesColumns(request, map[string]bool{"pod_count": true})
	needWorkloads := requestReferencesColumns(request, map[string]bool{"workload_count": true})
	if !needPods && !needWorkloads {
		return "k8s_namespaces", request, nil
	}

	scope := k8sNamespacesCountScope(ctx.GetSecurityContext().GetTenantId(), request)

	podCount, podJoin := "0", ""
	if needPods {
		podCount = "COALESCE(pc.pod_count, 0)"
		podJoin = `
		LEFT JOIN (SELECT tenant_id, cloud_account_id, namespace, COUNT(*) AS pod_count
			FROM k8s_pods
			WHERE is_active = true` + scope + `
			GROUP BY tenant_id, cloud_account_id, namespace) pc
			ON pc.tenant_id = ns.tenant_id::uuid AND pc.cloud_account_id = ns.cloud_account_id::uuid AND pc.namespace = ns.name`
	}
	workloadCount, workloadJoin := "0", ""
	if needWorkloads {
		workloadCount = "COALESCE(wc.workload_count, 0)"
		workloadJoin = `
		LEFT JOIN (SELECT tenant_id, cloud_account_id, namespace, COUNT(*) AS workload_count
			FROM k8s_workloads
			WHERE is_active = true` + scope + `
			GROUP BY tenant_id, cloud_account_id, namespace) wc
			ON wc.tenant_id = ns.tenant_id::uuid AND wc.cloud_account_id = ns.cloud_account_id::uuid AND wc.namespace = ns.name`
	}

	// The stored pod_count/workload_count columns are left out on purpose: the
	// computed ones take their names.
	def := `(SELECT ns.name, ns.tenant_id, ns.cloud_account_id, ns.is_active, ns.creation_time, ns.updated_at,
		` + podCount + ` AS pod_count, ` + workloadCount + ` AS workload_count
		FROM k8s_namespaces ns` + podJoin + workloadJoin + `
	) AS k8s_namespaces`
	return def, request, nil
}

// k8sNamespacesCountScope returns the tenant and account predicates for the
// count subqueries. It reads the request's account_id filter without removing
// it: the outer query still has to filter the namespaces themselves. Values that
// aren't UUIDs are not pushed down, since comparing them to a uuid column would
// fail the query; the counts are still correct, only less narrowly scanned.
func k8sNamespacesCountScope(tenantId string, request QueryRequest) string {
	scope := ""
	if tenantId != "" && isUUID(tenantId) {
		scope += " AND tenant_id = " + (&postgresDialect{}).QuoteLiteral(tenantId)
	}
	filter, holder := locateBinaryFilter(&request.Where, "account_id")
	if holder == nil {
		return scope
	}
	vals := eqOrInFilterValues(filter)
	if len(vals) == 0 {
		return scope
	}
	for _, v := range vals {
		s, ok := v.(string)
		if !ok || !isUUID(s) {
			return scope
		}
	}
	return scope + eqOrInFilterSQL(filter, "cloud_account_id")
}

// isUUID accepts only the canonical hyphenated form. uuid.Parse also accepts
// forms such as "urn:uuid:..." that Postgres rejects, which would turn an
// empty result into a query error once compared to a uuid column.
func isUUID(s string) bool {
	u, err := uuid.Parse(s)
	return err == nil && u.String() == strings.ToLower(s)
}

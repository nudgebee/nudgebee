package query

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	nsTestTenant  = "11111111-1111-1111-1111-111111111111"
	nsTestAccount = "22222222-2222-2222-2222-222222222222"
	nsTestOther   = "33333333-3333-3333-3333-333333333333"
)

func namespaceListRequest(where QueryWhereClause) QueryRequest {
	return QueryRequest{
		Table:   "k8s_namespaces_v2",
		Columns: cols("name", "workload_count", "pod_count", "creation_time"),
		Where:   where,
		OrderBy: []QueryOrderBy{{Column: "pod_count", Order: "desc"}},
		Limit:   10,
	}
}

func accountEq(id string) QueryWhereClause {
	return QueryWhereClause{Binary: BinaryWhereClause{"account_id": {Eq: id}}}
}

// The namespaces page sorts by pod_count. As a per-row subquery that ran one
// count per namespace before LIMIT (7.8s for 1,783 namespaces on dev, #43351).
// Each count must now be a single grouped pass joined by namespace.
func TestK8sNamespacesDef_CountsAreGroupedJoins(t *testing.T) {
	def, _, err := k8sNamespacesDef(superAdminCtx(), "", namespaceListRequest(accountEq(nsTestAccount)))
	require.NoError(t, err)

	assert.Contains(t, def, "FROM k8s_pods\n\t\t\tWHERE is_active = true AND cloud_account_id = '"+nsTestAccount+"'")
	assert.Contains(t, def, "GROUP BY tenant_id, cloud_account_id, namespace) pc")
	assert.Contains(t, def, "GROUP BY tenant_id, cloud_account_id, namespace) wc")
	assert.Contains(t, def, "COALESCE(pc.pod_count, 0) AS pod_count")
	assert.Contains(t, def, "COALESCE(wc.workload_count, 0) AS workload_count")
	assert.NotContains(t, def, "k8s_pods.namespace = k8s_namespaces.name", "no correlated per-namespace count")
	assert.True(t, strings.HasSuffix(def, ") AS k8s_namespaces"))
}

// The account filter is copied into the count subqueries, not moved: the outer
// query must still filter the namespaces themselves.
func TestK8sNamespacesDef_KeepsAccountFilterOnNamespaces(t *testing.T) {
	req := namespaceListRequest(accountEq(nsTestAccount))
	_, out, err := k8sNamespacesDef(superAdminCtx(), "", req)
	require.NoError(t, err)

	assert.Equal(t, nsTestAccount, out.Where.Binary["account_id"][Eq])
}

func TestK8sNamespacesDef_OnlyJoinsWhatTheRequestReads(t *testing.T) {
	plain := QueryRequest{Table: "k8s_namespaces_v2", Columns: cols("name", "account_id"), Where: accountEq(nsTestAccount)}
	def, _, err := k8sNamespacesDef(superAdminCtx(), "", plain)
	require.NoError(t, err)
	assert.Equal(t, "k8s_namespaces", def)

	podsOnly := QueryRequest{Table: "k8s_namespaces_v2", Columns: cols("name", "pod_count"), Where: accountEq(nsTestAccount)}
	def, _, err = k8sNamespacesDef(superAdminCtx(), "", podsOnly)
	require.NoError(t, err)
	assert.Contains(t, def, "FROM k8s_pods")
	assert.NotContains(t, def, "FROM k8s_workloads")
	assert.Contains(t, def, "0 AS workload_count")
}

func TestK8sNamespacesCountScope(t *testing.T) {
	t.Run("tenant and eq account", func(t *testing.T) {
		got := k8sNamespacesCountScope(nsTestTenant, namespaceListRequest(accountEq(nsTestAccount)))
		assert.Equal(t, " AND tenant_id = '"+nsTestTenant+"' AND cloud_account_id = '"+nsTestAccount+"'", got)
	})
	t.Run("security layer's IN list under _and", func(t *testing.T) {
		where := QueryWhereClause{Binary: BinaryWhereClause{}, And: []QueryWhereClause{
			{Binary: BinaryWhereClause{"account_id": {In: []string{nsTestAccount, nsTestOther}}}},
		}}
		got := k8sNamespacesCountScope(nsTestTenant, namespaceListRequest(where))
		assert.Equal(t, " AND tenant_id = '"+nsTestTenant+"' AND cloud_account_id IN ('"+nsTestAccount+"','"+nsTestOther+"')", got)
	})
	t.Run("non-uuid account is not pushed into a uuid comparison", func(t *testing.T) {
		got := k8sNamespacesCountScope(nsTestTenant, namespaceListRequest(accountEq("demo")))
		assert.Equal(t, " AND tenant_id = '"+nsTestTenant+"'", got)
	})
	t.Run("uuid forms Postgres rejects are not pushed", func(t *testing.T) {
		for _, v := range []string{"urn:uuid:" + nsTestAccount, "{" + nsTestAccount + "}"} {
			got := k8sNamespacesCountScope(nsTestTenant, namespaceListRequest(accountEq(v)))
			assert.Equal(t, " AND tenant_id = '"+nsTestTenant+"'", got, v)
		}
	})
	t.Run("account inside _or is not pushed", func(t *testing.T) {
		where := QueryWhereClause{Binary: BinaryWhereClause{}, Or: []QueryWhereClause{accountEq(nsTestAccount), accountEq(nsTestOther)}}
		got := k8sNamespacesCountScope(nsTestTenant, namespaceListRequest(where))
		assert.Equal(t, " AND tenant_id = '"+nsTestTenant+"'", got)
	})
	t.Run("super admin without tenant", func(t *testing.T) {
		assert.Equal(t, "", k8sNamespacesCountScope("", namespaceListRequest(QueryWhereClause{Binary: BinaryWhereClause{}})))
	})
}

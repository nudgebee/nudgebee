package anomoly

import (
	"encoding/json"
	"testing"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/ownership"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// linkCluster adds a Kubernetes account that names the fixture's cloud account
// as its provider account, and returns its id.
func (f *spendFixture) linkCluster(name string) string {
	_, err := f.db.Exec(`UPDATE cloud_accounts SET account_number = 'billing-123' WHERE id = $1`, f.account)
	require.NoError(f.t, err)
	id := uuid.NewString()
	_, err = f.db.Exec(`INSERT INTO cloud_accounts (id, tenant, account_name, cloud_provider, status) VALUES ($1, $2, $3, 'K8S', 'ACTIVE')`, id, f.tenant, name)
	require.NoError(f.t, err)
	_, err = f.db.Exec(`INSERT INTO cloud_account_attrs (name, value, cloud_account_id) VALUES ('k8s_provider_account_number', 'billing-123', $1)`, id)
	require.NoError(f.t, err)
	return id
}

// applied records a resolution of a recommendation on a resource of an account.
func (f *spendFixture) applied(account, resource, rule string, savings float64, status string, at time.Time) {
	rec := uuid.NewString()
	_, err := f.db.Exec(`INSERT INTO recommendation (id, cloud_account_id, resource_id, estimated_savings, rule_name) VALUES ($1, $2, $3, $4, $5)`,
		rec, account, resource, savings, rule)
	require.NoError(f.t, err)
	_, err = f.db.Exec(`INSERT INTO recommendation_resolution (recommendation_id, status, created_at) VALUES ($1, $2, $3)`, rec, status, at)
	require.NoError(f.t, err)
}

// workloadObj is a recorded workload object as the cluster agent sends it.
func workloadObj(name string, replicas int, cpu, memory string) map[string]any {
	return map[string]any{
		"metadata": map[string]any{"name": name, "namespace": "shop", "generation": 7},
		"spec": map[string]any{
			"replicas": replicas,
			"template": map[string]any{"spec": map[string]any{"containers": []any{
				map[string]any{"name": name, "resources": map[string]any{
					"limits":   map[string]any{"cpu": "1", "memory": "1Gi"},
					"requests": map[string]any{"cpu": cpu, "memory": memory},
				}},
			}}},
		},
	}
}

// changeEvent records a workload change on a cluster, with its evidence shaped
// as the cluster agent sends it: the change object as a JSON string, beside a
// rendered table.
func (f *spendFixture) changeEvent(cluster, name string, at time.Time, oldObj, obj map[string]any) {
	change, err := json.Marshal(map[string]any{
		"operation": "update", "kind": "Deployment", "clusterUid": "", "apiVersion": "apps/v1",
		"description": "A `Deployment` in namespace `shop` has been `Updated`",
		"obj":         obj, "oldObj": oldObj,
	})
	require.NoError(f.t, err)
	evidences, err := json.Marshal([]any{
		map[string]any{"type": "table", "data": map[string]any{"headers": []string{"field", "old", "new"}, "rows": []any{}}},
		map[string]any{"type": "json", "data": string(change)},
	})
	require.NoError(f.t, err)
	_, err = f.db.Exec(`INSERT INTO events (tenant, cloud_account_id, aggregation_key, subject_type, subject_name, subject_namespace, created_at, evidences)
		VALUES ($1, $2, $3, 'deployment', $4, 'shop', $5, $6)`, f.tenant, cluster, k8sChangeAggregationKey, name, at, string(evidences))
	require.NoError(f.t, err)
}

func contextFor(t *testing.T, f *spendFixture, anomalyType AnomalyType, name string, start time.Time) *spendFacts {
	t.Helper()
	facts := factsFor(t, f, anomalyType, name, start, 100)
	require.NotNil(t, facts)
	require.NotNil(t, facts.Context)
	return facts
}

func TestSpendContext_ChangesAroundTheStart_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	start := f.target.AddDate(0, 0, -10)
	day := func(offset int) time.Time { return start.AddDate(0, 0, offset).Add(10 * time.Hour) }

	nodes := f.resource("Compute Engine", "pool-node-a", f.target.AddDate(0, 0, -200))
	quiet := f.resource("Compute Engine", "pool-node-b", f.target.AddDate(0, 0, -200))
	_, err := db.Exec(`UPDATE cloud_resourses SET tags = '{"Team": ["payments"], "eks:eni:owner": ["vpc-cni"]}' WHERE id = $1`, nodes)
	require.NoError(t, err)
	for back := 0; back <= 45; back++ {
		amount := 100.0
		if !f.target.AddDate(0, 0, -back).Before(start) {
			amount = 900
		}
		f.spend(nodes, back, amount)
		f.spend(quiet, back, 20)
	}
	cluster := f.linkCluster("shop-prod")

	// Ours: an upsize on the top resource, one on a cluster workload, a downsize
	// (saves money, so left out), and an upsize outside the window.
	f.applied(f.account, nodes, "vm_right_sizing", -40, "Success", day(-1))
	api := uuid.NewString()
	_, err = db.Exec(`INSERT INTO cloud_resourses (id, service_name, name, resourse_id, account) VALUES ($1, 'Deployment', 'api', 'api', $2)`, api, cluster)
	require.NoError(t, err)
	f.applied(cluster, api, "pod_right_sizing", -12, "Success", day(-2))
	f.applied(cluster, api, "pod_right_sizing", 30, "Success", day(0))
	f.applied(f.account, nodes, "vm_right_sizing", -40, "Success", day(-9))

	// The cluster: checkout scales out, search raises its requests, the
	// autoscaler takes web up and back down, and api is our own change.
	f.changeEvent(cluster, "checkout", day(-1), workloadObj("checkout", 2, "250m", "256Mi"), workloadObj("checkout", 6, "250m", "256Mi"))
	f.changeEvent(cluster, "search", day(0), workloadObj("search", 1, "500m", "1Gi"), workloadObj("search", 1, "2", "4Gi"))
	f.changeEvent(cluster, "web", day(-2), workloadObj("web", 2, "100m", "128Mi"), workloadObj("web", 8, "100m", "128Mi"))
	f.changeEvent(cluster, "web", day(1), workloadObj("web", 8, "100m", "128Mi"), workloadObj("web", 2, "100m", "128Mi"))
	f.changeEvent(cluster, "api", day(-2), workloadObj("api", 2, "100m", "128Mi"), workloadObj("api", 2, "400m", "128Mi"))
	f.changeEvent(cluster, "batch", day(-6), workloadObj("batch", 1, "100m", "128Mi"), workloadObj("batch", 9, "100m", "128Mi"))

	facts := contextFor(t, f, MetricAnomolyTypeCloudSpendService, "Compute Engine", start)
	c := facts.Context

	assert.Equal(t, factFound, c.Linked.Status)
	require.Len(t, c.LinkedClusters, 1)
	assert.Equal(t, "shop-prod", c.LinkedClusters[0].Name)

	assert.Equal(t, factFound, c.Ours.Status)
	require.Len(t, c.OurChanges, 2, "the downsize and the change outside the window are left out")
	assert.True(t, c.OurChanges[0].OnTopContributor, "the change on the top resource comes first")
	assert.Equal(t, "pool-node-a", c.OurChanges[0].Resource)
	assert.False(t, c.OurChanges[1].OnTopContributor)
	assert.Equal(t, "api", c.OurChanges[1].Resource)

	assert.Equal(t, factFound, c.Cluster.Status)
	assert.Empty(t, c.Cluster.Reason)
	names := []string{}
	for _, ch := range c.ClusterChanges {
		names = append(names, ch.Workload)
	}
	assert.Equal(t, []string{"search", "checkout"}, names, "ranked by CPU added; web nets out, api is ours, batch is outside the window")
	checkout := c.ClusterChanges[1]
	require.NotNil(t, checkout.ReplicasFrom)
	assert.Equal(t, int64(2), *checkout.ReplicasFrom)
	assert.Equal(t, int64(6), *checkout.ReplicasTo)
	assert.Equal(t, int64(1000), checkout.AddedCPUMillis)
	assert.Equal(t, "2", c.ClusterChanges[0].CPUTo)
	assert.Equal(t, "4Gi", c.ClusterChanges[0].MemoryTo)

	require.NotNil(t, c.Owner)
	assert.Equal(t, possibleOwner{Name: "payments", Source: "tag", TagKey: "Team"}, *c.Owner)

	// A cluster with no name still keeps our own change off the cluster list.
	_, err = db.Exec(`UPDATE cloud_accounts SET account_name = '' WHERE id = $1`, cluster)
	require.NoError(t, err)
	unnamed := contextFor(t, f, MetricAnomolyTypeCloudSpendService, "Compute Engine", start).Context
	for _, ch := range unnamed.ClusterChanges {
		assert.NotEqual(t, "api", ch.Workload, "api is our change, listed once")
	}
	_, err = db.Exec(`UPDATE cloud_accounts SET account_name = 'shop-prod' WHERE id = $1`, cluster)
	require.NoError(t, err)

	labels := spendFactsLabels("a1", facts)
	assert.Equal(t, "vm_right_sizing applied to pool-node-a", labels[LabelAnomalyOurChange])
	assert.Equal(t, day(-1).Format("2006-01-02"), labels[LabelAnomalyOurChangeDate])
	assert.Equal(t, "search in shop-prod: CPU request 500m → 2, memory request 1Gi → 4Gi", labels[LabelAnomalyClusterChange])

	// The statuses land on the anomaly row, beside what is already there.
	id := f.anomaly(MetricAnomolyTypeCloudSpendService, "Compute Engine", "OPEN", openRef(start, 100))
	dbms, err := database.GetDatabaseManager(database.Metastore)
	require.NoError(t, err)
	saveContextStatuses(dbms, id, c)
	ref := f.row(id).ref(t)
	assert.Equal(t, 100.0, ref["frozen_mean"])
	statuses, ok := ref["context_facts"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, map[string]any{"status": "found"}, statuses["cluster_changes"])
	assert.Equal(t, map[string]any{"status": "found"}, statuses["possible_owner"])
}

// The change on the top contributor survives the read limit, however many
// other changes came before it in the window.
func TestSpendContext_TopContributorChangeBeyondTheLimit_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	start := f.target.AddDate(0, 0, -10)
	nodes := f.resource("Compute Engine", "pool-node-a", f.target.AddDate(0, 0, -200))
	other := f.resource("Compute Engine", "pool-node-b", f.target.AddDate(0, 0, -200))
	for back := 0; back <= 45; back++ {
		amount := 100.0
		if !f.target.AddDate(0, 0, -back).Before(start) {
			amount = 900
		}
		f.spend(nodes, back, amount)
		f.spend(other, back, 20)
	}
	for i := 0; i < ourChangesLimit+5; i++ {
		f.applied(f.account, other, "vm_right_sizing", -1, "Success", start.AddDate(0, 0, -3).Add(time.Duration(i)*time.Minute))
	}
	f.applied(f.account, nodes, "vm_right_sizing", -40, "Success", start.Add(12*time.Hour))

	c := contextFor(t, f, MetricAnomolyTypeCloudSpendService, "Compute Engine", start).Context

	require.Len(t, c.OurChanges, ourChangesLimit)
	assert.True(t, c.OurChanges[0].OnTopContributor)
	assert.Equal(t, "pool-node-a", c.OurChanges[0].Resource)
}

func TestSpendContext_NoLinkedCluster_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	start := f.target.AddDate(0, 0, -10)
	r := f.service("Cloud SQL")
	for back := 0; back <= 45; back++ {
		f.spend(r, back, 50)
	}
	resolveOwner = func(tenant, resourceType, resourceKey string) (ownership.OwnerResult, error) {
		assert.Equal(t, f.tenant, tenant)
		return ownership.OwnerResult{ResourceType: resourceType, ResourceKey: resourceKey, Found: true, OwnerName: "Data team", Source: "manual", Via: "self"}, nil
	}

	c := contextFor(t, f, MetricAnomolyTypeCloudSpendService, "Cloud SQL", start).Context

	assert.Equal(t, factNone, c.Linked.Status)
	assert.Equal(t, factNone, c.Ours.Status)
	assert.Equal(t, contextStatus{Status: factCouldNotCheck, Reason: "no cluster is linked to this account"}, c.Cluster)
	require.NotNil(t, c.Owner)
	assert.Equal(t, possibleOwner{Name: "Data team", Source: "assigned"}, *c.Owner)
}

func TestSpendContext_ClusterWithoutChangeTracking_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	start := f.target.AddDate(0, 0, -10)
	r := f.service("Compute Engine")
	for back := 0; back <= 45; back++ {
		f.spend(r, back, 50)
	}
	cluster := f.linkCluster("shop-dev")
	// A change long before the window says the cluster once tracked changes,
	// not that it does now.
	f.changeEvent(cluster, "checkout", start.AddDate(0, 0, -30), workloadObj("checkout", 1, "1", "1Gi"), workloadObj("checkout", 3, "1", "1Gi"))

	c := contextFor(t, f, MetricAnomolyTypeCloudSpendService, "Compute Engine", start).Context

	assert.Equal(t, factFound, c.Linked.Status)
	assert.Equal(t, contextStatus{Status: factCouldNotCheck, Reason: "the linked cluster records no changes"}, c.Cluster)
	assert.Empty(t, c.ClusterChanges)
	assert.Equal(t, factNone, c.OwnerStatus.Status)
	assert.Nil(t, c.Owner)

	// With a second, tracked cluster, the first is named rather than blocking the check.
	tracked := f.linkCluster("shop-prod")
	f.changeEvent(tracked, "checkout", start.Add(10*time.Hour), workloadObj("checkout", 1, "1", "1Gi"), workloadObj("checkout", 3, "1", "1Gi"))
	c = contextFor(t, f, MetricAnomolyTypeCloudSpendService, "Compute Engine", start).Context
	assert.Equal(t, contextStatus{Status: factFound, Reason: "shop-dev records no changes"}, c.Cluster)
	assert.Equal(t, []string{"shop-dev"}, c.UntrackedClusters)
}

func TestSpendContext_UnreadableChangeEvents_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	start := f.target.AddDate(0, 0, -10)
	r := f.service("Compute Engine")
	for back := 0; back <= 45; back++ {
		f.spend(r, back, 50)
	}
	cluster := f.linkCluster("shop-prod")
	_, err := db.Exec(`INSERT INTO events (tenant, cloud_account_id, aggregation_key, subject_type, subject_name, subject_namespace, created_at, evidences)
		VALUES ($1, $2, $3, 'deployment', 'checkout', 'shop', $4, '[{"type": "json", "data": {"changed": true}}]')`,
		f.tenant, cluster, k8sChangeAggregationKey, start)
	require.NoError(t, err)

	c := contextFor(t, f, MetricAnomolyTypeCloudSpendService, "Compute Engine", start).Context

	assert.Equal(t, contextStatus{Status: factCouldNotCheck, Reason: "the cluster's change events could not be read"}, c.Cluster)
}

func TestOwnerTag(t *testing.T) {
	cases := []struct {
		raw, key, value string
	}{
		{`{"Owner": "alice@example.com", "team": "payments"}`, "Owner", "alice@example.com"},
		{`{"aws:createdBy": "arn:aws:iam::1:user/bob", "Team": ["payments"]}`, "Team", "payments"},
		{`[{"app": "api", "created-by": "ci"}]`, "created-by", "ci"},
		{`{"eks:eni:owner": ["vpc-cni"]}`, "", ""},
		{`{"owner": ""}`, "", ""},
		{`null`, "", ""},
	}
	for _, c := range cases {
		key, value := ownerTag(json.RawMessage(c.raw))
		assert.Equal(t, c.key, key, c.raw)
		assert.Equal(t, c.value, value, c.raw)
	}
}

// An AKS cluster reports its subscription id as its provider account, while an
// Azure account's account_number is its Entra tenant id and its subscriptions
// are listed in assume_role. The cluster must still be found as linked.
func TestSpendContext_AKSClusterLinkedBySubscription_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	start := f.target.AddDate(0, 0, -10)
	r := f.service("Virtual Machines")
	for back := 0; back <= 45; back++ {
		f.spend(r, back, 50)
	}
	_, err := f.db.Exec(`UPDATE cloud_accounts SET cloud_provider = 'Azure', account_number = 'entra-tenant-1',
		assume_role = '00000000-0000-0000-0000-00000000000a, 00000000-0000-0000-0000-00000000000B,' WHERE id = $1`, f.account)
	require.NoError(t, err)

	addCluster := func(name, reported string) {
		id := uuid.NewString()
		_, err := f.db.Exec(`INSERT INTO cloud_accounts (id, tenant, account_name, cloud_provider, status) VALUES ($1, $2, $3, 'K8S', 'ACTIVE')`, id, f.tenant, name)
		require.NoError(t, err)
		_, err = f.db.Exec(`INSERT INTO cloud_account_attrs (name, value, cloud_account_id) VALUES ('k8s_provider_account_number', $1, $2)`, reported, id)
		require.NoError(t, err)
	}
	addCluster("aks-prod", "00000000-0000-0000-0000-00000000000b")  // second subscription, other case
	addCluster("aks-other", "00000000-0000-0000-0000-00000000000c") // a subscription this account does not hold
	addCluster("aks-blank", "")                                     // the trailing comma above must not match an empty value

	c := contextFor(t, f, MetricAnomolyTypeCloudSpendService, "Virtual Machines", start).Context

	assert.Equal(t, factFound, c.Linked.Status)
	require.Len(t, c.LinkedClusters, 1)
	assert.Equal(t, "aks-prod", c.LinkedClusters[0].Name)
}

// The subscription match is Azure-only: a non-Azure account whose assume_role
// happens to hold the reported value (an AWS role ARN never does, but the
// column is free text) does not link the cluster.
func TestSpendContext_SubscriptionMatchIsAzureOnly_DB(t *testing.T) {
	db := spendLifecycleDB(t)
	f := newSpendFixture(t, db, "ACTIVE")
	start := f.target.AddDate(0, 0, -10)
	r := f.service("Compute Engine")
	for back := 0; back <= 45; back++ {
		f.spend(r, back, 50)
	}
	_, err := f.db.Exec(`UPDATE cloud_accounts SET account_number = 'project-1', assume_role = 'shared-value' WHERE id = $1`, f.account)
	require.NoError(t, err)
	id := uuid.NewString()
	_, err = f.db.Exec(`INSERT INTO cloud_accounts (id, tenant, account_name, cloud_provider, status) VALUES ($1, $2, 'gke-x', 'K8S', 'ACTIVE')`, id, f.tenant)
	require.NoError(t, err)
	_, err = f.db.Exec(`INSERT INTO cloud_account_attrs (name, value, cloud_account_id) VALUES ('k8s_provider_account_number', 'shared-value', $1)`, id)
	require.NoError(t, err)

	c := contextFor(t, f, MetricAnomolyTypeCloudSpendService, "Compute Engine", start).Context

	assert.Equal(t, factNone, c.Linked.Status)
	assert.Empty(t, c.LinkedClusters)
}

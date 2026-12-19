package recommendation

// Scenario test for the K8s spot recommendation candidate queries. It builds
// the tables the queries read in a throwaway schema inside one transaction,
// seeds synthetic nodes / workloads / pods / spends, runs the exact eligibility
// queries used by processSpotInstanceRecommendations, asserts which workloads
// and CronJobs are surfaced and what they would save, then ROLLS BACK, so
// nothing is persisted and the real tables of the database are never touched.
//
// DB-gated: skips with no database, fails in the job that provisions one.
// Run locally with:
//
//	APP_DATABASE_URL=postgres://... go test ./recommendation/ -run TestSpotRecommendationScenarios_DB -v

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testTenant  = "aaaaaaaa-0000-4000-8000-000000000001"
	testAccount = "aaaaaaaa-0000-4000-8000-000000000002"
)

// spotTestSchema mirrors the columns of the real tables that the spot queries
// read, typed as the real tables type them.
const spotTestSchema = `
CREATE TABLE k8s_pods (tenant_id uuid NOT NULL, cloud_account_id uuid NOT NULL, cloud_resource_id uuid NOT NULL, external_id text NOT NULL,
	name text NOT NULL, workload_type text NOT NULL, workload_name text NOT NULL, namespace text NOT NULL, status text NOT NULL,
	node_name text NOT NULL, is_active boolean NOT NULL, creation_time timestamp NOT NULL, last_seen timestamp NOT NULL, meta jsonb);
CREATE TABLE k8s_workloads (tenant_id uuid NOT NULL, cloud_account_id uuid NOT NULL, cloud_resource_id uuid NOT NULL, external_id text NOT NULL,
	namespace text NOT NULL, is_active boolean NOT NULL, total_pods integer NOT NULL, ready_pods integer NOT NULL, name text NOT NULL,
	kind text NOT NULL, creation_time timestamp NOT NULL, last_seen timestamp NOT NULL, labels jsonb NOT NULL, meta jsonb NOT NULL);
CREATE TABLE k8s_nodes (tenant_id uuid NOT NULL, cloud_account_id uuid NOT NULL, name text NOT NULL, is_active boolean NOT NULL,
	node_type text, memory_capacity integer NOT NULL, cpu_capacity float8 NOT NULL, memory_allocatable integer NOT NULL,
	cpu_allocatable float8 NOT NULL, meta jsonb, cloud_resource_id uuid NOT NULL);
CREATE TABLE spends (date timestamp NOT NULL, amount float8 NOT NULL, tenant uuid NOT NULL, cloud_account uuid NOT NULL, cloud_resource_id uuid,
	UNIQUE (tenant, cloud_account, cloud_resource_id, date));
CREATE TABLE cloud_resource_details (cloud_provider text, service_name text, resource_type text, resource_region text, resource_cost float8);
`

func mustExec(t *testing.T, tx *sqlx.Tx, query string, args ...any) {
	t.Helper()
	if _, err := tx.Exec(query, args...); err != nil {
		t.Fatalf("exec failed: %v\nquery: %s", err, query)
	}
}

// seedNode inserts an m5.large node carrying label (a "key":"value" JSON
// fragment, or "") and the node_type the k8s collector derives from it.
func seedNode(t *testing.T, tx *sqlx.Tx, name, label, nodeType string, isActive bool) {
	t.Helper()
	seedTypedNode(t, tx, name, "m5.large", label, nodeType, isActive)
}

func seedTypedNode(t *testing.T, tx *sqlx.Tx, name, instanceType, label, nodeType string, isActive bool) {
	t.Helper()
	if label != "" {
		label += ","
	}
	meta := fmt.Sprintf(`{"node_info":{"labels":{%s"node.kubernetes.io/instance-type":%q,"topology.kubernetes.io/region":"us-east-1"}}}`, label, instanceType)
	mustExec(t, tx, `INSERT INTO k8s_nodes (tenant_id, cloud_account_id, name, is_active, node_type, memory_capacity, cpu_capacity, memory_allocatable, cpu_allocatable, cloud_resource_id, meta)
		VALUES ($1,$2,$3,$4,$5,16,8,15,7,gen_random_uuid(),$6)`, testTenant, testAccount, name, isActive, nodeType, meta)
}

// seedWorkload inserts a k8s_workloads row and returns its cloud_resource_id.
func seedWorkload(t *testing.T, tx *sqlx.Tx, name, kind, namespace string, totalPods int, isActive bool, meta string) string {
	t.Helper()
	var crid string
	err := tx.QueryRow(`INSERT INTO k8s_workloads (tenant_id, cloud_account_id, cloud_resource_id, external_id, namespace, is_active, total_pods, ready_pods, name, kind, creation_time, last_seen, labels, meta)
		VALUES ($1,$2,gen_random_uuid(),$3,$4,$5,$6,$6,$7,$8,now(),now(),'{}',$9) RETURNING cloud_resource_id::text`,
		testTenant, testAccount, name+"-ext", namespace, isActive, totalPods, name, kind, meta).Scan(&crid)
	if err != nil {
		t.Fatalf("seedWorkload(%s) failed: %v", name, err)
	}
	return crid
}

// seedPod inserts a k8s_pods row and returns its cloud_resource_id.
func seedPod(t *testing.T, tx *sqlx.Tx, name, namespace, status string, isActive bool, lastSeen time.Time, meta string) string {
	t.Helper()
	var crid string
	err := tx.QueryRow(`INSERT INTO k8s_pods (tenant_id, cloud_account_id, cloud_resource_id, external_id, name, workload_type, workload_name, namespace, status, node_name, is_active, creation_time, last_seen, meta)
		VALUES ($1,$2,gen_random_uuid(),$3,$4,'','',$5,$6,'',$7,now(),$8,$9) RETURNING cloud_resource_id::text`,
		testTenant, testAccount, name+"-ext", name, namespace, status, isActive, lastSeen, meta).Scan(&crid)
	if err != nil {
		t.Fatalf("seedPod(%s) failed: %v", name, err)
	}
	return crid
}

func seedDeploymentPod(t *testing.T, tx *sqlx.Tx, podName, controller, namespace, node, status string, isActive bool) string {
	t.Helper()
	meta := fmt.Sprintf(`{"controllerKind":"Deployment","controller":%q,"namespace":%q,"node":%q}`, controller, namespace, node)
	return seedPod(t, tx, podName, namespace, status, isActive, time.Now(), meta)
}

func seedJobPod(t *testing.T, tx *sqlx.Tx, podName, jobName, namespace, node, status string, lastSeen time.Time) string {
	t.Helper()
	meta := fmt.Sprintf(`{"namespace":%q,"node":%q,"config":{"labels":{"job-name":%q}}}`, namespace, node, jobName)
	return seedPod(t, tx, podName, namespace, status, true, lastSeen, meta)
}

// seedSpend records amount as the pod's spend for the day daysAgo days before today.
func seedSpend(t *testing.T, tx *sqlx.Tx, podCrid string, daysAgo int, amount float64) {
	t.Helper()
	mustExec(t, tx, `INSERT INTO spends (date, amount, tenant, cloud_account, cloud_resource_id) VALUES (current_date - $1::int, $2, $3, $4, $5)`,
		daysAgo, amount, testTenant, testAccount, podCrid)
}

func field(row map[string]any, key string) string {
	switch v := row[key].(type) {
	case []byte:
		return string(v)
	case string:
		return v
	case nil:
		return ""
	default:
		return fmt.Sprintf("%v", v)
	}
}

// saving returns a row's estimated_saving, failing unless the driver scanned it
// as a float64: the FinOps score reads estimated_savings as a number and scores
// any other type as zero savings.
func saving(t *testing.T, row map[string]any) float64 {
	t.Helper()
	v, ok := row["estimated_saving"].(float64)
	require.Truef(t, ok, "estimated_saving scanned as %T, want float64", row["estimated_saving"])
	return v
}

// byController indexes result rows by their controller_name and also returns
// how many rows carried each name (to assert de-duplication).
func byController(rows []map[string]any) (map[string]map[string]any, map[string]int) {
	idx := map[string]map[string]any{}
	count := map[string]int{}
	for _, r := range rows {
		name := field(r, "controller_name")
		idx[name] = r
		count[name]++
	}
	return idx, count
}

func TestSpotRecommendationScenarios_DB(t *testing.T) {
	url := os.Getenv("APP_DATABASE_URL")
	if url == "" {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatal("REQUIRE_DB_TESTS is set but APP_DATABASE_URL is empty")
		}
		t.Skip("skipping: APP_DATABASE_URL is not set")
	}
	db, err := sqlx.Connect("postgres", url)
	if err != nil {
		if os.Getenv("REQUIRE_DB_TESTS") == "true" {
			t.Fatalf("REQUIRE_DB_TESTS is set but the database is not accessible: %v", err)
		}
		t.Skipf("skipping: database not accessible: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tx, err := db.Beginx()
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }() // never persist test data

	mustExec(t, tx, `CREATE SCHEMA zz_spot_recommendation_test`)
	mustExec(t, tx, `SET LOCAL search_path TO zz_spot_recommendation_test`)
	mustExec(t, tx, spotTestSchema)
	// m5.large has two pricing rows and c5.large one, as instance types do on real
	// data; pods on m5.large must not weigh more in a workload's average spend.
	mustExec(t, tx, `INSERT INTO cloud_resource_details (cloud_provider, service_name, resource_type, resource_region, resource_cost)
		VALUES ('aws','ec2','m5.large','us-east-1',0.096), ('aws','ec2-linux','m5.large','us-east-1',0.096),
		       ('aws','ec2','c5.large','us-east-1',0.085)`)

	// --- nodes ------------------------------------------------------------
	// node_type is what the k8s collector derives from each provider's label.
	seedNode(t, tx, "node-od", "", "on-demand", true)
	seedNode(t, tx, "node-od", "", "on-demand", false) // retired node whose name was reused: repeats every pod row on node-od
	seedNode(t, tx, "node-eks-od", `"eks.amazonaws.com/capacityType":"ON_DEMAND"`, "ON_DEMAND", true)
	seedTypedNode(t, tx, "node-c5-od", "c5.large", "", "on-demand", true)
	seedNode(t, tx, "node-spot", `"karpenter.sh/capacity-type":"spot"`, "spot", true)
	seedNode(t, tx, "node-aks-spot", `"kubernetes.azure.com/scalesetpriority":"spot"`, "spot", true)
	seedNode(t, tx, "node-gke-spot", `"cloud.google.com/gke-provisioning":"spot"`, "spot", true)
	seedNode(t, tx, "node-spotio", `"spotinst.io/node-lifecycle":"spot"`, "spot", true)

	// --- workload (Deployment / ReplicaSet / Rollout) scenarios -----------
	wlMeta := func(ns string, total int) string { return fmt.Sprintf(`{"total_pods":%d,"namespace":%q}`, total, ns) }

	// W1: multi-pod deployment, running pods on on-demand (+ a terminated pod) -> RECOMMENDED
	seedWorkload(t, tx, "web-od", "Deployment", "default", 3, true, wlMeta("default", 3))
	seedDeploymentPod(t, tx, "web-od-1", "web-od", "default", "node-od", "Running", true)
	seedDeploymentPod(t, tx, "web-od-2", "web-od", "default", "node-od", "Running", true)
	seedDeploymentPod(t, tx, "web-od-3", "web-od", "default", "node-od", "Completed", true) // terminated, must be ignored

	// W2: running pods on spot, only the terminated pod was on on-demand -> NOT recommended
	seedWorkload(t, tx, "web-spot", "Deployment", "default", 3, true, wlMeta("default", 3))
	seedDeploymentPod(t, tx, "web-spot-1", "web-spot", "default", "node-spot", "Running", true)
	seedDeploymentPod(t, tx, "web-spot-2", "web-spot", "default", "node-spot", "Running", true)
	seedDeploymentPod(t, tx, "web-spot-3", "web-spot", "default", "node-od", "Completed", true)

	// W3: single-pod workload -> NOT recommended (total_pods > 1 gate)
	seedWorkload(t, tx, "web-single", "Deployment", "default", 1, true, wlMeta("default", 1))
	seedDeploymentPod(t, tx, "web-single-1", "web-single", "default", "node-od", "Running", true)

	// W4: excluded namespace -> NOT recommended
	seedWorkload(t, tx, "sys-dns", "Deployment", "kube-system", 3, true, wlMeta("kube-system", 3))
	seedDeploymentPod(t, tx, "sys-dns-1", "sys-dns", "kube-system", "node-od", "Running", true)
	seedDeploymentPod(t, tx, "sys-dns-2", "sys-dns", "kube-system", "node-od", "Running", true)

	// W5: active workload but all pods Pending right now -> NOT recommended (status='Running' trade-off)
	seedWorkload(t, tx, "web-pending", "Deployment", "default", 3, true, wlMeta("default", 3))
	seedDeploymentPod(t, tx, "web-pending-1", "web-pending", "default", "node-od", "Pending", true)
	seedDeploymentPod(t, tx, "web-pending-2", "web-pending", "default", "node-od", "Pending", true)

	// W6: inactive workload -> NOT recommended
	seedWorkload(t, tx, "web-inactive", "Deployment", "default", 3, false, wlMeta("default", 3))
	seedDeploymentPod(t, tx, "web-inactive-1", "web-inactive", "default", "node-od", "Running", true)

	// W7-W9: already on AKS, GKE and spot.io spot nodes -> NOT recommended
	for _, c := range []struct{ name, node string }{{"web-aks-spot", "node-aks-spot"}, {"web-gke-spot", "node-gke-spot"}, {"web-spotio", "node-spotio"}} {
		seedWorkload(t, tx, c.name, "Deployment", "default", 2, true, wlMeta("default", 2))
		seedDeploymentPod(t, tx, c.name+"-1", c.name, "default", c.node, "Running", true)
		seedDeploymentPod(t, tx, c.name+"-2", c.name, "default", c.node, "Running", true)
	}

	// W10/W11: 2 and 4 on-demand pods, each spending 10/day -> saving scales with pod count.
	// The pair's partial spend for today and its spend from 40 days ago are outside the window.
	for _, c := range []struct {
		name string
		pods int
		node string
	}{{"web-pair", 2, "node-od"}, {"web-quad", 4, "node-eks-od"}} {
		seedWorkload(t, tx, c.name, "Deployment", "default", c.pods, true, wlMeta("default", c.pods))
		for i := 1; i <= c.pods; i++ {
			pod := seedDeploymentPod(t, tx, fmt.Sprintf("%s-%d", c.name, i), c.name, "default", c.node, "Running", true)
			for day := 1; day <= 3; day++ {
				seedSpend(t, tx, pod, day, 10)
			}
			if c.name == "web-pair" {
				seedSpend(t, tx, pod, 0, 1000)
				seedSpend(t, tx, pod, 40, 1000)
			}
		}
	}

	// W12: 2 pods on on-demand and 1 already on GKE spot -> recommended for the 2 on-demand pods only
	seedWorkload(t, tx, "web-mixed", "Deployment", "default", 3, true, wlMeta("default", 3))
	for i, node := range []string{"node-od", "node-od", "node-gke-spot"} {
		pod := seedDeploymentPod(t, tx, fmt.Sprintf("web-mixed-%d", i+1), "web-mixed", "default", node, "Running", true)
		seedSpend(t, tx, pod, 1, 10)
	}

	// W13: one pod on m5.large (two pricing rows) spending 10/day, one on c5.large
	// (one pricing row) spending 20/day -> average pod-day is 15, not skewed to 10.
	seedWorkload(t, tx, "web-split", "Deployment", "default", 2, true, wlMeta("default", 2))
	for _, c := range []struct {
		node  string
		spend float64
	}{{"node-eks-od", 10}, {"node-c5-od", 20}} {
		pod := seedDeploymentPod(t, tx, "web-split-"+c.node, "web-split", "default", c.node, "Running", true)
		for day := 1; day <= 3; day++ {
			seedSpend(t, tx, pod, day, c.spend)
		}
	}

	// --- CronJob / Job scenarios ------------------------------------------
	// The jobs query joins Job/CronJob workloads on meta->>'namespace', so the
	// namespace must live in the workload meta (not just the column).
	cronMeta := func(ns string) string { return fmt.Sprintf(`{"namespace":%q}`, ns) }
	jobMeta := func(ns, cronjob string) string {
		return fmt.Sprintf(`{"namespace":%q,"job_data":{"parents":[{"kind":"CronJob","name":%q}]}}`, ns, cronjob)
	}

	// C1: recurring CronJob on on-demand with 2 job runs -> ONE recommendation (deduped),
	// saving = 7 days of job-pod spend (7 + 7) scaled to 30 days.
	backupCrid := seedWorkload(t, tx, "backup", "CronJob", "default", 1, true, cronMeta("default"))
	seedWorkload(t, tx, "backup-1", "Job", "default", 1, true, jobMeta("default", "backup"))
	seedWorkload(t, tx, "backup-2", "Job", "default", 1, true, jobMeta("default", "backup"))
	backupPod1 := seedJobPod(t, tx, "backup-1-pod", "backup-1", "default", "node-od", "Completed", time.Now())
	backupPod2 := seedJobPod(t, tx, "backup-2-pod", "backup-2", "default", "node-od", "Completed", time.Now().Add(-2*time.Hour))
	seedSpend(t, tx, backupPod1, 1, 7)
	seedSpend(t, tx, backupPod2, 2, 7)
	seedSpend(t, tx, backupPod2, 0, 1000) // today, partial: outside the window

	// C2: one-off Job with no CronJob parent -> NOT recommended
	seedWorkload(t, tx, "migrate", "Job", "default", 1, true, cronMeta("default"))
	seedJobPod(t, tx, "migrate-pod", "migrate", "default", "node-od", "Completed", time.Now())

	// C3: CronJob already on spot -> NOT recommended (capacity filter)
	seedWorkload(t, tx, "spot-cron", "CronJob", "default", 1, true, cronMeta("default"))
	seedWorkload(t, tx, "spot-cron-1", "Job", "default", 1, true, jobMeta("default", "spot-cron"))
	seedJobPod(t, tx, "spot-cron-1-pod", "spot-cron-1", "default", "node-spot", "Completed", time.Now())

	// C4: CronJob whose last run is older than 7 days -> NOT recommended
	seedWorkload(t, tx, "old-cron", "CronJob", "default", 1, true, cronMeta("default"))
	seedWorkload(t, tx, "old-cron-1", "Job", "default", 1, true, jobMeta("default", "old-cron"))
	seedJobPod(t, tx, "old-cron-1-pod", "old-cron-1", "default", "node-od", "Completed", time.Now().Add(-10*24*time.Hour))

	// C5: CronJob already on GKE spot -> NOT recommended
	seedWorkload(t, tx, "gke-cron", "CronJob", "default", 1, true, cronMeta("default"))
	seedWorkload(t, tx, "gke-cron-1", "Job", "default", 1, true, jobMeta("default", "gke-cron"))
	seedJobPod(t, tx, "gke-cron-1-pod", "gke-cron-1", "default", "node-gke-spot", "Completed", time.Now())

	// --- run the exact eligibility queries --------------------------------
	workloads, err := getSpotEligibleWorkloads(context.Background(), tx, testAccount)
	require.NoError(t, err, "getSpotEligibleWorkloads")
	cronjobs, err := getSpotEligibleCronJobs(context.Background(), tx, testAccount)
	require.NoError(t, err, "getSpotEligibleCronJobs")

	wl, wlCount := byController(workloads)
	cj, cjCount := byController(cronjobs)

	for _, r := range workloads {
		t.Logf("workload %s node_type=%s saving=%s", field(r, "controller_name"), field(r, "node_type"), field(r, "estimated_saving"))
	}
	for _, r := range cronjobs {
		t.Logf("cronjob %s resource_id=%s saving=%s", field(r, "controller_name"), field(r, "resource_id"), field(r, "estimated_saving"))
	}

	// --- workload assertions ----------------------------------------------
	assert.Contains(t, wl, "web-od", "W1: deployment with running on-demand pods should be recommended")
	assert.NotContains(t, wl, "web-spot", "W2: deployment whose only on-demand pod is terminated should NOT be recommended")
	assert.NotContains(t, wl, "web-single", "W3: single-pod workload should NOT be recommended")
	assert.NotContains(t, wl, "sys-dns", "W4: kube-system workload should NOT be recommended")
	assert.NotContains(t, wl, "web-pending", "W5: workload with no Running pods should NOT be recommended")
	assert.NotContains(t, wl, "web-inactive", "W6: inactive workload should NOT be recommended")
	assert.NotContains(t, wl, "web-aks-spot", "W7: workload on AKS spot nodes should NOT be recommended")
	assert.NotContains(t, wl, "web-gke-spot", "W8: workload on GKE spot nodes should NOT be recommended")
	assert.NotContains(t, wl, "web-spotio", "W9: workload on spot.io spot nodes should NOT be recommended")

	// 10/day per pod * pods * 30 days * 60%
	require.Contains(t, wl, "web-pair")
	require.Contains(t, wl, "web-quad")
	assert.Equal(t, 1, wlCount["web-pair"], "W10: one recommendation per workload")
	assert.InDelta(t, 10*2*30*0.6, saving(t, wl["web-pair"]), 1e-6, "W10: 2 pods, window excludes today and >30 days ago, repeated rows not double-counted")
	assert.InDelta(t, 10*4*30*0.6, saving(t, wl["web-quad"]), 1e-6, "W11: 4 pods save twice what 2 pods save")
	require.Contains(t, wl, "web-mixed", "W12: workload with on-demand pods left should be recommended")
	assert.InDelta(t, 10*2*30*0.6, saving(t, wl["web-mixed"]), 1e-6, "W12: only the 2 pods still on on-demand count")
	require.Contains(t, wl, "web-split")
	assert.InDelta(t, 15*2*30*0.6, saving(t, wl["web-split"]), 1e-6, "W13: pods weigh equally whatever their instance type's number of pricing rows")

	// --- cronjob assertions -----------------------------------------------
	require.Contains(t, cj, "backup", "C1: recurring on-demand CronJob should be recommended")
	assert.Equal(t, 1, cjCount["backup"], "C1: CronJob with multiple job runs should produce exactly one recommendation")
	assert.Equal(t, "CronJob", field(cj["backup"], "type"), "C1: type should be CronJob")
	assert.Equal(t, backupCrid, field(cj["backup"], "resource_id"), "C1: resource_id should be anchored to the CronJob workload")
	assert.InDelta(t, (7.0+7.0)/7*30*0.6, saving(t, cj["backup"]), 1e-6, "C1: 7 days of job-pod spend scaled to 30 days, each pod counted once")
	assert.NotContains(t, cj, "migrate", "C2: one-off Job without a CronJob parent should NOT be recommended")
	assert.NotContains(t, cj, "spot-cron", "C3: CronJob already on spot should NOT be recommended")
	assert.NotContains(t, cj, "old-cron", "C4: CronJob with no run in the last 7 days should NOT be recommended")
	assert.NotContains(t, cj, "gke-cron", "C5: CronJob already on GKE spot should NOT be recommended")
}

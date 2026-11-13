package opencostengine

import (
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/opencost/opencost/core/pkg/clustercache"
	"github.com/opencost/opencost/core/pkg/opencost"
	"github.com/opencost/opencost/core/pkg/source"
	"github.com/opencost/opencost/modules/prometheus-source/pkg/prom"
	"github.com/opencost/opencost/pkg/costmodel"
)

// A one-hour window priced end to end through upstream's ComputeAllocation, the
// way the spend sync computes it, against a Prometheus with no OpenCost exporter.

var (
	pricingWindowStart = time.Date(2026, 11, 12, 10, 0, 0, 0, time.UTC)
	pricingWindowEnd   = pricingWindowStart.Add(time.Hour)
)

type fakeNode struct {
	name    string
	labels  map[string]string
	created time.Time
}

// The nodes under test, one per pricing outcome.
var pricingNodes = []fakeNode{
	{"node-ondemand", map[string]string{
		"node.kubernetes.io/instance-type": "m5.xlarge", "topology.kubernetes.io/region": "us-east-1",
		"eks.amazonaws.com/capacityType": "ON_DEMAND",
	}, pricingWindowStart.Add(-48 * time.Hour)},
	{"node-spot", map[string]string{
		"node.kubernetes.io/instance-type": "t3.xlarge", "topology.kubernetes.io/region": "us-east-1",
		"karpenter.sh/capacity-type": "spot",
	}, pricingWindowStart.Add(20 * time.Minute)},
	// No stored spot price for this type, so it must not borrow the on-demand one.
	{"node-spot-unpriced", map[string]string{
		"node.kubernetes.io/instance-type": "m5.xlarge", "topology.kubernetes.io/region": "us-east-1",
		"karpenter.sh/capacity-type": "spot",
	}, pricingWindowStart.Add(-time.Hour)},
	{"node-gpu", map[string]string{
		"node.kubernetes.io/instance-type": "g4dn.xlarge", "topology.kubernetes.io/region": "us-east-1",
	}, pricingWindowStart.Add(-time.Hour)},
	// The name now belongs to a node that appeared after the window.
	{"node-reused", map[string]string{
		"node.kubernetes.io/instance-type": "m5.xlarge", "topology.kubernetes.io/region": "us-east-1",
	}, pricingWindowEnd.Add(time.Hour)},
	{"node-unknown-type", map[string]string{
		"node.kubernetes.io/instance-type": "x9.mega", "topology.kubernetes.io/region": "us-east-1",
	}, pricingWindowStart.Add(-time.Hour)},
}

// Prices as stored in cloud_resource_details (us-east-1 list prices).
var pricingRows = [][]driver.Value{
	{"m5.xlarge", "us-east-1", 0.192, []byte(`{"cpu_virtual":4,"memory_gb":16}`), "on_demand", int64(0), nil},
	{"t3.xlarge", "us-east-1", 0.1664, []byte(`{"cpu_virtual":4,"memory_gb":16}`), "on_demand", int64(0),
		[]byte(`[{"az":"us-east-1a","price":0.0499},{"az":"us-east-1b","price":0.052},{"az":"us-east-1c","price":0.0611}]`)},
	{"g4dn.xlarge", "us-east-1", 0.526, []byte(`{"cpu_virtual":4,"memory_gb":16}`), "on_demand", int64(1), nil},
}

// Expected per-vCPU and per-GiB hourly prices: the instance price split in
// OpenCost's default CPU:RAM proportion, as stored with six decimals.
const (
	m5xlargeCPU, m5xlargeRAM         = 0.031249, 0.004188 // $0.192/h
	t3xlargeSpotCPU, t3xlargeSpotRAM = 0.008463, 0.001134 // median spot $0.052/h
	defaultCPU                       = 0.021811
)

type promSeries struct {
	labels map[string]string
	value  float64
}

// fakeExporterlessProm answers OpenCost's queries for a cluster whose metrics
// come from kube-state-metrics and cAdvisor only. Anything else is empty.
func fakeExporterlessProm(t *testing.T, clusterLabel string, exporterCPU map[string]float64) *httptest.Server {
	t.Helper()
	withCluster := func(l map[string]string) map[string]string {
		out := map[string]string{}
		for k, v := range l {
			out[k] = v
		}
		if clusterLabel != "" {
			out[clusterLabel] = "c1"
		}
		return out
	}
	var pods, cpu, ram, nodes []promSeries
	for _, n := range pricingNodes {
		pod := "pod-on-" + n.name
		pods = append(pods, promSeries{withCluster(map[string]string{"namespace": "ns", "pod": pod, "uid": pod}), 1})
		cpu = append(cpu, promSeries{withCluster(map[string]string{"namespace": "ns", "pod": pod, "container": "app", "node": n.name}), 2})
		ram = append(ram, promSeries{withCluster(map[string]string{"namespace": "ns", "pod": pod, "container": "app", "node": n.name}), 4 << 30})
		nodes = append(nodes, promSeries{withCluster(map[string]string{"node": n.name}), 1})
	}
	claims := []promSeries{
		{withCluster(map[string]string{"namespace": "ns", "persistentvolumeclaim": "data", "volumename": "pv-ebs", "storageclass": "ebs-gp3"}), 1},
		{withCluster(map[string]string{"namespace": "ns", "persistentvolumeclaim": "shared", "volumename": "pv-efs", "storageclass": "efs-sc"}), 1},
	}
	volumes := []promSeries{
		{withCluster(map[string]string{"persistentvolume": "pv-ebs"}), 10 << 30},
		{withCluster(map[string]string{"persistentvolume": "pv-efs"}), 100 << 30},
	}
	claimBytes := []promSeries{
		{withCluster(map[string]string{"namespace": "ns", "persistentvolumeclaim": "data"}), 10 << 30},
		{withCluster(map[string]string{"namespace": "ns", "persistentvolumeclaim": "shared"}), 100 << 30},
	}
	mounts := []promSeries{
		{withCluster(map[string]string{"namespace": "ns", "pod": "pod-on-node-ondemand", "persistentvolumeclaim": "data", "persistentvolume": "pv-ebs"}), 1},
		{withCluster(map[string]string{"namespace": "ns", "pod": "pod-on-node-spot", "persistentvolumeclaim": "shared", "persistentvolume": "pv-efs"}), 1},
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		q := r.Form.Get("query")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case q == "up" || strings.HasPrefix(q, "up{") || strings.Contains(q, "count(up"):
			_, _ = w.Write([]byte(healthyUpResponse))
		case strings.Contains(q, "kube_pod_container_status_running"):
			writeMatrix(w, pods)
		case strings.Contains(q, `kube_pod_container_resource_requests{resource="cpu"`):
			writeVector(w, cpu)
		case strings.Contains(q, `kube_pod_container_resource_requests{resource="memory"`):
			writeVector(w, ram)
		case strings.Contains(q, "kube_node_info"):
			writeVector(w, nodes)
		case strings.Contains(q, "node_cpu_hourly_cost"):
			var exported []promSeries
			for node, price := range exporterCPU {
				exported = append(exported, promSeries{withCluster(map[string]string{"node": node, "instance_type": "m5.xlarge"}), price})
			}
			writeVector(w, exported)
		case strings.Contains(q, "kube_pod_spec_volumes_persistentvolumeclaims_info"):
			writeVector(w, mounts)
		case strings.Contains(q, "kube_persistentvolumeclaim_info"):
			writeMatrix(w, claims)
		case strings.Contains(q, "kube_persistentvolumeclaim_resource_requests_storage_bytes"):
			writeVector(w, claimBytes)
		case strings.Contains(q, "avg(kube_persistentvolume_capacity_bytes"):
			writeMatrix(w, volumes)
		case strings.Contains(q, "kube_persistentvolume_capacity_bytes"):
			writeVector(w, volumes)
		default:
			_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"vector","result":[]}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func writeVector(w http.ResponseWriter, series []promSeries) {
	type sample struct {
		Metric map[string]string `json:"metric"`
		Value  [2]any            `json:"value"`
	}
	out := make([]sample, 0, len(series))
	for _, s := range series {
		out = append(out, sample{s.labels, [2]any{float64(pricingWindowEnd.Unix()), fmt.Sprint(s.value)}})
	}
	body, _ := json.Marshal(map[string]any{"status": "success", "data": map[string]any{"resultType": "vector", "result": out}})
	_, _ = w.Write(body)
}

// writeMatrix answers a subquery: one sample a minute across the whole window.
func writeMatrix(w http.ResponseWriter, series []promSeries) {
	type sample struct {
		Metric map[string]string `json:"metric"`
		Values [][2]any          `json:"values"`
	}
	out := make([]sample, 0, len(series))
	for _, s := range series {
		var values [][2]any
		for ts := pricingWindowStart; !ts.After(pricingWindowEnd); ts = ts.Add(time.Minute) {
			values = append(values, [2]any{float64(ts.Unix()), fmt.Sprint(s.value)})
		}
		out = append(out, sample{s.labels, values})
	}
	body, _ := json.Marshal(map[string]any{"status": "success", "data": map[string]any{"resultType": "matrix", "result": out}})
	_, _ = w.Write(body)
}

func inventoryRows() [][]driver.Value {
	var rows [][]driver.Value
	for _, n := range pricingNodes {
		labels, _ := json.Marshal(n.labels)
		rows = append(rows, []driver.Value{n.name, labels, n.created})
	}
	return rows
}

// pricingSetup varies the cluster under test.
type pricingSetup struct {
	clusterLabel string
	// withoutPricer is the engine before this change.
	withoutPricer bool
	// exporterCPU is node_cpu_hourly_cost per node, from an exporter.
	exporterCPU  map[string]float64
	inventoryErr error
}

// pricingCostModel builds the engine the way buildAccess does, over the fake
// Prometheus and a scripted metastore.
func pricingCostModel(t *testing.T, setup pricingSetup) *costmodel.CostModel {
	t.Helper()
	const cluster = "cluster-instance-pricing"
	clusterLabel := setup.clusterLabel
	srv := fakeExporterlessProm(t, clusterLabel, setup.exporterCPU)

	conn := sql.OpenDB(scriptedDB{
		"cloud_accounts":         {rows: [][]driver.Value{{"aws"}}},
		"cloud_resource_details": {rows: pricingRows},
		"k8s_nodes":              {rows: inventoryRows(), queryErr: setup.inventoryErr},
	})
	t.Cleanup(func() { _ = conn.Close() })
	db := &DB{conn: conn}

	t.Setenv("PROMETHEUS_SERVER_ENDPOINT", srv.URL)
	cfg, err := prom.NewOpenCostPrometheusConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	cfg.ServerEndpoint = srv.URL
	cfg.ClusterLabel = "cluster_id"
	cfg.ClusterID, cfg.ClusterFilter = "", ""
	if clusterLabel != "" {
		cfg.ClusterID = "c1"
		cfg.ClusterFilter = clusterLabel + `="c1"`
	}
	infoProvider := NewNudgebeeClusterInfoProvider(db, cluster)
	pds, err := prom.NewPrometheusDataSource(infoProvider, cfg)
	if err != nil {
		t.Fatalf("data source: %v", err)
	}

	provider, err := NewNudgebeeProvider(db, cluster)
	if err != nil {
		t.Fatal(err)
	}
	if err := provider.DownloadPricingData(); err != nil {
		t.Fatalf("pricing load: %v", err)
	}
	var pricer *instancePricer
	if !setup.withoutPricer {
		pricer = newInstancePricer(db, cluster, provider, func() []*clustercache.StorageClass {
			return []*clustercache.StorageClass{
				{Name: "ebs-gp3", Provisioner: "ebs.csi.aws.com", Parameters: map[string]string{"type": "gp3"}},
				{Name: "efs-sc", Provisioner: "efs.csi.aws.com"},
			}
		})
	}
	return costmodel.NewCostModel(cluster, newNudgebeeDataSource(pds, pricer), provider, nil, pds.ClusterMap(), pds.BatchDuration())
}

func allocationsByPod(t *testing.T, cm *costmodel.CostModel) map[string]*opencost.Allocation {
	t.Helper()
	set, err := cm.ComputeAllocation(pricingWindowStart, pricingWindowEnd)
	if err != nil {
		t.Fatalf("ComputeAllocation: %v", err)
	}
	out := map[string]*opencost.Allocation{}
	for _, a := range set.Allocations {
		if a.Properties != nil && a.Properties.Pod != "" {
			out[a.Properties.Pod] = a
		}
	}
	return out
}

func near(got, want float64) bool { return math.Abs(got-want) <= 1e-6 }

func TestAllocationPricesEachNodeAtItsInstancePrice(t *testing.T) {
	for name, clusterLabel := range map[string]string{"series without a cluster label": "", "series with a cluster label": "cluster_id"} {
		t.Run(name, func(t *testing.T) {
			allocs := allocationsByPod(t, pricingCostModel(t, pricingSetup{clusterLabel: clusterLabel}))

			for _, tc := range []struct {
				node     string
				cpu, ram float64
			}{
				{"node-ondemand", m5xlargeCPU, m5xlargeRAM},
				{"node-spot", t3xlargeSpotCPU, t3xlargeSpotRAM},
				// Everything below stays on upstream's default, as before.
				{"node-spot-unpriced", defaultCPU, 0},
				{"node-gpu", defaultCPU, 0},
				{"node-reused", defaultCPU, 0},
				{"node-unknown-type", defaultCPU, 0},
			} {
				a, ok := allocs["pod-on-"+tc.node]
				if !ok {
					t.Fatalf("no allocation for the pod on %s; got %v", tc.node, keys(allocs))
				}
				if a.CPUCoreHours <= 0 {
					t.Fatalf("%s: no CPU hours", tc.node)
				}
				if got := a.CPUCost / a.CPUCoreHours; !near(got, tc.cpu) {
					t.Errorf("%s: $%f per vCPU-hour, want $%f", tc.node, got, tc.cpu)
				}
				if tc.ram > 0 {
					if got := a.RAMCost / (a.RAMByteHours / (1 << 30)); !near(got, tc.ram) {
						t.Errorf("%s: $%f per GiB-hour, want $%f", tc.node, got, tc.ram)
					}
				}
			}
		})
	}
}

func TestAllocationChargesMountedBlockVolumesToTheirPod(t *testing.T) {
	allocs := allocationsByPod(t, pricingCostModel(t, pricingSetup{}))

	// 10 GiB of gp3 at $0.08 per GB-month for one hour.
	want := 0.08 / hoursPerMonth * 10
	if got := allocs["pod-on-node-ondemand"].PVCost(); !near(got, want) {
		t.Errorf("gp3 volume cost on its pod = $%f, want $%f", got, want)
	}
	// An EFS volume is not a block disk: no rate here, so it stays free.
	if got := allocs["pod-on-node-spot"].PVCost(); got != 0 {
		t.Errorf("EFS volume cost on its pod = $%f, want $0", got)
	}
}

// Without the change every node is priced at upstream's flat default and the
// volume reaches no pod.
func TestAllocationWithoutInstancePricingUsesTheFlatDefault(t *testing.T) {
	allocs := allocationsByPod(t, pricingCostModel(t, pricingSetup{withoutPricer: true}))
	a := allocs["pod-on-node-ondemand"]
	if got := a.CPUCost / a.CPUCoreHours; !near(got, defaultCPU) {
		t.Errorf("$%f per vCPU-hour, want the flat default $%f", got, defaultCPU)
	}
	if got := a.PVCost(); got != 0 {
		t.Errorf("volume cost on the pod = $%f, want $0", got)
	}
}

// A node the exporter prices keeps the exporter's price. Only the nodes it
// leaves out are priced from their instance.
func TestAllocationKeepsExporterNodePrices(t *testing.T) {
	allocs := allocationsByPod(t, pricingCostModel(t, pricingSetup{exporterCPU: map[string]float64{"node-ondemand": 0.05}}))
	if a := allocs["pod-on-node-ondemand"]; !near(a.CPUCost/a.CPUCoreHours, 0.05) {
		t.Errorf("exporter-priced node: $%f per vCPU-hour, want the exporter's $0.05", a.CPUCost/a.CPUCoreHours)
	}
	if a := allocs["pod-on-node-spot"]; !near(a.CPUCost/a.CPUCoreHours, t3xlargeSpotCPU) {
		t.Errorf("node the exporter left out: $%f per vCPU-hour, want $%f", a.CPUCost/a.CPUCoreHours, t3xlargeSpotCPU)
	}
}

// A failed inventory read leaves nodes on the default price and still
// computes the window.
func TestAllocationFallsBackToDefaultWhenInventoryFails(t *testing.T) {
	allocs := allocationsByPod(t, pricingCostModel(t, pricingSetup{inventoryErr: fmt.Errorf("connection reset")}))
	if a := allocs["pod-on-node-ondemand"]; !near(a.CPUCost/a.CPUCoreHours, defaultCPU) {
		t.Errorf("$%f per vCPU-hour, want the default $%f", a.CPUCost/a.CPUCoreHours, defaultCPU)
	}
}

// A failed read is not kept: asking for the same window again prices it.
func TestNodePricesRetriesAWindowWhoseInventoryReadFailed(t *testing.T) {
	cm := pricingCostModel(t, pricingSetup{inventoryErr: fmt.Errorf("connection reset")})
	q := cm.DataSource.Metrics().(*nudgebeeQuerier)
	if got := q.nodePrices(pricingWindowStart, pricingWindowEnd); len(got) != 0 {
		t.Fatalf("priced %d nodes with the inventory down", len(got))
	}
	q.pricer.db.conn = sql.OpenDB(scriptedDB{"k8s_nodes": {rows: inventoryRows()}})
	w := q.pricer.window(pricingWindowStart, pricingWindowEnd)
	w.computed = w.computed.Add(-failedWindowRetry)
	if got := q.nodePrices(pricingWindowStart, pricingWindowEnd); len(got) != 2 {
		t.Errorf("retry priced %d nodes, want the 2 with stored prices", len(got))
	}
}

func TestAsyncFutureResolvesEmptyWhenComputePanics(t *testing.T) {
	f := asyncFuture("test", func() []*source.NodeCPUPricePerHrResult { panic("boom") })
	done := make(chan []*source.NodeCPUPricePerHrResult, 1)
	go func() {
		got, _ := f.Await()
		done <- got
	}()
	select {
	case got := <-done:
		if len(got) != 0 {
			t.Errorf("a panicking compute resolved to %d results", len(got))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a panicking compute never resolved")
	}
}

func keys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestIsCloudBlockDisk(t *testing.T) {
	for _, tc := range []struct {
		class, provisioner, provider string
		params                       map[string]string
		want                         bool
	}{
		{"ebs-sc", "ebs.csi.aws.com", "aws", nil, true},
		{"gp2", "efs.csi.aws.com", "aws", nil, false},
		{"standard-rwo", "pd.csi.storage.gke.io", "gcp", nil, true},
		{"nfs", "nfs.csi.k8s.io", "aws", nil, false},
		{"local-path", "rancher.io/local-path", "aws", nil, false},
		// Class not readable: its disk type, then a well-known name, decides.
		{"fast", "", "aws", map[string]string{"type": "gp3"}, true},
		{"gp2", "", "aws", nil, true},
		{"premium-rwo", "", "gcp", nil, true},
		{"mystery", "", "aws", nil, false},
	} {
		if got := isCloudBlockDisk(tc.class, tc.params, tc.provisioner, tc.provider); got != tc.want {
			t.Errorf("isCloudBlockDisk(%q, %v, %q, %q) = %v, want %v", tc.class, tc.params, tc.provisioner, tc.provider, got, tc.want)
		}
	}
}

func TestPodPVCAllocationQuery_PrefersTheExporterAndCannotMatchManyToMany(t *testing.T) {
	got := podPVCAllocationQuery(`, cluster_id="c1"`, "1h", ", cluster_id")
	for _, frag := range []string{
		`pod_pvc_allocation{pod!="", cluster_id="c1"}[1h]`,
		` or on(namespace, pod, persistentvolumeclaim, cluster_id) `,
		`max by (namespace, pod, persistentvolumeclaim, cluster_id) (max_over_time(kube_pod_spec_volumes_persistentvolumeclaims_info{persistentvolumeclaim!="", cluster_id="c1"}[1h]))`,
		`* on(namespace, persistentvolumeclaim, cluster_id) group_left(persistentvolume)`,
		`topk by (namespace, persistentvolumeclaim, cluster_id) (1, `,
		`"persistentvolume", "$1", "volumename", "(.+)"`,
	} {
		if !strings.Contains(got, frag) {
			t.Errorf("query missing %q:\n%s", frag, got)
		}
	}
	if strings.Contains(podPVCAllocationQuery("", "1h", ""), "{,") {
		t.Error("an empty cluster filter produced invalid PromQL")
	}
}

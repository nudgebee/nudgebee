package opencostengine

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/lib/pq"
	"github.com/opencost/opencost/core/pkg/clustercache"
	"github.com/opencost/opencost/core/pkg/log"
	"github.com/opencost/opencost/core/pkg/source"
	"github.com/opencost/opencost/core/pkg/util"
	"github.com/opencost/opencost/core/pkg/util/timeutil"
	"github.com/opencost/opencost/modules/prometheus-source/pkg/prom"
)

// OpenCost reads node prices only from node_cpu_hourly_cost, node_ram_hourly_cost
// and node_gpu_hourly_cost, and volume prices only from pv_hourly_cost. Only an
// in-cluster OpenCost exporter writes those series. Without one, upstream prices
// every node at its flat default and every volume at $0.
//
// The querier answers those queries from the cluster's own instance prices
// instead (cloud_resource_details, loaded by NudgebeeProvider). Exporter series
// always win where they exist: only nodes and volumes the exporter did not price
// are filled in. Anything that cannot be priced from a stored price is left out,
// so upstream applies its default exactly as before. Every failure here falls
// back the same way, so a pricing problem never fails a spend day.

// nodeOutcome is why a node did or did not get an instance price.
type nodeOutcome int

const (
	nodePriced nodeOutcome = iota
	nodeNoInventory
	nodeNameReused
	nodeNoStoredPrice
	nodeGPU
)

// gpuLabels mark an accelerator node. Their instance price includes the GPU, and
// spreading it over vCPU and GiB would charge the GPU once there and again per
// GPU-hour, so they keep upstream's default.
var gpuLabels = []string{
	"nvidia.com/gpu.product",
	"nvidia.com/gpu.present",
	"gpu.nvidia.com/class",
	"cloud.google.com/gke-accelerator",
	"k8s.amazonaws.com/accelerator",
}

// instancePrice resolves the stored hourly price per vCPU and per GiB for the
// node these labels describe. Only an exact stored price counts: a spot node
// needs a stored spot price, and an unknown instance type or region gets none.
func (np *NudgebeeProvider) instancePrice(labels map[string]string) (cpu, ram float64, outcome nodeOutcome) {
	for _, l := range gpuLabels {
		if _, ok := labels[l]; ok {
			return 0, 0, nodeGPU
		}
	}
	key, ok := np.GetKey(labels, nil).(*nudgebeeKey)
	if !ok || key.InstanceType == "" || key.Region == "" {
		return 0, 0, nodeNoStoredPrice
	}

	np.DownloadPricingDataLock.RLock()
	defer np.DownloadPricingDataLock.RUnlock()
	if _, ok := np.Pricing[key.Region+","+key.InstanceType+",gpu"]; ok {
		return 0, 0, nodeGPU
	}
	price, ok := np.Pricing[key.Features()]
	if !ok || price == nil {
		return 0, 0, nodeNoStoredPrice
	}
	cpu, cpuErr := strconv.ParseFloat(price.CPU, 64)
	ram, ramErr := strconv.ParseFloat(price.RAM, 64)
	if cpuErr != nil || ramErr != nil || !(cpu > 0) || !(ram > 0) {
		return 0, 0, nodeNoStoredPrice
	}
	return cpu, ram, nodePriced
}

// queryFmtWindowNodes lists the nodes kube-state-metrics saw in the window. Its
// results go through upstream's decoder, so each node's cluster resolves exactly
// as a pod's does and the prices match up with the pods on that node.
const queryFmtWindowNodes = `max by (node%s) (max_over_time(kube_node_info{node!=""%s}[%s]))`

// Pod-to-volume links, for a cluster whose exporter does not write
// pod_pvc_allocation. Without them upstream counts every claim as unmounted and
// files its cost under __unmounted__, which the spend sync does not store.
// Exporter series win per claim. Each side of the join is reduced to one series
// per key first: a claim recreated inside the window, or two kube-state-metrics
// replicas, would otherwise make the match many-to-many and fail the query.
// %s slots, in order: filter, dur, byLabel (exporter); byLabel, filter, dur
// (pod side); byLabel; byLabel, byLabel, filter, dur (claim side).
const queryFmtPodPVCAllocation = `avg(avg_over_time(pod_pvc_allocation{pod!=""%s}[%s])) by (persistentvolume, persistentvolumeclaim, pod, namespace%s)` +
	` or on(namespace, pod, persistentvolumeclaim%s) ` +
	`(max by (namespace, pod, persistentvolumeclaim%s) (max_over_time(kube_pod_spec_volumes_persistentvolumeclaims_info{persistentvolumeclaim!=""%s}[%s]))` +
	` * on(namespace, persistentvolumeclaim%s) group_left(persistentvolume) ` +
	`label_replace(topk by (namespace, persistentvolumeclaim%s) (1, max by (namespace, persistentvolumeclaim, volumename%s) (max_over_time(kube_persistentvolumeclaim_info{volumename!=""%s}[%s]))), "persistentvolume", "$1", "volumename", "(.+)"))`

func podPVCAllocationQuery(filter, dur, byLabel string) string {
	return fmt.Sprintf(queryFmtPodPVCAllocation,
		filter, dur, byLabel,
		byLabel,
		byLabel, filter, dur,
		byLabel,
		byLabel, byLabel, filter, dur)
}

// storageClassTTL bounds how stale a cluster's storage classes can be. They are
// read through the relay, and the allocation is computed an hour at a time.
const storageClassTTL = 30 * time.Minute

// instancePricer is what the querier needs to price a cluster's nodes and
// volumes. A nil pricer leaves every price query to upstream.
type instancePricer struct {
	db             *DB
	clusterID      string
	provider       *NudgebeeProvider
	storageClasses func() []*clustercache.StorageClass

	scMu      sync.Mutex
	scLoaded  time.Time
	scByName  map[string]*clustercache.StorageClass
	windowsMu sync.Mutex
	windows   map[[2]int64]*windowNodes
}

func newInstancePricer(db *DB, clusterID string, provider *NudgebeeProvider, storageClasses func() []*clustercache.StorageClass) *instancePricer {
	return &instancePricer{
		db:             db,
		clusterID:      clusterID,
		provider:       provider,
		storageClasses: storageClasses,
		windows:        map[[2]int64]*windowNodes{},
	}
}

// pricedNode is a node the exporter did not price, priced from its instance.
type pricedNode struct {
	cluster, node, instanceType string
	cpu, ram                    float64
}

// windowNodes is one window's node prices. The CPU, RAM and GPU queries for a
// window share it, so the inventory is read once per window, not three times,
// and all three see the same nodes.
type windowNodes struct {
	mu       sync.Mutex
	computed time.Time
	failed   bool
	nodes    []pricedNode
}

// failedWindowRetry is how long a failed pricing is reused. It covers the three
// queries of one compute; a later retry of the same window prices it again.
const failedWindowRetry = time.Minute

// maxCachedWindows bounds the per-window cache. The streaming path asks for one
// hour after another, so only the latest few are ever reused.
const maxCachedWindows = 8

func (p *instancePricer) window(start, end time.Time) *windowNodes {
	p.windowsMu.Lock()
	defer p.windowsMu.Unlock()
	key := [2]int64{start.UnixNano(), end.UnixNano()}
	if w, ok := p.windows[key]; ok {
		return w
	}
	if len(p.windows) >= maxCachedWindows {
		p.windows = map[[2]int64]*windowNodes{}
	}
	w := &windowNodes{}
	p.windows[key] = w
	return w
}

// inventoryNode is a node's k8s_nodes row. The table keeps one row per node
// name, overwritten when the name is reused, so created says when the node now
// holding the name appeared.
type inventoryNode struct {
	labels  map[string]string
	created *time.Time
}

func (p *instancePricer) loadInventoryNodes(names []string) (map[string]inventoryNode, error) {
	rows, err := p.db.Connection().Query(
		"SELECT name, labels, node_creation_time FROM k8s_nodes WHERE cloud_account_id = $1 AND name = ANY($2)",
		p.clusterID, pq.Array(names))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := make(map[string]inventoryNode, len(names))
	for rows.Next() {
		var (
			name    string
			labels  []byte
			created sql.NullTime
		)
		if err := rows.Scan(&name, &labels, &created); err != nil {
			return nil, err
		}
		n := inventoryNode{}
		if len(labels) > 0 {
			if err := json.Unmarshal(labels, &n.labels); err != nil {
				log.Warnf("opencostengine: cluster %s node %s: unreadable labels: %s", p.clusterID, name, err)
				continue
			}
		}
		if created.Valid {
			t := created.Time
			n.created = &t
		}
		out[name] = n
	}
	return out, rows.Err()
}

// nodePrices prices the window's nodes that exporter results do not cover.
func (q *nudgebeeQuerier) nodePrices(start, end time.Time) []pricedNode {
	w := q.pricer.window(start, end)
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.computed.IsZero() && (!w.failed || time.Since(w.computed) < failedWindowRetry) {
		return w.nodes
	}
	nodes, ok := q.computeNodePrices(start, end)
	w.nodes, w.failed, w.computed = nodes, !ok, time.Now()
	return nodes
}

// computeNodePrices returns false when a query or read failed, so the result is
// not kept for a retry of the same window.
func (q *nudgebeeQuerier) computeNodePrices(start, end time.Time) ([]pricedNode, bool) {
	p := q.pricer
	// An exporter that could not be read is not taken as absent: its nodes keep
	// whatever upstream does with them, as before.
	exporter, err := q.MetricsQuerier.QueryNodeCPUPricePerHr(start, end).Await()
	if err != nil {
		log.Warnf("opencostengine: cluster %s: exporter node price query failed, nodes keep default prices: %s", p.clusterID, err)
		return nil, false
	}
	exporterPriced := map[string]bool{}
	for _, r := range exporter {
		if r != nil {
			exporterPriced[r.Cluster+"/"+r.Node] = true
		}
	}

	dur := timeutil.DurationString(end.Sub(start))
	filter, byLabel := q.clusterArgs()
	query := fmt.Sprintf(queryFmtWindowNodes, byLabel, filter, dur)
	ctx := q.contexts.NewNamedContext(prom.AllocationContextName)
	seen, err := source.NewFuture(source.DecodeNodeCPUPricePerHrResult, ctx.QueryAtTime(query, end)).Await()
	if err != nil {
		log.Warnf("opencostengine: cluster %s: node list query failed, nodes keep default prices: %s", p.clusterID, err)
		return nil, false
	}

	var names []string
	for _, r := range seen {
		if r != nil && r.Node != "" && !exporterPriced[r.Cluster+"/"+r.Node] {
			names = append(names, r.Node)
		}
	}
	if len(names) == 0 {
		return nil, true
	}
	inventory, err := p.loadInventoryNodes(names)
	if err != nil {
		log.Warnf("opencostengine: cluster %s: node inventory read failed, nodes keep default prices: %s", p.clusterID, err)
		return nil, false
	}

	counts := map[nodeOutcome]int{}
	var priced []pricedNode
	for _, r := range seen {
		if r == nil || r.Node == "" || exporterPriced[r.Cluster+"/"+r.Node] {
			continue
		}
		n, ok := inventory[r.Node]
		outcome := nodeNoInventory
		var cpu, ram float64
		switch {
		case !ok:
		// A row created after the window belongs to a newer node that took the
		// name, so it says nothing about the node that ran then. A node created
		// during the window is priced: spot and CI nodes often live less than
		// an hour, and requiring a full hour would leave them all on default.
		case n.created != nil && n.created.After(end):
			outcome = nodeNameReused
		default:
			cpu, ram, outcome = p.provider.instancePrice(n.labels)
		}
		counts[outcome]++
		if outcome != nodePriced {
			continue
		}
		instanceType, _ := util.GetInstanceType(n.labels)
		priced = append(priced, pricedNode{cluster: r.Cluster, node: r.Node, instanceType: instanceType, cpu: cpu, ram: ram})
	}
	log.Infof("opencostengine: cluster %s %s: %d nodes at instance prices, %d by exporter, default for %d with no stored price, %d GPU, %d not in inventory, %d with a reused name",
		p.clusterID, start.UTC().Format(time.RFC3339), counts[nodePriced], len(exporterPriced),
		counts[nodeNoStoredPrice], counts[nodeGPU], counts[nodeNoInventory], counts[nodeNameReused])
	return priced, true
}

func (q *nudgebeeQuerier) QueryNodeCPUPricePerHr(start, end time.Time) *source.Future[source.NodeCPUPricePerHrResult] {
	if q.pricer == nil {
		return q.MetricsQuerier.QueryNodeCPUPricePerHr(start, end)
	}
	upstream := q.MetricsQuerier.QueryNodeCPUPricePerHr(start, end)
	return asyncFuture("QueryNodeCPUPricePerHr", func() []*source.NodeCPUPricePerHrResult {
		out := awaitOrEmpty(upstream, q.pricer.clusterID, "node CPU price")
		for _, n := range q.nodePrices(start, end) {
			out = append(out, &source.NodeCPUPricePerHrResult{Cluster: n.cluster, Node: n.node, InstanceType: n.instanceType, Data: hourlyValue(end, n.cpu)})
		}
		return out
	})
}

func (q *nudgebeeQuerier) QueryNodeRAMPricePerGiBHr(start, end time.Time) *source.Future[source.NodeRAMPricePerGiBHrResult] {
	if q.pricer == nil {
		return q.MetricsQuerier.QueryNodeRAMPricePerGiBHr(start, end)
	}
	upstream := q.MetricsQuerier.QueryNodeRAMPricePerGiBHr(start, end)
	return asyncFuture("QueryNodeRAMPricePerGiBHr", func() []*source.NodeRAMPricePerGiBHrResult {
		out := awaitOrEmpty(upstream, q.pricer.clusterID, "node RAM price")
		for _, n := range q.nodePrices(start, end) {
			out = append(out, &source.NodeRAMPricePerGiBHrResult{Cluster: n.cluster, Node: n.node, InstanceType: n.instanceType, Data: hourlyValue(end, n.ram)})
		}
		return out
	})
}

// QueryNodeGPUPricePerHr gives each node priced here upstream's default GPU
// price. Upstream replaces a missing GPU price only when it is NaN, not zero, so
// leaving it out would make GPU-hours free on any node not recognised as a GPU
// node. GPU nodes that are recognised are never priced here.
func (q *nudgebeeQuerier) QueryNodeGPUPricePerHr(start, end time.Time) *source.Future[source.NodeGPUPricePerHrResult] {
	if q.pricer == nil {
		return q.MetricsQuerier.QueryNodeGPUPricePerHr(start, end)
	}
	upstream := q.MetricsQuerier.QueryNodeGPUPricePerHr(start, end)
	return asyncFuture("QueryNodeGPUPricePerHr", func() []*source.NodeGPUPricePerHrResult {
		out := awaitOrEmpty(upstream, q.pricer.clusterID, "node GPU price")
		nodes := q.nodePrices(start, end)
		if len(nodes) == 0 {
			return out
		}
		gpu, err := q.pricer.provider.GetConfig()
		if err != nil {
			return out
		}
		gpuPrice, err := strconv.ParseFloat(gpu.GPU, 64)
		if err != nil {
			return out
		}
		for _, n := range nodes {
			out = append(out, &source.NodeGPUPricePerHrResult{Cluster: n.cluster, Node: n.node, InstanceType: n.instanceType, Data: hourlyValue(end, gpuPrice)})
		}
		return out
	})
}

// QueryPVPricePerGiBHour prices each volume the exporter did not price, from
// its storage class. Only classes that resolve to the provider's block disks
// are priced: an NFS, EFS or local volume has no rate here and stays at $0
// rather than being charged as a disk.
func (q *nudgebeeQuerier) QueryPVPricePerGiBHour(start, end time.Time) *source.Future[source.PVPricePerGiBHourResult] {
	if q.pricer == nil {
		return q.MetricsQuerier.QueryPVPricePerGiBHour(start, end)
	}
	upstream := q.MetricsQuerier.QueryPVPricePerGiBHour(start, end)
	claims := q.QueryPVCInfo(start, end)
	sizes := q.QueryPVBytes(start, end)
	return asyncFuture("QueryPVPricePerGiBHour", func() []*source.PVPricePerGiBHourResult {
		p := q.pricer
		out := awaitOrEmpty(upstream, p.clusterID, "volume price")
		priced := map[string]bool{}
		for _, r := range out {
			if r != nil {
				priced[r.Cluster+"/"+r.VolumeName] = true
			}
		}
		claimed := awaitOrEmpty(claims, p.clusterID, "volume claims")
		capacity := awaitOrEmpty(sizes, p.clusterID, "volume sizes")
		if len(claimed) == 0 {
			return out
		}
		gib := map[string]float64{}
		for _, r := range capacity {
			if r != nil && len(r.Data) > 0 {
				gib[r.Cluster+"/"+r.PersistentVolume] = r.Data[0].Value / (1 << 30)
			}
		}
		classes := p.storageClassesByName()

		p.provider.DownloadPricingDataLock.RLock()
		cloud := p.provider.CloudProvider
		p.provider.DownloadPricingDataLock.RUnlock()

		for _, c := range claimed {
			if c == nil || c.VolumeName == "" || priced[c.Cluster+"/"+c.VolumeName] {
				continue
			}
			var params map[string]string
			var provisioner string
			if sc, ok := classes[c.StorageClass]; ok {
				params, provisioner = sc.Parameters, sc.Provisioner
			}
			if !isCloudBlockDisk(c.StorageClass, params, provisioner, cloud) {
				continue
			}
			pv, err := p.provider.PVPricing(&nudgebeePVKey{StorageClassName: c.StorageClass, Parameters: params, CapacityGB: gib[c.Cluster+"/"+c.VolumeName]})
			if err != nil {
				continue
			}
			cost, err := strconv.ParseFloat(pv.Cost, 64)
			if err != nil || !(cost > 0) {
				continue
			}
			priced[c.Cluster+"/"+c.VolumeName] = true
			out = append(out, &source.PVPricePerGiBHourResult{
				Cluster:          c.Cluster,
				VolumeName:       c.VolumeName,
				PersistentVolume: c.VolumeName,
				Data:             hourlyValue(end, cost),
			})
		}
		return out
	})
}

// QueryPodPVCAllocation links pods to the volumes they mount, from the exporter
// where it reports a claim and from kube-state-metrics otherwise.
func (q *nudgebeeQuerier) QueryPodPVCAllocation(start, end time.Time) *source.Future[source.PodPVCAllocationResult] {
	if q.pricer == nil {
		return q.MetricsQuerier.QueryPodPVCAllocation(start, end)
	}
	dur := timeutil.DurationString(end.Sub(start))
	filter, byLabel := q.clusterArgs()
	query := podPVCAllocationQuery(filter, dur, byLabel)
	ctx := q.contexts.NewNamedContext(prom.AllocationContextName)
	results := source.NewFuture(source.DecodePodPVCAllocationResult, ctx.QueryAtTime(query, end))
	clusterID := q.pricer.clusterID
	return asyncFuture("QueryPodPVCAllocation", func() []*source.PodPVCAllocationResult {
		return awaitOrEmpty(results, clusterID, "volume mounts")
	})
}

// storageClassesByName is the cluster's storage classes, re-read through the
// relay at most every storageClassTTL. A failed read leaves classes unknown,
// so only well-known class names are priced until the next read.
func (p *instancePricer) storageClassesByName() map[string]*clustercache.StorageClass {
	p.scMu.Lock()
	defer p.scMu.Unlock()
	if p.scByName != nil && time.Since(p.scLoaded) < storageClassTTL {
		return p.scByName
	}
	byName := map[string]*clustercache.StorageClass{}
	if p.storageClasses != nil {
		for _, sc := range p.storageClasses() {
			if sc != nil {
				byName[sc.Name] = sc
			}
		}
	}
	p.scByName, p.scLoaded = byName, time.Now()
	return byName
}

// awaitOrEmpty waits for an upstream result and turns a failure into no
// results, so the price falls back to upstream's default instead of failing
// the window. It never returns nil (see withoutNode).
func awaitOrEmpty[T any](f *source.Future[T], clusterID, what string) []*T {
	results, err := f.Await()
	if err != nil {
		log.Warnf("opencostengine: cluster %s: %s query failed, default prices apply: %s", clusterID, what, err)
	}
	if results == nil {
		return []*T{}
	}
	return results
}

func hourlyValue(at time.Time, v float64) []*util.Vector {
	return []*util.Vector{{Timestamp: float64(at.Unix()), Value: v}}
}

// resultIndexLabel carries each computed result's position through the query
// result channel, which only carries untyped results.
const resultIndexLabel = "__nudgebee_result_index"

// asyncFuture resolves to compute's results without blocking the caller:
// upstream issues every query before awaiting any, and a price computed inline
// would hold up the queries issued after it. A panic resolves to no results.
func asyncFuture[T any](query string, compute func() []*T) *source.Future[T] {
	ch := make(source.QueryResultsChan, 1)
	var results []*T
	go func() {
		defer func() {
			if r := recover(); r != nil {
				log.Errorf("opencostengine: %s panicked, default prices apply: %v", query, r)
				results = nil
				ch <- &source.QueryResults{Query: query}
			}
		}()
		results = compute()
		qrs := make([]*source.QueryResult, len(results))
		for i := range results {
			qrs[i] = source.NewQueryResult(map[string]any{resultIndexLabel: i}, nil, nil)
		}
		ch <- &source.QueryResults{Query: query, Results: qrs}
	}()
	return source.NewFuture(func(qr *source.QueryResult) *T {
		return results[qr.Metric[resultIndexLabel].(int)]
	}, ch)
}

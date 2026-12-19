package opencostengine

import (
	"fmt"
	"time"

	"github.com/opencost/opencost/core/pkg/source"
	"github.com/opencost/opencost/core/pkg/util/timeutil"
	"github.com/opencost/opencost/modules/prometheus-source/pkg/prom"
)

// Kube-state-metrics queries that replace OpenCost's exporter-specific metrics
// (container_cpu_allocation / container_memory_allocation_bytes), so cost can be
// computed centrally without deploying an OpenCost exporter in each cluster.
// Allocation = requests, with usage as a fallback for containers that have no
// explicit resource request (see allocatedQuery).
// %s slots: (1) extra label filter inside {...}, (2) range duration, (3) extra
// `by` label. The filter and by-label are injected with a leading ", " only when
// non-empty (see clusterArgs) so an empty cluster filter/label can't produce a
// trailing comma and invalid PromQL.
const (
	queryFmtCPURequests = `avg(avg_over_time(kube_pod_container_resource_requests{resource="cpu", unit="core", container!="", container!="POD", node!=""%s}[%s])) by (container, pod, namespace, node%s)`
	queryFmtCPUUsage    = `avg(rate(container_cpu_usage_seconds_total{container!="", container!="POD"%s}[%s])) by (container, pod, namespace%s)`
	queryFmtRAMRequests = `avg(avg_over_time(kube_pod_container_resource_requests{resource="memory", unit="byte", container!="", container!="POD", node!=""%s}[%s])) by (container, pod, namespace, node%s)`
	queryFmtRAMUsage    = `avg(avg_over_time(container_memory_working_set_bytes{container!="", container!="POD"%s}[%s])) by (container, pod, namespace%s)`

	// The pod's node as kube-state-metrics reports it, one per pod: topk keeps a
	// single node for a pod name that ran on two nodes inside the window, which
	// group_left would otherwise reject as many-to-many.
	queryFmtPodNode = `topk by (pod, namespace%s) (1, max by (pod, namespace, node%s) (max_over_time(kube_pod_info{node!=""%s}[%s])))`
)

// Upstream's usage queries with `node` and `instance` dropped from the `by`
// clause. See QueryCPUUsageAvg for why.
const (
	queryFmtCPUUsageAvg = `avg(rate(container_cpu_usage_seconds_total{container!="", container_name!="POD", container!="POD"%s}[%s])) by (container_name, container, pod_name, pod, namespace, uid%s)`
	queryFmtRAMUsageAvg = `avg(avg_over_time(container_memory_working_set_bytes{container!="", container_name!="POD", container!="POD"%s}[%s])) by (container_name, container, pod_name, pod, namespace, uid%s)`
	queryFmtRAMUsageMax = `max(max_over_time(container_memory_working_set_bytes{container!="", container_name!="POD", container!="POD"%s}[%s])) by (container_name, container, pod_name, pod, namespace, uid%s)`
)

// nudgebeeQuerier wraps the upstream Prometheus MetricsQuerier. It overrides the
// two "allocated" queries (which otherwise rely on the in-cluster OpenCost
// exporter's metrics), the four cAdvisor usage queries (so they cannot
// reassign a pod's node), and the node and volume price queries and the
// pod-to-volume query (see instance_pricing.go). The other MetricsQuerier
// methods delegate to the embedded upstream querier unchanged.
type nudgebeeQuerier struct {
	source.MetricsQuerier // embedded upstream querier (delegated methods)
	contexts              *prom.ContextFactory
	cfg                   *prom.OpenCostPrometheusConfig
	pricer                *instancePricer
}

func newNudgebeeQuerier(pds *prom.PrometheusDataSource, pricer *instancePricer) *nudgebeeQuerier {
	return &nudgebeeQuerier{
		MetricsQuerier: pds.Metrics(),
		contexts:       pds.PrometheusContexts(),
		cfg:            pds.PrometheusConfig(),
		pricer:         pricer,
	}
}

// clusterArgs returns the optional label-filter and `by`-clause fragments, each
// already prefixed with ", " when non-empty (and "" otherwise) so they slot into
// the query format strings without ever producing a trailing comma.
func (q *nudgebeeQuerier) clusterArgs() (filter, byLabel string) {
	if q.cfg.ClusterFilter != "" {
		filter = ", " + q.cfg.ClusterFilter
	}
	if q.cfg.ClusterLabel != "" {
		byLabel = ", " + q.cfg.ClusterLabel
	}
	return filter, byLabel
}

// allocatedQuery is requests, else usage, per container.
//
// The pod's node is taken from kube-state-metrics, never from the cAdvisor
// series: a scrape that labelmaps node labels onto them (victoria-metrics-k8s-
// stack's default) overwrites `node` with the value of any Kubernetes node label
// that is itself called `node`, e.g. node=db. Raw cAdvisor `node` is used only
// for a pod kube_pod_info does not know.
//
// The `or on(container, pod, namespace)` matters as much: a plain `or` compares
// whole label sets, so a usage series whose node disagrees with the request
// series slips through beside it and both reach OpenCost.
func allocatedQuery(requestsFmt, usageFmt, filter, dur, byLabel string) string {
	requests := fmt.Sprintf(requestsFmt, filter, dur, byLabel)
	usage := fmt.Sprintf(usageFmt, filter, dur, byLabel)
	podNode := fmt.Sprintf(queryFmtPodNode, byLabel, byLabel, filter, dur)
	usageOwnNode := fmt.Sprintf(usageFmt, `, node!=""`+filter, dur, ", node"+byLabel)
	match := "container, pod, namespace" + byLabel
	return fmt.Sprintf(`%s or on(%s) (%s * on(pod, namespace%s) group_left(node) %s) or on(%s) %s`,
		requests, match, usage, byLabel, podNode, match, usageOwnNode)
}

func (q *nudgebeeQuerier) QueryRAMBytesAllocated(start, end time.Time) *source.Future[source.RAMBytesAllocatedResult] {
	dur := timeutil.DurationString(end.Sub(start))
	filter, byLabel := q.clusterArgs()
	query := allocatedQuery(queryFmtRAMRequests, queryFmtRAMUsage, filter, dur, byLabel)
	ctx := q.contexts.NewNamedContext(prom.AllocationContextName)
	return source.NewFuture(source.DecodeRAMBytesAllocatedResult, ctx.QueryAtTime(query, end))
}

func (q *nudgebeeQuerier) QueryCPUCoresAllocated(start, end time.Time) *source.Future[source.CPUCoresAllocatedResult] {
	dur := timeutil.DurationString(end.Sub(start))
	filter, byLabel := q.clusterArgs()
	query := allocatedQuery(queryFmtCPURequests, queryFmtCPUUsage, filter, dur, byLabel)
	ctx := q.contexts.NewNamedContext(prom.AllocationContextName)
	return source.NewFuture(source.DecodeCPUCoresAllocatedResult, ctx.QueryAtTime(query, end))
}

// QueryCPUUsageAvg and the other three usage queries return no node.
//
// Upstream assigns a pod's node from every container query it applies, last one
// wins, and the usage queries are applied after requests. Their `node` is the
// cAdvisor series' own label, which a node-label labelmap can overwrite (see
// allocatedQuery); the allocated and request queries already carry the node from
// kube-state-metrics. Without a node, upstream applies the usage values and
// leaves the pod's node alone.
func (q *nudgebeeQuerier) QueryCPUUsageAvg(start, end time.Time) *source.Future[source.CPUUsageAvgResult] {
	return q.usageQuery(queryFmtCPUUsageAvg, start, end, source.DecodeCPUUsageAvgResult)
}

func (q *nudgebeeQuerier) QueryRAMUsageAvg(start, end time.Time) *source.Future[source.RAMUsageAvgResult] {
	return q.usageQuery(queryFmtRAMUsageAvg, start, end, source.DecodeRAMUsageAvgResult)
}

func (q *nudgebeeQuerier) QueryRAMUsageMax(start, end time.Time) *source.Future[source.RAMUsageMaxResult] {
	return q.usageQuery(queryFmtRAMUsageMax, start, end, source.DecodeRAMUsageMaxResult)
}

// QueryCPUUsageMax keeps upstream's query, which falls back from a recording
// rule to a subquery sized by an unexported helper, and clears the node on its
// results instead. Upstream awaits this future as soon as it is issued, so
// awaiting it here costs no concurrency. A failure is handed back as a failed
// future so upstream's query group still sees it.
func (q *nudgebeeQuerier) QueryCPUUsageMax(start, end time.Time) *source.Future[source.CPUUsageMaxResult] {
	results, err := q.MetricsQuerier.QueryCPUUsageMax(start, end).Await()
	if err != nil {
		return failedFuture[source.CPUUsageMaxResult]("QueryCPUUsageMax", err)
	}
	return source.NewFutureFrom(withoutNode(results))
}

// failedFuture resolves to err, through the same channel path a real query uses.
func failedFuture[T any](query string, err error) *source.Future[T] {
	ch := make(source.QueryResultsChan, 1)
	ch <- &source.QueryResults{Query: query, Error: err}
	return source.NewFuture(func(*source.QueryResult) *T { return nil }, ch)
}

func (q *nudgebeeQuerier) usageQuery(queryFmt string, start, end time.Time, decode source.ResultDecoder[source.ContainerMetricResult]) *source.Future[source.ContainerMetricResult] {
	dur := timeutil.DurationString(end.Sub(start))
	filter, byLabel := q.clusterArgs()
	query := fmt.Sprintf(queryFmt, filter, dur, byLabel)
	ctx := q.contexts.NewNamedContext(prom.AllocationContextName)
	return source.NewFuture(decode, ctx.QueryAtTime(query, end))
}

// withoutNode clears the node on each result. It never returns nil: a Future
// built from nil results waits on a channel nothing will ever send on.
func withoutNode(results []*source.ContainerMetricResult) []*source.ContainerMetricResult {
	if results == nil {
		return []*source.ContainerMetricResult{}
	}
	for _, r := range results {
		if r != nil {
			r.Node = ""
			r.Instance = ""
		}
	}
	return results
}

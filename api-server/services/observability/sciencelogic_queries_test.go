package observability

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"nudgebee/services/integrations"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSL1K8s is the trial's Kubernetes cluster 424 (org 4), with a second node and a
// controller of another customer's organization added. Values are the trial's own
// readings, in SL1's units.
type fakeSL1K8s struct {
	cluster    sl1client.Cluster
	clusterErr error
	index      map[string][]sl1client.Presentation // device → presentations
	data       map[string]sl1client.Series         // device|presentation → series
	dataErr    error

	mu           sync.Mutex
	clusterCalls int
	indexCalls   int
}

func (f *fakeSL1K8s) PerformanceIndex(_ context.Context, deviceID string) ([]sl1client.Presentation, error) {
	f.mu.Lock()
	f.indexCalls++
	f.mu.Unlock()
	return f.index[deviceID], nil
}

func (f *fakeSL1K8s) PresentationData(_ context.Context, deviceID, presID string, _, _ time.Time) (sl1client.Series, error) {
	if f.dataErr != nil {
		return nil, f.dataErr
	}
	return f.data[deviceID+"|"+presID], nil
}

func (f *fakeSL1K8s) ListDevices(context.Context, sl1client.DeviceFilter) (sl1client.DevicePage, error) {
	return sl1client.DevicePage{}, nil
}

func (f *fakeSL1K8s) Metrics(context.Context, string) ([]sl1client.MetricDef, error) {
	return nil, nil
}

func (f *fakeSL1K8s) Devices(context.Context, sl1client.DeviceQuery) ([]sl1client.ClusterDevice, bool, error) {
	return nil, false, nil
}

func (f *fakeSL1K8s) ClusterDevices(context.Context, string) (sl1client.Cluster, error) {
	f.mu.Lock()
	f.clusterCalls++
	f.mu.Unlock()
	return f.cluster, f.clusterErr
}

const sl1T0 = int64(1793641200)

// sl1At is one index of samples a minute apart, starting at sl1T0+offset.
func sl1At(offset int64, vals ...float64) sl1client.Series {
	pts := map[int64]float64{}
	for i, v := range vals {
		pts[sl1T0+offset+int64(i)*60] = v
	}
	return sl1client.Series{"0": pts}
}

func trialK8s() *fakeSL1K8s {
	dev := func(id, name, kind, parent, org string) sl1client.ClusterDevice {
		return sl1client.ClusterDevice{ID: id, Name: name, Class: "Kubernetes", Kind: kind, Parent: parent, OrgID: org}
	}
	pres := func(app, name, id string) sl1client.Presentation {
		return sl1client.Presentation{App: app, Name: name, ID: id, DataFound: true, CollectionEnabled: true}
	}
	controller := []sl1client.Presentation{
		pres(sl1K8sControllerPods, "CPU", "c-cpu"),
		pres(sl1K8sControllerPods, "Memory", "c-mem"),
		pres(sl1K8sController, "Total CPU Resource Request", "c-cpureq"),
		pres(sl1K8sController, "Total CPU Resource Limit", "c-cpulim"),
		pres(sl1K8sController, "Total Memory Request", "c-memreq"),
		pres(sl1K8sController, "Total Memory Limit", "c-memlim"),
		pres(sl1K8sController, "Number of Replicas Status", "c-repl"),
		pres(sl1K8sController, "Ready Replicas Status", "c-ready"),
	}
	node := []sl1client.Presentation{
		pres(sl1K8sNode, sl1NodeCPU, "n-cpu"), pres(sl1K8sNode, sl1NodeMemory, "n-mem"),
		pres(sl1K8sNode, sl1NodeCPUPct, "n-cpupct"), pres(sl1K8sNode, sl1NodeMemoryPct, "n-mempct"),
	}
	return &fakeSL1K8s{
		cluster: sl1client.Cluster{
			Root: dev("424", "FL1-Open-Telemetry-Website", "Cluster", "", "4"),
			Devices: []sl1client.ClusterDevice{
				dev("425", "ip-172-31-78-149", "Master Node", "FL1-Open-Telemetry-Website", "4"),
				dev("426", "ip-172-31-78-150", "Worker Node", "FL1-Open-Telemetry-Website", "4"),
				dev("430", "default", "Namespace", "FL1-Open-Telemetry-Website - Namespace Folder", "4"),
				dev("446", "cart", "Deployment", "default", "4"),
				dev("436", "rke2-canal", "Daemon Set", "kube-system", "4"),
				dev("9446", "billing", "Deployment", "default", "41"),
			},
		},
		index: map[string][]sl1client.Presentation{
			"446": controller, "436": controller, "9446": controller,
			"425": node, "426": node,
			"424": {
				pres(sl1K8sCluster, "Total CPU Capacity", "k-cpu"),
				pres(sl1K8sCluster, "Total Memory Capacity", "k-mem"),
				pres(sl1K8sCluster, "Total CPU Requests", "k-cpureq"),
				pres(sl1K8sCluster, "Total Memory Requests", "k-memreq"),
			},
		},
		data: map[string]sl1client.Series{
			"446|c-cpu":    sl1At(0, 0.40, 0.50, 0.45),
			"446|c-mem":    sl1At(0, 75.18, 75.20, 75.18),
			"446|c-cpureq": sl1At(0, 250, 250, 250),
			"446|c-cpulim": sl1At(0, 0, 0, 0),
			"446|c-memreq": sl1At(0, 0, 0, 0),
			"446|c-memlim": sl1At(0, 167.77216, 167.77216, 167.77216),
			"446|c-repl":   sl1At(0, 1, 1, 1),
			"446|c-ready":  sl1At(0, 1, 1, 1),
			"436|c-cpu":    sl1At(0, 0.02, 0.02, 0.02),
			"436|c-ready":  sl1At(0, 0, 0, 0),
			// The nodes poll on their own clocks, seconds apart.
			"425|n-cpu": sl1At(3, 6000, 6141.06, 5000),
			"425|n-mem": sl1At(3, 11479.16, 11479.16, 11479.16),
			"426|n-cpu": sl1At(9, 1000, 2000, 3000),
			"426|n-mem": sl1At(9, 1024, 1024, 1024),
			// The trial node: 6141.06 millicores at 76.76% is an 8-core node, and
			// 11479.16 MiB at 36.38% a 31553 MiB one. The second node has 4 cores.
			"425|n-cpupct": sl1At(3, 75, 76.76, 62.5),
			"425|n-mempct": sl1At(3, 36.38, 36.38, 36.38),
			"426|n-cpupct": sl1At(9, 25, 50, 75),
			"426|n-mempct": sl1At(9, 50, 50, 50),
			"424|k-cpu":    sl1At(0, 8, 8, 8),
			"424|k-mem":    sl1At(0, 33089.744896, 33089.744896, 33089.744896),
		},
	}
}

func useSL1K8s(t *testing.T, src *fakeSL1K8s, scope integrations.SL1Scope) {
	t.Helper()
	useSL1(t, &fakeSL1{}, nil)
	origCfg, origSrc := sl1AccountConfig, sl1NewProviderSource
	sl1AccountConfig = func(*security.RequestContext, string) (sl1client.Config, integrations.SL1Scope, error) {
		return sl1client.Config{Key: "int-1"}, scope, nil
	}
	sl1NewProviderSource = func(sl1client.Config) sl1ProviderSource { return src }
	sl1ClusterCacheMu.Lock()
	sl1ClusterCache = map[string]sl1ClusterCacheEntry{}
	sl1ClusterCacheMu.Unlock()
	sl1IndexCacheMu.Lock()
	sl1IndexCache = map[string]sl1IndexCacheEntry{}
	sl1IndexCacheMu.Unlock()
	t.Cleanup(func() { sl1AccountConfig, sl1NewProviderSource = origCfg, origSrc })
}

var customerScope = integrations.SL1Scope{IntegrationID: "int-1", OrgIDs: []string{"4"}, ClusterDeviceID: "424"}

func sl1Utilisation(t *testing.T, request map[string]any, instant bool) map[string]QueryResult {
	t.Helper()
	meta, err := parseRequestMetadata(request)
	require.NoError(t, err)
	if agg, ok := request["aggregate"].(string); ok {
		meta.Aggregate, err = parseAggregate(agg)
		require.NoError(t, err)
	}
	out := fetchSL1Utilisation(sl1Ctx(), GetUtilisationTrendRequest{
		AccountId: "acct-1", StartTime: sl1T0 * 1000, EndTime: (sl1T0 + 600) * 1000,
	}, meta, instant)
	byKey := map[string]QueryResult{}
	for _, r := range out.Results {
		byKey[r.QueryKey] = r
	}
	return byKey
}

func lastValue(t *testing.T, r QueryResult) float64 {
	t.Helper()
	require.Nil(t, r.Error, r.Note)
	require.Len(t, r.Payload, 1, r.Note)
	v := r.Payload[0].Values
	require.NotEmpty(t, v)
	return v[len(v)-1]
}

func TestSL1Utilisation_WorkloadKeysInCoresAndBytes(t *testing.T) {
	useSL1K8s(t, trialK8s(), customerScope)
	got := sl1Utilisation(t, map[string]any{
		"kind": "Deployment", "workload_namespace": "default", "workload_name": "cart",
		"metrics": []any{"cpu_usage", "memory_usage", "cpu_request", "cpu_limit", "memory_request", "memory_limit", "replica_defined", "replica_ready"},
	}, false)

	assert.InDelta(t, 0.45, lastValue(t, got["cpu_usage"]), 1e-9, "controller CPU is cores")
	assert.InDelta(t, 75.18*(1<<20), lastValue(t, got["memory_usage"]), 1, "controller memory is MiB, the unit SL1's metric list gives it")
	assert.InDelta(t, 0.25, lastValue(t, got["cpu_request"]), 1e-9, "requests are millicores")
	assert.InDelta(t, 167772160, lastValue(t, got["memory_limit"]), 1, "a 160Mi limit, which SL1 reports as 167.77216 MB")
	assert.Equal(t, 1.0, lastValue(t, got["replica_ready"]))
	assert.Len(t, got["cpu_usage"].Payload[0].Values, 3, "a range keeps every poll")
	assert.Empty(t, got["cpu_usage"].Payload[0].Metric, "a workload key is one series with no labels, like Prometheus")
	assert.Contains(t, got["cpu_usage"].Query, "cart (id 446)")
}

func TestSL1Utilisation_DaemonSetHasNoReplicaKeys(t *testing.T) {
	useSL1K8s(t, trialK8s(), customerScope)
	got := sl1Utilisation(t, map[string]any{
		"kind": "daemonset", "workload_namespace": "kube-system", "workload_name": "rke2-canal",
		"metrics": []any{"cpu_usage", "replica_ready"},
	}, true)
	assert.InDelta(t, 0.02, lastValue(t, got["cpu_usage"]), 1e-9)
	_, answered := got["replica_ready"]
	assert.False(t, answered, "left for completeUtilisationResults to note")
}

func TestSL1Utilisation_NodeLinesAndSums(t *testing.T) {
	useSL1K8s(t, trialK8s(), customerScope)
	got := sl1Utilisation(t, map[string]any{
		"kind": "node", "node_name": "ip-172-31-78-149.*|ip-172-31-78-150.*",
		"metrics": []any{"cpu_usage_line", "memory_usage_line", "cpu_usage"},
	}, true)

	lines := got["memory_usage_line"]
	require.Nil(t, lines.Error)
	require.Len(t, lines.Payload, 2, "one series per node")
	assert.Equal(t, map[string]string{"node": "ip-172-31-78-149"}, lines.Payload[0].Metric)
	assert.InDelta(t, 11479.16*(1<<20), lines.Payload[0].Values[0], 1, "node memory is MiB")
	assert.Len(t, lines.Payload[0].Values, 1, "instant keeps the last poll")

	assert.InDelta(t, 5.0+3.0, lastValue(t, got["cpu_usage"]), 1e-9, "nodes polled seconds apart are summed per poll, in cores")
}

func TestSL1Utilisation_ClusterTotalsAndUsageFromNodes(t *testing.T) {
	useSL1K8s(t, trialK8s(), customerScope)
	got := sl1Utilisation(t, map[string]any{
		"metrics": []any{"cpu_total", "mem_total", "cpu_real", "cpu_usage_trend", "p50_cpu", "p90_cpu", "max_usage_cpu", "cpu_limit"},
	}, true)

	assert.Equal(t, 8.0, lastValue(t, got["cpu_total"]))
	assert.InDelta(t, 33089.744896e6, lastValue(t, got["mem_total"]), 1)
	real := lastValue(t, got["cpu_real"])
	assert.InDelta(t, 8.0, real, 1e-9, "the last poll: 5.0 + 3.0 cores")
	p50, p90, max := lastValue(t, got["p50_cpu"]), lastValue(t, got["p90_cpu"]), lastValue(t, got["max_usage_cpu"])
	assert.LessOrEqual(t, p50, p90)
	assert.LessOrEqual(t, p90, max)
	assert.InDelta(t, 8.14106, max, 1e-9, "the busiest poll of the summed nodes")
	assert.NotEqual(t, real, p90, "a percentile is over the window, not across one poll")
	assert.Len(t, got["cpu_usage_trend"].Payload[0].Values, 1, "instant trims the trend too, independently of cpu_real")
	_, answered := got["cpu_limit"]
	assert.False(t, answered, "SL1 has no cluster-wide limit")
}

func TestSL1Utilisation_TrendKeepsItsRangeNextToCPUReal(t *testing.T) {
	useSL1K8s(t, trialK8s(), customerScope)
	got := sl1Utilisation(t, map[string]any{"metrics": []any{"cpu_real", "cpu_usage_trend"}}, false)
	assert.Len(t, got["cpu_usage_trend"].Payload[0].Values, 3)
	assert.Len(t, got["cpu_real"].Payload[0].Values, 3)
}

func TestSL1Utilisation_AggregateCollapsesToOnePoint(t *testing.T) {
	useSL1K8s(t, trialK8s(), customerScope)
	got := sl1Utilisation(t, map[string]any{
		"kind": "deployment", "workload_namespace": "default", "workload_name": "cart",
		"metrics": []any{"cpu_usage"}, "aggregate": "max",
	}, true)
	require.Len(t, got["cpu_usage"].Payload[0].Values, 1)
	assert.InDelta(t, 0.50, got["cpu_usage"].Payload[0].Values[0], 1e-9, "max over the window, not the last poll")
}

func TestSL1Utilisation_NotesSayWhy(t *testing.T) {
	cases := map[string]struct {
		request map[string]any
		scope   integrations.SL1Scope
		mutate  func(*fakeSL1K8s)
		want    string
	}{
		"pod":                 {map[string]any{"kind": "pod", "workload_namespace": "default", "workload_name": "cart-1"}, customerScope, nil, "no pod"},
		"namespace":           {map[string]any{"kind": "namespace", "workload_namespace": "default"}, customerScope, nil, "no namespace totals"},
		"rollout":             {map[string]any{"kind": "Rollout", "workload_namespace": "default", "workload_name": "cart"}, customerScope, nil, "no rollout devices"},
		"no cluster set":      {map[string]any{}, integrations.SL1Scope{OrgIDs: []string{"4"}}, nil, "add cluster_device_id"},
		"other org's cluster": {map[string]any{}, integrations.SL1Scope{OrgIDs: []string{"9"}, ClusterDeviceID: "424"}, nil, "not in an organization this account may read"},
		"not a cluster": {map[string]any{}, customerScope, func(f *fakeSL1K8s) {
			f.cluster.Root.Kind = "Deployment"
		}, "not a Kubernetes cluster"},
		"other org's workload": {map[string]any{"kind": "deployment", "workload_namespace": "default", "workload_name": "billing"}, customerScope, nil, "no deployment named billing"},
		"several series": {map[string]any{"kind": "deployment", "workload_namespace": "default", "workload_name": "cart"}, customerScope, func(f *fakeSL1K8s) {
			f.data["446|c-cpu"] = sl1client.Series{"0": {sl1T0: 1}, "1": {sl1T0: 2}}
		}, "expects one total"},
		"unknown node":  {map[string]any{"kind": "node", "node_name": "ip-9.*"}, customerScope, nil, "no node named"},
		"no node named": {map[string]any{"kind": "node"}, customerScope, nil, "names none"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			src := trialK8s()
			if c.mutate != nil {
				c.mutate(src)
			}
			useSL1K8s(t, src, c.scope)
			c.request["metrics"] = []any{"cpu_usage"}
			r := sl1Utilisation(t, c.request, true)["cpu_usage"]
			assert.Nil(t, r.Error, "a capability gap is a note, not an error")
			assert.Empty(t, r.Payload)
			assert.Contains(t, r.Note, c.want)
		})
	}
}

func TestSL1Utilisation_FailedCallIsAnError(t *testing.T) {
	src := trialK8s()
	src.dataErr = errors.New("sl1: cannot reach sl1.example.com: dial tcp: i/o timeout")
	useSL1K8s(t, src, customerScope)
	r := sl1Utilisation(t, map[string]any{"kind": "deployment", "workload_namespace": "default", "workload_name": "cart", "metrics": []any{"cpu_usage"}}, true)["cpu_usage"]
	require.NotNil(t, r.Error)
	assert.Contains(t, *r.Error, "cannot reach")
}

func TestSL1Utilisation_PodKeysAreRefusedWithAReason(t *testing.T) {
	useSL1K8s(t, trialK8s(), customerScope)
	got := sl1Utilisation(t, map[string]any{
		"kind": "deployment", "workload_namespace": "default", "workload_name": "cart",
		"metrics": []any{"cpu_usage_by_pod", "pod_count"},
	}, true)
	assert.Contains(t, got["cpu_usage_by_pod"].Note, "no pod or container devices")
	assert.Contains(t, got["pod_count"].Note, "ended")
	assert.Nil(t, got["pod_count"].Error)
}

func TestSL1Utilisation_ClusterAndIndexReadsAreCached(t *testing.T) {
	src := trialK8s()
	useSL1K8s(t, src, customerScope)
	req := map[string]any{"kind": "deployment", "workload_namespace": "default", "workload_name": "cart", "metrics": []any{"cpu_usage", "memory_usage"}}
	sl1Utilisation(t, req, true)
	sl1Utilisation(t, req, true)
	assert.Equal(t, 1, src.clusterCalls)
	assert.Equal(t, 1, src.indexCalls, "one index read for the device, shared by both keys and both requests")

	// The cache is shared across accounts; each account's own check still applies.
	origCfg := sl1AccountConfig
	sl1AccountConfig = func(*security.RequestContext, string) (sl1client.Config, integrations.SL1Scope, error) {
		return sl1client.Config{Key: "int-1"}, integrations.SL1Scope{OrgIDs: []string{"9"}, ClusterDeviceID: "424"}, nil
	}
	t.Cleanup(func() { sl1AccountConfig = origCfg })
	r := sl1Utilisation(t, req, true)["cpu_usage"]
	assert.Contains(t, r.Note, "not in an organization this account may read")
}

func TestSumSL1Polls_MatchesNearestPollsAndDropsMissedOnes(t *testing.T) {
	a := sl1Points{sl1T0: 1, sl1T0 + 60: 2, sl1T0 + 120: 3, sl1T0 + 180: 4}
	b := sl1Points{sl1T0 + 59: 10, sl1T0 + 179: 30, sl1T0 + 239: 40}
	sum, missing := sumSL1Polls([]sl1Points{a, b})
	assert.Equal(t, sl1Points{sl1T0 + 59: 12, sl1T0 + 179: 34, sl1T0 + 239: 44}, sum,
		"polls a second either side of a minute still pair; b's missed poll at +119 is not a dip")
	assert.Zero(t, missing)

	sum, missing = sumSL1Polls([]sl1Points{a, {}})
	assert.Equal(t, a, sum, "a node with no samples is left out, not allowed to empty the sum")
	assert.Equal(t, 1, missing)
}

func TestSL1Utilisation_NodeWithoutSamplesIsNoted(t *testing.T) {
	src := trialK8s()
	delete(src.data, "426|n-cpu")
	useSL1K8s(t, src, customerScope)
	r := sl1Utilisation(t, map[string]any{"metrics": []any{"cpu_real"}}, true)["cpu_real"]
	assert.InDelta(t, 5.0, lastValue(t, r), 1e-9)
	assert.Contains(t, r.Note, "1 of 2 nodes")
}

func TestSL1MatchNodes_AnInvalidPatternIsAnExactName(t *testing.T) {
	nodes := []sl1client.ClusterDevice{{Name: "a"}, {Name: "b"}, {Name: "a)|(b"}}
	assert.Equal(t, []sl1client.ClusterDevice{{Name: "a)|(b"}}, sl1MatchNodes(nodes, "a)|(b"))
	assert.Len(t, sl1MatchNodes(nodes, "a.*|b.*"), 3)
}

func TestFetchMetricUtilisation_SL1Arm(t *testing.T) {
	stubUtilisationProvider(t, "sciencelogic", "user")
	useSL1K8s(t, trialK8s(), customerScope)
	out, err := FetchMetricUtilisation(sl1Ctx(), GetUtilisationTrendRequest{
		AccountId: "acct-1", StartTime: sl1T0 * 1000, EndTime: (sl1T0 + 600) * 1000,
		Request: map[string]any{
			"kind": "Deployment", "workload_namespace": "default", "workload_name": "cart",
			"metrics": []any{"cpu_usage", "cpu_throttling"}, "instant": true,
		},
	})
	require.NoError(t, err)
	byKey := map[string]QueryResult{}
	for _, r := range out.Results {
		byKey[r.QueryKey] = r
	}
	assert.InDelta(t, 0.45, lastValue(t, byKey["cpu_usage"]), 1e-9)
	assert.Contains(t, byKey["cpu_throttling"].Note, `sciencelogic does not answer utilisation key "cpu_throttling"`)
}

func TestSL1Catalog_ControllerMemoryIsMiBAndItsLimitMB(t *testing.T) {
	usage := sl1MetricFor(sl1client.Presentation{App: sl1K8sControllerPods, Name: "Memory"})
	limit := sl1MetricFor(sl1client.Presentation{App: sl1K8sController, Name: "Total Memory Limit"})
	assert.Equal(t, float64(1<<20), usage.Scale, "SL1's metric list gives controller memory in MiB")
	assert.Equal(t, 1e6, limit.Scale, "a 20Mi limit reads 20.97152, which only fits MB")
}

func TestSL1Utilisation_TruncatedClusterIsNoted(t *testing.T) {
	src := trialK8s()
	src.cluster.Truncated = true
	useSL1K8s(t, src, customerScope)

	miss := sl1Utilisation(t, map[string]any{"kind": "deployment", "workload_namespace": "default", "workload_name": "billing", "metrics": []any{"cpu_usage"}}, true)["cpu_usage"]
	assert.Contains(t, miss.Note, "no deployment named billing")
	assert.Contains(t, miss.Note, "among the first 2000 devices")

	found := sl1Utilisation(t, map[string]any{"kind": "deployment", "workload_namespace": "default", "workload_name": "cart", "metrics": []any{"cpu_usage"}}, true)["cpu_usage"]
	assert.NotContains(t, found.Note, "2000", "a controller that was found has its own totals")

	node := sl1Utilisation(t, map[string]any{"kind": "node", "node_name": "ip-172-31-78-149", "metrics": []any{"cpu_usage_line", "cpu_usage"}}, true)
	for _, k := range []string{"cpu_usage_line", "cpu_usage"} {
		assert.NotEmpty(t, node[k].Payload, k)
		assert.Contains(t, node[k].Note, "only the first 2000 were read", k)
	}

	cluster := sl1Utilisation(t, map[string]any{"metrics": []any{"cpu_total", "cpu_real", "p90_cpu"}}, true)
	assert.NotContains(t, cluster["cpu_total"].Note, "2000", "read from the cluster's own device")
	assert.Contains(t, cluster["cpu_real"].Note, "only the first 2000 were read", "a sum over nodes may be partial")
	assert.Contains(t, cluster["p90_cpu"].Note, "only the first 2000 were read")
}

func TestSL1Utilisation_ClipNoteKeepsTheOtherNotes(t *testing.T) {
	src := trialK8s()
	src.cluster.Truncated = true
	delete(src.data, "426|n-cpu")
	useSL1K8s(t, src, customerScope)
	meta, err := parseRequestMetadata(map[string]any{"metrics": []any{"cpu_real"}})
	require.NoError(t, err)
	end := sl1T0 + 600
	out := fetchSL1Utilisation(sl1Ctx(), GetUtilisationTrendRequest{AccountId: "acct-1",
		StartTime: (end - 48*3600) * 1000, EndTime: end * 1000}, meta, true)
	require.Len(t, out.Results, 1)
	note := out.Results[0].Note
	assert.Contains(t, note, "1 of 2 nodes", "the missing-samples note")
	assert.Contains(t, note, "only the first 2000 were read", "the truncation note")
	assert.Contains(t, note, "cut to the last 24 h", "the clip note, added rather than replacing")
}

func TestSL1Utilisation_NodePercentIsOneSeriesPerNode(t *testing.T) {
	useSL1K8s(t, trialK8s(), customerScope)
	got := sl1Utilisation(t, map[string]any{
		"kind": "node", "node_name": "ip-172-31-78-149|ip-172-31-78-150",
		"metrics": []any{"cpu_usage_percent", "memory_usage_percent"},
	}, true)

	cpu := got["cpu_usage_percent"]
	require.Nil(t, cpu.Error, cpu.Note)
	require.Len(t, cpu.Payload, 2, "never summed across nodes")
	assert.Equal(t, map[string]string{"node": "ip-172-31-78-149", "unit": "%"}, cpu.Payload[0].Metric)
	assert.Equal(t, 62.5, cpu.Payload[0].Values[0])
	assert.Equal(t, 75.0, cpu.Payload[1].Values[0])
	assert.InDelta(t, 36.38, got["memory_usage_percent"].Payload[0].Values[0], 1e-9)
}

func TestSL1Utilisation_NodeCapacityIsEstimated(t *testing.T) {
	useSL1K8s(t, trialK8s(), customerScope)
	got := sl1Utilisation(t, map[string]any{
		"kind": "node", "node_name": "ip-172-31-78-149|ip-172-31-78-150",
		"metrics": []any{"cpu_total", "mem_total", "cpu_allocatable"},
	}, false)

	cpu := got["cpu_total"]
	require.Nil(t, cpu.Error, cpu.Note)
	require.Len(t, cpu.Payload, 2, "one estimate per node")
	assert.Equal(t, map[string]string{"node": "ip-172-31-78-149"}, cpu.Payload[0].Metric)
	assert.Len(t, cpu.Payload[0].Values, 3, "stamped on every usage poll")
	assert.InDelta(t, 8.0, cpu.Payload[0].Values[0], 0.01, "6141.06 millicores at 76.76%")
	assert.InDelta(t, 4.0, cpu.Payload[1].Values[0], 1e-9)
	assert.Contains(t, cpu.Note, "this is the node's capacity, SL1 reports no allocatable")
	assert.InDelta(t, 11479.16/0.3638*(1<<20), got["mem_total"].Payload[0].Values[0], 1)
	_, answered := got["cpu_allocatable"]
	assert.False(t, answered, "allocatable stays unanswered: SL1 has no allocatable")
}

func TestSL1Utilisation_NodeCapacitySkipsIdlePolls(t *testing.T) {
	src := trialK8s()
	src.data["425|n-cpupct"] = sl1At(3, 0.5, 76.76, 0.5)
	useSL1K8s(t, src, customerScope)
	cpu := sl1Utilisation(t, map[string]any{"kind": "node", "node_name": "ip-172-31-78-149", "metrics": []any{"cpu_total"}}, true)["cpu_total"]
	assert.InDelta(t, 6141.06/1000/0.7676, lastValue(t, cpu), 1e-9, "kept, the 0.5% polls would make the median 1000 cores")

	src = trialK8s()
	src.data["425|n-cpupct"] = sl1At(3, 1, 2, 3)
	useSL1K8s(t, src, customerScope)
	idle := sl1Utilisation(t, map[string]any{"kind": "node", "node_name": "ip-172-31-78-149", "metrics": []any{"cpu_total"}}, true)["cpu_total"]
	assert.Nil(t, idle.Error)
	assert.Empty(t, idle.Payload)
	assert.Equal(t, "node too idle to estimate capacity", idle.Note)
}

// One node SL1 cannot estimate must not blank the others.
func TestSL1Utilisation_NodeCapacityIsPerNode(t *testing.T) {
	src := trialK8s()
	var noCPUPct []sl1client.Presentation
	for _, p := range src.index["426"] {
		if p.Name != sl1NodeCPUPct {
			noCPUPct = append(noCPUPct, p)
		}
	}
	src.index["426"] = noCPUPct
	delete(src.data, "426|n-mempct")
	useSL1K8s(t, src, customerScope)
	got := sl1Utilisation(t, map[string]any{
		"kind": "node", "node_name": "ip-172-31-78-149|ip-172-31-78-150",
		"metrics": []any{"cpu_total", "mem_total"},
	}, false)

	cpu := got["cpu_total"]
	require.Nil(t, cpu.Error, cpu.Note)
	require.Len(t, cpu.Payload, 1)
	assert.Equal(t, "ip-172-31-78-149", cpu.Payload[0].Metric["node"])
	assert.Contains(t, cpu.Note, "this is the node's capacity")
	assert.Contains(t, cpu.Note, "ip-172-31-78-150", "the node without CPU Utilization is named")

	mem := got["mem_total"]
	require.Nil(t, mem.Error, mem.Note)
	require.Len(t, mem.Payload, 1)
	assert.Contains(t, mem.Note, "1 of 2 nodes have no samples in this window")
	assert.NotContains(t, mem.Note, "too idle", "no samples is not idleness")
}

func TestSL1Utilisation_CancelledRequestSaysSo(t *testing.T) {
	useSL1K8s(t, trialK8s(), customerScope)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := &sl1UtilFetch{session: &sl1Session{cfg: sl1client.Config{Key: "int-1"}, src: trialK8s()}}
	jobs := []*sl1Job{{key: "cpu_usage", device: sl1client.ClusterDevice{ID: "446"}, src: sl1WorkloadKeys[KeyCPUUsage]}}
	f.run(ctx, jobs)
	assert.ErrorIs(t, jobs[0].err, context.Canceled)
}

// The node trends page asks for active_nodes with kind "node" and no node named:
// every node, one series each, value 1, on timestamps the nodes share.
func TestSL1Utilisation_ActiveNodesCountsEveryNodeOnASharedGrid(t *testing.T) {
	useSL1K8s(t, trialK8s(), customerScope)
	got := sl1Utilisation(t, map[string]any{"kind": "node", "metrics": []any{"active_nodes", "cpu_usage"}}, false)

	active := got["active_nodes"]
	require.Nil(t, active.Error, active.Note)
	assert.Empty(t, active.Note)
	require.Len(t, active.Payload, 2, "one series per node")
	assert.Equal(t, map[string]string{"node": "ip-172-31-78-149"}, active.Payload[0].Metric)
	assert.Equal(t, map[string]string{"node": "ip-172-31-78-150"}, active.Payload[1].Metric)
	// The nodes poll 6 s apart; the page counts nodes per timestamp, so they must line up.
	assert.Equal(t, active.Payload[0].Timestamps, active.Payload[1].Timestamps)
	assert.Equal(t, []int64{sl1T0, sl1T0 + 60, sl1T0 + 120}, active.Payload[0].Timestamps)
	assert.Equal(t, []float64{1, 1, 1}, active.Payload[0].Values)

	other := got["cpu_usage"]
	assert.Empty(t, other.Payload, "with no node named only active_nodes is answered")
	assert.Contains(t, other.Note, "names none")
}

func TestSL1Utilisation_ActiveNodesLeavesOutANodeWithoutPolls(t *testing.T) {
	src := trialK8s()
	src.index["426"] = []sl1client.Presentation{src.index["426"][1]} // no CPU Cores
	useSL1K8s(t, src, customerScope)
	got := sl1Utilisation(t, map[string]any{"kind": "node", "metrics": []any{"active_nodes"}}, false)

	active := got["active_nodes"]
	require.Nil(t, active.Error, active.Note)
	require.Len(t, active.Payload, 1)
	assert.Equal(t, "ip-172-31-78-149", active.Payload[0].Metric["node"])
	assert.Contains(t, active.Note, "1 of 2 nodes have no Kubernetes: Node Performance / CPU Cores")
}

// A node SL1 also monitors as a Linux host has its memory size measured; the
// others keep the estimate, and the note says which is which.
func TestSL1Utilisation_NodeMemoryIsMeasuredWhenSL1HasIt(t *testing.T) {
	src := trialK8s()
	src.index["425"] = append(append([]sl1client.Presentation{}, src.index["425"]...),
		sl1client.Presentation{App: "Linux: Memory Performance", Name: "Physical Memory Size", ID: "l-memsize", DataFound: true, CollectionEnabled: true})
	src.data["425|l-memsize"] = sl1At(5, 32314204, 32314204) // KiB
	useSL1K8s(t, src, customerScope)
	got := sl1Utilisation(t, map[string]any{
		"kind": "node", "node_name": "ip-172-31-78-149|ip-172-31-78-150",
		"metrics": []any{"mem_total", "cpu_total"},
	}, false)

	mem := got["mem_total"]
	require.Nil(t, mem.Error, mem.Note)
	require.Len(t, mem.Payload, 2)
	byNode := map[string]Result{}
	for _, r := range mem.Payload {
		byNode[r.Metric["node"]] = r
	}
	measured := byNode["ip-172-31-78-149"]
	assert.Equal(t, []float64{33089744896, 33089744896}, measured.Values, "SL1's KiB, as bytes")
	assert.Len(t, measured.Timestamps, 2, "the size's own polls")
	assert.InDelta(t, 1024.0/0.5*(1<<20), byNode["ip-172-31-78-150"].Values[0], 1, "no Linux memory: estimated")
	assert.Contains(t, mem.Note, "Physical Memory Size; this is the node's capacity, not allocatable")
	assert.Contains(t, mem.Note, "estimated as usage ÷ utilisation")
	assert.Contains(t, got["cpu_total"].Note, "estimated", "SL1 has no node core count: CPU stays an estimate")
}

// A poll drifting across a slot boundary must not leave a hole (899 s then 1201 s
// floors to 600 and 1200); a real outage, longer than two steps, stays empty.
func TestSL1PresenceSlots_DriftLeavesNoHoleAndAnOutageStaysEmpty(t *testing.T) {
	got := sl1PresenceSlots(sl1Points{899: 5, 1201: 5, 1499: 5, 2700: 5}, 300)
	assert.Equal(t, sl1Points{600: 1, 900: 1, 1200: 1, 2700: 1}, got)
}

func TestSL1Utilisation_FailedSizeReadIsNotedAndEstimated(t *testing.T) {
	src := trialK8s()
	src.index["425"] = append(append([]sl1client.Presentation{}, src.index["425"]...),
		sl1client.Presentation{App: "Linux: Memory Performance", Name: "Physical Memory Size", ID: "l-memsize", DataFound: true, CollectionEnabled: true})
	useSL1K8s(t, src, customerScope)
	f := &sl1UtilFetch{session: &sl1Session{cfg: sl1client.Config{Key: "int-1"}, src: src}}
	node := sl1client.ClusterDevice{ID: "425", Name: "ip-172-31-78-149", Kind: "Master Node"}
	usage := &sl1Job{key: "mem_total", device: node, src: sl1UtilSource{sl1K8sNode, sl1NodeMemory}}
	pct := &sl1Job{key: "mem_total", device: node, src: sl1UtilSource{sl1K8sNode, sl1NodeMemoryPct}}
	f.run(context.Background(), []*sl1Job{usage, pct})
	size := &sl1Job{key: "mem_total", device: node, src: sl1NodeMemorySize, err: errors.New("SL1 returned 500")}
	r := sl1CapacityResult("mem_total", "q", []*sl1Job{usage, pct}, []*sl1Job{size})
	require.Nil(t, r.Error)
	require.Len(t, r.Payload, 1, "falls back to the estimate")
	assert.Contains(t, r.Note, "estimated as usage ÷ utilisation")
	assert.Contains(t, r.Note, "1 of 1 nodes' Physical Memory Size could not be read")
}

func TestSL1Catalog_NodeMemorySizeIsNotAnAlertCardLine(t *testing.T) {
	linux := []sl1client.Presentation{}
	for _, name := range []string{"CPU Overall Usage %", "Physical Memory Utilization", "Physical Memory Used", "Physical Memory Size"} {
		app := "Linux: Memory Performance"
		if name == "CPU Overall Usage %" {
			app = "Linux: CPU Performance"
		}
		linux = append(linux, sl1client.Presentation{App: app, Name: name, ID: name, DataFound: true, CollectionEnabled: true})
	}
	for _, sel := range selectSL1Presentations(linux) {
		assert.NotEqual(t, "Physical Memory Size", sel.metric.Pres)
	}
	assert.Equal(t, 1024.0, sl1MetricFor(linux[3]).Scale, "the utilisation keys still read it as KiB")
}

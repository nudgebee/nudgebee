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
	node := []sl1client.Presentation{pres(sl1K8sNode, sl1NodeCPU, "n-cpu"), pres(sl1K8sNode, sl1NodeMemory, "n-mem")}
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
			"424|k-cpu": sl1At(0, 8, 8, 8),
			"424|k-mem": sl1At(0, 33089.744896, 33089.744896, 33089.744896),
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
	assert.InDelta(t, 75.18e6, lastValue(t, got["memory_usage"]), 1, "controller memory is MB")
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
		"unknown node": {map[string]any{"kind": "node", "node_name": "ip-9.*"}, customerScope, nil, "no node named"},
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

func TestSL1Utilisation_CancelledRequestSaysSo(t *testing.T) {
	useSL1K8s(t, trialK8s(), customerScope)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := &sl1UtilFetch{session: &sl1Session{cfg: sl1client.Config{Key: "int-1"}, src: trialK8s()}}
	jobs := []*sl1Job{{key: "cpu_usage", device: sl1client.ClusterDevice{ID: "446"}, src: sl1WorkloadKeys[KeyCPUUsage]}}
	f.run(ctx, jobs)
	assert.ErrorIs(t, jobs[0].err, context.Canceled)
}

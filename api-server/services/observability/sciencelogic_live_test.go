package observability

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"nudgebee/services/integrations"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"

	"github.com/stretchr/testify/require"
)

// TestLiveSL1_DeviceMetrics reads real metrics from an SL1 system and prints the
// evidence card the auto-action would store. Skipped unless LIVE_SL1_URL,
// LIVE_SL1_USER, LIVE_SL1_PASSWORD and LIVE_SL1_DEVICE_IDS (comma-separated) are
// set. Read-only.
func TestLiveSL1_DeviceMetrics(t *testing.T) {
	url, user, pass, ids := os.Getenv("LIVE_SL1_URL"), os.Getenv("LIVE_SL1_USER"), os.Getenv("LIVE_SL1_PASSWORD"), os.Getenv("LIVE_SL1_DEVICE_IDS")
	if url == "" || user == "" || pass == "" || ids == "" {
		t.Skip("set LIVE_SL1_URL, LIVE_SL1_USER, LIVE_SL1_PASSWORD and LIVE_SL1_DEVICE_IDS to run against a real SL1")
	}
	cfg := integrations.NewSL1Config("live", map[string]string{
		integrations.SL1URLKey: url, integrations.SL1UsernameKey: user, integrations.SL1PasswordKey: pass,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	require.NoError(t, cfg.Probe(ctx))

	end := time.Now()
	begin := end.Add(-time.Hour)
	for _, id := range strings.Split(ids, ",") {
		id = strings.TrimSpace(id)
		out, stats, err := fetchSL1DeviceMetrics(ctx, cfg, id, "device "+id, begin, end)
		require.NoError(t, err, id)
		card := newSL1MetricsCard(out, stats, "device "+id, id, begin, end)
		b, _ := json.Marshal(card.GetInsights())
		t.Logf("device %s: %d results, insights %s", id, len(out.Results), b)
		for _, r := range out.Results {
			points := 0
			if len(r.Payload) > 0 {
				points = len(r.Payload[0].Values)
			}
			errText := ""
			if r.Error != nil {
				errText = *r.Error
			}
			t.Logf("  %-32s series=%d points=%d %s %s", r.QueryKey, len(r.Payload), points, r.Note, errText)
		}
		require.NotNil(t, firstSeriesWithData(out), "device %s: expected at least one catalog metric with data", id)
	}
}

// TestLiveSL1_Provider runs the metrics provider against a real SL1: resolving a
// device for the service provider's account and for a customer account scoped to
// one organization, a 2-hour selector, device listing, and the refusal of the
// same device to an account allowed another organization. Skipped unless
// LIVE_SL1_URL, LIVE_SL1_USER, LIVE_SL1_PASSWORD, LIVE_SL1_DEVICE_NAME and
// LIVE_SL1_ORG (the device's organization) are set. Read-only.
func TestLiveSL1_Provider(t *testing.T) {
	url, user, pass := os.Getenv("LIVE_SL1_URL"), os.Getenv("LIVE_SL1_USER"), os.Getenv("LIVE_SL1_PASSWORD")
	device, org := os.Getenv("LIVE_SL1_DEVICE_NAME"), os.Getenv("LIVE_SL1_ORG")
	if url == "" || user == "" || pass == "" || device == "" || org == "" {
		t.Skip("set LIVE_SL1_URL, LIVE_SL1_USER, LIVE_SL1_PASSWORD, LIVE_SL1_DEVICE_NAME and LIVE_SL1_ORG to run against a real SL1")
	}
	cfg := integrations.NewSL1Config("live-provider", map[string]string{
		integrations.SL1URLKey: url, integrations.SL1UsernameKey: user, integrations.SL1PasswordKey: pass,
	})
	scopes := map[string]integrations.SL1Scope{
		"owner":     {All: true},
		"customer":  {OrgIDs: []string{org}},
		"other-org": {OrgIDs: []string{"999999"}},
	}
	origCfg, origSrc := sl1AccountConfig, sl1NewProviderSource
	sl1AccountConfig = func(_ *security.RequestContext, accountID string) (sl1client.Config, integrations.SL1Scope, error) {
		return cfg, scopes[accountID], nil
	}
	sl1NewProviderSource = func(c sl1client.Config) sl1ProviderSource { return c }
	t.Cleanup(func() { sl1AccountConfig, sl1NewProviderSource = origCfg, origSrc })

	src := &SL1MetricSource{}
	end := time.Now()
	query := func(account string) QueryResult {
		out, err := src.FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{AccountId: account,
			StartTime: end.Add(-2 * time.Hour).UnixMilli(), EndTime: end.UnixMilli(),
			Queries: map[string]string{"q": fmt.Sprintf(`sl1{device=%q, presentation="CPU Overall Usage %%"}`, device)}})
		require.NoError(t, err)
		return out.Results[0]
	}

	for _, account := range []string{"owner", "customer"} {
		r := query(account)
		require.Nil(t, r.Error, "%s: %v", account, r.Error)
		require.NotEmpty(t, r.Payload, account)
		vals := r.Payload[0].Values
		t.Logf("%s: %d points, last %.2f; %s", account, len(vals), vals[len(vals)-1], r.Note)
	}

	refused := query("other-org")
	require.NotNil(t, refused.Error)
	t.Logf("other-org: %s", *refused.Error)

	devices, err := src.FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "customer", Label: "device",
		Request: map[string]any{"filter": device[:len(device)/2]}})
	require.NoError(t, err)
	t.Logf("customer devices matching %q: %d", device[:len(device)/2], len(devices))
	pres, err := src.FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "customer", Label: "presentation",
		Request: map[string]any{"metric_name": device}})
	require.NoError(t, err)
	t.Logf("%s has %d presentations with data", device, len(pres))
}

// TestLiveSL1_KubernetesUtilisation answers the Kubernetes utilisation keys from a
// real SL1 cluster and checks SL1's numbers against each other: every controller's
// CPU adds up to roughly what the nodes use, the cluster has capacity, no controller's
// memory read as MiB is above its limit, each node series carries its node's name
// (which the node list matches to Kubernetes node names), and on a one-node cluster
// the node's estimated capacity is the cluster's. Skipped unless LIVE_SL1_URL, LIVE_SL1_USER, LIVE_SL1_PASSWORD,
// LIVE_SL1_ORG and LIVE_SL1_CLUSTER_ID are set. Read-only.
func TestLiveSL1_KubernetesUtilisation(t *testing.T) {
	url, user, pass := os.Getenv("LIVE_SL1_URL"), os.Getenv("LIVE_SL1_USER"), os.Getenv("LIVE_SL1_PASSWORD")
	org, clusterID := os.Getenv("LIVE_SL1_ORG"), os.Getenv("LIVE_SL1_CLUSTER_ID")
	if url == "" || user == "" || pass == "" || org == "" || clusterID == "" {
		t.Skip("set LIVE_SL1_URL, LIVE_SL1_USER, LIVE_SL1_PASSWORD, LIVE_SL1_ORG and LIVE_SL1_CLUSTER_ID to run against a real SL1")
	}
	cfg := integrations.NewSL1Config("live-k8s", map[string]string{
		integrations.SL1URLKey: url, integrations.SL1UsernameKey: user, integrations.SL1PasswordKey: pass,
	})
	origCfg, origSrc := sl1AccountConfig, sl1NewProviderSource
	sl1AccountConfig = func(*security.RequestContext, string) (sl1client.Config, integrations.SL1Scope, error) {
		return cfg, integrations.SL1Scope{OrgIDs: []string{org}, ClusterDeviceID: clusterID}, nil
	}
	sl1NewProviderSource = func(c sl1client.Config) sl1ProviderSource { return c }
	t.Cleanup(func() { sl1AccountConfig, sl1NewProviderSource = origCfg, origSrc })

	end := time.Now()
	askAt := func(request map[string]any, instant bool) map[string]QueryResult {
		meta, err := parseRequestMetadata(request)
		require.NoError(t, err)
		out := fetchSL1Utilisation(sl1Ctx(), GetUtilisationTrendRequest{AccountId: "live",
			StartTime: end.Add(-30 * time.Minute).UnixMilli(), EndTime: end.UnixMilli()}, meta, instant)
		byKey := map[string]QueryResult{}
		for _, r := range out.Results {
			byKey[r.QueryKey] = r
		}
		return byKey
	}
	ask := func(request map[string]any) map[string]QueryResult { return askAt(request, true) }
	last := func(r QueryResult) float64 {
		require.Nil(t, r.Error, r.Note)
		require.NotEmpty(t, r.Payload, "%s: %s", r.QueryKey, r.Note)
		v := r.Payload[0].Values
		return v[len(v)-1]
	}

	cluster := ask(map[string]any{"metrics": []any{"cpu_total", "mem_total", "cpu_real", "mem_real", "p90_cpu", "max_usage_cpu"}})
	cpuTotal, cpuReal := last(cluster["cpu_total"]), last(cluster["cpu_real"])
	require.Greater(t, cpuTotal, 0.0)
	t.Logf("cluster: %.2f of %.2f cores, %.0f of %.0f bytes; p90 %.2f, max %.2f cores",
		cpuReal, cpuTotal, last(cluster["mem_real"]), last(cluster["mem_total"]), last(cluster["p90_cpu"]), last(cluster["max_usage_cpu"]))

	devices, err := cfg.ClusterDevices(context.Background(), clusterID)
	require.NoError(t, err)
	var controllersCPU float64
	var nodes, overLimit []string
	for _, d := range devices.Devices {
		switch {
		case strings.HasSuffix(d.Kind, "Node"):
			nodes = append(nodes, d.Name)
		case sl1KindIn(d.Kind, sl1ControllerKinds["workload"]):
			got := askAt(map[string]any{"kind": "workload", "workload_namespace": d.Parent, "workload_name": d.Name,
				"metrics": []any{"cpu_usage", "memory_usage", "memory_limit"}}, false)
			if r := got["cpu_usage"]; r.Error == nil && len(r.Payload) > 0 {
				controllersCPU += r.Payload[0].Values[len(r.Payload[0].Values)-1]
			}
			// Controller memory is read as MiB. Usage above the controller's own limit
			// (which is MB) contradicts that only when reading it as MB would not: a
			// controller over its limit either way says nothing about the unit (SL1's
			// sum can span more than one pod; the trial's frontend lists 43 for 1 replica).
			mem, lim := got["memory_usage"], got["memory_limit"]
			if mem.Error != nil || lim.Error != nil || len(mem.Payload) == 0 || len(lim.Payload) == 0 {
				continue
			}
			maxMem := 0.0
			for _, v := range mem.Payload[0].Values {
				maxMem = math.Max(maxMem, v)
			}
			limit := lim.Payload[0].Values[len(lim.Payload[0].Values)-1]
			if limit <= 0 {
				continue
			}
			t.Logf("  %s/%s: max memory %.2f MiB, limit %.2f MiB (%.0f%%)", d.Parent, d.Name, maxMem/(1<<20), limit/(1<<20), 100*maxMem/limit)
			if asMB := maxMem / (1 << 20) * 1e6; maxMem > limit && asMB <= limit {
				overLimit = append(overLimit, d.Parent+"/"+d.Name)
			} else if maxMem > limit {
				t.Logf("    over its limit read as MiB or MB: not evidence about the unit")
			}
		}
	}
	t.Logf("controllers use %.2f cores; the nodes %.2f", controllersCPU, cpuReal)
	require.InDelta(t, cpuReal, controllersCPU, 0.4*cpuReal, "controller CPU must be cores: it adds up to about what the nodes use")
	require.Empty(t, overLimit, "read as MiB these controllers use more memory than their limit, which contradicts SL1's MiB label")
	t.Log("SL1's MiB label for controller memory is not contradicted: no controller reads above its limit as MiB but under it as MB")

	require.NotEmpty(t, nodes)
	node := ask(map[string]any{"kind": "node", "node_name": nodes[0],
		"metrics": []any{"cpu_usage_line", "cpu_usage_percent", "memory_usage_percent", "cpu_total", "mem_total"}})
	lines := node["cpu_usage_line"]
	require.Nil(t, lines.Error, lines.Note)
	require.Len(t, lines.Payload, 1)
	require.Equal(t, nodes[0], lines.Payload[0].Metric["node"], "the node list matches rows by this name")
	t.Logf("node %s: %.1f%% CPU, %.1f%% memory; capacity %.2f cores, %.0f MiB (%s)", nodes[0],
		last(node["cpu_usage_percent"]), last(node["memory_usage_percent"]), last(node["cpu_total"]), last(node["mem_total"])/(1<<20), node["cpu_total"].Note)
	if len(nodes) == 1 {
		require.InDelta(t, cpuTotal, last(node["cpu_total"]), 0.05*cpuTotal, "one node's estimated capacity is the cluster's capacity")
		memTotal := last(cluster["mem_total"])
		require.InDelta(t, memTotal, last(node["mem_total"]), 0.05*memTotal, "one node's estimated memory is the cluster's")
		t.Logf("node mem_total %.0f B (%s); cluster %.0f B", last(node["mem_total"]), node["mem_total"].Note, memTotal)
		if strings.Contains(node["mem_total"].Note, "Physical Memory Size") {
			require.InDelta(t, memTotal, last(node["mem_total"]), 1e-6*memTotal, "a measured size is the one node's cluster capacity exactly")
		}
	}

	// The node trends page: kind "node", no node named, one series per node.
	active := askAt(map[string]any{"kind": "node", "metrics": []any{"active_nodes"}}, false)["active_nodes"]
	require.Nil(t, active.Error, active.Note)
	require.Len(t, active.Payload, len(nodes), "every node that reports is counted")
	require.Greater(t, len(active.Payload[0].Timestamps), 1, "a range: one point per poll slot")
	t.Logf("active_nodes: %d series, %d timestamps on the first (%s)", len(active.Payload), len(active.Payload[0].Timestamps), active.Note)
}

// TestLiveSL1_Builder walks the Query Metrics Builder against a real SL1 for a
// customer account scoped to one organization: SL1's own metric list, the devices
// collecting one metric, and a query in the native form. Skipped unless
// LIVE_SL1_URL, LIVE_SL1_USER, LIVE_SL1_PASSWORD, LIVE_SL1_DEVICE_NAME and
// LIVE_SL1_ORG are set. Read-only, about five calls.
func TestLiveSL1_Builder(t *testing.T) {
	url, user, pass := os.Getenv("LIVE_SL1_URL"), os.Getenv("LIVE_SL1_USER"), os.Getenv("LIVE_SL1_PASSWORD")
	device, org := os.Getenv("LIVE_SL1_DEVICE_NAME"), os.Getenv("LIVE_SL1_ORG")
	if url == "" || user == "" || pass == "" || device == "" || org == "" {
		t.Skip("set LIVE_SL1_URL, LIVE_SL1_USER, LIVE_SL1_PASSWORD, LIVE_SL1_DEVICE_NAME and LIVE_SL1_ORG to run against a real SL1")
	}
	cfg := integrations.NewSL1Config("live-builder", map[string]string{
		integrations.SL1URLKey: url, integrations.SL1UsernameKey: user, integrations.SL1PasswordKey: pass,
	})
	origCfg, origSrc := sl1AccountConfig, sl1NewProviderSource
	sl1AccountConfig = func(*security.RequestContext, string) (sl1client.Config, integrations.SL1Scope, error) {
		return cfg, integrations.SL1Scope{OrgIDs: []string{org}}, nil
	}
	sl1NewProviderSource = func(c sl1client.Config) sl1ProviderSource { return c }
	t.Cleanup(func() { sl1AccountConfig, sl1NewProviderSource = origCfg, origSrc })

	src := &SL1MetricSource{}
	list, err := src.FetchMetricList(sl1Ctx(), FetchMetricsListRequest{AccountId: "customer"})
	require.NoError(t, err)
	var found bool
	for _, m := range list {
		require.NotContains(t, m.Attributes, "note", "SL1's own metric list was read")
		found = found || m.Metric == "CPU Overall Usage %"
	}
	require.True(t, found, "SL1 lists its presentation names")
	t.Logf("metric list: %d names", len(list))

	devices, err := src.FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "customer", Label: "device",
		Request: map[string]any{"metric_name": "CPU Overall Usage %"}})
	require.NoError(t, err)
	names := make([]string, 0, len(devices))
	for _, d := range devices {
		names = append(names, d.Value)
	}
	require.Contains(t, names, device)
	t.Logf("devices collecting CPU Overall Usage %%: %v", names)

	end := time.Now()
	out, err := src.FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{AccountId: "customer",
		StartTime: end.Add(-time.Hour).UnixMilli(), EndTime: end.UnixMilli(),
		Queries:       map[string]string{"q": "CPU Overall Usage %"},
		LabelMatchers: []LabelMatcher{{Label: "device", Operator: "_eq", Value: device}}})
	require.NoError(t, err)
	r := out.Results[0]
	require.Nil(t, r.Error, "%v", r.Error)
	require.NotEmpty(t, r.Payload)
	t.Logf("%s: %d points; %s", r.Query, len(r.Payload[0].Values), r.Note)
}

// TestLiveSL1_Builder walks the Query Metrics Builder against a real SL1 for a
// customer account scoped to one organization: SL1's own metric list, the devices
// collecting one metric, and a query in the native form. Skipped unless
// LIVE_SL1_URL, LIVE_SL1_USER, LIVE_SL1_PASSWORD, LIVE_SL1_DEVICE_NAME and
// LIVE_SL1_ORG are set. Read-only, about five calls.
func TestLiveSL1_Builder(t *testing.T) {
	url, user, pass := os.Getenv("LIVE_SL1_URL"), os.Getenv("LIVE_SL1_USER"), os.Getenv("LIVE_SL1_PASSWORD")
	device, org := os.Getenv("LIVE_SL1_DEVICE_NAME"), os.Getenv("LIVE_SL1_ORG")
	if url == "" || user == "" || pass == "" || device == "" || org == "" {
		t.Skip("set LIVE_SL1_URL, LIVE_SL1_USER, LIVE_SL1_PASSWORD, LIVE_SL1_DEVICE_NAME and LIVE_SL1_ORG to run against a real SL1")
	}
	cfg := integrations.NewSL1Config("live-builder", map[string]string{
		integrations.SL1URLKey: url, integrations.SL1UsernameKey: user, integrations.SL1PasswordKey: pass,
	})
	origCfg, origSrc := sl1AccountConfig, sl1NewProviderSource
	sl1AccountConfig = func(*security.RequestContext, string) (sl1client.Config, integrations.SL1Scope, error) {
		return cfg, integrations.SL1Scope{OrgIDs: []string{org}}, nil
	}
	sl1NewProviderSource = func(c sl1client.Config) sl1ProviderSource { return c }
	t.Cleanup(func() { sl1AccountConfig, sl1NewProviderSource = origCfg, origSrc })

	src := &SL1MetricSource{}
	list, err := src.FetchMetricList(sl1Ctx(), FetchMetricsListRequest{AccountId: "customer"})
	require.NoError(t, err)
	var found bool
	for _, m := range list {
		require.NotContains(t, m.Attributes, "note", "SL1's own metric list was read")
		found = found || m.Metric == "CPU Overall Usage %"
	}
	require.True(t, found, "SL1 lists its presentation names")
	t.Logf("metric list: %d names", len(list))

	devices, err := src.FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "customer", Label: "device",
		Request: map[string]any{"metric_name": "CPU Overall Usage %"}})
	require.NoError(t, err)
	names := make([]string, 0, len(devices))
	for _, d := range devices {
		names = append(names, d.Value)
	}
	require.Contains(t, names, device)
	t.Logf("devices collecting CPU Overall Usage %%: %v", names)

	end := time.Now()
	out, err := src.FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{AccountId: "customer",
		StartTime: end.Add(-time.Hour).UnixMilli(), EndTime: end.UnixMilli(),
		Queries:       map[string]string{"q": "CPU Overall Usage %"},
		LabelMatchers: []LabelMatcher{{Label: "device", Operator: "_eq", Value: device}}})
	require.NoError(t, err)
	r := out.Results[0]
	require.Nil(t, r.Error, "%v", r.Error)
	require.NotEmpty(t, r.Payload)
	t.Logf("%s: %d points; %s", r.Query, len(r.Payload[0].Values), r.Note)
}

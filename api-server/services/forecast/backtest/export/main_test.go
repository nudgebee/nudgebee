package main

import (
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"nudgebee/services/forecast"
	"nudgebee/services/forecast/backtest"
	"nudgebee/services/integrations/promclient"
	"nudgebee/services/observability"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeProm answers discovery for one Deployment (two pods across a rollout, a CPU
// limit, a memory limit on "api" only), one StatefulSet with no limits, and a pod
// whose ReplicaSet has no Deployment; every range query gets a constant series.
func fakeProm(t *testing.T) (*httptest.Server, *[]string) {
	var mu sync.Mutex
	var ranges []string
	vector := func(metrics ...map[string]string) []any {
		out := []any{}
		for _, m := range metrics {
			out = append(out, map[string]any{"metric": m, "value": []any{1.0, "1"}})
		}
		return out
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		require.NoError(t, r.ParseForm())
		q := r.Form.Get("query")
		var result []any
		resultType := "vector"
		switch {
		case r.URL.Path == "/api/v1/query_range":
			mu.Lock()
			ranges = append(ranges, q)
			mu.Unlock()
			start, _ := strconv.ParseInt(r.Form.Get("start"), 10, 64)
			end, _ := strconv.ParseInt(r.Form.Get("end"), 10, 64)
			step, _ := strconv.ParseInt(r.Form.Get("step"), 10, 64)
			var values []any
			for ts := start; ts <= end; ts += step {
				values = append(values, []any{float64(ts), "0.5"})
			}
			values = append(values, []any{float64(end), "NaN"})
			resultType, result = "matrix", []any{map[string]any{"metric": map[string]string{}, "values": values}}
		case strings.Contains(q, "kube_pod_owner"):
			result = vector(
				map[string]string{"namespace": "shop", "pod": "orders-7d4-a", "owner_kind": "ReplicaSet", "owner_name": "orders-7d4"},
				map[string]string{"namespace": "shop", "pod": "orders-9f1-b", "owner_kind": "ReplicaSet", "owner_name": "orders-9f1"},
				map[string]string{"namespace": "shop", "pod": "kafka-0", "owner_kind": "StatefulSet", "owner_name": "kafka"},
				map[string]string{"namespace": "shop", "pod": "bare-x", "owner_kind": "ReplicaSet", "owner_name": "bare"},
			)
		case strings.Contains(q, "kube_replicaset_owner"):
			result = vector(
				map[string]string{"namespace": "shop", "replicaset": "orders-7d4", "owner_name": "orders"},
				map[string]string{"namespace": "shop", "replicaset": "orders-9f1", "owner_name": "orders"},
			)
		case strings.Contains(q, "kube_pod_container_resource_limits"):
			result = vector(
				map[string]string{"namespace": "shop", "pod": "orders-7d4-a", "container": "api", "resource": "cpu"},
				map[string]string{"namespace": "shop", "pod": "orders-9f1-b", "container": "api", "resource": "memory"},
			)
		}
		require.NoError(t, json.NewEncoder(w).Encode(map[string]any{"status": "success", "data": map[string]any{"resultType": resultType, "result": result}}))
	}))
	t.Cleanup(srv.Close)
	return srv, &ranges
}

func exportTo(t *testing.T, extra ...string) (string, []string) {
	srv, ranges := fakeProm(t)
	dir := t.TempDir()
	o, err := parseFlags(append([]string{"--prom-url", srv.URL, "--out", dir, "--cluster-label", `cluster="dev"`,
		"--end", "2026-10-20T00:00:00Z", "--days", "3", "--chunk", "24h"}, extra...))
	require.NoError(t, err)
	written, failed, err := run(context.Background(), o, srv.Client())
	require.NoError(t, err)
	require.Zero(t, failed)
	files, _ := filepath.Glob(filepath.Join(dir, "*.json.gz"))
	require.Len(t, files, written)
	sort.Strings(files)
	return dir, *ranges
}

func TestExport_RecordsWhatEvaluateFetches(t *testing.T) {
	dir, ranges := exportTo(t)
	files, _ := filepath.Glob(filepath.Join(dir, "*.json.gz"))
	var names []string
	for _, f := range files {
		names = append(names, filepath.Base(f))
	}
	assert.ElementsMatch(t, []string{
		"dev__shop__orders__cpu_saturation.json.gz",
		"dev__shop__orders__cpu_throttling.json.gz",
		"dev__shop__orders__memory_saturation__api.json.gz",
	}, names, "CPU presets for a CPU-limited workload, memory per memory-limited container; nothing for the unlimited StatefulSet or an orphan ReplicaSet")

	f, err := backtest.Load(filepath.Join(dir, "dev__shop__orders__memory_saturation__api.json.gz"))
	require.NoError(t, err)
	assert.Equal(t, []string{"orders-7d4-a", "orders-9f1-b"}, f.Meta.Pods, "every pod of the span, across the rollout")
	assert.Equal(t, "deployment", f.Meta.Kind)

	// The recorded PromQL is the production builder's, for the same request.
	end := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	req := f.Request(0)
	preset, _ := forecast.PresetFor(req.Condition)
	want, err := observability.PrometheusWorkloadQueries(forecast.TrendRequest(req, preset, f.Meta.Pods, end.Add(-72*time.Hour), end))
	require.NoError(t, err)
	require.Len(t, f.Series, len(want))
	for key, q := range want {
		assert.Equal(t, promclient.ExpandClusterPlaceholder(q, `cluster="dev"`), f.Series[key].Query, key)
		assert.Contains(t, f.Series[key].Query, `cluster="dev" , `)
	}

	s := f.Series[string(preset.Value)]
	assert.Len(t, s.Timestamps, 3*24*12+1, "5m samples over 3 days, chunk edges not doubled, NaN dropped")
	assert.Equal(t, end.Unix(), s.Timestamps[len(s.Timestamps)-1])
	assert.Equal(t, 3*len(want), countPrefix(ranges, want), "three 24h chunks per key")
}

func countPrefix(ranges []string, want map[string]string) int {
	n := 0
	for _, r := range ranges {
		for _, q := range want {
			if r == promclient.ExpandClusterPlaceholder(q, `cluster="dev"`) {
				n++
			}
		}
	}
	return n
}

func TestExport_AnonymiseLeavesNoNames(t *testing.T) {
	dir, _ := exportTo(t, "--anonymise", "--salt", "s3cret")
	files, _ := filepath.Glob(filepath.Join(dir, "*.json.gz"))
	require.Len(t, files, 3)
	for _, path := range files {
		raw := gunzip(t, path)
		for _, name := range []string{"shop", "orders", "7d4", `"api"`, "dev"} {
			assert.NotContains(t, raw, name, "%s names %s", path, name)
		}
		f, err := backtest.Load(path)
		require.NoError(t, err)
		assert.True(t, f.Meta.Anonymised)
		assert.Len(t, f.Meta.Pods, 2)
	}
}

func gunzip(t *testing.T, path string) string {
	file, err := os.Open(path)
	require.NoError(t, err)
	defer func() { _ = file.Close() }()
	zr, err := gzip.NewReader(file)
	require.NoError(t, err)
	b, err := io.ReadAll(zr)
	require.NoError(t, err)
	return string(b)
}

// One query over the whole span stands in for many 72h ones only because no forecast
// key's PromQL depends on the range: the windows in it follow the 5m step.
func TestExport_QueriesDoNotDependOnTheSpan(t *testing.T) {
	end := time.Date(2026, 10, 20, 0, 0, 0, 0, time.UTC)
	for _, c := range forecast.ConditionNames() {
		preset, _ := forecast.PresetFor(forecast.Condition(c))
		req := forecast.Request{Namespace: "shop", Name: "orders", Kind: "deployment", Container: "api", Condition: preset.Condition}
		short, err := observability.PrometheusWorkloadQueries(forecast.TrendRequest(req, preset, []string{"orders-a"}, end.Add(-72*time.Hour), end))
		require.NoError(t, err)
		long, err := observability.PrometheusWorkloadQueries(forecast.TrendRequest(req, preset, []string{"orders-a"}, end.Add(-30*24*time.Hour), end))
		require.NoError(t, err)
		assert.Equal(t, short, long, c)
		assert.NotEmpty(t, short, c)
	}
}

func TestParseFlags(t *testing.T) {
	_, err := parseFlags([]string{"--condition", "latency", "--prom-url", "x"})
	assert.Error(t, err)
	_, err = parseFlags(nil)
	assert.ErrorContains(t, err, "--prom-url")
	o, err := parseFlags([]string{"--prom-url", "x", "--end", "2026-10-20T00:03:00Z", "--days", "2"})
	require.NoError(t, err)
	assert.Equal(t, time.Date(2026, 10, 18, 0, 0, 0, 0, time.UTC), o.start, "aligned to the 5m step")
	assert.Equal(t, "dev-eu", clusterName(`cluster="dev", region="eu"`))
}

// Command export records, from a Prometheus-compatible API, the series the SLO forecast
// engine fetches, for every candidate workload over a span of days, as backtest
// fixtures. Run it from api-server/services; see ../README.md.
package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"nudgebee/services/forecast"
	"nudgebee/services/forecast/backtest"
	"nudgebee/services/integrations/promclient"
	"nudgebee/services/observability"
)

type options struct {
	promURL, cluster, namespace, condition, out, salt string
	start, end                                        time.Time
	chunk                                             time.Duration
	anonymise                                         bool
	parallel                                          int
}

func main() {
	opts, err := parseFlags(os.Args[1:])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	written, failed, err := run(context.Background(), opts, &http.Client{Timeout: 2 * time.Minute})
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	fmt.Printf("wrote %d fixtures to %s (%d failed)\n", written, opts.out, failed)
	if failed > 0 {
		os.Exit(1)
	}
}

func parseFlags(args []string) (options, error) {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	var o options
	var start, end string
	var days int
	fs.StringVar(&o.promURL, "prom-url", "", "Prometheus-compatible HTTP API, e.g. http://localhost:8428 (required)")
	fs.StringVar(&o.cluster, "cluster-label", "", `matcher for the account's cluster label, e.g. cluster="dev"; it replaces __CLUSTER__ as the relay does`)
	fs.StringVar(&start, "start", "", "span start, RFC3339 (default: --days before --end)")
	fs.StringVar(&end, "end", "", "span end, RFC3339 (default: now)")
	fs.IntVar(&days, "days", 14, "span length in days when --start is not set")
	fs.StringVar(&o.out, "out", "forecast/backtest/testdata", "directory the fixtures are written to")
	fs.StringVar(&o.namespace, "namespace", "", "only this namespace")
	fs.StringVar(&o.condition, "condition", "all", "cpu_throttling, cpu_saturation, memory_saturation or all")
	fs.DurationVar(&o.chunk, "chunk", 7*24*time.Hour, "query_range span per request")
	fs.BoolVar(&o.anonymise, "anonymise", false, "hash namespace, workload, container, pod and cluster names (for prod data)")
	fs.StringVar(&o.salt, "salt", "", "salt for --anonymise; random when empty, so names cannot be guessed by hashing a dictionary")
	fs.IntVar(&o.parallel, "parallel", 4, "fixtures exported at once")
	if err := fs.Parse(args); err != nil {
		return o, err
	}
	if o.promURL == "" {
		return o, fmt.Errorf("--prom-url is required")
	}
	if o.condition != "all" && !forecast.IsCondition(o.condition) {
		return o, fmt.Errorf("--condition must be all or one of %s", strings.Join(forecast.ConditionNames(), ", "))
	}
	step := 5 * time.Minute
	o.end = time.Now().UTC()
	if end != "" {
		t, err := time.Parse(time.RFC3339, end)
		if err != nil {
			return o, fmt.Errorf("--end: %w", err)
		}
		o.end = t.UTC()
	}
	o.end = o.end.Truncate(step)
	o.start = o.end.Add(-time.Duration(days) * 24 * time.Hour)
	if start != "" {
		t, err := time.Parse(time.RFC3339, start)
		if err != nil {
			return o, fmt.Errorf("--start: %w", err)
		}
		o.start = t.UTC().Truncate(step)
	}
	if !o.start.Before(o.end) {
		return o, fmt.Errorf("the span is empty: %s to %s", o.start, o.end)
	}
	if o.anonymise && o.salt == "" {
		b := make([]byte, 16)
		if _, err := rand.Read(b); err != nil {
			return o, err
		}
		o.salt = hex.EncodeToString(b)
	}
	return o, nil
}

// item is one fixture to export.
type item struct {
	w         workload
	condition forecast.Condition
	container string
}

func run(ctx context.Context, o options, hc *http.Client) (written, failed int, err error) {
	c := promClient{base: o.promURL, http: hc}
	workloads, err := discover(ctx, c, o.cluster, o.namespace, o.start, o.end)
	if err != nil {
		return 0, 0, fmt.Errorf("discovering workloads: %w", err)
	}
	var items []item
	for _, w := range workloads {
		for _, cond := range forecast.ConditionNames() {
			if o.condition != "all" && o.condition != cond {
				continue
			}
			switch preset := forecast.Presets[forecast.Condition(cond)]; {
			case preset.PVCScoped:
				// Measures a PersistentVolumeClaim, not a workload: this exporter
				// records workloads only.
			case preset.ContainerScoped:
				for _, ctr := range w.MemoryContainers {
					items = append(items, item{w, preset.Condition, ctr})
				}
			case w.CPULimited:
				items = append(items, item{w, preset.Condition, ""})
			}
		}
	}
	slog.Info("export: discovered", "workloads", len(workloads), "fixtures", len(items), "start", o.start, "end", o.end)
	if err := os.MkdirAll(o.out, 0o755); err != nil {
		return 0, 0, err
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	sem := make(chan struct{}, max(o.parallel, 1))
	for _, it := range items {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			name, err := exportOne(ctx, c, o, it)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err != nil:
				failed++
				slog.Error("export: failed", "namespace", it.w.Namespace, "workload", it.w.Name, "condition", it.condition, "container", it.container, "error", err)
			case name != "":
				written++
			}
		}()
	}
	wg.Wait()
	return written, failed, nil
}

// exportOne records one fixture and returns its file name, or "" when the workload has
// no samples of the preset's value in the span.
func exportOne(ctx context.Context, c promClient, o options, it item) (string, error) {
	req := forecast.Request{Namespace: it.w.Namespace, Name: it.w.Name, Kind: it.w.Kind, Container: it.container, Condition: it.condition}
	preset, _ := forecast.PresetFor(it.condition)
	tr := forecast.TrendRequest(req, preset, it.w.Pods, o.start, o.end)
	queries, err := observability.PrometheusWorkloadQueries(tr)
	if err != nil {
		return "", err
	}
	step := time.Duration(tr.StepInterval) * time.Second
	f := backtest.Fixture{
		Meta: backtest.Meta{
			Cluster: clusterName(o.cluster), Namespace: req.Namespace, Workload: req.Name, Kind: req.Kind,
			Container: req.Container, Condition: req.Condition, Start: o.start, End: o.end,
			StepSeconds: tr.StepInterval, Pods: it.w.Pods, PodCount: len(it.w.Pods), Discovery: discoveryNote,
			ExportedAt: time.Now().UTC(),
		},
		Series: map[string]backtest.Series{},
	}
	for key, q := range queries {
		q = promclient.ExpandClusterPlaceholder(q, o.cluster)
		s, err := fetchRange(ctx, c, q, o.start, o.end, step, o.chunk)
		if err != nil {
			return "", fmt.Errorf("%s: %w", key, err)
		}
		f.Series[key] = s
	}
	if len(f.Series[string(preset.Value)].Values) == 0 {
		slog.Info("export: no samples, skipped", "namespace", req.Namespace, "workload", req.Name, "condition", req.Condition, "container", req.Container)
		return "", nil
	}
	if o.anonymise {
		if err := anonymise(&f, preset, o); err != nil {
			return "", err
		}
	}
	name := f.Name()
	return name, backtest.Save(filepath.Join(o.out, name), f)
}

// fetchRange runs q over [start, end] in chunks and joins them into one series. Every
// forecast key aggregates to a single series; were there more, the engine would read
// only the first, and so does this.
func fetchRange(ctx context.Context, c promClient, q string, start, end time.Time, step, chunk time.Duration) (backtest.Series, error) {
	out := backtest.Series{Query: q, Timestamps: []int64{}, Values: []float64{}}
	for from := start; !from.After(end); {
		to := from.Add(chunk)
		if to.After(end) {
			to = end
		}
		series, err := c.queryRange(ctx, q, from, to, step)
		if err != nil {
			return out, err
		}
		if len(series) > 0 {
			for i, ts := range series[0].Times {
				if n := len(out.Timestamps); n == 0 || ts > out.Timestamps[n-1] {
					out.Timestamps = append(out.Timestamps, ts)
					out.Values = append(out.Values, series[0].Values[i])
				}
			}
		}
		from = to.Add(step)
	}
	return out, nil
}

var labelValue = regexp.MustCompile(`"([^"]*)"`)

// clusterName is the values of the cluster matcher, e.g. "dev" for cluster="dev".
func clusterName(matcher string) string {
	var vals []string
	for _, m := range labelValue.FindAllStringSubmatch(matcher, -1) {
		vals = append(vals, m[1])
	}
	return strings.Join(vals, "-")
}

// anonymise replaces every name in the fixture with a salted hash, and re-renders each
// recorded query from the hashed names so the PromQL keeps its shape but names nothing.
func anonymise(f *backtest.Fixture, preset forecast.Preset, o options) error {
	h := func(s string) string {
		if s == "" {
			return ""
		}
		sum := sha256.Sum256([]byte(o.salt + "\x00" + s))
		return "h" + hex.EncodeToString(sum[:])[:12]
	}
	m := &f.Meta
	m.Namespace, m.Workload, m.Container, m.Cluster = h(m.Namespace), h(m.Workload), h(m.Container), h(m.Cluster)
	pods := make([]string, len(m.Pods))
	for i, p := range m.Pods {
		pods[i] = h(p)
	}
	sort.Strings(pods)
	m.Pods = pods
	m.Anonymised = true

	req := f.Request(0)
	queries, err := observability.PrometheusWorkloadQueries(forecast.TrendRequest(req, preset, pods, m.Start, m.End))
	if err != nil {
		return err
	}
	cluster := ""
	if m.Cluster != "" {
		cluster = fmt.Sprintf(`cluster=%q`, m.Cluster)
	}
	for key, s := range f.Series {
		s.Query = promclient.ExpandClusterPlaceholder(queries[key], cluster)
		f.Series[key] = s
	}
	return nil
}

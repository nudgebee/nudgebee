package observability

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"sort"
	"strings"
	"sync"
	"time"

	"nudgebee/services/integrations/sl1client"
)

// sl1Metric is one presentation Nudgebee reads from an SL1 device. SL1 does not
// return units and names differ per platform, so every metric is listed by its
// SL1 Dynamic Application and presentation name, verified on SL1 12.3.14.
// Scale converts to the unit in Unit; a metric whose unit was not verified keeps
// SL1's number and says so.
type sl1Metric struct {
	App   string
	Pres  string
	Unit  string
	Scale float64
	// Percent metrics with many indexes reduce to avg and max; others to a sum.
	Percent bool
	// UtilisationOnly entries give a unit and scale to the utilisation keys and
	// the query builder but are never an alert card's presentation.
	UtilisationOnly bool
}

const sl1UnitAsReported = "as reported by SL1"

// sl1PresentationCatalog is in priority order: the first matches on a device are
// fetched (at most sl1MaxPresentations) and the first become insights.
var sl1PresentationCatalog = []sl1Metric{
	// Linux (memory is KB: used/size equals SL1's own utilisation).
	{App: "Linux: CPU Performance", Pres: "CPU Overall Usage %", Unit: "%", Scale: 1, Percent: true},
	{App: "Linux: Memory Performance", Pres: "Physical Memory Utilization", Unit: "%", Scale: 1, Percent: true},
	{App: "Linux: System Load Performance", Pres: "Load Average (5 min)", Unit: "load", Scale: 1},
	{App: "Linux: Memory Performance", Pres: "Physical Memory Used", Unit: "bytes", Scale: 1024},
	// Windows Server.
	{App: "Microsoft: Windows Server CPU Performance", Pres: "CPU Utilization", Unit: "%", Scale: 1, Percent: true},
	// Memory Usage is a percentage: 20.99 beside 12796 MB available on a 16 GB server.
	{App: "Microsoft: Windows Server Memory Performance", Pres: "Memory Usage", Unit: "%", Scale: 1, Percent: true},
	{App: "Microsoft: Windows Server Disk Performance", Pres: "Logical Disk: % Disk Used", Unit: "%", Scale: 1, Percent: true},
	{App: "Microsoft: Windows Server Interface Performance", Pres: "Interface Utilization", Unit: "%", Scale: 1, Percent: true},
	// VMware virtual machine (memory consumed is KB).
	{App: "VMware: VirtualMachine CPU Performance", Pres: "CPU Usage Average Percent", Unit: "%", Scale: 1, Percent: true},
	{App: "VMware: VirtualMachine Memory Performance", Pres: "Memory Usage Average", Unit: "%", Scale: 1, Percent: true},
	{App: "VMware: VirtualMachine Memory Performance", Pres: "Memory Consumed Average", Unit: "bytes", Scale: 1024},
	{App: "VMware: VirtualMachine Disk Performance", Pres: "Disk Read Average", Unit: sl1UnitAsReported, Scale: 1},
	{App: "VMware: VirtualMachine Disk Performance", Pres: "Disk Write Average", Unit: sl1UnitAsReported, Scale: 1},
	{App: "VMware: VirtualMachine Network Performance", Pres: "Network Usage Average", Unit: sl1UnitAsReported, Scale: 1},
	// Kubernetes node. "CPU Cores" is millicores used: 6141 at 76.76% CPU Utilization
	// on an 8-core node. "Memory Bytes" is MiB: 11479.16 of a 31556.8 MiB node is
	// exactly its 36.38% Memory Utilization.
	{App: "Kubernetes: Node Performance", Pres: "CPU Utilization", Unit: "%", Scale: 1, Percent: true},
	{App: "Kubernetes: Node Performance", Pres: "Memory Utilization", Unit: "%", Scale: 1, Percent: true},
	{App: "Kubernetes: Node Performance", Pres: "CPU Cores", Unit: "cores", Scale: 0.001},
	{App: "Kubernetes: Node Performance", Pres: "Memory Bytes", Unit: "bytes", Scale: 1 << 20},
	// Kubernetes workload (deployment, daemon set, stateful set). "CPU" is cores: the
	// workloads of a one-node cluster sum to 5.78 against its 6.14 cores used.
	// "Memory" is MiB, the unit SL1's own metric list gives it; SL1's data alone
	// could not tell MiB from MB (5% apart). The memory request and limit below are MB.
	{App: "Kubernetes: Controller Performance", Pres: "Container Restart Count", Unit: "restarts", Scale: 1},
	{App: "Kubernetes: Controller Performance", Pres: "Ready Replicas Status", Unit: "replicas", Scale: 1},
	{App: "Kubernetes: Controller Pod Performance", Pres: "CPU", Unit: "cores", Scale: 1},
	{App: "Kubernetes: Controller Pod Performance", Pres: "Memory", Unit: "bytes", Scale: 1 << 20},
	// AWS EC2.
	{App: "AWS: EC2 Instance Performance", Pres: "CPU Utilization", Unit: "%", Scale: 1, Percent: true},
	{App: "AWS: EC2 Instance Performance", Pres: "Status Check Failed", Unit: "failures", Scale: 1},
	{App: "AWS: EC2 Instance Performance", Pres: "Network In", Unit: sl1UnitAsReported, Scale: 1},
	{App: "AWS: EC2 Instance Performance", Pres: "Network Out", Unit: sl1UnitAsReported, Scale: 1},
	// Net-SNMP host (a server polled over SNMP, no agent).
	{App: "Net-SNMP: CPU", Pres: "Overall CPU", Unit: "%", Scale: 1, Percent: true},
	{App: "Net-SNMP: Physical Memory", Pres: "Physical Memory Utilization", Unit: "%", Scale: 1, Percent: true},
	// Kubernetes requests, limits and capacity, read for the utilisation keys. Last,
	// so the alert card's first presentations stay as they were. Controller CPU is
	// millicores (rke2-coredns: 100/100) and memory MB (a 20Mi limit reads 20.97152);
	// the cluster's CPU is cores (8 on an 8-core node) and memory MB.
	{App: "Kubernetes: Controller Performance", Pres: "Total CPU Resource Request", Unit: "cores", Scale: 0.001},
	{App: "Kubernetes: Controller Performance", Pres: "Total CPU Resource Limit", Unit: "cores", Scale: 0.001},
	{App: "Kubernetes: Controller Performance", Pres: "Total Memory Request", Unit: "bytes", Scale: 1e6},
	{App: "Kubernetes: Controller Performance", Pres: "Total Memory Limit", Unit: "bytes", Scale: 1e6},
	{App: "Kubernetes: Controller Performance", Pres: "Number of Replicas Status", Unit: "replicas", Scale: 1},
	{App: "Kubernetes: Cluster Performance", Pres: "Total CPU Capacity", Unit: "cores", Scale: 1},
	{App: "Kubernetes: Cluster Performance", Pres: "Total CPU Requests", Unit: "cores", Scale: 1},
	{App: "Kubernetes: Cluster Performance", Pres: "Total Memory Capacity", Unit: "bytes", Scale: 1e6},
	{App: "Kubernetes: Cluster Performance", Pres: "Total Memory Requests", Unit: "bytes", Scale: 1e6},
	// A Kubernetes node's memory size when SL1 also monitors it as a Linux host: KiB.
	// Not a card line: a Linux host's card would otherwise gain it as a fifth.
	{App: "Linux: Memory Performance", Pres: "Physical Memory Size", Unit: "bytes", Scale: 1024, UtilisationOnly: true},
}

const (
	sl1MaxPresentations = 8
	sl1FetchConcurrency = 4
	sl1PerCallTimeout   = 10 * time.Second
	// Up to this many indexes become one series each; more reduce.
	sl1MaxIndexSeries = 4
)

// sl1BreakScope is how far one failure's circuit breaker reaches.
type sl1BreakScope int

const (
	sl1NoBreak sl1BreakScope = iota
	// sl1BreakIntegration: SL1 refused the credential, which fails every account's
	// calls the same way.
	sl1BreakIntegration
	// sl1BreakAccount: SL1 could not be reached or was too slow for this caller.
	// Scoped to the account, so one account's slow requests cannot stop every
	// other account's alert evidence and queries.
	sl1BreakAccount
)

const sl1BreakerHold = 5 * time.Minute

// sl1BreakerScope classifies a failure. A request that waited for a slot never
// reached SL1, and an SL1 answer such as 404, 429 or 5xx is about that one call,
// so neither opens a breaker.
func sl1BreakerScope(err error) sl1BreakScope {
	if err == nil || errors.Is(err, sl1client.ErrSlotWait) {
		return sl1NoBreak
	}
	var httpErr *sl1client.HTTPError
	if errors.As(err, &httpErr) {
		if httpErr.Status == 401 || httpErr.Status == 403 {
			return sl1BreakIntegration
		}
		return sl1NoBreak
	}
	var netErr net.Error
	if errors.As(err, &netErr) || errors.Is(err, context.DeadlineExceeded) || strings.Contains(err.Error(), "cannot reach") {
		return sl1BreakAccount
	}
	return sl1NoBreak
}

// sl1BreakerSet holds the open breakers of this process, shared by the alert
// action and the metrics provider.
type sl1BreakerSet struct {
	mu   sync.Mutex
	open map[string]time.Time
}

var sl1Breakers = &sl1BreakerSet{open: map[string]time.Time{}}

func (b *sl1BreakerSet) isOpen(integration, account string, now time.Time) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, k := range []string{integration, integration + "|" + account} {
		if until, ok := b.open[k]; ok && now.Before(until) {
			return true
		}
	}
	return false
}

// record opens the breaker a failure calls for, if any.
func (b *sl1BreakerSet) record(err error, integration, account string, now time.Time) {
	var key string
	switch sl1BreakerScope(err) {
	case sl1BreakIntegration:
		key = integration
	case sl1BreakAccount:
		key = integration + "|" + account
	default:
		return
	}
	b.mu.Lock()
	b.open[key] = now.Add(sl1BreakerHold)
	b.mu.Unlock()
}

// sl1BreakerOpenError is what a caller sees while a breaker is open.
func sl1BreakerOpenError() error {
	return errors.New("sl1: Nudgebee paused calls to ScienceLogic SL1 for a few minutes after it rejected the credentials or could not be reached; try again shortly")
}

// sl1Source is what the fetch layer needs from SL1; sl1client.Config satisfies it.
type sl1Source interface {
	PerformanceIndex(ctx context.Context, deviceID string) ([]sl1client.Presentation, error)
	PresentationData(ctx context.Context, deviceID, presentationID string, begin, end time.Time) (sl1client.Series, error)
}

// sl1Selected is a catalog metric found on a device.
type sl1Selected struct {
	metric sl1Metric
	id     string
}

// selectSL1Presentations matches a device's presentations against the catalog, in
// catalog order, keeping only ones SL1 has data for and still collects.
func selectSL1Presentations(index []sl1client.Presentation) []sl1Selected {
	byName := make(map[string]sl1client.Presentation, len(index))
	for _, p := range index {
		if p.DataFound && p.CollectionEnabled {
			byName[p.App+"\x00"+p.Name] = p
		}
	}
	var out []sl1Selected
	for _, m := range sl1PresentationCatalog {
		if m.UtilisationOnly {
			continue
		}
		if p, ok := byName[m.App+"\x00"+m.Pres]; ok {
			out = append(out, sl1Selected{metric: m, id: p.ID})
			if len(out) == sl1MaxPresentations {
				break
			}
		}
	}
	return out
}

// sl1Stat summarises one presentation's main series for an insight line: the
// series with the highest peak, so a saturated disk is not hidden behind index 0.
type sl1Stat struct {
	index            string
	metric           sl1Metric
	latest, avg, max float64
	first, last      int64
}

// fetchSL1DeviceMetrics reads the catalog metrics of one device between begin and
// end. A failing presentation becomes a result carrying its error; only a failed
// index read fails the whole fetch.
func fetchSL1DeviceMetrics(ctx context.Context, src sl1Source, deviceID, deviceName string, begin, end time.Time) (OutputMetricQuery, []sl1Stat, error) {
	index, err := src.PerformanceIndex(ctx, deviceID)
	if err != nil {
		return OutputMetricQuery{}, nil, err
	}
	selected := selectSL1Presentations(index)
	results := make([]QueryResult, len(selected))
	stats := make([]*sl1Stat, len(selected))

	sem := make(chan struct{}, sl1FetchConcurrency)
	var wg sync.WaitGroup
	for i, sel := range selected {
		wg.Add(1)
		go func(i int, sel sl1Selected) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			callCtx, cancel := context.WithTimeout(ctx, sl1PerCallTimeout)
			defer cancel()
			qr := QueryResult{
				QueryKey: sel.metric.Pres,
				Query:    fmt.Sprintf("sl1 device %s · %s / %s", deviceID, sel.metric.App, sel.metric.Pres),
				Payload:  []Result{},
			}
			series, err := src.PresentationData(callCtx, deviceID, sel.id, begin, end)
			if err != nil {
				msg := err.Error()
				qr.Error = &msg
				results[i] = qr
				return
			}
			qr.Payload = reduceSL1Series(series, sel.metric, deviceID, deviceName)
			if len(qr.Payload) == 0 {
				qr.Note = "SL1 has no samples for this metric in the window"
			}
			results[i] = qr
			stats[i] = summariseSL1(qr.Payload, sel.metric)
		}(i, sel)
	}
	wg.Wait()

	var out []sl1Stat
	for _, s := range stats {
		if s != nil {
			out = append(out, *s)
		}
	}
	return OutputMetricQuery{Results: results}, out, nil
}

// reduceSL1Series turns per-index samples into chart series: one per index up to
// sl1MaxIndexSeries, otherwise avg and max (percentages) or a sum, per timestamp.
func reduceSL1Series(series sl1client.Series, m sl1Metric, deviceID, deviceName string) []Result {
	indexes := series.SortedIndexes()
	if len(indexes) == 0 {
		return nil
	}
	label := func(index string) map[string]string {
		return map[string]string{
			"__name__":      m.Pres,
			"app":           m.App,
			"device":        deviceName,
			"sl1_device_id": deviceID,
			"index":         index,
			"unit":          m.Unit,
		}
	}
	toResult := func(index string, points map[int64]float64) Result {
		ts := make([]int64, 0, len(points))
		for t := range points {
			ts = append(ts, t)
		}
		sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
		vals := make([]float64, len(ts))
		for i, t := range ts {
			vals[i] = points[t] * m.Scale
		}
		return Result{Metric: label(index), Timestamps: ts, Values: vals}
	}

	if len(indexes) <= sl1MaxIndexSeries {
		out := make([]Result, 0, len(indexes))
		for _, idx := range indexes {
			out = append(out, toResult(idx, series[idx]))
		}
		return out
	}

	byTime := map[int64][]float64{}
	for _, idx := range indexes {
		for t, v := range series[idx] {
			byTime[t] = append(byTime[t], v)
		}
	}
	sum, avg, max := map[int64]float64{}, map[int64]float64{}, map[int64]float64{}
	for t, vs := range byTime {
		s, mx := 0.0, math.Inf(-1)
		for _, v := range vs {
			s += v
			mx = math.Max(mx, v)
		}
		sum[t], avg[t], max[t] = s, s/float64(len(vs)), mx
	}
	n := fmt.Sprint(len(indexes))
	if m.Percent {
		return []Result{toResult("avg of "+n, avg), toResult("max of "+n, max)}
	}
	return []Result{toResult("sum of "+n, sum)}
}

func summariseSL1(payload []Result, m sl1Metric) *sl1Stat {
	var best *sl1Stat
	for _, r := range payload {
		if len(r.Values) == 0 {
			continue
		}
		s := &sl1Stat{metric: m, latest: r.Values[len(r.Values)-1], max: math.Inf(-1),
			first: r.Timestamps[0], last: r.Timestamps[len(r.Timestamps)-1]}
		if len(payload) > 1 {
			s.index = r.Metric["index"]
		}
		total := 0.0
		for _, v := range r.Values {
			total += v
			s.max = math.Max(s.max, v)
		}
		s.avg = total / float64(len(r.Values))
		if best == nil || s.max > best.max {
			best = s
		}
	}
	return best
}

// formatSL1Value renders a number in its unit, compactly.
func formatSL1Value(v float64, unit string) string {
	switch unit {
	case "bytes":
		const kib, mib, gib = 1 << 10, 1 << 20, 1 << 30
		switch abs := math.Abs(v); {
		case abs >= gib:
			return fmt.Sprintf("%.1f GiB", v/gib)
		case abs >= mib:
			return fmt.Sprintf("%.1f MiB", v/mib)
		case abs >= kib:
			return fmt.Sprintf("%.1f KiB", v/kib)
		}
		return fmt.Sprintf("%.0f B", v)
	case "%":
		return fmt.Sprintf("%.1f%%", v)
	}
	s := fmt.Sprintf("%.2f", v)
	s = strings.TrimRight(strings.TrimRight(s, "0"), ".")
	if unit == "" || unit == sl1UnitAsReported {
		return s
	}
	return s + " " + unit
}

// sl1InsightLine is one compact line the investigation reads. Bytes and percent
// format each number; any other unit is named once, at the end.
func sl1InsightLine(s sl1Stat, device string) string {
	from := time.Unix(s.first, 0).UTC().Format("15:04")
	to := time.Unix(s.last, 0).UTC().Format("15:04")
	unit, suffix := s.metric.Unit, ""
	if unit != "bytes" && unit != "%" {
		if unit != sl1UnitAsReported && unit != "" {
			suffix = " " + unit
		}
		unit = ""
	}
	name := s.metric.Pres
	if s.index != "" {
		name += " [" + s.index + "]"
	}
	return fmt.Sprintf("SL1 %s on %s: latest %s, avg %s, max %s%s (%s–%s UTC)",
		name, device, formatSL1Value(s.latest, unit), formatSL1Value(s.avg, unit),
		formatSL1Value(s.max, unit), suffix, from, to)
}

// sl1InsightOrder keeps catalog order but moves series that never moved off zero
// to the end: "latest 0, avg 0, max 0" spends the shared budget on nothing.
func sl1InsightOrder(stats []sl1Stat) []sl1Stat {
	out := make([]sl1Stat, 0, len(stats))
	var flat []sl1Stat
	for _, s := range stats {
		if s.max == 0 && s.latest == 0 {
			flat = append(flat, s)
			continue
		}
		out = append(out, s)
	}
	return append(out, flat...)
}

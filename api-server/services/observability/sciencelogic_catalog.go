package observability

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"nudgebee/services/integrations/sl1client"

	"golang.org/x/sync/singleflight"
)

// SL1's metric list per organization is cached, keyed by integration and
// organization: it is the same answer for every account allowed that organization,
// and each account only ever reads the organizations it may see. One call took
// about 5 s and 200 KB for 80 Dynamic Applications on the trial, so it is fetched
// on demand and kept for minutes, never scanned device by device.
//
// A fill runs detached from the caller that started it, bounded by its own
// timeout, and concurrent callers share it (singleflight): one caller giving up
// neither cancels the read for the others nor gets cached as SL1's answer. A
// caller whose own context ends stops waiting; the fill carries on and is cached.
const (
	sl1CatalogTTL     = 10 * time.Minute
	sl1CatalogFailTTL = time.Minute
	sl1CatalogTimeout = 45 * time.Second
)

type sl1CatalogEntry struct {
	defs []sl1client.MetricDef
	err  error
	at   time.Time
}

var (
	sl1CatalogMu     sync.Mutex
	sl1CatalogCache  = map[string]sl1CatalogEntry{}
	sl1CatalogFlight singleflight.Group

	sl1GraphDeviceMu     sync.Mutex
	sl1GraphDeviceCache  = map[string]sl1GraphDeviceEntry{}
	sl1GraphDeviceFlight singleflight.Group
)

type sl1GraphDeviceEntry struct {
	devices   []sl1client.ClusterDevice
	truncated bool
	at        time.Time
}

// metricCatalog is SL1's metric list for the account's organizations, read for
// every organization at once. Its failures never open the breaker alert evidence
// shares: a slow metric list is not a reason to stop reading an alerting device.
func (s *sl1Session) metricCatalog(ctx context.Context) ([]sl1client.MetricDef, error) {
	orgs := s.orgs()
	defs := make([][]sl1client.MetricDef, len(orgs))
	errs := make([]error, len(orgs))
	var wg sync.WaitGroup
	for i, org := range orgs {
		wg.Add(1)
		go func(i int, org string) {
			defer wg.Done()
			defs[i], errs[i] = s.orgCatalog(ctx, org)
		}(i, org)
	}
	wg.Wait()
	var out []sl1client.MetricDef
	for i := range orgs {
		if errs[i] != nil {
			return nil, errs[i]
		}
		out = append(out, defs[i]...)
	}
	return out, nil
}

// cachedUnit is SL1's own unit for a presentation, from a metric list already read
// for this account's organizations. The query path never waits on that read.
func (s *sl1Session) cachedUnit(app, label string) string {
	sl1CatalogMu.Lock()
	defer sl1CatalogMu.Unlock()
	for _, org := range s.orgs() {
		e, ok := sl1CatalogCache[s.cfg.Key+"|"+org]
		if !ok || e.err != nil {
			continue
		}
		for _, d := range e.defs {
			if d.AppName == app && d.Label == label && d.Units != "" {
				return d.Units
			}
		}
	}
	return ""
}

func (s *sl1Session) orgCatalog(ctx context.Context, org string) ([]sl1client.MetricDef, error) {
	key := s.cfg.Key + "|" + org
	sl1CatalogMu.Lock()
	e, ok := sl1CatalogCache[key]
	sl1CatalogMu.Unlock()
	ttl := sl1CatalogTTL
	if e.err != nil {
		ttl = sl1CatalogFailTTL
	}
	if ok && sl1Now().Sub(e.at) < ttl {
		return e.defs, e.err
	}
	fill := sl1CatalogFlight.DoChan(key, func() (any, error) {
		fillCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sl1CatalogTimeout)
		defer cancel()
		start := time.Now()
		defs, err := s.src.Metrics(fillCtx, org)
		s.logger.Info("observability: SL1 metric list read", "integration_id", s.cfg.Key, "organization", org,
			"metrics", len(defs), "duration_ms", time.Since(start).Milliseconds(), "error", err)
		sl1CatalogMu.Lock()
		sl1CatalogCache[key] = sl1CatalogEntry{defs: defs, err: err, at: sl1Now()}
		sl1CatalogMu.Unlock()
		return defs, err
	})
	select {
	case r := <-fill:
		defs, _ := r.Val.([]sl1client.MetricDef)
		return defs, r.Err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// isNativeMetric reports whether SL1 collects a presentation by this name in the
// account's organizations.
func (s *sl1Session) isNativeMetric(ctx context.Context, name string) bool {
	defs, err := s.metricCatalog(ctx)
	if err != nil {
		return false
	}
	for _, d := range defs {
		if d.Label == name {
			return true
		}
	}
	return false
}

// metricList turns SL1's metric list into one entry per presentation name, the
// apps carrying it and its unit. When SL1's list cannot be read, the catalog's
// presentation names (SL1's own strings) stand in, and say so.
func (s *sl1Session) metricList(ctx context.Context) []OutputMetrics {
	note := ""
	var defs []sl1client.MetricDef
	if sl1Breakers.isOpen(s.cfg.Key, s.account, sl1Now()) {
		note = "Nudgebee paused calls to SL1 for a few minutes; showing the presentations it knows"
	} else if got, err := s.metricCatalog(ctx); err != nil {
		s.logger.Warn("observability: SL1 metric list could not be read; offering the catalog's presentations",
			"integration_id", s.cfg.Key, "account_id", s.account, "error", err)
		note = fmt.Sprintf("SL1's metric list could not be read (%v); showing the presentations Nudgebee knows", err)
	} else {
		defs = got
	}
	if note != "" {
		for _, m := range sl1PresentationCatalog {
			unit := m.Unit
			if unit == sl1UnitAsReported {
				unit = ""
			}
			defs = append(defs, sl1client.MetricDef{AppName: m.App, Label: m.Pres, Units: unit})
		}
	}

	type entry struct {
		apps  []string
		units []string
	}
	byLabel := map[string]*entry{}
	for _, d := range defs {
		e := byLabel[d.Label]
		if e == nil {
			e = &entry{}
			byLabel[d.Label] = e
		}
		e.apps = appendUnique(e.apps, d.AppName)
		if d.Units != "" {
			e.units = appendUnique(e.units, d.Units)
		}
	}
	labels := make([]string, 0, len(byLabel))
	for l := range byLabel {
		labels = append(labels, l)
	}
	sort.Strings(labels)

	out := make([]OutputMetrics, 0, len(labels)+1)
	for _, l := range labels {
		e := byLabel[l]
		attrs := map[string]any{"apps": e.apps}
		switch len(e.units) {
		case 0:
		case 1:
			attrs["unit"] = e.units[0]
		default:
			attrs["units"] = e.units
		}
		if note != "" {
			attrs["note"] = note
		}
		out = append(out, OutputMetrics{Metric: l, Attributes: attrs})
	}
	return append(out, OutputMetrics{Metric: sl1MetricName, Attributes: map[string]any{
		"description": `sl1{device="…", app="…", presentation="…"}: any presentation of one device; list devices, then a device's apps and presentations, with label values`,
	}})
}

func appendUnique(list []string, v string) []string {
	for _, x := range list {
		if x == v {
			return list
		}
	}
	return append(list, v)
}

// graphDevices lists the visible devices with one of these Dynamic Applications
// aligned (every device when appIDs is empty), with class, parent and root. Kept
// for a minute per organization and app set; only answers are cached, never
// failures. Each device's organization is checked again here, since an entry may
// have been filled for another account. It only serves drop-downs, so it never
// records into a breaker.
func (s *sl1Session) graphDevices(ctx context.Context, appIDs []string) ([]sl1client.ClusterDevice, bool, error) {
	ids := append([]string(nil), appIDs...)
	sort.Strings(ids)
	var (
		out       []sl1client.ClusterDevice
		truncated bool
	)
	for _, org := range s.orgs() {
		e, err := s.orgDevices(ctx, org, ids)
		if err != nil {
			return nil, false, err
		}
		truncated = truncated || e.truncated
		for _, d := range e.devices {
			if s.scope.Allows(d.OrgID) {
				out = append(out, d)
			}
		}
	}
	return out, truncated, nil
}

func (s *sl1Session) orgDevices(ctx context.Context, org string, ids []string) (sl1GraphDeviceEntry, error) {
	key := s.cfg.Key + "|" + org + "|" + strings.Join(ids, ",")
	sl1GraphDeviceMu.Lock()
	e, ok := sl1GraphDeviceCache[key]
	sl1GraphDeviceMu.Unlock()
	if ok && sl1Now().Sub(e.at) < sl1DeviceCacheTTL {
		return e, nil
	}
	fill := sl1GraphDeviceFlight.DoChan(key, func() (any, error) {
		fillCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sl1CatalogTimeout)
		defer cancel()
		devices, cut, err := s.src.Devices(fillCtx, sl1client.DeviceQuery{Org: org, AppIDs: ids})
		if err != nil {
			return sl1GraphDeviceEntry{}, err
		}
		now := sl1Now()
		entry := sl1GraphDeviceEntry{devices: devices, truncated: cut, at: now}
		sl1GraphDeviceMu.Lock()
		sl1GraphDeviceCache[key] = entry
		for k, old := range sl1GraphDeviceCache {
			if now.Sub(old.at) >= sl1DeviceCacheTTL {
				delete(sl1GraphDeviceCache, k)
			}
		}
		sl1GraphDeviceMu.Unlock()
		return entry, nil
	})
	select {
	case r := <-fill:
		entry, _ := r.Val.(sl1GraphDeviceEntry)
		return entry, r.Err
	case <-ctx.Done():
		return sl1GraphDeviceEntry{}, ctx.Err()
	}
}

// nativeLabelValues answers a label for a native metric: the devices collecting it
// (by name, class, parent or root), or the apps carrying it. Filters on the other
// labels narrow the answer; a filter on the label being listed is ignored.
func (s *sl1Session) nativeLabelValues(ctx context.Context, label, metric string, matchers []LabelMatcher, filter string) ([]OutputMetricsLabelValues, error) {
	want := map[string]string{}
	for _, m := range matchers {
		if m.Operator == "_eq" && m.Label != label {
			want[m.Label] = m.Value
		}
	}

	var (
		appIDs   []string
		appNames []string
	)
	if !sl1IsLegacyMetric(metric) {
		defs, err := s.metricCatalog(ctx)
		if err != nil {
			return nil, err
		}
		for _, d := range defs {
			if d.Label == metric && (want[sl1LabelApp] == "" || d.AppName == want[sl1LabelApp]) {
				appIDs = appendUnique(appIDs, d.AppID)
				appNames = appendUnique(appNames, d.AppName)
			}
		}
		if len(appIDs) == 0 {
			return nil, fmt.Errorf("SL1 collects no metric named %q in this account's SL1 organizations", metric)
		}
	}

	if label == sl1LabelApp {
		if want[sl1LabelDevice] == "" {
			sort.Strings(appNames)
			out := make([]OutputMetricsLabelValues, 0, len(appNames))
			for _, a := range appNames {
				out = append(out, OutputMetricsLabelValues{Value: a})
			}
			return out, nil
		}
		sel := sl1Selector{Metric: metric, Presentation: metric, Device: want[sl1LabelDevice],
			Parent: want[sl1LabelParent], Root: want[sl1LabelRoot], Class: want[sl1LabelClass]}
		device, err := s.resolveDevice(ctx, sel)
		if err != nil {
			return nil, err
		}
		index, err := s.presentations(ctx, device.ID)
		if err != nil {
			return nil, err
		}
		var apps []string
		seen := map[string]bool{}
		for _, p := range index {
			if p.Name == metric && !seen[p.App] {
				seen[p.App] = true
				apps = append(apps, p.App)
			}
		}
		sort.Strings(apps)
		out := make([]OutputMetricsLabelValues, 0, len(apps))
		for _, a := range apps {
			out = append(out, OutputMetricsLabelValues{Value: a})
		}
		return out, nil
	}

	devices, truncated, err := s.graphDevices(ctx, appIDs)
	if err != nil {
		return nil, err
	}
	valueOf := func(d sl1client.ClusterDevice, l string) string {
		switch l {
		case sl1LabelDevice:
			return d.Name
		case sl1LabelParent:
			return d.Parent
		case sl1LabelRoot:
			return d.Root
		case sl1LabelClass:
			return d.Kind
		}
		return ""
	}
	byValue := map[string]*OutputMetricsLabelValues{}
	var order []string
	for _, d := range devices {
		keep := true
		for l, v := range want {
			if l != sl1LabelApp && valueOf(d, l) != v {
				keep = false
				break
			}
		}
		v := valueOf(d, label)
		if !keep || v == "" || (filter != "" && !strings.Contains(strings.ToLower(v), strings.ToLower(filter))) {
			continue
		}
		if existing, ok := byValue[v]; ok {
			n, _ := existing.Attributes["devices"].(int)
			existing.Attributes["devices"] = n + 1
			continue
		}
		attrs := map[string]any{"devices": 1}
		if label == sl1LabelDevice {
			attrs = map[string]any{"devices": 1, "sl1_device_id": d.ID, sl1LabelClass: d.Kind, sl1LabelParent: d.Parent, sl1LabelRoot: d.Root}
		}
		byValue[v] = &OutputMetricsLabelValues{Value: v, Attributes: attrs}
		order = append(order, v)
	}
	sort.Strings(order)
	out := make([]OutputMetricsLabelValues, 0, len(order))
	for _, v := range order {
		out = append(out, *byValue[v])
	}
	if truncated {
		// The filters on class, parent and root are applied here, after SL1's list
		// was cut, so an empty answer may only mean the match was past the cut.
		if len(out) == 0 {
			return nil, fmt.Errorf("SL1 listed more than %d devices for this metric and none of the first %d matched; narrow with filter or another label",
				sl1client.MaxClusterDevices, sl1client.MaxClusterDevices)
		}
		out[len(out)-1].Attributes["truncated"] = fmt.Sprintf("SL1 listed more than %d devices; narrow with filter or another label", sl1client.MaxClusterDevices)
	}
	return out, nil
}

package observability

import (
	"context"
	"errors"
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"
)

// ScienceLogic SL1 behind Nudgebee's VM pages (PR 2c-VM).
//
// A VM is matched to its SL1 device by IP, then by the AWS instance id at the end
// of an EC2 component device's name, then by name; a match must be the only one.
// SL1 reports a VM's CPU and memory as percentages and knows no core count or
// memory total for most of them, so it answers the percent keys
// (cpu_usage_percent, memory_usage_percent and their fleet forms) and leaves the
// cores and bytes keys with a note. See docs/sciencelogic-integration-spec.md.

const (
	// sl1VMFleetMax bounds the VMs one fleet read covers: each costs SL1 calls through
	// the integration's shared request slots.
	sl1VMFleetMax = 50
	// sl1VMFleetWindow is how far back a fleet or status read looks for a VM's latest
	// sample: SL1 polls about every five minutes, so two polls and some slack.
	sl1VMFleetWindow = 15 * time.Minute
	// sl1VMFleetTTL outlives the VM list's one-minute refresh, so a page left open
	// reads SL1 at most every other refresh.
	sl1VMFleetTTL     = 2 * time.Minute
	sl1VMFleetTimeout = time.Minute
	sl1VMMatchTTL     = 10 * time.Minute
)

// sl1VMKeys are the percent presentations a VM key reads, one per platform, in the
// order tried; a device has the presentations of its platform only. Units and
// scales come from sl1PresentationCatalog.
var sl1VMKeys = map[UtilisationKey][]sl1UtilSource{
	KeyCPUUsagePercent: {
		{App: "Linux: CPU Performance", Pres: "CPU Overall Usage %"},
		{App: "Microsoft: Windows Server CPU Performance", Pres: "CPU Utilization"},
		{App: "VMware: VirtualMachine CPU Performance", Pres: "CPU Usage Average Percent"},
		{App: "Net-SNMP: CPU", Pres: "Overall CPU"},
		{App: "AWS: EC2 Instance Performance", Pres: "CPU Utilization"},
	},
	KeyMemoryUsagePercent: {
		{App: "Linux: Memory Performance", Pres: "Physical Memory Utilization"},
		{App: "Microsoft: Windows Server Memory Performance", Pres: "Memory Usage"},
		{App: "VMware: VirtualMachine Memory Performance", Pres: "Memory Usage Average"},
		{App: "Net-SNMP: Physical Memory", Pres: "Physical Memory Utilization"},
	},
}

// sl1VMFleetKeys are the fleet keys and the VM key each reads.
var sl1VMFleetKeys = map[UtilisationKey]UtilisationKey{
	KeyVMFleetCPUPct: KeyCPUUsagePercent,
	KeyVMFleetMemPct: KeyMemoryUsagePercent,
}

const (
	sl1VMNoCores  = "ScienceLogic SL1 reports this VM's CPU as a percentage, with no core count"
	sl1VMNoBytes  = "ScienceLogic SL1 reports this VM's memory as a percentage, with no total"
	sl1VMNoDisk   = "Disk space and disk I/O from ScienceLogic SL1 are not shown for VMs yet"
	sl1VMNoAgents = "ScienceLogic SL1 has no per-service data for a VM"
)

// sl1VMRefusals say why a VM key SL1 does not answer is empty.
var sl1VMRefusals = map[UtilisationKey]string{
	KeyCPUUsage:             sl1VMNoCores,
	KeyCPUUsageLine:         sl1VMNoCores,
	KeyCPUTotal:             sl1VMNoCores,
	KeyMemoryUsage:          sl1VMNoBytes,
	KeyMemoryUsageLine:      sl1VMNoBytes,
	KeyMemTotal:             sl1VMNoBytes,
	KeyDiskReadBytes:        sl1VMNoDisk,
	KeyDiskWriteBytes:       sl1VMNoDisk,
	KeyDiskUsed:             sl1VMNoDisk,
	KeyDiskTotal:            sl1VMNoDisk,
	KeyVMServiceCPUUsage:    sl1VMNoAgents,
	KeyVMServiceMemoryUsage: sl1VMNoAgents,
	KeyVMServiceDiskUsed:    sl1VMNoAgents,
	KeyVMServiceGit:         sl1VMNoAgents,
	KeyVMFleetCPUUsed:       sl1VMNoCores,
	KeyVMFleetCPUCores:      sl1VMNoCores,
	KeyVMFleetMemUsed:       sl1VMNoBytes,
	KeyVMFleetMemTotal:      sl1VMNoBytes,
}

// fetchSL1VMUtilisation answers a kind=vm or kind=vm_fleet request.
func fetchSL1VMUtilisation(ctx *security.RequestContext, s *sl1Session, req GetUtilisationTrendRequest, meta RequestMetadata, scope sl1UtilScope, instant bool) OutputMetricQuery {
	// A slow VM read must not pause the account's alert evidence and queries: only
	// SL1 refusing the credential opens a breaker from here.
	s.authBreaksOnly = true
	var results []QueryResult
	if scope == sl1ScopeVMFleet {
		results = sl1VMFleetResults(ctx, s, meta.RequestedMetrics)
	} else {
		results = sl1VMResults(ctx, s, req, meta, instant)
	}
	for _, k := range meta.RequestedMetrics {
		if note, ok := sl1VMRefusals[UtilisationKey(k)]; ok && !sl1HasResult(results, k) {
			results = append(results, QueryResult{QueryKey: k, Payload: []Result{}, Note: note})
		}
	}
	return OutputMetricQuery{Results: results}
}

// sl1VMResults answers one VM's percent keys over the request's window.
func sl1VMResults(ctx *security.RequestContext, s *sl1Session, req GetUtilisationTrendRequest, meta RequestMetadata, instant bool) []QueryResult {
	var keys []UtilisationKey
	for _, k := range meta.RequestedMetrics {
		if _, ok := sl1VMKeys[UtilisationKey(k)]; ok {
			keys = append(keys, UtilisationKey(k))
		}
	}
	if len(keys) == 0 {
		return nil
	}
	c := ctx.GetContext()
	device, note, err := s.resolveIdentity(c, sl1VMIdentityOf(meta.VMIP, meta.VMInstanceID, meta.VMHostname))
	if err != nil || note != "" {
		out := make([]QueryResult, 0, len(keys))
		for _, k := range keys {
			qr := QueryResult{QueryKey: string(k), Payload: []Result{}, Note: note}
			if err != nil {
				msg := err.Error()
				qr.Error, qr.Note = &msg, "Query failed: "+msg
			}
			out = append(out, qr)
		}
		return out
	}

	begin, end := orionWindow(req.StartTime, req.EndTime)
	clipNote := ""
	if end.Sub(begin) > sl1MaxRawWindow {
		begin, clipNote = end.Add(-sl1MaxRawWindow), "SL1 keeps about 24 h of raw samples, so the window was cut to the last 24 h"
	}
	if meta.Aggregate.Name != "" {
		instant = false
	}
	f := &sl1UtilFetch{session: s, begin: begin, end: end}
	out := make([]QueryResult, 0, len(keys))
	for _, k := range keys {
		points, src, note, err := f.vmPercent(c, device, k)
		qr := QueryResult{QueryKey: string(k), Payload: []Result{}, Note: note}
		if src.App != "" {
			qr.Query = sl1DeviceQuery(sl1client.ClusterDevice{ID: device.ID, Name: device.Name, Kind: "device"}, src)
		}
		switch {
		case err != nil:
			msg := err.Error()
			qr.Error, qr.Note = &msg, "Query failed: "+msg
		case len(points) > 0:
			series := sl1Series(map[string]string{"unit": "%"}, points)
			if instant {
				lastSampleOnly(&series)
			}
			qr.Payload = []Result{series}
			if clipNote != "" {
				qr.Note = clipNote
			}
		}
		out = append(out, qr)
	}
	orionCollapseOverTime(out, meta)
	return out
}

// vmPercent reads a VM key from the first of its presentations the device has, as
// one series. More than one index (per core, per socket) becomes their average.
func (f *sl1UtilFetch) vmPercent(ctx context.Context, d sl1client.Device, key UtilisationKey) (sl1Points, sl1UtilSource, string, error) {
	index, err := f.session.cachedPresentations(ctx, d.ID)
	if err != nil {
		return nil, sl1UtilSource{}, "", err
	}
	for _, src := range sl1VMKeys[key] {
		for _, p := range index {
			if p.App != src.App || p.Name != src.Pres {
				continue
			}
			callCtx, cancel := context.WithTimeout(ctx, sl1PerCallTimeout)
			series, err := f.session.src.PresentationData(callCtx, d.ID, p.ID, f.begin, f.end)
			cancel()
			if err != nil {
				return nil, src, "", f.session.fail(err)
			}
			return sl1Average(reduceSL1Series(series, sl1MetricFor(p), d.ID, d.Name)), src, "", nil
		}
	}
	what := "CPU"
	if key == KeyMemoryUsagePercent {
		what = "memory"
	}
	return nil, sl1UtilSource{}, fmt.Sprintf("ScienceLogic SL1 collects no %s percentage for %s (an AWS EC2 instance reports no memory without an agent)", what, d.Name), nil
}

// sl1Average is one series from reduceSL1Series's output: its only series, its
// average when it reduced many indexes, or the per-timestamp average of a few,
// taken only where every index has a sample so a missed poll does not average a
// subset (unless no timestamp has them all).
func sl1Average(results []Result) sl1Points {
	out := sl1Points{}
	if len(results) == 1 {
		for i, t := range results[0].Timestamps {
			out[t] = results[0].Values[i]
		}
		return out
	}
	for _, r := range results {
		if strings.HasPrefix(r.Metric["index"], "avg of ") {
			for i, t := range r.Timestamps {
				out[t] = r.Values[i]
			}
			return out
		}
	}
	sum, n := map[int64]float64{}, map[int64]int{}
	for _, r := range results {
		for i, t := range r.Timestamps {
			sum[t] += r.Values[i]
			n[t]++
		}
	}
	for t, v := range sum {
		if n[t] == len(results) {
			out[t] = v / float64(n[t])
		}
	}
	if len(out) == 0 {
		for t, v := range sum {
			out[t] = v / float64(n[t])
		}
	}
	return out
}

// sl1VMIdentity is what Nudgebee knows of a VM to find it in SL1 with.
type sl1VMIdentity struct {
	IP         string
	InstanceID string
	Name       string
}

var sl1EC2InstanceID = regexp.MustCompile(`^i-[0-9a-f]{8,17}$`)

// sl1VMIdentityOf keeps the identifiers that can name a device: a valid IP, an AWS
// instance id, and a name that is neither of those (inventory rows are often named
// by their IP or instance id).
func sl1VMIdentityOf(ip, instanceID, name string) sl1VMIdentity {
	var id sl1VMIdentity
	if ip = strings.TrimSpace(ip); net.ParseIP(ip) != nil {
		id.IP = ip
	}
	for _, v := range []string{instanceID, name} {
		if v = strings.TrimSpace(v); sl1EC2InstanceID.MatchString(v) {
			id.InstanceID = v
			break
		}
	}
	if name = strings.TrimSpace(name); name != "" && net.ParseIP(name) == nil && !sl1EC2InstanceID.MatchString(name) {
		id.Name = name
	}
	return id
}

func (id sl1VMIdentity) String() string {
	var parts []string
	if id.IP != "" {
		parts = append(parts, "IP "+id.IP)
	}
	if id.InstanceID != "" {
		parts = append(parts, "instance "+id.InstanceID)
	}
	if id.Name != "" {
		parts = append(parts, "name "+id.Name)
	}
	if len(parts) == 0 {
		return "no IP, instance id or name"
	}
	return strings.Join(parts, ", ")
}

type sl1VMMatchEntry struct {
	device sl1client.Device
	note   string
	at     time.Time
}

var (
	sl1VMMatchMu    sync.Mutex
	sl1VMMatchCache = map[string]sl1VMMatchEntry{}
)

// resolveIdentity finds the one visible SL1 device of a VM, or says why there is
// none. The first identifier that names exactly one device wins:
//   - IP: SL1's filter.ip, in every organization the account may read. One IP on
//     two devices (private ranges reused across customers on a shared SL1) falls
//     through to the next identifier.
//   - AWS instance id: the EC2 component device named "<zone> <name>: <type>: <id>".
//   - Name, compared case-insensitively like SL1 does.
//
// The answer, a miss included, is kept ten minutes per integration and account.
func (s *sl1Session) resolveIdentity(ctx context.Context, id sl1VMIdentity) (sl1client.Device, string, error) {
	key := strings.Join([]string{s.cfg.Key, s.account, id.IP, id.InstanceID, strings.ToLower(id.Name)}, "|")
	now := sl1Now()
	sl1VMMatchMu.Lock()
	e, ok := sl1VMMatchCache[key]
	sl1VMMatchMu.Unlock()
	if ok && now.Sub(e.at) < sl1VMMatchTTL {
		return e.device, e.note, nil
	}

	device, note, err := s.matchIdentity(ctx, id)
	if err != nil {
		return sl1client.Device{}, "", err
	}
	sl1VMMatchMu.Lock()
	sl1VMMatchCache[key] = sl1VMMatchEntry{device: device, note: note, at: now}
	for k, old := range sl1VMMatchCache {
		if now.Sub(old.at) >= sl1VMMatchTTL {
			delete(sl1VMMatchCache, k)
		}
	}
	sl1VMMatchMu.Unlock()
	return device, note, nil
}

func (s *sl1Session) matchIdentity(ctx context.Context, id sl1VMIdentity) (sl1client.Device, string, error) {
	probes := []struct {
		lookup string
		filter sl1client.DeviceFilter
		keep   func(sl1client.Device) bool
	}{
		{"ip=" + id.IP, sl1client.DeviceFilter{IP: id.IP, Limit: 20}, func(d sl1client.Device) bool { return d.IP == id.IP }},
		{"instance=" + id.InstanceID, sl1client.DeviceFilter{NameContains: id.InstanceID, Limit: 20}, func(d sl1client.Device) bool {
			return strings.HasSuffix(d.Name, ": "+id.InstanceID)
		}},
		{"name~" + strings.ToLower(id.Name), sl1client.DeviceFilter{Name: id.Name, Limit: 20}, func(d sl1client.Device) bool { return strings.EqualFold(d.Name, id.Name) }},
	}
	values := []string{id.IP, id.InstanceID, id.Name}
	var ambiguous []string
	for i, p := range probes {
		if values[i] == "" {
			continue
		}
		found := map[string]sl1client.Device{}
		for _, org := range s.orgs() {
			f := p.filter
			f.Org = org
			devices, err := s.cachedDevices(ctx, p.lookup, f)
			if err != nil {
				return sl1client.Device{}, "", err
			}
			for _, d := range devices {
				if p.keep(d) && s.scope.Allows(d.OrgID) {
					found[d.ID] = d
				}
			}
		}
		if len(found) == 1 {
			for _, d := range found {
				return d, "", nil
			}
		}
		if len(found) > 1 {
			ambiguous = append(ambiguous, fmt.Sprintf("%d devices share %s", len(found), values[i]))
		}
	}
	if len(ambiguous) > 0 {
		return sl1client.Device{}, fmt.Sprintf("this VM (%s) matches more than one SL1 device (%s), so none is used", id, strings.Join(ambiguous, "; ")), nil
	}
	return sl1client.Device{}, fmt.Sprintf("no SL1 device in this account's SL1 organizations matches this VM (%s)", id), nil
}

// sl1VMFleetRow is one inventory VM and what SL1 said of it.
type sl1VMFleetRow struct {
	entry  vmInventoryEntry
	device sl1client.Device
	// latest holds each fleet key's newest sample in the window, if any.
	latest map[UtilisationKey]sl1Sample
}

type sl1Sample struct {
	at    int64
	value float64
}

type sl1VMFleet struct {
	rows      []sl1VMFleetRow
	inventory int
	// partial: some VM's lookup or read failed, so this read is not kept for the next caller.
	partial bool
}

type sl1VMFleetCall struct {
	done  chan struct{}
	fleet sl1VMFleet
	err   error
}

var (
	sl1VMFleetMu     sync.Mutex
	sl1VMFleetCache  = map[string]sl1VMFleetCacheEntry{}
	sl1VMFleetFlight = map[string]*sl1VMFleetCall{}
)

type sl1VMFleetCacheEntry struct {
	fleet sl1VMFleet
	at    time.Time
}

// sl1VMFleetFor is the account's fleet read, shared by every caller: the VM list,
// its tabs and the status check ask at once and every minute. One read runs at a
// time per integration and account, on its own deadline so a caller that leaves
// does not cancel it for the others; only a read that worked is kept.
func sl1VMFleetFor(ctx *security.RequestContext, s *sl1Session) (sl1VMFleet, error) {
	key := s.cfg.Key + "|" + s.account
	sl1VMFleetMu.Lock()
	if e, ok := sl1VMFleetCache[key]; ok && sl1Now().Sub(e.at) < sl1VMFleetTTL {
		sl1VMFleetMu.Unlock()
		return e.fleet, nil
	}
	call, running := sl1VMFleetFlight[key]
	if !running {
		call = &sl1VMFleetCall{done: make(chan struct{})}
		sl1VMFleetFlight[key] = call
		go func() {
			runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), sl1VMFleetTimeout)
			defer cancel()
			call.fleet, call.err = s.readVMFleet(security.NewRequestContext(runCtx, ctx.GetSecurityContext(), ctx.GetLogger(), nil, nil))
			sl1VMFleetMu.Lock()
			delete(sl1VMFleetFlight, key)
			if call.err == nil && !call.fleet.partial {
				sl1VMFleetCache[key] = sl1VMFleetCacheEntry{fleet: call.fleet, at: sl1Now()}
			}
			sl1VMFleetMu.Unlock()
			close(call.done)
		}()
	}
	sl1VMFleetMu.Unlock()
	select {
	case <-call.done:
		return call.fleet, call.err
	case <-ctx.GetContext().Done():
		return sl1VMFleet{}, ctx.GetContext().Err()
	}
}

// readVMFleet matches the account's VMs to SL1 devices and reads each one's latest
// CPU and memory percentage: per VM a cached lookup, a cached index and two reads.
func (s *sl1Session) readVMFleet(ctx *security.RequestContext) (sl1VMFleet, error) {
	inventory, err := listVMInventory(ctx, s.account)
	if err != nil {
		return sl1VMFleet{}, fmt.Errorf("could not read this account's VM inventory: %w", err)
	}
	fleet := sl1VMFleet{inventory: len(inventory)}
	if len(inventory) > sl1VMFleetMax {
		inventory = inventory[:sl1VMFleetMax]
	}
	c := ctx.GetContext()
	end := sl1Now()
	f := &sl1UtilFetch{session: s, begin: end.Add(-sl1VMFleetWindow), end: end}
	rows := make([]sl1VMFleetRow, len(inventory))
	errs := make([]error, len(inventory))
	sem := make(chan struct{}, sl1FetchConcurrency)
	var wg sync.WaitGroup
	for i, entry := range inventory {
		wg.Add(1)
		go func(i int, entry vmInventoryEntry) {
			defer wg.Done()
			if !acquireSL1Slot(c, sem) {
				errs[i] = c.Err()
				return
			}
			defer func() { <-sem }()
			rows[i] = sl1VMFleetRow{entry: entry, latest: map[UtilisationKey]sl1Sample{}}
			device, note, err := s.resolveIdentity(c, sl1VMIdentityOf(entry.IP, entry.ResourceID, entry.Name))
			if err != nil || note != "" {
				errs[i] = err
				return
			}
			rows[i].device = device
			for fleetKey, vmKey := range sl1VMFleetKeys {
				points, _, _, err := f.vmPercent(c, device, vmKey)
				if err != nil {
					errs[i] = err
					continue
				}
				if t, v, ok := sl1Latest(points); ok {
					rows[i].latest[fleetKey] = sl1Sample{at: t, value: v}
				}
			}
		}(i, entry)
	}
	wg.Wait()

	var firstErr error
	read := false
	for i, row := range rows {
		if row.device.ID != "" {
			fleet.rows = append(fleet.rows, row)
		}
		if len(row.latest) > 0 {
			read = true
		}
		if errs[i] != nil && firstErr == nil {
			firstErr = errs[i]
		}
	}
	// A VM whose SL1 read worked makes a fleet; none worked and an error is SL1
	// failing, which the status reports as unreachable rather than as no data.
	if !read && firstErr != nil {
		return sl1VMFleet{}, firstErr
	}
	fleet.partial = firstErr != nil
	return fleet, nil
}

func sl1Latest(p sl1Points) (int64, float64, bool) {
	var at int64
	found := false
	for t := range p {
		if !found || t > at {
			at, found = t, true
		}
	}
	return at, p[at], found
}

// sl1VMFleetResults answers the fleet keys from the shared fleet read. A VM is one
// `instance` (its SL1 device id), and the identity keys carry the inventory's id,
// IP and name so the VM list matches it to its row.
func sl1VMFleetResults(ctx *security.RequestContext, s *sl1Session, requested []string) []QueryResult {
	want := map[UtilisationKey]bool{}
	for _, k := range requested {
		want[UtilisationKey(k)] = true
	}
	answers := []UtilisationKey{KeyVMFleetCPUPct, KeyVMFleetMemPct, KeyVMFleetIdentity, KeyVMFleetHostname}
	asked := false
	for _, k := range answers {
		asked = asked || want[k]
	}
	if !asked {
		return nil
	}
	fleet, err := sl1VMFleetFor(ctx, s)
	note := ""
	if err == nil && fleet.inventory > sl1VMFleetMax {
		note = fmt.Sprintf("ScienceLogic SL1 numbers are read for the first %d of this account's %d VMs", sl1VMFleetMax, fleet.inventory)
	}
	var out []QueryResult
	for _, k := range answers {
		if !want[k] {
			continue
		}
		qr := QueryResult{QueryKey: string(k), Payload: []Result{}, Note: note}
		if err != nil {
			if errors.Is(err, context.Canceled) {
				err = fmt.Errorf("the request was cancelled before ScienceLogic SL1 answered")
			}
			msg := err.Error()
			qr.Error, qr.Note = &msg, "Query failed: "+msg
			out = append(out, qr)
			continue
		}
		for _, row := range fleet.rows {
			instance := row.device.ID
			switch k {
			case KeyVMFleetIdentity:
				ip := row.entry.IP
				if ip == "" {
					ip = row.device.IP
				}
				qr.Payload = append(qr.Payload, Result{Metric: map[string]string{"instance": instance, "instance_id": row.entry.ResourceID, "local_ipv4": ip}, Timestamps: []int64{sl1Now().Unix()}, Values: []float64{1}})
			case KeyVMFleetHostname:
				qr.Payload = append(qr.Payload, Result{Metric: map[string]string{"instance": instance, "hostname": row.entry.Name}, Timestamps: []int64{sl1Now().Unix()}, Values: []float64{1}})
			default:
				if sample, ok := row.latest[k]; ok {
					qr.Payload = append(qr.Payload, Result{Metric: map[string]string{"instance": instance, "unit": "%"}, Timestamps: []int64{sample.at}, Values: []float64{sample.value}})
				}
			}
		}
		sort.Slice(qr.Payload, func(i, j int) bool { return qr.Payload[i].Metric["instance"] < qr.Payload[j].Metric["instance"] })
		out = append(out, qr)
	}
	return out
}

// sl1VMStatus is CheckVMMetricsStatus for an account whose metrics provider is SL1:
// connected when at least one of its VMs has an SL1 sample in the last 15 minutes.
func sl1VMStatus(ctx *security.RequestContext, accountID string, status VMMetricsStatus) VMMetricsStatus {
	s, err := openSL1Session(ctx, accountID)
	if err != nil {
		status.State, status.Error = VMMetricsCheckFailed, err.Error()
		return status
	}
	s.authBreaksOnly = true
	fleet, err := sl1VMFleetFor(ctx, s)
	if err != nil {
		status.State, status.Error = VMMetricsUnreachable, err.Error()
		return status
	}
	status.Scope = VMScopeAccount
	status.Inventory = fleet.inventory
	for _, row := range fleet.rows {
		if len(row.latest) > 0 {
			status.Reporting = append(status.Reporting, VMReportingAgent{Instance: row.device.ID, Hostname: row.device.Name})
		}
	}
	status.State = VMMetricsNoData
	if len(status.Reporting) > 0 {
		status.State = VMMetricsConnected
	}
	return status
}

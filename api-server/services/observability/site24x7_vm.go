package observability

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"nudgebee/services/integrations/site24x7client"
	"nudgebee/services/security"
)

// Site24x7 behind Nudgebee's VM pages (spec PR 3).
//
// A VM is matched to its Site24x7 server monitor by IP, then hostname, then name
// (s247MatchMonitor). Site24x7 reports CPU and memory as percentages with no core
// count or byte total under a name, so it answers the percent keys
// (cpu_usage_percent, memory_usage_percent and their fleet forms) and leaves the
// cores, bytes and disk keys with a note, as ScienceLogic SL1 does.

const (
	// s247Fresh is how recent a monitor's last poll must be to count as reporting,
	// as SL1's "a sample in the last 15 minutes".
	s247Fresh = 15 * time.Minute
	// s247InstantWindow is how far back an instant read looks for the newest sample.
	s247InstantWindow = 15 * time.Minute
	// s247RawWindow is the longest window read at raw resolution.
	s247RawWindow = 24 * time.Hour
	// s247KeptWindow is the longest window read at all: Site24x7 keeps raw polls 30
	// days and this reads hourly buckets back as far.
	s247KeptWindow = 30 * 24 * time.Hour
)

// s247VMKeys are the VM keys Site24x7 answers, and the attribute each reads.
var s247VMKeys = map[UtilisationKey]string{
	KeyCPUUsagePercent:    "CPUUSEDPERCENT",
	KeyMemoryUsagePercent: "MEMUSEDPERCENT",
}

const (
	s247VMNoCores  = "Site24x7 reports this VM's CPU as a percentage, with no core count"
	s247VMNoBytes  = "Site24x7 reports this VM's memory as a percentage, with no total"
	s247VMNoDisk   = "Site24x7 reports disk as a percentage only, so disk space and disk I/O in bytes are not shown"
	s247VMNoAgents = "Site24x7 has no per-service data for a VM"
	s247NotK8s     = "Site24x7 monitors servers, not Kubernetes workloads"
)

// s247VMRefusals say why a VM key Site24x7 does not answer is empty.
var s247VMRefusals = map[UtilisationKey]string{
	KeyCPUUsage:             s247VMNoCores,
	KeyCPUUsageLine:         s247VMNoCores,
	KeyCPUTotal:             s247VMNoCores,
	KeyMemoryUsage:          s247VMNoBytes,
	KeyMemoryUsageLine:      s247VMNoBytes,
	KeyMemTotal:             s247VMNoBytes,
	KeyDiskReadBytes:        s247VMNoDisk,
	KeyDiskWriteBytes:       s247VMNoDisk,
	KeyDiskUsed:             s247VMNoDisk,
	KeyDiskTotal:            s247VMNoDisk,
	KeyVMServiceCPUUsage:    s247VMNoAgents,
	KeyVMServiceMemoryUsage: s247VMNoAgents,
	KeyVMServiceDiskUsed:    s247VMNoAgents,
	KeyVMServiceGit:         s247VMNoAgents,
	KeyVMFleetCPUUsed:       s247VMNoCores,
	KeyVMFleetCPUCores:      s247VMNoCores,
	KeyVMFleetMemUsed:       s247VMNoBytes,
	KeyVMFleetMemTotal:      s247VMNoBytes,
}

// s247Inventory reads the account's VMs. A seam over listVMInventory.
var s247Inventory = func(ctx *security.RequestContext, accountID string) ([]vmInventoryEntry, error) {
	return listVMInventory(ctx, accountID)
}

// fetchS247Utilisation answers a utilisation request for an account whose metrics
// provider is Site24x7: the vm and vm_fleet kinds, and a note for any other.
func fetchS247Utilisation(ctx *security.RequestContext, req GetUtilisationTrendRequest, meta RequestMetadata, instant bool) OutputMetricQuery {
	if meta.Kind != "vm" && meta.Kind != "vm_fleet" {
		return vmNotFoundResult(meta.RequestedMetrics, s247NotK8s)
	}
	var results []QueryResult
	s, err := openS247Session(ctx, req.AccountId)
	if err != nil {
		results = s247ErrorResults(meta.RequestedMetrics, err)
	} else if meta.Kind == "vm_fleet" {
		results = s.fleetResults(ctx, meta.RequestedMetrics)
	} else {
		results = s.vmResults(ctx.GetContext(), req, meta, instant)
	}
	for _, k := range meta.RequestedMetrics {
		if note, ok := s247VMRefusals[UtilisationKey(k)]; ok && !sl1HasResult(results, k) {
			results = append(results, QueryResult{QueryKey: k, Payload: []Result{}, Note: note})
		}
	}
	return OutputMetricQuery{Results: results}
}

// s247ErrorResults fails every key Site24x7 would answer with err.
func s247ErrorResults(keys []string, err error) []QueryResult {
	msg := err.Error()
	var out []QueryResult
	for _, k := range keys {
		if _, ok := s247VMRefusals[UtilisationKey(k)]; ok {
			continue
		}
		out = append(out, QueryResult{QueryKey: k, Payload: []Result{}, Error: &msg, Note: "Query failed: " + msg})
	}
	return out
}

// s247Unit picks the resolution for a window and cuts a window past what is kept.
func s247Unit(begin, end time.Time) (time.Time, int, string) {
	note := ""
	if end.Sub(begin) > s247KeptWindow {
		begin, note = end.Add(-s247KeptWindow), "Site24x7 keeps 30 days, so the window was cut to the last 30 days"
	}
	if end.Sub(begin) > s247RawWindow {
		return begin, site24x7client.UnitHourly, note
	}
	return begin, site24x7client.UnitRaw, note
}

// s247Result turns points into a series, timestamps in seconds.
func s247Result(labels map[string]string, points []site24x7client.Point) Result {
	ts := make([]int64, len(points))
	vals := make([]float64, len(points))
	for i, p := range points {
		ts[i], vals[i] = p.At.Unix(), p.Value
	}
	return Result{Metric: labels, Timestamps: ts, Values: vals}
}

// vmResults answers one VM's percent keys over the request's window.
func (s *s247Session) vmResults(ctx context.Context, req GetUtilisationTrendRequest, meta RequestMetadata, instant bool) []QueryResult {
	var keys []UtilisationKey
	for _, k := range meta.RequestedMetrics {
		if _, ok := s247VMKeys[UtilisationKey(k)]; ok {
			keys = append(keys, UtilisationKey(k))
		}
	}
	if len(keys) == 0 {
		return nil
	}
	sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
	monitors, err := s.monitors(ctx)
	if err != nil {
		return s247ErrorResults(s247KeyStrings(keys), err)
	}
	match := s247MatchMonitor(monitors, s247Identity{IP: meta.VMIP, Hostname: meta.VMHostname})
	if !match.Found {
		out := make([]QueryResult, 0, len(keys))
		for _, k := range keys {
			out = append(out, QueryResult{QueryKey: string(k), Payload: []Result{}, Note: match.Reason})
		}
		return out
	}

	begin, end := orionWindow(req.StartTime, req.EndTime)
	if meta.Aggregate.Name != "" {
		instant = false
	}
	if instant {
		begin = end.Add(-s247InstantWindow)
	}
	begin, unit, clipNote := s247Unit(begin, end)
	out := make([]QueryResult, 0, len(keys))
	for _, k := range keys {
		attr, _ := site24x7client.AttributeFor(s247VMKeys[k])
		qr := QueryResult{QueryKey: string(k), Payload: []Result{}, Note: clipNote,
			Query: fmt.Sprintf(`%s{monitor_id=%q}`, attr.Name, match.Monitor.ID)}
		points, err := s.series(ctx, match.Monitor.ID, attr, begin, end, unit)
		switch {
		case err != nil:
			msg := err.Error()
			qr.Error, qr.Note = &msg, "Query failed: "+msg
		case len(points) > 0:
			series := s247Result(map[string]string{"unit": attr.Unit}, points)
			if instant {
				lastSampleOnly(&series)
			}
			qr.Payload = []Result{series}
		default:
			qr.Note = fmt.Sprintf("Site24x7 has no %s samples for %s in this window", attr.Title, match.Monitor.Name)
		}
		out = append(out, qr)
	}
	orionCollapseOverTime(out, meta)
	return out
}

func s247KeyStrings(keys []UtilisationKey) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		out[i] = string(k)
	}
	return out
}

// s247Reporting is whether a monitor's newest poll is a sample: recent, and with a
// CPU or memory value. Site24x7 keeps polling a down server and moving
// last_polled_time on, with every value "-" (seen on the trial: an agent stopped
// for 19 minutes still had a poll time a minute old), so the time alone is not
// a sample.
func s247Reporting(st site24x7client.ServerStatus, now time.Time) bool {
	return !st.LastPolled.IsZero() && now.Sub(st.LastPolled) <= s247Fresh && (st.CPU != nil || st.Memory != nil)
}

// s247FleetRow is one of the account's VMs matched to a server monitor.
type s247FleetRow struct {
	entry   vmInventoryEntry
	monitor site24x7client.Monitor
	status  site24x7client.ServerStatus
	polled  bool // a sample within s247Fresh (s247Reporting)
}

// fleet matches the account's VMs to monitors and their newest polls: one cached
// /monitors and one cached /current_status call, however many VMs.
func (s *s247Session) fleet(ctx *security.RequestContext) ([]s247FleetRow, int, error) {
	inventory, err := s247Inventory(ctx, s.accountID)
	if err != nil {
		return nil, 0, fmt.Errorf("could not read this account's VM inventory: %w", err)
	}
	c := ctx.GetContext()
	monitors, err := s.monitors(c)
	if err != nil {
		return nil, len(inventory), err
	}
	statuses, err := s.statuses(c)
	if err != nil {
		return nil, len(inventory), err
	}
	byID := make(map[string]site24x7client.ServerStatus, len(statuses))
	for _, st := range statuses {
		byID[st.MonitorID] = st
	}
	now := s247Now()
	var rows []s247FleetRow
	for _, entry := range inventory {
		m := s247MatchMonitor(monitors, s247Identity{IP: entry.IP, Name: entry.Name})
		if !m.Found {
			continue
		}
		st := byID[m.Monitor.ID]
		rows = append(rows, s247FleetRow{entry: entry, monitor: m.Monitor, status: st,
			polled: s247Reporting(st, now)})
	}
	return rows, len(inventory), nil
}

// fleetResults answers the fleet keys: each matched VM's newest CPU and memory
// percentages, and the identity rows the VM list joins them by.
func (s *s247Session) fleetResults(ctx *security.RequestContext, requested []string) []QueryResult {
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
	rows, _, err := s.fleet(ctx)
	var out []QueryResult
	for _, k := range answers {
		if !want[k] {
			continue
		}
		qr := QueryResult{QueryKey: string(k), Payload: []Result{}}
		if err != nil {
			if errors.Is(err, context.Canceled) {
				err = errors.New("the request was cancelled before Site24x7 answered")
			}
			msg := err.Error()
			qr.Error, qr.Note = &msg, "Query failed: "+msg
			out = append(out, qr)
			continue
		}
		for _, row := range rows {
			instance := row.monitor.ID
			switch k {
			case KeyVMFleetIdentity:
				ip := row.entry.IP
				if ip == "" {
					ip = row.monitor.IP
				}
				qr.Payload = append(qr.Payload, Result{Metric: map[string]string{"instance": instance, "instance_id": row.entry.ResourceID, "local_ipv4": ip}, Timestamps: []int64{s247Now().Unix()}, Values: []float64{1}})
			case KeyVMFleetHostname:
				qr.Payload = append(qr.Payload, Result{Metric: map[string]string{"instance": instance, "hostname": row.entry.Name}, Timestamps: []int64{s247Now().Unix()}, Values: []float64{1}})
			default:
				v := row.status.CPU
				if k == KeyVMFleetMemPct {
					v = row.status.Memory
				}
				// A stale poll is not this VM's load now.
				if v != nil && row.polled {
					qr.Payload = append(qr.Payload, Result{Metric: map[string]string{"instance": instance, "unit": "%"}, Timestamps: []int64{row.status.LastPolled.Unix()}, Values: []float64{*v}})
				}
			}
		}
		sort.Slice(qr.Payload, func(i, j int) bool { return qr.Payload[i].Metric["instance"] < qr.Payload[j].Metric["instance"] })
		out = append(out, qr)
	}
	return out
}

// s247VMStatus is CheckVMMetricsStatus for an account whose metrics provider is
// Site24x7: connected when at least one of its VMs' monitors polled in the last 15
// minutes. It never sends Site24x7 the node-agent PromQL.
func s247VMStatus(ctx *security.RequestContext, accountID string, status VMMetricsStatus) VMMetricsStatus {
	s, err := openS247Session(ctx, accountID)
	if err != nil {
		status.State, status.Error = VMMetricsCheckFailed, err.Error()
		return status
	}
	rows, inventory, err := s.fleet(ctx)
	status.Inventory = inventory
	if err != nil {
		status.State, status.Error = VMMetricsUnreachable, err.Error()
		return status
	}
	status.Scope = VMScopeAccount
	for _, row := range rows {
		if row.polled {
			status.Reporting = append(status.Reporting, VMReportingAgent{Instance: row.monitor.ID, Hostname: row.monitor.Name})
		}
	}
	status.State = VMMetricsNoData
	if len(status.Reporting) > 0 {
		status.State = VMMetricsConnected
	}
	return status
}

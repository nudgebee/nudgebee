package observability

import (
	"context"
	"fmt"
	"math"
	"net/netip"
	"strings"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// The metrics card for an alert on a self-hosted VM: the host's CPU, memory and
// disk from the account's default metrics provider (Orion, or a Prometheus-
// compatible store holding node-agent / node_exporter series), over the hour
// before the alert until it ended.
//
// It is a branch of the "metrics" action rather than an action of its own, so the
// card renders through the same component as a workload's. On a VM account it
// replaces the workload path entirely: a VM account has no workloads, and the
// namespace an email alert carries (the mailbox's client label) only sent a
// deployment query the provider could never answer.
//
// Values are shown as percent of the host's capacity. The utilisation keys are
// cores and bytes (one unit per key), and the card prints numbers without a unit,
// so "memory 13% -> 55%" would otherwise read as two nine-digit byte counts.

const (
	vmMetricsTitle   = "Host metrics"
	vmMetricsTimeout = 20 * time.Second
)

// vmMetricsSeries pairs each card line with the keys it is computed from.
var vmMetricsSeries = []struct{ label, usage, total string }{
	{"CPU used (%)", string(KeyCPUUsage), string(KeyCPUTotal)},
	{"Memory used (%)", string(KeyMemoryUsage), string(KeyMemTotal)},
	{"Disk used (%)", string(KeyDiskUsed), string(KeyDiskTotal)},
}

func vmMetricsKeys() []string {
	keys := make([]string, 0, 2*len(vmMetricsSeries))
	for _, s := range vmMetricsSeries {
		keys = append(keys, s.usage, s.total)
	}
	return keys
}

// The lookups the VM branch makes outside this package's pure code, as variables
// so tests can replace them.
var (
	vmMetricsIsVMAccount = func(tenantID, accountID string) bool { return vmAccountTypes.isVM(tenantID, accountID) }
	vmMetricsProvider    = func(ctx *security.RequestContext, accountID string) (string, error) {
		provider, _, err := GetLogsMetricsTracesProvider(ctx, accountID, "", "metrics", "")
		return provider, err
	}
	vmMetricsResource = lookupVMMetricsResource
	vmMetricsFetch    = FetchMetricUtilisation
)

// onVMAccount reports whether the event belongs to a VM account, whose metrics
// card is the host's, never a workload's.
func onVMAccount(ctx playbooks.PlaybookActionContext) bool {
	tenantID, accountID := ctx.GetTenantId(), ctx.GetAccountId()
	return tenantID != "" && accountID != "" && vmMetricsIsVMAccount(tenantID, accountID)
}

// vmMetricsHost is the host an event on a VM account is about, or "" when the
// event is not about a host. A switch, a website check or an outside API alerting
// on the same account is not a VM, and is never looked up as one.
func vmMetricsHost(ev playbooks.PlaybookEvent) string {
	if !isHostSubjectType(ev.SubjectType) {
		return ""
	}
	if name := strings.TrimSpace(ev.SubjectName); name != "" {
		return name
	}
	return strings.TrimSpace(ev.Labels["instance"])
}

// canAutoExecuteForVM is CanAutoExecute for an event on a VM account: a host
// event the account's provider can answer VM queries for.
func canAutoExecuteForVM(ctx playbooks.PlaybookActionContext) bool {
	ev := ctx.GetEvent()
	if vmMetricsHost(ev) == "" && (!isHostSubjectType(ev.SubjectType) || ev.CloudResourceId == "") {
		return false
	}
	requestCtx := security.NewRequestContextForTenantAdmin(ctx.GetTenantId(), ctx.GetLogger(), nil, nil)
	provider, err := vmMetricsProvider(requestCtx, ctx.GetAccountId())
	return err == nil && vmHostCardSupported(provider)
}

func isHostSubjectType(subjectType string) bool {
	switch strings.ToLower(subjectType) {
	case "host", "vm":
		return true
	}
	return false
}

// vmMetricsIdentity is what selects the VM in FetchMetricUtilisation: any one of
// the three is enough, and the provider tries the IP first.
type vmMetricsIdentity struct {
	Hostname   string
	IP         string
	InstanceID string
}

// lookupVMMetricsResource reads the identity of the inventory row the event is
// linked to. Hand-declared VMs have no row; their alerts name the host only.
func lookupVMMetricsResource(tenantID, accountID, resourceID string) (vmMetricsIdentity, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return vmMetricsIdentity{}, err
	}
	var row struct {
		ResourceID string `db:"resourse_id"`
		Name       string `db:"name"`
		PrivateIP  string `db:"private_ip"`
		PublicIP   string `db:"public_ip"`
	}
	err = dbms.Db.Get(&row, `SELECT COALESCE(resourse_id, '') AS resourse_id, COALESCE(name, '') AS name,
		COALESCE(meta->>'PrivateIpAddress', '') AS private_ip, COALESCE(meta->>'PublicIpAddress', '') AS public_ip
		FROM cloud_resourses WHERE id = $1 AND account = $2 AND tenant = $3 AND is_active`, resourceID, accountID, tenantID)
	if err != nil {
		return vmMetricsIdentity{}, err
	}
	id := vmMetricsIdentity{Hostname: row.Name, IP: firstIP(row.PrivateIP, row.PublicIP)}
	// The VM page's rule (app/src/api1/vm/index.ts): a "vm-" id is the inventory's
	// own key for a swept host, not a cloud instance id.
	if !strings.HasPrefix(row.ResourceID, "vm-") {
		id.InstanceID = row.ResourceID
	}
	return id, nil
}

func firstIP(candidates ...string) string {
	for _, c := range candidates {
		if addr, err := netip.ParseAddr(strings.TrimSpace(c)); err == nil {
			return addr.String()
		}
	}
	return ""
}

// vmMetricsRequestFor builds the utilisation request for the event's host. The
// alert's own IP label (an Orion alert carries the node's polled address) comes
// before the inventory row's, because it is the address the tool knows the host by.
func vmMetricsRequestFor(ev playbooks.PlaybookEvent, row vmMetricsIdentity) map[string]any {
	id := vmMetricsIdentity{
		Hostname:   vmMetricsHost(ev),
		IP:         firstIP(ev.Labels["ip"], row.IP),
		InstanceID: row.InstanceID,
	}
	if id.Hostname == "" {
		id.Hostname = row.Hostname
	}
	request := map[string]any{"kind": "vm", "metrics": vmMetricsKeys()}
	if id.Hostname != "" {
		request["vm_hostname"] = id.Hostname
	}
	if id.IP != "" {
		request["vm_ip"] = id.IP
	}
	if id.InstanceID != "" {
		request["vm_instance_id"] = id.InstanceID
	}
	return request
}

// autoExecuteByVM is AutoExecute for an event on a VM account. It returns no card,
// and logs why, when the host is not one the provider knows or it has no samples.
func (a *observabilityMetricsAction) autoExecuteByVM(ctx playbooks.PlaybookActionContext) (playbooks.PlaybookActionResponse, error) {
	ev := ctx.GetEvent()
	logger := ctx.GetLogger()
	tenantID, accountID := ctx.GetTenantId(), ctx.GetAccountId()

	requestCtx := security.NewRequestContextForTenantAdmin(tenantID, logger, nil, nil)
	provider, err := vmMetricsProvider(requestCtx, accountID)
	if err != nil {
		logger.Info("metrics action: no host metrics, provider unknown", "error", err)
		return nil, nil
	}
	if !vmHostCardSupported(provider) {
		logger.Info("metrics action: no host metrics card for this provider", "provider", provider)
		return nil, nil
	}

	var row vmMetricsIdentity
	if ev.CloudResourceId != "" {
		if row, err = vmMetricsResource(tenantID, accountID, ev.CloudResourceId); err != nil {
			logger.Info("metrics action: VM inventory row not read, using the alert's host name",
				"cloud_resource_id", ev.CloudResourceId, "error", err)
		}
	}
	request := vmMetricsRequestFor(ev, row)
	if request["vm_hostname"] == nil && request["vm_ip"] == nil && request["vm_instance_id"] == nil {
		return nil, nil
	}

	// The provider is a server the customer runs, reached over their network: one
	// that is down or half-started must cost this card, not the event's enrichment.
	timeout := vmMetricsTimeout
	if !ev.Deadline.IsZero() {
		if left := time.Until(ev.Deadline) - 2*time.Second; left < timeout {
			timeout = left
		}
	}
	if timeout <= 0 {
		logger.Info("metrics action: no host metrics, the enrichment time budget ran out")
		return nil, nil
	}
	runCtx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	fetchCtx := security.NewRequestContext(runCtx, security.NewSecurityContextForTenantAdmin(tenantID), logger, nil, nil)

	startTime, endTime := workloadMetricTimeRange(ev)
	output, err := fetchVMMetricsBounded(runCtx, fetchCtx, GetUtilisationTrendRequest{
		AccountId: accountID,
		StartTime: startTime,
		EndTime:   endTime,
		Request:   request,
	})
	if err != nil {
		logger.Info("metrics action: host metrics query failed", "provider", provider, "error", err)
		return nil, nil
	}

	card := buildVMMetricsCard(output, provider, request,
		time.UnixMilli(startTime), time.UnixMilli(endTime))
	if card == nil {
		logSkippedMetricsEvidence(logger, provider, output)
		for _, r := range output.Results {
			if r.Note != "" {
				logger.Info("metrics action: host not resolved", "provider", provider, "reason", r.Note)
				break
			}
		}
	}
	return card, nil
}

// fetchVMMetricsBounded stops waiting for the provider when runCtx ends. Orion
// reads the context, but the Prometheus-family paths go through the relay, which
// uses its own timeouts (up to 120s), so the bound is enforced here; a fetch left
// behind finishes on the relay's timeout and its result is dropped.
func fetchVMMetricsBounded(runCtx context.Context, fetchCtx *security.RequestContext, req GetUtilisationTrendRequest) (OutputMetricQuery, error) {
	type fetched struct {
		out OutputMetricQuery
		err error
	}
	done := make(chan fetched, 1)
	fetch := vmMetricsFetch // read once here: a fetch left behind must not read the variable later
	go func() {
		defer func() {
			if r := recover(); r != nil {
				done <- fetched{err: fmt.Errorf("host metrics query panicked: %v", r)}
			}
		}()
		out, err := fetch(fetchCtx, req)
		done <- fetched{out: out, err: err}
	}()
	select {
	case f := <-done:
		return f.out, f.err
	case <-runCtx.Done():
		return OutputMetricQuery{}, fmt.Errorf("host metrics query did not answer in time: %w", runCtx.Err())
	}
}

// buildVMMetricsCard turns the usage and capacity keys into percent lines, one
// chart each, or returns nil when no line has a sample.
func buildVMMetricsCard(output OutputMetricQuery, provider string, request map[string]any, begin, end time.Time) playbooks.PlaybookActionResponse {
	byKey := make(map[string]QueryResult, len(output.Results))
	for _, r := range output.Results {
		byKey[r.QueryKey] = r
	}
	host, _ := request["vm_hostname"].(string)
	if host == "" {
		host, _ = request["vm_ip"].(string)
	}

	results := make([]QueryResult, 0, len(vmMetricsSeries))
	insights := []playbooks.PlaybookActionResponseInsight{}
	for _, s := range vmMetricsSeries {
		line, ok := percentSeries(byKey[s.usage], byKey[s.total])
		if !ok {
			continue
		}
		line.Metric = map[string]string{"host": host}
		results = append(results, QueryResult{QueryKey: s.label, Payload: []Result{line}, Query: byKey[s.usage].Query})
		if msg := vmMetricsInsight(strings.TrimSuffix(s.label, " (%)"), line); msg != "" {
			insights = append(insights, playbooks.PlaybookActionResponseInsight{Message: msg, Severity: "Info"})
		}
	}
	if len(results) == 0 {
		return nil
	}

	metadata := map[string]any{
		"query-result-version": "1.0",
		"query": map[string]any{
			"provider": provider,
			"request":  request,
			"start":    begin.UTC().Format(time.RFC3339),
			"end":      end.UTC().Format(time.RFC3339),
		},
	}
	resp := playbooks.NewPlaybookActionResponseJson(map[string]any{"data": OutputMetricQuery{Results: results}}, map[string]any{
		"title":              vmMetricsTitle,
		"actual_action_name": "metrics",
	}, insights, metadata)
	resp.Labels = map[string]any{"host": host}
	return resp
}

// percentSeries divides the usage series by the capacity at the same timestamp, or
// by the latest capacity when the two are sampled apart (a PromQL store returns
// them as separate queries). A sample with no usable capacity is a gap (NaN).
func percentSeries(usage, total QueryResult) (Result, bool) {
	u := seriesWithData(usage)
	t := seriesWithData(total)
	if u == nil || t == nil {
		return Result{}, false
	}
	capacityAt := make(map[int64]float64, len(t.Timestamps))
	latest := math.NaN()
	for i, ts := range t.Timestamps {
		if i < len(t.Values) && isUsable(t.Values[i]) && t.Values[i] > 0 {
			capacityAt[ts] = t.Values[i]
			latest = t.Values[i]
		}
	}
	out := Result{Timestamps: make([]int64, 0, len(u.Timestamps)), Values: make([]float64, 0, len(u.Timestamps))}
	hasSample := false
	for i, ts := range u.Timestamps {
		if i >= len(u.Values) {
			break
		}
		capacity, ok := capacityAt[ts]
		if !ok {
			capacity = latest
		}
		v := math.NaN()
		if isUsable(u.Values[i]) && isUsable(capacity) && capacity > 0 {
			v = math.Round(u.Values[i]/capacity*1000) / 10
			hasSample = true
		}
		out.Timestamps = append(out.Timestamps, ts)
		out.Values = append(out.Values, v)
	}
	return out, hasSample
}

func seriesWithData(r QueryResult) *Result {
	return firstSeriesWithData(OutputMetricQuery{Results: []QueryResult{r}})
}

func isUsable(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }

// vmMetricsInsight is the card's one-line summary of a series: where it started
// in the window and its peak, e.g. "Memory used: 13.4% at Nov 18, 2026 13:47:00 UTC,
// peak 55.2% at Nov 18, 2026 14:45:00 UTC".
func vmMetricsInsight(name string, line Result) string {
	first, peak := -1, -1
	for i, v := range line.Values {
		if !isUsable(v) {
			continue
		}
		if first < 0 {
			first = i
		}
		if peak < 0 || v > line.Values[peak] {
			peak = i
		}
	}
	if first < 0 {
		return ""
	}
	at := func(i int) string { return common.PresentationTime(time.Unix(line.Timestamps[i], 0)) }
	return fmt.Sprintf("%s: %.1f%% at %s, peak %.1f%% at %s",
		name, line.Values[first], at(first), line.Values[peak], at(peak))
}

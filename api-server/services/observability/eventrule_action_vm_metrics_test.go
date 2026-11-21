package observability

import (
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"strings"
	"testing"
	"time"

	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/security"
)

// stubVMMetrics replaces the branch's lookups for one test and restores them after.
func stubVMMetrics(t *testing.T, isVM bool, provider string, fetch func(*security.RequestContext, GetUtilisationTrendRequest) (OutputMetricQuery, error)) {
	t.Helper()
	isVMAccount, providerOf, resource, fetchFn := vmMetricsIsVMAccount, vmMetricsProvider, vmMetricsResource, vmMetricsFetch
	t.Cleanup(func() {
		vmMetricsIsVMAccount, vmMetricsProvider, vmMetricsResource, vmMetricsFetch = isVMAccount, providerOf, resource, fetchFn
	})
	vmMetricsIsVMAccount = func(string, string) bool { return isVM }
	vmMetricsProvider = func(*security.RequestContext, string) (string, error) { return provider, nil }
	vmMetricsResource = func(string, string, string) (vmMetricsIdentity, error) {
		return vmMetricsIdentity{}, errors.New("no inventory row in this test")
	}
	if fetch != nil {
		vmMetricsFetch = fetch
	}
}

func hostEvent(name string, labels map[string]string) playbooks.PlaybookEvent {
	start := time.Date(2026, 11, 12, 14, 47, 12, 0, time.UTC)
	return playbooks.PlaybookEvent{SubjectType: "host", SubjectName: name, SubjectNamespace: "client-label",
		Labels: labels, StartedAt: &start}
}

func series(key string, ts []int64, values ...float64) QueryResult {
	return QueryResult{QueryKey: key, Query: "q-" + key, Payload: []Result{{Metric: map[string]string{}, Timestamps: ts, Values: values}}}
}

// What Orion returns for the memory alert we reproduce on the test bed: usage and
// capacity on the same timestamps (cores and bytes), the disk as summed volumes.
func orionLikeOutput() OutputMetricQuery {
	ts := []int64{1794494000, 1794494600, 1794495200}
	return OutputMetricQuery{Results: []QueryResult{
		series("cpu_usage", ts, 0.02, 0.98, 0.04),
		series("cpu_total", ts, 2, 2, 2),
		series("memory_usage", ts, 543899648, 2239758336, 545000000),
		series("mem_total", ts, 4048871424, 4048871424, 4048871424),
		series("disk_used", ts, 3.1e9, 3.1e9, 3.1e9),
		series("disk_total", ts, 31e9, 31e9, 31e9),
	}}
}

// cardLine is one chart of the card as the page receives it (null samples are gaps).
type cardLine struct {
	QueryKey string `json:"query_key"`
	Payload  []struct {
		Metric map[string]string `json:"metric"`
		Values []*float64        `json:"values"`
	} `json:"payload"`
}

func cardLines(t *testing.T, card playbooks.PlaybookActionResponse) []cardLine {
	t.Helper()
	var body struct {
		Data struct {
			Results []cardLine `json:"results"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(card.GetData().(string)), &body); err != nil {
		t.Fatalf("card data does not decode: %v", err)
	}
	return body.Data.Results
}

func (l cardLine) values() []float64 {
	out := make([]float64, 0, len(l.Payload[0].Values))
	for _, v := range l.Payload[0].Values {
		if v == nil {
			out = append(out, math.NaN())
		} else {
			out = append(out, *v)
		}
	}
	return out
}

func TestVMMetricsCard_PercentOfCapacity(t *testing.T) {
	card := buildVMMetricsCard(orionLikeOutput(), "orion", map[string]any{"vm_hostname": "PRD-WEB-PORTAL01"}, time.Unix(1794490000, 0), time.Unix(1794496000, 0))
	if card == nil {
		t.Fatal("no card for a host with samples")
	}
	if got := card.GetAdditionalInfo()["actual_action_name"]; got != "metrics" {
		t.Errorf("actual_action_name = %v, want metrics (the metrics card renders it)", got)
	}
	lines := cardLines(t, card)
	want := map[string][]float64{
		"CPU used (%)":    {1, 49, 2},
		"Memory used (%)": {13.4, 55.3, 13.5},
		"Disk used (%)":   {10, 10, 10},
	}
	if len(lines) != len(want) {
		t.Fatalf("got %d lines, want %d", len(lines), len(want))
	}
	for _, r := range lines {
		w, ok := want[r.QueryKey]
		if !ok {
			t.Fatalf("unexpected line %q", r.QueryKey)
		}
		if got := r.values(); len(got) != len(w) || got[0] != w[0] || got[1] != w[1] || got[2] != w[2] {
			t.Errorf("%s = %v, want %v", r.QueryKey, got, w)
		}
		if r.Payload[0].Metric["host"] != "PRD-WEB-PORTAL01" {
			t.Errorf("%s labels = %v, want the host", r.QueryKey, r.Payload[0].Metric)
		}
	}
	var memory string
	for _, in := range card.GetInsights() {
		if strings.HasPrefix(in.Message, "Memory used:") {
			memory = in.Message
		}
	}
	if want := "Memory used: 13.4% at Nov 12, 2026 14:33:20 UTC, peak 55.3% at Nov 12, 2026 14:43:20 UTC"; memory != want {
		t.Errorf("memory insight = %q, want %q (the start and the peak)", memory, want)
	}
}

// A PromQL store answers the capacity as its own query, sampled apart from the
// usage: the latest capacity is used. No capacity at all leaves the line out.
func TestVMMetricsCard_CapacitySampledApart(t *testing.T) {
	out := OutputMetricQuery{Results: []QueryResult{
		series("memory_usage", []int64{100, 200}, 1e9, 2e9),
		series("mem_total", []int64{150}, 4e9),
		series("cpu_usage", []int64{100}, 1),
		{QueryKey: "cpu_total", Payload: []Result{}},
	}}
	card := buildVMMetricsCard(out, "prometheus", map[string]any{"vm_ip": "10.0.0.4"}, time.Unix(0, 0), time.Unix(300, 0))
	if card == nil {
		t.Fatal("no card")
	}
	lines := cardLines(t, card)
	if len(lines) != 1 || lines[0].QueryKey != "Memory used (%)" {
		t.Fatalf("lines = %+v, want memory only (CPU has no capacity)", lines)
	}
	if got := lines[0].values(); got[0] != 25 || got[1] != 50 {
		t.Errorf("memory = %v, want [25 50]", got)
	}
	if lines[0].Payload[0].Metric["host"] != "10.0.0.4" {
		t.Errorf("a host known only by IP is labelled by it, got %v", lines[0].Payload[0].Metric)
	}
}

func TestVMMetricsCard_NoSamplesNoCard(t *testing.T) {
	notFound := vmNotFoundResult(vmMetricsKeys(), "no Orion node matching host PRD-X")
	if card := buildVMMetricsCard(notFound, "orion", map[string]any{"vm_hostname": "PRD-X"}, time.Unix(0, 0), time.Unix(1, 0)); card != nil {
		t.Error("a host the provider does not know must give no card")
	}
	gaps := OutputMetricQuery{Results: []QueryResult{
		series("memory_usage", []int64{1}, math.NaN()), series("mem_total", []int64{1}, 4e9),
	}}
	if card := buildVMMetricsCard(gaps, "orion", map[string]any{"vm_hostname": "h"}, time.Unix(0, 0), time.Unix(1, 0)); card != nil {
		t.Error("only gaps must give no card")
	}
}

// Only a host is looked up: a switch or a website check alerting on the same VM
// account is not, and never falls back to a workload query either.
func TestVMMetrics_CanAutoExecute(t *testing.T) {
	stubVMMetrics(t, true, "orion", nil)
	ctx := func(ev playbooks.PlaybookEvent) playbooks.PlaybookActionContext {
		return playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), ev)
	}
	a := &observabilityMetricsAction{}

	if !a.CanAutoExecute(ctx(hostEvent("PRD-WEB-PORTAL01", nil))) {
		t.Error("a host alert on a VM account with Orion must run")
	}
	vmType := hostEvent("PRD-WEB-PORTAL01", nil)
	vmType.SubjectType = "vm"
	if !a.CanAutoExecute(ctx(vmType)) {
		t.Error("subject type vm must run")
	}
	byLabel := hostEvent("", map[string]string{"instance": "PRD-WEB-PORTAL01"})
	if !a.CanAutoExecute(ctx(byLabel)) {
		t.Error("a host named only by the instance label must run")
	}
	byRow := hostEvent("", nil)
	byRow.CloudResourceId = "row-1"
	if !a.CanAutoExecute(ctx(byRow)) {
		t.Error("a host event linked to an inventory row must run")
	}
	website := hostEvent("customer-portal", nil)
	website.SubjectType = "website"
	if a.CanAutoExecute(ctx(website)) {
		t.Error("a non-host event on a VM account must not run, not even as a workload")
	}

	stubVMMetrics(t, true, "datadog", nil)
	if a.CanAutoExecute(ctx(hostEvent("PRD-WEB-PORTAL01", nil))) {
		t.Error("a provider without VM queries must not run")
	}
}

func TestVMMetrics_AutoExecuteAsksForTheHost(t *testing.T) {
	var got GetUtilisationTrendRequest
	stubVMMetrics(t, true, "orion", func(rc *security.RequestContext, req GetUtilisationTrendRequest) (OutputMetricQuery, error) {
		if _, ok := rc.GetContext().Deadline(); !ok {
			t.Error("the provider call must carry a deadline")
		}
		got = req
		return orionLikeOutput(), nil
	})
	ev := hostEvent("PRD-WEB-PORTAL01", map[string]string{"ip": "20.127.38.64"})
	resp, err := (&observabilityMetricsAction{}).AutoExecute(playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), ev))
	if err != nil || resp == nil {
		t.Fatalf("AutoExecute = %v, %v; want a card", resp, err)
	}
	if got.Request["kind"] != "vm" || got.Request["vm_hostname"] != "PRD-WEB-PORTAL01" || got.Request["vm_ip"] != "20.127.38.64" {
		t.Errorf("request = %v, want kind vm with the host name and the alert's IP", got.Request)
	}
	if _, isWorkload := got.Request["workload_name"]; isWorkload {
		t.Error("a VM account event must never take the workload path")
	}
	if wantStart := ev.StartedAt.Add(-time.Hour).UnixMilli(); got.StartTime != wantStart {
		t.Errorf("start = %d, want an hour before the alert (%d)", got.StartTime, wantStart)
	}
	if _, err := json.Marshal(resp.GetData()); err != nil {
		t.Errorf("card does not marshal: %v", err)
	}
}

// The inventory row fills what the alert lacks; the alert's own IP wins over it,
// and a "vm-" resource id is the inventory's key, not an instance id.
func TestVMMetricsRequest_Identity(t *testing.T) {
	row := vmMetricsIdentity{Hostname: "row-name", IP: "10.0.0.4", InstanceID: "i-0abc"}
	req := vmMetricsRequestFor(hostEvent("", map[string]string{"ip": "not-an-ip"}), row)
	if req["vm_hostname"] != "row-name" || req["vm_ip"] != "10.0.0.4" || req["vm_instance_id"] != "i-0abc" {
		t.Errorf("request = %v, want the row's identity", req)
	}
	req = vmMetricsRequestFor(hostEvent("PRD-WEB-PORTAL01", map[string]string{"ip": "20.127.38.64"}), row)
	if req["vm_hostname"] != "PRD-WEB-PORTAL01" || req["vm_ip"] != "20.127.38.64" {
		t.Errorf("request = %v, want the alert's own name and IP first", req)
	}
}

// A provider that ignores the context (the relay paths) must still not hold the
// event past its deadline.
func TestVMMetrics_AutoExecuteStopsWaitingAtTheDeadline(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	stubVMMetrics(t, true, "prometheus", func(*security.RequestContext, GetUtilisationTrendRequest) (OutputMetricQuery, error) {
		<-release
		return orionLikeOutput(), nil
	})
	ev := hostEvent("PRD-WEB-PORTAL01", nil)
	ev.Deadline = time.Now().Add(2500 * time.Millisecond) // leaves a 0.5s budget
	began := time.Now()
	resp, err := (&observabilityMetricsAction{}).AutoExecute(playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), ev))
	if resp != nil || err != nil {
		t.Errorf("AutoExecute = %v, %v; want no card and no error", resp, err)
	}
	if waited := time.Since(began); waited > 2*time.Second {
		t.Errorf("waited %s for a provider that never answers, want about the 0.5s budget", waited)
	}
}

// A provider that fails or does not know the host costs the card, not an error.
func TestVMMetrics_AutoExecuteNoCardOnFailure(t *testing.T) {
	stubVMMetrics(t, true, "orion", func(*security.RequestContext, GetUtilisationTrendRequest) (OutputMetricQuery, error) {
		return OutputMetricQuery{}, errors.New("context deadline exceeded")
	})
	ctx := playbooks.NewPlaybookActionContext("tenant-1", "account-1", slog.Default(), hostEvent("PRD-WEB-PORTAL01", nil))
	if resp, err := (&observabilityMetricsAction{}).AutoExecute(ctx); resp != nil || err != nil {
		t.Errorf("AutoExecute = %v, %v; want no card and no error", resp, err)
	}
}

package observability

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
	"time"

	"nudgebee/services/eventrule/playbooks"
	"nudgebee/services/integrations"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSL1 serves a Linux device shaped like trial device 1294 (FL1-Linux-02).
type fakeSL1 struct {
	index     []sl1client.Presentation
	data      map[string]sl1client.Series
	indexErr  error
	mu        sync.Mutex
	dataCalls int
}

func (f *fakeSL1) PerformanceIndex(context.Context, string) ([]sl1client.Presentation, error) {
	return f.index, f.indexErr
}

func (f *fakeSL1) PresentationData(_ context.Context, _, id string, _, _ time.Time) (sl1client.Series, error) {
	f.mu.Lock()
	f.dataCalls++
	f.mu.Unlock()
	return f.data[id], nil
}

func linuxDevice() *fakeSL1 {
	p := func(app, name, id string) sl1client.Presentation {
		return sl1client.Presentation{App: app, Name: name, ID: id, DataFound: true, CollectionEnabled: true}
	}
	at := func(vals ...float64) map[int64]float64 {
		out := map[int64]float64{}
		for i, v := range vals {
			out[1793641200+int64(i)*300] = v
		}
		return out
	}
	return &fakeSL1{
		index: []sl1client.Presentation{
			p("Linux: CPU Performance", "CPU Overall Usage %", "2313"),
			p("Linux: Memory Performance", "Physical Memory Utilization", "2261"),
			p("Linux: Memory Performance", "Physical Memory Used", "2260"),
			p("Linux: System Load Performance", "Load Average (5 min)", "2253"),
			p("Linux: ICMP Performance", "Inbound Echos", "9000"),
			{App: "Linux: CPU Performance", Name: "Processes", ID: "2314"}, // no data
		},
		data: map[string]sl1client.Series{
			"2313": {"0": at(40, 92, 81)},
			"2261": {"0": at(1.4, 1.41, 1.41)},
			"2260": {"0": at(228636, 228636, 228636)}, // KB
			"2253": {"0": at(2.0, 2.22, 2.1)},
		},
	}
}

type sl1Harness struct {
	cfgCalls int
}

func useSL1(t *testing.T, src sl1Source, cfgErr error) *sl1Harness {
	t.Helper()
	h := &sl1Harness{}
	origGet, origSrc, origNow, origState, origReq, origBreakers := sl1GetConfig, sl1NewSource, sl1Now, sl1Shared, sl1Requests, sl1Breakers
	sl1Requests = func(playbooks.PlaybookActionContext) *security.RequestContext { return nil }
	sl1GetConfig = func(*security.RequestContext) (sl1client.Config, error) {
		h.cfgCalls++
		return sl1client.Config{Key: "int-1"}, cfgErr
	}
	sl1NewSource = func(sl1client.Config) sl1Source { return src }
	now := time.Unix(1793642200, 0)
	sl1Now = func() time.Time { return now }
	sl1Shared = &sl1State{configs: map[string]sl1ConfigEntry{}, cards: map[string]sl1CardEntry{}}
	sl1Breakers = &sl1BreakerSet{open: map[string]time.Time{}}
	t.Cleanup(func() {
		sl1GetConfig, sl1NewSource, sl1Now, sl1Shared, sl1Requests, sl1Breakers = origGet, origSrc, origNow, origState, origReq, origBreakers
	})
	return h
}

func sl1Event(mod func(*playbooks.PlaybookEvent)) playbooks.PlaybookActionContext {
	start := time.Unix(1793641800, 0)
	ev := playbooks.PlaybookEvent{
		EventId: "ev-1", Source: "sciencelogic_webhook", Status: "FIRING", SubjectName: "FL1-Linux-02",
		Labels: map[string]string{"sl1_device_id": "1294", "sl1_organization_id": "4"}, StartedAt: &start,
	}
	if mod != nil {
		mod(&ev)
	}
	return playbooks.NewPlaybookActionContext("tenant-1", "acct-1", slog.Default(), ev)
}

func TestSL1DeviceMetrics_Gate(t *testing.T) {
	a := &sl1DeviceMetricsAction{}
	useSL1(t, linuxDevice(), nil)
	assert.True(t, a.CanAutoExecute(sl1Event(nil)))

	cases := map[string]func(*playbooks.PlaybookEvent){
		"other source": func(e *playbooks.PlaybookEvent) { e.Source = "orion_webhook" },
		"resolved":     func(e *playbooks.PlaybookEvent) { e.Status = "RESOLVED" },
		"already ran": func(e *playbooks.PlaybookEvent) {
			e.ExistingEvidenceActions = map[string]bool{"sl1_device_metrics": true}
		},
		"no device":        func(e *playbooks.PlaybookEvent) { delete(e.Labels, "sl1_device_id") },
		"non-numeric":      func(e *playbooks.PlaybookEvent) { e.Labels["sl1_device_id"] = "12; drop" },
		"budget too short": func(e *playbooks.PlaybookEvent) { e.Deadline = time.Unix(1793642205, 0) },
	}
	for name, mod := range cases {
		assert.False(t, a.CanAutoExecute(sl1Event(mod)), name)
	}
}

func TestSL1DeviceMetrics_NoIntegrationMeansNoCard(t *testing.T) {
	h := useSL1(t, linuxDevice(), integrations.ErrNoSL1Integration)
	a := &sl1DeviceMetricsAction{}
	assert.False(t, a.CanAutoExecute(sl1Event(nil)))
	assert.False(t, a.CanAutoExecute(sl1Event(nil)))
	assert.Equal(t, 1, h.cfgCalls, "the config lookup is cached per tenant")
}

func cardJSON(t *testing.T, resp playbooks.PlaybookActionResponse) (OutputMetricQuery, playbooks.PlaybookActionResponseJson) {
	t.Helper()
	j, ok := resp.(playbooks.PlaybookActionResponseJson)
	require.True(t, ok, "a metrics card, got %T", resp)
	var wrapper struct {
		Data OutputMetricQuery `json:"data"`
	}
	require.NoError(t, json.Unmarshal([]byte(j.Data), &wrapper))
	return wrapper.Data, j
}

func TestSL1DeviceMetrics_CardShape(t *testing.T) {
	src := linuxDevice()
	useSL1(t, src, nil)
	resp, err := (&sl1DeviceMetricsAction{}).AutoExecute(sl1Event(nil))
	require.NoError(t, err)
	out, j := cardJSON(t, resp)

	assert.Equal(t, "metrics", j.AdditionalInfo["actual_action_name"], "the UI draws it with the metrics chart card")
	assert.Equal(t, "sl1_device_metrics", j.AdditionalInfo["action_name"])
	assert.Empty(t, j.Labels, "the card must not add labels to the event")

	require.Len(t, out.Results, 4, "catalog order, no-data and non-catalog presentations dropped")
	assert.Equal(t, []string{"CPU Overall Usage %", "Physical Memory Utilization", "Load Average (5 min)", "Physical Memory Used"},
		[]string{out.Results[0].QueryKey, out.Results[1].QueryKey, out.Results[2].QueryKey, out.Results[3].QueryKey})
	mem := out.Results[3].Payload[0]
	assert.Equal(t, 228636.0*1024, mem.Values[0], "Linux memory is KB in SL1")
	assert.Equal(t, "bytes", mem.Metric["unit"])
	assert.Equal(t, "1294", mem.Metric["sl1_device_id"])
	assert.Equal(t, "FL1-Linux-02", mem.Metric["device"])

	require.Len(t, j.Insight, 4)
	assert.Equal(t, "SL1 CPU Overall Usage % on FL1-Linux-02: latest 81.0%, avg 71.0%, max 92.0% (Nov 02, 2026 17:40:00 UTC – Nov 02, 2026 17:50:00 UTC)", j.Insight[0].Message)
	assert.Equal(t, "SL1 Load Average (5 min) on FL1-Linux-02: latest 2.1, avg 2.11, max 2.22 load (Nov 02, 2026 17:40:00 UTC – Nov 02, 2026 17:50:00 UTC)", j.Insight[2].Message)
	assert.Contains(t, j.Insight[3].Message, "223.3 MiB")
	for _, in := range j.Insight {
		// Was 120; the full-time range (#44561) is 38 bytes longer than the old "(17:40–17:50 UTC)".
		assert.LessOrEqual(t, len(in.Message), 160, "insights share a small prompt budget")
	}
}

func TestSL1DeviceMetrics_CooldownReusesCard(t *testing.T) {
	src := linuxDevice()
	useSL1(t, src, nil)
	a := &sl1DeviceMetricsAction{}
	_, err := a.AutoExecute(sl1Event(nil))
	require.NoError(t, err)
	calls := src.dataCalls
	_, err = a.AutoExecute(sl1Event(func(e *playbooks.PlaybookEvent) { e.EventId = "ev-2" }))
	require.NoError(t, err)
	assert.Equal(t, calls, src.dataCalls, "a second alert on the device within the cooldown reuses the card")

	other := playbooks.NewPlaybookActionContext("tenant-1", "acct-2", slog.Default(), sl1Event(func(e *playbooks.PlaybookEvent) { e.EventId = "ev-3" }).GetEvent())
	_, err = a.AutoExecute(other)
	require.NoError(t, err)
	assert.Greater(t, src.dataCalls, calls, "another account's alert never gets this account's card")
}

func TestSL1DeviceMetrics_FailuresBecomeNoticesAndAuthTripsBreaker(t *testing.T) {
	src := &fakeSL1{indexErr: &sl1client.HTTPError{Status: 401, Msg: "SL1 rejected the credentials (401)."}}
	useSL1(t, src, nil)
	a := &sl1DeviceMetricsAction{}
	resp, err := a.AutoExecute(sl1Event(nil))
	require.NoError(t, err)
	notice, ok := resp.(sl1NoticeCard)
	require.True(t, ok)
	assert.Contains(t, notice.Data, "401")
	assert.Equal(t, "text_enricher", notice.AdditionalInfo["actual_action_name"])
	assert.False(t, a.CanAutoExecute(sl1Event(func(e *playbooks.PlaybookEvent) { e.Labels["sl1_device_id"] = "77" })),
		"a credential failure stops other devices too")

	for _, status := range []int{404, 429, 503} {
		src2 := &fakeSL1{indexErr: &sl1client.HTTPError{Status: status, Msg: "SL1 returned an error."}}
		useSL1(t, src2, nil)
		_, err = a.AutoExecute(sl1Event(nil))
		require.NoError(t, err)
		assert.True(t, a.CanAutoExecute(sl1Event(func(e *playbooks.PlaybookEvent) { e.Labels["sl1_device_id"] = "77" })),
			"HTTP %d is about that one call and does not open the breaker", status)
	}
}

// A timeout reaching SL1 pauses only the account that hit it.
func TestSL1DeviceMetrics_TransportFailurePausesOnlyThatAccount(t *testing.T) {
	useSL1(t, &fakeSL1{indexErr: fmt.Errorf("sl1: cannot reach sl1.example.com: %w", context.DeadlineExceeded)}, nil)
	a := &sl1DeviceMetricsAction{}
	_, err := a.AutoExecute(sl1Event(nil))
	require.NoError(t, err)
	assert.False(t, a.CanAutoExecute(sl1Event(nil)))
	other := playbooks.NewPlaybookActionContext("tenant-1", "acct-2", slog.Default(), sl1Event(nil).GetEvent())
	assert.True(t, a.CanAutoExecute(other))
}

// Run by hand, the action reads the event's own device and ignores a supplied one.
func TestSL1DeviceMetrics_ManualRunIgnoresASuppliedDevice(t *testing.T) {
	useSL1(t, linuxDevice(), nil)
	a := &sl1DeviceMetricsAction{}
	_, err := a.Execute(sl1Event(func(e *playbooks.PlaybookEvent) { delete(e.Labels, "sl1_device_id") }),
		map[string]any{"sl1_device_id": "1294"})
	assert.Error(t, err)
}

func TestSL1DeviceMetrics_NoDataIsANotice(t *testing.T) {
	useSL1(t, &fakeSL1{index: []sl1client.Presentation{{App: "Linux: ICMP Performance", Name: "Inbound Echos", ID: "1", DataFound: true, CollectionEnabled: true}}}, nil)
	resp, err := (&sl1DeviceMetricsAction{}).AutoExecute(sl1Event(nil))
	require.NoError(t, err)
	notice, ok := resp.(sl1NoticeCard)
	require.True(t, ok)
	assert.Equal(t, "SL1 has no supported metric with data for FL1-Linux-02 between Nov 02, 2026 16:50:00 UTC and Nov 02, 2026 17:56:40 UTC.", notice.Data)
}

func TestSL1Catalog_CapsAtEight(t *testing.T) {
	var idx []sl1client.Presentation
	for i, m := range sl1PresentationCatalog {
		idx = append(idx, sl1client.Presentation{App: m.App, Name: m.Pres, ID: string(rune('a' + i)), DataFound: true, CollectionEnabled: true})
	}
	assert.Len(t, selectSL1Presentations(idx), sl1MaxPresentations)
}

func TestReduceSL1Series(t *testing.T) {
	cores := sl1client.Series{}
	for i := 0; i < 6; i++ {
		cores[string(rune('0'+i))] = map[int64]float64{100: float64(i * 10)}
	}
	pct := sl1Metric{App: "VMware: VirtualMachine CPU Performance", Pres: "CPU Usage Average Percent", Unit: "%", Scale: 1, Percent: true}
	r := reduceSL1Series(cores, pct, "1324", "vm-1")
	require.Len(t, r, 2)
	assert.Equal(t, "avg of 6", r[0].Metric["index"])
	assert.Equal(t, 25.0, r[0].Values[0])
	assert.Equal(t, 50.0, r[1].Values[0])

	thr := sl1Metric{App: "x", Pres: "Network Usage Average", Unit: sl1UnitAsReported, Scale: 1}
	r = reduceSL1Series(cores, thr, "1324", "vm-1")
	require.Len(t, r, 1)
	assert.Equal(t, "sum of 6", r[0].Metric["index"])
	assert.Equal(t, 150.0, r[0].Values[0])

	few := sl1client.Series{"0": {1: 1}, "1": {1: 2}}
	assert.Len(t, reduceSL1Series(few, pct, "1", "d"), 2, "up to four indexes stay separate")

	k8s := sl1Metric{Pres: "CPU Cores", Unit: "cores", Scale: 0.001}
	assert.InDelta(t, 6.78169, reduceSL1Series(sl1client.Series{"0": {1: 6781.69}}, k8s, "425", "node")[0].Values[0], 1e-9,
		"Kubernetes node CPU Cores is millicores")
}

func TestSL1BreakerScope(t *testing.T) {
	assert.Equal(t, sl1BreakIntegration, sl1BreakerScope(&sl1client.HTTPError{Status: 401}))
	assert.Equal(t, sl1BreakIntegration, sl1BreakerScope(&sl1client.HTTPError{Status: 403}))
	assert.Equal(t, sl1BreakIntegration, sl1BreakerScope(errors.Join(&sl1client.HTTPError{Status: 401}, errors.New("sl1: reading response"))))
	for _, status := range []int{404, 429, 500, 503} {
		assert.Equal(t, sl1NoBreak, sl1BreakerScope(&sl1client.HTTPError{Status: status}), status)
	}
	assert.Equal(t, sl1BreakAccount, sl1BreakerScope(context.DeadlineExceeded))
	assert.Equal(t, sl1BreakAccount, sl1BreakerScope(errors.New("sl1: cannot reach sl1.example.com: dial tcp")))
	assert.Equal(t, sl1NoBreak, sl1BreakerScope(sl1client.ErrSlotWait), "a slot wait never reached SL1")
	assert.Equal(t, sl1NoBreak, sl1BreakerScope(errors.New("sl1: device 1294 performance index is not the expected JSON list")))
	assert.Equal(t, sl1NoBreak, sl1BreakerScope(nil))
}

// One account filling every slot makes another account wait, which must not open
// that other account's breaker (it never reached SL1).
func TestSL1Breakers_SlotStarvationDoesNotTripAnotherAccount(t *testing.T) {
	b := &sl1BreakerSet{open: map[string]time.Time{}}
	now := time.Unix(1793642200, 0)
	b.record(sl1client.ErrSlotWait, "int-1", "acct-2", now)
	assert.False(t, b.isOpen("int-1", "acct-2", now))
	b.record(context.DeadlineExceeded, "int-1", "acct-1", now)
	assert.True(t, b.isOpen("int-1", "acct-1", now))
	assert.False(t, b.isOpen("int-1", "acct-2", now))
	assert.False(t, b.isOpen("int-1", "acct-1", now.Add(sl1BreakerHold)))
	b.record(&sl1client.HTTPError{Status: 401}, "int-1", "acct-1", now)
	assert.True(t, b.isOpen("int-1", "acct-2", now), "a rejected credential pauses every account")
}

func TestSL1InsightOrder_FlatZeroLast(t *testing.T) {
	stats := []sl1Stat{{metric: sl1Metric{Pres: "Disk Read Average"}}, {metric: sl1Metric{Pres: "CPU"}, latest: 3, max: 9}}
	got := sl1InsightOrder(stats)
	assert.Equal(t, "CPU", got[0].metric.Pres)
	assert.Equal(t, "Disk Read Average", got[1].metric.Pres)
}

func TestSummariseSL1_UsesTheWorstIndexAndNamesIt(t *testing.T) {
	disk := sl1Metric{Pres: "Logical Disk: % Disk Used", Unit: "%", Scale: 1, Percent: true}
	payload := reduceSL1Series(sl1client.Series{"0": {100: 20, 400: 21}, "2": {100: 97, 400: 98}}, disk, "949", "win-1")
	s := summariseSL1(payload, disk)
	require.NotNil(t, s)
	assert.Equal(t, 98.0, s.max)
	assert.Equal(t, "SL1 Logical Disk: % Disk Used [2] on win-1: latest 98.0%, avg 97.5%, max 98.0% (Jan 01, 1970 00:01:40 UTC – Jan 01, 1970 00:06:40 UTC)", sl1InsightLine(*s, "win-1"))

	one := summariseSL1(reduceSL1Series(sl1client.Series{"0": {100: 5}}, disk, "949", "win-1"), disk)
	assert.Empty(t, one.index, "a single series needs no index")
}

func TestFormatSL1Value_Bytes(t *testing.T) {
	assert.Equal(t, "512 B", formatSL1Value(512, "bytes"))
	assert.Equal(t, "1.5 KiB", formatSL1Value(1536, "bytes"))
	assert.Equal(t, "223.3 MiB", formatSL1Value(228636*1024, "bytes"))
	assert.Equal(t, "12.0 GiB", formatSL1Value(12*(1<<30), "bytes"))
}

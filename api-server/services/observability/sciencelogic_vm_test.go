package observability

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"nudgebee/services/integrations"
	"nudgebee/services/integrations/core"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSL1VMs is the trial's VM devices (org 4), with readings in SL1's units, plus
// a device of another organization that shares an IP with one of them.
type fakeSL1VMs struct {
	devices []sl1client.Device
	index   map[string][]sl1client.Presentation
	data    map[string]sl1client.Series // device|presentation → series
	dataErr error
	delay   time.Duration

	listCalls atomic.Int32
	dataCalls atomic.Int32
}

func (f *fakeSL1VMs) ListDevices(_ context.Context, filter sl1client.DeviceFilter) (sl1client.DevicePage, error) {
	f.listCalls.Add(1)
	var out []sl1client.Device
	for _, d := range f.devices {
		switch {
		case filter.Org != "" && d.OrgID != filter.Org:
		case filter.IP != "" && d.IP != filter.IP:
		case filter.Name != "" && !strings.EqualFold(d.Name, filter.Name):
		case filter.NameContains != "" && !strings.Contains(d.Name, filter.NameContains):
		default:
			out = append(out, d)
		}
	}
	return sl1client.DevicePage{Devices: out, TotalMatched: len(out)}, nil
}

func (f *fakeSL1VMs) PerformanceIndex(_ context.Context, deviceID string) ([]sl1client.Presentation, error) {
	return f.index[deviceID], nil
}

func (f *fakeSL1VMs) PresentationData(ctx context.Context, deviceID, presID string, _, _ time.Time) (sl1client.Series, error) {
	f.dataCalls.Add(1)
	if f.delay > 0 {
		select {
		case <-time.After(f.delay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.dataErr != nil {
		return nil, f.dataErr
	}
	return f.data[deviceID+"|"+presID], nil
}

func (f *fakeSL1VMs) ClusterDevices(context.Context, string) (sl1client.Cluster, error) {
	return sl1client.Cluster{}, fmt.Errorf("a VM account has no cluster")
}

func (f *fakeSL1VMs) Metrics(context.Context, string) ([]sl1client.MetricDef, error) {
	return nil, nil
}

func (f *fakeSL1VMs) Devices(context.Context, sl1client.DeviceQuery) ([]sl1client.ClusterDevice, bool, error) {
	return nil, false, nil
}

func trialVMs() *fakeSL1VMs {
	f := &fakeSL1VMs{
		devices: []sl1client.Device{
			{ID: "1294", Name: "FL1-Linux-02", IP: "172.31.75.58", OrgID: "4"},
			{ID: "995", Name: "us-east-1f FL1-Linux-02: t3.xlarge: i-0bb00536407b0055a", OrgID: "4"},
			{ID: "949", Name: "FL1-Windows-DC1", IP: "172.31.10.5", OrgID: "4"},
			{ID: "1381", Name: "linux-db01", OrgID: "4"},
			{ID: "334", Name: "FL1-AWS-DEMO-CU-01", IP: "172.31.20.7", OrgID: "4"},
			{ID: "7001", Name: "other-customer-db", IP: "172.31.20.7", OrgID: "7"},
		},
		index: map[string][]sl1client.Presentation{},
		data:  map[string]sl1client.Series{},
	}
	add := func(device, presID, app, pres string, series sl1client.Series) {
		f.index[device] = append(f.index[device], sl1client.Presentation{App: app, Name: pres, ID: presID, DataFound: true, CollectionEnabled: true})
		f.data[device+"|"+presID] = series
	}
	add("1294", "2313", "Linux: CPU Performance", "CPU Overall Usage %", sl1At(0, 70.1, 75.38))
	add("1294", "2320", "Linux: Memory Performance", "Physical Memory Utilization", sl1At(0, 1.27, 1.28))
	add("1294", "2321", "Linux: Memory Performance", "Physical Memory Used", sl1At(0, 206428))
	add("995", "3001", "AWS: EC2 Instance Performance", "CPU Utilization", sl1At(0, 74.17))
	add("949", "4001", "Microsoft: Windows Server CPU Performance", "CPU Utilization",
		sl1client.Series{"0": {sl1T0: 2}, "1": {sl1T0: 6}})
	add("949", "4002", "Microsoft: Windows Server Memory Performance", "Memory Usage", sl1At(0, 20.99))
	add("1381", "5001", "VMware: VirtualMachine CPU Performance", "CPU Usage Average Percent", sl1At(0, 59.43))
	add("1381", "5002", "VMware: VirtualMachine Memory Performance", "Memory Usage Average", sl1At(0, 95.12))
	add("334", "6001", "Net-SNMP: CPU", "Overall CPU", sl1At(0, 4.79))
	add("334", "6002", "Net-SNMP: Physical Memory", "Physical Memory Utilization", sl1At(0, 64.29))
	return f
}

var vmScope = integrations.SL1Scope{IntegrationID: "int-1", OrgIDs: []string{"4"}}

// useSL1VMs points the SL1 provider at src for a VM account, with fresh caches and
// breakers and the clock at sl1T0 + 10 minutes.
func useSL1VMs(t *testing.T, src *fakeSL1VMs, scope integrations.SL1Scope, inventory []vmInventoryEntry) *atomic.Int32 {
	t.Helper()
	useSL1(t, &fakeSL1{}, nil)
	now := time.Unix(sl1T0+600, 0)
	sl1Now = func() time.Time { return now }
	origCfg, origSrc, origInv := sl1AccountConfig, sl1NewProviderSource, listVMInventory
	sl1AccountConfig = func(*security.RequestContext, string) (sl1client.Config, integrations.SL1Scope, error) {
		return sl1client.Config{Key: "int-1"}, scope, nil
	}
	sl1NewProviderSource = func(sl1client.Config) sl1ProviderSource { return src }
	var inventoryReads atomic.Int32
	listVMInventory = func(*security.RequestContext, string) ([]vmInventoryEntry, error) {
		inventoryReads.Add(1)
		return inventory, nil
	}
	sl1DeviceCacheMu.Lock()
	sl1DeviceCache = map[string]sl1DeviceCacheEntry{}
	sl1DeviceCacheMu.Unlock()
	sl1IndexCacheMu.Lock()
	sl1IndexCache = map[string]sl1IndexCacheEntry{}
	sl1IndexCacheMu.Unlock()
	sl1VMMatchMu.Lock()
	sl1VMMatchCache = map[string]sl1VMMatchEntry{}
	sl1VMMatchMu.Unlock()
	sl1VMFleetMu.Lock()
	sl1VMFleetCache = map[string]sl1VMFleetCacheEntry{}
	sl1VMFleetFlight = map[string]*sl1VMFleetCall{}
	sl1VMFleetMu.Unlock()
	t.Cleanup(func() { sl1AccountConfig, sl1NewProviderSource, listVMInventory = origCfg, origSrc, origInv })
	return &inventoryReads
}

func sl1VMRequest(t *testing.T, request map[string]any, instant bool) map[string]QueryResult {
	t.Helper()
	return sl1Utilisation(t, request, instant)
}

var vmKeys = []any{"cpu_usage_percent", "memory_usage_percent", "cpu_usage_line", "cpu_total", "memory_usage_line", "mem_total", "disk_used", "vm_service_git"}

func TestSL1VMIdentityOf(t *testing.T) {
	assert.Equal(t, sl1VMIdentity{IP: "10.0.0.5", Name: "web-01"}, sl1VMIdentityOf(" 10.0.0.5 ", "vm-10.0.0.5", "web-01"))
	assert.Equal(t, sl1VMIdentity{InstanceID: "i-0bb00536407b0055a"}, sl1VMIdentityOf("", "", "i-0bb00536407b0055a"),
		"an inventory row named by its instance id is looked up by it, not by name")
	assert.Equal(t, sl1VMIdentity{IP: "10.0.0.5"}, sl1VMIdentityOf("10.0.0.5", "", "10.0.0.5"), "a row named by its IP")
	assert.Equal(t, sl1VMIdentity{InstanceID: "i-0123456789abcdef0", Name: "db"}, sl1VMIdentityOf("not-an-ip", "i-0123456789abcdef0", "db"))
}

func TestSL1VM_EachPlatformInPercent(t *testing.T) {
	src := trialVMs()
	useSL1VMs(t, src, vmScope, nil)
	cases := []struct {
		name     string
		request  map[string]any
		cpu, mem float64
	}{
		{"Linux, by IP", map[string]any{"vm_ip": "172.31.75.58", "vm_hostname": "ignored"}, 75.38, 1.28},
		{"Windows, by name in any case, two CPU indexes averaged", map[string]any{"vm_hostname": "fl1-windows-dc1"}, 4, 20.99},
		{"VMware, by name", map[string]any{"vm_hostname": "linux-db01"}, 59.43, 95.12},
		{"Net-SNMP, by IP", map[string]any{"vm_ip": "172.31.20.7"}, 4.79, 64.29},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req := map[string]any{"kind": "vm", "metrics": vmKeys}
			for k, v := range c.request {
				req[k] = v
			}
			byKey := sl1VMRequest(t, req, false)
			assert.InDelta(t, c.cpu, lastValue(t, byKey["cpu_usage_percent"]), 1e-9)
			assert.InDelta(t, c.mem, lastValue(t, byKey["memory_usage_percent"]), 1e-9)
			assert.Equal(t, "%", byKey["cpu_usage_percent"].Payload[0].Metric["unit"])
			assert.Equal(t, sl1VMNoCores, byKey["cpu_usage_line"].Note)
			assert.Equal(t, sl1VMNoCores, byKey["cpu_total"].Note)
			assert.Equal(t, sl1VMNoBytes, byKey["memory_usage_line"].Note)
			assert.Equal(t, sl1VMNoDisk, byKey["disk_used"].Note)
			assert.Equal(t, sl1VMNoAgents, byKey["vm_service_git"].Note)
		})
	}
}

func TestSL1VM_EC2ByInstanceIDHasNoMemory(t *testing.T) {
	useSL1VMs(t, trialVMs(), vmScope, nil)
	byKey := sl1VMRequest(t, map[string]any{"kind": "vm", "vm_instance_id": "i-0bb00536407b0055a", "metrics": vmKeys}, true)
	assert.InDelta(t, 74.17, lastValue(t, byKey["cpu_usage_percent"]), 1e-9)
	assert.Empty(t, byKey["memory_usage_percent"].Payload)
	assert.Contains(t, byKey["memory_usage_percent"].Note, "no memory percentage")
	assert.Nil(t, byKey["memory_usage_percent"].Error)
}

func TestSL1VM_SharedIPFallsThroughToTheName(t *testing.T) {
	src := trialVMs()
	// The service provider's account reads every organization, where 172.31.20.7 is two devices.
	useSL1VMs(t, src, integrations.SL1Scope{IntegrationID: "int-1", All: true}, nil)
	byKey := sl1VMRequest(t, map[string]any{"kind": "vm", "vm_ip": "172.31.20.7", "vm_hostname": "FL1-AWS-DEMO-CU-01", "metrics": vmKeys}, true)
	assert.InDelta(t, 4.79, lastValue(t, byKey["cpu_usage_percent"]), 1e-9)

	byKey = sl1VMRequest(t, map[string]any{"kind": "vm", "vm_ip": "172.31.20.7", "metrics": vmKeys}, true)
	assert.Empty(t, byKey["cpu_usage_percent"].Payload)
	assert.Contains(t, byKey["cpu_usage_percent"].Note, "matches more than one SL1 device")

	// A customer account sees only its own organization's device with that IP.
	useSL1VMs(t, src, vmScope, nil)
	byKey = sl1VMRequest(t, map[string]any{"kind": "vm", "vm_ip": "172.31.20.7", "metrics": vmKeys}, true)
	assert.InDelta(t, 4.79, lastValue(t, byKey["cpu_usage_percent"]), 1e-9)
}

func TestSL1VM_NoMatchIsANoteAndIsRemembered(t *testing.T) {
	src := trialVMs()
	useSL1VMs(t, src, vmScope, nil)
	req := map[string]any{"kind": "vm", "vm_ip": "10.9.9.9", "vm_hostname": "nowhere", "metrics": vmKeys}
	byKey := sl1VMRequest(t, req, true)
	assert.Contains(t, byKey["cpu_usage_percent"].Note, "no SL1 device in this account's SL1 organizations matches this VM (IP 10.9.9.9, name nowhere)")
	assert.Nil(t, byKey["cpu_usage_percent"].Error)
	calls := src.listCalls.Load()
	sl1VMRequest(t, req, true)
	assert.Equal(t, calls, src.listCalls.Load(), "a miss is remembered too")
}

func TestSL1VM_AnotherOrganizationsDeviceIsNotFound(t *testing.T) {
	useSL1VMs(t, trialVMs(), vmScope, nil)
	byKey := sl1VMRequest(t, map[string]any{"kind": "vm", "vm_hostname": "other-customer-db", "metrics": vmKeys}, true)
	assert.Contains(t, byKey["cpu_usage_percent"].Note, "no SL1 device")
}

func TestSL1VM_AggregateCollapsesToOnePoint(t *testing.T) {
	useSL1VMs(t, trialVMs(), vmScope, nil)
	byKey := sl1VMRequest(t, map[string]any{"kind": "vm", "vm_ip": "172.31.75.58", "metrics": []any{"cpu_usage_percent"}, "aggregate": "max"}, false)
	require.Len(t, byKey["cpu_usage_percent"].Payload[0].Values, 1)
	assert.InDelta(t, 75.38, byKey["cpu_usage_percent"].Payload[0].Values[0], 1e-9)
}

func TestSL1VM_SlowReadsDoNotPauseTheAccount(t *testing.T) {
	src := trialVMs()
	src.dataErr = context.DeadlineExceeded
	useSL1VMs(t, src, vmScope, nil)
	byKey := sl1VMRequest(t, map[string]any{"kind": "vm", "vm_ip": "172.31.75.58", "metrics": vmKeys}, true)
	require.NotNil(t, byKey["cpu_usage_percent"].Error)
	assert.False(t, sl1Breakers.isOpen("int-1", "acct-1", sl1Now()), "a timeout on the VM pages leaves the account's breaker closed")

	src.dataErr = &sl1client.HTTPError{Status: 401, Msg: "rejected"}
	useSL1VMs(t, src, vmScope, nil)
	sl1VMRequest(t, map[string]any{"kind": "vm", "vm_ip": "172.31.75.58", "metrics": vmKeys}, true)
	assert.True(t, sl1Breakers.isOpen("int-1", "acct-1", sl1Now()), "SL1 refusing the credential still pauses the integration")
}

func vmInventory() []vmInventoryEntry {
	return []vmInventoryEntry{
		{ResourceID: "i-0bb00536407b0055a", Name: "i-0bb00536407b0055a"},
		{ResourceID: "vm-172.31.75.58", Name: "172.31.75.58", IP: "172.31.75.58"},
		{ResourceID: "db-1", Name: "linux-db01"},
		{ResourceID: "lost", Name: "not-in-sl1", IP: "10.9.9.9"},
	}
}

func sl1Fleet(t *testing.T) map[string]QueryResult {
	t.Helper()
	return sl1VMRequest(t, map[string]any{"kind": "vm_fleet", "instant": true, "metrics": []any{
		"vm_fleet_cpu_pct", "vm_fleet_mem_pct", "vm_fleet_identity", "vm_fleet_hostname", "vm_fleet_cpu_used", "vm_fleet_mem_total",
	}}, true)
}

func TestSL1VMFleet_OneSeriesPerMatchedVMWithItsInventoryIdentity(t *testing.T) {
	useSL1VMs(t, trialVMs(), vmScope, vmInventory())
	byKey := sl1Fleet(t)
	byInstance := func(r QueryResult) map[string]Result {
		out := map[string]Result{}
		for _, p := range r.Payload {
			out[p.Metric["instance"]] = p
		}
		return out
	}
	cpu := byInstance(byKey["vm_fleet_cpu_pct"])
	assert.Len(t, cpu, 3, "the unmatched VM is left out")
	assert.InDelta(t, 74.17, cpu["995"].Values[0], 1e-9)
	assert.InDelta(t, 75.38, cpu["1294"].Values[0], 1e-9)
	assert.InDelta(t, 59.43, cpu["1381"].Values[0], 1e-9)
	assert.Equal(t, "%", cpu["1294"].Metric["unit"])
	mem := byInstance(byKey["vm_fleet_mem_pct"])
	assert.NotContains(t, mem, "995", "EC2 has no memory percentage")

	identity := byInstance(byKey["vm_fleet_identity"])
	assert.Equal(t, map[string]string{"instance": "1294", "instance_id": "vm-172.31.75.58", "local_ipv4": "172.31.75.58"}, identity["1294"].Metric)
	assert.Equal(t, "i-0bb00536407b0055a", identity["995"].Metric["instance_id"])
	assert.Equal(t, "linux-db01", byInstance(byKey["vm_fleet_hostname"])["1381"].Metric["hostname"])
	assert.Equal(t, sl1VMNoCores, byKey["vm_fleet_cpu_used"].Note)
	assert.Equal(t, sl1VMNoBytes, byKey["vm_fleet_mem_total"].Note)
}

func TestSL1VMFleet_ReadsAtMostFiftyVMsAndSaysSo(t *testing.T) {
	var inventory []vmInventoryEntry
	for i := 0; i < 52; i++ {
		inventory = append(inventory, vmInventoryEntry{ResourceID: fmt.Sprintf("vm-%02d", i), Name: fmt.Sprintf("absent-%02d", i)})
	}
	inventory[0] = vmInventoryEntry{ResourceID: "db-1", Name: "linux-db01"}
	src := trialVMs()
	useSL1VMs(t, src, vmScope, inventory)
	byKey := sl1Fleet(t)
	assert.Contains(t, byKey["vm_fleet_cpu_pct"].Note, "first 50 of this account's 52 VMs")
	assert.Len(t, byKey["vm_fleet_cpu_pct"].Payload, 1)
	assert.Equal(t, int32(50), src.listCalls.Load(), "one name lookup per VM read, none for the two past the cap")
}

func TestSL1VMFleet_CallersShareOneReadThatOutlivesTheFirst(t *testing.T) {
	src := trialVMs()
	src.delay = 50 * time.Millisecond
	reads := useSL1VMs(t, src, vmScope, vmInventory())

	// The first caller leaves at once; the read it started finishes for the others.
	leaving, cancel := context.WithCancel(context.Background())
	cancel()
	s1, err := openSL1Session(security.NewRequestContext(leaving, nil, nil, nil, nil), "acct-1")
	require.NoError(t, err)
	_, err = sl1VMFleetFor(security.NewRequestContext(leaving, nil, nil, nil, nil), s1)
	assert.ErrorIs(t, err, context.Canceled)

	var wg sync.WaitGroup
	results := make([]sl1VMFleet, 3)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			s, err := openSL1Session(sl1Ctx(), "acct-1")
			require.NoError(t, err)
			results[i], err = sl1VMFleetFor(sl1Ctx(), s)
			require.NoError(t, err)
		}(i)
	}
	wg.Wait()
	assert.Equal(t, int32(1), reads.Load(), "one inventory read for every caller")
	for _, r := range results {
		assert.Len(t, r.rows, 3)
	}
	sl1Fleet(t)
	assert.Equal(t, int32(1), reads.Load(), "the next refresh within two minutes is served from the cache")
}

func statusFor(t *testing.T) VMMetricsStatus {
	t.Helper()
	stubVMStatus(t,
		func(*security.RequestContext, string, string, string, string) (string, string, *core.IntegrationDto, error) {
			return "sciencelogic", "user", &core.IntegrationDto{Id: "sl1-int", Name: "sl1"}, nil
		}, noProbe(t),
		func(*security.RequestContext, string, string, string) ([]vmAgent, error) {
			t.Fatal("must not run node-agent queries against SL1")
			return nil, nil
		}, listVMInventory)
	st, err := CheckVMMetricsStatus(sl1Ctx(), "acct-1")
	require.NoError(t, err)
	assert.Equal(t, "sciencelogic", st.Provider)
	return st
}

func TestCheckVMMetricsStatus_ScienceLogicReportsTheVMsWithRecentSamples(t *testing.T) {
	useSL1VMs(t, trialVMs(), vmScope, vmInventory())
	st := statusFor(t)
	assert.Equal(t, VMMetricsConnected, st.State)
	assert.Equal(t, VMScopeAccount, st.Scope)
	assert.Equal(t, 4, st.Inventory)
	assert.ElementsMatch(t, []VMReportingAgent{
		{Instance: "995", Hostname: "us-east-1f FL1-Linux-02: t3.xlarge: i-0bb00536407b0055a"},
		{Instance: "1294", Hostname: "FL1-Linux-02"},
		{Instance: "1381", Hostname: "linux-db01"},
	}, st.Reporting)
}

func TestCheckVMMetricsStatus_ScienceLogicWithoutSamplesIsNoData(t *testing.T) {
	src := trialVMs()
	for k := range src.data {
		src.data[k] = sl1client.Series{}
	}
	useSL1VMs(t, src, vmScope, vmInventory())
	st := statusFor(t)
	assert.Equal(t, VMMetricsNoData, st.State, "a VM that matches a device but has no sample is not reporting")
	assert.Empty(t, st.Reporting)
}

func TestCheckVMMetricsStatus_ScienceLogicNotLinkedSaysSo(t *testing.T) {
	useSL1VMs(t, trialVMs(), vmScope, nil)
	sl1AccountConfig = func(*security.RequestContext, string) (sl1client.Config, integrations.SL1Scope, error) {
		return sl1client.Config{}, integrations.SL1Scope{}, integrations.ErrSL1NoOrganizations
	}
	st := statusFor(t)
	assert.Equal(t, VMMetricsCheckFailed, st.State)
	assert.Contains(t, st.Error, "no SL1 organizations assigned")
}

func TestPercentKeysAreOptionalForOtherProviders(t *testing.T) {
	out := completeUtilisationResults(nil, []string{"cpu_usage_percent", "vm_fleet_mem_pct", "disk_used"}, nil, "prometheus", "cluster")
	byKey := map[string]QueryResult{}
	for _, r := range out {
		byKey[r.QueryKey] = r
	}
	assert.Empty(t, byKey["cpu_usage_percent"].Note, "a provider without percent keys says nothing about them")
	assert.Empty(t, byKey["vm_fleet_mem_pct"].Note)
	assert.Contains(t, byKey["disk_used"].Note, "does not answer")
}

func TestVMHostCardIsOffForScienceLogic(t *testing.T) {
	assert.True(t, vmMetricsSupported("sciencelogic"))
	assert.False(t, vmHostCardSupported("sciencelogic"), "SL1 alerts get sl1_device_metrics instead")
	assert.True(t, vmHostCardSupported("prometheus"))
	assert.True(t, vmHostCardSupported("orion"))
}

func TestSL1VMFleet_EveryReadFailingIsAnErrorAndNotKept(t *testing.T) {
	src := trialVMs()
	reads := useSL1VMs(t, src, vmScope, vmInventory())
	sl1Fleet(t) // matches every VM and fills the identity cache
	sl1VMFleetMu.Lock()
	sl1VMFleetCache = map[string]sl1VMFleetCacheEntry{}
	sl1VMFleetMu.Unlock()

	src.dataErr = &sl1client.HTTPError{Status: 500, Msg: "SL1 returned 500"}
	byKey := sl1Fleet(t)
	require.NotNil(t, byKey["vm_fleet_cpu_pct"].Error, "matched VMs with no read that worked are SL1 failing, not no data")
	st := statusFor(t)
	assert.Equal(t, VMMetricsUnreachable, st.State)

	src.dataErr = nil
	before := reads.Load()
	byKey = sl1Fleet(t)
	assert.Nil(t, byKey["vm_fleet_cpu_pct"].Error)
	assert.Greater(t, reads.Load(), before, "the failed read was not kept")
}

func TestSL1Average_OnlyWhereEveryIndexHasASample(t *testing.T) {
	results := []Result{
		{Metric: map[string]string{"index": "0"}, Timestamps: []int64{60, 120}, Values: []float64{10, 20}},
		{Metric: map[string]string{"index": "1"}, Timestamps: []int64{60}, Values: []float64{30}},
	}
	assert.Equal(t, sl1Points{60: 20}, sl1Average(results), "120 has only one core's sample")
	assert.Equal(t, sl1Points{60: 10, 120: 30}, sl1Average([]Result{
		{Metric: map[string]string{"index": "0"}, Timestamps: []int64{60}, Values: []float64{10}},
		{Metric: map[string]string{"index": "1"}, Timestamps: []int64{120}, Values: []float64{30}},
	}), "with no shared timestamp, each one counts")
}

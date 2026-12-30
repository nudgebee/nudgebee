package observability

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations/site24x7client"
)

func s247ResultFor(t *testing.T, out OutputMetricQuery, key UtilisationKey) QueryResult {
	t.Helper()
	for _, r := range out.Results {
		if r.QueryKey == string(key) {
			return r
		}
	}
	t.Fatalf("no result for %s", key)
	return QueryResult{}
}

func TestS247Utilisation_VMPercentKeys(t *testing.T) {
	h := useS247Metrics(t)
	req := GetUtilisationTrendRequest{AccountId: "acc-1", StartTime: h.now.Add(-time.Hour).UnixMilli(), EndTime: h.now.UnixMilli()}
	meta := RequestMetadata{Kind: "vm", VMIP: "192.0.2.4", RequestedMetrics: []string{
		string(KeyCPUUsagePercent), string(KeyMemoryUsagePercent), string(KeyCPUUsage), string(KeyDiskUsed),
	}}
	out := fetchS247Utilisation(s247TestCtx(), req, meta, false)

	cpu := s247ResultFor(t, out, KeyCPUUsagePercent)
	require.Nil(t, cpu.Error)
	require.Len(t, cpu.Payload, 1)
	assert.Equal(t, "%", cpu.Payload[0].Metric["unit"])
	assert.NotEmpty(t, cpu.Payload[0].Values)
	assert.Equal(t, `CPUUSEDPERCENT{monitor_id="91234000000007007"}`, cpu.Query)
	assert.NotEmpty(t, s247ResultFor(t, out, KeyMemoryUsagePercent).Payload)
	assert.Equal(t, s247VMNoCores, s247ResultFor(t, out, KeyCPUUsage).Note)
	assert.Equal(t, s247VMNoDisk, s247ResultFor(t, out, KeyDiskUsed).Note)
}

func TestS247Utilisation_InstantReadsTheNewestSample(t *testing.T) {
	h := useS247Metrics(t)
	req := GetUtilisationTrendRequest{AccountId: "acc-1", EndTime: h.now.UnixMilli()}
	meta := RequestMetadata{Kind: "vm", VMHostname: "web-portal-01", RequestedMetrics: []string{string(KeyCPUUsagePercent)}}
	out := fetchS247Utilisation(s247TestCtx(), req, meta, true)
	cpu := s247ResultFor(t, out, KeyCPUUsagePercent)
	require.Len(t, cpu.Payload, 1)
	assert.Len(t, cpu.Payload[0].Values, 1)
}

func TestS247Utilisation_UnmatchedVMGetsTheReason(t *testing.T) {
	useS247Metrics(t)
	meta := RequestMetadata{Kind: "vm", VMIP: "198.51.100.9", RequestedMetrics: []string{string(KeyCPUUsagePercent)}}
	out := fetchS247Utilisation(s247TestCtx(), GetUtilisationTrendRequest{AccountId: "acc-1"}, meta, false)
	cpu := s247ResultFor(t, out, KeyCPUUsagePercent)
	assert.Nil(t, cpu.Error)
	assert.Equal(t, "no Site24x7 server monitor matches IP 198.51.100.9", cpu.Note)
}

func TestS247Utilisation_KubernetesKindsGetANote(t *testing.T) {
	useS247Metrics(t)
	meta := RequestMetadata{Kind: "deployment", RequestedMetrics: []string{string(KeyCPUUsage)}}
	out := fetchS247Utilisation(s247TestCtx(), GetUtilisationTrendRequest{AccountId: "acc-1"}, meta, false)
	assert.Equal(t, s247NotK8s, s247ResultFor(t, out, KeyCPUUsage).Note)
}

func TestS247Utilisation_PausedConnectionFailsTheKeys(t *testing.T) {
	useS247Metrics(t)
	s247Interactive.hold("int-1")
	meta := RequestMetadata{Kind: "vm", VMIP: "192.0.2.4", RequestedMetrics: []string{string(KeyCPUUsagePercent), string(KeyCPUUsage)}}
	out := fetchS247Utilisation(s247TestCtx(), GetUtilisationTrendRequest{AccountId: "acc-1"}, meta, false)
	require.NotNil(t, s247ResultFor(t, out, KeyCPUUsagePercent).Error)
	assert.Equal(t, s247VMNoCores, s247ResultFor(t, out, KeyCPUUsage).Note, "a refusal stays a note")
}

func s247Float(v float64) *float64 { return &v }

func TestS247Utilisation_FleetIsOneStatusCall(t *testing.T) {
	h := useS247Metrics(t)
	h.inventory = []vmInventoryEntry{
		{ResourceID: "vm-a", Name: "web-portal-01", IP: "192.0.2.4"},
		{ResourceID: "vm-b", Name: "db-claims-01", IP: ""},
		{ResourceID: "vm-c", Name: "unknown", IP: "198.51.100.1"},
	}
	h.api.statuses = []site24x7client.ServerStatus{
		{MonitorID: "91234000000007007", LastPolled: h.now.Add(-2 * time.Minute), CPU: s247Float(6.5), Memory: s247Float(19.01)},
		{MonitorID: "91234000000013002", LastPolled: h.now.Add(-time.Hour), CPU: s247Float(50)}, // stale
	}
	meta := RequestMetadata{Kind: "vm_fleet", RequestedMetrics: []string{
		string(KeyVMFleetCPUPct), string(KeyVMFleetMemPct), string(KeyVMFleetIdentity), string(KeyVMFleetHostname), string(KeyVMFleetCPUUsed),
	}}
	out := fetchS247Utilisation(s247TestCtx(), GetUtilisationTrendRequest{AccountId: "acc-1"}, meta, true)

	cpu := s247ResultFor(t, out, KeyVMFleetCPUPct)
	require.Len(t, cpu.Payload, 1, "a stale poll is not shown as current load")
	assert.Equal(t, "91234000000007007", cpu.Payload[0].Metric["instance"])
	assert.Equal(t, []float64{6.5}, cpu.Payload[0].Values)
	assert.Len(t, s247ResultFor(t, out, KeyVMFleetMemPct).Payload, 1)

	identity := s247ResultFor(t, out, KeyVMFleetIdentity)
	require.Len(t, identity.Payload, 2, "both matched VMs, so the list can join them")
	assert.Equal(t, map[string]string{"instance": "91234000000007007", "instance_id": "vm-a", "local_ipv4": "192.0.2.4"}, identity.Payload[0].Metric)
	assert.Equal(t, "192.0.2.5", identity.Payload[1].Metric["local_ipv4"], "the monitor's IP when the VM has none on record")
	assert.Len(t, s247ResultFor(t, out, KeyVMFleetHostname).Payload, 2)
	assert.Equal(t, s247VMNoCores, s247ResultFor(t, out, KeyVMFleetCPUUsed).Note)

	// The VM list polls every minute; the status read is cached for five.
	h.now = h.now.Add(time.Minute)
	fetchS247Utilisation(s247TestCtx(), GetUtilisationTrendRequest{AccountId: "acc-1"}, meta, true)
	assert.Equal(t, int32(1), h.api.statusHits.Load())
}

func TestS247VMStatus(t *testing.T) {
	h := useS247Metrics(t)
	h.inventory = []vmInventoryEntry{{ResourceID: "vm-a", Name: "web-portal-01", IP: "192.0.2.4"}}

	h.api.statuses = []site24x7client.ServerStatus{{MonitorID: "91234000000007007", LastPolled: h.now.Add(-3 * time.Minute), CPU: s247Float(4)}}
	st := s247VMStatus(s247TestCtx(), "acc-1", VMMetricsStatus{})
	assert.Equal(t, VMMetricsConnected, st.State)
	assert.Equal(t, VMScopeAccount, st.Scope)
	assert.Equal(t, 1, st.Inventory)
	require.Len(t, st.Reporting, 1)

	// A monitor whose agent stopped polling 20 minutes ago is not connected, even
	// though Site24x7 has not suspended it.
	h.now = h.now.Add(s247StatusTTL + time.Second)
	h.api.statuses = []site24x7client.ServerStatus{{MonitorID: "91234000000007007", LastPolled: h.now.Add(-20 * time.Minute), CPU: s247Float(4)}}
	st = s247VMStatus(s247TestCtx(), "acc-1", VMMetricsStatus{})
	assert.Equal(t, VMMetricsNoData, st.State)

	// A down server: Site24x7 keeps polling it, so the poll time is recent, but
	// every value is "-" (parsed as none). Not connected.
	h.now = h.now.Add(s247StatusTTL + time.Second)
	h.api.statuses = []site24x7client.ServerStatus{{MonitorID: "91234000000007007", Status: 0, LastPolled: h.now.Add(-time.Minute)}}
	st = s247VMStatus(s247TestCtx(), "acc-1", VMMetricsStatus{})
	assert.Equal(t, VMMetricsNoData, st.State, "a down server's poll time is not a sample")

	s247Interactive.hold("int-1")
	st = s247VMStatus(s247TestCtx(), "acc-1", VMMetricsStatus{})
	assert.Equal(t, VMMetricsCheckFailed, st.State)
	assert.Contains(t, st.Error, "paused")
}

func TestS247VMWiring(t *testing.T) {
	assert.True(t, vmMetricsSupported("site24x7"))
	assert.False(t, vmHostCardSupported("site24x7"), "its alerts carry the site24x7_monitor_data card")
	assert.Contains(t, vmMetricsUnsupportedNote("x"), "Site24x7")
}

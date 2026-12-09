package observability

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"nudgebee/services/integrations"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeSL1Provider is an SL1 with devices in organizations 4 and 41, shaped like
// the trial's FL1-Linux-02 (device 1294, org 4).
type fakeSL1Provider struct {
	*fakeSL1
	devices []sl1client.Device
	// hier gives devices their class, parent and root for the GraphQL reads; a
	// device missing from it has none.
	hier map[string]sl1client.ClusterDevice
	// aligned is the Dynamic Applications (GraphQL ids) aligned to each device.
	aligned map[string][]string
	// metrics is SL1's metric list per organization ("" = every organization).
	metrics    map[string][]sl1client.MetricDef
	metricsErr error
	// metricsDelay holds the metric list back, honouring the caller's context.
	metricsDelay time.Duration
	// devicesErr fails the GraphQL device reads only; truncate marks them cut.
	devicesErr error
	truncate   bool
	// leakOrg makes the organization filter return every device, the way a
	// prefix-matching SL1 filter would.
	leakOrg bool
	listErr error

	mu           sync.Mutex
	filters      []sl1client.DeviceFilter
	metricsCalls int
	deviceCalls  int
}

func (f *fakeSL1Provider) Metrics(ctx context.Context, org string) ([]sl1client.MetricDef, error) {
	f.mu.Lock()
	f.metricsCalls++
	f.mu.Unlock()
	if f.metricsDelay > 0 {
		select {
		case <-time.After(f.metricsDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.metricsErr != nil {
		return nil, f.metricsErr
	}
	return f.metrics[org], nil
}

func (f *fakeSL1Provider) Devices(_ context.Context, q sl1client.DeviceQuery) ([]sl1client.ClusterDevice, bool, error) {
	f.mu.Lock()
	f.deviceCalls++
	f.mu.Unlock()
	if f.devicesErr != nil {
		return nil, false, f.devicesErr
	}
	if f.listErr != nil {
		return nil, false, f.listErr
	}
	var out []sl1client.ClusterDevice
	for _, d := range f.devices {
		if q.Org != "" && d.OrgID != q.Org && !f.leakOrg {
			continue
		}
		if q.Name != "" && d.Name != q.Name {
			continue
		}
		if len(q.AppIDs) > 0 && !sl1Overlaps(f.aligned[d.ID], q.AppIDs) {
			continue
		}
		h := f.hier[d.ID]
		h.ID, h.Name, h.OrgID = d.ID, d.Name, d.OrgID
		out = append(out, h)
	}
	return out, f.truncate, nil
}

func sl1Overlaps(a, b []string) bool {
	for _, x := range a {
		for _, y := range b {
			if x == y {
				return true
			}
		}
	}
	return false
}

func (f *fakeSL1Provider) ListDevices(_ context.Context, flt sl1client.DeviceFilter) (sl1client.DevicePage, error) {
	f.mu.Lock()
	f.filters = append(f.filters, flt)
	f.mu.Unlock()
	if f.listErr != nil {
		return sl1client.DevicePage{}, f.listErr
	}
	var out []sl1client.Device
	for _, d := range f.devices {
		if flt.Org != "" && d.OrgID != flt.Org && !f.leakOrg {
			continue
		}
		if flt.Name != "" && d.Name != flt.Name {
			continue
		}
		if flt.NameContains != "" && !strings.Contains(d.Name, flt.NameContains) {
			continue
		}
		out = append(out, d)
	}
	total := len(out)
	if flt.Offset < len(out) {
		out = out[flt.Offset:]
	} else {
		out = nil
	}
	if flt.Limit > 0 && len(out) > flt.Limit {
		out = out[:flt.Limit]
	}
	return sl1client.DevicePage{Devices: out, TotalMatched: total}, nil
}

func (f *fakeSL1Provider) ClusterDevices(context.Context, string) (sl1client.Cluster, error) {
	return sl1client.Cluster{}, errors.New("no Kubernetes cluster in this fake")
}

func trialSL1() *fakeSL1Provider {
	return &fakeSL1Provider{
		fakeSL1: linuxDevice(),
		devices: []sl1client.Device{
			{ID: "1294", Name: "FL1-Linux-02", IP: "172.31.75.58", OrgID: "4"},
			{ID: "1295", Name: "FL1-Linux-03", IP: "172.31.75.59", OrgID: "4"},
			{ID: "9001", Name: "other-customer-db", IP: "10.0.0.9", OrgID: "41"},
		},
	}
}

// useSL1Provider makes accountID see scope, against src.
func useSL1Provider(t *testing.T, src *fakeSL1Provider, scope integrations.SL1Scope, cfgErr error) {
	t.Helper()
	useSL1(t, src.fakeSL1, nil)
	origCfg, origSrc := sl1AccountConfig, sl1NewProviderSource
	sl1AccountConfig = func(*security.RequestContext, string) (sl1client.Config, integrations.SL1Scope, error) {
		return sl1client.Config{Key: "int-1"}, scope, cfgErr
	}
	sl1NewProviderSource = func(sl1client.Config) sl1ProviderSource { return src }
	resetSL1BuilderCaches()
	t.Cleanup(func() { sl1AccountConfig, sl1NewProviderSource = origCfg, origSrc })
}

func resetSL1BuilderCaches() {
	sl1DeviceCacheMu.Lock()
	sl1DeviceCache = map[string]sl1DeviceCacheEntry{}
	sl1DeviceCacheMu.Unlock()
	sl1CatalogMu.Lock()
	sl1CatalogCache = map[string]sl1CatalogEntry{}
	sl1CatalogMu.Unlock()
	sl1GraphDeviceMu.Lock()
	sl1GraphDeviceCache = map[string]sl1GraphDeviceEntry{}
	sl1GraphDeviceMu.Unlock()
}

func sl1Ctx() *security.RequestContext {
	return security.NewRequestContextForTenantAdmin("tenant-1", slog.Default(), nil, nil)
}

func sl1Query(t *testing.T, queries map[string]string) OutputMetricQuery {
	t.Helper()
	out, err := (&SL1MetricSource{}).FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{
		AccountId: "acct-1", Queries: queries,
		StartTime: time.Unix(1793641200, 0).UnixMilli(), EndTime: time.Unix(1793642200, 0).UnixMilli(),
	})
	require.NoError(t, err)
	return out
}

func TestParseSL1Selector(t *testing.T) {
	sel, err := parseSL1Selector(` sl1{ device="FL1-Linux-02", app="Linux: CPU Performance",presentation="CPU Overall Usage %" } `)
	require.NoError(t, err)
	assert.Equal(t, sl1Selector{Metric: "sl1", Device: "FL1-Linux-02", App: "Linux: CPU Performance", Presentation: "CPU Overall Usage %"}, sel)
	assert.Equal(t, `sl1{device="FL1-Linux-02", app="Linux: CPU Performance", presentation="CPU Overall Usage %"}`, sel.String())

	sel, err = parseSL1Selector(`sl1{device="a \"b\"",presentation="x"}`)
	require.NoError(t, err)
	assert.Equal(t, `a "b"`, sel.Device)

	// SL1's own presentation names are metric names, spaces, %, parentheses and
	// colons included: the name is everything before the first "{".
	for q, want := range map[string]sl1Selector{
		`CPU Overall Usage %{device="FL1-Linux-02"}`: {Metric: "CPU Overall Usage %", Presentation: "CPU Overall Usage %", Device: "FL1-Linux-02"},
		`Load Average (5 min){device="x", parent_device="default", root_device="FL1-Open-Telemetry-Website", device_class="Deployment"}`: {
			Metric: "Load Average (5 min)", Presentation: "Load Average (5 min)", Device: "x",
			Parent: "default", Root: "FL1-Open-Telemetry-Website", Class: "Deployment"},
		`Logical Disk: % Disk Used{device="d", presentation="Logical Disk: % Disk Used"}`: {
			Metric: "Logical Disk: % Disk Used", Presentation: "Logical Disk: % Disk Used", Device: "d"},
		`CPU Utilization`: {Metric: "CPU Utilization", Presentation: "CPU Utilization"},
		`sl1`:             {Metric: "sl1"},
		`sl1{device="cart", parent_device="default", presentation="CPU"}`: {Metric: "sl1", Device: "cart", Parent: "default", Presentation: "CPU"},
		// PromQL also takes single quotes; \' is a quote inside them, " needs no escape.
		`CPU{device='web-01'}`:                 {Metric: "CPU", Presentation: "CPU", Device: "web-01"},
		`CPU{device='it\'s "db"', app='a\\b'}`: {Metric: "CPU", Presentation: "CPU", Device: `it's "db"`, App: `a\b`},
	} {
		got, err := parseSL1Selector(q)
		require.NoError(t, err, q)
		assert.Equal(t, want, got, q)
		again, err := parseSL1Selector(got.String())
		require.NoError(t, err, got.String())
		assert.Equal(t, got, again, "String round-trips: %s", got.String())
	}
	assert.Equal(t, `Load Average (5 min){device="x", parent_device="p"}`,
		sl1Selector{Metric: "Load Average (5 min)", Presentation: "Load Average (5 min)", Device: "x", Parent: "p"}.String())

	for q, want := range map[string]string{
		`rate(sl1{device="a"}[5m])`:                       "PromQL is not supported",
		`sum(container_cpu_usage_seconds_total)`:          "PromQL is not supported",
		`node_cpu_seconds_total{instance="x"}`:            "unknown label",
		`sl1{device=~"web.*"}`:                            "only exact matches",
		`sl1{device!="web"}`:                              "only exact matches",
		`CPU Utilization{device!="web"}`:                  "only exact matches",
		`sl1{device="a", device="b"}`:                     "twice",
		`sl1{device="a", index="2"}`:                      "unknown label",
		`CPU{device="a", presentation="Memory"}`:          "differs from the metric",
		`sl1{device=web}`:                                 "double or single quotes",
		`sl1{device='web}`:                                "unterminated",
		`sl1{device="web}`:                                "unterminated",
		`sl1{device="a"} or sl1{device="b"}`:              "expected label",
		`{device="a"}`:                                    "PromQL is not supported",
		``:                                                "PromQL is not supported",
		`sl1{device="a"}[5m]`:                             "PromQL is not supported",
		`max_over_time(sl1{device="a",presentation="x"})`: "PromQL is not supported",
	} {
		_, err := parseSL1Selector(q)
		require.Error(t, err, q)
		assert.Contains(t, err.Error(), want, q)
	}
}

func TestSL1Query_OwnerReadsAPresentation(t *testing.T) {
	useSL1Provider(t, trialSL1(), integrations.SL1Scope{All: true}, nil)
	out := sl1Query(t, map[string]string{"cpu": `sl1{device="FL1-Linux-02", presentation="CPU Overall Usage %"}`})
	require.Len(t, out.Results, 1)
	r := out.Results[0]
	require.Nil(t, r.Error)
	require.Len(t, r.Payload, 1)
	assert.Equal(t, []float64{40, 92, 81}, r.Payload[0].Values)
	assert.Equal(t, "1294", r.Payload[0].Metric["sl1_device_id"])
	assert.Contains(t, r.Note, "unit: %")
	assert.Contains(t, r.Note, "FL1-Linux-02 (id 1294)")
}

func TestSL1Query_UnitsComeFromTheCatalog(t *testing.T) {
	useSL1Provider(t, trialSL1(), integrations.SL1Scope{All: true}, nil)
	r := sl1Query(t, map[string]string{"mem": `sl1{device="FL1-Linux-02", presentation="Physical Memory Used"}`}).Results[0]
	require.Nil(t, r.Error)
	assert.Equal(t, 228636.0*1024, r.Payload[0].Values[0], "Linux memory is KB in SL1")
	assert.Contains(t, r.Note, "unit: bytes")
}

func TestSL1Query_UncataloguedUnitIsSL1sOwn(t *testing.T) {
	src := trialSL1()
	src.data["9000"] = sl1client.Series{"0": {1793641200: 3}}
	src.metrics = map[string][]sl1client.MetricDef{"4": {{AppName: "Linux: ICMP Performance", Label: "Inbound Echos", Units: "echos"}}}
	useSL1Provider(t, src, org4Scope(), nil)
	q := map[string]string{"in": `Inbound Echos{device="FL1-Linux-02"}`}

	r := sl1Query(t, q).Results[0]
	require.Nil(t, r.Error)
	assert.Equal(t, sl1UnitAsReported, r.Payload[0].Metric["unit"], "a query never waits for SL1's metric list")

	_, err := (&SL1MetricSource{}).FetchMetricList(sl1Ctx(), FetchMetricsListRequest{AccountId: "acct-1"})
	require.NoError(t, err)
	r = sl1Query(t, q).Results[0]
	require.Nil(t, r.Error)
	assert.Equal(t, "echos", r.Payload[0].Metric["unit"])
	assert.Contains(t, r.Note, "unit: echos")
}

func TestSL1Query_InstantKeepsTheLastSample(t *testing.T) {
	useSL1Provider(t, trialSL1(), integrations.SL1Scope{All: true}, nil)
	out, err := (&SL1MetricSource{}).FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{AccountId: "acct-1", Instant: true,
		Queries: map[string]string{"cpu": `sl1{device="FL1-Linux-02", presentation="CPU Overall Usage %"}`}})
	require.NoError(t, err)
	assert.Equal(t, []float64{81}, out.Results[0].Payload[0].Values)
}

func TestSL1Query_CustomerSeesOnlyItsOrganizations(t *testing.T) {
	src := trialSL1()
	useSL1Provider(t, src, integrations.SL1Scope{OrgIDs: []string{"4"}}, nil)
	ok := sl1Query(t, map[string]string{"cpu": `sl1{device="FL1-Linux-02", presentation="CPU Overall Usage %"}`}).Results[0]
	assert.Nil(t, ok.Error)
	for _, f := range src.filters {
		assert.Equal(t, "4", f.Org, "a customer's device lookups always name its organization")
	}

	refused := sl1Query(t, map[string]string{"db": `sl1{device="other-customer-db", presentation="CPU Overall Usage %"}`}).Results[0]
	require.NotNil(t, refused.Error)
	assert.Contains(t, *refused.Error, `no SL1 device named "other-customer-db" in this account's SL1 organizations`)
	assert.NotContains(t, *refused.Error, "41", "nothing about the other organization is revealed")
}

// SL1's organization filter is an optimisation; Nudgebee compares each device's
// own organization. A filter that matched "41" for "4" must not leak org 41.
func TestSL1Query_ALeakyOrganizationFilterIsCaughtHere(t *testing.T) {
	src := trialSL1()
	src.leakOrg = true
	useSL1Provider(t, src, integrations.SL1Scope{OrgIDs: []string{"4"}}, nil)
	r := sl1Query(t, map[string]string{"db": `sl1{device="other-customer-db", presentation="CPU Overall Usage %"}`}).Results[0]
	require.NotNil(t, r.Error)
	assert.Contains(t, *r.Error, "no SL1 device named")

	values, err := (&SL1MetricSource{}).FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "acct-1", Label: "device"})
	require.NoError(t, err)
	for _, v := range values {
		assert.NotEqual(t, "other-customer-db", v.Value)
	}
}

func TestSL1Query_AccountWithoutSL1IsRefusedWhole(t *testing.T) {
	useSL1Provider(t, trialSL1(), integrations.SL1Scope{}, integrations.ErrSL1NoOrganizations)
	_, err := (&SL1MetricSource{}).FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{AccountId: "acct-1",
		Queries: map[string]string{"cpu": `sl1{device="FL1-Linux-02", presentation="CPU Overall Usage %"}`}})
	assert.ErrorIs(t, err, integrations.ErrSL1NoOrganizations)
}

func TestSL1Query_PerKeyErrorsNameWhatExists(t *testing.T) {
	src := trialSL1()
	src.devices = append(src.devices, sl1client.Device{ID: "77", Name: "FL1-Linux-02", OrgID: "4"})
	useSL1Provider(t, src, integrations.SL1Scope{All: true}, nil)

	out := sl1Query(t, map[string]string{
		"dup":     `sl1{device="FL1-Linux-02", presentation="CPU Overall Usage %"}`,
		"missing": `sl1{device="FL1-Linux", presentation="CPU Overall Usage %"}`,
		"promql":  `rate(x[5m])`,
	})
	errs := map[string]string{}
	for _, r := range out.Results {
		require.NotNil(t, r.Error, r.QueryKey)
		errs[r.QueryKey] = *r.Error
	}
	assert.Contains(t, errs["dup"], "2 SL1 devices are named")
	assert.Contains(t, errs["missing"], "similar names: FL1-Linux-02, FL1-Linux-03")
	assert.Contains(t, errs["promql"], "PromQL is not supported")
}

func TestSL1Query_UnknownPresentationListsTheDevicesOwn(t *testing.T) {
	useSL1Provider(t, trialSL1(), integrations.SL1Scope{All: true}, nil)
	r := sl1Query(t, map[string]string{"x": `sl1{device="FL1-Linux-02", presentation="Disk Busy %"}`}).Results[0]
	require.NotNil(t, r.Error)
	assert.Contains(t, *r.Error, "CPU Overall Usage %")
	assert.NotContains(t, *r.Error, "Processes", "a presentation with no data is not offered")
}

func TestSL1Query_LimitsAndRefusals(t *testing.T) {
	useSL1Provider(t, trialSL1(), integrations.SL1Scope{All: true}, nil)
	src := &SL1MetricSource{}
	five := map[string]string{"a": "sl1{}", "b": "sl1{}", "c": "sl1{}", "d": "sl1{}", "e": "sl1{}"}
	_, err := src.FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{AccountId: "acct-1", Queries: five})
	assert.ErrorContains(t, err, "at most 4")

	out, err := src.FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{AccountId: "acct-1",
		Queries: map[string]string{"a": `sl1{device="x"}`}, Labels: map[string]string{"ns": "a"}})
	require.NoError(t, err)
	assert.Contains(t, *out.Results[0].Error, `unknown label "ns"`, "a label SL1 does not have is refused, not ignored")

	out, err = src.FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{AccountId: "acct-1", Queries: map[string]string{"a": `sl1{presentation="CPU Overall Usage %"}`}})
	require.NoError(t, err)
	assert.Contains(t, *out.Results[0].Error, "device is required")

	_, err = src.WrapAggregate(`sl1{device="x"}`, "sum")
	assert.Error(t, err)
	expr, err := src.WrapAggregate(`sl1{device="x"}`, "")
	assert.NoError(t, err)
	assert.Equal(t, `sl1{device="x"}`, expr)
	assert.Equal(t, []string{"_eq"}, src.GetSupportedOperators(), "the Builder offers = and asks for values after it")
}

func TestSL1Query_WindowIsClippedToRawRetention(t *testing.T) {
	useSL1Provider(t, trialSL1(), integrations.SL1Scope{All: true}, nil)
	end := time.Unix(1793642200, 0)
	out, err := (&SL1MetricSource{}).FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{AccountId: "acct-1",
		StartTime: end.Add(-72 * time.Hour).UnixMilli(), EndTime: end.UnixMilli(),
		Queries: map[string]string{"cpu": `sl1{device="FL1-Linux-02", presentation="CPU Overall Usage %"}`}})
	require.NoError(t, err)
	assert.Contains(t, out.Results[0].Note, "cut to the last 24 h")
}

func TestSL1Query_ARejectedCredentialPausesTheIntegration(t *testing.T) {
	src := trialSL1()
	src.listErr = &sl1client.HTTPError{Status: 401, Msg: "SL1 rejected the credentials (401)."}
	useSL1Provider(t, src, integrations.SL1Scope{All: true}, nil)
	r := sl1Query(t, map[string]string{"cpu": `sl1{device="FL1-Linux-02", presentation="CPU Overall Usage %"}`}).Results[0]
	require.NotNil(t, r.Error)
	_, err := (&SL1MetricSource{}).FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{AccountId: "acct-2",
		Queries: map[string]string{"cpu": `sl1{device="FL1-Linux-02", presentation="CPU Overall Usage %"}`}})
	assert.ErrorContains(t, err, "paused calls")
}

func TestSL1LabelValues(t *testing.T) {
	useSL1Provider(t, trialSL1(), integrations.SL1Scope{OrgIDs: []string{"4"}}, nil)
	src := &SL1MetricSource{}

	devices, err := src.FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "acct-1", Label: "device",
		Request: map[string]any{"filter": "Linux"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"FL1-Linux-02", "FL1-Linux-03"}, sl1Values(devices))

	apps, err := src.FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "acct-1", Label: "app",
		Request: map[string]any{"metric_name": `sl1{device="FL1-Linux-02"}`}})
	require.NoError(t, err)
	assert.Equal(t, []string{"Linux: CPU Performance", "Linux: Memory Performance", "Linux: System Load Performance", "Linux: ICMP Performance"}, sl1Values(apps))

	pres, err := src.FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "acct-1", Label: "presentation",
		Request: map[string]any{"metric_name": "FL1-Linux-02"}})
	require.NoError(t, err)
	assert.Contains(t, sl1Values(pres), "Physical Memory Used")
	assert.NotContains(t, sl1Values(pres), "Processes")

	_, err = src.FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "acct-1", Label: "presentation"})
	assert.ErrorContains(t, err, "name the device")
	_, err = src.FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "acct-1", Label: "instance"})
	assert.Error(t, err)
}

func TestSL1LabelValues_DevicesArePagedAndCapped(t *testing.T) {
	src := trialSL1()
	src.devices = nil
	for i := 0; i < 700; i++ {
		src.devices = append(src.devices, sl1client.Device{ID: string(rune('a' + i%26)), Name: "dev-" + strings.Repeat("x", i/26) + string(rune('a'+i%26)), OrgID: "4"})
	}
	useSL1Provider(t, src, integrations.SL1Scope{All: true}, nil)
	values, err := (&SL1MetricSource{}).FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "acct-1", Label: "device"})
	require.NoError(t, err)
	assert.Len(t, values, sl1client.MaxDeviceLimit)
	assert.Contains(t, values[len(values)-1].Attributes["truncated"], "narrow with filter")
}

func sl1Values(vs []OutputMetricsLabelValues) []string {
	out := make([]string, 0, len(vs))
	for _, v := range vs {
		out = append(out, v.Value)
	}
	return out
}

func TestSL1ServesOnlyAsExplicitDefault(t *testing.T) {
	assert.True(t, servesOnlyAsExplicitDefault("sciencelogic", "metrics"), "a linked customer account must not be moved onto SL1 by elimination")
	assert.True(t, isSupportedTelemetryProvider("sciencelogic", "user", "metrics"))
	src, err := getMetricsSource("sciencelogic", "user")
	require.NoError(t, err)
	assert.IsType(t, &SL1MetricSource{}, src)
	assert.True(t, allProviderCaps["sciencelogic"].SupportsRawQuery)
}

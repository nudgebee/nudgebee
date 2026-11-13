package observability

import (
	"context"
	"log/slog"
	"testing"
	"time"

	"nudgebee/services/integrations"
	"nudgebee/services/integrations/sl1client"
	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// builderSL1 is the trial's organization 4 as the Builder sees it: a Linux host, a
// Windows VM, and a Deployment name used in two namespaces, plus the same name in
// organization 41, which the customer account must never see.
func builderSL1() *fakeSL1Provider {
	src := trialSL1()
	src.devices = []sl1client.Device{
		{ID: "1294", Name: "FL1-Linux-02", OrgID: "4"},
		{ID: "500", Name: "DC2-WIN01", OrgID: "4"},
		{ID: "446", Name: "cart", OrgID: "4"},
		{ID: "447", Name: "cart", OrgID: "4"},
		{ID: "9446", Name: "cart", OrgID: "41"},
	}
	src.hier = map[string]sl1client.ClusterDevice{
		"1294": {Class: "Linux", Kind: "Ubuntu"},
		"500":  {Class: "VMware", Kind: "Virtual Machine", Parent: "Demo", Root: "VMware Root Device"},
		"446":  {Class: "Kubernetes", Kind: "Deployment", Parent: "default", Root: "FL1-Open-Telemetry-Website"},
		"447":  {Class: "Kubernetes", Kind: "Deployment", Parent: "shop", Root: "FL1-Open-Telemetry-Website"},
		"9446": {Class: "Kubernetes", Kind: "Deployment", Parent: "default", Root: "other-cluster"},
	}
	src.aligned = map[string][]string{
		"1294": {"A295"}, "500": {"B100"}, "446": {"K8C"}, "447": {"K8C"}, "9446": {"K8C"},
	}
	src.metrics = map[string][]sl1client.MetricDef{
		"4": {
			{AppID: "K8C", AppName: "Kubernetes: Controller Pod Performance", Label: "CPU", Units: "cores"},
			{AppID: "A295", AppName: "Linux: CPU Performance", Label: "CPU Overall Usage %", Units: "%"},
			{AppID: "E1", AppName: "AWS: EC2 Instance Performance", Label: "CPU Utilization", Units: "%"},
			{AppID: "B100", AppName: "Microsoft: Windows Server CPU Performance", Label: "CPU Utilization"},
		},
	}
	return src
}

func org4Scope() integrations.SL1Scope { return integrations.SL1Scope{OrgIDs: []string{"4"}} }

func TestSL1MetricList_IsSL1sOwnNamesOncePerName(t *testing.T) {
	src := builderSL1()
	useSL1Provider(t, src, org4Scope(), nil)
	list, err := (&SL1MetricSource{}).FetchMetricList(sl1Ctx(), FetchMetricsListRequest{AccountId: "acct-1"})
	require.NoError(t, err)

	names := make([]string, 0, len(list))
	byName := map[string]OutputMetrics{}
	for _, m := range list {
		names = append(names, m.Metric)
		byName[m.Metric] = m
	}
	assert.Equal(t, []string{"CPU", "CPU Overall Usage %", "CPU Utilization", "sl1"}, names, "no renaming, one entry per name, the sl1 form last")
	assert.Equal(t, []string{"AWS: EC2 Instance Performance", "Microsoft: Windows Server CPU Performance"}, byName["CPU Utilization"].Attributes["apps"])
	assert.Equal(t, "%", byName["CPU Utilization"].Attributes["unit"])
	assert.Equal(t, "cores", byName["CPU"].Attributes["unit"])
	assert.NotContains(t, byName["CPU"].Attributes, "note")

	_, err = (&SL1MetricSource{}).FetchMetricList(sl1Ctx(), FetchMetricsListRequest{AccountId: "acct-1"})
	require.NoError(t, err)
	assert.Equal(t, 1, src.metricsCalls, "SL1's metric list is cached per integration and organization")
}

// A metric list SL1 will not give must not stop alert evidence: the catalog's
// presentation names stand in, and no breaker opens.
func TestSL1MetricList_FallsBackWithoutPausingSL1(t *testing.T) {
	src := builderSL1()
	src.metricsErr = context.DeadlineExceeded
	useSL1Provider(t, src, org4Scope(), nil)
	list, err := (&SL1MetricSource{}).FetchMetricList(sl1Ctx(), FetchMetricsListRequest{AccountId: "acct-1"})
	require.NoError(t, err)
	byName := map[string]OutputMetrics{}
	for _, m := range list {
		byName[m.Metric] = m
	}
	require.Contains(t, byName, "CPU Overall Usage %", "the catalog's SL1 presentation names stand in")
	assert.Contains(t, byName["CPU Overall Usage %"].Attributes["note"], "could not be read")
	assert.Equal(t, "%", byName["CPU Overall Usage %"].Attributes["unit"])
	assert.False(t, sl1Breakers.isOpen("int-1", "acct-1", sl1Now()), "the metric list never opens the breaker")

	r := sl1Query(t, map[string]string{"cpu": `CPU Overall Usage %{device="FL1-Linux-02"}`}).Results[0]
	assert.Nil(t, r.Error, "queries keep working")
}

func TestSL1Query_NativeNamesAndBuilderFilters(t *testing.T) {
	useSL1Provider(t, builderSL1(), org4Scope(), nil)
	r := sl1Query(t, map[string]string{"cpu": `CPU Overall Usage %{device="FL1-Linux-02"}`}).Results[0]
	require.Nil(t, r.Error)
	assert.Equal(t, []float64{40, 92, 81}, r.Payload[0].Values)

	src := &SL1MetricSource{}
	out, err := src.FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{AccountId: "acct-1",
		Queries:       map[string]string{"cpu": "CPU Overall Usage %"},
		LabelMatchers: []LabelMatcher{{Label: "device", Operator: "_eq", Value: "FL1-Linux-02"}}})
	require.NoError(t, err)
	require.Nil(t, out.Results[0].Error)
	assert.Equal(t, "1294", out.Results[0].Payload[0].Metric["sl1_device_id"])

	out, err = src.FetchMetricsQuery(sl1Ctx(), FetchMetricsRequest{AccountId: "acct-1",
		Queries:       map[string]string{"cpu": "CPU Overall Usage %"},
		LabelMatchers: []LabelMatcher{{Label: "device", Operator: "_neq", Value: "FL1-Linux-02"}}})
	require.NoError(t, err)
	assert.Contains(t, *out.Results[0].Error, "exact matches only")
}

func TestSL1GetQuery_RendersTheBuilderPicks(t *testing.T) {
	src := &SL1MetricSource{}
	get := func(metric string, matchers ...LabelMatcher) (string, error) {
		return src.GetQuery(sl1Ctx(), FetchMetricsRequest{Queries: map[string]string{"k": metric}, LabelMatchers: matchers})
	}
	q, err := get("CPU", LabelMatcher{Label: "device", Operator: "_eq", Value: "cart"}, LabelMatcher{Label: "parent_device", Operator: "_eq", Value: "default"})
	require.NoError(t, err)
	assert.Equal(t, `CPU{device="cart", parent_device="default"}`, q)

	q, err = get("sl1", LabelMatcher{Label: "device", Operator: "_eq", Value: "x"}, LabelMatcher{Label: "presentation", Operator: "_eq", Value: "CPU"})
	require.NoError(t, err)
	assert.Equal(t, `sl1{device="x", presentation="CPU"}`, q)

	q, err = get("CPU Utilization")
	require.NoError(t, err)
	assert.Equal(t, `CPU Utilization{}`, q, "a metric with no filters yet still renders")

	_, err = get("CPU", LabelMatcher{Label: "device", Operator: "_regex", Value: "c.*"})
	assert.ErrorContains(t, err, "exact matches only")
	_, err = get(`CPU{device="a"}`, LabelMatcher{Label: "device", Operator: "_eq", Value: "b"})
	assert.ErrorContains(t, err, "twice")
	_, err = get("CPU", LabelMatcher{Label: "namespace", Operator: "_eq", Value: "b"})
	assert.ErrorContains(t, err, "unknown label")
}

func TestSL1ResolveDevice_TheHierarchyTellsSharedNamesApart(t *testing.T) {
	useSL1Provider(t, builderSL1(), org4Scope(), nil)

	r := sl1Query(t, map[string]string{"q": `CPU Overall Usage %{device="cart"}`}).Results[0]
	require.NotNil(t, r.Error)
	assert.Contains(t, *r.Error, `2 SL1 devices are named "cart"`)
	assert.Contains(t, *r.Error, `id 446 (device_class="Deployment", parent_device="default"`)
	assert.Contains(t, *r.Error, "add parent_device to pick one")
	assert.NotContains(t, *r.Error, "9446", "the other organization's device is never named")

	r = sl1Query(t, map[string]string{"q": `CPU Overall Usage %{device="cart", parent_device="shop"}`}).Results[0]
	require.Nil(t, r.Error)
	assert.Equal(t, "447", r.Payload[0].Metric["sl1_device_id"])

	r = sl1Query(t, map[string]string{"q": `sl1{device="cart", parent_device="default", presentation="CPU Overall Usage %"}`}).Results[0]
	require.Nil(t, r.Error, "the sl1 form takes the same labels")
	assert.Equal(t, "446", r.Payload[0].Metric["sl1_device_id"])

	r = sl1Query(t, map[string]string{"q": `CPU Overall Usage %{device="cart", parent_device="nowhere"}`}).Results[0]
	require.NotNil(t, r.Error)
	assert.Contains(t, *r.Error, `no SL1 device named "cart" with parent_device="nowhere"`)
}

func TestSL1LabelValues_AppsOfADeviceAreSorted(t *testing.T) {
	src := builderSL1()
	src.index = append([]sl1client.Presentation{
		{App: "Z: CPU", Name: "CPU Overall Usage %", ID: "7000", DataFound: true, CollectionEnabled: true},
	}, src.index...)
	useSL1Provider(t, src, org4Scope(), nil)
	out, err := (&SL1MetricSource{}).FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "acct-1", Label: "app",
		Request: map[string]any{"metric_name": "CPU Overall Usage %",
			"label_matchers": []any{map[string]any{"label": "device", "operator": "_eq", "value": "FL1-Linux-02"}}}})
	require.NoError(t, err)
	assert.Equal(t, []string{"Linux: CPU Performance", "Z: CPU"}, sl1Values(out))
}

func TestSL1LabelValues_ForANativeMetric(t *testing.T) {
	useSL1Provider(t, builderSL1(), org4Scope(), nil)
	src := &SL1MetricSource{}
	values := func(label, metric string, matchers ...map[string]any) []OutputMetricsLabelValues {
		t.Helper()
		req := map[string]any{"metric_name": metric}
		if len(matchers) > 0 {
			raw := make([]any, 0, len(matchers))
			for _, m := range matchers {
				raw = append(raw, m)
			}
			req["label_matchers"] = raw
		}
		out, err := src.FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "acct-1", Label: label, Request: req})
		require.NoError(t, err, label)
		return out
	}

	devices := values("device", "CPU")
	assert.Equal(t, []string{"cart"}, sl1Values(devices), "only devices collecting the metric, in the account's organizations")
	assert.Equal(t, 2, devices[0].Attributes["devices"])

	shop := values("device", "CPU", map[string]any{"label": "parent_device", "operator": "_eq", "value": "shop"})
	require.Len(t, shop, 1)
	assert.Equal(t, "447", shop[0].Attributes["sl1_device_id"])

	assert.Equal(t, []string{"default", "shop"}, sl1Values(values("parent_device", "CPU")))
	assert.Equal(t, []string{"FL1-Open-Telemetry-Website"}, sl1Values(values("root_device", "CPU")))
	assert.Equal(t, []string{"Virtual Machine"}, sl1Values(values("device_class", "CPU Utilization")))
	assert.Equal(t, []string{"AWS: EC2 Instance Performance", "Microsoft: Windows Server CPU Performance"}, sl1Values(values("app", "CPU Utilization")))
	assert.Equal(t, []string{"Linux: CPU Performance"}, sl1Values(values("app", "CPU Overall Usage %",
		map[string]any{"label": "device", "operator": "_eq", "value": "FL1-Linux-02"})))

	_, err := src.FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "acct-1", Label: "device",
		Request: map[string]any{"metric_name": "Bogus"}})
	assert.ErrorContains(t, err, `collects no metric named "Bogus"`)

	legacy := values("device", "")
	assert.Contains(t, sl1Values(legacy), "FL1-Linux-02", "the sl1 form still lists every visible device")
}

func TestSL1Labels_NativeMetricsGetTheHierarchy(t *testing.T) {
	src := &SL1MetricSource{}
	native, err := src.FetchMetricsLabels(sl1Ctx(), FetchMetricLabelsRequest{MetricName: "CPU Overall Usage %"})
	require.NoError(t, err)
	legacy, err := src.FetchMetricsLabels(sl1Ctx(), FetchMetricLabelsRequest{MetricName: "sl1"})
	require.NoError(t, err)
	labels := func(ls []OutputMetricLabels) []string {
		out := make([]string, 0, len(ls))
		for _, l := range ls {
			out = append(out, l.Label)
		}
		return out
	}
	assert.Equal(t, []string{"device", "app", "parent_device", "root_device", "device_class"}, labels(native))
	assert.Equal(t, []string{"device", "app", "presentation"}, labels(legacy))
}

// The Builder sends label_matchers with every value lookup, through the service's
// gate; SL1 must take them, on the native and the sl1-form paths alike.
func TestSL1LabelValues_TheServicePassesMatchersThrough(t *testing.T) {
	useSL1Provider(t, builderSL1(), org4Scope(), nil)
	orig := metricsSourceForAccount
	metricsSourceForAccount = func(*security.RequestContext, string, string, string) (MetricSource, error) {
		return &SL1MetricSource{}, nil
	}
	t.Cleanup(func() { metricsSourceForAccount = orig })
	lookup := func(label, metric string, matchers ...map[string]any) ([]OutputMetricsLabelValues, error) {
		raw := make([]any, 0, len(matchers))
		for _, m := range matchers {
			raw = append(raw, m)
		}
		return FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "acct-1", MetricProvider: "sciencelogic", Label: label,
			Request: map[string]any{"metric_name": metric, "label_matchers": raw}})
	}

	shop, err := lookup("device", "CPU", map[string]any{"label": "parent_device", "operator": "_eq", "value": "shop"})
	require.NoError(t, err)
	require.Len(t, shop, 1)
	assert.Equal(t, "447", shop[0].Attributes["sl1_device_id"])

	apps, err := lookup("app", "CPU Overall Usage %", map[string]any{"label": "device", "operator": "_eq", "value": "FL1-Linux-02"})
	require.NoError(t, err)
	assert.Equal(t, []string{"Linux: CPU Performance"}, sl1Values(apps))

	legacy, err := lookup("presentation", "", map[string]any{"label": "device", "operator": "_eq", "value": "FL1-Linux-02"},
		map[string]any{"label": "app", "operator": "_eq", "value": "Linux: Memory Performance"})
	require.NoError(t, err, "the sl1 form takes its device and app from the filters too")
	assert.ElementsMatch(t, []string{"Physical Memory Used", "Physical Memory Utilization"}, sl1Values(legacy))

	byParent, err := lookup("device", "", map[string]any{"label": "parent_device", "operator": "_eq", "value": "default"})
	require.NoError(t, err)
	assert.Equal(t, []string{"cart"}, sl1Values(byParent), "the sl1 form's device list is filtered too")

	_, err = lookup("device", "CPU", map[string]any{"label": "parent_device", "operator": "_neq", "value": "shop"})
	assert.ErrorContains(t, err, "exact matches only", "a filter SL1 cannot apply is refused, not ignored")
	_, err = lookup("device", "CPU", map[string]any{"label": "namespace", "operator": "_eq", "value": "shop"})
	assert.ErrorContains(t, err, `"namespace" is not one`)
}

// A slow device read must not pause SL1 for alert evidence: drop-downs never open
// a breaker, and the query path only for a refused credential.
func TestSL1DeviceReads_LeaveTheBreakerClosedOnTimeouts(t *testing.T) {
	src := builderSL1()
	src.devicesErr = context.DeadlineExceeded
	useSL1Provider(t, src, org4Scope(), nil)

	_, err := (&SL1MetricSource{}).FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "acct-1", Label: "device",
		Request: map[string]any{"metric_name": "CPU"}})
	require.Error(t, err)
	assert.False(t, sl1Breakers.isOpen("int-1", "acct-1", sl1Now()))

	r := sl1Query(t, map[string]string{"q": `CPU Overall Usage %{device="cart"}`}).Results[0]
	require.NotNil(t, r.Error, "two devices named cart need the hierarchy, which timed out")
	assert.False(t, sl1Breakers.isOpen("int-1", "acct-1", sl1Now()), "a slow hierarchy read does not pause the account")

	src.devicesErr = &sl1client.HTTPError{Status: 401, Msg: "SL1 rejected the credentials (401)."}
	r = sl1Query(t, map[string]string{"q": `CPU Overall Usage %{device="cart"}`}).Results[0]
	require.NotNil(t, r.Error)
	assert.True(t, sl1Breakers.isOpen("int-1", "acct-2", sl1Now()), "a refused credential still pauses the integration")
}

// A caller that gives up must not leave its cancellation cached as SL1's answer.
func TestSL1MetricList_ACancelledCallerDoesNotPoisonTheCache(t *testing.T) {
	src := builderSL1()
	src.metricsDelay = 50 * time.Millisecond
	useSL1Provider(t, src, org4Scope(), nil)
	session := &sl1Session{cfg: sl1client.Config{Key: "int-1"}, scope: org4Scope(), src: src, account: "acct-1", logger: slog.Default(), lookupOnly: true}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := session.metricCatalog(cancelled)
	require.ErrorIs(t, err, context.Canceled)

	defs, err := session.metricCatalog(context.Background())
	require.NoError(t, err, "the next caller gets SL1's answer, not the first caller's cancellation")
	assert.Len(t, defs, 4)
	assert.Equal(t, 1, src.metricsCalls, "the detached fill is shared")
}

func TestSL1LabelValues_AnEmptyAnswerFromACutListSaysSo(t *testing.T) {
	src := builderSL1()
	src.truncate = true
	useSL1Provider(t, src, org4Scope(), nil)
	_, err := (&SL1MetricSource{}).FetchMetricLabelValues(sl1Ctx(), FetchMetricsLabelValueRequest{AccountId: "acct-1", Label: "device",
		Request: map[string]any{"metric_name": "CPU", "label_matchers": []any{map[string]any{"label": "parent_device", "operator": "_eq", "value": "nowhere"}}}})
	assert.ErrorContains(t, err, "none of the first 2000 matched")
}

func TestParseSL1Selector_EscapesRoundTrip(t *testing.T) {
	for _, v := range []string{"a\tb", "line1\nline2", `quote " and \ backslash`, "naïve-host"} {
		sel := sl1Selector{Metric: "CPU", Presentation: "CPU", Device: v, Parent: v}
		got, err := parseSL1Selector(sel.String())
		require.NoError(t, err, sel.String())
		assert.Equal(t, sel, got, sel.String())
	}
	_, err := parseSL1Selector(`CPU{device="a\%b"}`)
	assert.ErrorContains(t, err, "invalid escape")
}

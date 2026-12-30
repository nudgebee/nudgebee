package observability

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"nudgebee/services/integrations/site24x7client"
)

func TestS247MatchMonitor(t *testing.T) {
	monitors := []site24x7client.Monitor{
		{ID: "1", Name: "web-01", Type: "SERVER", Hostname: "web-01", IP: "192.0.2.4"},
		{ID: "2", Name: "db-01", Type: "SERVER", Hostname: "db-01.corp.example", IP: "192.0.2.5"},
		{ID: "3", Name: "db-02", Type: "SERVER", Hostname: "db-02", IP: "192.0.2.5"}, // shares db-01's IP
		{ID: "4", Name: "web-01", Type: "URL"},
	}
	cases := []struct {
		name string
		id   s247Identity
		want string
		why  string
	}{
		{"by IP", s247Identity{IP: "192.0.2.4"}, "1", ""},
		{"an ambiguous IP falls through to the hostname", s247Identity{IP: "192.0.2.5", Hostname: "db-02"}, "3", ""},
		{"short name equals the fully qualified one", s247Identity{Hostname: "DB-01"}, "2", ""},
		{"two domains are two machines", s247Identity{Hostname: "db-01.other.example"}, "", "no Site24x7 server monitor matches hostname db-01.other.example"},
		{"display name, servers only", s247Identity{Name: "web-01"}, "1", ""},
		{"ambiguous everywhere", s247Identity{IP: "192.0.2.5"}, "", "more than one Site24x7 server monitor matches this VM (monitor ids 2, 3)"},
		{"nothing to look up", s247Identity{}, "", "this VM carries no IP address or hostname to look up in Site24x7"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := s247MatchMonitor(monitors, c.id)
			if c.want != "" {
				require.True(t, m.Found, m.Reason)
				assert.Equal(t, c.want, m.Monitor.ID)
				return
			}
			assert.False(t, m.Found)
			assert.Contains(t, m.Reason, c.why)
		})
	}
}

func TestParseS247Selector(t *testing.T) {
	sel, err := parseS247Selector(`CPUUSEDPERCENT{monitor="web-portal-01"}`)
	require.NoError(t, err)
	assert.Equal(t, "CPUUSEDPERCENT", sel.Metric)
	assert.Equal(t, map[string]string{"monitor": "web-portal-01"}, sel.Labels)

	refused := map[string]string{
		`sum(CPUUSEDPERCENT{monitor="a"})`:    "PromQL functions",
		`rate(CPUUSEDPERCENT[5m])`:            "PromQL functions",
		`CPUUSEDPERCENT{monitor!="a"}`:        "exact matches only",
		`CPUUSEDPERCENT{monitor=~"a.*"}`:      "exact matches only",
		`RESPONSETIME{monitor="a"}`:           `no metric "RESPONSETIME"`,
		`CPUUSEDPERCENT{namespace="default"}`: `"namespace" is not one`,
		`container_cpu_usage_seconds_total{}`: "no metric",
		``:                                    "one selector on one monitor",
	}
	for q, want := range refused {
		_, err := parseS247Selector(q)
		require.Error(t, err, q)
		assert.Contains(t, err.Error(), want, q)
	}
}

func TestS247Selector_WithMatchers(t *testing.T) {
	sel, _ := parseS247Selector(`MEMUSEDPERCENT{}`)
	out, err := sel.withMatchers([]LabelMatcher{{Label: "ip", Operator: "_eq", Value: "192.0.2.4"}}, nil)
	require.NoError(t, err)
	assert.Equal(t, `MEMUSEDPERCENT{ip="192.0.2.4"}`, out.String())

	_, err = sel.withMatchers([]LabelMatcher{{Label: "ip", Operator: "_neq", Value: "x"}}, nil)
	assert.ErrorContains(t, err, "exact matches only")

	withMon, _ := parseS247Selector(`MEMUSEDPERCENT{monitor="a"}`)
	_, err = withMon.withMatchers(nil, map[string]string{"monitor": "b"})
	assert.ErrorContains(t, err, "given twice")
}

func TestS247Resolve(t *testing.T) {
	monitors := []site24x7client.Monitor{
		{ID: "1", Name: "web-01", Type: "SERVER", Hostname: "web-01", IP: "192.0.2.4"},
		{ID: "2", Name: "twin", Type: "SERVER", IP: "192.0.2.8"},
		{ID: "3", Name: "twin", Type: "SERVER", IP: "192.0.2.9"},
		{ID: "4", Name: "portal", Type: "URL"},
	}
	sel := func(q string) s247Selector { s, err := parseS247Selector(q); require.NoError(t, err); return s }

	m, err := s247Resolve(monitors, sel(`CPUUSEDPERCENT{ip="192.0.2.4"}`))
	require.NoError(t, err)
	assert.Equal(t, "1", m.ID)

	m, err = s247Resolve(monitors, sel(`CPUUSEDPERCENT{monitor="WEB-01", monitor_id="1"}`))
	require.NoError(t, err)
	assert.Equal(t, "1", m.ID)

	_, err = s247Resolve(monitors, sel(`CPUUSEDPERCENT{monitor="twin"}`))
	assert.ErrorContains(t, err, `2 Site24x7 monitors are named "twin" (monitor ids 2, 3); name one with monitor_id`)

	_, err = s247Resolve(monitors, sel(`CPUUSEDPERCENT{monitor="portal"}`))
	assert.ErrorContains(t, err, "portal is a URL monitor")

	_, err = s247Resolve(monitors, sel(`CPUUSEDPERCENT{monitor="web-01", monitor_id="2"}`))
	assert.ErrorContains(t, err, "name different Site24x7 monitors")

	_, err = s247Resolve(monitors, sel(`CPUUSEDPERCENT{monitor="no-such"}`))
	assert.ErrorContains(t, err, `no Site24x7 monitor is named "no-such"`)

	_, err = s247Resolve(monitors, sel(`CPUUSEDPERCENT{}`))
	assert.ErrorContains(t, err, "name the monitor")
}

func TestSite24x7MetricSource_FetchMetricsQuery(t *testing.T) {
	h := useS247Metrics(t)
	src := &Site24x7MetricSource{}
	end := h.now
	out, err := src.FetchMetricsQuery(s247TestCtx(), FetchMetricsRequest{
		AccountId: "acc-1",
		Queries: map[string]string{
			"a": `CPUUSEDPERCENT{monitor="web-portal-01"}`,
			"b": `CPUUSEDPERCENT{monitor="customer-portal"}`,
			"c": `CPUUSEDPERCENT{monitor!="x"}`,
		},
		StartTime: end.Add(-time.Hour).UnixMilli(),
		EndTime:   end.UnixMilli(),
	})
	require.NoError(t, err)
	require.Len(t, out.Results, 3)
	a := out.Results[0]
	require.Nil(t, a.Error)
	require.Len(t, a.Payload, 1)
	assert.Equal(t, "web-portal-01", a.Payload[0].Metric["monitor"])
	assert.Equal(t, "192.0.2.4", a.Payload[0].Metric["ip"])
	assert.Equal(t, "%", a.Payload[0].Metric["unit"])
	assert.NotEmpty(t, a.Payload[0].Values)
	require.NotNil(t, out.Results[1].Error, "a URL monitor is an error, not an empty success")
	assert.Contains(t, *out.Results[1].Error, "URL monitor")
	require.NotNil(t, out.Results[2].Error)

	// A seven-day window is read hourly.
	h.api.spans = nil
	out, err = src.FetchMetricsQuery(s247TestCtx(), FetchMetricsRequest{
		AccountId: "acc-1", Queries: map[string]string{"a": `CPUUSEDPERCENT{monitor_id="91234000000007007"}`},
		StartTime: end.Add(-7 * 24 * time.Hour).UnixMilli(), EndTime: end.UnixMilli(),
	})
	require.NoError(t, err)
	assert.Contains(t, out.Results[0].Note, "hourly")
	spans := h.api.seriesSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, 8*24*time.Hour, spans[0][1].Sub(spans[0][0]), "widened to whole UTC days")

	_, err = src.FetchMetricsQuery(s247TestCtx(), FetchMetricsRequest{AccountId: "acc-1", Queries: map[string]string{"1": "a", "2": "b", "3": "c", "4": "d", "5": "e"}})
	assert.ErrorContains(t, err, "at most 4")
}

func TestSite24x7MetricSource_InstantIsTheNewestSample(t *testing.T) {
	h := useS247Metrics(t)
	out, err := (&Site24x7MetricSource{}).FetchMetricsQuery(s247TestCtx(), FetchMetricsRequest{
		AccountId: "acc-1", Queries: map[string]string{"a": `MEMUSEDPERCENT{host="web-portal-01"}`}, Instant: true, EndTime: h.now.UnixMilli(),
	})
	require.NoError(t, err)
	require.Len(t, out.Results[0].Payload, 1)
	assert.Len(t, out.Results[0].Payload[0].Values, 1)
}

func TestSite24x7MetricSource_LabelValues(t *testing.T) {
	useS247Metrics(t)
	src := &Site24x7MetricSource{}
	values := func(label string, request map[string]any) []string {
		out, err := src.FetchMetricLabelValues(s247TestCtx(), FetchMetricsLabelValueRequest{AccountId: "acc-1", Label: label, Request: request})
		require.NoError(t, err)
		var vs []string
		for _, v := range out {
			vs = append(vs, v.Value)
		}
		return vs
	}
	assert.Equal(t, []string{"db-claims-01", "web-portal-01"}, values("monitor", nil), "server monitors only")
	assert.Equal(t, []string{"web-portal-01"}, values("monitor", map[string]any{
		"label_matchers": []any{map[string]any{"label": "ip", "operator": "_eq", "value": "192.0.2.4"}},
	}))
	assert.Equal(t, []string{"db-claims-01"}, values("monitor", map[string]any{"filter": "CLAIMS"}), "Nubi's filter narrows the listed values by substring")
	assert.Equal(t, []string{"192.0.2.5"}, values("ip", map[string]any{
		"label_matchers": []any{map[string]any{"label": "host", "operator": "_eq", "value": "db-claims-01"}},
	}), "host matches a fully qualified hostname by its short name")

	_, err := src.FetchMetricLabelValues(s247TestCtx(), FetchMetricsLabelValueRequest{AccountId: "acc-1", Label: "monitor", Request: map[string]any{
		"label_matchers": []any{map[string]any{"label": "ip", "operator": "_neq", "value": "x"}},
	}})
	assert.ErrorContains(t, err, "exact matches only")
	_, err = src.FetchMetricLabelValues(s247TestCtx(), FetchMetricsLabelValueRequest{AccountId: "acc-1", Label: "pod"})
	assert.ErrorContains(t, err, `"pod" is not one`)
}

func TestSite24x7MetricSource_CatalogAndContract(t *testing.T) {
	src := &Site24x7MetricSource{}
	var _ ScopedMetricLabelValuesSource = src
	var _ MetricAggregateWrapper = src
	assert.Equal(t, []string{"_eq"}, src.GetSupportedOperators())

	list, err := src.FetchMetricList(nil, FetchMetricsListRequest{})
	require.NoError(t, err)
	require.Len(t, list, 5)
	assert.Equal(t, "CPUUSEDPERCENT", list[0].Metric)

	q, err := src.GetQuery(nil, FetchMetricsRequest{
		Queries:       map[string]string{"a": `CPUUSEDPERCENT{}`},
		LabelMatchers: []LabelMatcher{{Label: "monitor", Operator: "_eq", Value: "web-01"}},
	})
	require.NoError(t, err)
	assert.Equal(t, `CPUUSEDPERCENT{monitor="web-01"}`, q)

	_, err = src.WrapAggregate(q, "sum")
	assert.Error(t, err)

	s, err := getMetricsSource("site24x7", "user")
	require.NoError(t, err)
	assert.IsType(t, &Site24x7MetricSource{}, s)
	assert.True(t, servesOnlyAsExplicitDefault("site24x7", "metrics"))
	assert.Error(t, RightsizingUnsupported("site24x7"))
}

var _ = context.Background

// ip and host must name the same monitor, and host is the hostname (fresh-context
// review, findings 3 and 4).
func TestS247Resolve_IPAndHostAreCrossChecked(t *testing.T) {
	monitors := []site24x7client.Monitor{
		{ID: "1", Name: "web-01", Type: "SERVER", Hostname: "web-01", IP: "192.0.2.4"},
		{ID: "2", Name: "web-02", Type: "SERVER", Hostname: "web-02", IP: "192.0.2.6"},
		{ID: "3", Name: "PORTAL", Type: "SERVER", Hostname: "portal-host", IP: "192.0.2.7"},
	}
	sel := func(q string) s247Selector { s, err := parseS247Selector(q); require.NoError(t, err); return s }

	_, err := s247Resolve(monitors, sel(`CPUUSEDPERCENT{ip="192.0.2.4", host="web-02"}`))
	assert.ErrorContains(t, err, "name different Site24x7 monitors")

	m, err := s247Resolve(monitors, sel(`CPUUSEDPERCENT{ip="192.0.2.4", host="web-01"}`))
	require.NoError(t, err)
	assert.Equal(t, "1", m.ID)

	_, err = s247Resolve(monitors, sel(`CPUUSEDPERCENT{host="PORTAL"}`))
	assert.ErrorContains(t, err, `no Site24x7 server monitor has hostname "PORTAL"`, "host is the hostname, as its label values list it; the display name is monitor")
}

package site24x7client

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func fixtureReply(t *testing.T, f *fakeServers, file string) *string {
	t.Helper()
	body, err := os.ReadFile("testdata/" + file)
	require.NoError(t, err)
	var got string
	f.apiReply = func(r *http.Request) (int, string) { got = r.URL.Path + "?" + r.URL.RawQuery; return 200, string(body) }
	return &got
}

func TestMonitors_ParsesIdsAsTextAndSkipsBadRows(t *testing.T) {
	f := newFakes(t)
	fixtureReply(t, f, "monitors.json")
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	monitors, err := c.Monitors(context.Background())
	require.NoError(t, err)
	require.Len(t, monitors, 3, "the row with a non-numeric id is skipped")
	assert.Equal(t, Monitor{ID: "91234000000007007", Name: "web-portal-01", Type: "SERVER", Hostname: "web-portal-01", IP: "192.0.2.4", ServerType: "LINUX"}, monitors[0])
	assert.Equal(t, 5, monitors[1].State)
	// A number above 2^53 keeps every digit.
	assert.Equal(t, "91234000000019003", monitors[2].ID)
	assert.Equal(t, "URL", monitors[2].Type)
}

func TestServerStatuses_ReadsAttributesAndPollTime(t *testing.T) {
	f := newFakes(t)
	got := fixtureReply(t, f, "current_status_server.json")
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	statuses, err := c.ServerStatuses(context.Background())
	require.NoError(t, err)
	assert.Equal(t, "/api/current_status/type/SERVER?", *got)
	require.Len(t, statuses, 4)

	up := statuses[0]
	assert.Equal(t, "91234000000007007", up.MonitorID)
	assert.Equal(t, 1, up.Status)
	assert.Equal(t, time.Date(2026, 11, 22, 18, 0, 11, 0, time.UTC), up.LastPolled)
	require.NotNil(t, up.CPU)
	require.NotNil(t, up.Memory)
	require.NotNil(t, up.Disk)
	assert.InDelta(t, 6.5, *up.CPU, 0.001)
	assert.InDelta(t, 19.01, *up.Memory, 0.001)
	assert.InDelta(t, 13.51, *up.Disk, 0.001)

	suspended := statuses[1]
	assert.True(t, suspended.LastPolled.IsZero())
	assert.Nil(t, suspended.CPU)

	// An empty attribute value is no sample, not a zero.
	assert.Equal(t, "91234000000099001", statuses[2].MonitorID)
	assert.Nil(t, statuses[2].CPU)

	// A down server: Site24x7 still moves the poll time, and every value is "-".
	down := statuses[3]
	assert.Equal(t, 0, down.Status)
	assert.False(t, down.LastPolled.IsZero())
	assert.Nil(t, down.CPU)
	assert.Nil(t, down.Memory)
}

func TestAttributeSeries_ReadsTheNamedTableSeries(t *testing.T) {
	f := newFakes(t)
	got := fixtureReply(t, f, "performance_cpu.json")
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	attr, ok := AttributeFor("CPUUSEDPERCENT")
	require.True(t, ok)
	start := time.Date(2026, 11, 17, 13, 0, 0, 0, time.UTC)
	points, err := c.AttributeSeries(context.Background(), "91234000000007007", attr, start, start.Add(time.Hour), UnitHourly)
	require.NoError(t, err)
	assert.Contains(t, *got, "/api/reports/performance/91234000000007007?")
	assert.Contains(t, *got, "report_attribute=CPU")
	assert.Contains(t, *got, "unit_of_time=2")

	require.Len(t, points, 27)
	for i := 1; i < len(points); i++ {
		assert.True(t, points[i-1].At.Before(points[i].At), "ascending")
	}
	// The table series equals the chart's column: at 18:59:51 IST both read 1.0.
	last := points[len(points)-1]
	assert.Equal(t, time.Date(2026, 11, 17, 13, 29, 51, 0, time.UTC), last.At)
	assert.InDelta(t, 1.0, last.Value, 0.001)
}

func TestAttributeSeries_UnknownTableIsEmptyNotAnError(t *testing.T) {
	f := newFakes(t)
	f.apiReply = func(*http.Request) (int, string) {
		return 200, `{"code":0,"data":{"table_data":{"0":"n/a","1":{"OTHER":{}}},"chart_data":[]}}`
	}
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	points, err := c.AttributeSeries(context.Background(), "1", Attributes[0], time.Now().Add(-time.Hour), time.Now(), UnitRaw)
	require.NoError(t, err)
	assert.Empty(t, points)
}

func TestDedupePoints_KeepsDistinctValuesAtOneTime(t *testing.T) {
	at := time.Date(2026, 11, 22, 18, 0, 0, 0, time.UTC)
	in := []Point{
		{At: at.Add(time.Minute), Value: 3},
		{At: at, Value: 1},
		{At: at, Value: 2},
		{At: at, Value: 1}, // exact duplicate
	}
	out := DedupePoints(in)
	assert.Equal(t, []Point{{At: at, Value: 1}, {At: at, Value: 2}, {At: at.Add(time.Minute), Value: 3}}, out)
}

func TestAttributes_AreTheVerifiedFive(t *testing.T) {
	names := map[string]string{}
	for _, a := range Attributes {
		names[a.Name] = a.ReportAttribute
	}
	assert.Equal(t, map[string]string{
		"CPUUSEDPERCENT": "CPU", "MEMUSEDPERCENT": "MEMORY", "DISKUSEDPERCENT": "DISK",
		"SYSTEMLOAD5": "SYSTEMLOAD", "BLOCKEDPROCESS": "PROCESS",
	}, names)
	_, ok := AttributeFor("RESPONSETIME")
	assert.False(t, ok, "URL monitors have no named series")
}

package site24x7client

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLogTypes_FieldsFromPatternsAndInfrastructureEvents(t *testing.T) {
	f := newFakes(t)
	fixtureReply(t, f, "applog_logtypes.json")
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	types, err := c.LogTypes(context.Background())
	require.NoError(t, err)
	require.Len(t, types, 3, "the nameless type and one whose name holds a quote are skipped; Infrastructure Events is added")
	assert.Equal(t, LogType{DisplayName: "NB Syslog", Name: "nbsyslog", Fields: []string{"host", "process", "message"}, Usage: 1293147}, types[0])
	assert.Equal(t, []string{"level", "message", "host"}, types[1].Fields, "a pattern list given as JSON, fields from every pattern once")
	assert.Equal(t, InfrastructureEvents, types[2].DisplayName)
	assert.True(t, types[2].BuiltIn)
	assert.True(t, types[2].Has("sourcename"))
	assert.False(t, types[2].Has("host"))
}

func TestSearchLogs_PathRowsAndZone(t *testing.T) {
	f := newFakes(t)
	var gotPath, gotQuery string
	body := fixtureReply(t, f, "applog_search.json")
	_ = body
	orig := f.apiReply
	f.apiReply = func(r *http.Request) (int, string) {
		gotPath, gotQuery = r.URL.EscapedPath(), r.URL.Query().Get("query")
		return orig(r)
	}
	c, _ := newTestClient(t, f, &memStore{m: map[string][]byte{}}, &fakeLocker{})
	res, err := c.SearchLogs(context.Background(), `logtype="NB Syslog" and message CONTAINS "NB-E2E"`, "22-11-2026 20:15:00", "22-11-2026 21:00:00", 1, 100, false)
	require.NoError(t, err)
	assert.Equal(t, "/api/applog/search/22-11-2026%2020:15:00/22-11-2026%2021:00:00/1-100/desc", gotPath)
	assert.Equal(t, `logtype="NB Syslog" and message CONTAINS "NB-E2E"`, gotQuery)
	assert.Equal(t, "Asia/Kolkata", res.TimeZone)
	assert.Equal(t, int64(18), res.Total)
	require.Len(t, res.Rows, 3, "a row without _zl_timestamp is dropped")
	assert.Equal(t, time.UnixMilli(1795359460000).UTC(), res.Rows[0].At)
	assert.Equal(t, map[string]string{"process": "nbcron", "host": "web-portal-01", "message": "NB-E2E gamma ok p.yment run 6", "datetime": "Nov 22 20:27:40"}, res.Rows[0].Fields, "metadata (_zl*, s247*) is left out")
	assert.Equal(t, time.UnixMilli(1795359459000).UTC(), res.Rows[1].At, "a numeric timestamp is read too")
	assert.Equal(t, "Down", res.Rows[2].Fields["severity"])
	assert.Contains(t, res.Rows[2].Fields["configdata"], `"eventId"`, "lists stay JSON")

	_, err = c.SearchLogs(context.Background(), "q", "a", "b", 0, 10, true)
	assert.Error(t, err)
}

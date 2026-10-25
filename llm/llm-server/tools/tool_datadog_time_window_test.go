package tools

import (
	"fmt"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDatadogEventsURLSendsRequestedWindow(t *testing.T) {
	start := time.Date(2026, 10, 25, 10, 0, 0, 0, time.UTC)
	end := time.Date(2026, 10, 25, 11, 0, 0, 0, time.UTC)

	u, err := url.Parse(datadogEventsURL("api.datadoghq.com", "tags:env:prod", start, end))
	require.NoError(t, err)

	assert.Equal(t, fmt.Sprint(start.Unix()), u.Query().Get("start"))
	assert.Equal(t, fmt.Sprint(end.Unix()), u.Query().Get("end"))
	assert.Equal(t, "tags:env:prod", u.Query().Get("query"))
}

func TestDatadogIncidentSearchURL(t *testing.T) {
	u, err := url.Parse(datadogIncidentSearchURL("api.datadoghq.com", "severity:SEV-1"))
	require.NoError(t, err)
	assert.Equal(t, "/api/v2/incidents/search", u.Path)
	assert.Equal(t, "severity:SEV-1", u.Query().Get("query"))
	assert.Equal(t, "-created", u.Query().Get("sort"))
	assert.Equal(t, "100", u.Query().Get("page[size]"))

	u, err = url.Parse(datadogIncidentSearchURL("api.datadoghq.com", ""))
	require.NoError(t, err)
	assert.Equal(t, datadogIncidentDefaultQuery, u.Query().Get("query"), "search requires a query, so an empty one gets the all-states default")
}

func TestDatadogQueriedWindow(t *testing.T) {
	start := time.Date(2026, 10, 25, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)

	w := datadogQueriedWindow(start, end, false, "1h")
	assert.Equal(t, "2026-10-25T10:00:00Z", w["start"])
	assert.Equal(t, "2026-10-25T11:00:00Z", w["end"])
	assert.NotContains(t, w, "note")

	w = datadogQueriedWindow(start, end, true, "2h")
	assert.Contains(t, w["note"], "default (last 2h)")
}

func incidentItem(id string, created, resolved any) map[string]any {
	return map[string]any{"data": map[string]any{
		"id":         id,
		"attributes": map[string]any{"created": created, "resolved": resolved},
	}}
}

func incidentSearchResponse(total float64, items ...any) map[string]any {
	return map[string]any{"data": map[string]any{"attributes": map[string]any{
		"incidents": items,
		"total":     total,
	}}}
}

func incidentIDs(t *testing.T, result map[string]any) []string {
	t.Helper()
	ids := []string{}
	for _, inc := range result["incidents"].([]any) {
		ids = append(ids, inc.(map[string]any)["id"].(string))
	}
	return ids
}

func TestFilterDatadogIncidentsToWindow(t *testing.T) {
	start := time.Date(2026, 10, 25, 10, 0, 0, 0, time.UTC)
	end := time.Date(2026, 10, 25, 11, 0, 0, 0, time.UTC)

	resp := incidentSearchResponse(8,
		incidentItem("after-window", "2026-10-25T11:30:00Z", nil),
		incidentItem("open-in-window", "2026-10-25T10:15:00.123456Z", nil),
		incidentItem("created-before-still-open", "2026-10-24T08:00:00Z", nil),
		incidentItem("resolved-during-window", "2026-10-24T08:00:00Z", "2026-10-25T10:30:00Z"),
		incidentItem("resolved-before-window", "2026-10-20T08:00:00Z", "2026-10-21T08:00:00Z"),
		incidentItem("no-created", nil, nil),
		"not-an-incident",
		map[string]any{"data": "malformed"},
	)

	result := filterDatadogIncidentsToWindow(resp, start, end)

	assert.Equal(t, []string{"open-in-window", "created-before-still-open", "resolved-during-window", "no-created"}, incidentIDs(t, result))
	assert.Equal(t, 4, result["in_window_count"])
	assert.Equal(t, 8, result["fetched_count"])
	assert.Equal(t, 8, result["total_matching_query"])
	assert.NotContains(t, result, "coverage_note", "every match was read, so nothing older was skipped")
}

func TestFilterDatadogIncidentsToWindowFullPageNewerThanWindow(t *testing.T) {
	start := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 10, 2, 0, 0, 0, 0, time.UTC)

	items := make([]any, 0, datadogIncidentPageSize)
	for i := 0; i < datadogIncidentPageSize; i++ {
		items = append(items, incidentItem(fmt.Sprintf("inc-%d", i), "2026-10-20T00:00:00Z", "2026-10-20T01:00:00Z"))
	}
	result := filterDatadogIncidentsToWindow(incidentSearchResponse(250, items...), start, end)

	assert.Equal(t, 0, result["in_window_count"])
	assert.Contains(t, result["coverage_note"], "only the 100 newest incidents")
	assert.Contains(t, result["coverage_note"], "2026-10-20T00:00:00Z")
}

func TestFilterDatadogIncidentsToWindowUnknownShape(t *testing.T) {
	resp := map[string]any{"data": []any{map[string]any{"id": "x"}}}
	assert.Equal(t, resp, filterDatadogIncidentsToWindow(resp, time.Now(), time.Now()))
}

func TestFilterDatadogIncidentsToWindowFullPageStillOpen(t *testing.T) {
	// Every fetched incident is open in the window, but 250 match: older
	// unresolved ones would be open too, so the result must say it is partial.
	start := time.Date(2026, 10, 25, 10, 0, 0, 0, time.UTC)
	end := start.Add(time.Hour)

	items := make([]any, 0, datadogIncidentPageSize)
	for i := 0; i < datadogIncidentPageSize; i++ {
		items = append(items, incidentItem(fmt.Sprintf("inc-%d", i), "2026-05-12T02:01:45+00:00", nil))
	}
	result := filterDatadogIncidentsToWindow(incidentSearchResponse(250, items...), start, end)

	assert.Equal(t, 100, result["in_window_count"])
	assert.Contains(t, result["coverage_note"], "only the 100 newest incidents")
}

func TestFilterDatadogIncidentsToWindowFullPageAllRead(t *testing.T) {
	start := time.Date(2026, 10, 25, 10, 0, 0, 0, time.UTC)
	items := make([]any, 0, datadogIncidentPageSize)
	for i := 0; i < datadogIncidentPageSize; i++ {
		items = append(items, incidentItem(fmt.Sprintf("inc-%d", i), "2026-05-12T02:01:45Z", nil))
	}
	result := filterDatadogIncidentsToWindow(incidentSearchResponse(100, items...), start, start.Add(time.Hour))
	assert.NotContains(t, result, "coverage_note", "total equals what was read")
}

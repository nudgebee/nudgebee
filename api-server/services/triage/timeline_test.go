package triage

import (
	"encoding/json"
	"fmt"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/internal/testenv"
	"nudgebee/services/security"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestTimeline(t *testing.T) {
	testenv.RequireMetastore(t)
	m := testenv.RequireEnv(t, testenv.Tenant, "TEST_EVENT_ID")

	ctxt := security.NewRequestContextForTenantAdmin(m[testenv.Tenant], nil, nil, nil)
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctxt.GetLogger().Error("Failed to get database manager", "error", err)
		return
	}
	tenantID := ctxt.GetSecurityContext().GetTenantId()
	timeline, err := BuildEventTimeline(ctxt.GetContext(), dbms.Db, m["TEST_EVENT_ID"], tenantID)

	if err != nil {
		ctxt.GetLogger().Error("Failed to build event timeline", "error", err)
		return
	}
	// json print the timeline use printf
	jsonStr, err := json.Marshal(timeline)
	if err != nil {
		t.Fatalf("Error marshaling service map to JSON: %v", err)
	}
	t.Logf("Service Map: %s", jsonStr)
}

func TestFormatHistoryEntrySummary_StatusReason(t *testing.T) {
	sp := func(s string) *string { return &s }

	cases := []struct {
		name       string
		oldV, newV json.RawMessage
		reason     *string
		want       string
	}{
		{"object shape + user note", json.RawMessage(`{"nb_status":"OPEN"}`), json.RawMessage(`{"nb_status":"RESOLVED"}`),
			sp("restarted the pod, monitoring"), "Status: OPEN → RESOLVED — restarted the pod, monitoring"},
		{"bare string shape", json.RawMessage(`"OPEN"`), json.RawMessage(`"RESOLVED"`),
			sp("noisy alert"), "Status: OPEN → RESOLVED — noisy alert"},
		{"system marker suppressed (manual)", json.RawMessage(`{"nb_status":"OPEN"}`), json.RawMessage(`{"nb_status":"RESOLVED"}`),
			sp("manual_status_update"), "Status: OPEN → RESOLVED"},
		{"system marker suppressed (resource_inactive)", json.RawMessage(`{"nb_status":"FIRING"}`), json.RawMessage(`{"nb_status":"CLOSED"}`),
			sp("resource_inactive"), "Status: FIRING → CLOSED"},
		{"nil reason", json.RawMessage(`{"nb_status":"OPEN"}`), json.RawMessage(`{"nb_status":"RESOLVED"}`),
			nil, "Status: OPEN → RESOLVED"},
		{"empty reason", json.RawMessage(`{"nb_status":"OPEN"}`), json.RawMessage(`{"nb_status":"RESOLVED"}`),
			sp("   "), "Status: OPEN → RESOLVED"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := formatHistoryEntrySummary("status", c.reason, c.oldV, c.newV, nil)
			assert.Equal(t, c.want, got)
		})
	}

	assert.True(t, isSystemReasonCode("manual_status_update"))
	assert.True(t, isSystemReasonCode("Resource_Inactive"))
	assert.False(t, isSystemReasonCode("restarted the pod"))
}

func TestExtractConfigChangeSummary(t *testing.T) {
	tests := []struct {
		name     string
		evidence string
		title    string
		expected string
	}{
		{
			name: "image and git change",
			evidence: `[{
				"type": "diff",
				"data": {
					"updated_paths": ["spec.template.spec.containers[0].image"],
					"updated_values": [
						{
							"path": "spec.template.spec.containers[0].image",
							"old": "registry.example.com/services:2025-12-08T05-52-46_5105d5a",
							"new": "registry.example.com/services:2025-12-08T08-22-55_2179cc3"
						}
					]
				}
			}]`,
			title:    "Deployment services-server updated",
			expected: "Image: 2025-12-08T05-52-46_5105d5a → 2025-12-08T08-22-55_2179cc3",
		},
		{
			name: "replica change",
			evidence: `[{
				"type": "diff",
				"data": {
					"updated_paths": ["spec.replicas"],
					"updated_values": [
						{
							"path": "spec.replicas",
							"old": 2,
							"new": 3
						}
					]
				}
			}]`,
			title:    "Deployment scaled",
			expected: "Replicas: 2 → 3",
		},
		{
			name:     "empty evidence",
			evidence: `[]`,
			title:    "Unknown change",
			expected: "Unknown change",
		},
		{
			name:     "invalid JSON",
			evidence: `invalid`,
			title:    "Fallback title",
			expected: "Fallback title",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := extractConfigChangeSummary(json.RawMessage(tt.evidence), tt.title)
			if result != tt.expected {
				t.Errorf("extractConfigChangeSummary() = %v, want %v", result, tt.expected)
			}
		})
	}
}

// TestDedupeTimelineEntries pins the fix for the duplicate-row bug observed in
// the Troubleshoot UI: an ImagePullBackOff event showed its deployment-config
// change as THREE separate rows (Config Change + Correlated Alert + Event)
// because getConfigChangeEntries, getCorrelatedEventEntries, and
// getSameResourceEventEntries each emit a row for the same underlying event.
// After dedup, each RefID appears exactly once, with the highest-priority
// Action (configuration_changed > alert_fired > related_resource_event).
func TestDedupeTimelineEntries(t *testing.T) {
	t1 := time.Date(2026, 4, 23, 23, 25, 57, 0, time.UTC)
	t2 := time.Date(2026, 4, 23, 23, 25, 56, 0, time.UTC)
	t3 := time.Date(2026, 4, 23, 23, 28, 47, 0, time.UTC)

	tests := []struct {
		name     string
		in       []TimelineEntry
		wantIDs  []string // deduped RefIDs in any order (dedupe doesn't sort)
		wantActs map[string]string
	}{
		{
			name: "config_change wins over correlated_alert and related_resource_event",
			// Reproduces the exact screenshot case: single config-change event
			// picked up by three parallel bucket queries.
			in: []TimelineEntry{
				{Timestamp: t1, RefType: "event", RefID: "deploy-1", Action: "related_resource_event", Summary: "deployment/x.yaml created"},
				{Timestamp: t1, RefType: "config_change", RefID: "deploy-1", Action: "configuration_changed", Summary: "deployment/x.yaml created"},
				{Timestamp: t1, RefType: "event", RefID: "deploy-1", Action: "alert_fired", Summary: "deployment/x.yaml created"},
			},
			wantIDs:  []string{"deploy-1"},
			wantActs: map[string]string{"deploy-1": "configuration_changed"},
		},
		{
			name: "alert_fired wins over related_resource_event",
			in: []TimelineEntry{
				{Timestamp: t2, RefType: "event", RefID: "pod-warn-1", Action: "related_resource_event", Summary: "Failed Warning"},
				{Timestamp: t2, RefType: "event", RefID: "pod-warn-1", Action: "alert_fired", Summary: "Failed Warning"},
			},
			wantIDs:  []string{"pod-warn-1"},
			wantActs: map[string]string{"pod-warn-1": "alert_fired"},
		},
		{
			name: "main event with fired + dedup of same-resource row",
			in: []TimelineEntry{
				{Timestamp: t3, RefType: "event", RefID: "main", Action: "fired", Summary: "Alert"},
				{Timestamp: t3, RefType: "event", RefID: "main", Action: "related_resource_event", Summary: "Alert"},
			},
			wantIDs:  []string{"main"},
			wantActs: map[string]string{"main": "fired"},
		},
		{
			name: "distinct RefIDs are all preserved",
			in: []TimelineEntry{
				{Timestamp: t1, RefType: "config_change", RefID: "deploy-1", Action: "configuration_changed"},
				{Timestamp: t2, RefType: "event", RefID: "pod-1", Action: "alert_fired"},
				{Timestamp: t3, RefType: "event", RefID: "main", Action: "fired"},
			},
			wantIDs: []string{"deploy-1", "pod-1", "main"},
			wantActs: map[string]string{
				"deploy-1": "configuration_changed",
				"pod-1":    "alert_fired",
				"main":     "fired",
			},
		},
		{
			name: "empty RefID rows pass through unchanged (no collapse)",
			in: []TimelineEntry{
				{Timestamp: t1, RefType: "note", RefID: "", Action: "annotation", Summary: "first note"},
				{Timestamp: t2, RefType: "note", RefID: "", Action: "annotation", Summary: "second note"},
				{Timestamp: t3, RefType: "event", RefID: "x", Action: "fired"},
			},
			// Two empty-RefID rows + one unique → 3 entries out
			wantIDs: nil, // assert via Len below
		},
		{
			name:    "single entry returns unchanged",
			in:      []TimelineEntry{{RefType: "event", RefID: "a", Action: "fired"}},
			wantIDs: []string{"a"},
			wantActs: map[string]string{
				"a": "fired",
			},
		},
		{
			name:    "empty input returns empty",
			in:      nil,
			wantIDs: nil,
		},
		{
			name: "unknown Action ranks below known ones (does not win)",
			in: []TimelineEntry{
				{RefType: "event", RefID: "x", Action: "alert_fired"},
				{RefType: "event", RefID: "x", Action: "some_new_action"},
			},
			wantIDs:  []string{"x"},
			wantActs: map[string]string{"x": "alert_fired"},
		},
	}

	// event_history entries share the main event's RefID but represent distinct
	// lifecycle occurrences (status change, comment, assignment, resolution).
	// They must all pass through dedup alongside the main 'fired' entry.
	// Asserted as a separate test below because it has a different shape
	// (multiple rows kept under the same RefID).
	t.Run("event_history entries preserved alongside fired entry", func(t *testing.T) {
		main := time.Date(2026, 4, 23, 10, 0, 0, 0, time.UTC)
		statusChange := main.Add(5 * time.Minute)
		assigned := main.Add(7 * time.Minute)
		commented := main.Add(10 * time.Minute)
		resolved := main.Add(15 * time.Minute)

		in := []TimelineEntry{
			{Timestamp: main, RefType: "event", RefID: "evt-1", Action: "fired", Summary: "Alert fired"},
			{Timestamp: statusChange, RefType: "event_history", RefID: "evt-1", Action: "status_changed", Summary: "open → investigating"},
			{Timestamp: assigned, RefType: "event_history", RefID: "evt-1", Action: "assigned", Summary: "assigned to oncall"},
			{Timestamp: commented, RefType: "event_history", RefID: "evt-1", Action: "commented", Summary: "investigating root cause"},
			{Timestamp: resolved, RefType: "event_history", RefID: "evt-1", Action: "status_changed", Summary: "investigating → resolved"},
			// And a same-resource generic row that SHOULD still collapse against the main event's 'fired'.
			{Timestamp: main, RefType: "event", RefID: "evt-1", Action: "related_resource_event", Summary: "Alert fired"},
		}

		got := dedupeTimelineEntries(in)
		// Expect: fired (1) + 4 history entries (4) = 5. The related_resource_event
		// row collapses against 'fired'.
		assert.Len(t, got, 5)

		// Collect Actions in order to confirm history is intact.
		actions := make([]string, 0, len(got))
		for _, e := range got {
			actions = append(actions, e.Action)
		}
		assert.Equal(t, []string{
			"fired",
			"status_changed",
			"assigned",
			"commented",
			"status_changed",
		}, actions, "every event_history row must survive dedup even though they share RefID with the main 'fired' row")
	})

	// The main event's 'resolved' entry shares its RefID with 'fired', which
	// outranks it; it must survive dedup or a closed alert shows no close.
	t.Run("resolved entry preserved alongside fired entry", func(t *testing.T) {
		fired := time.Date(2026, 10, 18, 11, 39, 36, 0, time.UTC)
		in := []TimelineEntry{
			{Timestamp: fired, RefType: "event", RefID: "evt-1", Action: "fired", Summary: "K8s node NotReady"},
			{Timestamp: fired.Add(2 * time.Minute), RefType: "event", RefID: "evt-1", Action: "resolved", Summary: "Alert resolved"},
			{Timestamp: fired, RefType: "event", RefID: "evt-1", Action: "related_resource_event", Summary: "K8s node NotReady"},
		}

		got := dedupeTimelineEntries(in)

		actions := make([]string, 0, len(got))
		for _, e := range got {
			actions = append(actions, e.Action)
		}
		assert.Equal(t, []string{"fired", "resolved"}, actions)
	})

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := dedupeTimelineEntries(tc.in)

			if tc.name == "empty RefID rows pass through unchanged (no collapse)" {
				assert.Len(t, got, 3)
				return
			}

			// Collect deduped RefIDs + their Actions
			gotIDs := make([]string, 0, len(got))
			gotActs := make(map[string]string, len(got))
			for _, e := range got {
				gotIDs = append(gotIDs, e.RefID)
				gotActs[e.RefID] = e.Action
			}
			assert.ElementsMatch(t, tc.wantIDs, gotIDs)
			for id, wantAction := range tc.wantActs {
				assert.Equal(t, wantAction, gotActs[id], "RefID=%s", id)
			}
		})
	}
}

func TestExtractImageTag(t *testing.T) {
	tests := []struct {
		name     string
		input    interface{}
		expected string
	}{
		{
			name:     "full image URL",
			input:    "registry.example.com/services:2025-12-08T05-52-46_5105d5a",
			expected: "2025-12-08T05-52-46_5105d5a",
		},
		{
			name:     "image with digest",
			input:    "registry.com/image:tag@sha256:abcd1234",
			expected: "tag",
		},
		{
			name:     "no tag",
			input:    "registry.com/image",
			expected: "registry.com/image",
		},
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "nil value",
			input:    nil,
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := extractImageTag(tt.input)
			if result != tt.expected {
				t.Errorf("extractImageTag() = %v, want %v", result, tt.expected)
			}
		})
	}
}

// TestResolvedEntry pins the main event's close on the timeline. A close by the
// alert's own source writes no event_history row, so without this entry a CLOSED
// event's timeline ends at 'fired'.
func TestResolvedEntry(t *testing.T) {
	sp := func(s string) *string { return &s }
	tp := func(t time.Time) *time.Time { return &t }
	starts := time.Date(2026, 10, 18, 11, 39, 36, 0, time.UTC)
	ends := starts.Add(2 * time.Minute)

	cases := []struct {
		name         string
		status       *string
		endsAt       *time.Time
		closesAt     []time.Time
		findingType  *string
		wantResolved bool
	}{
		{"point-in-time: ended as it started", sp("CLOSED"), tp(starts), nil, nil, false},
		{"point-in-time: configuration change", sp("CLOSED"), tp(ends), nil, sp("configuration_change"), false},
		{"closed by its source, no history row", sp("CLOSED"), tp(ends), nil, nil, true},
		{"resolved status counts as closed", sp("RESOLVED"), tp(ends), nil, nil, true},
		{"still firing", sp("FIRING"), tp(ends), nil, nil, false},
		{"closed without an end time", sp("CLOSED"), nil, nil, nil, false},
		{"no status", nil, tp(ends), nil, nil, false},
		{"manual close already on the timeline", sp("CLOSED"), tp(ends), []time.Time{ends.Add(2 * time.Second)}, nil, false},
		{"earlier manual close, later closed by its source", sp("CLOSED"), tp(ends), []time.Time{ends.Add(-2 * time.Hour)}, nil, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			event := &models.Event{Id: "evt-1", Status: c.status, StartsAt: tp(starts), EndsAt: c.endsAt, FindingType: c.findingType}
			got, ok := resolvedEntry(event, c.closesAt)
			assert.Equal(t, c.wantResolved, ok)
			if c.wantResolved {
				assert.Equal(t, TimelineEntry{Timestamp: ends, RefType: "event", RefID: "evt-1", Action: "resolved", Summary: "Alert resolved"}, got)
			}
		})
	}
}

func TestChainOccurrenceEntries(t *testing.T) {
	at := func(hm string) time.Time {
		ts, _ := time.Parse("15:04:05", hm)
		return ts
	}
	ptr := func(v time.Time) *time.Time { return &v }
	str := func(v string) *string { return &v }
	closed, firing := str("CLOSED"), str("FIRING")

	// One alert, four firings, each resolved: viewing the first.
	chain := []chainOccurrence{
		{ID: "o1", StartsAt: at("14:40:52"), EndsAt: ptr(at("14:42:58")), Status: closed, IsRoot: true, Pos: 1, Total: 4},
		{ID: "o2", StartsAt: at("14:45:18"), EndsAt: ptr(at("14:47:27")), Status: closed, Pos: 2, Total: 4},
		{ID: "o3", StartsAt: at("14:51:03"), EndsAt: ptr(at("14:52:32")), Status: closed, Pos: 3, Total: 4},
		{ID: "o4", StartsAt: at("14:55:56"), Status: firing, Pos: 4, Total: 4},
	}

	t.Run("every repeat is listed when viewing the first", func(t *testing.T) {
		entries, current := chainOccurrenceEntries(chain, "o1")
		assert.Equal(t, 1, current.Pos)
		assert.Equal(t, 4, current.Total)
		assert.Equal(t, []TimelineEntry{
			{Timestamp: at("14:45:18"), RefType: "event", RefID: "o2", Action: "repeat_fired", Summary: "Occurrence 2 of 4 · resolved after 2m 9s"},
			{Timestamp: at("14:51:03"), RefType: "event", RefID: "o3", Action: "repeat_fired", Summary: "Occurrence 3 of 4 · resolved after 1m 29s"},
			{Timestamp: at("14:55:56"), RefType: "event", RefID: "o4", Action: "repeat_fired", Summary: "Occurrence 4 of 4 · still firing"},
		}, entries)
	})

	t.Run("viewing a repeat lists the first and the other repeats", func(t *testing.T) {
		entries, current := chainOccurrenceEntries(chain, "o3")
		assert.Equal(t, 3, current.Pos)
		var got []string
		for _, e := range entries {
			got = append(got, e.RefID+":"+e.Action)
		}
		assert.Equal(t, []string{"o1:first_occurrence", "o2:repeat_fired", "o4:repeat_fired"}, got)
		assert.Equal(t, "First occurrence · resolved after 2m 6s", entries[0].Summary)
	})

	t.Run("no chain, no rows", func(t *testing.T) {
		entries, current := chainOccurrenceEntries(chain[:1], "o1")
		assert.Nil(t, entries)
		assert.Nil(t, current)
	})

	t.Run("each run of firings not listed gets one row", func(t *testing.T) {
		// Chain of 100 viewing #50: the query returns the first, the latest and the 10 nearest (45..54).
		occ := func(p int) chainOccurrence {
			return chainOccurrence{ID: fmt.Sprintf("p%d", p), StartsAt: at("02:00:00").Add(time.Duration(p) * time.Minute), IsRoot: p == 1, Pos: p, Total: 100}
		}
		capped := []chainOccurrence{occ(100), occ(1)}
		for p := 45; p <= 54; p++ {
			capped = append(capped, occ(p))
		}
		entries, current := chainOccurrenceEntries(capped, "p50")
		assert.Equal(t, 50, current.Pos)
		var hidden []string
		listed := 0
		for _, e := range entries {
			switch e.Action {
			case "occurrences_hidden":
				hidden = append(hidden, e.Summary)
			case "repeat_fired", "first_occurrence":
				listed++
			}
		}
		assert.Equal(t, 11, listed) // 12 firings, the viewed one has its own rows
		assert.Equal(t, []string{
			"43 more occurrences not shown (100 in total)",
			"45 more occurrences not shown (100 in total)",
		}, hidden)
		// Each gap row sorts between the rows around its gap.
		assert.True(t, entries[1].Timestamp.After(entries[0].Timestamp))
		assert.True(t, entries[1].Timestamp.Before(entries[2].Timestamp))
	})

	t.Run("a missing first event is counted as a leading gap", func(t *testing.T) {
		entries, _ := chainOccurrenceEntries([]chainOccurrence{
			{ID: "a", StartsAt: at("10:00:00"), Pos: 2, Total: 3},
			{ID: "b", StartsAt: at("10:05:00"), Pos: 3, Total: 3},
		}, "b")
		assert.Equal(t, "occurrences_hidden", entries[0].Action)
		assert.Equal(t, "1 more occurrence not shown (3 in total)", entries[0].Summary)
	})
}

func TestFormatSpan(t *testing.T) {
	assert.Equal(t, "45s", formatSpan(45*time.Second))
	assert.Equal(t, "2m 9s", formatSpan(129*time.Second))
	assert.Equal(t, "1h 5m", formatSpan(65*time.Minute))
	assert.Equal(t, "3d 2h", formatSpan(74*time.Hour))
}

func TestDedupeKeepsRepeatOverSameResourceRow(t *testing.T) {
	ts := time.Now()
	out := dedupeTimelineEntries([]TimelineEntry{
		{Timestamp: ts, RefType: "event", RefID: "o2", Action: "related_resource_event", Summary: "Alert"},
		{Timestamp: ts, RefType: "event", RefID: "o2", Action: "repeat_fired", Summary: "Occurrence 2 of 4"},
		{Timestamp: ts, RefType: "event", Action: "occurrences_hidden", Summary: "3 more"},
		{Timestamp: ts, RefType: "event", Action: "occurrences_hidden", Summary: "5 more"},
	})
	assert.Len(t, out, 3)
	assert.Equal(t, "repeat_fired", out[0].Action)
}

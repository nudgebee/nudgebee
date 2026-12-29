package triage

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"nudgebee/services/internal/annotations"
	"nudgebee/services/internal/database/models"

	"github.com/jmoiron/sqlx"
	"golang.org/x/sync/errgroup"
)

// TimelineEntry represents a single entry in the event timeline
type TimelineEntry struct {
	Timestamp time.Time              `json:"timestamp"`
	RefType   string                 `json:"ref_type"` // "event", "workload", "git_commit", "config_change"
	RefID     string                 `json:"ref_id"`
	Action    string                 `json:"action"`
	Summary   string                 `json:"summary"`
	Metadata  map[string]interface{} `json:"metadata,omitempty"` // Additional data for navigation (e.g., cloud_account_id, namespace)
}

// EventTimeline represents the complete timeline for an event
type EventTimeline struct {
	EventID  string          `json:"event_id"`
	Timeline []TimelineEntry `json:"timeline"`
}

// BuildEventTimeline constructs a chronological timeline of all actions related to an event
func BuildEventTimeline(ctx context.Context, db *sqlx.DB, eventID string, tenantID string) (*EventTimeline, error) {
	// Get main event first (required for all other queries)
	event, err := getEventByID(ctx, db, eventID, tenantID)
	if err != nil {
		return nil, fmt.Errorf("failed to get event: %w", err)
	}

	timeline := &EventTimeline{
		EventID:  eventID,
		Timeline: []TimelineEntry{},
	}

	// Use mutex to safely append to timeline from multiple goroutines
	var mu sync.Mutex
	appendEntries := func(entries []TimelineEntry) {
		mu.Lock()
		timeline.Timeline = append(timeline.Timeline, entries...)
		mu.Unlock()
	}

	// Run all timeline queries in parallel
	g, gCtx := errgroup.WithContext(ctx)

	// Add main event entries (fired/resolved, duplicates, history)
	g.Go(func() error {
		entries := getMainEventEntries(gCtx, db, event, tenantID)
		appendEntries(entries)
		return nil
	})

	// Related alerts are NOT added here any more (#34658). The incident-assembly panel
	// (event_get_impact -> assembly) is the single source of "what else is related":
	// it groups by subject identity, separates cause from impact, and suppresses
	// chronically-noisy alerts by measured firing rate. The old pairwise
	// event_correlations lane used a ±10-minute window with no rarity gate, so the two
	// disagreed on the same page. event_correlations is still WRITTEN, and is still
	// read by ComputeScore for severity dampening — migrating that input to the
	// assembly output is tracked separately; no UI surface reads it now.

	// Add configuration changes
	g.Go(func() error {
		entries := getConfigChangeEntries(gCtx, db, event)
		appendEntries(entries)
		return nil
	})

	// Add workload info
	g.Go(func() error {
		entries := getWorkloadEntries(gCtx, db, event)
		appendEntries(entries)
		return nil
	})

	// Add recent events on the same resource (e.g., DB backups, maintenance, state changes)
	g.Go(func() error {
		entries := getSameResourceEventEntries(gCtx, db, event, tenantID)
		appendEntries(entries)
		return nil
	})

	// Wait for all goroutines to complete
	if err := g.Wait(); err != nil {
		return nil, fmt.Errorf("failed to build timeline: %w", err)
	}

	// Dedupe entries that refer to the same underlying ref (typically event ID).
	// The five bucket queries can each pick up the same event through different
	// relationships — a configuration_change event that is also correlated to
	// the main event and also lives on the same resource ends up as three rows
	// (Config Change + Correlated Alert + generic Event) even though it is one
	// underlying record. Keep only the highest-priority entry per RefID so the
	// UI renders one row per event with the most informative Action.
	timeline.Timeline = dedupeTimelineEntries(timeline.Timeline)

	// Sort by timestamp
	sort.Slice(timeline.Timeline, func(i, j int) bool {
		return timeline.Timeline[i].Timestamp.Before(timeline.Timeline[j].Timestamp)
	})

	return timeline, nil
}

// timelineActionPriority ranks Action values so the most informative entry
// wins when multiple buckets emit rows for the same RefID. Lower value = higher
// priority. Actions absent from this map fall through to timelineActionDefault
// below all explicit entries (preserves them but loses to any explicit one).
//
//	configuration_changed  — tells the user what actually changed
//	first_occurrence       — duplicate chain origin (long-lived context)
//	fired                  — the main event row
//	repeat_fired           — another firing of the same alert (duplicate chain)
//	alert_fired            — candidate came from the correlation edge
//	resolved               — main event resolution
//	created                — workload / deploy creation
//	related_resource_event — weakest: generic same-resource match
var timelineActionPriority = map[string]int{
	"configuration_changed":  0,
	"first_occurrence":       1,
	"fired":                  2,
	"repeat_fired":           2,
	"alert_fired":            3,
	"resolved":               4,
	"created":                5,
	"related_resource_event": 6,
}

const timelineActionDefault = 100

// dedupeTimelineEntries keeps one entry per RefID, preferring the entry whose
// Action ranks highest in timelineActionPriority. Different buckets tag the
// same underlying event with different (RefType, Action) pairs — e.g. a
// configuration_change event that is also correlated and also surfaces via the
// same-resource query produces three rows. The Action priority picks the most
// informative angle (usually `configuration_changed` over `alert_fired` over
// `related_resource_event`) and its RefType comes along.
//
// Two classes of entries bypass dedup:
//   - empty RefID: annotation-style rows with no first-class record to collapse
//     against
//   - RefType=="event_history": lifecycle entries (status_changed, commented,
//     priority_changed, assigned, …) all share the main event's ID as
//     RefID but represent distinct sequential occurrences. Collapsing them would
//     erase the history of how the event was handled.
//   - Action=="resolved": the main event's close, a lifecycle entry with the same
//     RefID as its 'fired' entry, which outranks it and would otherwise drop it.
func dedupeTimelineEntries(entries []TimelineEntry) []TimelineEntry {
	if len(entries) <= 1 {
		return entries
	}
	priority := func(action string) int {
		if p, ok := timelineActionPriority[action]; ok {
			return p
		}
		return timelineActionDefault
	}
	best := make(map[string]int, len(entries)) // RefID → index into out
	out := make([]TimelineEntry, 0, len(entries))
	for _, e := range entries {
		// Pass through entries that shouldn't be collapsed against a RefID bucket.
		if e.RefID == "" || e.RefType == "event_history" || e.Action == "resolved" {
			out = append(out, e)
			continue
		}
		if idx, seen := best[e.RefID]; seen {
			if priority(e.Action) < priority(out[idx].Action) {
				out[idx] = e
			}
			continue
		}
		best[e.RefID] = len(out)
		out = append(out, e)
	}
	return out
}

// getEventByID retrieves an event by its ID with tenant isolation
func getEventByID(ctx context.Context, db *sqlx.DB, eventID string, tenantID string) (*models.Event, error) {
	query := `
		SELECT
			id, title, finding_type, category,
			subject_type, subject_name, subject_namespace,
			subject_owner, subject_owner_kind,
			fingerprint, starts_at, ends_at, status,
			cloud_account_id, cloud_resource_id, source,
			tenant, created_at
		FROM events
		WHERE id = $1 AND tenant = $2
	`

	var event models.Event
	err := db.GetContext(ctx, &event, query, eventID, tenantID)
	if err != nil {
		return nil, err
	}

	return &event, nil
}

// getMainEventEntries returns entries for the main event (fired and resolved), and
// every other firing of the same alert: the occurrences of its duplicate chain.
func getMainEventEntries(ctx context.Context, db *sqlx.DB, event *models.Event, tenantID string) []TimelineEntry {
	var entries []TimelineEntry

	chain, err := getChainOccurrences(ctx, db, event.Id, tenantID)
	if err != nil {
		slog.WarnContext(ctx, "Failed to get duplicate chain", "error", err, "event_id", event.Id)
	}
	chainEntries, current := chainOccurrenceEntries(chain, event.Id)
	entries = append(entries, chainEntries...)

	// Fallback: Check for older events with same fingerprint (handles events created before duplicate tracking)
	// This runs only when the event has no recorded repeats of its own.
	if len(chain) <= 1 && event.Fingerprint != nil && event.CloudAccountId != nil && event.StartsAt != nil {
		var olderEvent struct {
			ID       string    `db:"id"`
			StartsAt time.Time `db:"starts_at"`
			Title    string    `db:"title"`
		}

		fallbackErr := db.GetContext(ctx, &olderEvent, `
			SELECT id, starts_at, title
			FROM events
			WHERE fingerprint = $1
			  AND cloud_account_id = $2
			  AND starts_at < $3
			  AND id != $4
			ORDER BY starts_at ASC
			LIMIT 1
		`, *event.Fingerprint, *event.CloudAccountId, *event.StartsAt, event.Id)

		if fallbackErr == nil {
			entries = append(entries, TimelineEntry{
				Timestamp: olderEvent.StartsAt,
				RefType:   "event",
				RefID:     olderEvent.ID,
				Action:    "first_occurrence",
				Summary:   olderEvent.Title,
			})
		}
	}

	// Always show the current event's fired entry
	if event.StartsAt != nil {
		summary := event.Title
		if current != nil && current.Total > 1 {
			summary = fmt.Sprintf("%s · occurrence %d of %d", event.Title, current.Pos, current.Total)
		}
		entries = append(entries, TimelineEntry{
			Timestamp: *event.StartsAt,
			RefType:   "event",
			RefID:     event.Id,
			Action:    "fired",
			Summary:   summary,
		})
	}

	// Add event history entries (status changes, urgency, priority, assignments, etc.)
	historyEntries, closesRecordedAt := getEventHistoryEntries(ctx, db, event, tenantID)
	entries = append(entries, historyEntries...)

	if resolved, ok := resolvedEntry(event, closesRecordedAt); ok {
		entries = append(entries, resolved)
	}

	return entries
}

// maxChainOccurrences is how many firings of the duplicate chain the timeline lists: the
// chain's first and latest, and the rest nearest the viewed one. A chain this size or
// smaller is listed in full; a chronic alert can repeat thousands of times, and the
// firings left out are counted in one row per gap.
const maxChainOccurrences = 12

// chainOccurrence is one firing of the viewed alert's duplicate chain.
type chainOccurrence struct {
	ID       string     `db:"id"`
	StartsAt time.Time  `db:"starts_at"`
	EndsAt   *time.Time `db:"ends_at"`
	Status   *string    `db:"status"`
	IsRoot   bool       `db:"is_root"`
	Pos      int        `db:"pos"`   // 1-based position in the chain, by occurrence order
	Total    int        `db:"total"` // occurrences recorded in the chain
}

// getChainOccurrences returns the firings of the duplicate chain the event belongs to that
// the timeline lists: the chain's first and latest, then those nearest the event, up to
// maxChainOccurrences. Empty when the event is in no chain.
func getChainOccurrences(ctx context.Context, db *sqlx.DB, eventID, tenantID string) ([]chainOccurrence, error) {
	var out []chainOccurrence
	// The window is picked from event_duplicates alone and only the picked rows are read
	// from events: a chronic chain has thousands of rows, and reading each event cold
	// is what makes the timeline slow. occurrence_number is not reliable on its own
	// (concurrent writers have produced duplicates, and some chains have no row for the
	// first event), so positions are ranked here, the first event always first.
	err := db.SelectContext(ctx, &out, `
		WITH cur AS (
			-- The event's own row names its chain; a chain's first event can lack a row
			-- of its own, and is then found as the first_event_id of its repeats.
			(SELECT first_event_id FROM event_duplicates
			 WHERE event_id = $1 AND tenant_id = $2
			 LIMIT 1)
			UNION ALL
			(SELECT $1::uuid
			 WHERE NOT EXISTS (SELECT 1 FROM event_duplicates WHERE event_id = $1 AND tenant_id = $2)
			   AND EXISTS (SELECT 1 FROM event_duplicates WHERE first_event_id = $1 AND tenant_id = $2))
		), members AS (
			SELECT ed.event_id, ed.occurrence_number, ed.created_at
			FROM event_duplicates ed
			JOIN cur ON ed.first_event_id = cur.first_event_id
			WHERE ed.tenant_id = $2
			UNION ALL
			SELECT cur.first_event_id, 0, NULL FROM cur
			WHERE NOT EXISTS (
				SELECT 1 FROM event_duplicates d
				WHERE d.event_id = cur.first_event_id AND d.first_event_id = cur.first_event_id
			)
		), ranked AS (
			SELECT m.event_id,
			       row_number() OVER (
			           ORDER BY (m.event_id = cur.first_event_id) DESC, m.occurrence_number, m.created_at
			       ) AS pos,
			       count(*) OVER () AS total
			FROM members m, cur
		), me AS (
			SELECT pos FROM ranked WHERE event_id = $1
		), picked AS (
			SELECT r.event_id, r.pos, r.total
			FROM ranked r, me
			ORDER BY (r.pos = 1 OR r.pos = r.total) DESC, abs(r.pos - me.pos), r.pos
			LIMIT $3
		)
		SELECT e.id, e.starts_at, e.ends_at, e.status, (p.pos = 1) AS is_root, p.pos, p.total
		FROM picked p
		JOIN events e ON e.id = p.event_id AND e.tenant = $2
		WHERE e.starts_at IS NOT NULL
	`, eventID, tenantID, maxChainOccurrences)
	return out, err
}

// chainOccurrenceEntries turns the chain's firings into timeline rows: the chain's first
// occurrence (when it is not the viewed event) as first_occurrence, every other repeat as
// repeat_fired, and one occurrences_hidden row for each run of firings not listed. The
// viewed event is not emitted here — it keeps its own fired/resolved/history rows — but its
// position is returned for its fired row's summary.
func chainOccurrenceEntries(chain []chainOccurrence, currentID string) ([]TimelineEntry, *chainOccurrence) {
	if len(chain) <= 1 {
		return nil, nil
	}
	shown := append([]chainOccurrence(nil), chain...)
	sort.Slice(shown, func(i, j int) bool { return shown[i].Pos < shown[j].Pos })
	total := shown[0].Total

	var entries []TimelineEntry
	var current *chainOccurrence
	for i := range shown {
		o := shown[i]
		// The firings between this row and the previous one listed (or the chain's start).
		prevPos := 0
		if i > 0 {
			prevPos = shown[i-1].Pos
		}
		if gap := o.Pos - prevPos - 1; gap > 0 {
			at := o.StartsAt.Add(-time.Millisecond)
			if i > 0 {
				at = shown[i-1].StartsAt.Add(time.Millisecond)
			}
			entries = append(entries, hiddenOccurrencesEntry(at, gap, total))
		}
		if o.ID == currentID {
			current = &shown[i]
			continue
		}
		action, summary := "repeat_fired", fmt.Sprintf("Occurrence %d of %d", o.Pos, o.Total)
		if o.IsRoot {
			action, summary = "first_occurrence", "First occurrence"
		}
		if outcome := occurrenceOutcome(o); outcome != "" {
			summary += " · " + outcome
		}
		entries = append(entries, TimelineEntry{
			Timestamp: o.StartsAt,
			RefType:   "event",
			RefID:     o.ID,
			Action:    action,
			Summary:   summary,
		})
	}
	if last := shown[len(shown)-1]; last.Pos < total {
		entries = append(entries, hiddenOccurrencesEntry(last.StartsAt.Add(time.Millisecond), total-last.Pos, total))
	}
	return entries, current
}

func hiddenOccurrencesEntry(at time.Time, n, total int) TimelineEntry {
	noun := "occurrences"
	if n == 1 {
		noun = "occurrence"
	}
	return TimelineEntry{
		Timestamp: at,
		RefType:   "event",
		Action:    "occurrences_hidden",
		Summary:   fmt.Sprintf("%d more %s not shown (%d in total)", n, noun, total),
	}
}

// occurrenceOutcome says how a repeat ended: resolved after how long, or still firing.
func occurrenceOutcome(o chainOccurrence) string {
	status := ""
	if o.Status != nil {
		status = *o.Status
	}
	if isCloseStatusValue(status) {
		if o.EndsAt != nil && o.EndsAt.After(o.StartsAt) {
			return "resolved after " + formatSpan(o.EndsAt.Sub(o.StartsAt))
		}
		return "resolved"
	}
	if strings.EqualFold(status, "FIRING") {
		return "still firing"
	}
	return ""
}

// formatSpan renders a duration as its two largest units: 45s, 2m 9s, 1h 5m, 3d 2h.
func formatSpan(d time.Duration) string {
	d = d.Round(time.Second)
	days := int(d / (24 * time.Hour))
	hours := int(d % (24 * time.Hour) / time.Hour)
	mins := int(d % time.Hour / time.Minute)
	secs := int(d % time.Minute / time.Second)
	switch {
	case days > 0:
		return fmt.Sprintf("%dd %dh", days, hours)
	case hours > 0:
		return fmt.Sprintf("%dh %dm", hours, mins)
	case mins > 0:
		return fmt.Sprintf("%dm %ds", mins, secs)
	default:
		return fmt.Sprintf("%ds", secs)
	}
}

// closeCoveredWindow is how near ends_at a visible status row must be to count
// as the record of the same close.
const closeCoveredWindow = 5 * time.Minute

// resolvedEntry returns the main event's "resolved" entry. A close by the alert's
// own source (webhook resolve, automation, agent) leaves no event_history row —
// fn_event_history_trigger skips plain transitions to CLOSED — so the event's
// ends_at is the only record of it. A close that already has a visible status
// row (a manual close, a deleted resource) is shown by that row instead.
func resolvedEntry(event *models.Event, closesRecordedAt []time.Time) (TimelineEntry, bool) {
	if event.EndsAt == nil || event.EndsAt.IsZero() || event.Status == nil || !isCloseStatusValue(*event.Status) {
		return TimelineEntry{}, false
	}
	// A point-in-time event (a configuration change, or one that ended as it
	// started) is stored already closed: nothing fired and then resolved. Same
	// rule as event.isPointInTime.
	if (event.FindingType != nil && *event.FindingType == "configuration_change") ||
		(event.StartsAt != nil && !event.EndsAt.After(*event.StartsAt)) {
		return TimelineEntry{}, false
	}
	for _, at := range closesRecordedAt {
		if d := at.Sub(*event.EndsAt); d >= -closeCoveredWindow && d <= closeCoveredWindow {
			return TimelineEntry{}, false
		}
	}
	return TimelineEntry{
		Timestamp: *event.EndsAt,
		RefType:   "event",
		RefID:     event.Id,
		Action:    "resolved",
		Summary:   "Alert resolved",
	}, true
}

func isCloseStatusValue(status string) bool {
	return strings.EqualFold(status, "CLOSED") || strings.EqualFold(status, "RESOLVED")
}

// maxHistoryEntries is how many event_history rows the timeline lists, the newest ones.
// After the noise filters in getEventHistoryEntries this is a backstop, not a page size.
const maxHistoryEntries = 500

// hiddenHistoryEntry stands in for the history rows older than the maxHistoryEntries
// listed, just before the oldest one listed.
func hiddenHistoryEntry(at time.Time) TimelineEntry {
	return TimelineEntry{
		Timestamp: at,
		RefType:   "event_history",
		Action:    "history_hidden",
		Summary:   "Earlier changes not shown",
	}
}

// getEventHistoryEntries returns entries from event_history table with tenant isolation,
// and the times of the visible rows that moved the event's status to CLOSED or RESOLVED.
func getEventHistoryEntries(ctx context.Context, db *sqlx.DB, event *models.Event, tenantID string) ([]TimelineEntry, []time.Time) {
	// COALESCE the nullable jsonb columns: a NULL old_value/new_value/metadata (status changes never
	// set metadata) cannot be scanned into json.RawMessage and would error the whole query, silently
	// dropping ALL history rows for the event. Default them to the JSON literal null instead.
	//
	// Filter out internal bookkeeping so the timeline shows lifecycle + human actions, not plumbing:
	//   - change_type='labels': the auto-dedup classifier writes a row on EVERY duplicate occurrence
	//     (hundreds per recurring event) — pure noise, not a user-facing timeline event.
	//   - automatic status flips (resource_inactive / alert_firing / alert_resolved): the alert
	//     auto-resolving and re-firing, redundant with the main fired/resolved entries. A real
	//     human status change keeps its own change_reason (the user's note, or 'manual_status_update').
	//   - change_type='ends_at': fn_event_history_trigger writes one on every move of ends_at, and
	//     an alert source re-sending a still-firing alert moves it each time, so these rows grow for
	//     as long as the alert fires (#44642). The close itself is shown from event.ends_at
	//     (resolvedEntry), not from these rows.
	//
	// What is left is lifecycle and human changes. maxHistoryEntries still bounds it, newest kept:
	// one row more is read so a cut can be told apart from a history that fits.
	query := `
		SELECT
			changed_at,
			change_type,
			change_reason,
			COALESCE(old_value, 'null'::jsonb) AS old_value,
			COALESCE(new_value, 'null'::jsonb) AS new_value,
			COALESCE(metadata, 'null'::jsonb)  AS metadata
		FROM event_history
		WHERE event_id = $1 AND tenant_id = $2
		  AND change_type NOT IN ('labels', 'ends_at')
		  AND NOT (change_type = 'status'
		           AND COALESCE(change_reason, '') IN ('resource_inactive', 'alert_firing', 'alert_resolved'))
		ORDER BY changed_at DESC
		LIMIT $3
	`

	var historyEntries []struct {
		ChangedAt    time.Time       `db:"changed_at"`
		ChangeType   string          `db:"change_type"`
		ChangeReason *string         `db:"change_reason"`
		OldValue     json.RawMessage `db:"old_value"`
		NewValue     json.RawMessage `db:"new_value"`
		Metadata     json.RawMessage `db:"metadata"`
	}

	err := db.SelectContext(ctx, &historyEntries, query, event.Id, tenantID, maxHistoryEntries+1)
	if err != nil {
		slog.WarnContext(ctx, "Failed to get event history", "error", err, "event_id", event.Id)
		return nil, nil
	}
	cut := len(historyEntries) > maxHistoryEntries
	if cut {
		historyEntries = historyEntries[:maxHistoryEntries]
	}
	slices.Reverse(historyEntries) // read newest first, listed oldest first

	var entries []TimelineEntry
	var closesRecordedAt []time.Time
	if cut {
		entries = append(entries, hiddenHistoryEntry(historyEntries[0].ChangedAt.Add(-time.Millisecond)))
	}
	for _, entry := range historyEntries {
		summary := formatHistoryEntrySummary(entry.ChangeType, entry.ChangeReason, entry.OldValue, entry.NewValue, entry.Metadata)
		action := formatHistoryAction(entry.ChangeType)

		entries = append(entries, TimelineEntry{
			Timestamp: entry.ChangedAt,
			RefType:   "event_history",
			RefID:     event.Id,
			Action:    action,
			Summary:   summary,
		})
		// nb_status rows wrap their value under "nb_status", so they decode to "" here: a
		// triage resolve is not the alert closing.
		if entry.ChangeType == "status" && isCloseStatusValue(decodeHistoryValue(entry.NewValue, "status")) {
			closesRecordedAt = append(closesRecordedAt, entry.ChangedAt)
		}
	}
	return entries, closesRecordedAt
}

// formatHistoryAction converts change_type to timeline action
func formatHistoryAction(changeType string) string {
	switch changeType {
	case "status":
		return "status_changed"
	case "urgency":
		return "urgency_changed"
	case "priority":
		return "priority_changed"
	case "assignment":
		return "assigned"
	case "comment":
		return "commented"
	default:
		return changeType + "_changed"
	}
}

// systemReasonCodes are the machine-generated change_reason markers written by automated status
// transitions (not user prose). They are suppressed from the timeline summary so only a genuine
// user-written note is surfaced.
var systemReasonCodes = map[string]bool{
	"manual_status_update":    true,
	"alert_resolved":          true,
	"alert_firing":            true,
	"resource_inactive":       true,
	"classified_as_duplicate": true,
}

func isSystemReasonCode(reason string) bool {
	return systemReasonCodes[strings.ToLower(reason)]
}

// decodeHistoryValue renders an old_value/new_value cell to a display string. The cell may be a bare
// JSON string ("OPEN") or an object that wraps the value under a known key ({"nb_status":"OPEN"}),
// depending on which writer produced the row; try the string form first, then the object key.
func decodeHistoryValue(raw json.RawMessage, objKey string) string {
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	var m map[string]string
	if err := json.Unmarshal(raw, &m); err == nil {
		return m[objKey]
	}
	return ""
}

// formatHistoryEntrySummary creates a human-readable summary from event history entry
func formatHistoryEntrySummary(changeType string, changeReason *string, oldValue, newValue, metadata json.RawMessage) string {
	var oldStr, newStr string
	_ = json.Unmarshal(oldValue, &oldStr)
	_ = json.Unmarshal(newValue, &newStr)

	switch changeType {
	case "status":
		// Status rows store old/new as {"nb_status":"X"}; decode that shape (falls back to a bare
		// string for other writers) so the transition isn't rendered blank.
		oldStatus := decodeHistoryValue(oldValue, "nb_status")
		newStatus := decodeHistoryValue(newValue, "nb_status")
		if changeReason != nil && *changeReason == "alert_resolved" {
			// Check metadata for resolution method
			var meta map[string]interface{}
			if err := json.Unmarshal(metadata, &meta); err == nil {
				if method, ok := meta["resolution_method"].(string); ok {
					return fmt.Sprintf("Status: %s → %s (%s)", oldStatus, newStatus, method)
				}
			}
		}
		base := fmt.Sprintf("Status: %s → %s", oldStatus, newStatus)
		// A user-provided note is stored as the change_reason on a manual status change; surface it.
		// System markers (e.g. manual_status_update, alert_resolved, resource_inactive) are suppressed.
		if changeReason != nil {
			if note := strings.TrimSpace(*changeReason); note != "" && !isSystemReasonCode(note) {
				return base + " — " + note
			}
		}
		return base
	case "urgency":
		return fmt.Sprintf("Urgency: %s → %s", oldStr, newStr)
	case "priority":
		return fmt.Sprintf("Priority: %s → %s", oldStr, newStr)
	case "assignment":
		if oldStr == "" {
			return fmt.Sprintf("Assigned to %s", newStr)
		}
		return fmt.Sprintf("Reassigned: %s → %s", oldStr, newStr)
	case "comment":
		return fmt.Sprintf("Comment added: %s", newStr)
	default:
		return fmt.Sprintf("%s: %s → %s", changeType, oldStr, newStr)
	}
}

// getConfigChangeEntries returns entries for configuration changes
func getConfigChangeEntries(ctx context.Context, db *sqlx.DB, event *models.Event) []TimelineEntry {
	if event.SubjectOwner == nil || event.SubjectNamespace == nil || event.StartsAt == nil || event.CloudAccountId == nil {
		return nil
	}

	// Look back 7 days before alert, and 30 minutes after (to catch changes around alert time)
	startWindow := event.StartsAt.Add(-7 * 24 * time.Hour)
	endWindow := event.StartsAt.Add(30 * time.Minute)

	// Find last deployment change before the alert
	query := `
		SELECT id, title, description, subject_name, starts_at, evidences
		FROM events
		WHERE finding_type = 'configuration_change'
		  AND cloud_account_id = $1
		  AND subject_namespace = $2
		  AND (subject_name = $3 OR subject_owner = $3)
		  AND starts_at >= $4
		  AND starts_at <= $5
		ORDER BY starts_at DESC
		LIMIT 1
	`

	var changes []struct {
		ID          string          `db:"id"`
		Title       string          `db:"title"`
		Description string          `db:"description"`
		SubjectName string          `db:"subject_name"`
		StartsAt    time.Time       `db:"starts_at"`
		Evidences   json.RawMessage `db:"evidences"`
	}

	err := db.SelectContext(ctx, &changes, query,
		*event.CloudAccountId,
		*event.SubjectNamespace,
		*event.SubjectOwner,
		startWindow,
		endWindow,
	)
	if err != nil {
		slog.WarnContext(ctx, "Failed to get config changes", "error", err)
		return nil
	}

	var entries []TimelineEntry
	for _, change := range changes {
		summary := extractConfigChangeSummary(change.Evidences, change.Title)
		entries = append(entries, TimelineEntry{
			Timestamp: change.StartsAt,
			RefType:   "config_change",
			RefID:     change.ID,
			Action:    "configuration_changed",
			Summary:   summary,
		})
	}
	return entries
}

// getWorkloadEntries returns entries for workload creation
func getWorkloadEntries(ctx context.Context, db *sqlx.DB, event *models.Event) []TimelineEntry {
	if event.SubjectOwner == nil || event.SubjectNamespace == nil || event.CloudAccountId == nil {
		return nil
	}

	query := `
		SELECT
			cloud_resource_id, name, namespace, kind, creation_time
		FROM k8s_workloads
		WHERE cloud_account_id = $1
		  AND name = $2
		  AND namespace = $3
		LIMIT 1
	`

	var workload struct {
		CloudResourceID string    `db:"cloud_resource_id"`
		Name            string    `db:"name"`
		Namespace       string    `db:"namespace"`
		Kind            string    `db:"kind"`
		CreationTime    time.Time `db:"creation_time"`
	}

	err := db.GetContext(ctx, &workload, query,
		*event.CloudAccountId,
		*event.SubjectOwner,
		*event.SubjectNamespace,
	)
	if err != nil {
		slog.WarnContext(ctx, "Failed to get workload", "error", err)
		return nil
	}

	// Return workload creation entry with metadata for navigation
	return []TimelineEntry{{
		Timestamp: workload.CreationTime,
		RefType:   "workload",
		RefID:     workload.CloudResourceID,
		Action:    "created",
		Summary:   fmt.Sprintf("%s %s created", workload.Kind, workload.Name),
		Metadata: map[string]interface{}{
			"cloud_account_id": *event.CloudAccountId,
			"namespace":        workload.Namespace,
			"workload_name":    workload.Name,
		},
	}}
}

// getSameResourceEventEntries returns recent events on the same cloud resource.
// This surfaces related activity like DB backups, maintenance windows, or state changes
// that occurred around the same time as the main event.
func getSameResourceEventEntries(ctx context.Context, db *sqlx.DB, event *models.Event, tenantID string) []TimelineEntry {
	if event.StartsAt == nil || event.CloudAccountId == nil {
		return nil
	}

	// Fail fast on empty tenant/account identifiers: an empty value would widen
	// the query past the intended tenant/account boundary (cross-tenant leak risk
	// and a full-table scan), so refuse to run rather than scope incorrectly.
	if tenantID == "" || *event.CloudAccountId == "" {
		return nil
	}

	// Need at least a resource identifier to match on
	hasResourceId := event.CloudResourceId != nil && *event.CloudResourceId != ""
	hasSubjectName := event.SubjectName != nil && *event.SubjectName != ""
	if !hasResourceId && !hasSubjectName {
		return nil
	}

	// ±60 minute window around the event
	startWindow := event.StartsAt.Add(-60 * time.Minute)
	endWindow := event.StartsAt.Add(60 * time.Minute)

	// Build query based on available identifiers
	// Match by cloud_resource_id (exact resource match) or subject_name + cloud_account_id
	args := []any{tenantID, *event.CloudAccountId, event.Id, startWindow, endWindow}

	var conditions []string
	if hasResourceId {
		args = append(args, *event.CloudResourceId)
		conditions = append(conditions, fmt.Sprintf("e.cloud_resource_id = $%d", len(args)))
	}
	if hasSubjectName {
		args = append(args, *event.SubjectName)
		conditions = append(conditions, fmt.Sprintf("e.subject_name = $%d", len(args)))
	}

	// Firings of this same alert are listed from its duplicate chain; matched here too, they
	// would collapse to one row per fingerprint and read as a different event.
	sameAlertFilter := ""
	if event.Fingerprint != nil && *event.Fingerprint != "" {
		args = append(args, *event.Fingerprint)
		sameAlertFilter = fmt.Sprintf("AND e.fingerprint IS DISTINCT FROM $%d", len(args))
	}

	// Collapse each recurring alert (same fingerprint) to its MOST RECENT
	// occurrence inside the window via DISTINCT ON, instead of keeping only
	// occurrence #1. A recurring infra alert's first occurrence is frequently
	// days or weeks old and falls outside the ±60m window — the previous
	// `occurrence_number = 1`-only filter therefore dropped every in-window
	// recurrence, leaving the timeline blank of the related alert (e.g. an
	// OOMKill that immediately precedes a CrashLoopBackOff). Events without a
	// fingerprint fall back to their id so each one stays distinct.
	query := fmt.Sprintf(`
		SELECT id, title, finding_type, source, starts_at, subject_name
		FROM (
			SELECT DISTINCT ON (COALESCE(NULLIF(e.fingerprint, ''), e.id::text))
				e.id, e.title, e.finding_type, e.source, e.starts_at, e.subject_name
			FROM events e
			WHERE e.tenant = $1
			  AND e.cloud_account_id = $2
			  AND e.id != $3
			  AND e.starts_at >= $4
			  AND e.starts_at <= $5
			  AND (%s)
			  %s
			ORDER BY COALESCE(NULLIF(e.fingerprint, ''), e.id::text), e.starts_at DESC
		) sub
		ORDER BY sub.starts_at ASC
		LIMIT 20`, strings.Join(conditions, " OR "), sameAlertFilter)

	var relatedEvents []struct {
		ID          string    `db:"id"`
		Title       string    `db:"title"`
		FindingType *string   `db:"finding_type"`
		Source      *string   `db:"source"`
		StartsAt    time.Time `db:"starts_at"`
		SubjectName *string   `db:"subject_name"`
	}

	err := db.SelectContext(ctx, &relatedEvents, query, args...)
	if err != nil {
		slog.WarnContext(ctx, "Failed to get same-resource events", "error", err, "event_id", event.Id)
		return nil
	}

	var entries []TimelineEntry
	for _, re := range relatedEvents {
		// Skip Anomaly and SLO events
		if re.FindingType != nil {
			ft := strings.ToUpper(*re.FindingType)
			if ft == "ANOMALY" || ft == "SLO" {
				continue
			}
		}

		entries = append(entries, TimelineEntry{
			Timestamp: re.StartsAt,
			RefType:   "event",
			RefID:     re.ID,
			Action:    "related_resource_event",
			Summary:   re.Title,
			Metadata: map[string]interface{}{
				"cloud_account_id": *event.CloudAccountId,
			},
		})
	}
	return entries
}

// extractConfigChangeSummary parses the evidences field to extract meaningful change details
func extractConfigChangeSummary(evidences json.RawMessage, fallbackTitle string) string {
	if len(evidences) == 0 {
		return fallbackTitle
	}

	var evidenceList []struct {
		Type string `json:"type"`
		Data *struct {
			UpdatedPaths  []string `json:"updated_paths"`
			UpdatedValues []struct {
				Path string      `json:"path"`
				Old  interface{} `json:"old"`
				New  interface{} `json:"new"`
			} `json:"updated_values"`
		} `json:"data"`
	}

	if err := json.Unmarshal(evidences, &evidenceList); err != nil {
		slog.Warn("Failed to unmarshal evidences", "error", err)
		return fallbackTitle
	}

	// Look for diff evidence
	var changes []string
	for _, evidence := range evidenceList {
		if evidence.Type != "diff" || evidence.Data == nil {
			continue
		}

		// Extract meaningful changes
		for _, update := range evidence.Data.UpdatedValues {
			path := update.Path
			oldVal := update.Old
			newVal := update.New

			// Extract image changes
			if strings.Contains(path, "image") {
				oldImage := extractImageTag(oldVal)
				newImage := extractImageTag(newVal)
				if oldImage != "" && newImage != "" {
					changes = append(changes, fmt.Sprintf("Image: %s → %s", oldImage, newImage))
				}
			}

			// Extract git commit changes from annotations
			if strings.Contains(path, annotations.CIGitHash) {
				oldCommit := extractStringValue(oldVal)
				newCommit := extractStringValue(newVal)
				if oldCommit != "" && newCommit != "" {
					if len(oldCommit) > 7 {
						oldCommit = oldCommit[:7]
					}
					if len(newCommit) > 7 {
						newCommit = newCommit[:7]
					}
					changes = append(changes, fmt.Sprintf("Git: %s → %s", oldCommit, newCommit))
				}
			}

			// Extract replica changes
			if strings.Contains(path, "replicas") {
				changes = append(changes, fmt.Sprintf("Replicas: %v → %v", oldVal, newVal))
			}
		}
	}

	if len(changes) > 0 {
		return strings.Join(changes, ", ")
	}

	return fallbackTitle
}

// extractImageTag extracts the image tag from an image string or interface
func extractImageTag(value interface{}) string {
	str := extractStringValue(value)
	if str == "" {
		return ""
	}

	// Strip the digest (everything from "@") before parsing, so an image like
	// "registry/image:tag@sha256:<hex>" doesn't expose the hex as the tag.
	if at := strings.Index(str, "@"); at != -1 {
		str = str[:at]
	}

	// Extract tag from image URL (e.g., "registry.com/image:tag" -> "tag")
	parts := strings.Split(str, ":")
	if len(parts) >= 2 {
		return parts[len(parts)-1]
	}

	return str
}

// extractStringValue converts interface{} to string
func extractStringValue(value interface{}) string {
	if value == nil {
		return ""
	}

	switch v := value.(type) {
	case string:
		return v
	case map[string]interface{}:
		// If it's a nested object, try to get a meaningful string
		if val, ok := v["value"].(string); ok {
			return val
		}
		// Try to marshal it as JSON
		if bytes, err := json.Marshal(v); err == nil {
			return string(bytes)
		}
	}

	return fmt.Sprintf("%v", value)
}

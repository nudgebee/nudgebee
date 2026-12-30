package triage

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"nudgebee/services/internal/database/models"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// Maintenance windows (#44131). A rule of type maintenance_window has match
// criteria and a weekly schedule; a new alert that matches and fires inside a
// window is triaged P3 ("expected"). The decision is made once, on the
// post-process consumer path, written onto the alert's labels (like the KB
// policy's nb_policy_*), and read back on every later score. A label is honoured
// only while its rule exists as a maintenance_window rule of the alert's tenant
// and account, so a sender cannot set it.
//
// Precedence: a per-event human correction > the maintenance window > the KB
// policy > a class pin / class verdict / operator criticality / additive rules.

const (
	labelMaintenanceRule   = "nb_maintenance_rule"
	labelMaintenanceWindow = "nb_maintenance_window"

	// maxMaintenanceWindows bounds a schedule's window list.
	maxMaintenanceWindows = 14

	// maintenanceFireTimeLookback / maintenanceFireTimeLookahead bound how far an
	// alert's starts_at may be from now and still count as its fire time; outside
	// that, the time of triage is used (a replayed backlog or a sender clock that is
	// off is not judged by a timestamp nobody can trust).
	maintenanceFireTimeLookback  = 24 * time.Hour
	maintenanceFireTimeLookahead = 5 * time.Minute

	// maintenancePreviewCandidateLimit caps the events a preview reads to filter by
	// schedule in Go.
	maintenancePreviewCandidateLimit = 10000
)

// RawJSON is a jsonb column carried as raw JSON text: it marshals as the JSON
// value itself, not as a string, and is written to Postgres as text.
type RawJSON []byte

// Scan copies the driver's bytes, which the driver may reuse.
func (r *RawJSON) Scan(value interface{}) error {
	switch v := value.(type) {
	case nil:
		*r = nil
	case []byte:
		*r = append(RawJSON(nil), v...)
	case string:
		*r = RawJSON(v)
	default:
		return fmt.Errorf("RawJSON: cannot scan %T", value)
	}
	return nil
}

// Value writes the JSON as text, which Postgres casts to jsonb ([]byte would be
// sent as bytea).
func (r RawJSON) Value() (driver.Value, error) {
	if len(r) == 0 {
		return nil, nil
	}
	return string(r), nil
}

func (r RawJSON) MarshalJSON() ([]byte, error) {
	if len(r) == 0 {
		return []byte("null"), nil
	}
	return r, nil
}

func (r *RawJSON) UnmarshalJSON(b []byte) error {
	*r = append((*r)[0:0], b...)
	return nil
}

// MaintenanceSchedule is a maintenance_window rule's schedule: either weekly
// windows (planned, recurring maintenance) or one window between two moments
// (unplanned maintenance), never both.
//
//	{"timezone": "Asia/Dubai", "windows": [{"days": ["sun"], "start": "02:00", "end": "06:00"}]}
//	{"timezone": "Asia/Dubai", "once": {"start": "2026-11-16T22:00", "end": "2026-11-17T01:00"}}
//
// A weekly window whose end is at or before its start ends the next day. The
// one-time window's times are wall-clock times in the schedule's timezone.
type MaintenanceSchedule struct {
	Timezone string                    `json:"timezone"`
	Windows  []MaintenanceScheduleSlot `json:"windows,omitempty"`
	Once     *MaintenanceOnce          `json:"once,omitempty"`
}

// MaintenanceOnce is a one-time window, "YYYY-MM-DDTHH:MM" in the schedule's
// timezone; it covers [start, end).
type MaintenanceOnce struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

// maxMaintenanceOnceSpan bounds a one-time window, so a typo in the year cannot
// mark every alert of the scope expected for months.
const maxMaintenanceOnceSpan = 14 * 24 * time.Hour

// maintenanceOnceLayout is the wall-clock format of a one-time window's ends.
const maintenanceOnceLayout = "2006-01-02T15:04"

// MaintenanceScheduleSlot is one weekly window: the days it starts on and its
// wall-clock start and end in the schedule's timezone.
type MaintenanceScheduleSlot struct {
	Days  []string `json:"days"`
	Start string   `json:"start"`
	End   string   `json:"end"`
}

// MaintenanceMatch is the maintenance decision for an alert.
type MaintenanceMatch struct {
	RuleID   string `json:"rule_id"`
	RuleName string `json:"rule_name"`
	// Window summarises the schedule, e.g. "Sun 02:00–06:00 Asia/Dubai".
	Window string `json:"window"`
}

// weekOrder is the day order used for validation and summaries (Monday first).
var weekOrder = []struct {
	key   string
	label string
	day   time.Weekday
}{
	{"mon", "Mon", time.Monday}, {"tue", "Tue", time.Tuesday}, {"wed", "Wed", time.Wednesday},
	{"thu", "Thu", time.Thursday}, {"fri", "Fri", time.Friday}, {"sat", "Sat", time.Saturday},
	{"sun", "Sun", time.Sunday},
}

type compiledSlot struct {
	days       [7]bool // by time.Weekday
	start, end int     // minutes from midnight
}

// compiledSchedule is a parsed, validated schedule.
type compiledSchedule struct {
	loc     *time.Location
	tz      string
	slots   []compiledSlot
	summary string
	// once is set for a one-time window, which covers [onceStart, onceEnd).
	once               bool
	onceStart, onceEnd time.Time
}

var maintenanceLocations sync.Map // timezone name -> *time.Location

// loadMaintenanceLocation resolves an IANA timezone, cached.
func loadMaintenanceLocation(name string) (*time.Location, error) {
	if v, ok := maintenanceLocations.Load(name); ok {
		return v.(*time.Location), nil
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		return nil, err
	}
	maintenanceLocations.Store(name, loc)
	return loc, nil
}

// parseClock parses "HH:MM" (24-hour) into minutes from midnight.
func parseClock(s string) (int, bool) {
	if len(s) != 5 || s[2] != ':' {
		return 0, false
	}
	h, m := 0, 0
	for i, c := range []byte(s) {
		if i == 2 {
			continue
		}
		if c < '0' || c > '9' {
			return 0, false
		}
		if i < 2 {
			h = h*10 + int(c-'0')
		} else {
			m = m*10 + int(c-'0')
		}
	}
	if h > 23 || m > 59 {
		return 0, false
	}
	return h*60 + m, true
}

// parseMaintenanceSchedule parses and validates a schedule. Errors are
// *ValidationError, worded for the person editing the rule.
func parseMaintenanceSchedule(raw []byte) (*compiledSchedule, error) {
	if len(strings.TrimSpace(string(raw))) == 0 || strings.TrimSpace(string(raw)) == "null" {
		return nil, &ValidationError{Message: "a maintenance window rule needs a schedule"}
	}
	var s MaintenanceSchedule
	if err := json.Unmarshal(raw, &s); err != nil {
		return nil, &ValidationError{Message: "schedule must be an object with timezone and windows: " + err.Error()}
	}
	tz := strings.TrimSpace(s.Timezone)
	if tz == "" {
		return nil, &ValidationError{Message: "schedule timezone is required"}
	}
	// "Local" is the server's own zone, not a place the customer can name.
	if strings.EqualFold(tz, "Local") {
		return nil, &ValidationError{Message: fmt.Sprintf("schedule timezone %q is not a known IANA timezone", s.Timezone)}
	}
	loc, err := loadMaintenanceLocation(tz)
	if err != nil {
		return nil, &ValidationError{Message: fmt.Sprintf("schedule timezone %q is not a known IANA timezone", s.Timezone)}
	}
	if s.Once != nil {
		if len(s.Windows) > 0 {
			return nil, &ValidationError{Message: "schedule has both weekly windows and a one-time window; use one of them"}
		}
		return compileOnce(s.Once, loc, tz)
	}
	if len(s.Windows) == 0 {
		return nil, &ValidationError{Message: "schedule needs at least one window"}
	}
	if len(s.Windows) > maxMaintenanceWindows {
		return nil, &ValidationError{Message: fmt.Sprintf("schedule has %d windows; at most %d are allowed", len(s.Windows), maxMaintenanceWindows)}
	}
	cs := &compiledSchedule{loc: loc, tz: tz}
	parts := make([]string, 0, len(s.Windows))
	for i, w := range s.Windows {
		n := i + 1
		var slot compiledSlot
		hasDay := false
		for _, d := range w.Days {
			key := strings.ToLower(strings.TrimSpace(d))
			found := false
			for _, wd := range weekOrder {
				if wd.key == key {
					slot.days[wd.day] = true
					found, hasDay = true, true
				}
			}
			if !found {
				return nil, &ValidationError{Message: fmt.Sprintf("window %d: unknown day %q (use mon, tue, wed, thu, fri, sat, sun)", n, d)}
			}
		}
		if !hasDay {
			return nil, &ValidationError{Message: fmt.Sprintf("window %d needs at least one day", n)}
		}
		var ok bool
		if slot.start, ok = parseClock(strings.TrimSpace(w.Start)); !ok {
			return nil, &ValidationError{Message: fmt.Sprintf("window %d: start %q must be HH:MM (00:00–23:59)", n, w.Start)}
		}
		if slot.end, ok = parseClock(strings.TrimSpace(w.End)); !ok {
			return nil, &ValidationError{Message: fmt.Sprintf("window %d: end %q must be HH:MM (00:00–23:59)", n, w.End)}
		}
		if slot.start == slot.end {
			return nil, &ValidationError{Message: fmt.Sprintf("window %d: start and end are the same time", n)}
		}
		cs.slots = append(cs.slots, slot)
		parts = append(parts, slotSummary(slot))
	}
	cs.summary = strings.Join(parts, "; ") + " " + tz
	return cs, nil
}

// compileOnce validates a one-time window.
func compileOnce(o *MaintenanceOnce, loc *time.Location, tz string) (*compiledSchedule, error) {
	start, err := time.ParseInLocation(maintenanceOnceLayout, strings.TrimSpace(o.Start), loc)
	if err != nil {
		return nil, &ValidationError{Message: fmt.Sprintf("one-time window: start %q must be YYYY-MM-DDTHH:MM", o.Start)}
	}
	end, err := time.ParseInLocation(maintenanceOnceLayout, strings.TrimSpace(o.End), loc)
	if err != nil {
		return nil, &ValidationError{Message: fmt.Sprintf("one-time window: end %q must be YYYY-MM-DDTHH:MM", o.End)}
	}
	if !end.After(start) {
		return nil, &ValidationError{Message: "one-time window: end must be after start"}
	}
	if end.Sub(start) > maxMaintenanceOnceSpan {
		return nil, &ValidationError{Message: "one-time window: it can last at most 14 days"}
	}
	return &compiledSchedule{loc: loc, tz: tz, once: true, onceStart: start, onceEnd: end,
		summary: onceSummary(start, end) + " " + tz}, nil
}

// onceSummary is "16 Nov 22:00 – 17 Nov 01:00", with years when they differ.
func onceSummary(start, end time.Time) string {
	layout := "2 Jan 15:04"
	if start.Year() != end.Year() {
		layout = "2 Jan 2006 15:04"
	}
	return start.Format(layout) + " – " + end.Format(layout)
}

func slotSummary(s compiledSlot) string {
	var days []string
	for _, wd := range weekOrder {
		if s.days[wd.day] {
			days = append(days, wd.label)
		}
	}
	clock := func(m int) string { return fmt.Sprintf("%02d:%02d", m/60, m%60) }
	return strings.Join(days, ", ") + " " + clock(s.start) + "–" + clock(s.end)
}

// normalizeMaintenanceSchedule validates a schedule and returns it re-encoded in
// its canonical form, for storing.
func normalizeMaintenanceSchedule(raw string) (RawJSON, error) {
	if _, err := parseMaintenanceSchedule([]byte(raw)); err != nil {
		return nil, err
	}
	var s MaintenanceSchedule
	_ = json.Unmarshal([]byte(raw), &s)
	s.Timezone = strings.TrimSpace(s.Timezone)
	if s.Once != nil {
		s.Once.Start, s.Once.End = strings.TrimSpace(s.Once.Start), strings.TrimSpace(s.Once.End)
	}
	for i := range s.Windows {
		w := &s.Windows[i]
		w.Start, w.End = strings.TrimSpace(w.Start), strings.TrimSpace(w.End)
		for j := range w.Days {
			w.Days[j] = strings.ToLower(strings.TrimSpace(w.Days[j]))
		}
	}
	out, err := json.Marshal(s)
	if err != nil {
		return nil, err
	}
	return RawJSON(out), nil
}

// inWindow reports whether t falls inside one of the schedule's windows, judged
// on the wall clock of the schedule's timezone. A window that ends at or before
// its start runs past midnight into the next day.
func (cs *compiledSchedule) inWindow(t time.Time) bool {
	if cs.once {
		return !t.Before(cs.onceStart) && t.Before(cs.onceEnd)
	}
	local := t.In(cs.loc)
	minute := local.Hour()*60 + local.Minute()
	today := local.Weekday()
	yesterday := (today + 6) % 7
	for _, s := range cs.slots {
		if s.end > s.start {
			if s.days[today] && minute >= s.start && minute < s.end {
				return true
			}
			continue
		}
		// Crosses midnight: the evening part on a listed day, the morning part on
		// the day after a listed day.
		if s.days[today] && minute >= s.start {
			return true
		}
		if s.days[yesterday] && minute < s.end {
			return true
		}
	}
	return false
}

// maintenanceScheduleOf parses a rule's stored schedule; nil when it has none or
// it does not parse (such a rule never matches).
func maintenanceScheduleOf(rule *TriageRule) *compiledSchedule {
	if rule == nil || rule.Schedule == nil {
		return nil
	}
	key := string(*rule.Schedule)
	if v, ok := compiledSchedules.Load(key); ok {
		cs, _ := v.(*compiledSchedule)
		return cs
	}
	cs, err := parseMaintenanceSchedule(*rule.Schedule)
	if err != nil {
		cs = nil
	}
	compiledSchedules.Store(key, cs)
	return cs
}

// compiledSchedules caches parsed schedules by their stored JSON, so matching an
// alert does not re-parse a rule's schedule. A nil entry is a schedule that does
// not parse. Schedules are small and few, and an edited one gets a new key.
var compiledSchedules sync.Map

// maintenanceFireTime is the time an alert is judged at: its starts_at when that
// is within [now-24h, now+5m], else now.
func maintenanceFireTime(event *models.Event, now time.Time) time.Time {
	if event != nil && event.StartsAt != nil {
		s := *event.StartsAt
		if !s.Before(now.Add(-maintenanceFireTimeLookback)) && !s.After(now.Add(maintenanceFireTimeLookahead)) {
			return s
		}
	}
	return now
}

// matchMaintenanceRule returns the decision if the rule's schedule covers the
// fire time. The caller has already matched the rule's criteria.
func matchMaintenanceRule(rule *TriageRule, fireTime time.Time) *MaintenanceMatch {
	cs := maintenanceScheduleOf(rule)
	if cs == nil || !cs.inWindow(fireTime) {
		return nil
	}
	return &MaintenanceMatch{RuleID: rule.ID, RuleName: deref(rule.Name), Window: cs.summary}
}

// writeMaintenanceLabels stores the consumer path's decision on the alert and
// keeps the in-memory alert in sync, so nothing that writes it back later drops
// it. A label already there is overwritten: the decision is the triage's own, and
// a sender-set value must not block it.
func writeMaintenanceLabels(ctx context.Context, db *sqlx.DB, event *models.Event, m *MaintenanceMatch) {
	if db == nil || event == nil || event.Id == "" || m == nil {
		return
	}
	set := map[string]string{labelMaintenanceRule: m.RuleID, labelMaintenanceWindow: m.Window}
	raw, err := json.Marshal(set)
	if err != nil {
		return
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE events SET labels = COALESCE(labels, '{}'::jsonb) || $2::jsonb
		WHERE id = $1`, event.Id, string(raw)); err != nil {
		slog.ErrorContext(ctx, "maintenance window: failed to store decision", "event_id", event.Id, "error", err)
		return
	}
	if labels := jsonObject(event.Labels); labels != nil {
		for k, v := range set {
			labels[k] = v
		}
		return
	}
	var j models.Json
	if json.Unmarshal(raw, &j) == nil {
		event.Labels = &j
	}
}

// maintenanceRuleLookup returns the name of a maintenance_window rule of the
// tenant that applies to the account (enabled or not), or ok=false. A var so
// tests can run without a database.
var maintenanceRuleLookup = func(ctx context.Context, db *sqlx.DB, ruleID, tenantID, accountID string) (string, bool) {
	if db == nil {
		return "", false
	}
	// A label is sender-writable: anything that is not a UUID is not a rule.
	if _, err := uuid.Parse(ruleID); err != nil {
		return "", false
	}
	var name sql.NullString
	err := db.GetContext(ctx, &name, `
		SELECT name FROM event_triage_rules
		WHERE id = $1::uuid AND rule_type = '`+RuleTypeMaintenanceWindow+`'
		  AND tenant_id = $2::uuid
		  AND (account_id IS NULL OR account_id = $3::uuid)`, ruleID, tenantID, accountID)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.WarnContext(ctx, "maintenance window: rule lookup failed", "rule_id", ruleID, "error", err)
		}
		return "", false
	}
	return name.String, true
}

// maintenanceDecisionFromLabels reads the stored decision back, or nil. It never
// re-evaluates the schedule: the decision was made at the alert's fire time.
func maintenanceDecisionFromLabels(ctx context.Context, db *sqlx.DB, event *models.Event) *MaintenanceMatch {
	if event == nil {
		return nil
	}
	labels := jsonObject(event.Labels)
	ruleID, _ := labels[labelMaintenanceRule].(string)
	ruleID = strings.TrimSpace(ruleID)
	tenant, account := deref(event.Tenant), deref(event.CloudAccountId)
	if ruleID == "" || tenant == "" || account == "" {
		return nil
	}
	name, ok := maintenanceRuleLookup(ctx, db, ruleID, tenant, account)
	if !ok {
		return nil
	}
	window, _ := labels[labelMaintenanceWindow].(string)
	return &MaintenanceMatch{RuleID: ruleID, RuleName: name, Window: window}
}

// decideMaintenance returns the alert's maintenance decision. On the consumer
// path a window the rules matched is written onto the labels first; every path
// then reads the labels back.
func decideMaintenance(ctx context.Context, db *sqlx.DB, event *models.Event, ruleResult *TriageRuleResult, fromConsumer bool) *MaintenanceMatch {
	if fromConsumer {
		if ruleResult != nil && ruleResult.Maintenance != nil {
			writeMaintenanceLabels(ctx, db, event, ruleResult.Maintenance)
		} else {
			// The consumer path is where the decision is made. A decision label the
			// rules did not just produce came from the sender: drop it.
			clearMaintenanceLabels(ctx, db, event)
			return nil
		}
	}
	return maintenanceDecisionFromLabels(ctx, db, event)
}

// clearMaintenanceLabels removes maintenance decision labels from the alert, in
// the database and in memory. A no-op when it carries none.
func clearMaintenanceLabels(ctx context.Context, db *sqlx.DB, event *models.Event) {
	if event == nil {
		return
	}
	labels := jsonObject(event.Labels)
	_, hasRule := labels[labelMaintenanceRule]
	_, hasWindow := labels[labelMaintenanceWindow]
	if !hasRule && !hasWindow {
		return
	}
	delete(labels, labelMaintenanceRule)
	delete(labels, labelMaintenanceWindow)
	if db == nil || event.Id == "" {
		return
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE events SET labels = labels - $2 - $3
		WHERE id = $1`, event.Id, labelMaintenanceRule, labelMaintenanceWindow); err != nil {
		slog.ErrorContext(ctx, "maintenance window: failed to clear sender-set decision", "event_id", event.Id, "error", err)
	}
}

// annotateMaintenance records on the score breakdown that the alert fired inside
// a maintenance window, so its notifications are paused (#44131). It changes
// nothing about the score or priority.
func annotateMaintenance(result *ScoreResult, m *MaintenanceMatch) {
	if result == nil || m == nil {
		return
	}
	if result.Factors == nil {
		result.Factors = map[string]interface{}{}
	}
	result.Factors["notifications_paused"] = true
	result.Factors["maintenance_rule_id"] = m.RuleID
	result.Factors["maintenance_rule_name"] = m.RuleName
	result.Factors["maintenance_window"] = m.Window
}

// MaintenanceForEvent returns the stored maintenance decision of a stored alert,
// or nil: the decision labels, honoured only when they name a maintenance_window
// rule of the alert's tenant and account. The notification gates use it.
func MaintenanceForEvent(ctx context.Context, db *sqlx.DB, eventID string) *MaintenanceMatch {
	if db == nil || eventID == "" {
		return nil
	}
	var row struct {
		Tenant  sql.NullString `db:"tenant"`
		Account sql.NullString `db:"cloud_account_id"`
		Labels  *models.Json   `db:"labels"`
	}
	if err := db.GetContext(ctx, &row, `SELECT tenant::text, cloud_account_id::text, labels FROM events WHERE id = $1`, eventID); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.WarnContext(ctx, "maintenance window: event lookup failed", "event_id", eventID, "error", err)
		}
		return nil
	}
	if !row.Tenant.Valid || !row.Account.Valid {
		return nil
	}
	return maintenanceDecisionFromLabels(ctx, db, &models.Event{Id: eventID, Tenant: &row.Tenant.String, CloudAccountId: &row.Account.String, Labels: row.Labels})
}

package triage

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"nudgebee/services/internal/database/models"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// maintenanceTestDB is muteTestDB plus what the rule loader, the match recorder,
// the bulk writers and the per-event correction touch.
func maintenanceTestDB(t *testing.T) *sqlx.DB {
	t.Helper()
	db := muteTestDB(t)
	for _, stmt := range []string{
		`ALTER TABLE event_triage_rules ADD COLUMN match_count int NOT NULL DEFAULT 0, ADD COLUMN last_matched_at timestamptz,
			ADD COLUMN match_occurrence_greater_than int`,
		`CREATE TABLE event_triage_rule_overrides (system_rule_id uuid, account_id uuid, disabled bool)`,
		`CREATE TABLE event_triage_rule_matches (event_id uuid, rule_id uuid, cloud_account_id uuid, tenant_id uuid,
			rule_type text, action text, UNIQUE (event_id, rule_id, cloud_account_id))`,
		`CREATE TABLE events (id uuid PRIMARY KEY, tenant uuid, cloud_account_id uuid, labels jsonb, starts_at timestamp,
			nb_status text, computed_score int, computed_priority text, score_factors jsonb, score_confidence float,
			updated_at timestamp, fingerprint text, aggregation_key text, subject_namespace text, subject_owner text,
			source text, priority text, finding_type text, title text)`,
		`CREATE TABLE event_classification (event_id uuid, corrected_priority text, classified_by uuid)`,
	} {
		_, err := db.Exec(stmt)
		require.NoError(t, err, stmt)
	}
	clearRulesCache()
	t.Cleanup(clearRulesCache)
	return db
}

func clearRulesCache() {
	triageRulesCacheMu.Lock()
	triageRulesCache = make(map[string]triageRulesCacheEntry)
	triageRulesCacheMu.Unlock()
}

func createMaintenanceRule(t *testing.T, db *sqlx.DB, name, schedule string, priority int, matchLabels string) *TriageRule {
	t.Helper()
	req := CreateTriageRuleRequest{RuleType: RuleTypeMaintenanceWindow, Action: "whatever the client sent",
		Name: &name, Schedule: &schedule, Priority: &priority}
	if matchLabels != "" {
		req.MatchLabels = &matchLabels
	}
	rule, err := CreateTriageRule(context.Background(), db, req, muteAccount, muteTenant, muteUser)
	require.NoError(t, err)
	return rule
}

// allDay covers every minute of every day.
const allDay = `{"timezone":"UTC","windows":[{"days":["mon","tue","wed","thu","fri","sat","sun"],"start":"00:00","end":"12:00"},
	{"days":["mon","tue","wed","thu","fri","sat","sun"],"start":"12:00","end":"00:00"}]}`

// neverNear is a one-hour window three days away from t.
func neverNear(t time.Time) string {
	day := weekOrder[(int(t.UTC().Weekday())+6+3)%7].key
	return `{"timezone":"UTC","windows":[{"days":["` + day + `"],"start":"00:00","end":"01:00"}]}`
}

// AC7: the write path and the DB constraint; the enable toggle keeps the schedule.
func TestMaintenanceRuleWritePath_DB(t *testing.T) {
	db := maintenanceTestDB(t)
	ctx := context.Background()

	rule := createMaintenanceRule(t, db, "Site X patching", `{"timezone":"Asia/Dubai","windows":[{"days":["SUN"],"start":"02:00","end":"06:00"}]}`, 200, `{"group":"Site X"}`)
	assert.Equal(t, ActionPauseNotifications, rule.Action, "the server sets the action")
	require.NotNil(t, rule.Schedule)
	assert.JSONEq(t, dubaiSunday, string(*rule.Schedule), "stored in canonical form")

	rules, err := GetTriageRules(ctx, db, GetTriageRulesRequest{}, []string{muteAccount}, muteTenant)
	require.NoError(t, err)
	require.Len(t, rules, 1)
	require.NotNil(t, rules[0].Schedule)
	assert.JSONEq(t, dubaiSunday, string(*rules[0].Schedule))
	out, err := json.Marshal(rules[0])
	require.NoError(t, err)
	assert.Contains(t, string(out), `"schedule":{`, "the API returns the schedule as an object")

	// Disable, then Enable the way the rules list does: the rule resent without a schedule.
	require.NoError(t, DeleteTriageRule(ctx, db, rule.ID, false, muteAccount, muteTenant))
	on := true
	updated, err := UpdateTriageRule(ctx, db, UpdateTriageRuleRequest{RuleID: rule.ID, RuleType: RuleTypeMaintenanceWindow,
		Action: rule.Action, Name: rule.Name, MatchLabels: rule.MatchLabels, Enabled: &on}, muteAccount, muteTenant, muteUser)
	require.NoError(t, err)
	assert.True(t, updated.Enabled)
	require.NotNil(t, updated.Schedule, "the enable toggle keeps the schedule")
	assert.JSONEq(t, dubaiSunday, string(*updated.Schedule))

	// An edit with a schedule replaces it.
	newSchedule := `{"timezone":"UTC","windows":[{"days":["sat"],"start":"22:00","end":"02:00"}]}`
	// An update must carry the match criteria (it replaces them), so one without
	// any is refused rather than turning the rule into match-everything.
	_, err = UpdateTriageRule(ctx, db, UpdateTriageRuleRequest{RuleID: rule.ID, RuleType: RuleTypeMaintenanceWindow,
		Name: rule.Name, Schedule: &newSchedule}, muteAccount, muteTenant, muteUser)
	require.ErrorIs(t, err, errMaintenanceNeedsCriteria)
	updated, err = UpdateTriageRule(ctx, db, UpdateTriageRuleRequest{RuleID: rule.ID, RuleType: RuleTypeMaintenanceWindow,
		Name: rule.Name, MatchLabels: rule.MatchLabels, Schedule: &newSchedule}, muteAccount, muteTenant, muteUser)
	require.NoError(t, err)
	assert.JSONEq(t, newSchedule, string(*updated.Schedule))
	assert.Equal(t, ActionPauseNotifications, updated.Action)

	bad := `{"timezone":"UTC","windows":[{"days":["sat"],"start":"22:00","end":"22:00"}]}`
	_, err = UpdateTriageRule(ctx, db, UpdateTriageRuleRequest{RuleID: rule.ID, RuleType: RuleTypeMaintenanceWindow,
		Name: rule.Name, Schedule: &bad}, muteAccount, muteTenant, muteUser)
	assert.Error(t, err, "start = end is refused on update too")

	// Changing the type to or from maintenance_window is refused.
	_, err = UpdateTriageRule(ctx, db, UpdateTriageRuleRequest{RuleID: rule.ID, RuleType: RuleTypeSuppression,
		Action: ActionSuppress, Name: rule.Name}, muteAccount, muteTenant, muteUser)
	assert.ErrorContains(t, err, "maintenance window")
	supp, err := CreateTriageRule(ctx, db, CreateTriageRuleRequest{RuleType: RuleTypeSuppression, Action: ActionSuppress,
		Name: strPtr("noise")}, muteAccount, muteTenant, muteUser)
	require.NoError(t, err)
	_, err = UpdateTriageRule(ctx, db, UpdateTriageRuleRequest{RuleID: supp.ID, RuleType: RuleTypeMaintenanceWindow,
		Name: supp.Name, MatchLabels: rule.MatchLabels, Schedule: &newSchedule}, muteAccount, muteTenant, muteUser)
	assert.ErrorContains(t, err, "cannot be changed to or from a maintenance window")

	// A schedule on another type, or none on this type, is refused by the handler...
	_, err = CreateTriageRule(ctx, db, CreateTriageRuleRequest{RuleType: RuleTypeSuppression, Action: ActionSuppress,
		Name: strPtr("noise 2"), Schedule: &newSchedule}, muteAccount, muteTenant, muteUser)
	assert.Error(t, err)
	_, err = CreateTriageRule(ctx, db, CreateTriageRuleRequest{RuleType: RuleTypeMaintenanceWindow,
		Name: strPtr("no schedule")}, muteAccount, muteTenant, muteUser)
	assert.Error(t, err)
	_, err = CreateTriageRule(ctx, db, CreateTriageRuleRequest{RuleType: RuleTypeMaintenanceWindow, Name: strPtr("retro"),
		Schedule: &newSchedule, ApplyToExisting: true}, muteAccount, muteTenant, muteUser)
	assert.ErrorContains(t, err, "apply to existing")

	// ...and by the DB constraint for any other writer.
	_, err = db.Exec(`INSERT INTO event_triage_rules (id, rule_type, action) VALUES (gen_random_uuid(), 'maintenance_window', 'x')`)
	assert.ErrorContains(t, err, "event_triage_rules_schedule_type_check")
	_, err = db.Exec(`INSERT INTO event_triage_rules (id, rule_type, action, schedule) VALUES (gen_random_uuid(), 'suppression', 'suppress', '{}')`)
	assert.ErrorContains(t, err, "event_triage_rules_schedule_type_check")
}

func insertEvent(t *testing.T, db *sqlx.DB, id string, startsAt time.Time, labels, scoreFactors string, score int, priority string) {
	t.Helper()
	var factors any
	if scoreFactors != "" {
		factors = scoreFactors
	}
	_, err := db.Exec(`INSERT INTO events (id, tenant, cloud_account_id, labels, starts_at, nb_status, computed_score,
		computed_priority, score_factors, title) VALUES ($1, $2, $3, $4, $5, 'OPEN', $6, $7, $8, 'disk full on db-01')`,
		id, muteTenant, muteAccount, labels, startsAt.UTC(), score, priority, factors)
	require.NoError(t, err)
}

func eventFor(t *testing.T, id string, startsAt time.Time, labels string) *models.Event {
	t.Helper()
	ev := eventWithLabels(t, labels)
	tenant, account := muteTenant, muteAccount
	ev.Id, ev.Tenant, ev.CloudAccountId, ev.StartsAt = id, &tenant, &account, &startsAt
	return ev
}

// AC1 matching: only the consumer path evaluates; first rule by priority wins;
// the match is recorded; other rule types are unaffected.
func TestCheckTriageRules_MaintenanceWindow_DB(t *testing.T) {
	db := maintenanceTestDB(t)
	ctx := context.Background()
	now := time.Now().UTC().Truncate(time.Second)
	fired := now.Add(-time.Hour)

	second := createMaintenanceRule(t, db, "second", allDay, 300, `{"group":"Site X"}`)
	first := createMaintenanceRule(t, db, "first", allDay, 100, `{"group":"Site X"}`)
	createMaintenanceRule(t, db, "closed now", neverNear(fired), 50, `{"group":"Site X"}`)
	createMaintenanceRule(t, db, "other site", allDay, 10, `{"group":"Site Y"}`)
	_ = second
	clearRulesCache()

	id := "66666666-0000-4000-8000-000000000001"
	insertEvent(t, db, id, fired, `{"group":"Site X"}`, "", 0, "")
	ev := eventFor(t, id, fired, `{"group":"Site X"}`)

	res, err := checkTriageRules(ctx, db, ev, 1, false)
	require.NoError(t, err)
	assert.Nil(t, res, "a re-score does not evaluate maintenance rules")

	res, err = checkTriageRules(ctx, db, ev, 1, true)
	require.NoError(t, err)
	require.NotNil(t, res)
	require.NotNil(t, res.Maintenance)
	assert.Equal(t, first.ID, res.Maintenance.RuleID, "first match by rule priority; a closed window and another site's rule do not match")
	assert.Equal(t, "first", res.Maintenance.RuleName)
	assert.Equal(t, RuleTypeMaintenanceWindow, res.RuleType)
	assert.Nil(t, res.Suppression)
	assert.Nil(t, res.ScoreAdjustment)

	var recorded []string
	require.NoError(t, db.Select(&recorded, `SELECT rule_id::text FROM event_triage_rule_matches WHERE event_id = $1`, id))
	assert.Equal(t, []string{first.ID}, recorded, "the match is recorded like other rules")

	// With a suppression rule too, suppression stays the primary action and the
	// maintenance decision rides along.
	_, err = CreateTriageRule(ctx, db, CreateTriageRuleRequest{RuleType: RuleTypeSuppression, Action: ActionSuppress,
		Name: strPtr("noise"), MatchLabels: strPtr(`{"group":"Site X"}`)}, muteAccount, muteTenant, muteUser)
	require.NoError(t, err)
	clearRulesCache()
	res, err = checkTriageRules(ctx, db, ev, 1, true)
	require.NoError(t, err)
	assert.Equal(t, RuleTypeSuppression, res.RuleType)
	assert.Equal(t, ActionSuppress, res.Action)
	require.NotNil(t, res.Maintenance)
	assert.Equal(t, first.ID, res.Maintenance.RuleID)

	// Out of the window: no decision.
	clearRulesCache()
	_, err = db.Exec(`UPDATE event_triage_rules SET schedule = $1::jsonb WHERE rule_type = 'maintenance_window'`, neverNear(fired))
	require.NoError(t, err)
	res, err = checkTriageRules(ctx, db, ev, 1, true)
	require.NoError(t, err)
	require.NotNil(t, res)
	assert.Nil(t, res.Maintenance)
}

// AC1/AC4: the decision is written once on the consumer path and read back on
// every later score, validated against the rule table.
func TestMaintenanceDecision_StoredAndReadBack_DB(t *testing.T) {
	db := maintenanceTestDB(t)
	ctx := context.Background()
	fired := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)

	rule := createMaintenanceRule(t, db, "Site X patching", allDay, 200, `{"group":"Site X"}`)
	id := "66666666-0000-4000-8000-000000000002"
	insertEvent(t, db, id, fired, `{"group":"Site X","nb_maintenance_rule":"not-a-uuid"}`, "", 0, "")
	ev := eventFor(t, id, fired, `{"group":"Site X","nb_maintenance_rule":"not-a-uuid"}`)

	res, err := checkTriageRules(ctx, db, ev, 1, true)
	require.NoError(t, err)
	m := decideMaintenance(ctx, db, ev, res, true)
	require.NotNil(t, m, "a sender-set label does not block the triage's own decision")
	assert.Equal(t, rule.ID, m.RuleID)

	var labels map[string]any
	var raw string
	require.NoError(t, db.Get(&raw, `SELECT labels::text FROM events WHERE id = $1`, id))
	require.NoError(t, json.Unmarshal([]byte(raw), &labels))
	assert.Equal(t, rule.ID, labels[labelMaintenanceRule])
	assert.Equal(t, "Mon, Tue, Wed, Thu, Fri, Sat, Sun 00:00–12:00; Mon, Tue, Wed, Thu, Fri, Sat, Sun 12:00–00:00 UTC", labels[labelMaintenanceWindow])
	assert.Equal(t, "Site X", labels["group"], "merged, not replaced")
	assert.Equal(t, rule.ID, jsonObject(ev.Labels)[labelMaintenanceRule], "the in-memory alert matches the row")

	// AC4d: a re-score reads it back, after the window closed, after a re-fire moved
	// starts_at, after the rule was disabled.
	_, err = db.Exec(`UPDATE event_triage_rules SET schedule = $1::jsonb, enabled = FALSE WHERE id = $2`, neverNear(fired), rule.ID)
	require.NoError(t, err)
	moved := fired.Add(72 * time.Hour)
	ev.StartsAt = &moved
	res, err = checkTriageRules(ctx, db, ev, 1, false)
	require.NoError(t, err)
	m = decideMaintenance(ctx, db, ev, res, false)
	require.NotNil(t, m)
	assert.Equal(t, rule.ID, m.RuleID)

	// The rule must belong to the alert's tenant and account.
	_, err = db.Exec(`UPDATE event_triage_rules SET account_id = gen_random_uuid() WHERE id = $1`, rule.ID)
	require.NoError(t, err)
	assert.Nil(t, decideMaintenance(ctx, db, ev, nil, false), "another account's rule is not honoured")
	_, err = db.Exec(`UPDATE event_triage_rules SET account_id = NULL, tenant_id = gen_random_uuid() WHERE id = $1`, rule.ID)
	require.NoError(t, err)
	assert.Nil(t, decideMaintenance(ctx, db, ev, nil, false), "another tenant's rule is not honoured")
	_, err = db.Exec(`UPDATE event_triage_rules SET account_id = $2, tenant_id = $3 WHERE id = $1`, rule.ID, muteAccount, muteTenant)
	require.NoError(t, err)
	require.NotNil(t, decideMaintenance(ctx, db, ev, nil, false))

	// A rule id of another type is not a maintenance decision (AC4e).
	supp, err := CreateTriageRule(ctx, db, CreateTriageRuleRequest{RuleType: RuleTypeSuppression, Action: ActionSuppress,
		Name: strPtr("noise")}, muteAccount, muteTenant, muteUser)
	require.NoError(t, err)
	forged := eventFor(t, id, fired, fmt.Sprintf(`{"nb_maintenance_rule":%q}`, supp.ID))
	assert.Nil(t, decideMaintenance(ctx, db, forged, nil, false))

	// AC4d: deleting the rule ends the decision.
	require.NoError(t, DeleteTriageRule(ctx, db, rule.ID, true, muteAccount, muteTenant))
	assert.Nil(t, decideMaintenance(ctx, db, ev, nil, false))
}

// The notification gates read the stored decision through MaintenanceForEvent:
// honoured only for a maintenance rule of the alert's own tenant and account.
func TestMaintenanceForEvent_DB(t *testing.T) {
	db := maintenanceTestDB(t)
	ctx := context.Background()
	rule := createMaintenanceRule(t, db, "Site X patching", dubaiSunday, 200, `{"group":"Site X"}`)

	paused := "66666666-0000-4000-8000-000000000010"
	insertEvent(t, db, paused, time.Now().UTC(), `{"nb_maintenance_rule":"`+rule.ID+`","nb_maintenance_window":"Sun 02:00–06:00 Asia/Dubai"}`, "", 30, "P3")
	m := MaintenanceForEvent(ctx, db, paused)
	require.NotNil(t, m)
	assert.Equal(t, rule.ID, m.RuleID)
	assert.Equal(t, "Site X patching", m.RuleName)

	unknown := "66666666-0000-4000-8000-000000000011"
	insertEvent(t, db, unknown, time.Now().UTC(), `{"nb_maintenance_rule":"55555555-0000-4000-8000-000000000009"}`, "", 30, "P3")
	assert.Nil(t, MaintenanceForEvent(ctx, db, unknown), "a label naming no maintenance rule does not pause anything")

	plain := "66666666-0000-4000-8000-000000000012"
	insertEvent(t, db, plain, time.Now().UTC(), `{}`, "", 30, "P3")
	assert.Nil(t, MaintenanceForEvent(ctx, db, plain))
	assert.Nil(t, MaintenanceForEvent(ctx, db, "66666666-0000-4000-8000-0000000000ff"), "no such event")
}

// AC8: preview filters candidates by schedule and never reports a suppression.
func TestPreviewTriageRule_MaintenanceWindow_DB(t *testing.T) {
	db := maintenanceTestDB(t)
	ctx := context.Background()
	inside := at(t, "Asia/Dubai", "2026-11-15 03:00")
	outside := at(t, "Asia/Dubai", "2026-11-16 03:00")
	insertEvent(t, db, "66666666-0000-4000-8000-000000000030", inside, `{"group":"Site X"}`, "", 30, "P3")
	insertEvent(t, db, "66666666-0000-4000-8000-000000000031", outside, `{"group":"Site X"}`, "", 30, "P3")
	insertEvent(t, db, "66666666-0000-4000-8000-000000000032", inside, `{"group":"Site Y"}`, "", 30, "P3")
	schedule := dubaiSunday
	resp, err := PreviewTriageRule(ctx, db, RulePreviewRequest{RuleType: RuleTypeMaintenanceWindow, Action: ActionPauseNotifications,
		MatchLabels: strPtr(`{"group":"Site X"}`), Schedule: &schedule}, muteAccount, muteTenant)
	require.NoError(t, err)
	assert.Equal(t, 1, resp.MatchingEventsCount)
	require.Len(t, resp.SampleEvents, 1)
	assert.Equal(t, "66666666-0000-4000-8000-000000000030", resp.SampleEvents[0].ID)
	assert.Equal(t, NBStatusNoChange, resp.NewStatus)

	_, err = PreviewTriageRule(ctx, db, RulePreviewRequest{RuleType: RuleTypeMaintenanceWindow, Action: ActionPauseNotifications},
		muteAccount, muteTenant)
	assert.Error(t, err, "a schedule is needed to preview")
}

// An expired one-time window can still be enabled or disabled from the rules
// list (which resends the stored schedule); a changed schedule that is already
// over is refused.
func TestOneTimeWindow_ExpiredRuleCanBeToggled_DB(t *testing.T) {
	db := maintenanceTestDB(t)
	ctx := context.Background()
	maintenanceNow = func() time.Time { return time.Date(2026, 11, 16, 20, 0, 0, 0, time.UTC) }
	t.Cleanup(func() { maintenanceNow = time.Now })
	once := `{"timezone":"UTC","once":{"start":"2026-11-16T22:00","end":"2026-11-17T01:00"}}`
	rule := createMaintenanceRule(t, db, "Emergency patch", once, 200, `{"group":"Site X"}`)

	maintenanceNow = func() time.Time { return time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC) } // window over
	stored := string(*rule.Schedule)
	on := true
	_, err := UpdateTriageRule(ctx, db, UpdateTriageRuleRequest{RuleID: rule.ID, RuleType: RuleTypeMaintenanceWindow,
		Name: rule.Name, MatchLabels: rule.MatchLabels, Schedule: &stored, Enabled: &on}, muteAccount, muteTenant, muteUser)
	require.NoError(t, err, "resending the stored, expired schedule is allowed")

	other := `{"timezone":"UTC","once":{"start":"2026-11-17T22:00","end":"2026-11-17T23:00"}}`
	_, err = UpdateTriageRule(ctx, db, UpdateTriageRuleRequest{RuleID: rule.ID, RuleType: RuleTypeMaintenanceWindow,
		Name: rule.Name, MatchLabels: rule.MatchLabels, Schedule: &other}, muteAccount, muteTenant, muteUser)
	assert.ErrorContains(t, err, "in the past", "a changed schedule that is already over is refused")
}

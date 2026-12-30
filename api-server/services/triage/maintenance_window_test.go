package triage

import (
	"context"
	"testing"
	"time"

	"nudgebee/services/internal/database/models"

	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	dubaiSunday = `{"timezone":"Asia/Dubai","windows":[{"days":["sun"],"start":"02:00","end":"06:00"}]}`
	maintRuleID = "44444444-0000-4000-8000-000000000001"
)

func mustSchedule(t *testing.T, raw string) *compiledSchedule {
	t.Helper()
	cs, err := parseMaintenanceSchedule([]byte(raw))
	require.NoError(t, err)
	return cs
}

func at(t *testing.T, tz, wall string) time.Time {
	t.Helper()
	loc, err := time.LoadLocation(tz)
	require.NoError(t, err)
	v, err := time.ParseInLocation("2006-01-02 15:04", wall, loc)
	require.NoError(t, err)
	return v
}

// AC7: what a schedule must look like.
func TestParseMaintenanceSchedule_Validation(t *testing.T) {
	cases := map[string]string{
		"empty":             ``,
		"null":              `null`,
		"not an object":     `"sun 02:00"`,
		"no timezone":       `{"windows":[{"days":["sun"],"start":"02:00","end":"06:00"}]}`,
		"unknown timezone":  `{"timezone":"Mars/Olympus","windows":[{"days":["sun"],"start":"02:00","end":"06:00"}]}`,
		"server local zone": `{"timezone":"Local","windows":[{"days":["sun"],"start":"02:00","end":"06:00"}]}`,
		"no windows":        `{"timezone":"UTC","windows":[]}`,
		"no days":           `{"timezone":"UTC","windows":[{"days":[],"start":"02:00","end":"06:00"}]}`,
		"unknown day":       `{"timezone":"UTC","windows":[{"days":["sunday"],"start":"02:00","end":"06:00"}]}`,
		"bad start":         `{"timezone":"UTC","windows":[{"days":["sun"],"start":"2:00","end":"06:00"}]}`,
		"hour 24":           `{"timezone":"UTC","windows":[{"days":["sun"],"start":"24:00","end":"06:00"}]}`,
		"minute 60":         `{"timezone":"UTC","windows":[{"days":["sun"],"start":"02:00","end":"06:60"}]}`,
		"letters":           `{"timezone":"UTC","windows":[{"days":["sun"],"start":"ab:cd","end":"06:00"}]}`,
		"start = end":       `{"timezone":"UTC","windows":[{"days":["sun"],"start":"02:00","end":"02:00"}]}`,
		"15 windows": `{"timezone":"UTC","windows":[` + func() string {
			s := ""
			for i := 0; i < 15; i++ {
				if i > 0 {
					s += ","
				}
				s += `{"days":["sun"],"start":"02:00","end":"03:00"}`
			}
			return s
		}() + `]}`,
	}
	for name, raw := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := parseMaintenanceSchedule([]byte(raw))
			require.Error(t, err)
			var ve *ValidationError
			assert.ErrorAs(t, err, &ve, "a validation error the editor can show")
		})
	}

	fourteen := `{"timezone":"UTC","windows":[`
	for i := 0; i < 14; i++ {
		if i > 0 {
			fourteen += ","
		}
		fourteen += `{"days":["sun"],"start":"02:00","end":"03:00"}`
	}
	_, err := parseMaintenanceSchedule([]byte(fourteen + `]}`))
	assert.NoError(t, err, "14 windows is the limit, not over it")

	_, err = parseMaintenanceSchedule([]byte(`{"timezone":" Asia/Dubai ","windows":[{"days":[" SUN "],"start":"02:00","end":"06:00"}]}`))
	assert.NoError(t, err, "case and spaces are forgiven")
}

func TestNormalizeMaintenanceSchedule_Canonical(t *testing.T) {
	out, err := normalizeMaintenanceSchedule(`{"timezone":" Asia/Dubai ","windows":[{"days":["SUN"],"start":" 02:00","end":"06:00"}]}`)
	require.NoError(t, err)
	assert.JSONEq(t, dubaiSunday, string(out))
}

func TestMaintenanceSchedule_Summary(t *testing.T) {
	assert.Equal(t, "Sun 02:00–06:00 Asia/Dubai", mustSchedule(t, dubaiSunday).summary)
	multi := mustSchedule(t, `{"timezone":"UTC","windows":[{"days":["sun","sat"],"start":"22:00","end":"02:00"},{"days":["wed"],"start":"01:00","end":"01:30"}]}`)
	assert.Equal(t, "Sat, Sun 22:00–02:00; Wed 01:00–01:30 UTC", multi.summary, "days in week order, windows in order")
}

// AC1 and AC5: same-day, cross-midnight and DST windows.
func TestMaintenanceSchedule_InWindow(t *testing.T) {
	cases := []struct {
		name     string
		schedule string
		tz, wall string
		want     bool
	}{
		// 2026-11-15 is a Sunday.
		{"inside", dubaiSunday, "Asia/Dubai", "2026-11-15 03:00", true},
		{"start is inside", dubaiSunday, "Asia/Dubai", "2026-11-15 02:00", true},
		{"end is outside", dubaiSunday, "Asia/Dubai", "2026-11-15 06:00", false},
		{"before", dubaiSunday, "Asia/Dubai", "2026-11-15 01:59", false},
		{"monday same time", dubaiSunday, "Asia/Dubai", "2026-11-16 03:00", false},
		{"judged in the rule's zone, not UTC", dubaiSunday, "UTC", "2026-11-14 23:00", true}, // Sun 03:00 Dubai
		{"utc sunday 03:00 is dubai 07:00", dubaiSunday, "UTC", "2026-11-15 03:00", false},

		// Sat 22:00 to Sun 02:00.
		{"cross-midnight evening", `{"timezone":"UTC","windows":[{"days":["sat"],"start":"22:00","end":"02:00"}]}`, "UTC", "2026-11-14 23:30", true},
		{"cross-midnight morning after", `{"timezone":"UTC","windows":[{"days":["sat"],"start":"22:00","end":"02:00"}]}`, "UTC", "2026-11-15 01:59", true},
		{"cross-midnight ends", `{"timezone":"UTC","windows":[{"days":["sat"],"start":"22:00","end":"02:00"}]}`, "UTC", "2026-11-15 02:00", false},
		{"cross-midnight not the morning of the listed day", `{"timezone":"UTC","windows":[{"days":["sat"],"start":"22:00","end":"02:00"}]}`, "UTC", "2026-11-14 01:00", false},
		{"cross-midnight sun into mon", `{"timezone":"UTC","windows":[{"days":["sun"],"start":"23:00","end":"01:00"}]}`, "UTC", "2026-11-16 00:30", true},
		{"end before start", `{"timezone":"UTC","windows":[{"days":["fri"],"start":"20:00","end":"08:00"}]}`, "UTC", "2026-11-14 07:59", true},

		// Europe/London: clocks go forward 01:00 -> 02:00 on Sun 2026-03-29 and back
		// 02:00 -> 01:00 on Sun 2026-10-25. Windows are wall-clock times.
		{"dst spring: wall 02:30 inside", `{"timezone":"Europe/London","windows":[{"days":["sun"],"start":"00:30","end":"03:00"}]}`, "Europe/London", "2026-03-29 02:30", true},
		{"dst spring: wall 03:00 outside", `{"timezone":"Europe/London","windows":[{"days":["sun"],"start":"00:30","end":"03:00"}]}`, "Europe/London", "2026-03-29 03:00", false},
		{"dst spring: 02:00-04:00 window covers 03:00 BST", `{"timezone":"Europe/London","windows":[{"days":["sun"],"start":"02:00","end":"04:00"}]}`, "UTC", "2026-03-29 02:00", true},
		{"dst autumn: 01:30 BST before the window", `{"timezone":"Europe/London","windows":[{"days":["sun"],"start":"02:00","end":"04:00"}]}`, "UTC", "2026-10-25 00:30", false},
		{"dst autumn: 02:30 GMT inside", `{"timezone":"Europe/London","windows":[{"days":["sun"],"start":"02:00","end":"04:00"}]}`, "UTC", "2026-10-25 02:30", true},
		{"dst autumn: repeated 01:xx hour inside both times (first)", `{"timezone":"Europe/London","windows":[{"days":["sun"],"start":"01:00","end":"02:00"}]}`, "UTC", "2026-10-25 00:30", true},
		{"dst autumn: repeated 01:xx hour inside both times (second)", `{"timezone":"Europe/London","windows":[{"days":["sun"],"start":"01:00","end":"02:00"}]}`, "UTC", "2026-10-25 01:30", true},
		{"dst summer offset applies", `{"timezone":"Europe/London","windows":[{"days":["mon"],"start":"09:00","end":"10:00"}]}`, "UTC", "2026-07-06 08:30", true},
		{"dst winter offset applies", `{"timezone":"Europe/London","windows":[{"days":["mon"],"start":"09:00","end":"10:00"}]}`, "UTC", "2026-01-05 08:30", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			assert.Equal(t, c.want, mustSchedule(t, c.schedule).inWindow(at(t, c.tz, c.wall)))
		})
	}
}

func TestMatchMaintenanceRule_UnparsableNeverMatches(t *testing.T) {
	fire := at(t, "Asia/Dubai", "2026-11-15 03:00")
	good := RawJSON(dubaiSunday)
	bad := RawJSON(`{"timezone":"Nowhere/Land","windows":[{"days":["sun"],"start":"00:00","end":"23:59"}]}`)
	name := "Site X patching"
	m := matchMaintenanceRule(&TriageRule{ID: maintRuleID, Name: &name, Schedule: &good}, fire)
	require.NotNil(t, m)
	assert.Equal(t, MaintenanceMatch{RuleID: maintRuleID, RuleName: name, Window: "Sun 02:00–06:00 Asia/Dubai"}, *m)
	assert.Nil(t, matchMaintenanceRule(&TriageRule{ID: maintRuleID, Schedule: &bad}, fire))
	assert.Nil(t, matchMaintenanceRule(&TriageRule{ID: maintRuleID}, fire), "no schedule, no match")
}

func TestMaintenanceFireTime(t *testing.T) {
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	ev := func(d time.Duration) *models.Event { s := now.Add(d); return &models.Event{StartsAt: &s} }
	assert.Equal(t, now.Add(-3*time.Hour), maintenanceFireTime(ev(-3*time.Hour), now), "a recent starts_at is the fire time")
	assert.Equal(t, now.Add(-24*time.Hour), maintenanceFireTime(ev(-24*time.Hour), now))
	assert.Equal(t, now.Add(5*time.Minute), maintenanceFireTime(ev(5*time.Minute), now))
	assert.Equal(t, now, maintenanceFireTime(ev(-25*time.Hour), now), "a stale starts_at is not trusted")
	assert.Equal(t, now, maintenanceFireTime(ev(6*time.Minute), now), "a future starts_at is not trusted")
	assert.Equal(t, now, maintenanceFireTime(&models.Event{}, now))
}

func maintenanceDecision() *MaintenanceMatch {
	return &MaintenanceMatch{RuleID: maintRuleID, RuleName: "Site X patching", Window: "Sun 02:00–06:00 Asia/Dubai"}
}

// The maintenance window pauses notifications; the score, priority, band and
// authority are what they would be without it.
func TestAnnotateMaintenance_LeavesTheScoreAlone(t *testing.T) {
	cases := map[string]*ScoreResult{
		"class verdict":          {Score: 92, Priority: "P0", Factors: map[string]interface{}{"scoring_path": "llm_verdict", "band": "P1..P0"}},
		"human event correction": absoluteHumanResult("P1", authorityHumanEvent, ""),
		"class pin":              absoluteHumanResult("P0", authorityHumanClass, "pin-rule"),
		"low score":              verdictResult(12),
	}
	for name, r := range cases {
		before := *r
		beforeFactors := map[string]interface{}{}
		for k, v := range r.Factors {
			beforeFactors[k] = v
		}
		annotateMaintenance(r, maintenanceDecision())
		assert.Equal(t, before.Score, r.Score, name)
		assert.Equal(t, before.Priority, r.Priority, name)
		for k, v := range beforeFactors {
			assert.Equal(t, v, r.Factors[k], "%s: factor %s unchanged", name, k)
		}
		assert.Equal(t, true, r.Factors["notifications_paused"], name)
		assert.Equal(t, maintRuleID, r.Factors["maintenance_rule_id"], name)
		assert.Equal(t, "Site X patching", r.Factors["maintenance_rule_name"], name)
		assert.Equal(t, "Sun 02:00–06:00 Asia/Dubai", r.Factors["maintenance_window"], name)
	}
}

// Without a decision nothing changes.
func TestAnnotateMaintenance_NoDecisionIsANoOp(t *testing.T) {
	r := verdictResult(70)
	beforeFactors := map[string]interface{}{}
	for k, v := range r.Factors {
		beforeFactors[k] = v
	}
	annotateMaintenance(r, nil)
	assert.Equal(t, beforeFactors, r.Factors)
	annotateMaintenance(nil, maintenanceDecision()) // no panic
}

func stubMaintenanceRules(t *testing.T, known map[string]string) *[]string {
	t.Helper()
	var asked []string
	prev := maintenanceRuleLookup
	maintenanceRuleLookup = func(_ context.Context, _ *sqlx.DB, ruleID, tenantID, accountID string) (string, bool) {
		asked = append(asked, ruleID+"|"+tenantID+"|"+accountID)
		name, ok := known[ruleID]
		return name, ok
	}
	t.Cleanup(func() { maintenanceRuleLookup = prev })
	return &asked
}

// AC4d/e: the stored decision is read back on every score and never
// re-evaluated; it holds only while the rule exists for the alert's tenant and
// account.
func TestMaintenanceDecisionFromLabels(t *testing.T) {
	asked := stubMaintenanceRules(t, map[string]string{maintRuleID: "Site X patching (renamed)"})
	ev := eventWithLabels(t, `{"nb_maintenance_rule":"`+maintRuleID+`","nb_maintenance_window":"Sun 02:00–06:00 Asia/Dubai"}`)
	// A re-fire that moved starts_at far outside the window does not matter.
	monday := at(t, "Asia/Dubai", "2026-11-16 10:00")
	ev.StartsAt = &monday

	m := decideMaintenance(context.Background(), nil, ev, nil, false)
	require.NotNil(t, m, "a re-score after the window still gives P3")
	assert.Equal(t, MaintenanceMatch{RuleID: maintRuleID, RuleName: "Site X patching (renamed)", Window: "Sun 02:00–06:00 Asia/Dubai"}, *m)
	assert.Equal(t, []string{maintRuleID + "|" + *ev.Tenant + "|" + *ev.CloudAccountId}, *asked, "checked against the alert's own tenant and account")

	sender := eventWithLabels(t, `{"nb_maintenance_rule":"55555555-0000-4000-8000-000000000009","nb_maintenance_window":"always"}`)
	assert.Nil(t, decideMaintenance(context.Background(), nil, sender, nil, false), "an unknown rule id has no effect")

	stubMaintenanceRules(t, map[string]string{})
	assert.Nil(t, decideMaintenance(context.Background(), nil, ev, nil, false), "a deleted rule ends the decision")

	assert.Nil(t, decideMaintenance(context.Background(), nil, eventWithLabels(t, `{}`), nil, false))
}

// On the consumer path the decision is made now: a decision label the rules did
// not produce came from the sender and is dropped, even if it names a real rule.
func TestDecideMaintenance_ConsumerDropsSenderLabels(t *testing.T) {
	stubMaintenanceRules(t, map[string]string{maintRuleID: "Site X patching"})
	ev := eventWithLabels(t, `{"nb_maintenance_rule":"`+maintRuleID+`","nb_maintenance_window":"always","team":"noc"}`)

	assert.Nil(t, decideMaintenance(context.Background(), nil, ev, &TriageRuleResult{}, true))
	labels := jsonObject(ev.Labels)
	assert.NotContains(t, labels, labelMaintenanceRule)
	assert.NotContains(t, labels, labelMaintenanceWindow)
	assert.Equal(t, "noc", labels["team"], "other labels are kept")
}

func TestHasMatchCriterion(t *testing.T) {
	s := func(v string) *string { return &v }
	assert.False(t, hasMatchCriterion(nil, s(""), s("  "), s("{}"), s("null")))
	assert.True(t, hasMatchCriterion(nil, s(`{"group":"Site X"}`)))
	assert.True(t, hasMatchCriterion(s("HostDown")))
}

func TestMaintenanceRuleLookup_RejectsANonUUIDWithoutQuerying(t *testing.T) {
	// db is nil-safe; a non-UUID never reaches a query.
	_, ok := maintenanceRuleLookup(context.Background(), &sqlx.DB{}, "'; drop table x; --", "t", "a")
	assert.False(t, ok)
}

// AC7 at the write path: schedule only on this type, required on it, and no
// apply-to-existing.
func TestValidateRuleSchedule(t *testing.T) {
	s := dubaiSunday
	empty := ""

	got, err := validateRuleSchedule(RuleTypeMaintenanceWindow, &s, false, true)
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.JSONEq(t, dubaiSunday, string(*got))

	_, err = validateRuleSchedule(RuleTypeMaintenanceWindow, nil, false, true)
	assert.Error(t, err, "required on create")
	_, err = validateRuleSchedule(RuleTypeMaintenanceWindow, &empty, false, true)
	assert.Error(t, err)
	got, err = validateRuleSchedule(RuleTypeMaintenanceWindow, nil, false, false)
	assert.NoError(t, err, "an update may omit it to keep the stored one")
	assert.Nil(t, got)

	_, err = validateRuleSchedule(RuleTypeMaintenanceWindow, &s, true, true)
	assert.ErrorContains(t, err, "apply to existing")

	for _, typ := range []string{RuleTypeSuppression, RuleTypeScoring, RuleTypeClassification, RuleTypePriorityPin} {
		_, err = validateRuleSchedule(typ, &s, false, true)
		assert.Error(t, err, "%s cannot carry a schedule", typ)
		got, err = validateRuleSchedule(typ, nil, true, true)
		assert.NoError(t, err)
		assert.Nil(t, got)
	}
}

func TestApplyRuleToExistingEvents_RefusesMaintenance(t *testing.T) {
	n, err := ApplyRuleToExistingEvents(context.Background(), nil, &TriageRule{RuleType: RuleTypeMaintenanceWindow}, "acct", "user")
	assert.Zero(t, n)
	assert.ErrorIs(t, err, errMaintenanceApplyToExisting)

	n, err = ApplyRuleToExistingEvents(context.Background(), nil, &TriageRule{RuleType: "something_new"}, "acct", "user")
	assert.Zero(t, n)
	assert.Error(t, err, "an unknown type never falls through to SUPPRESSED")
}

func TestRawJSON_RoundTrip(t *testing.T) {
	var r RawJSON
	require.NoError(t, r.Scan([]byte(dubaiSunday)))
	b, err := r.MarshalJSON()
	require.NoError(t, err)
	assert.JSONEq(t, dubaiSunday, string(b), "marshals as the object, not a string")
	v, err := r.Value()
	require.NoError(t, err)
	assert.IsType(t, "", v, "written as text so Postgres casts it to jsonb")
	require.NoError(t, r.Scan(nil))
	assert.Nil(t, r)
	v, err = r.Value()
	require.NoError(t, err)
	assert.Nil(t, v)
}

// Unplanned maintenance: one window between two moments, in the rule's timezone.
func TestMaintenanceSchedule_OneTime(t *testing.T) {
	cs, err := parseMaintenanceSchedule([]byte(`{"timezone":"Asia/Dubai","once":{"start":"2026-11-16T22:00","end":"2026-11-17T01:00"}}`))
	require.NoError(t, err)
	assert.Equal(t, "16 Nov 22:00 – 17 Nov 01:00 Asia/Dubai", cs.summary)
	cases := []struct {
		wall string
		in   bool
	}{
		{"2026-11-16 21:59", false},
		{"2026-11-16 22:00", true},
		{"2026-11-17 00:30", true},
		{"2026-11-17 01:00", false}, // end is exclusive
		{"2026-11-23 22:30", false}, // does not repeat next week
	}
	for _, c := range cases {
		assert.Equal(t, c.in, cs.inWindow(at(t, "Asia/Dubai", c.wall)), c.wall)
	}
	// Same instant seen from another zone.
	assert.True(t, cs.inWindow(at(t, "UTC", "2026-11-16 19:30")))

	cs, err = parseMaintenanceSchedule([]byte(`{"timezone":"UTC","once":{"start":"2026-12-30T22:00","end":"2027-01-02T01:00"}}`))
	require.NoError(t, err)
	assert.Equal(t, "30 Dec 2026 22:00 – 2 Jan 2027 01:00 UTC", cs.summary)
}

func TestMaintenanceSchedule_OneTimeValidation(t *testing.T) {
	cases := map[string]string{
		"both kinds":   `{"timezone":"UTC","windows":[{"days":["sun"],"start":"02:00","end":"06:00"}],"once":{"start":"2026-11-16T22:00","end":"2026-11-17T01:00"}}`,
		"bad start":    `{"timezone":"UTC","once":{"start":"16/11/2026 22:00","end":"2026-11-17T01:00"}}`,
		"missing end":  `{"timezone":"UTC","once":{"start":"2026-11-16T22:00"}}`,
		"end = start":  `{"timezone":"UTC","once":{"start":"2026-11-16T22:00","end":"2026-11-16T22:00"}}`,
		"end < start":  `{"timezone":"UTC","once":{"start":"2026-11-16T22:00","end":"2026-11-16T21:00"}}`,
		"over 14 days": `{"timezone":"UTC","once":{"start":"2026-11-01T00:00","end":"2026-11-15T00:01"}}`,
		"unknown zone": `{"timezone":"Mars/Olympus","once":{"start":"2026-11-16T22:00","end":"2026-11-17T01:00"}}`,
	}
	for name, raw := range cases {
		_, err := parseMaintenanceSchedule([]byte(raw))
		assert.Error(t, err, name)
	}
	_, err := parseMaintenanceSchedule([]byte(`{"timezone":"UTC","once":{"start":"2026-11-01T00:00","end":"2026-11-15T00:00"}}`))
	assert.NoError(t, err, "exactly 14 days is allowed")
}

func TestCheckOneTimeWindowNotOver(t *testing.T) {
	maintenanceNow = func() time.Time { return at(t, "UTC", "2026-11-17 02:00") }
	t.Cleanup(func() { maintenanceNow = time.Now })
	past := RawJSON(`{"timezone":"UTC","once":{"start":"2026-11-16T22:00","end":"2026-11-17T01:00"}}`)
	assert.ErrorContains(t, checkOneTimeWindowNotOver(&past), "in the past")
	future := RawJSON(`{"timezone":"UTC","once":{"start":"2026-11-17T01:00","end":"2026-11-17T05:00"}}`)
	assert.NoError(t, checkOneTimeWindowNotOver(&future))
	weekly := RawJSON(dubaiSunday)
	assert.NoError(t, checkOneTimeWindowNotOver(&weekly), "weekly schedules never expire")
	assert.NoError(t, checkOneTimeWindowNotOver(nil))
}

func TestSameJSON(t *testing.T) {
	assert.True(t, sameJSON([]byte(`{"a":1,"b":[1,2]}`), []byte(`{ "b": [1, 2], "a": 1 }`)))
	assert.False(t, sameJSON([]byte(`{"a":1}`), []byte(`{"a":2}`)))
}

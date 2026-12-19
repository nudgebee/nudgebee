package triage

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"nudgebee/services/internal/database/models"

	"github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEffectiveIncidentScore(t *testing.T) {
	child := map[string]interface{}{"correlation_type": SameIncidentCorrelationType, "correlation_adjustment": float64(IncidentChildPenalty)}
	banded := map[string]interface{}{"correlation_type": SameIncidentCorrelationType, "correlation_adjustment": IncidentChildPenalty, "band": "P2..P1"}
	human := map[string]interface{}{"correlation_type": SameIncidentCorrelationType, "correlation_adjustment": float64(IncidentChildPenalty), "authority": "human:event"}
	other := map[string]interface{}{"correlation_type": "likely_root_cause", "correlation_adjustment": float64(CorrelationBonusRootCause)}

	assert.Equal(t, 72, effectiveIncidentScore(62, child), "a child's penalty is added back")
	assert.Equal(t, 79, effectiveIncidentScore(75, banded), "the verdict's band still caps it")
	assert.Equal(t, 62, effectiveIncidentScore(62, human), "a person's score is kept")
	assert.Equal(t, 77, effectiveIncidentScore(77, other), "only the group penalty is undone")
	assert.Equal(t, 50, effectiveIncidentScore(50, nil))
	assert.Equal(t, 72, storedIncidentScore(62, []byte(`{"correlation_type":"same_incident","correlation_adjustment":-10}`)))
}

func (f incidentFixture) scored(t *testing.T, ev *models.Event, score int, factors map[string]interface{}) *ScoreResult {
	t.Helper()
	raw, err := json.Marshal(factors)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE events SET computed_score = $2, computed_priority = $3, score_factors = $4 WHERE id = $1`,
		ev.Id, score, scoreToPriority(score), raw)
	require.NoError(t, err)
	return &ScoreResult{Score: score, Priority: scoreToPriority(score), Factors: factors}
}

func (f incidentFixture) list(t *testing.T) []IncidentSummary {
	t.Helper()
	return f.listWith(t, IncidentListParams{}).Incidents
}

func (f incidentFixture) listWith(t *testing.T, p IncidentListParams) IncidentList {
	t.Helper()
	p.AccountIDs = []string{f.account}
	out, err := ListIncidents(context.Background(), f.db, f.tenant, p)
	require.NoError(t, err)
	return out
}

func TestIncidentPriority_PeakSetsIt(t *testing.T) {
	f := newIncidentFixture(t)
	ctx := context.Background()
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "RolloutStuck", "api", start.Add(time.Minute))
	f.scored(t, head, 45, nil)
	f.scored(t, child, 52, map[string]interface{}{"correlation_type": SameIncidentCorrelationType, "correlation_adjustment": IncidentChildPenalty})
	f.record(t, child, head.Id, "", nil)

	got := f.list(t)
	require.Len(t, got, 1)
	assert.Equal(t, "P1", got[0].Priority, "the child's 52 is 62 inside its incident")
	assert.Equal(t, 62, *got[0].Score)
	assert.Contains(t, got[0].PriorityMemberKey, "rolloutstuck")

	// A repeat scored lower, as repeats are, leaves the peak where it is.
	repeat := f.event(t, "RolloutStuck", "api", start.Add(10*time.Minute))
	require.NoError(t, raiseIncidentMemberPeak(ctx, f.db, repeat, f.scored(t, repeat, 47, nil)))
	assert.Equal(t, "P1", f.list(t)[0].Priority)

	// A worse firing raises it.
	worse := f.event(t, "PodCrash", "api", start.Add(20*time.Minute))
	require.NoError(t, raiseIncidentMemberPeak(ctx, f.db, worse, f.scored(t, worse, 85, nil)))
	got = f.list(t)
	assert.Equal(t, "P0", got[0].Priority)
	assert.Contains(t, got[0].PriorityMemberKey, "podcrash")

	// A person moving that firing to P3 lowers the incident, read live.
	f.scored(t, worse, 20, map[string]interface{}{"authority": "human:event", "scoring_path": "human_override"})
	got = f.list(t)
	assert.Equal(t, "P1", got[0].Priority)
	assert.Contains(t, got[0].PriorityMemberKey, "rolloutstuck")
}

func TestIncidentPriority_ChronicMemberDoesNotSetIt(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	flap := f.event(t, "Flap", "api", start.Add(time.Minute))
	f.scored(t, head, 41, nil)
	f.scored(t, flap, 90, nil)
	f.record(t, flap, head.Id, "", map[string]bool{*flap.Fingerprint: true})

	got := f.list(t)
	require.Len(t, got, 1)
	assert.Equal(t, "P2", got[0].Priority)
	for _, m := range got[0].Members {
		if m.IsChronic {
			assert.Equal(t, "P0", m.Priority, "the member still shows its own priority")
		}
	}
}

func TestIncidentPriority_UnscoredMemberHasNone(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "RolloutStuck", "api", start.Add(time.Minute))
	f.record(t, child, head.Id, "", nil)

	got := f.list(t)
	require.Len(t, got, 1)
	assert.Empty(t, got[0].Priority)
	assert.Nil(t, got[0].Score)
}

// openIncident makes a two-alert incident whose first alert scored score, started at at.
func (f incidentFixture) openIncident(t *testing.T, alert string, score int, at time.Time) string {
	t.Helper()
	head := f.event(t, alert, alert+"-svc", at)
	f.scored(t, head, score, nil)
	f.record(t, f.event(t, alert+"2", alert+"-svc", at.Add(time.Minute)), head.Id, "", nil)
	var id string
	require.NoError(t, f.db.Get(&id, `SELECT id FROM incidents WHERE cloud_account_id = $1 AND group_head_event_id = $2`, f.account, head.Id))
	return id
}

func (f incidentFixture) close(t *testing.T, at time.Time, ids ...string) {
	t.Helper()
	_, err := f.db.Exec(`UPDATE incidents SET status = 'closed', closed_at = $2 WHERE id = ANY($1)`, pq.Array(ids), at)
	require.NoError(t, err)
}

func ids(list []IncidentSummary) []string {
	out := []string{}
	for _, i := range list {
		out = append(out, i.ID)
	}
	return out
}

func TestIncidentList_SortsByPriorityThenOpenThenNewest(t *testing.T) {
	f := newIncidentFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	p2New := f.openIncident(t, "A", 45, now)
	p0Old := f.openIncident(t, "B", 85, now.Add(-time.Hour))
	closedP0 := f.openIncident(t, "C", 95, now.Add(time.Minute))
	p2Older := f.openIncident(t, "D", 41, now.Add(-30*time.Minute))
	f.close(t, now, closedP0)

	got := f.listWith(t, IncidentListParams{})
	assert.Equal(t, []string{p0Old, closedP0, p2New, p2Older}, ids(got.Incidents), "highest first; open before closed inside a band")
	assert.Equal(t, 3, got.OpenCount)
	assert.Equal(t, 1, got.ClosedCount)

	got = f.listWith(t, IncidentListParams{Sort: "recent"})
	assert.Equal(t, []string{closedP0, p2New, p2Older, p0Old}, ids(got.Incidents))
}

func TestIncidentList_Filters(t *testing.T) {
	f := newIncidentFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	dbDown := f.openIncident(t, "DBDown", 85, now)
	podCrash := f.openIncident(t, "PodCrash", 45, now.Add(-time.Hour))
	old := f.openIncident(t, "DiskFull", 65, now.Add(-72*time.Hour))
	f.close(t, now.Add(-70*time.Hour), old)

	got := f.listWith(t, IncidentListParams{Status: "open"})
	assert.ElementsMatch(t, []string{dbDown, podCrash}, ids(got.Incidents))
	assert.Equal(t, 2, got.Total)
	assert.Equal(t, 1, got.ClosedCount, "the counts ignore the status filter")

	got = f.listWith(t, IncidentListParams{Priorities: []string{"P0", "P1"}})
	assert.ElementsMatch(t, []string{dbDown, old}, ids(got.Incidents))

	got = f.listWith(t, IncidentListParams{Search: "podcrash"})
	assert.Equal(t, []string{podCrash}, ids(got.Incidents), "search reads the members too")

	start, end := now.Add(-24*time.Hour), now.Add(time.Hour)
	got = f.listWith(t, IncidentListParams{Start: &start, End: &end})
	assert.ElementsMatch(t, []string{dbDown, podCrash}, ids(got.Incidents), "an incident closed before the window is left out")
	before := now.Add(-71 * time.Hour)
	got = f.listWith(t, IncidentListParams{Start: &before, End: &start})
	assert.Equal(t, []string{old}, ids(got.Incidents), "one open during the window is kept")
}

func TestIncidentList_Pages(t *testing.T) {
	f := newIncidentFixture(t)
	now := time.Now().UTC().Truncate(time.Second)
	var all []string
	for i, alert := range []string{"A", "B", "C"} {
		all = append(all, f.openIncident(t, alert, 85-20*i, now.Add(-time.Duration(i)*time.Minute)))
	}
	first := f.listWith(t, IncidentListParams{Limit: 2})
	assert.Equal(t, all[:2], ids(first.Incidents))
	assert.Equal(t, 3, first.Total)
	second := f.listWith(t, IncidentListParams{Limit: 2, Offset: 2})
	assert.Equal(t, all[2:], ids(second.Incidents))
}

func TestIncidentList_MemberDetails(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api-7d9f8c6b5d-x2x4z", start)
	f.scored(t, head, 70, nil)
	f.record(t, f.event(t, "RolloutStuck", "api", start.Add(time.Minute)), head.Id, "", nil)

	inc := f.list(t)[0]
	assert.Equal(t, "api", inc.Workload, "the pod tail is not part of the workload")
	assert.Equal(t, "prod", inc.Namespace)
	require.NotNil(t, inc.LastSeenAt)
	for _, m := range inc.Members {
		assert.NotEmpty(t, m.EventID)
		assert.False(t, m.Investigated)
	}
}

func (f incidentFixture) setVerdicts(t *testing.T, incidentID string, verdicts map[string]string) {
	t.Helper()
	a := IncidentAnalysis{Members: []IncidentAnalysisMember{}}
	for key, v := range verdicts {
		a.Members = append(a.Members, IncidentAnalysisMember{MemberKey: key, Verdict: v})
	}
	raw, err := json.Marshal(a)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE incidents SET analysis = $2 WHERE id = $1`, incidentID, raw)
	require.NoError(t, err)
}

func TestIncidentPriority_OnlyProvenMembersSetItOnceJudged(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	other := f.event(t, "HighLatency", "billing", start.Add(time.Minute))
	f.scored(t, head, 45, nil)
	f.scored(t, other, 79, nil)
	f.record(t, other, head.Id, "", nil)

	got := f.list(t)
	require.Len(t, got, 1)
	assert.Equal(t, "P1", got[0].Priority, "before any analysis every member counts")
	assert.Equal(t, IncidentPriorityFromMembers, got[0].PriorityBasis)

	headKey, otherKey := incidentMemberKey(head), incidentMemberKey(other)
	f.setVerdicts(t, got[0].ID, map[string]string{headKey: incidentVerdictProven, otherKey: incidentVerdictPossible})
	got = f.list(t)
	assert.Equal(t, "P2", got[0].Priority, "an alert the analysis did not prove part of it does not raise it")
	assert.Equal(t, headKey, got[0].PriorityMemberKey)
	assert.Equal(t, IncidentPriorityFromProven, got[0].PriorityBasis)

	// Proving nothing leaves the rule as it was.
	f.setVerdicts(t, got[0].ID, map[string]string{headKey: incidentVerdictPossible, otherKey: incidentVerdictNotPart})
	got = f.list(t)
	assert.Equal(t, "P1", got[0].Priority)
	assert.Equal(t, IncidentPriorityFromMembers, got[0].PriorityBasis)
}

func TestIncidentPriority_UnscoredProvenMemberFallsBack(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	other := f.event(t, "HighLatency", "billing", start.Add(time.Minute))
	f.scored(t, other, 79, nil)
	f.record(t, other, head.Id, "", nil)

	id := f.list(t)[0].ID
	f.setVerdicts(t, id, map[string]string{incidentMemberKey(head): incidentVerdictProven})
	got := f.list(t)
	assert.Equal(t, "P1", got[0].Priority, "a proven member with no score cannot set it, so all members do")
	assert.Equal(t, IncidentPriorityFromMembers, got[0].PriorityBasis)
}

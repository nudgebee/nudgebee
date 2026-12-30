package triage

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"nudgebee/services/internal/database/models"
	"nudgebee/services/llm"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// mergeCase opens two incidents. a started first and has a report naming web. b has none.
type mergeCase struct {
	incidentFixture
	a, b string
}

func newMergeCase(t *testing.T) mergeCase {
	t.Helper()
	f := newIncidentFixture(t)
	t.Cleanup(func() {
		_, _ = f.db.Exec(`DELETE FROM incidents WHERE cloud_account_id = $1`, f.account)
		_, _ = f.db.Exec(`DELETE FROM events WHERE cloud_account_id = $1`, f.account)
	})
	return mergeCase{incidentFixture: f}.open(t)
}

func (m mergeCase) open(t *testing.T) mergeCase {
	t.Helper()
	start := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	headA := m.event(t, "PullFailed", "api", start)
	childA := m.event(t, "RolloutStuck", "api", start.Add(time.Minute))
	m.record(t, childA, headA.Id, "", nil)
	headB := m.event(t, "PodNotReady", "web", start.Add(10*time.Minute))
	childB := m.event(t, "ReplicasMismatch", "web", start.Add(11*time.Minute))
	m.record(t, childB, headB.Id, "", nil)
	require.NoError(t, m.db.Get(&m.a, `SELECT id FROM incidents WHERE cloud_account_id = $1 AND group_head_event_id = $2`, m.account, headA.Id))
	require.NoError(t, m.db.Get(&m.b, `SELECT id FROM incidents WHERE cloud_account_id = $1 AND group_head_event_id = $2`, m.account, headB.Id))
	m.report(t, *headA.Fingerprint, "api and web pods failed: the registry key was denied")
	return m
}

func (m mergeCase) report(t *testing.T, fingerprint, text string) {
	t.Helper()
	_, err := m.db.Exec(`INSERT INTO event_log_analysis (cloud_account_id, event_fingerprint, analysis_type, status, summary, recorded_at)
		VALUES ($1, $2, 'investigation', 'COMPLETED', $3, now())`, m.account, fingerprint, text)
	require.NoError(t, err)
}

// run claims one incident directly, so runs left by other tests cannot take its turn.
func (m mergeCase) run(t *testing.T, id string) {
	t.Helper()
	var c incidentClaim
	require.NoError(t, m.db.Get(&c, `
		UPDATE incidents SET analysis_run_id = gen_random_uuid(), analysis_claimed_at = now(), analysis_requested_at = NULL
		WHERE id = $1 RETURNING id, tenant, cloud_account_id, analysis_run_id, analysis_conversation_id, title, started_at`, id))
	require.NoError(t, runIncidentAnalysis(context.Background(), m.db, c))
}

func (m mergeCase) status(t *testing.T, id string) string {
	t.Helper()
	var s string
	require.NoError(t, m.db.Get(&s, `SELECT status FROM incidents WHERE id = $1`, id))
	return s
}

func (m mergeCase) members(t *testing.T, id string) int {
	t.Helper()
	var n int
	require.NoError(t, m.db.Get(&n, `SELECT count(*) FROM incident_members WHERE incident_id = $1`, id))
	return n
}

func pickRef(req llm.ConversationApiRequest, prefix string) string {
	for _, line := range strings.Split(req.Query, "\n") {
		if strings.HasPrefix(line, "### "+prefix) {
			return strings.TrimPrefix(line, "### ")
		}
	}
	return ""
}

func mergeAnswer(field string, prefix string) func(llm.ConversationApiRequest) string {
	return func(req llm.ConversationApiRequest) string {
		return fmt.Sprintf(`{"title":"Registry key denied","cause":"key denied","confidence":"likely","members":[],"%s":[{"ref":"%s","reason":"same denied key"}]}`,
			field, pickRef(req, prefix))
	}
}

func TestIncidentMerge_MovesMembersToTheEarlierIncident(t *testing.T) {
	m := newMergeCase(t)
	stubIncidentChat(t, mergeAnswer("same_problem", "I"))
	m.run(t, m.a)

	assert.Equal(t, "merged", m.status(t, m.b))
	assert.Equal(t, "active", m.status(t, m.a))
	assert.Equal(t, 4, m.members(t, m.a))
	assert.Zero(t, m.members(t, m.b))
	assert.Equal(t, 2, m.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1 AND merged_from_incident_id IS NOT NULL`))
	assert.Equal(t, 1, m.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND analysis_requested_at IS NOT NULL AND analysis_run_id IS NULL`),
		"the survivor reruns on the new member set")

	got, err := ListIncidents(context.Background(), m.db, m.tenant, IncidentListParams{AccountIDs: []string{m.account}, Limit: 10})
	require.NoError(t, err)
	list := got.Incidents
	require.Len(t, list, 1)
	require.Len(t, list[0].MergedFrom, 1)
	assert.Equal(t, "same denied key", list[0].MergedFrom[0].Reason)
	assert.Equal(t, m.b, list[0].MergedFrom[0].ID)
	assert.False(t, list[0].MergedFrom[0].MergedAt.IsZero())
	assert.NotEmpty(t, list[0].Members[0].MemberKey)
	from := map[string]string{}
	for _, mem := range list[0].Members {
		from[mem.Subject] = mem.MergedFromIncidentID
	}
	assert.Equal(t, map[string]string{"api": "", "web": m.b}, from, "the alerts b brought say so; a's own do not")
}

func TestIncidentMerge_RunOnTheLaterIncidentGivesItsAnswerToTheSurvivor(t *testing.T) {
	m := newMergeCase(t)
	// The report here is b's own, so a is the candidate and b ran.
	var fp string
	require.NoError(t, m.db.Get(&fp, `SELECT fingerprint FROM events WHERE cloud_account_id = $1 AND aggregation_key = 'PodNotReady'`, m.account))
	m.report(t, fp, "web cannot pull: the registry key was denied for api")
	stubIncidentChat(t, mergeAnswer("same_problem", "I"))
	m.run(t, m.b)

	assert.Equal(t, "merged", m.status(t, m.b))
	assert.Equal(t, 4, m.members(t, m.a))
	assert.Equal(t, 1, m.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND title = 'Registry key denied' AND status = 'active'`))
}

func TestIncidentMerge_SurvivorKeepsItsOwnAnalysis(t *testing.T) {
	m := newMergeCase(t)
	_, err := m.db.Exec(`UPDATE incidents SET analysis = '{"cause":"older cause"}', title = 'Older title' WHERE id = $1`, m.a)
	require.NoError(t, err)
	var fp string
	require.NoError(t, m.db.Get(&fp, `SELECT fingerprint FROM events WHERE cloud_account_id = $1 AND aggregation_key = 'PodNotReady'`, m.account))
	m.report(t, fp, "web cannot pull the image")
	stubIncidentChat(t, mergeAnswer("same_problem", "I"))
	m.run(t, m.b)
	assert.Equal(t, 1, m.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND title = 'Older title' AND analysis->>'cause' = 'older cause'`))
}

func TestIncidentMerge_NothingBehindThePickIsRefused(t *testing.T) {
	m := newMergeCase(t)
	var fp string
	require.NoError(t, m.db.Get(&fp, `SELECT fingerprint FROM events WHERE cloud_account_id = $1 AND aggregation_key = 'PullFailed'`, m.account))
	_, err := m.db.Exec(`UPDATE event_log_analysis SET summary = 'api failed: the registry key was denied' WHERE event_fingerprint = $1`, fp)
	require.NoError(t, err)
	stubIncidentChat(t, mergeAnswer("same_problem", "I"))
	m.run(t, m.a)
	assert.Equal(t, "active", m.status(t, m.b), "b has no report and the report does not mention web")
}

func TestIncidentMerge_UnknownCauseMergesNothing(t *testing.T) {
	m := newMergeCase(t)
	stubIncidentChat(t, func(req llm.ConversationApiRequest) string {
		return fmt.Sprintf(`{"cause":"","confidence":"unknown","members":[{"ref":"x"}],"same_problem":[{"ref":"%s","reason":"same"}]}`, pickRef(req, "I"))
	})
	m.run(t, m.a)
	assert.Equal(t, "active", m.status(t, m.b))
}

func TestIncidentMerge_ClosedLongAgoIsOutOfReach(t *testing.T) {
	m := newMergeCase(t)
	stubIncidentChat(t, func(req llm.ConversationApiRequest) string {
		_, err := m.db.Exec(`UPDATE incidents SET status = 'closed', closed_at = $2 WHERE id = $1`, m.b, time.Now().UTC().Add(-incidentClosedReach-time.Hour))
		require.NoError(t, err)
		return mergeAnswer("same_problem", "I")(req)
	})
	m.run(t, m.a)
	assert.Equal(t, "closed", m.status(t, m.b))
	assert.Equal(t, 2, m.members(t, m.a))
}

// An outage that pauses for most of a working day and comes back is still one incident.
func TestIncidentMerge_ClosedTenHoursAgoIsInReach(t *testing.T) {
	m := newMergeCase(t)
	stubIncidentChat(t, func(req llm.ConversationApiRequest) string {
		_, err := m.db.Exec(`UPDATE incidents SET status = 'closed', closed_at = $2 WHERE id = $1`, m.b, time.Now().UTC().Add(-10*time.Hour))
		require.NoError(t, err)
		return mergeAnswer("same_problem", "I")(req)
	})
	m.run(t, m.a)
	assert.Equal(t, "merged", m.status(t, m.b))
}

// On a busy account the earlier incident of a paused outage is closed and quiet, so
// ordering by activity alone would cut it; sharing an alert with this incident keeps it in.
func TestIncidentCandidates_SharedAlertBeatsBusierIncidents(t *testing.T) {
	m := newMergeCase(t)
	m.close(t, m.b)
	_, err := m.db.Exec(`UPDATE incidents SET closed_at = now() - interval '8 hours' WHERE id = $1`, m.b)
	require.NoError(t, err)
	_, err = m.db.Exec(`UPDATE incident_members SET last_seen_at = now() - interval '9 hours' WHERE incident_id = $1`, m.b)
	require.NoError(t, err)
	// b held the alert a now holds.
	_, err = m.db.Exec(`
		INSERT INTO incident_members (incident_id, cloud_account_id, member_key, alert_name, title, subject, is_chronic, is_open, first_seen_at, last_seen_at, last_started_at)
		SELECT $1, cloud_account_id, member_key, alert_name, title, subject, false, false, now() - interval '10 hours', now() - interval '9 hours', now() - interval '10 hours'
		FROM incident_members WHERE incident_id = $2 LIMIT 1`, m.b, m.a)
	require.NoError(t, err)
	for i := 0; i < incidentMergeMaxCandidates+1; i++ {
		var id string
		require.NoError(t, m.db.Get(&id, `INSERT INTO incidents (tenant, cloud_account_id, title, started_at) VALUES ($1, $2, 'busy', now()) RETURNING id`, m.tenant, m.account))
		_, err := m.db.Exec(`
			INSERT INTO incident_members (incident_id, cloud_account_id, member_key, alert_name, title, subject, is_chronic, first_seen_at, last_seen_at, last_started_at)
			VALUES ($1, $2, $3, 'Busy', 'busy', 'busy', false, now(), now(), now())`, id, m.account, "busy|prod|w"+id)
		require.NoError(t, err)
	}

	var c incidentClaim
	require.NoError(t, m.db.Get(&c, `SELECT id, tenant, cloud_account_id, title, started_at FROM incidents WHERE id = $1`, m.a))
	out, err := loadIncidentCandidates(context.Background(), m.db, c, nil)
	require.NoError(t, err)
	var ids []string
	for _, i := range out.Incidents {
		ids = append(ids, i.ID)
	}
	assert.Len(t, ids, incidentMergeMaxCandidates)
	assert.Contains(t, ids, m.b)
}

func (m mergeCase) close(t *testing.T, id string) {
	t.Helper()
	_, err := m.db.Exec(`UPDATE incidents SET status = 'closed', closed_at = $2 WHERE id = $1`, id, time.Now().UTC().Add(-time.Hour))
	require.NoError(t, err)
	_, err = m.db.Exec(`UPDATE incident_members SET is_open = false WHERE incident_id = $1`, id)
	require.NoError(t, err)
}

func TestIncidentMerge_ClosedIncidentJoinsTheOpenOneAndNothingReopens(t *testing.T) {
	m := newMergeCase(t)
	m.close(t, m.a) // a started first, and is closed.
	var fp string
	require.NoError(t, m.db.Get(&fp, `SELECT fingerprint FROM events WHERE cloud_account_id = $1 AND aggregation_key = 'PodNotReady'`, m.account))
	m.report(t, fp, "web cannot pull the image: key denied")
	stubIncidentChat(t, mergeAnswer("same_problem", "I"))
	m.run(t, m.b)

	assert.Equal(t, "merged", m.status(t, m.a))
	assert.Equal(t, "active", m.status(t, m.b))
	assert.Equal(t, 4, m.members(t, m.b))
	assert.Zero(t, m.count(t, fmt.Sprintf(`SELECT count(*) FROM incident_members WHERE cloud_account_id = $1 AND incident_id = '%s' AND NOT is_open`, m.b)),
		"every row of an open incident is open")
	var aStart, bStart time.Time
	require.NoError(t, m.db.Get(&aStart, `SELECT started_at FROM incidents WHERE id = $1`, m.a))
	require.NoError(t, m.db.Get(&bStart, `SELECT started_at FROM incidents WHERE id = $1`, m.b))
	assert.True(t, bStart.Equal(aStart), "the survivor keeps the earliest start")
}

func TestIncidentMerge_AllClosedStaysClosed(t *testing.T) {
	m := newMergeCase(t)
	m.close(t, m.a)
	m.close(t, m.b)
	stubIncidentChat(t, mergeAnswer("same_problem", "I"))
	m.run(t, m.a)
	assert.Equal(t, "closed", m.status(t, m.a))
	assert.Equal(t, "merged", m.status(t, m.b))
	assert.Equal(t, 4, m.members(t, m.a))
	assert.Zero(t, m.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1 AND is_open`))
}

func TestIncidentMerge_KeyHeldOpenElsewhereStaysWhereItIs(t *testing.T) {
	m := newMergeCase(t)
	m.close(t, m.a)
	// The closed incident's alert fired again and a third incident holds it now.
	start := time.Now().UTC().Truncate(time.Second).Add(-30 * time.Minute)
	head := m.event(t, "PullFailed", "api", start)
	child := m.event(t, "Other", "db", start.Add(time.Minute))
	m.record(t, child, head.Id, "", nil)
	var third string
	require.NoError(t, m.db.Get(&third, `SELECT id FROM incidents WHERE cloud_account_id = $1 AND group_head_event_id = $2`, m.account, head.Id))

	var fp string
	require.NoError(t, m.db.Get(&fp, `SELECT fingerprint FROM events WHERE cloud_account_id = $1 AND aggregation_key = 'PodNotReady'`, m.account))
	m.report(t, fp, "web cannot pull the image: key denied")
	stubIncidentChat(t, func(req llm.ConversationApiRequest) string {
		return fmt.Sprintf(`{"title":"t","cause":"c","confidence":"likely","members":[],"same_problem":[{"ref":"%s","reason":"same key"}]}`, incidentRef("I", m.a))
	})
	m.run(t, m.b)

	assert.Equal(t, "merged", m.status(t, m.a))
	assert.Equal(t, 1, m.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1 AND is_open AND alert_name = 'PullFailed'`))
	assert.Equal(t, 1, m.count(t, fmt.Sprintf(`SELECT firing_count FROM incident_members WHERE cloud_account_id = $1 AND alert_name = 'PullFailed' AND incident_id = '%s'`, third)),
		"the third incident counts only its own firings")
	assert.Equal(t, 1, m.count(t, fmt.Sprintf(`SELECT count(*) FROM incident_members WHERE cloud_account_id = $1 AND is_open = false AND alert_name = 'PullFailed' AND incident_id = '%s'`, m.a)),
		"the row stays on the merged incident")
	assert.Equal(t, 3, m.members(t, m.b), "b keeps its two and takes RolloutStuck")
}

func TestRequestIncidentAnalysis_LateReportFindsTheClosedIncident(t *testing.T) {
	m := newMergeCase(t)
	var ev models.Event
	require.NoError(t, m.db.Unsafe().Get(&ev, `SELECT id, aggregation_key, subject_name, subject_namespace, subject_owner, starts_at, tenant, cloud_account_id
		FROM events WHERE cloud_account_id = $1 AND aggregation_key = 'PullFailed'`, m.account))
	m.close(t, m.a)
	ctx := context.Background()
	require.NoError(t, RequestIncidentAnalysis(ctx, m.db, m.tenant, m.account, &ev))
	assert.Equal(t, 1, m.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND status = 'closed' AND analysis_requested_at IS NOT NULL`))

	// An older firing than the incident was never part of it.
	_, err := m.db.Exec(`UPDATE incidents SET analysis_requested_at = NULL WHERE id = $1`, m.a)
	require.NoError(t, err)
	older := ev.StartsAt.Add(-time.Hour)
	ev.StartsAt = &older
	require.NoError(t, RequestIncidentAnalysis(ctx, m.db, m.tenant, m.account, &ev))
	assert.Zero(t, m.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND analysis_requested_at IS NOT NULL`))

	// Past the reach, nothing.
	_, err = m.db.Exec(`UPDATE incidents SET closed_at = $2 WHERE id = $1`, m.a, time.Now().UTC().Add(-7*time.Hour))
	require.NoError(t, err)
	require.NoError(t, RequestIncidentAnalysis(ctx, m.db, m.tenant, m.account, &ev))
	assert.Zero(t, m.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND analysis_requested_at IS NOT NULL`))
}

func TestIncidentMerge_RunThatLostItsClaimMergesNothing(t *testing.T) {
	m := newMergeCase(t)
	stubIncidentChat(t, func(req llm.ConversationApiRequest) string {
		_, err := m.db.Exec(`UPDATE incidents SET analysis_run_id = gen_random_uuid() WHERE id = $1`, m.a)
		require.NoError(t, err)
		return mergeAnswer("same_problem", "I")(req)
	})
	m.run(t, m.a)
	assert.Equal(t, "active", m.status(t, m.b))
}

func TestIncidentMerge_SurvivorRunInFlightCannotOverwrite(t *testing.T) {
	m := newMergeCase(t)
	var fp string
	require.NoError(t, m.db.Get(&fp, `SELECT fingerprint FROM events WHERE cloud_account_id = $1 AND aggregation_key = 'PodNotReady'`, m.account))
	m.report(t, fp, "web cannot pull the image")
	var inflight incidentClaim
	require.NoError(t, m.db.Get(&inflight, `
		UPDATE incidents SET analysis_run_id = gen_random_uuid(), analysis_claimed_at = now()
		WHERE id = $1 RETURNING id, tenant, cloud_account_id, analysis_run_id, analysis_conversation_id, title, started_at`, m.a))
	stubIncidentChat(t, mergeAnswer("same_problem", "I"))
	m.run(t, m.b)

	result := &IncidentAnalysis{Cause: "only half the members"}
	require.NoError(t, finishIncidentRun(context.Background(), m.db, inflight, result, "Half title", incidentPicks{}))
	assert.Zero(t, m.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND title = 'Half title'`))
}

func TestIncidentMerge_NoChains(t *testing.T) {
	m := newMergeCase(t)
	stubIncidentChat(t, mergeAnswer("same_problem", "I"))
	m.run(t, m.a) // b into a

	start := time.Now().UTC().Truncate(time.Second).Add(-2 * time.Hour)
	head := m.event(t, "NodeUpgrade", "pool", start)
	child := m.event(t, "NodeDrain", "pool", start.Add(time.Minute))
	m.record(t, child, head.Id, "", nil)
	var c string
	require.NoError(t, m.db.Get(&c, `SELECT id FROM incidents WHERE cloud_account_id = $1 AND group_head_event_id = $2`, m.account, head.Id))
	_, err := m.db.Exec(`UPDATE incidents SET analysis = '{"cause":"pool upgraded"}' WHERE id = $1`, c)
	require.NoError(t, err)
	m.run(t, m.a) // a into c, which started first

	assert.Equal(t, "merged", m.status(t, m.a))
	assert.Equal(t, 6, m.members(t, c))
	assert.Equal(t, 2, m.count(t, fmt.Sprintf(`SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND merged_into = '%s'`, c)))
	assert.Equal(t, 2, m.count(t, fmt.Sprintf(`SELECT count(*) FROM incident_members WHERE cloud_account_id = $1 AND merged_from_incident_id = '%s'`, m.b)),
		"a row remembers the incident it started in")
}

func TestIncidentMerge_GroupingAfterAMergeFindsTheSurvivor(t *testing.T) {
	m := newMergeCase(t)
	var headB string
	require.NoError(t, m.db.Get(&headB, `SELECT group_head_event_id FROM incidents WHERE id = $1`, m.b))
	stubIncidentChat(t, mergeAnswer("same_problem", "I"))
	m.run(t, m.a)

	start := time.Now().UTC().Truncate(time.Second)
	joiner := m.event(t, "LateJoin", "web", start)
	m.record(t, joiner, headB, "", nil)
	assert.Equal(t, 5, m.members(t, m.a))

	// A takeover: decideAndLink passes the old head in rows.
	takeover := m.event(t, "NewHead", "web", start.Add(time.Minute))
	m.record(t, takeover, takeover.Id, headB, nil, headB)
	assert.Equal(t, 6, m.members(t, m.a))
	assert.Equal(t, 1, m.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND status NOT IN ('closed', 'merged')`))
}

func TestIncidentAttach_LoneAlert(t *testing.T) {
	m := newMergeCase(t)
	now := time.Now().UTC().Truncate(time.Second)
	m.event(t, "ProxyErrors", "web", now.Add(-30*time.Minute))
	stubIncidentChat(t, mergeAnswer("also_members", "A"))
	m.run(t, m.a)
	assert.Equal(t, 3, m.members(t, m.a))
	assert.Equal(t, 1, m.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1 AND alert_name = 'ProxyErrors' AND title = 'ProxyErrors firing' AND NOT is_chronic`))
	assert.Equal(t, 1, m.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND analysis_requested_at IS NOT NULL`))
}

func TestIncidentAttach_SetsThePeakFiring(t *testing.T) {
	m := newMergeCase(t)
	now := time.Now().UTC().Truncate(time.Second)
	low := m.event(t, "ProxyErrors", "web-7d9f8c6b5d-x2x4z", now.Add(-40*time.Minute))
	high := m.event(t, "ProxyErrors", "web-7d9f8c6b5d-k8q2p", now.Add(-30*time.Minute))
	for id, score := range map[string]int{low.Id: 40, high.Id: 70} {
		_, err := m.db.Exec(`UPDATE events SET computed_score = $2 WHERE id = $1`, id, score)
		require.NoError(t, err)
	}
	stubIncidentChat(t, mergeAnswer("also_members", "A"))
	m.run(t, m.a)

	var peak *string
	require.NoError(t, m.db.Get(&peak, `SELECT peak_event_id FROM incident_members WHERE cloud_account_id = $1 AND alert_name = 'ProxyErrors'`, m.account))
	require.NotNil(t, peak, "an attached alert has a priority like any other member")
	assert.Equal(t, high.Id, *peak, "the higher-scored pod's firing, across pods of one workload")
}

func TestIncidentAttach_ClosedSurvivorTakesAClosedRow(t *testing.T) {
	m := newMergeCase(t)
	m.close(t, m.a)
	m.close(t, m.b)
	now := time.Now().UTC().Truncate(time.Second)
	m.event(t, "ProxyErrors", "web", now.Add(-30*time.Minute))
	stubIncidentChat(t, mergeAnswer("also_members", "A"))
	m.run(t, m.a)
	assert.Equal(t, 3, m.members(t, m.a))
	assert.Equal(t, 1, m.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1 AND alert_name = 'ProxyErrors' AND NOT is_open`))
	assert.Equal(t, "closed", m.status(t, m.a))

	// The same pick again adds nothing, because the alert is no longer lone.
	m.run(t, m.a)
	assert.Equal(t, 3, m.members(t, m.a))
}

func TestLoneAlerts_ClosedIncidentHoldsItsAlerts(t *testing.T) {
	m := newMergeCase(t)
	m.close(t, m.b)
	var c incidentClaim
	require.NoError(t, m.db.Get(&c, `SELECT id, tenant, cloud_account_id, title, started_at FROM incidents WHERE id = $1`, m.a))
	lone, err := loadLoneAlerts(context.Background(), m.db, c, nil)
	require.NoError(t, err)
	assert.Empty(t, lone, "b closed an hour ago and is a candidate itself")

	_, err = m.db.Exec(`UPDATE incidents SET closed_at = $2 WHERE id = $1`, m.b, time.Now().UTC().Add(-incidentClosedReach-time.Minute))
	require.NoError(t, err)
	lone, err = loadLoneAlerts(context.Background(), m.db, c, nil)
	require.NoError(t, err)
	assert.Len(t, lone, 2, "out of reach, its alerts are lone again")
}

func TestLoneAlerts_CapKeepsAWorkloadTheReportsName(t *testing.T) {
	m := newMergeCase(t)
	now := time.Now().UTC().Truncate(time.Second)
	m.event(t, "ContainerWaiting", "worker", now.Add(-40*time.Minute))
	for i := 0; i < incidentLoneMaxCandidates; i++ {
		m.event(t, "Noise", fmt.Sprintf("svc%d", i), now.Add(-time.Duration(i+1)*time.Minute))
	}
	var c incidentClaim
	require.NoError(t, m.db.Get(&c, `SELECT id, tenant, cloud_account_id, title, started_at FROM incidents WHERE id = $1`, m.a))

	lone, err := loadLoneAlerts(context.Background(), m.db, c, nil)
	require.NoError(t, err)
	require.Len(t, lone, incidentLoneMaxCandidates)
	assert.NotEqual(t, "ContainerWaiting", lone[len(lone)-1].AlertName, "newest first pushes it out")

	lone, err = loadLoneAlerts(context.Background(), m.db, c, []incidentInputMember{{Report: "worker pods could not pull"}})
	require.NoError(t, err)
	require.Len(t, lone, incidentLoneMaxCandidates)
	assert.Equal(t, "ContainerWaiting", lone[0].AlertName)
}

func TestLoneAlerts_WindowFollowsTheIncidentsLastActivity(t *testing.T) {
	m := newMergeCase(t)
	now := time.Now().UTC().Truncate(time.Second)
	m.close(t, m.b)
	m.event(t, "ContainerWaiting", "worker", now.Add(-incidentLoneWindow-30*time.Minute))
	var c incidentClaim
	require.NoError(t, m.db.Get(&c, `SELECT id, tenant, cloud_account_id, title, started_at FROM incidents WHERE id = $1`, m.a))

	lone, err := loadLoneAlerts(context.Background(), m.db, c, nil)
	require.NoError(t, err)
	assert.Empty(t, lone, "the incident is live, so the alert is older than the window")

	_, err = m.db.Exec(`UPDATE incident_members SET last_seen_at = $2 WHERE incident_id = $1`, m.a, now.Add(-incidentLoneWindow))
	require.NoError(t, err)
	lone, err = loadLoneAlerts(context.Background(), m.db, c, nil)
	require.NoError(t, err)
	require.Len(t, lone, 1, "a report landing hours later still sees what fired beside the incident")
	assert.Equal(t, "ContainerWaiting", lone[0].AlertName)
}

func TestIncidentMerge_KeyTheSurvivorHasAddsItsFiringsAndStays(t *testing.T) {
	m := newMergeCase(t)
	m.close(t, m.b)
	_, err := m.db.Exec(`UPDATE incident_members SET member_key = (SELECT member_key FROM incident_members WHERE incident_id = $2 ORDER BY id LIMIT 1), firing_count = 3
		WHERE id = (SELECT id FROM incident_members WHERE incident_id = $1 ORDER BY id LIMIT 1)`, m.b, m.a)
	require.NoError(t, err)
	var fp string
	require.NoError(t, m.db.Get(&fp, `SELECT fingerprint FROM events WHERE cloud_account_id = $1 AND aggregation_key = 'PullFailed'`, m.account))
	stubIncidentChat(t, func(req llm.ConversationApiRequest) string {
		return fmt.Sprintf(`{"title":"t","cause":"c","confidence":"likely","members":[],"same_problem":[{"ref":"%s","reason":"same key"}]}`, incidentRef("I", m.b))
	})
	m.run(t, m.a)

	assert.Equal(t, "merged", m.status(t, m.b))
	assert.Equal(t, 3, m.members(t, m.a), "a keeps its two and takes the row with a new key")
	assert.Equal(t, 1, m.members(t, m.b), "the row with the shared key stays on the merged incident")
	assert.Equal(t, 4, m.count(t, fmt.Sprintf(`SELECT max(firing_count) FROM incident_members WHERE cloud_account_id = $1 AND incident_id = '%s'`, m.a)))
}

func TestLoneAlerts_ChronicAndHeldStayOut(t *testing.T) {
	m := newMergeCase(t)
	now := time.Now().UTC().Truncate(time.Second)
	for i := 0; i < ChronicWeeklyThreshold; i++ {
		m.event(t, "Flapper", "cache", now.Add(-time.Duration(i+1)*time.Hour))
	}
	m.event(t, "Fresh", "cache-7d9f8c6b5-xk2p7", now.Add(-20*time.Minute))
	m.event(t, "Fresh", "cache-7d9f8c6b5-xk2p9", now.Add(-10*time.Minute))

	var c incidentClaim
	require.NoError(t, m.db.Get(&c, `SELECT id, tenant, cloud_account_id, title, started_at FROM incidents WHERE id = $1`, m.a))
	lone, err := loadLoneAlerts(context.Background(), m.db, c, nil)
	require.NoError(t, err)
	require.Len(t, lone, 1, "the flapper is chronic and the group's alerts are held, the two pods are one workload")
	assert.Equal(t, "Fresh", lone[0].AlertName)
	assert.Equal(t, 2, lone[0].Firings)
}

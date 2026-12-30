package triage

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"nudgebee/services/internal/database/models"
	"nudgebee/services/llm"
	"nudgebee/services/security"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// These run against a Postgres holding the events and incident tables, because the
// rules under test are SQL. INCIDENT_RECORD_TEST_DSN selects it.
func incidentTestDB(t *testing.T) *sqlx.DB {
	t.Helper()
	dsn := os.Getenv("INCIDENT_RECORD_TEST_DSN")
	if dsn == "" {
		t.Skip("INCIDENT_RECORD_TEST_DSN not set")
	}
	db, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	orig := incidentRecordEnabled
	incidentRecordEnabled = func(*models.Event) bool { return true }
	t.Cleanup(func() { incidentRecordEnabled = orig })
	return db
}

type incidentFixture struct {
	db      *sqlx.DB
	tenant  string
	account string
}

func newIncidentFixture(t *testing.T) incidentFixture {
	f := incidentFixture{db: incidentTestDB(t), tenant: uuid.NewString(), account: uuid.NewString()}
	// A claim left here would go stale and be picked up by a later run's pickup.
	t.Cleanup(func() { _, _ = f.db.Exec(`DELETE FROM incidents WHERE cloud_account_id = $1`, f.account) })
	return f
}

func (f incidentFixture) event(t *testing.T, alert, subject string, start time.Time) *models.Event {
	t.Helper()
	id, fp, title, ns := uuid.NewString(), uuid.NewString(), alert+" firing", "prod"
	_, err := f.db.Exec(`INSERT INTO events (id, aggregation_key, title, subject_name, subject_namespace, fingerprint, starts_at, tenant, cloud_account_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, id, alert, title, subject, ns, fp, start, f.tenant, f.account)
	require.NoError(t, err)
	return &models.Event{Id: id, AggregationKey: &alert, Title: title, SubjectName: &subject, SubjectNamespace: &ns,
		Fingerprint: &fp, StartsAt: &start, Tenant: &f.tenant, CloudAccountId: &f.account}
}

func (f incidentFixture) record(t *testing.T, seed *models.Event, head, movedFrom string, noisy map[string]bool, rows ...string) {
	t.Helper()
	tx := f.db.MustBeginTx(context.Background(), nil)
	recordIncident(context.Background(), tx, seed, head, movedFrom, rows, noisy)
	require.NoError(t, tx.Commit())
}

func (f incidentFixture) firing(t *testing.T, ev *models.Event) *models.Event {
	t.Helper()
	_, err := f.db.Exec(`UPDATE events SET status = 'FIRING', nb_status = 'OPEN' WHERE id = $1`, ev.Id)
	require.NoError(t, err)
	return ev
}

func (f incidentFixture) count(t *testing.T, query string) int {
	t.Helper()
	var n int
	require.NoError(t, f.db.Get(&n, query, f.account))
	return n
}

func TestIncidentRecord_GroupCreatesOneIncident(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "RolloutStuck", "api", start.Add(time.Minute))
	f.record(t, child, head.Id, "", nil)
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))
	assert.Equal(t, 2, f.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1`))
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1 AND title = 'PodCrash firing'`))

	// Redelivery of the same decision changes nothing.
	f.record(t, child, head.Id, "", nil)
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))
	assert.Equal(t, 2, f.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1`))
}

func TestIncidentRecord_HeadChangeKeepsTheIncident(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	oldHead := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "RolloutStuck", "api", start.Add(time.Minute))
	f.record(t, child, oldHead.Id, "", nil)
	newHead := f.event(t, "NodeDown", "node-1", start.Add(2*time.Minute))
	f.record(t, newHead, newHead.Id, oldHead.Id, nil, oldHead.Id)
	late := f.event(t, "LatencyHigh", "web", start.Add(3*time.Minute))
	f.record(t, late, newHead.Id, "", nil)
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))
	assert.Equal(t, 4, f.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1`))
}

func TestIncidentRecord_ChronicOnlyGroupOpensNothing(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "Flap", "api", start)
	child := f.event(t, "Flap2", "api", start.Add(time.Minute))
	f.record(t, child, head.Id, "", map[string]bool{*head.Fingerprint: true, *child.Fingerprint: true})
	assert.Zero(t, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))
}

func TestIncidentRecord_KnownMemberDoesNotOpenAnEmptyIncident(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "RolloutStuck", "api", start.Add(time.Minute))
	f.record(t, child, head.Id, "", nil)
	// The same two alerts form a second group.
	head2 := f.event(t, "PodCrash", "api", start.Add(30*time.Minute))
	child2 := f.event(t, "RolloutStuck", "api", start.Add(31*time.Minute))
	f.record(t, child2, head2.Id, "", nil)
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))
}

func TestLoneIncident_SeriousAlertOpensOne(t *testing.T) {
	f := newIncidentFixture(t)
	ev := f.firing(t, f.event(t, "DBDown", "orders-db", time.Now().UTC()))

	require.NoError(t, openLoneIncident(context.Background(), f.db, ev, "P1"))
	require.NoError(t, openLoneIncident(context.Background(), f.db, ev, "P1"))

	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1`))
}

func TestLoneIncident_MostAlertsStayInTheInbox(t *testing.T) {
	f := newIncidentFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	opened := func() int {
		return f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`)
	}

	low := f.firing(t, f.event(t, "SlowDisk", "a", now))
	require.NoError(t, openLoneIncident(ctx, f.db, low, "P2"))
	assert.Equal(t, 0, opened(), "below P1")

	resolved := f.firing(t, f.event(t, "DBDown", "b", now))
	_, err := f.db.Exec(`UPDATE events SET ends_at = $2 WHERE id = $1`, resolved.Id, now)
	require.NoError(t, err)
	require.NoError(t, openLoneIncident(ctx, f.db, resolved, "P1"))
	assert.Equal(t, 0, opened(), "already over")

	silenced := f.firing(t, f.event(t, "DBDown", "c", now))
	_, err = f.db.Exec(`UPDATE events SET nb_status = $2 WHERE id = $1`, silenced.Id, NBStatusSuppressed)
	require.NoError(t, err)
	require.NoError(t, openLoneIncident(ctx, f.db, silenced, "P1"))
	assert.Equal(t, 0, opened(), "suppressed")

	var chronic *models.Event
	for i := ChronicWeeklyThreshold; i >= 0; i-- {
		chronic = f.firing(t, f.event(t, "Flapper", "d", now.Add(-time.Duration(i)*time.Hour)))
	}
	require.NoError(t, openLoneIncident(ctx, f.db, chronic, "P1"))
	assert.Equal(t, 0, opened(), "fires all week")
}

func TestLoneIncident_RescoreAfterCloseDoesNotReopen(t *testing.T) {
	f := newIncidentFixture(t)
	ctx := context.Background()
	ev := f.firing(t, f.event(t, "DBDown", "orders-db", time.Now().UTC()))
	require.NoError(t, openLoneIncident(ctx, f.db, ev, "P0"))
	_, err := f.db.Exec(`UPDATE incidents SET status = 'closed', closed_at = now() WHERE cloud_account_id = $1`, f.account)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE incident_members SET is_open = false WHERE cloud_account_id = $1`, f.account)
	require.NoError(t, err)

	require.NoError(t, openLoneIncident(ctx, f.db, ev, "P0"))
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))

	next := f.firing(t, f.event(t, "DBDown", "orders-db", time.Now().UTC().Add(time.Minute)))
	require.NoError(t, openLoneIncident(ctx, f.db, next, "P0"))
	assert.Equal(t, 2, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`), "a new firing is a new incident")
}

func TestLoneIncident_LaterAlertJoinsIt(t *testing.T) {
	f := newIncidentFixture(t)
	ctx := context.Background()
	now := time.Now().UTC()
	head := f.firing(t, f.event(t, "DBDown", "orders-db", now))
	require.NoError(t, openLoneIncident(ctx, f.db, head, "P1"))

	child := f.event(t, "HighErrorRate", "orders-api", now.Add(time.Minute))
	f.record(t, child, head.Id, "", nil)

	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))
	assert.Equal(t, 2, f.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1`))
}

func TestIncidentRecord_JoinAfterClose(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "RolloutStuck", "api", start.Add(time.Minute))
	f.record(t, child, head.Id, "", nil)
	tx := f.db.MustBegin()
	require.NoError(t, sweepAccountIncidents(context.Background(), tx, f.account, 0))
	require.NoError(t, tx.Commit())
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND status = 'closed'`))

	chronic := f.event(t, "Flap", "web", start.Add(time.Hour))
	f.record(t, chronic, head.Id, "", map[string]bool{*chronic.Fingerprint: true})
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`), "chronic joiner writes nothing")

	joiner := f.event(t, "LatencyHigh", "web", start.Add(time.Hour))
	f.record(t, joiner, head.Id, "", nil)
	var title string
	require.NoError(t, f.db.Get(&title, `SELECT title FROM incidents WHERE cloud_account_id = $1 AND status = 'active'`, f.account))
	assert.Contains(t, title, "LatencyHigh", "the new alert names the new incident")
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1 AND is_open`))
}

func TestIncidentRecord_RepeatsCountOnce(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "RolloutStuck", "api", start.Add(time.Minute))
	f.record(t, child, head.Id, "", nil)
	ctx := context.Background()

	later := start.Add(20 * time.Minute)
	repeat := f.event(t, "PodCrash", "api", later)
	require.NoError(t, touchIncidentMember(ctx, f.db, repeat, later))
	require.NoError(t, touchIncidentMember(ctx, f.db, repeat, later)) // redelivery
	assert.Equal(t, 2, f.count(t, `SELECT firing_count FROM incident_members WHERE cloud_account_id = $1 AND alert_name = 'PodCrash'`))

	// A re-fire of a stored row wakes a Quiet incident without counting.
	_, err := f.db.Exec(`UPDATE incidents SET status = 'quiet' WHERE cloud_account_id = $1`, f.account)
	require.NoError(t, err)
	require.NoError(t, TouchIncidentMemberRefire(ctx, f.db, f.tenant, f.account, head.Id))
	assert.Equal(t, 2, f.count(t, `SELECT firing_count FROM incident_members WHERE cloud_account_id = $1 AND alert_name = 'PodCrash'`))
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND status = 'active'`))
}

func TestSweepIncidents_ChronicDoesNotHoldOpen(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "Flap", "web", start.Add(time.Minute))
	f.record(t, child, head.Id, "", map[string]bool{*child.Fingerprint: true})
	_, err := f.db.Exec(`UPDATE incident_members SET last_seen_at = now() - interval '90 minutes' WHERE cloud_account_id = $1 AND NOT is_chronic`, f.account)
	require.NoError(t, err)
	tx := f.db.MustBegin()
	require.NoError(t, sweepAccountIncidents(context.Background(), tx, f.account, time.Hour))
	require.NoError(t, tx.Commit())
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND status = 'quiet'`))
}

func TestSweepIncidents_StillFiringHoldsOpen(t *testing.T) {
	cases := []struct {
		name     string
		age      time.Duration
		nbStatus string
		want     string
	}{
		{"firing alert not delivered again", 3 * time.Hour, "OPEN", "active"},
		{"firing past the cap", incidentStillFiringCap + time.Hour, "OPEN", "closed"},
		{"silenced alert", 3 * time.Hour, NBStatusSuppressed, "closed"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newIncidentFixture(t)
			ev := f.firing(t, f.event(t, "DBDown", "orders-db", time.Now().UTC().Add(-tc.age)))
			require.NoError(t, openLoneIncident(context.Background(), f.db, ev, "P1"))
			_, err := f.db.Exec(`UPDATE events SET nb_status = $2 WHERE id = $1`, ev.Id, tc.nbStatus)
			require.NoError(t, err)
			_, err = f.db.Exec(`UPDATE incident_members SET last_seen_at = now() - interval '3 hours' WHERE cloud_account_id = $1`, f.account)
			require.NoError(t, err)

			tx := f.db.MustBegin()
			require.NoError(t, sweepAccountIncidents(context.Background(), tx, f.account, time.Hour))
			require.NoError(t, tx.Commit())
			var status string
			require.NoError(t, f.db.Get(&status, `SELECT status FROM incidents WHERE cloud_account_id = $1`, f.account))
			assert.Equal(t, tc.want, status)
		})
	}
}

func (f incidentFixture) analysisCase(t *testing.T) (string, *models.Event) {
	t.Helper()
	start := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	head := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "RolloutStuck", "web", start.Add(time.Minute))
	f.record(t, child, head.Id, "", nil)
	var id string
	require.NoError(t, f.db.Get(&id, `SELECT id FROM incidents WHERE cloud_account_id = $1`, f.account))
	_, err := f.db.Exec(`INSERT INTO event_log_analysis (cloud_account_id, event_fingerprint, analysis_type, status, summary, recorded_at)
		VALUES ($1, $2, 'investigation', 'COMPLETED', 'pods crash because the key was denied', now())`, f.account, *head.Fingerprint)
	require.NoError(t, err)
	return id, head
}

func stubIncidentChat(t *testing.T, answer func(llm.ConversationApiRequest) string) *int {
	t.Helper()
	calls := 0
	origChat, origWait := incidentChat, incidentWait
	incidentChat = func(_ *security.RequestContext, req llm.ConversationApiRequest, opts ...llm.ChatOption) (*llm.ChatCompletionResponse, error) {
		calls++
		return &llm.ChatCompletionResponse{Response: []string{answer(req)}}, nil
	}
	t.Cleanup(func() { incidentChat, incidentWait = origChat, origWait })
	return &calls
}

func TestIncidentAnalysis_RunWritesVerdictsAndTitle(t *testing.T) {
	f := newIncidentFixture(t)
	id, head := f.analysisCase(t)
	ctx := context.Background()
	require.NoError(t, RequestIncidentAnalysis(ctx, f.db, f.tenant, f.account, head))

	calls := stubIncidentChat(t, func(req llm.ConversationApiRequest) string {
		assert.True(t, strings.HasPrefix(req.SessionId, "incident-"))
		assert.Equal(t, "incident_analysis", req.Source)
		assert.True(t, req.Async)
		return `{"title":"AWS key denied for api","cause":"key denied","confidence":"likely","members":[]}`
	})
	require.NoError(t, PickupIncidentAnalyses(ctx, f.db))
	assert.Equal(t, 1, *calls)

	var title string
	require.NoError(t, f.db.Get(&title, `SELECT title FROM incidents WHERE id = $1`, id))
	assert.Equal(t, "AWS key denied for api", title)
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND analysis IS NOT NULL AND analysis_claimed_at IS NULL`))

	// Nothing requested means no run.
	require.NoError(t, PickupIncidentAnalyses(ctx, f.db))
	assert.Equal(t, 1, *calls)
}

func TestIncidentAnalysis_TwoProcessesClaimOnce(t *testing.T) {
	f := newIncidentFixture(t)
	_, head := f.analysisCase(t)
	ctx := context.Background()
	require.NoError(t, RequestIncidentAnalysis(ctx, f.db, f.tenant, f.account, head))
	first, err := claimIncidentAnalyses(ctx, f.db)
	require.NoError(t, err)
	second, err := claimIncidentAnalyses(ctx, f.db)
	require.NoError(t, err)
	mine := 0
	for _, c := range append(first, second...) {
		if c.AccountID == f.account {
			mine++
		}
	}
	assert.Equal(t, 1, mine)
}

func TestIncidentAnalysis_RunsAreCappedAcrossResets(t *testing.T) {
	f := newIncidentFixture(t)
	ctx := context.Background()
	id, ev := f.analysisCase(t)
	claimed := func() bool {
		claims, err := claimIncidentAnalyses(ctx, f.db)
		require.NoError(t, err)
		for _, c := range claims {
			if c.ID == id {
				return true
			}
		}
		return false
	}
	finish := func() {
		_, err := f.db.Exec(`UPDATE incidents SET analysis_claimed_at = NULL, analysis_run_id = NULL WHERE id = $1`, id)
		require.NoError(t, err)
		require.NoError(t, RequestIncidentAnalysis(ctx, f.db, f.tenant, f.account, ev))
	}
	require.NoError(t, RequestIncidentAnalysis(ctx, f.db, f.tenant, f.account, ev))
	for i := 0; i < incidentAnalysisMaxRuns; i++ {
		require.True(t, claimed(), "run %d", i)
		finish()
	}
	assert.False(t, claimed())

	// A run that was already going can still be taken over and finished.
	_, err := f.db.Exec(`UPDATE incidents SET analysis_claimed_at = now() - interval '1 hour', analysis_run_id = gen_random_uuid(), analysis_attempts = 0 WHERE id = $1`, id)
	require.NoError(t, err)
	assert.True(t, claimed())
}

func TestIncidentAnalysis_InvalidAnswerKeepsLastGood(t *testing.T) {
	f := newIncidentFixture(t)
	id, head := f.analysisCase(t)
	ctx := context.Background()
	_, err := f.db.Exec(`UPDATE incidents SET analysis = '{"cause":"good"}' WHERE id = $1`, id)
	require.NoError(t, err)
	require.NoError(t, RequestIncidentAnalysis(ctx, f.db, f.tenant, f.account, head))
	stubIncidentChat(t, func(llm.ConversationApiRequest) string { return "sorry, prose" })
	require.NoError(t, PickupIncidentAnalyses(ctx, f.db))
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND analysis->>'cause' = 'good' AND analysis_claimed_at IS NULL`))
}

func TestIncidentAnalysis_StaleRunCannotOverwrite(t *testing.T) {
	f := newIncidentFixture(t)
	id, head := f.analysisCase(t)
	ctx := context.Background()
	require.NoError(t, RequestIncidentAnalysis(ctx, f.db, f.tenant, f.account, head))
	claims, err := claimIncidentAnalyses(ctx, f.db)
	require.NoError(t, err)
	var old incidentClaim
	for _, c := range claims {
		if c.ID == id {
			old = c
		}
	}
	require.NotEmpty(t, old.ID)
	// A newer run took over.
	_, err = f.db.Exec(`UPDATE incidents SET analysis_run_id = gen_random_uuid(), analysis = '{"cause":"newer"}' WHERE id = $1`, id)
	require.NoError(t, err)
	require.NoError(t, finishIncidentRun(ctx, f.db, old, &IncidentAnalysis{Cause: "older"}, "Old title", incidentPicks{}))
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND analysis->>'cause' = 'newer'`))
}

func TestIncidentAnalysis_StaleClaimResumesConversation(t *testing.T) {
	f := newIncidentFixture(t)
	id, _ := f.analysisCase(t)
	ctx := context.Background()
	_, err := f.db.Exec(`UPDATE incidents SET analysis_run_id = gen_random_uuid(), analysis_conversation_id = 'conv-1',
		analysis_claimed_at = now() - interval '1 hour', analysis_attempts = 1 WHERE id = $1`, id)
	require.NoError(t, err)
	calls := stubIncidentChat(t, func(llm.ConversationApiRequest) string { return "{}" })
	waited := ""
	incidentWait = func(_ *security.RequestContext, req llm.ConversationApiRequest) (*llm.ChatCompletionResponse, error) {
		waited = req.ConversationId
		return &llm.ChatCompletionResponse{Response: []string{`{"cause":"resumed","members":[]}`}}, nil
	}
	require.NoError(t, PickupIncidentAnalyses(ctx, f.db))
	assert.Equal(t, "conv-1", waited)
	assert.Zero(t, *calls, "a submitted run is never submitted again")
	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND analysis->>'cause' = 'resumed'`))
}

// sweptStatus runs one sweep over the fixture's account and returns its incident's status.
func (f incidentFixture) sweptStatus(t *testing.T) string {
	t.Helper()
	tx := f.db.MustBegin()
	require.NoError(t, sweepAccountIncidents(context.Background(), tx, f.account, time.Hour))
	require.NoError(t, tx.Commit())
	var status string
	require.NoError(t, f.db.Get(&status, `SELECT status FROM incidents WHERE cloud_account_id = $1`, f.account))
	return status
}

// quietLoneIncident opens a lone incident on ev whose member last fired three hours ago,
// so only a still-firing alert can keep it open.
func (f incidentFixture) quietLoneIncident(t *testing.T, ev *models.Event) {
	t.Helper()
	require.NoError(t, openLoneIncident(context.Background(), f.db, ev, "P1"))
	_, err := f.db.Exec(`UPDATE incident_members SET last_seen_at = now() - interval '3 hours' WHERE cloud_account_id = $1`, f.account)
	require.NoError(t, err)
}

// firingWithFingerprint stores a FIRING row of alert on subject with the given fingerprint.
func (f incidentFixture) firingWithFingerprint(t *testing.T, alert, subject, fp, source string, start time.Time) string {
	t.Helper()
	id := uuid.NewString()
	_, err := f.db.Exec(`INSERT INTO events (id, aggregation_key, title, subject_name, subject_namespace, fingerprint, starts_at, tenant, cloud_account_id, status, nb_status, source)
		VALUES ($1, $2, $2, $3, 'prod', $4, $5, $6, $7, 'FIRING', 'OPEN', nullif($8, ''))`, id, alert, subject, fp, start, f.tenant, f.account, source)
	require.NoError(t, err)
	return id
}

func (f incidentFixture) resolve(t *testing.T, id string, at time.Time) {
	t.Helper()
	_, err := f.db.Exec(`UPDATE events SET status = 'CLOSED', ends_at = $2 WHERE id = $1`, id, at)
	require.NoError(t, err)
}

func TestSweepIncidents_OnlyTheNewestRowOfAFingerprintIsStillFiring(t *testing.T) {
	f := newIncidentFixture(t)
	now := time.Now().UTC()
	ev := f.firing(t, f.event(t, "DBDown", "orders-db", now.Add(-4*time.Hour)))
	f.quietLoneIncident(t, ev)
	// A repeat on the same fingerprint, then resolved: the first row stays FIRING forever.
	repeat := f.firingWithFingerprint(t, "DBDown", "orders-db", *ev.Fingerprint, "", now.Add(-3*time.Hour))
	f.resolve(t, repeat, now.Add(-150*time.Minute))
	assert.Equal(t, "closed", f.sweptStatus(t), "the old FIRING copy no longer holds it open")
}

func TestSweepIncidents_AnyLivePodHoldsTheMember(t *testing.T) {
	f := newIncidentFixture(t)
	now := time.Now().UTC()
	ev := f.firing(t, f.event(t, "PodCrash", "api-7d9f-abcde", now.Add(-4*time.Hour)))
	f.quietLoneIncident(t, ev)
	// Another pod of the same workload resolved; this pod is still firing.
	other := f.firingWithFingerprint(t, "PodCrash", "api-7d9f-fghij", uuid.NewString(), "", now.Add(-3*time.Hour))
	f.resolve(t, other, now.Add(-150*time.Minute))
	assert.Equal(t, "active", f.sweptStatus(t))
}

func TestSweepIncidents_AlertTypeItsSourceNeverResolvesDoesNotHold(t *testing.T) {
	f := newIncidentFixture(t)
	now := time.Now().UTC()
	// The type fired 20 times in two weeks; its only closes came from a resource going away.
	for i := 0; i < incidentOneOffMinFirings; i++ {
		id := f.firingWithFingerprint(t, "ci_failure", fmt.Sprintf("repo-%d", i), uuid.NewString(), "automation", now.Add(-time.Duration(i+25)*time.Hour))
		if i == 0 {
			f.resolve(t, id, now.Add(-4*time.Hour))
			_, err := f.db.Exec(`INSERT INTO event_history (event_id, tenant_id, cloud_account_id, change_type, new_value, change_reason)
				VALUES ($1, $2, $3, 'status', '"CLOSED"', 'resource_deleted')`, id, f.tenant, f.account)
			require.NoError(t, err)
		}
	}
	id := f.firingWithFingerprint(t, "ci_failure", "repo-x", uuid.NewString(), "automation", now.Add(-4*time.Hour))
	var ev models.Event
	require.NoError(t, f.db.Get(&ev, `SELECT id, aggregation_key, title, subject_name, subject_namespace, fingerprint, starts_at, tenant, cloud_account_id, source FROM events WHERE id = $1`, id))
	f.quietLoneIncident(t, &ev)
	assert.Equal(t, "closed", f.sweptStatus(t))

	// One resolve from the source itself makes it an ongoing alert again.
	g := newIncidentFixture(t)
	for i := 0; i < incidentOneOffMinFirings; i++ {
		id := g.firingWithFingerprint(t, "ci_failure", fmt.Sprintf("repo-%d", i), uuid.NewString(), "automation", now.Add(-time.Duration(i+25)*time.Hour))
		if i == 0 {
			g.resolve(t, id, now.Add(-4*time.Hour))
		}
	}
	id = g.firingWithFingerprint(t, "ci_failure", "repo-x", uuid.NewString(), "automation", now.Add(-4*time.Hour))
	require.NoError(t, g.db.Get(&ev, `SELECT id, aggregation_key, title, subject_name, subject_namespace, fingerprint, starts_at, tenant, cloud_account_id, source FROM events WHERE id = $1`, id))
	g.quietLoneIncident(t, &ev)
	assert.Equal(t, "active", g.sweptStatus(t))
}

func TestSweepIncidents_TooFewFiringsToTellStillHolds(t *testing.T) {
	f := newIncidentFixture(t)
	now := time.Now().UTC()
	for i := 0; i < incidentOneOffMinFirings-2; i++ {
		f.firingWithFingerprint(t, "NewAlert", fmt.Sprintf("svc-%d", i), uuid.NewString(), "prometheus", now.Add(-time.Duration(i+25)*time.Hour))
	}
	id := f.firingWithFingerprint(t, "NewAlert", "svc-x", uuid.NewString(), "prometheus", now.Add(-4*time.Hour))
	var ev models.Event
	require.NoError(t, f.db.Get(&ev, `SELECT id, aggregation_key, title, subject_name, subject_namespace, fingerprint, starts_at, tenant, cloud_account_id, source FROM events WHERE id = $1`, id))
	f.quietLoneIncident(t, &ev)
	assert.Equal(t, "active", f.sweptStatus(t), "an alert type with no history is treated as ongoing, as before")
}

func TestSweepIncidents_BurstOfLiveFiringsIsNotAOneOff(t *testing.T) {
	f := newIncidentFixture(t)
	now := time.Now().UTC()
	// Twenty pods started failing in the last few hours and none has resolved yet.
	for i := 0; i < incidentOneOffMinFirings; i++ {
		f.firingWithFingerprint(t, "PodCrash", fmt.Sprintf("api-%d", i), uuid.NewString(), "prometheus", now.Add(-time.Duration(i+5)*time.Minute))
	}
	id := f.firingWithFingerprint(t, "PodCrash", "web", uuid.NewString(), "prometheus", now.Add(-4*time.Hour))
	var ev models.Event
	require.NoError(t, f.db.Get(&ev, `SELECT id, aggregation_key, title, subject_name, subject_namespace, fingerprint, starts_at, tenant, cloud_account_id, source FROM events WHERE id = $1`, id))
	f.quietLoneIncident(t, &ev)
	assert.Equal(t, "active", f.sweptStatus(t), "firings that have not had the full hold to resolve are no evidence")
}

func (f incidentFixture) change(t *testing.T, subject string, start time.Time) *models.Event {
	t.Helper()
	ev := f.event(t, "ConfigurationChange/KubernetesResource/Change", subject, start)
	ft := "configuration_change"
	_, err := f.db.Exec(`UPDATE events SET finding_type = $2 WHERE id = $1`, ev.Id, ft)
	require.NoError(t, err)
	ev.FindingType = &ft
	return ev
}

func TestIncidentRecord_ConfigChangeIsNeverAMember(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	deploy := f.change(t, "api", start)
	crash := f.event(t, "PodCrash", "api", start.Add(2*time.Minute))
	other := f.change(t, "web", start.Add(3*time.Minute))
	f.record(t, crash, deploy.Id, "", nil, other.Id)

	assert.Equal(t, 1, f.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1`), "only the alert is a member")
	assert.Equal(t, 0, f.count(t, `SELECT count(*) FROM incident_members WHERE cloud_account_id = $1 AND alert_name LIKE 'ConfigurationChange%'`))
	var title string
	require.NoError(t, f.db.Get(&title, `SELECT title FROM incidents WHERE cloud_account_id = $1`, f.account))
	assert.Contains(t, title, "PodCrash", "a deploy-led group is named by what went wrong")
}

func TestIncidentRecord_GroupOfOnlyChangesOpensNothing(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	a := f.change(t, "api", start)
	b := f.change(t, "web", start.Add(time.Minute))
	f.record(t, b, a.Id, "", nil)
	assert.Equal(t, 0, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))
	// A P1 change on its own opens nothing either.
	require.NoError(t, openLoneIncident(context.Background(), f.db, f.firing(t, b), "P1"))
	assert.Equal(t, 0, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1`))
}

// lateMemberIncident opens an incident from a PodCrash + RolloutStuck group, dates it
// opened 30 hours ago with both alerts last firing 3 hours ago, and returns the RolloutStuck
// member key so a case can turn it into the late or the firing one.
func (f incidentFixture) lateMemberIncident(t *testing.T) (string, *models.Event) {
	t.Helper()
	start := time.Now().UTC().Add(-30 * time.Hour)
	head := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "RolloutStuck", "web", start.Add(time.Minute))
	f.record(t, child, head.Id, "", nil)
	f.exec(t, `UPDATE incidents SET created_at = now() - interval '30 hours' WHERE cloud_account_id = $1`)
	f.exec(t, `UPDATE incident_members SET first_seen_at = now() - interval '30 hours', last_seen_at = now() - interval '3 hours' WHERE cloud_account_id = $1`)
	var key string
	require.NoError(t, f.db.Get(&key, `SELECT member_key FROM incident_members WHERE cloud_account_id = $1 AND alert_name = 'RolloutStuck'`, f.account))
	return key, child
}

func (f incidentFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := f.db.Exec(query, append([]any{f.account}, args...)...)
	require.NoError(t, err)
}

func TestSweepIncidents_AlertThatStartedLongAfterTheIncidentDoesNotHoldIt(t *testing.T) {
	cases := []struct {
		name      string
		startedAt string // RolloutStuck's start, relative to now; the incident opened 30h ago
		want      string
	}{
		{"started 25h after the incident, firing now", "5 hours", "closed"},
		{"started within 2h of the incident, firing now", "29 hours", "active"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newIncidentFixture(t)
			key, _ := f.lateMemberIncident(t)
			f.exec(t, `UPDATE incident_members SET first_seen_at = now() - $3::interval, last_seen_at = now()
				WHERE cloud_account_id = $1 AND member_key = $2`, key, tc.startedAt)
			assert.Equal(t, tc.want, f.sweptStatus(t))
		})
	}
}

func TestSweepIncidents_LateAlertStillFiringDoesNotHoldIt(t *testing.T) {
	f := newIncidentFixture(t)
	key, child := f.lateMemberIncident(t)
	f.exec(t, `UPDATE incident_members SET first_seen_at = now() - interval '5 hours' WHERE cloud_account_id = $1 AND member_key = $2`, key)
	// A live, not-yet-resolved RolloutStuck firing that its source does not repeat.
	f.firingWithFingerprint(t, "RolloutStuck", "web", *child.Fingerprint, "", time.Now().UTC().Add(-4*time.Hour))
	assert.Equal(t, "closed", f.sweptStatus(t))
}

func TestSweepIncidents_MergedAlertIsMeasuredAgainstItsOwnIncident(t *testing.T) {
	f := newIncidentFixture(t)
	key, _ := f.lateMemberIncident(t)
	// RolloutStuck came in by a merge from an incident opened 6 hours ago, an hour before
	// it started: it was part of that incident from the start.
	var survivor string
	require.NoError(t, f.db.Get(&survivor, `SELECT id FROM incidents WHERE cloud_account_id = $1`, f.account))
	var source string
	require.NoError(t, f.db.Get(&source, `
		INSERT INTO incidents (tenant, cloud_account_id, title, status, merged_into, created_at, started_at, closed_at)
		VALUES ($1, $2, 'source', 'merged', $3, now() - interval '6 hours', now() - interval '6 hours', now())
		RETURNING id`, f.tenant, f.account, survivor))
	f.exec(t, `UPDATE incident_members SET first_seen_at = now() - interval '5 hours', last_seen_at = now(), merged_from_incident_id = $3
		WHERE cloud_account_id = $1 AND member_key = $2`, key, source)

	tx := f.db.MustBegin()
	require.NoError(t, sweepAccountIncidents(context.Background(), tx, f.account, time.Hour))
	require.NoError(t, tx.Commit())
	var status string
	require.NoError(t, f.db.Get(&status, `SELECT status FROM incidents WHERE id = $1`, survivor))
	assert.Equal(t, "active", status)
}

// A late alert that its source keeps redelivering as the same stored row has no incident
// once its own closes: a redelivery is not triaged again, so it opens nothing new.
func TestSweepIncidents_LateAlertRedeliveredAfterCloseHasNoIncident(t *testing.T) {
	f := newIncidentFixture(t)
	key, child := f.lateMemberIncident(t)
	f.exec(t, `UPDATE incident_members SET first_seen_at = now() - interval '5 hours', last_seen_at = now() WHERE cloud_account_id = $1 AND member_key = $2`, key)
	require.Equal(t, "closed", f.sweptStatus(t))

	require.NoError(t, TouchIncidentMemberRefire(context.Background(), f.db, f.tenant, f.account, child.Id))
	assert.Zero(t, f.count(t, `SELECT count(*) FROM incidents WHERE cloud_account_id = $1 AND status <> 'closed'`))
}

// chronicMemberIncident opens an incident from PodCrash and a chronic Flap, with PodCrash
// silent 90 minutes, and returns the Flap event and its member key.
func (f incidentFixture) chronicMemberIncident(t *testing.T) (*models.Event, string) {
	t.Helper()
	start := time.Now().UTC().Add(-3 * time.Hour)
	head := f.event(t, "PodCrash", "api", start)
	flap := f.event(t, "Flap", "web", start.Add(time.Minute))
	f.record(t, flap, head.Id, "", map[string]bool{*flap.Fingerprint: true})
	f.exec(t, `UPDATE incidents SET created_at = now() - interval '3 hours' WHERE cloud_account_id = $1`)
	f.exec(t, `UPDATE incident_members SET last_seen_at = now() - interval '90 minutes' WHERE cloud_account_id = $1 AND NOT is_chronic`)
	var key string
	require.NoError(t, f.db.Get(&key, `SELECT member_key FROM incident_members WHERE cloud_account_id = $1 AND is_chronic`, f.account))
	return flap, key
}

func TestSweepIncidents_ProvenChronicAlertHoldsTheIncident(t *testing.T) {
	cases := []struct {
		name    string
		verdict string // "" leaves the incident without an analysis
		want    string
	}{
		{"chronic alert proven part of the problem, firing", incidentVerdictProven, "active"},
		{"chronic alert only possibly related, firing", "possibly_related", "quiet"},
		{"chronic alert, incident not analysed", "", "quiet"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newIncidentFixture(t)
			_, key := f.chronicMemberIncident(t)
			f.exec(t, `UPDATE incident_members SET last_seen_at = now() WHERE cloud_account_id = $1 AND is_chronic`)
			if tc.verdict != "" {
				f.judge(t, map[string]string{key: tc.verdict})
			}
			assert.Equal(t, tc.want, f.sweptStatus(t))
		})
	}
}

func TestSweepIncidents_ProvenChronicAlertStillFiringHoldsTheIncident(t *testing.T) {
	f := newIncidentFixture(t)
	flap, key := f.chronicMemberIncident(t)
	f.exec(t, `UPDATE incident_members SET last_seen_at = now() - interval '3 hours' WHERE cloud_account_id = $1`)
	f.judge(t, map[string]string{key: incidentVerdictProven})
	// Still FIRING, not delivered again since.
	f.firingWithFingerprint(t, "Flap", "web", *flap.Fingerprint, "", time.Now().UTC().Add(-2*time.Hour))
	assert.Equal(t, "active", f.sweptStatus(t))
}

func TestSweepIncidents_ProvenChronicAlertThatStartedLateDoesNotHoldIt(t *testing.T) {
	f := newIncidentFixture(t)
	_, key := f.chronicMemberIncident(t)
	f.exec(t, `UPDATE incidents SET created_at = now() - interval '30 hours' WHERE cloud_account_id = $1`)
	f.exec(t, `UPDATE incident_members SET first_seen_at = now() - interval '30 hours', last_seen_at = now() - interval '3 hours' WHERE cloud_account_id = $1 AND NOT is_chronic`)
	f.exec(t, `UPDATE incident_members SET first_seen_at = now() - interval '5 hours', last_seen_at = now() WHERE cloud_account_id = $1 AND is_chronic`)
	f.judge(t, map[string]string{key: incidentVerdictProven})
	assert.Equal(t, "closed", f.sweptStatus(t))
}

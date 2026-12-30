package triage

import (
	"encoding/json"
	"testing"
	"time"

	"nudgebee/services/internal/database/models"
	"nudgebee/services/query"
	"nudgebee/services/security"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The Triage Inbox folds an incident's alerts into one row by finding, at query time, the
// incident each event fired in (query.IncidentMemberKeySQL against incident_members).
// These run the generated SQL against Postgres, because the lookup is SQL.

// The SQL key must equal incidentMemberKey, or an alert silently stays unfolded.
func TestInboxFold_MemberKeySQLMatchesGo(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	cases := []struct{ alert, name, owner, ns string }{
		{"KubePodCrashLooping", "orders-api-7d9f8c6b5d-x2kqz", "", "prod"},
		{"KubePodNotReady", "orders-api-7d9f8c6b5d-x2kqz", "orders-api-7d9f8c6b5d", "prod"},
		{"  HighLatency ", " Web-Frontend ", "", " Shop "},
		{"ReportCrashLoop", "nudgebee-qdrant-server-0", "nudgebee-qdrant-server", "nudgebee"},
		{"DBDown", "orders-db", "", ""},
	}
	for _, c := range cases {
		id := uuid.NewString()
		_, err := f.db.Exec(`INSERT INTO events (id, aggregation_key, subject_name, subject_owner, subject_namespace, fingerprint, starts_at, tenant, cloud_account_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)`, id, c.alert, c.name, c.owner, c.ns, uuid.NewString(), start, f.tenant, f.account)
		require.NoError(t, err)
		var sqlKey string
		require.NoError(t, f.db.Get(&sqlKey, `SELECT `+query.IncidentMemberKeySQL+` FROM events WHERE id = $1`, id))
		alert, name, owner, ns := c.alert, c.name, c.owner, c.ns
		goKey := incidentMemberKey(&models.Event{AggregationKey: &alert, SubjectName: &name, SubjectOwner: &owner, SubjectNamespace: &ns})
		assert.Equal(t, goKey, sqlKey, "%+v", c)
	}
}

type foldRow struct {
	FoldIncidentID *string `db:"fold_incident_id"`
	Proven         int     `db:"incident_proven_count"`
	Possibly       int     `db:"incident_possibly_count"`
	Events         int     `db:"event_count"`
	Owner          *string `db:"row_subject_owner"`
	Alert          *string `db:"row_aggregation_key"`
}

func (f incidentFixture) inboxRows(t *testing.T, hideChildren bool) []foldRow {
	t.Helper()
	td, ok := query.GetTableMetadata("event_groupings_v2")
	require.True(t, ok)
	req := query.QueryRequest{
		Table: "event_groupings_v2",
		Columns: []query.QueryColumn{
			{Name: "fold_incident_id"}, {Name: "incident_proven_count"}, {Name: "incident_possibly_count"}, {Name: "event_count"},
			{Name: "row_subject_owner"}, {Name: "row_aggregation_key"},
		},
		GroupBy: []string{"tenant_id", "account_id", "fold_key"},
		Where:   query.QueryWhereClause{Binary: query.BinaryWhereClause{"tenant_id": {query.Eq: f.tenant}}},
	}
	if hideChildren {
		req.Having = query.QueryWhereClause{Binary: query.BinaryWhereClause{"fold_hidden_child": {query.Eq: false}}}
	}
	sql, err := query.GenerateSqlQuery(security.NewRequestContextForSuperAdmin(nil, nil, nil), "", req, td)
	require.NoError(t, err)
	var rows []foldRow
	require.NoError(t, f.db.Select(&rows, sql), sql)
	return rows
}

// judge writes an incident analysis for the account's incidents: verdicts by member key,
// every other member proven.
func (f incidentFixture) judge(t *testing.T, verdicts map[string]string) {
	t.Helper()
	_, err := f.db.Exec(`
		UPDATE incidents i SET analysis = jsonb_build_object('cause', 'test cause', 'members', (
			SELECT jsonb_agg(jsonb_build_object('member_key', m.member_key, 'verdict', coalesce(($2::jsonb)->>m.member_key, 'proven')))
			FROM incident_members m WHERE m.incident_id = i.id))
		WHERE i.cloud_account_id = $1`, f.account, verdictsJSON(t, verdicts))
	require.NoError(t, err)
}

func verdictsJSON(t *testing.T, v map[string]string) string {
	t.Helper()
	if v == nil {
		return "{}"
	}
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func incidentRowsOf(rows []foldRow) []foldRow {
	var out []foldRow
	for _, r := range rows {
		if r.FoldIncidentID != nil {
			out = append(out, r)
		}
	}
	return out
}

func TestInboxFold_IncidentAlertsAreOneRow(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "RolloutStuck", "api", start.Add(time.Minute))
	f.record(t, child, head.Id, "", nil)
	f.judge(t, nil)
	// A repeat of a member while the incident is open folds in too.
	f.event(t, "PodCrash", "api", start.Add(2*time.Minute))
	f.event(t, "DiskFull", "db", start)

	rows := f.inboxRows(t, false)
	require.Len(t, rows, 2, "the incident's three firings are one row; the unrelated alert is another")
	inc := incidentRowsOf(rows)
	require.Len(t, inc, 1)
	assert.Equal(t, 2, inc[0].Proven)
	assert.Equal(t, 3, inc[0].Events)
}

func TestInboxFold_FiringAfterCloseStaysItsOwnRow(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Add(-3 * time.Hour).Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "RolloutStuck", "api", start.Add(time.Minute))
	f.record(t, child, head.Id, "", nil)
	f.judge(t, nil)
	_, err := f.db.Exec(`UPDATE events SET created_at = starts_at WHERE cloud_account_id = $1`, f.account)
	require.NoError(t, err)
	_, err = f.db.Exec(`UPDATE incidents SET status = 'closed', closed_at = $2 WHERE cloud_account_id = $1`, f.account, start.Add(time.Hour))
	require.NoError(t, err)
	f.event(t, "PodCrash", "api", time.Now().UTC())

	rows := f.inboxRows(t, false)
	require.Len(t, rows, 2)
	assert.Len(t, incidentRowsOf(rows), 1, "the re-fire after close is not filed under the closed incident")
}

func TestInboxFold_MergedIncidentIsNotARow(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "RolloutStuck", "api", start.Add(time.Minute))
	f.record(t, child, head.Id, "", nil)
	f.judge(t, nil)
	_, err := f.db.Exec(`UPDATE incidents SET status = 'merged' WHERE cloud_account_id = $1`, f.account)
	require.NoError(t, err)

	rows := f.inboxRows(t, false)
	assert.Empty(t, incidentRowsOf(rows), "a merged incident's left-behind rows never fold")
	assert.Len(t, rows, 2)
}

func TestInboxFold_GroupedViewHidesChildrenButNotIncidents(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	child := f.event(t, "RolloutStuck", "api", start.Add(time.Minute))
	f.record(t, child, head.Id, "", nil)
	f.judge(t, nil)
	leader := f.event(t, "DiskFull", "db", start)
	follower := f.event(t, "SlowQueries", "db", start.Add(time.Minute))
	for _, link := range [][2]string{{child.Id, head.Id}, {follower.Id, leader.Id}} {
		_, err := f.db.Exec(`INSERT INTO event_correlations (event_id, related_event_id, correlation_type, correlation_score, correlation_reason,
			time_offset_minutes, dependency_distance, cloud_account_id, tenant_id) VALUES ($1, $2, $3, 1, 'test', 1, 0, $4, $5)`,
			link[0], link[1], SameIncidentCorrelationType, f.account, f.tenant)
		require.NoError(t, err)
	}

	assert.Len(t, f.inboxRows(t, false), 3, "flat over the fold: incident, leader, follower")
	grouped := f.inboxRows(t, true)
	require.Len(t, grouped, 2, "the follower filed under its leader is hidden")
	assert.Len(t, incidentRowsOf(grouped), 1, "an incident row is kept although one of its alerts is a group child")
}

// The inbox opens one incident row through incidents_list narrowed by id.
func TestListIncidents_ByID(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	f.record(t, f.event(t, "RolloutStuck", "api", start.Add(time.Minute)), f.event(t, "PodCrash", "api", start).Id, "", nil)
	f.record(t, f.event(t, "SlowQueries", "db", start.Add(time.Minute)), f.event(t, "DiskFull", "db", start).Id, "", nil)
	var ids []string
	require.NoError(t, f.db.Select(&ids, `SELECT id FROM incidents WHERE cloud_account_id = $1 ORDER BY started_at, id`, f.account))
	require.Len(t, ids, 2)

	list, err := ListIncidents(t.Context(), f.db, f.tenant, IncidentListParams{IDs: ids[1:]})
	require.NoError(t, err)
	require.Len(t, list.Incidents, 1)
	assert.Equal(t, ids[1], list.Incidents[0].ID)

	all, err := ListIncidents(t.Context(), f.db, f.tenant, IncidentListParams{})
	require.NoError(t, err)
	assert.Len(t, all.Incidents, 2, "no ids means every incident")
}

// Only alerts the analysis judged part of the incident (proven or possibly related) fold;
// an alert judged not part, or an incident not analysed yet, keeps its own rows.
func TestInboxFold_OnlyJudgedMembersFold(t *testing.T) {
	f := newIncidentFixture(t)
	start := time.Now().UTC().Truncate(time.Second)
	head := f.event(t, "PodCrash", "api", start)
	f.record(t, f.event(t, "RolloutStuck", "api", start.Add(time.Minute)), head.Id, "", nil)
	f.record(t, f.event(t, "HighLatency", "api", start.Add(2*time.Minute)), head.Id, "", nil)
	f.record(t, f.event(t, "DiskFull", "api", start.Add(3*time.Minute)), head.Id, "", nil)

	rows := f.inboxRows(t, false)
	assert.Empty(t, incidentRowsOf(rows), "no analysis yet: nothing folds")
	assert.Len(t, rows, 4)

	f.judge(t, map[string]string{"highlatency|prod|api": "possibly_related", "diskfull|prod|api": "not_part"})
	rows = f.inboxRows(t, false)
	inc := incidentRowsOf(rows)
	require.Len(t, inc, 1)
	assert.Equal(t, 3, inc[0].Events, "two proven alerts and the possibly related one fold")
	assert.Equal(t, 2, inc[0].Proven)
	assert.Equal(t, 1, inc[0].Possibly)
	assert.Len(t, rows, 2, "the alert judged not part keeps its own row")
}

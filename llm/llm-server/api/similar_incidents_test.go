package api

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"nudgebee/llm/security"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	_ "github.com/lib/pq"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// --- judge ------------------------------------------------------------------------------------------------------

func TestParseSimilarJudgeOutput(t *testing.T) {
	out, err := parseSimilarJudgeOutput("```json\n{\"matches\":[{\"i\":1,\"s\":0.8}]}\n```")
	require.NoError(t, err)
	assert.Equal(t, []similarJudgeMatch{{I: 1, S: 0.8}}, out.Matches)

	out, err = parseSimilarJudgeOutput("Here you go: {\"matches\": []} hope it helps")
	require.NoError(t, err)
	assert.Empty(t, out.Matches, "a parsed empty list is a valid 'none' answer")

	for _, bad := range []string{"", "no json here", "{\"matches\": [", "} {"} {
		_, err := parseSimilarJudgeOutput(bad)
		assert.ErrorIs(t, err, errSimilarJudgeOutput, "input %q", bad)
	}
}

func TestValidateSimilarJudge(t *testing.T) {
	out := similarJudgeOutput{Matches: []similarJudgeMatch{
		{I: -1, S: 0.9}, // out of range
		{I: 5, S: 0.9},  // out of range (n = 5)
		{I: 0, S: 0.6},
		{I: 0, S: 0.95}, // repeated index: the first one stands
		{I: 1, S: 0.49}, // under the threshold
		{I: 2, S: 0.7},
		{I: 3, S: 0.9},
		{I: 4, S: 0.5}, // at the threshold: kept, but fourth best
	}}
	got := validateSimilarJudge(out, 5)
	assert.Equal(t, []similarJudgeMatch{{I: 3, S: 0.9}, {I: 2, S: 0.7}, {I: 0, S: 0.6}}, got)
	assert.Empty(t, validateSimilarJudge(similarJudgeOutput{}, 5))
}

func TestBuildSimilarJudgeInput(t *testing.T) {
	report := "## Summary\nintro\n### Causality Chain (Root Cause)\nDB pool exhausted, so timeouts\n### Next Steps\nrestart"
	at := time.Date(2026, 10, 1, 9, 0, 0, 0, time.UTC)
	in, err := buildSimilarJudgeInput("Checkout latency", report, []similarCandidate{{Title: "Old", StartsAt: at, Cause: "pool"}})
	require.NoError(t, err)
	assert.Contains(t, in, `"cause":"DB pool exhausted, so timeouts"`, "the current cause is the Causality Chain section only")
	assert.NotContains(t, in, "restart")
	assert.Contains(t, in, `{"i":0,"kind":"event","date":"2026-10-01","title":"Old","cause":"pool"}`)

	// Without the section the report's opening stands in, capped.
	in, err = buildSimilarJudgeInput("t", strings.Repeat("x", similarCurrentCauseChars*2), nil)
	require.NoError(t, err)
	assert.Less(t, len(in), similarCurrentCauseChars+200)
}

func TestJudgeSimilarIncidentsRetry(t *testing.T) {
	orig := callSimilarJudge
	t.Cleanup(func() { callSimilarJudge = orig })
	calls := 0
	callSimilarJudge = func(_ *security.RequestContext, _, _, _ string) (string, error) {
		calls++
		if calls == 1 {
			return "not json", nil
		}
		return `{"matches":[{"i":0,"s":0.9}]}`, nil
	}

	// Enough budget left: the second attempt runs.
	long, cancel := context.WithTimeout(context.Background(), similarRunTimeout)
	defer cancel()
	out, err := judgeSimilarIncidents(similarTestCtx(long, nil), "a", "u", "{}")
	require.NoError(t, err)
	assert.Len(t, out.Matches, 1)
	assert.Equal(t, 2, calls)

	// Less than a full attempt's budget left: no retry, and the failure is returned.
	calls = 0
	short, cancel2 := context.WithTimeout(context.Background(), similarJudgeRetryMinBudget-time.Second)
	defer cancel2()
	_, err = judgeSimilarIncidents(similarTestCtx(short, nil), "a", "u", "{}")
	assert.ErrorIs(t, err, errSimilarJudgeOutput)
	assert.Equal(t, 1, calls)

	// A call error is retried like an unparseable reply.
	calls = 0
	callSimilarJudge = func(_ *security.RequestContext, _, _, _ string) (string, error) {
		calls++
		return "", errors.New("gateway timeout")
	}
	_, err = judgeSimilarIncidents(similarTestCtx(long, nil), "a", "u", "{}")
	assert.ErrorContains(t, err, "gateway timeout")
	assert.Equal(t, 2, calls)
}

// --- candidates, clusters, fixes --------------------------------------------------------------------------------

func TestWithCauses(t *testing.T) {
	long := strings.Repeat("y", similarCauseChars+50)
	got := withCauses([]similarCandidate{
		{ID: "a", Report: "### Causality Chain (Root Cause)\nOOM in worker"},
		{ID: "b", Report: "### Summary\nno chain section"},
		{ID: "c", Report: "## **Causality Chain (Root Cause)**\n" + long},
	})
	require.Len(t, got, 2)
	assert.Equal(t, "OOM in worker", got[0].Cause)
	assert.Equal(t, "- **Symptom:** Pod `x` restarts.\n- **Why?** OOM.",
		causeOf("### Causality Chain (Root Cause)\n- **Symptom:** Pod `x` restarts [Shell Execute - E3](#task-d2727a34-d446), [Shell Execute - E6](#task-403e).\n- **Why?** OOM [kubectl - E1](#task-ab_1)."),
		"step citations point at another event's steps and are dropped")
	assert.Empty(t, got[0].Report, "report text is not carried past extraction")
	assert.Equal(t, "c", got[1].ID)
	assert.Equal(t, truncate(long, similarCauseChars), got[1].Cause)
}

func TestClusterCandidates(t *testing.T) {
	base := time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)
	at := func(h float64) similarCandidate {
		return similarCandidate{ID: fmt.Sprint(h), StartsAt: base.Add(-time.Duration(h * float64(time.Hour)))}
	}
	// Newest first. 0, 1.5 and 3 chain within 2 h of each other; 6 stands alone; 9 and 10 pair up.
	got := clusterCandidates([]similarCandidate{at(0), at(1.5), at(3), at(6), at(9), at(10)})
	require.Len(t, got, 3)
	assert.Len(t, got[0], 3)
	assert.Len(t, got[1], 1)
	assert.Len(t, got[2], 2)

	var many []similarCandidate
	for i := 0; i < similarMaxClusters+5; i++ {
		many = append(many, at(float64(i*3)))
	}
	assert.Len(t, clusterCandidates(many), similarMaxClusters, "at most 30 past incidents, the newest")
}

func TestRepresentative(t *testing.T) {
	cl := []similarCandidate{{ID: "newest"}, {ID: "fixed"}, {ID: "oldest"}}
	got := representative(cl, map[string]string{"fixed": "Ran kubectl rollout restart"})
	assert.Equal(t, "fixed", got.ID, "a member with a recorded fix is shown")
	assert.Equal(t, "Ran kubectl rollout restart", got.Fix)

	got = representative(cl, map[string]string{})
	assert.Equal(t, "newest", got.ID)
	assert.Equal(t, similarFixNotRecorded, got.Fix)
}

func TestSimilarFixText(t *testing.T) {
	ns := func(s string) sql.NullString { return sql.NullString{String: s, Valid: s != ""} }
	cases := []struct {
		row  similarFixRow
		want string
	}{
		{similarFixRow{Kind: ns("CommandExecution"), Command: ns("kubectl rollout restart deploy/x")}, "Ran kubectl rollout restart deploy/x"},
		{similarFixRow{Kind: ns("PullRequest"), PRURL: ns("https://git/pr/1")}, "Pull request https://git/pr/1"},
		{similarFixRow{Kind: ns("WorkflowExecution"), Workflow: ns("Restart consumer")}, `Ran the automation "Restart consumer"`},
		{similarFixRow{Kind: ns("WorkflowExecution")}, "Ran an automation"},
		{similarFixRow{Kind: ns("DeploymentChange"), Card: ns("MemoryAllocationCard")}, "Applied a resource change from the MemoryAllocationCard card"},
		{similarFixRow{ResolvedBy: ns(`{"verdict":"fixed","confirmed_by_name":"Asha","cause_key":{"what":"hot partition"}}`)}, "Resolved by Asha, verdict: fixed, confirmed cause: hot partition."},
		{similarFixRow{}, ""},
	}
	for _, c := range cases {
		assert.Equal(t, c.want, similarFixText(c.row))
	}
}

// --- stale rule, access, attribution ----------------------------------------------------------------------------

func TestSimilarStaleReason(t *testing.T) {
	cases := []struct {
		name string
		row  SimilarIncidentsRow
		want string
	}{
		{"fresh done", SimilarIncidentsRow{Status: similarStatusDone, AnalysisId: "inv"}, ""},
		{"investigation regenerated", SimilarIncidentsRow{Status: similarStatusDone, AnalysisId: "old"}, similarStaleInvestigationChanged},
		{"older than 7 days", SimilarIncidentsRow{Status: similarStatusDone, AnalysisId: "inv", Expired: true}, similarStaleExpired},
		{"failed", SimilarIncidentsRow{Status: similarStatusFailed, AnalysisId: "inv"}, similarStaleFailed},
		{"live run", SimilarIncidentsRow{Status: similarStatusRunning, AnalysisId: "old"}, ""},
		{"abandoned run", SimilarIncidentsRow{Status: similarStatusRunning, AnalysisId: "inv", Abandoned: true}, similarStaleAbandoned},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) { assert.Equal(t, c.want, similarStaleReason(&c.row, "inv")) })
	}
}

const (
	similarTestAcct  = "11111111-1111-4111-8111-111111111111"
	similarTestOther = "22222222-2222-4222-8222-222222222222"
	similarTestEvent = "33333333-3333-4333-8333-333333333333"
)

func TestSimilarIncidentsPreamble(t *testing.T) {
	cases := []struct {
		name, wire, account, event string
		want                       int
	}{
		{"tenant reader", `{"TenantId":"t1","UserId":"u1","Roles":["tenant_admin_readonly"],"AccountIds":["` + similarTestAcct + `"]}`, similarTestAcct, similarTestEvent, http.StatusOK},
		{"ai_rca grant on the account", `{"TenantId":"t1","UserId":"u2","Roles":[],"AccountIds":["` + similarTestAcct + `"],"ScopedCustomPermissions":{"` + similarTestAcct + `":{"ai_rca:Read":true}}}`, similarTestAcct, similarTestEvent, http.StatusOK},
		{"ai_rca grant on another account", `{"TenantId":"t1","UserId":"u3","Roles":[],"AccountIds":["` + similarTestAcct + `"],"ScopedCustomPermissions":{"` + similarTestOther + `":{"ai_rca:Read":true}}}`, similarTestAcct, similarTestEvent, http.StatusForbidden},
		{"no access", `{"TenantId":"t1","UserId":"u4","Roles":[]}`, similarTestAcct, similarTestEvent, http.StatusForbidden},
		{"account id not a uuid", `{"TenantId":"t1","UserId":"u1","Roles":["tenant_admin"]}`, "acct", similarTestEvent, http.StatusBadRequest},
		{"event id not a uuid", `{"TenantId":"t1","UserId":"u1","Roles":["tenant_admin"]}`, similarTestAcct, "1; drop", http.StatusBadRequest},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			sc := attributionContext(t, c.wire, false)
			_, status, err := similarIncidentsPreamble(similarTestCtx(context.Background(), sc),
				SimilarIncidentsRequest{AccountId: c.account, EventId: c.event})
			assert.Equal(t, c.want, status)
			assert.Equal(t, c.want != http.StatusOK, err != nil)
		})
	}
}

func TestSimilarIncidentsJudgeUser(t *testing.T) {
	member := `{"TenantId":"t1","UserId":"` + attributionRealUserId + `","Roles":["tenant_admin"]}`
	visitor := `{"TenantId":"t1","UserId":"` + attributionRealUserId + `","Roles":[]}`

	user, err := similarIncidentsJudgeUser(attributionContext(t, member, false))
	require.NoError(t, err)
	assert.Equal(t, attributionRealUserId, user, "the clicking user is billed")

	user, err = similarIncidentsJudgeUser(attributionContext(t, member, true))
	require.NoError(t, err)
	assert.Equal(t, attributionRealUserId, user, "a super admin who holds a role in the tenant acts as themselves")

	user, err = similarIncidentsJudgeUser(attributionContext(t, visitor, true))
	require.NoError(t, err)
	assert.Equal(t, security.GetSystemUserId(), user, "a visiting super admin is never recorded inside a customer tenant")

	_, err = similarIncidentsJudgeUser(security.NewSecurityContextForTenantAccountAdmin("t1", security.GetSystemUserId(), []string{similarTestAcct}))
	assert.Error(t, err, "a request with no user cannot start a billable run")
	_, err = similarIncidentsJudgeUser(attributionContext(t, `{"TenantId":"t1","UserId":"","Roles":["tenant_admin"]}`, false))
	assert.Error(t, err)
}

func similarTestCtx(ctx context.Context, sc *security.SecurityContext) *security.RequestContext {
	return security.NewRequestContext(ctx, sc, slog.Default(), nil, nil)
}

// --- Postgres: candidate SQL, claim states, guarded write -------------------------------------------------------

// similarTestDB is an isolated schema on an explicitly supplied disposable PostgreSQL database. The tables the
// queries read are cut down to the columns they use; event_similar_incidents is created from the migration itself.
func similarTestDB(t *testing.T) *sqlx.DB {
	t.Helper()
	dsn := os.Getenv("SIMILAR_INCIDENTS_TEST_DB_URL")
	if dsn == "" {
		t.Skip("set SIMILAR_INCIDENTS_TEST_DB_URL to a disposable PostgreSQL database")
	}
	admin, err := sqlx.Connect("postgres", dsn)
	require.NoError(t, err)
	schema := "similar_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	_, err = admin.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	u, err := url.Parse(dsn)
	require.NoError(t, err)
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	db, err := sqlx.Connect("postgres", u.String())
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close(); _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE"); _ = admin.Close() })

	_, err = db.Exec(`
CREATE TABLE events (id uuid PRIMARY KEY, tenant uuid, cloud_account_id uuid, fingerprint text, aggregation_key text,
  title text, subject_name text, subject_owner text, subject_namespace text, starts_at timestamp,
  created_at timestamp NOT NULL DEFAULT now(), labels jsonb);
CREATE TABLE event_duplicates (event_id uuid, cloud_account_id uuid, first_event_id uuid, fingerprint text,
  UNIQUE (event_id, cloud_account_id));
CREATE TABLE event_log_analysis (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), cloud_account_id uuid, analysis_type text,
  status text, summary text);
CREATE TABLE event_analysis_mapping (event_id uuid, analysis_type text, analysis_id uuid REFERENCES event_log_analysis(id),
  PRIMARY KEY (event_id, analysis_type));
CREATE TABLE event_resolution (id uuid PRIMARY KEY DEFAULT gen_random_uuid(), event_id uuid, type text, data jsonb,
  status text, type_reference_id text NOT NULL DEFAULT '', created_at timestamp NOT NULL DEFAULT now());
CREATE TABLE workflows (id uuid PRIMARY KEY, tenant_id uuid, name text);`)
	require.NoError(t, err)

	files, err := filepath.Glob("../../../api-server/migrations/migrations/app/*_register_event_similar_incidents.up.sql")
	require.NoError(t, err)
	require.Len(t, files, 1, "the migration that creates event_similar_incidents")
	up, err := os.ReadFile(files[0])
	require.NoError(t, err)
	ddl := string(up[strings.Index(string(up), "CREATE TABLE"):])
	_, err = db.Exec(strings.ReplaceAll(ddl, "public.", ""))
	require.NoError(t, err)
	return db
}

type similarTestEvt struct {
	id, tenant, account, fp, title, name, owner, ns string
	at                                              time.Time
}

func insertSimilarEvent(t *testing.T, db *sqlx.DB, e similarTestEvt) string {
	t.Helper()
	if e.id == "" {
		e.id = uuid.NewString()
	}
	_, err := db.Exec(`INSERT INTO events (id, tenant, cloud_account_id, fingerprint, title, subject_name, subject_owner,
		subject_namespace, starts_at) VALUES ($1,$2,$3,$4,$5,NULLIF($6,''),NULLIF($7,''),NULLIF($8,''),$9)`,
		e.id, e.tenant, e.account, e.fp, e.title, e.name, e.owner, e.ns, e.at)
	require.NoError(t, err)
	return e.id
}

func investigate(t *testing.T, db *sqlx.DB, eventID, account, status, summary string) string {
	t.Helper()
	var id string
	require.NoError(t, db.Get(&id, `INSERT INTO event_log_analysis (cloud_account_id, analysis_type, status, summary)
		VALUES ($1, 'investigation', $2, $3) RETURNING id::text`, account, status, summary))
	_, err := db.Exec(`INSERT INTO event_analysis_mapping VALUES ($1, 'investigation', $2)`, eventID, id)
	require.NoError(t, err)
	return id
}

func TestSimilarCandidatesPostgres(t *testing.T) {
	db := similarTestDB(t)
	ctx := context.Background()
	tenant, acct, other := uuid.NewString(), uuid.NewString(), uuid.NewString()
	now := time.Now().UTC().Truncate(time.Second)
	chainStart := now.Add(-time.Hour)
	cur := similarEvent{Fingerprint: "fp-cur", SubjectName: "checkout", SubjectOwner: "checkout-deploy", Namespace: "shop", StartsAt: chainStart}
	curID := insertSimilarEvent(t, db, similarTestEvt{tenant: tenant, account: acct, fp: "fp-cur", name: "checkout", owner: "checkout-deploy", ns: "shop", at: chainStart})
	report := "### Causality Chain (Root Cause)\ncause"

	ev := func(e similarTestEvt, invStatus string) string {
		e.tenant, e.title = firstNonEmpty(e.tenant, tenant), firstNonEmpty(e.title, e.name)
		e.account = firstNonEmpty(e.account, acct)
		id := insertSimilarEvent(t, db, e)
		if invStatus != "" {
			investigate(t, db, id, e.account, invStatus, report)
		}
		return id
	}
	byName := ev(similarTestEvt{fp: "fp-a", name: "checkout", ns: "shop", at: now.Add(-24 * time.Hour)}, "COMPLETED")
	byOwner := ev(similarTestEvt{fp: "fp-b", name: "checkout-7d9f", owner: "checkout-deploy", ns: "shop", at: now.Add(-48 * time.Hour)}, "COMPLETED")
	ev(similarTestEvt{account: other, fp: "fp-c", name: "checkout", ns: "shop", at: now.Add(-24 * time.Hour)}, "COMPLETED")           // another account
	ev(similarTestEvt{fp: "fp-d", name: "checkout", ns: "", at: now.Add(-24 * time.Hour)}, "COMPLETED")                               // empty namespace vs "shop"
	ev(similarTestEvt{fp: "fp-e", name: "checkout", ns: "payments", at: now.Add(-24 * time.Hour)}, "COMPLETED")                       // another namespace
	ev(similarTestEvt{fp: "fp-cur", name: "checkout", ns: "shop", at: now.Add(-20 * time.Hour)}, "COMPLETED")                         // same fingerprint
	ev(similarTestEvt{fp: "fp-f", name: "checkout", ns: "shop", at: now.Add(-21 * time.Hour)}, "IN_PROGRESS")                         // investigation not completed
	ev(similarTestEvt{fp: "fp-g", name: "checkout", ns: "shop", at: now.Add(-22 * time.Hour)}, "")                                    // never investigated
	ev(similarTestEvt{fp: "fp-h", name: "checkout", ns: "shop", at: chainStart.Add(-90 * time.Minute)}, "COMPLETED")                  // within 2 h of the chain start
	ev(similarTestEvt{fp: "fp-i", name: "checkout", ns: "shop", at: chainStart.Add(-91 * 24 * time.Hour)}, "COMPLETED")               // older than 90 days
	ev(similarTestEvt{tenant: uuid.NewString(), fp: "fp-j", name: "checkout", ns: "shop", at: now.Add(-24 * time.Hour)}, "COMPLETED") // another tenant
	inChain := ev(similarTestEvt{fp: "fp-k", name: "checkout", ns: "shop", at: now.Add(-23 * time.Hour)}, "COMPLETED")
	_, err := db.Exec(`INSERT INTO event_duplicates (event_id, cloud_account_id, first_event_id, fingerprint) VALUES ($1,$3,$1,'fp-cur'), ($2,$3,$1,'fp-k')`, curID, inChain, acct)
	require.NoError(t, err)

	got, err := listSimilarCandidates(ctx, db, tenant, acct, curID, cur, chainStart, similarCandidateLimit)
	require.NoError(t, err)
	assert.Equal(t, []string{byName, byOwner}, candidateIDs(got), "same account, same workload, other fingerprint, investigated, in the window")
	assert.Equal(t, report, got[0].Report)

	// Fingerprint and investigation filters apply before the LIMIT: newer firings that are the same alert or were
	// never investigated cannot crowd out the two real candidates.
	for i := 0; i < 5; i++ {
		ev(similarTestEvt{fp: "fp-cur", name: "checkout", ns: "shop", at: now.Add(-3*time.Hour - time.Duration(i)*time.Minute)}, "COMPLETED")
		ev(similarTestEvt{fp: fmt.Sprint("fp-new-", i), name: "checkout", ns: "shop", at: now.Add(-4*time.Hour - time.Duration(i)*time.Minute)}, "")
	}
	got, err = listSimilarCandidates(ctx, db, tenant, acct, curID, cur, chainStart, 2)
	require.NoError(t, err)
	assert.Equal(t, []string{byName, byOwner}, candidateIDs(got))

	// An empty namespace matches only an empty namespace.
	noNs := similarEvent{Fingerprint: "fp-z", SubjectName: "checkout", StartsAt: chainStart}
	got, err = listSimilarCandidates(ctx, db, tenant, acct, uuid.NewString(), noNs, chainStart, similarCandidateLimit)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "checkout", got[0].Title)

	// No workload at all: no query, no candidates.
	got, err = listSimilarCandidates(ctx, db, tenant, acct, curID, similarEvent{Namespace: "shop"}, chainStart, similarCandidateLimit)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func candidateIDs(cs []similarCandidate) []string {
	out := make([]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, c.ID)
	}
	return out
}

func TestSimilarFixesPostgres(t *testing.T) {
	db := similarTestDB(t)
	ctx := context.Background()
	tenant, acct := uuid.NewString(), uuid.NewString()
	at := time.Now().UTC().Add(-48 * time.Hour)
	mk := func() string {
		return insertSimilarEvent(t, db, similarTestEvt{tenant: tenant, account: acct, fp: "f", at: at})
	}
	first, member, ticketOnly, labelled := mk(), mk(), mk(), mk()
	_, err := db.Exec(`INSERT INTO event_duplicates (event_id, cloud_account_id, first_event_id) VALUES ($1,$3,$1), ($2,$3,$1)`, first, member, acct)
	require.NoError(t, err)
	// The fix was recorded on the chain's first firing, not on the member itself.
	_, err = db.Exec(`INSERT INTO event_resolution (event_id, type, status, data) VALUES
		($1, 'CommandExecution', 'Success', '{"command":"kubectl rollout restart deploy/orders-consumer"}'),
		($1, 'CommandExecution', 'Failed', '{"command":"kubectl delete pod x"}'),
		($2, 'Ticket', 'Success', '{}')`, first, ticketOnly)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE events SET labels = '{"nb_resolved_by":{"verdict":"fixed","confirmed_by_name":"Ravi"}}' WHERE id = $1`, labelled)
	require.NoError(t, err)

	fixes, err := loadSimilarFixes(ctx, db, tenant, acct, []string{member, ticketOnly, labelled})
	require.NoError(t, err)
	assert.Equal(t, "Ran kubectl rollout restart deploy/orders-consumer", fixes[member], "a fix on any firing of the member's chain counts")
	assert.NotContains(t, fixes, ticketOnly, "a ticket is not a fix")
	assert.Equal(t, "Resolved by Ravi, verdict: fixed.", fixes[labelled])
}

func TestSimilarClaimPostgres(t *testing.T) {
	db := similarTestDB(t)
	ctx := context.Background()
	acct := uuid.NewString()
	eventID := insertSimilarEvent(t, db, similarTestEvt{tenant: uuid.NewString(), account: acct, fp: "f", at: time.Now().UTC()})
	inv1, inv2 := uuid.NewString(), uuid.NewString()

	// No row: claimed.
	row, claimed, err := claimSimilarIncidents(ctx, db, acct, eventID, inv1)
	require.NoError(t, err)
	require.True(t, claimed)
	assert.Equal(t, similarStatusRunning, row.Status)
	assert.Equal(t, inv1, row.AnalysisId)
	first := row.StartedAt

	// A live run: returned, not claimed again.
	row, claimed, err = claimSimilarIncidents(ctx, db, acct, eventID, inv1)
	require.NoError(t, err)
	assert.False(t, claimed)
	assert.True(t, first.Equal(row.StartedAt))

	// The run finishes.
	ok, err := finishSimilarIncidents(ctx, db, eventID, first, &similarResult{Verdict: similarVerdictNone, Matches: []similarMatch{}}, "")
	require.NoError(t, err)
	require.True(t, ok)

	// Fresh and done for the same investigation: returned as is, nothing is recomputed.
	row, claimed, err = claimSimilarIncidents(ctx, db, acct, eventID, inv1)
	require.NoError(t, err)
	assert.False(t, claimed)
	assert.Equal(t, similarStatusDone, row.Status)
	require.NotNil(t, row.ComputedAt)
	assert.JSONEq(t, `{"verdict":"none","sources":{"events":"","rca_pages":""},"matches":[]}`, string(row.Result))
	computed := *row.ComputedAt

	// The investigation was regenerated: claimed, and the previous result and computed_at are kept.
	row, claimed, err = claimSimilarIncidents(ctx, db, acct, eventID, inv2)
	require.NoError(t, err)
	assert.True(t, claimed)
	assert.Equal(t, inv2, row.AnalysisId)
	assert.NotEmpty(t, row.Result)
	assert.True(t, computed.Equal(*row.ComputedAt))
	mine := row.StartedAt

	// The run is abandoned (a deploy killed it); a takeover claims it with a new started_at.
	_, err = db.Exec(`UPDATE event_similar_incidents SET started_at = now() - interval '6 minutes' WHERE event_id = $1`, eventID)
	require.NoError(t, err)
	stale, err := getSimilarIncidentsRow(ctx, db, acct, eventID)
	require.NoError(t, err)
	assert.True(t, stale.Abandoned)
	var abandonedAt time.Time
	require.NoError(t, db.Get(&abandonedAt, `SELECT started_at FROM event_similar_incidents WHERE event_id = $1`, eventID))
	row, claimed, err = claimSimilarIncidents(ctx, db, acct, eventID, inv2)
	require.NoError(t, err)
	require.True(t, claimed)
	takeover := row.StartedAt
	assert.False(t, takeover.Equal(abandonedAt))

	// The abandoned run's late write is dropped: zero rows affected, the row is untouched.
	ok, err = finishSimilarIncidents(ctx, db, eventID, abandonedAt, &similarResult{Verdict: similarVerdictMatched}, "")
	require.NoError(t, err)
	assert.False(t, ok)
	ok, err = finishSimilarIncidents(ctx, db, eventID, mine, nil, "late failure")
	require.NoError(t, err)
	assert.False(t, ok)
	row, err = getSimilarIncidentsRow(ctx, db, acct, eventID)
	require.NoError(t, err)
	assert.Equal(t, similarStatusRunning, row.Status)
	assert.True(t, takeover.Equal(row.StartedAt))

	// The takeover fails: failed, with the previous result and computed_at kept.
	ok, err = finishSimilarIncidents(ctx, db, eventID, takeover, nil, "similar incidents judge: timeout")
	require.NoError(t, err)
	require.True(t, ok)
	row, err = getSimilarIncidentsRow(ctx, db, acct, eventID)
	require.NoError(t, err)
	assert.Equal(t, similarStatusFailed, row.Status)
	assert.Equal(t, "similar incidents judge: timeout", row.StatusReason)
	assert.NotEmpty(t, row.Result)
	assert.True(t, computed.Equal(*row.ComputedAt))

	// Failed: claimed again (Retry).
	_, claimed, err = claimSimilarIncidents(ctx, db, acct, eventID, inv2)
	require.NoError(t, err)
	assert.True(t, claimed)

	// Done but older than 7 days: claimed.
	_, err = db.Exec(`UPDATE event_similar_incidents SET status = 'done', computed_at = now() - interval '8 days' WHERE event_id = $1`, eventID)
	require.NoError(t, err)
	row, claimed, err = claimSimilarIncidents(ctx, db, acct, eventID, inv2)
	require.NoError(t, err)
	assert.True(t, claimed)
	assert.Equal(t, similarStatusRunning, row.Status)

	// Another account's id never reads the row.
	row, err = getSimilarIncidentsRow(ctx, db, uuid.NewString(), eventID)
	require.NoError(t, err)
	assert.Nil(t, row)

	// Event retention removes the row through the cascade.
	_, err = db.Exec(`DELETE FROM events WHERE id = $1`, eventID)
	require.NoError(t, err)
	row, err = getSimilarIncidentsRow(ctx, db, acct, eventID)
	require.NoError(t, err)
	assert.Nil(t, row)
}

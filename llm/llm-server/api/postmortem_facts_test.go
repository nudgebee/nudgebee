package api

import (
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/jmoiron/sqlx"
	"github.com/stretchr/testify/require"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
)

// The label as a person's resolve writes it: a JSON string inside the labels object.
const resolvedByLabel = `{"cause_key":{"how":"connection leak","what":"deploy catalog","against":"refresh interval=60s"},` +
	`"confirmed_at":"2026-10-26T19:46:25Z","confirmed_by":"00000000-0000-0000-0000-000000000001","confirmed_by_name":"Jane Doe",` +
	`"run_id":"00000000-0000-0000-0000-000000000002","verdict":"fixed"}`

func TestResolvedByLineStatesWhoWhenVerdictAndCause(t *testing.T) {
	line := resolvedByLine(sql.NullString{String: resolvedByLabel, Valid: true})

	require.Equal(t, "Resolved by Jane Doe at 2026-10-26T19:46:25Z, verdict: fixed, "+
		"confirmed cause: deploy catalog / connection leak / refresh interval=60s.", line)
}

func TestResolvedByLineSaysNothingWithoutALabel(t *testing.T) {
	require.Empty(t, resolvedByLine(sql.NullString{}))
	require.Empty(t, resolvedByLine(sql.NullString{String: "not json", Valid: true}))
}

func TestResolutionSectionSaysWhenNoOneResolved(t *testing.T) {
	out := postmortemResolutionSection(&alertRun{Firings: 3})

	require.Contains(t, out, "No person recorded a resolve")
}

// A run that came back after this one is the sign the fix did not hold.
func TestOtherRunsSectionMarksARunAfterThisOne(t *testing.T) {
	t0 := time.Date(2026, 10, 26, 19, 14, 0, 0, time.UTC)
	current := &alertRun{FirstAt: t0, LastAt: t0, Firings: 1, Current: true}
	others := []alertRun{
		{FirstAt: t0.Add(63 * time.Minute), LastAt: t0.Add(63 * time.Minute), Firings: 1, LastStatus: sql.NullString{String: "OPEN", Valid: true}},
		{FirstAt: t0.Add(-4 * 24 * time.Hour), LastAt: t0.Add(-4*24*time.Hour + 14*time.Hour), Firings: 4,
			ResolvedBy: sql.NullString{String: resolvedByLabel, Valid: true}},
	}

	out := otherRunsSection(current, others)

	lines := strings.Split(out, "\n")
	require.Len(t, lines, 3)
	require.Contains(t, lines[1], "after this run")
	require.Contains(t, lines[1], "triage status OPEN, no resolve verdict recorded")
	require.NotContains(t, lines[2], "after this run")
	require.Contains(t, lines[2], "4 firing(s)")
	require.Contains(t, lines[2], "verdict: fixed")
}

func TestOtherRunsSectionSaysWhenThereAreNone(t *testing.T) {
	require.Contains(t, otherRunsSection(nil, nil), "None recorded.")
}

// How it started and how it ended both matter, so the cap keeps the oldest and the newest rows.
func TestTimelineSectionKeepsTheStartAndTheEnd(t *testing.T) {
	t0 := time.Date(2026, 10, 26, 0, 0, 0, 0, time.UTC)
	entries := make([]timelineEntry, 40)
	for i := range entries {
		entries[i] = timelineEntry{Timestamp: t0.Add(time.Duration(i) * time.Minute), Action: "related_resource_event", Summary: fmt.Sprintf("row %d", i)}
	}

	out := postmortemTimelineSection(entries)

	require.True(t, strings.HasPrefix(out, timelineHeading))
	require.Contains(t, out, "row 0")
	require.Contains(t, out, "row 4")
	require.NotContains(t, out, "row 5\n")
	require.Contains(t, out, "[15 entries omitted]")
	require.Contains(t, out, "row 39")
	require.Contains(t, out, "related resource event")
}

func TestTimelineSectionIsEmptyWithoutEntries(t *testing.T) {
	require.Empty(t, postmortemTimelineSection(nil))
}

// The timeline is the elastic section; the fix attempts are what the report is read for.
func TestPostmortemWithinBudgetTrimsTheTimelineFirst(t *testing.T) {
	attempts := "## Fix attempts recorded in NudgeBee (newest first)\n- 2026-10-26T19:28:45Z on this incident: ran kubectl set env ... -> success"
	var rows []string
	for i := 0; i < 25; i++ {
		rows = append(rows, "- 2026-10-26T19:14:43Z fired: "+strings.Repeat("x", 300))
	}
	sections := []string{"## Incident\nAlert: DBPoolFilling", timelineHeading + "\n" + strings.Join(rows, "\n"), attempts}

	out := postmortemWithinBudget(sections)

	require.LessOrEqual(t, len(out), postmortemFactsBudget)
	require.Contains(t, out, attempts)
	require.Contains(t, out, "[timeline trimmed]")
	require.NotContains(t, out, "[facts truncated]")
}

func TestPostmortemWithinBudgetLeavesASmallBlockAlone(t *testing.T) {
	sections := []string{"## Incident\nAlert: DBPoolFilling", timelineHeading + "\n- 2026-10-26T19:14:43Z fired: pool filling"}

	require.Equal(t, strings.Join(sections, "\n\n"), postmortemWithinBudget(sections))
}

// Fingerprints are shared across accounts, so both the duplicate rows and the events are held to it.
func TestLoadAlertRunsIsScopedToTheAccount(t *testing.T) {
	db, mock, err := sqlmock.New(sqlmock.QueryMatcherOption(sqlmock.QueryMatcherRegexp))
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	dbms := &common.DatabaseManager{Db: sqlx.NewDb(db, "sqlmock")}
	now := time.Date(2026, 10, 27, 0, 0, 0, 0, time.UTC)

	mock.ExpectQuery(`d\.cloud_account_id = \$2.+JOIN events m ON m\.id = d\.event_id AND m\.cloud_account_id = \$2`).
		WithArgs("event-1", "account-1", now.Add(-otherRunsLookback), maxOtherRuns+1).
		WillReturnRows(sqlmock.NewRows([]string{"chain", "is_current", "first_at", "last_at", "ended_at", "firings", "last_status", "resolved_by"}).
			AddRow("event-1", true, now.Add(-time.Hour), now.Add(-time.Hour), nil, 1, "RESOLVED", resolvedByLabel))

	runs := loadAlertRuns(nil, dbms, "account-1", "event-1", now)

	require.Len(t, runs, 1)
	require.True(t, runs[0].Current)
	require.Contains(t, resolvedByLine(runs[0].ResolvedBy), "verdict: fixed")
	require.NoError(t, mock.ExpectationsWereMet())
}

// Durations are stated, not left to the model: it got arithmetic on timestamps wrong before.
func TestKeyTimesStateEachMilestoneFromTheFirstFiring(t *testing.T) {
	t0 := time.Date(2026, 10, 26, 19, 14, 43, 0, time.UTC)
	run := &alertRun{Firings: 1, FirstAt: t0, LastAt: t0, EndedAt: sql.NullTime{Time: t0.Add(20 * time.Minute), Valid: true},
		ResolvedBy: sql.NullString{String: resolvedByLabel, Valid: true}}
	attempts := []attempt{
		{Kind: "CommandExecution", Status: "Failed", SameEvent: true, At: t0.Add(5 * time.Minute)},
		{Kind: "CommandExecution", Status: "Success", SameEvent: true, At: t0.Add(14 * time.Minute), Data: []byte(`{"exit_code_reported":true}`)},
		{Kind: "PullRequest", Lifecycle: "merged", SameEvent: false, At: t0.Add(-48 * time.Hour)},
	}

	out := keyTimesSection(&eventFacts{StartsAt: t0}, run, attempts, nil)

	require.Contains(t, out, "First firing: 2026-10-26T19:14:43Z.")
	require.Contains(t, out, "First change that ran successfully on this incident: 2026-10-26T19:28:43Z (14m after the first firing).",
		"the failed run and the earlier firing's pull request do not count")
	require.Contains(t, out, "The source recorded the end: 2026-10-26T19:34:43Z (20m after the first firing).")
	require.Contains(t, out, "A person resolved it in NudgeBee: 2026-10-26T19:46:25Z (31m after the first firing).")
}

func TestKeyTimesSayWhatDidNotHappen(t *testing.T) {
	t0 := time.Date(2026, 10, 15, 11, 17, 6, 0, time.UTC)

	out := keyTimesSection(&eventFacts{StartsAt: t0}, nil, []attempt{{Kind: "CommandExecution", Status: "Failed", SameEvent: true, At: t0.Add(time.Hour)}}, nil)

	require.Contains(t, out, "No change ran successfully on this incident in NudgeBee.")
	require.Contains(t, out, "The source has recorded no end.")
	require.NotContains(t, out, "resolved it")
}

func TestIncidentSectionStatesDetectionAndSeverity(t *testing.T) {
	t0 := time.Date(2026, 10, 26, 19, 14, 43, 0, time.UTC)
	ev := &eventFacts{AggregationKey: "DBConnectionPoolFillingUp", SubjectType: "deployment", SubjectName: "catalog", SubjectNS: "shop", StartsAt: t0}

	out := postmortemIncidentSection(ev, &alertRun{Firings: 1, FirstAt: t0, LastAt: t0},
		eventStatus{Status: "CLOSED", NbStatus: "RESOLVED", Source: "prometheus", Severity: "HIGH", TriagePriority: "P3"})

	require.Contains(t, out, "Detected by: the prometheus alert, first firing at 2026-10-26T19:14:43Z.")
	require.Contains(t, out, "Severity at the source: HIGH. NudgeBee triage priority: P3.")
}

// A fix made by running an automation is a fix: without it the report said "No fix recorded".
func TestKeyTimesCountASuccessfulAutomationRun(t *testing.T) {
	t0 := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	fixes := []otherFixRun{
		{Kind: "WorkflowExecution", Status: "Success", SameEvent: false, At: t0.Add(-time.Hour)},
		{Kind: "WorkflowExecution", Status: "Success", SameEvent: true, At: t0.Add(7 * time.Minute)},
	}

	out := keyTimesSection(&eventFacts{StartsAt: t0}, nil, nil, fixes)

	require.Contains(t, out, "First change that ran successfully on this incident: 2026-10-26T10:07:00Z (7m after the first firing).")
}

func TestAttemptsSectionListsAutomationRunsAndCardChangesWithCommands(t *testing.T) {
	t0 := time.Date(2026, 10, 26, 10, 0, 0, 0, time.UTC)
	attempts := []attempt{{Kind: "CommandExecution", Ref: "kubectl rollout restart deployment api -n shop", Status: "Success", SameEvent: true,
		At: t0.Add(2 * time.Minute), Data: []byte(`{"exit_code_reported":true}`)}}
	fixes := []otherFixRun{
		{Kind: "WorkflowExecution", Status: "Success", Name: "Restart and verify", SameEvent: true, At: t0.Add(5 * time.Minute)},
		{Kind: "DeploymentChange", Status: "Failed", Name: "MemoryAllocationCard", Message: "rightsizing_resource: dry-run apply failed\n@@ diff", SameEvent: false, At: t0.Add(-time.Hour)},
	}

	lines := strings.Split(postmortemAttemptsSection(attempts, fixes), "\n")

	require.Len(t, lines, 4)
	require.Contains(t, lines[1], `on this incident: ran the automation "Restart and verify" -> success`, "newest first")
	require.Contains(t, lines[2], "kubectl rollout restart")
	require.Contains(t, lines[3], `on an earlier firing of this alert: applied a resource change from the MemoryAllocationCard card -> failed ("rightsizing_resource: dry-run apply failed")`)
}

func TestAttemptsSectionSaysNoneWhenNothingWasTried(t *testing.T) {
	require.Contains(t, postmortemAttemptsSection(nil, nil), "None.")
}

// A postmortem is copied and downloaded, so a step citation has to work off the page, and its .md stays readable:
// each step is linked once, by reference, however often it is cited.
func TestReferenceStepCitationsLinkEachStepOnceByItsEvidenceKey(t *testing.T) {
	swap(t, &config.Config.BaseUrl, "https://app.example.com/")
	report := "Redis refused connections [Logs - E1](#task-aa), [Shell Execute - E3](#task-bb) and [runbook](https://example.com/rb). " +
		"The lock timed out [Logs - E1](#task-aa)."

	out, steps := referenceStepCitations(report, "e1", "a1")

	require.Equal(t, "Redis refused connections [E1], [E3] and [runbook](https://example.com/rb). The lock timed out [E1].", out)
	page := "https://app.example.com/investigate?id=e1&accountId=a1"
	require.Equal(t, []citedStep{{Key: "E1", Name: "Logs", URL: page + "#task-aa"}, {Key: "E3", Name: "Shell Execute", URL: page + "#task-bb"}}, steps)
	require.Equal(t, out+"\n\n[E1]: "+page+"#task-aa\n[E3]: "+page+"#task-bb\n", withLinkDefinitions(out, steps))
}

// A label without an E<n>, or one two steps share, still gets its own key; the list follows the evidence order.
func TestReferenceStepCitationsKeyStepsTheLabelDoesNotNumber(t *testing.T) {
	swap(t, &config.Config.BaseUrl, "https://app.example.com")

	out, steps := referenceStepCitations("[Logs](#task-aa) [Logs - E10](#task-bb) [Metrics - E10](#task-cc) [Logs - E2](#task-dd)", "e1", "a1")

	require.Equal(t, "[S1] [E10] [S3] [E2]", out)
	keys := []string{}
	for _, s := range steps {
		keys = append(keys, s.Key)
	}
	require.Equal(t, []string{"E2", "E10", "S1", "S3"}, keys, "listed in evidence order")
}

func TestReferenceStepCitationsLeaveTheReportAloneWithoutTheAppAddress(t *testing.T) {
	swap(t, &config.Config.BaseUrl, "")
	report := "[Logs - E1](#task-0df92736)"

	out, steps := referenceStepCitations(report, "e1", "a1")

	require.Equal(t, report, out)
	require.Empty(t, steps)
	require.Equal(t, report, withLinkDefinitions(report, steps))
}

func TestSupportingInfoLinksTheIncidentItsFixPullRequestsAndOtherRuns(t *testing.T) {
	swap(t, &config.Config.BaseUrl, "https://app.example.com")
	t0 := time.Date(2026, 10, 26, 19, 14, 0, 0, time.UTC)
	pr := "https://github.com/acme/infra/pull/7"
	attempts := []attempt{
		{Kind: "PullRequest", Ref: pr, Lifecycle: "merged", SameEvent: true},
		{Kind: "PullRequest", Ref: pr, Lifecycle: "merged"},
		{Kind: "CommandExecution", Ref: "kubectl rollout restart deploy/api"},
	}
	runs := []alertRun{
		{Chain: "e1", Current: true, FirstAt: t0, LastAt: t0, Firings: 2},
		{Chain: "e0", FirstAt: t0.Add(-48 * time.Hour), LastAt: t0.Add(-47 * time.Hour), Firings: 3},
	}

	steps := []citedStep{{Key: "E1", Name: "Logs"}, {Key: "S2"}}

	out := renderSupportingInfo("e1", "a1", steps, attempts, runs)

	require.Equal(t, strings.Join([]string{
		"- [Incident page](https://app.example.com/investigate?id=e1&accountId=a1): the investigation and its evidence",
		"- Investigation steps cited above: [E1] Logs · [S2]",
		"- [Fix pull request](" + pr + "): merged, made for this incident",
		"- [Other run of this alert](https://app.example.com/investigate?id=e0&accountId=a1): 2026-10-24 19:14 to 2026-10-24 20:14 UTC, 3 firing(s)",
	}, "\n"), out)
}

func TestSupportingInfoKeepsPullRequestsWithoutTheAppAddress(t *testing.T) {
	swap(t, &config.Config.BaseUrl, "")

	out := renderSupportingInfo("e1", "a1", nil, []attempt{{Kind: "PullRequest", Ref: "https://github.com/acme/infra/pull/7"}}, []alertRun{{Chain: "e0", Firings: 1}})

	require.Equal(t, "- [Fix pull request](https://github.com/acme/infra/pull/7): state not recorded, made for an earlier firing of this alert", out)
}

func TestWithSupportingInfoAppendsTheSection(t *testing.T) {
	out := withSupportingInfo("# Postmortem\n\n## Timeline\n- 09:21 fired\n", "- [Incident page](https://x.example.com)")

	require.Equal(t, "# Postmortem\n\n## Timeline\n- 09:21 fired\n\n## Supporting Information\n- [Incident page](https://x.example.com)\n", out)
	require.Equal(t, "# Postmortem", withSupportingInfo("# Postmortem", ""))
}

// An account's own format may carry the section; the links go under its heading instead of a second one.
func TestWithSupportingInfoFillsTheFormatsOwnSection(t *testing.T) {
	out := withSupportingInfo("# Postmortem\n\n### Supporting information\n- Dashboard: not recorded\n", "- [Incident page](https://x.example.com)")

	require.Equal(t, "# Postmortem\n\n### Supporting information\n- [Incident page](https://x.example.com)\n\n- Dashboard: not recorded\n", out)
}

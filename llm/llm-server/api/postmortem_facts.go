package api

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"nudgebee/llm/common"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
	"nudgebee/llm/tools"
)

// The postmortem (#42462) states when the incident fired and ended, what was done and by whom, and how
// this alert's other runs ended. Those are rows we store, so they are given as facts rather than left
// to the model to recall. Facts only: unlike buildRemediationFacts, no guidance for a planner rides
// along, and no attempt is filtered out - a postmortem records a wrong-namespace run too.

const (
	postmortemFactsBudget = 6000
	// maxTimelineEntries keeps the oldest few rows (how it started) and the newest (how it ended).
	maxTimelineEntries  = 25
	timelineHeadEntries = 5
	maxPostmortemTries  = 10
	// maxOtherRuns bounds the alert's other runs; a flapping alert has hundreds.
	maxOtherRuns      = 5
	otherRunsLookback = 90 * 24 * time.Hour
)

// timelineHeading names the section trimmed first when the block is over budget.
const timelineHeading = "## Timeline (from the event's timeline)"

// alertRun is one run of firings of an alert in an account: an occurrence chain (event_duplicates).
type alertRun struct {
	Chain      string         `db:"chain"`
	Current    bool           `db:"is_current"`
	FirstAt    time.Time      `db:"first_at"`
	LastAt     time.Time      `db:"last_at"`
	EndedAt    sql.NullTime   `db:"ended_at"`
	Firings    int            `db:"firings"`
	LastStatus sql.NullString `db:"last_status"`
	// ResolvedBy is the nb_resolved_by label of any firing in the run: the resolve labels the event it
	// was made on, which is not always the run's first.
	ResolvedBy sql.NullString `db:"resolved_by"`
}

// resolvedBy is the nb_resolved_by label a person's resolve writes (triage/remediation_verdict.go).
type resolvedBy struct {
	Verdict         string    `json:"verdict"`
	ConfirmedByName string    `json:"confirmed_by_name"`
	ConfirmedAt     time.Time `json:"confirmed_at"`
	CauseKey        struct {
		What    string `json:"what"`
		How     string `json:"how"`
		Against string `json:"against"`
	} `json:"cause_key"`
}

// buildPostmortemFacts renders the incident's stored facts as markdown sections. investigationEventId is
// the event the investigation was written for; when it is another firing, the facts say so. Best-effort:
// a failed lookup drops its section, never the report.
func buildPostmortemFacts(ctx *security.RequestContext, accountId, eventId, investigationEventId string) string {
	if strings.TrimSpace(eventId) == "" || strings.TrimSpace(accountId) == "" {
		return ""
	}
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return ""
	}
	ev := loadEventFacts(ctx, dbms, accountId, eventId)
	if ev == nil {
		return ""
	}

	now := time.Now().UTC()
	runs := loadAlertRuns(ctx, dbms, accountId, eventId, now)
	var current *alertRun
	var others []alertRun
	for i := range runs {
		if runs[i].Current {
			current = &runs[i]
		} else {
			others = append(others, runs[i])
		}
	}

	attempts := loadAttempts(ctx, dbms, accountId, eventId, now, maxPostmortemTries)
	otherFixes := loadOtherFixRuns(ctx, dbms, accountId, eventId, now)
	sections := []string{
		postmortemIncidentSection(ev, current, loadEventStatus(ctx, dbms, accountId, eventId)),
		keyTimesSection(ev, current, attempts, otherFixes),
		postmortemResolutionSection(current),
		postmortemAttemptsSection(attempts, otherFixes),
		investigationSourceSection(ctx, dbms, accountId, eventId, investigationEventId),
		postmortemTimelineSection(loadEventTimeline(ctx, accountId, eventId)),
		otherRunsSection(current, others),
	}
	return postmortemWithinBudget(nonEmpty(sections))
}

// loadAlertRuns reads the run this event belongs to and up to maxOtherRuns other runs of the same alert
// in the account that began within otherRunsLookback, newest first. Fingerprints are shared across accounts, so every row is held to it.
func loadAlertRuns(ctx *security.RequestContext, dbms *common.DatabaseManager, accountId, eventId string, now time.Time) []alertRun {
	var runs []alertRun
	err := dbms.Db.Select(&runs, `
		WITH cur AS (
			SELECT e.fingerprint,
			       COALESCE((SELECT d.first_event_id FROM event_duplicates d
			                  WHERE d.event_id = e.id AND d.cloud_account_id = e.cloud_account_id LIMIT 1), e.id) AS chain
			  FROM events e WHERE e.id = $1 AND e.cloud_account_id = $2
		)
		SELECT d.first_event_id::text AS chain, bool_or(d.first_event_id = cur.chain) AS is_current,
		       COALESCE(MIN(m.starts_at), MIN(d.created_at)) AS first_at, COALESCE(MAX(m.starts_at), MAX(d.created_at)) AS last_at, MAX(m.ends_at) AS ended_at,
		       count(*) AS firings,
		       (array_agg(m.nb_status ORDER BY m.starts_at DESC))[1] AS last_status,
		       (array_agg(m.labels->>'nb_resolved_by' ORDER BY m.starts_at DESC)
		          FILTER (WHERE jsonb_typeof(m.labels) = 'object' AND m.labels ? 'nb_resolved_by'))[1] AS resolved_by
		  FROM cur
		  JOIN event_duplicates d ON d.fingerprint = cur.fingerprint AND d.cloud_account_id = $2
		  JOIN events m ON m.id = d.event_id AND m.cloud_account_id = $2
		 WHERE d.first_event_id = cur.chain
		    -- A run counts when it began in the window, and then with all its firings.
		    OR d.first_event_id IN (SELECT s.first_event_id FROM event_duplicates s
		                             WHERE s.fingerprint = cur.fingerprint AND s.cloud_account_id = $2
		                               AND s.event_id = s.first_event_id AND s.created_at > $3)
		 GROUP BY d.first_event_id
		 ORDER BY is_current DESC, first_at DESC
		 LIMIT $4`, eventId, accountId, now.Add(-otherRunsLookback), maxOtherRuns+1)
	if err != nil {
		ctx.GetLogger().Warn("postmortem facts: alert runs lookup failed", "error", err)
		return nil
	}
	return runs
}

type eventStatus struct {
	Status         string `db:"status"`
	NbStatus       string `db:"nb_status"`
	Source         string `db:"source"`
	Severity       string `db:"severity"`
	TriagePriority string `db:"triage_priority"`
}

func loadEventStatus(ctx *security.RequestContext, dbms *common.DatabaseManager, accountId, eventId string) eventStatus {
	var st eventStatus
	if err := dbms.Db.Get(&st, `SELECT COALESCE(status,'') AS status, COALESCE(nb_status,'') AS nb_status,
		       COALESCE(source,'') AS source, COALESCE(priority,'') AS severity, COALESCE(computed_priority,'') AS triage_priority
		  FROM events WHERE id = $1 AND cloud_account_id = $2`, eventId, accountId); err != nil {
		ctx.GetLogger().Warn("postmortem facts: event status lookup failed", "error", err)
	}
	return st
}

func postmortemIncidentSection(ev *eventFacts, run *alertRun, st eventStatus) string {
	lines := []string{"## Incident"}
	if name := firstNonEmpty(ev.AggregationKey, ev.Title); name != "" {
		lines = append(lines, "Alert: "+name)
	}
	if ev.SubjectName != "" {
		subject := strings.TrimSpace(ev.SubjectType + " " + ev.SubjectName)
		if ev.SubjectNS != "" {
			subject += " in namespace " + ev.SubjectNS
		}
		lines = append(lines, "Subject: "+subject)
	}
	if run != nil && run.Firings > 0 {
		lines = append(lines, fmt.Sprintf("This run of firings: %d recorded, first %s, latest %s.", run.Firings, formatTime(run.FirstAt), formatTime(run.LastAt)))
	}
	if first := runStart(ev, run); !first.IsZero() {
		lines = append(lines, fmt.Sprintf("Detected by: the %s alert, first firing at %s.", firstNonEmpty(st.Source, "source's"), formatTime(first)))
	}
	if st.Severity != "" || st.TriagePriority != "" {
		lines = append(lines, fmt.Sprintf("Severity at the source: %s. NudgeBee triage priority: %s.", firstNonEmpty(st.Severity, "not recorded"), firstNonEmpty(st.TriagePriority, "not recorded")))
	}
	if st.Status != "" || st.NbStatus != "" {
		lines = append(lines, fmt.Sprintf("Stored status: %s (triage status %s).", firstNonEmpty(st.Status, "unknown"), firstNonEmpty(st.NbStatus, "unknown")))
	}
	return strings.Join(lines, "\n")
}

// runStart is the run's first firing, else the event's own start.
func runStart(ev *eventFacts, run *alertRun) time.Time {
	if run != nil && run.Firings > 0 {
		return run.FirstAt
	}
	return ev.StartsAt
}

// runEnd is the latest end the source recorded for the run's firings, else the event's own; zero when none.
func runEnd(ev *eventFacts, run *alertRun) time.Time {
	if run != nil && run.EndedAt.Valid {
		return run.EndedAt.Time
	}
	if ev.EndsAt.After(ev.StartsAt) {
		return ev.EndsAt
	}
	return time.Time{}
}

// keyTimesSection states the incident's milestones and their distance from the first firing, so the
// report copies durations instead of computing them. A change that ran successfully is not proof it
// mitigated anything; the section says which it is and leaves the judgement to the evidence.
func keyTimesSection(ev *eventFacts, run *alertRun, attempts []attempt, otherFixes []otherFixRun) string {
	first := runStart(ev, run)
	if first.IsZero() {
		return ""
	}
	since := func(t time.Time) string {
		return fmt.Sprintf("%s (%s after the first firing)", formatTime(t), humanDuration(t.Sub(first)))
	}
	lines := []string{"## Key times", "First firing: " + formatTime(first) + "."}
	if change := firstSuccessfulChange(attempts, otherFixes); !change.IsZero() {
		lines = append(lines, "First change that ran successfully on this incident: "+since(change)+".")
	} else {
		lines = append(lines, "No change ran successfully on this incident in NudgeBee.")
	}
	if end := runEnd(ev, run); !end.IsZero() {
		lines = append(lines, "The source recorded the end: "+since(end)+".")
	} else {
		lines = append(lines, "The source has recorded no end.")
	}
	if rb, ok := parseResolvedBy(runResolvedBy(run)); ok && !rb.ConfirmedAt.IsZero() {
		lines = append(lines, "A person resolved it in NudgeBee: "+since(rb.ConfirmedAt)+".")
	}
	return strings.Join(lines, "\n")
}

// firstSuccessfulChange is the earliest change on this incident that ran: a command that exited 0, a
// fix pull request that was merged, or an automation run or resource change that succeeded. Zero when
// there is none.
func firstSuccessfulChange(attempts []attempt, otherFixes []otherFixRun) time.Time {
	var first time.Time
	consider := func(at time.Time) {
		if first.IsZero() || at.Before(first) {
			first = at
		}
	}
	for _, a := range attempts {
		if a.SameEvent && (a.Kind == "PullRequest" && strings.EqualFold(a.Lifecycle, "merged") ||
			a.Kind == "CommandExecution" && verifiedSuccess(a.Status, readRunFacts(a.Data))) {
			consider(a.At)
		}
	}
	for _, f := range otherFixes {
		if f.SameEvent && f.Status == events.RunStatusSuccess {
			consider(f.At)
		}
	}
	return first
}

// otherFixRun is an automation run, or a resource change applied from an evidence card, made for this
// alert. The remediation planner reads only commands and pull requests; a postmortem needs every fix.
type otherFixRun struct {
	Kind string `db:"type"`
	// Status is how it ended: Success, Failed or InProgress.
	Status string `db:"status"`
	// Name is the automation's name, or the evidence card a change was applied from.
	Name      string    `db:"name"`
	Message   string    `db:"message"`
	At        time.Time `db:"created_at"`
	SameEvent bool      `db:"same_event"`
}

// loadOtherFixRuns reads the automation runs and evidence-card changes made for this alert in the account,
// here and on earlier firings, newest first. Nil when the lookup fails.
func loadOtherFixRuns(ctx *security.RequestContext, dbms *common.DatabaseManager, accountId, eventId string, now time.Time) []otherFixRun {
	var runs []otherFixRun
	err := dbms.Db.Select(&runs, `
		SELECT er.type, COALESCE(er.status,'') AS status,
		       COALESCE(CASE WHEN er.type = 'WorkflowExecution' THEN w.name ELSE er.data->'data'->>'card_id' END, '') AS name,
		       COALESCE(er.status_message,'') AS message, er.created_at, (er.event_id = e.id) AS same_event
		  FROM event_resolution er
		  JOIN events other ON other.id = er.event_id
		  JOIN events e ON e.id = $1 AND e.cloud_account_id = $2
		  -- An automation run's reference is "<workflow id>:<execution id>".
		  LEFT JOIN workflows w ON er.type = 'WorkflowExecution' AND w.id::text = split_part(er.type_reference_id, ':', 1) AND w.tenant_id = e.tenant
		 WHERE er.type IN ('WorkflowExecution', 'DeploymentChange')
		   AND other.cloud_account_id = $2 AND other.fingerprint = e.fingerprint AND er.created_at <= $3
		 ORDER BY er.created_at DESC LIMIT $4`, eventId, accountId, now, maxPostmortemTries)
	if err != nil {
		ctx.GetLogger().Warn("postmortem facts: automation run lookup failed", "error", err)
		return nil
	}
	return runs
}

func renderOtherFixRun(f otherFixRun) string {
	scope := "an earlier firing of this alert"
	if f.SameEvent {
		scope = "this incident"
	}
	what := "applied a resource change"
	if f.Name != "" {
		what += " from the " + f.Name + " card"
	}
	if f.Kind == "WorkflowExecution" {
		what = "ran an automation"
		if f.Name != "" {
			what = fmt.Sprintf("ran the automation %q", f.Name)
		}
	}
	outcome := strings.ToLower(firstNonEmpty(f.Status, "unknown"))
	if f.Status == events.RunStatusInProgress {
		outcome = "still running, no result yet"
	}
	line := fmt.Sprintf("- %s on %s: %s -> %s", formatTime(f.At), scope, what, outcome)
	if msg := errorLine(f.Message, func(string) bool { return true }); msg != "" {
		line += fmt.Sprintf(" (%q)", truncate(msg, 200))
	}
	return line
}

func runResolvedBy(run *alertRun) sql.NullString {
	if run == nil {
		return sql.NullString{}
	}
	return run.ResolvedBy
}

func postmortemResolutionSection(run *alertRun) string {
	if run == nil {
		return ""
	}
	if line := resolvedByLine(run.ResolvedBy); line != "" {
		return "## Resolution\n" + line
	}
	return "## Resolution\nNo person recorded a resolve with a verdict for this run in NudgeBee."
}

func parseResolvedBy(raw sql.NullString) (resolvedBy, bool) {
	var rb resolvedBy
	if !raw.Valid || strings.TrimSpace(raw.String) == "" || json.Unmarshal([]byte(raw.String), &rb) != nil {
		return rb, false
	}
	return rb, true
}

// resolvedByLine states a person's resolve: who, when, their verdict and the cause they confirmed.
func resolvedByLine(raw sql.NullString) string {
	rb, ok := parseResolvedBy(raw)
	if !ok {
		return ""
	}
	line := "Resolved by " + firstNonEmpty(rb.ConfirmedByName, "a user")
	if !rb.ConfirmedAt.IsZero() {
		line += " at " + formatTime(rb.ConfirmedAt)
	}
	if rb.Verdict != "" {
		line += ", verdict: " + rb.Verdict
	}
	cause := strings.TrimSpace(strings.Join(nonEmpty([]string{rb.CauseKey.What, rb.CauseKey.How, rb.CauseKey.Against}), " / "))
	if cause != "" {
		line += ", confirmed cause: " + cause
	}
	return line + "."
}

func postmortemAttemptsSection(attempts []attempt, otherFixes []otherFixRun) string {
	type entry struct {
		at   time.Time
		line string
	}
	entries := make([]entry, 0, len(attempts)+len(otherFixes))
	for _, a := range attempts {
		entries = append(entries, entry{a.At, renderAttempt(a)})
	}
	for _, f := range otherFixes {
		entries = append(entries, entry{f.At, renderOtherFixRun(f)})
	}
	if len(entries) == 0 {
		return "## Fix attempts recorded in NudgeBee\nNone."
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].at.After(entries[j].at) })
	if len(entries) > maxPostmortemTries {
		entries = entries[:maxPostmortemTries]
	}
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		lines = append(lines, e.line)
	}
	return "## Fix attempts recorded in NudgeBee (newest first)\n" + strings.Join(lines, "\n")
}

// investigationSourceSection says when the investigation was written for another firing: investigations
// are reused across a run's firings, so its cause is that firing's.
func investigationSourceSection(ctx *security.RequestContext, dbms *common.DatabaseManager, accountId, eventId, investigationEventId string) string {
	if investigationEventId == "" || investigationEventId == eventId {
		return ""
	}
	var startsAt sql.NullTime
	if err := dbms.Db.Get(&startsAt, `SELECT starts_at FROM events WHERE id = $1 AND cloud_account_id = $2`, investigationEventId, accountId); err != nil {
		ctx.GetLogger().Warn("postmortem facts: investigation event lookup failed", "error", err)
	}
	line := "## Investigation source\nThe investigation findings were written for another firing of this alert"
	if startsAt.Valid {
		line += " (fired " + formatTime(startsAt.Time) + ")"
	}
	return line + " and reused for this one."
}

type timelineEntry struct {
	Timestamp time.Time `json:"timestamp"`
	Action    string    `json:"action"`
	Summary   string    `json:"summary"`
}

// loadEventTimeline reads the event's timeline from api-server, which owns the rules for what a firing,
// a close and a status change are. Nil when it cannot be read.
func loadEventTimeline(ctx *security.RequestContext, accountId, eventId string) []timelineEntry {
	body, err := tools.TriageActionRequest(ctx, accountId, "event_get_timeline", map[string]any{"event_id": eventId})
	if err != nil {
		ctx.GetLogger().Warn("postmortem facts: timeline lookup failed", "error", err)
		return nil
	}
	var parsed struct {
		Timeline []timelineEntry `json:"timeline"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		ctx.GetLogger().Warn("postmortem facts: timeline unreadable", "error", err)
		return nil
	}
	return parsed.Timeline
}

func postmortemTimelineSection(entries []timelineEntry) string {
	if len(entries) == 0 {
		return ""
	}
	lines := make([]string, 0, len(entries))
	for _, e := range entries {
		lines = append(lines, fmt.Sprintf("- %s %s: %s", formatTime(e.Timestamp), strings.ReplaceAll(e.Action, "_", " "), truncate(e.Summary, 240)))
	}
	if len(lines) > maxTimelineEntries {
		tail := maxTimelineEntries - timelineHeadEntries
		omitted := len(lines) - maxTimelineEntries
		lines = append(append(lines[:timelineHeadEntries:timelineHeadEntries], fmt.Sprintf("- [%d entries omitted]", omitted)), lines[len(lines)-tail:]...)
	}
	return timelineHeading + "\n" + strings.Join(lines, "\n")
}

// otherRunsSection lists the alert's other runs in the account and how each ended, so the report can say
// whether it is a repeat and whether it came back after this one's fix.
func otherRunsSection(current *alertRun, others []alertRun) string {
	if len(others) == 0 {
		return "## Other runs of this alert in this account (last 90 days)\nNone recorded."
	}
	lines := make([]string, 0, len(others))
	for _, r := range others {
		line := fmt.Sprintf("- %s to %s: %d firing(s)", formatTime(r.FirstAt), formatTime(r.LastAt), r.Firings)
		if current != nil && r.FirstAt.After(current.LastAt) {
			line += ", after this run"
		}
		if resolved := resolvedByLine(r.ResolvedBy); resolved != "" {
			line += "; " + resolved
		} else {
			line += fmt.Sprintf("; ended with triage status %s, no resolve verdict recorded.", firstNonEmpty(r.LastStatus.String, "unknown"))
		}
		lines = append(lines, line)
	}
	return "## Other runs of this alert in this account (last 90 days, newest first)\n" + strings.Join(lines, "\n")
}

// postmortemWithinBudget fits the sections to postmortemFactsBudget by trimming the timeline's middle
// rows first: the fix attempts and the resolution are the short, load-bearing sections.
func postmortemWithinBudget(sections []string) string {
	out := strings.Join(sections, "\n\n")
	for i, section := range sections {
		if len(out) <= postmortemFactsBudget || !strings.HasPrefix(section, timelineHeading) {
			continue
		}
		rows := strings.Split(strings.TrimPrefix(section, timelineHeading+"\n"), "\n")
		for len(out) > postmortemFactsBudget && len(rows) > 2 {
			mid := len(rows) / 2
			rows = append(rows[:mid], rows[mid+1:]...)
			sections[i] = timelineHeading + "\n" + strings.Join(rows, "\n") + "\n- [timeline trimmed]"
			out = strings.Join(sections, "\n\n")
		}
	}
	if len(out) > postmortemFactsBudget {
		out = common.TruncateHead(out, postmortemFactsBudget) + "\n[facts truncated]"
	}
	return out
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339)
}

// stepCitation is a citation of an investigation step as the investigation writes it: [<tool> - E3](#task-<id>).
var stepCitation = regexp.MustCompile(`\[([^\[\]]*)\]\(#task-([A-Za-z0-9_-]+)\)`)

// evidenceKey splits a citation's label into what ran and the E<n> the investigation numbers its evidence by.
var evidenceKey = regexp.MustCompile(`^(.*?)\s*-\s*(E\d+)$`)

// citedStep is an investigation step the report cites: the key it is cited by, what ran, and the link that opens it.
type citedStep struct {
	Key, Name, URL string
}

// incidentPageUrl links to an event's page in its account, or "" when the app's address is not an absolute one.
// The account rides in the link: without it the page re-routes to add it and drops the #task- anchor.
func incidentPageUrl(eventId, accountId string) string {
	page := eventPageUrl(eventId)
	if page == "" || accountId == "" {
		return page
	}
	return page + "&accountId=" + url.QueryEscape(accountId)
}

// referenceStepCitations turns the report's step citations into reference links, [E3], each pointing at the
// incident's page, which opens the cited step. A postmortem is copied and downloaded: a bare #task- anchor leads
// nowhere off the page, and the same long link repeated inline buried the text of the .md file. Unchanged, with no
// steps, when the app's address is not an absolute one.
func referenceStepCitations(report, eventId, accountId string) (string, []citedStep) {
	page := incidentPageUrl(eventId, accountId)
	if page == "" {
		return report, nil
	}
	var steps []citedStep
	byTask := map[string]int{}
	used := map[string]bool{}
	out := stepCitation.ReplaceAllStringFunc(report, func(m string) string {
		sub := stepCitation.FindStringSubmatch(m)
		task := sub[2]
		i, ok := byTask[task]
		if !ok {
			name, key := strings.TrimSpace(sub[1]), ""
			if parts := evidenceKey.FindStringSubmatch(name); parts != nil {
				name, key = parts[1], parts[2]
			}
			for n := len(steps) + 1; key == "" || used[key]; n++ {
				key = fmt.Sprintf("S%d", n)
			}
			used[key] = true
			i = len(steps)
			byTask[task] = i
			steps = append(steps, citedStep{Key: key, Name: name, URL: page + "#task-" + task})
		}
		return "[" + steps[i].Key + "]"
	})
	// Listed in evidence order, E2 before E10, as the investigation numbers them; keys it did not number come last.
	sort.SliceStable(steps, func(i, j int) bool {
		ei, ni := citedStepOrder(steps[i].Key)
		ej, nj := citedStepOrder(steps[j].Key)
		if ei != ej {
			return ei
		}
		return ni < nj
	})
	return out, steps
}

// citedStepOrder says whether a key is the investigation's own E<n>, and its number.
func citedStepOrder(key string) (numbered bool, n int) {
	numbered = strings.HasPrefix(key, "E")
	n, _ = strconv.Atoi(key[1:])
	return numbered, n
}

// withLinkDefinitions ends the report with the links its reference citations point at.
func withLinkDefinitions(report string, steps []citedStep) string {
	if len(steps) == 0 {
		return report
	}
	defs := make([]string, 0, len(steps))
	for _, s := range steps {
		defs = append(defs, "["+s.Key+"]: "+s.URL)
	}
	return strings.TrimRight(report, "\n") + "\n\n" + strings.Join(defs, "\n") + "\n"
}

// postmortemSupportingInfo lists the report's supporting links, written in code so that they are real. "" when
// there is nothing to link.
func postmortemSupportingInfo(ctx *security.RequestContext, accountId, eventId string, steps []citedStep) string {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return ""
	}
	now := time.Now().UTC()
	return renderSupportingInfo(eventId, accountId, steps, loadAttempts(ctx, dbms, accountId, eventId, now, maxPostmortemTries), loadAlertRuns(ctx, dbms, accountId, eventId, now))
}

// renderSupportingInfo links the incident's page (its investigation and evidence), the investigation steps the
// report cites, the fix pull requests made for this alert, and the alert's other runs.
func renderSupportingInfo(eventId, accountId string, steps []citedStep, attempts []attempt, runs []alertRun) string {
	var lines []string
	if page := incidentPageUrl(eventId, accountId); page != "" {
		lines = append(lines, "- [Incident page]("+page+"): the investigation and its evidence")
	}
	if len(steps) > 0 {
		cited := make([]string, 0, len(steps))
		for _, s := range steps {
			cited = append(cited, strings.TrimSpace("["+s.Key+"] "+s.Name))
		}
		lines = append(lines, "- Investigation steps cited above: "+strings.Join(cited, " · "))
	}
	seen := map[string]bool{}
	for _, a := range attempts {
		if a.Kind != "PullRequest" || seen[a.Ref] || !strings.HasPrefix(a.Ref, "https://") && !strings.HasPrefix(a.Ref, "http://") {
			continue
		}
		seen[a.Ref] = true
		scope := "an earlier firing of this alert"
		if a.SameEvent {
			scope = "this incident"
		}
		lines = append(lines, fmt.Sprintf("- [Fix pull request](%s): %s, made for %s", a.Ref, firstNonEmpty(a.Lifecycle, "state not recorded"), scope))
	}
	for _, r := range runs {
		page := incidentPageUrl(r.Chain, accountId)
		if r.Current || page == "" {
			continue
		}
		lines = append(lines, fmt.Sprintf("- [Other run of this alert](%s): %s to %s UTC, %d firing(s)", page, r.FirstAt.UTC().Format("2006-01-02 15:04"), r.LastAt.UTC().Format("2006-01-02 15:04"), r.Firings))
	}
	return strings.Join(lines, "\n")
}

// supportingInfoHeading is an account format's own Supporting Information heading.
var supportingInfoHeading = regexp.MustCompile(`(?im)^#{1,6}[ \t]*supporting information[ \t]*$`)

// withSupportingInfo puts the links under the report's Supporting Information heading, or adds that section at the
// end when the format has none.
func withSupportingInfo(report, links string) string {
	if links == "" {
		return report
	}
	if loc := supportingInfoHeading.FindStringIndex(report); loc != nil {
		return report[:loc[1]] + "\n" + links + "\n" + report[loc[1]:]
	}
	return strings.TrimRight(report, "\n") + "\n\n## Supporting Information\n" + links + "\n"
}

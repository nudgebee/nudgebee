package triage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strings"
	"time"

	"nudgebee/services/internal/database/models"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

const (
	incidentMergeMaxCandidates = 15
	incidentMergeMaxMembers    = 10
	incidentMergeMaxReport     = 1500
	incidentMergePerRun        = 3

	incidentLoneMaxCandidates = 30
	incidentLoneScanLimit     = 200
	incidentLoneMaxReport     = 800
	incidentLoneWindow        = 6 * time.Hour
	incidentAttachPerRun      = 10

	incidentReasonMaxWords = 30

	// incidentClosedReach is how long a closed incident can still take a merge. The
	// report that connects two incidents often lands after both have gone quiet, and an
	// outage that pauses often comes back as a new incident: on real incidents, 8 of 11
	// that came back 6-12h after the close (both analysed) were the same problem.
	incidentClosedReach = 12 * time.Hour
)

// incidentNow is the clock the time windows read, so a replay can run on event time.
var incidentNow = time.Now

// incidentCandidate is another open incident, as one analysis run sees it.
type incidentCandidate struct {
	Ref       string              `db:"-"`
	ID        string              `db:"id"`
	Title     string              `db:"title"`
	Status    string              `db:"status"`
	Cause     string              `db:"cause"`
	Report    string              `db:"-"`
	StartedAt time.Time           `db:"started_at"`
	Members   []incidentMemberRow `db:"-"`
}

// incidentLoneAlert is a recent alert that no open incident holds.
type incidentLoneAlert struct {
	Ref         string
	Key         string
	AlertName   string
	Title       string
	Subject     string
	Report      string
	FirstSeen   time.Time
	LastStart   time.Time
	Firings     int
	WeekFirings int
	// PeakEventID is the alert's highest-scored firing in the window, the member's first
	// peak if it is attached.
	PeakEventID *string
	peakScore   *int
}

// incidentCandidates is what one run may merge with or attach.
type incidentCandidates struct {
	Incidents []incidentCandidate
	Lone      []incidentLoneAlert
}

func incidentRef(prefix, id string) string {
	sum := sha256.Sum256([]byte(id))
	return prefix + hex.EncodeToString(sum[:4])
}

// memberWorkload is the workload part of a member key, already free of pod suffixes.
func memberWorkload(key string) string {
	return key[strings.LastIndex(key, "|")+1:]
}

// loadIncidentCandidates lists the incidents and lone alerts one run may pick: open
// incidents, however long they have run, and those that closed recently. The list is
// capped. Incidents that hold one of this incident's alerts come first, because an outage
// that paused comes back with the same alerts and its earlier incident, closed and quiet,
// would otherwise sort last on a busy account and be cut; the rest are ordered by activity.
func loadIncidentCandidates(ctx context.Context, db sqlx.ExtContext, c incidentClaim, input []incidentInputMember) (incidentCandidates, error) {
	var out incidentCandidates
	if err := sqlx.SelectContext(ctx, db, &out.Incidents, `
		SELECT i.id, i.title, i.status, i.started_at, coalesce(i.analysis->>'cause', '') AS cause
		FROM incidents i
		WHERE i.cloud_account_id = $1 AND i.id <> $2 AND i.status <> 'merged'
		  AND (i.status <> 'closed' OR i.closed_at >= $4)
		ORDER BY EXISTS (SELECT 1 FROM incident_members m JOIN incident_members own ON own.member_key = m.member_key
		                 WHERE m.incident_id = i.id AND own.incident_id = $2) DESC,
		         (SELECT max(m.last_seen_at) FROM incident_members m WHERE m.incident_id = i.id) DESC NULLS LAST, i.id
		LIMIT $3`, c.AccountID, c.ID, incidentMergeMaxCandidates, incidentNow().UTC().Add(-incidentClosedReach)); err != nil {
		return out, fmt.Errorf("failed to load candidate incidents: %w", err)
	}
	if err := loadCandidateDetail(ctx, db, c.AccountID, out.Incidents); err != nil {
		return out, err
	}
	lone, err := loadLoneAlerts(ctx, db, c, input)
	if err != nil {
		return out, err
	}
	out.Lone = lone
	return out, nil
}

func loadCandidateDetail(ctx context.Context, db sqlx.ExtContext, account string, cands []incidentCandidate) error {
	if len(cands) == 0 {
		return nil
	}
	ids := make([]string, len(cands))
	byID := make(map[string]*incidentCandidate, len(cands))
	since := cands[0].StartedAt
	for i := range cands {
		ids[i], byID[cands[i].ID] = cands[i].ID, &cands[i]
		cands[i].Ref = incidentRef("I", cands[i].ID)
		if cands[i].StartedAt.Before(since) {
			since = cands[i].StartedAt
		}
	}
	var members []struct {
		incidentMemberRow
		IncidentID string `db:"incident_id"`
	}
	if err := sqlx.SelectContext(ctx, db, &members, `
		SELECT incident_id, member_key, coalesce(alert_name, '') AS alert_name, coalesce(subject, '') AS subject, is_chronic
		FROM incident_members WHERE incident_id = ANY($1::uuid[]) ORDER BY first_seen_at, member_key`, pq.Array(ids)); err != nil {
		return fmt.Errorf("failed to load candidate members: %w", err)
	}
	names := make([]string, 0, len(members))
	for _, m := range members {
		byID[m.IncidentID].Members = append(byID[m.IncidentID].Members, m.incidentMemberRow)
		names = append(names, m.AlertName)
	}
	best, err := loadBestReports(ctx, db, account, since, names)
	if err != nil {
		return err
	}
	for i := range cands {
		if cands[i].Cause != "" {
			continue
		}
		var newest *incidentReportRow
		for _, m := range cands[i].Members {
			if r, ok := best[m.Key]; ok && !r.WrittenAt.Before(cands[i].StartedAt) && (newest == nil || r.WrittenAt.After(newest.WrittenAt)) {
				report := r
				newest = &report
			}
		}
		if newest != nil {
			cands[i].Report = cutIncidentReport(newest.Summary, incidentMergeMaxReport)
		}
	}
	return nil
}

// loadLoneAlerts finds recent alerts outside every open incident. Chronic alerts stay
// out, by the same weekly count grouping uses: an alert that fires all the time would
// keep any incident it joined from going quiet.
func loadLoneAlerts(ctx context.Context, db sqlx.ExtContext, c incidentClaim, input []incidentInputMember) ([]incidentLoneAlert, error) {
	var rows []struct {
		Alert       string    `db:"aggregation_key"`
		Title       *string   `db:"title"`
		Name        *string   `db:"subject_name"`
		Namespace   *string   `db:"subject_namespace"`
		Owner       *string   `db:"subject_owner"`
		FirstSeen   time.Time `db:"first_seen"`
		LastStart   time.Time `db:"last_start"`
		Firings     int       `db:"firings"`
		WeekFirings int       `db:"week_firings"`
		PeakEventID *string   `db:"peak_event_id"`
		PeakScore   *int      `db:"peak_score"`
	}
	now := incidentNow().UTC()
	// The window hangs off the incident's last activity, not this run: a report can land
	// hours after the outage, and the run must still see what fired beside it.
	var lastSeen *time.Time
	if err := sqlx.GetContext(ctx, db, &lastSeen, `SELECT max(last_seen_at) FROM incident_members WHERE incident_id = $1`, c.ID); err != nil {
		return nil, fmt.Errorf("failed to read the incident's last activity: %w", err)
	}
	from := now.Add(-incidentLoneWindow)
	if lastSeen != nil && lastSeen.Before(now) {
		from = lastSeen.Add(-incidentLoneWindow)
	}
	if err := sqlx.SelectContext(ctx, db, &rows, `
		WITH recent AS (
			SELECT lower(coalesce(btrim(subject_namespace), '')) AS ns,
			       lower(coalesce(nullif(btrim(subject_owner), ''), btrim(subject_name))) AS subj,
			       aggregation_key,
			       max(title) AS title, max(subject_name) AS subject_name, max(subject_namespace) AS subject_namespace, max(subject_owner) AS subject_owner,
			       min(starts_at) AS first_seen, max(starts_at) AS last_start,
			       count(DISTINCT (fingerprint, starts_at)) AS firings,
			       (array_agg(id ORDER BY computed_score DESC NULLS LAST, starts_at DESC))[1] AS peak_event_id,
			       max(computed_score) AS peak_score
			FROM events
			WHERE tenant = $1 AND cloud_account_id = $2
			  AND starts_at >= $3 AND starts_at <= $4
			  AND aggregation_key IS NOT NULL
			  AND lower(coalesce(finding_type, '')) NOT IN ('slo', 'anomaly', 'configuration_change')
			GROUP BY 1, 2, 3
			ORDER BY last_start DESC
			LIMIT $6
		), week AS (
			SELECT lower(coalesce(btrim(e.subject_namespace), '')) AS ns,
			       lower(coalesce(nullif(btrim(e.subject_owner), ''), btrim(e.subject_name))) AS subj,
			       e.aggregation_key,
			       count(DISTINCT (e.fingerprint, e.starts_at)) AS firings
			FROM events e
			WHERE e.tenant = $1 AND e.cloud_account_id = $2
			  AND e.starts_at >= $5 AND e.starts_at <= $4
			  AND e.aggregation_key IN (SELECT aggregation_key FROM recent)
			GROUP BY 1, 2, 3
		)
		SELECT r.aggregation_key, r.title, r.subject_name, r.subject_namespace, r.subject_owner, r.first_seen, r.last_start, r.firings,
		       coalesce(w.firings, 0) AS week_firings, r.peak_event_id, r.peak_score
		FROM recent r
		LEFT JOIN week w ON w.ns = r.ns AND w.subj IS NOT DISTINCT FROM r.subj AND w.aggregation_key = r.aggregation_key
		ORDER BY r.last_start DESC`,
		c.Tenant, c.AccountID, from, now, now.Add(-ChronicLookback), incidentLoneScanLimit); err != nil {
		return nil, fmt.Errorf("failed to load lone alerts: %w", err)
	}
	// One workload can come back as several rows, one per pod name. A member is the workload.
	byKey := make(map[string]*incidentLoneAlert, len(rows))
	keys := make([]string, 0, len(rows))
	for _, r := range rows {
		alert := r.Alert
		key := incidentMemberKey(&models.Event{AggregationKey: &alert, SubjectName: r.Name, SubjectNamespace: r.Namespace, SubjectOwner: r.Owner})
		if key == "" {
			continue
		}
		cur, ok := byKey[key]
		if !ok {
			cur = &incidentLoneAlert{Ref: incidentRef("A", key), Key: key, AlertName: r.Alert, Title: deref(r.Title), Subject: deref(r.Name),
				FirstSeen: r.FirstSeen, LastStart: r.LastStart}
			byKey[key] = cur
			keys = append(keys, key)
		}
		cur.Firings += r.Firings
		cur.WeekFirings += r.WeekFirings
		if r.FirstSeen.Before(cur.FirstSeen) {
			cur.FirstSeen = r.FirstSeen
		}
		if r.LastStart.After(cur.LastStart) {
			cur.LastStart = r.LastStart
		}
		if r.PeakEventID != nil && (cur.PeakEventID == nil || (r.PeakScore != nil && (cur.peakScore == nil || *r.PeakScore > *cur.peakScore))) {
			cur.PeakEventID, cur.peakScore = r.PeakEventID, r.PeakScore
		}
	}
	// An alert in a recently closed incident is not lone: that incident is itself a candidate.
	var held []string
	if err := sqlx.SelectContext(ctx, db, &held, `
		SELECT m.member_key FROM incident_members m
		JOIN incidents i ON i.id = m.incident_id
		WHERE m.cloud_account_id = $1 AND m.member_key = ANY($2) AND (m.is_open OR i.closed_at >= $3)`,
		c.AccountID, pq.Array(keys), now.Add(-incidentClosedReach)); err != nil {
		return nil, fmt.Errorf("failed to load held member keys: %w", err)
	}
	for _, key := range held {
		delete(byKey, key)
	}
	lone := make([]incidentLoneAlert, 0, len(byKey))
	names := make([]string, 0, len(byKey))
	for _, key := range keys {
		if a, ok := byKey[key]; ok && a.WeekFirings < ChronicWeeklyThreshold {
			lone = append(lone, *a)
			names = append(names, a.AlertName)
		}
	}
	best, err := loadBestReports(ctx, db, c.AccountID, from, names)
	if err != nil {
		return nil, err
	}
	for i := range lone {
		if r, ok := best[lone[i].Key]; ok && !r.WrittenAt.Before(lone[i].FirstSeen) {
			lone[i].Report = cutIncidentReport(r.Summary, incidentLoneMaxReport)
		}
	}
	// The cap cuts by likely relevance: a busy hour must not push out an alert on a workload
	// this run's reports name. The agent still decides what belongs.
	reports := make([]string, len(input))
	for i, m := range input {
		reports[i] = m.Report
	}
	named := reportWorkloads(reports...)
	rank := func(a incidentLoneAlert) int {
		switch {
		case named[memberWorkload(a.Key)]:
			return 0
		case a.Report != "":
			return 1
		}
		return 2
	}
	sort.SliceStable(lone, func(a, b int) bool {
		if ra, rb := rank(lone[a]), rank(lone[b]); ra != rb {
			return ra < rb
		}
		return lone[a].LastStart.After(lone[b].LastStart)
	})
	if len(lone) > incidentLoneMaxCandidates {
		lone = lone[:incidentLoneMaxCandidates]
	}
	return lone, nil
}

// writeCandidatePrompt adds the candidates and their rules to an analysis prompt.
func writeCandidatePrompt(b *strings.Builder, cands incidentCandidates) {
	if len(cands.Incidents) > 0 {
		b.WriteString("## Other recent incidents\n")
		b.WriteString("Add one to same_problem only if it is the same real-world event as the main cause above. If it has no report and no cause, a report above must name its resource as affected.\n\n")
		for _, c := range cands.Incidents {
			fmt.Fprintf(b, "### %s\nName: %s\nStatus: %s\nStarted: %s\n", c.Ref,
				strings.TrimSpace(reportMarker.ReplaceAllString(c.Title, "")), c.Status, c.StartedAt.UTC().Format(time.RFC3339))
			if c.Cause != "" {
				fmt.Fprintf(b, "Cause: %s\n", strings.TrimSpace(reportMarker.ReplaceAllString(c.Cause, "")))
			}
			for i, m := range c.Members {
				if i == incidentMergeMaxMembers {
					fmt.Fprintf(b, "and %d more alerts\n", len(c.Members)-i)
					break
				}
				fmt.Fprintf(b, "- %s on %s\n", m.AlertName, m.Subject)
			}
			if c.Report != "" {
				fmt.Fprintf(b, "<report>\n%s\n</report>\n", c.Report)
			}
			b.WriteString("\n")
		}
	}
	if len(cands.Lone) > 0 {
		b.WriteString("## Alerts in no incident\n")
		b.WriteString("Add one to also_members only if it is part of the main cause above. If it has no report, a report above must name its resource as affected.\n\n")
		for _, a := range cands.Lone {
			fmt.Fprintf(b, "### %s\nAlert: %s\nResource: %s\nFirst seen: %s, %d firings\n", a.Ref, a.AlertName, a.Subject,
				a.FirstSeen.UTC().Format(time.RFC3339), a.Firings)
			if a.Report != "" {
				fmt.Fprintf(b, "<report>\n%s\n</report>\n", a.Report)
			}
			b.WriteString("\n")
		}
	}
}

// incidentMergePick and incidentAttachPick are the agent's picks that passed the guards.
type incidentMergePick struct {
	IncidentID string
	Reason     string
}

type incidentAttachPick struct {
	Alert  incidentLoneAlert
	Reason string
}

type incidentPicks struct {
	Merges   []incidentMergePick
	Attaches []incidentAttachPick
}

// reportWord matches what a report can use to name a workload: words joined by hyphens.
var reportWord = regexp.MustCompile(`[a-z0-9]+(?:[-_][a-z0-9]+)*`)

// podInstanceSuffix ends a pod name that has no pod-template hash: a DaemonSet's generated
// part or a StatefulSet's ordinal.
var podInstanceSuffix = regexp.MustCompile(`-(?:[bcdfghjklmnpqrstvwxz0-9]{5}|\d+)$`)

// reportWorkloads lists the workloads the reports mention, each word reduced the way a
// member key is, so a report naming one pod covers its workload's other pods.
func reportWorkloads(reports ...string) map[string]bool {
	out := map[string]bool{}
	for _, r := range reports {
		for _, w := range reportWord.FindAllString(strings.ToLower(r), -1) {
			w = WorkloadName(podNameSuffix.ReplaceAllString(w, ""))
			out[w] = true
			out[podInstanceSuffix.ReplaceAllString(w, "")] = true
		}
	}
	return out
}

func validIncidentReason(r string) bool {
	r = strings.TrimSpace(r)
	if r == "" || strings.ContainsAny(r, "\n\r<>{}`") {
		return false
	}
	return len(strings.Fields(r)) <= incidentReasonMaxWords
}

// acceptIncidentPicks keeps the picks with something behind them. The agent decides what
// is the same problem. These rules only refuse a pick nothing supports, because a merge
// cannot be taken back in this version: the run needs its own report and a cause, and a
// pick needs a cause, an own report, or a report here that mentions its workload.
func acceptIncidentPicks(out *incidentAgentOutput, result *IncidentAnalysis, input []incidentInputMember, cands incidentCandidates) incidentPicks {
	var picks incidentPicks
	if result.Confidence != "proven" && result.Confidence != "likely" {
		return picks
	}
	var reports []string
	for _, m := range input {
		if m.OwnReport {
			reports = append(reports, m.Report)
		}
	}
	if len(reports) == 0 {
		return picks
	}
	for _, c := range cands.Incidents {
		if c.Report != "" {
			reports = append(reports, c.Report)
		}
	}
	for _, a := range cands.Lone {
		if a.Report != "" {
			reports = append(reports, a.Report)
		}
	}
	named := reportWorkloads(reports...)
	mentioned := func(keys ...string) bool {
		for _, k := range keys {
			if named[memberWorkload(k)] {
				return true
			}
		}
		return false
	}
	incidents := make(map[string]incidentCandidate, len(cands.Incidents))
	for _, c := range cands.Incidents {
		incidents[c.Ref] = c
	}
	for _, p := range out.SameProblem {
		c, ok := incidents[p.Ref]
		if !ok || !validIncidentReason(p.Reason) || len(picks.Merges) == incidentMergePerRun {
			continue
		}
		delete(incidents, p.Ref)
		keys := make([]string, len(c.Members))
		for i, m := range c.Members {
			keys[i] = m.Key
		}
		if c.Cause != "" || c.Report != "" || mentioned(keys...) {
			picks.Merges = append(picks.Merges, incidentMergePick{IncidentID: c.ID, Reason: strings.TrimSpace(p.Reason)})
		}
	}
	lone := make(map[string]incidentLoneAlert, len(cands.Lone))
	for _, a := range cands.Lone {
		lone[a.Ref] = a
	}
	for _, p := range out.AlsoMembers {
		a, ok := lone[p.Ref]
		if !ok || !validIncidentReason(p.Reason) || len(picks.Attaches) == incidentAttachPerRun {
			continue
		}
		delete(lone, p.Ref)
		if a.Report != "" || mentioned(a.Key) {
			picks.Attaches = append(picks.Attaches, incidentAttachPick{Alert: a, Reason: strings.TrimSpace(p.Reason)})
		}
	}
	return picks
}

// applyIncidentPicks merges and attaches under the grouping lock. The incidents are read
// again here, because the agent's list is minutes old: whatever merged or aged out since
// is skipped, and if this incident did, the run changes nothing. Nothing reopens. The
// survivor is the earliest open incident, and a closed one only when all are closed, so
// a closed incident's alerts join a live one and is_open keeps mirroring its incident.
func applyIncidentPicks(ctx context.Context, db sqlx.ExtContext, c incidentClaim, picks incidentPicks) error {
	if len(picks.Merges) == 0 && len(picks.Attaches) == 0 {
		return nil
	}
	reasons := make(map[string]string, len(picks.Merges))
	ids := []string{c.ID}
	for _, m := range picks.Merges {
		ids = append(ids, m.IncidentID)
		reasons[m.IncidentID] = m.Reason
	}
	var eligible []struct {
		ID     string `db:"id"`
		Status string `db:"status"`
	}
	if err := sqlx.SelectContext(ctx, db, &eligible, `
		SELECT id, status FROM incidents
		WHERE id = ANY($1::uuid[]) AND status <> 'merged' AND (status <> 'closed' OR closed_at >= $2)
		ORDER BY status = 'closed', started_at, id`, pq.Array(ids), incidentNow().UTC().Add(-incidentClosedReach)); err != nil {
		return fmt.Errorf("failed to read incidents to merge: %w", err)
	}
	reachable := false
	for _, o := range eligible {
		reachable = reachable || o.ID == c.ID
	}
	if !reachable {
		return nil
	}
	survivor := eligible[0].ID
	survivorOpen := eligible[0].Status != "closed"
	active := false
	changed := false
	for _, o := range eligible {
		active = active || o.Status == "active"
		if o.ID == survivor {
			continue
		}
		reason := reasons[o.ID]
		if o.ID == c.ID {
			reason = reasons[survivor]
		}
		if err := mergeIncident(ctx, db, o.ID, survivor, survivorOpen, reason); err != nil {
			return err
		}
		changed = true
		slog.InfoContext(ctx, "Incident merged", "source_incident_id", o.ID, "survivor_incident_id", survivor, "run_id", c.RunID)
	}
	for _, a := range picks.Attaches {
		// A closed survivor takes the alert as a closed row, like its other members.
		res, err := db.ExecContext(ctx, `
			INSERT INTO incident_members
				(incident_id, cloud_account_id, member_key, alert_name, title, subject, is_chronic, is_open, firing_count, first_seen_at, last_seen_at, last_started_at, peak_event_id)
			SELECT $1::uuid, $2::uuid, $3::text, $4::text, $5::text, $6::text, false, $7::boolean, $8::integer, $9::timestamp, $10::timestamp, $10::timestamp, $11::uuid
			WHERE NOT EXISTS (
				SELECT 1 FROM incident_members
				WHERE cloud_account_id = $2::uuid AND member_key = $3::text AND (is_open OR incident_id = $1::uuid))
			ON CONFLICT (cloud_account_id, member_key) WHERE is_open DO NOTHING`,
			survivor, c.AccountID, a.Alert.Key, a.Alert.AlertName, a.Alert.Title, a.Alert.Subject, survivorOpen, a.Alert.Firings, a.Alert.FirstSeen, a.Alert.LastStart, a.Alert.PeakEventID)
		if err != nil {
			return fmt.Errorf("failed to attach alert to incident: %w", err)
		}
		if n, err := res.RowsAffected(); err == nil && n > 0 {
			changed = true
		}
	}
	if !changed {
		return nil
	}
	// The new member set needs a new run. A run in flight on the old set loses its claim,
	// so it cannot write a half-labelled answer over this.
	if _, err := db.ExecContext(ctx, `
		UPDATE incidents SET
			status = CASE WHEN $2 AND status <> 'closed' THEN 'active' ELSE status END,
			analysis_requested_at = now(), analysis_attempts = 0,
			analysis_claimed_at = NULL, analysis_run_id = NULL, analysis_conversation_id = NULL,
			updated_at = now()
		WHERE id = $1`, survivor, active); err != nil {
		return fmt.Errorf("failed to request survivor analysis: %w", err)
	}
	return nil
}

func mergeIncident(ctx context.Context, db sqlx.ExtContext, source, survivor string, survivorOpen bool, reason string) error {
	// One key has one row in an incident and one open row in an account. A row that cannot
	// move stays on the merged incident, where nothing reads it, so a merge loses no row:
	// the survivor's row for that key takes its firings, and a third incident that holds
	// the key now keeps it, with only its own firings.
	if _, err := db.ExecContext(ctx, `
		UPDATE incident_members k SET
			firing_count = k.firing_count + s.firing_count,
			first_seen_at = least(k.first_seen_at, s.first_seen_at),
			last_seen_at = greatest(k.last_seen_at, s.last_seen_at),
			last_started_at = greatest(k.last_started_at, s.last_started_at)
		FROM incident_members s
		WHERE s.incident_id = $1 AND k.incident_id = $2 AND k.member_key = s.member_key`, source, survivor); err != nil {
		return fmt.Errorf("failed to add incident member firings: %w", err)
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE incident_members s
		SET incident_id = $2, is_open = $3, merged_from_incident_id = coalesce(s.merged_from_incident_id, $1)
		WHERE s.incident_id = $1 AND NOT EXISTS (
			SELECT 1 FROM incident_members k
			WHERE k.cloud_account_id = s.cloud_account_id AND k.member_key = s.member_key
			  AND k.incident_id <> $1 AND (k.is_open OR k.incident_id = $2))`, source, survivor, survivorOpen); err != nil {
		return fmt.Errorf("failed to move incident members: %w", err)
	}
	// The earliest start stays, or the moved alerts' reports would count as from before
	// this incident. A survivor with no analysis of its own takes this one until its rerun.
	if _, err := db.ExecContext(ctx, `
		UPDATE incidents s SET
			started_at = least(s.started_at, src.started_at),
			analysis = coalesce(s.analysis, src.analysis),
			title = CASE WHEN s.analysis IS NULL AND src.analysis IS NOT NULL THEN src.title ELSE s.title END
		FROM incidents src
		WHERE s.id = $2 AND src.id = $1`, source, survivor); err != nil {
		return fmt.Errorf("failed to carry incident state: %w", err)
	}
	// Earlier merges point at the survivor too, so merged_into is always one hop.
	if _, err := db.ExecContext(ctx, `UPDATE incidents SET merged_into = $2 WHERE merged_into = $1`, source, survivor); err != nil {
		return fmt.Errorf("failed to repoint merged incidents: %w", err)
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE incidents SET
			status = 'merged', merged_into = $2, merge_reason = $3, closed_at = now(),
			analysis_requested_at = NULL, analysis_claimed_at = NULL, analysis_run_id = NULL, analysis_conversation_id = NULL,
			updated_at = now()
		WHERE id = $1`, source, survivor, reason); err != nil {
		return fmt.Errorf("failed to mark incident merged: %w", err)
	}
	return nil
}

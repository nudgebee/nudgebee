package triage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"regexp"
	"sort"
	"strings"
	"time"

	"nudgebee/services/internal/database/models"
	"nudgebee/services/tenant"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// incidentRecordEnabled is a variable so tests can turn the record on without a
// feature_flag row.
var incidentRecordEnabled = func(event *models.Event) bool {
	if event == nil || event.Tenant == nil || *event.Tenant == "" {
		return false
	}
	return tenant.IsFeatureExplicitlyEnabled(nil, *event.Tenant, tenant.FEATURE_INCIDENT_RECORD)
}

// podNameSuffix matches a full pod name's generated tail, "-<template hash>-<pod id>".
// WorkloadName strips only the hash, and it is shared with grouping, so its rule stays
// as it is. Without this, each pod reported with no owner would become its own member.
// Both parts use the Kubernetes generated-name alphabet, so real trailing words such as
// "-server" do not match.
var podNameSuffix = regexp.MustCompile(`-[bcdfghjklmnpqrstvwxz0-9]{6,10}-[bcdfghjklmnpqrstvwxz0-9]{5}$`)

// incidentMemberKey is an alert's identity inside an incident: the alert name plus
// the workload it fired on, so repeats and new pods of one workload are one member.
// It returns "" when the event has neither, and such an event is never a member.
func incidentMemberKey(ev *models.Event) string {
	if ev == nil {
		return ""
	}
	alert := strings.ToLower(strings.TrimSpace(deref(ev.AggregationKey)))
	subject := SubjectKey(AlertIdentity{
		SubjectName:      podNameSuffix.ReplaceAllString(strings.TrimSpace(deref(ev.SubjectName)), ""),
		SubjectNamespace: deref(ev.SubjectNamespace),
		SubjectOwner:     deref(ev.SubjectOwner),
	})
	if alert == "" || strings.HasSuffix(subject, "|") {
		return ""
	}
	return alert + "|" + subject
}

// touchIncidentMember records a new firing of an alert already in an open incident.
// One statement, so it needs no account lock, and repeats that never reach the
// grouping decision are still counted. A row is only touched when this firing started
// after the newest one counted, so a re-score or redelivery changes nothing. It also
// wakes a Quiet or Recovered incident.
func touchIncidentMember(ctx context.Context, db sqlx.ExtContext, event *models.Event, start time.Time) error {
	key := incidentMemberKey(event)
	if key == "" {
		return nil
	}
	_, err := db.ExecContext(ctx, `
		WITH touched AS (
			UPDATE incident_members
			SET firing_count = firing_count + 1, last_seen_at = now(), last_started_at = $3
			WHERE cloud_account_id = $1 AND member_key = $2 AND is_open AND last_started_at < $3
			RETURNING incident_id
		)
		UPDATE incidents SET status = 'active', updated_at = now()
		WHERE id IN (SELECT incident_id FROM touched) AND status IN ('quiet', 'recovered')`,
		*event.CloudAccountId, key, start)
	if err != nil {
		return fmt.Errorf("failed to record incident member firing: %w", err)
	}
	return nil
}

// incidentRow is an event as the incident record needs it.
type incidentRow struct {
	ID               string     `db:"id"`
	AggregationKey   *string    `db:"aggregation_key"`
	Title            *string    `db:"title"`
	SubjectName      *string    `db:"subject_name"`
	SubjectNamespace *string    `db:"subject_namespace"`
	SubjectOwner     *string    `db:"subject_owner"`
	Fingerprint      *string    `db:"fingerprint"`
	StartsAt         *time.Time `db:"starts_at"`
	FindingType      *string    `db:"finding_type"`
}

func (r incidentRow) event() *models.Event {
	return &models.Event{
		Id: r.ID, AggregationKey: r.AggregationKey, SubjectName: r.SubjectName,
		SubjectNamespace: r.SubjectNamespace, SubjectOwner: r.SubjectOwner, FindingType: r.FindingType,
	}
}

// firstAlert is the first row of want that is not a configuration change, the seed
// when there is none. A group led by a deploy is named by what went wrong after it.
func firstAlert(want []string, byID map[string]incidentRow, seed incidentRow) incidentRow {
	for _, id := range want {
		if r, ok := byID[id]; ok && !isConfigurationChange(r.event()) {
			return r
		}
	}
	return seed
}

// recordIncident files a group decision in the incident record, inside the grouping
// transaction. A savepoint keeps the record additive: if it fails, the link written
// just before it stands and grouping behaves as it does with the feature off.
func recordIncident(ctx context.Context, tx *sqlx.Tx, event *models.Event, head, movedFrom string, rows []string, noisy map[string]bool) {
	if !incidentRecordEnabled(event) || head == "" {
		return
	}
	if _, err := tx.ExecContext(ctx, `SAVEPOINT incident_record`); err != nil {
		slog.WarnContext(ctx, "Failed to open incident record savepoint", "error", err, "event_id", event.Id)
		return
	}
	err := writeIncident(ctx, tx, event, head, movedFrom, rows, noisy)
	if err == nil {
		_, err = tx.ExecContext(ctx, `RELEASE SAVEPOINT incident_record`)
	}
	if err != nil {
		slog.WarnContext(ctx, "Failed to write incident record", "error", err, "event_id", event.Id, "head_event_id", head)
		if _, rbErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT incident_record`); rbErr != nil {
			slog.WarnContext(ctx, "Failed to roll back incident record", "error", rbErr, "event_id", event.Id)
		}
	}
}

// openLoneIncident opens an incident for a serious alert that no group holds, so a
// problem that raises one alert still shows. Most alerts stay in the inbox: a lone alert
// counts only at P0 or P1, and not when it fires all week. A silenced alert, one already
// over, or a re-score of a row that had its incident opens nothing. If the alert is
// already in an open incident, writeIncident keeps it there.
func openLoneIncident(ctx context.Context, db sqlx.ExtContext, event *models.Event, priority string) error {
	if (priority != "P0" && priority != "P1") || !incidentRecordEnabled(event) || isConfigurationChange(event) {
		return nil
	}
	stats, err := LoadChronicStats(ctx, db, event)
	if err != nil {
		return fmt.Errorf("failed to load lone alert history: %w", err)
	}
	if stats.Chronic() {
		return nil
	}
	var eligible bool
	if err := sqlx.GetContext(ctx, db, &eligible, `
		SELECT coalesce(e.status, '') = 'FIRING' AND e.ends_at IS NULL
		   AND coalesce(e.nb_status, '') <> ALL($2)
		   AND NOT EXISTS (SELECT 1 FROM incidents i
		                   WHERE i.cloud_account_id = e.cloud_account_id AND i.group_head_event_id = e.id)
		FROM events e WHERE e.id = $1`,
		event.Id, pq.Array([]string{NBStatusSuppressed, NBStatusDropped, NBStatusSnoozed, NBStatusResolved})); err != nil {
		return fmt.Errorf("failed to check lone alert: %w", err)
	}
	if !eligible {
		return nil
	}
	return inGroupTx(ctx, db, func(tx *sqlx.Tx) error {
		if err := lockIncidentGrouping(ctx, tx, *event.CloudAccountId); err != nil {
			return err
		}
		recordIncident(ctx, tx, event, event.Id, "", nil, nil)
		return nil
	})
}

// incidentKeyRoutesSelfEnvFlag is the kill switch for keyRoutesSelf: on unless set to
// "false" or "0", like the grouping switches.
const incidentKeyRoutesSelfEnvFlag = "INCIDENT_KEY_ROUTES_SELF"

// incidentKeyRoutesSelf reports whether a member key routes only its own alert. With
// it off, a group whose head has no incident is filed whole into any open incident
// that holds one of its keys: one long-open key (a flapping alert, a long outage)
// then pulls in every group it is later linked to, and the incident grows for days.
func incidentKeyRoutesSelf() bool {
	v := strings.TrimSpace(os.Getenv(incidentKeyRoutesSelfEnvFlag))
	return !strings.EqualFold(v, "false") && v != "0"
}

func writeIncident(ctx context.Context, tx *sqlx.Tx, event *models.Event, head, movedFrom string, rows []string, noisy map[string]bool) error {
	account := *event.CloudAccountId
	routesSelf := incidentKeyRoutesSelf()
	if movedFrom != "" {
		// A merged incident moves with its head too: later alerts of the group reach
		// the incident it was merged into through it, as they do before the move.
		query := `
			UPDATE incidents SET group_head_event_id = $3, updated_at = now()
			WHERE cloud_account_id = $1 AND group_head_event_id = $2 AND status NOT IN ('closed', 'merged')`
		if routesSelf {
			query = `
			UPDATE incidents SET group_head_event_id = $3, updated_at = now()
			WHERE cloud_account_id = $1 AND group_head_event_id = $2 AND status <> 'closed'`
		}
		if _, err := tx.ExecContext(ctx, query, account, movedFrom, head); err != nil {
			return fmt.Errorf("failed to move incident to its new head: %w", err)
		}
	}

	want := append([]string{head, event.Id}, rows...)
	var loaded []incidentRow
	if err := sqlx.SelectContext(ctx, tx, &loaded, `
		SELECT id, aggregation_key, title, subject_name, subject_namespace, subject_owner, fingerprint, starts_at, finding_type
		FROM events WHERE id = ANY($1)`, pq.Array(want)); err != nil {
		return fmt.Errorf("failed to load incident rows: %w", err)
	}
	byID := make(map[string]incidentRow, len(loaded))
	for _, r := range loaded {
		byID[r.ID] = r
	}
	seed, ok := byID[event.Id]
	if !ok {
		return fmt.Errorf("seed event %s not found", event.Id)
	}
	if routesSelf {
		// The firing rates were read for the seed and the alerts related to it, not for
		// the head or the rows brought along, so a flapping head was filed as not
		// chronic and held its incident open.
		var err error
		if noisy, err = chronicRows(ctx, tx, event, loaded, noisy); err != nil {
			return err
		}
	}
	seedChronic := noisy[deref(seed.Fingerprint)]

	var incidentID string
	err := tx.GetContext(ctx, &incidentID, `
		SELECT id FROM incidents
		WHERE cloud_account_id = $1 AND group_head_event_id = $2 AND status NOT IN ('closed', 'merged')`,
		account, head)
	if err != nil && !isNoRows(err) {
		return fmt.Errorf("failed to find open incident: %w", err)
	}
	if incidentID == "" && routesSelf {
		// A merge leaves the source's head behind. The group still belongs to the
		// incident it was merged into while that one is open; nothing reopens.
		err := tx.GetContext(ctx, &incidentID, `
			SELECT s.id FROM incidents m JOIN incidents s ON s.id = m.merged_into
			WHERE m.cloud_account_id = $1 AND m.group_head_event_id = $2 AND m.status = 'merged'
			  AND s.status NOT IN ('closed', 'merged')
			ORDER BY m.closed_at DESC NULLS LAST, m.id LIMIT 1`,
			account, head)
		if err != nil && !isNoRows(err) {
			return fmt.Errorf("failed to find incident merged from this group: %w", err)
		}
	}

	// The keys this decision would file. A new incident needs one that is not chronic,
	// and one that no open incident already holds: otherwise a group that only repeats
	// known alerts opens an incident with no members of its own. A configuration change
	// is never a member: it is context for the problem, shown on its timeline, and a
	// rollout touches many workloads that have nothing wrong with them.
	keys := make([]string, 0, len(want))
	real := false
	for _, id := range want {
		r, ok := byID[id]
		if !ok || isConfigurationChange(r.event()) {
			continue
		}
		if key := incidentMemberKey(r.event()); key != "" {
			keys = append(keys, key)
			real = real || !noisy[deref(r.Fingerprint)]
		}
	}
	var held map[string]string
	keyMatch := ""
	if incidentID == "" && len(keys) > 0 && routesSelf {
		// A key routes only its own alert: a key another open incident holds stays
		// there, and only the free keys may open an incident for this group.
		var err error
		if held, keyMatch, err = heldIncidentKeys(ctx, tx, account, keys); err != nil {
			return err
		}
		real = hasFreeAlert(want, byID, held, noisy)
	} else if incidentID == "" && len(keys) > 0 {
		err := tx.GetContext(ctx, &incidentID, `
			SELECT incident_id FROM incident_members
			WHERE cloud_account_id = $1 AND is_open AND member_key = ANY($2)
			ORDER BY first_seen_at, incident_id LIMIT 1`, account, pq.Array(keys))
		if err != nil && !isNoRows(err) {
			return fmt.Errorf("failed to find incident by member: %w", err)
		}
	}

	first := byID[head]
	if incidentID == "" {
		if !real {
			logKeyMatchDiverted(ctx, event, head, keyMatch, "", keys, held)
			return nil
		}
		var closedBefore bool
		if err := tx.GetContext(ctx, &closedBefore, `
			SELECT EXISTS (SELECT 1 FROM incidents WHERE cloud_account_id = $1 AND group_head_event_id = $2)`,
			account, head); err != nil {
			return fmt.Errorf("failed to check closed incident: %w", err)
		}
		if closedBefore {
			// The group outlived its incident. Only a real new alert opens another,
			// and it names it: the old head is not part of what is happening now.
			if seedChronic {
				return nil
			}
			first = seed
			want = append([]string{event.Id}, rows...)
			if routesSelf && !hasFreeAlert(want, byID, held, noisy) {
				// Without the old head, what is left is held elsewhere or chronic.
				logKeyMatchDiverted(ctx, event, head, keyMatch, "", keys, held)
				return nil
			}
		}
		if first.ID == "" || isConfigurationChange(first.event()) {
			first = firstAlert(want, byID, seed)
		}
		if routesSelf {
			// Named and started by an alert this incident holds: the head's key may sit
			// in another incident, and so may the seed's.
			first = firstFreeAlert(want, byID, held, noisy, first)
		}
		if err := tx.GetContext(ctx, &incidentID, `
			INSERT INTO incidents (tenant, cloud_account_id, title, first_alert_name, first_subject, group_head_event_id, started_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			RETURNING id`,
			*event.Tenant, account, incidentTitle(first), deref(first.AggregationKey), deref(first.SubjectName), head, first.StartsAt); err != nil {
			return fmt.Errorf("failed to create incident: %w", err)
		}
		logKeyMatchDiverted(ctx, event, head, keyMatch, incidentID, keys, held)
	}

	seen := make(map[string]bool, len(want))
	for _, id := range want {
		r, ok := byID[id]
		if !ok || seen[id] || r.StartsAt == nil || isConfigurationChange(r.event()) {
			continue
		}
		seen[id] = true
		key := incidentMemberKey(r.event())
		if key == "" {
			continue
		}
		// A key already in an open incident stays counted there. The row's own event is
		// the member's first peak; later firings raise it once they are scored.
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO incident_members
				(incident_id, cloud_account_id, member_key, alert_name, title, subject, is_chronic, first_seen_at, last_seen_at, last_started_at, peak_event_id)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, now(), $8, $9)
			ON CONFLICT (cloud_account_id, member_key) WHERE is_open DO NOTHING`,
			incidentID, account, key, deref(r.AggregationKey), deref(r.Title), deref(r.SubjectName), noisy[deref(r.Fingerprint)], *r.StartsAt, r.ID); err != nil {
			return fmt.Errorf("failed to add incident member: %w", err)
		}
	}
	return nil
}

// heldIncidentKeys returns, for the keys an open incident holds, that incident, and the
// incident the whole group would have been filed into before keys routed only
// themselves (the first held key's, by first_seen_at).
func heldIncidentKeys(ctx context.Context, tx *sqlx.Tx, account string, keys []string) (map[string]string, string, error) {
	var rows []struct {
		Key        string `db:"member_key"`
		IncidentID string `db:"incident_id"`
	}
	if err := sqlx.SelectContext(ctx, tx, &rows, `
		SELECT member_key, incident_id FROM incident_members
		WHERE cloud_account_id = $1 AND is_open AND member_key = ANY($2)
		ORDER BY first_seen_at, incident_id`, account, pq.Array(keys)); err != nil {
		return nil, "", fmt.Errorf("failed to find incidents holding the group's keys: %w", err)
	}
	held := make(map[string]string, len(rows))
	first := ""
	for _, r := range rows {
		held[r.Key] = r.IncidentID
		if first == "" {
			first = r.IncidentID
		}
	}
	return held, first, nil
}

// chronicRows adds to noisy the rows of this decision that fire chronically, by the
// same rate loadNoisyAlerts uses, anchored at the seed's start.
func chronicRows(ctx context.Context, tx *sqlx.Tx, event *models.Event, rows []incidentRow, noisy map[string]bool) (map[string]bool, error) {
	pair := func(r incidentRow) (string, string) {
		subject := strings.ToLower(strings.TrimSpace(deref(r.SubjectOwner)))
		if subject == "" {
			subject = strings.ToLower(strings.TrimSpace(deref(r.SubjectName)))
		}
		return strings.ToLower(strings.TrimSpace(deref(r.SubjectNamespace))) + "|" + subject + "|" + deref(r.AggregationKey), subject
	}
	subjects := map[string]bool{}
	for _, r := range rows {
		if _, subject := pair(r); subject != "" {
			subjects[subject] = true
		}
	}
	if len(subjects) == 0 {
		return noisy, nil
	}
	list := make([]string, 0, len(subjects))
	for s := range subjects {
		list = append(list, s)
	}
	sort.Strings(list)
	anchor := time.Now().UTC()
	if event.StartsAt != nil {
		anchor = *event.StartsAt
	}
	firings, err := loadFiringRates(ctx, tx, *event.Tenant, *event.CloudAccountId, list, anchor)
	if err != nil {
		return nil, err
	}
	out := make(map[string]bool, len(noisy)+len(rows))
	for fp, v := range noisy {
		out[fp] = v
	}
	for _, r := range rows {
		if key, _ := pair(r); firings[key] >= ChronicWeeklyThreshold && r.Fingerprint != nil {
			out[*r.Fingerprint] = true
		}
	}
	return out, nil
}

// hasFreeAlert reports whether want has a row this incident would hold that is not
// chronic: the only kind of row that may open an incident.
func hasFreeAlert(want []string, byID map[string]incidentRow, held map[string]string, noisy map[string]bool) bool {
	r := firstFreeAlert(want, byID, held, noisy, incidentRow{})
	return r.ID != ""
}

// firstFreeAlert is the first row of want this incident will hold that is not chronic:
// not a configuration change, and with a key no other open incident holds. It is
// fallback when there is none.
func firstFreeAlert(want []string, byID map[string]incidentRow, held map[string]string, noisy map[string]bool, fallback incidentRow) incidentRow {
	for _, id := range want {
		r, ok := byID[id]
		if !ok || isConfigurationChange(r.event()) || noisy[deref(r.Fingerprint)] {
			continue
		}
		if key := incidentMemberKey(r.event()); key != "" && held[key] == "" {
			return r
		}
	}
	return fallback
}

// logKeyMatchDiverted records a decision keys routing only themselves changed: before,
// the whole group went into keyMatch; now it went into chosen, or nowhere. These lines
// are the sample for checking the change by hand.
func logKeyMatchDiverted(ctx context.Context, event *models.Event, head, keyMatch, chosen string, keys []string, held map[string]string) {
	if keyMatch == "" {
		return
	}
	free := 0
	for _, k := range keys {
		if held[k] == "" {
			free++
		}
	}
	if free == 0 {
		return // every key was already where it is; the old path filed nothing new
	}
	slog.InfoContext(ctx, "Incident key match diverted",
		"event_id", event.Id,
		"head_event_id", head,
		"key_match_incident_id", keyMatch,
		"chosen_incident_id", chosen,
		"free_keys", free,
		"held_keys", len(keys)-free,
	)
}

// incidentTitle is the symptom title: the alert's own text, with the workload added
// when the text does not name it, as in "Pod has been in a non-ready state".
func incidentTitle(r incidentRow) string {
	title := strings.TrimSpace(strings.TrimRight(strings.TrimSpace(deref(r.Title)), "."))
	if title == "" {
		title = strings.TrimSpace(deref(r.AggregationKey))
	}
	workload := strings.TrimSpace(deref(r.SubjectOwner))
	if workload == "" {
		workload = podNameSuffix.ReplaceAllString(strings.TrimSpace(deref(r.SubjectName)), "")
	}
	workload = WorkloadName(workload)
	if workload == "" || strings.Contains(strings.ToLower(title), workload) {
		return title
	}
	return title + ": " + workload
}

// TouchIncidentMemberRefire marks a repeat delivery of a stored row, which skips
// triage. It moves last seen only, because the row's start has not changed and
// nothing new fired. The key comes from the stored row, because a delivery can leave
// out what triage built the key from. One statement writes, so it needs no lock.
func TouchIncidentMemberRefire(ctx context.Context, db sqlx.ExtContext, tenantID, accountID, eventID string) error {
	ev := models.Event{Tenant: &tenantID, CloudAccountId: &accountID}
	if !incidentRecordEnabled(&ev) {
		return nil
	}
	if err := sqlx.GetContext(ctx, db, &ev, `
		SELECT aggregation_key, subject_name, subject_namespace, subject_owner FROM events WHERE id = $1`, eventID); err != nil {
		return fmt.Errorf("failed to read re-fired event: %w", err)
	}
	key := incidentMemberKey(&ev)
	if key == "" {
		return nil
	}
	if _, err := db.ExecContext(ctx, `
		WITH touched AS (
			UPDATE incident_members SET last_seen_at = now()
			WHERE cloud_account_id = $1 AND member_key = $2 AND is_open
			RETURNING incident_id
		)
		UPDATE incidents SET status = 'active', updated_at = now()
		WHERE id IN (SELECT incident_id FROM touched) AND status IN ('quiet', 'recovered')`,
		accountID, key); err != nil {
		return fmt.Errorf("failed to record incident re-fire: %w", err)
	}
	return nil
}

// incidentQuietWindow is how long counted members must stay silent before an incident
// goes Quiet, and how much longer before it closes. A proposal until replay settles it.
const incidentQuietWindow = time.Hour

// incidentStillFiringCap is how long an alert that is still firing keeps its incident
// open without being delivered again. Some sources send an alert once and do not repeat
// it while it stays open; others never resolve theirs, so the hold has to end.
const incidentStillFiringCap = 24 * time.Hour

// incidentLateMemberAfter is how long after its incident opened an alert may start and
// still hold the incident open. Measured on real incidents, alerts that started more than
// a day after their incident opened were judged part of it 2 times in 87; most joined
// through one shared alert and kept an incident open for days after its own alerts stopped.
const incidentLateMemberAfter = 2 * time.Hour

// incidentMemberProvenSQL is true when the analysis of incident i proved member m part of
// the problem. Only an alert with a report of its own can be proven, so unlike
// possibly_related (the default for an alert without one) it is evidence, not a guess.
const incidentMemberProvenSQL = `coalesce(i.analysis->'members', '[]'::jsonb)
	@> jsonb_build_array(jsonb_build_object('member_key', m.member_key, 'verdict', '` + incidentVerdictProven + `'))`

// incidentMemberCountsSQL is the condition for member m of incident i to count as
// activity: not chronic unless the analysis proved it part of the problem, and started
// within incidentLateMemberAfter of the incident it joined. A long outage makes its own
// alerts chronic, so a proven chronic alert still firing means the problem is. A row moved
// by a merge is measured against the incident it came from. The start is the alert's own,
// not when it joined, so an alert that started before the incident counts whenever it
// joins. $4 is incidentLateMemberAfter in seconds.
const incidentMemberCountsSQL = `(NOT m.is_chronic OR ` + incidentMemberProvenSQL + `)
	AND m.first_seen_at < coalesce((SELECT s.created_at FROM incidents s WHERE s.id = m.merged_from_incident_id), i.created_at)
	                      + make_interval(secs => $4)`

// SweepIncidents moves open incidents along their lifecycle from member firings. Chronic
// members count only when the analysis proved them part of the problem, so a flapping
// alert cannot hold an incident open, and neither do alerts that started long after the
// incident opened (incidentMemberCountsSQL). Each account runs under the grouping lock, so
// a join cannot land on an incident closing beneath it.
func SweepIncidents(ctx context.Context, db *sqlx.DB) error {
	var accounts []string
	if err := sqlx.SelectContext(ctx, db, &accounts,
		`SELECT DISTINCT cloud_account_id FROM incidents WHERE status NOT IN ('closed', 'merged')`); err != nil {
		return fmt.Errorf("failed to list accounts with open incidents: %w", err)
	}
	for _, account := range accounts {
		account := account
		if err := inGroupTx(ctx, db, func(tx *sqlx.Tx) error {
			if err := lockIncidentGrouping(ctx, tx, account); err != nil {
				return err
			}
			return sweepAccountIncidents(ctx, tx, account, incidentQuietWindow)
		}); err != nil {
			return fmt.Errorf("failed to sweep incidents of account %s: %w", account, err)
		}
	}
	return nil
}

func sweepAccountIncidents(ctx context.Context, tx *sqlx.Tx, account string, quiet time.Duration) error {
	seconds, late := quiet.Seconds(), incidentLateMemberAfter.Seconds()
	firing, err := stillFiringMemberKeys(ctx, tx, account)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE incidents i SET status = 'quiet', updated_at = now()
		WHERE i.cloud_account_id = $1 AND i.status = 'active'
		  AND NOT EXISTS (SELECT 1 FROM incident_members m
		                  WHERE m.incident_id = i.id AND `+incidentMemberCountsSQL+`
		                    AND (m.last_seen_at >= now() - make_interval(secs => $2) OR m.member_key = ANY($3)))`,
		account, seconds, pq.Array(firing), late); err != nil {
		return fmt.Errorf("failed to mark incidents quiet: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		WITH closed AS (
			UPDATE incidents i SET status = 'closed', closed_at = now(), updated_at = now()
			WHERE i.cloud_account_id = $1 AND i.status IN ('quiet', 'recovered')
			  AND NOT EXISTS (SELECT 1 FROM incident_members m
			                  WHERE m.incident_id = i.id AND `+incidentMemberCountsSQL+`
			                    AND (m.last_seen_at >= now() - make_interval(secs => $2 * 2) OR m.member_key = ANY($3)))
			RETURNING i.id
		)
		UPDATE incident_members SET is_open = false WHERE incident_id IN (SELECT id FROM closed)`,
		account, seconds, pq.Array(firing), late); err != nil {
		return fmt.Errorf("failed to close incidents: %w", err)
	}
	return nil
}

// stillFiringMemberKeys returns the keys of open members that have an alert still firing,
// started within incidentStillFiringCap and not silenced. Such a member counts as seen
// even when its source has not delivered it again.
//
// Only the newest row of each fingerprint can be still firing: a resolve lands on the
// newest row, and older rows and duplicate copies are never updated, so they read FIRING
// forever. A member spans several fingerprints (one per pod), and any one live is enough.
// An alert type its source never resolves is a one-off report, not an ongoing condition:
// it counts only through its firings (the quiet window), not as still firing.
func stillFiringMemberKeys(ctx context.Context, tx *sqlx.Tx, account string) ([]string, error) {
	var rows []struct {
		models.Event
		OneOff bool `db:"one_off"`
	}
	if err := sqlx.SelectContext(ctx, tx, &rows, `
		WITH open_alerts AS (
			SELECT DISTINCT lower(trim(m.alert_name)) AS alert
			FROM incident_members m JOIN incidents i ON i.id = m.incident_id
			WHERE m.cloud_account_id = $1 AND m.is_open AND (NOT m.is_chronic OR `+incidentMemberProvenSQL+`)
		), one_off AS MATERIALIZED (`+oneOffAlertTypesSQL+`
		), newest AS (
			SELECT DISTINCT ON (coalesce(e.fingerprint, e.id::text)) e.source, e.aggregation_key, e.subject_name, e.subject_namespace,
			       e.subject_owner, e.status, e.ends_at, e.nb_status
			FROM events e
			WHERE e.cloud_account_id = $1
			  AND e.tenant IN (SELECT tenant FROM incidents WHERE cloud_account_id = $1 AND status NOT IN ('closed', 'merged'))
			  AND e.starts_at >= now() - make_interval(secs => $2)
			  AND lower(trim(e.aggregation_key)) IN (SELECT alert FROM open_alerts)
			ORDER BY coalesce(e.fingerprint, e.id::text), e.starts_at DESC, e.created_at DESC
		)
		SELECT n.source, n.aggregation_key, n.subject_name, n.subject_namespace, n.subject_owner,
		       EXISTS (SELECT 1 FROM one_off o
		               WHERE o.source IS NOT DISTINCT FROM n.source AND o.alert = lower(trim(n.aggregation_key))) AS one_off
		FROM newest n
		WHERE n.status = 'FIRING' AND n.ends_at IS NULL
		  AND coalesce(n.nb_status, '') <> ALL($3)`,
		account, incidentStillFiringCap.Seconds(),
		pq.Array([]string{NBStatusSuppressed, NBStatusDropped, NBStatusSnoozed, NBStatusResolved}),
		incidentOneOffLookback.Seconds(), incidentOneOffMinFirings, pq.Array(nonSourceCloseReasons)); err != nil {
		return nil, fmt.Errorf("failed to load still firing alerts: %w", err)
	}
	keys := make([]string, 0, len(rows))
	oneOff := map[string]bool{}
	for i := range rows {
		key := incidentMemberKey(&rows[i].Event)
		if key == "" {
			continue
		}
		if rows[i].OneOff {
			oneOff[deref(rows[i].Source)+"/"+deref(rows[i].AggregationKey)] = true
			continue
		}
		keys = append(keys, key)
	}
	if len(oneOff) > 0 {
		types := make([]string, 0, len(oneOff))
		for t := range oneOff {
			types = append(types, t)
		}
		sort.Strings(types)
		slog.InfoContext(ctx, "Incident sweep: firing rows of alert types their source never resolves do not hold incidents open",
			"account_id", account, "alert_types", types)
	}
	return keys, nil
}

// An alert type is a one-off report when, in this account over incidentOneOffLookback, it
// fired at least incidentOneOffMinFirings times and its source resolved none of them. Only
// firings older than incidentStillFiringCap count: they had the full hold to resolve, so a
// burst of alerts that are all still firing is not taken for a one-off. Too few firings to
// tell, and it keeps counting as an ongoing alert, as before.
const (
	incidentOneOffLookback   = 14 * 24 * time.Hour
	incidentOneOffMinFirings = 20
)

// nonSourceCloseReasons are event_history reasons for closes that do not come from the
// alert's source: the alert was closed because its resource went away, or by a person.
// They say nothing about whether the source resolves the alert type.
var nonSourceCloseReasons = []string{"resource_inactive_sweep", "resource_inactive", "resource_deleted", "manual_close"}

// oneOffAlertTypesSQL lists the one-off alert types among open_alerts as (source, alert).
// It reads $1 (account), $2 (still-firing cap seconds), $4 (lookback seconds), $5 (minimum
// firings) and $6 (non-source reasons).
const oneOffAlertTypesSQL = `
	SELECT e.source, lower(trim(e.aggregation_key)) AS alert
	FROM events e
	WHERE e.cloud_account_id = $1 AND e.created_at >= now() - make_interval(secs => $4)
	  AND e.starts_at < now() - make_interval(secs => $2)
	  AND lower(trim(e.aggregation_key)) IN (SELECT alert FROM open_alerts)
	GROUP BY 1, 2
	HAVING count(*) >= $5
	   AND count(*) FILTER (WHERE (e.ends_at IS NOT NULL OR e.status IN ('CLOSED', 'RESOLVED'))
	                          AND NOT EXISTS (SELECT 1 FROM event_history h
	                                          WHERE h.event_id = e.id AND h.change_type = 'status'
	                                            AND h.change_reason = ANY($6))) = 0`

// IncidentMember is one alert in an incident, as the Incidents tab shows it.
type IncidentMember struct {
	IncidentID  string    `db:"incident_id" json:"incident_id"`
	MemberKey   string    `db:"member_key" json:"member_key"`
	AlertName   string    `db:"alert_name" json:"alert_name"`
	Title       string    `db:"title" json:"title"`
	Subject     string    `db:"subject" json:"subject"`
	IsChronic   bool      `db:"is_chronic" json:"is_chronic"`
	FiringCount int       `db:"firing_count" json:"firing_count"`
	FirstSeenAt time.Time `db:"first_seen_at" json:"first_seen_at"`
	LastSeenAt  time.Time `db:"last_seen_at" json:"last_seen_at"`
	// MergedFromIncidentID is the merged incident this alert came in with, empty when it
	// joined this incident directly.
	MergedFromIncidentID string `db:"merged_from_incident_id" json:"merged_from_incident_id"`
	// The rest comes from the member's highest-scored firing: the event to open, its
	// score and priority, where it fired, and whether it has a finished investigation.
	// Empty when that firing is not scored yet or is gone.
	EventID      string `db:"-" json:"event_id"`
	Score        *int   `db:"-" json:"score"`
	Priority     string `db:"-" json:"priority"`
	Workload     string `db:"-" json:"workload"`
	Namespace    string `db:"-" json:"namespace"`
	Investigated bool   `db:"-" json:"investigated"`
}

// IncidentSummary is one row of the Incidents tab.
type IncidentSummary struct {
	ID             string           `db:"id" json:"id"`
	CloudAccountID string           `db:"cloud_account_id" json:"cloud_account_id"`
	Status         string           `db:"status" json:"status"`
	Title          string           `db:"title" json:"title"`
	StartedAt      time.Time        `db:"started_at" json:"started_at"`
	ClosedAt       *time.Time       `db:"closed_at" json:"closed_at"`
	Analysis       *json.RawMessage `db:"analysis" json:"analysis"`
	// Priority is the highest of the non-chronic members the analysis proved part of
	// this problem, or of all non-chronic members when it proved none (or has not run):
	// an alert the analysis did not tie to the problem must not raise it. PriorityBasis
	// says which, and PriorityMemberKey names the member that sets it. All three are
	// empty when no such member has a score. Workload and Namespace are that member's,
	// or the first member's when none is scored.
	Score             *int             `db:"-" json:"score"`
	Priority          string           `db:"-" json:"priority"`
	PriorityMemberKey string           `db:"-" json:"priority_member_key"`
	PriorityBasis     string           `db:"-" json:"priority_basis"`
	Workload          string           `db:"-" json:"workload"`
	Namespace         string           `db:"-" json:"namespace"`
	LastSeenAt        *time.Time       `db:"-" json:"last_seen_at"`
	Members           []IncidentMember `db:"-" json:"members"`
	// MergedFrom names the incidents an agent found to be this same problem.
	MergedFrom []IncidentMergedFrom `db:"-" json:"merged_from"`
}

// Values of IncidentSummary.PriorityBasis.
const (
	IncidentPriorityFromProven  = "proven"
	IncidentPriorityFromMembers = "members"
)

// IncidentMergedFrom is one incident merged into another, and why.
type IncidentMergedFrom struct {
	ID       string    `db:"id" json:"id"`
	Title    string    `db:"title" json:"title"`
	Reason   string    `db:"reason" json:"reason"`
	MergedAt time.Time `db:"merged_at" json:"merged_at"`
}

// IncidentListParams filters and orders the Incidents tab. Empty AccountIDs means every
// account of the tenant. Start and End keep incidents that were open at any point in
// the window. Status is "open", "closed" or empty for both. Sort is "priority" (the
// default: most urgent first, open before closed, then newest) or "recent".
type IncidentListParams struct {
	AccountIDs []string
	// IDs narrows the list to these incidents; empty means all.
	IDs        []string
	Start, End *time.Time
	Status     string
	Priorities []string
	Search     string
	Sort       string
	Limit      int
	Offset     int
}

// IncidentList is one page of incidents. Total counts every incident that matches; the
// open and closed counts ignore the status filter, so the tab can show both.
type IncidentList struct {
	Incidents   []IncidentSummary `json:"incidents"`
	Total       int               `json:"total"`
	OpenCount   int               `json:"open_count"`
	ClosedCount int               `json:"closed_count"`
}

// incidentListScanCap bounds the incidents read for one list. Priority is computed from
// live scores, so filtering and sorting by it happens after the read; a day holds tens
// of incidents, so the cap only matters for a very wide window.
const incidentListScanCap = 2000

// ListIncidents returns one page of the tenant's incidents with their members. The
// tenant always filters.
func ListIncidents(ctx context.Context, db sqlx.ExtContext, tenantID string, p IncidentListParams) (IncidentList, error) {
	out := IncidentList{Incidents: []IncidentSummary{}}
	if p.Limit <= 0 || p.Limit > 200 {
		p.Limit = 50
	}
	if p.Offset < 0 {
		p.Offset = 0
	}
	var incidents []IncidentSummary
	if err := sqlx.SelectContext(ctx, db, &incidents, `
		SELECT id, cloud_account_id, status, title, started_at, closed_at, analysis
		FROM incidents
		WHERE tenant = $1 AND status <> 'merged'
		  AND (coalesce(cardinality($2::uuid[]), 0) = 0 OR cloud_account_id = ANY($2::uuid[]))
		  AND ($3::timestamp IS NULL OR started_at <= $3::timestamp)
		  AND ($4::timestamp IS NULL OR closed_at IS NULL OR closed_at >= $4::timestamp)
		  AND (coalesce(cardinality($6::uuid[]), 0) = 0 OR id = ANY($6::uuid[]))
		ORDER BY started_at DESC LIMIT $5`,
		tenantID, pq.Array(p.AccountIDs), utcPtr(p.End), utcPtr(p.Start), incidentListScanCap, pq.Array(p.IDs)); err != nil {
		return out, fmt.Errorf("failed to list incidents: %w", err)
	}
	if len(incidents) == incidentListScanCap {
		slog.WarnContext(ctx, "Incident list hit its read cap; older incidents in the window are left out", "tenant_id", tenantID, "cap", incidentListScanCap)
	}
	if len(incidents) == 0 {
		return out, nil
	}
	if err := attachIncidentMembers(ctx, db, incidents); err != nil {
		return out, err
	}

	search := strings.ToLower(strings.TrimSpace(p.Search))
	wanted := make(map[string]bool, len(p.Priorities))
	for _, pr := range p.Priorities {
		wanted[strings.ToUpper(strings.TrimSpace(pr))] = true
	}
	matched := incidents[:0]
	for _, inc := range incidents {
		if search != "" && !incidentMatches(inc, search) {
			continue
		}
		if len(wanted) > 0 && !wanted[inc.Priority] {
			continue
		}
		if incidentIsOpen(inc.Status) {
			out.OpenCount++
		} else {
			out.ClosedCount++
		}
		if (p.Status == "open" && !incidentIsOpen(inc.Status)) || (p.Status == "closed" && incidentIsOpen(inc.Status)) {
			continue
		}
		matched = append(matched, inc)
	}
	if p.Sort != "recent" {
		// The read is newest first, so a stable sort keeps that order inside a band.
		sort.SliceStable(matched, func(a, b int) bool {
			ra, rb := priorityRank(matched[a].Priority), priorityRank(matched[b].Priority)
			if ra != rb {
				return ra < rb
			}
			oa, ob := incidentIsOpen(matched[a].Status), incidentIsOpen(matched[b].Status)
			return oa && !ob
		})
	}
	out.Total = len(matched)
	if p.Offset >= len(matched) {
		return out, nil
	}
	page := matched[p.Offset:min(p.Offset+p.Limit, len(matched))]
	if err := attachMergedFrom(ctx, db, page); err != nil {
		return out, err
	}
	out.Incidents = page
	return out, nil
}

// attachIncidentMembers loads each incident's members with their peak firing, and sets
// the incident's priority, workload and last firing from them.
func attachIncidentMembers(ctx context.Context, db sqlx.ExtContext, incidents []IncidentSummary) error {
	ids := make([]string, len(incidents))
	index := make(map[string]int, len(incidents))
	for i := range incidents {
		ids[i], index[incidents[i].ID] = incidents[i].ID, i
		incidents[i].Members = []IncidentMember{}
		incidents[i].MergedFrom = []IncidentMergedFrom{}
	}
	var rows []struct {
		IncidentMember
		PeakEventID  *string `db:"peak_event_id"`
		PeakScore    *int    `db:"computed_score"`
		PeakFactors  []byte  `db:"score_factors"`
		Namespace    *string `db:"subject_namespace"`
		Investigated bool    `db:"investigated"`
	}
	if err := sqlx.SelectContext(ctx, db, &rows, `
		SELECT m.incident_id, m.member_key, coalesce(m.alert_name, '') AS alert_name, coalesce(m.title, '') AS title,
		       coalesce(m.subject, '') AS subject, m.is_chronic, m.firing_count, m.first_seen_at, m.last_seen_at,
		       coalesce(m.merged_from_incident_id::text, '') AS merged_from_incident_id,
		       e.id AS peak_event_id, e.computed_score, e.score_factors, e.subject_namespace,
		       coalesce(e.id IS NOT NULL AND EXISTS (
		           SELECT 1 FROM event_log_analysis ela
		           WHERE ela.event_fingerprint = e.fingerprint AND ela.cloud_account_id = e.cloud_account_id
		             AND ela.event_aggregation_key = e.aggregation_key
		             AND ela.analysis_type = 'investigation' AND ela.status = 'COMPLETED'), false) AS investigated
		FROM incident_members m LEFT JOIN events e ON e.id = m.peak_event_id
		WHERE m.incident_id = ANY($1::uuid[]) ORDER BY m.first_seen_at`, pq.Array(ids)); err != nil {
		return fmt.Errorf("failed to list incident members: %w", err)
	}
	for _, row := range rows {
		m := row.IncidentMember
		m.EventID, m.Namespace, m.Investigated = deref(row.PeakEventID), deref(row.Namespace), row.Investigated
		m.Workload = memberWorkload(m.MemberKey)
		if parts := strings.Split(m.MemberKey, "|"); m.Namespace == "" && len(parts) >= 3 {
			m.Namespace = parts[len(parts)-2]
		}
		if row.PeakScore != nil {
			score := storedIncidentScore(*row.PeakScore, row.PeakFactors)
			m.Score, m.Priority = &score, scoreToPriority(score)
		}
		inc := &incidents[index[m.IncidentID]]
		inc.Members = append(inc.Members, m)
		if inc.LastSeenAt == nil || m.LastSeenAt.After(*inc.LastSeenAt) {
			seen := m.LastSeenAt
			inc.LastSeenAt = &seen
		}
	}
	for i := range incidents {
		inc := &incidents[i]
		proven := provenMemberKeys(inc.Analysis)
		inc.PriorityBasis = IncidentPriorityFromMembers
		if hasScoredMember(inc.Members, proven) {
			inc.PriorityBasis = IncidentPriorityFromProven
		}
		for _, m := range inc.Members {
			if m.Score == nil || m.IsChronic || (inc.PriorityBasis == IncidentPriorityFromProven && !proven[m.MemberKey]) {
				continue
			}
			if inc.Score == nil || *m.Score > *inc.Score {
				inc.Score, inc.Priority, inc.PriorityMemberKey = m.Score, m.Priority, m.MemberKey
				inc.Workload, inc.Namespace = m.Workload, m.Namespace
			}
		}
		if inc.PriorityMemberKey == "" {
			inc.PriorityBasis = ""
			if len(inc.Members) > 0 {
				inc.Workload, inc.Namespace = inc.Members[0].Workload, inc.Members[0].Namespace
			}
		}
	}
	return nil
}

// provenMemberKeys names the members the incident's analysis found to be this problem.
func provenMemberKeys(raw *json.RawMessage) map[string]bool {
	if raw == nil {
		return nil
	}
	var a IncidentAnalysis
	if json.Unmarshal(*raw, &a) != nil {
		return nil
	}
	out := map[string]bool{}
	for _, m := range a.Members {
		if m.Verdict == incidentVerdictProven {
			out[m.MemberKey] = true
		}
	}
	return out
}

// hasScoredMember reports whether one of keys is a scored, non-chronic member, i.e.
// whether those members alone can set a priority.
func hasScoredMember(members []IncidentMember, keys map[string]bool) bool {
	for _, m := range members {
		if keys[m.MemberKey] && m.Score != nil && !m.IsChronic {
			return true
		}
	}
	return false
}

// utcPtr gives a window bound as the UTC wall time the incident columns store.
func utcPtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

func incidentMatches(inc IncidentSummary, search string) bool {
	if strings.Contains(strings.ToLower(inc.Title), search) {
		return true
	}
	for _, m := range inc.Members {
		for _, v := range []string{m.AlertName, m.Title, m.Subject, m.Workload, m.Namespace} {
			if strings.Contains(strings.ToLower(v), search) {
				return true
			}
		}
	}
	return false
}

// attachMergedFrom names the incidents merged into each incident on the page.
func attachMergedFrom(ctx context.Context, db sqlx.ExtContext, page []IncidentSummary) error {
	ids := make([]string, len(page))
	index := make(map[string]int, len(page))
	for i := range page {
		ids[i], index[page[i].ID] = page[i].ID, i
	}
	var merged []struct {
		IncidentMergedFrom
		Into string `db:"merged_into"`
	}
	if err := sqlx.SelectContext(ctx, db, &merged, `
		SELECT merged_into, id, title, coalesce(merge_reason, '') AS reason, coalesce(closed_at, updated_at) AS merged_at
		FROM incidents WHERE merged_into = ANY($1::uuid[]) ORDER BY started_at`, pq.Array(ids)); err != nil {
		return fmt.Errorf("failed to list merged incidents: %w", err)
	}
	for _, m := range merged {
		page[index[m.Into]].MergedFrom = append(page[index[m.Into]].MergedFrom, m.IncidentMergedFrom)
	}
	return nil
}

func incidentIsOpen(status string) bool {
	return status == "active" || status == "quiet" || status == "recovered"
}

func isNoRows(err error) bool { return errors.Is(err, sql.ErrNoRows) }

package reports

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"time"

	"nudgebee/services/internal/database/models"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// The daily events summary counts issues, not events. An issue is one alert
// fingerprint on one account. Whether it needs attention is decided by its
// newest event in the window: open status and a P0 or P1 rank. Resolving,
// snoozing or suppressing that event, or a mute catching the next firing,
// takes the issue out at once.
//
// An event that triage has not ranked yet and that arrived in the last few
// minutes is skipped when picking the newest event, so an issue whose latest
// firing is still being triaged keeps the rank of the one before it.

// Issue buckets. Every issue in the window lands in exactly one.
const (
	bucketNeed     = "need"     // newest event open, ranked P0 or P1
	bucketLow      = "low"      // newest event open, ranked P2 or P3
	bucketClosed   = "closed"   // newest event resolved, suppressed, snoozed or dropped
	bucketUnranked = "unranked" // newest event open, triage never ranked it
	bucketPending  = "pending"  // every event is still being triaged
	bucketOwn      = "own"      // on the product's own agent namespace
	bucketConfig   = "config"   // a configuration-change record, not an alert
)

const (
	attentionDayToday     = "today"
	attentionDayYesterday = "yesterday"

	// triageGrace is how long an unranked event is treated as still being
	// triaged rather than as triage having failed.
	triageGrace = 15 * time.Minute

	// attentionMaxRows guards the grouped count result. It grows with
	// accounts × alert types, not with events; past this the send stops with
	// a recorded reason instead of mailing a partial count.
	attentionMaxRows = 50000
)

// errAttentionTooLarge stops a send whose grouped counts outgrew
// attentionMaxRows, so a partial count is never mailed.
var errAttentionTooLarge = errors.New("issue counts too large to summarise")

// configChangeKeys are configuration-change records. The Troubleshoot views
// leave them out too.
var configChangeKeys = []string{"ConfigurationChange/KubernetesResource/Change"}

// closedStatuses take an issue out when its newest event has one of them.
var closedStatuses = []string{"RESOLVED", "SUPPRESSED", "SNOOZED", "DROPPED"}

// attentionScope is one tenant's window: the accounts to report on and the
// namespaces on each that belong to the product's own agent.
type attentionScope struct {
	TenantID   string
	AccountIDs []string
	Own        map[string][]string
	Now        time.Time
}

func (s attentionScope) ownArrays() (accounts, namespaces []string) {
	ids := make([]string, 0, len(s.Own))
	for id := range s.Own {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		for _, ns := range s.Own[id] {
			accounts = append(accounts, id)
			namespaces = append(namespaces, ns)
		}
	}
	return accounts, namespaces
}

// issuesCTE builds one row per issue per day from the window's events. Its
// arguments are $1 tenant, $2 window start, $3 window end, $4 today's start,
// $5 account ids, $6 own-agent account ids, $7 own-agent namespaces (parallel
// to $6), $8 config-change keys, $9 triage grace cutoff, $10 closed statuses.
//
// Every per-issue field is taken from the same newest settled event: the
// array_aggs share one ORDER BY (with the id as tie-break) and one FILTER.
const issuesCTE = `
	own AS (
		SELECT * FROM unnest($6::uuid[], $7::text[]) AS o(account_id, namespace)
	),
	window_events AS (
		SELECT e.id, e.cloud_account_id AS account_id, e.fingerprint, e.created_at,
		       e.nb_status, e.computed_priority, e.aggregation_key, e.title,
		       CASE WHEN e.created_at > $4 THEN 'today' ELSE 'yesterday' END AS day,
		       COALESCE(e.aggregation_key = ANY($8::text[]), false) AS is_config,
		       EXISTS (SELECT 1 FROM own o
		               WHERE o.account_id = e.cloud_account_id AND o.namespace = e.subject_namespace) AS is_own,
		       NOT (e.computed_priority IS NULL AND e.created_at > $9) AS settled
		FROM events e
		WHERE e.tenant = $1
		  AND e.created_at > $2 AND e.created_at <= $3
		  AND e.cloud_account_id = ANY($5::uuid[])
	),
	issues AS (
		SELECT day, account_id, fingerprint,
		       bool_or(is_config) AS is_config,
		       bool_or(is_own) AS is_own,
		       bool_or(settled) AS settled,
		       count(*) AS events,
		       max(created_at) AS last_seen,
		       (array_agg(nb_status ORDER BY created_at DESC, id DESC) FILTER (WHERE settled))[1] AS status,
		       (array_agg(computed_priority ORDER BY created_at DESC, id DESC) FILTER (WHERE settled))[1] AS rank,
		       (array_agg(id ORDER BY created_at DESC, id DESC) FILTER (WHERE settled))[1] AS event_id,
		       (array_agg(title ORDER BY created_at DESC, id DESC) FILTER (WHERE settled))[1] AS title,
		       (array_agg(aggregation_key ORDER BY created_at DESC, id DESC))[1] AS aggregation_key
		FROM window_events
		GROUP BY day, account_id, fingerprint
	),
	classified AS (
		SELECT *,
		       CASE
		           WHEN is_config THEN 'config'
		           WHEN is_own THEN 'own'
		           WHEN NOT settled THEN 'pending'
		           WHEN status = ANY($10::text[]) THEN 'closed'
		           WHEN rank IS NULL THEN 'unranked'
		           WHEN rank IN ('P0', 'P1') THEN 'need'
		           ELSE 'low'
		       END AS bucket
		FROM issues
	),
	-- When the alert first fired, from its newest event's chain record. Only
	-- issues that need attention show it, so only they pay for the lookup.
	bucketed AS (
		SELECT c.*,
		       CASE WHEN c.bucket = 'need' THEN (
		           SELECT ed.absolute_first_seen_at FROM event_duplicates ed
		           WHERE ed.event_id = c.event_id AND ed.cloud_account_id = c.account_id
		       ) END AS first_seen
		FROM classified c
	)`

const attentionCountsSQL = `WITH` + issuesCTE + `
	SELECT day, account_id, bucket,
	       CASE WHEN bucket = 'need' THEN rank END AS rank,
	       CASE WHEN bucket IN ('need', 'low') THEN COALESCE(aggregation_key, '') ELSE '' END AS aggregation_key,
	       count(*) AS issues,
	       sum(events) AS events,
	       count(*) FILTER (WHERE first_seen IS NULL OR first_seen > $4) AS new_issues
	FROM bucketed
	GROUP BY 1, 2, 3, 4, 5`

// attentionDetailSQL lists the issues needing attention on the given accounts
// today, at most $12 per account: P0 first, then the most active. $11 is the
// accounts to list.
const attentionDetailSQL = `WITH` + issuesCTE + `
	SELECT account_id, fingerprint, event_id, title, rank, events, first_seen, last_seen
	FROM (
		SELECT *, row_number() OVER (
			PARTITION BY account_id
			ORDER BY CASE rank WHEN 'P0' THEN 0 ELSE 1 END, events DESC, last_seen DESC, fingerprint
		) AS rn
		FROM bucketed
		WHERE day = 'today' AND bucket = 'need' AND account_id = ANY($11::uuid[])
	) ranked
	WHERE rn <= $12
	ORDER BY account_id, rn`

// attentionCountRow is one group of issues: a day, an account, a bucket, and
// for issues that count, their rank and alert type.
type attentionCountRow struct {
	Day            string         `db:"day"`
	AccountID      string         `db:"account_id"`
	Bucket         string         `db:"bucket"`
	Rank           sql.NullString `db:"rank"`
	AggregationKey string         `db:"aggregation_key"`
	Issues         int            `db:"issues"`
	Events         int            `db:"events"`
	NewIssues      int            `db:"new_issues"`
}

// attentionIssueRow is one issue that needs attention, as the email lists it.
type attentionIssueRow struct {
	AccountID   string         `db:"account_id"`
	Fingerprint sql.NullString `db:"fingerprint"`
	EventID     string         `db:"event_id"`
	Title       sql.NullString `db:"title"`
	Rank        string         `db:"rank"`
	Events      int            `db:"events"`
	FirstSeen   sql.NullTime   `db:"first_seen"`
	LastSeen    time.Time      `db:"last_seen"`
}

func (s attentionScope) args() []interface{} {
	now := s.Now.UTC()
	todayStart := now.Add(-24 * time.Hour)
	ownAccounts, ownNamespaces := s.ownArrays()
	return []interface{}{
		s.TenantID,
		now.Add(-48 * time.Hour),
		now,
		todayStart,
		pq.Array(s.AccountIDs),
		pq.Array(ownAccounts),
		pq.Array(ownNamespaces),
		pq.Array(configChangeKeys),
		now.Add(-triageGrace),
		pq.Array(closedStatuses),
	}
}

// queryAttentionCounts returns the issue counts for today and yesterday. An
// issue with no first-seen record counts as new, as the issue list marks it.
func queryAttentionCounts(db *sqlx.DB, s attentionScope) ([]attentionCountRow, error) {
	if len(s.AccountIDs) == 0 {
		return nil, nil
	}
	rows := []attentionCountRow{}
	if err := db.Select(&rows, attentionCountsSQL, s.args()...); err != nil {
		return nil, fmt.Errorf("counting issues: %w", err)
	}
	if len(rows) > attentionMaxRows {
		return nil, errAttentionTooLarge
	}
	return rows, nil
}

// queryAttentionDetail returns up to perAccount issues needing attention on
// each of the given accounts.
func queryAttentionDetail(db *sqlx.DB, s attentionScope, accounts []string, perAccount int) ([]attentionIssueRow, error) {
	if len(accounts) == 0 || perAccount <= 0 {
		return nil, nil
	}
	rows := []attentionIssueRow{}
	args := append(s.args(), pq.Array(accounts), perAccount)
	if err := db.Select(&rows, attentionDetailSQL, args...); err != nil {
		return nil, fmt.Errorf("listing issues: %w", err)
	}
	return rows, nil
}

// buildEventsAttention counts the tenant's issues and arranges them into the
// email's data.
func buildEventsAttention(db *sqlx.DB, tenant models.Tenant, accounts []attentionAccountInfo, own map[string][]string, now time.Time, baseURL, brand string) (AttentionPayload, error) {
	ids := make([]string, len(accounts))
	for i, a := range accounts {
		ids[i] = a.ID
	}
	scope := attentionScope{TenantID: tenant.Id, AccountIDs: ids, Own: own, Now: now}
	rows, err := queryAttentionCounts(db, scope)
	if err != nil {
		return AttentionPayload{}, err
	}
	plan := planAttention(rows, accounts, now, baseURL)
	issues, err := queryAttentionDetail(db, scope, plan.detail, attentionIssueRows)
	if err != nil {
		return AttentionPayload{}, err
	}
	return plan.attach(issues, brand, tenant.Name, now), nil
}

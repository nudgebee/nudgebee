package events

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// An alert's playbook is updated by folding into it what one investigation run or one person's chat follow-up
// found. Each such update is a row of event_log_analysis with analysis_type playbook_fold, one per source, holding
// its state as JSON in analysis. Like a planning request, the row is never IN_PROGRESS (stuck-analysis recovery
// restarts every IN_PROGRESS row as an investigation) and never FAILED (the weekly digest counts FAILED rows as
// failed events): status is always COMPLETED and the state lives in the JSON. Its summary holds the playbook as it
// stood after the fold, so the rows of an alert are the playbook's history.

// AnalysisTypePlaybookFold is one playbook update's row.
const AnalysisTypePlaybookFold EventAnalysisType = "playbook_fold"

// Fold states.
const (
	FoldQueued  = "queued"
	FoldClaimed = "claimed"
	FoldDone    = "done"
	FoldSkipped = "skipped"
	FoldFailed  = "failed"
)

// Fold sources.
const (
	FoldSourceRun  = "run"
	FoldSourceChat = "chat"
	// FoldSourceVote is a person's thumbs-down on an investigation, with what they wrote.
	FoldSourceVote = "vote"
)

const (
	// FoldMaxQueuedPerKey bounds the backlog of one alert; a source beyond it is recorded as skipped.
	FoldMaxQueuedPerKey = 50
	// FoldClaimLease is how long a claimed row is left alone before it is taken again (its worker is gone).
	FoldClaimLease = 10 * time.Minute
	// FoldStaleAfter is how long a source may wait before it is dropped as stale.
	FoldStaleAfter = 24 * time.Hour
)

// PlaybookFold is one update's row. Its JSON fields are the row's analysis.
type PlaybookFold struct {
	Id        string `db:"id" json:"-"`
	EventId   string `db:"event_id" json:"-"`
	AccountId string `db:"account_id" json:"-"`
	Raw       []byte `db:"analysis" json:"-"`

	State  string `json:"state"`
	Reason string `json:"reason,omitempty"`
	Source string `json:"source"`
	// SourceId is the investigation's message for a run, the person's message for a chat follow-up, and
	// "vote:<feedback id>:<updated unix>" for a vote (a changed vote is a new source).
	SourceId string `json:"source_id"`
	// About is the investigation's message a vote is about.
	About          string `json:"about,omitempty"`
	ConversationId string `json:"conversation_id,omitempty"`
	// Key is the playbook's key: the alert's aggregation key, trimmed and lower-cased.
	Key      string `json:"key"`
	Workload string `json:"workload,omitempty"`
	Arm      string `json:"arm,omitempty"`

	EnqueuedAt    time.Time  `json:"enqueued_at"`
	ClaimToken    string     `json:"claim_token,omitempty"`
	ClaimedAt     *time.Time `json:"claimed_at,omitempty"`
	Attempts      int        `json:"attempts,omitempty"`
	NextAttemptAt *time.Time `json:"next_attempt_at,omitempty"`
	FinishedAt    *time.Time `json:"finished_at,omitempty"`

	DocVersionAfter int             `json:"doc_version_after,omitempty"`
	WriterOutput    json.RawMessage `json:"writer_output,omitempty"`
	AppliedOps      json.RawMessage `json:"applied_ops,omitempty"`
	// Counted is the findings whose counters this fold moved, as "<finding id>:<confirm|contradict>": a finding's
	// counters move at most once per event, whatever number of runs that event had.
	Counted []string `json:"counted,omitempty"`
	Evicted []string `json:"evicted,omitempty"`
}

// PlaybookKey is an aggregation key as a playbook key.
func PlaybookKey(aggregationKey string) string {
	return strings.ToLower(strings.TrimSpace(aggregationKey))
}

// The fields of a fold row's JSON, each read through the exact expression the playbook_fold indexes are built on (so
// the planner can use them). The CASE keeps the cast off every other row: their analysis is plain text.
const (
	foldKey           = `(CASE WHEN a.analysis_type = 'playbook_fold' THEN (a.analysis::jsonb) ->> 'key' END)`
	foldState         = `(CASE WHEN a.analysis_type = 'playbook_fold' THEN (a.analysis::jsonb) ->> 'state' END)`
	foldSourceId      = `(CASE WHEN a.analysis_type = 'playbook_fold' THEN (a.analysis::jsonb) ->> 'source_id' END)`
	foldNextAttemptAt = `(CASE WHEN a.analysis_type = 'playbook_fold' THEN (a.analysis::jsonb) ->> 'next_attempt_at' END)`
	foldClaimedAt     = `(CASE WHEN a.analysis_type = 'playbook_fold' THEN (a.analysis::jsonb) ->> 'claimed_at' END)`
	foldClaimToken    = `(CASE WHEN a.analysis_type = 'playbook_fold' THEN (a.analysis::jsonb) ->> 'claim_token' END)`
)

const foldColumns = `a.id, a.event_id::text AS event_id, a.cloud_account_id::text AS account_id, a.analysis`

const foldOfType = `a.analysis_type = 'playbook_fold' AND a.status = 'COMPLETED'`

func decodeFolds(rows []PlaybookFold) []PlaybookFold {
	out := rows[:0]
	for i := range rows {
		raw := rows[i].Raw
		if err := json.Unmarshal(raw, &rows[i]); err != nil {
			// Only this package writes these rows; one that is not JSON is skipped, never fails the queue.
			continue
		}
		rows[i].Raw = raw
		out = append(out, rows[i])
	}
	return out
}

// EnqueuePlaybookFold records a fold for its source unless one is queued, claimed or done for it (a failed or
// skipped one does not stop a new attempt). It reports whether it recorded one. The event's fingerprint and
// aggregation key come from the event row, on accountId only. A source beyond the alert's backlog bound is recorded
// as skipped.
func EnqueuePlaybookFold(ctx context.Context, db *sqlx.DB, accountId, eventId string, fold PlaybookFold) (bool, error) {
	if fold.SourceId == "" || fold.Key == "" {
		return false, errors.New("EnqueuePlaybookFold: source and key are required")
	}
	fold.State = FoldQueued
	if fold.EnqueuedAt.IsZero() {
		fold.EnqueuedAt = time.Now().UTC()
	}
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("EnqueuePlaybookFold: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, "playbook_fold:"+fold.SourceId); err != nil {
		return false, fmt.Errorf("EnqueuePlaybookFold: lock: %w", err)
	}
	var exists bool
	if err := tx.GetContext(ctx, &exists, `SELECT EXISTS (SELECT 1 FROM event_log_analysis a
		 WHERE a.analysis_type = 'playbook_fold' AND `+foldSourceId+` = $1
		   AND `+foldState+` IN ('queued', 'claimed', 'done'))`, fold.SourceId); err != nil {
		return false, fmt.Errorf("EnqueuePlaybookFold: existing: %w", err)
	}
	if exists {
		return false, nil
	}
	var queued int
	if err := tx.GetContext(ctx, &queued, `SELECT count(*) FROM event_log_analysis a
		 WHERE a.analysis_type = 'playbook_fold' AND a.cloud_account_id = $1::uuid
		   AND `+foldKey+` = $2 AND `+foldState+` = 'queued'`, accountId, fold.Key); err != nil {
		return false, fmt.Errorf("EnqueuePlaybookFold: backlog: %w", err)
	}
	if queued >= FoldMaxQueuedPerKey {
		now := time.Now().UTC()
		fold.State, fold.Reason, fold.FinishedAt = FoldSkipped, "backlog", &now
	}
	data, err := json.Marshal(fold)
	if err != nil {
		return false, fmt.Errorf("EnqueuePlaybookFold: %w", err)
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO event_log_analysis (event_id, event_fingerprint, analysis, status, cloud_account_id, event_aggregation_key, analysis_type)
		SELECT e.id, COALESCE(NULLIF(e.fingerprint, ''), e.id::text), $3, 'COMPLETED', e.cloud_account_id, COALESCE(e.aggregation_key, ''), $4
		  FROM events e WHERE e.id = $1 AND e.cloud_account_id = $2::uuid`, eventId, accountId, string(data), AnalysisTypePlaybookFold)
	n, err := affected(res, err)
	if err != nil {
		return false, fmt.Errorf("EnqueuePlaybookFold: insert: %w", err)
	}
	if n == 0 {
		return false, errors.New("EnqueuePlaybookFold: event not found")
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("EnqueuePlaybookFold: commit: %w", err)
	}
	return fold.State == FoldQueued, nil
}

// PlaybookKeyRef names one alert's playbook.
type PlaybookKeyRef struct {
	AccountId string `db:"account_id"`
	Key       string `db:"key"`
}

// foldDue is a fold row that can be taken now: queued and past its retry wait, or claimed by a worker that is gone.
// Its first condition is the predicate of the queue's partial index (idx_event_log_analysis_playbook_fold_due), so the
// scan reads only waiting and claimed rows, not their history.
func foldDue() string {
	return foldState + ` IN ('queued', 'claimed') AND ((` + foldState + ` = 'queued' AND (` + foldNextAttemptAt + ` IS NULL OR (` + foldNextAttemptAt + `)::timestamptz <= NOW()))
		OR (` + foldState + ` = 'claimed' AND (` + foldClaimedAt + `)::timestamptz < NOW() - $1::interval))`
}

// DuePlaybookKeys are at most limit alerts with a fold that can be taken now, the longest waiting first.
func DuePlaybookKeys(ctx context.Context, db *sqlx.DB, limit int) ([]PlaybookKeyRef, error) {
	var keys []PlaybookKeyRef
	if err := db.SelectContext(ctx, &keys, `SELECT a.cloud_account_id::text AS account_id, `+foldKey+` AS key
		 FROM event_log_analysis a
		 WHERE `+foldOfType+` AND `+foldDue()+`
		 GROUP BY 1, 2 ORDER BY min(a.recorded_at) LIMIT $2`, leaseInterval(), limit); err != nil {
		return nil, fmt.Errorf("DuePlaybookKeys: %w", err)
	}
	return keys, nil
}

func leaseInterval() string { return fmt.Sprintf("%d seconds", int(FoldClaimLease.Seconds())) }

// ClaimPlaybookFolds takes at most limit due folds of one alert, oldest first, under a new claim token, and returns
// them with the token. Rows another worker holds are skipped.
func ClaimPlaybookFolds(ctx context.Context, db *sqlx.DB, ref PlaybookKeyRef, limit int) ([]PlaybookFold, string, error) {
	token := uuid.NewString()
	now := time.Now().UTC()
	patch, err := json.Marshal(map[string]any{"state": FoldClaimed, "claim_token": token, "claimed_at": now})
	if err != nil {
		return nil, "", err
	}
	var rows []PlaybookFold
	if err := db.SelectContext(ctx, &rows, `WITH due AS (
		SELECT a.id FROM event_log_analysis a
		 WHERE `+foldOfType+` AND a.cloud_account_id = $2::uuid AND `+foldKey+` = $3 AND `+foldDue()+`
		 ORDER BY a.recorded_at LIMIT $4 FOR UPDATE SKIP LOCKED)
		UPDATE event_log_analysis a SET analysis = ((a.analysis::jsonb) || $5::jsonb)::text, updated_at = NOW()
		  FROM due WHERE a.id = due.id
		RETURNING `+foldColumns, leaseInterval(), ref.AccountId, ref.Key, limit, string(patch)); err != nil {
		return nil, "", fmt.Errorf("ClaimPlaybookFolds: %w", err)
	}
	return decodeFolds(rows), token, nil
}

// ReleasePlaybookFolds puts claimed folds back in the queue (patch merged, e.g. attempts and next_attempt_at),
// only while they are still held under token.
func ReleasePlaybookFolds(ctx context.Context, db sqlx.ExecerContext, ids []string, token string, patch map[string]any) error {
	if len(ids) == 0 {
		return nil
	}
	merged := map[string]any{"state": FoldQueued, "claim_token": "", "claimed_at": nil}
	for k, v := range patch {
		merged[k] = v
	}
	data, err := json.Marshal(merged)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE event_log_analysis a SET analysis = ((a.analysis::jsonb) || $3::jsonb)::text, updated_at = NOW()
		 WHERE a.id = ANY($1::uuid[]) AND `+foldOfType+` AND `+foldClaimToken+` = $2`, pq.Array(ids), token, string(data))
	if err != nil {
		return fmt.Errorf("ReleasePlaybookFolds: %w", err)
	}
	return nil
}

// FinishPlaybookFold ends one claimed fold: its JSON patched (state, reason, writer output, ...) and, when done,
// its summary set to the playbook as it stood after it. It reports false when the row is no longer held under
// token, so the caller's transaction must roll back.
func FinishPlaybookFold(ctx context.Context, tx sqlx.ExecerContext, id, token string, patch map[string]any, summary *string) (bool, error) {
	data, err := json.Marshal(patch)
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `UPDATE event_log_analysis a SET analysis = ((a.analysis::jsonb) || $3::jsonb)::text,
		 summary = COALESCE($4, a.summary), updated_at = NOW()
		 WHERE a.id = $1 AND `+foldOfType+` AND `+foldClaimToken+` = $2 AND `+foldState+` = 'claimed'`,
		id, token, string(data), summary)
	n, err := affected(res, err)
	return n == 1, err
}

// SkipStalePlaybookFolds drops folds that are still queued or claimed after FoldStaleAfter (a source that cannot be
// folded, or whose worker keeps dying, is not retried forever), and reports how many.
func SkipStalePlaybookFolds(ctx context.Context, db *sqlx.DB) (int64, error) {
	now := time.Now().UTC()
	data, err := json.Marshal(map[string]any{"state": FoldSkipped, "reason": "stale", "finished_at": now})
	if err != nil {
		return 0, err
	}
	res, err := db.ExecContext(ctx, `UPDATE event_log_analysis a SET analysis = ((a.analysis::jsonb) || $1::jsonb)::text, updated_at = NOW()
		 WHERE `+foldOfType+` AND `+foldState+` IN ('queued', 'claimed') AND a.recorded_at < NOW() - $2::interval`,
		string(data), fmt.Sprintf("%d seconds", int(FoldStaleAfter.Seconds())))
	return affected(res, err)
}

// CountedForEvents is, per event, the "<finding id>:<kind>" entries done folds of the alert already counted.
func CountedForEvents(ctx context.Context, db sqlx.QueryerContext, ref PlaybookKeyRef, eventIds []string) (map[string]map[string]bool, error) {
	out := map[string]map[string]bool{}
	if len(eventIds) == 0 {
		return out, nil
	}
	var rows []struct {
		EventId string         `db:"event_id"`
		Counted sql.NullString `db:"counted"`
	}
	if err := sqlx.SelectContext(ctx, db, &rows, `SELECT a.event_id::text AS event_id, (CASE WHEN a.analysis_type = 'playbook_fold' THEN (a.analysis::jsonb) -> 'counted' END)::text AS counted
		 FROM event_log_analysis a
		 WHERE `+foldOfType+` AND a.cloud_account_id = $1::uuid AND `+foldKey+` = $2 AND `+foldState+` = 'done'
		   AND a.event_id = ANY($3::uuid[])`, ref.AccountId, ref.Key, pq.Array(eventIds)); err != nil {
		return nil, fmt.Errorf("CountedForEvents: %w", err)
	}
	for _, r := range rows {
		if !r.Counted.Valid {
			continue
		}
		var entries []string
		if err := json.Unmarshal([]byte(r.Counted.String), &entries); err != nil {
			continue
		}
		if out[r.EventId] == nil {
			out[r.EventId] = map[string]bool{}
		}
		for _, e := range entries {
			out[r.EventId][e] = true
		}
	}
	return out, nil
}

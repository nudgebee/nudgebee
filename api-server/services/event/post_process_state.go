package event

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
)

// Post-processing state (#43441). Triage, investigation and notifications for a
// new event run off one event_post_process message, which is lost when it
// expires (1h), the broker restarts, or the consumer cannot load the event.
// event_post_process_state is the record that the work is still owed:
// InsertEvent writes a row in the same statement as the event, the consumer
// claims it before running the pipeline and marks it done after, and
// RecoverPostProcess re-drives rows that are ready but not done.
//
// All times are compared by the database (timestamptz, now()), never by this
// process.
const (
	// A ready row not done after this long was lost: the normal path is seconds.
	postProcessPendingAge = 10 * time.Minute
	// A worker's claim. PostProcessEvent takes seconds (investigations are only
	// enqueued), so a claim older than this belongs to a worker that died.
	postProcessClaimLease = 5 * time.Minute
	// Minimum gap between two re-publishes of one row, so a backed-up queue is
	// not sent another copy on every run.
	postProcessRedriveGap = 30 * time.Minute
	// Claims after which an event is given up on: one that fails this often
	// (a load that keeps failing, a worker that keeps dying) will not succeed.
	postProcessMaxClaims = 5
	// Bounds one recovery run; the rest wait for the next tick.
	postProcessRecoveryBatch = 200
	// Done rows are kept this long so a late duplicate message is recognised.
	// It must stay above the post-process message expiry (1h).
	postProcessDoneRetention = 7 * 24 * time.Hour
)

// ErrEventUnavailable marks a post-process run that could not read its event.
// Nothing after triage runs, and the claim is released for the sweep to retry.
var ErrEventUnavailable = errors.New("event could not be read for post-processing")

// PostProcessClaim is the outcome of ClaimPostProcess.
type PostProcessClaim struct {
	// Tracked is false for an event with no state row: one stored before the
	// table existed. It is post-processed as before, unguarded.
	Tracked bool
	// Claimed is true when this worker owns the run. A tracked event that is
	// not claimed is done, being run by another worker, or given up.
	Claimed bool
	// GaveUp is true when this claim went over postProcessMaxClaims; the row has
	// been marked done.
	GaveUp bool
	// Late is how long after the event became ready this run starts.
	Late time.Duration
}

func postProcessDB() (*database.DatabaseManager, error) {
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("event: failed to get database manager: %w", err)
	}
	return dbms, nil
}

// ClaimPostProcess claims the event's post-processing for this worker.
func ClaimPostProcess(ctx context.Context, eventID string) (PostProcessClaim, error) {
	dbms, err := postProcessDB()
	if err != nil {
		return PostProcessClaim{}, err
	}
	var (
		claims  int
		lateSec float64
	)
	err = dbms.Db.QueryRowContext(ctx,
		`UPDATE event_post_process_state
		 SET claimed_at = now(), claim_count = claim_count + 1
		 WHERE event_id = $1 AND done_at IS NULL
		   AND (claimed_at IS NULL OR claimed_at < now() - make_interval(secs => $2))
		 RETURNING claim_count, extract(epoch FROM now() - coalesce(ready_at, created_at))::float8`,
		eventID, postProcessClaimLease.Seconds()).Scan(&claims, &lateSec)
	if errors.Is(err, sql.ErrNoRows) {
		var exists bool
		if err := dbms.Db.QueryRowContext(ctx,
			`SELECT EXISTS (SELECT 1 FROM event_post_process_state WHERE event_id = $1)`, eventID).Scan(&exists); err != nil {
			return PostProcessClaim{}, fmt.Errorf("event: failed to read post-process state: %w", err)
		}
		return PostProcessClaim{Tracked: exists}, nil
	}
	if err != nil {
		return PostProcessClaim{}, fmt.Errorf("event: failed to claim post-processing: %w", err)
	}
	if claims > postProcessMaxClaims {
		if err := MarkPostProcessDone(ctx, eventID); err != nil {
			return PostProcessClaim{}, err
		}
		return PostProcessClaim{Tracked: true, GaveUp: true}, nil
	}
	return PostProcessClaim{Tracked: true, Claimed: true, Late: time.Duration(lateSec * float64(time.Second))}, nil
}

// RecordPostProcessLoadFailure counts a delivery whose event could not be loaded
// as an attempt, without claiming it, and gives the event up (marks it done)
// past postProcessMaxClaims. Without it an event that never loads would be
// re-published by the sweep forever. It reports whether the event was given up;
// an untracked or done event is left alone.
func RecordPostProcessLoadFailure(ctx context.Context, eventID string) (bool, error) {
	dbms, err := postProcessDB()
	if err != nil {
		return false, err
	}
	var claims int
	err = dbms.Db.QueryRowContext(ctx,
		`UPDATE event_post_process_state SET claim_count = claim_count + 1
		 WHERE event_id = $1 AND done_at IS NULL
		 RETURNING claim_count`, eventID).Scan(&claims)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("event: failed to record post-process load failure: %w", err)
	}
	if claims <= postProcessMaxClaims {
		return false, nil
	}
	return true, MarkPostProcessDone(ctx, eventID)
}

// ReleasePostProcess drops this worker's claim without marking the event done,
// so the recovery sweep runs it again.
func ReleasePostProcess(ctx context.Context, eventID string) error {
	return execPostProcessState(ctx, `UPDATE event_post_process_state SET claimed_at = NULL WHERE event_id = $1`, eventID)
}

// MarkPostProcessDone records that the event's post-processing ran.
func MarkPostProcessDone(ctx context.Context, eventID string) error {
	return execPostProcessState(ctx, `UPDATE event_post_process_state SET done_at = now() WHERE event_id = $1`, eventID)
}

// MarkPostProcessReady records that asynchronous enrichment has handed the
// event on. Until then the sweep leaves the row alone (see enrichmentWorstCase).
func MarkPostProcessReady(ctx context.Context, eventID string) error {
	return execPostProcessState(ctx,
		`UPDATE event_post_process_state SET ready_at = now() WHERE event_id = $1 AND ready_at IS NULL`, eventID)
}

func execPostProcessState(ctx context.Context, query, eventID string) error {
	dbms, err := postProcessDB()
	if err != nil {
		return err
	}
	if _, err := dbms.Db.ExecContext(ctx, query, eventID); err != nil {
		return fmt.Errorf("event: failed to update post-process state: %w", err)
	}
	return nil
}

// enrichmentWorstCase is how long asynchronous enrichment may legitimately hold
// an event before handing it to post-processing: every attempt running its full
// budget, plus the retry backoffs, plus slack. Past it the sweep stops waiting
// and post-processes the event without its enrichment, as the enrichment
// consumer's own fail-open would.
func enrichmentWorstCase() time.Duration {
	budget := time.Duration(config.Config.EventEnrichBudgetSeconds) * time.Second
	if budget <= 0 { // unbounded playbooks
		budget = 15 * time.Minute
	}
	attempts := max(config.Config.RabbitMqEventEnrichMaxAttempts, 1)
	return time.Duration(attempts)*(budget+enrichmentRetryBackoff) + postProcessPendingAge
}

// enrichmentRetryBackoff mirrors the enrichment consumer's backoff between attempts.
const enrichmentRetryBackoff = 15 * time.Second

// publishPostProcessRedrive is a seam so the sweep is testable without a broker.
var publishPostProcessRedrive = func(ctx context.Context, eventID string) error {
	return common.MqPublish(
		config.Config.RabbitMqEventPostProcessExchange,
		config.Config.RabbitMqEventPostProcessQueue,
		map[string]any{"event_id": eventID},
		common.MqPublishWithExpiration(1*time.Hour),
		common.MqPublishWithContext(ctx),
	)
}

// RecoverPostProcess re-publishes events whose post-processing is owed but was
// lost, and deletes old done rows. Called by the "Event Post-Process Recovery"
// cron job. Safe to run concurrently with itself and with the consumer: rows are
// picked with SKIP LOCKED and stamped redriven_at, and the consumer's claim runs
// each event once whichever copy of the message arrives first.
//
// A row whose enrichment is still running (ready_at NULL) is left alone until
// enrichmentWorstCase; then it is marked ready and re-driven, so the event is
// triaged and investigated without its enrichment rather than not at all.
func RecoverPostProcess(sc *security.RequestContext) error {
	ctx := sc.GetContext()
	dbms, err := postProcessDB()
	if err != nil {
		return err
	}

	if res, err := dbms.Db.ExecContext(ctx,
		`DELETE FROM event_post_process_state WHERE done_at < now() - make_interval(secs => $1)`,
		postProcessDoneRetention.Seconds()); err != nil {
		sc.GetLogger().Error("post-process recovery: failed to delete old done rows", "error", err)
	} else if n, _ := res.RowsAffected(); n > 0 {
		sc.GetLogger().Info("post-process recovery: deleted old done rows", "count", n)
	}

	var eventIDs []string
	err = dbms.Db.SelectContext(ctx, &eventIDs,
		`UPDATE event_post_process_state s
		 SET redriven_at = now(), ready_at = coalesce(s.ready_at, now())
		 WHERE s.event_id IN (
			SELECT event_id FROM event_post_process_state
			WHERE done_at IS NULL
			  AND (claimed_at IS NULL OR claimed_at < now() - make_interval(secs => $1))
			  AND (redriven_at IS NULL OR redriven_at < now() - make_interval(secs => $2))
			  AND (ready_at < now() - make_interval(secs => $3)
			       OR (ready_at IS NULL AND created_at < now() - make_interval(secs => $4)))
			ORDER BY created_at
			LIMIT $5
			FOR UPDATE SKIP LOCKED)
		 RETURNING s.event_id::text`,
		postProcessClaimLease.Seconds(), postProcessRedriveGap.Seconds(),
		postProcessPendingAge.Seconds(), enrichmentWorstCase().Seconds(), postProcessRecoveryBatch)
	if err != nil {
		return fmt.Errorf("event: failed to select lost post-processing: %w", err)
	}
	if len(eventIDs) == 0 {
		return nil
	}

	sc.GetLogger().Warn("post-process recovery: re-driving events whose post-processing was lost", "count", len(eventIDs))
	var failed int
	for _, id := range eventIDs {
		if err := publishPostProcessRedrive(ctx, id); err != nil {
			failed++
			sc.GetLogger().Error("post-process recovery: failed to re-publish", "event_id", id, "error", err)
		}
	}
	common.MetricsEventPostProcessState(ctx, "redriven", int64(len(eventIDs)-failed))
	sc.GetLogger().Info("post-process recovery: run complete", "redriven", len(eventIDs)-failed, "failed", failed)
	return nil
}

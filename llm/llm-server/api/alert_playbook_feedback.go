package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"

	"github.com/jmoiron/sqlx"

	"nudgebee/llm/common"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
	"nudgebee/llm/security/egressfilter"
)

// A person's thumbs-down on an investigation is learned from like a chat follow-up, behind its own flag: what they
// wrote can mark a finding of the playbook as confirmed or rejected by a person, quoted. A vote is not evidence: it
// never adds a finding, moves a counter or changes a note, and its stance does not protect the finding from eviction.
//
// The api-server saves the vote; the fold job picks up new ones each tick. A vote is folded once per version (a
// changed vote is a new source), and only when the event's investigation was queued for the playbook.

const alertPlaybookFeedbackFeature = "ALERT_PLAYBOOK_FEEDBACK"

const (
	// playbookVoteWindow is how far back a tick looks for votes; votes older than it are never folded.
	playbookVoteWindow = "2 hours"
	// ponytail: votes left unqueued (flag off, only ticked reasons) are read again each tick; newest first, so a new
	// vote is never starved by them. Mark them handled if accounts ever vote more than this in a window.
	playbookVotesPerTick = 200
)

// isAlertPlaybookFeedbackEnabled reports the account's feedback flag (the playbook's own flag is checked apart). A
// var so tests can stub it.
var isAlertPlaybookFeedbackEnabled = func(accountID string) bool {
	tenantID, err := security.GetTenantIdFromAccountId(accountID)
	if err != nil || tenantID == "" {
		return false
	}
	on, err := common.IsFeatureEnabledForAccount(alertPlaybookFeedbackFeature, tenantID, accountID)
	return err == nil && on
}

// playbookVoteOptions are the reasons a person can tick under "What went wrong?" (FeedbackVote.jsx). They say what
// was wrong with the answer, not what the cause was, so they are never quoted as a stance.
var playbookVoteOptions = []string{
	"Agent/Plan Incorrect",
	"Input parameters incorrect",
	"100% incorrect response",
	"Partially correct response, but missing some details",
	"Not able to get response",
	"Poorly formatted response",
}

// splitVoteNotes splits a vote's notes into the ticked reasons and the person's own words. The page writes
// "<ticked reasons, comma separated> | <their words>" (either part optional); older votes joined them with a space.
func splitVoteNotes(notes string) (reasons, words string) {
	rest := strings.TrimSpace(notes)
	var ticked []string
	for {
		matched := false
		for _, o := range playbookVoteOptions {
			if strings.HasPrefix(rest, o) {
				ticked = append(ticked, o)
				rest = strings.TrimLeft(rest[len(o):], ", ")
				matched = true
				break
			}
		}
		if !matched {
			break
		}
	}
	rest = strings.TrimSpace(strings.TrimPrefix(rest, "|"))
	return strings.Join(ticked, ", "), rest
}

// newVote is a thumbs-down not folded yet, with the investigation fold it is about.
type newVote struct {
	FeedbackId string `db:"feedback_id"`
	AccountId  string `db:"account_id"`
	EventId    string `db:"event_id"`
	Notes      string `db:"notes"`
	At         int64  `db:"at"`
	RunFold    string `db:"run_fold"`
}

func voteSourceId(feedbackID string, at int64) string {
	return fmt.Sprintf("vote:%s:%d", feedbackID, at)
}

// newVotes reads recent thumbs-downs on investigations that have no fold yet in any state, each with the newest
// investigation fold of its event queued before the vote. A vote whose event has none is left out.
func newVotes(ctx context.Context, db *sqlx.DB) ([]newVote, error) {
	var out []newVote
	err := db.SelectContext(ctx, &out, `
		SELECT f.id::text AS feedback_id, f.cloud_account_id::text AS account_id, r.event_id::text AS event_id,
		       COALESCE(f.additional_notes, '') AS notes, floor(extract(epoch FROM f.updated_at))::bigint AS at,
		       r.analysis AS run_fold
		  FROM llm_conversation_feedback f
		 CROSS JOIN LATERAL (
		       SELECT a.event_id, a.analysis FROM event_log_analysis a
		        WHERE a.analysis_type = 'playbook_fold' AND a.cloud_account_id = f.cloud_account_id
		          AND a.event_id = (CASE WHEN f.session_id ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$' THEN f.session_id::uuid END)
		          AND (CASE WHEN a.analysis_type = 'playbook_fold' THEN (a.analysis::jsonb) ->> 'source' END) = 'run'
		          AND a.recorded_at <= f.updated_at
		        ORDER BY a.recorded_at DESC LIMIT 1) r
		 WHERE f.module = 'investigate' AND f.useful IS FALSE
		   AND f.updated_at > LOCALTIMESTAMP - interval '`+playbookVoteWindow+`'
		   AND NOT EXISTS (SELECT 1 FROM event_log_analysis a
		        WHERE a.analysis_type = 'playbook_fold'
		          AND (CASE WHEN a.analysis_type = 'playbook_fold' THEN (a.analysis::jsonb) ->> 'source_id' END)
		              = 'vote:' || f.id || ':' || floor(extract(epoch FROM f.updated_at))::bigint)
		 ORDER BY f.updated_at DESC LIMIT $1`, playbookVotesPerTick)
	return out, err
}

// queueVoteFolds queues a fold for each new thumbs-down whose account has the playbook and its feedback on, and
// whose person wrote something beyond the ticked reasons. Best effort: a failure waits for the next tick.
func queueVoteFolds(ctx context.Context, db *sqlx.DB) {
	votes, err := newVotes(ctx, db)
	if err != nil {
		slog.Warn("alert playbook: unable to read new votes", "error", err)
		common.MetricsEventAnalysisOperationsTotal("alert_playbook_feedback", "read_failed", "")
		return
	}
	enabled := map[string]bool{}
	for _, v := range votes {
		on, seen := enabled[v.AccountId]
		if !seen {
			on = isAlertPlaybookEnabled(v.AccountId) && isAlertPlaybookFeedbackEnabled(v.AccountId)
			enabled[v.AccountId] = on
		}
		if !on {
			continue
		}
		if _, words := splitVoteNotes(v.Notes); words == "" {
			continue // only ticked reasons: nothing a person said about the cause
		}
		var run events.PlaybookFold
		if err := json.Unmarshal([]byte(v.RunFold), &run); err != nil || run.SourceId == "" || run.Key == "" {
			continue
		}
		queued, err := events.EnqueuePlaybookFold(ctx, db, v.AccountId, v.EventId, events.PlaybookFold{
			Source: events.FoldSourceVote, SourceId: voteSourceId(v.FeedbackId, v.At), About: run.SourceId,
			ConversationId: run.ConversationId, Key: run.Key, Workload: run.Workload,
		})
		switch {
		case err != nil:
			slog.Warn("alert playbook: unable to queue a vote", "error", err, "feedback_id", v.FeedbackId, "event_id", v.EventId)
			common.MetricsEventAnalysisOperationsTotal("alert_playbook_feedback", "queue_failed", v.AccountId)
		case queued:
			common.MetricsEventAnalysisOperationsTotal("alert_playbook_feedback", "queued", v.AccountId)
		}
	}
}

// loadVoteFoldItem reads a vote and the report it is about. It carries no calls: a vote is not evidence.
func loadVoteFoldItem(ctx context.Context, db *sqlx.DB, it foldItem) (foldItem, string, error) {
	parts := strings.Split(it.Fold.SourceId, ":")
	if len(parts) != 3 || parts[0] != "vote" || it.Fold.About == "" {
		return it, "unknown vote", nil
	}
	feedbackID, err := strconv.Atoi(parts[1])
	if err != nil {
		return it, "unknown vote", nil
	}
	var notes string
	err = db.GetContext(ctx, &notes, `SELECT COALESCE(LEFT(additional_notes, 4000), '') FROM llm_conversation_feedback
		 WHERE id = $1 AND cloud_account_id = $2::uuid AND useful IS FALSE`, feedbackID, it.Fold.AccountId)
	if errors.Is(err, sql.ErrNoRows) {
		return it, "vote gone or changed to helpful", nil
	}
	if err != nil {
		return it, "", err
	}
	reasons, words := splitVoteNotes(notes)
	if words == "" {
		return it, "vote has no words of the person", nil
	}
	var report string
	err = db.GetContext(ctx, &report, `SELECT COALESCE(LEFT(response, $3), '') FROM llm_conversation_messages
		 WHERE id = $1::uuid AND account_id = $2::uuid`, it.Fold.About, it.Fold.AccountId, 2*playbookReportChars)
	if errors.Is(err, sql.ErrNoRows) {
		return it, "investigation gone", nil
	}
	if err != nil {
		return it, "", err
	}
	it.UserMessage = truncateRunesTo(egressfilter.RedactSecrets(words), playbookChatMessageChars)
	it.PersonReasons = reasons
	it.Text = truncateRunesTo(egressfilter.RedactSecrets(report), playbookReportChars)
	return it, "", nil
}

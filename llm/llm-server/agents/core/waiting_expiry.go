package core

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/lib/pq"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
)

// unattendedConversationSources are conversations started by an alert or an
// automation, plus Slack/Teams threads: InstantNotification is used for both
// queued alert analyses and chats in Slack or Teams. Their approval prompts are
// rarely answered late, and while one sits WAITING every new firing of the same
// alert is skipped, so they expire after WaitingExpireUnattendedHours instead of
// WaitingExpireDays. The note is worded for both kinds.
var unattendedConversationSources = []string{
	string(ConversationSourceInvestigation),
	string(ConversationSourceInstantNotification),
	string(ConversationSourceAutomation),
}

// waitingExpiryBatchSize caps how many conversations each rule ends per run, so
// a large backlog is worked off over a few hourly runs.
const waitingExpiryBatchSize = 500

// RegisterWaitingConversationExpiry schedules an hourly leader-elected job
// that ends WAITING conversations idle longer than WaitingExpireDays. Without
// this the Waiting filter accumulates dead approval requests forever
// (measured: 99%+ of WAITING rows older than a week) and stops being usable as
// an inbox. Alert and automation conversations expire sooner, after
// WaitingExpireUnattendedHours.
//
// Each conversation is ended the way Stop ends it, with a note in place of the
// unanswered prompt saying why, so the old approval card can no longer be
// answered. Content is never deleted. The same run closes what is left live,
// past the same idle times, in conversations that have already ended
// (closeLapsedRows). Set both
// LLM_SERVER_WAITING_EXPIRE_DAYS and LLM_SERVER_WAITING_EXPIRE_UNATTENDED_HOURS
// to 0 to disable.
func RegisterWaitingConversationExpiry(ctx context.Context) error {
	expireDays := config.Config.WaitingExpireDays
	unattendedHours := config.Config.WaitingExpireUnattendedHours
	if expireDays <= 0 && unattendedHours <= 0 {
		slog.Info("waiting-expiry: disabled (llm_server_waiting_expire_days=0, llm_server_waiting_expire_unattended_hours=0)")
		return nil
	}

	slog.Info("waiting-expiry: registering job", "expire_days", expireDays, "unattended_hours", unattendedHours, "interval_hours", 1)
	return common.NewLeaderIntervalJob("waiting_conversation_expiry", func() error {
		dbms, err := common.GetDatabaseManager(common.Metastore)
		if err != nil {
			slog.Error("waiting-expiry: failed to get database manager", "error", err)
			return nil
		}
		dao := &ConversationDao{dbManager: dbms}
		expireWaitingConversations(ctx, dbms.Db, dao, expireDays, unattendedHours)
		closeLapsedRows(ctx, dbms.Db, dao, expireDays, unattendedHours)
		return nil
	}, 1*time.Hour)
}

type selecter interface {
	SelectContext(ctx context.Context, dest any, query string, args ...any) error
}

type waitingExpirer interface {
	ExpireWaitingConversation(ctx *security.RequestContext, accountId, conversationId, note string) (bool, error)
}

type lapsedRowCloser interface {
	CloseLapsedRows(ctx context.Context, accountId, conversationId string, idleFor time.Duration) (int, error)
}

type waitingConversation struct {
	ID        string `db:"id"`
	AccountID string `db:"account_id"`
}

func unattendedExpiryNote(hours int) string {
	return fmt.Sprintf("Stopped after %d hours with no answer. This was waiting for someone to approve a step or answer a question, and nobody did, so that step was not run. Ask again to continue; an automatic run starts fresh next time.", hours)
}

func chatExpiryNote(days int) string {
	return fmt.Sprintf("Stopped after %d days with no answer. This conversation was waiting for you to approve a step or answer a question, so that step was not run. Ask again to continue.", days)
}

// expireWaitingConversations applies the unattended rule, then the days rule.
// A threshold of 0 or less skips its rule. While the unattended rule is on, the
// days rule leaves unattended sources to it, so they always get its note.
func expireWaitingConversations(ctx context.Context, db selecter, dao waitingExpirer, expireDays, unattendedHours int) {
	unattended := []string{}
	if unattendedHours > 0 {
		unattended = unattendedConversationSources
		expireWaitingBatch(ctx, db, dao, "unattended", unattendedExpiryNote(unattendedHours),
			`SELECT id, account_id FROM llm_conversations
			 WHERE status = $1 AND source = ANY($2) AND updated_at < NOW() - make_interval(hours => $3)
			 ORDER BY updated_at LIMIT $4`,
			string(ConversationStatusWaiting), pq.Array(unattended), unattendedHours, waitingExpiryBatchSize)
	}
	if expireDays > 0 {
		expireWaitingBatch(ctx, db, dao, "chat", chatExpiryNote(expireDays),
			`SELECT id, account_id FROM llm_conversations
			 WHERE status = $1 AND COALESCE(source, '') <> ALL($2) AND updated_at < NOW() - make_interval(days => $3)
			 ORDER BY updated_at LIMIT $4`,
			string(ConversationStatusWaiting), pq.Array(unattended), expireDays, waitingExpiryBatchSize)
	}
}

func expireWaitingBatch(ctx context.Context, db selecter, dao waitingExpirer, rule, note, query string, args ...any) {
	// Generous bound: the query only selects; each conversation is ended in its own transaction.
	selectCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var conversations []waitingConversation
	if err := db.SelectContext(selectCtx, &conversations, query, args...); err != nil {
		// Parent cancelled = server shutdown; a genuine timeout still logs.
		if ctx.Err() == nil {
			slog.Error("waiting-expiry: failed to list waiting conversations", "rule", rule, "error", err)
		}
		return
	}

	reqCtx := security.NewRequestContextForSuperAdmin()
	expired := 0
	for _, c := range conversations {
		if ctx.Err() != nil {
			return
		}
		ended, err := dao.ExpireWaitingConversation(reqCtx, c.AccountID, c.ID, note)
		if err != nil {
			slog.Error("waiting-expiry: failed to end waiting conversation", "rule", rule, "conversation_id", c.ID, "error", err)
			continue
		}
		if ended {
			expired++
		}
	}
	if expired > 0 {
		slog.Info("waiting-expiry: expired stale waiting conversations", "rule", rule, "count", expired)
	}
}

// lapsedRowsQuery selects conversations that have already ended but hold a message still live and untouched for the
// rule's idle time ($2, seconds). KILLED is left out: a turn there is never saved back, so freeing the conversation
// would only run turns whose answers are dropped.
const lapsedRowsQuery = `SELECT c.id, c.account_id FROM llm_conversations c
	 WHERE c.status IN ('COMPLETED', 'FAILED', 'TERMINATED') AND %s
	   AND c.id IN (SELECT m.conversation_id FROM llm_conversation_messages m
	     WHERE m.status IN ('IN_PROGRESS', 'WAITING', 'WAITING_FOR_CLIENT_TOOL', 'PENDING') AND m.updated_at < LOCALTIMESTAMP - make_interval(secs => $2))
	 ORDER BY c.updated_at LIMIT $3`

// closeLapsedRows closes the live messages left in ended conversations (ConversationDao.CloseLapsedRows), after the
// idle times a waiting conversation gets. Rows like these, left by the first version of this job and by any write
// that ends a conversation without its messages, refuse every new turn in the conversation; for an alert, every
// investigation. No hook runs: an ended conversation's prompt is no longer offered anywhere.
func closeLapsedRows(ctx context.Context, db selecter, dao lapsedRowCloser, expireDays, unattendedHours int) {
	unattended := []string{}
	if unattendedHours > 0 {
		unattended = unattendedConversationSources
		closeLapsedRowsBatch(ctx, db, dao, "unattended", time.Duration(unattendedHours)*time.Hour,
			fmt.Sprintf(lapsedRowsQuery, "c.source = ANY($1)"), pq.Array(unattended))
	}
	if expireDays > 0 {
		closeLapsedRowsBatch(ctx, db, dao, "chat", time.Duration(expireDays)*24*time.Hour,
			fmt.Sprintf(lapsedRowsQuery, "COALESCE(c.source, '') <> ALL($1)"), pq.Array(unattended))
	}
}

func closeLapsedRowsBatch(ctx context.Context, db selecter, dao lapsedRowCloser, rule string, idleFor time.Duration, query string, sources any) {
	selectCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var conversations []waitingConversation
	if err := db.SelectContext(selectCtx, &conversations, query, sources, idleFor.Seconds(), waitingExpiryBatchSize); err != nil {
		if ctx.Err() == nil {
			slog.Error("waiting-expiry: failed to list conversations with lapsed rows", "rule", rule, "error", err)
		}
		return
	}
	closed := 0
	for _, c := range conversations {
		if ctx.Err() != nil {
			return
		}
		n, err := dao.CloseLapsedRows(ctx, c.AccountID, c.ID, idleFor)
		if err != nil {
			slog.Error("waiting-expiry: failed to close lapsed rows", "rule", rule, "conversation_id", c.ID, "error", err)
			continue
		}
		closed += n
	}
	if closed > 0 {
		slog.Info("waiting-expiry: closed lapsed rows in ended conversations", "rule", rule, "conversations", len(conversations), "messages", closed)
	}
}

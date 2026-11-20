package api

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"nudgebee/llm/common"
	"nudgebee/llm/events"
	"nudgebee/llm/security"
)

// The answer to an approval in an alert's conversation, with the remediation loop on (#40734): the person may add an
// optional note (the request's reason) to Approve or Deny, on the Remediation tab or in a chat thread. The server records it on
// the follow-up message it answers, with the surface it was answered from, derived from the request (a Slack answer
// carries the thread's reply reference, approvalOrigin), never taken from the client. The approved run carries both on
// its record (data.approval_note, data.approved_from, stepDecision / recordApprovedChatWrite) and a denial shows them
// (deniedApprovalsOf). With the loop off, or outside an alert's conversation, an answer is recorded as before: nothing
// is written here.
//
// A denial of a plan step also asks Nubi to re-check the fixes when the alert's investigation finished after they
// were written ("Deny and re-check"), so neither surface has to ask for it.

// maxApprovalNote caps an approval note kept on the record, in characters (as a decline's reason).
const maxApprovalNote = maxDeclineReason

// Metadata keys of an answered follow-up message.
const (
	answerNoteKey = "answer_note"
	answerFromKey = "answered_from"
)

// approvalAnswer is what the server records with an answer to an approval.
type approvalAnswer struct {
	Note         string
	AnsweredFrom string
}

// answeredFromOf is the surface an answer was made on, from the request itself: the chat thread its reply reference
// names, the web otherwise (the rule approvalOrigin applies to where an approval was asked).
func answeredFromOf(replyRef string) string {
	return threadSurfaceOf(replyRef)
}

// cleanApprovalNote is a note as it is kept: trimmed, at most maxApprovalNote whole characters.
func cleanApprovalNote(note string) string {
	note = strings.TrimSpace(note)
	if r := []rune(note); len(r) > maxApprovalNote {
		note = strings.TrimSpace(string(r[:maxApprovalNote]))
	}
	return note
}

// writeApprovalAnswer records answer on the follow-up message messageId of accountId while it still waits for its
// answer and, when expectedKey is set, while its confirmation key is that one. It reports whether the message was
// written. A var so tests can stub it.
var writeApprovalAnswer = func(ctx context.Context, accountId, messageId, expectedKey string, answer approvalAnswer) (bool, error) {
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return false, fmt.Errorf("writeApprovalAnswer: %w", err)
	}
	writeCtx, cancel := context.WithTimeout(ctx, decisionDBTimeout)
	defer cancel()
	query := `UPDATE llm_conversation_messages
		   SET metadata = COALESCE(NULLIF(metadata, 'null'::jsonb), '{}'::jsonb) || jsonb_build_object($3::text, $4::text, $5::text, $6::text)
		 WHERE id = $1::uuid AND account_id = $2::uuid AND message_type = 'followup' AND status = 'WAITING'`
	args := []any{messageId, accountId, answerNoteKey, answer.Note, answerFromKey, answer.AnsweredFrom}
	if expectedKey != "" {
		query += ` AND (CASE WHEN message_config IS NULL OR message_config = '' THEN NULL ELSE message_config::jsonb END)->>'confirmationKey' = $7`
		args = append(args, expectedKey)
	}
	result, err := dbManager.Db.ExecContext(writeCtx, query, args...)
	if err != nil {
		return false, fmt.Errorf("writeApprovalAnswer: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("writeApprovalAnswer: rows affected: %w", err)
	}
	return n > 0, nil
}

// approvalAnswerOf reads what was recorded with the answer to the follow-up message messageId of accountId; empty
// when nothing was. A var so tests can stub it.
var approvalAnswerOf = func(ctx context.Context, accountId, messageId string) approvalAnswer {
	var out approvalAnswer
	if strings.TrimSpace(messageId) == "" {
		return out
	}
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return out
	}
	readCtx, cancel := context.WithTimeout(ctx, decisionDBTimeout)
	defer cancel()
	var row struct {
		Note string `db:"note"`
		From string `db:"answered_from"`
	}
	if err := dbManager.Db.GetContext(readCtx, &row, `SELECT COALESCE(metadata->>$3, '') AS note, COALESCE(metadata->>$4, '') AS answered_from
		  FROM llm_conversation_messages WHERE id = $1::uuid AND account_id = $2::uuid`, messageId, accountId, answerNoteKey, answerFromKey); err != nil {
		return out
	}
	return approvalAnswer{Note: row.Note, AnsweredFrom: row.From}
}

// withApprovalAnswer adds what was recorded with an approval to a run's data: approval_note when there is one,
// approved_from (web, slack or ms_teams) when it is known.
func withApprovalAnswer(data map[string]any, answer approvalAnswer) {
	if note := strings.TrimSpace(answer.Note); note != "" {
		data["approval_note"] = note
	}
	if from := strings.TrimSpace(answer.AnsweredFrom); from != "" {
		data["approved_from"] = from
	}
}

// errApprovalNotWaiting refuses an answer that names a step (expected_confirmation_key) the agent no longer waits on.
const errApprovalNotWaiting = "remediation: this approval was already answered or replaced"

// recordApprovalAnswer records the note and surface of an answer to an approval in an alert's conversation, with the
// loop on, before the answer is taken. It returns the HTTP status and message refusing the answer, or 0: an answer
// whose note cannot be kept is refused rather than taken without it; one with no note goes on even when its surface
// cannot be written. An answer that names the step it approves (expected_confirmation_key, a chat thread's approval
// card) is checked first and strictly (recordKeyedApprovalAnswer). Called by the chat handler after the access,
// approval and budget checks.
func recordApprovalAnswer(ctx *security.RequestContext, request ConversationApiRequest) (int, string) {
	if strings.TrimSpace(request.ExpectedConfirmationKey) != "" {
		return recordKeyedApprovalAnswer(ctx, request)
	}
	if !followupAnswer(request) || strings.TrimSpace(request.Resolution) != "" {
		return 0, ""
	}
	approval, err := approvalOfAgent(ctx.GetContext(), request.AccountId, request.AgentId)
	if err != nil || !approval.Found || !approval.Confirmation || !approval.Waiting || approval.ConversationId != strings.TrimSpace(request.ConversationId) {
		return 0, ""
	}
	if _, alert := events.AlertFingerprintOfSession(approval.SessionId); !alert {
		return 0, ""
	}
	on, err := events.RemediationLoopRead(request.AccountId)
	if err != nil || !on {
		return 0, ""
	}
	answer := approvalAnswer{Note: cleanApprovalNote(request.Reason), AnsweredFrom: answeredFromOf(request.ReplyRef)}
	if _, err := writeApprovalAnswer(ctx.GetContext(), request.AccountId, approval.FollowupMessageId, "", answer); err != nil {
		ctx.GetLogger().Error("remediation: approval answer not recorded", "error", err, "message_id", approval.FollowupMessageId)
		if answer.Note != "" {
			return http.StatusServiceUnavailable, "remediation: your note could not be recorded, so the answer was not taken; try again"
		}
	}
	if isDenial(request.Query) && strings.HasPrefix(approval.ConfirmationKey, runStepKeyPrefix) {
		recheckAfterDenial(ctx, request.AccountId, approval.SessionId)
		recordFixDenialInPlaybook(request.AccountId, approval.SessionId, approval.ConfirmationKey, approval.FollowupMessageId, answer.Note, personName(ctx))
	}
	return 0, ""
}

// recordKeyedApprovalAnswer records an answer that names the step it approves, and refuses it (409) unless the
// agent still waits on a confirmation with that exact key, in an alert's conversation with the loop on, asked on the
// surface the answer comes from. It never
// lets an answer through when it cannot tell: a read or write error refuses it too, with 503 so the caller can offer
// the same answer again. A chat thread's buttons outlive
// the approval they were drawn for, and the agent answers whatever it waits on now (HandleFollowupResponse), so
// without this an old Approve would approve a later step.
func recordKeyedApprovalAnswer(ctx *security.RequestContext, request ConversationApiRequest) (int, string) {
	expected := strings.TrimSpace(request.ExpectedConfirmationKey)
	refuse := func(reason string) (int, string) {
		ctx.GetLogger().Info("remediation: keyed approval answer refused", "reason", reason, "agent_id", request.AgentId)
		return http.StatusConflict, errApprovalNotWaiting
	}
	unsure := func(reason string, err error) (int, string) {
		ctx.GetLogger().Error("remediation: keyed approval answer not taken", "reason", reason, "error", err, "agent_id", request.AgentId)
		return http.StatusServiceUnavailable, "remediation: the answer could not be recorded, so it was not taken; try again"
	}
	if strings.TrimSpace(request.AgentId) == "" {
		return refuse("no agent named")
	}
	approval, err := approvalOfAgent(ctx.GetContext(), request.AccountId, request.AgentId)
	if err != nil {
		return unsure("follow-up not read", err)
	}
	if !approval.Found || !approval.Confirmation || !approval.Waiting || approval.ConfirmationKey != expected ||
		approval.ConversationId != strings.TrimSpace(request.ConversationId) {
		return refuse("not waiting on this step")
	}
	if _, alert := events.AlertFingerprintOfSession(approval.SessionId); !alert {
		return refuse("not an alert's conversation")
	}
	// An approval is answered only where it was asked; on this path the server holds the rule, not the client.
	if asked, _ := approvalOrigin(approval.Context); asked != answeredFromOf(request.ReplyRef) {
		return refuse("asked on another surface")
	}
	on, err := events.RemediationLoopRead(request.AccountId)
	if err != nil {
		return unsure("loop flag not read", err)
	}
	if !on {
		return refuse("loop off")
	}
	answer := approvalAnswer{Note: cleanApprovalNote(request.Reason), AnsweredFrom: answeredFromOf(request.ReplyRef)}
	written, err := writeApprovalAnswer(ctx.GetContext(), request.AccountId, approval.FollowupMessageId, expected, answer)
	if err != nil {
		return unsure("answer not recorded", err)
	}
	if !written {
		return refuse("answered or replaced meanwhile")
	}
	if isDenial(request.Query) && strings.HasPrefix(approval.ConfirmationKey, runStepKeyPrefix) {
		recheckAfterDenial(ctx, request.AccountId, approval.SessionId)
		recordFixDenialInPlaybook(request.AccountId, approval.SessionId, approval.ConfirmationKey, approval.FollowupMessageId, answer.Note, personName(ctx))
	}
	return 0, ""
}

// runStepKeyPrefix starts a plan step's confirmation key (RunStepTool.ConfirmationKey).
const runStepKeyPrefix = "run_step:"

// recheckAfterDenial asks Nubi to re-check the alert's fixes, as the person who denied the step, when its
// investigation finished after they were written. The request waits behind the approval being answered and starts
// once it is; an automatic re-check already parked there is taken over (requestBackgroundPlan). Best effort: a
// failure is logged and the denial goes on. A var so tests can stub it.
var recheckAfterDenial = func(ctx *security.RequestContext, accountId, session string) {
	logger := ctx.GetLogger().With("account_id", accountId, "session_id", session)
	dbManager, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		logger.Warn("remediation: re-check after a denial: database unavailable", "error", err)
		return
	}
	eventId, _, err := alertOfSession(dbManager.Db, accountId, session)
	if err != nil {
		logger.Warn("remediation: re-check after a denial: alert not found", "error", err)
		return
	}
	readCtx, cancel := context.WithTimeout(requestGoContext(ctx), decisionDBTimeout)
	ev, err := readIncidentFacts(readCtx, dbManager.Db, accountId, eventId)
	cancel()
	if err != nil || ev == nil {
		logger.Warn("remediation: re-check after a denial: facts not read", "error", err, "event_id", eventId)
		return
	}
	if !investigatedAfterPlan(ev) {
		return
	}
	by := ""
	if sc := ctx.GetSecurityContext(); sc != nil {
		by = strings.TrimSpace(sc.GetUserId())
	}
	row, refusal, err := requestBackgroundPlan(ctx, accountId, eventId, planRequestInput{Kind: planTurnRecheck, By: by})
	if err != nil || refusal != "" {
		logger.Info("remediation: re-check after a denial not asked", "event_id", eventId, "reason", refusal, "error", err)
		return
	}
	logger.Info("remediation: re-check asked after a denial", "event_id", eventId, "request_id", row.Id)
}

// investigatedAfterPlan reports whether the alert's newest completed investigation finished after its plan was
// written: the read's loop.investigation_after_plan.
func investigatedAfterPlan(ev *planEventFacts) bool {
	return ev != nil && ev.PlanAt != nil && ev.InvestigatedAt != nil && ev.InvestigatedAt.After(*ev.PlanAt)
}

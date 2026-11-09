package events

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"

	"nudgebee/llm/common"
	"nudgebee/llm/config"
	"nudgebee/llm/security"
)

// Statuses of a CommandExecution row in event_resolution. Each row is one person's decision on one plan
// step: Run (InProgress until it settles), "I ran this" (Success, data.manual) or Decline.
const (
	RunStatusInProgress = "InProgress"
	RunStatusSuccess    = "Success"
	RunStatusFailed     = "Failed"
	// RunStatusUnknown: the command may have run, and NudgeBee does not know how it ended. Never retried
	// automatically.
	RunStatusUnknown  = "Unknown"
	RunStatusDeclined = "Declined"
)

// RunKindAutomation marks a run row (data.kind) that started a run of the account's automation (#42459): it stays
// InProgress while the run goes on and is settled when its watch (data.automation_watch_id) ends.
const RunKindAutomation = "automation"

// SettledRunStatuses is the SQL list of the statuses of a run that ended: it ran, or may have (not one
// still running, nor a declined step). For "status IN " + SettledRunStatuses.
const SettledRunStatuses = "('Success', 'Failed', 'Unknown')"

// UnknownRerunWait: how long after dispatch an Unknown run may be re-run, and how long InProgress lasts before the
// reaper marks it Unknown. Exceeds kubectl's 180 s agent timeout (k8s-agent runner/pkg/kube/exec.go) and
// RunSendTimeout; helm/argocd/shell pods may outlive it, hence a re-run also needs the person's acknowledgement.
const UnknownRerunWait = RunSendTimeout + 5*time.Minute

// RunSendTimeout is the most llm-server waits for one run's send once the person pressed Run.
const RunSendTimeout = 10 * time.Minute

// ApprovalKey identifies one decision opportunity: one step of one plan version of one event, shared by Run,
// Decline and "I ran this" from any surface, so a step is decided once.
// step is the step's canonical identity (action index + which command); command is the exact command, or ""
// for a command-less change.
func ApprovalKey(accountId, eventId, planVersion, step, command string) string {
	sum := sha256.Sum256([]byte(strings.Join([]string{accountId, eventId, planVersion, step, strings.TrimSpace(command)}, "\x1f")))
	return hex.EncodeToString(sum[:])
}

// PlanVersion is the version of a stored plan: the hash of the exact text stored for it.
func PlanVersion(storedPlan string) string {
	sum := sha256.Sum256([]byte(storedPlan))
	return hex.EncodeToString(sum[:])
}

// RemediationDecision is one person's decision on one plan step, as ClaimRemediationDecision records it.
type RemediationDecision struct {
	AccountId string
	EventId   string
	UserId    string
	// Ref is the row's type_reference_id: the command, or "change:<action>" for a command-less change.
	Ref         string
	ApprovalKey string
	// StepKey, when set, is the plan step's own key (ApprovalKey of the step) for a decision recorded
	// under another key: a step approved in the alert's chat is keyed by that approval
	// (<confirmation key>:<follow-up message id>) and still decides its step once, against every
	// surface. Stored as data.step_key.
	StepKey string
	// Status is RunStatusInProgress for a Run, RunStatusSuccess for "I ran this", RunStatusDeclined.
	Status        string
	Data          map[string]any
	StatusMessage string
	// AcknowledgeUnknown: the person confirmed that an earlier run of this command, whose outcome is
	// unknown, may have run. Only then, and only UnknownRerunWait after it, is a Run sent again.
	AcknowledgeUnknown bool
	// PlanRowId and PlanVersion bind the decision to the plan the person saw: the event_log_analysis row
	// holding the event's plan, and the version (PlanVersion of its text) they confirmed. The claim
	// re-reads the row under FOR SHARE, so a regenerate either waits for it or makes it fail.
	PlanRowId   string
	PlanVersion string
}

// DecisionSourceChat marks a decision made in an alert's conversation: a person approved a write the
// agent called there. Such a decision is bound to the approval it was given under (its ApprovalKey),
// not to a plan, so its plan is optional.
const DecisionSourceChat = "chat"

// planOptional reports whether a decision may be recorded without a plan to bind it to.
func (d RemediationDecision) planOptional() bool {
	source, _ := d.Data["source"].(string)
	return source == DecisionSourceChat && d.PlanRowId == "" && d.PlanVersion == ""
}

const (
	// DecisionAlreadyDecided: this step of this plan version already has a decision.
	DecisionAlreadyDecided = "already_decided"
	// DecisionAlreadyRunning: the same command is running on this account right now.
	DecisionAlreadyRunning = "already_running"
	// DecisionUnknownOutcome: the last run of this command on this account has an unknown outcome and
	// the request did not acknowledge it, or came before UnknownRerunWait passed.
	DecisionUnknownOutcome = "unknown_outcome"
	// DecisionPlanChanged: the event's plan is no longer the version the person confirmed.
	DecisionPlanChanged = "plan_changed"
	// DecisionWrongTarget: the event does not belong to the account the decision would act on.
	DecisionWrongTarget = "wrong_target"
)

// DecisionConflict is a decision that was not recorded, and the row that stopped it.
type DecisionConflict struct {
	Reason string
	RowId  string
	Status string
	// Manual: the deciding row is a step the operator marked done.
	Manual bool
	// WaitSeconds is how long until an Unknown run may be run again (DecisionUnknownOutcome only).
	WaitSeconds int
	// Ref is the deciding row's type_reference_id: the command it decided.
	Ref string
}

// decisionRow is a CommandExecution row as the claim reads it.
type decisionRow struct {
	Id      string `db:"id"`
	Status  string `db:"status"`
	NotSent bool   `db:"not_sent"`
	// Refused: the run was sent and the executor refused it for lack of permission (api markRefusal).
	Refused bool `db:"refused"`
	Manual  bool `db:"manual"`
	// WaitSeconds is how much of UnknownRerunWait is left since the row was created.
	WaitSeconds int    `db:"wait_seconds"`
	Ref         string `db:"ref"`
}

// decides reports whether a row is a decision that closes its step. An Unknown run, a run that
// provably never ran (not_sent) and a run refused for permission do not: the first may be re-run after
// acknowledgement, the second is simply retried, and the third is handed to the person, who runs it
// and marks it done, or runs it again once the permission is granted. The partial unique index on
// data->>'approval_key' encodes the same rule.
func (r decisionRow) decides() bool {
	return r.Status != RunStatusUnknown && (r.Status != RunStatusFailed || (!r.NotSent && !r.Refused))
}

func (r decisionRow) conflict(reason string) *DecisionConflict {
	return &DecisionConflict{Reason: reason, RowId: r.Id, Status: r.Status, Manual: r.Manual, WaitSeconds: r.WaitSeconds, Ref: r.Ref}
}

// ClaimRemediationDecision records a decision on a plan step before anything acts on it, or returns the refusing
// conflict. For a Run the row is InProgress and only its holder may send the command. Serialised per account by an
// advisory lock, backed by V1055's unique index on data->>'approval_key'. Every statement runs under ctx: at its
// deadline the transaction rolls back and nothing is recorded, so nothing may be sent.
func (r *EventAnalysisRepository) ClaimRemediationDecision(ctx *security.RequestContext, d RemediationDecision) (string, *DecisionConflict, error) {
	if d.AccountId == "" || d.EventId == "" || d.ApprovalKey == "" || ((d.PlanRowId == "" || d.PlanVersion == "") && !d.planOptional()) {
		return "", nil, errors.New("ClaimRemediationDecision: account, event, approval key and plan are required")
	}
	data := map[string]any{}
	for k, v := range d.Data {
		data[k] = v
	}
	data["approval_key"] = d.ApprovalKey
	if d.StepKey != "" {
		data["step_key"] = d.StepKey
	}
	// The process that holds the claim, as nb_workers names it: a run it never settles is reaped once it is gone.
	data["worker_type"], data["worker"] = config.SERVICE_NAME, config.Config.ServerName
	dataJSON, err := json.Marshal(data)
	if err != nil {
		return "", nil, fmt.Errorf("ClaimRemediationDecision: marshal: %w", err)
	}
	goCtx := ctx.GetContext()
	// database/sql rolls the transaction back if goCtx ends first, so a commit after the deadline fails
	// rather than records.
	tx, err := r.dbManager.Db.BeginTxx(goCtx, nil)
	if err != nil {
		return "", nil, fmt.Errorf("ClaimRemediationDecision: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // a no-op once committed
	id, conflict, err := claimDecisionInTx(goCtx, tx, d, string(dataJSON))
	if err != nil {
		return "", nil, fmt.Errorf("ClaimRemediationDecision: %w", err)
	}
	if conflict != nil {
		return "", conflict, nil
	}
	if err := tx.Commit(); err != nil {
		return "", nil, fmt.Errorf("ClaimRemediationDecision: commit: %w", err)
	}
	return id, nil, nil
}

// claimDecisionInTx is ClaimRemediationDecision's work inside its transaction: the new row's id, or the
// conflict that refused it.
func claimDecisionInTx(goCtx context.Context, tx *sqlx.Tx, d RemediationDecision, dataJSON string) (string, *DecisionConflict, error) {
	if _, err := tx.ExecContext(goCtx, `SELECT pg_advisory_xact_lock(hashtextextended('remediation-run:' || $1, 0))`, d.AccountId); err != nil {
		return "", nil, fmt.Errorf("lock: %w", err)
	}
	// The target is the event's own account: a decision on any other account is refused.
	var owned []int
	if err := tx.SelectContext(goCtx, &owned, `SELECT 1 FROM events WHERE id = $1 AND cloud_account_id = $2`, d.EventId, d.AccountId); err != nil {
		return "", nil, fmt.Errorf("read event: %w", err)
	}
	if len(owned) != 1 {
		return "", &DecisionConflict{Reason: DecisionWrongTarget}, nil
	}
	if !d.planOptional() {
		var stored []string
		if err := tx.SelectContext(goCtx, &stored, `SELECT COALESCE(analysis, '') FROM event_log_analysis WHERE id = $1 AND event_id = $2 FOR SHARE`,
			d.PlanRowId, d.EventId); err != nil {
			return "", nil, fmt.Errorf("read plan: %w", err)
		}
		if len(stored) != 1 || PlanVersion(stored[0]) != d.PlanVersion {
			return "", &DecisionConflict{Reason: DecisionPlanChanged}, nil
		}
	}
	// The decisions under this key, and on this step under any key: a step decided from the panel is
	// keyed by its step key, one decided in the alert's chat by its approval with the step key beside it.
	stepKey := d.StepKey
	if stepKey == "" {
		stepKey = d.ApprovalKey
	}
	var rows []decisionRow
	if err := tx.SelectContext(goCtx, &rows, `SELECT id, status, 0 AS wait_seconds, COALESCE(type_reference_id, '') AS ref,
		       COALESCE(data->>'not_sent', '') = 'true' AS not_sent, COALESCE(data->>'refused', '') = 'true' AS refused,
		       COALESCE(data->>'manual', '') = 'true' AS manual
		  FROM event_resolution
		 WHERE event_id = $1 AND type = 'CommandExecution'
		   AND (data->>'approval_key' IN ($2, $3) OR data->>'step_key' IN ($2, $3))
		 ORDER BY created_at DESC`, d.EventId, d.ApprovalKey, stepKey); err != nil {
		return "", nil, fmt.Errorf("read step: %w", err)
	}
	for _, row := range rows {
		if row.decides() {
			return "", row.conflict(DecisionAlreadyDecided), nil
		}
		// Declining says nothing ran; after a run whose outcome is unknown that may be untrue, so the
		// person checks the cluster and runs it again or marks it done instead.
		if d.Status == RunStatusDeclined && row.Status == RunStatusUnknown {
			return "", row.conflict(DecisionUnknownOutcome), nil
		}
	}
	if d.Status == RunStatusInProgress {
		// Newest run of this command on the account from any event: two alerts may propose it, and neither may send
		// while the other is running or unresolved. not_sent runs are skipped so they don't hide an Unknown run.
		// ponytail: type_reference_id is not indexed; CommandExecution rows are few. Index it if they are not.
		var last []decisionRow
		if err := tx.SelectContext(goCtx, &last, `SELECT er.id, er.status, false AS not_sent, false AS refused, false AS manual, COALESCE(er.type_reference_id, '') AS ref,
			       GREATEST(0, CEIL(EXTRACT(EPOCH FROM (er.created_at + $3::interval - LOCALTIMESTAMP))))::int AS wait_seconds
			  FROM event_resolution er JOIN events e ON e.id = er.event_id
			 WHERE e.cloud_account_id = $1 AND er.type = 'CommandExecution' AND er.type_reference_id = $2
			   AND COALESCE(er.data->>'manual', '') <> 'true' AND er.status <> 'Declined'
			   AND COALESCE(er.data->>'not_sent', '') <> 'true'
			 ORDER BY er.created_at DESC LIMIT 1`,
			d.AccountId, d.Ref, fmt.Sprintf("%d seconds", int(UnknownRerunWait.Seconds()))); err != nil {
			return "", nil, fmt.Errorf("read last run: %w", err)
		}
		if len(last) == 1 {
			switch {
			case last[0].Status == RunStatusInProgress:
				return "", last[0].conflict(DecisionAlreadyRunning), nil
			case last[0].Status == RunStatusUnknown && (!d.AcknowledgeUnknown || last[0].WaitSeconds > 0):
				return "", last[0].conflict(DecisionUnknownOutcome), nil
			}
		}
	}
	id := common.GenerateUUID()
	// DO NOTHING rather than catching the unique violation, which would abort the transaction.
	res, err := tx.ExecContext(goCtx, `INSERT INTO event_resolution (id, event_id, type, data, status, type_reference_id, resolver_type, resolver_id, status_message)
		VALUES ($1, $2, 'CommandExecution', $3, $4, $5, 'User', $6, $7) ON CONFLICT DO NOTHING`,
		id, d.EventId, dataJSON, d.Status, d.Ref, d.UserId, d.StatusMessage)
	if err != nil {
		return "", nil, fmt.Errorf("insert: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return "", &DecisionConflict{Reason: DecisionAlreadyDecided}, nil
	}
	return id, nil, nil
}

// SettleRemediationRun records how a claimed run ended, if still InProgress or reaped Unknown (a worker counted dead
// after a heartbeat gap may still finish its send), and reports whether it did. Under ctx: a stalled database fails
// at the deadline; the reaper later marks it Unknown.
func (r *EventAnalysisRepository) SettleRemediationRun(ctx *security.RequestContext, runId, status string, patch map[string]any, statusMessage string) (bool, error) {
	if patch == nil {
		patch = map[string]any{} // jsonb || 'null' would turn the row's data into an array
	}
	patchJSON, err := json.Marshal(patch)
	if err != nil {
		return false, fmt.Errorf("SettleRemediationRun: marshal: %w", err)
	}
	res, err := r.dbManager.Db.ExecContext(ctx.GetContext(), `UPDATE event_resolution
		    SET status = $2, data = (COALESCE(NULLIF(data, 'null'::jsonb), '{}'::jsonb) - 'reaped') || $3::jsonb, status_message = $4, updated_at = NOW()
		  WHERE id = $1 AND type = 'CommandExecution'
		    AND (status = 'InProgress' OR (status = 'Unknown' AND COALESCE(data->>'reaped', '') = 'true'))`, runId, status, string(patchJSON), statusMessage)
	if err != nil {
		return false, fmt.Errorf("SettleRemediationRun: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("SettleRemediationRun: %w", err)
	}
	return n == 1, nil
}

// ReapRemediationRuns marks Unknown every run still InProgress whose settle will not come: claimed UnknownRerunWait
// ago (the database was down), or by a worker whose nb_workers row is gone (the leader removes it after a heartbeat
// gap; a new process writes its row only at its first heartbeat, so the claim must be older than the heartbeat
// timeout), or by this very process before it started (uptime; an OOMKilled container or a docker restart keeps its
// worker name, so its row never goes away). It returns how many it marked. An automation run whose wait was set up
// is not one: its watch's end settles it (AutomationRunsToSettle), however long it runs.
func ReapRemediationRuns(ctx context.Context, db *sqlx.DB, uptime time.Duration) (int64, error) {
	n, err := affected(db.ExecContext(ctx, `UPDATE event_resolution
		    SET status = 'Unknown', data = COALESCE(NULLIF(data, 'null'::jsonb), '{}'::jsonb) || '{"reaped": true}'::jsonb,
		        status_message = 'No result was recorded. The command may have run.', updated_at = NOW()
		  WHERE type = 'CommandExecution' AND status = 'InProgress'
		    AND (created_at < LOCALTIMESTAMP - $1::interval
		         OR (NULLIF(data->>'worker', '') IS NOT NULL AND created_at < LOCALTIMESTAMP - make_interval(secs => $5)
		             AND NOT EXISTS (SELECT 1 FROM nb_workers w
		                 WHERE w.worker_type = data->>'worker_type' AND w.worker_name = data->>'worker'))
		         OR (data->>'worker_type' = $2 AND data->>'worker' = $3 AND created_at < LOCALTIMESTAMP - make_interval(secs => $4)))
		    AND NOT (COALESCE(data->>'kind', '') = 'automation' AND COALESCE(data->>'automation_watch_id', '') <> '')`,
		fmt.Sprintf("%d seconds", int(UnknownRerunWait.Seconds())), config.SERVICE_NAME, config.Config.ServerName,
		uptime.Seconds(), config.Config.ServerHeartBeatTimeoutSecond))
	if err != nil {
		return 0, fmt.Errorf("ReapRemediationRuns: %w", err)
	}
	return n, nil
}

// StepStatuses is the status of the newest decision on each step of an event's plan version, by step
// ("0:apply", "1:rollback"), with a run that provably never ran left out. A person's "I ran this" is a
// Success.
func StepStatuses(ctx context.Context, db *sqlx.DB, eventId, planVersion string) (map[string]string, error) {
	var rows []struct {
		Step   string `db:"step"`
		Status string `db:"status"`
	}
	if err := db.SelectContext(ctx, &rows, `SELECT DISTINCT ON (data->>'step') data->>'step' AS step, status::text AS status
		  FROM event_resolution
		 WHERE event_id = $1::uuid AND type = 'CommandExecution' AND data->>'plan_version' = $2
		   AND COALESCE(data->>'step', '') <> '' AND COALESCE(data->>'not_sent', '') <> 'true'
		 ORDER BY data->>'step', created_at DESC`, eventId, planVersion); err != nil {
		return nil, fmt.Errorf("StepStatuses: %w", err)
	}
	out := make(map[string]string, len(rows))
	for _, r := range rows {
		out[r.Step] = r.Status
	}
	return out, nil
}

// SetAutomationRunWatch records the started run of an automation step and the watch its wait is, while the row is
// still InProgress, and reports whether it did.
func SetAutomationRunWatch(ctx context.Context, db *sqlx.DB, runId, executionId, url, watchId, statusMessage string) (bool, error) {
	patch, err := json.Marshal(map[string]any{"execution_id": executionId, "url": url, "automation_watch_id": watchId})
	if err != nil {
		return false, fmt.Errorf("SetAutomationRunWatch: %w", err)
	}
	n, err := affected(db.ExecContext(ctx, `UPDATE event_resolution
		    SET data = COALESCE(NULLIF(data, 'null'::jsonb), '{}'::jsonb) || $2::jsonb, status_message = $3, updated_at = NOW()
		  WHERE id = $1 AND type = 'CommandExecution' AND status = 'InProgress'`, runId, string(patch), statusMessage))
	if err != nil {
		return false, fmt.Errorf("SetAutomationRunWatch: %w", err)
	}
	return n == 1, nil
}

// AutomationRunToSettle is an automation step's run whose watch ended, with what the watch saw last.
type AutomationRunToSettle struct {
	Id        string `db:"id"`
	EventId   string `db:"event_id"`
	AccountId string `db:"account_id"`
	Data      []byte `db:"data"`
	// WatchStatus is the watch's status, LOST when it is gone or still live past its deadline and graceMinutes.
	WatchStatus string `db:"watch_status"`
	Observed    string `db:"observed"`
	WatchError  string `db:"watch_error"`
}

// AutomationRunsToSettle are at most limit automation runs still InProgress whose watch ended: matched (COMPLETED), ran
// out of time (EXPIRED), could not read (FAILED), or was cancelled, gone, or is still live graceMinutes past its
// deadline (the watcher is not running).
func AutomationRunsToSettle(ctx context.Context, db *sqlx.DB, graceMinutes, limit int) ([]AutomationRunToSettle, error) {
	var out []AutomationRunToSettle
	err := db.SelectContext(ctx, &out, `SELECT er.id::text, er.event_id::text, e.cloud_account_id::text AS account_id,
		       COALESCE(er.data, '{}'::jsonb) AS data,
		       CASE WHEN t.id IS NULL OR t.status NOT IN ('COMPLETED','EXPIRED','FAILED') THEN 'LOST' ELSE t.status END AS watch_status,
		       COALESCE(t.last_poll_result, '') AS observed, COALESCE(t.error, '') AS watch_error
		  FROM event_resolution er JOIN events e ON e.id = er.event_id
		  LEFT JOIN llm_watch_tasks t ON t.id = CASE WHEN er.data->>'automation_watch_id' ~ '^`+uuidPattern+`$'
		                                             THEN (er.data->>'automation_watch_id')::uuid END
		                             AND t.account_id = e.cloud_account_id
		 WHERE er.type = 'CommandExecution' AND er.status = 'InProgress' AND er.data->>'kind' = 'automation'
		   AND COALESCE(er.data->>'automation_watch_id', '') <> ''
		   AND (t.id IS NULL OR t.status IN ('COMPLETED','EXPIRED','FAILED','CANCELLED')
		        OR t.expires_at + make_interval(mins => $1) < now())
		 ORDER BY er.created_at LIMIT $2`, graceMinutes, limit)
	if err != nil {
		return nil, fmt.Errorf("AutomationRunsToSettle: %w", err)
	}
	return out, nil
}

// SettleAutomationRun settles an automation run from its watch, only while it is InProgress (one writer wins), with
// data.settled_at now: its follow-up and verdict go by when the run ended. It returns the rows changed.
func SettleAutomationRun(ctx context.Context, db *sqlx.DB, runId, status string, patch map[string]any, statusMessage string) (int64, error) {
	patchJSON, err := json.Marshal(patch)
	if err != nil {
		return 0, fmt.Errorf("SettleAutomationRun: %w", err)
	}
	n, err := affected(db.ExecContext(ctx, `UPDATE event_resolution
		    SET status = $2, data = COALESCE(NULLIF(data, 'null'::jsonb), '{}'::jsonb) || $3::jsonb || jsonb_build_object('settled_at', now()),
		        status_message = $4, updated_at = NOW()
		  WHERE id = $1 AND type = 'CommandExecution' AND status = 'InProgress'`, runId, status, string(patchJSON), statusMessage))
	if err != nil {
		return 0, fmt.Errorf("SettleAutomationRun: %w", err)
	}
	return n, nil
}

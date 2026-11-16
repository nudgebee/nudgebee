package triage

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"nudgebee/services/internal/database"
	"nudgebee/services/security"

	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// tuning_suggestion.go: a change proposed from operator feedback on an alert (#44030).
// It is only a proposal: applying it runs an existing, audited mechanism (Mute) and
// records the value it replaced, so revert restores exactly that.

// OriginFPFeedback: the suggestion came from a false-positive mark.
const OriginFPFeedback = "fp_feedback"

// TuningKindMute: Apply runs UpdateEventMute.
const TuningKindMute = "mute"

// Suggestion statuses.
const (
	TuningStatusSuggested = "suggested"
	TuningStatusApplied   = "applied"
	TuningStatusReverted  = "reverted"
	TuningStatusFailed    = "failed"
	// TuningStatusApplying / TuningStatusReverting mark a row whose apply / revert is
	// running, so a second request (a double click) cannot run the same mechanism twice.
	// They are distinct so a crashed apply is only ever retried as an apply.
	TuningStatusApplying  = "applying"
	TuningStatusReverting = "reverting"
)

// staleClaim is when a claim left by a crashed run may be taken again by the same operation.
const staleClaim = 10 * time.Minute

// ErrConfirmRequired: the suggestion touches a high-priority alert or would have hidden
// alerts people marked real, so it applies only with an explicit confirmation (spec rule 4).
var ErrConfirmRequired = errors.New("this change needs explicit confirmation: it affects a high-priority alert or would have hidden alerts marked real")

// ErrSuggestionState: the requested transition is not possible from the current status.
var ErrSuggestionState = errors.New("suggestion is not in a state that allows this")

// TuningSuggestion is one row of alert_tuning_suggestions.
type TuningSuggestion struct {
	ID              string           `json:"id" db:"id"`
	TenantID        string           `json:"tenant_id" db:"tenant_id"`
	AccountID       string           `json:"account_id" db:"account_id"`
	Origin          string           `json:"origin" db:"origin"`
	OriginRef       string           `json:"origin_ref" db:"origin_ref"`
	Kind            string           `json:"kind" db:"kind"`
	Target          string           `json:"target" db:"target"`
	Title           string           `json:"title" db:"title"`
	Reason          *string          `json:"reason,omitempty" db:"reason"`
	Proposal        json.RawMessage  `json:"proposal" db:"proposal"`
	Backtest        *json.RawMessage `json:"backtest,omitempty" db:"backtest"`
	RequiresConfirm bool             `json:"requires_confirm" db:"requires_confirm"`
	Status          string           `json:"status" db:"status"`
	OldValue        *json.RawMessage `json:"old_value,omitempty" db:"old_value"`
	NewValue        *json.RawMessage `json:"new_value,omitempty" db:"new_value"`
	CreatedAt       time.Time        `json:"created_at" db:"created_at"`
	UpdatedAt       time.Time        `json:"updated_at" db:"updated_at"`
}

// Who applied or reverted a suggestion, and when, is in the audit log.
const tuningColumns = `id, tenant_id, account_id, origin, origin_ref, kind, target, title, reason, proposal,
	backtest, requires_confirm, status, old_value, new_value, created_at, updated_at`

// upsertTuningSuggestion stores a suggestion once per (account, origin, origin_ref,
// kind, target): reprocessing the same mark or analysis refreshes the proposal and
// backtest of a row nobody has applied, and leaves an applied row untouched.
func upsertTuningSuggestion(ctx context.Context, db sqlx.ExtContext, s *TuningSuggestion) (*TuningSuggestion, error) {
	var out TuningSuggestion
	err := sqlx.GetContext(ctx, db, &out, `
		INSERT INTO alert_tuning_suggestions
			(tenant_id, account_id, origin, origin_ref, kind, target, title, reason, proposal, backtest, requires_confirm)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		ON CONFLICT (account_id, origin, origin_ref, kind, target) DO UPDATE SET
			title = EXCLUDED.title, reason = EXCLUDED.reason, proposal = EXCLUDED.proposal,
			backtest = EXCLUDED.backtest, requires_confirm = EXCLUDED.requires_confirm, updated_at = NOW()
		WHERE alert_tuning_suggestions.status IN ('suggested', 'failed')
		RETURNING `+tuningColumns,
		s.TenantID, s.AccountID, s.Origin, s.OriginRef, s.Kind, s.Target, s.Title, s.Reason,
		[]byte(s.Proposal), nullJSON(s.Backtest), s.RequiresConfirm)
	if errors.Is(err, sql.ErrNoRows) {
		// The row exists and was applied or reverted: it keeps its history.
		err = sqlx.GetContext(ctx, db, &out, `SELECT `+tuningColumns+` FROM alert_tuning_suggestions
			WHERE account_id = $1 AND origin = $2 AND origin_ref = $3 AND kind = $4 AND target = $5`,
			s.AccountID, s.Origin, s.OriginRef, s.Kind, s.Target)
	}
	if err != nil {
		return nil, fmt.Errorf("tuning suggestion: upsert: %w", err)
	}
	return &out, nil
}

func nullJSON(b *json.RawMessage) any {
	if b == nil || len(*b) == 0 {
		return nil
	}
	return []byte(*b)
}

// GetTuningSuggestion loads one suggestion of the tenant.
func GetTuningSuggestion(ctx context.Context, db *sqlx.DB, tenantID, id string) (*TuningSuggestion, error) {
	var s TuningSuggestion
	if err := db.GetContext(ctx, &s, `SELECT `+tuningColumns+` FROM alert_tuning_suggestions
		WHERE id = $1 AND tenant_id = $2`, id, tenantID); err != nil {
		return nil, err
	}
	return &s, nil
}

// muteProposal is the mute a suggestion applies.
type muteProposal struct {
	EventID       string `json:"event_id"`
	Scope         string `json:"scope"`
	DurationHours int    `json:"duration_hours"`
	Alert         string `json:"alert"`
	Namespace     string `json:"namespace,omitempty"`
	Owner         string `json:"owner,omitempty"`
}

// ApplyTuningSuggestion applies (or, with revert, undoes) a suggestion through the
// mechanism for its kind and records the before/after values on the row. The caller
// must have checked account access for update; the mechanism re-checks.
func ApplyTuningSuggestion(ctx *security.RequestContext, s *TuningSuggestion, confirmed, revert bool) (*TuningSuggestion, error) {
	sc := ctx.GetSecurityContext()
	if sc == nil || sc.GetUserId() == "" {
		return nil, fmt.Errorf("unauthorized")
	}
	if revert && s.Status != TuningStatusApplied {
		return nil, ErrSuggestionState
	}
	if !revert && s.Status == TuningStatusApplied {
		return nil, ErrSuggestionState
	}
	if !revert && s.RequiresConfirm && !confirmed {
		return nil, ErrConfirmRequired
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		return nil, fmt.Errorf("tuning suggestion: database manager: %w", err)
	}

	// Claim the row before running anything: only one apply or revert of a suggestion
	// runs at a time, whatever the caller saw when it loaded the row.
	from, claim := []string{TuningStatusSuggested, TuningStatusFailed, TuningStatusReverted}, TuningStatusApplying
	if revert {
		from, claim = []string{TuningStatusApplied}, TuningStatusReverting
	}
	res, err := dbms.Db.ExecContext(ctx.GetContext(), `UPDATE alert_tuning_suggestions
		SET status = $4, updated_at = NOW()
		WHERE id = $1 AND (status = ANY($2) OR (status = $4 AND updated_at < $3))`,
		s.ID, pq.Array(from), time.Now().Add(-staleClaim), claim)
	if err != nil {
		return nil, fmt.Errorf("tuning suggestion: claim: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, ErrSuggestionState
	}

	oldValue, newValue, err := runTuningKind(ctx, s, revert)

	// Record the outcome even if the client went away mid-run: the change may already
	// be made, and a cancelled write would leave the row claimed until staleClaim.
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx.GetContext()), 10*time.Second)
	defer cancel()
	var out TuningSuggestion
	switch {
	case err != nil:
		// A failed revert leaves the change applied; only a failed apply is "failed".
		status := TuningStatusFailed
		if revert {
			status = TuningStatusApplied
		}
		if _, uerr := dbms.Db.ExecContext(dbCtx, `UPDATE alert_tuning_suggestions
			SET status = $2, updated_at = NOW() WHERE id = $1`, s.ID, status); uerr != nil {
			ctx.GetLogger().Error("tuning suggestion: record failure", "error", uerr, "suggestion_id", s.ID)
		}
		return nil, err
	case revert:
		err = dbms.Db.GetContext(dbCtx, &out, `UPDATE alert_tuning_suggestions
			SET status = 'reverted', updated_at = NOW() WHERE id = $1 RETURNING `+tuningColumns, s.ID)
	default:
		oldJSON, _ := json.Marshal(oldValue)
		newJSON, _ := json.Marshal(newValue)
		err = dbms.Db.GetContext(dbCtx, &out, `UPDATE alert_tuning_suggestions
			SET status = 'applied', old_value = $2, new_value = $3, updated_at = NOW()
			WHERE id = $1 RETURNING `+tuningColumns, s.ID, oldJSON, newJSON)
	}
	if err != nil {
		// The change itself went through; only the bookkeeping failed. Say so loudly.
		ctx.GetLogger().Error("tuning suggestion: change made but row not updated", "error", err, "suggestion_id", s.ID, "revert", revert)
		return nil, fmt.Errorf("the change was made but its record could not be updated: %w", err)
	}
	return &out, nil
}

// runTuningKind applies (or reverts) the change a suggestion proposes, through the
// existing mechanism for its kind, and returns the state before and after.
func runTuningKind(ctx *security.RequestContext, s *TuningSuggestion, revert bool) (oldValue, newValue any, err error) {
	if s.Kind != TuningKindMute {
		return nil, nil, fmt.Errorf("unknown suggestion kind %q", s.Kind)
	}
	var p muteProposal
	if err := json.Unmarshal(s.Proposal, &p); err != nil {
		return nil, nil, fmt.Errorf("tuning suggestion: proposal: %w", err)
	}
	if revert {
		_, err := UpdateEventMute(ctx, UpdateEventMuteRequest{EventID: p.EventID, AccountID: s.AccountID, Scope: p.Scope, Muted: false})
		return nil, nil, err
	}
	// Never overwrite a mute an operator already set (its duration may differ).
	controls, err := GetEventAlertControls(ctx, EventAlertControlsRequest{EventID: p.EventID, AccountID: s.AccountID})
	if err != nil {
		return nil, nil, err
	}
	for _, sc := range controls.Scopes {
		if sc.Scope == p.Scope && sc.Muted {
			return nil, nil, fmt.Errorf("this alert is already muted at %s scope", p.Scope)
		}
	}
	if _, err := UpdateEventMute(ctx, UpdateEventMuteRequest{
		EventID: p.EventID, AccountID: s.AccountID, Scope: p.Scope, DurationHours: p.DurationHours, Muted: true,
	}); err != nil {
		return nil, nil, err
	}
	return map[string]any{"muted": false, "scope": p.Scope}, map[string]any{"muted": true, "scope": p.Scope, "duration_hours": p.DurationHours}, nil
}

package triage

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"nudgebee/services/internal/database/models"
	"nudgebee/services/llm"
	"nudgebee/services/security"

	"github.com/jmoiron/sqlx"
)

// The customer's own alert severity policy (#44040): knowledge bases the account
// mapped to the event_triage agent. For each new alert on such an account, triage
// asks event_triage once, through the chat path, whether a policy line covers the
// alert and which level it sets, writes the answer onto the alert's labels
// (nb_policy_*, like nb_duplicate_of), and uses that level for the score. Later
// re-scores read the labels and never ask again.
//
// Precedence: a per-event human correction > the policy > a class priority pin >
// the class verdict.

const (
	policyStatusOK     = "ok"
	policyStatusFailed = "failed"

	labelPolicyStatus  = "nb_policy_status"
	labelPolicyLevel   = "nb_policy_level"
	labelPolicyLine    = "nb_policy_line"
	labelPolicyKB      = "nb_policy_kb"
	labelPolicyVersion = "nb_policy_version"
	labelPolicyReason  = "nb_policy_reason"
	// labelPolicyFacts identifies the alert facts a decision was made on, so a
	// later firing of the same alert with the same facts reuses it.
	labelPolicyFacts = "nb_policy_facts"
	// labelPolicyFrom names the earlier alert a reused decision was copied from.
	labelPolicyFrom = "nb_policy_from"

	// authorityKBPolicy marks a score whose level the policy set.
	authorityKBPolicy = "kb_policy"
)

var (
	// policyCheckTimeout bounds one check, so a slow llm-server cannot hold a
	// post-process consumer for long.
	policyCheckTimeout = 15 * time.Second
	// policyStateTTL is how long "this account has a policy" is cached.
	policyStateTTL = time.Minute
	// policyPauseAfterFailure stops checks for a while after a failure, so it does
	// not cost every new alert the full timeout: all checks when llm-server could
	// not be reached, one account's when its check timed out (its model is slow,
	// not llm-server).
	policyPauseAfterFailure = time.Minute
)

// Why a check gave no decision, kept on the alert (nb_policy_reason) for the score
// breakdown. A check llm-server answered carries its own reason.
const (
	policyReasonBudget       = "budget_exceeded"
	policyReasonUnreachable  = "unreachable"
	policyReasonTimeout      = "timeout"
	policyReasonPaused       = "paused_after_timeout"
	policyReasonRefused      = "refused"
	policyReasonNoReply      = "no_reply"
	policyReasonCheckFailure = "check_failed"
)

// policyDecidedExclusion keeps retroactive rule writes (rules.go) off alerts whose
// level the policy set. The SQL it joins must name the events table "events".
const policyDecidedExclusion = ` AND NOT (COALESCE(events.labels, '{}'::jsonb) ? '` + labelPolicyLevel + `')`

// Hooks so tests run without llm-server.
var (
	policyStateFn = func(tenant, account string) (llm.TriagePolicyState, error) {
		sc := security.NewRequestContextForTenantAdmin(tenant, slog.Default(), nil, nil)
		if sc.GetSecurityContext() == nil {
			return llm.TriagePolicyState{}, fmt.Errorf("triage policy: no security context for tenant")
		}
		return llm.GetTriagePolicyState(sc, account, policyCheckTimeout)
	}
	policyCheckFn = func(tenant, account string, facts llm.TriagePolicyAlertFacts) (llm.TriagePolicyResult, error) {
		sc := security.NewRequestContextForTenantAdmin(tenant, slog.Default(), nil, nil)
		if sc.GetSecurityContext() == nil {
			return llm.TriagePolicyResult{}, fmt.Errorf("triage policy: no security context for tenant")
		}
		return llm.CheckTriagePolicy(sc, account, systemUserID, facts, policyCheckTimeout)
	}
)

var (
	policyMu           sync.Mutex
	policyHasPolicy    = map[string]policyCacheEntry{} // account -> its policy version; present only when it has a policy
	policyNoPolicy     = map[string]time.Time{}        // account -> cached until; present only when it has none
	policyPausedUntil  time.Time                       // all checks, after llm-server could not be reached
	policyAccountPause = map[string]time.Time{}        // account -> paused until, after its check timed out
)

type policyCacheEntry struct {
	until   time.Time
	version string
}

// accountPolicyVersion returns the account's policy version, or "" when it has no
// policy, cached for a minute. If llm-server cannot be asked, the account is
// treated as having none for now.
func accountPolicyVersion(ctx context.Context, tenant, account string) string {
	now := time.Now()
	policyMu.Lock()
	if e, ok := policyHasPolicy[account]; ok && now.Before(e.until) {
		policyMu.Unlock()
		return e.version
	}
	if until, ok := policyNoPolicy[account]; ok && now.Before(until) {
		policyMu.Unlock()
		return ""
	}
	paused := now.Before(policyPausedUntil)
	policyMu.Unlock()
	if paused {
		return ""
	}
	state, err := policyStateFn(tenant, account)
	policyMu.Lock()
	defer policyMu.Unlock()
	if err != nil {
		slog.WarnContext(ctx, "triage policy: state unavailable", "account_id", account, "error", err)
		if errors.Is(err, llm.ErrTriagePolicyUnreachable) {
			policyPausedUntil = now.Add(policyPauseAfterFailure)
		}
		return ""
	}
	delete(policyHasPolicy, account)
	delete(policyNoPolicy, account)
	if !state.HasPolicy {
		policyNoPolicy[account] = now.Add(policyStateTTL)
		return ""
	}
	version := state.PolicyVersion
	if version == "" {
		version = "unversioned"
	}
	policyHasPolicy[account] = policyCacheEntry{until: now.Add(policyStateTTL), version: version}
	return version
}

// policyFactsFor is what a policy line can refer to.
func policyFactsFor(event *models.Event) llm.TriagePolicyAlertFacts {
	labels := jsonObject(event.Labels)
	label := func(k string) string {
		v, _ := labels[k].(string)
		return strings.TrimSpace(v)
	}
	severity := label("severity_raw")
	if severity == "" {
		severity = deref(event.Priority)
	}
	state := label("email_kind")
	if state == "" {
		state = deref(event.Status)
	}
	desc := deref(event.Description)
	if r := []rune(desc); len(r) > 300 {
		desc = string(r[:300])
	}
	return llm.TriagePolicyAlertFacts{
		Title: event.Title, SubjectType: deref(event.SubjectType), SubjectName: deref(event.SubjectName),
		Client: label("client"), Group: label("group"), SourceTool: label("source_tool"),
		Check: label("checks"), State: state, Severity: severity, Description: desc,
	}
}

// PolicyDecision is what the alert's nb_policy_* labels say.
type PolicyDecision struct {
	Status  string
	Level   string
	Line    string
	KB      string
	Version string
	// Reason says why a check failed.
	Reason string
	// Facts identifies the alert facts the decision was made on; From is the
	// earlier alert a reused decision came from.
	Facts string
	From  string
}

// Applies reports a decision that sets the alert's level.
func (d *PolicyDecision) Applies() bool {
	if d == nil || d.Status != policyStatusOK {
		return false
	}
	_, ok := bandFloorScore[d.Level]
	return ok
}

// policyDecisionFromLabels reads a decision already on the alert, or nil.
func policyDecisionFromLabels(event *models.Event) *PolicyDecision {
	labels := jsonObject(event.Labels)
	status, _ := labels[labelPolicyStatus].(string)
	if status == "" {
		return nil
	}
	str := func(k string) string { v, _ := labels[k].(string); return v }
	return &PolicyDecision{Status: status, Level: str(labelPolicyLevel), Line: str(labelPolicyLine), KB: str(labelPolicyKB),
		Version: str(labelPolicyVersion), Reason: str(labelPolicyReason), Facts: str(labelPolicyFacts), From: str(labelPolicyFrom)}
}

// decidePolicy returns the alert's policy decision. On the consumer path, for an
// account with a policy and an alert not decided yet, it asks llm-server and writes
// the answer onto the alert's labels; otherwise it only reads what is there. It
// never fails triage: an error leaves today's level and a "failed" status.
func decidePolicy(ctx context.Context, db *sqlx.DB, event *models.Event, ask bool) *PolicyDecision {
	if d := policyDecisionFromLabels(event); d != nil || !ask {
		return d
	}
	tenant, account := deref(event.Tenant), deref(event.CloudAccountId)
	if tenant == "" || account == "" || event.Id == "" {
		return nil
	}
	version := accountPolicyVersion(ctx, tenant, account)
	if version == "" {
		return nil
	}
	facts := policyFactsFor(event)
	factsKey := policyFactsKey(facts)
	// A later firing of the same alert, with the same facts and policy, gets the
	// same decision without asking again: one call per alert, a stable level.
	if d := reusedPolicyDecision(ctx, db, event, version, factsKey); d != nil {
		writePolicyLabels(ctx, db, event, d)
		return d
	}
	d := &PolicyDecision{Status: policyStatusFailed}
	if accountPaused(account, time.Now()) {
		d.Reason = policyReasonPaused
		writePolicyLabels(ctx, db, event, d)
		return d
	}
	res, err := policyCheckFn(tenant, account, facts)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "triage policy: check failed", "event_id", event.Id, "account_id", account, "error", err)
		d.Reason = recordCheckFailure(account, err, time.Now())
	case res.Status == "no_policy":
		return nil
	case res.Status == policyStatusOK:
		d.Status, d.Version, d.Facts = policyStatusOK, res.PolicyVersion, factsKey
		if res.Applies {
			d.Level, d.Line = strings.ToUpper(res.Level), res.QuotedLine
			if res.KBRef != nil {
				d.KB = res.KBRef.Name
			}
		}
	default:
		d.Version, d.Reason = res.PolicyVersion, res.Reason
	}
	writePolicyLabels(ctx, db, event, d)
	return d
}

// policyFactsKey identifies the facts a policy line can match on. The description
// is left out: it often carries values that change on every firing (times,
// readings), and it is context, not what a line matches on.
func policyFactsKey(f llm.TriagePolicyAlertFacts) string {
	f.Description = ""
	raw, _ := json.Marshal(f)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:16]
}

// policyReuseWindow bounds how far back a firing looks for an earlier decision,
// so a chronic alert whose checks keep failing does not scan its whole history.
const policyReuseWindow = "30 days"

// reusedPolicyDecision returns the decision of the latest earlier alert, within
// policyReuseWindow, with the same fingerprint in the account that was decided under this policy version on
// the same facts, or nil. Only decisions the policy actually made are reused,
// never failures.
func reusedPolicyDecision(ctx context.Context, db *sqlx.DB, event *models.Event, version, factsKey string) *PolicyDecision {
	fingerprint := deref(event.Fingerprint)
	if db == nil || fingerprint == "" {
		return nil
	}
	var row struct {
		ID     string      `db:"id"`
		Labels models.Json `db:"labels"`
	}
	err := db.GetContext(ctx, &row, `
		SELECT id, labels FROM events
		WHERE fingerprint = $1 AND cloud_account_id = $2 AND id <> $3
		  AND starts_at > now() - interval '`+policyReuseWindow+`'
		  AND labels->>'`+labelPolicyStatus+`' = 'ok'
		  AND labels->>'`+labelPolicyVersion+`' = $4
		  AND labels->>'`+labelPolicyFacts+`' = $5
		ORDER BY starts_at DESC NULLS LAST
		LIMIT 1`, fingerprint, deref(event.CloudAccountId), event.Id, version, factsKey)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			slog.WarnContext(ctx, "triage policy: earlier decision lookup failed", "event_id", event.Id, "error", err)
		}
		return nil
	}
	d := policyDecisionFromLabels(&models.Event{Labels: &row.Labels})
	if d == nil {
		return nil
	}
	d.From = row.ID
	return d
}

// accountPaused reports whether checks for account are paused after a timeout.
func accountPaused(account string, now time.Time) bool {
	policyMu.Lock()
	defer policyMu.Unlock()
	until, ok := policyAccountPause[account]
	if ok && !now.Before(until) {
		delete(policyAccountPause, account)
		return false
	}
	return ok
}

// recordCheckFailure pauses what the failure says is broken and returns the
// reason to keep on the alert. Only an unreachable llm-server pauses every
// account; a timeout pauses the account whose check it was; a budget refusal
// costs nothing to repeat and pauses nothing.
func recordCheckFailure(account string, err error, now time.Time) string {
	policyMu.Lock()
	defer policyMu.Unlock()
	switch {
	case errors.Is(err, llm.ErrTriagePolicyBudgetExceeded):
		return policyReasonBudget
	case errors.Is(err, llm.ErrTriagePolicyUnreachable):
		policyPausedUntil = now.Add(policyPauseAfterFailure)
		return policyReasonUnreachable
	case errors.Is(err, llm.ErrTriagePolicyTimeout):
		policyAccountPause[account] = now.Add(policyPauseAfterFailure)
		return policyReasonTimeout
	case errors.Is(err, llm.ErrTriagePolicyRefused):
		return policyReasonRefused
	case errors.Is(err, llm.ErrTriagePolicyNoReply):
		return policyReasonNoReply
	}
	return policyReasonCheckFailure
}

// writePolicyLabels merges the decision onto the alert's labels, once: a decision
// already there (a redelivered message) is kept.
func writePolicyLabels(ctx context.Context, db *sqlx.DB, event *models.Event, d *PolicyDecision) {
	set := map[string]string{labelPolicyStatus: d.Status}
	for k, v := range map[string]string{labelPolicyLevel: d.Level, labelPolicyLine: d.Line, labelPolicyKB: d.KB, labelPolicyVersion: d.Version,
		labelPolicyReason: d.Reason, labelPolicyFacts: d.Facts, labelPolicyFrom: d.From} {
		if v != "" {
			set[k] = v
		}
	}
	raw, err := json.Marshal(set)
	if err != nil {
		return
	}
	res, err := db.ExecContext(ctx, `
		UPDATE events SET labels = COALESCE(labels, '{}'::jsonb) || $2::jsonb
		WHERE id = $1 AND NOT (COALESCE(labels, '{}'::jsonb) ? '`+labelPolicyStatus+`')`, event.Id, string(raw))
	if err != nil {
		slog.ErrorContext(ctx, "triage policy: failed to store decision", "event_id", event.Id, "error", err)
		return
	}
	// Keep the in-memory alert as the row now is, so nothing that writes it back
	// later drops the decision.
	if n, _ := res.RowsAffected(); n == 0 {
		return
	}
	if labels := jsonObject(event.Labels); labels != nil {
		for k, v := range set {
			labels[k] = v
		}
		return
	}
	var j models.Json
	if json.Unmarshal(raw, &j) == nil {
		event.Labels = &j
	}
}

// applyPolicyDecision puts the decision on the score: a decision that applies sets
// the band to its level (a per-event human correction still wins); any other
// outcome is only recorded for the score breakdown.
func applyPolicyDecision(result *ScoreResult, d *PolicyDecision) {
	if result == nil || d == nil {
		return
	}
	if result.Factors == nil {
		result.Factors = map[string]interface{}{}
	}
	result.Factors["policy_status"] = d.Status
	result.Factors["policy_applies"] = d.Applies()
	if !d.Applies() {
		if d.Reason != "" {
			result.Factors["policy_reason"] = d.Reason
		}
		return
	}
	result.Factors["policy_level"] = d.Level
	result.Factors["policy_line"] = d.Line
	if d.KB != "" {
		result.Factors["policy_kb"] = d.KB
	}
	if a, _ := result.Factors["authority"].(string); a == authorityHumanEvent {
		return
	}
	result.Factors["authority"] = authorityKBPolicy
	result.Factors["band"] = d.Level + ".." + d.Level
	result.Score = clamp(result.Score, bandFloorScore[d.Level], bandCeilScore[d.Level])
	result.Priority = scoreToPriority(result.Score)
	result.Factors["final_score"] = result.Score
	result.Factors["priority"] = result.Priority
}

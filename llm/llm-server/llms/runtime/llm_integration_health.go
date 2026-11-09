package runtime

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"nudgebee/llm/common"
)

// Health of a tenant's own LLM integration (#43662).
//
// When an AI call through the tenant's own LLM integration fails because of that
// integration's credentials or config (the provider rejects its key, the config
// has no endpoint or key, or the provider account is out of credits), llm-server
// stores an "error" verdict in integrations.health under the "*" scope, and the
// Integrations page shows the integration as Unhealthy. llm-server is the only
// writer of that entry; api-server's integrationhealth worker writes only
// per-account keys and never touches "*".
//
// Nothing marks an LLM integration healthy. A verdict goes away when:
//   - a later call through the same slot (the layer that supplied the key:
//     main model, a per-task model or a per-agent model) succeeds, so a fix made
//     at the provider (a re-enabled key, a top-up) clears it within a minute;
//   - an admin saves or toggles the integration (the V1025/V1085 triggers clear
//     the column);
//   - it is older than llmHealthStaleAfter with no new failure, when the reader
//     shows it as unknown.
//
// A failure is written only when all of these hold, so the badge never blames
// the tenant for something that is not theirs:
//   - the call used the tenant's own config, never ours (isCustomerLLMConfig);
//   - retrying cannot fix it (failsOnSameKey); 429s, 5xx and timeouts never count;
//   - for a rejected key or an empty account, the key came from the tenant's
//     config (resolveLLMApiKey), so a 401 on one of our keys is never theirs;
//   - no fallback on another credential ran, since its error can be the final one;
//   - the integration's updated_at is still the one the call read with its
//     config, so a call that started before a fix cannot mark the fixed
//     integration again. The value is compared, not a clock: api-server and
//     llm-server pods each have their own.
//
// A success clears only a verdict for the same slot, and only under the same
// first, third, fourth and last conditions, so one working slot never hides
// another slot's broken key.
//
// Not covered: Bedrock (access keys; its auth failures are 403s, which the
// classifier leaves alone) and Vertex (credential files) report no rejected-key
// verdict; idle integrations are never checked; the few calls that bypass
// GenerateAndTrackLLMContent record nothing.

const (
	llmHealthScope        = "*"
	llmHealthSource       = "llm_call"
	llmHealthStaleAfter   = 24 * time.Hour
	llmHealthWriteTimeout = 2 * time.Second
	// llmHealthRewriteAfter limits how often one pod rewrites the same verdict
	// while an integration keeps failing, and how often it tries to clear one
	// while the slot keeps working.
	llmHealthRewriteAfter = time.Minute
	llmHealthReasonMax    = 200
)

// llmHealthFailure is one verdict the writer stores. version is the
// integration's updated_at as read with the config the call used.
type llmHealthFailure struct {
	integrationID string
	slot          string
	reason        string
	version       string
}

// llmHealthRecovery is a successful call through a slot of the tenant's
// integration, which clears a verdict that names the same slot.
type llmHealthRecovery struct {
	integrationID string
	slot          string
	version       string
}

// llmHealthFailureFor decides whether a failed call says something about the
// tenant's integration, and if so which integration and what to show.
func llmHealthFailureFor(f *LLMFailure, res *LLMConfigResolution, accountId, agentName string, otherCredentialTried bool) (llmHealthFailure, bool) {
	if f == nil || res == nil || !f.CustomerConfig || !f.Kind.failsOnSameKey() || otherCredentialTried {
		return llmHealthFailure{}, false
	}
	if res.integrationID == "" {
		return llmHealthFailure{}, false
	}
	_, keySource := resolveLLMApiKey(accountId, f.Provider, agentName, agentName != "", res)
	if f.Kind != LLMFailureMissingCredential && !isCustomerKeySource(keySource) {
		return llmHealthFailure{}, false
	}
	slot, label := llmHealthSlot(res, keySource, agentName)
	return llmHealthFailure{
		integrationID: res.integrationID,
		slot:          slot,
		reason:        llmHealthReason(f.Kind, label),
		version:       res.integrationVersion,
	}, true
}

// llmHealthRecoveryFor decides whether a successful call proves a slot of the
// tenant's integration works: the tenant's own config and key served it, and no
// fallback on another credential ran (which may be what succeeded).
func llmHealthRecoveryFor(res *LLMConfigResolution, accountId, agentName string, otherCredentialTried bool) (llmHealthRecovery, bool) {
	if res == nil || otherCredentialTried || res.integrationID == "" || !isCustomerLLMConfig(res) {
		return llmHealthRecovery{}, false
	}
	_, keySource := resolveLLMApiKey(accountId, res.Provider, agentName, agentName != "", res)
	if !isCustomerKeySource(keySource) {
		return llmHealthRecovery{}, false
	}
	slot, _ := llmHealthSlot(res, keySource, agentName)
	return llmHealthRecovery{integrationID: res.integrationID, slot: slot, version: res.integrationVersion}, true
}

// isCustomerKeySource reports whether resolveLLMApiKey found the key in the
// tenant's own config: a db pin (isCustomerLLMConfig rules out env pins) or a
// DB layer.
func isCustomerKeySource(source string) bool {
	switch source {
	case llmKeySourcePinned, llmKeySourceDBGlobal, llmKeySourceDBTier, llmKeySourceDBAgent:
		return true
	}
	return false
}

// llmHealthSlot names the part of the integration that failed or worked: the
// layer that supplied the key, or, when there was no key, the layer that chose
// the model. It returns a stable id, stored with the verdict so a success can
// match it, and the words the reason uses.
func llmHealthSlot(res *LLMConfigResolution, keySource, agentName string) (string, string) {
	switch keySource {
	case llmKeySourceDBGlobal:
		return llmMainModelSlot()
	case llmKeySourceDBTier:
		return llmTierSlot(res.Tier)
	case llmKeySourceDBAgent:
		return llmAgentSlot(agentName)
	}
	if parsed, err := ParseConfigSourceId(res.PinnedConfigSource); err == nil && parsed != nil {
		switch parsed.Scope {
		case "tier":
			return llmTierSlot(ModelTier(parsed.Name))
		case "agent":
			return llmAgentSlot(parsed.Name)
		}
		return llmMainModelSlot()
	}
	switch res.Source {
	case LlmConfigSourceDBTier:
		return llmTierSlot(res.Tier)
	case "db-agent":
		return llmAgentSlot(agentName)
	}
	return llmMainModelSlot()
}

func llmMainModelSlot() (string, string) { return "main", "the main model" }

func llmTierSlot(tier ModelTier) (string, string) {
	if tier == "" {
		return llmMainModelSlot()
	}
	return "tier:" + string(tier), fmt.Sprintf("the %s model", tier)
}

func llmAgentSlot(agentName string) (string, string) {
	if agentName == "" {
		return llmMainModelSlot()
	}
	return "agent:" + agentName, fmt.Sprintf("the model set for the %s agent", agentName)
}

// llmHealthReason is the sentence the Integrations page shows. Fixed wording
// only: provider error text can quote endpoints and request details.
func llmHealthReason(kind LLMFailureKind, slotLabel string) string {
	var reason string
	switch kind {
	case LLMFailureInvalidKey:
		reason = fmt.Sprintf("AI calls are failing: the provider rejected the API key for %s.", slotLabel)
	case LLMFailureOutOfCredits:
		reason = fmt.Sprintf("AI calls are failing: the provider account for %s is out of credits or quota.", slotLabel)
	default:
		reason = fmt.Sprintf("AI calls are failing: the settings for %s are missing an endpoint or credential.", slotLabel)
	}
	return common.TruncateHead(reason, llmHealthReasonMax)
}

// llmHealthRecentPruneAbove is the size at which llmHealthDue starts dropping
// expired entries.
const llmHealthRecentPruneAbove = 1000

var (
	llmHealthRecentMu sync.Mutex
	// llmHealthRecent is when this pod last wrote each (integration, reason)
	// verdict, or last tried to clear one for each (integration, slot).
	llmHealthRecent = map[string]time.Time{}
	// llmHealthLastPrune bounds the expired-entry sweep to once per
	// llmHealthRewriteAfter, so a map that stays large (many integrations
	// failing at once) is not rescanned on every failed call.
	llmHealthLastPrune time.Time
)

// llmHealthStore writes one verdict and llmHealthClear removes one; each
// reports whether a row changed. Variables so tests can capture them without a
// database.
var (
	llmHealthStore = writeLLMHealthFailure
	llmHealthClear = clearLLMHealthVerdict
)

// recordLLMIntegrationFailure stores a verdict for a failed call when the
// failure is the tenant integration's own. It never blocks or fails the call:
// the write runs in the background with a short timeout.
func recordLLMIntegrationFailure(f *LLMFailure, res *LLMConfigResolution, accountId, agentName string, otherCredentialTried bool) {
	failure, ok := llmHealthFailureFor(f, res, accountId, agentName, otherCredentialTried)
	if !ok {
		return
	}
	now := time.Now()
	if !llmHealthDue("fail\x00"+failure.integrationID+"\x00"+failure.reason, now) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), llmHealthWriteTimeout)
		defer cancel()
		written, err := llmHealthStore(ctx, failure, now)
		log := slog.With("integration_id", failure.integrationID, "account_id", accountId, "kind", string(f.Kind))
		switch {
		case err != nil:
			log.Warn("llm-integration-health: unable to record failure", "error", err)
		case written:
			log.Info("llm-integration-health: recorded failure", "reason", failure.reason)
		default:
			log.Debug("llm-integration-health: not recorded (integration disabled, gone, or saved after the call read it)")
		}
	}()
}

// recordLLMIntegrationSuccess clears the verdict for the slot a successful call
// used. At most one attempt per (integration, slot) per minute on each pod, and
// the statement matches no row unless that verdict is stored, so a healthy
// integration costs no write.
func recordLLMIntegrationSuccess(res *LLMConfigResolution, accountId, agentName string, otherCredentialTried bool) {
	recovery, ok := llmHealthRecoveryFor(res, accountId, agentName, otherCredentialTried)
	if !ok {
		return
	}
	if !llmHealthDue("ok\x00"+recovery.integrationID+"\x00"+recovery.slot, time.Now()) {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), llmHealthWriteTimeout)
		defer cancel()
		cleared, err := llmHealthClear(ctx, recovery)
		log := slog.With("integration_id", recovery.integrationID, "account_id", accountId, "slot", recovery.slot)
		switch {
		case err != nil:
			log.Warn("llm-integration-health: unable to clear verdict", "error", err)
		case cleared:
			log.Info("llm-integration-health: cleared verdict after a successful call")
		}
	}()
}

// llmHealthDue reports whether this pod should act on key now, and marks it
// done. Once a minute is enough: a verdict only needs to stay fresh against
// llmHealthStaleAfter, and a clear only needs to follow a fix promptly.
func llmHealthDue(key string, now time.Time) bool {
	llmHealthRecentMu.Lock()
	defer llmHealthRecentMu.Unlock()
	if last, seen := llmHealthRecent[key]; seen && now.Sub(last) < llmHealthRewriteAfter {
		return false
	}
	llmHealthRecent[key] = now
	if len(llmHealthRecent) > llmHealthRecentPruneAbove && now.Sub(llmHealthLastPrune) >= llmHealthRewriteAfter {
		llmHealthLastPrune = now
		for k, t := range llmHealthRecent {
			if now.Sub(t) >= llmHealthRewriteAfter {
				delete(llmHealthRecent, k)
			}
		}
	}
	return true
}

// llmHealthUnchangedSince is the guard both statements share: the row is still
// the version of the integration the call read its config from.
const llmHealthUnchangedSince = `COALESCE(updated_at::text, '') = $5`

// writeLLMHealthFailure stores the verdict under the "*" key in one statement,
// leaving every other key alone (a stored value that is not an object, such as
// JSON null, would turn the merge into an array, so it starts from {}).
// failing_since is kept while the stored entry is already ours. The row is
// written only while it is an enabled LLM integration that was not saved after
// the failing call read its config.
func writeLLMHealthFailure(ctx context.Context, failure llmHealthFailure, now time.Time) (bool, error) {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return false, fmt.Errorf("writeLLMHealthFailure: %w", err)
	}
	entry, err := json.Marshal(map[string]any{
		"status":              "error",
		"reason":              failure.reason,
		"slot":                failure.slot,
		"source":              llmHealthSource,
		"last_checked_at":     now.UTC().Format(time.RFC3339),
		"stale_after_seconds": int(llmHealthStaleAfter.Seconds()),
	})
	if err != nil {
		return false, fmt.Errorf("writeLLMHealthFailure: encode entry: %w", err)
	}
	result, err := dbms.Db.ExecContext(ctx, `
		UPDATE integrations
		SET health = (CASE WHEN jsonb_typeof(health) = 'object' THEN health ELSE '{}'::jsonb END) || jsonb_build_object($2::text,
			$3::jsonb || jsonb_build_object('failing_since', COALESCE(
				CASE WHEN health -> $2::text ->> 'source' = $4 THEN health -> $2::text ->> 'failing_since' END,
				$3::jsonb ->> 'last_checked_at')))
		WHERE id = $1::uuid AND type = 'llm' AND status = 'enabled'
		  AND `+llmHealthUnchangedSince,
		failure.integrationID, llmHealthScope, string(entry), llmHealthSource, failure.version)
	if err != nil {
		return false, fmt.Errorf("writeLLMHealthFailure: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("writeLLMHealthFailure: rows affected: %w", err)
	}
	return n > 0, nil
}

// clearLLMHealthVerdict removes the "*" verdict when it is ours and names the
// slot that just worked, on the version of the integration the call read.
// Anything else (no verdict, another slot's, a newer save) matches no row.
func clearLLMHealthVerdict(ctx context.Context, recovery llmHealthRecovery) (bool, error) {
	dbms, err := common.GetDatabaseManager(common.Metastore)
	if err != nil {
		return false, fmt.Errorf("clearLLMHealthVerdict: %w", err)
	}
	result, err := dbms.Db.ExecContext(ctx, `
		UPDATE integrations
		SET health = health - $2::text
		WHERE id = $1::uuid
		  AND health -> $2::text ->> 'source' = $3
		  AND health -> $2::text ->> 'slot' = $4
		  AND `+llmHealthUnchangedSince,
		recovery.integrationID, llmHealthScope, llmHealthSource, recovery.slot, recovery.version)
	if err != nil {
		return false, fmt.Errorf("clearLLMHealthVerdict: %w", err)
	}
	n, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("clearLLMHealthVerdict: rows affected: %w", err)
	}
	return n > 0, nil
}

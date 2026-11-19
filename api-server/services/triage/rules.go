package triage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"nudgebee/services/common"
	"nudgebee/services/event/types"
	"nudgebee/services/internal/database/models"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/lib/pq"
)

// triageSourceGroups maps the Source filter's dropdown value (TriageRuleModal.tsx:
// kubernetes/prometheus/pagerduty/datadog) to the raw values nudgebee writes to
// events.source for that platform. Before this (NB-40110), a rule's match_source
// was compared to events.source literally, so only "prometheus" ever matched -
// events are recorded under vendor/webhook-specific values like
// "kubernetes_api_server" or "pagerduty_webhook", never the friendly group name.
// The prometheus group also covers the webhook/legacy sources that carry the
// same alert (same grouping eventrule.MuteEventSources uses for mute targeting).
var triageSourceGroups = map[string][]string{
	"kubernetes": {"kubernetes_api_server"},
	"prometheus": {"prometheus", "prometheus_alertmanager_webhook", "nudgebee", "prometheus_user"},
	"pagerduty":  {"pagerduty_webhook"},
	"datadog":    {"datadog_webhook"},
	// Pushed CloudWatch alarms were stored as AWS_EventBridge before they were
	// stored as AWS_CloudWatch_Alarm; a rule or mute written then still covers them.
	"AWS_EventBridge": {"AWS_EventBridge", "AWS_CloudWatch_Alarm"},
	// Azure alerts arrive as Azure_Monitor_Alert (collector) or azure_monitor_webhook (integration).
	"azure_monitor_webhook": {"azure_monitor_webhook", "Azure_Monitor_Alert"},
}

// triageMatchSources expands a rule's Source filter value into the raw event
// sources it should match. A value with no known group (e.g. a suppression rule
// that stores a raw source directly, like "AWS_CloudWatch_Alarm") still matches
// literally.
func triageMatchSources(matchSource string) []string {
	if sources, ok := triageSourceGroups[matchSource]; ok {
		return sources
	}
	return []string{matchSource}
}

// TriageSource is one selectable Source option for the Create/Edit Triage Rule form. Value is
// saved to a rule's match_source; Provider scopes it to one platform (empty = cross-platform).
type TriageSource struct {
	Label    string `json:"label"`
	Value    string `json:"value"`
	Provider string `json:"provider"`
}

// triageSourceCatalog maps known raw event sources to their friendly, grouped dropdown option. It is
// the label/grouping overlay for ListTriageSources, and the fallback when there is no account. Values
// line up with triageMatchSources.
var triageSourceCatalog = []TriageSource{
	{Label: "Kubernetes", Value: "kubernetes", Provider: "K8s"},
	{Label: "Prometheus", Value: "prometheus", Provider: "K8s"},
	{Label: "AWS CloudWatch & EventBridge", Value: "AWS_EventBridge", Provider: "AWS"},
	{Label: "GCP Metric Alert", Value: "GCP_Metric_Alert", Provider: "GCP"},
	{Label: "Azure Monitor", Value: "azure_monitor_webhook", Provider: "Azure"},
	{Label: "PagerDuty", Value: "pagerduty"},
	{Label: "Datadog", Value: "datadog"},
}

func catalogForProvider(provider string) []TriageSource {
	if provider == "" {
		return triageSourceCatalog
	}
	out := make([]TriageSource, 0, len(triageSourceCatalog))
	for _, s := range triageSourceCatalog {
		if s.Provider == "" || strings.EqualFold(s.Provider, provider) {
			out = append(out, s)
		}
	}
	return out
}

// ListTriageSources builds the Source options from the account's own event sources: each raw source
// collapses into its curated grouped option, or shows title-cased if uncurated. No accountSources
// (multi-account / unknown) falls back to the curated catalog for the provider.
func ListTriageSources(provider string, accountSources []string) []TriageSource {
	if len(accountSources) == 0 {
		return catalogForProvider(provider)
	}

	// Reverse index: each raw events.source -> the curated option that groups/labels it.
	byRaw := map[string]TriageSource{}
	for _, s := range triageSourceCatalog {
		for _, raw := range triageMatchSources(s.Value) {
			byRaw[raw] = s
		}
	}

	out := []TriageSource{}
	added := map[string]bool{}
	for _, raw := range accountSources {
		if raw == "" {
			continue
		}
		opt, known := byRaw[raw]
		if !known {
			opt = TriageSource{Label: titleCaseSource(raw), Value: raw}
		}
		if added[opt.Value] {
			continue
		}
		added[opt.Value] = true
		out = append(out, opt)
	}
	return out
}

// titleCaseSource: "Azure_Monitor_Alert" -> "Azure Monitor Alert".
func titleCaseSource(s string) string {
	parts := strings.Split(s, "_")
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return strings.Join(parts, " ")
}

// CheckTriageRules evaluates all matching rules for an event and returns the result
func CheckTriageRules(ctx context.Context, db *sqlx.DB, event *models.Event, occurrenceNumber int) (*TriageRuleResult, error) {
	return checkTriageRules(ctx, db, event, occurrenceNumber, true)
}

// checkTriageRules is CheckTriageRules. decideMaintenance evaluates
// maintenance_window rules, which only the consumer path does: a re-score reads
// the stored decision instead, and must not record a match it did not apply.
func checkTriageRules(ctx context.Context, db *sqlx.DB, event *models.Event, occurrenceNumber int, decideMaintenance bool) (*TriageRuleResult, error) {
	if event.CloudAccountId == nil || event.Tenant == nil {
		return nil, nil
	}

	// Load matching rules sorted by priority
	rules, err := LoadMatchingRules(ctx, db, *event.Tenant, *event.CloudAccountId)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to load triage rules", "error", err)
		return nil, err
	}

	if len(rules) == 0 {
		return nil, nil
	}

	// Ensure background worker is running for batch updates
	initBatcher.Do(func() {
		go runRuleMatchBatcher(context.Background(), db)
	})

	// Evaluate rules in priority order
	var suppressionResult *SuppressionResult
	var scoreAdjustment *ScoreAdjustment
	var autoClassification *AutoClassification
	var maintenance *MaintenanceMatch
	var suppressionRuleID, scoringRuleID, classificationRuleID string
	var matches []pendingMatch
	fireTime := maintenanceFireTime(event, time.Now())

	for _, rule := range rules {
		if !MatchesRuleWithOccurrence(event, &rule, occurrenceNumber) {
			continue
		}

		switch rule.RuleType {
		case RuleTypeSuppression:
			if suppressionResult == nil {
				suppressionResult = applySuppressionRule(&rule)
				suppressionRuleID = rule.ID
				// Send rule ID to batch channel
				select {
				case matchCountChan <- rule.ID:
				default:
					slog.WarnContext(ctx, "matchCountChan is full, dropping match count update", "rule_id", rule.ID)
				}
				matches = append(matches, pendingMatch{rule.ID, rule.RuleType, rule.Action})
				slog.InfoContext(ctx, "Suppression rule matched",
					"event_id", event.Id,
					"rule_id", rule.ID,
					"action", suppressionResult.Action,
				)
			}
		case RuleTypeScoring:
			// Scoring rules stack: all matching scoring rules contribute their adjustments
			adj := applyScoringRule(&rule)
			if scoreAdjustment == nil {
				scoreAdjustment = adj
				scoringRuleID = rule.ID // First scoring rule becomes the primary
			} else {
				scoreAdjustment.Adjustment += adj.Adjustment
			}
			scoreAdjustment.RuleIDs = append(scoreAdjustment.RuleIDs, rule.ID)
			if rule.IsSystemRule {
				scoreAdjustment.SystemAdjustment += adj.Adjustment
			}
			// Send rule ID to batch channel
			select {
			case matchCountChan <- rule.ID:
			default:
				slog.WarnContext(ctx, "matchCountChan is full, dropping match count update", "rule_id", rule.ID)
			}
			matches = append(matches, pendingMatch{rule.ID, rule.RuleType, rule.Action})
			slog.InfoContext(ctx, "Scoring rule matched",
				"event_id", event.Id,
				"rule_id", rule.ID,
				"adjustment", adj.Adjustment,
				"cumulative_adjustment", scoreAdjustment.Adjustment,
			)
		case RuleTypeClassification:
			if autoClassification == nil {
				autoClassification = applyClassificationRule(&rule)
				classificationRuleID = rule.ID
				// Send rule ID to batch channel
				select {
				case matchCountChan <- rule.ID:
				default:
					slog.WarnContext(ctx, "matchCountChan is full, dropping match count update", "rule_id", rule.ID)
				}
				matches = append(matches, pendingMatch{rule.ID, rule.RuleType, rule.Action})
				slog.InfoContext(ctx, "Classification rule matched",
					"event_id", event.Id,
					"rule_id", rule.ID,
					"classification", autoClassification.Classification,
				)
			}
		case RuleTypeMaintenanceWindow:
			// The schedule is checked here, for this type only, so the generic matcher
			// and its other callers (resolvePriorityPin, mutes) are untouched.
			if maintenance != nil || !decideMaintenance {
				continue
			}
			m := matchMaintenanceRule(&rule, fireTime)
			if m == nil {
				continue
			}
			maintenance = m
			select {
			case matchCountChan <- rule.ID:
			default:
				slog.WarnContext(ctx, "matchCountChan is full, dropping match count update", "rule_id", rule.ID)
			}
			matches = append(matches, pendingMatch{rule.ID, rule.RuleType, rule.Action})
			slog.InfoContext(ctx, "Maintenance window rule matched",
				"event_id", event.Id,
				"rule_id", rule.ID,
				"window", m.Window,
			)
		}
	}

	// Insert match records for drilldown tracking (all winning rules per type)
	if len(matches) > 0 && event.CloudAccountId != nil && event.Tenant != nil {
		if err := insertRuleMatches(ctx, db, event.Id, *event.CloudAccountId, *event.Tenant, matches); err != nil {
			slog.WarnContext(ctx, "Failed to insert rule match records", "error", err, "event_id", event.Id)
			// Non-fatal: don't fail triage on tracking error
		}
	}

	// Return nil if no rules matched
	if suppressionResult == nil && scoreAdjustment == nil && autoClassification == nil && maintenance == nil {
		return nil, nil
	}

	// Build result from matched rules
	result := &TriageRuleResult{
		Suppression:        suppressionResult,
		ScoreAdjustment:    scoreAdjustment,
		AutoClassification: autoClassification,
		Maintenance:        maintenance,
	}

	// Set the primary action and rule ID based on priority
	if suppressionResult != nil && suppressionResult.Action == ActionDrop {
		result.Action = ActionDrop
		result.RuleType = RuleTypeSuppression
		result.RuleID = suppressionRuleID
	} else if suppressionResult != nil {
		result.Action = suppressionResult.Action
		result.RuleType = RuleTypeSuppression
		result.RuleID = suppressionRuleID
	} else if autoClassification != nil {
		result.Action = autoClassification.Classification
		result.RuleType = RuleTypeClassification
		result.RuleID = classificationRuleID
	} else if scoreAdjustment != nil {
		result.Action = ActionAdjustScore
		result.RuleType = RuleTypeScoring
		result.RuleID = scoringRuleID
	} else if maintenance != nil {
		// No action of its own in ApplyTriageRuleActions; the score applies it.
		result.Action = ActionPauseNotifications
		result.RuleType = RuleTypeMaintenanceWindow
		result.RuleID = maintenance.RuleID
	}

	return result, nil
}

type triageRulesCacheEntry struct {
	rules     []TriageRule
	expiresAt time.Time
}

var (
	triageRulesCache   = make(map[string]triageRulesCacheEntry)
	triageRulesCacheMu sync.RWMutex
	triageRulesTTL     = 60 * time.Second
)

func init() {
	common.OnReplicaBroadcast(common.ChangeTriageRules, common.ReplicaHandler{
		OnKeys: func(tenantIDs []string) {
			triageRulesCacheMu.Lock()
			defer triageRulesCacheMu.Unlock()
			for key := range triageRulesCache {
				for _, tenantID := range tenantIDs {
					if strings.HasPrefix(key, tenantID+":") {
						delete(triageRulesCache, key)
						break
					}
				}
			}
		},
		OnAll: func() {
			triageRulesCacheMu.Lock()
			defer triageRulesCacheMu.Unlock()
			triageRulesCache = make(map[string]triageRulesCacheEntry)
		},
	})
}

// ClearTriageRulesCache drops the tenant's cached rules on every replica. Call
// it after rules, mutes, overrides or classifications change. Rules are cached
// per tenant:account, and a tenant-wide rule applies to all of the tenant's
// accounts, so the whole tenant is dropped; an empty tenantID (a system rule)
// drops every tenant.
func ClearTriageRulesCache(tenantID string) {
	if tenantID == "" {
		common.ReplicaBroadcastAll(context.Background(), common.ChangeTriageRules)
		return
	}
	common.ReplicaBroadcast(context.Background(), common.ChangeTriageRules, tenantID)
}

// LoadMatchingRules loads all enabled rules for the given tenant/account
// System rules (tenant_id IS NULL AND account_id IS NULL) are included unless overridden
func LoadMatchingRules(ctx context.Context, db *sqlx.DB, tenantID, accountID string) ([]TriageRule, error) {
	if tenantID == "" {
		return nil, fmt.Errorf("tenant ID cannot be empty")
	}

	cacheKey := tenantID + ":" + accountID

	triageRulesCacheMu.RLock()
	entry, found := triageRulesCache[cacheKey]
	if found && time.Now().Before(entry.expiresAt) {
		if entry.rules == nil {
			triageRulesCacheMu.RUnlock()
			return nil, nil
		}
		// Return a copy of the slice to prevent concurrent modification/data races
		rulesCopy := make([]TriageRule, len(entry.rules))
		copy(rulesCopy, entry.rules)
		triageRulesCacheMu.RUnlock()
		return rulesCopy, nil
	}
	triageRulesCacheMu.RUnlock()

	// First, get overrides for this account
	overrides, err := getAccountOverrides(ctx, db, accountID)
	if err != nil {
		slog.WarnContext(ctx, "Failed to get account overrides", "error", err)
		overrides = make(map[string]bool)
	}

	query := `
		SELECT
			id, tenant_id, account_id, rule_type,
			match_source, match_alertname, match_namespace, match_service,
			match_fingerprint, match_labels, match_priority, match_finding_type,
			match_occurrence_greater_than,
			action, action_value, priority, is_editable, can_override,
			enabled, effective_from, effective_until,
			name, description, reason,
			created_by, updated_by, created_at, updated_at,
			match_count, last_matched_at,
			apply_to_existing, schedule
		FROM event_triage_rules
		WHERE enabled = TRUE
		  AND (tenant_id IS NULL OR tenant_id = $1)
		  AND (account_id IS NULL OR account_id = $2)
		  AND (effective_from IS NULL OR effective_from <= NOW())
		  AND (effective_until IS NULL OR effective_until > NOW())
		ORDER BY priority ASC
	`

	var rules []TriageRule
	err = db.SelectContext(ctx, &rules, query, tenantID, accountID)
	if err != nil {
		return nil, err
	}

	// Filter out overridden system rules and set computed fields
	filteredRules := make([]TriageRule, 0, len(rules))
	for i := range rules {
		rule := &rules[i]
		// Check if this is a system rule (tenant_id AND account_id are both NULL)
		rule.IsSystemRule = rule.TenantID == nil && rule.AccountID == nil

		// Check if system rule is overridden for this account
		if rule.IsSystemRule {
			if disabled, exists := overrides[rule.ID]; exists && disabled {
				rule.IsOverridden = true
				// Skip this rule since it's disabled for this account
				continue
			}
		}

		filteredRules = append(filteredRules, *rule)
	}

	triageRulesCacheMu.Lock()
	triageRulesCache[cacheKey] = triageRulesCacheEntry{
		rules:     filteredRules,
		expiresAt: time.Now().Add(triageRulesTTL),
	}
	triageRulesCacheMu.Unlock()

	return filteredRules, nil
}

// getAccountOverrides returns a map of system_rule_id -> disabled for an account
func getAccountOverrides(ctx context.Context, db *sqlx.DB, accountID string) (map[string]bool, error) {
	query := `
		SELECT system_rule_id, disabled
		FROM event_triage_rule_overrides
		WHERE account_id = $1
	`

	type override struct {
		SystemRuleID string `db:"system_rule_id"`
		Disabled     bool   `db:"disabled"`
	}

	var overrides []override
	err := db.SelectContext(ctx, &overrides, query, accountID)
	if err != nil {
		return nil, err
	}

	result := make(map[string]bool)
	for _, o := range overrides {
		result[o.SystemRuleID] = o.Disabled
	}
	return result, nil
}

// getScopedMatchCounts returns match counts for the given rule IDs scoped by account or tenant.
// If cloudAccountID is provided, counts are scoped to that account; otherwise scoped to tenant.
func getScopedMatchCounts(ctx context.Context, db *sqlx.DB, ruleIDs []string, cloudAccountID, tenantID string) map[string]int {
	result := make(map[string]int)
	if len(ruleIDs) == 0 {
		return result
	}

	var query string
	var args []interface{}

	if cloudAccountID != "" {
		query = `
			SELECT rule_id, COUNT(*) as cnt
			FROM event_triage_rule_matches
			WHERE rule_id = ANY($1) AND cloud_account_id = $2
			GROUP BY rule_id
		`
		args = []interface{}{pq.Array(ruleIDs), cloudAccountID}
	} else {
		query = `
			SELECT rule_id, COUNT(*) as cnt
			FROM event_triage_rule_matches
			WHERE rule_id = ANY($1) AND tenant_id = $2
			GROUP BY rule_id
		`
		args = []interface{}{pq.Array(ruleIDs), tenantID}
	}

	type ruleCount struct {
		RuleID string `db:"rule_id"`
		Count  int    `db:"cnt"`
	}

	var counts []ruleCount
	err := db.SelectContext(ctx, &counts, query, args...)
	if err != nil {
		slog.WarnContext(ctx, "Failed to get scoped match counts", "error", err)
		return result
	}

	for _, c := range counts {
		result[c.RuleID] = c.Count
	}
	return result
}

// MatchesRule checks if an event matches all criteria of a rule (AND logic)
// Note: For rules with occurrence-based matching, use MatchesRuleWithOccurrence instead
func MatchesRule(event *models.Event, rule *TriageRule) bool {
	return MatchesRuleWithOccurrence(event, rule, 0)
}

// MatchesRuleWithOccurrence checks if an event matches all criteria of a rule (AND logic)
// occurrenceNumber is the event's position in its duplicate chain (1 = first, 2 = second, etc.)
func MatchesRuleWithOccurrence(event *models.Event, rule *TriageRule, occurrenceNumber int) bool {
	// Check occurrence number (for system duplicate rule)
	// If rule has match_occurrence_greater_than set, event must have occurrence > that value
	if rule.MatchOccurrenceGreaterThan != nil {
		// If we don't have occurrence info (occurrenceNumber == 0), this rule doesn't match
		// An occurrence of 0 means the event hasn't been processed for duplicates yet
		if occurrenceNumber <= *rule.MatchOccurrenceGreaterThan {
			return false
		}
	}

	// Check fingerprint (exact match)
	if rule.MatchFingerprint != nil && *rule.MatchFingerprint != "" {
		if event.Fingerprint == nil || *event.Fingerprint != *rule.MatchFingerprint {
			return false
		}
	}

	// Check alertname (regex match against aggregation_key)
	if rule.MatchAlertname != nil && *rule.MatchAlertname != "" {
		if event.AggregationKey == nil || !matchesRegex(*event.AggregationKey, *rule.MatchAlertname) {
			return false
		}
	}

	// Check namespace (exact match)
	if rule.MatchNamespace != nil && *rule.MatchNamespace != "" {
		if event.SubjectNamespace == nil || *event.SubjectNamespace != *rule.MatchNamespace {
			return false
		}
	}

	// Check service (regex match on subject_owner)
	if rule.MatchService != nil && *rule.MatchService != "" {
		if event.SubjectOwner == nil || !matchesRegex(*event.SubjectOwner, *rule.MatchService) {
			return false
		}
	}

	// Check source (event.Source must be one of the raw sources the rule's Source group covers).
	// Checks the map directly rather than calling triageMatchSources, which would allocate a
	// throwaway slice for every unmapped source on this per-event hot path.
	if rule.MatchSource != nil && *rule.MatchSource != "" {
		if event.Source == nil {
			return false
		}
		if sources, ok := triageSourceGroups[*rule.MatchSource]; ok {
			if !slices.Contains(sources, *event.Source) {
				return false
			}
		} else if *rule.MatchSource != *event.Source {
			return false
		}
	}

	// Check priority (exact match on the uppercase event priority; see eventPriorityMatch)
	if rule.MatchPriority != nil && *rule.MatchPriority != "" {
		if event.Priority == nil || *event.Priority != eventPriorityMatch(*rule.MatchPriority) {
			return false
		}
	}

	// Check finding type (exact match)
	if rule.MatchFindingType != nil && *rule.MatchFindingType != "" {
		if event.FindingType == nil || *event.FindingType != *rule.MatchFindingType {
			return false
		}
	}

	// Check labels (JSONB containment)
	if rule.MatchLabels != nil && *rule.MatchLabels != "" {
		if !matchesLabels(event.Labels, *rule.MatchLabels) {
			return false
		}
	}

	return true
}

// getEventOccurrenceNumber returns the occurrence number for an event from event_duplicates
// Returns 0 if not found (meaning event hasn't been processed for duplicates or is the first)
func getEventOccurrenceNumber(ctx context.Context, db *sqlx.DB, eventID, fingerprint, cloudAccountID string) int {
	query := `
		SELECT occurrence_number
		FROM event_duplicates
		WHERE event_id = $1
		  AND fingerprint = $2
		  AND cloud_account_id = $3
		LIMIT 1
	`

	var occurrenceNumber int
	err := db.GetContext(ctx, &occurrenceNumber, query, eventID, fingerprint, cloudAccountID)
	if err != nil {
		// Not found or error - return 0 (will be treated as first occurrence)
		return 0
	}

	return occurrenceNumber
}

// ApplyTriageRuleActions applies the rule actions to an event
// Only applies the winning rule type's actions based on priority:
// Suppression > Classification > Scoring
func ApplyTriageRuleActions(ctx context.Context, db *sqlx.DB, event *models.Event, result *TriageRuleResult) error {
	if result == nil {
		return nil
	}

	// Track which rule updated this event (for UI linking)
	if result.RuleID != "" {
		if err := AddTriageRuleLabel(ctx, db, event.Id, result.RuleID); err != nil {
			slog.WarnContext(ctx, "Failed to add triage rule label", "error", err, "event_id", event.Id, "rule_id", result.RuleID)
		}
	}

	// Only apply the winning rule type's actions (based on result.RuleType set by CheckTriageRules)
	// This prevents lower-priority rules from overwriting higher-priority rule actions
	switch result.RuleType {
	case RuleTypeSuppression:
		// Apply suppression
		if result.Suppression != nil {
			newStatus := result.Suppression.NewStatus
			if err := updateEventNBStatusFromEvent(ctx, db, event.Id, newStatus); err != nil {
				return err
			}

			// Create classification record for suppression (so drilldown works)
			if event.CloudAccountId != nil && event.Tenant != nil {
				// A muted firing was silenced on purpose, not judged to be noise:
				// alert-quality and analytics tell the two apart by reason code.
				reasonCode := "known_noise"
				if result.Suppression.Muted {
					reasonCode = ReasonCodeMuted
				}
				classificationID := uuid.New().String()
				systemUserID := "00000000-0000-0000-0000-000000000000" // System UUID for auto-suppression
				classification := EventClassification{
					ID:             classificationID,
					EventID:        event.Id,
					CloudAccountID: *event.CloudAccountId,
					TenantID:       *event.Tenant,
					Classification: ClassificationFalsePositive,
					ReasonCode:     reasonCode,
					ApplyScope:     ApplyScopeThisEvent,
					ClassifiedBy:   systemUserID,
					ClassifiedAt:   time.Now().UTC(),
					RuleID:         &result.RuleID,
				}

				if err := insertClassification(ctx, db, &classification); err != nil {
					slog.WarnContext(ctx, "Failed to insert suppression classification record", "error", err)
				}

				// Log to event_history for timeline API
				logClassificationToHistory(ctx, db, event.Id, *event.CloudAccountId, *event.Tenant, systemUserID, ClassificationFalsePositive)
			}

			slog.InfoContext(ctx, "Applied suppression rule",
				"event_id", event.Id,
				"new_status", newStatus,
				"rule_id", result.RuleID,
			)
		}

	case RuleTypeClassification:
		// Apply auto-classification
		if result.AutoClassification != nil {
			if err := applyAutoClassificationToEvent(ctx, db, event, result.AutoClassification); err != nil {
				return err
			}
			slog.InfoContext(ctx, "Applied auto-classification rule",
				"event_id", event.Id,
				"classification", result.AutoClassification.Classification,
				"rule_id", result.RuleID,
			)
		}

	case RuleTypeScoring:
		// Score adjustments are applied separately in ProcessEvent after ComputeScore
		slog.InfoContext(ctx, "Scoring rule matched (adjustment applied during scoring)",
			"event_id", event.Id,
			"rule_id", result.RuleID,
		)
	}

	return nil
}

// GetScoreAdjustmentFromRules returns the total score adjustment from rules
func GetScoreAdjustmentFromRules(result *TriageRuleResult) int {
	if result == nil || result.ScoreAdjustment == nil {
		return 0
	}
	return result.ScoreAdjustment.Adjustment
}

// -------------------- Rule Application Functions --------------------

// applySuppressionRule creates a suppression result from a rule
func applySuppressionRule(rule *TriageRule) *SuppressionResult {
	newStatus := NBStatusSuppressed
	if rule.Action == ActionDrop {
		newStatus = NBStatusDropped
	}

	return &SuppressionResult{
		Action:    rule.Action,
		NewStatus: newStatus,
		Muted:     isMuteRule(rule),
	}
}

// applyScoringRule creates a score adjustment from a rule
func applyScoringRule(rule *TriageRule) *ScoreAdjustment {
	adjustment := 0
	reason := ""

	if rule.ActionValue != nil {
		actionValue, err := ParseActionValue(rule.ActionValue)
		if err == nil && actionValue != nil {
			if actionValue.Adjustment != nil {
				adjustment = *actionValue.Adjustment
			}
			if actionValue.Reason != nil {
				reason = *actionValue.Reason
			}
		}
	}

	return &ScoreAdjustment{
		Adjustment: adjustment,
		Reason:     reason,
	}
}

// applyClassificationRule creates an auto-classification from a rule
func applyClassificationRule(rule *TriageRule) *AutoClassification {
	classification := ClassificationDuplicate
	var linkedEventID *string
	reasonCode := "duplicate_incident"
	newStatus := NBStatusDuplicate // Fixed: Use correct status for duplicates

	if rule.ActionValue != nil {
		actionValue, err := ParseActionValue(rule.ActionValue)
		if err == nil && actionValue != nil {
			if actionValue.Classification != nil {
				classification = *actionValue.Classification
			}
			linkedEventID = actionValue.LinkedEventID
			if actionValue.ReasonCode != nil {
				reasonCode = *actionValue.ReasonCode
			}
		}
	}

	// Set status based on action
	if rule.Action == ActionAutoClassifyFP {
		newStatus = NBStatusSuppressed
		classification = ClassificationFalsePositive
	}

	return &AutoClassification{
		Classification: classification,
		LinkedEventID:  linkedEventID,
		ReasonCode:     reasonCode,
		NewStatus:      newStatus,
		RuleID:         &rule.ID,
	}
}

// applyAutoClassificationToEvent applies auto-classification to an event
func applyAutoClassificationToEvent(ctx context.Context, db *sqlx.DB, event *models.Event, ac *AutoClassification) error {
	// Resolve the duplicate link BEFORE mutating nb_status - always use TRUE first event
	// from chain
	if ac.Classification == ClassificationDuplicate && event.Fingerprint != nil && event.CloudAccountId != nil {
		firstEventID := getFirstEventIDFromChain(ctx, db, event.Id, *event.CloudAccountId)
		if firstEventID == event.Id {
			// This event IS the chain's original: marking it a duplicate of itself would
			// leave the whole chain DUPLICATE with nothing to link to and no open event.
			// Reachable when a stale occurrence number slipped past the rule match (e.g. the
			// event was re-processed after later chain members were recorded), or when a rule
			// with no occurrence condition matches the first event of a chain.
			slog.WarnContext(ctx, "Refusing to auto-classify chain-first event as duplicate of itself",
				"event_id", event.Id,
				"fingerprint", *event.Fingerprint,
			)
			return nil
		}
		if firstEventID != "" {
			// Update ac.LinkedEventID to use the correct first event for classification record
			ac.LinkedEventID = &firstEventID
		}
		// else: fall back to the rule-provided linked_event_id (if any) when no chain found
	}

	// Update nb_status
	if err := updateEventNBStatusFromEvent(ctx, db, event.Id, ac.NewStatus); err != nil {
		return err
	}

	// Add duplicate label if applicable
	if ac.Classification == ClassificationDuplicate && event.Fingerprint != nil && event.CloudAccountId != nil && ac.LinkedEventID != nil {
		if err := addDuplicateLabel(ctx, db, event.Id, *ac.LinkedEventID); err != nil {
			slog.WarnContext(ctx, "Failed to add duplicate label", "error", err)
		}
	}

	// Create auto classification record
	if event.CloudAccountId != nil && event.Tenant != nil {
		classificationID := uuid.New().String()
		systemUserID := "00000000-0000-0000-0000-000000000000" // System UUID for auto-classification
		classification := EventClassification{
			ID:             classificationID,
			EventID:        event.Id,
			CloudAccountID: *event.CloudAccountId,
			TenantID:       *event.Tenant,
			Classification: ac.Classification,
			ReasonCode:     ac.ReasonCode,
			ApplyScope:     ApplyScopeThisEvent,
			ClassifiedBy:   systemUserID, // Fixed: Use valid UUID instead of "system"
			ClassifiedAt:   time.Now().UTC(),
			RuleID:         ac.RuleID,
		}
		if ac.LinkedEventID != nil {
			classification.LinkedEventID = ac.LinkedEventID
		}

		if err := insertClassification(ctx, db, &classification); err != nil {
			slog.WarnContext(ctx, "Failed to insert auto-classification record", "error", err)
		}

		// Log to event_history for timeline API
		logClassificationToHistory(ctx, db, event.Id, *event.CloudAccountId, *event.Tenant, systemUserID, ac.Classification)
	}

	return nil
}

// getFirstEventIDFromChain looks up the TRUE first event of the chain eventID belongs to.
// Read from the event's own event_duplicates row, not by fingerprint: a fingerprint has one
// occurrence_number = 1 row per chain (a chain restarts on RESOLVED or once the dedup window
// elapses), so the fingerprint alone picks an arbitrary chain, usually the oldest.
func getFirstEventIDFromChain(ctx context.Context, db *sqlx.DB, eventID, cloudAccountID string) string {
	query := `
		SELECT first_event_id
		FROM event_duplicates
		WHERE event_id = $1
		  AND cloud_account_id = $2
	`

	var firstEventID string
	err := db.GetContext(ctx, &firstEventID, query, eventID, cloudAccountID)
	if err != nil {
		slog.DebugContext(ctx, "No duplicate chain found for event",
			"event_id", eventID,
			"error", err,
		)
		return ""
	}

	return firstEventID
}

// updateEventNBStatusFromEvent updates event nb_status (system action)
func updateEventNBStatusFromEvent(ctx context.Context, db *sqlx.DB, eventID, nbStatus string) error {
	query := `
		UPDATE events
		SET nb_status = $1,
		    nb_status_changed_at = NOW(),
		    updated_at = NOW()
		WHERE id = $2
	`

	_, err := db.ExecContext(ctx, query, nbStatus, eventID)
	return err
}

var (
	matchCountChan = make(chan string, 10000)
	initBatcher    sync.Once
)

func runRuleMatchBatcher(ctx context.Context, db *sqlx.DB) {
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "Recovered from panic in runRuleMatchBatcher", "panic", r)
		}
	}()

	counts := make(map[string]int)
	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	flush := func() {
		if len(counts) == 0 {
			return
		}
		batchUpdateRuleMatchCounts(ctx, db, counts)
		counts = make(map[string]int)
	}

	for {
		select {
		case ruleID, ok := <-matchCountChan:
			if !ok {
				flush()
				return
			}
			counts[ruleID]++
		case <-ticker.C:
			flush()
		case <-ctx.Done():
			flush()
			return
		}
	}
}

// batchUpdateRuleMatchCounts increments match counts for all accumulated rules in a single query.
func batchUpdateRuleMatchCounts(ctx context.Context, db *sqlx.DB, counts map[string]int) {
	ids := make([]string, 0, len(counts))
	deltas := make([]int64, 0, len(counts))
	for id, count := range counts {
		ids = append(ids, id)
		deltas = append(deltas, int64(count))
	}

	query := `
		UPDATE event_triage_rules AS r
		SET match_count = r.match_count + v.delta,
		    last_matched_at = NOW()
		FROM (SELECT unnest($1::text[]) AS id, unnest($2::bigint[]) AS delta) AS v
		WHERE r.id::text = v.id
	`

	_, err := db.ExecContext(ctx, query, pq.Array(ids), pq.Array(deltas))
	if err != nil {
		slog.WarnContext(ctx, "Failed to batch update rule match counts", "error", err, "count", len(ids))
	}
}

func updateRuleMatchCountBy(ctx context.Context, db *sqlx.DB, ruleID string, count int) {
	batchUpdateRuleMatchCounts(ctx, db, map[string]int{ruleID: count})
}

// pendingMatch holds data collected during rule evaluation for batch insertion into event_triage_rule_matches.
type pendingMatch struct {
	ruleID   string
	ruleType string
	action   string
}

// insertRuleMatches batch-inserts match records into event_triage_rule_matches.
// Uses ON CONFLICT DO NOTHING to be idempotent for re-processed events.
func insertRuleMatches(ctx context.Context, db *sqlx.DB, eventID, cloudAccountID, tenantID string, matches []pendingMatch) error {
	if len(matches) == 0 {
		return nil
	}

	// strings.Builder avoids O(n²) concatenation from repeated += on the query string.
	var sb strings.Builder
	sb.Grow(175 + len(matches)*36)
	sb.WriteString(`INSERT INTO event_triage_rule_matches (event_id, rule_id, cloud_account_id, tenant_id, rule_type, action) VALUES `)
	args := make([]interface{}, 0, len(matches)*6)
	for i, m := range matches {
		if i > 0 {
			sb.WriteString(", ")
		}
		base := i * 6
		sb.WriteByte('(')
		for j := 1; j <= 6; j++ {
			if j > 1 {
				sb.WriteString(", ")
			}
			sb.WriteByte('$')
			sb.WriteString(strconv.Itoa(base + j))
		}
		sb.WriteByte(')')
		args = append(args, eventID, m.ruleID, cloudAccountID, tenantID, m.ruleType, m.action)
	}
	sb.WriteString(" ON CONFLICT (event_id, rule_id, cloud_account_id) DO NOTHING")

	_, err := db.ExecContext(ctx, sb.String(), args...)
	return err
}

// retroMatchBatchSize caps how many match rows go into one INSERT during a retroactive apply.
// A rule applied to a large backlog can touch tens of thousands of events; 500 rows is 3000
// placeholders, comfortably under Postgres' 65535 parameter limit.
const retroMatchBatchSize = 500

// updatedEvent is an event touched by a retroactive "apply to existing" pass.
type updatedEvent struct {
	ID     string `db:"id"`
	Tenant string `db:"tenant"`
}

// recordRetroactiveRuleMatches records match rows for events a retroactive apply just updated and
// bumps the rule's match_count by the number of rows newly inserted.
//
// The rule's Matches column reads match_count and its Matched Events tab reads
// event_triage_rule_matches; neither looks at events.nb_status. Without this the rule reports zero
// matches for a backlog it actually suppressed, pinned, or rescored (#38740). Failures are logged,
// not returned: the events were already updated, and losing the drilldown must not fail the apply.
func recordRetroactiveRuleMatches(ctx context.Context, db *sqlx.DB, rule *TriageRule, cloudAccountID string, events []updatedEvent) {
	if len(events) == 0 {
		return
	}

	inserted := 0

	for start := 0; start < len(events); start += retroMatchBatchSize {
		end := start + retroMatchBatchSize
		if end > len(events) {
			end = len(events)
		}
		batch := events[start:end]

		// strings.Builder avoids O(n²) concatenation from repeated += in the loop.
		var sb strings.Builder
		sb.Grow(120 + len(batch)*36)
		sb.WriteString(`INSERT INTO event_triage_rule_matches (event_id, rule_id, cloud_account_id, tenant_id, rule_type, action) VALUES `)
		args := make([]interface{}, 0, len(batch)*6)

		for i, e := range batch {
			if i > 0 {
				sb.WriteString(", ")
			}
			base := i * 6
			fmt.Fprintf(&sb, "($%d, $%d, $%d, $%d, $%d, $%d)", base+1, base+2, base+3, base+4, base+5, base+6)
			args = append(args, e.ID, rule.ID, cloudAccountID, e.Tenant, rule.RuleType, rule.Action)
		}
		sb.WriteString(" ON CONFLICT (event_id, rule_id, cloud_account_id) DO NOTHING")

		result, err := db.ExecContext(ctx, sb.String(), args...)
		if err != nil {
			slog.WarnContext(ctx, "Failed to record retroactive rule matches",
				"error", err,
				"rule_id", rule.ID,
				"batch_size", len(batch),
			)
			continue
		}
		affected, _ := result.RowsAffected()
		inserted += int(affected)
	}

	// Count only rows actually inserted: events the live path already matched hit ON CONFLICT
	// DO NOTHING, and counting them again would double-count them in match_count.
	if inserted > 0 {
		updateRuleMatchCountBy(ctx, db, rule.ID, inserted)
	}
}

// -------------------- Helper Functions --------------------

// regexCache caches compiled regex patterns to avoid recompilation on every match.
// Triage rule patterns are few and stable, so this cache grows slowly and is read-heavy.
var regexCache sync.Map

// matchesRegex checks if a string matches a regex pattern.
// Compiled patterns are cached — regexp.Compile is expensive (~1-5µs per call)
// and this function is called for every event × every regex rule on the hot path.
// Both valid and invalid patterns are cached to avoid repeated compilation attempts.
func matchesRegex(value, pattern string) bool {
	if cached, ok := regexCache.Load(pattern); ok {
		re, _ := cached.(*regexp.Regexp)
		return re != nil && re.MatchString(value)
	}
	re, err := regexp.Compile(pattern)
	regexCache.Store(pattern, re) // stores nil on compile error — intentional
	if err != nil {
		return false
	}
	return re.MatchString(value)
}

// matchesLabels checks if event labels contain all rule labels
func matchesLabels(eventLabels *models.Json, ruleLabels string) bool {
	if eventLabels == nil {
		return false
	}

	// Parse rule labels
	var ruleLabelMap map[string]interface{}
	if err := json.Unmarshal([]byte(ruleLabels), &ruleLabelMap); err != nil {
		return false
	}

	// Get event labels as map
	eventLabelMap, ok := eventLabels.Object().(map[string]interface{})
	if !ok {
		return false
	}

	// Check if event labels contain all rule labels
	for key, value := range ruleLabelMap {
		eventValue, ok := eventLabelMap[key]
		if !ok {
			return false
		}
		// Compare values (convert to string for comparison)
		if fmt.Sprintf("%v", eventValue) != fmt.Sprintf("%v", value) {
			return false
		}
	}

	return true
}

// -------------------- CRUD Operations for Rules --------------------

// ValidationError represents a user input validation error
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string {
	return e.Message
}

// validateJSONBField checks if a string pointer contains valid JSON for JSONB columns
func validateJSONBField(value *string, fieldName string) error {
	if value == nil || *value == "" {
		return nil
	}
	if !json.Valid([]byte(*value)) {
		return &ValidationError{Message: fmt.Sprintf("%s must be valid JSON, got: %s", fieldName, *value)}
	}
	return nil
}

// validateRegexField checks that a string pointer, if set, compiles as a regex.
// Matched against matchesRegex at match time — an invalid pattern there silently
// never matches rather than erroring, so this is the only point an invalid
// pattern is ever reported back to the caller.
func validateRegexField(value *string, fieldName string) error {
	if value == nil || *value == "" {
		return nil
	}
	if _, err := regexp.Compile(*value); err != nil {
		return &ValidationError{Message: fmt.Sprintf("%s must be a valid regular expression: %s", fieldName, err.Error())}
	}
	return nil
}

// validateNameField checks that a rule name is present and non-blank. The API
// handler already enforces this for its own entry point, but entry points that
// call CreateTriageRule/UpdateTriageRule directly (background jobs, migrations,
// tests) go through neither handler, so it's enforced here too.
func validateNameField(value *string) error {
	if value == nil || strings.TrimSpace(*value) == "" {
		return &ValidationError{Message: "name is required"}
	}
	return nil
}

// validateRuleSchedule checks a rule's schedule against its type (AC7) and returns
// the schedule to store. A maintenance_window rule needs a valid schedule (when
// required; an update may omit it to keep the stored one) and cannot be applied
// to existing events; any other type cannot carry one.
func validateRuleSchedule(ruleType string, schedule *string, applyToExisting, required bool) (*RawJSON, error) {
	given := schedule != nil && strings.TrimSpace(*schedule) != "" && strings.TrimSpace(*schedule) != "null"
	if ruleType != RuleTypeMaintenanceWindow {
		if given {
			return nil, &ValidationError{Message: "schedule is only allowed on maintenance window rules"}
		}
		return nil, nil
	}
	if applyToExisting {
		return nil, &ValidationError{Message: errMaintenanceApplyToExisting.Error()}
	}
	if !given {
		if required {
			return nil, &ValidationError{Message: "a maintenance window rule needs a schedule"}
		}
		return nil, nil
	}
	normalized, err := normalizeMaintenanceSchedule(*schedule)
	if err != nil {
		return nil, err
	}
	return &normalized, nil
}

// checkOneTimeWindowNotOver refuses a one-time window that has already ended: it
// would never match, so the person saving it should see why. Only a schedule
// being created or changed is checked; resending a stored, expired one (the
// rules list does on Enable) is allowed.
func checkOneTimeWindowNotOver(schedule *RawJSON) error {
	if schedule == nil {
		return nil
	}
	if cs, err := parseMaintenanceSchedule(*schedule); err == nil && cs.once && !cs.onceEnd.After(maintenanceNow()) {
		return &ValidationError{Message: "one-time window: the end is already in the past"}
	}
	return nil
}

// maintenanceNow is time.Now, replaceable in tests.
var maintenanceNow = time.Now

// errMaintenanceApplyToExisting: a maintenance window is judged at an alert's
// fire time, on the consumer path; it is never applied to alerts already triaged.
var errMaintenanceApplyToExisting = errors.New("maintenance window rules apply to new alerts only; apply to existing events is not supported")

// errMaintenanceNeedsCriteria: a maintenance window with no match criteria would
// set every alert of the account to P3 during the window.
var errMaintenanceNeedsCriteria = &ValidationError{Message: "a maintenance window rule needs at least one match criterion"}

// hasMatchCriterion reports whether any match field is set. A labels value of
// "{}" matches everything, so it does not count.
func hasMatchCriterion(fields ...*string) bool {
	for _, f := range fields {
		if f == nil {
			continue
		}
		v := strings.TrimSpace(*f)
		if v != "" && v != "{}" && v != "null" {
			return true
		}
	}
	return false
}

// CreateTriageRule creates a new triage rule
func CreateTriageRule(ctx context.Context, db *sqlx.DB, req CreateTriageRuleRequest, cloudAccountID, tenantID, userID string) (*TriageRule, error) {
	if err := validateNameField(req.Name); err != nil {
		return nil, err
	}
	// Validate JSONB fields before insertion
	if err := validateJSONBField(req.MatchLabels, "match_labels"); err != nil {
		return nil, err
	}
	if err := validateJSONBField(req.ActionValue, "action_value"); err != nil {
		return nil, err
	}
	if err := validateRegexField(req.MatchAlertname, "match_alertname"); err != nil {
		return nil, err
	}
	if err := validateRegexField(req.MatchService, "match_service"); err != nil {
		return nil, err
	}
	if err := validateMatchPriority(req.MatchPriority); err != nil {
		return nil, err
	}
	schedule, err := validateRuleSchedule(req.RuleType, req.Schedule, req.ApplyToExisting, true)
	if err != nil {
		return nil, err
	}
	if err := checkOneTimeWindowNotOver(schedule); err != nil {
		return nil, err
	}
	if req.RuleType == RuleTypeMaintenanceWindow {
		if !hasMatchCriterion(req.MatchSource, req.MatchAlertname, req.MatchNamespace, req.MatchService,
			req.MatchFingerprint, req.MatchLabels, req.MatchPriority, req.MatchFindingType) {
			return nil, errMaintenanceNeedsCriteria
		}
		req.Action = ActionPauseNotifications
	}

	// A priority_pin rule is meaningless without a valid pinned priority — reject early rather
	// than store a rule resolvePriorityPin will silently ignore.
	if req.RuleType == RuleTypePriorityPin {
		av, err := ParseActionValue(req.ActionValue)
		if err != nil || av == nil || av.Priority == nil || !isValidPriority(*av.Priority) {
			return nil, fmt.Errorf("priority_pin rule requires action_value.priority of P0, P1, P2, or P3")
		}
	}

	ruleID := uuid.New().String()

	priority := 200 // Default for account rules
	if req.Priority != nil {
		priority = *req.Priority
	}

	rule := &TriageRule{
		ID:               ruleID,
		TenantID:         &tenantID,
		AccountID:        &cloudAccountID,
		RuleType:         req.RuleType,
		MatchSource:      req.MatchSource,
		MatchAlertname:   req.MatchAlertname,
		MatchNamespace:   req.MatchNamespace,
		MatchService:     req.MatchService,
		MatchFingerprint: req.MatchFingerprint,
		MatchLabels:      req.MatchLabels,
		MatchPriority:    normalizeMatchPriority(req.MatchPriority),
		MatchFindingType: req.MatchFindingType,
		Action:           req.Action,
		ActionValue:      req.ActionValue,
		Priority:         priority,
		IsEditable:       true,
		CanOverride:      true,
		Enabled:          true,
		Name:             req.Name,
		Description:      req.Description,
		ApplyToExisting:  req.ApplyToExisting,
		Schedule:         schedule,
		CreatedBy:        &userID,
		CreatedAt:        time.Now().UTC(),
		UpdatedAt:        time.Now().UTC(),
	}

	// Parse effective_until if provided
	if req.EffectiveUntil != nil {
		t, err := time.Parse(time.RFC3339, *req.EffectiveUntil)
		if err == nil {
			rule.EffectiveUntil = &t
		}
	}

	if err := insertTriageRule(ctx, db, rule); err != nil {
		return nil, err
	}

	// Record provenance for a class-level pin (append-only; best-effort — never fail rule creation
	// on a logging error). Per-event corrections are logged atomically in ClassifyEvent instead.
	if rule.RuleType == RuleTypePriorityPin {
		if av, perr := ParseActionValue(rule.ActionValue); perr == nil && av != nil && av.Priority != nil {
			pinned := strings.ToUpper(strings.TrimSpace(*av.Priority))
			if logErr := insertCorrectionLog(ctx, db, correctionLogEntry{
				TenantID:       tenantID,
				CloudAccountID: cloudAccountID,
				NewPriority:    &pinned,
				Source:         "human_class_pin",
				Authority:      authorityHumanClass,
				RuleID:         &rule.ID,
				CorrectedBy:    userID,
				Reason:         req.Description,
			}); logErr != nil {
				slog.WarnContext(ctx, "failed to write class-pin correction log", "rule_id", rule.ID, "error", logErr)
			}
		}
	}

	// Invalidate the in-process LoadMatchingRules cache so the new rule is visible to
	// CheckTriageRules on the very next event without waiting for the TTL refresh.
	ClearTriageRulesCache(tenantID)
	return rule, nil
}

// GetTriageRules retrieves triage rules for requested accounts (or all accounts if cloudAccountIDs is empty)
// Includes system rules and sets computed fields (IsSystemRule, IsOverridden)
func GetTriageRules(ctx context.Context, db *sqlx.DB, req GetTriageRulesRequest, cloudAccountIDs []string, tenantID string) ([]TriageRule, error) {
	var query string
	var args []interface{}
	var argIdx int

	cols := `
			SELECT
				id, tenant_id, account_id, rule_type,
				match_source, match_alertname, match_namespace, match_service,
				match_fingerprint, match_labels, match_priority, match_finding_type,
				match_occurrence_greater_than,
				action, action_value, priority, is_editable, can_override,
				enabled, effective_from, effective_until,
				name, description, reason,
				created_by, updated_by, created_at, updated_at,
				match_count, last_matched_at,
				apply_to_existing, schedule
			FROM event_triage_rules
			WHERE (tenant_id IS NULL OR tenant_id = $1)`

	if len(cloudAccountIDs) == 0 {
		// No account filter — return all rules for the tenant
		query = cols
		args = []interface{}{tenantID}
		argIdx = 2
	} else if len(cloudAccountIDs) == 1 {
		// Single account — exact match, also include system rules (account_id IS NULL)
		query = cols + `
			  AND (account_id IS NULL OR account_id = $2)`
		args = []interface{}{tenantID, cloudAccountIDs[0]}
		argIdx = 3
	} else {
		// Multiple accounts — use ANY, also include system rules (account_id IS NULL)
		query = cols + `
			  AND (account_id IS NULL OR account_id = ANY($2))`
		args = []interface{}{tenantID, pq.Array(cloudAccountIDs)}
		argIdx = 3
	}

	if req.RuleType != nil {
		query += " AND rule_type = $" + string(rune('0'+argIdx))
		args = append(args, *req.RuleType)
		argIdx++
	}

	if req.Enabled != nil {
		query += " AND enabled = $" + string(rune('0'+argIdx))
		args = append(args, *req.Enabled)
	}

	query += " ORDER BY priority ASC, created_at DESC"

	var rules []TriageRule
	err := db.SelectContext(ctx, &rules, query, args...)
	if err != nil {
		return nil, err
	}

	// Get overrides for this account to set IsOverridden field
	// Only supported for single-account queries; multi-account view skips override marking
	var overrides map[string]bool
	if len(cloudAccountIDs) == 1 {
		overrides, err = getAccountOverrides(ctx, db, cloudAccountIDs[0])
		if err != nil {
			slog.WarnContext(ctx, "Failed to get account overrides", "error", err)
			overrides = make(map[string]bool)
		}
	} else {
		overrides = make(map[string]bool)
	}

	// Collect system rule IDs to fix their match counts (scoped to account/tenant)
	var systemRuleIDs []string

	// Set computed fields
	for i := range rules {
		rule := &rules[i]
		// Check if this is a system rule (tenant_id AND account_id are both NULL)
		rule.IsSystemRule = rule.TenantID == nil && rule.AccountID == nil

		// Check if system rule is overridden for this account
		if rule.IsSystemRule {
			if disabled, exists := overrides[rule.ID]; exists && disabled {
				rule.IsOverridden = true
			}
			systemRuleIDs = append(systemRuleIDs, rule.ID)
		}
	}

	// For system rules, replace the global match_count with a scoped count
	// from event_triage_rule_matches filtered by account or tenant
	if len(systemRuleIDs) > 0 {
		scopedAccountID := ""
		if len(cloudAccountIDs) == 1 {
			scopedAccountID = cloudAccountIDs[0]
		}
		scopedCounts := getScopedMatchCounts(ctx, db, systemRuleIDs, scopedAccountID, tenantID)
		for i := range rules {
			if rules[i].IsSystemRule {
				if count, ok := scopedCounts[rules[i].ID]; ok {
					rules[i].MatchCount = count
				} else {
					rules[i].MatchCount = 0
				}
			}
		}
	}

	return rules, nil
}

// PreviewTriageRule counts how many existing events would match a rule's criteria
func PreviewTriageRule(ctx context.Context, db *sqlx.DB, req RulePreviewRequest, cloudAccountID, tenantID string) (*RulePreviewResponse, error) {
	// Build dynamic query based on match criteria
	query := `
		SELECT COUNT(*)
		FROM events
		WHERE cloud_account_id = $1
		  AND nb_status IN ('OPEN', 'ACKNOWLEDGED', 'INVESTIGATING')
	`
	sampleQuery := `
		SELECT id, title, COALESCE(subject_namespace, '') as namespace, COALESCE(subject_owner, '') as service
		FROM events
		WHERE cloud_account_id = $1
		  AND nb_status IN ('OPEN', 'ACKNOWLEDGED', 'INVESTIGATING')
	`

	args := []interface{}{cloudAccountID}
	conditions := ""
	argIndex := 2

	// Add match conditions
	if req.MatchFingerprint != nil && *req.MatchFingerprint != "" {
		conditions += fmt.Sprintf(" AND fingerprint = $%d", argIndex)
		args = append(args, *req.MatchFingerprint)
		argIndex++
	}

	if req.MatchAlertname != nil && *req.MatchAlertname != "" {
		conditions += fmt.Sprintf(" AND aggregation_key ~ $%d", argIndex)
		args = append(args, *req.MatchAlertname)
		argIndex++
	}

	if req.MatchNamespace != nil && *req.MatchNamespace != "" {
		conditions += fmt.Sprintf(" AND subject_namespace = $%d", argIndex)
		args = append(args, *req.MatchNamespace)
		argIndex++
	}

	if req.MatchService != nil && *req.MatchService != "" {
		conditions += fmt.Sprintf(" AND subject_owner ~ $%d", argIndex)
		args = append(args, *req.MatchService)
		argIndex++
	}

	if req.MatchSource != nil && *req.MatchSource != "" {
		conditions += fmt.Sprintf(" AND source = ANY($%d)", argIndex)
		args = append(args, pq.Array(triageMatchSources(*req.MatchSource)))
		argIndex++
	}

	if req.MatchPriority != nil && *req.MatchPriority != "" {
		conditions += fmt.Sprintf(" AND priority = $%d", argIndex)
		args = append(args, eventPriorityMatch(*req.MatchPriority))
		argIndex++
	}

	if req.MatchFindingType != nil && *req.MatchFindingType != "" {
		conditions += fmt.Sprintf(" AND finding_type = $%d", argIndex)
		args = append(args, *req.MatchFindingType)
		argIndex++
	}

	if req.MatchLabels != nil && *req.MatchLabels != "" {
		conditions += fmt.Sprintf(" AND labels @> $%d::jsonb", argIndex)
		args = append(args, *req.MatchLabels)
	}

	// A maintenance window's schedule cannot be expressed in SQL here: read the
	// candidates and keep those that fired inside a window. It changes no status.
	if req.RuleType == RuleTypeMaintenanceWindow {
		return previewMaintenanceRule(ctx, db, req, sampleQuery+conditions, args)
	}

	// Count matching events
	var count int
	err := db.GetContext(ctx, &count, query+conditions, args...)
	if err != nil {
		return nil, fmt.Errorf("failed to count matching events: %w", err)
	}

	// Get sample events
	samples := make([]RulePreviewSampleEvent, 0)
	err = db.SelectContext(ctx, &samples, sampleQuery+conditions+" ORDER BY starts_at DESC LIMIT 5", args...)
	if err != nil {
		slog.WarnContext(ctx, "Failed to get sample events", "error", err)
		samples = []RulePreviewSampleEvent{}
	}

	// Determine new status based on rule type and action
	var newStatus string
	if req.RuleType == RuleTypeScoring || req.RuleType == RuleTypePriorityPin {
		// Neither changes nb_status; a pin only sets computed_priority/score.
		newStatus = NBStatusNoChange
	} else if req.Action == ActionDrop {
		newStatus = NBStatusDropped
	} else if req.RuleType == RuleTypeClassification {
		newStatus = NBStatusResolved
	} else if req.RuleType == RuleTypeSuppression {
		newStatus = NBStatusSuppressed
	} else {
		// An unknown type changes nothing; it must never read as a suppression.
		newStatus = NBStatusNoChange
	}

	return &RulePreviewResponse{
		MatchingEventsCount: count,
		SampleEvents:        samples,
		NewStatus:           newStatus,
	}, nil
}

// previewMaintenanceRule counts the candidate events (query: the preview's sample
// query with its match conditions) whose starts_at is inside the schedule.
func previewMaintenanceRule(ctx context.Context, db *sqlx.DB, req RulePreviewRequest, query string, args []interface{}) (*RulePreviewResponse, error) {
	raw := ""
	if req.Schedule != nil {
		raw = *req.Schedule
	}
	cs, err := parseMaintenanceSchedule([]byte(raw))
	if err != nil {
		return nil, err
	}
	var rows []struct {
		RulePreviewSampleEvent
		StartsAt *time.Time `db:"starts_at"`
	}
	query = strings.Replace(query, "COALESCE(subject_owner, '') as service", "COALESCE(subject_owner, '') as service, starts_at", 1)
	if err := db.SelectContext(ctx, &rows, query+fmt.Sprintf(" ORDER BY starts_at DESC LIMIT %d", maintenancePreviewCandidateLimit), args...); err != nil {
		return nil, fmt.Errorf("failed to read matching events: %w", err)
	}
	resp := &RulePreviewResponse{SampleEvents: []RulePreviewSampleEvent{}, NewStatus: NBStatusNoChange}
	for _, r := range rows {
		if r.StartsAt == nil || !cs.inWindow(*r.StartsAt) {
			continue
		}
		resp.MatchingEventsCount++
		if len(resp.SampleEvents) < 5 {
			resp.SampleEvents = append(resp.SampleEvents, r.RulePreviewSampleEvent)
		}
	}
	return resp, nil
}

// ApplyRuleToExistingEvents applies a rule to existing matching events directly
func ApplyRuleToExistingEvents(ctx context.Context, db *sqlx.DB, rule *TriageRule, cloudAccountID, userID string) (int, error) {
	if rule.RuleType == RuleTypeMaintenanceWindow {
		return 0, errMaintenanceApplyToExisting
	}
	// For scoring rules, adjust scores instead of changing status
	if rule.RuleType == RuleTypeScoring {
		return applyScoreAdjustmentToExistingEvents(ctx, db, rule, cloudAccountID)
	}

	// For priority_pin rules, set computed_priority/score absolutely (not nb_status).
	if rule.RuleType == RuleTypePriorityPin {
		return applyPriorityPinToExistingEvents(ctx, db, rule, cloudAccountID)
	}

	// Only suppression and classification change nb_status; any other type must
	// never fall through to SUPPRESSED.
	if rule.RuleType != RuleTypeSuppression && rule.RuleType != RuleTypeClassification {
		return 0, fmt.Errorf("apply to existing events is not supported for rule type %q", rule.RuleType)
	}

	// Determine target status
	targetStatus := NBStatusSuppressed
	if rule.Action == ActionDrop {
		targetStatus = NBStatusDropped
	} else if rule.RuleType == RuleTypeClassification {
		targetStatus = NBStatusResolved
	}

	// Build dynamic UPDATE query based on match criteria
	query := `
		UPDATE events
		SET nb_status = $1,
		    nb_status_changed_at = NOW(),
		    nb_status_changed_by = $2,
		    updated_at = NOW()
		WHERE cloud_account_id = $3
		  AND nb_status IN ('OPEN', 'ACKNOWLEDGED', 'INVESTIGATING')
	`

	args := []interface{}{targetStatus, userID, cloudAccountID}
	argIndex := 4

	// Add match conditions
	if rule.MatchFingerprint != nil && *rule.MatchFingerprint != "" {
		query += fmt.Sprintf(" AND fingerprint = $%d", argIndex)
		args = append(args, *rule.MatchFingerprint)
		argIndex++
	}

	if rule.MatchAlertname != nil && *rule.MatchAlertname != "" {
		query += fmt.Sprintf(" AND aggregation_key ~ $%d", argIndex)
		args = append(args, *rule.MatchAlertname)
		argIndex++
	}

	if rule.MatchNamespace != nil && *rule.MatchNamespace != "" {
		query += fmt.Sprintf(" AND subject_namespace = $%d", argIndex)
		args = append(args, *rule.MatchNamespace)
		argIndex++
	}

	if rule.MatchService != nil && *rule.MatchService != "" {
		query += fmt.Sprintf(" AND subject_owner ~ $%d", argIndex)
		args = append(args, *rule.MatchService)
		argIndex++
	}

	if rule.MatchSource != nil && *rule.MatchSource != "" {
		query += fmt.Sprintf(" AND source = ANY($%d)", argIndex)
		args = append(args, pq.Array(triageMatchSources(*rule.MatchSource)))
		argIndex++
	}

	if rule.MatchPriority != nil && *rule.MatchPriority != "" {
		query += fmt.Sprintf(" AND priority = $%d", argIndex)
		args = append(args, eventPriorityMatch(*rule.MatchPriority))
		argIndex++
	}

	if rule.MatchFindingType != nil && *rule.MatchFindingType != "" {
		query += fmt.Sprintf(" AND finding_type = $%d", argIndex)
		args = append(args, *rule.MatchFindingType)
		argIndex++
	}

	if rule.MatchLabels != nil && *rule.MatchLabels != "" {
		query += fmt.Sprintf(" AND labels @> $%d::jsonb", argIndex)
		args = append(args, *rule.MatchLabels)
	}

	// RETURNING feeds recordRetroactiveRuleMatches below; the rule's Matches count and Matched
	// Events tab are driven by the match rows, not by events.nb_status.
	query += " RETURNING id, tenant"

	// Execute the update
	var updated []updatedEvent
	if err := db.SelectContext(ctx, &updated, query, args...); err != nil {
		return 0, fmt.Errorf("failed to apply rule to existing events: %w", err)
	}

	recordRetroactiveRuleMatches(ctx, db, rule, cloudAccountID, updated)

	slog.InfoContext(ctx, "Applied rule to existing events",
		"rule_id", rule.ID,
		"events_updated", len(updated),
		"new_status", targetStatus,
	)

	return len(updated), nil
}

// applyScoreAdjustmentToExistingEvents adjusts computed_score and computed_priority
// for existing events matching a scoring rule's criteria.
func applyScoreAdjustmentToExistingEvents(ctx context.Context, db *sqlx.DB, rule *TriageRule, cloudAccountID string) (int, error) {
	// Parse the adjustment value from rule.ActionValue
	adjustment := 0
	if rule.ActionValue != nil {
		actionValue, err := ParseActionValue(rule.ActionValue)
		if err == nil && actionValue != nil && actionValue.Adjustment != nil {
			adjustment = *actionValue.Adjustment
		}
	}

	if adjustment == 0 {
		slog.InfoContext(ctx, "Scoring rule has zero adjustment, skipping apply to existing", "rule_id", rule.ID)
		return 0, nil
	}

	// Build dynamic query with CTE to compute the new score once and reuse it.
	// The score-to-priority mapping (P0>=80, P1>=60, P2>=40, else P3) must stay
	// in sync with scoreToPriority() in scoring.go.
	conditions := ""
	args := []interface{}{adjustment, cloudAccountID}
	argIndex := 3

	// Add match conditions
	if rule.MatchFingerprint != nil && *rule.MatchFingerprint != "" {
		conditions += fmt.Sprintf(" AND fingerprint = $%d", argIndex)
		args = append(args, *rule.MatchFingerprint)
		argIndex++
	}

	if rule.MatchAlertname != nil && *rule.MatchAlertname != "" {
		conditions += fmt.Sprintf(" AND aggregation_key ~ $%d", argIndex)
		args = append(args, *rule.MatchAlertname)
		argIndex++
	}

	if rule.MatchNamespace != nil && *rule.MatchNamespace != "" {
		conditions += fmt.Sprintf(" AND subject_namespace = $%d", argIndex)
		args = append(args, *rule.MatchNamespace)
		argIndex++
	}

	if rule.MatchService != nil && *rule.MatchService != "" {
		conditions += fmt.Sprintf(" AND subject_owner ~ $%d", argIndex)
		args = append(args, *rule.MatchService)
		argIndex++
	}

	if rule.MatchSource != nil && *rule.MatchSource != "" {
		conditions += fmt.Sprintf(" AND source = ANY($%d)", argIndex)
		args = append(args, pq.Array(triageMatchSources(*rule.MatchSource)))
		argIndex++
	}

	if rule.MatchPriority != nil && *rule.MatchPriority != "" {
		conditions += fmt.Sprintf(" AND priority = $%d", argIndex)
		args = append(args, eventPriorityMatch(*rule.MatchPriority))
		argIndex++
	}

	if rule.MatchFindingType != nil && *rule.MatchFindingType != "" {
		conditions += fmt.Sprintf(" AND finding_type = $%d", argIndex)
		args = append(args, *rule.MatchFindingType)
		argIndex++
	}

	if rule.MatchLabels != nil && *rule.MatchLabels != "" {
		conditions += fmt.Sprintf(" AND labels @> $%d::jsonb", argIndex)
		args = append(args, *rule.MatchLabels)
		argIndex++
	}

	// Human-override guard: never let an additive scoring rule clobber an event a human has
	// explicitly corrected per-event. The live ComputeScore path re-asserts the override on each
	// recurrence, but a per-event correction may never recur (event resolved) — a bulk UPDATE here
	// would clobber it permanently. Exclude such events (closes the bulk-bypass half of hole #2).
	conditions += fmt.Sprintf(` AND NOT EXISTS (
				SELECT 1 FROM event_classification ec
				WHERE ec.event_id = events.id
				  AND ec.corrected_priority IS NOT NULL
				  AND ec.classified_by <> $%d
			)`, argIndex)
	args = append(args, systemUserID)
	// An additive rule must not move an event whose level the KB policy set (#44040),
	// nor one a maintenance window set to P3 (#44131).
	conditions += policyDecidedExclusion

	query := fmt.Sprintf(`
		WITH new_scores AS (
			SELECT id,
			       LEAST(GREATEST(COALESCE(computed_score, 50) + $1, 0), 100) AS new_score
			FROM events
			WHERE cloud_account_id = $2
			  AND nb_status IN ('OPEN', 'ACKNOWLEDGED', 'INVESTIGATING')
			  %s
		)
		UPDATE events e
		SET computed_score = ns.new_score,
		    computed_priority = CASE
		        WHEN ns.new_score >= 80 THEN 'P0'
		        WHEN ns.new_score >= 60 THEN 'P1'
		        WHEN ns.new_score >= 40 THEN 'P2'
		        ELSE 'P3'
		    END,
		    -- Keep the breakdown adding up to the stored score (#44723).
		    score_factors = COALESCE(e.score_factors, '{}'::jsonb) || jsonb_build_object(
		        'final_score', ns.new_score,
		        'rule_adjustment', COALESCE((e.score_factors->>'rule_adjustment')::int, 0) + (ns.new_score - COALESCE(e.computed_score, 50))
		    ),
		    updated_at = NOW()
		FROM new_scores ns
		WHERE e.id = ns.id
		RETURNING e.id, e.tenant
	`, conditions)

	// Execute the update
	var updated []updatedEvent
	if err := db.SelectContext(ctx, &updated, query, args...); err != nil {
		return 0, fmt.Errorf("failed to apply score adjustment to existing events: %w", err)
	}

	recordRetroactiveRuleMatches(ctx, db, rule, cloudAccountID, updated)

	slog.InfoContext(ctx, "Applied scoring rule to existing events",
		"rule_id", rule.ID,
		"events_updated", len(updated),
		"adjustment", adjustment,
	)

	return len(updated), nil
}

// applyPriorityPinToExistingEvents sets computed_priority/computed_score ABSOLUTELY for existing
// events matching a priority_pin rule. Unlike a scoring rule it does not add to the current score;
// it pins to priorityToMinScore(P). It excludes events that already carry a more-specific per-event
// human correction (precedence: human:event > human:class), and only touches active events.
func applyPriorityPinToExistingEvents(ctx context.Context, db *sqlx.DB, rule *TriageRule, cloudAccountID string) (int, error) {
	if cloudAccountID == "" {
		return 0, nil
	}
	av, err := ParseActionValue(rule.ActionValue)
	if err != nil || av == nil || av.Priority == nil || strings.TrimSpace(*av.Priority) == "" {
		slog.InfoContext(ctx, "priority_pin rule has no priority in action_value, skipping apply to existing", "rule_id", rule.ID)
		return 0, nil
	}
	pinned := strings.ToUpper(strings.TrimSpace(*av.Priority))
	score := priorityToMinScore(pinned)

	conditions := ""
	args := []interface{}{score, pinned, cloudAccountID}
	argIndex := 4

	if rule.MatchFingerprint != nil && *rule.MatchFingerprint != "" {
		conditions += fmt.Sprintf(" AND fingerprint = $%d", argIndex)
		args = append(args, *rule.MatchFingerprint)
		argIndex++
	}
	if rule.MatchAlertname != nil && *rule.MatchAlertname != "" {
		conditions += fmt.Sprintf(" AND aggregation_key ~ $%d", argIndex)
		args = append(args, *rule.MatchAlertname)
		argIndex++
	}
	if rule.MatchNamespace != nil && *rule.MatchNamespace != "" {
		conditions += fmt.Sprintf(" AND subject_namespace = $%d", argIndex)
		args = append(args, *rule.MatchNamespace)
		argIndex++
	}
	if rule.MatchService != nil && *rule.MatchService != "" {
		conditions += fmt.Sprintf(" AND subject_owner ~ $%d", argIndex)
		args = append(args, *rule.MatchService)
		argIndex++
	}
	if rule.MatchSource != nil && *rule.MatchSource != "" {
		conditions += fmt.Sprintf(" AND source = ANY($%d)", argIndex)
		args = append(args, pq.Array(triageMatchSources(*rule.MatchSource)))
		argIndex++
	}
	if rule.MatchPriority != nil && *rule.MatchPriority != "" {
		conditions += fmt.Sprintf(" AND priority = $%d", argIndex)
		args = append(args, eventPriorityMatch(*rule.MatchPriority))
		argIndex++
	}
	if rule.MatchFindingType != nil && *rule.MatchFindingType != "" {
		conditions += fmt.Sprintf(" AND finding_type = $%d", argIndex)
		args = append(args, *rule.MatchFindingType)
		argIndex++
	}
	if rule.MatchLabels != nil && *rule.MatchLabels != "" {
		conditions += fmt.Sprintf(" AND labels @> $%d::jsonb", argIndex)
		args = append(args, *rule.MatchLabels)
		argIndex++
	}

	// Don't override a more-specific per-event human correction.
	conditions += fmt.Sprintf(` AND NOT EXISTS (
			SELECT 1 FROM event_classification ec
			WHERE ec.event_id = events.id
			  AND ec.corrected_priority IS NOT NULL
			  AND ec.classified_by <> $%d
		)`, argIndex)
	args = append(args, systemUserID)
	// Nor an event the customer's KB policy decided (#44040): the policy names the
	// device, the pin only the alert class, and precedence is
	// event correction > KB policy > class pin. Nor one a maintenance window set to
	// P3 (#44131): maintenance ranks above the KB policy.
	conditions += policyDecidedExclusion

	// Tag score_factors on every pinned event (merge, not clobber) so the whole class shows the
	// "corrected by human" provenance — not just the representative event the correction was made
	// on. authority=human:class so the UI renders the class-pin badge. Casts are required: bare
	// params inside jsonb_build_object (variadic "any") otherwise fail type inference (42P08).
	ruleIDIndex := argIndex + 1
	args = append(args, rule.ID)

	query := fmt.Sprintf(`
		UPDATE events
		SET computed_score = $1,
		    computed_priority = $2,
		    score_factors = COALESCE(score_factors, '{}'::jsonb) || jsonb_build_object(
		        'manual_correction', true,
		        'scoring_path', 'human_override',
		        'authority', 'human:class',
		        'priority', $2::text,
		        'final_score', $1::int,
		        'winning_rule_id', $%d::text
		    ),
		    score_confidence = 1.0,
		    updated_at = NOW()
		WHERE cloud_account_id = $3
		  AND nb_status IN ('OPEN', 'ACKNOWLEDGED', 'INVESTIGATING')
		  %s
		RETURNING id, tenant
	`, ruleIDIndex, conditions)

	var updated []updatedEvent
	if err := db.SelectContext(ctx, &updated, query, args...); err != nil {
		return 0, fmt.Errorf("failed to apply priority pin to existing events: %w", err)
	}

	recordRetroactiveRuleMatches(ctx, db, rule, cloudAccountID, updated)

	slog.InfoContext(ctx, "Applied priority_pin rule to existing events",
		"rule_id", rule.ID,
		"events_updated", len(updated),
		"pinned_priority", pinned,
	)
	return len(updated), nil
}

// UpdateTriageRule updates an existing triage rule
func UpdateTriageRule(ctx context.Context, db *sqlx.DB, req UpdateTriageRuleRequest, cloudAccountID, tenantID, userID string) (*TriageRule, error) {
	if err := validateNameField(req.Name); err != nil {
		return nil, err
	}
	// Validate JSONB fields before update
	if err := validateJSONBField(req.MatchLabels, "match_labels"); err != nil {
		return nil, err
	}
	if err := validateJSONBField(req.ActionValue, "action_value"); err != nil {
		return nil, err
	}
	if err := validateRegexField(req.MatchAlertname, "match_alertname"); err != nil {
		return nil, err
	}
	if err := validateRegexField(req.MatchService, "match_service"); err != nil {
		return nil, err
	}
	if err := validateMatchPriority(req.MatchPriority); err != nil {
		return nil, err
	}
	schedule, err := validateRuleSchedule(req.RuleType, req.Schedule, req.ApplyToExisting, false)
	if err != nil {
		return nil, err
	}
	if req.RuleType == RuleTypeMaintenanceWindow {
		if !hasMatchCriterion(req.MatchSource, req.MatchAlertname, req.MatchNamespace, req.MatchService,
			req.MatchFingerprint, req.MatchLabels, req.MatchPriority, req.MatchFindingType) {
			return nil, errMaintenanceNeedsCriteria
		}
		req.Action = ActionPauseNotifications
	}

	// First verify the rule exists and is editable
	var existingRule TriageRule
	checkQuery := `
		SELECT id, is_editable, account_id, rule_type, schedule
		FROM event_triage_rules
		WHERE id = $1 AND account_id = $2
	`
	err = db.GetContext(ctx, &existingRule, checkQuery, req.RuleID, cloudAccountID)
	if err != nil {
		return nil, fmt.Errorf("rule not found or access denied")
	}

	if !existingRule.IsEditable {
		return nil, fmt.Errorf("rule is not editable")
	}
	// The schedule lives only on maintenance_window rules (DB CHECK); turning a
	// rule into or out of one would need a schedule added or dropped in the same
	// edit. Create a new rule instead.
	if existingRule.RuleType != req.RuleType &&
		(existingRule.RuleType == RuleTypeMaintenanceWindow || req.RuleType == RuleTypeMaintenanceWindow) {
		return nil, &ValidationError{Message: "a rule cannot be changed to or from a maintenance window rule; create a new rule instead"}
	}
	if schedule != nil && (existingRule.Schedule == nil || !sameJSON(*schedule, *existingRule.Schedule)) {
		if err := checkOneTimeWindowNotOver(schedule); err != nil {
			return nil, err
		}
	}

	priority := 200 // Default for account rules
	if req.Priority != nil {
		priority = *req.Priority
	}

	// Build update query
	query := `
		UPDATE event_triage_rules
		SET rule_type = $1,
		    match_source = $2,
		    match_alertname = $3,
		    match_namespace = $4,
		    match_service = $5,
		    match_fingerprint = $6,
		    match_labels = $7,
		    match_priority = $8,
		    match_finding_type = $9,
		    action = $10,
		    action_value = $11,
		    priority = $12,
		    effective_until = $13,
		    name = $14,
		    description = $15,
		    updated_by = $16,
		    apply_to_existing = $17,
		    enabled = COALESCE($18, enabled),
		    schedule = COALESCE($21::jsonb, schedule),
		    updated_at = NOW()
		WHERE id = $19 AND account_id = $20 AND is_editable = TRUE
		RETURNING id, tenant_id, account_id, rule_type,
			match_source, match_alertname, match_namespace, match_service,
			match_fingerprint, match_labels, match_priority, match_finding_type,
			action, action_value, priority, is_editable, can_override,
			enabled, effective_from, effective_until,
			name, description, reason,
			created_by, updated_by, created_at, updated_at,
			match_count, last_matched_at,
			apply_to_existing, schedule
	`

	// Parse effective_until if provided
	var effectiveUntil *time.Time
	if req.EffectiveUntil != nil {
		t, err := time.Parse(time.RFC3339, *req.EffectiveUntil)
		if err == nil {
			effectiveUntil = &t
		}
	}

	var updatedRule TriageRule
	err = db.GetContext(ctx, &updatedRule, query,
		req.RuleType,
		req.MatchSource,
		req.MatchAlertname,
		req.MatchNamespace,
		req.MatchService,
		req.MatchFingerprint,
		req.MatchLabels,
		normalizeMatchPriority(req.MatchPriority),
		req.MatchFindingType,
		req.Action,
		req.ActionValue,
		priority,
		effectiveUntil,
		req.Name,
		req.Description,
		userID,
		req.ApplyToExisting,
		req.Enabled,
		req.RuleID,
		cloudAccountID,
		schedule,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to update rule: %w", err)
	}

	ClearTriageRulesCache(tenantID)
	return &updatedRule, nil
}

// DeleteTriageRule deletes or disables a triage rule
func DeleteTriageRule(ctx context.Context, db *sqlx.DB, ruleID string, hardDelete bool, cloudAccountID, tenantID string) error {
	if hardDelete {
		query := `
			DELETE FROM event_triage_rules
			WHERE id = $1
			  AND account_id = $2
			  AND is_editable = TRUE
		`
		_, err := db.ExecContext(ctx, query, ruleID, cloudAccountID)
		if err == nil {
			ClearTriageRulesCache(tenantID)
		}
		return err
	}

	// Soft delete - just disable
	query := `
		UPDATE event_triage_rules
		SET enabled = FALSE,
		    updated_at = NOW()
		WHERE id = $1
		  AND account_id = $2
		  AND is_editable = TRUE
	`
	_, err := db.ExecContext(ctx, query, ruleID, cloudAccountID)
	if err == nil {
		ClearTriageRulesCache(tenantID)
	}
	return err
}

// -------------------- System Rule Override Functions --------------------

// ToggleSystemRuleOverride enables or disables a system rule for a specific account
func ToggleSystemRuleOverride(ctx context.Context, db *sqlx.DB, req ToggleSystemRuleOverrideRequest, cloudAccountID, tenantID string) (*ToggleSystemRuleOverrideResponse, error) {
	// Verify the rule exists and is a system rule (can_override = true)
	var rule TriageRule
	checkQuery := `
		SELECT id, tenant_id, account_id, can_override
		FROM event_triage_rules
		WHERE id = $1
	`
	err := db.GetContext(ctx, &rule, checkQuery, req.SystemRuleID)
	if err != nil {
		errMsg := "system rule not found"
		return &ToggleSystemRuleOverrideResponse{Success: false, Error: &errMsg}, nil
	}

	// Verify it's a system rule (tenant_id AND account_id are NULL)
	if rule.TenantID != nil || rule.AccountID != nil {
		errMsg := "rule is not a system rule"
		return &ToggleSystemRuleOverrideResponse{Success: false, Error: &errMsg}, nil
	}

	// Verify the rule can be overridden
	if !rule.CanOverride {
		errMsg := "system rule cannot be overridden"
		return &ToggleSystemRuleOverrideResponse{Success: false, Error: &errMsg}, nil
	}

	// Upsert the override record
	upsertQuery := `
		INSERT INTO event_triage_rule_overrides (system_rule_id, tenant_id, account_id, disabled, created_at, updated_at)
		VALUES ($1, $2, $3, $4, NOW(), NOW())
		ON CONFLICT (system_rule_id, account_id)
		DO UPDATE SET disabled = $4, updated_at = NOW()
	`
	_, err = db.ExecContext(ctx, upsertQuery, req.SystemRuleID, tenantID, cloudAccountID, req.Disabled)
	if err != nil {
		slog.ErrorContext(ctx, "Failed to toggle system rule override", "error", err, "rule_id", req.SystemRuleID)
		errMsg := "failed to update override"
		return &ToggleSystemRuleOverrideResponse{Success: false, Error: &errMsg}, nil
	}

	slog.InfoContext(ctx, "System rule override toggled",
		"rule_id", req.SystemRuleID,
		"account_id", cloudAccountID,
		"disabled", req.Disabled,
	)

	ClearTriageRulesCache(tenantID)

	return &ToggleSystemRuleOverrideResponse{
		Success:      true,
		IsOverridden: req.Disabled,
	}, nil
}

// GetSystemRuleOverride returns the override status for a system rule and account
func GetSystemRuleOverride(ctx context.Context, db *sqlx.DB, systemRuleID, cloudAccountID string) (*TriageRuleOverride, error) {
	query := `
		SELECT id, system_rule_id, tenant_id, account_id, disabled, created_at, updated_at
		FROM event_triage_rule_overrides
		WHERE system_rule_id = $1 AND account_id = $2
	`

	var override TriageRuleOverride
	err := db.GetContext(ctx, &override, query, systemRuleID, cloudAccountID)
	if err != nil {
		return nil, err
	}

	return &override, nil
}

// eventPriorityMatch returns the value a rule's match_priority must equal on an event.
// Events always store an uppercase types.EventPriority (DEBUG/INFO/LOW/MEDIUM/HIGH), while
// the rule form used to save lowercase values ("low"), so compare on the uppercase form.
// "critical" is not an event priority: webhooks map it to HIGH (integrations/event_webhook.go),
// so old rules saved as "critical" match HIGH too.
func eventPriorityMatch(p string) string {
	v := strings.ToUpper(strings.TrimSpace(p))
	if v == "CRITICAL" {
		return string(types.EventPriorityHigh)
	}
	return v
}

// normalizeMatchPriority stores match_priority in the same form events use.
func normalizeMatchPriority(p *string) *string {
	if p == nil {
		return nil
	}
	v := eventPriorityMatch(*p)
	return &v
}

// validateMatchPriority rejects a priority no event can carry, so a rule can't be saved that
// silently never matches.
func validateMatchPriority(p *string) error {
	if p == nil {
		return nil
	}
	switch types.EventPriority(eventPriorityMatch(*p)) {
	case "", types.EventPriorityDebug, types.EventPriorityInfo, types.EventPriorityLow, types.EventPriorityMedium, types.EventPriorityHigh:
		return nil
	}
	return fmt.Errorf("match_priority must be one of HIGH, MEDIUM, LOW, INFO or DEBUG, got %q", *p)
}

// sameJSON reports whether two JSON documents are equal ignoring key order and
// whitespace (jsonb reorders keys on the way back).
func sameJSON(a, b []byte) bool {
	var x, y interface{}
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

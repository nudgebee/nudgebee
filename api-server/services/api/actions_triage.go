package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"nudgebee/services/audit"
	"nudgebee/services/common"
	"nudgebee/services/event"
	"nudgebee/services/internal/database"
	"nudgebee/services/query"
	"nudgebee/services/security"
	"nudgebee/services/triage"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// TriageResponse is the combined triage picture for a single event, returned by
// the event_get_triage action. It deliberately carries no "correlated events"
// lane: #34658 made the incident assembly (event_get_impact) the single source
// of what else is related, and the pairwise event_correlations rows this
// response used to expose are no longer rendered anywhere.
type TriageResponse struct {
	EventID         string                  `json:"event_id"`
	IsDuplicate     bool                    `json:"is_duplicate"`
	DuplicateInfo   *DuplicateInfo          `json:"duplicate_info,omitempty"`
	HistoricalStats *triage.HistoricalStats `json:"historical_stats"`
	HourlyTrend     []triage.HourlyBucket   `json:"hourly_trend"`
}

// DuplicateInfo contains information about duplicate events
type DuplicateInfo struct {
	FirstEventID     string                  `json:"first_event_id"`
	OccurrenceNumber int                     `json:"occurrence_number"`
	DuplicateChain   []triage.DuplicateEvent `json:"duplicate_chain"`
	TotalOccurrences int                     `json:"total_occurrences"`
}

// handleTriageApis registers the triage action endpoint
func handleTriageApis(router *gin.Engine, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	groupV2 := router.Group("/rpc")

	groupV2.POST("/triage", func(c *gin.Context) {
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest("invalid json - "+err.Error()))
			return
		}

		handleTriageAction(&actionPayload, c, tracer, meter, logger)
	})
}

// handleTriageAction routes triage actions to their handlers
func handleTriageAction(h *ActionRequest, c *gin.Context, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	actionName := h.Action.Name

	ctx, err := buildContextFromPayload(c, h, tracer, meter, logger)
	if err != nil {
		logger.Error("Failed to build context from action payload", "error", err, "action", actionName)
		c.JSON(400, common.ErrorActionBadRequest("failed to build request context"))
		return
	}

	switch actionName {
	case "event_get_triage":
		handleEventGetTriage(h, c, ctx)
	case "event_get_duplicates":
		handleEventGetDuplicates(h, c, ctx)
	case "event_get_timeline":
		handleEventGetTimeline(h, c, ctx)
	case "event_get_impact":
		handleEventGetImpact(h, c, ctx)
	case "event_backfill_triage":
		handleEventBackfillTriage(h, c, ctx)
	case "event_deduplicate_correlations":
		handleEventDeduplicateCorrelations(h, c, ctx)
	// Classification and Rules actions
	case "event_classify_preview", "events_dryrun_classification":
		handleEventClassifyPreview(h, c, ctx)
	case "event_classify", "events_update_classification":
		handleEventClassify(h, c, ctx)
	case "event_get_duplicate_suggestions":
		handleEventGetDuplicateSuggestions(h, c, ctx)
	case "event_bulk_operation_status":
		handleEventBulkOperationStatus(h, c, ctx)
	case "event_create_triage_rule":
		handleEventCreateTriageRule(h, c, ctx)
	case "event_get_triage_rules":
		handleEventGetTriageRules(h, c, ctx)
	case "incidents_list":
		handleIncidentsList(h, c, ctx)
	case "event_list_triage_sources":
		handleEventListTriageSources(h, c, ctx)
	case "event_preview_triage_rule", "events_dryrun_triage_rule":
		handleEventPreviewTriageRule(h, c, ctx)
	case "event_delete_triage_rule":
		handleEventDeleteTriageRule(h, c, ctx)
	case "event_update_triage_rule":
		handleEventUpdateTriageRule(h, c, ctx)
	case "event_update_nb_status":
		handleEventUpdateNBStatus(h, c, ctx)
	// Remediation loop, service-only (actions_remediation_internal.go)
	case "events_apply_remediation_verdict":
		handleEventsApplyRemediationVerdict(h, c, ctx)
	case "events_update_refire_label":
		handleEventsUpdateRefireLabel(h, c, ctx)
	// Remediation loop: a person confirms a likely-fixed verdict (actions_remediation_resolve.go)
	case "events_apply_remediation_resolve":
		handleEventsApplyRemediationResolve(h, c, ctx)
	case "event_get_classification":
		handleEventGetClassification(h, c, ctx)
	case "event_toggle_system_rule_override", "events_update_rule_override":
		handleEventToggleSystemRuleOverride(h, c, ctx)
	case "event_get_triage_rule_events":
		handleEventGetTriageRuleEvents(h, c, ctx)
	case "event_get_threshold_suggestion":
		handleEventGetThresholdSuggestion(h, c, ctx)
	case "event_list_threshold_suggestions":
		handleEventListThresholdSuggestions(h, c, ctx)
	case "event_get_threshold_apply_options":
		handleEventGetThresholdApplyOptions(h, c, ctx)
	case "event_apply_threshold_suggestion":
		handleEventApplyThresholdSuggestion(h, c, ctx)
	case "event_revert_threshold_suggestion":
		handleEventRevertThresholdSuggestion(h, c, ctx)
	// Tuning suggestions from operator feedback (#44030, actions_tuning_suggestion.go)
	case "events_apply_tuning_suggestion":
		handleEventsApplyTuningSuggestion(h, c, ctx)
	case "event_get_recurrence_info":
		handleEventGetRecurrenceInfo(h, c, ctx)
	// Workload criticality (Service Criticality review screen)
	case "workload_list_criticality":
		handleWorkloadListCriticality(h, c, ctx)
	case "workload_upsert_criticality":
		handleWorkloadUpsertCriticality(h, c, ctx)
	case "workload_delete_criticality":
		handleWorkloadDeleteCriticality(h, c, ctx)
	default:
		c.JSON(400, common.ErrorActionBadRequest(fmt.Sprintf("unknown action: %s", actionName)))
	}
}

// requireTriageAccountAccess reports whether the caller may act on accountID,
// answering 403 when it may not. The triage package trusts the account it is
// handed, so a handler must call this before acting on one: with the
// cloud_account_id input for account-keyed actions, or with the account of the
// event it loaded for event-keyed ones. Both checks are tenant-aware, so an
// account or event from another tenant is refused for everyone but a super admin.
//
// Access comes from a built-in account role or a custom-role grant on module
// (the one the gateway admitted the action under — app/src/lib/permissionCatalog.ts),
// the same pairing validateRelayAccountAccess uses, or a grant for the action's
// own key (CanAccessAccount), so an Execute-classified action is reachable with
// the Execute grant the gateway admitted it on.
func requireTriageAccountAccess(c *gin.Context, ctx *security.RequestContext, accountID, module string, access security.SecurityAccessType) bool {
	sc := ctx.GetSecurityContext()
	allowed := false
	if sc != nil {
		if access == security.SecurityAccessTypeRead {
			allowed = sc.CanAccessAccount(accountID, access) || sc.CanReadAccountData(accountID, module)
		} else {
			allowed = sc.CanAccessAccount(accountID, access) ||
				sc.HasAccountAccess(accountID, access) || sc.HasScopedPermission(accountID, module, "Write")
		}
	}
	if !allowed {
		c.JSON(http.StatusForbidden, common.ErrorActionForbidden("access denied for account"))
	}
	return allowed
}

// readableEventAccounts resolves an optional account filter for a tenant-wide
// read of `module` (the module of the action's grant key: events, incidents). A
// tenant-wide reader gets the filter as given (empty meaning every account).
// Anyone else gets exactly the accounts named, each checked, or, with none
// named, the accounts they can read (built-in roles and custom grants alike)
// instead of the handler's tenant-wide default. It answers 403 and returns false
// when that leaves nothing.
func readableEventAccounts(c *gin.Context, ctx *security.RequestContext, module string, ids []string) ([]string, bool) {
	sc := ctx.GetSecurityContext()
	if sc == nil {
		c.JSON(http.StatusForbidden, common.ErrorActionForbidden("access denied for account"))
		return nil, false
	}
	if len(ids) > 0 {
		for _, id := range ids {
			if !requireTriageAccountAccess(c, ctx, id, module, security.SecurityAccessTypeRead) {
				return nil, false
			}
		}
		return ids, true
	}
	if hasTenantWideEventsRead(sc, module) {
		return ids, true
	}
	for _, id := range sc.ListAccountIdsWithGrants(module) {
		if sc.CanReadAccountData(id, module) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		c.JSON(http.StatusForbidden, common.ErrorActionForbidden("access denied for account"))
		return nil, false
	}
	return ids, true
}

// hasTenantWideEventsRead: a built-in tenant-wide reader, or a tenant-wide
// custom grant to read `module` (Write implies Read).
func hasTenantWideEventsRead(sc *security.SecurityContext, module string) bool {
	return sc.HasTenantAccess(security.SecurityAccessTypeRead) ||
		sc.HasPermission(module, "Read") || sc.HasPermission(module, "Write")
}

// requireEventAccountAccess loads the event an action names and checks the
// caller may read events on its account. It answers and returns false when not.
func requireEventAccountAccess(c *gin.Context, ctx *security.RequestContext, eventID string) bool {
	ev, err := event.GetEvent(ctx, eventID)
	if err != nil || ev.CloudAccountId == nil || *ev.CloudAccountId == "" {
		c.JSON(http.StatusNotFound, common.ErrorActionBadRequest("event not found"))
		return false
	}
	return requireTriageAccountAccess(c, ctx, *ev.CloudAccountId, "events", security.SecurityAccessTypeRead)
}

// handleEventGetDuplicates returns the duplicate chain for an event
// handleEventGetTriage returns the triage picture for an event: its duplicate
// chain, historical firing stats and hourly trend. The llm-server
// get_event_triage_explanation tool is its only caller — it is not routed through
// app/src/lib/actions.yaml, so absence from that file is not evidence that this
// handler is unused (see TestTriageActionsCoverLLMServerCallers).
func handleEventGetTriage(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	eventID, ok := h.Input["event_id"].(string)
	if !ok || eventID == "" {
		c.JSON(400, common.ErrorActionBadRequest("event_id is required"))
		return
	}

	// Get event to extract fingerprint and account_id
	ev, err := event.GetEvent(ctx, eventID)
	if err != nil {
		ctx.GetLogger().Error("Failed to get event", "error", err, "event_id", eventID)
		c.JSON(400, common.ErrorActionBadRequest("event not found"))
		return
	}

	if ev.CloudAccountId == nil || *ev.CloudAccountId == "" {
		c.JSON(400, common.ErrorActionBadRequest("event has no account ID"))
		return
	}
	if !requireTriageAccountAccess(c, ctx, *ev.CloudAccountId, "events", security.SecurityAccessTypeRead) {
		return
	}

	if ev.Fingerprint == nil || *ev.Fingerprint == "" {
		c.JSON(400, common.ErrorActionBadRequest("event has no fingerprint"))
		return
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(500, common.ErrorActionInternal("database connection failed"))
		return
	}

	response := TriageResponse{EventID: eventID}

	// Get tenant ID for tenant isolation
	tenantID := ctx.GetSecurityContext().GetTenantId()

	// 1. Check if this is a duplicate.
	//
	// Being in a chain is NOT being a duplicate: the triage processor writes an
	// event_duplicates row at occurrence_number 1 for the first firing too, so
	// every triaged event is in a chain of at least itself (82.5% of dev chains
	// are singletons). What makes an event a duplicate is its OWN occurrence
	// number being past the first — not the chain's length, and not the chain's
	// highest occurrence, which belongs to the newest sibling rather than to the
	// event being explained.
	//
	// The chain holds only its newest entries, so the event's own occurrence comes from
	// its own event_duplicates row rather than from a search of the chain.
	chain, err := triage.GetDuplicateChain(ctx.GetContext(), dbms.Db, eventID, tenantID)
	if err != nil {
		ctx.GetLogger().Error("Failed to get duplicate chain", "error", err, "event_id", eventID)
	} else if len(chain.Entries) > 0 {
		response.IsDuplicate = chain.OwnOccurrence > 1
		response.DuplicateInfo = &DuplicateInfo{
			FirstEventID:     chain.FirstEventID,
			OccurrenceNumber: chain.OwnOccurrence,
			DuplicateChain:   chain.Entries,
			TotalOccurrences: chain.Total,
		}
	}

	// 2. Get historical stats
	historicalStats, err := triage.ComputeHistoricalStats(ctx.GetContext(), dbms.Db, *ev.Fingerprint, *ev.CloudAccountId)
	if err != nil {
		ctx.GetLogger().Error("Failed to compute historical stats", "error", err, "event_id", eventID)
	} else {
		response.HistoricalStats = historicalStats
	}

	// 3. Get hourly trend
	hourlyTrend, err := triage.ComputeHourlyTrend(ctx.GetContext(), dbms.Db, *ev.Fingerprint, *ev.CloudAccountId)
	if err != nil {
		ctx.GetLogger().Error("Failed to compute hourly trend", "error", err, "event_id", eventID)
	} else {
		response.HourlyTrend = hourlyTrend
	}

	c.JSON(http.StatusOK, response)
}

func handleEventGetDuplicates(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	eventID, ok := h.Input["event_id"].(string)
	if !ok || eventID == "" {
		c.JSON(400, common.ErrorActionBadRequest("event_id is required"))
		return
	}
	if !requireEventAccountAccess(c, ctx, eventID) {
		return
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(500, common.ErrorActionInternal("database connection failed"))
		return
	}

	// Get tenant ID for tenant isolation
	tenantID := ctx.GetSecurityContext().GetTenantId()

	chain, err := triage.GetDuplicateChain(ctx.GetContext(), dbms.Db, eventID, tenantID)
	if err != nil {
		ctx.GetLogger().Error("Failed to get duplicate chain", "error", err, "event_id", eventID)
		c.JSON(500, common.ErrorActionInternal("failed to retrieve duplicates"))
		return
	}

	// duplicate_chain holds the chain's newest entries only; total_occurrences is the
	// whole chain.
	response := gin.H{
		"event_id":          eventID,
		"is_duplicate":      len(chain.Entries) > 0,
		"duplicate_chain":   chain.Entries,
		"total_occurrences": chain.Total,
	}

	if len(chain.Entries) > 0 {
		response["first_event_id"] = chain.FirstEventID
		response["occurrence_number"] = chain.Entries[len(chain.Entries)-1].OccurrenceNumber
	}

	c.JSON(http.StatusOK, response)
}

// handleEventGetTimeline returns a chronological timeline of events related to the given event
func handleEventGetTimeline(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	eventID, ok := h.Input["event_id"].(string)
	if !ok || eventID == "" {
		c.JSON(400, common.ErrorActionBadRequest("event_id is required"))
		return
	}
	if !requireEventAccountAccess(c, ctx, eventID) {
		return
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(500, common.ErrorActionInternal("database connection failed"))
		return
	}

	// Get tenant ID for tenant isolation
	tenantID := ctx.GetSecurityContext().GetTenantId()

	timeline, err := triage.BuildEventTimeline(ctx.GetContext(), dbms.Db, eventID, tenantID)
	if err != nil {
		ctx.GetLogger().Error("Failed to build timeline", "error", err, "event_id", eventID)
		c.JSON(400, common.ErrorActionBadRequest("failed to build timeline: "+err.Error()))
		return
	}

	c.JSON(http.StatusOK, timeline)
}

// handleEventBackfillTriage runs the triage backfill process
func handleEventBackfillTriage(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	// Extract cloud_account_id (required)
	cloudAccountID, ok := h.Input["cloud_account_id"].(string)
	if !ok || cloudAccountID == "" {
		c.JSON(400, common.ErrorActionBadRequest("cloud_account_id is required"))
		return
	}

	// Get database connection early (needed for event_id lookup)
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(500, common.ErrorActionInternal("database connection failed"))
		return
	}

	// Build backfill options
	opts := triage.BackfillOptions{
		CloudAccountID: cloudAccountID,
	}

	// Extract optional event_id to backfill that specific event
	if eventID, ok := h.Input["event_id"].(string); ok && eventID != "" {
		// Process the specific event_id provided by the user
		ctx.GetLogger().Info("Backfilling specific event",
			"event_id", eventID)
		opts.FirstEventID = &eventID
	}

	// Extract optional fingerprint
	if fingerprint, ok := h.Input["fingerprint"].(string); ok && fingerprint != "" {
		opts.Fingerprint = &fingerprint
	}

	// Extract optional batch_size
	if batchSize, ok := h.Input["batch_size"].(float64); ok {
		opts.BatchSize = int(batchSize)
	}

	// Extract optional dry_run
	if dryRun, ok := h.Input["dry_run"].(bool); ok {
		opts.DryRun = dryRun
	}

	// Parse start time if provided
	if startTimeStr, ok := h.Input["start_time"].(string); ok && startTimeStr != "" {
		t, err := parseTime(startTimeStr)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest("invalid start_time format: "+err.Error()))
			return
		}
		opts.StartTime = &t
	}

	// Parse end time if provided
	if endTimeStr, ok := h.Input["end_time"].(string); ok && endTimeStr != "" {
		t, err := parseTime(endTimeStr)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest("invalid end_time format: "+err.Error()))
			return
		}
		opts.EndTime = &t
	}

	ctx.GetLogger().Info("Starting triage backfill",
		"cloud_account_id", cloudAccountID,
		"fingerprint", opts.Fingerprint,
		"first_event_id", opts.FirstEventID,
		"dry_run", opts.DryRun,
	)

	// Run backfill
	result, err := triage.BackfillTriage(ctx.GetContext(), dbms.Db, opts)
	if err != nil {
		ctx.GetLogger().Error("Backfill failed", "error", err)
		c.JSON(400, common.ErrorActionBadRequest("backfill failed: "+err.Error()))
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":               "completed",
		"total_events":         result.TotalEvents,
		"duplicates_detected":  result.DuplicatesDetected,
		"correlations_created": result.CorrelationsCreated,
		"errors":               result.Errors,
		"duration_seconds":     result.Duration.Seconds(),
	})
}

// handleEventDeduplicateCorrelations removes duplicate correlations where events correlate
// multiple times to events with the same fingerprint
func handleEventDeduplicateCorrelations(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	// Extract cloud_account_id (required)
	cloudAccountID, ok := h.Input["cloud_account_id"].(string)
	if !ok || cloudAccountID == "" {
		c.JSON(400, common.ErrorActionBadRequest("cloud_account_id is required"))
		return
	}

	// Get database connection
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(500, common.ErrorActionInternal("database connection failed"))
		return
	}

	ctx.GetLogger().Info("Starting correlation deduplication",
		"cloud_account_id", cloudAccountID,
	)

	// Run deduplication
	err = triage.DeduplicateCorrelations(ctx.GetContext(), dbms.Db, cloudAccountID)
	if err != nil {
		ctx.GetLogger().Error("Deduplication failed", "error", err)
		c.JSON(400, common.ErrorActionBadRequest("deduplication failed: "+err.Error()))
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"status":           "completed",
		"cloud_account_id": cloudAccountID,
	})
}

// parseTime parses ISO 8601 time string
func parseTime(s string) (time.Time, error) {
	// Try multiple formats
	formats := []string{
		time.RFC3339,
		"2006-01-02T15:04:05Z",
		"2006-01-02 15:04:05",
		"2006-01-02",
	}

	for _, format := range formats {
		if t, err := time.Parse(format, s); err == nil {
			return t, nil
		}
	}

	return time.Time{}, fmt.Errorf("unable to parse time: %s", s)
}

// -------------------- Classification Handlers --------------------

// handleEventClassifyPreview returns the impact preview before classification
func handleEventClassifyPreview(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	eventID, ok := h.Input["event_id"].(string)
	if !ok || eventID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "event_id is required"})
		return
	}

	classification, ok := h.Input["classification"].(string)
	if !ok || classification == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "classification is required"})
		return
	}

	applyScope, ok := h.Input["apply_scope"].(string)
	if !ok || applyScope == "" {
		applyScope = triage.ApplyScopeThisEvent
	}

	var applyUntilHours *int
	if hours, ok := h.Input["apply_until_hours"].(float64); ok {
		hoursInt := int(hours)
		applyUntilHours = &hoursInt
	}

	// Get the event to extract cloud_account_id
	ev, err := event.GetEvent(ctx, eventID)
	if err != nil {
		ctx.GetLogger().Error("Failed to get event", "error", err, "event_id", eventID)
		c.JSON(http.StatusNotFound, gin.H{"error": "event not found"})
		return
	}

	if ev.CloudAccountId == nil || *ev.CloudAccountId == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "event has no account ID"})
		return
	}
	if !requireTriageAccountAccess(c, ctx, *ev.CloudAccountId, "events", security.SecurityAccessTypeRead) {
		return
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	req := triage.ClassifyPreviewRequest{
		EventID:         eventID,
		Classification:  classification,
		ApplyScope:      applyScope,
		ApplyUntilHours: applyUntilHours,
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()

	response, err := triage.ClassifyPreview(ctx.GetContext(), dbms.Db, req, *ev.CloudAccountId, tenantID)
	if err != nil {
		ctx.GetLogger().Error("Failed to get classify preview", "error", err, "event_id", eventID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get classification preview: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, response)
}

// handleEventClassify classifies an event (TP/FP/BP/Duplicate)
func handleEventClassify(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	eventID, ok := h.Input["event_id"].(string)
	if !ok || eventID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "event_id is required"})
		return
	}

	classification, ok := h.Input["classification"].(string)
	if !ok || classification == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "classification is required"})
		return
	}

	reasonCode, ok := h.Input["reason_code"].(string)
	if !ok || reasonCode == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "reason_code is required"})
		return
	}

	applyScope, ok := h.Input["apply_scope"].(string)
	if !ok || applyScope == "" {
		applyScope = triage.ApplyScopeThisEvent
	}

	// Build request
	req := triage.ClassifyEventRequest{
		EventID:        eventID,
		Classification: classification,
		ReasonCode:     reasonCode,
		ApplyScope:     applyScope,
	}

	// Optional fields
	if reasonText, ok := h.Input["reason_text"].(string); ok {
		req.ReasonText = &reasonText
	}
	if priorityDirection, ok := h.Input["priority_direction"].(string); ok {
		req.PriorityDirection = &priorityDirection
	}
	if correctedPriority, ok := h.Input["corrected_priority"].(string); ok {
		req.CorrectedPriority = &correctedPriority
	}
	if hours, ok := h.Input["apply_until_hours"].(float64); ok {
		hoursInt := int(hours)
		req.ApplyUntilHours = &hoursInt
	}
	if linkedEventID, ok := h.Input["linked_event_id"].(string); ok {
		req.LinkedEventID = &linkedEventID
	}
	if applyToExisting, ok := h.Input["apply_to_existing"].(bool); ok {
		req.ApplyToExisting = applyToExisting
	}
	if confirmed, ok := h.Input["confirmed"].(bool); ok {
		req.Confirmed = confirmed
	}
	if preserveStatus, ok := h.Input["preserve_status"].(bool); ok {
		req.PreserveStatus = preserveStatus
	}

	// Get the event to extract cloud_account_id
	ev, err := event.GetEvent(ctx, eventID)
	if err != nil {
		ctx.GetLogger().Error("Failed to get event", "error", err, "event_id", eventID)
		c.JSON(http.StatusNotFound, gin.H{"error": "event not found"})
		return
	}

	if ev.CloudAccountId == nil || *ev.CloudAccountId == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "event has no account ID"})
		return
	}
	if !requireTriageAccountAccess(c, ctx, *ev.CloudAccountId, "events", security.SecurityAccessTypeUpdate) {
		return
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()
	userID := ctx.GetSecurityContext().GetUserId()

	response, err := triage.ClassifyEvent(ctx.GetContext(), dbms.Db, req, *ev.CloudAccountId, tenantID, userID)
	if err != nil {
		ctx.GetLogger().Error("Failed to classify event", "error", err, "event_id", eventID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to classify event: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, response)

	// Publish audit event(s). Surface corrected_priority + apply_scope in EventAttr (not just
	// EventState) so the audit feed is filterable by a priority change, not only by classification.
	classifyAttr := map[string]any{"event_id": eventID, "classification": classification, "apply_scope": applyScope}
	if req.CorrectedPriority != nil {
		classifyAttr["corrected_priority"] = *req.CorrectedPriority
	}
	audits := []audit.Audit{{
		TenantId:      tenantID,
		UserId:        userID,
		AccountId:     *ev.CloudAccountId,
		EventTime:     time.Now(),
		EventCategory: audit.EventCategoryTriage,
		EventType:     audit.EventTypeTriageClassify,
		EventState:    req,
		EventActor:    audit.EventActorApiService,
		EventTarget:   "event_classification",
		EventAction:   audit.EventActionCreate,
		EventStatus:   audit.EventStatusSuccess,
		EventAttr:     classifyAttr,
	}}

	// A corrected priority with non-this_event scope auto-creates a priority_pin rule inside
	// ClassifyEvent (not via the normal rule-create handler). Emit a matching TriageRuleCreate
	// audit so the auto-created pin shows up in the Triage Rules audit trail, not only in
	// triage_correction_log. CorrectedPriority being set is what makes the created rule a pin.
	if response != nil && response.RuleCreated && response.RuleID != nil && req.CorrectedPriority != nil {
		audits = append(audits, audit.Audit{
			TenantId:      tenantID,
			UserId:        userID,
			AccountId:     *ev.CloudAccountId,
			EventTime:     time.Now(),
			EventCategory: audit.EventCategoryTriage,
			EventType:     audit.EventTypeTriageRuleCreate,
			EventState:    req,
			EventActor:    audit.EventActorApiService,
			EventTarget:   "triage_rule",
			EventAction:   audit.EventActionCreate,
			EventStatus:   audit.EventStatusSuccess,
			EventAttr: map[string]any{
				"rule_id":           *response.RuleID,
				"rule_type":         triage.RuleTypePriorityPin,
				"priority":          *req.CorrectedPriority,
				"auto_created_from": "classify",
			},
		})
	}

	if err := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: audits}); err != nil {
		ctx.GetLogger().Error("failed to create audit event", "error", err)
	}
}

// handleEventGetDuplicateSuggestions returns suggested original events for duplicate classification
func handleEventGetDuplicateSuggestions(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	eventID, ok := h.Input["event_id"].(string)
	if !ok || eventID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "event_id is required"})
		return
	}

	// Get the event to extract cloud_account_id
	ev, err := event.GetEvent(ctx, eventID)
	if err != nil {
		ctx.GetLogger().Error("Failed to get event", "error", err, "event_id", eventID)
		c.JSON(http.StatusNotFound, gin.H{"error": "event not found"})
		return
	}

	if ev.CloudAccountId == nil || *ev.CloudAccountId == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "event has no account ID"})
		return
	}
	if !requireTriageAccountAccess(c, ctx, *ev.CloudAccountId, "events", security.SecurityAccessTypeRead) {
		return
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	suggestions, err := triage.GetDuplicateSuggestions(ctx.GetContext(), dbms.Db, eventID, *ev.CloudAccountId)
	if err != nil {
		ctx.GetLogger().Error("Failed to get duplicate suggestions", "error", err, "event_id", eventID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get duplicate suggestions: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, triage.GetDuplicateSuggestionsResponse{
		Suggestions: suggestions,
	})
}

// handleEventBulkOperationStatus returns the status of a bulk operation
func handleEventBulkOperationStatus(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	jobID, ok := h.Input["job_id"].(string)
	if !ok || jobID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "job_id is required"})
		return
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	op, err := triage.GetBulkOperationStatus(ctx.GetContext(), dbms.Db, jobID)
	if err != nil {
		ctx.GetLogger().Error("Failed to get bulk operation status", "error", err, "job_id", jobID)
		c.JSON(http.StatusNotFound, gin.H{"error": "bulk operation not found"})
		return
	}

	c.JSON(http.StatusOK, triage.GetBulkOperationStatusResponse{
		JobID:           op.ID,
		Status:          op.Status,
		TotalEvents:     op.TotalEvents,
		ProcessedEvents: op.ProcessedEvents,
		CompletedAt:     op.CompletedAt,
		ErrorMessage:    op.ErrorMessage,
	})
}

// handleEventGetClassification returns the classification for an event
func handleEventGetClassification(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	eventID, ok := h.Input["event_id"].(string)
	if !ok || eventID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "event_id is required"})
		return
	}

	// Get the event to extract cloud_account_id
	ev, err := event.GetEvent(ctx, eventID)
	if err != nil {
		ctx.GetLogger().Error("Failed to get event", "error", err, "event_id", eventID)
		c.JSON(http.StatusNotFound, gin.H{"error": "event not found"})
		return
	}

	if ev.CloudAccountId == nil || *ev.CloudAccountId == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "event has no account ID"})
		return
	}
	if !requireTriageAccountAccess(c, ctx, *ev.CloudAccountId, "events", security.SecurityAccessTypeRead) {
		return
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	classification, err := triage.GetEventClassification(ctx.GetContext(), dbms.Db, eventID, *ev.CloudAccountId)
	if err != nil {
		ctx.GetLogger().Error("Failed to get event classification", "error", err, "event_id", eventID)
		c.JSON(http.StatusNotFound, gin.H{"error": "classification not found"})
		return
	}

	c.JSON(http.StatusOK, classification)
}

// -------------------- Triage Rules Handlers --------------------

// triageScheduleInput reads a maintenance window schedule given as JSON text or
// as an object.
func triageScheduleInput(v any) (string, bool) {
	switch t := v.(type) {
	case string:
		return t, t != ""
	case map[string]any:
		b, err := json.Marshal(t)
		if err != nil {
			return "", false
		}
		return string(b), true
	}
	return "", false
}

// handleEventCreateTriageRule creates a new triage rule
func handleEventCreateTriageRule(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	cloudAccountID, ok := h.Input["cloud_account_id"].(string)
	if !ok || cloudAccountID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cloud_account_id is required"})
		return
	}

	ruleType, ok := h.Input["rule_type"].(string)
	if !ok || ruleType == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "rule_type is required"})
		return
	}

	action, _ := h.Input["action"].(string)
	if ruleType == triage.RuleTypeMaintenanceWindow && action == "" {
		// A maintenance window has one action; the server sets it.
		action = triage.ActionPauseNotifications
	}
	if action == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "action is required"})
		return
	}

	name, ok := h.Input["name"].(string)
	if !ok || strings.TrimSpace(name) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Rule name is required"})
		return
	}

	if !requireTriageAccountAccess(c, ctx, cloudAccountID, "events", security.SecurityAccessTypeUpdate) {
		return
	}

	req := triage.CreateTriageRuleRequest{
		RuleType: ruleType,
		Action:   action,
	}

	// Optional match criteria
	if v, ok := h.Input["match_source"].(string); ok {
		req.MatchSource = &v
	}
	if v, ok := h.Input["match_alertname"].(string); ok {
		req.MatchAlertname = &v
	}
	if v, ok := h.Input["match_namespace"].(string); ok {
		req.MatchNamespace = &v
	}
	if v, ok := h.Input["match_service"].(string); ok {
		req.MatchService = &v
	}
	if v, ok := h.Input["match_fingerprint"].(string); ok {
		req.MatchFingerprint = &v
	}
	if v, ok := h.Input["match_labels"].(string); ok {
		req.MatchLabels = &v
	}
	if v, ok := h.Input["match_priority"].(string); ok {
		req.MatchPriority = &v
	}
	if v, ok := h.Input["match_finding_type"].(string); ok {
		req.MatchFindingType = &v
	}
	if v, ok := triageScheduleInput(h.Input["schedule"]); ok {
		req.Schedule = &v
	}
	if v, ok := h.Input["action_value"].(string); ok {
		req.ActionValue = &v
	}
	if v, ok := h.Input["priority"].(float64); ok {
		p := int(v)
		req.Priority = &p
	}
	if v, ok := h.Input["effective_until"].(string); ok {
		req.EffectiveUntil = &v
	}
	if v, ok := h.Input["name"].(string); ok {
		req.Name = &v
	}
	if v, ok := h.Input["description"].(string); ok {
		req.Description = &v
	}
	if v, ok := h.Input["apply_to_existing"].(bool); ok {
		req.ApplyToExisting = v
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()
	userID := ctx.GetSecurityContext().GetUserId()

	rule, err := triage.CreateTriageRule(ctx.GetContext(), dbms.Db, req, cloudAccountID, tenantID, userID)
	if err != nil {
		ctx.GetLogger().Error("Failed to create triage rule", "error", err)
		errStr := err.Error()
		c.JSON(http.StatusInternalServerError, triage.CreateTriageRuleResponse{
			Success: false,
			Error:   &errStr,
		})
		return
	}

	// Apply to existing events if requested
	var eventsUpdated int
	if req.ApplyToExisting {
		eventsUpdated, err = triage.ApplyRuleToExistingEvents(ctx.GetContext(), dbms.Db, rule, cloudAccountID, userID)
		if err != nil {
			ctx.GetLogger().Error("Failed to apply rule to existing events", "error", err, "rule_id", rule.ID)
			// Don't fail the request, rule was created successfully
		}
	}

	response := triage.CreateTriageRuleResponse{
		Success: true,
		Rule:    rule,
	}
	if eventsUpdated > 0 {
		response.BulkOperation = &triage.BulkOperationResponse{
			EventsToUpdate: eventsUpdated,
			Status:         "completed",
		}
	}

	c.JSON(http.StatusOK, response)

	// Publish audit event
	if err := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{{
		TenantId:      tenantID,
		UserId:        userID,
		AccountId:     cloudAccountID,
		EventTime:     time.Now(),
		EventCategory: audit.EventCategoryTriage,
		EventType:     audit.EventTypeTriageRuleCreate,
		EventState:    req,
		EventActor:    audit.EventActorApiService,
		EventTarget:   "triage_rule",
		EventAction:   audit.EventActionCreate,
		EventStatus:   audit.EventStatusSuccess,
		EventAttr:     map[string]any{"rule_id": rule.ID, "rule_type": req.RuleType},
	}}}); err != nil {
		ctx.GetLogger().Error("failed to create audit event", "error", err)
	}
}

// handleIncidentsList returns the tenant's incidents for the Incidents tab, limited to
// the accounts the caller can read.
func handleIncidentsList(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	var requested []string
	if ids, ok := h.Input["cloud_account_ids"].([]interface{}); ok {
		for _, id := range ids {
			if s, ok := id.(string); ok && s != "" {
				requested = append(requested, s)
			}
		}
	}
	params := triage.IncidentListParams{
		Status: inputString(h.Input, "status"),
		Search: inputString(h.Input, "search"),
		Sort:   inputString(h.Input, "sort"),
		Start:  inputEpochMillis(h.Input, "start_time"),
		End:    inputEpochMillis(h.Input, "end_time"),
	}
	if v, ok := h.Input["limit"].(float64); ok {
		params.Limit = int(v)
	}
	if v, ok := h.Input["offset"].(float64); ok {
		params.Offset = int(v)
	}
	if ids, ok := h.Input["incident_ids"].([]interface{}); ok {
		for _, id := range ids {
			s, _ := id.(string)
			if s == "" {
				continue
			}
			if _, err := uuid.Parse(s); err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "incident_ids must be incident ids"})
				return
			}
			params.IDs = append(params.IDs, s)
		}
	}
	if ps, ok := h.Input["priorities"].([]interface{}); ok {
		for _, p := range ps {
			if s, ok := p.(string); ok && s != "" {
				params.Priorities = append(params.Priorities, s)
			}
		}
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}
	accountIDs, ok := readableEventAccounts(c, ctx, "incidents", requested)
	if !ok {
		return
	}
	params.AccountIDs = accountIDs
	list, err := triage.ListIncidents(ctx.GetContext(), dbms.Db, ctx.GetSecurityContext().GetTenantId(), params)
	if err != nil {
		ctx.GetLogger().Error("Failed to list incidents", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list incidents"})
		return
	}
	c.JSON(http.StatusOK, list)
}

// inputEpochMillis reads a time sent as Unix milliseconds, as the page's time range is.
func inputEpochMillis(input map[string]interface{}, key string) *time.Time {
	v, ok := input[key].(float64)
	if !ok || v <= 0 {
		return nil
	}
	t := time.UnixMilli(int64(v)).UTC()
	return &t
}

// handleEventGetTriageRules returns triage rules for requested accounts (or all accounts if cloud_account_id is empty)
func handleEventGetTriageRules(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	// Resolve account IDs: prefer cloud_account_ids array, fall back to single cloud_account_id
	var cloudAccountIDs []string
	if ids, ok := h.Input["cloud_account_ids"].([]interface{}); ok {
		for _, id := range ids {
			if s, ok := id.(string); ok && s != "" {
				cloudAccountIDs = append(cloudAccountIDs, s)
			}
		}
	}
	if len(cloudAccountIDs) == 0 {
		if id, ok := h.Input["cloud_account_id"].(string); ok && id != "" {
			cloudAccountIDs = []string{id}
		}
	}

	req := triage.GetTriageRulesRequest{}

	if ruleType, ok := h.Input["rule_type"].(string); ok && ruleType != "" {
		req.RuleType = &ruleType
	}
	if enabled, ok := h.Input["enabled"].(bool); ok {
		req.Enabled = &enabled
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	cloudAccountIDs, ok := readableEventAccounts(c, ctx, "events", cloudAccountIDs)
	if !ok {
		return
	}
	tenantID := ctx.GetSecurityContext().GetTenantId()

	rules, err := triage.GetTriageRules(ctx.GetContext(), dbms.Db, req, cloudAccountIDs, tenantID)
	if err != nil {
		ctx.GetLogger().Error("Failed to get triage rules", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get triage rules: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, triage.GetTriageRulesResponse{
		Rules: rules,
	})
}

// handleEventListTriageSources returns the Source dropdown options, built from the account's own
// distinct events.source values (grouped/labelled by the triage catalog) with the curated catalog
// as the fallback when they can't be read.
func handleEventListTriageSources(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	provider, _ := h.Input["provider"].(string)
	accountID, _ := h.Input["cloud_account_id"].(string)

	var accountSources []string
	if accountID != "" {
		// Refused outright rather than through the curated fallback below, which
		// would hide the refusal.
		if !requireTriageAccountAccess(c, ctx, accountID, "events", security.SecurityAccessTypeRead) {
			return
		}
		resp, err := event.GetEventFilterValues(ctx, event.GetEventFilterValuesRequest{
			AccountID:   &accountID,
			FilterTypes: []event.EventFilterType{event.EventFilterTypeSource},
		})
		if err != nil {
			ctx.GetLogger().Warn("triage sources: could not load account event sources; using curated base", "error", err, "account", accountID)
		} else {
			for _, f := range resp.Filters {
				if f.FilterType == event.EventFilterTypeSource {
					for _, v := range f.Values {
						accountSources = append(accountSources, v.Value)
					}
				}
			}
		}
	}
	c.JSON(http.StatusOK, gin.H{"sources": triage.ListTriageSources(provider, accountSources)})
}

// handleEventPreviewTriageRule previews how many existing events would match a rule's criteria
func handleEventPreviewTriageRule(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	cloudAccountID, ok := h.Input["cloud_account_id"].(string)
	if !ok || cloudAccountID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cloud_account_id is required"})
		return
	}
	if !requireTriageAccountAccess(c, ctx, cloudAccountID, "events", security.SecurityAccessTypeRead) {
		return
	}

	ruleType, ok := h.Input["rule_type"].(string)
	if !ok || ruleType == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "rule_type is required"})
		return
	}

	action, _ := h.Input["action"].(string)
	if ruleType == triage.RuleTypeMaintenanceWindow && action == "" {
		// A maintenance window has one action; the server sets it.
		action = triage.ActionPauseNotifications
	}
	if action == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "action is required"})
		return
	}

	req := triage.RulePreviewRequest{
		RuleType: ruleType,
		Action:   action,
	}

	// Optional match criteria
	if v, ok := h.Input["match_source"].(string); ok {
		req.MatchSource = &v
	}
	if v, ok := h.Input["match_alertname"].(string); ok {
		req.MatchAlertname = &v
	}
	if v, ok := h.Input["match_namespace"].(string); ok {
		req.MatchNamespace = &v
	}
	if v, ok := h.Input["match_service"].(string); ok {
		req.MatchService = &v
	}
	if v, ok := h.Input["match_fingerprint"].(string); ok {
		req.MatchFingerprint = &v
	}
	if v, ok := h.Input["match_labels"].(string); ok {
		req.MatchLabels = &v
	}
	if v, ok := h.Input["match_priority"].(string); ok {
		req.MatchPriority = &v
	}
	if v, ok := h.Input["match_finding_type"].(string); ok {
		req.MatchFindingType = &v
	}
	if v, ok := triageScheduleInput(h.Input["schedule"]); ok {
		req.Schedule = &v
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()

	preview, err := triage.PreviewTriageRule(ctx.GetContext(), dbms.Db, req, cloudAccountID, tenantID)
	if err != nil {
		ctx.GetLogger().Error("Failed to preview triage rule", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to preview rule: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, preview)
}

// handleEventDeleteTriageRule deletes or disables a triage rule
func handleEventDeleteTriageRule(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	cloudAccountID, ok := h.Input["cloud_account_id"].(string)
	if !ok || cloudAccountID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cloud_account_id is required"})
		return
	}

	ruleID, ok := h.Input["rule_id"].(string)
	if !ok || ruleID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "rule_id is required"})
		return
	}

	if !requireTriageAccountAccess(c, ctx, cloudAccountID, "events", security.SecurityAccessTypeUpdate) {
		return
	}

	hardDelete := false
	if v, ok := h.Input["hard_delete"].(bool); ok {
		hardDelete = v
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()
	userID := ctx.GetSecurityContext().GetUserId()

	err = triage.DeleteTriageRule(ctx.GetContext(), dbms.Db, ruleID, hardDelete, cloudAccountID, tenantID)
	if err != nil {
		ctx.GetLogger().Error("Failed to delete triage rule", "error", err, "rule_id", ruleID)
		errStr := "failed to delete triage rule"
		c.JSON(http.StatusInternalServerError, triage.DeleteTriageRuleResponse{
			Success: false,
			Error:   &errStr,
		})
		return
	}

	c.JSON(http.StatusOK, triage.DeleteTriageRuleResponse{
		Success: true,
	})

	// Publish audit event
	if err := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{{
		TenantId:      tenantID,
		UserId:        userID,
		AccountId:     cloudAccountID,
		EventTime:     time.Now(),
		EventCategory: audit.EventCategoryTriage,
		EventType:     audit.EventTypeTriageRuleDelete,
		EventState:    map[string]any{"rule_id": ruleID, "hard_delete": hardDelete},
		EventActor:    audit.EventActorApiService,
		EventTarget:   "triage_rule",
		EventAction:   audit.EventActionDelete,
		EventStatus:   audit.EventStatusSuccess,
		EventAttr:     map[string]any{"rule_id": ruleID},
	}}}); err != nil {
		ctx.GetLogger().Error("failed to create audit event", "error", err)
	}
}

// handleEventUpdateTriageRule updates an existing triage rule
func handleEventUpdateTriageRule(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	cloudAccountID, ok := h.Input["cloud_account_id"].(string)
	if !ok || cloudAccountID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cloud_account_id is required"})
		return
	}

	ruleID, ok := h.Input["rule_id"].(string)
	if !ok || ruleID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "rule_id is required"})
		return
	}

	ruleType, ok := h.Input["rule_type"].(string)
	if !ok || ruleType == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "rule_type is required"})
		return
	}

	action, _ := h.Input["action"].(string)
	if ruleType == triage.RuleTypeMaintenanceWindow && action == "" {
		// A maintenance window has one action; the server sets it.
		action = triage.ActionPauseNotifications
	}
	if action == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "action is required"})
		return
	}

	name, ok := h.Input["name"].(string)
	if !ok || strings.TrimSpace(name) == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Rule name is required"})
		return
	}

	if !requireTriageAccountAccess(c, ctx, cloudAccountID, "events", security.SecurityAccessTypeUpdate) {
		return
	}

	req := triage.UpdateTriageRuleRequest{
		RuleID:   ruleID,
		RuleType: ruleType,
		Action:   action,
	}

	// Optional match criteria
	if v, ok := h.Input["match_source"].(string); ok {
		req.MatchSource = &v
	}
	if v, ok := h.Input["match_alertname"].(string); ok {
		req.MatchAlertname = &v
	}
	if v, ok := h.Input["match_namespace"].(string); ok {
		req.MatchNamespace = &v
	}
	if v, ok := h.Input["match_service"].(string); ok {
		req.MatchService = &v
	}
	if v, ok := h.Input["match_fingerprint"].(string); ok {
		req.MatchFingerprint = &v
	}
	if v, ok := h.Input["match_labels"].(string); ok {
		req.MatchLabels = &v
	}
	if v, ok := h.Input["match_priority"].(string); ok {
		req.MatchPriority = &v
	}
	if v, ok := h.Input["match_finding_type"].(string); ok {
		req.MatchFindingType = &v
	}
	if v, ok := triageScheduleInput(h.Input["schedule"]); ok {
		req.Schedule = &v
	}
	if v, ok := h.Input["action_value"].(string); ok {
		req.ActionValue = &v
	}
	if v, ok := h.Input["priority"].(float64); ok {
		p := int(v)
		req.Priority = &p
	}
	if v, ok := h.Input["effective_until"].(string); ok {
		req.EffectiveUntil = &v
	}
	if v, ok := h.Input["name"].(string); ok {
		req.Name = &v
	}
	if v, ok := h.Input["description"].(string); ok {
		req.Description = &v
	}
	if v, ok := h.Input["apply_to_existing"].(bool); ok {
		req.ApplyToExisting = v
	}
	if v, ok := h.Input["enabled"].(bool); ok {
		req.Enabled = &v
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()
	userID := ctx.GetSecurityContext().GetUserId()

	rule, err := triage.UpdateTriageRule(ctx.GetContext(), dbms.Db, req, cloudAccountID, tenantID, userID)
	if err != nil {
		ctx.GetLogger().Error("Failed to update triage rule", "error", err)
		errStr := err.Error()
		c.JSON(http.StatusInternalServerError, triage.UpdateTriageRuleResponse{
			Success: false,
			Error:   &errStr,
		})
		return
	}

	// Apply to existing events if requested
	var eventsUpdated int
	if req.ApplyToExisting {
		eventsUpdated, err = triage.ApplyRuleToExistingEvents(ctx.GetContext(), dbms.Db, rule, cloudAccountID, userID)
		if err != nil {
			ctx.GetLogger().Error("Failed to apply rule to existing events", "error", err, "rule_id", rule.ID)
			// Don't fail the request, rule was updated successfully
		}
	}

	response := triage.UpdateTriageRuleResponse{
		Success: true,
		Rule:    rule,
	}
	if eventsUpdated > 0 {
		response.BulkOperation = &triage.BulkOperationResponse{
			EventsToUpdate: eventsUpdated,
			Status:         "completed",
		}
	}

	c.JSON(http.StatusOK, response)

	// Publish audit event
	if err := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{{
		TenantId:      tenantID,
		UserId:        userID,
		AccountId:     cloudAccountID,
		EventTime:     time.Now(),
		EventCategory: audit.EventCategoryTriage,
		EventType:     audit.EventTypeTriageRuleUpdate,
		EventState:    req,
		EventActor:    audit.EventActorApiService,
		EventTarget:   "triage_rule",
		EventAction:   audit.EventActionUpdate,
		EventStatus:   audit.EventStatusSuccess,
		EventAttr:     map[string]any{"rule_id": rule.ID, "rule_type": req.RuleType},
	}}}); err != nil {
		ctx.GetLogger().Error("failed to create audit event", "error", err)
	}
}

// handleEventUpdateNBStatus updates the nb_status of an event
func handleEventUpdateNBStatus(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	eventID, ok := h.Input["event_id"].(string)
	if !ok || eventID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "event_id is required"})
		return
	}

	nbStatus, ok := h.Input["nb_status"].(string)
	if !ok || nbStatus == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "nb_status is required"})
		return
	}

	req := triage.UpdateNBStatusRequest{
		EventID:  eventID,
		NBStatus: nbStatus,
	}

	// Optional free-text reason for the status change (surfaced on the event timeline).
	if reasonText, ok := h.Input["reason_text"].(string); ok && strings.TrimSpace(reasonText) != "" {
		trimmed := strings.TrimSpace(reasonText)
		req.ReasonText = &trimmed
	}

	// Parse snoozed_until if provided
	if snoozedUntilStr, ok := h.Input["snoozed_until"].(string); ok && snoozedUntilStr != "" {
		t, err := parseTime(snoozedUntilStr)
		if err != nil {
			c.JSON(http.StatusBadRequest, gin.H{"error": "invalid snoozed_until format: " + err.Error()})
			return
		}
		req.SnoozedUntil = &t
	}

	// Get the event to extract cloud_account_id
	ev, err := event.GetEvent(ctx, eventID)
	if err != nil {
		ctx.GetLogger().Error("Failed to get event", "error", err, "event_id", eventID)
		c.JSON(http.StatusNotFound, gin.H{"error": "event not found"})
		return
	}

	if ev.CloudAccountId == nil || *ev.CloudAccountId == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "event has no account ID"})
		return
	}
	if !requireTriageAccountAccess(c, ctx, *ev.CloudAccountId, "events", security.SecurityAccessTypeUpdate) {
		return
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()
	userID := ctx.GetSecurityContext().GetUserId()

	response, err := triage.UpdateNBStatus(ctx.GetContext(), dbms.Db, req, *ev.CloudAccountId, userID)
	if err != nil {
		ctx.GetLogger().Error("Failed to update nb_status", "error", err, "event_id", eventID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to update status: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, response)

	// Publish audit event
	if err := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{{
		TenantId:      tenantID,
		UserId:        userID,
		AccountId:     *ev.CloudAccountId,
		EventTime:     time.Now(),
		EventCategory: audit.EventCategoryTriage,
		EventType:     audit.EventTypeTriageStatusUpdate,
		EventState:    req,
		EventActor:    audit.EventActorApiService,
		EventTarget:   "event_status",
		EventAction:   audit.EventActionUpdate,
		EventStatus:   audit.EventStatusSuccess,
		EventAttr:     map[string]any{"event_id": eventID, "nb_status": nbStatus},
	}}}); err != nil {
		ctx.GetLogger().Error("failed to create audit event", "error", err)
	}
}

// handleEventToggleSystemRuleOverride enables or disables a system rule for a specific account
func handleEventToggleSystemRuleOverride(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	cloudAccountID, ok := h.Input["cloud_account_id"].(string)
	if !ok || cloudAccountID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "cloud_account_id is required"})
		return
	}

	systemRuleID, ok := h.Input["system_rule_id"].(string)
	if !ok || systemRuleID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "system_rule_id is required"})
		return
	}

	disabled, ok := h.Input["disabled"].(bool)
	if !ok {
		c.JSON(http.StatusBadRequest, gin.H{"error": "disabled is required"})
		return
	}

	if !requireTriageAccountAccess(c, ctx, cloudAccountID, "events", security.SecurityAccessTypeUpdate) {
		return
	}

	req := triage.ToggleSystemRuleOverrideRequest{
		SystemRuleID: systemRuleID,
		Disabled:     disabled,
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	tenantID := ctx.GetSecurityContext().GetTenantId()
	userID := ctx.GetSecurityContext().GetUserId()

	response, err := triage.ToggleSystemRuleOverride(ctx.GetContext(), dbms.Db, req, cloudAccountID, tenantID)
	if err != nil {
		ctx.GetLogger().Error("Failed to toggle system rule override", "error", err, "rule_id", systemRuleID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to toggle override: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, response)

	// Publish audit event. Enable/disable is recorded as its own event type so it
	// reads as "Disabled"/"Enabled" in the audits UI rather than a generic update.
	auditEventType := audit.EventTypeTriageRuleEnable
	if disabled {
		auditEventType = audit.EventTypeTriageRuleDisable
	}
	if err := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{{
		TenantId:      tenantID,
		UserId:        userID,
		AccountId:     cloudAccountID,
		EventTime:     time.Now(),
		EventCategory: audit.EventCategoryTriage,
		EventType:     auditEventType,
		EventState:    req,
		EventActor:    audit.EventActorApiService,
		EventTarget:   "system_rule_override",
		EventAction:   audit.EventActionUpdate,
		EventStatus:   audit.EventStatusSuccess,
		EventAttr:     map[string]any{"system_rule_id": systemRuleID, "disabled": disabled},
	}}}); err != nil {
		ctx.GetLogger().Error("failed to create audit event", "error", err)
	}
}

// handleEventGetThresholdSuggestion analyzes an alert and suggests a threshold adjustment.
// Checks the pre-computed cache first; falls back to live computation on cache miss.
func handleEventGetThresholdSuggestion(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	eventID, ok := h.Input["event_id"].(string)
	if !ok || eventID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "event_id is required"})
		return
	}

	ev, err := event.GetEvent(ctx, eventID)
	if err != nil {
		ctx.GetLogger().Error("Failed to get event", "error", err, "event_id", eventID)
		c.JSON(http.StatusNotFound, gin.H{"error": "event not found"})
		return
	}

	// Validate tenant ownership
	tenantID := ctx.GetSecurityContext().GetTenantId()
	if ev.Tenant != nil && *ev.Tenant != tenantID {
		c.JSON(http.StatusForbidden, gin.H{"error": "event does not belong to this tenant"})
		return
	}
	// An event outside any account is the tenant's, so only a tenant-wide reader
	// sees its suggestion.
	if ev.CloudAccountId == nil {
		if sc := ctx.GetSecurityContext(); sc == nil || !hasTenantWideEventsRead(sc, "events") {
			c.JSON(http.StatusForbidden, common.ErrorActionForbidden("access denied for account"))
			return
		}
	} else if !requireTriageAccountAccess(c, ctx, *ev.CloudAccountId, "events", security.SecurityAccessTypeRead) {
		return
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	// Try cached suggestion first (lookup by alert rule key)
	if ev.CloudAccountId != nil {
		source := ""
		if ev.Source != nil {
			source = *ev.Source
		}
		labels := triage.GetLabelsMap(ev)
		alertRuleKey := triage.ExtractAlertRuleKey(source, labels)
		if alertRuleKey != "" {
			eventFingerprint := ""
			if ev.Fingerprint != nil {
				eventFingerprint = *ev.Fingerprint
			}
			cached, cacheErr := triage.GetCachedSuggestion(ctx.GetContext(), dbms.Db, alertRuleKey, *ev.CloudAccountId, eventFingerprint)
			if cacheErr == nil && cached != nil {
				c.JSON(http.StatusOK, cached)
				return
			}

			// Check for a skipped/error cached row — surface it so the card shows with a reason
			if skippedSource, skippedStatus, skippedReason, err := triage.GetCachedSkippedReason(ctx.GetContext(), dbms.Db, alertRuleKey, *ev.CloudAccountId); err == nil {
				c.JSON(http.StatusOK, triage.ThresholdSuggestionResponse{
					Available: true,
					Source:    skippedSource,
					AlertDefinition: &triage.AlertDefinition{
						AlarmName: alertRuleKey,
					},
					Suggestion: triage.UnavailableSuggestion(skippedStatus, skippedReason),
				})
				return
			}
		}
	}

	// Fallback: compute live
	response := triage.GetThresholdSuggestion(ctx.GetContext(), dbms.Db, ev, tenantID, promQLRangeSeries)

	// Async: store in cache for next time
	if response.Available && response.Suggestion != nil && response.Suggestion.EstimatedReduction > 0 {
		go func() {
			defer func() {
				if r := recover(); r != nil {
					ctx.GetLogger().Error("panic in UpsertSuggestionCache", "panic", r)
				}
			}()
			triage.UpsertSuggestionCache(context.Background(), dbms.Db, ev, tenantID, response)
		}()
	}

	c.JSON(http.StatusOK, response)
}

// handleEventListThresholdSuggestions lists all cached threshold suggestions for a tenant.
func handleEventListThresholdSuggestions(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	sc := ctx.GetSecurityContext()
	var tenantID string
	if sc != nil {
		tenantID = sc.GetTenantId()
	}
	if tenantID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "tenant_id is required"})
		return
	}

	// Resolve account IDs: prefer cloud_account_ids array, fall back to single cloud_account_id
	var cloudAccountIDs []string
	if ids, ok := h.Input["cloud_account_ids"].([]interface{}); ok {
		for _, id := range ids {
			if s, ok := id.(string); ok && s != "" {
				cloudAccountIDs = append(cloudAccountIDs, s)
			}
		}
	}
	if len(cloudAccountIDs) == 0 {
		if id, ok := h.Input["cloud_account_id"].(string); ok && id != "" {
			cloudAccountIDs = []string{id}
		}
	}
	// No account filter given: ListThresholdSuggestions treats an empty slice as "every
	// account in the tenant", so a caller who isn't a tenant-wide reader must be narrowed
	// to exactly the accounts they can read (built-in role grants and custom-role grants
	// alike) instead of falling through to that tenant-wide default.
	cloudAccountIDs, ok := readableEventAccounts(c, ctx, "events", cloudAccountIDs)
	if !ok {
		return
	}
	for _, accID := range cloudAccountIDs {
		if !requireTriageAccountAccess(c, ctx, accID, "events", security.SecurityAccessTypeRead) {
			return
		}
	}
	source, _ := h.Input["source"].(string)
	confidence, _ := h.Input["confidence"].(string)

	limit := 20
	if l, ok := h.Input["limit"].(float64); ok && l > 0 {
		limit = int(l)
	}
	offset := 0
	if o, ok := h.Input["offset"].(float64); ok && o >= 0 {
		offset = int(o)
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection error"})
		return
	}

	result, err := triage.ListThresholdSuggestions(c.Request.Context(), dbms.Db, tenantID, cloudAccountIDs, source, confidence, limit, offset)
	if err != nil {
		ctx.GetLogger().Error("failed to list threshold suggestions", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to list threshold suggestions"})
		return
	}

	c.JSON(http.StatusOK, result)
}

// handleEventGetThresholdApplyOptions returns the available apply methods (direct/PR), the
// risk level, and a dry-run preview of the rewritten rule for a cached suggestion.
func handleEventGetThresholdApplyOptions(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	alertRuleKey, _ := h.Input["alert_rule_key"].(string)
	cloudAccountID, _ := h.Input["cloud_account_id"].(string)
	if alertRuleKey == "" || cloudAccountID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "alert_rule_key and cloud_account_id are required"})
		return
	}
	if !requireTriageAccountAccess(c, ctx, cloudAccountID, "events", security.SecurityAccessTypeRead) {
		return
	}

	result, err := triage.GetThresholdApplyOptions(ctx, alertRuleKey, cloudAccountID)
	if err != nil {
		// A missing suggestion (no rows) is an expected empty result, not a server error.
		if !errors.Is(err, sql.ErrNoRows) {
			ctx.GetLogger().Error("failed to get threshold apply options", "error", err)
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": err.Error()})
		return
	}
	c.JSON(http.StatusOK, result)
}

// handleEventApplyThresholdSuggestion applies a cached threshold suggestion to the source rule
// (direct write-back or GitOps PR), records apply state, and audits the change.
// humanizeAlertApplyError maps low-level provider/git errors from the apply/revert path to a
// concise, user-facing message. The raw error is still recorded in apply_error, the audit row,
// and the server logs for debugging — this only changes what the UI shows.
func humanizeAlertApplyError(raw string) string {
	l := strings.ToLower(raw)
	switch {
	case strings.Contains(l, "accessdenied"),
		strings.Contains(l, "not authorized"),
		strings.Contains(l, "permissiondenied"),
		strings.Contains(l, "permission denied"),
		strings.Contains(l, "forbidden"),
		strings.Contains(l, "status 403"),
		strings.Contains(l, "statuscode: 403"),
		strings.Contains(l, "assumerole"):
		return "Nudgebee doesn't have permission to update this alert rule in the cloud provider. Check the integration's credentials/role and try again."
	case strings.Contains(l, "aadsts"),
		strings.Contains(l, "invalid_client"),
		strings.Contains(l, "expired"),
		strings.Contains(l, "invalid username or token"),
		strings.Contains(l, "authentication failed"),
		strings.Contains(l, "password authentication is not supported"),
		strings.Contains(l, "unauthorized"),
		strings.Contains(l, "statuscode: 401"),
		strings.Contains(l, "status 401"):
		return "The integration credentials are invalid or expired. Reconnect the integration and try again."
	case strings.Contains(l, "could not find the current rule expression"):
		return "The rule file no longer contains the expected expression — it may have changed, or the file path is wrong."
	case strings.Contains(l, "not found"):
		return "The alert rule could not be found in the cloud provider. It may have been deleted or renamed."
	default:
		return raw
	}
}

func handleEventApplyThresholdSuggestion(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	var req triage.ApplyThresholdRequest
	if err := common.UnmarshalMapToStruct(h.Input, &req); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request: " + err.Error()})
		return
	}
	if req.AlertRuleKey == "" || req.CloudAccountID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "alert_rule_key and cloud_account_id are required"})
		return
	}
	if !ctx.GetSecurityContext().CanAccessAccount(req.CloudAccountID, security.SecurityAccessTypeUpdate) {
		c.JSON(http.StatusForbidden, common.ErrorActionForbidden("access denied for account"))
		return
	}

	auditEvent := audit.Audit{
		UserId:        ctx.GetSecurityContext().GetUserId(),
		TenantId:      ctx.GetSecurityContext().GetTenantId(),
		AccountId:     req.CloudAccountID,
		EventCategory: audit.EventAlertManagerRelay,
		EventType:     audit.EventTypeAlertManagerCreate,
		EventActor:    audit.EventActorUiService,
		EventStatus:   audit.EventStatusSuccess,
		EventAction:   audit.EventActionUpdate,
		EventTarget:   req.AlertRuleKey,
		EventAttr:     map[string]any{},
	}

	result, err := triage.ApplyThresholdSuggestion(ctx, req)
	defer func() {
		auditEvent.EventTime = time.Now()
		auditEvent.EventState = req
		if aerr := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{auditEvent}}); aerr != nil {
			ctx.GetLogger().Error("failed to create audit event for threshold apply", "error", aerr)
		}
	}()
	if err != nil {
		auditEvent.EventStatus = audit.EventStatusFailure
		ctx.GetLogger().Error("failed to apply threshold suggestion", "error", err)
		// Return 200 with a failed result carrying a user-friendly message so the UI can show
		// it directly. The raw error is preserved in apply_error, the audit row, and the logs.
		result.Status = "failed"
		result.Error = humanizeAlertApplyError(err.Error())
		c.JSON(http.StatusOK, result)
		return
	}
	c.JSON(http.StatusOK, result)
}

// handleEventRevertThresholdSuggestion reverts a previously-applied direct threshold change.
func handleEventRevertThresholdSuggestion(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	alertRuleKey, _ := h.Input["alert_rule_key"].(string)
	cloudAccountID, _ := h.Input["cloud_account_id"].(string)
	if alertRuleKey == "" || cloudAccountID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "alert_rule_key and cloud_account_id are required"})
		return
	}
	if !ctx.GetSecurityContext().CanAccessAccount(cloudAccountID, security.SecurityAccessTypeUpdate) {
		c.JSON(http.StatusForbidden, common.ErrorActionForbidden("access denied for account"))
		return
	}

	auditEvent := audit.Audit{
		UserId:        ctx.GetSecurityContext().GetUserId(),
		TenantId:      ctx.GetSecurityContext().GetTenantId(),
		AccountId:     cloudAccountID,
		EventCategory: audit.EventAlertManagerRelay,
		EventType:     audit.EventTypeAlertManagerCreate,
		EventActor:    audit.EventActorUiService,
		EventStatus:   audit.EventStatusSuccess,
		EventAction:   audit.EventActionUpdate,
		EventTarget:   alertRuleKey,
		EventAttr:     map[string]any{"operation": "revert"},
	}

	result, err := triage.RevertThresholdSuggestion(ctx, alertRuleKey, cloudAccountID)
	defer func() {
		auditEvent.EventTime = time.Now()
		// EventState is required by the audit validator; record the revert details (and
		// result when available) so the audit row is persisted instead of rejected.
		auditEvent.EventState = map[string]any{
			"alert_rule_key":   alertRuleKey,
			"cloud_account_id": cloudAccountID,
			"operation":        "revert",
			"result":           result,
		}
		if aerr := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{auditEvent}}); aerr != nil {
			ctx.GetLogger().Error("failed to create audit event for threshold revert", "error", aerr)
		}
	}()
	if err != nil {
		auditEvent.EventStatus = audit.EventStatusFailure
		ctx.GetLogger().Error("failed to revert threshold suggestion", "error", err)
		result.Status = "failed"
		result.Error = humanizeAlertApplyError(err.Error())
		c.JSON(http.StatusOK, result)
		return
	}
	c.JSON(http.StatusOK, result)
}

// handleEventGetTriageRuleEvents returns events that were classified by a specific triage rule
func handleEventGetTriageRuleEvents(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	ruleID, ok := h.Input["rule_id"].(string)
	if !ok || ruleID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "rule_id is required"})
		return
	}

	// Optional account_id filter (for system rules viewed in account context)
	var accountID *string
	if v, ok := h.Input["account_id"].(string); ok && v != "" {
		accountID = &v
	}

	limit, offset := triageRuleEventsPage(h.Input)

	// Optional time range
	var startDate, endDate *time.Time
	if v, ok := h.Input["start_date"].(string); ok && v != "" {
		t, err := parseTime(v)
		if err == nil {
			startDate = &t
		}
	}
	if v, ok := h.Input["end_date"].(string); ok && v != "" {
		t, err := parseTime(v)
		if err == nil {
			endDate = &t
		}
	}

	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("Failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return
	}

	// With no account the events of every account in the tenant are listed:
	// that is for tenant-wide readers only.
	if accountID != nil {
		if !requireTriageAccountAccess(c, ctx, *accountID, "events", security.SecurityAccessTypeRead) {
			return
		}
	} else if sc := ctx.GetSecurityContext(); sc == nil || !hasTenantWideEventsRead(sc, "events") {
		c.JSON(http.StatusForbidden, common.ErrorActionForbidden("access denied for account"))
		return
	}
	tenantID := ctx.GetSecurityContext().GetTenantId()

	events, total, err := triage.GetEventsForTriageRule(ctx.GetContext(), dbms.Db, ruleID, tenantID, accountID, limit, offset, startDate, endDate)
	if err != nil {
		ctx.GetLogger().Error("Failed to get events for triage rule", "error", err, "rule_id", ruleID)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to get events: " + err.Error()})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"events": events,
		"total":  total,
		"limit":  limit,
		"offset": offset,
	})
}

const (
	defaultTriageRuleEventsLimit = 20
	maxTriageRuleEventsLimit     = 100
)

// triageRuleEventsPage reads the optional limit and offset of event_get_triage_rule_events
// and clamps them: the caller's limit used to reach the query as given (#44642). The
// response echoes the clamped values next to the total, so a caller asking for more
// than a page can tell it got one.
func triageRuleEventsPage(input map[string]any) (limit, offset int) {
	limit = defaultTriageRuleEventsLimit
	if v, ok := input["limit"].(float64); ok && v >= 1 {
		limit = int(min(v, maxTriageRuleEventsLimit))
	}
	if v, ok := input["offset"].(float64); ok && v > 0 {
		offset = int(min(v, query.MaxRequestOffset))
	}
	return limit, offset
}

// handleEventGetRecurrenceInfo returns recurrence info for an event from event_duplicates
func handleEventGetRecurrenceInfo(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	eventID, ok := h.Input["event_id"].(string)
	if !ok || eventID == "" {
		c.JSON(http.StatusBadRequest, common.ErrorActionBadRequest("event_id is required"))
		return
	}
	if !requireEventAccountAccess(c, ctx, eventID) {
		return
	}

	resp, err := triage.GetRecurrenceInfo(ctx, triage.RecurrenceInfoRequest{EventID: eventID})
	if err != nil {
		ctx.GetLogger().Error("Failed to get recurrence info", "error", err, "event_id", eventID)
		c.JSON(http.StatusInternalServerError, common.ErrorActionBadRequest("internal server error"))
		return
	}

	c.JSON(http.StatusOK, resp)
}

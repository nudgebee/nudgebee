package api

import (
	"database/sql"
	"errors"
	"net/http"
	"time"

	"nudgebee/services/audit"
	"nudgebee/services/internal/database"
	"nudgebee/services/security"
	"nudgebee/services/triage"

	"github.com/gin-gonic/gin"
)

// actions_tuning_suggestion.go: apply or revert a tuning suggestion made from operator
// feedback on an alert (#44030). Every apply and revert is audited.

// loadSuggestionForUpdate loads a suggestion of the caller's tenant and checks update
// access on its account (404 for another tenant's id: no existence leak).
func loadSuggestionForUpdate(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) (*triage.TuningSuggestion, bool) {
	id, _ := h.Input["id"].(string)
	if id == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "id is required"})
		return nil, false
	}
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("failed to get database manager", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "database connection failed"})
		return nil, false
	}
	s, err := triage.GetTuningSuggestion(ctx.GetContext(), dbms.Db, ctx.GetSecurityContext().GetTenantId(), id)
	if errors.Is(err, sql.ErrNoRows) {
		c.JSON(http.StatusNotFound, gin.H{"error": "suggestion not found"})
		return nil, false
	}
	if err != nil {
		ctx.GetLogger().Error("failed to load tuning suggestion", "error", err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "failed to load suggestion"})
		return nil, false
	}
	if !requireTriageAccountAccess(c, ctx, s.AccountID, "events", security.SecurityAccessTypeUpdate) {
		return nil, false
	}
	return s, true
}

func auditTuningSuggestion(ctx *security.RequestContext, s *triage.TuningSuggestion, state any, attr map[string]any, failed bool) {
	status := audit.EventStatusSuccess
	if failed {
		status = audit.EventStatusFailure
	}
	sc := ctx.GetSecurityContext()
	attr["suggestion_id"], attr["kind"], attr["origin"], attr["origin_ref"] = s.ID, s.Kind, s.Origin, s.OriginRef
	if err := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{{
		TenantId: sc.GetTenantId(), UserId: sc.GetUserId(), AccountId: s.AccountID,
		EventTime: time.Now(), EventCategory: audit.EventCategoryTriage, EventType: audit.EventTypeTriageTuningSuggestion,
		EventState: state, EventActor: audit.EventActorApiService, EventTarget: s.Target,
		EventAction: audit.EventActionUpdate, EventStatus: status, EventAttr: attr,
	}}}); err != nil {
		ctx.GetLogger().Error("failed to create audit event", "error", err, "suggestion_id", s.ID)
	}
}

// handleEventsApplyTuningSuggestion applies a suggestion, or reverts one (revert=true).
func handleEventsApplyTuningSuggestion(h *ActionRequest, c *gin.Context, ctx *security.RequestContext) {
	s, ok := loadSuggestionForUpdate(h, c, ctx)
	if !ok {
		return
	}
	confirmed, _ := h.Input["confirmed"].(bool)
	revert, _ := h.Input["revert"].(bool)
	out, err := triage.ApplyTuningSuggestion(ctx, s, confirmed, revert)
	operation := "apply"
	if revert {
		operation = "revert"
	}
	state := map[string]any{"target": s.Target, "proposal": s.Proposal}
	if out != nil {
		state["old_value"], state["new_value"] = out.OldValue, out.NewValue
	}
	auditTuningSuggestion(ctx, s, state, map[string]any{"operation": operation, "confirmed": confirmed}, err != nil)
	if err != nil {
		if !errors.Is(err, triage.ErrConfirmRequired) && !errors.Is(err, triage.ErrSuggestionState) {
			ctx.GetLogger().Error("failed to apply tuning suggestion", "error", err, "suggestion_id", s.ID, "operation", operation)
		}
		c.JSON(http.StatusBadRequest, gin.H{"error": humanizeAlertApplyError(err.Error())})
		return
	}
	c.JSON(http.StatusOK, out)
}

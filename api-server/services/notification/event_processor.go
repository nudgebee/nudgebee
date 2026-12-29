package notification

import (
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/event/lifecycle"
	"nudgebee/services/internal/database"
	"nudgebee/services/internal/database/models"
	"nudgebee/services/security"
	"nudgebee/services/triage"

	"github.com/jmoiron/sqlx"
)

func ProcessEvent(ctx *security.RequestContext, newEvent map[string]any) (err error) {

	if newEvent["priority"] == nil || newEvent["priority"] != "HIGH" {
		return nil
	}

	if priorityStr, ok := newEvent["priority"].(string); ok && priorityStr != "HIGH" {
		return nil
	} else if priorityStr, ok := newEvent["priority"].(string); ok && priorityStr != "HIGH" {
		return nil
	}

	// Triage classified this event as suppressed or dropped — the user explicitly
	// told us not to surface it, so don't page them. PostProcessEvent runs triage
	// first and propagates nb_status into newEvent, so this gate is reliable
	// even for first-firing events suppressed in the same batch.
	if nbStatus, _ := newEvent["nb_status"].(string); lifecycle.SilencedByTriage(nbStatus) {
		return nil
	}

	// SLO events are also published directly from slo/service.go:triggerNotification
	// with type=slo_alert. Publishing a second finding notification here results in
	// duplicate delivery (to both the SLO-rule channel and the troubleshoot/default).
	source, _ := newEvent["source"].(string)
	if source == "slo" {
		ctx.GetLogger().Debug("skipping finding notification for SLO event — handled by slo service", "id", newEvent["id"])
		return nil
	}

	if dbms, dbErr := database.GetDatabaseManager(database.Metastore); dbErr != nil {
		ctx.GetLogger().Error("error getting database manager, sending without the own-workload check", "error", dbErr)
	} else if skipOwnWorkload(ctx, dbms.Db, eventField(newEvent, "cloud_account_id"), eventField(newEvent, "subject_namespace")) {
		return nil
	} else if pausedByMaintenance(ctx, dbms.Db, eventField(newEvent, "id")) {
		return nil
	}

	ctx.GetLogger().Info(fmt.Sprintf("Publishing new event to notification - %v", newEvent["id"]))
	message := map[string]any{
		"kind":      "notification",
		"type":      "finding",
		"source":    source,
		"tenant_id": newEvent["tenant"],
		"parameters": map[string]any{
			"finding": newEvent,
		},
	}

	err = common.MqPublishNotification(ctx.GetContext(), message)
	if err != nil {
		ctx.GetLogger().Error("Error publishing message to queue", "error", err)
		return err
	}

	return nil
}

// ProcessEventResolved publishes the resolved notification for an event that a
// resolve path flipped to RESOLVED/CLOSED. Delivery is thread-only downstream —
// notifications-server drops it unless the firing message was actually sent,
// which both dedupes repeated resolve webhooks and makes a priority gate here
// redundant: only findings that cleared ProcessEvent's HIGH gate ever have a
// thread to reply to. Gating on priority would in fact break the cloud path,
// which downgrades priority to INFO in the same UPDATE that resolves the row.
func ProcessEventResolved(ctx *security.RequestContext, newEvent map[string]any) (err error) {
	return publishFindingTransition(ctx, newEvent, "finding_resolved")
}

// ProcessEventReturned publishes the returned notification for an event that
// had cleared and fired again. The first firing went through ProcessEvent; a
// re-fire of a stored event runs no pipeline, so without this the return is
// never announced. notifications-server lists it in the next anomaly digest and
// drops it for any other source.
func ProcessEventReturned(ctx *security.RequestContext, newEvent map[string]any) (err error) {
	// The event is read when the message is consumed. If it has cleared again by
	// then, there is no return left to announce.
	if status, _ := newEvent["status"].(string); !strings.EqualFold(status, "FIRING") {
		return nil
	}
	return publishFindingTransition(ctx, newEvent, "finding_returned")
}

// publishNotification sends one message to notifications-server. A variable so
// tests can read the message without a broker.
var publishNotification = func(ctx *security.RequestContext, message map[string]any) error {
	return common.MqPublishNotification(ctx.GetContext(), message)
}

// publishFindingTransition publishes a stored event's change of state to
// notifications-server as notificationType, with the event row as the finding.
func publishFindingTransition(ctx *security.RequestContext, newEvent map[string]any, notificationType string) (err error) {
	source, _ := newEvent["source"].(string)
	if source == "slo" {
		return nil
	}

	// The queue consumer's event map carries no nb_status (only PostProcessEvent
	// refreshes it post-triage), so a silenced/suppressed finding needs a lookup
	// here to stay silent on resolve and on return too.
	eventID, _ := newEvent["id"].(string)
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("error getting database manager", "error", err)
		return err
	}
	var nbStatus sql.NullString
	if scanErr := dbms.Db.QueryRowx(`SELECT nb_status FROM events WHERE id = $1`, eventID).Scan(&nbStatus); scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		ctx.GetLogger().Error("error getting event nb_status", "error", scanErr, "event_id", eventID)
		return scanErr
	}
	if nbStatus.Valid && lifecycle.SilencedByTriage(nbStatus.String) {
		return nil
	}
	if skipOwnWorkload(ctx, dbms.Db, eventField(newEvent, "cloud_account_id"), eventField(newEvent, "subject_namespace")) {
		return nil
	}
	if pausedByMaintenance(ctx, dbms.Db, eventID) {
		return nil
	}

	ctx.GetLogger().Info(fmt.Sprintf("Publishing %s event to notification - %v", strings.TrimPrefix(notificationType, "finding_"), eventID))
	message := map[string]any{
		"kind":      "notification",
		"type":      notificationType,
		"source":    source,
		"tenant_id": newEvent["tenant"],
		"parameters": map[string]any{
			"finding": newEvent,
		},
	}

	err = publishNotification(ctx, message)
	if err != nil {
		ctx.GetLogger().Error("Error publishing message to queue", "error", err)
		return err
	}

	return nil
}

func TriggerNotificationForRecommendationResolution(ctx *security.RequestContext, recommendation models.Recommendation, resolution models.RecommendationResolution) (err error) {

	ctx.GetLogger().Info(fmt.Sprintf("Publishing recommendation resolution to notification - %s", recommendation.Id))

	//get account name from db
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("error getting database manager", "error", err)
		return err
	}
	if own, ownErr := isOwnRecommendation(dbms.Db, recommendation.Id); ownErr != nil {
		ctx.GetLogger().Error("error checking for NudgeBee's own workload, sending anyway", "error", ownErr, "recommendation", recommendation.Id)
	} else if own {
		ctx.GetLogger().Info("not notifying: recommendation is on NudgeBee's own workload", "recommendation", recommendation.Id)
		return nil
	}
	accountName := ""
	if scanErr := dbms.Db.QueryRowx(`select ca.account_name from cloud_accounts ca where id=$1`, recommendation.CloudAccountId).Scan(&accountName); scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		ctx.GetLogger().Error("Error getting account name", "error", scanErr)
		return scanErr
	}

	resourceName := ""
	if recommendation.AccountObjectId != nil {
		resourceName = *recommendation.AccountObjectId
	}
	if resourceName == "" {
		resourceName = recommendation.Id
	}

	finopsScore := 0
	if recommendation.FinOpsScore != nil {
		finopsScore = *recommendation.FinOpsScore
	}
	finopsBand := "Low"
	if recommendation.FinOpsBand != nil {
		finopsBand = *recommendation.FinOpsBand
	}

	severity := "Medium"
	if recommendation.Severity != nil {
		severity = *recommendation.Severity
	}

	statusMessage := ""
	if resolution.StatusMessage != nil {
		statusMessage = *resolution.StatusMessage
	}

	message := map[string]any{
		"kind":      "notification",
		"source":    "optimize",
		"type":      "recommendation_resolution",
		"tenant_id": recommendation.TenantId,
		"parameters": map[string]any{
			"organization_id":   recommendation.TenantId,
			"recommendation_id": recommendation.Id,
			"resource_name":     resourceName,
			"rule_name":         recommendation.RuleName,
			"category":          recommendation.Category,
			"account_id":        recommendation.CloudAccountId,
			"account_name":      accountName,
			"finops_score":      finopsScore,
			"finops_band":       finopsBand,
			"estimated_savings": recommendation.EstimatedSavings,
			"severity":          severity,
			"status":            string(recommendation.Status),
			"resolution": map[string]any{
				"resolver":       string(resolution.ResolverType),
				"type":           string(resolution.Type),
				"type_reference": resolution.TypeReferenceId,
				"status":         string(resolution.Status),
				"status_message": statusMessage,
			},
			"base_url": config.Config.BaseUrl,
		},
	}
	ctx.GetLogger().Info(fmt.Sprintf("Publishing recommendation resolution to notification - %s", recommendation.Id), "message", slog.AnyValue(message))
	err = common.MqPublishNotification(ctx.GetContext(), message)
	if err != nil {
		ctx.GetLogger().Error("Error publishing message to queue", "error", err)
		return err
	}

	return nil
}

func TriggerNotificationForEventResolution(ctx *security.RequestContext, event models.Event, resolution models.EventResolution) (err error) {

	ctx.GetLogger().Info(fmt.Sprintf("Publishing recommendation resolution to notification - %s", event.Id))

	//get account name from db
	dbms, err := database.GetDatabaseManager(database.Metastore)
	if err != nil {
		ctx.GetLogger().Error("error getting database manager", "error", err)
		return err
	}
	if skipOwnWorkload(ctx, dbms.Db, derefString(event.CloudAccountId), derefString(event.SubjectNamespace)) {
		return nil
	}
	accountName := ""
	if scanErr := dbms.Db.QueryRowx(`select ca.account_name from cloud_accounts ca where id=$1`, *event.CloudAccountId).Scan(&accountName); scanErr != nil && !errors.Is(scanErr, sql.ErrNoRows) {
		ctx.GetLogger().Error("Error getting account name", "error", scanErr)
		return scanErr
	}

	// summary defined by status and type
	message := map[string]any{
		"kind":      "notification",
		"source":    "optimize",
		"type":      "finding",
		"tenant_id": event.Tenant,
		"parameters": map[string]any{
			"finding": event,
		},
	}
	// The event itself is not logged: its evidences carry recorded manifests and command output.
	ctx.GetLogger().Info(fmt.Sprintf("Publishing event resolution to notification - %s", event.Id), "tenant_id", event.Tenant)
	err = common.MqPublishNotification(ctx.GetContext(), message)
	if err != nil {
		ctx.GetLogger().Error("Error publishing message to queue", "error", err)
		return err
	}

	return nil
}

// skipOwnWorkload reports whether a notification about namespace on accountID
// is left out because it is NudgeBee's own workload. On an error it logs and
// lets the notification through.
func skipOwnWorkload(ctx *security.RequestContext, db *sqlx.DB, accountID, namespace string) bool {
	own, err := isOwnWorkload(db, accountID, namespace)
	if err != nil {
		ctx.GetLogger().Error("error checking for NudgeBee's own workload, sending anyway", "error", err, "account", accountID, "namespace", namespace)
		return false
	}
	if own {
		ctx.GetLogger().Info("not notifying: event is on NudgeBee's own workload", "account", accountID, "namespace", namespace)
	}
	return own
}

func eventField(event map[string]any, key string) string {
	value, _ := event[key].(string)
	return value
}

func derefString(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

// maintenanceForEvent is triage.MaintenanceForEvent, replaceable in tests.
var maintenanceForEvent = triage.MaintenanceForEvent

// pausedByMaintenance reports whether the alert fired inside a maintenance window
// (#44131): its notifications are paused, on creation and on resolve/return. The
// decision is the one triage stored when the alert arrived.
func pausedByMaintenance(ctx *security.RequestContext, db *sqlx.DB, eventID string) bool {
	m := maintenanceForEvent(ctx.GetContext(), db, eventID)
	if m == nil {
		return false
	}
	ctx.GetLogger().Info("notification paused by maintenance window", "event_id", eventID, "rule_id", m.RuleID, "window", m.Window)
	return true
}

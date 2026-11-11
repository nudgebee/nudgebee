package api

import (
	"log/slog"

	"nudgebee/services/common"
	"nudgebee/services/reports"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// handleReportsAction serves the daily email settings and Send now. The tenant
// always comes from the session, never from the input.
func handleReportsAction(actionPayload *ActionRequest, c *gin.Context, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	switch actionPayload.Action.Name {
	case "notifications_get_daily_email_settings":
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			RespondError(c, err)
			return
		}
		settings, err := reports.GetDailyEmailSettings(ctx)
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(200, settings)
	case "notifications_upsert_daily_email_settings":
		var request reports.DailyEmailSettings
		if err := common.UnmarshalMapToStruct(actionPayload.Input, &request); err != nil {
			RespondError(c, err)
			return
		}
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			RespondError(c, err)
			return
		}
		settings, err := reports.UpsertDailyEmailSettings(ctx, request)
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(200, settings)
	case "notifications_execute_daily_email":
		var request reports.SendNowRequest
		if err := common.UnmarshalMapToStruct(actionPayload.Input, &request); err != nil {
			RespondError(c, err)
			return
		}
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			RespondError(c, err)
			return
		}
		outcomes, err := reports.SendDailyEmailNow(ctx, request)
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(200, gin.H{"emails": outcomes})
	default:
		c.JSON(400, common.ErrorActionBadRequest("invalid action name - "+actionPayload.Action.Name))
	}
}

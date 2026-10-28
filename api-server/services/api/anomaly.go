package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/services/anomoly"
	"nudgebee/services/common"
	"nudgebee/services/security"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

func handleAnomaly(actionPayload *ActionRequest, c *gin.Context, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	actionRequest := actionPayload.Input
	if actionPayload.Action.Name == "anomaly_template_list" {
		var request anomoly.AnomalyListTemplateRequest
		if actionRequest["request"] != nil {
			actionRequest = actionRequest["request"].(map[string]interface{})
		}
		err := common.UnmarshalMapToStruct(actionRequest, &request)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}
		resp, err := anomoly.ListAnomalyTemplate(ctx, request)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}
		c.JSON(200, map[string]any{"data": resp})
		return
	}

	if actionPayload.Action.Name == "anomaly_update_spend_status" {
		var request anomoly.UpdateSpendAnomalyStatusRequest
		if actionRequest["request"] != nil {
			actionRequest = actionRequest["request"].(map[string]interface{})
		}
		if err := common.UnmarshalMapToStruct(actionRequest, &request); err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}
		resp, err := anomoly.UpdateSpendAnomalyStatus(ctx, request)
		switch {
		case errors.Is(err, anomoly.ErrInvalidSpendAnomalyRequest):
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
		case errors.Is(err, anomoly.ErrSpendAnomalyForbidden):
			c.JSON(403, common.ErrorActionForbidden(err.Error()))
		case errors.Is(err, anomoly.ErrSpendAnomalyNotFound):
			c.JSON(404, common.ErrorActionBadRequest(err.Error()))
		case errors.Is(err, anomoly.ErrSpendAnomalyNotOpen):
			c.JSON(409, common.ErrorActionBadRequest(err.Error()))
		case err != nil:
			ctx.GetLogger().Error("anomaly_update_spend_status failed", "error", err, "anomaly_id", request.AnomalyId)
			c.JSON(500, common.ErrorActionInternal("failed to update the spend anomaly"))
		default:
			c.JSON(200, resp)
		}
		return
	}

	if actionPayload.Action.Name == "trigger_anomaly_execute" || actionPayload.Action.Name == "anomaly_execute" {
		var request anomoly.TriggerAnomalyExecuteRequest
		if actionRequest["request"] != nil {
			actionRequest = actionRequest["request"].(map[string]interface{})
		}
		err := common.UnmarshalMapToStruct(actionRequest, &request)
		if err != nil {
			c.JSON(400, []common.Error{
				{
					Message: err.Error(),
				},
			})
			return
		}

		if request.AccountId == "" {
			c.JSON(400, []common.Error{
				{
					Message: "account_id is required",
				},
			})
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			c.JSON(500, []common.Error{
				{
					Message: err.Error(),
				},
			})
			return
		}
		// The account id comes from the caller, and ExecuteForAccount resolves the
		// tenant from the account itself, so check access before anything is queued.
		if !ctx.GetSecurityContext().CanAccessAccount(request.AccountId, security.SecurityAccessTypeUpdate) {
			c.JSON(403, common.ErrorActionForbidden("access denied for account: "+request.AccountId))
			return
		}

		// Create detached context for background execution
		// (gin reuses request contexts, so we must not use ctx inside goroutines)
		bgCtx := security.NewRequestContext(
			context.Background(),
			ctx.GetSecurityContext(),
			ctx.GetLogger(),
			ctx.GetTracer(),
			ctx.GetMeter(),
		)

		// Execute async in goroutine with detached context
		go func() {
			err := anomoly.ExecuteForAccount(bgCtx, request.AccountId)
			if err != nil {
				bgCtx.GetLogger().Error("trigger_anomaly_execute failed", "error", err, "account_id", request.AccountId)
			}
		}()

		c.JSON(200, anomoly.TriggerAnomalyExecuteResponse{
			Status:  "triggered",
			Message: fmt.Sprintf("Anomaly detection started for account %s", request.AccountId),
		})
		return
	}
}

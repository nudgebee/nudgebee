package api

import (
	"log/slog"
	"nudgebee/services/common"
	"nudgebee/services/insight"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

func handleInsights(actionPayload *ActionRequest, c *gin.Context, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	actionRequest := actionPayload.Input
	if actionPayload.Action.Name == "list_insights" || actionPayload.Action.Name == "insights_aggregate" {
		var insightRequest insight.InsightListRequest
		if actionRequest["request"] != nil {
			actionRequest = actionRequest["request"].(map[string]interface{})
		}
		err := common.UnmarshalMapToStruct(actionRequest, &insightRequest)
		if err != nil {
			RespondError(c, err)
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			RespondError(c, err)
			return
		}
		// Open to usage roles, so check the tenant only, as relay_alert.go does.
		if !ctx.GetSecurityContext().IsTenantAccount(insightRequest.AccountId) {
			c.JSON(403, common.ErrorActionForbidden("access denied for account"))
			return
		}
		resp, err := insight.GetInsights(ctx, insightRequest.AccountId)
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(200, map[string]any{"data": resp})
		return
	}
}

package api

import (
	"log/slog"
	"nudgebee/services/common"
	"nudgebee/services/diagnostics"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

func handleDiagnosticsAction(actionPayload *ActionRequest, c *gin.Context, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
	if err != nil {
		RespondError(c, err)
		return
	}
	switch actionPayload.Action.Name {
	case "diagnostics_generate_bundle":
		var req diagnostics.GenerateRequest
		if err := common.UnmarshalMapToStruct(actionPayload.Input, &req); err != nil {
			RespondError(c, common.ErrorBadRequest("invalid request: "+err.Error()))
			return
		}
		bundle, err := diagnostics.GenerateBundle(ctx, req)
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(200, bundle)
	case "diagnostics_list_agents":
		resp, err := diagnostics.ListAgents(ctx)
		if err != nil {
			RespondError(c, err)
			return
		}
		c.JSON(200, resp)
	default:
		c.JSON(400, common.ErrorActionBadRequest("invalid action name - "+actionPayload.Action.Name))
	}
}

package api

import (
	"log/slog"
	"nudgebee/services/common"
	"nudgebee/services/observability"
	"nudgebee/services/security"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

func handleAccountProviderAction(
	actionPayload *ActionRequest,
	c *gin.Context,
	tracer *trace.Tracer,
	meter *metric.Meter,
	logger *slog.Logger,
) {
	ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
	if err != nil {
		RespondError(c, err)
		return
	}

	switch actionPayload.Action.Name {
	case "observability_list_provider_capabilities":
		var request observability.ListProviderCapabilitiesRequest
		err := common.UnmarshalMapToStruct(
			actionPayload.Input["request"].(map[string]interface{}),
			&request,
		)
		if err != nil {
			logger.Error("observability_list_provider_capabilities: failed to decode request", "error", err)
			RespondError(c, err)
			return
		}
		if err := common.ValidateStruct(request); err != nil {
			RespondError(c, err)
			return
		}
		if !ctx.GetSecurityContext().CanAccessAccount(request.AccountId, security.SecurityAccessTypeRead) {
			RespondError(c, common.ErrorUnauthorized("Not Allowed"))
			return
		}
		resp, err := observability.ListProviderCapabilities(ctx, request.AccountId)
		if err != nil {
			c.JSON(500, common.ErrorActionBadRequest(err.Error()))
			return
		}
		c.JSON(200, resp)
		return

	case "observability_get_label_mapping":
		var request observability.GetLabelMappingRequest
		err := common.UnmarshalMapToStruct(
			actionPayload.Input["request"].(map[string]interface{}),
			&request,
		)
		if err != nil {
			logger.Error("observability_get_label_mapping: failed to decode request", "error", err)
			RespondError(c, err)
			return
		}
		if err := common.ValidateStruct(request); err != nil {
			RespondError(c, err)
			return
		}
		if !ctx.GetSecurityContext().CanAccessAccount(request.AccountId, security.SecurityAccessTypeRead) {
			RespondError(c, common.ErrorUnauthorized("Not Allowed"))
			return
		}
		resp, err := observability.GetLabelMapping(ctx, request)
		if err != nil {
			// 400, not 500: every failure here is a bad provider/provider_type in the
			// request or an account with nothing configured yet, none of which is a
			// server fault.
			RespondError(c, err)
			return
		}
		c.JSON(200, resp)
		return

	case "get_default_provider", "observability_get_default_provider":
		var request observability.DefaultProvider
		err := common.UnmarshalMapToStruct(
			actionPayload.Input["request"].(map[string]interface{}),
			&request,
		)
		if err != nil {
			logger.Error("get_default_provider: failed to decode request", "error", err)
			RespondError(c, err)
			return
		}
		if err := common.ValidateStruct(request); err != nil {
			RespondError(c, err)
			return
		}
		if !ctx.GetSecurityContext().CanAccessAccount(request.AccountId, security.SecurityAccessTypeRead) {
			RespondError(c, common.ErrorUnauthorized("Not Allowed"))
			return
		}
		resp, err := observability.GetDefaultProvider(
			ctx,
			request.AccountId,
			request.ProviderType,
			request.ProviderSource,
			request.Provider,
		)
		if err != nil {
			RespondError(c, err)
			return
		}

		c.JSON(200, resp)
		return

	default:

		c.JSON(400, gin.H{"message": "Unknown RPC action: " + actionPayload.Action.Name})
		return
	}
}

func handleAccountUserHistoryAction(
	actionPayload *ActionRequest,
	c *gin.Context,
	tracer *trace.Tracer,
	meter *metric.Meter,
	logger *slog.Logger,
) {
	ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
	if err != nil {
		RespondError(c, err)
		return
	}

	switch actionPayload.Action.Name {
	// Only users_create_history can reach here. "user_history" is not a
	// registered action at all, and users_list_history is the READ action, routed
	// to /rpc/query by actions.yaml — accepting it here meant a read-shaped
	// payload arriving on this route would have performed an INSERT.
	case "users_create_history":
		var request observability.UserHistoryRequest
		err := common.UnmarshalMapToStruct(
			actionPayload.Input["request"].(map[string]interface{}),
			&request,
		)
		if err != nil {
			logger.Error("users_create_history: failed to decode request", "error", err)
			RespondError(c, err)
			return
		}

		if err := common.ValidateStruct(request); err != nil {
			RespondError(c, err)
			return
		}

		resp, err := observability.SaveUserHistory(ctx, request)
		if err != nil {
			RespondError(c, err)
			return
		}

		c.JSON(200, resp)
		return

	default:
		c.JSON(400, []common.Error{
			{Message: "Unknown RPC action: " + actionPayload.Action.Name},
		})
		return
	}
}

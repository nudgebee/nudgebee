package api

import (
	"log/slog"
	"nudgebee/services/application"
	"nudgebee/services/common"
	"nudgebee/services/security"
	"nudgebee/services/vmservicemap"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

// handleError writes an error response and returns true if there was an error
func handleError(c *gin.Context, err error, statusCode int) bool {
	if err != nil {
		c.JSON(statusCode, common.ErrorActionBadRequest(err.Error()))
		return true
	}
	return false
}

func handleApplicationEvent(actionPayload *ActionRequest, c *gin.Context, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	request := actionPayload.Input
	if request["request"] != nil {
		request = request["request"].(map[string]any)
	}
	switch actionPayload.Action.Name {
	case "application_metrics":
		var applicationMetricsRequest application.ApplicationMetricsRequest

		err := common.UnmarshalMapToStruct(request, &applicationMetricsRequest)
		if handleError(c, err, 400) {
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if handleError(c, err, 500) {
			return
		}

		resp, err := application.GetApplicationMetrics(ctx, applicationMetricsRequest)
		if handleError(c, err, 500) {
			return
		}

		c.JSON(200, map[string]any{"data": resp})
		return
	case "application_deployment_compare":
		var applicationRequest application.ApplicationDeploymentCompareRequest

		err := common.UnmarshalMapToStruct(request, &applicationRequest)
		if handleError(c, err, 400) {
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if handleError(c, err, 500) {
			return
		}

		resp, err := application.CompareApplicationDeployment(ctx, applicationRequest)
		if handleError(c, err, 500) {
			return
		}

		c.JSON(200, map[string]any{"data": resp})
		return
	case "application_profile_convert", "applications_convert_profile":
		var applicationprofileRequest application.ApplicationProfileConvertRequest

		err := common.UnmarshalMapToStruct(request, &applicationprofileRequest)
		if handleError(c, err, 400) {
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if handleError(c, err, 500) {
			return
		}

		resp, err := application.ConvertProfile(ctx, applicationprofileRequest)
		if handleError(c, err, 500) {
			return
		}

		c.JSON(200, map[string]any{"data": resp})
		return
	case "application_profile", "applications_execute_profile":
		var applicationprofileRequest application.ApplicationProfileRequest

		err := common.UnmarshalMapToStruct(request, &applicationprofileRequest)
		if handleError(c, err, 400) {
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if handleError(c, err, 500) {
			return
		}
		// A profile run queues an agent task that starts a privileged debugger
		// pod on the account, so it needs write access to that account.
		if !ctx.GetSecurityContext().CanAccessAccount(applicationprofileRequest.AccountId, security.SecurityAccessTypeUpdate) {
			c.JSON(403, common.ErrorActionForbidden("access denied for account: "+applicationprofileRequest.AccountId))
			return
		}

		resp, err := application.AppplicationProfile(ctx, applicationprofileRequest)
		if handleError(c, err, 500) {
			return
		}

		c.JSON(200, map[string]any{"data": resp})
		return
	case "application_get_profile", "applications_get_profile_status":
		var applicationprofileRequest application.GetApplicationProfileRequest

		err := common.UnmarshalMapToStruct(request, &applicationprofileRequest)
		if handleError(c, err, 400) {
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if handleError(c, err, 500) {
			return
		}
		// Profile tasks are keyed by the caller's account id alone; refuse an
		// account the caller cannot read.
		if !ctx.GetSecurityContext().CanAccessAccount(applicationprofileRequest.AccountId, security.SecurityAccessTypeRead) {
			c.JSON(403, common.ErrorActionForbidden("access denied for account: "+applicationprofileRequest.AccountId))
			return
		}

		resp, err := application.GetProfileStatus(ctx, &applicationprofileRequest)
		if handleError(c, err, 500) {
			return
		}

		c.JSON(200, map[string]any{"data": resp})
		return
	case "vm_get_service_map":
		var vmServiceMapRequest struct {
			AccountID     string `json:"account_id"`
			WindowSeconds int    `json:"window_seconds"`
		}

		err := common.UnmarshalMapToStruct(request, &vmServiceMapRequest)
		if handleError(c, err, 400) {
			return
		}
		if vmServiceMapRequest.AccountID == "" {
			c.JSON(400, common.ErrorActionBadRequest("account_id is required"))
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if handleError(c, err, 500) {
			return
		}
		if !ctx.GetSecurityContext().CanAccessAccount(vmServiceMapRequest.AccountID, security.SecurityAccessTypeRead) {
			c.JSON(403, common.ErrorActionForbidden("unauthorized"))
			return
		}

		started := time.Now()
		resp, err := vmservicemap.Get(vmServiceMapRequest.AccountID, ctx.GetSecurityContext().GetTenantId(),
			time.Duration(vmServiceMapRequest.WindowSeconds)*time.Second, started)
		if err != nil {
			// handleError sends the reason to the client only; keep it in the log too.
			slog.Error("vm_get_service_map failed", "account_id", vmServiceMapRequest.AccountID,
				"window_seconds", vmServiceMapRequest.WindowSeconds, "duration", time.Since(started), "error", err)
		} else {
			slog.Info("vm_get_service_map built", "account_id", vmServiceMapRequest.AccountID,
				"window_seconds", vmServiceMapRequest.WindowSeconds, "duration", time.Since(started),
				"nodes", len(resp.Applications))
		}
		if handleError(c, err, 500) {
			return
		}

		c.JSON(200, map[string]any{"data": resp})
		return
	case "traces_service_map", "traces_get_service_map":
		var traceServiceMapRequest application.TraceServiceMapRequest

		err := common.UnmarshalMapToStruct(request, &traceServiceMapRequest)
		if handleError(c, err, 400) {
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if handleError(c, err, 500) {
			return
		}

		resp, err := application.GetTraceServiceMap(ctx, traceServiceMapRequest)
		if handleError(c, err, 500) {
			return
		}

		c.JSON(200, map[string]any{"data": resp})
		return
	}
}

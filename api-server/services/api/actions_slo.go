package api

import (
	"fmt"
	"log/slog"
	"nudgebee/services/audit"
	"nudgebee/services/common"
	"nudgebee/services/forecast"
	"nudgebee/services/slo"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

func handleSloAction(actionPayload *ActionRequest, c *gin.Context, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	sloRequest := actionPayload.Input
	switch actionPayload.Action.Name {
	case "slo_config_list":
		var sloConfigListRequest slo.SLOListRequest
		if sloRequest["request"] != nil {
			sloRequest = sloRequest["request"].(map[string]interface{})
		}
		err := common.UnmarshalMapToStruct(sloRequest, &sloConfigListRequest)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}
		resp, err := slo.GetSLOConfig(ctx, sloConfigListRequest)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}
		c.JSON(200, map[string]any{"data": resp})
		return
	case "slo_config_create":
		var sloConfigRequest slo.SLORequest
		if sloRequest["request"] != nil {
			sloRequest = sloRequest["request"].(map[string]interface{})
		}
		err := common.UnmarshalMapToStruct(sloRequest, &sloConfigRequest)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}

		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}
		auditEvent := audit.Audit{
			UserId:         ctx.GetSecurityContext().GetUserId(),
			TenantId:       ctx.GetSecurityContext().GetTenantId(),
			AccountId:      sloConfigRequest.AccountId,
			EventTime:      time.Now().UTC(),
			EventCategory:  audit.EventCategoryRecommendation,
			EventTarget:    sloAuditTarget(sloConfigRequest.WorkloadName, sloConfigRequest.Namespace, sloRequestNames(sloConfigRequest)...),
			EventType:      audit.EventTypeSLOCreate,
			EventState:     sloConfigRequest,
			EventPrevState: nil,
			EventActor:     audit.EventActorUiService,
			EventAction:    audit.EventActionCreate,
			EventStatus:    audit.EventStatusSuccess,
			EventAttr:      map[string]any{},
		}
		defer func() {
			err := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{auditEvent}})
			if err != nil {
				ctx.GetLogger().Error("failed to create audit event", "error", err)
			}
		}()
		resp, err := slo.CreateOrUpdateSLOConfig(ctx, sloConfigRequest)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}
		c.JSON(200, map[string]any{"data": resp})
		return
	case "slo_config_update":
		var sloConfigRequest slo.SLORequest
		if sloRequest["request"] != nil {
			sloRequest = sloRequest["request"].(map[string]interface{})
		}
		err := common.UnmarshalMapToStruct(sloRequest, &sloConfigRequest)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}

		auditEvent := audit.Audit{
			UserId:         ctx.GetSecurityContext().GetUserId(),
			TenantId:       ctx.GetSecurityContext().GetTenantId(),
			AccountId:      sloConfigRequest.AccountId,
			EventTime:      time.Now().UTC(),
			EventCategory:  audit.EventCategoryRecommendation,
			EventTarget:    sloAuditTarget(sloConfigRequest.WorkloadName, sloConfigRequest.Namespace, sloRequestNames(sloConfigRequest)...),
			EventType:      audit.EventTypeSLOUpdate,
			EventState:     sloConfigRequest,
			EventPrevState: nil,
			EventActor:     audit.EventActorUiService,
			EventAction:    audit.EventActionUpdate,
			EventStatus:    audit.EventStatusSuccess,
			EventAttr:      map[string]any{},
		}
		defer func() {
			err := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{auditEvent}})
			if err != nil {
				ctx.GetLogger().Error("failed to update audit event", "error", err)
			}
		}()

		resp, err := slo.CreateOrUpdateSLOConfig(ctx, sloConfigRequest)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}
		c.JSON(200, map[string]any{"data": resp})
		return
	case "forecast_generate":
		handleForecastGenerate(actionPayload, c, tracer, meter, logger)
		return
	case "slo_config_delete":
		var sloDeleteRequest slo.SLODeleteRequest
		if sloRequest["request"] != nil {
			sloRequest = sloRequest["request"].(map[string]interface{})
		}
		err := common.UnmarshalMapToStruct(sloRequest, &sloDeleteRequest)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}
		ctx, err := buildContextFromPayload(c, actionPayload, tracer, meter, logger)
		if err != nil {
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}

		auditEvent := audit.Audit{
			UserId:         ctx.GetSecurityContext().GetUserId(),
			TenantId:       ctx.GetSecurityContext().GetTenantId(),
			AccountId:      sloDeleteRequest.AccountId,
			EventTime:      time.Now().UTC(),
			EventCategory:  audit.EventCategoryRecommendation,
			EventTarget:    sloAuditTarget(sloDeleteRequest.WorkloadName, sloDeleteRequest.Namespace, sloDeleteRequest.Name),
			EventType:      audit.EventTypeSLODelete,
			EventState:     nil,
			EventPrevState: sloDeleteRequest,
			EventActor:     audit.EventActorUiService,
			EventAction:    audit.EventActionDelete,
			EventStatus:    audit.EventStatusSuccess,
			EventAttr:      map[string]any{},
		}
		defer func() {
			err := audit.CreateAudit(ctx, &audit.AuditRequest{Audits: []audit.Audit{auditEvent}})
			if err != nil {
				ctx.GetLogger().Error("failed to create audit event", "error", err)
			}
		}()

		resp, err := slo.DeleteSLOConfig(ctx, sloDeleteRequest)
		if err != nil {
			auditEvent.EventStatus = audit.EventStatusFailure
			c.JSON(400, common.ErrorActionBadRequest(err.Error()))
			return
		}
		c.JSON(200, map[string]any{"data": resp})
		return
	}
}

// sloAuditTarget names what an SLO change was made on: "<workload>/<namespace>", or
// "pvc/<namespace>/<claim>" for a PVC-scoped SLO, which stores its claim as the
// workload name.
func sloAuditTarget(name, namespace string, sloNames ...string) string {
	for _, n := range sloNames {
		if forecast.IsPVCScoped(strings.ToLower(n)) {
			return fmt.Sprintf("pvc/%s/%s", namespace, name)
		}
	}
	return fmt.Sprintf("%s/%s", name, namespace)
}

func sloRequestNames(r slo.SLORequest) []string {
	names := make([]string, 0, len(r.Config))
	for _, c := range r.Config {
		names = append(names, c.Name)
	}
	return names
}

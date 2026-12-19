package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"nudgebee/services/common"
	"nudgebee/services/license"
	"nudgebee/services/query"
	"nudgebee/services/security"

	"github.com/gin-gonic/gin"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

type ActionRequestAction struct {
	Name string `json:"name"`
	// Permission is the action's classified "<module>:<Class>" grant key, set by
	// the app gateway (rpcGateway forwardAction). Empty for unclassified actions
	// and for callers other than the gateway; those are checked against the
	// gateway's classification by name (security.ActionKey).
	Permission string `json:"permission"`
}

type ActionRequestQuery struct {
	Query query.QueryRequest `json:"query"`
}

type ActionRequest struct {
	Action           ActionRequestAction `json:"action"`
	Input            map[string]any      `json:"input"`
	RequestQuery     string              `json:"request_query"`
	SessionVariables map[string]any      `json:"session_variables"`
}

// sessionString reads a string-valued session_variable by key.
func sessionString(sv map[string]any, key string) string {
	if v, ok := sv[key].(string); ok {
		return v
	}
	return ""
}

// sessionAllowedRoles extracts the allowed-roles JSON array from
// session_variables.
func sessionAllowedRoles(sv map[string]any) []string {
	arr, ok := sv["allowed_roles"].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(arr))
	for _, r := range arr {
		if s, ok := r.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func buildContextFromPayload(c *gin.Context, h *ActionRequest, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) (*security.RequestContext, error) {
	var ctx context.Context
	if c != nil && c.Request != nil && c.Request.Context() != nil {
		ctx = c.Request.Context()
	} else {
		ctx = context.Background()
	}

	// no need to handle role as its calculated by security context
	tenantId := ""
	userId := ""
	if c != nil && c.Request != nil {
		tenantId = c.Request.Header.Get("x-tenant-id")
		userId = c.Request.Header.Get("x-user-id")
	}

	if tenantId == "" {
		tenantId = sessionString(h.SessionVariables, "tenant_id")
	}
	if userId == "" {
		userId = sessionString(h.SessionVariables, "user_id")
	}

	role := sessionString(h.SessionVariables, "role")

	var securityContext *security.SecurityContext
	var err error
	if role == "admin" && tenantId == "" && userId == "" {
		securityContext = security.NewSecurityContextForSuperAdmin()
	} else if tenantId != "" && userId == "" {
		securityContext = security.NewSecurityContextForTenantAdmin(tenantId)
	} else {
		securityContext, err = security.NewSecurityContext(tenantId, userId)
		if err != nil {
			logger.Error("error creating security context", "error", err)
			return nil, err
		}
	}
	// The tenant-admin constructor returns nil when it cannot load the tenant's
	// accounts. Refuse here, once, rather than let a handler run with no identity.
	if securityContext == nil {
		logger.Error("security context unavailable", "tenant_id", tenantId)
		return nil, errors.New("security context unavailable")
	}

	// Extract super-admin roles from allowed-roles. Full and readonly are
	// extracted distinctly so destructive gates can require exact super_admin
	// (via IsSuperAdmin) while read-only paths accept either flavor (via
	// HasTenantAccess / HasAccountAccess with Read).
	for _, role := range sessionAllowedRoles(h.SessionVariables) {
		switch role {
		case security.AUTH_SUPER_ADMIN_FULL_ROLE:
			securityContext.AddRole(security.AUTH_SUPER_ADMIN_FULL_ROLE)
		case security.AUTH_SUPER_ADMIN_READONLY_ROLE:
			securityContext.AddRole(security.AUTH_SUPER_ADMIN_READONLY_ROLE)
		}
	}

	// trace_id/span_id are stamped by NewRequestContext from ctx.
	childLogger := logger.With("tenant_id", tenantId, "user_id", userId)
	rc := security.NewRequestContext(ctx, securityContext, childLogger, tracer, meter)
	rc.SetActionPermission(security.ActionKey(h.Action.Name, h.Action.Permission))
	return rc, nil
}

func handleApis(r *gin.Engine, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) {
	groupV2 := r.Group("/rpc")

	groupV2.POST("/ml", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "ml")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "ml", "invalid_json")
			RespondError(c, err)
			return
		}
		handleMlAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/query", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "query")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "query", "invalid_json")
			c.JSON(400, common.ErrorActionBadRequest("invalid json - "+err.Error()))
			return
		}

		handleQueryAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/promql/parser", func(ctx *gin.Context) {
		common.MetricsApiRequestsTotal(ctx.Request.Context(), "promql_parser")
		var actionPayload ActionRequest
		err := ctx.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(ctx.Request.Context(), "promql_parser", "invalid_json")
			ctx.JSON(400, common.ErrorActionBadRequest("invalid json - "+err.Error()))
			return
		}
		handlePromQL(&actionPayload, ctx, tracer, meter, logger)
	})

	groupV2.POST("/recommendation", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "recommendation")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "recommendation", "invalid_json")
			RespondError(c, err)
			return
		}

		handleRecommendationAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/account", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "account")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "account", "invalid_json")
			RespondError(c, err)
			return
		}

		handleAccountAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/tenant", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "tenant")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "tenant", "invalid_json")
			RespondError(c, err)
			return
		}

		handleTenantAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/user", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "user")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "user", "invalid_json")
			RespondError(c, err)
			return
		}

		handleUserAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/ownership", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "ownership")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "ownership", "invalid_json")
			RespondError(c, err)
			return
		}

		handleOwnershipAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/nb", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "nb")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "nb", "invalid_json")
			RespondError(c, err)
			return
		}
		handleNbAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/diagnostics", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "diagnostics")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "diagnostics", "invalid_json")
			RespondError(c, err)
			return
		}
		handleDiagnosticsAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/cloud", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "cloud")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "cloud", "invalid_json")
			c.JSON(400, []common.Error{
				{
					Message: err.Error(),
				},
			})
			return
		}
		handleCloudAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/eventrule", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "eventrule")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "eventrule", "invalid_json")
			RespondError(c, err)
			return
		}
		handleEventRuleAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/slo", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "slo")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "slo", "invalid_json")
			RespondError(c, err)
			return
		}
		handleSloAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/event", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "event")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "event", "invalid_json")
			RespondError(c, err)
			return
		}
		handleEventAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/dashboard", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "dashboard")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "dashboard", "invalid_json")
			RespondError(c, err)
			return
		}
		handleDashboardAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/pr-raise", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "pr_raise")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			RespondError(c, err)
			return
		}
		handlePRRaiseAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/application", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "application")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			RespondError(c, err)
			return
		}
		handleApplicationEvent(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/ai", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "ai")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			RespondError(c, err)
			return
		}
		handleAiFeedbackAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/insights", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "insights")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			RespondError(c, err)
			return
		}
		handleInsights(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/reports", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "reports")
		var actionPayload ActionRequest
		if err := c.ShouldBindJSON(&actionPayload); err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "reports", "invalid_json")
			RespondError(c, err)
			return
		}
		handleReportsAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/product_updates", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "product_updates")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "product_updates", "invalid_json")
			RespondError(c, err)
			return
		}
		handleProductUpdates(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/integration", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "integration")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			RespondError(c, err)
			return
		}
		handleIntegrationAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/anomaly", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "anomaly")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			RespondError(c, err)
			return
		}
		handleAnomaly(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/license", func(c *gin.Context) {
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			RespondError(c, err)
			return
		}

		license.CheckLimits(c, tracer, meter, logger)
	})

	groupV2.POST("/logs", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "logs")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			RespondError(c, err)
			return
		}
		handleLogsAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/metrics", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "metrics")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			RespondError(c, err)
			return
		}
		handleMetricsAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/cluster-health", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "nb")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "nb", "invalid_json")
			RespondError(c, err)
			return
		}
		handleClusterHealthAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/k8s-upgrade", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "nb")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "nb", "invalid_json")
			RespondError(c, err)
			return
		}
		handleUpgradePlanAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/provider", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "provider")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "nb", "invalid_json")
			RespondError(c, err)
			return
		}
		handleAccountProviderAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/traces", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "traces")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "nb", "invalid_json")
			RespondError(c, err)
			return
		}
		handleTracesAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/user-history", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "user-history")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "nb", "invalid_json")
			RespondError(c, err)
			return
		}
		handleAccountUserHistoryAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/knowledge-graph", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "knowledge_graph")

		// Read raw body to allow parsing as either request type
		bodyBytes, err := io.ReadAll(c.Request.Body)
		if err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "read_body_error")
			RespondError(c, err)
			return
		}

		var actionPayload ActionRequest
		if err := json.Unmarshal(bodyBytes, &actionPayload); err != nil {
			common.MetricsApiRequestsFailedTotal(c.Request.Context(), "knowledge_graph", "invalid_json")
			RespondError(c, err)
			return
		}

		// If action name is blank, try parsing as CronRequest
		if actionPayload.Action.Name == "" {
			var cronPayload CronRequest
			if err := json.Unmarshal(bodyBytes, &cronPayload); err == nil && cronPayload.Name != "" {
				actionPayload.Action.Name = cronPayload.Name
				actionPayload.Input = cronPayload.Payload
			}
		}

		handleKnowledgeGraphAction(&actionPayload, c, tracer, meter, logger)
	})

	groupV2.POST("/logs-group", func(c *gin.Context) {
		common.MetricsApiRequestsTotal(c.Request.Context(), "logs-group")
		var actionPayload ActionRequest
		err := c.ShouldBindJSON(&actionPayload)
		if err != nil {
			RespondError(c, err)
			return
		}
		handleLogsAction(&actionPayload, c, tracer, meter, logger)
	})
}

// respondIfInternal answers a server-side failure (common.IsInternal) with a 500
// and a generic message, logging the cause under the request's trace id. It
// writes nothing and returns false for any other error, so the caller keeps its
// own answer for the caller's mistakes. A request the client already abandoned
// is never internal: Postgres reports its cancelled statement as a bare 57014.
func respondIfInternal(c *gin.Context, err error, message string) bool {
	ctx := context.Background()
	if c.Request != nil {
		ctx = c.Request.Context()
	}
	if errors.Is(ctx.Err(), context.Canceled) || !common.IsInternal(err) {
		return false
	}
	slog.ErrorContext(ctx, message, "error", err)
	c.JSON(500, common.ErrorActionInternal(message))
	return true
}

// RespondError answers a failed call: an internal cause (database, network,
// timeout) gets a 500 with the cause logged, keeping a typed error's own
// message and hiding anything else; other errors keep the 400 with the error
// text, as before.
func RespondError(c *gin.Context, err error) {
	message := "internal server error"
	var typed common.Error
	if errors.As(err, &typed) && typed.Message != "" {
		message = typed.Message
	}
	if respondIfInternal(c, err, message) {
		return
	}
	c.JSON(400, common.ErrorActionBadRequest(err.Error()))
}

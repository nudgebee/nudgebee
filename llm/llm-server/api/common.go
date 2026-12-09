package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"nudgebee/llm/common"
	"nudgebee/llm/security"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

const errorBindingMessage = "api: error binding request"
const errorAuditMessage = "api: error creating audit"
const errorUserAccessMessage = "api: user does not have access"

type ApiResponse struct {
	Data   any                `json:"data,omitempty"`
	Errors []ApiResponseError `json:"errors,omitempty"`
}

type ApiResponseError struct {
	Message string `json:"message"`
}

func BuildApiResponse(data any, errors []error) ApiResponse {
	apiErrors := make([]ApiResponseError, 0)
	for _, err := range errors {
		apiErrors = append(apiErrors, ApiResponseError{
			Message: err.Error(),
		})
	}

	return ApiResponse{
		Data:   data,
		Errors: apiErrors,
	}
}

func buildContextFromRequestPayload(ctx context.Context, c *gin.Context, request map[string]string, tracer trace.Tracer, meter metric.Meter, logger *slog.Logger) (*security.RequestContext, error) {
	if c == nil || c.Request == nil {
		return nil, errors.New("api: unable to identify user or tenant")
	}

	span := trace.SpanFromContext(ctx)
	var err error

	tenantId := c.Request.Header.Get("x-tenant-id")
	userId := c.Request.Header.Get("x-user-id")

	if tenantId == "" && request["tenant_id"] != "" {
		tenantId = request["tenant_id"]
	}

	if userId == "" && request["user_id"] != "" {
		userId = request["user_id"]
	}

	if tenantId == "" && request["account_id"] != "" {
		tenantId1, err := security.GetTenantIdFromAccountId(request["account_id"])
		tenantId = tenantId1
		if err != nil || tenantId == "" {
			logger.Error("error getting tenant id", "error", err)
			return nil, err
		}
	}

	if tenantId == "" {
		return nil, errors.New("api: unable to identify tenant")
	}

	var securityContext *security.SecurityContext
	if userId == "" || userId == uuid.Nil.String() {
		userId = security.GetSystemUserId()
		securityContext = security.NewSecurityContextForTenantAccountAdmin(tenantId, userId, []string{})
	} else {
		securityContext, err = security.NewSecurityContext(tenantId, userId)
		if err != nil {
			return nil, err
		}

	}

	childLogger := logger.With("trace_id", span.SpanContext().TraceID().String())
	return security.NewRequestContext(ctx, securityContext, childLogger, tracer, meter), nil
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

func BuildContextFromPayload(ctx context.Context, c *gin.Context, h *ActionRequest, tracer trace.Tracer, meter metric.Meter, logger *slog.Logger) (*security.RequestContext, error) {
	// no need to handle role as its calculated by security context
	tenantId := ""
	userId := ""
	actionRequestPayload := h.Input
	if actionRequestPayload["request"] != nil {
		actionRequestPayload = actionRequestPayload["request"].(map[string]any)
	}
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

	if tenantId == "" && actionRequestPayload["tenant_id"] != nil {
		tenantId = actionRequestPayload["tenant_id"].(string)
	}

	if userId == "" && actionRequestPayload["user_id"] != nil {
		userId = actionRequestPayload["user_id"].(string)
	}

	role := sessionString(h.SessionVariables, "role")

	var securityContext *security.SecurityContext
	var err error
	if role == "admin" && tenantId == "" && userId == "" {
		securityContext = security.NewSecurityContextForSuperAdmin()
	} else if tenantId == "" {
		return nil, errors.New("api: unable to identify tenant")
	} else if userId == "" || userId == uuid.Nil.String() {
		securityContext = security.NewSecurityContextForTenantAccountAdmin(tenantId, uuid.Nil.String(), []string{})
	} else {
		securityContext, err = security.NewSecurityContext(tenantId, userId)
		if err != nil {
			logger.Error("error creating security context", "error", err)
			return nil, err
		}
	}

	// Extract super-admin roles from allowed-roles. Full and readonly are
	// extracted distinctly so destructive paths can require exact super_admin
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

	span := trace.SpanFromContext(ctx)
	childLogger := logger.With("tenant_id", tenantId, "user_id", userId, "trace_id", span.SpanContext().TraceID().String())
	return security.NewRequestContext(ctx, securityContext, childLogger, tracer, meter), nil
}

// attributionUserId returns the user id to persist against a request's
// conversation, messages and audit rows. A super admin visiting a tenant they
// hold no grant in is recorded as the system user, which stores NULL and keeps
// the operator out of that customer's conversation list; one who also holds a
// role there is a member acting as themselves and keeps their own id.
func attributionUserId(sc *security.SecurityContext, requestUserId string) string {
	if sc == nil {
		return requestUserId
	}
	// A context built without a user id carries a hard-coded tenant_admin, so
	// HasExplicitTenantRole cannot vouch for it and there is nobody to credit.
	identified := sc.GetUserId() != "" && sc.GetUserId() != security.GetSystemUserId()
	tenantMember := identified && sc.HasExplicitTenantRole()
	if sc.IsSuperAdmin() && !tenantMember {
		return security.GetSystemUserId()
	}
	return requestUserId
}

// asSystemUserForVisitingSuperAdmin returns a tenant-admin context for the system
// user when attributionUserId credits the request to the system user, and ctx
// unchanged otherwise. The analysis then runs as the platform's own automatic
// analyses do: api-server would refuse the operator's own id in a tenant they
// are not a member of, failing every metrics, logs and traces lookup with 403.
func asSystemUserForVisitingSuperAdmin(ctx *security.RequestContext) (*security.RequestContext, error) {
	sc := ctx.GetSecurityContext()
	if sc == nil {
		return nil, errors.New("asSystemUserForVisitingSuperAdmin: security context is nil")
	}
	if attributionUserId(sc, sc.GetUserId()) != security.GetSystemUserId() || sc.GetUserId() == security.GetSystemUserId() {
		return ctx, nil
	}
	systemSc := security.NewSecurityContextForTenantAccountAdmin(sc.GetTenantId(), security.GetSystemUserId(), nil)
	if systemSc == nil {
		return nil, fmt.Errorf("asSystemUserForVisitingSuperAdmin: unable to build system user context for tenant %s", sc.GetTenantId())
	}
	return security.NewRequestContext(ctx.GetContext(), systemSc, ctx.GetLogger(), ctx.GetTracer(), ctx.GetMeter()), nil
}

// queuedMessageSecurityContext rebuilds the context a queued message runs with.
// A message stored without a user was sent as the system user (attributionUserId),
// so it runs as the system user's tenant admin, as its foreground turn did; a
// lookup for the empty id would return no roles and refuse the run.
func queuedMessageSecurityContext(tenantId string, userId uuid.UUID) (*security.SecurityContext, error) {
	if userId != uuid.Nil {
		return security.NewSecurityContext(tenantId, userId.String())
	}
	sc := security.NewSecurityContextForTenantAccountAdmin(tenantId, security.GetSystemUserId(), nil)
	if sc == nil {
		return nil, fmt.Errorf("queuedMessageSecurityContext: unable to build system user context for tenant %s", tenantId)
	}
	return sc, nil
}

// serviceErrorStatus is the HTTP status for an error from a service call: the
// code the service set on a common.Error (e.g. 400 from common.ErrorBadRequest),
// 500 otherwise.
func serviceErrorStatus(err error) int {
	var e common.Error
	if errors.As(err, &e) && e.Code >= 400 && e.Code < 600 {
		return e.Code
	}
	return 500
}

// toApiError is the error to send for err: the service's own common.Error when
// err wraps one (a refusal, without the wrapping context), else err's text.
func toApiError(err error) common.Error {
	var e common.Error
	if errors.As(err, &e) {
		return e
	}
	return common.Error{Message: err.Error()}
}

// respondError answers a server-side failure (common.IsInternal) with a 500 and
// a generic message, logging the cause under the request's trace id. Any other
// error keeps the 400 with its own message, as before. A request the client
// already abandoned is never internal: Postgres reports its cancelled statement
// as a bare 57014.
func respondError(c *gin.Context, err error, message string) {
	ctx := context.Background()
	if c.Request != nil {
		ctx = c.Request.Context()
	}
	if errors.Is(ctx.Err(), context.Canceled) || !common.IsInternal(err) {
		c.JSON(400, BuildApiResponse(nil, []error{err}))
		return
	}
	common.TraceLogger(ctx).Error(message, "error", err)
	c.JSON(500, BuildApiResponse(nil, []error{common.Error{Message: message}}))
}

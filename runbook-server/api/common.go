package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"nudgebee/runbook/common"
	"nudgebee/runbook/services/security"
	"reflect"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/go-playground/validator/v10"
	"github.com/google/uuid"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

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

type ApiResponse struct {
	Data   any                `json:"data,omitempty"`
	Errors []ApiResponseError `json:"errors,omitempty"`
}

type ApiResponseError struct {
	Message string `json:"message"`
	// Code is the error's machine-readable reason, when it has one.
	Code string `json:"code,omitempty"`
}

func buildApiResponse(data any, errors []error) ApiResponse {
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

// formatValidationError converts go-playground/validator errors into human-readable messages.
func formatValidationError(err error) string {
	var ve validator.ValidationErrors
	if !errors.As(err, &ve) {
		return err.Error()
	}

	messages := make([]string, 0, len(ve))
	for _, fe := range ve {
		field := fe.Field()
		switch fe.Tag() {
		case "required":
			messages = append(messages, fmt.Sprintf("%s is required", field))
		case "workflowname":
			messages = append(messages, fmt.Sprintf("%s must be 3-50 characters long, start and end with alphanumeric, and contain only letters, numbers, spaces, hyphens, or underscores", field))
		case "taskid":
			messages = append(messages, fmt.Sprintf("%s must be 3-64 characters of letters, numbers, hyphens, or underscores", field))
		case "workflowversion":
			messages = append(messages, fmt.Sprintf("%s must be 'v1'", field))
		case "workflowtrigger":
			messages = append(messages, fmt.Sprintf("%s has an invalid trigger type", field))
		case "cron_missing":
			messages = append(messages, "schedule trigger is missing a cron expression")
		case "cron_invalid":
			messages = append(messages, "schedule trigger cron expression must be a non-empty string")
		case "cron_syntax_invalid":
			messages = append(messages, "schedule trigger cron expression is not valid (expected 5 fields: minute hour day-of-month month day-of-week)")
		case "overlap_policy_invalid_type", "overlap_policy_invalid_value":
			messages = append(messages, "schedule trigger overlap policy must be one of: Skip, BufferOne, BufferAll, CancelOther, TerminateOther, AllowAll")
		case "catchup_window_invalid_type", "catchup_window_invalid_duration":
			messages = append(messages, "schedule trigger catchup window must be a Go duration (e.g. 60s, 5m, 1h)")
		case "integration_name_missing":
			messages = append(messages, "webhook trigger requires params.integration_name")
		case "integration_name_invalid":
			messages = append(messages, "webhook trigger params.integration_name must be a non-empty string")
		case "unsupported_webhook_param", "filter_invalid_type", "filter_invalid_syntax",
			"unsupported_event_param", "on_invalid_type", "on_invalid_phase",
			"event_type_invalid_type", "event_type_invalid_item",
			"event_trigger_needs_filter", "optimization_trigger_needs_params":
			// These tags are reported by Trigger.Validate with a ready-written human
			// message in ReportError's `param` argument. Surface it instead of letting
			// the default branch print the raw tag. Deliberately not a blanket
			// `default: fe.Param()` — built-in tags (min/max/len) put a bare number
			// there, which would read worse than the tag name.
			//
			// Every tag listed above passes a non-empty message today. Fall back on the
			// tag anyway so that adding one here without a message degrades to the old
			// cryptic string rather than to an empty error the caller cannot read.
			if param := fe.Param(); param != "" {
				messages = append(messages, param)
			} else {
				messages = append(messages, fmt.Sprintf("%s failed validation: %s", field, fe.Tag()))
			}
		case "min":
			// e.g. `tasks` / `triggers` are `min=1` slices — "min" alone reads as
			// a truncated/cryptic tag, so spell out the constraint by field kind.
			switch fe.Kind() {
			case reflect.Slice, reflect.Array, reflect.Map:
				unit := "items"
				if fe.Param() == "1" {
					unit = "item"
				}
				messages = append(messages, fmt.Sprintf("%s must contain at least %s %s", field, fe.Param(), unit))
			case reflect.String:
				messages = append(messages, fmt.Sprintf("%s must be at least %s characters long", field, fe.Param()))
			default:
				messages = append(messages, fmt.Sprintf("%s must be at least %s", field, fe.Param()))
			}
		default:
			messages = append(messages, fmt.Sprintf("%s failed validation: %s", field, fe.Tag()))
		}
	}
	return strings.Join(messages, "; ")
}

// handleServiceError writes the appropriate HTTP error response for RPC
// action handlers. Returns true if an error was handled, false if err is nil.
// A server-side failure (common.IsInternal) answers 500 with the generic
// message only — callers log the cause, found by the request's trace id. A
// typed common.Error keeps its own code and message; anything else answers 400
// with the generic message and the error's own text.
func handleServiceError(c *gin.Context, err error, genericMessage string) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.Canceled) {
		c.JSON(http.StatusBadRequest, common.ErrorActionBadRequest(fmt.Sprintf("%s: request canceled", genericMessage)))
		return true
	}
	var commonErr common.Error
	if errors.As(err, &commonErr) {
		statusCode := commonErr.Code
		if statusCode == 0 {
			statusCode = http.StatusBadRequest
		}
		c.JSON(statusCode, common.ErrorActionBadRequest(commonErr.Message))
		return true
	}
	// A request the client already abandoned is never internal: Postgres
	// reports its cancelled statement as a bare 57014.
	if (c.Request == nil || !errors.Is(c.Request.Context().Err(), context.Canceled)) && common.IsInternal(err) {
		c.JSON(http.StatusInternalServerError, common.ErrorActionInternal(genericMessage))
		return true
	}
	c.JSON(http.StatusBadRequest, common.ErrorActionInternal(fmt.Sprintf("%s: %s", genericMessage, err.Error())))
	return true
}

// ctxAllowSystemCaller marks a request (set by the webhook handlers) that may
// proceed without a user.
const ctxAllowSystemCaller = "runbook_allow_system_caller"

func buildContextFromRequestPayload(ctx context.Context, c *gin.Context, request map[string]string, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) (*security.RequestContext, error) {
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
		// No user means no one to act as. Only the webhook routes, which carry
		// their own credential and start runs that act as the workflow's owner,
		// may proceed with the system user.
		if !c.GetBool(ctxAllowSystemCaller) {
			return nil, errors.New("api: request has no user")
		}
		userId = security.GetSystemUserId()
		securityContext = security.NewSecurityContextForTenantAccountAdmin(tenantId, userId, []string{})
	} else {
		securityContext, err = security.NewSecurityContext(tenantId, userId)
		if err != nil {
			return nil, err
		}

	}

	childLogger := logger.With("trace_id", span.SpanContext().TraceID().String())
	rc := security.NewRequestContext(ctx, securityContext, childLogger, tracer, meter)
	rc.SetAITriggered(isAITriggeredRequest(c))
	rc.SetBeeRunID(beeRunIDFromRequest(c))
	rc.SetBeeConversationID(headerValue(c, HeaderBeeConversationID))
	return rc, nil
}

// HeaderTriggerSource identifies what originated a request. llm-server sets it
// to TriggerSourceAI on every call it makes on the AI assistant's behalf.
//
// This is a trusted-network header, exactly like x-tenant-id / x-user-id: it
// cannot be used to gain privileges, only to lose them. Claiming "ai" subjects
// the request to the AI-invocation gate's extra restrictions; omitting it just
// leaves the caller with the permissions its identity already carries.
const (
	HeaderTriggerSource = "X-Trigger-Source"
	TriggerSourceAI     = "ai"
)

// HeaderBeeRunID names the bee run an AI-originated request belongs to.
// llm-server sets it when a bee's agent runs one of the bee's automations.
const HeaderBeeRunID = "X-Bee-Run-ID"

// HeaderBeeConversationID names the llm-server conversation a bee's call comes
// from; it must match the conversation the bee run recorded.
const HeaderBeeConversationID = "X-Bee-Conversation-ID"

func headerValue(c *gin.Context, name string) string {
	if c == nil || c.Request == nil {
		return ""
	}
	return strings.TrimSpace(c.Request.Header.Get(name))
}

func beeRunIDFromRequest(c *gin.Context) string {
	if c == nil || c.Request == nil {
		return ""
	}
	return strings.TrimSpace(c.Request.Header.Get(HeaderBeeRunID))
}

func isAITriggeredRequest(c *gin.Context) bool {
	if c == nil || c.Request == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(c.Request.Header.Get(HeaderTriggerSource)), TriggerSourceAI)
}

type ActionRequestAction struct {
	Name string `json:"name"`
	// Permission is the action's "<module>:<Class>" grant key as the app gateway
	// classified it; empty from callers that skip the gateway.
	Permission string `json:"permission"`
}

type ActionRequest struct {
	Action           ActionRequestAction `json:"action"`
	Input            map[string]any      `json:"input"`
	RequestQuery     string              `json:"request"`
	SessionVariables map[string]any      `json:"session_variables"`
}

// SecurityContextBuilder defines an interface for building security contexts.
type SecurityContextBuilder interface {
	BuildContextFromRequestPayload(ctx context.Context, c *gin.Context, request map[string]string, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) (*security.RequestContext, error)
	BuildContextFromPayload(ctx context.Context, c *gin.Context, h *ActionRequest, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) (*security.RequestContext, error)
}

// DefaultSecurityContextBuilder is the default implementation of SecurityContextBuilder.
type DefaultSecurityContextBuilder struct{}

// BuildContextFromRequestPayload implements SecurityContextBuilder.
func (d *DefaultSecurityContextBuilder) BuildContextFromRequestPayload(ctx context.Context, c *gin.Context, request map[string]string, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) (*security.RequestContext, error) {
	return buildContextFromRequestPayload(ctx, c, request, tracer, meter, logger)
}

// BuildContextFromPayload implements SecurityContextBuilder.
func (d *DefaultSecurityContextBuilder) BuildContextFromPayload(ctx context.Context, c *gin.Context, h *ActionRequest, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) (*security.RequestContext, error) {
	return buildContextFromPayload(ctx, c, h, tracer, meter, logger)
}

// getActionRequestDetails builds the context for an /autopilot action request
// and admits the caller to the request's account with the access the operation
// needs: a built-in role granting it, or a custom grant for the action's key
// (SecurityContext.CanAccessAccount). A Read-classified key never admits a write.
func (s *Server) getActionRequestDetails(c *gin.Context, access security.SecurityAccessType) (*security.RequestContext, map[string]any, string, bool) {
	var actionReq ActionRequest
	if err := c.ShouldBindJSON(&actionReq); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid request format: " + err.Error()})
		return nil, nil, "", false
	}

	sc, err := s.securityContextBuilder.BuildContextFromPayload(c.Request.Context(), c, &actionReq, s.tracer, s.meter, s.logger)
	if err != nil || sc == nil {
		c.JSON(http.StatusUnauthorized, common.ErrorActionBadRequest(err.Error()))
		return nil, nil, "", false
	}

	args := actionReq.Input
	if input, ok := actionReq.Input["input"].(map[string]any); ok {
		args = input
	} else if arg, ok := actionReq.Input["arg1"].(map[string]any); ok {
		args = arg
	}

	accountID, _ := args["account_id"].(string)
	if accountID == "" {
		accountID = sessionString(actionReq.SessionVariables, "user_account_id")
	}

	if accountID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "account_id missing in API"})
		return nil, nil, "", false
	}

	if !sc.GetSecurityContext().CanAccessAccount(accountID, access) {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return nil, nil, "", false
	}

	return sc, args, accountID, true
}

func buildContextFromPayload(ctx context.Context, c *gin.Context, h *ActionRequest, tracer *trace.Tracer, meter *metric.Meter, logger *slog.Logger) (*security.RequestContext, error) {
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

	// A caller's claimed role is never trusted, and a missing user is never
	// upgraded to admin: permissions always come from the user's own roles.
	var securityContext *security.SecurityContext
	var err error
	if tenantId == "" {
		return nil, errors.New("api: unable to identify tenant")
	} else if userId == "" || userId == uuid.Nil.String() {
		return nil, errors.New("api: request has no user")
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
	rc := security.NewRequestContext(ctx, securityContext, childLogger, tracer, meter)
	rc.SetActionPermission(security.ActionKey(h.Action.Name, h.Action.Permission))
	rc.SetAITriggered(isAITriggeredRequest(c))
	rc.SetBeeRunID(beeRunIDFromRequest(c))
	rc.SetBeeConversationID(headerValue(c, HeaderBeeConversationID))
	return rc, nil
}

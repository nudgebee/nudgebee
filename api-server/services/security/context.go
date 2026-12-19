package security

import (
	"context"
	"log/slog"
	"sync"

	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/trace"
)

type RequestContext struct {
	securityContext *SecurityContext
	logger          *slog.Logger
	tracer          *trace.Tracer
	meter           *metric.Meter
	context         context.Context
}

// SetActionPermission records the current action's grant key on the caller's
// SecurityContext, where the access checks read it.
func (rc *RequestContext) SetActionPermission(permission string) {
	if rc != nil {
		rc.securityContext.SetActionPermission(permission)
	}
}

// GetSecurityContext is nil for a nil RequestContext, so a check made through it
// (GetSecurityContext().CanAccessAccount, …) fails closed.
func (rc *RequestContext) GetSecurityContext() *SecurityContext {
	if rc == nil {
		return nil
	}
	return rc.securityContext
}

// GetLogger never returns nil. The plain NewRequestContext constructor accepts
// whatever logger it is handed (including nil), and some background/test
// contexts pass one. Falling back to slog.Default() here keeps panic-recovery
// paths — which log via ctx.GetLogger() from inside a recover() block — from
// triggering a second, unrecovered nil-dereference panic that would crash the
// process. The nil-receiver guard covers a nil *RequestContext for the same
// reason.
func (rc *RequestContext) GetLogger() *slog.Logger {
	if rc == nil || rc.logger == nil {
		return slog.Default()
	}
	return rc.logger
}

func (rc *RequestContext) GetTracer() *trace.Tracer {
	return rc.tracer
}

func (rc *RequestContext) GetMeter() *metric.Meter {
	return rc.meter
}

func (rc *RequestContext) GetContext() context.Context {
	return rc.context
}

func (rc *RequestContext) GetTraceId() string {
	span := trace.SpanFromContext(rc.context)
	return span.SpanContext().TraceID().String()
}

type requestMemoKey struct{}

// RequestMemo is a store that lives as long as one request, for work two steps of
// the same request would otherwise repeat. It is nil on contexts that did not come
// from NewRequestContext, and callers then do the work each time.
func RequestMemo(ctx context.Context) *sync.Map {
	memo, _ := ctx.Value(requestMemoKey{}).(*sync.Map)
	return memo
}

func NewRequestContext(ctx context.Context, securityContext *SecurityContext, logger *slog.Logger, tracer *trace.Tracer, meter *metric.Meter) *RequestContext {
	if logger == nil {
		logger = slog.Default()
	}
	ctx = context.WithValue(ctx, requestMemoKey{}, &sync.Map{})
	// Stamp the active trace_id / span_id onto the logger so every line logged
	// through this context correlates with the rest of the platform in Loki.
	// Only when a real span is present — a background context leaves the logger
	// untouched rather than emitting an all-zero trace_id.
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		logger = logger.With("trace_id", sc.TraceID().String(), "span_id", sc.SpanID().String())
	}
	return &RequestContext{context: ctx, securityContext: securityContext, logger: logger, tracer: tracer, meter: meter}
}

func NewRequestContextForSuperAdmin(logger *slog.Logger, trace *trace.Tracer, meter *metric.Meter) *RequestContext {
	if logger == nil {
		logger = slog.Default()
	}
	return &RequestContext{context: context.Background(), securityContext: NewSecurityContextForSuperAdmin(), logger: logger, tracer: trace, meter: meter}
}

func NewRequestContextForTenantAdmin(tenantId string, logger *slog.Logger, trace *trace.Tracer, meter *metric.Meter) *RequestContext {
	if logger == nil {
		logger = slog.Default()
	}
	return &RequestContext{context: context.Background(), securityContext: NewSecurityContextForTenantAdmin(tenantId), logger: logger, tracer: trace, meter: meter}
}

func NewRequestContextForUserTenant(userId string, tenantId string, logger *slog.Logger, trace *trace.Tracer, meter *metric.Meter) *RequestContext {
	if logger == nil {
		logger = slog.Default()
	}
	return &RequestContext{context: context.Background(), securityContext: NewSecurityContextForTenantAdminWithUserId(tenantId, userId), logger: logger, tracer: trace, meter: meter}
}

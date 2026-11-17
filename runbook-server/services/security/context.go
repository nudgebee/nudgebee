package security

import (
	"context"
	"io"
	"log/slog"
	"nudgebee/runbook/common"
	"runtime"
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
	// aiTriggered marks a request that originated from the AI assistant rather
	// than directly from a human. Set from the X-Trigger-Source header at the
	// edge; consumed by the AI-invocation gate, which applies restrictions no
	// human-driven request is subject to.
	//
	// The zero value is false, so any context built without going through the
	// HTTP edge (background jobs, schedules, tests) is treated as
	// not-AI-originated — which is correct: those paths are not the AI.
	aiTriggered bool
	// beeRunID names the bee run a request says it belongs to (X-Bee-Run-ID).
	// A claim, not a credential: the bee gate checks it against bee_runs and
	// the caller's identity before a bee's automation runs. Only callers that
	// hold the service token can send it: the app gateway forwards a fixed
	// header set that does not include it.
	beeRunID string
	// beeConversationID names the llm-server conversation the call comes from
	// (X-Bee-Conversation-ID); the bee gate matches it with the run's.
	beeConversationID string
	// workflowID and workflowRunID name the automation run a request is made
	// for. Sent to cloud-collector, which records them with every credential
	// and command request (#43751).
	workflowID    string
	workflowRunID string
	// trigger says what started a request made outside an automation run, such
	// as TriggerTaskRunner. Sent to cloud-collector with the run ids.
	trigger string
}

// TriggerTaskRunner marks a task a person runs by hand outside any automation
// run: the "Run Task" tester and the MCP tool path.
const TriggerTaskRunner = "task_runner"

// WithWorkflowRun returns a copy of the context that names the automation run
// it is made for.
func (rc *RequestContext) WithWorkflowRun(workflowID, workflowRunID string) *RequestContext {
	if rc == nil {
		return nil
	}
	c := *rc
	c.workflowID = workflowID
	c.workflowRunID = workflowRunID
	return &c
}

// WithTrigger returns a copy of the context that says what started it.
func (rc *RequestContext) WithTrigger(trigger string) *RequestContext {
	if rc == nil {
		return nil
	}
	c := *rc
	c.trigger = trigger
	return &c
}

// Trigger returns what started a request made outside an automation run, or "".
func (rc *RequestContext) Trigger() string {
	if rc == nil {
		return ""
	}
	return rc.trigger
}

// WorkflowID returns the automation the request is made for, or "".
func (rc *RequestContext) WorkflowID() string {
	if rc == nil {
		return ""
	}
	return rc.workflowID
}

// WorkflowRunID returns the automation run the request is made for, or "".
func (rc *RequestContext) WorkflowRunID() string {
	if rc == nil {
		return ""
	}
	return rc.workflowRunID
}

// BeeConversationID returns the conversation the request says it comes from, or "".
func (rc *RequestContext) BeeConversationID() string {
	return rc.beeConversationID
}

// SetBeeConversationID is called only at the HTTP edge, from X-Bee-Conversation-ID.
func (rc *RequestContext) SetBeeConversationID(id string) {
	rc.beeConversationID = id
}

// BeeRunID returns the bee run the request says it belongs to, or "".
func (rc *RequestContext) BeeRunID() string {
	return rc.beeRunID
}

// SetBeeRunID is called only at the HTTP edge, from the X-Bee-Run-ID header.
func (rc *RequestContext) SetBeeRunID(id string) {
	rc.beeRunID = id
}

// IsAITriggered reports whether this request originated from the AI assistant.
//
// Deliberately NOT nil-receiver-safe. Callers use it as `if ctx.IsAITriggered()
// { ...enforce AI restrictions... }`, so a nil-guard returning false would not
// be defensive — it would silently SKIP the AI-invocation gate and let an
// unchecked run through. A nil context here is a programming error, and a panic
// is the safe failure: it denies the request loudly instead of quietly widening
// what the AI may do. (Contrast common.IsFeatureEnabledForAccount, which does
// guard its nil dependency — there the guard returns an error, i.e. denies.)
//
// Every other method on this type dereferences rc without a nil check too, so
// callers already cannot hold a nil RequestContext usefully.
func (rc *RequestContext) IsAITriggered() bool {
	return rc.aiTriggered
}

// SetAITriggered marks this request as AI-originated. Called only at the HTTP
// edge, from the inbound X-Trigger-Source header.
//
// This is a setter rather than a NewRequestContext parameter deliberately: the
// default must be "not AI" for the many call sites that build a context without
// an HTTP request, and a new required parameter would let a future caller pass
// the wrong value into a security gate.
func (rc *RequestContext) SetAITriggered(aiTriggered bool) {
	rc.aiTriggered = aiTriggered
}

// SetActionPermission records the current action's grant key on the caller's
// SecurityContext, where the access checks read it.
func (rc *RequestContext) SetActionPermission(permission string) {
	if rc != nil {
		rc.securityContext.SetActionPermission(permission)
	}
}

// GetSecurityContext is nil for a nil RequestContext, so a check made through it
// fails closed.
func (rc *RequestContext) GetSecurityContext() *SecurityContext {
	if rc == nil {
		return nil
	}
	return rc.securityContext
}

func (rc *RequestContext) GetLogger() *slog.Logger {
	if rc.logger == nil {
		rc.logger = slog.Default()
	}
	_, file, line, _ := runtime.Caller(1)
	return rc.logger.With(
		slog.String("file", file),
		slog.Int("line", line),
	)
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

func NewRequestContext(ctx context.Context, securityContext *SecurityContext, logger *slog.Logger, tracer *trace.Tracer, meter *metric.Meter) *RequestContext {
	if logger == nil {
		logger = slog.Default()
	}
	// Stamp the active trace_id / span_id onto the logger so every line logged
	// through this context correlates with the rest of the platform in Loki.
	// Only when a real span is present — a background context leaves the logger
	// untouched rather than emitting an all-zero trace_id.
	if sc := trace.SpanContextFromContext(ctx); sc.IsValid() {
		logger = logger.With("trace_id", sc.TraceID().String(), "span_id", sc.SpanID().String())
	}
	return &RequestContext{context: ctx, securityContext: securityContext, logger: logger, tracer: tracer, meter: meter}
}

// WithContext returns a shallow copy of this request context bound to a
// different Go context, preserving the security context, logger, tracer, meter
// and the aiTriggered flag.
//
// Intended for cleanup that must outlive the request's own cancellation. A
// rollback triggered by a timed-out call would otherwise issue every one of its
// calls on the context that just expired, so it would fail immediately in
// exactly the situation it exists to handle. Callers are expected to pass a
// detached context (context.WithoutCancel) carrying its own timeout.
func (rc *RequestContext) WithContext(ctx context.Context) *RequestContext {
	if rc == nil {
		return nil
	}
	clone := *rc
	clone.context = ctx
	return &clone
}

func NewRequestContextForSuperAdmin() *RequestContext {
	return &RequestContext{context: context.Background(), securityContext: NewSecurityContextForSuperAdmin(), logger: slog.Default(), tracer: nil, meter: nil}
}

func NewRequestContextForTenantAccountAdmin(tenant string, user string, accountId []string) *RequestContext {
	sc := NewSecurityContextForTenantAccountAdmin(tenant, user, accountId)
	return &RequestContext{context: context.Background(), securityContext: sc, logger: slog.Default(), tracer: nil, meter: nil}
}

func NewRequestContextForTenantAdmin(tenantId string) *RequestContext {
	sc := NewSecurityContextForTenantAdmin(tenantId)
	return &RequestContext{context: context.Background(), securityContext: sc, logger: slog.Default(), tracer: nil, meter: nil}
}

// CustomJSONHandler restructures log JSON output.
type CustomJSONHandler struct {
	h     slog.Handler
	attrs []slog.Attr
	w     io.Writer
	mu    sync.Mutex // protects writes to w
}

// NewCustomJSONHandler returns a new CustomJSONHandler writing to w.
func NewCustomJSONHandler(w io.Writer, opts *slog.HandlerOptions) slog.Handler {
	return &CustomJSONHandler{
		h: slog.NewJSONHandler(w, opts),
		w: w,
	}
}

func (h *CustomJSONHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.h.Enabled(ctx, level)
}

func (h *CustomJSONHandler) Handle(ctx context.Context, r slog.Record) error {
	h.mu.Lock()
	defer h.mu.Unlock()

	allAttrs := h.collectAttrs(r)
	preMsg, postMsg := h.partitionAttrs(allAttrs)
	traceID, spanID, otherPreMsg := h.extractTraceAndSpan(preMsg)

	h.writeJSONLog(r, traceID, spanID, otherPreMsg, postMsg)
	return nil
}

// collectAttrs merges handler and record attrs, marshaling values to JSON.
func (h *CustomJSONHandler) collectAttrs(r slog.Record) [][2]string {
	allAttrs := make([][2]string, 0, len(h.attrs)+r.NumAttrs())
	for _, a := range h.attrs {
		val, err := common.MarshalJson(a.Value.Any())
		if err != nil {
			val = []byte(`"<marshal_error>"`)
		}
		allAttrs = append(allAttrs, [2]string{a.Key, string(val)})
	}
	if r.NumAttrs() > 0 {
		r.Attrs(func(a slog.Attr) bool {
			val, err := common.MarshalJson(a.Value.Any())
			if err != nil {
				val = []byte(`"<marshal_error>"`)
			}
			allAttrs = append(allAttrs, [2]string{a.Key, string(val)})
			return true
		})
	}
	return allAttrs
}

// partitionAttrs splits attributes into preMsg and postMsg.
func (h *CustomJSONHandler) partitionAttrs(allAttrs [][2]string) (preMsg, postMsg [][2]string) {
	preMsgKeys := map[string]bool{"file": true, "line": true, "trace_id": true, "span_id": true, "session_id": true, "user_id": true, "tenant_id": true, "account_id": true, "conversation_id": true, "agent_id": true, "message_id": true, "tool_call_id": true, "tool_name": true, "tool_id": true}
	for _, kv := range allAttrs {
		if preMsgKeys[kv[0]] {
			preMsg = append(preMsg, kv)
		} else {
			postMsg = append(postMsg, kv)
		}
	}
	return
}

// extractTraceAndSpan pulls trace_id and span_id from preMsg, returning them and the rest.
func (h *CustomJSONHandler) extractTraceAndSpan(preMsg [][2]string) (traceID, spanID string, otherPreMsg [][2]string) {
	for _, kv := range preMsg {
		switch kv[0] {
		case "trace_id":
			traceID = kv[1]
		case "span_id":
			spanID = kv[1]
		default:
			otherPreMsg = append(otherPreMsg, kv)
		}
	}
	return
}

// writeJSONLog writes the log record as JSON to the handler's writer.
func (h *CustomJSONHandler) writeJSONLog(r slog.Record, traceID, spanID string, otherPreMsg, postMsg [][2]string) {
	write := func(s string) {
		_, _ = io.WriteString(h.w, s)
	}
	write("{")
	write("\"time\":\"")
	write(r.Time.Local().Format("2006-01-02T15:04:05.000Z07:00"))
	write("\"")
	if traceID != "" {
		write(",\"trace_id\":")
		write(traceID)
	}
	if spanID != "" {
		write(",\"span_id\":")
		write(spanID)
	}
	write(",\"level\":\"")
	write(r.Level.String())
	for _, kv := range otherPreMsg {
		write(",\"")
		write(kv[0])
		write("\":")
		write(kv[1])
	}
	write(",\"msg\":")
	msg, err := common.MarshalJson(r.Message)
	if err != nil {
		msg = []byte(`"<marshal_error>"`)
	}
	_, _ = h.w.Write(msg)
	for _, kv := range postMsg {
		write(",\"")
		write(kv[0])
		write("\":")
		write(kv[1])
	}
	write("}\n")
}

func (h *CustomJSONHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	newAttrs := append([]slog.Attr{}, h.attrs...)
	newAttrs = append(newAttrs, attrs...)
	return &CustomJSONHandler{h: h.h.WithAttrs(attrs), attrs: newAttrs, w: h.w}
}

func (h *CustomJSONHandler) WithGroup(name string) slog.Handler {
	// Copy attrs and wrap the underlying handler with the group
	return &CustomJSONHandler{
		h:     h.h.WithGroup(name),
		attrs: h.attrs, // preserve parent attrs
		w:     h.w,
	}
}

// Package lifecycle is the event lifecycle hook/subscription framework.
//
// An event moves through a series of lifecycle PHASES (created, triaged,
// investigation completed/failed/waiting, resolved, closed, ...). Two consumer
// surfaces subscribe to those phases:
//
//  1. In-process api-server modules register a Handler via RegisterLifecycleHook
//     and run synchronously when the phase fires (e.g. notification on created,
//     pagerduty_comment on investigation.completed).
//  2. Workflows (runbook-server) subscribe by declaring a trigger param
//     `on: <phase>`; Emit publishes the event (carrying lifecycle_phase) to the
//     runbook event exchange so the workflow EventRegistry can match it.
//
// This package is intentionally a LEAF: it imports only common/config/security
// so that both `event` (which imports `llm`) and `llm` can import it without an
// import cycle.
package lifecycle

import (
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"nudgebee/services/common"
	"nudgebee/services/config"
	"nudgebee/services/security"
)

// Phase is a point in an event's lifecycle.
//
// Phase string values are a FROZEN WIRE CONTRACT. They are persisted verbatim
// in workflow trigger definitions (params.on) and matched verbatim in
// runbook-server (internal/model/workflow.go holds a coupled copy of this set,
// and internal/events matches against the lifecycle_phase carried on the event).
// Only ADD new phases — never rename an existing value, or saved workflows stop
// matching.
type Phase string

const (
	PhaseEventCreated           Phase = "event.created"
	PhaseEventTriaged           Phase = "event.triaged"
	PhaseEventUpdated           Phase = "event.updated"
	PhaseInvestigationEnqueued  Phase = "investigation.enqueued"
	PhaseInvestigationWaiting   Phase = "investigation.waiting"
	PhaseInvestigationCompleted Phase = "investigation.completed"
	PhaseInvestigationFailed    Phase = "investigation.failed"
	PhaseEventResolved          Phase = "event.resolved"
	PhaseEventClosed            Phase = "event.closed"
)

// WorkflowDeliveryIDKey carries a fresh id on every publish to the runbook
// event exchange. runbook-server derives each run's Temporal workflow ID from
// it, so a redelivered message cannot start a workflow twice while a re-fire of
// the same event (same "id", new delivery) still starts a new run.
const WorkflowDeliveryIDKey = "workflow_delivery_id"

// LifecyclePhaseKey is the event-map key Emit stamps with the current phase.
// runbook-server reads it (defaulting to event.created when absent) to match a
// workflow trigger's params.on.
const LifecyclePhaseKey = "lifecycle_phase"

// Handler is an in-process subscriber. It uses the same signature as the legacy
// event processors so existing functions (notification.ProcessEvent, etc.)
// register unchanged. Handlers are expected to self-gate (e.g. notification
// checks priority/nb_status) and to be best-effort — a returned error is logged,
// not propagated.
type Handler func(ctx *security.RequestContext, event map[string]any) error

type namedHandler struct {
	name string
	fn   Handler
}

var (
	mu    sync.RWMutex
	hooks = map[Phase][]namedHandler{}
)

// RegisterLifecycleHook subscribes an in-process handler to a phase. Handlers
// run in registration order (deterministic). Call from package init().
func RegisterLifecycleHook(phase Phase, name string, fn Handler) {
	mu.Lock()
	defer mu.Unlock()
	hooks[phase] = append(hooks[phase], namedHandler{name: name, fn: fn})
}

func hooksFor(phase Phase) []namedHandler {
	mu.RLock()
	defer mu.RUnlock()
	hs := hooks[phase]
	if len(hs) == 0 {
		return nil
	}
	// Return a copy: the caller (Emit) iterates without holding the lock, and
	// RegisterLifecycleHook is a public API that may append concurrently, which
	// can reallocate or mutate the shared backing array.
	cp := make([]namedHandler, len(hs))
	copy(cp, hs)
	return cp
}

// WorkflowEnricher adds fields to the payload published to workflows. It gets
// the payload copy (never the caller's event map), so what it adds reaches
// automations on every published phase and re-fire, and nothing else. It is
// best-effort: on failure it leaves its fields out.
type WorkflowEnricher func(ctx *security.RequestContext, payload map[string]any)

type namedEnricher struct {
	name string
	fn   WorkflowEnricher
}

var enrichers []namedEnricher

// RegisterWorkflowEnricher adds an enricher, run in registration order on every
// workflow publish. Call from package init(); this package stays a leaf, so the
// enricher lives with the data it reads.
func RegisterWorkflowEnricher(name string, fn WorkflowEnricher) {
	mu.Lock()
	defer mu.Unlock()
	enrichers = append(enrichers, namedEnricher{name: name, fn: fn})
}

func enrichWorkflowPayload(ctx *security.RequestContext, payload map[string]any) {
	mu.RLock()
	es := make([]namedEnricher, len(enrichers))
	copy(es, enrichers)
	mu.RUnlock()
	for _, e := range es {
		func() {
			// A broken enricher must not cost the publish.
			defer func() {
				if r := recover(); r != nil {
					ctx.GetLogger().Error("lifecycle: workflow enricher panicked", "enricher", e.name, "panic", r)
				}
			}()
			e.fn(ctx, payload)
		}()
	}
}

// workflowEligiblePhases are the phases published to the runbook event exchange
// for workflow matching. investigation.enqueued is intentionally excluded — it
// is an internal api-server marker with no workflow-trigger use case, and
// publishing it would be pure noise.
var workflowEligiblePhases = map[Phase]bool{
	PhaseEventCreated:           true,
	PhaseEventTriaged:           true,
	PhaseEventUpdated:           true,
	PhaseInvestigationWaiting:   true,
	PhaseInvestigationCompleted: true,
	PhaseInvestigationFailed:    true,
	PhaseEventResolved:          true,
	PhaseEventClosed:            true,
}

// Emit fans a lifecycle phase out to both consumer surfaces:
//
//  1. in-process hooks registered for the phase (synchronous, ordered,
//     log-and-continue — each hook self-gates), and
//  2. for workflow-eligible phases, an evidence-stripped publish to the runbook
//     event exchange carrying lifecycle_phase, so workflows whose trigger
//     params.on == phase can match.
//
// extra is merged into the event map first (e.g. analysis_* on completion) so
// both surfaces see it. Best-effort: a hook error or publish failure is logged,
// never returned — a lifecycle emit must not break the transition that fired it.
func Emit(ctx *security.RequestContext, phase Phase, event map[string]any, extra map[string]any) {
	// Guard nil only: writing to a nil map panics. An empty (non-nil) map is a
	// valid event and is written to normally.
	if event == nil {
		ctx.GetLogger().Error("lifecycle: cannot emit on nil event map", "phase", string(phase))
		return
	}
	for k, v := range extra {
		event[k] = v
	}
	event[LifecyclePhaseKey] = string(phase)

	for _, h := range hooksFor(phase) {
		if err := h.fn(ctx, event); err != nil {
			ctx.GetLogger().Error("lifecycle: hook failed", "phase", string(phase), "hook", h.name, "error", err)
		}
	}

	if workflowEligiblePhases[phase] {
		publishToWorkflows(ctx, phase, event)
	}
}

// PublishToWorkflows delivers an event to the runbook workflow exchange for the
// given phase WITHOUT running in-process lifecycle hooks. It is the workflow-only
// half of Emit, used for event RE-FIRES: the full post-process pipeline (triage/
// llm/notification) already ran on first insert and must not re-run, but
// event-trigger workflows still need to match every occurrence. No-op for phases
// that aren't workflow-eligible. Best-effort, like Emit.
func PublishToWorkflows(ctx *security.RequestContext, phase Phase, event map[string]any) {
	if event == nil {
		ctx.GetLogger().Error("lifecycle: cannot publish nil event map", "phase", string(phase))
		return
	}
	event[LifecyclePhaseKey] = string(phase)
	if workflowEligiblePhases[phase] {
		publishToWorkflows(ctx, phase, event)
	}
}

// SilencedByTriage reports whether triage told us not to surface an event:
// SUPPRESSED by a suppress rule, or DROPPED by a drop rule (which hides the
// event completely, a stronger action). Every gate that keeps such events from
// paging, being investigated or starting workflows uses this one check.
func SilencedByTriage(nbStatus string) bool {
	return strings.EqualFold(nbStatus, "SUPPRESSED") || strings.EqualFold(nbStatus, "DROPPED")
}

// publishToWorkflows is the only publisher to the runbook event exchange: it skips
// events triage silenced and strips evidences (multi-MB, not needed for matching;
// runbook-server refetches the full event from DB if a workflow needs them),
// then publishes to the runbook event exchange.
func publishToWorkflows(ctx *security.RequestContext, phase Phase, event map[string]any) {
	if nbStatus, _ := event["nb_status"].(string); SilencedByTriage(nbStatus) {
		return
	}
	// Guard both missing (type-assertion fail) and empty: runbook-server refetches
	// the full event by these identifiers, so publishing an empty one is a
	// guaranteed-miss / cross-tenant-scan hazard downstream.
	if cloudAccountID, _ := event["cloud_account_id"].(string); cloudAccountID == "" {
		ctx.GetLogger().Error("lifecycle: cloud_account_id missing or empty, skipping workflow publish", "phase", string(phase))
		return
	}
	if eventID, _ := event["id"].(string); eventID == "" {
		ctx.GetLogger().Error("lifecycle: event id missing or empty, skipping workflow publish", "phase", string(phase))
		return
	}

	payload := workflowPayload(event)
	enrichWorkflowPayload(ctx, payload)
	if err := common.MqPublish(
		config.Config.RabbitMqRunbookEventExchange,
		config.Config.RabbitMqRunbookEventRoutingKey,
		payload,
		common.MqPublishWithExpiration(2*time.Hour),
		// runbook-server's queue is durable; a persistent message is what
		// survives a broker restart while it waits there.
		common.MqPublishWithPersistentDelivery(),
		common.MqPublishWithContext(ctx.GetContext()),
	); err != nil {
		ctx.GetLogger().Error("lifecycle: failed to publish event to workflow exchange", "phase", string(phase), "error", err)
	}
}

// workflowPayload is the message published for workflow matching: the event
// without its evidences (multi-MB, not needed for matching) plus a delivery id
// unique to this publish.
func workflowPayload(event map[string]any) map[string]any {
	lightweight := make(map[string]any, len(event)+1)
	for k, v := range event {
		if k == "evidences" {
			continue
		}
		lightweight[k] = v
	}
	lightweight[WorkflowDeliveryIDKey] = uuid.NewString()
	return lightweight
}

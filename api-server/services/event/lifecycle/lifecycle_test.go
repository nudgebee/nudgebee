package lifecycle

import (
	"log/slog"
	"testing"

	"nudgebee/services/security"

	"github.com/stretchr/testify/assert"
)

func resetHooks() {
	mu.Lock()
	defer mu.Unlock()
	hooks = map[Phase][]namedHandler{}
}

func testCtx() *security.RequestContext {
	return security.NewRequestContextForTenantAdmin("t1", slog.Default(), nil, nil)
}

// PhaseInvestigationEnqueued is not workflow-eligible, so Emit runs only the
// in-process hooks (no MQ publish) — ideal for exercising the registry.

func TestEmitRunsHooksInRegistrationOrder(t *testing.T) {
	resetHooks()
	var order []string
	RegisterLifecycleHook(PhaseInvestigationEnqueued, "first", func(_ *security.RequestContext, _ map[string]any) error {
		order = append(order, "first")
		return nil
	})
	RegisterLifecycleHook(PhaseInvestigationEnqueued, "second", func(_ *security.RequestContext, _ map[string]any) error {
		order = append(order, "second")
		return nil
	})

	Emit(testCtx(), PhaseInvestigationEnqueued, map[string]any{}, nil)
	assert.Equal(t, []string{"first", "second"}, order)
}

func TestEmitRunsOnlyMatchingPhaseHooks(t *testing.T) {
	resetHooks()
	ran := map[string]bool{}
	RegisterLifecycleHook(PhaseInvestigationEnqueued, "a", func(_ *security.RequestContext, _ map[string]any) error {
		ran["a"] = true
		return nil
	})
	RegisterLifecycleHook(PhaseInvestigationWaiting, "b", func(_ *security.RequestContext, _ map[string]any) error {
		ran["b"] = true
		return nil
	})

	Emit(testCtx(), PhaseInvestigationEnqueued, map[string]any{}, nil)
	assert.True(t, ran["a"], "phase A hook should run")
	assert.False(t, ran["b"], "phase B hook must not run for phase A")
}

func TestEmitMergesExtraAndStampsPhase(t *testing.T) {
	resetHooks()
	var seen map[string]any
	RegisterLifecycleHook(PhaseInvestigationEnqueued, "capture", func(_ *security.RequestContext, ev map[string]any) error {
		seen = ev
		return nil
	})

	ev := map[string]any{"id": "e1"}
	Emit(testCtx(), PhaseInvestigationEnqueued, ev, map[string]any{"analysis_summary": "s"})

	assert.Equal(t, "s", seen["analysis_summary"], "extra merged into event")
	assert.Equal(t, string(PhaseInvestigationEnqueued), seen[LifecyclePhaseKey], "phase stamped on event")
}

func TestPublishToWorkflowsNilEventNoPanic(t *testing.T) {
	// A nil event map must be a logged no-op, never a panic.
	assert.NotPanics(t, func() {
		PublishToWorkflows(testCtx(), PhaseEventCreated, nil)
	})
}

func TestPublishToWorkflowsStampsPhase(t *testing.T) {
	// Workflow-eligible phase: PublishToWorkflows stamps lifecycle_phase before
	// the publish. The empty cloud_account_id makes publishToWorkflows' own guard
	// short-circuit before any MQ call, so the test needs no broker.
	ev := map[string]any{"id": "e1"}
	PublishToWorkflows(testCtx(), PhaseEventCreated, ev)
	assert.Equal(t, string(PhaseEventCreated), ev[LifecyclePhaseKey], "phase stamped on event")
}

func TestPublishToWorkflowsNonEligiblePhaseDoesNotPublish(t *testing.T) {
	// PhaseInvestigationEnqueued is not workflow-eligible, so even a fully-formed
	// event (cloud_account_id + id, which would otherwise pass the publish guards)
	// must not reach the publish path. The phase is still stamped. No broker is
	// contacted, proving the eligibility gate.
	ev := map[string]any{"id": "e1", "cloud_account_id": "a1"}
	assert.NotPanics(t, func() {
		PublishToWorkflows(testCtx(), PhaseInvestigationEnqueued, ev)
	})
	assert.Equal(t, string(PhaseInvestigationEnqueued), ev[LifecyclePhaseKey], "phase stamped even when not published")
}

func TestEmitHookErrorDoesNotStopOthers(t *testing.T) {
	resetHooks()
	var ran []string
	RegisterLifecycleHook(PhaseInvestigationEnqueued, "boom", func(_ *security.RequestContext, _ map[string]any) error {
		ran = append(ran, "boom")
		return assert.AnError
	})
	RegisterLifecycleHook(PhaseInvestigationEnqueued, "after", func(_ *security.RequestContext, _ map[string]any) error {
		ran = append(ran, "after")
		return nil
	})

	Emit(testCtx(), PhaseInvestigationEnqueued, map[string]any{}, nil)
	assert.Equal(t, []string{"boom", "after"}, ran, "a hook error must not stop later hooks")
}

func TestSilencedByTriage(t *testing.T) {
	// A drop rule hides an event completely, a stronger action than suppress,
	// so every gate that skips SUPPRESSED events must skip DROPPED ones too.
	for status, want := range map[string]bool{
		"SUPPRESSED": true,
		"suppressed": true,
		"DROPPED":    true,
		"dropped":    true,
		"OPEN":       false,
		"DUPLICATE":  false,
		"":           false,
	} {
		assert.Equal(t, want, SilencedByTriage(status), "nb_status %q", status)
	}
}

func TestWorkflowPayloadStampsFreshDeliveryID(t *testing.T) {
	// Each publish gets its own delivery id — a re-fire of the same event must
	// not look like a redelivery to runbook-server — and the caller's map is
	// left untouched.
	ev := map[string]any{"id": "e1", "evidences": []any{"big"}}
	first := workflowPayload(ev)
	second := workflowPayload(ev)

	assert.NotEmpty(t, first[WorkflowDeliveryIDKey])
	assert.NotEqual(t, first[WorkflowDeliveryIDKey], second[WorkflowDeliveryIDKey])
	assert.NotContains(t, first, "evidences")
	assert.Equal(t, "e1", first["id"])
	assert.NotContains(t, ev, WorkflowDeliveryIDKey)
}

func resetEnrichers() {
	mu.Lock()
	defer mu.Unlock()
	enrichers = nil
}

func TestEnrichWorkflowPayloadAddsToPayloadOnly(t *testing.T) {
	// Enrichers write onto the published copy, never the caller's event map.
	resetEnrichers()
	t.Cleanup(resetEnrichers)
	RegisterWorkflowEnricher("first", func(_ *security.RequestContext, p map[string]any) { p["a"] = 1 })
	RegisterWorkflowEnricher("second", func(_ *security.RequestContext, p map[string]any) { p["b"] = p["a"] })

	ev := map[string]any{"id": "e1"}
	payload := workflowPayload(ev)
	enrichWorkflowPayload(testCtx(), payload)

	assert.Equal(t, 1, payload["a"])
	assert.Equal(t, 1, payload["b"], "enrichers run in registration order")
	assert.NotContains(t, ev, "a")
}

func TestEnrichWorkflowPayloadSurvivesPanickingEnricher(t *testing.T) {
	// A panicking enricher is logged and skipped; later enrichers still run.
	resetEnrichers()
	t.Cleanup(resetEnrichers)
	RegisterWorkflowEnricher("broken", func(_ *security.RequestContext, _ map[string]any) { panic("boom") })
	RegisterWorkflowEnricher("ok", func(_ *security.RequestContext, p map[string]any) { p["ok"] = true })

	payload := map[string]any{"id": "e1"}
	assert.NotPanics(t, func() { enrichWorkflowPayload(testCtx(), payload) })
	assert.Equal(t, true, payload["ok"])
}

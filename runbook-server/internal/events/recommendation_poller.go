package events

import (
	"context"
	"log/slog"
	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/internal/storage"
	"nudgebee/runbook/services/security"
	"time"

	"go.opentelemetry.io/otel"
)

// RecommendationStore defines the interface for querying new recommendations.
type RecommendationStore interface {
	FindNewRecommendations(ctx context.Context, since time.Time) ([]storage.RecommendationEvent, error)
	FindRecommendationStatuses(ctx context.Context, ids []string) (map[string]string, error)
}

// recommendationOpen is the only status that starts optimization workflows;
// FindNewRecommendations returns only these.
const recommendationOpen = "Open"

// pendingStart is an optimization start that failed transiently and is
// retried on the following polls.
type pendingStart struct {
	rec         storage.RecommendationEvent
	rule        model.WorkflowEventTriggerRule
	firstFailed time.Time
}

// RecommendationPoller periodically polls the recommendation table for new entries
// and triggers matching optimization workflows.
//
// Every start uses a workflow ID derived from (recommendation, workflow), so
// polling the same recommendation twice — after a restart's lookback, from a
// second replica, or on a retry — never starts a second run.
type RecommendationPoller struct {
	store    RecommendationStore
	registry *EventRegistry
	executor WorkflowExecutor
	logger   *slog.Logger
	interval time.Duration
	lookback time.Duration
	lastPoll time.Time
	// pending holds transiently failed starts, keyed by start ID. Only the
	// poll goroutine touches it.
	pending  map[string]pendingStart
	outcomes *triggerCounter
	now      func() time.Time
}

// NewRecommendationPoller creates a new poller that checks for new recommendations.
// lookback is how far back the first poll after startup looks, so
// recommendations created while the service was down are not missed; it also
// bounds how long a failed start is retried.
func NewRecommendationPoller(
	store RecommendationStore,
	registry *EventRegistry,
	executor WorkflowExecutor,
	logger *slog.Logger,
	interval time.Duration,
	lookback time.Duration,
) *RecommendationPoller {
	lookback = max(lookback, interval)
	return &RecommendationPoller{
		store:    store,
		registry: registry,
		executor: executor,
		logger:   logger,
		interval: interval,
		lookback: lookback,
		lastPoll: time.Now().UTC().Add(-lookback),
		pending:  make(map[string]pendingStart),
		outcomes: newTriggerCounter(otel.Meter(meterName), "runbook_optimization_trigger_total",
			"Optimization-triggered workflow starts by result"),
		now: time.Now,
	}
}

// Start begins the polling loop. It blocks until the context is cancelled.
func (p *RecommendationPoller) Start(ctx context.Context) {
	p.logger.Info("starting recommendation poller", "interval", p.interval, "startup_lookback", p.lookback)
	ticker := time.NewTicker(p.interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			p.logger.Info("recommendation poller stopped")
			return
		case <-ticker.C:
			p.poll(ctx)
		}
	}
}

func (p *RecommendationPoller) poll(ctx context.Context) {
	// With no rules loaded every recommendation would look unmatched and the
	// cursor would move past it. Wait for the registry instead.
	if !p.registry.IsReady() {
		p.logger.Warn("event trigger rules not loaded yet; skipping recommendation poll")
		return
	}

	// After one transient failure, later starts in the same poll are queued
	// rather than attempted: an outage fails them all, and each attempt can
	// take startAttemptTimeout.
	stalled := p.retryPending(ctx)

	since := p.lastPoll
	now := p.now().UTC()

	recommendations, err := p.store.FindNewRecommendations(ctx, since)
	if err != nil {
		p.logger.Error("failed to poll recommendations", "error", err)
		return
	}
	// Failed starts are retried from the pending set, not by rewinding the
	// cursor: a rewound query would miss a recommendation that left Open.
	p.lastPoll = now

	if len(recommendations) == 0 {
		return
	}

	p.logger.Info("found new recommendations", "count", len(recommendations), "since", since)

	triggered, deferred := 0, 0
	for _, rec := range recommendations {
		// Optimization triggers are stored with the default lifecycle phase
		// (event.created); recommendations are not lifecycle-phased events.
		matches := p.registry.Match("optimization.recommendation", rec.CloudAccountID, recommendationEvent(rec), string(model.DefaultLifecyclePhase))
		for _, rule := range matches {
			// Match also returns wildcard event rules (no event_type); only optimization triggers fire here.
			if rule.TriggerType != model.WorkflowTriggerOptimization {
				continue
			}
			startID := triggerStartID("opt-", rec.ID, rule.WorkflowID)
			if _, waiting := p.pending[startID]; waiting {
				continue // already queued for retry
			}
			if stalled || ctx.Err() != nil {
				p.pending[startID] = pendingStart{rec: rec, rule: rule, firstFailed: now}
				deferred++
				continue
			}
			switch p.start(ctx, rec, rule, startID) {
			case outcomeStarted:
				triggered++
			case outcomeRetried:
				p.pending[startID] = pendingStart{rec: rec, rule: rule, firstFailed: now}
				stalled = true
			}
		}
	}

	if deferred > 0 {
		p.logger.Warn("optimization starts are failing; queued the rest for the next poll", "deferred", deferred)
	}
	if triggered > 0 {
		p.logger.Info("recommendation poll complete", "triggered_workflows", triggered, "recommendations_checked", len(recommendations))
	}
}

// retryPending retries starts that failed transiently on earlier polls. A
// recommendation that is no longer Open is not started (someone acted on it);
// one that has kept failing for the whole lookback window is dropped. It stops
// attempting at the first transient failure and reports it, leaving the rest
// queued.
func (p *RecommendationPoller) retryPending(ctx context.Context) (stalled bool) {
	if len(p.pending) == 0 {
		return false
	}
	ids := make([]string, 0, len(p.pending))
	seen := make(map[string]bool, len(p.pending))
	for _, ps := range p.pending {
		if !seen[ps.rec.ID] {
			seen[ps.rec.ID] = true
			ids = append(ids, ps.rec.ID)
		}
	}
	statuses, err := p.store.FindRecommendationStatuses(ctx, ids)
	if err != nil {
		p.logger.Error("failed to re-check pending recommendations; retrying next poll", "pending", len(p.pending), "error", err)
		return true
	}

	now := p.now().UTC()
	for startID, ps := range p.pending {
		if status := statuses[ps.rec.ID]; status != recommendationOpen {
			delete(p.pending, startID)
			p.outcomes.add(ctx, outcomeSuperseded)
			p.logger.Info("not starting optimization workflow: recommendation is no longer open",
				"workflow_id", ps.rule.WorkflowID, "recommendation_id", ps.rec.ID, "status", status)
			continue
		}
		if now.Sub(ps.firstFailed) > p.lookback {
			delete(p.pending, startID)
			p.outcomes.add(ctx, outcomeDropped)
			p.logger.Error("dropped optimization trigger after retries",
				"workflow_id", ps.rule.WorkflowID, "recommendation_id", ps.rec.ID, "failing_since", ps.firstFailed)
			continue
		}
		if stalled || ctx.Err() != nil {
			continue // stays queued
		}
		if p.start(ctx, ps.rec, ps.rule, startID) == outcomeRetried {
			stalled = true
		} else {
			delete(p.pending, startID)
		}
	}
	return stalled
}

// start makes one start attempt and returns its outcome; outcomeRetried means
// it failed transiently and should be tried again.
func (p *RecommendationPoller) start(ctx context.Context, rec storage.RecommendationEvent, rule model.WorkflowEventTriggerRule, startID string) string {
	attemptCtx, cancel := context.WithTimeout(ctx, startAttemptTimeout)
	defer cancel()
	reqCtx := security.NewRequestContext(attemptCtx,
		security.NewSecurityContextForTenantAccountAdmin(rule.TenantID, "00000000-0000-0000-0000-000000000000", []string{rule.AccountID}),
		p.logger, nil, nil)
	inputs := map[string]any{
		"event": recommendationEvent(rec),
	}

	runID, err := p.executor.StartTriggeredWorkflow(reqCtx, rule.AccountID, rule.WorkflowID, model.WorkflowTriggerOptimization, inputs, startID)
	var outcome string
	switch {
	case err == nil:
		outcome = outcomeStarted
		p.logger.Info("triggered optimization workflow",
			"workflow_id", rule.WorkflowID,
			"run_id", runID,
			"recommendation_id", rec.ID,
			"category", rec.Category,
			"rule_name", rec.RuleName,
		)
	case isAlreadyStarted(err):
		outcome = outcomeAlreadyStarted
		p.logger.Info("optimization workflow already started for this recommendation",
			"workflow_id", rule.WorkflowID, "recommendation_id", rec.ID)
	case isTransient(err):
		outcome = outcomeRetried
		p.logger.Warn("failed to execute optimization workflow; will retry",
			"workflow_id", rule.WorkflowID, "recommendation_id", rec.ID, "error", err)
	default:
		outcome = outcomePermanentFailure
		p.logger.Error("failed to execute optimization workflow",
			"workflow_id", rule.WorkflowID, "recommendation_id", rec.ID, "error", err)
	}
	p.outcomes.add(ctx, outcome)
	return outcome
}

func recommendationEvent(rec storage.RecommendationEvent) map[string]any {
	return map[string]any{
		"event_type":        "optimization.recommendation",
		"cloud_account_id":  rec.CloudAccountID,
		"account_id":        rec.CloudAccountID,
		"tenant_id":         rec.TenantID,
		"category":          rec.Category,
		"rule_name":         rec.RuleName,
		"resource_id":       rec.ResourceID,
		"severity":          rec.Severity,
		"estimated_savings": rec.EstimatedSavings,
		"status":            rec.Status,
		"recommendation_id": rec.ID,
		"cluster":           rec.Cluster,
	}
}

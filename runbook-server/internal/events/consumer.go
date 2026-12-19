package events

import (
	"context"
	"errors"
	"log/slog"
	"nudgebee/runbook/common"
	"nudgebee/runbook/internal/model"
	"nudgebee/runbook/services/security"
	"time"

	"github.com/google/uuid"

	"go.opentelemetry.io/otel"
)

// WorkflowExecutor starts a triggered workflow. startID becomes the Temporal
// workflow ID: a second start with the same ID fails with
// *serviceerror.WorkflowExecutionAlreadyStarted instead of running again.
// This decouples the consumer from the concrete Service implementation.
type WorkflowExecutor interface {
	StartTriggeredWorkflow(ctx *security.RequestContext, accountId, id string, triggerType model.WorkflowTrigger, inputs map[string]any, startID string) (string, error)
}

// DeliveryIDKey is stamped by api-server with a fresh UUID on every publish to
// the runbook event exchange. A re-fire of the same event gets a new one, so
// it still starts its workflows; a redelivery of the same message keeps it, so
// it does not.
const DeliveryIDKey = "workflow_delivery_id"

const (
	// registryWaitTimeout bounds how long one message waits for the first rule
	// load before it goes back on the queue. Bounded so a handler never stays
	// parked across a consumer rebuild (the MQ supervisor does not wait for it).
	registryWaitTimeout = 30 * time.Second
	// startAttemptTimeout bounds one start attempt, so an unreachable database
	// fails the attempt instead of hanging past the whole retry window.
	startAttemptTimeout = 10 * time.Second
	firstRetryDelay     = time.Second
	maxRetryDelay       = 15 * time.Second
)

var errRegistryNotReady = errors.New("event trigger rules not loaded yet")

type Consumer struct {
	registry    *EventRegistry
	executor    WorkflowExecutor
	logger      *slog.Logger
	retryWindow time.Duration
	outcomes    *triggerCounter

	// Replaceable in tests.
	readyWait time.Duration
	now       func() time.Time
	sleep     func(time.Duration)
}

// NewConsumer builds the event consumer. retryWindow is how long a start that
// failed transiently is retried before the trigger is dropped and counted.
func NewConsumer(registry *EventRegistry, executor WorkflowExecutor, logger *slog.Logger, retryWindow time.Duration) *Consumer {
	return &Consumer{
		registry:    registry,
		executor:    executor,
		logger:      logger,
		retryWindow: retryWindow,
		outcomes: newTriggerCounter(otel.Meter(meterName), "runbook_event_trigger_total",
			"Event-triggered workflow starts by result"),
		readyWait: registryWaitTimeout,
		now:       time.Now,
		sleep:     time.Sleep,
	}
}

// Start begins consuming messages from the configured exchange/queue.
// It uses common.MqConsume which runs the consumer loop in a goroutine.
func (c *Consumer) Start(exchange, routingKey, queue string, opts ...common.MqConsumeOption) error {
	c.logger.Info("starting event consumer", "exchange", exchange, "queue", queue)

	return common.MqConsume(exchange, routingKey, queue, c.ProcessMessage, opts...)
}

func (c *Consumer) ProcessMessage(msgCtx context.Context, data []byte) error {
	// msgCtx carries the trace context extracted from the message headers
	// (api-server's lifecycle publish injects it), so this consumer's logs and
	// the workflows it starts continue the publisher's distributed trace.
	logger := common.LoggerWithTrace(msgCtx, c.logger)

	var event map[string]any
	if err := common.UnmarshalJson(data, &event); err != nil {
		logger.Error("failed to parse event message", "error", err, "data", string(data))
		return nil
	}

	eventType := ""
	if et, ok := event["event_type"].(string); ok {
		eventType = et
	} else if ak, ok := event["aggregation_key"].(string); ok {
		eventType = ak
	}

	if eventType == "" {
		logger.Warn("event message missing event_type, aggregation_key, or type field", "data", string(data))
		return nil // Ack and drop
	}

	// Internal events (sourced from the events table) carry `aggregation_key` but
	// no `event_type` field. Trigger filters are authored against `event.event_type`
	// (e.g. {{ event.event_type == "Anomaly" }}), so normalize it here from the
	// resolved eventType — which already falls back to aggregation_key — so those
	// filters evaluate correctly for every event source (k8s alerts, anomalies, etc.).
	event["event_type"] = eventType

	// Extract account_id for tenancy check
	accountID := ""
	if aid, ok := event["account_id"].(string); ok {
		accountID = aid
	} else if caid, ok := event["cloud_account_id"].(string); ok {
		accountID = caid
	}

	if accountID == "" {
		logger.Warn("event message missing account_id or cloud_account_id, cannot route to tenant workflows", "data", string(data))
		return nil // Ack and drop, or maybe dlq? For now drop.
	}

	// Lifecycle phase the event was published at (api-server stamps it via
	// lifecycle.Emit). Absent ⇒ default to event.created so producers that don't
	// yet stamp a phase, and legacy event-trigger workflows (no params.on), keep
	// matching exactly as before.
	phase := string(model.DefaultLifecyclePhase)
	if p, ok := event["lifecycle_phase"].(string); ok && p != "" {
		phase = p
	}

	// An empty registry would match nothing and the event would be acked as
	// if no workflow wanted it. Wait for the first load instead; if it does
	// not come in time the message goes back on the queue (nothing has been
	// started for it, so redelivery cannot duplicate a run).
	if !c.registry.WaitReady(msgCtx, c.readyWait) {
		logger.Warn("event trigger rules not loaded yet; requeueing event", "event_type", eventType, "event_id", event["id"])
		return errRegistryNotReady
	}

	// 1. Match Workflows
	matches := c.registry.Match(eventType, accountID, event, phase)
	if len(matches) == 0 {
		return nil
	}

	logger.Info("event matched workflows", "event_type", eventType, "match_count", len(matches))

	deliveryID, _ := event[DeliveryIDKey].(string)
	if deliveryID == "" {
		// Publisher predates the delivery id: dedupe retries within this
		// message only. A redelivery after a crash can still start twice.
		deliveryID = uuid.NewString()
	}

	// 2. Execute Workflows. Retry only the rules whose start failed
	// transiently; a rule that started is never started again.
	pending := matches
	deadline := c.now().Add(c.retryWindow)
	delay := firstRetryDelay
	for {
		// Shutting down: requeue. Rules already started dedupe on redelivery
		// through the delivery id.
		if err := msgCtx.Err(); err != nil {
			return err
		}
		var retry []model.WorkflowEventTriggerRule
		for _, rule := range pending {
			// Each attempt can take up to startAttemptTimeout; once the window
			// is spent, the rules not yet retried in this pass are dropped
			// rather than attempted, so many failing rules can't stretch it.
			if c.now().After(deadline) {
				retry = append(retry, rule)
				continue
			}
			if c.startRule(msgCtx, logger, rule, event, eventType, deliveryID) {
				retry = append(retry, rule)
			}
		}
		if len(retry) == 0 {
			return nil
		}
		if c.now().Add(delay).After(deadline) {
			for _, rule := range retry {
				c.outcomes.add(msgCtx, outcomeDropped)
				logger.Error("dropped event trigger after retries",
					"workflow_id", rule.WorkflowID,
					"event_type", eventType,
					"event_id", event["id"],
					"retry_window", c.retryWindow,
				)
			}
			return nil
		}
		for range retry {
			c.outcomes.add(msgCtx, outcomeRetried)
		}
		c.sleep(delay)
		delay = min(delay*2, maxRetryDelay)
		pending = retry
	}
}

// startRule makes one start attempt for a matched rule and reports whether it
// should be retried.
func (c *Consumer) startRule(msgCtx context.Context, logger *slog.Logger, rule model.WorkflowEventTriggerRule, event map[string]any, eventType, deliveryID string) bool {
	attemptCtx, cancel := context.WithTimeout(msgCtx, startAttemptTimeout)
	defer cancel()

	// Build the request context on msgCtx so the trace continues into the
	// workflow start (service.go threads it into temporalClient.ExecuteWorkflow,
	// and the tracing.Propagator carries it through Temporal headers).
	reqCtx := security.NewRequestContext(attemptCtx,
		security.NewSecurityContextForTenantAccountAdmin(rule.TenantID, "00000000-0000-0000-0000-000000000000", []string{rule.AccountID}),
		c.logger, nil, nil)

	// Wrap the event payload in an "event" key so it's accessible as a single object in the workflow inputs.
	inputs := map[string]any{
		"event": event,
	}

	triggerType := rule.TriggerType
	if triggerType == "" {
		triggerType = model.WorkflowTriggerEvent
	}
	startID := triggerStartID("evt-", deliveryID, rule.WorkflowID)
	runID, err := c.executor.StartTriggeredWorkflow(reqCtx, rule.AccountID, rule.WorkflowID, triggerType, inputs, startID)
	switch {
	case err == nil:
		c.outcomes.add(msgCtx, outcomeStarted)
		logger.Info("triggered workflow", "workflow_id", rule.WorkflowID, "run_id", runID)
		return false
	case isAlreadyStarted(err):
		// An earlier attempt for this delivery started it.
		c.outcomes.add(msgCtx, outcomeAlreadyStarted)
		logger.Info("workflow already started for this event delivery", "workflow_id", rule.WorkflowID, "event_id", event["id"])
		return false
	case isTransient(err):
		logger.Warn("failed to execute matched workflow; will retry",
			"workflow_id", rule.WorkflowID,
			"event_type", eventType,
			"event_id", event["id"],
			"error", err,
		)
		return true
	default:
		c.outcomes.add(msgCtx, outcomePermanentFailure)
		logger.Error("failed to execute matched workflow",
			"workflow_id", rule.WorkflowID,
			"event_type", eventType,
			"event_id", event["id"],
			"error", err,
		)
		return false
	}
}

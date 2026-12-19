package events

import (
	"context"
	"encoding/base64"
	"errors"
	"log/slog"
	"time"

	"nudgebee/runbook/common"
	"nudgebee/runbook/config"

	"go.opentelemetry.io/otel"
	"go.temporal.io/api/serviceerror"
	"go.temporal.io/sdk/client"
)

// Outcomes of resuming an activity, besides the shared started / dropped /
// permanent_failure / retried.
const (
	outcomeCompleted         = "completed"
	outcomeAlreadyTerminated = "already_terminated"
)

// investigationCompletedEnvelope mirrors the shape llm-server's
// publishInvestigationCompleted emits. Field names are coupled by JSON
// tag; if either side changes, both must move together.
type investigationCompletedEnvelope struct {
	TaskToken     string `json:"task_token"`
	EventID       string `json:"event_id"`
	AccountID     string `json:"account_id"`
	Status        string `json:"status"`
	Summary       string `json:"summary,omitempty"`
	LogSummary    string `json:"log_summary,omitempty"`
	LogAnalysis   string `json:"log_analysis,omitempty"`
	Investigation string `json:"investigation,omitempty"`
	StatusReason  string `json:"status_reason,omitempty"`
	Error         string `json:"error,omitempty"`
}

// investigationStatusFailed marks a terminal-failed analysis. Matches
// llm-server's events.AnalysisStatusFailed string value.
const investigationStatusFailed = "FAILED"

// InvestigationCompletionConsumer resumes Temporal activities suspended
// by llm.event_investigate. llm-server publishes one envelope per
// originating workflow (each carrying a distinct TaskToken); this
// consumer decodes the token and calls CompleteActivity so the workflow
// proceeds with the investigation result.
type InvestigationCompletionConsumer struct {
	temporalClient client.Client
	logger         *slog.Logger
	retryWindow    time.Duration
	outcomes       *triggerCounter

	// Replaceable in tests.
	now   func() time.Time
	sleep func(time.Duration)
}

// NewInvestigationCompletionConsumer wires the consumer with the running
// Temporal client. The client is shared with the workflow service so
// CompleteActivity targets the same Temporal namespace as the activities
// being resumed.
//
// retryWindow is how long a CompleteActivity that failed transiently
// (Temporal unavailable, timeout) is retried before the completion is dropped
// and counted. Retrying is safe: completing an activity that already finished
// returns NotFound, which is treated as done.
func NewInvestigationCompletionConsumer(tc client.Client, logger *slog.Logger, retryWindow time.Duration) *InvestigationCompletionConsumer {
	return &InvestigationCompletionConsumer{
		temporalClient: tc,
		logger:         logger,
		retryWindow:    retryWindow,
		outcomes: newTriggerCounter(otel.Meter(meterName), "runbook_investigation_completion_total",
			"Investigation completions delivered to waiting workflows, by result"),
		now:   time.Now,
		sleep: time.Sleep,
	}
}

// Start subscribes to the configured completion exchange. Returns nil
// when the configuration is incomplete so a missing config doesn't block
// runbook-server boot — the workflow will simply time out via
// StartToCloseTimeout if completions never arrive.
func (c *InvestigationCompletionConsumer) Start() error {
	exch := config.Config.RabbitMqEventInvestigateCompletedExchange
	rk := config.Config.RabbitMqEventInvestigateCompletedRoutingKey
	queue := config.Config.RabbitMqEventInvestigateCompletedQueue
	if exch == "" || queue == "" || rk == "" {
		c.logger.Warn("investigation completion consumer: exchange/queue/routing-key not configured, not starting")
		return nil
	}
	c.logger.Info("starting investigation completion consumer", "exchange", exch, "queue", queue)
	return common.MqConsume(exch, rk, queue, c.processMessage)
}

// processMessage decodes the envelope and resumes (or fails) the
// suspended activity. Returns nil on every code path so messages are
// always ack'd — a hung activity is preferable to an MQ redelivery
// storm. A transient CompleteActivity failure is retried in the handler for
// retryWindow; every outcome is logged and counted.
func (c *InvestigationCompletionConsumer) processMessage(msgCtx context.Context, data []byte) error {
	// msgCtx carries the trace context llm-server injected when publishing the
	// completion envelope, so these logs correlate with the investigation.
	logger := common.LoggerWithTrace(msgCtx, c.logger)

	var env investigationCompletedEnvelope
	if err := common.UnmarshalJson(data, &env); err != nil {
		logger.Error("investigation completion: failed to decode envelope", "error", err, "data", string(data))
		return nil
	}
	if env.TaskToken == "" {
		logger.Warn("investigation completion: empty task_token, dropping", "event_id", env.EventID)
		return nil
	}

	tokenBytes, err := base64.StdEncoding.DecodeString(env.TaskToken)
	if err != nil {
		logger.Error("investigation completion: invalid base64 task_token, dropping", "error", err, "event_id", env.EventID)
		return nil
	}

	ctx := msgCtx

	if env.Status == investigationStatusFailed {
		errMsg := env.Error
		if errMsg == "" {
			errMsg = env.StatusReason
		}
		if errMsg == "" {
			errMsg = "investigation failed without specific error"
		}
		logger.Info("investigation completion: failing activity", "event_id", env.EventID, "error", errMsg)
		c.complete(ctx, logger, "CompleteActivity (failure)", env.EventID, func(attemptCtx context.Context) error {
			return c.temporalClient.CompleteActivity(attemptCtx, tokenBytes, nil, errors.New(errMsg))
		})
		return nil
	}

	// Output keys must match LLMEventInvestigateTask.OutputSchema.
	output := map[string]any{
		"data":          env.Summary,
		"log_summary":   env.LogSummary,
		"log_analysis":  env.LogAnalysis,
		"investigation": env.Investigation,
		"status":        env.Status,
		"status_reason": env.StatusReason,
	}
	logger.Info("investigation completion: resuming activity", "event_id", env.EventID, "status", env.Status)
	c.complete(ctx, logger, "CompleteActivity", env.EventID, func(attemptCtx context.Context) error {
		return c.temporalClient.CompleteActivity(attemptCtx, tokenBytes, output, nil)
	})
	return nil
}

// complete runs one CompleteActivity call, retrying transient failures until
// retryWindow is spent.
//
// NotFound means the activity already terminated (most often via
// StartToCloseTimeout while the analysis ran longer than the workflow
// allowed), so it is done, not failed.
func (c *InvestigationCompletionConsumer) complete(msgCtx context.Context, logger *slog.Logger, op, eventID string, call func(context.Context) error) {
	deadline := c.now().Add(c.retryWindow)
	delay := firstRetryDelay
	for {
		attemptCtx, cancel := context.WithTimeout(msgCtx, startAttemptTimeout)
		err := call(attemptCtx)
		cancel()

		var notFound *serviceerror.NotFound
		switch {
		case err == nil:
			c.outcomes.add(msgCtx, outcomeCompleted)
			return
		case errors.As(err, &notFound):
			c.outcomes.add(msgCtx, outcomeAlreadyTerminated)
			logger.Info("investigation completion: activity already terminated, ignoring", "op", op, "event_id", eventID)
			return
		case !isTransient(err):
			c.outcomes.add(msgCtx, outcomePermanentFailure)
			logger.Error("investigation completion: temporal returned error", "op", op, "error", err, "event_id", eventID)
			return
		case c.now().Add(delay).After(deadline):
			c.outcomes.add(msgCtx, outcomeDropped)
			logger.Error("investigation completion: dropped after retries; the workflow waits until its activity times out",
				"op", op, "error", err, "event_id", eventID, "retry_window", c.retryWindow)
			return
		}
		c.outcomes.add(msgCtx, outcomeRetried)
		logger.Warn("investigation completion: temporal returned error; will retry", "op", op, "error", err, "event_id", eventID, "retry_in", delay)
		c.sleep(delay)
		delay = min(delay*2, maxRetryDelay)
	}
}

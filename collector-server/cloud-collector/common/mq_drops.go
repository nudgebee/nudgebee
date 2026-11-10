package common

import (
	"context"
	"log/slog"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Reasons a consumed message is discarded. cloud-collector keeps no
// dead-letter queues: every job is re-enqueued by its schedule, so a dropped
// one is replaced by the next run, and what is lost is counted here instead.
const (
	DropReasonMalformed      = "malformed"
	DropReasonPermanentError = "permanent_error"
	DropReasonMaxRetries     = "max_retries"
	DropReasonPoison         = "poison"
	DropReasonProcessing     = "processing_error"
)

// Created against the global provider, which forwards to the real one once
// main installs it, so the counter can live at package level.
var mqMessagesDropped metric.Int64Counter

func init() {
	c, err := otel.Meter("nudgebee/collector/cloud/mq").Int64Counter(
		"mq_messages_dropped_total",
		metric.WithDescription("Consumed messages discarded without being processed, by queue and reason"),
	)
	if err != nil {
		slog.Error("rbmq: could not create the dropped-messages counter", "error", err)
		return
	}
	mqMessagesDropped = c
}

// RecordMessageDropped counts one discarded message.
func RecordMessageDropped(queue, reason string) {
	if mqMessagesDropped == nil {
		return
	}
	mqMessagesDropped.Add(context.Background(), 1,
		metric.WithAttributes(attribute.String("queue", queue), attribute.String("reason", reason)))
}

package metering

import (
	"context"
	"log/slog"
	"sync/atomic"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Why a usage event was dropped instead of written (the `reason` label).
const (
	dropBufferFull   = "buffer_full"   // channel full: the sink fell behind or the DB is down for long
	dropShutdown     = "shutdown"      // gateway stopped while the DB was down or not yet connected
	dropRowRefused   = "row_refused"   // Postgres refused this row (retried alone and still refused)
	dropInsertFailed = "insert_failed" // the DB answers but refused the batch, and it can't be split (ClickHouse)
)

// sinkMetrics are the sink's loss signals. The alerts for #43346 read them:
// nb_gateway_usage_events_dropped (any increase is lost usage) and
// nb_gateway_usage_sink_retrying (1 while a batch is held for an unreachable DB).
// All methods are nil-safe, so a sink built without metrics (tests) still works.
type sinkMetrics struct {
	dropped  metric.Int64Counter
	retrying atomic.Int64
}

func newSinkMetrics(mp metric.MeterProvider) *sinkMetrics {
	m := &sinkMetrics{}
	meter := mp.Meter("nudgebee/llm-gateway/metering")
	var err error
	m.dropped, err = meter.Int64Counter("nb_gateway_usage_events_dropped",
		metric.WithDescription("Usage events dropped instead of written to llm_gateway_usage, by reason"))
	if err != nil {
		slog.Error("metering: failed to create nb_gateway_usage_events_dropped", "error", err)
	}
	retrying, err := meter.Int64ObservableGauge("nb_gateway_usage_sink_retrying",
		metric.WithDescription("1 while the usage sink holds a batch because its DB is unreachable, else 0"),
		metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
			o.Observe(m.retrying.Load())
			return nil
		}))
	if err != nil || retrying == nil {
		slog.Error("metering: failed to create nb_gateway_usage_sink_retrying", "error", err)
	}
	return m
}

func (m *sinkMetrics) drop(reason string, n int) {
	if m == nil || m.dropped == nil || n <= 0 {
		return
	}
	m.dropped.Add(context.Background(), int64(n), metric.WithAttributes(attribute.String("reason", reason)))
}

func (m *sinkMetrics) setRetrying(on bool) {
	if m == nil {
		return
	}
	if on {
		m.retrying.Store(1)
	} else {
		m.retrying.Store(0)
	}
}

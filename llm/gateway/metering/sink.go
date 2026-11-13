package metering

import (
	"context"
	"errors"
	"log/slog"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"nudgebee/llm-gateway/common"
	"nudgebee/llm-gateway/config"

	"github.com/lib/pq"
	"go.opentelemetry.io/otel"
)

// Sink receives usage events. Record must never block the request path.
type Sink interface {
	Record(ev UsageEvent)
	Close() error
}

// NewSink returns a DB-backed async sink when a sink DB is configured, else a
// no-op (so the gateway proxies fine without a database). It NEVER blocks: the
// sink DB is opened lazily in the background (with retry), so a slow/down metering
// DB can't stall startup or k8s readiness. Events buffer meanwhile; overflow drops.
func NewSink() Sink {
	if !configured() {
		slog.Warn("metering: no sink DB configured — usage will NOT be recorded (noop). Set gateway_db_url (or clickhouse_url) to enable.")
		return noopSink{}
	}
	s := &dbSink{
		ch:   make(chan UsageEvent, sinkBufferSize),
		done: make(chan struct{}),
		m:    newSinkMetrics(otel.GetMeterProvider()),
	}
	s.wg.Add(1)
	go s.run()
	slog.Info("metering: async DB sink started (connecting in background)", "sink", config.Config.MeteringSink, "buffer", sinkBufferSize)
	return s
}

func configured() bool {
	if config.Config.MeteringSink == config.SinkClickhouse {
		return config.Config.ClickhouseURL != ""
	}
	return config.Config.GatewayDBURL != ""
}

const (
	sinkBufferSize      = 8192
	batchMaxRows        = 200
	batchMaxWait        = 2 * time.Second
	connectRetryInitial = 1 * time.Second
	connectRetryMax     = 30 * time.Second
	// While the sink DB is unreachable a failed batch is held and retried, not
	// dropped. The run loop is blocked meanwhile, so new events wait in the
	// channel: memory stays bounded at sinkBufferSize+batchMaxRows rows, and
	// only overflow past that is lost (counted as buffer_full).
	unreachableRetryInitial = 1 * time.Second
	unreachableRetryMax     = 30 * time.Second
	pingTimeout             = 5 * time.Second
)

// noopSink drops events (used when no sink DB is configured).
type noopSink struct{}

func (noopSink) Record(UsageEvent) {}
func (noopSink) Close() error      { return nil }

// dbSink buffers events and flushes them in batches on a background goroutine.
// Overflow is dropped (and counted) rather than blocking the request path —
// billing-grade durability (outbox/WAL) is a later concern.
type dbSink struct {
	db      *common.DatabaseManager
	ch      chan UsageEvent
	done    chan struct{}
	wg      sync.WaitGroup
	dropped atomic.Int64
	m       *sinkMetrics
	// gaveUp is set (run goroutine only) once a batch is dropped at shutdown
	// because the DB is unreachable; later drained batches are then dropped
	// without another ping/insert, so Close can't outlast the pod's grace period.
	gaveUp bool
}

func (s *dbSink) Record(ev UsageEvent) {
	select {
	case s.ch <- ev:
	default:
		s.m.drop(dropBufferFull, 1)
		if n := s.dropped.Add(1); n%1000 == 1 {
			slog.Warn("metering: sink buffer full, dropping usage events", "dropped_total", n)
		}
	}
}

func (s *dbSink) Close() error {
	close(s.done)
	s.wg.Wait()
	if n := s.dropped.Load(); n > 0 {
		slog.Warn("metering: usage events dropped over lifetime", "dropped_total", n)
	}
	return nil
}

// connect opens the sink DB, retrying with capped backoff. It returns nil if
// Close is called before a connection succeeds. Runs off the request path, so the
// DB being slow/down never affects serving — events buffer until it is ready.
func (s *dbSink) connect() *common.DatabaseManager {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	logger := slog.Default()
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Error("metering: panic in connect cancel monitor", "recover", r, "stack", string(debug.Stack()))
			}
		}()
		select {
		case <-s.done:
			cancel()
		case <-ctx.Done():
		}
	}()

	backoff := connectRetryInitial
	for {
		db, err := common.GetDatabaseManagerWithContext(ctx, common.MeteringSink)
		if err == nil {
			slog.Info("metering: sink DB connected")
			return db
		}
		if ctx.Err() != nil {
			return nil
		}
		slog.Warn("metering: sink DB not ready, retrying in background", "error", err, "retry_in", backoff.String())
		timer := time.NewTimer(backoff)
		select {
		case <-s.done:
			timer.Stop()
			return nil
		case <-timer.C:
		}
		if backoff *= 2; backoff > connectRetryMax {
			backoff = connectRetryMax
		}
	}
}

func (s *dbSink) run() {
	defer s.wg.Done()

	// Connect lazily; until then events accumulate in the buffer (overflow drops).
	// A pre-set db (test injection) skips the connect step.
	if s.db == nil {
		db := s.connect()
		if db == nil {
			// Closed before the DB came up: what is still buffered is lost.
			s.m.drop(dropShutdown, len(s.ch))
			return
		}
		s.db = db
	}

	batch := make([]UsageEvent, 0, batchMaxRows)
	ticker := time.NewTicker(batchMaxWait)
	defer ticker.Stop()

	flush := func() {
		if len(batch) == 0 {
			return
		}
		s.write(batch)
		batch = batch[:0]
	}

	for {
		select {
		case ev := <-s.ch:
			batch = append(batch, ev)
			if len(batch) >= batchMaxRows {
				flush()
			}
		case <-ticker.C:
			flush()
		case <-s.done:
			// Drain what's buffered, then flush and exit.
			for {
				select {
				case ev := <-s.ch:
					batch = append(batch, ev)
					if len(batch) >= batchMaxRows {
						flush()
					}
				default:
					flush()
					return
				}
			}
		}
	}
}

// usageColumns is the fixed column order for inserts (matches UsageEvent db tags).
var usageColumns = []string{
	"id", "created_at", "tenant_id", "account_id", "user_id", "token_id", "api_key_id",
	"session_id", "attributes",
	"provider", "model", "requested_provider", "requested_model", "responded_model",
	"routing_reason", "routing_rule",
	"method", "path", "streaming",
	"status_code", "latency_ms", "ttft_ms", "request_id",
	"input_tokens", "output_tokens", "total_tokens",
	"cache_read_tokens", "cache_write_tokens", "service_tier",
	"cost_usd", "cache_savings_usd",
}

// sanitize strips what Postgres refuses (NUL in text, the \u0000 escape in jsonb), since
// one refused row fails the whole batch insert and drops every other row in it.
func sanitize(ev UsageEvent) UsageEvent {
	for _, f := range []*string{
		&ev.ID, &ev.TenantID, &ev.AccountID, &ev.UserID, &ev.TokenID, &ev.APIKeyID, &ev.SessionID,
		&ev.Provider, &ev.Model, &ev.RequestedProvider, &ev.RequestedModel, &ev.RespondedModel,
		&ev.RoutingReason, &ev.RoutingRule, &ev.Method, &ev.Path, &ev.RequestID, &ev.ServiceTier,
	} {
		*f = cleanText(*f)
	}
	ev.Attributes = stripNULEscapes(cleanText(ev.Attributes))
	return ev
}

// stripNULEscapes drops each \u0000 escape from a JSON document. It walks escapes in pairs,
// so an escaped backslash followed by literal "u0000" text is left intact and stays valid JSON.
func stripNULEscapes(s string) string {
	if !strings.Contains(s, `\u0000`) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] != '\\' || i+1 >= len(s) {
			b.WriteByte(s[i])
			continue
		}
		if strings.HasPrefix(s[i:], `\u0000`) {
			i += len(`\u0000`) - 1
			continue
		}
		b.WriteString(s[i : i+2])
		i++
	}
	return b.String()
}

func cleanText(s string) string {
	return strings.ToValidUTF8(strings.ReplaceAll(s, "\x00", ""), "\uFFFD")
}

// write inserts a batch. If the insert fails because the sink DB is unreachable
// (it does not answer a ping), the batch is held and retried with capped backoff
// until the DB is back, instead of being dropped. If the DB answers and still
// refuses the batch, retrying cannot help, so insertEach decides what is lost.
// On shutdown while the DB is down, one last attempt is made and the rest counted.
func (s *dbSink) write(batch []UsageEvent) {
	if s.gaveUp {
		s.m.drop(dropShutdown, len(batch))
		return
	}
	err := s.insert(batch)
	if err == nil {
		return
	}
	if !s.unavailable(err) {
		s.insertEach(batch, err)
		return
	}
	s.m.setRetrying(true)
	defer s.m.setRetrying(false)
	backoff := unreachableRetryInitial
	for {
		slog.Warn("metering: sink DB unreachable, holding batch", "rows", len(batch), "error", err, "retry_in", backoff.String())
		timer := time.NewTimer(backoff)
		select {
		case <-s.done:
			timer.Stop()
			if err = s.insert(batch); err != nil {
				slog.Error("metering: stopping while sink DB is unreachable, dropping what is left", "rows", len(batch), "error", err)
				s.m.drop(dropShutdown, len(batch))
				s.gaveUp = true
			}
			return
		case <-timer.C:
		}
		if err = s.insert(batch); err == nil {
			slog.Info("metering: sink DB reachable again, held batch written", "rows", len(batch))
			return
		}
		if !s.unavailable(err) {
			s.insertEach(batch, err)
			return
		}
		if backoff *= 2; backoff > unreachableRetryMax {
			backoff = unreachableRetryMax
		}
	}
}

// unavailable reports whether a failed insert should be held for retry: the DB is
// unreachable (no ping), or Postgres answered with a transient class — connection
// exception (08), insufficient resources (53, e.g. too many connections) or operator
// intervention (57, e.g. admin shutdown, starting up) — which a ping on a pooled
// connection can miss during a failover.
func (s *dbSink) unavailable(err error) bool {
	var pqErr *pq.Error
	// Class() slices Code[:2] and panics on a shorter code.
	if errors.As(err, &pqErr) && len(pqErr.Code) >= 2 {
		switch pqErr.Code.Class() {
		case "08", "53", "57":
			return true
		}
	}
	return !s.reachable()
}

// reachable reports whether the sink DB answers a ping.
func (s *dbSink) reachable() bool {
	ctx, cancel := context.WithTimeout(context.Background(), pingTimeout)
	defer cancel()
	return s.db.Db.PingContext(ctx) == nil
}

// insertEach handles a batch the reachable DB refused. Postgres refusals are retried one row
// at a time, so a bad row loses only itself. Any other refusal (e.g. ClickHouse) can't be split
// the same way, so the batch is dropped and counted rather than retried forever.
func (s *dbSink) insertEach(batch []UsageEvent, batchErr error) {
	var pqErr *pq.Error
	if !errors.As(batchErr, &pqErr) {
		slog.Error("metering: batch insert failed", "rows", len(batch), "error", batchErr)
		s.m.drop(dropInsertFailed, len(batch))
		return
	}
	if len(batch) == 1 {
		slog.Error("metering: usage row refused", "id", batch[0].ID, "error", batchErr)
		s.m.drop(dropRowRefused, 1)
		return
	}
	failed := 0
	for i := range batch {
		if err := s.insert(batch[i : i+1]); err != nil {
			failed++
			slog.Error("metering: usage row refused", "id", batch[i].ID, "error", err)
		}
	}
	s.m.drop(dropRowRefused, failed)
	slog.Warn("metering: batch insert refused, retried row by row", "rows", len(batch), "failed", failed, "error", batchErr)
}

// insert writes a batch as a single multi-row INSERT. DatabaseManager.Exec
// rebinds $N placeholders to the active driver (Postgres or ClickHouse).
func (s *dbSink) insert(evs []UsageEvent) error {
	n := len(usageColumns)
	var sb strings.Builder
	sb.WriteString("INSERT INTO llm_gateway_usage (")
	sb.WriteString(strings.Join(usageColumns, ","))
	sb.WriteString(") VALUES ")

	args := make([]any, 0, len(evs)*n)
	for i, ev := range evs {
		ev = sanitize(ev)
		if i > 0 {
			sb.WriteByte(',')
		}
		sb.WriteByte('(')
		for j := range n {
			if j > 0 {
				sb.WriteByte(',')
			}
			sb.WriteByte('$')
			sb.WriteString(strconv.Itoa(i*n + j + 1))
		}
		sb.WriteByte(')')
		args = append(args,
			ev.ID, ev.CreatedAt, ev.TenantID, ev.AccountID, ev.UserID, ev.TokenID, ev.APIKeyID,
			ev.SessionID, ev.Attributes,
			ev.Provider, ev.Model, ev.RequestedProvider, ev.RequestedModel, ev.RespondedModel,
			ev.RoutingReason, ev.RoutingRule,
			ev.Method, ev.Path, ev.Streaming,
			ev.StatusCode, ev.LatencyMS, ev.TTFTMs, ev.RequestID,
			ev.InputTokens, ev.OutputTokens, ev.TotalTokens,
			ev.CacheReadTokens, ev.CacheWriteTokens, ev.ServiceTier,
			ev.CostUsd, ev.CacheSavingsUsd,
		)
	}
	// Rebind $N -> the driver's placeholder style (no-op for Postgres, ? for
	// ClickHouse). Exec itself does not rebind, matching the llm-server convention.
	_, err := s.db.Exec(s.db.Db.Rebind(sb.String()), args...)
	return err
}

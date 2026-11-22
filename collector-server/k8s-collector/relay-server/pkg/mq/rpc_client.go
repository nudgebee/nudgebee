// pkg/mq/rpc_client.go
package mq

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"log/slog"
	"nudgebee/relay-server/pkg/config"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"go.opentelemetry.io/otel"
)

// HeaderRelayInstance names the publisher's RPCClient instance on each request,
// so the register session can tell whether the caller awaiting this correlation
// ID lives in its own process. See DeliverLocal.
const HeaderRelayInstance = "x-relay-instance"

// HeaderRelayDeadline carries the publishing caller's deadline as Unix
// nanoseconds, so the register session waits out the remainder of the caller's
// budget rather than starting a fresh full-length timer when the message is
// delivered. Without it a message that queued behind a saturated prefetch
// window was granted its whole timeout again on top of the time it had already
// spent waiting.
const HeaderRelayDeadline = "x-relay-deadline-unix-nano"

// HeaderRelayFanout marks a reply to a request that was fanned out to several
// sessions (see SyncExchangeName). Every session answers and the caller
// settles on them as CallFanout describes; an answer that arrives after that
// finds the correlation ID retired — expected, so not worth a warning each.
const HeaderRelayFanout = "x-relay-fanout"

// DeadlineFromHeaders reads the publisher's deadline back off a delivery,
// reporting false when the header is absent — which is both the pre-upgrade
// wire format and any caller whose context carried no deadline. Callers fall
// back to their configured timeout in that case.
//
// AMQP field tables normalise integers to whatever width fits, so accept the
// signed widths amqp091 can hand back rather than asserting int64.
func DeadlineFromHeaders(headers amqp.Table) (time.Time, bool) {
	var nanos int64
	switch v := headers[HeaderRelayDeadline].(type) {
	case int64:
		nanos = v
	case int32:
		nanos = int64(v)
	case int:
		nanos = int64(v)
	default:
		return time.Time{}, false
	}
	return time.Unix(0, nanos), true
}

// RPCClient defines a simple RabbitMQ-backed RPC interface.
type RPCClient interface {
	Call(ctx context.Context, exchange, routingKey string, payload []byte, corrID string) ([]byte, error)
	// CallFanout publishes a request that several sessions answer (the sync
	// exchange) and settles it from all their answers: once every one of the
	// sessions expected has answered — or, short of that, fanoutReplyGrace
	// after the first answer — it returns them merged (MergeFanoutReplies), so
	// a datasource any replica failed to apply reads as failed. An error
	// envelope settles it at once. sessions <= 0 means the number is unknown.
	CallFanout(ctx context.Context, exchange, routingKey string, payload []byte, corrID string, sessions int) ([]byte, error)
	// InstanceID identifies this client, and so this process, on the wire.
	InstanceID() string
	// DeliverLocal hands a reply straight to a caller blocked in Call within
	// this process, reporting whether one was waiting.
	DeliverLocal(corrID string, body []byte) bool
	// AbandonCh returns a channel that closes when the caller which published
	// corrID from this process stops waiting for it. Only meaningful for
	// correlation IDs this process published — see the doc comment on the
	// method for why an unknown ID yields an already-closed channel.
	AbandonCh(corrID string) <-chan struct{}
	Close()
}

// replyPrefetchCount bounds how many agent replies the broker may have in
// flight to this process at once. Replies are the large payloads in this
// system — tens of megabytes for a wide prometheus query — and the relay
// cannot refuse one it has been pushed, so this times the broker's message
// cap is memory a burst can claim before anything else runs.
//
// It is not a limit on concurrent callers: dispatchLoop acks each reply as
// soon as it is handed to its waiting Call, so a slot is held for one loop
// iteration, not for the caller's handling of the reply.
const replyPrefetchCount = 4

// ErrUnroutable indicates an AMQP message was returned because no queue was bound to the routing key.
var ErrUnroutable = errors.New("message unroutable")

// ErrDuplicateCorrID indicates a call was refused because another call from
// this process is still waiting on the same correlation ID. Replies are matched
// by that ID alone, so letting both wait would hand one caller the other's
// answer and leave the other waiting until its deadline.
var ErrDuplicateCorrID = errors.New("a request with this id is already in flight")

// alreadyAbandoned is the channel AbandonCh hands back for a correlation ID it
// no longer holds. It is closed once at init and shared: every such caller is
// abandoned by definition, so they can all read the same closed channel.
var alreadyAbandoned = func() chan struct{} {
	ch := make(chan struct{})
	close(ch)
	return ch
}()

// pendingCall is the state a blocked Call leaves behind for the reply path.
//
// resp carries the reply. abandon is closed when the caller gives up, which is
// the only signal the register session has that the work it is holding a
// RabbitMQ prefetch slot for is no longer wanted: a caller's HTTP client
// disconnecting cancels its context long before the relay's own timeout
// expires, and nothing on the delivery side could previously observe that.
type pendingCall struct {
	resp    chan []byte
	abandon chan struct{}
	err     chan error

	// fanout is set for a call published to every session of an account
	// (CallFanout). Every replica must apply it, so the call collects their
	// answers until all expected sessions have answered (or fanoutReplyGrace
	// after the first, for sessions that never answer) and settles on them
	// merged.
	fanout   bool
	expected int
	mu       sync.Mutex
	replies  [][]byte
}

// fanoutReplyGrace is how long a fanned-out call waits, after its first
// answer, for the other sessions it expects. A session that never answers — its
// relay predates sync queues, or its liveness entry outlived it — costs a
// save this much, not the call's whole deadline.
var fanoutReplyGrace = 3 * time.Second

// ClientImpl manages the AMQP connection, channels, and request/response dispatch.
type ClientImpl struct {
	connMgr    *ConnectionManager
	exchange   string
	topology   TenantEnsurer
	pubCh      *amqp.Channel
	consCh     *amqp.Channel
	replyQ     amqp.Queue
	pending    sync.Map // corrID → *pendingCall
	closeErrCh chan *amqp.Error
	initOnce   sync.Once
	logger     *slog.Logger
	cfg        *config.Config
	instanceID string
}

// NewRPCClient constructs and connects an RPCClient, wiring in auto-reconnect.
func NewRPCClient(cm *ConnectionManager, logger *slog.Logger, cfg *config.Config) (RPCClient, error) {
	client := &ClientImpl{
		connMgr:    cm,
		exchange:   cfg.RabbitMQ.ExchangeName,
		closeErrCh: make(chan *amqp.Error, 1),
		logger:     logger,
		cfg:        cfg,
		instanceID: uuid.NewString(),
	}
	// initial setup
	if err := client.reconnect(); err != nil {
		return nil, err
	}
	return client, nil
}

// reconnect sets up topology, publisher and consumer channels, and reply queue.
func (c *ClientImpl) reconnect() error {
	c.logger.Info("RPCClient: setting up channels and topology")

	// cleanup old channels
	if c.pubCh != nil {
		_ = c.pubCh.Close()
	}
	if c.consCh != nil {
		_ = c.consCh.Close()
	}

	// 1) declare exchanges & per-tenant setup via Topology
	topo, err := NewTopology(c.connMgr, c.cfg)
	if err != nil {
		return fmt.Errorf("topology init: %w", err)
	}

	// 2) open publisher channel
	pubCh, err := c.connMgr.GetChannel(context.Background())
	if err != nil {
		return fmt.Errorf("open pub channel: %w", err)
	}
	pubClose := pubCh.NotifyClose(make(chan *amqp.Error, 1))
	retCh := pubCh.NotifyReturn(make(chan amqp.Return, 100))

	// 3) open consumer channel for replies
	consCh, err := c.connMgr.GetChannel(context.Background())
	if err != nil {
		pubCh.Close() // nolint:errcheck
		return fmt.Errorf("open cons channel: %w", err)
	}
	consClose := consCh.NotifyClose(make(chan *amqp.Error, 1))

	// 4) declare auto-deleted reply queue
	replyQ, err := consCh.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		consCh.Close() // nolint:errcheck
		pubCh.Close()  // nolint:errcheck
		return fmt.Errorf("declare reply queue: %w", err)
	}

	// 4.5) apply QoS to reply consumer to avoid unbounded prefetch
	if err := consCh.Qos(replyPrefetchCount, 0, false); err != nil {
		consCh.Close() // nolint:errcheck
		pubCh.Close()  // nolint:errcheck
		return fmt.Errorf("reply channel qos: %w", err)
	}

	// 5) start consuming replies.
	//
	// autoAck must stay false for the Qos above to mean anything: AMQP ignores
	// prefetch entirely for no-ack consumers, so this channel previously had no
	// bound at all on how many multi-megabyte agent replies the broker could
	// push at once — the relay's OOM exposure. dispatchLoop acks every delivery
	// unconditionally, including ones with no waiting caller, so the prefetch
	// window can never stall.
	msgs, err := consCh.Consume(replyQ.Name, "", false, true, false, false, nil)
	if err != nil {
		consCh.Close() // nolint:errcheck
		pubCh.Close()  // nolint:errcheck
		return fmt.Errorf("consume replies: %w", err)
	}

	// commit new state
	c.pubCh = pubCh
	c.consCh = consCh
	c.replyQ = replyQ
	c.topology = topo

	// watch for channel closes
	go func() {
		if e := <-pubClose; e != nil {
			c.closeErrCh <- e
		}
	}()
	go func() {
		if e := <-consClose; e != nil {
			c.closeErrCh <- e
		}
	}()

	// start dispatching replies and returns
	go c.dispatchLoop(msgs)
	go c.dispatchReturns(retCh)

	// on first connect, start watching
	c.initOnce.Do(func() {
		go c.watchDisconnect()
	})

	c.logger.Info("RPCClient: connected and dispatch loop running")
	return nil
}

// watchDisconnect triggers reconnect on any channel or connection closure.
func (c *ClientImpl) watchDisconnect() {
	c.logger.Info("RPCClient: watching for disconnects")
	for err := range c.closeErrCh {
		c.logger.Warn("RPCClient: detected close, reconnecting", "error", err)
		backoff := time.Second
		for {
			if err := c.reconnect(); err != nil {
				c.logger.Error("RPCClient: reconnect failed", "error", err)
				time.Sleep(backoff)
				if backoff < time.Minute {
					backoff *= 2
				}
				continue
			}
			break
		}
	}
}

// dispatchLoop sends incoming reply messages to the right pending caller.
func (c *ClientImpl) dispatchLoop(msgs <-chan amqp.Delivery) {
	c.logger.Info("RPCClient: dispatch loop started")
	for d := range msgs {
		// LoadAndDelete so this and DeliverLocal retire a pending entry
		// atomically — whichever path reaches the caller first wins, and the
		// other cannot send on an already-closed channel.
		if !c.deliver(d.CorrelationId, d.Body) {
			if fanout, _ := d.Headers[HeaderRelayFanout].(bool); fanout {
				// The call was already settled by other sessions' answers. A
				// late one that reports a failure is still worth seeing: that
				// replica did not apply the change.
				if FanoutReplyFailed(d.Body) {
					c.logger.Warn("RPCClient: a replica answered after another and reported a failure", "corrID", d.CorrelationId,
						"body", truncateForLog(d.Body, 512))
				} else {
					c.logger.Debug("RPCClient: fanned-out request already answered by another session", "corrID", d.CorrelationId)
				}
			} else {
				c.logger.Warn("RPCClient: no pending channel for corrID", "corrID", d.CorrelationId)
			}
		}
		// Ack regardless: an undelivered reply has nowhere else to go, and
		// leaving it unacked would consume a prefetch slot permanently.
		if err := d.Ack(false); err != nil {
			c.logger.Warn("RPCClient: ack reply failed", "corrID", d.CorrelationId, "err", err)
		}
	}
	c.logger.Warn("RPCClient: reply consumer closed")
}

// dispatchReturns delivers returned unroutable messages to pending callers.
func (c *ClientImpl) dispatchReturns(returns <-chan amqp.Return) {
	for r := range returns {
		if c.logger != nil {
			c.logger.Warn("RPCClient: unroutable message returned",
				"corrID", r.CorrelationId,
				"routingKey", r.RoutingKey,
				"replyCode", r.ReplyCode,
				"replyText", r.ReplyText,
			)
		}
		if !c.deliverErr(r.CorrelationId, fmt.Errorf("%w (code %d: %s): no queue bound for routing key %q", ErrUnroutable, r.ReplyCode, r.ReplyText, r.RoutingKey)) {
			if c.logger != nil {
				c.logger.Warn("RPCClient: no pending channel for corrID", "corrID", r.CorrelationId)
			}
		}
	}
}

// deliverErr notifies a waiting pendingCall of an unroutable return error.
func (c *ClientImpl) deliverErr(corrID string, err error) bool {
	callAny, ok := c.pending.LoadAndDelete(corrID)
	if !ok {
		return false
	}
	call := callAny.(*pendingCall)
	call.err <- err
	close(call.err)
	return true
}

// deliver hands body to the caller waiting on corrID, reporting whether there
// was one. The response channel is buffered, so this never blocks even if the
// caller has already given up.
//
// For a fanned-out call an answer is collected rather than delivered: the
// call settles on all answers merged once every expected session has
// answered, or fanoutReplyGrace after the first. An error envelope (the
// replica's agent went away, say) settles it at once — that replica applied
// nothing. A collected answer still reports true, so the caller is not logged
// as gone.
func (c *ClientImpl) deliver(corrID string, body []byte) bool {
	callAny, ok := c.pending.Load(corrID)
	if !ok {
		return false
	}
	call := callAny.(*pendingCall)
	if !call.fanout || isErrorEnvelope(body) {
		return c.retire(corrID, body)
	}
	call.mu.Lock()
	call.replies = append(call.replies, body)
	n := len(call.replies)
	merged := MergeFanoutReplies(call.replies)
	call.mu.Unlock()
	switch {
	case call.expected > 0 && n >= call.expected:
		return c.retire(corrID, merged)
	case n == 1:
		time.AfterFunc(fanoutReplyGrace, func() {
			call.mu.Lock()
			got := len(call.replies)
			merged := MergeFanoutReplies(call.replies)
			call.mu.Unlock()
			if c.retire(corrID, merged) && c.logger != nil {
				c.logger.Warn("RPCClient: not every session answered a fanned-out request in time; settling on the answers received",
					"corrID", corrID, "expected", call.expected, "answers", got)
			}
		})
	}
	return true
}

// retire hands body to the caller waiting on corrID and removes the entry.
func (c *ClientImpl) retire(corrID string, body []byte) bool {
	callAny, ok := c.pending.LoadAndDelete(corrID)
	if !ok {
		return false
	}
	call := callAny.(*pendingCall)
	call.resp <- body
	close(call.resp)
	return true
}

// AbandonCh returns a channel that closes once the caller which published
// corrID from this process has stopped waiting.
//
// An unknown correlation ID yields an already-closed channel rather than nil.
// Callers only ask about IDs stamped with this process's instance header, so
// "unknown" means the Call has already retired the entry — the caller is gone,
// which is exactly what a closed channel signals. Returning nil would instead
// block the caller's select forever, which is the bug this exists to fix.
func (c *ClientImpl) AbandonCh(corrID string) <-chan struct{} {
	if callAny, ok := c.pending.Load(corrID); ok {
		return callAny.(*pendingCall).abandon
	}
	return alreadyAbandoned
}

// InstanceID identifies this client, and so this process, on the wire.
func (c *ClientImpl) InstanceID() string { return c.instanceID }

// DeliverLocal hands a reply straight to a caller blocked in Call within this
// process, bypassing the broker.
//
// The relay is both the publisher of a request and — via the register session
// holding the agent's WebSocket — the receiver of its reply. When both sit in
// the same process, which is every request at the chart's default
// replicaCount: 1, publishing the reply serialises a payload out to RabbitMQ
// only for this client's own consumer to reassemble it. Callers must fall back
// to publishing when this returns false: the waiter is then on another replica
// (or has already timed out).
func (c *ClientImpl) DeliverLocal(corrID string, body []byte) bool {
	return c.deliver(corrID, body)
}

// Call sends an RPC request and blocks until a reply or context cancellation.
func (c *ClientImpl) Call(
	ctx context.Context,
	exchange, routingKey string,
	payload []byte,
	corrID string,
) ([]byte, error) {
	return c.call(ctx, exchange, routingKey, payload, corrID, &pendingCall{})
}

// CallFanout sends a request every session of an account answers. See the
// RPCClient interface.
func (c *ClientImpl) CallFanout(
	ctx context.Context,
	exchange, routingKey string,
	payload []byte,
	corrID string,
	sessions int,
) ([]byte, error) {
	return c.call(ctx, exchange, routingKey, payload, corrID, &pendingCall{fanout: true, expected: sessions})
}

func (c *ClientImpl) call(
	ctx context.Context,
	exchange, routingKey string,
	payload []byte,
	corrID string,
	call *pendingCall,
) ([]byte, error) {
	// topology should already exist from register call

	// prepare a response channel
	call.resp = make(chan []byte, 1)
	call.abandon = make(chan struct{})
	call.err = make(chan error, 1)
	if _, taken := c.pending.LoadOrStore(corrID, call); taken {
		return nil, fmt.Errorf("%w: %s", ErrDuplicateCorrID, corrID)
	}

	// Inject the active W3C trace context into the AMQP headers so the
	// in-cluster agent consuming this message can continue the same trace.
	headers := amqp.Table{}
	otel.GetTextMapPropagator().Inject(ctx, amqpHeaderCarrier(headers))

	// Name ourselves so the register session consuming this request knows
	// whether the caller it must reply to is in its own process.
	headers[HeaderRelayInstance] = c.instanceID

	// Publish our deadline so the delivery side can spend what is left of it
	// rather than restarting the clock. See HeaderRelayDeadline.
	if deadline, ok := ctx.Deadline(); ok {
		headers[HeaderRelayDeadline] = deadline.UnixNano()
	}

	// publish the RPC request with mandatory=true so unroutable messages are returned
	err := c.pubCh.PublishWithContext(
		ctx,
		exchange,
		routingKey,
		true, false,
		amqp.Publishing{
			ContentType:   "application/json",
			Body:          payload,
			CorrelationId: corrID,
			ReplyTo:       c.replyQ.Name,
			Headers:       headers,
		},
	)
	if err != nil {
		c.pending.CompareAndDelete(corrID, call)
		return nil, fmt.Errorf("publish rpc request: %w", err)
	}

	// wait for either the reply, return error, or context cancellation
	select {
	case resp := <-call.resp:
		return resp, nil
	case err := <-call.err:
		return nil, err
	case <-ctx.Done():
		// CompareAndDelete so this races cleanly with a reply arriving at the
		// same instant: whichever path retires the entry wins, and abandon is
		// only closed when we are the one who retired it. Comparing against our
		// own call also keeps us from removing a later call that reused the ID
		// after a reply retired ours.
		if c.pending.CompareAndDelete(corrID, call) {
			close(call.abandon)
		}
		return nil, ctx.Err()
	}
}

// Close gracefully tears down channels and the underlying connection.
func (c *ClientImpl) Close() {
	c.logger.Info("RPCClient: closing")
	if c.pubCh != nil {
		_ = c.pubCh.Close()
	}
	if c.consCh != nil {
		_ = c.consCh.Close()
	}
	if c.connMgr != nil {
		c.connMgr.Close()
	}
}

// isErrorEnvelope reports whether body is a relay error envelope rather than
// an agent's answer.
func isErrorEnvelope(body []byte) bool {
	var r struct {
		Action string `json:"action"`
	}
	return json.Unmarshal(body, &r) == nil && r.Action == "error"
}

// MergeFanoutReplies combines the config sync acks of several replicas into
// one, so the caller — which judges each datasource by its entry in the
// ack's "datasources" — sees a datasource as failed when any replica failed
// to apply it, not only when the replica that happened to answer first did.
//
// The first reply is the base. Each datasource entry is replaced by the first
// non-ok entry for the same id from any reply, and entries only some replies
// carry are added. status is "partial" when any entry, or any reply's own
// status, is not ok. A reply that
// is not a parseable ack is returned as it is when it reports a failure (it
// cannot be merged, and must not be lost).
func MergeFanoutReplies(replies [][]byte) []byte {
	if len(replies) == 0 {
		return nil
	}
	if len(replies) == 1 {
		return replies[0]
	}
	type entry = map[string]any
	var base map[string]any
	var order []string
	byID := map[string]entry{}
	status := "ok"
	for _, body := range replies {
		var ack map[string]any
		if json.Unmarshal(body, &ack) != nil {
			if FanoutReplyFailed(body) {
				return body
			}
			continue
		}
		if base == nil {
			base = ack
		}
		if s, _ := ack["status"].(string); s != "" && s != "ok" {
			status = "partial"
		}
		list, _ := ack["datasources"].([]any)
		for _, item := range list {
			e, ok := item.(map[string]any)
			if !ok {
				continue
			}
			id, _ := e["id"].(string)
			prev, seen := byID[id]
			if !seen {
				order = append(order, id)
			}
			if !seen || (prev["status"] == "ok" && e["status"] != "ok") {
				byID[id] = e
			}
		}
	}
	if base == nil {
		return replies[0]
	}
	merged := make([]any, 0, len(order))
	for _, id := range order {
		e := byID[id]
		if e["status"] != "ok" {
			status = "partial"
		}
		merged = append(merged, e)
	}
	if len(merged) > 0 {
		base["datasources"] = merged
	}
	base["status"] = status
	out, err := json.Marshal(base)
	if err != nil {
		return replies[0]
	}
	return out
}

// FanoutReplyFailed reports whether a replica's reply to a fanned-out request
// is an error envelope or an ack that lists datasources it did not apply.
func FanoutReplyFailed(body []byte) bool {
	var r struct {
		Action string `json:"action"`
		Status string `json:"status"`
	}
	if json.Unmarshal(body, &r) != nil {
		return false
	}
	return r.Action == "error" || (r.Status != "" && r.Status != "ok")
}

func truncateForLog(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n]) + "…"
	}
	return string(b)
}

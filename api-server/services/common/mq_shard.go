package common

// Tenant-sharded queues: one logical queue split into a queue per dedicated
// tenant plus N hashed shared queues, so one tenant's burst stops delaying
// everyone else. Design: docs/ee/tenant-sharded-alert-queues-spec.md.
//
// Three rules keep it from losing messages:
//   - Every pod (API and worker) declares the active shard queues on a
//     connection of its own, and publishers route only to queues this pod has
//     declared. Anything else goes to the legacy queue, which always has a
//     consumer. Shard publishes are not mandatory, so a missing queue would
//     otherwise drop them without an error.
//   - Retired queues are never declared, only consumed passively, then deleted
//     once empty and unused. Declaring them would re-create a queue another pod
//     just deleted.
//   - A marker queue records the sharded queue names, so a pod whose config no
//     longer lists a queue that still holds messages drains it instead of
//     stranding them.

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"nudgebee/services/config"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/wagslane/go-rabbitmq"
)

// MqShardKind says what a queue holds.
type MqShardKind string

const (
	MqShardKindLegacy    MqShardKind = "legacy"
	MqShardKindShared    MqShardKind = "shared"
	MqShardKindDedicated MqShardKind = "dedicated"
)

const (
	mqShardRedeclareEvery = time.Minute
	mqShardOpTimeout      = 10 * time.Second
)

// mqShardRetirePoll is how often a draining retired queue is checked. A var so
// tests can shorten it.
var mqShardRetirePoll = 15 * time.Second

// MqShardQueue is one physical queue of a sharded logical queue. Its name is
// also its routing key.
type MqShardQueue struct {
	Name    string
	Kind    MqShardKind
	Workers int
	Retired bool
}

// MqShardSetup describes a logical queue that may be sharded.
type MqShardSetup struct {
	// Logical is the MQ_SHARDING key, e.g. config.MqShardingEventEnrich.
	Logical string
	// Exchange is the direct exchange every queue of this logical queue binds to.
	Exchange string
	// Queue is the legacy queue name, which is also its routing key. Shard names
	// are derived from it.
	Queue string
	// Workers is the legacy queue's worker count while unsharded.
	Workers int
	// Durable must match how the legacy queue is declared.
	Durable bool
	// Processor returns the handler for one physical queue.
	Processor func(q MqShardQueue) func(ctx context.Context, data []byte) error
}

type mqShardState struct {
	setup   MqShardSetup
	spec    *config.MqShardSpec // nil while unsharded
	queues  []MqShardQueue      // legacy first, then active, then retired
	shared  []string            // active hashed queue names, by shard index
	tenants map[string]string   // dedicated tenant -> queue name

	declaredMu sync.RWMutex
	declared   map[string]bool

	connMu sync.Mutex
	conn   *amqp.Connection

	drainingMu sync.Mutex
	draining   map[string]bool
}

var (
	mqShardsMu sync.RWMutex
	mqShards   = map[string]*mqShardState{}
)

func mqShardSharedName(queue string, i int) string { return fmt.Sprintf("%s.shard-%d", queue, i) }

func mqShardDedicatedName(queue, tenant string) string { return queue + ".t-" + tenant }

// mqShardMarkerName is outside the "<queue>." prefix, so a queue policy
// written for the shard queues (a length cap, say) can't drop the marker.
func mqShardMarkerName(queue string) string { return "shard-config." + queue }

// mqJumpHash is Lamping & Veach's jump consistent hash: going from n to n+1
// buckets moves only 1/(n+1) of the keys.
func mqJumpHash(key uint64, buckets int) int {
	var b, j int64 = -1, 0
	for j < int64(buckets) {
		b = j
		key = key*2862933555777941757 + 1
		j = int64(float64(b+1) * (float64(int64(1)<<31) / float64((key>>33)+1)))
	}
	return int(b)
}

// mqShardIndex picks the hashed shard for a tenant. Pinned by golden cases in
// the tests: any other implementation (e.g. a Python port) must match them.
func mqShardIndex(tenantID string, shards int) int {
	return mqJumpHash(uint64(crc32.ChecksumIEEE([]byte(tenantID))), shards)
}

func newMqShardState(setup MqShardSetup, spec *config.MqShardSpec) *mqShardState {
	st := &mqShardState{
		setup:    setup,
		spec:     spec,
		tenants:  map[string]string{},
		declared: map[string]bool{},
		draining: map[string]bool{},
	}
	if spec == nil {
		st.queues = []MqShardQueue{{Name: setup.Queue, Kind: MqShardKindLegacy, Workers: setup.Workers}}
		return st
	}
	// Sharded: only fallbacks are routed to the legacy queue, but it keeps today's
	// workers so a backlog there when sharding is turned on drains at today's
	// rate. Idle workers hold no database connection.
	st.queues = []MqShardQueue{{Name: setup.Queue, Kind: MqShardKindLegacy, Workers: setup.Workers}}
	for i := 0; i < spec.Shards; i++ {
		name := mqShardSharedName(setup.Queue, i)
		st.shared = append(st.shared, name)
		st.queues = append(st.queues, MqShardQueue{Name: name, Kind: MqShardKindShared, Workers: spec.SharedWorkers})
	}
	for _, tenant := range spec.Dedicated {
		name := mqShardDedicatedName(setup.Queue, tenant)
		st.tenants[tenant] = name
		st.queues = append(st.queues, MqShardQueue{Name: name, Kind: MqShardKindDedicated, Workers: spec.DedicatedWorkers})
	}
	for i := spec.Shards; i < spec.RetiredShards; i++ {
		st.queues = append(st.queues, MqShardQueue{Name: mqShardSharedName(setup.Queue, i), Kind: MqShardKindShared, Workers: 1, Retired: true})
	}
	for _, tenant := range spec.RetiredDedicated {
		st.queues = append(st.queues, MqShardQueue{Name: mqShardDedicatedName(setup.Queue, tenant), Kind: MqShardKindDedicated, Workers: 1, Retired: true})
	}
	return st
}

// target is the queue a tenant's messages belong in, before the declared check.
func (st *mqShardState) target(tenantID string) (string, MqShardKind) {
	if name, ok := st.tenants[tenantID]; ok {
		return name, MqShardKindDedicated
	}
	if tenantID == "" {
		return st.shared[0], MqShardKindShared
	}
	return st.shared[mqShardIndex(tenantID, len(st.shared))], MqShardKindShared
}

func (st *mqShardState) isDeclared(name string) bool {
	st.declaredMu.RLock()
	defer st.declaredMu.RUnlock()
	return st.declared[name]
}

func (st *mqShardState) setDeclared(name string, ok bool) {
	st.declaredMu.Lock()
	defer st.declaredMu.Unlock()
	st.declared[name] = ok
}

// MqShardPublish publishes a tenant's message to its shard queue, or to
// routingKey when the queue isn't sharded. A shard publish is mandatory: if the
// shard queue is gone (a pod on an older config still routes to a queue a newer
// one retired and deleted), the broker returns the message and it is
// republished to the legacy queue instead of dropped.
func MqShardPublish(logical, exchange, routingKey, tenantID string, message any, opts ...MqPublishOption) error {
	rk := MqShardRoute(logical, routingKey, tenantID)
	if rk != routingKey {
		opts = append(opts, mqPublishWithShardRedirect())
	}
	return MqPublish(exchange, rk, message, opts...)
}

// handleShardReturn handles a shard publish the broker could not route: the
// queue is marked undeclared on this pod, so later publishes for it go to the
// legacy queue, and this message is republished there.
func handleShardReturn(r rabbitmq.Return) {
	var st *mqShardState
	mqShardsMu.RLock()
	for _, s := range mqShards {
		if s.setup.Exchange == r.Exchange && strings.HasPrefix(r.RoutingKey, s.setup.Queue+".") {
			st = s
			break
		}
	}
	mqShardsMu.RUnlock()
	if st == nil {
		slog.Error("rbmq: unroutable shard message with no sharded queue to fall back to; dropped",
			"exchange", r.Exchange, "routing_key", r.RoutingKey, "reply_text", r.ReplyText)
		return
	}
	st.setDeclared(r.RoutingKey, false)
	MetricsMqShardFallback(context.Background(), st.setup.Logical)
	slog.Warn("rbmq: shard queue is gone; redirecting to the legacy queue",
		"routing_key", r.RoutingKey, "legacy", st.setup.Queue, "reply_text", r.ReplyText)
	opts := []MqPublishOption{MqPublishWithBackgroundRetry()}
	if r.DeliveryMode == amqp.Persistent {
		opts = append(opts, MqPublishWithPersistentDelivery())
	}
	// Off the library's return goroutine: a publish can block on the network.
	body := r.Body
	go func() {
		if err := MqPublish(r.Exchange, st.setup.Queue, body, opts...); err != nil {
			slog.Error("rbmq: failed to redirect returned shard message", "error", err, "legacy", st.setup.Queue)
		}
	}()
}

// MqShardRoute returns the routing key to publish a tenant's message with. It
// is routingKey itself when the queue is not sharded, and also when the
// tenant's queue has not been declared by this pod yet: the legacy queue is
// always consumed, so the message is late at worst, never dropped.
func MqShardRoute(logical, routingKey, tenantID string) string {
	mqShardsMu.RLock()
	st := mqShards[logical]
	mqShardsMu.RUnlock()
	if st == nil || st.spec == nil || st.setup.Queue != routingKey {
		return routingKey
	}
	name, kind := st.target(tenantID)
	if !st.isDeclared(name) {
		MetricsMqShardFallback(context.Background(), logical)
		return routingKey
	}
	MetricsMqShardPublished(context.Background(), logical, string(kind))
	return name
}

// MqShardStart registers a logical queue and starts consuming every physical
// queue it has. With the queue absent from MQ_SHARDING it consumes only the
// legacy queue, exactly as a plain MqConsume would, plus a passive check for
// queues left behind by an earlier sharded config.
func MqShardStart(setup MqShardSetup) {
	var spec *config.MqShardSpec
	if s, ok := config.Config.MqSharding[setup.Logical]; ok {
		spec = &s
	}
	st := newMqShardState(setup, spec)

	mqShardsMu.Lock()
	mqShards[setup.Logical] = st
	mqShardsMu.Unlock()

	if spec != nil {
		names := make([]string, 0, len(st.queues))
		for _, q := range st.queues {
			label := fmt.Sprintf("%s(%s,%d", q.Name, q.Kind, q.Workers)
			if q.Retired {
				label += ",retired"
			}
			names = append(names, label+")")
		}
		slog.Info("rbmq: queue is sharded by tenant", "queue", setup.Logical, "queues", names,
			"workers_per_pod", config.MqShardWorkers(*spec, setup.Workers))
	}

	for _, q := range st.queues {
		if q.Retired {
			st.startDrain(q)
			continue
		}
		if err := st.consume(q); err != nil {
			slog.Error("rbmq: failed to start shard consumer", "error", err, "queue", q.Name)
		}
	}
	go st.declareLoop()
}

func (st *mqShardState) consume(q MqShardQueue, opts ...MqConsumeOption) error {
	if st.setup.Durable {
		opts = append(opts, MqConsumeWithDurableQueue())
	}
	return MqConsume(st.setup.Exchange, q.Name, q.Name, q.Workers, st.setup.Processor(q), opts...)
}

// declareLoop keeps a connection of its own (go-rabbitmq does not expose a raw
// channel) and declares the active queues on every (re)connect, and again every
// minute while any declare is failing. It also runs the marker guard: on every
// connect, and every minute on pods that drain queues, because a pod that read
// the marker while another pod held it saw nothing. On an unsharded install
// with no marker (never sharded, or everything drained) it closes its
// connection and exits.
func (st *mqShardState) declareLoop() {
	rewritten := false
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			time.Sleep(consumerReconnectDelay(attempt))
		}
		conn, err := amqp.DialConfig(rbmqURL(), amqp.Config{Dial: amqp.DefaultDial(rbmqDialTimeout)})
		if err != nil {
			if shouldLogConsumerRetry(attempt) {
				slog.Error("rbmq: shard declarer failed to connect", "error", err, "queue", st.setup.Logical, "attempt", attempt+1)
			}
			continue
		}
		attempt = 0
		closed := conn.NotifyClose(make(chan *amqp.Error, 1))
		st.connMu.Lock()
		st.conn = conn
		st.connMu.Unlock()

		allOK := st.declareAll()
		// The first successful guard on this process rewrites the marker; later
		// runs only read it.
		gone, err := st.guard(!rewritten)
		if err != nil {
			slog.Error("rbmq: shard marker guard failed, will retry", "error", err, "queue", st.setup.Logical)
		} else {
			rewritten = true
		}
		if st.idle(gone, conn) {
			return
		}

		ticker := time.NewTicker(mqShardRedeclareEvery)
	wait:
		for {
			select {
			case cerr := <-closed:
				if cerr != nil {
					slog.Warn("rbmq: shard declarer connection lost", "error", cerr, "queue", st.setup.Logical)
				}
				break wait
			case <-ticker.C:
				if !allOK {
					allOK = st.declareAll()
				}
				if config.RunsBackgroundJobs() || !rewritten {
					gone, err := st.guard(!rewritten)
					if err != nil {
						slog.Error("rbmq: shard marker guard failed, will retry", "error", err, "queue", st.setup.Logical)
					} else {
						rewritten = true
					}
					if st.idle(gone, conn) {
						ticker.Stop()
						return
					}
				}
			}
		}
		ticker.Stop()
		st.connMu.Lock()
		st.conn = nil
		st.connMu.Unlock()
		slog.Warn("rbmq: shard declarer connection closed, reconnecting", "queue", st.setup.Logical)
	}
}

// idle closes the declarer connection and reports true when there is nothing
// left for it to do: sharding is off and no marker exists.
func (st *mqShardState) idle(markerGone bool, conn *amqp.Connection) bool {
	if st.spec != nil || !markerGone {
		return false
	}
	st.connMu.Lock()
	st.conn = nil
	st.connMu.Unlock()
	_ = conn.Close()
	return true
}

// withChannel runs fn on a fresh channel of the declarer's connection. A fresh
// channel per operation, because a failed passive declare or delete closes it.
func (st *mqShardState) withChannel(fn func(ch *amqp.Channel) error) error {
	st.connMu.Lock()
	conn := st.conn
	st.connMu.Unlock()
	if conn == nil || conn.IsClosed() {
		return ErrRbmqNoConn
	}
	ch, err := conn.Channel()
	if err != nil {
		return err
	}
	defer func() { _ = ch.Close() }()
	return fn(ch)
}

// declareAll declares the exchange and every active shard queue with its
// binding. The legacy queue is not declared here: its own consumer always has.
func (st *mqShardState) declareAll() bool {
	if st.spec == nil {
		return true
	}
	allOK := true
	for _, q := range st.queues {
		if q.Kind == MqShardKindLegacy || q.Retired {
			continue
		}
		err := st.withChannel(func(ch *amqp.Channel) error {
			if err := ch.ExchangeDeclare(st.setup.Exchange, amqp.ExchangeDirect, true, false, false, false, nil); err != nil {
				return fmt.Errorf("declare exchange: %w", err)
			}
			if _, err := ch.QueueDeclare(q.Name, st.setup.Durable, false, false, false, nil); err != nil {
				return fmt.Errorf("declare queue: %w", err)
			}
			if err := ch.QueueBind(q.Name, q.Name, st.setup.Exchange, false, nil); err != nil {
				return fmt.Errorf("bind queue: %w", err)
			}
			return nil
		})
		st.setDeclared(q.Name, err == nil)
		if err != nil {
			allOK = false
			MetricsMqShardDeclareFailed(context.Background(), st.setup.Logical)
			slog.Error("rbmq: failed to declare shard queue; its tenants go to the legacy queue", "error", err, "queue", q.Name)
		}
	}
	return allOK
}

// inspect passive-declares a queue. found is false when it does not exist.
func (st *mqShardState) inspect(name string) (q amqp.Queue, found bool, err error) {
	err = st.withChannel(func(ch *amqp.Channel) error {
		var derr error
		q, derr = ch.QueueDeclarePassive(name, st.setup.Durable, false, false, false, nil)
		return derr
	})
	if isAmqpNotFound(err) {
		return q, false, nil
	}
	return q, err == nil, err
}

func isAmqpNotFound(err error) bool {
	var aerr *amqp.Error
	return errors.As(err, &aerr) && aerr.Code == amqp.NotFound
}

// guard reconciles the marker queue with the current config. Any queue the
// marker names that the config no longer does, and that still exists, is
// drained as retired. With rewrite, the marker is then replaced by the queues
// that exist now; without, the read messages go back on channel close. An
// install that was never sharded has no marker and is left untouched.
// markerGone is true when no marker exists any more.
func (st *mqShardState) guard(rewrite bool) (markerGone bool, err error) {
	marker := mqShardMarkerName(st.setup.Queue)
	known := map[string]bool{st.setup.Queue: true}
	for _, q := range st.queues {
		known[q.Name] = true
	}

	err = st.withChannel(func(ch *amqp.Channel) error {
		if st.spec == nil {
			if _, err := ch.QueueDeclarePassive(marker, true, false, false, false, nil); err != nil {
				if isAmqpNotFound(err) {
					markerGone = true // never sharded, or already cleaned up
					return nil
				}
				return err
			}
		} else if _, err := ch.QueueDeclare(marker, true, false, false, false, nil); err != nil {
			return err
		}

		var held []amqp.Delivery
		recorded := map[string]bool{}
		for {
			d, ok, err := ch.Get(marker, false)
			if err != nil {
				return err
			}
			if !ok {
				break
			}
			held = append(held, d)
			var names []string
			if err := json.Unmarshal(d.Body, &names); err != nil {
				slog.Warn("rbmq: ignoring unreadable shard marker message", "error", err, "queue", marker)
				continue
			}
			for _, n := range names {
				recorded[n] = true
			}
		}

		// A retired queue can come back after its drain deleted it: a pod still
		// on the old config re-declares it on reconnect. Drain it again.
		for _, q := range st.queues {
			if !q.Retired {
				continue
			}
			if _, found, err := st.inspect(q.Name); err == nil && found {
				st.startDrain(q)
			}
		}

		var orphans []string
		for name := range recorded {
			if known[name] || !strings.HasPrefix(name, st.setup.Queue+".") {
				continue
			}
			q, found, err := st.inspect(name)
			if err != nil {
				return err
			}
			if !found {
				continue
			}
			orphans = append(orphans, name)
			slog.Error("rbmq: sharded queue is not in MQ_SHARDING; draining it as retired. Add it to retired_shards or retired_dedicated",
				"queue", name, "messages", q.Messages)
			kind := MqShardKindShared
			if strings.Contains(name, ".t-") {
				kind = MqShardKindDedicated
			}
			st.startDrain(MqShardQueue{Name: name, Kind: kind, Workers: 1, Retired: true})
		}

		if st.spec == nil && len(orphans) == 0 {
			// Sharding is off and nothing is left over: the marker has done its job.
			if _, err := ch.QueueDelete(marker, false, false, false); err != nil {
				return err
			}
			markerGone = true
			return nil
		}
		if !rewrite {
			return nil
		}

		current := orphans
		for name := range known {
			if name != st.setup.Queue {
				current = append(current, name)
			}
		}
		slices.Sort(current)
		body, err := json.Marshal(current)
		if err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(context.Background(), mqShardOpTimeout)
		defer cancel()
		if err := ch.PublishWithContext(ctx, "", marker, false, false, amqp.Publishing{
			ContentType:  "application/json",
			DeliveryMode: amqp.Persistent,
			Body:         body,
		}); err != nil {
			return err
		}
		// Ack only after the replacement is published, so a failure in between
		// leaves the old record rather than none.
		for _, d := range held {
			if err := d.Ack(false); err != nil {
				return err
			}
		}
		return nil
	})
	return markerGone, err
}

// startDrain consumes a retired queue until it is empty, then deletes it. Only
// on pods that run consumers; at most one drain per queue at a time.
func (st *mqShardState) startDrain(q MqShardQueue) {
	if !config.RunsBackgroundJobs() {
		return
	}
	st.drainingMu.Lock()
	if st.draining[q.Name] {
		st.drainingMu.Unlock()
		return
	}
	st.draining[q.Name] = true
	st.drainingMu.Unlock()
	go func() {
		st.drain(q)
		st.drainingMu.Lock()
		delete(st.draining, q.Name)
		st.drainingMu.Unlock()
	}()
}

// drain runs one retired queue to deletion. Its consumer declares passively, so
// once any pod deletes the queue nobody re-creates it. The queue is deleted only
// with our own consumer stopped, no other consumer attached, and no messages:
// deleting under another pod's consumer would discard its unacked deliveries.
func (st *mqShardState) drain(q MqShardQueue) {
	log := slog.With("queue", q.Name)
	for {
		stop := make(chan struct{})
		done := make(chan struct{})
		if err := st.consume(q, mqConsumeRetired(stop, done)); err != nil {
			log.Error("rbmq: failed to start retired shard consumer", "error", err)
			close(stop)
			time.Sleep(mqShardRetirePoll)
			continue
		}
		log.Info("rbmq: draining retired shard queue")

		gone := false
		for {
			time.Sleep(mqShardRetirePoll)
			info, found, err := st.inspect(q.Name)
			if err != nil {
				continue
			}
			if !found {
				gone = true
				break
			}
			if info.Messages == 0 {
				break
			}
		}
		close(stop)
		<-done
		if gone {
			log.Info("rbmq: retired shard queue is gone")
			return
		}

	waitIdle:
		for {
			info, found, err := st.inspect(q.Name)
			switch {
			case err != nil:
			case !found:
				log.Info("rbmq: retired shard queue is gone")
				return
			case info.Messages > 0:
				// Arrived after we stopped (e.g. from a pod still on the old config).
				break waitIdle
			case info.Consumers == 0:
				derr := st.withChannel(func(ch *amqp.Channel) error {
					_, err := ch.QueueDelete(q.Name, true, true, false)
					return err
				})
				if derr == nil || isAmqpNotFound(derr) {
					log.Info("rbmq: retired shard queue drained and deleted; remove it from MQ_SHARDING")
					return
				}
				log.Warn("rbmq: retired shard queue delete refused, will retry", "error", derr)
			}
			time.Sleep(mqShardRetirePoll)
		}
	}
}

// mqShardQueueCtxKey carries the physical queue a delivery came from.
type mqShardQueueCtxKey struct{}

// WithMqShardQueue tags ctx with the physical queue a delivery came from.
func WithMqShardQueue(ctx context.Context, q MqShardQueue) context.Context {
	return context.WithValue(ctx, mqShardQueueCtxKey{}, q)
}

// MqShardQueueFrom returns the queue WithMqShardQueue stored, if any.
func MqShardQueueFrom(ctx context.Context) (MqShardQueue, bool) {
	q, ok := ctx.Value(mqShardQueueCtxKey{}).(MqShardQueue)
	return q, ok
}

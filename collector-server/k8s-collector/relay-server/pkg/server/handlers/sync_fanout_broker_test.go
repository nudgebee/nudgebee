package handlers

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"

	"nudgebee/relay-server/pkg/config"
	"nudgebee/relay-server/pkg/db"
	"nudgebee/relay-server/pkg/mq"
	"nudgebee/relay-server/pkg/server/health"
)

// Broker-backed, like session_consumer_broker_test.go: needs RabbitMQ on
// 127.0.0.1:5672 and skips without it unless NB_REQUIRE_RABBITMQ is set.

// replicaSession is one forager replica's register session, reduced to its
// queues: the account's shared proxy request queue and a sync queue of its
// own, each consumed by consumeSessionQueue on the session's own connection
// (as on its own relay pod). Its handler stands in for the agent: it records
// the action and answers the caller on d.ReplyTo with reply.
type replicaSession struct {
	syncQueue  string
	got        chan string
	reattached atomic.Int32 // times the sync queue was consumed anew
	cancel     context.CancelFunc
	done       sync.WaitGroup
}

func startReplicaSession(t *testing.T, proxy *brokerProxy, cfg *config.Config, account, reply string) *replicaSession {
	t.Helper()
	connMgr, err := mq.NewConnectionManager(proxy.url())
	require.NoError(t, err)
	topo, err := mq.NewTopology(connMgr, cfg)
	require.NoError(t, err)

	s := &replicaSession{
		syncQueue: mq.SyncQueueName(account, db.AgentTypeProxy, uuid.NewString()),
		got:       make(chan string, 16),
	}
	shared := mq.RelayQueueName(account, db.AgentTypeProxy)
	ensure := func(ctx context.Context, q string) error {
		if q == s.syncQueue {
			return topo.EnsureSyncQueue(ctx, q, mq.SyncRoutingKey(account, db.AgentTypeProxy))
		}
		return topo.EnsureQueue(ctx, q)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, q := range []string{shared, s.syncQueue} {
		require.NoError(t, ensure(ctx, q))
		var reattached func()
		if q == s.syncQueue {
			reattached = func() { s.reattached.Add(1) }
		}
		s.done.Add(1)
		go func() {
			defer s.done.Done()
			_ = consumeSessionQueue(ctx, connMgr, topo, health.NewTracker(connMgr), ensure, q, "test-"+q, 10, logger, reattached,
				func(ch *amqp.Channel, d amqp.Delivery) {
					_ = ch.PublishWithContext(ctx, "", d.ReplyTo, false, false, amqp.Publishing{
						CorrelationId: d.CorrelationId,
						Body:          []byte(reply),
					})
					_ = d.Ack(false)
					s.got <- gjson.GetBytes(d.Body, "action").String()
				})
		}()
	}
	t.Cleanup(s.stop)
	return s
}

func (s *replicaSession) stop() {
	s.cancel()
	s.done.Wait()
}

// drain returns what the session handled within d.
func (s *replicaSession) drain(d time.Duration) []string {
	var got []string
	deadline := time.After(d)
	for {
		select {
		case a := <-s.got:
			got = append(got, a)
		case <-deadline:
			return got
		}
	}
}

// Two replicas of one forager (same account and agent) each hold a session,
// on different connections. A config sync published to the sync exchange must
// reach both, with the caller answered once; a request on the shared request
// queue must still reach exactly one.
func TestBroker_ConfigSyncReachesEveryReplicaRequestsReachOne(t *testing.T) {
	proxy := requireRabbitMQ(t)
	cfg := &config.Config{}
	cfg.RabbitMQ.ExchangeName = "relay-test-" + uuid.NewString()
	cfg.RabbitMQ.MessageTTL = time.Minute
	account := uuid.NewString()
	shared := mq.RelayQueueName(account, db.AgentTypeProxy)
	syncExchange := mq.SyncExchangeName(cfg.RabbitMQ.ExchangeName)
	syncKey := mq.SyncRoutingKey(account, db.AgentTypeProxy)

	a := startReplicaSession(t, proxy, cfg, account, `{"status":"ok"}`)
	b := startReplicaSession(t, proxy, cfg, account, `{"status":"ok"}`)
	t.Cleanup(func() {
		rawAmqp(t, func(ch *amqp.Channel) error {
			_, _ = ch.QueueDelete(shared, false, false, false)
			_, _ = ch.QueueDelete(shared+".dlq", false, false, false)
			_, _ = ch.QueueDelete(a.syncQueue, false, false, false)
			_, _ = ch.QueueDelete(b.syncQueue, false, false, false)
			_ = ch.ExchangeDelete(cfg.RabbitMQ.ExchangeName, false, false)
			_ = ch.ExchangeDelete(cfg.RabbitMQ.ExchangeName+".dlx", false, false)
			_ = ch.ExchangeDelete(syncExchange, false, false)
			return nil
		})
	})
	require.Eventually(t, func() bool {
		return consumerCount(shared) == 2 && consumerCount(a.syncQueue) == 1 && consumerCount(b.syncQueue) == 1
	}, 10*time.Second, 200*time.Millisecond, "sessions never started consuming")

	// The caller: the relay's real RPC client, publishing with mandatory set.
	callerConn, err := mq.NewConnectionManager("amqp://guest:guest@" + testBrokerAddr + "/")
	require.NoError(t, err)
	rpc, err := mq.NewRPCClient(callerConn, slog.New(slog.NewTextHandler(io.Discard, nil)), cfg)
	require.NoError(t, err)
	call := func(exchange, key, action string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if exchange == syncExchange {
			return rpc.CallFanout(ctx, exchange, key, []byte(`{"action":"`+action+`"}`), uuid.NewString(), 2)
		}
		return rpc.Call(ctx, exchange, key, []byte(`{"action":"`+action+`"}`), uuid.NewString())
	}

	// Config sync: one publish, a copy for each replica, one answer once both
	// replicas have acknowledged — well before the grace for a missing one.
	start := time.Now()
	resp, err := call(syncExchange, syncKey, "datasource_config_sync")
	require.NoError(t, err)
	require.Less(t, time.Since(start), 2*time.Second, "both replicas answered; nothing to wait for")
	require.JSONEq(t, `{"status":"ok"}`, string(resp))
	require.Equal(t, []string{"datasource_config_sync"}, a.drain(2*time.Second), "replica a")
	require.Equal(t, []string{"datasource_config_sync"}, b.drain(time.Second), "replica b")

	// Request: competing consumers, so exactly one replica handles it.
	_, err = call(cfg.RabbitMQ.ExchangeName, shared, "http_request")
	require.NoError(t, err)
	handled := append(a.drain(2*time.Second), b.drain(time.Second)...)
	require.Equal(t, []string{"http_request"}, handled, "a request must reach exactly one replica")

	// Unroutable comes back at once, not after the caller's timeout, when no
	// session of the account is bound — the push handler's cue to fall back.
	start = time.Now()
	_, err = call(syncExchange, mq.SyncRoutingKey(uuid.NewString(), db.AgentTypeProxy), "datasource_config_sync")
	require.ErrorIs(t, err, mq.ErrUnroutable)
	require.Less(t, time.Since(start), 5*time.Second)

	// A session's sync queue goes when the session does (auto-delete), so a
	// replica that leaves neither keeps a queue nor gets later syncs.
	a.stop()
	require.Eventually(t, func() bool { return consumerCount(a.syncQueue) == -1 }, 10*time.Second, 200*time.Millisecond,
		"sync queue %s outlived its session", a.syncQueue)
	_, err = call(syncExchange, syncKey, "datasource_config_sync")
	require.NoError(t, err)
	require.Equal(t, []string{"datasource_config_sync"}, b.drain(2*time.Second), "the remaining replica still gets syncs")
}

// One replica applies a config sync and the other refuses it: the call must
// fail, whichever answers first, so the save is not reported as applied.
func TestBroker_ConfigSyncFailsWhenOneReplicaFails(t *testing.T) {
	proxy := requireRabbitMQ(t)
	cfg := &config.Config{}
	cfg.RabbitMQ.ExchangeName = "relay-test-" + uuid.NewString()
	cfg.RabbitMQ.MessageTTL = time.Minute
	account := uuid.NewString()
	shared := mq.RelayQueueName(account, db.AgentTypeProxy)
	syncExchange := mq.SyncExchangeName(cfg.RabbitMQ.ExchangeName)

	const failed = `{"action":"datasource_config_sync_ack","status":"partial"}`
	a := startReplicaSession(t, proxy, cfg, account, `{"action":"datasource_config_sync_ack","status":"ok"}`)
	b := startReplicaSession(t, proxy, cfg, account, failed)
	t.Cleanup(func() {
		rawAmqp(t, func(ch *amqp.Channel) error {
			_, _ = ch.QueueDelete(shared, false, false, false)
			_, _ = ch.QueueDelete(shared+".dlq", false, false, false)
			_, _ = ch.QueueDelete(a.syncQueue, false, false, false)
			_, _ = ch.QueueDelete(b.syncQueue, false, false, false)
			_ = ch.ExchangeDelete(cfg.RabbitMQ.ExchangeName, false, false)
			_ = ch.ExchangeDelete(cfg.RabbitMQ.ExchangeName+".dlx", false, false)
			_ = ch.ExchangeDelete(syncExchange, false, false)
			return nil
		})
	})
	require.Eventually(t, func() bool {
		return consumerCount(a.syncQueue) == 1 && consumerCount(b.syncQueue) == 1
	}, 10*time.Second, 200*time.Millisecond, "sessions never started consuming")

	callerConn, err := mq.NewConnectionManager("amqp://guest:guest@" + testBrokerAddr + "/")
	require.NoError(t, err)
	rpc, err := mq.NewRPCClient(callerConn, slog.New(slog.NewTextHandler(io.Discard, nil)), cfg)
	require.NoError(t, err)

	for i := range 3 {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		resp, err := rpc.CallFanout(ctx, syncExchange, mq.SyncRoutingKey(account, db.AgentTypeProxy),
			[]byte(`{"action":"datasource_config_sync"}`), uuid.NewString(), 2)
		cancel()
		require.NoError(t, err)
		require.True(t, mq.FanoutReplyFailed(resp), "attempt %d: one replica failed, so the sync failed: %s", i, resp)
	}
}

// A broker drop deletes a session's auto-delete sync queue, so syncs published
// before it is consumed again never reach that replica. The session must hear
// that its sync queue was consumed anew, to replay the full config.
func TestBroker_SyncQueueReattachIsReported(t *testing.T) {
	proxy := requireRabbitMQ(t)
	cfg := &config.Config{}
	cfg.RabbitMQ.ExchangeName = "relay-test-" + uuid.NewString()
	cfg.RabbitMQ.MessageTTL = time.Minute
	account := uuid.NewString()
	shared := mq.RelayQueueName(account, db.AgentTypeProxy)

	a := startReplicaSession(t, proxy, cfg, account, `{"status":"ok"}`)
	t.Cleanup(func() {
		rawAmqp(t, func(ch *amqp.Channel) error {
			_, _ = ch.QueueDelete(shared, false, false, false)
			_, _ = ch.QueueDelete(shared+".dlq", false, false, false)
			_, _ = ch.QueueDelete(a.syncQueue, false, false, false)
			_ = ch.ExchangeDelete(cfg.RabbitMQ.ExchangeName, false, false)
			_ = ch.ExchangeDelete(cfg.RabbitMQ.ExchangeName+".dlx", false, false)
			_ = ch.ExchangeDelete(mq.SyncExchangeName(cfg.RabbitMQ.ExchangeName), false, false)
			return nil
		})
	})
	require.Eventually(t, func() bool { return consumerCount(a.syncQueue) == 1 }, 10*time.Second, 200*time.Millisecond,
		"session never started consuming")
	require.Zero(t, a.reattached.Load(), "the first attach is not a re-attach")

	proxy.setDown(true)
	require.Eventually(t, func() bool { return consumerCount(a.syncQueue) == -1 }, 10*time.Second, 200*time.Millisecond,
		"the auto-delete sync queue should go with its consumer")
	proxy.setDown(false)

	require.Eventually(t, func() bool { return consumerCount(a.syncQueue) == 1 && a.reattached.Load() >= 1 }, 30*time.Second, 200*time.Millisecond,
		"the sync queue was consumed again without the session being told")
}

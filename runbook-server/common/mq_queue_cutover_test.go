package common

import (
	"context"
	"errors"
	"strconv"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Broker-backed: needs RabbitMQ on 127.0.0.1:5672 (guest/guest), skips otherwise.

type cutoverFixture struct {
	exchange, routingKey, oldQueue, newQueue string
	ch                                       *amqp.Channel
}

// newCutoverFixture sets up the pre-cutover topology: a non-durable queue bound
// to a durable direct exchange, as the event consumer declared it before.
func newCutoverFixture(t *testing.T) *cutoverFixture {
	t.Helper()
	requireRabbitMQ(t)
	savedIdle := mqDrainIdle
	mqDrainIdle = 200 * time.Millisecond
	t.Cleanup(func() { mqDrainIdle = savedIdle })
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	f := &cutoverFixture{
		exchange:   "nbtest_cutover_" + suffix,
		routingKey: "rk",
		oldQueue:   "nbtest_cutover_old_" + suffix,
		newQueue:   "nbtest_cutover_new_" + suffix,
	}
	conn, err := amqp.Dial(brokerURL())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	f.ch, err = conn.Channel()
	require.NoError(t, err)
	require.NoError(t, f.ch.ExchangeDeclare(f.exchange, amqp.ExchangeDirect, true, false, false, false, nil))
	_, err = f.ch.QueueDeclare(f.oldQueue, false, false, false, false, nil)
	require.NoError(t, err)
	require.NoError(t, f.ch.QueueBind(f.oldQueue, f.routingKey, f.exchange, false, nil))
	t.Cleanup(func() {
		_, _ = f.ch.QueueDelete(f.oldQueue, false, false, false)
		_, _ = f.ch.QueueDelete(f.newQueue, false, false, false)
		_ = f.ch.ExchangeDelete(f.exchange, false, false)
	})
	return f
}

func (f *cutoverFixture) publish(t *testing.T, body string) {
	t.Helper()
	require.NoError(t, f.ch.PublishWithContext(context.Background(), f.exchange, f.routingKey, false, false,
		amqp.Publishing{Body: []byte(body), DeliveryMode: amqp.Persistent}))
}

func (f *cutoverFixture) depth(t *testing.T, queue string) int {
	t.Helper()
	// QueueDeclarePassive reports the ready-message count.
	q, err := f.ch.QueueDeclarePassive(queue, true, false, false, false, nil)
	require.NoError(t, err)
	return q.Messages
}

func (f *cutoverFixture) oldQueueExists(t *testing.T) bool {
	t.Helper()
	conn, err := amqp.Dial(brokerURL())
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	gone, err := queueGone(conn, f.oldQueue)
	require.NoError(t, err)
	return !gone
}

type recorder struct {
	mu     sync.Mutex
	bodies []string
}

func (r *recorder) process(_ context.Context, b []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bodies = append(r.bodies, string(b))
	return nil
}

// Messages already in the old queue are processed, new ones go to the new
// durable queue, and the old queue is deleted.
func TestBroker_RetireQueue_MovesBindingDrainsAndDeletes(t *testing.T) {
	f := newCutoverFixture(t)
	f.publish(t, "queued-1")
	f.publish(t, "queued-2")
	time.Sleep(200 * time.Millisecond)

	rec := &recorder{}
	done, err := retireQueueOnce(context.Background(), f.exchange, f.routingKey, f.oldQueue, f.newQueue, rec.process)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, []string{"queued-1", "queued-2"}, rec.bodies)
	assert.False(t, f.oldQueueExists(t))

	f.publish(t, "after-cutover")
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, 1, f.depth(t, f.newQueue))

	// A second run finds nothing to do.
	done, err = retireQueueOnce(context.Background(), f.exchange, f.routingKey, f.oldQueue, f.newQueue, rec.process)
	require.NoError(t, err)
	assert.True(t, done)
}

// The consumer's own declaration of the new queue must match the cutover's,
// or it would fail forever with PRECONDITION_FAILED.
func TestBroker_RetireQueue_ConsumerDeclaresSameQueue(t *testing.T) {
	f := newCutoverFixture(t)
	MqClose()
	t.Cleanup(MqClose)

	done, err := retireQueueOnce(context.Background(), f.exchange, f.routingKey, f.oldQueue, f.newQueue, (&recorder{}).process)
	require.NoError(t, err)
	require.True(t, done)

	got := make(chan struct{}, 8)
	require.NoError(t, MqConsume(f.exchange, f.routingKey, f.newQueue, func(context.Context, []byte) error {
		got <- struct{}{}
		return nil
	}, MqConsumeWithDurableQueue()))
	waitStateWithin(t, f.newQueue, mqConsumerRunning, 15*time.Second)
	publishUntilDelivered(t, f.exchange, f.routingKey, got, 10*time.Second)
}

// While an old pod still consumes the old queue, the binding moves but the
// queue is kept; once that consumer is gone the next pass deletes it.
func TestBroker_RetireQueue_KeepsOldQueueWhileInUse(t *testing.T) {
	f := newCutoverFixture(t)
	consumerTag := "old-pod"
	_, err := f.ch.Consume(f.oldQueue, consumerTag, false, false, false, false, nil)
	require.NoError(t, err)

	done, err := retireQueueOnce(context.Background(), f.exchange, f.routingKey, f.oldQueue, f.newQueue, (&recorder{}).process)
	require.NoError(t, err)
	assert.False(t, done)
	assert.True(t, f.oldQueueExists(t))

	f.publish(t, "during-rollout")
	time.Sleep(200 * time.Millisecond)
	assert.Equal(t, 1, f.depth(t, f.newQueue), "new events go only to the new queue")

	require.NoError(t, f.ch.Cancel(consumerTag, false))
	done, err = retireQueueOnce(context.Background(), f.exchange, f.routingKey, f.oldQueue, f.newQueue, (&recorder{}).process)
	require.NoError(t, err)
	assert.True(t, done)
}

// A message the handler can't take yet stays in the old queue for the next pass.
func TestBroker_RetireQueue_RequeuesOnProcessError(t *testing.T) {
	f := newCutoverFixture(t)
	f.publish(t, "not-yet")
	time.Sleep(200 * time.Millisecond)

	failing := func(context.Context, []byte) error { return errors.New("rules not loaded") }
	done, err := retireQueueOnce(context.Background(), f.exchange, f.routingKey, f.oldQueue, f.newQueue, failing)
	assert.Error(t, err)
	assert.False(t, done)
	assert.Equal(t, 1, f.depth(t, f.oldQueue))

	rec := &recorder{}
	done, err = retireQueueOnce(context.Background(), f.exchange, f.routingKey, f.oldQueue, f.newQueue, rec.process)
	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, []string{"not-yet"}, rec.bodies)
}

// Two pods retiring the queue at once: while one holds a message it is still
// processing, the other can neither drain nor delete the queue, so a failure
// in the first pod requeues the message instead of losing it.
func TestBroker_RetireQueue_SecondPodCannotDeleteUnderInFlightMessage(t *testing.T) {
	f := newCutoverFixture(t)
	f.publish(t, "in-flight")
	time.Sleep(200 * time.Millisecond)

	holding := make(chan struct{})
	release := make(chan struct{})
	slowFailing := func(context.Context, []byte) error {
		close(holding)
		<-release
		return errors.New("rules not loaded")
	}
	firstDone := make(chan error, 1)
	go func() {
		_, err := retireQueueOnce(context.Background(), f.exchange, f.routingKey, f.oldQueue, f.newQueue, slowFailing)
		firstDone <- err
	}()
	<-holding

	done, err := retireQueueOnce(context.Background(), f.exchange, f.routingKey, f.oldQueue, f.newQueue, (&recorder{}).process)
	require.NoError(t, err)
	assert.False(t, done, "the queue must not be deleted while another pod processes a message from it")

	close(release)
	assert.Error(t, <-firstDone)
	assert.Equal(t, 1, f.depth(t, f.oldQueue), "the failed message is back in the old queue")
}

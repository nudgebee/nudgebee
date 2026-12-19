package common

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"nudgebee/runbook/config"

	amqp "github.com/rabbitmq/amqp091-go"
)

// mqRetireInterval is how often MqRetireQueue re-checks the old queue until it
// is gone; mqDrainIdle is how long a drain waits for another message before it
// treats the queue as empty. Variables so tests can shorten them.
var (
	mqRetireInterval = time.Minute
	mqDrainIdle      = 2 * time.Second
)

// MqRetireQueue moves an exchange binding from oldQueue to newQueue and then
// removes oldQueue, for a queue that has to change a property RabbitMQ will not
// change in place (durability). It runs until oldQueue is gone or ctx ends,
// one pass per mqRetireInterval:
//
//  1. Declare newQueue (durable, as MqConsumeWithDurableQueue does) and bind it,
//     so no event goes unrouted between steps.
//  2. Unbind oldQueue, again on every pass: an old pod that reconnects during a
//     rollout re-binds it.
//  3. Hand every message still in oldQueue to process (ack on nil, requeue and
//     stop the pass on error), so nothing queued before the cutover is lost.
//     The drain is an exclusive consumer, so only one pod drains and only once
//     no old pod is attached.
//  4. Delete oldQueue only when no consumer is attached and it is empty, so an
//     old pod still draining it during a rollout keeps working.
//
// A broker that is down is retried on the next pass. Logs only; never fatal.
func MqRetireQueue(ctx context.Context, exchangeName, routingKey, oldQueue, newQueue string, process func(context.Context, []byte) error) {
	for {
		done, err := retireQueueOnce(ctx, exchangeName, routingKey, oldQueue, newQueue, process)
		switch {
		case done:
			slog.Info("rbmq: old queue retired", "old_queue", oldQueue, "new_queue", newQueue)
			return
		case err != nil:
			slog.Warn("rbmq: retiring old queue; will retry", "old_queue", oldQueue, "new_queue", newQueue, "error", err, "retry_in", mqRetireInterval)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(mqRetireInterval):
		}
	}
}

// retireQueueOnce runs one pass and reports whether oldQueue is gone.
func retireQueueOnce(ctx context.Context, exchangeName, routingKey, oldQueue, newQueue string, process func(context.Context, []byte) error) (bool, error) {
	conn, err := amqp.DialConfig(
		fmt.Sprintf("amqp://%s:%s@%s:%d", config.Config.RabbitMqUsername, config.Config.RabbitMqPassword, config.Config.RabbitMqHost, config.Config.RabbitMqPort),
		amqp.Config{Dial: amqp.DefaultDial(mqDialTimeout)},
	)
	if err != nil {
		return false, fmt.Errorf("dial: %w", err)
	}
	defer func() { _ = conn.Close() }()

	ch, err := conn.Channel()
	if err != nil {
		return false, fmt.Errorf("open channel: %w", err)
	}
	// Same exchange and queue properties the consumer declares (direct, durable;
	// queue durable, not auto-delete, not exclusive, no arguments). A mismatch
	// would leave the consumer failing with PRECONDITION_FAILED.
	if err := ch.ExchangeDeclare(exchangeName, amqp.ExchangeDirect, true, false, false, false, nil); err != nil {
		return false, fmt.Errorf("declare exchange: %w", err)
	}
	if _, err := ch.QueueDeclare(newQueue, true, false, false, false, nil); err != nil {
		return false, fmt.Errorf("declare %s: %w", newQueue, err)
	}
	if err := ch.QueueBind(newQueue, routingKey, exchangeName, false, nil); err != nil {
		return false, fmt.Errorf("bind %s: %w", newQueue, err)
	}

	// A failed passive declare closes the channel, so probe on a channel of its own.
	if gone, err := queueGone(conn, oldQueue); err != nil || gone {
		return gone, err
	}
	if err := ch.QueueUnbind(oldQueue, routingKey, exchangeName, nil); err != nil {
		return false, fmt.Errorf("unbind %s: %w", oldQueue, err)
	}

	if drained, err := drainQueue(ch, oldQueue, process); err != nil || !drained {
		return false, err
	}

	if _, err := ch.QueueDelete(oldQueue, true, true, false); err != nil {
		var amqpErr *amqp.Error
		if errors.As(err, &amqpErr) && amqpErr.Code == amqp.PreconditionFailed {
			// Still in use (an old pod) or a message arrived; next pass.
			return false, nil
		}
		return false, fmt.Errorf("delete %s: %w", oldQueue, err)
	}
	return true, nil
}

// queueGone reports whether queue does not exist.
func queueGone(conn *amqp.Connection, queue string) (bool, error) {
	probe, err := conn.Channel()
	if err != nil {
		return false, fmt.Errorf("open probe channel: %w", err)
	}
	defer func() { _ = probe.Close() }()
	if _, err := probe.QueueDeclarePassive(queue, false, false, false, false, nil); err != nil {
		var amqpErr *amqp.Error
		if errors.As(err, &amqpErr) && amqpErr.Code == amqp.NotFound {
			return true, nil
		}
		return false, fmt.Errorf("check %s: %w", queue, err)
	}
	return false, nil
}

// drainQueue hands every message in queue to process through an exclusive
// consumer and reports whether the queue was drained. Exclusive matters: the
// broker refuses it while any other consumer is attached (an old pod, or
// another pod's drain), and while it holds an unacked message no one can
// delete the queue, because a queue with a consumer is "in use". A Get-based
// drain has neither guarantee: another pod could delete the queue under a
// message still being processed.
func drainQueue(ch *amqp.Channel, queue string, process func(context.Context, []byte) error) (bool, error) {
	if err := ch.Qos(1, 0, false); err != nil {
		return false, fmt.Errorf("set prefetch: %w", err)
	}
	tag := fmt.Sprintf("%s/retire/%d", config.Config.ServerName, time.Now().UnixNano())
	deliveries, err := ch.Consume(queue, tag, false, true, false, false, nil)
	if err != nil {
		var amqpErr *amqp.Error
		if errors.As(err, &amqpErr) && amqpErr.Code == amqp.AccessRefused {
			return false, nil // someone else is attached; next pass
		}
		return false, fmt.Errorf("consume %s: %w", queue, err)
	}

	for {
		select {
		case d, ok := <-deliveries:
			if !ok {
				return false, fmt.Errorf("drain of %s stopped: channel closed", queue)
			}
			if perr := process(extractTraceContext(d.Headers), d.Body); perr != nil {
				_ = d.Nack(false, true)
				return false, fmt.Errorf("process message from %s: %w", queue, perr)
			}
			if err := d.Ack(false); err != nil {
				return false, fmt.Errorf("ack message from %s: %w", queue, err)
			}
			continue
		case <-time.After(mqDrainIdle):
		}
		break
	}

	if err := ch.Cancel(tag, false); err != nil {
		return false, fmt.Errorf("cancel drain of %s: %w", queue, err)
	}
	// A message delivered between the idle timeout and the cancel is still
	// unacked here; hand it back so the empty-check below sees it.
	requeued := false
	for d := range deliveries {
		_ = d.Nack(false, true)
		requeued = true
	}
	return !requeued, nil
}

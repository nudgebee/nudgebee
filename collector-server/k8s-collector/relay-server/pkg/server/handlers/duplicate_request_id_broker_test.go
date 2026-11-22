package handlers

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"

	"nudgebee/relay-server/pkg/config"
	"nudgebee/relay-server/pkg/mq"
)

// Two calls that share a correlation ID must not both wait: replies are matched
// by that ID alone, so the second used to replace the first's waiter, the first
// caller timed out, and the second could get the first's answer. The second is
// now refused at once and the first still gets its own reply.
func TestBroker_DuplicateCorrIDIsRefusedAndFirstCallerKeepsItsReply(t *testing.T) {
	requireRabbitMQ(t)
	cfg := &config.Config{}
	cfg.RabbitMQ.ExchangeName = "relay-test-" + uuid.NewString()
	queue := "relay-test-q-" + uuid.NewString()
	t.Cleanup(func() {
		rawAmqp(t, func(ch *amqp.Channel) error {
			_, _ = ch.QueueDelete(queue, false, false, false)
			_ = ch.ExchangeDelete(cfg.RabbitMQ.ExchangeName, false, false)
			_ = ch.ExchangeDelete(cfg.RabbitMQ.ExchangeName+".dlx", false, false)
			_ = ch.ExchangeDelete(mq.SyncExchangeName(cfg.RabbitMQ.ExchangeName), false, false)
			return nil
		})
	})

	// The client declares the relay exchange; bind a queue with no consumer so
	// requests sit there and the test answers them itself.
	conn, err := mq.NewConnectionManager("amqp://guest:guest@" + testBrokerAddr + "/")
	require.NoError(t, err)
	rpc, err := mq.NewRPCClient(conn, slog.New(slog.NewTextHandler(io.Discard, nil)), cfg)
	require.NoError(t, err)
	t.Cleanup(rpc.Close)
	rawAmqp(t, func(ch *amqp.Channel) error {
		if _, err := ch.QueueDeclare(queue, false, true, false, false, nil); err != nil {
			return err
		}
		return ch.QueueBind(queue, queue, cfg.RabbitMQ.ExchangeName, false, nil)
	})

	corrID := uuid.NewString()
	type result struct {
		body []byte
		err  error
	}
	first := make(chan result, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		body, err := rpc.Call(ctx, cfg.RabbitMQ.ExchangeName, queue, []byte(`{"n":1}`), corrID)
		first <- result{body, err}
	}()

	// The first call is waiting once AbandonCh hands back a live channel.
	require.Eventually(t, func() bool {
		select {
		case <-rpc.AbandonCh(corrID):
			return false
		default:
			return true
		}
	}, 5*time.Second, 10*time.Millisecond, "first call never started waiting")

	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err = rpc.Call(ctx, cfg.RabbitMQ.ExchangeName, queue, []byte(`{"n":2}`), corrID)
	require.ErrorIs(t, err, mq.ErrDuplicateCorrID)
	require.Less(t, time.Since(start), time.Second, "the duplicate must be refused, not left to time out")

	// The refused call left the first caller's waiter in place.
	require.True(t, rpc.DeliverLocal(corrID, []byte(`{"reply":"for-first"}`)))
	select {
	case r := <-first:
		require.NoError(t, r.err)
		require.JSONEq(t, `{"reply":"for-first"}`, string(r.body))
	case <-time.After(5 * time.Second):
		t.Fatal("first caller never got its reply")
	}

	// Once the first call is answered, the ID is free again.
	reuse := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := rpc.Call(ctx, cfg.RabbitMQ.ExchangeName, queue, []byte(`{"n":3}`), corrID)
		reuse <- err
	}()
	require.Eventually(t, func() bool { return rpc.DeliverLocal(corrID, []byte(`{}`)) }, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, <-reuse)
}

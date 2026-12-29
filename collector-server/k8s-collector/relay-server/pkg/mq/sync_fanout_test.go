package mq

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
)

func TestSyncNames(t *testing.T) {
	assert.Equal(t, "nudgebee-relay.sync", SyncExchangeName("nudgebee-relay"))
	assert.Equal(t, "sync.acct-1.proxy", SyncRoutingKey("acct-1", "proxy"))
	assert.Equal(t, "relay_sync_acct-1_proxy_sess-1", SyncQueueName("acct-1", "proxy", "sess-1"))

	// Sessions of one account share the routing key (so each gets a copy) but
	// never a queue (so no two compete for one).
	assert.NotEqual(t, SyncQueueName("acct-1", "proxy", "sess-1"), SyncQueueName("acct-1", "proxy", "sess-2"))
	assert.NotEqual(t, SyncRoutingKey("acct-1", "proxy"), SyncRoutingKey("acct-2", "proxy"))

	// Nothing a sync queue is called may collide with a request queue, or a
	// session would consume requests from it.
	assert.NotEqual(t, RelayAgentQueueName("acct-1", "proxy", "sess-1"), SyncQueueName("acct-1", "proxy", "sess-1"))
}

// noopAcknowledger lets a hand-built delivery be acked without a channel.
type noopAcknowledger struct{}

func (noopAcknowledger) Ack(uint64, bool) error        { return nil }
func (noopAcknowledger) Nack(uint64, bool, bool) error { return nil }
func (noopAcknowledger) Reject(uint64, bool) error     { return nil }

// A fanned-out sync is answered by every session; once the caller has settled,
// the rest find nobody waiting. Those must not each log a warning, while a
// stray ordinary reply still does.
func TestDispatchLoop_LateFanoutRepliesAreNotWarnings(t *testing.T) {
	var logs bytes.Buffer
	c := &ClientImpl{logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelWarn}))}
	respCh := waitFor(c, "corr-sync")

	msgs := make(chan amqp.Delivery, 3)
	fanout := amqp.Table{HeaderRelayFanout: true}
	msgs <- amqp.Delivery{Acknowledger: noopAcknowledger{}, CorrelationId: "corr-sync", Headers: fanout, Body: []byte(`first`)}
	msgs <- amqp.Delivery{Acknowledger: noopAcknowledger{}, CorrelationId: "corr-sync", Headers: fanout, Body: []byte(`second`)}
	close(msgs)
	c.dispatchLoop(msgs)

	assert.Equal(t, []byte(`first`), <-respCh, "the caller takes the first answer")
	assert.NotContains(t, logs.String(), "no pending channel", "a late fanned-out reply is expected, not a warning")
	_, pending := c.pending.Load("corr-sync")
	assert.False(t, pending, "nothing is left behind for the correlation id")

	logs.Reset()
	msgs = make(chan amqp.Delivery, 1)
	msgs <- amqp.Delivery{Acknowledger: noopAcknowledger{}, CorrelationId: "corr-unknown", Body: []byte(`x`)}
	close(msgs)
	c.dispatchLoop(msgs)
	assert.Contains(t, logs.String(), "no pending channel", "an ordinary reply with no caller still warns")
}

func TestFanoutReplyFailed(t *testing.T) {
	cases := map[string]bool{
		`{"action":"datasource_config_sync_ack","status":"ok"}`:      false,
		`{"action":"datasource_config_sync_ack","status":"partial"}`: true,
		`{"status_code":502,"action":"error","data":"lost"}`:         true,
		`not json`: false,
	}
	for body, want := range cases {
		if got := FanoutReplyFailed([]byte(body)); got != want {
			t.Errorf("%s: got %v want %v", body, got, want)
		}
	}
}

// A fanned-out call settles once every expected replica has answered — or a
// grace after the first answer, for replicas that never answer — on all their
// answers merged, so a replica that failed is never outvoted by one that
// answered first.
func TestDeliver_FanoutSettlesOnEveryReplica(t *testing.T) {
	prev := fanoutReplyGrace
	fanoutReplyGrace = 150 * time.Millisecond
	t.Cleanup(func() { fanoutReplyGrace = prev })
	const okBody = `{"action":"datasource_config_sync_ack","status":"ok","datasources":[{"id":"ds-1","status":"ok"}]}`
	const failBody = `{"action":"datasource_config_sync_ack","status":"partial","datasources":[{"id":"ds-1","status":"error","error_code":"configure_failed"}]}`
	const errEnvelope = `{"status_code":502,"action":"error","data":"agent connection lost"}`

	newCall := func(c *ClientImpl, id string, expected int) *pendingCall {
		call := &pendingCall{resp: make(chan []byte, 1), abandon: make(chan struct{}), err: make(chan error, 1), fanout: true, expected: expected}
		c.pending.Store(id, call)
		return call
	}
	recv := func(t *testing.T, call *pendingCall, within time.Duration) string {
		t.Helper()
		select {
		case b := <-call.resp:
			return string(b)
		case <-time.After(within):
			t.Fatal("no reply delivered in time")
			return ""
		}
	}
	none := func(t *testing.T, call *pendingCall, within time.Duration) {
		t.Helper()
		select {
		case b := <-call.resp:
			t.Fatalf("settled too early with %s", b)
		case <-time.After(within):
		}
	}

	c := &ClientImpl{}

	// two replicas, ok then failure → held until both answered, then failed
	call := newCall(c, "a", 2)
	if !c.deliver("a", []byte(okBody)) {
		t.Fatal("a collected answer still counts as delivered")
	}
	none(t, call, 30*time.Millisecond)
	c.deliver("a", []byte(failBody))
	got := recv(t, call, 50*time.Millisecond)
	if !FanoutReplyFailed([]byte(got)) || !strings.Contains(got, `"error_code":"configure_failed"`) {
		t.Fatalf("one replica failed ds-1, want it failed in the merged ack, got %s", got)
	}

	// failure first, then ok → still failed: the order does not matter
	call = newCall(c, "b", 2)
	c.deliver("b", []byte(failBody))
	c.deliver("b", []byte(okBody))
	if got := recv(t, call, 50*time.Millisecond); !FanoutReplyFailed([]byte(got)) {
		t.Fatalf("want failed whichever answered first, got %s", got)
	}

	// both ok → settled on the second, before the grace ends
	call = newCall(c, "c", 2)
	c.deliver("c", []byte(okBody))
	c.deliver("c", []byte(okBody))
	if got := recv(t, call, 50*time.Millisecond); FanoutReplyFailed([]byte(got)) {
		t.Fatalf("want ok once both answered, got %s", got)
	}

	// a replica that never answers → settled after the grace on what came
	call = newCall(c, "d", 2)
	start := time.Now()
	c.deliver("d", []byte(okBody))
	if got := recv(t, call, time.Second); got != okBody {
		t.Fatalf("want the ok after the grace, got %s", got)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Fatal("an answer short of the expected count must wait for the grace window")
	}

	// session count unknown → likewise settled after the grace
	call = newCall(c, "e", 0)
	c.deliver("e", []byte(okBody))
	none(t, call, 50*time.Millisecond)
	if got := recv(t, call, time.Second); got != okBody {
		t.Fatalf("unknown count: %s", got)
	}

	// a single replica → its answer at once
	call = newCall(c, "f", 1)
	c.deliver("f", []byte(failBody))
	if got := recv(t, call, 50*time.Millisecond); got != failBody {
		t.Fatalf("single replica: %s", got)
	}

	// an error envelope settles at once
	call = newCall(c, "g", 3)
	c.deliver("g", []byte(okBody))
	c.deliver("g", []byte(errEnvelope))
	if got := recv(t, call, 50*time.Millisecond); got != errEnvelope {
		t.Fatalf("error envelope: %s", got)
	}

	// a call that is not fanned out delivers whatever comes first
	plain := &pendingCall{resp: make(chan []byte, 1), abandon: make(chan struct{}), err: make(chan error, 1)}
	c.pending.Store("h", plain)
	c.deliver("h", []byte(okBody))
	if got := recv(t, plain, 50*time.Millisecond); got != okBody {
		t.Fatalf("plain call: %s", got)
	}
}

// The merged ack fails a datasource any replica failed, whatever the order,
// keeps datasources only some replicas reported, and is partial when any
// replica's own status was.
func TestMergeFanoutReplies(t *testing.T) {
	a := []byte(`{"action":"datasource_config_sync_ack","request_id":"r","status":"partial","datasources":[{"id":"x","status":"error","error_code":"configure_failed"},{"id":"y","status":"ok"}]}`)
	b := []byte(`{"action":"datasource_config_sync_ack","request_id":"r","status":"partial","datasources":[{"id":"x","status":"error","error_code":"configure_failed"},{"id":"y","status":"error","error_code":"key_mismatch"},{"id":"z","status":"ok"}]}`)

	for _, order := range [][][]byte{{a, b}, {b, a}} {
		var got struct {
			Action      string `json:"action"`
			RequestID   string `json:"request_id"`
			Status      string `json:"status"`
			Datasources []struct {
				ID        string `json:"id"`
				Status    string `json:"status"`
				ErrorCode string `json:"error_code"`
			} `json:"datasources"`
		}
		if err := json.Unmarshal(MergeFanoutReplies(order), &got); err != nil {
			t.Fatal(err)
		}
		assert.Equal(t, "datasource_config_sync_ack", got.Action)
		assert.Equal(t, "r", got.RequestID)
		assert.Equal(t, "partial", got.Status)
		status := map[string]string{}
		for _, d := range got.Datasources {
			status[d.ID] = d.Status + "/" + d.ErrorCode
		}
		assert.Equal(t, map[string]string{"x": "error/configure_failed", "y": "error/key_mismatch", "z": "ok/"}, status,
			"y failed on one replica, so it is failed — even when the replica that applied it answered first")
	}

	ok := []byte(`{"action":"datasource_config_sync_ack","status":"ok","datasources":[{"id":"y","status":"ok"}]}`)
	assert.False(t, FanoutReplyFailed(MergeFanoutReplies([][]byte{ok, ok})), "all ok stays ok")
	assert.True(t, FanoutReplyFailed(MergeFanoutReplies([][]byte{ok, []byte(`{"status":"partial"}`)})),
		"a replica's own partial status is kept")
	assert.Equal(t, `not json`, string(MergeFanoutReplies([][]byte{[]byte(`not json`)})), "a single answer is returned as is")
}

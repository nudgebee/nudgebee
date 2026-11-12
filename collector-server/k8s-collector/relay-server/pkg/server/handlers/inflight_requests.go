package handlers

import (
	"sync"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/tidwall/gjson"
)

// inFlightRequests tracks the signed requests a session has forwarded to its
// agent and not yet settled, keyed by the request's signing nonce.
//
// A request is acked only once its reply is sent, so when the AMQP channel
// drops mid-request the broker redelivers it on the next channel while the
// first copy is still waiting on the agent. Forwarding that copy again sends
// the agent a nonce it has already seen: it rejects a repeated nonce, so a
// mutation's duplicate comes back as an auth error almost at once, and the
// reply router hands that error to the first copy's caller before the real
// result arrives. The change went through; the caller is told it was denied.
//
// The nonce, not the correlation ID, identifies the request: correlation IDs
// are unique per publisher only (see deliverReplyLocally), while the relay mints
// a fresh nonce for every request it signs and a redelivered copy carries the
// same one.
type inFlightRequests struct {
	mu sync.Mutex
	m  map[string]int
}

func newInFlightRequests() *inFlightRequests {
	return &inFlightRequests{m: make(map[string]int)}
}

// claim records d as in flight until end runs. skip reports a redelivered copy
// of a request this session is still waiting on, which must not be forwarded
// to the agent again: the first copy's reply answers the caller.
func (f *inFlightRequests) claim(d amqp.Delivery) (skip bool, end func()) {
	duplicate, end := f.begin(requestNonce(d.Body))
	return duplicate && d.Redelivered, end
}

// requestNonce returns the nonce the relay signed body with: relay_nonce for a
// k8s agent, nonce for a proxy agent, or "" for an unsigned request.
func requestNonce(body []byte) string {
	if n := gjson.GetBytes(body, "relay_nonce").String(); n != "" {
		return n
	}
	return gjson.GetBytes(body, "nonce").String()
}

// begin records nonce as in flight. It reports whether another copy with the
// same nonce already was, and returns end, which the caller runs once this copy
// is settled. An empty nonce is never tracked.
func (f *inFlightRequests) begin(nonce string) (duplicate bool, end func()) {
	if nonce == "" {
		return false, func() {}
	}
	f.mu.Lock()
	duplicate = f.m[nonce] > 0
	f.m[nonce]++
	f.mu.Unlock()
	var once sync.Once
	return duplicate, func() {
		once.Do(func() {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.m[nonce]--; f.m[nonce] <= 0 {
				delete(f.m, nonce)
			}
		})
	}
}

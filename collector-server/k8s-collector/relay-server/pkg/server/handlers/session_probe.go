package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/google/uuid"
)

// errSessionUnresponsive ends a register session whose agent has stopped
// answering while its websocket stays up.
var errSessionUnresponsive = errors.New("agent session unresponsive")

const (
	// sessionProbeFirstDelay is how long after connect the first probe goes
	// out. A session can stall straight away — the backlog of the account's
	// queue lands on it at once — so the first probe is not a full interval
	// away.
	sessionProbeFirstDelay = 10 * time.Second
	// sessionProbeTimeout is how long one probe waits for its reply.
	sessionProbeTimeout = 20 * time.Second
	// sessionProbeMaxMisses is how many probes in a row may go unanswered
	// before the session is ended. One slow minute must not end a session.
	sessionProbeMaxMisses = 3
)

// Probe results, as recorded by runSessionProbe's record callback.
const (
	probeResultOK   = "ok"
	probeResultMiss = "miss"
)

// sessionProbe sends a no-op to the agent over its own websocket and waits for
// any reply, so a session that is open but answers nothing is found and ended.
//
// The websocket's ping/pong proves only that the socket is up: in #43173 the
// relay's reader was stuck, pings kept flowing both ways, and the agent was
// silent for 11h. This probe takes the path a real request takes from the
// moment it reaches the session — writer, socket, the agent's dispatcher, the
// agent's reply, the relay's reader and reply router — so any of those
// stalling shows up as a miss.
//
// It is sent straight down the session's websocket, not published to the
// account's request queue. That queue can have more than one consumer (a
// half-dead old session beside the agent's new one; several proxy agents on
// the shared proxy queue), and a probe published there is taken by whichever
// consumer the broker picks, so it could not say which session to end.
//
// Any reply counts, error replies included: the k8s agent answers `ping` with
// a pong, and the proxy agent answers it with a 400 for the missing datasource.
type sessionProbe struct {
	// interval between probes. Zero disables probing.
	interval time.Duration
	// firstDelay, timeout and maxMisses default to the constants above; tests
	// shorten them.
	firstDelay time.Duration
	timeout    time.Duration
	maxMisses  int

	replies *replyRouter
	// send hands one message to the session's websocket writer.
	send func([]byte)
	// sign signs the probe the way the session's real requests are signed.
	sign func([]byte) []byte
	// record is told the result of every probe.
	record func(result string)
}

// probePayload is a `ping` action envelope. high_priority puts it in the k8s
// agent's separate high-priority pool, so a normal pool busy with real work
// does not make the probe miss. timestamp is stamped as NewRequestHandler
// stamps real requests: the older Python agent rejects a request without a
// recent one as too old, with an error line in its log.
func probePayload(requestID string) []byte {
	payload, _ := json.Marshal(map[string]any{
		"request_id": requestID,
		"body": map[string]any{
			"action_name":   "ping",
			"timestamp":     time.Now().Unix(),
			"action_params": map[string]any{"high_priority": true},
		},
	})
	return payload
}

// run probes until ctx ends, or returns errSessionUnresponsive once maxMisses
// probes in a row have gone unanswered.
func (p *sessionProbe) run(ctx context.Context) error {
	if p.interval <= 0 {
		return nil
	}
	wait := p.firstDelay
	misses := 0
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
		wait = p.interval

		answered, err := p.probeOnce(ctx)
		if err != nil {
			return err
		}
		if answered {
			misses = 0
			p.record(probeResultOK)
			continue
		}
		misses++
		p.record(probeResultMiss)
		if misses >= p.maxMisses {
			return errSessionUnresponsive
		}
	}
}

// probeOnce sends one probe and reports whether it was answered in time.
func (p *sessionProbe) probeOnce(ctx context.Context) (bool, error) {
	id := "probe-" + uuid.NewString()
	// Registered before the send, so a fast reply is not dropped as having
	// no waiter.
	ch, release := p.replies.register(id)
	defer release()

	timer := time.NewTimer(p.timeout)
	defer timer.Stop()

	sent := make(chan struct{})
	go func() {
		defer close(sent)
		p.send(p.sign(probePayload(id)))
	}()

	select {
	case <-ch:
		return true, nil
	case <-timer.C:
		return false, nil
	case <-ctx.Done():
		<-sent
		return false, ctx.Err()
	}
}

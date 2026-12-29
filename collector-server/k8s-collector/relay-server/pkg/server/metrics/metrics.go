package metrics

import (
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
)

var (
	// Core HTTP/RPC metrics
	RequestLatency metric.Float64Histogram
	AgentRTT       metric.Float64Histogram
	InFlight       metric.Int64UpDownCounter
	Fallbacks      metric.Int64Counter

	// WebSocket session metrics
	WS_Sessions        metric.Int64UpDownCounter
	WS_SessionDuration metric.Float64Histogram
	WS_Messages        metric.Int64Counter
	WS_MessageErrors   metric.Int64Counter

	// Per-request WebSocket metrics
	WS_InFlightRequests metric.Int64UpDownCounter
	WS_RequestDuration  metric.Float64Histogram
	WS_RequestTimeouts  metric.Int64Counter
	WS_RequestErrors    metric.Int64Counter

	// WS_RepliesDelivered counts how every delivery the register session takes
	// off a tenant queue ends, exactly once, by delivery=:
	//   local     — reply handed to a caller blocked in this process
	//   amqp      — reply republished through the broker for another replica
	//   dropped   — reply arrived, but its in-process caller had already gone
	//   abandoned — caller gave up before the agent answered; slot released early
	//   timeout   — the budget expired with no reply from the agent
	//   expired   — the caller's deadline had already passed on arrival, so the
	//               request was never forwarded to the agent
	WS_RepliesDelivered metric.Int64Counter

	// RequestsExpiredInQueue counts requests dead-lettered by the tenant queue's
	// x-message-ttl before any agent session took them. Distinct from the
	// delivery outcomes above, which all describe a request that *was* picked
	// up: these never reached an agent at all. A non-zero rate means the
	// session's prefetch window is saturated for that tenant.
	RequestsExpiredInQueue metric.Int64Counter

	// SessionProbes counts the no-op probes each agent session sends its
	// agent, by result (ok | miss). See handlers.sessionProbe.
	SessionProbes metric.Int64Counter
	// SessionsClosedUnresponsive counts agent sessions ended because their
	// agent missed several probes in a row while the websocket stayed up.
	SessionsClosedUnresponsive metric.Int64Counter

	// MCPSessionStoreFallbacks counts direct-MCP session-store operations that
	// failed on Redis and ran on the pod's own memory instead. Non-zero on a
	// multi-pod relay means chats may lose MCP session state across calls.
	MCPSessionStoreFallbacks metric.Int64Counter
	// MCPSessionCloseFailures counts upstream MCP sessions the relay could not
	// end (no credentials, request error, or rejected), labelled by reason.
	MCPSessionCloseFailures metric.Int64Counter

	// AgentReplyBytes is the size of each agent reply handed to a /request
	// caller, by action — which actions come close to the transport limits.
	AgentReplyBytes metric.Int64Histogram
	// AgentRepliesTooLarge counts /request calls answered with the "too large"
	// reply instead of the agent's, by action.
	AgentRepliesTooLarge metric.Int64Counter
	// RequestsTooLarge counts /request bodies refused for size, by action.
	RequestsTooLarge metric.Int64Counter

	// ClientRequestsByScope counts client requests by the caller scope they
	// carry (scope = tenant | platform | missing), route, and for platform
	// calls the named caller. Missing must reach zero before
	// RELAY_REQUIRE_CALLER_SCOPE is turned on.
	ClientRequestsByScope metric.Int64Counter
)

// requestBuckets are the explicit bucket boundaries for every per-request
// duration histogram, in seconds.
//
// OTel's default boundaries — 0, 5, 10, 25 … 10000 — are chosen for values
// recorded in milliseconds. These histograms record seconds, so under the
// defaults the first real boundary is 5s and 98.9% of production requests fall
// into a single bucket: every quantile below p99 reported ~4.75s regardless of
// actual latency, which made the relay's latency unmeasurable. The boundaries
// below resolve the sub-second range where most requests live and still reach
// the 180s RELAY_HTTP_WRITE_TIMEOUT ceiling.
var requestBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60, 120, 180,
}

// replyBytesBuckets bracket the limits that matter for a reply: the broker's
// (16 MiB by default) and the agent WebSocket's (32 MiB).
var replyBytesBuckets = []float64{
	1 << 10, 16 << 10, 256 << 10, 1 << 20, 4 << 20, 8 << 20, 12 << 20, 16 << 20, 24 << 20, 32 << 20,
}

// sessionBuckets are the boundaries for WebSocket session lifetimes, in
// seconds. Sessions live for hours, so they need a different scale entirely:
// the interesting signal is reconnect churn (minutes) versus healthy long-lived
// registrations (hours).
var sessionBuckets = []float64{
	10, 60, 300, 900, 1800, 3600, 7200, 21600, 43200, 86400,
}

// Every instrument starts as a no-op, so a call that happens before Init — or
// after an Init that failed — records nothing instead of panicking on a nil
// interface. cmd/main.go overwrites these with real instruments at startup.
//
// Routing this through Init itself means any instrument added later is covered
// without a second place to remember.
func init() {
	_ = Init(noop.NewMeterProvider().Meter("uninitialized"))
}

// Init initializes all OTel instruments using the given meter.
// Call this once after your MeterProvider is set up.
func Init(meter metric.Meter) error {
	var err error

	RequestLatency, err = meter.Float64Histogram(
		"nb_relay_request_duration_seconds",
		metric.WithDescription("Total end-to-end HTTP handler latency"),
		metric.WithExplicitBucketBoundaries(requestBuckets...),
	)
	if err != nil {
		return err
	}

	AgentRTT, err = meter.Float64Histogram(
		"nb_relay_agent_rtt_seconds",
		metric.WithDescription("Latency from publishing RPC to agent until reply"),
		metric.WithExplicitBucketBoundaries(requestBuckets...),
	)
	if err != nil {
		return err
	}

	InFlight, err = meter.Int64UpDownCounter(
		"nb_relay_inflight_requests",
		metric.WithDescription("Number of in-flight RPC calls"),
	)
	if err != nil {
		return err
	}

	Fallbacks, err = meter.Int64Counter(
		"nb_relay_request_fallbacks_total",
		metric.WithDescription("Count of HTTP fallbacks to direct HTTP"),
	)
	if err != nil {
		return err
	}

	WS_Sessions, err = meter.Int64UpDownCounter(
		"nb_relay_ws_sessions",
		metric.WithDescription("Number of active WebSocket /register sessions"),
	)
	if err != nil {
		return err
	}

	WS_SessionDuration, err = meter.Float64Histogram(
		"nb_relay_ws_session_duration_seconds",
		metric.WithDescription("Duration of WebSocket /register sessions"),
		metric.WithExplicitBucketBoundaries(sessionBuckets...),
	)
	if err != nil {
		return err
	}

	WS_Messages, err = meter.Int64Counter(
		"nb_relay_ws_messages_total",
		metric.WithDescription("Total messages forwarded over WebSocket"),
	)
	if err != nil {
		return err
	}

	WS_MessageErrors, err = meter.Int64Counter(
		"nb_relay_ws_message_errors_total",
		metric.WithDescription("Agent messages and replies the relay could not forward, by reason: over_ws_limit, over_broker_limit, publish_failed, malformed"),
	)
	if err != nil {
		return err
	}

	WS_RepliesDelivered, err = meter.Int64Counter(
		"nb_relay_ws_replies_delivered_total",
		metric.WithDescription("Agent replies by delivery route: in-process or republished via AMQP"),
	)
	if err != nil {
		return err
	}

	RequestsExpiredInQueue, err = meter.Int64Counter(
		"nb_relay_requests_expired_in_queue_total",
		metric.WithDescription("Requests dead-lettered by the queue TTL before any agent session took them"),
	)
	if err != nil {
		return err
	}

	SessionProbes, err = meter.Int64Counter(
		"nb_relay_session_probes_total",
		metric.WithDescription("No-op probes sent to agents over their session websocket, by result"),
	)
	if err != nil {
		return err
	}

	SessionsClosedUnresponsive, err = meter.Int64Counter(
		"nb_relay_sessions_closed_unresponsive_total",
		metric.WithDescription("Agent sessions ended because the agent stopped answering probes while its websocket stayed up"),
	)
	if err != nil {
		return err
	}

	MCPSessionStoreFallbacks, err = meter.Int64Counter(
		"nb_relay_mcp_session_store_fallbacks_total",
		metric.WithDescription("Direct-MCP session store operations that fell back from Redis to per-pod memory"),
	)
	if err != nil {
		return err
	}

	MCPSessionCloseFailures, err = meter.Int64Counter(
		"nb_relay_mcp_session_close_failures_total",
		metric.WithDescription("Upstream MCP sessions the relay could not end, by reason"),
	)
	if err != nil {
		return err
	}

	ClientRequestsByScope, err = meter.Int64Counter(
		"nb_relay_client_requests_by_scope_total",
		metric.WithDescription("Client requests by caller scope (tenant, platform, missing), route and platform caller"),
	)
	if err != nil {
		return err
	}

	// Initialize per-request WebSocket metrics
	WS_InFlightRequests, err = meter.Int64UpDownCounter(
		"nb_relay_ws_requests_in_flight",
		metric.WithDescription("Number of in-flight WebSocket requests"),
	)
	if err != nil {
		return err
	}

	WS_RequestDuration, err = meter.Float64Histogram(
		"nb_relay_ws_request_duration_seconds",
		metric.WithDescription("Duration of WebSocket request round-trips"),
		metric.WithExplicitBucketBoundaries(requestBuckets...),
	)
	if err != nil {
		return err
	}

	WS_RequestTimeouts, err = meter.Int64Counter(
		"nb_relay_ws_request_timeouts_total",
		metric.WithDescription("Count of WebSocket request timeouts"),
	)
	if err != nil {
		return err
	}

	WS_RequestErrors, err = meter.Int64Counter(
		"nb_relay_ws_request_errors_total",
		metric.WithDescription("Count of WebSocket request errors"),
	)
	if err != nil {
		return err
	}

	AgentReplyBytes, err = meter.Int64Histogram(
		"nb_relay_agent_reply_bytes",
		metric.WithDescription("Size of agent replies returned to /request callers, by action"),
		metric.WithUnit("By"),
		metric.WithExplicitBucketBoundaries(replyBytesBuckets...),
	)
	if err != nil {
		return err
	}

	AgentRepliesTooLarge, err = meter.Int64Counter(
		"nb_relay_agent_replies_too_large_total",
		metric.WithDescription("/request calls answered with a too-large reply instead of the agent's, by action"),
	)
	if err != nil {
		return err
	}

	RequestsTooLarge, err = meter.Int64Counter(
		"nb_relay_requests_too_large_total",
		metric.WithDescription("/request bodies refused because they are larger than the relay can forward, by action"),
	)
	if err != nil {
		return err
	}

	return nil
}

// AttrAction returns a KeyValue for tagging by action name.
func AttrAction(action string) attribute.KeyValue {
	if action == "" {
		action = "unknown"
	}
	return attribute.String("action", action)
}

// AttrAccount returns a KeyValue for tagging by account ID.
func AttrAccount(accountID string) attribute.KeyValue {
	return attribute.String("account_id", accountID)
}

package database

// AgentLastAlive is a SQL expression over an agent row aliased "a": the last time
// the agent connected or the relay saw its session.
//
// last_connected_at alone cannot say that: it is when the session started, so a
// long-lived session would look dead. relayLastSeenAt moves every 10 minutes for
// a live session. GREATEST ignores NULL, so a row missing either value is judged
// on the other.
const AgentLastAlive = `GREATEST(a.last_connected_at::timestamptz, (a.connection_status->>'relayLastSeenAt')::timestamptz)`

// AgentAliveWithinDay is a SQL predicate over an agent row aliased "a". It holds
// when the agent was alive (see AgentLastAlive) in the last day.
const AgentAliveWithinDay = AgentLastAlive + ` > now() - interval '1 DAY'`

package database

// AgentAliveWithinDay is a SQL predicate over an agent row aliased "a". It holds
// when the agent connected, or the relay saw its session, in the last day.
//
// last_connected_at alone cannot say that: it is when the session started, so a
// session up for more than a day would drop out. relayLastSeenAt moves every 10
// minutes for a live session. GREATEST ignores NULL, so a row missing either value
// is judged on the other.
const AgentAliveWithinDay = `GREATEST(a.last_connected_at::timestamptz, (a.connection_status->>'relayLastSeenAt')::timestamptz) > now() - interval '1 DAY'`

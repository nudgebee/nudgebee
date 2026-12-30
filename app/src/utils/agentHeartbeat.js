import { parseDateValue } from '@shared/format/Datetime';

/**
 * When the agent was last heard from. `last_connected_at` is when the relay session
 * STARTED, so a healthy long-lived connection leaves it hours old while still CONNECTED.
 * The real liveness signals are the relay's periodic `relayLastSeenAt` and the agent's
 * telemetry stamp `healthCheckedAt`; the latest of the three is the heartbeat.
 */
export const latestHeartbeat = (lastConnectedAt, connectionStatus) => {
  let best = '';
  let bestMs = -Infinity;
  for (const candidate of [lastConnectedAt, connectionStatus?.relayLastSeenAt, connectionStatus?.healthCheckedAt]) {
    const ms = candidate ? parseDateValue(candidate).getTime() : NaN;
    if (!Number.isNaN(ms) && ms > bestMs) {
      best = candidate;
      bestMs = ms;
    }
  }
  return best;
};

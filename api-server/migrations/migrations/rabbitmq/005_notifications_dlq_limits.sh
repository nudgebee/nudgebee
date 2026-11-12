#!/bin/bash
# Migration: bound notifications_dlq by age and by size.
#
# Notifications that exhaust their retries are parked here and nothing reads the
# queue, so without a bound it grows until the broker's disk fills. 14 days keeps
# a parked message twice as long as its delivery rows, because it is the only
# full copy of what failed. 128MB matches the collector .dlq queues; drop-head
# sheds the oldest first.
#
# A policy, not a queue argument: the queue already exists without those
# arguments, and redeclaring it with them answers PRECONDITION_FAILED (406).
#
# Expiry only covers messages parked after this applies. Older ones never expire,
# and while one sits at the head, newer ones behind it stay queued too. The size
# cap covers every message, so it is what bounds the queue until the old ones go.
#
# Safe to re-run: PUT on a policy is a full replace, so re-running converges.

BASE="http://${RABBIT_MQ_HOST}:15672/api"
VH="%2F"

echo "--- 005_notifications_dlq_limits: start ---"

# No -f: RabbitMQ's error body is what explains a refused policy. The status code
# is appended on its own last line and split off below.
resp=$(curl -sS --max-time 30 -w '\n%{http_code}' -u "$RABBIT_MQ_USERNAME:$RABBIT_MQ_PASSWORD" \
  -H "content-type: application/json" \
  -X PUT "$BASE/policies/$VH/nb-notifications-dlq" -d '{
  "pattern": "^notifications_dlq$",
  "apply-to": "queues",
  "priority": 1,
  "definition": {
    "message-ttl": 1209600000,
    "max-length-bytes": 134217728,
    "overflow": "drop-head"
  }
}' 2>&1)
rc=$?
status="none"
body=$resp
if [ $rc -eq 0 ]; then
  status=${resp##*$'\n'}
  body=${resp%$'\n'*}
fi

if [ $rc -eq 0 ] && { [ "$status" = "201" ] || [ "$status" = "204" ]; }; then
  echo "applied policy: nb-notifications-dlq"
else
  # Loud, but exit 0 for the same reason as 002: a non-zero exit fails the whole
  # install or upgrade with no retry. The queue stays unbounded until this re-runs.
  echo "FAILED to apply policy: nb-notifications-dlq | curl exit $rc, HTTP $status | response: $body" >&2
  echo "WARNING: notifications_dlq is UNBOUNDED until this migration is re-run." >&2
fi

echo "--- 005_notifications_dlq_limits: done ---"

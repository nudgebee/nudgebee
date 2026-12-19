#!/bin/bash
# Migration: remove the k8s_agent_spend queue.
#
# The k8s-collector no longer reads it: agents stopped posting spend to the
# collector (spend now arrives through the server-side OpenCost sync, which the
# collector processes inline), so the queue had no publisher and its consumer
# was removed. Left in place, it would sit with no consumer and trip the
# "queue has no consumers" alert.
#
# Deleting discards anything still parked in it; nothing has published to it.
#
# Safe to re-run: delete is idempotent (logs skip if already deleted). An old
# collector pod during a rollout may declare it again; the next run removes it.

BASE="http://${RABBIT_MQ_HOST}:15672/api"
VH="%2F"

# Never fails the deploy: anything other than deleted / already gone is a
# warning, and the script re-runs on the next deploy.
delete_queue() {
  status=$(curl -sS --max-time 30 -u "$RABBIT_MQ_USERNAME:$RABBIT_MQ_PASSWORD" -o /dev/null -w "%{http_code}" -X DELETE "$BASE/queues/$VH/$1")
  rc=$?
  if [ $rc -ne 0 ]; then
    echo "WARN: could not reach RabbitMQ to delete queue $1 (curl exit $rc)" >&2
  elif [ "$status" = "204" ]; then
    echo "deleted queue: $1"
  elif [ "$status" = "404" ]; then
    echo "skipped queue (not found or already deleted): $1"
  else
    echo "WARN: deleting queue $1 returned HTTP $status" >&2
  fi
}

echo "--- 007_remove_k8s_agent_spend_queue: start ---"
delete_queue k8s_agent_spend
echo "--- 007_remove_k8s_agent_spend_queue: done ---"

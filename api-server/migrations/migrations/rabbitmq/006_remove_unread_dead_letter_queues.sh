#!/bin/bash
# Migration: remove dead-letter queues that nothing reads (#43443).
#
# A dead-letter queue is kept only where the message is the only copy, and then
# it has a reader: k8s_agent_events.dlq stays (the k8s-collector records each
# message in Postgres). The ones removed here hold work that the next scheduled
# run replaces -- agent inventory and spend are re-sent every cycle, cloud
# metrics/events jobs are re-enqueued by the collector's schedules -- and their
# drops are now counted by the services instead. The post-report and
# cost-report ones were configured but never used, and the `{queue}.dlq` names
# are where the old poison-message path published; they are removed if a hand
# or an older build created them.
#
# Deleting discards whatever is parked in them: unread copies of work that has
# since been redone.
#
# Safe to re-run: delete is idempotent (logs skip if already deleted). An old
# pod during a rollout may declare one again; the next run removes it.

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

echo "--- 006_remove_unread_dead_letter_queues: start ---"

for q in \
  k8s_agent_discovery.dlq \
  k8s_agent_spend.dlq \
  cloud_account_metrics_dlq \
  cloud_account_metrics.dlq \
  cloud_account_events.dlq \
  cloud_account_post_report.dlq \
  cloud_account_cost_report.dlq; do
  delete_queue "$q"
done

echo "--- 006_remove_unread_dead_letter_queues: done ---"

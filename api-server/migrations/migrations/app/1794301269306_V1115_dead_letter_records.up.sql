-- Two records that replace dead-letter queues nobody read (#43443).
--
-- k8s_agent_failed_events: agent events that reached k8s_agent_events.dlq. An
-- event is pushed once, so the dead-lettered message is the only copy. The
-- collector folds them into one row per account, reason and hour (count, bytes,
-- first payload as a sample), so a flood on the broker stays a handful of rows
-- here. account_id is text and '' when the payload is unreadable. Rows older
-- than 7 days are deleted by the collector.
--
-- cloud_account_cost_report_status: the outcome of each account's cost report
-- per billing month. A failed month is re-sent by the daily enqueuer until it
-- succeeds or reaches the attempt limit, replacing the cost-report DLQ that was
-- never configured (failures were dropped).
--
-- Lock window: both tables are new; no existing table is touched.

CREATE TABLE IF NOT EXISTS "public"."k8s_agent_failed_events" (
    "account_id" text NOT NULL,
    "tenant_id" text NULL,
    "reason" text NOT NULL,
    "hour" timestamptz NOT NULL,
    "count" bigint NOT NULL DEFAULT 0,
    "bytes" bigint NOT NULL DEFAULT 0,
    "sample_payload" text NULL,
    "first_seen" timestamptz NOT NULL DEFAULT now(),
    "last_seen" timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY ("account_id", "reason", "hour")
);

CREATE INDEX IF NOT EXISTS "k8s_agent_failed_events_hour_idx"
    ON "public"."k8s_agent_failed_events" ("hour");

CREATE TABLE IF NOT EXISTS "public"."cloud_account_cost_report_status" (
    "account_id" uuid NOT NULL,
    "tenant_id" uuid NOT NULL,
    "year" integer NOT NULL,
    "month" integer NOT NULL,
    "status" text NOT NULL CHECK ("status" IN ('ok', 'failed')),
    "attempts" integer NOT NULL DEFAULT 0,
    "error" text NULL,
    "updated_at" timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY ("account_id", "year", "month")
);

CREATE INDEX IF NOT EXISTS "cloud_account_cost_report_status_failed_idx"
    ON "public"."cloud_account_cost_report_status" ("attempts") WHERE "status" = 'failed';

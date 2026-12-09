-- Which scanner is running for which cluster, so no two routes (agent heartbeat,
-- daily cron, first connect, UI refresh) start the same scanner at once. Each
-- start schedules a Kubernetes Job on the customer's cluster; on 2026-10-27 dev
-- showed first connect and the first heartbeat each starting every Job-based
-- scanner, from different pods, 93 ms apart.
--
-- One row per (account, scanner), reused across runs (scan_orchestrator/claims.go).
-- lease_until bounds a claim whose holder died; attempts counts the runs that
-- took over a claim nobody finished, so a scanner that keeps crashing its pod
-- gives up instead of rerunning every lease. No foreign key: a row for a deleted
-- account is inert.
--
-- Lock window: a new empty table; no lock on existing tables.
CREATE TABLE IF NOT EXISTS public.scan_claims (
    account_id  uuid        NOT NULL,
    scanner     text        NOT NULL,
    tenant_id   uuid        NOT NULL,
    claimed_at  timestamptz NOT NULL,
    lease_until timestamptz NOT NULL,
    finished_at timestamptz,
    attempts    int         NOT NULL DEFAULT 0,
    PRIMARY KEY (account_id, scanner)
);

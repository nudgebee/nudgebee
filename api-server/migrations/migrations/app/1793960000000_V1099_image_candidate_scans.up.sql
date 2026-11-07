-- Migration: Image candidate scans
-- Version: V1097
-- Description: Background candidate image scans (#43534). A scan used to hold
-- one HTTP request open for up to 35 minutes, so a services-server deploy lost
-- it. The request now records a row here and returns its id; the worker
-- queue runs the scan and stores the result in this row; a later call reads it.
--
-- status: running -> done. A scan whose worker died stays running and is run
-- again when the queue redelivers its message; attempts bounds that.
--
-- No index beyond the primary key: every read is by id. Rows are not deleted yet;
-- a retention cleanup, with the index it needs, is a follow-up.
--
-- Locks: a new, empty table; nothing else is touched.

CREATE TABLE IF NOT EXISTS public.image_candidate_scans (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id        uuid        NOT NULL,
    cloud_account_id uuid        NOT NULL,
    target           jsonb       NOT NULL,
    status           text        NOT NULL DEFAULT 'running',
    attempts         integer     NOT NULL DEFAULT 0,
    result           jsonb,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now()
);

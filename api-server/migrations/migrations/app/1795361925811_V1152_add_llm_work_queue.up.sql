-- Fair work queue for Nubi (#37948). One row per piece of llm-server work that is
-- waiting for, or holding, a slot. Finished work is deleted, so the table only ever
-- holds live work; the work's own record (event analysis, message) keeps its history.
-- Expected lock window: CREATE TABLE and indexes on a new, empty table; no existing
-- table is rewritten (nb_workers gains a nullable column, a catalog-only change).
CREATE TABLE IF NOT EXISTS public.llm_work_queue (
    id           uuid PRIMARY KEY,
    source       text NOT NULL,
    lane         text NOT NULL,
    priority     int NOT NULL DEFAULT 0,
    newest_first boolean NOT NULL DEFAULT false,
    tenant_id    uuid NOT NULL,
    account_id   uuid NOT NULL,
    user_id      uuid,
    ref_type     text NOT NULL,
    ref_id       text NOT NULL,
    request      jsonb,
    dedup_key    text,
    status       text NOT NULL DEFAULT 'waiting' CHECK (status IN ('waiting', 'running')),
    enqueued_at  timestamptz NOT NULL DEFAULT now(),
    not_before   timestamptz NOT NULL DEFAULT now(),
    deadline_at  timestamptz,
    attempts     int NOT NULL DEFAULT 0,
    claimed_by   text,
    claimed_at   timestamptz,
    heartbeat_at timestamptz
);

CREATE INDEX IF NOT EXISTS idx_llm_work_queue_waiting
    ON public.llm_work_queue (lane, not_before) WHERE status = 'waiting';
CREATE INDEX IF NOT EXISTS idx_llm_work_queue_running
    ON public.llm_work_queue (lane, tenant_id, account_id) WHERE status = 'running';
CREATE INDEX IF NOT EXISTS idx_llm_work_queue_deadline
    ON public.llm_work_queue (deadline_at) WHERE status = 'waiting' AND deadline_at IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS uq_llm_work_queue_dedup
    ON public.llm_work_queue (dedup_key) WHERE dedup_key IS NOT NULL;

-- Each llm-server pod reports its slots per lane here with its heartbeat, so a
-- lane's capacity is the sum over live pods. Null for every other service.
ALTER TABLE public.nb_workers ADD COLUMN IF NOT EXISTS work_slots jsonb;

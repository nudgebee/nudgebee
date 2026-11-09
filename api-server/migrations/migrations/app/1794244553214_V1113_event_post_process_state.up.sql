-- Post-processing state of each newly stored event (#43441). Triage,
-- investigation and notifications ran off one RabbitMQ message, which is lost
-- when it expires, the broker restarts, or the consumer fails to load the
-- event; nothing recorded that the work was still owed. InsertEvent now writes
-- a row here in the same statement as the event, the consumer claims it before
-- running and stamps done_at after, and the "Event Post-Process Recovery" cron
-- re-drives rows that are ready but not done. Done rows are deleted after 7 days.
--
-- ready_at: when the event may be post-processed. NULL while asynchronous
-- enrichment still owns it. claimed_at: a worker's lease. redriven_at: last
-- re-publish by the sweep, so a backed-up queue is not sent a copy every run.
CREATE TABLE IF NOT EXISTS public.event_post_process_state (
    event_id uuid PRIMARY KEY REFERENCES public.events (id) ON DELETE CASCADE,
    created_at timestamptz NOT NULL DEFAULT now(),
    ready_at timestamptz,
    claimed_at timestamptz,
    claim_count integer NOT NULL DEFAULT 0,
    redriven_at timestamptz,
    done_at timestamptz
);

CREATE INDEX IF NOT EXISTS event_post_process_state_pending_idx
    ON public.event_post_process_state (created_at)
    WHERE done_at IS NULL;

-- The sweep deletes done rows past 7 days on every run; without this it would
-- scan the whole table, which holds a week of events.
CREATE INDEX IF NOT EXISTS event_post_process_state_done_idx
    ON public.event_post_process_state (done_at)
    WHERE done_at IS NOT NULL;

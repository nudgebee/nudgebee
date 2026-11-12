-- Progress of long-running background jobs that work through a large table in
-- batches across boots (Part of #43649). One row per job:
--   cursor   where the next batch starts (the last key processed), so a job
--            stopped by a deploy resumes instead of starting over;
--   done_at  set when the job has covered the whole table, so later boots skip
--            it; a job reruns by changing its name (e.g. a rules version in it);
--   stats    counters from the runs so far, for operators;
--   started_at when the job first started: before marking itself done, a job
--            rechecks rows stamped since then (minus a margin), which a pod
--            still on the old code may have written behind the cursor.
-- First user: the audit redaction backfill in api-server
-- (services/audit/backfill.go).
--
-- Lock window: creates an empty table; no existing table is touched.
CREATE TABLE IF NOT EXISTS public.background_job_state (
    job        text PRIMARY KEY,
    cursor     text NOT NULL DEFAULT '',
    done_at    timestamptz,
    stats      jsonb NOT NULL DEFAULT '{}'::jsonb,
    started_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

COMMENT ON TABLE public.background_job_state IS
    'Cursor and done marker of batched background jobs (one row per job). Deleting a row makes that job start over on the next boot.';

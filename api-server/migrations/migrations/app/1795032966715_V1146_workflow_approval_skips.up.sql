-- One approval step that runs without asking (#44556).
--
-- An account admin marks an approval step of an automation so it answers
-- itself with the option its one change step waits for. The mark is a row
-- here and not part of the versioned definition, for the reason V915 gives
-- for ai_auto_approve: removing it must take effect on the next run, survive
-- a version rollback and not wait on a publish.
--
-- step_hash binds the mark to the whole definition it was checked on
-- (triggers and hooks included; canvas layout and webhook secrets left out).
-- A run answers from the mark only when the definition it runs hashes the
-- same, and a draft save that changes the definition deletes the row.
--
-- New, empty table: no lock on an existing one.
CREATE TABLE IF NOT EXISTS public.workflow_approval_skips (
    workflow_id      uuid        NOT NULL REFERENCES public.workflows (id) ON DELETE CASCADE,
    approval_task_id text        NOT NULL,
    tenant_id        uuid        NOT NULL,
    account_id       uuid        NOT NULL,
    gated_task_id    text        NOT NULL,
    answer           text        NOT NULL,
    step_hash        text        NOT NULL,
    undo             text        NOT NULL,
    clean_runs       integer     NOT NULL,
    qualifying_runs  jsonb       NOT NULL DEFAULT '[]'::jsonb,
    allowed_by       uuid        NOT NULL,
    allowed_at       timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (workflow_id, approval_task_id)
);

COMMENT ON TABLE public.workflow_approval_skips IS
    'Approval steps an account admin let run without asking: answered with answer when the running definition hashes to step_hash. Not versioned, so removing a row takes effect on the next run.';

-- Registers AUTOMATION_STEP_RUNS_WITHOUT_APPROVAL; registering does NOT enable it.
-- Per account (an account row wins over the tenant row). Off by default: no row
-- means every approval step asks, as before.
INSERT INTO public.feature (value, display_name, category, polarity, description)
VALUES (
    'AUTOMATION_STEP_RUNS_WITHOUT_APPROVAL',
    'Automation steps that run without approval',
    'access',
    'opt_in',
    'Lets an account admin mark one approval step of an automation to answer itself, once the change it gates has 3 approved runs with no failure. Off means every approval step asks, and marked steps ask again.'
)
ON CONFLICT (value) DO UPDATE SET
    display_name = EXCLUDED.display_name,
    category     = EXCLUDED.category,
    polarity     = EXCLUDED.polarity,
    description  = EXCLUDED.description;

-- Alert playbooks: a per-account, per-alert playbook learned from earlier investigations and chat follow-ups.
--
-- 1. Registers EVENT_ALERT_PLAYBOOK; registering does NOT enable it. Per account (an account row wins over the
--    tenant row), via feature_flag. No row means investigations are built exactly as before and nothing is learned.
INSERT INTO public.feature (value, display_name, category, polarity, description)
VALUES (
    'EVENT_ALERT_PLAYBOOK',
    'Alert playbooks (trial)',
    'events',
    'opt_in',
    'Learns a playbook for each alert from its investigations and chat follow-ups: how to get the data, what to check, and what earlier runs found. When the alert fires again, half of its investigations are given the playbook as hypotheses to re-check; the other half are not, for comparison. Off means investigations are as before and nothing is learned.'
)
ON CONFLICT (value) DO UPDATE SET
    display_name = EXCLUDED.display_name,
    category     = EXCLUDED.category,
    polarity     = EXCLUDED.polarity,
    description  = EXCLUDED.description;

-- 2. A playbook is stored as a knowledge-base row of its own type. It is hidden from the knowledge-base screens and
--    from agents, and is read only by key. Every value in use today is kept.
ALTER TABLE public.llm_knowledgebases DROP CONSTRAINT IF EXISTS kb_type_check;
ALTER TABLE public.llm_knowledgebases
    ADD CONSTRAINT kb_type_check CHECK (kb_type IN ('manual', 'integration', 'alert_playbook'));

-- 3. Work queue for playbook updates: event_log_analysis rows with analysis_type = 'playbook_fold' (status is always
--    COMPLETED; the state is JSON in `analysis`). The claim and dedupe queries read only these rows. The CASE keeps
--    the JSON cast off every other row (their `analysis` is plain text) and is repeated verbatim by the queries.
--
--    Lock window: CREATE INDEX (not CONCURRENTLY, which cannot run inside the migration transaction) holds a SHARE
--    lock on event_log_analysis while it scans the table, blocking writes for that time. The predicate matches no
--    rows when this runs, but the scan still reads the whole table (about 2 GB on the largest install measured,
--    expect tens of seconds). On managed environments the indexes are built beforehand with
--    CREATE INDEX CONCURRENTLY IF NOT EXISTS, so these statements are no-ops there.
CREATE INDEX IF NOT EXISTS idx_event_log_analysis_playbook_fold_queue
    ON public.event_log_analysis (cloud_account_id,
        (CASE WHEN analysis_type = 'playbook_fold' THEN (analysis::jsonb) ->> 'key' END),
        (CASE WHEN analysis_type = 'playbook_fold' THEN (analysis::jsonb) ->> 'state' END))
    WHERE analysis_type = 'playbook_fold';
CREATE INDEX IF NOT EXISTS idx_event_log_analysis_playbook_fold_source
    ON public.event_log_analysis ((CASE WHEN analysis_type = 'playbook_fold' THEN (analysis::jsonb) ->> 'source_id' END))
    WHERE analysis_type = 'playbook_fold';

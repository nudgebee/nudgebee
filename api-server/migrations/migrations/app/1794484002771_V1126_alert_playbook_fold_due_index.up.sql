-- Alert playbook fold queue: an index over only the waiting and claimed fold rows, which the fold worker scans every
-- minute (DuePlaybookKeys, ClaimPlaybookFolds, SkipStalePlaybookFolds). The queue index of V1125 also holds every
-- finished fold kept as history, so those scans grew with history rather than with the backlog.
--
--    Lock window: CREATE INDEX (not CONCURRENTLY, which cannot run inside the migration transaction) holds a SHARE
--    lock on event_log_analysis while it scans the table, blocking writes for that time. The predicate matches only
--    queued and claimed fold rows, but the scan still reads the whole table (about 2 GB on the largest install
--    measured, expect tens of seconds). On managed environments the index is built beforehand with
--    CREATE INDEX CONCURRENTLY IF NOT EXISTS, so this statement is a no-op there.
CREATE INDEX IF NOT EXISTS idx_event_log_analysis_playbook_fold_due
    ON public.event_log_analysis (cloud_account_id,
        (CASE WHEN analysis_type = 'playbook_fold' THEN (analysis::jsonb) ->> 'key' END))
    WHERE analysis_type = 'playbook_fold'
      AND (CASE WHEN analysis_type = 'playbook_fold' THEN (analysis::jsonb) ->> 'state' END) IN ('queued', 'claimed');

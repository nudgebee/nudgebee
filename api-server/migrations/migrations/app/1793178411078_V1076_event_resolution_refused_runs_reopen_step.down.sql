-- Restores V1055's index. Fails if a refused step was decided again under the same approval key since the up ran;
-- those pairs are resolved by hand first. The backfilled data.refused stays on the rows.
SET LOCAL lock_timeout = '5s';

DROP INDEX IF EXISTS public.uq_event_resolution_approval_key;
CREATE UNIQUE INDEX IF NOT EXISTS uq_event_resolution_approval_key
    ON public.event_resolution ((data->>'approval_key'))
 WHERE type = 'CommandExecution'
   AND data->>'approval_key' IS NOT NULL
   AND status <> 'Unknown'
   AND COALESCE(data->>'not_sent', '') <> 'true';

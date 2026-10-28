-- #40734: a remediation run the executor refused for lack of permission no longer decides its plan step, so the
-- person can run it themselves and mark it done, or run it again once the permission is granted. llm-server marks
-- such runs data.refused = true (api markRefusal) and its claim skips them (events decisionRow.decides); the
-- one-decision-per-step index must leave them out the same way.
-- Lock window: event_resolution holds a few hundred rows (2026-10). The backfill UPDATE and the index rebuild
-- (SHARE) each take well under 1 s; lock_timeout fails the migration rather than queue behind a long tx.
SET LOCAL lock_timeout = '5s';

-- Runs refused before llm-server wrote the flag: the same markers as api isPermissionRefusal, applied once, with the
-- first line that says so as the reason (api errorLine).
WITH refused AS (
  SELECT er.id,
         (SELECT btrim(l) FROM regexp_split_to_table(er.data->>'error', '\n') WITH ORDINALITY AS t(l, n)
           WHERE lower(l) ~ 'cannot [^[:space:]]+ resource'
              -- Literal substrings, as Go's strings.Contains: LIKE would read the "_" in permission_denied as a wildcard.
              OR EXISTS (SELECT 1 FROM unnest(ARRAY['not in read-only allowlist', 'enablewritepermissions', 'accessdenied',
                   'unauthorizedoperation', 'is not authorized to perform', 'permission_denied', 'does not have permission',
                   'authorizationfailed']) AS m WHERE strpos(lower(l), m) > 0)
           ORDER BY n LIMIT 1) AS reason
    FROM public.event_resolution er
   WHERE er.type = 'CommandExecution'
     AND er.status = 'Failed'
     AND COALESCE(er.data->>'not_sent', '') <> 'true'
     AND COALESCE(er.data->>'manual', '') <> 'true'
     AND COALESCE(er.data->>'kind', '') <> 'automation'
     AND COALESCE(er.data->>'refused', '') <> 'true'
)
UPDATE public.event_resolution er
   SET data = er.data || jsonb_build_object('refused', true, 'refused_reason', refused.reason)
  FROM refused
 WHERE er.id = refused.id AND refused.reason IS NOT NULL;

-- The new predicate covers a subset of the rows the old one did, so building it cannot hit a duplicate.
DROP INDEX IF EXISTS public.uq_event_resolution_approval_key;
CREATE UNIQUE INDEX IF NOT EXISTS uq_event_resolution_approval_key
    ON public.event_resolution ((data->>'approval_key'))
 WHERE type = 'CommandExecution'
   AND data->>'approval_key' IS NOT NULL
   AND status <> 'Unknown'
   AND COALESCE(data->>'not_sent', '') <> 'true'
   AND COALESCE(data->>'refused', '') <> 'true';

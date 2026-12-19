-- Archive Popeye findings left Open by the k8s collector's retired Popeye handler.
--
-- The api-server scan orchestrator writes Popeye findings one row per resource,
-- with account_object_id "namespace/Kind/name". The collector wrote two other
-- shapes that nothing refreshes or archives any more:
--
--   rule_name = 'misconfigurations'      one row per pod
--   '<kind>_misconfigurations' with an   one summary row per kind; the
--   account_object_id that has no '/'    account_object_id is the kind itself
--
-- On accounts the orchestrator scans, these rows duplicate its findings. On
-- accounts it never scans (agent gone), they stay Open forever. From now on the
-- orchestrator's archive also matches the bare name; this clears the backlog,
-- including accounts no scan will reach.
--
-- Open rows only: Dismissed, snoozed, InProgress and Closed rows keep the state
-- a user gave them.
--
-- Not reversible: archived rows can't be told apart from rows that were already
-- Archive, and the archive retention job may delete them later. Every row this
-- statement touches gets the same updated_at (the migration's transaction
-- time), which is the only handle for reopening them by hand.
--
-- Expected lock window: row locks on the matched rows only, about 16k on the
-- largest install measured (300 on dev); finding them is an index scan on
-- category that took under 50 ms there.

UPDATE recommendation
SET status = 'Archive', updated_at = NOW()
WHERE category = 'Configuration'
  AND status = 'Open'
  AND (
    rule_name = 'misconfigurations'
    OR (rule_name LIKE '%\_misconfigurations' AND account_object_id !~ '/')
  );

-- HPA spec per workload, and the status every reader derives from it.
--
-- hpa holds spec fields only (name, min, max, metrics). The updated_at trigger
-- fires on every UPDATE, so fields that move on their own (current or desired
-- replicas, conditions) stay out of it.
--
-- created_at is when this row was inserted, unlike creation_time, which is the
-- Kubernetes object's and is rewritten on upsert. A row inserted after the last
-- sync has an hpa nobody has looked at yet, so it must not read as "no HPA".
-- Existing rows take the migration time, so rows without an hpa can read unknown
-- until the first sync that runs more than the status margin after the migration.
--
-- Lock window: both columns are metadata-only (now() is stable, so there is no
-- table rewrite). ACCESS EXCLUSIVE on k8s_workloads is held only for the catalog
-- change.

ALTER TABLE public.k8s_workloads ADD COLUMN IF NOT EXISTS hpa jsonb;
ALTER TABLE public.k8s_workloads ADD COLUMN IF NOT EXISTS created_at timestamptz NOT NULL DEFAULT now();

-- unknown, present or absent, for one k8s_workloads row. p_agent_status is
-- connection_status of the account's type='k8s' agent row, and NULL when it has
-- none. This lives in the database because Go and Python read it, and two copies
-- of a freshness rule would drift. The 3h window is three missed hourly syncs.
-- The 15 minutes is there because created_at is the insert transaction's start: a
-- row can carry a time before the sync yet commit after it, unseen by that sync.
-- Reading unknown for one more hour is safe; a false "no HPA" is not.
CREATE OR REPLACE FUNCTION fn_k8s_workload_hpa_status(p_hpa jsonb, p_created_at timestamptz, p_agent_status jsonb)
RETURNS text AS $$
    SELECT CASE
        WHEN p_agent_status ->> 'hpa_synced_at' IS NULL
            OR (p_agent_status ->> 'hpa_synced_at')::timestamptz < now() - interval '3 hours'
            OR p_agent_status ->> 'hpa_supported' = 'false'
            OR (p_hpa IS NULL AND p_created_at > (p_agent_status ->> 'hpa_synced_at')::timestamptz - interval '15 minutes')
        THEN 'unknown'
        WHEN p_hpa IS NOT NULL THEN 'present'
        ELSE 'absent'
    END;
$$ LANGUAGE sql STABLE;

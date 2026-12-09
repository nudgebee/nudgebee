-- Skill source Auto sync switch (#42410). With it off, the scheduled job only
-- notes a newer commit in available_commit; an admin applies it with Sync now.
-- Existing sources keep syncing as before (added with DEFAULT true); new ones
-- start off. A constant default and a nullable column: no table rewrite.
ALTER TABLE public.llm_kb_skill_sources ADD COLUMN IF NOT EXISTS auto_sync BOOLEAN NOT NULL DEFAULT true;
ALTER TABLE public.llm_kb_skill_sources ALTER COLUMN auto_sync SET DEFAULT false;
ALTER TABLE public.llm_kb_skill_sources ADD COLUMN IF NOT EXISTS available_commit TEXT;

COMMENT ON COLUMN public.llm_kb_skill_sources.auto_sync IS 'Apply new commits on the scheduled sync; when false the sync only records available_commit';
COMMENT ON COLUMN public.llm_kb_skill_sources.available_commit IS 'Newer commit of the branch found by the scheduled check, waiting for Sync now; NULL when none';

-- Timestamps as plain TIMESTAMP holding UTC, like the other llm_* tables (V1054
-- created them as TIMESTAMPTZ). Rewrites the table under a brief exclusive lock;
-- it holds one row per configured repository.
ALTER TABLE public.llm_kb_skill_sources
    ALTER COLUMN created_at TYPE TIMESTAMP USING created_at AT TIME ZONE 'UTC',
    ALTER COLUMN updated_at TYPE TIMESTAMP USING updated_at AT TIME ZONE 'UTC',
    ALTER COLUMN last_synced_at TYPE TIMESTAMP USING last_synced_at AT TIME ZONE 'UTC';

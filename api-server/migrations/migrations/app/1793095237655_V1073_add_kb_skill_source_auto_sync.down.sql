ALTER TABLE public.llm_kb_skill_sources
    ALTER COLUMN created_at TYPE TIMESTAMPTZ USING created_at AT TIME ZONE 'UTC',
    ALTER COLUMN updated_at TYPE TIMESTAMPTZ USING updated_at AT TIME ZONE 'UTC',
    ALTER COLUMN last_synced_at TYPE TIMESTAMPTZ USING last_synced_at AT TIME ZONE 'UTC';
ALTER TABLE public.llm_kb_skill_sources DROP COLUMN IF EXISTS available_commit;
ALTER TABLE public.llm_kb_skill_sources DROP COLUMN IF EXISTS auto_sync;

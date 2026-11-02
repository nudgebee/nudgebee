-- The knowledge-base judge can now keep more than one document (#42824): two
-- runbooks for the same alert both answer it, and keeping only the best hid the
-- other from the agent. judge_kept_ref holds one ref, so the trace would report
-- the second kept document as passed over.
--
-- A new nullable column, no backfill: rows written before it read their single
-- judge_kept_ref instead, which still holds the best pick on new rows.
ALTER TABLE "public"."llm_retrieval_trace"
    ADD COLUMN IF NOT EXISTS "judge_kept_refs" text[];

COMMENT ON COLUMN "public"."llm_retrieval_trace"."judge_kept_refs" IS
    'Parent document ids of every candidate the judge kept, best first, matching candidates[].ref. NULL on rows written before the judge could keep more than one; read judge_kept_ref there.';

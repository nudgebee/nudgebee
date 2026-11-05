-- Schema-only rollback: the narrower CHECK is re-added NOT VALID, so existing
-- 'excluded' marks are left untouched rather than rewritten. A rolled-back
-- llm-server treats them as unmarked (they are neither 'sop' nor 'fact').
ALTER TABLE public.llm_kb_capability_entries
    DROP CONSTRAINT IF EXISTS kb_capability_entries_note_category_check;
ALTER TABLE public.llm_kb_capability_entries
    ADD CONSTRAINT kb_capability_entries_note_category_check
        CHECK (note_category IS NULL OR note_category IN ('sop', 'fact')) NOT VALID;

-- #42882: a knowledge base document can be marked 'excluded' — kept indexed and listed,
-- but never returned to an investigation. Widens the CHECK V977 put on note_category.
-- Lock window: ACCESS EXCLUSIVE on llm_kb_capability_entries while the new CHECK
-- validates its rows (a small table: one row per KB mark / collection / capability).
ALTER TABLE public.llm_kb_capability_entries
    DROP CONSTRAINT IF EXISTS kb_capability_entries_note_category_check;
ALTER TABLE public.llm_kb_capability_entries
    ADD CONSTRAINT kb_capability_entries_note_category_check
        CHECK (note_category IS NULL OR note_category IN ('sop', 'fact', 'excluded'));

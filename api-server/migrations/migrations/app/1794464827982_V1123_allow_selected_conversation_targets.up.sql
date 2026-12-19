-- A conversation's targets can also be the accounts or integrations the user
-- picked when starting it (#40496): via = 'selected'. Such a row counts for
-- visibility like any other, and becomes 'tool' or 'workspace' once used.
--
-- Lock window: replacing the check holds an ACCESS EXCLUSIVE lock on
-- llm_conversation_targets while the new check scans it (one row per target a
-- conversation used: about 230k rows, 40 MB on dev). Writers to the table
-- wait that long; reads of llm_conversations are not blocked.
ALTER TABLE public.llm_conversation_targets DROP CONSTRAINT IF EXISTS llm_conversation_targets_via_check;
ALTER TABLE public.llm_conversation_targets ADD CONSTRAINT llm_conversation_targets_via_check
    CHECK (via IN ('conversation', 'tool', 'workspace', 'selected'));

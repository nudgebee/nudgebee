-- Selected targets stay rows, so a rollback doesn't widen who can read a conversation.
UPDATE public.llm_conversation_targets SET via = 'conversation' WHERE via = 'selected';
ALTER TABLE public.llm_conversation_targets DROP CONSTRAINT IF EXISTS llm_conversation_targets_via_check;
ALTER TABLE public.llm_conversation_targets ADD CONSTRAINT llm_conversation_targets_via_check
    CHECK (via IN ('conversation', 'tool', 'workspace'));

-- The accounts and integrations a Nubi conversation used (#40496). One row per
-- target: the conversation's own account when it is saved, then every other
-- account or integration a call reached, whether it succeeded or not. Workspace
-- commands are recorded before they are sent; tool calls when they return,
-- before their result is saved. A later change decides who may read a
-- conversation from these rows.
--
-- Lock window: the new table is created and filled. llm_conversation_tool_calls
-- is only read (one scan, about 1.6 GB of heap on dev). The foreign key locks
-- each referenced llm_conversations row FOR KEY SHARE until commit: updates to
-- conversations proceed, but deleting one waits for the migration to finish.

CREATE TABLE IF NOT EXISTS public.llm_conversation_targets (
    conversation_id uuid NOT NULL REFERENCES public.llm_conversations(id) ON DELETE CASCADE,
    kind text NOT NULL CHECK (kind IN ('account', 'integration')),
    target_id uuid NOT NULL,
    -- How the target was reached: 'conversation' (its own account), 'tool'
    -- (a tool call) or 'workspace' (a command in the workspace).
    via text NOT NULL CHECK (via IN ('conversation', 'tool', 'workspace')),
    first_used_at timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT llm_conversation_targets_pk PRIMARY KEY (conversation_id, kind, target_id)
);

CREATE INDEX IF NOT EXISTS llm_conversation_targets_target_idx
    ON public.llm_conversation_targets (target_id);

-- Every conversation's own account.
INSERT INTO public.llm_conversation_targets (conversation_id, kind, target_id, via, first_used_at)
SELECT c.id, 'account', c.account_id, 'conversation', c.created_at
FROM public.llm_conversations c
ON CONFLICT DO NOTHING;

-- Other accounts that tool calls are recorded as having run on.
INSERT INTO public.llm_conversation_targets (conversation_id, kind, target_id, via, first_used_at)
SELECT t.conversation_id, 'account', (t.metadata->'nb_executed_target'->>'account_id')::uuid, 'tool', min(t.created_at)
FROM public.llm_conversation_tool_calls t
JOIN public.llm_conversations c ON c.id = t.conversation_id
WHERE t.metadata ? 'nb_executed_target'
  AND t.metadata->'nb_executed_target'->>'account_id' ~* '^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$'
GROUP BY t.conversation_id, (t.metadata->'nb_executed_target'->>'account_id')::uuid
ON CONFLICT DO NOTHING;

-- Register the per-tenant switch for picking several accounts in Ask Nubi
-- (#40496) so it appears on the Feature flags page. Registering does not turn
-- it on: with no feature_flag row it is off. It also needs the visibility rule
-- (FEATURE_CONVERSATION_TARGET_VISIBILITY_ENABLED) on llm-server.
INSERT INTO public.feature (value, display_name, description, category, polarity)
VALUES (
    'LLM_TENANT_CONVERSATIONS',
    'Pick several accounts in Ask Nubi',
    'Start a conversation on several accounts at once. Nubi starts on the picked accounts and asks before using another one. A conversation is hidden from anyone who cannot read every account it was given or used.',
    'assistant',
    'opt_in'
)
ON CONFLICT (value) DO NOTHING;

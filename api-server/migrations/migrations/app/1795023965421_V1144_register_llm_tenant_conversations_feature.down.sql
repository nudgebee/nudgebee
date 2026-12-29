DELETE FROM public.feature_flag WHERE feature_id = 'LLM_TENANT_CONVERSATIONS';
DELETE FROM public.feature WHERE value = 'LLM_TENANT_CONVERSATIONS';

DROP INDEX IF EXISTS public.idx_event_log_analysis_playbook_fold_source;
DROP INDEX IF EXISTS public.idx_event_log_analysis_playbook_fold_queue;
DELETE FROM public.event_log_analysis WHERE analysis_type = 'playbook_fold';

DELETE FROM public.llm_knowledgebases WHERE kb_type = 'alert_playbook';
ALTER TABLE public.llm_knowledgebases DROP CONSTRAINT IF EXISTS kb_type_check;
ALTER TABLE public.llm_knowledgebases
    ADD CONSTRAINT kb_type_check CHECK (kb_type IN ('manual', 'integration'));

-- Every table that references feature(value) is cleared first (FK), as in V1116.
DELETE FROM public.feature_flag WHERE feature_id = 'EVENT_ALERT_PLAYBOOK';
DELETE FROM public.billing_feature_mapping WHERE feature_id = 'EVENT_ALERT_PLAYBOOK';
DELETE FROM public.billing_plan_features WHERE feature_id = 'EVENT_ALERT_PLAYBOOK';
DELETE FROM public.feature WHERE value = 'EVENT_ALERT_PLAYBOOK';

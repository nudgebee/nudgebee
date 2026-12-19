DROP TABLE IF EXISTS public.event_similar_incidents;

-- Every table that references feature(value) is cleared first (FK), as in V1125.
DELETE FROM public.feature_flag WHERE feature_id = 'EVENT_SIMILAR_INCIDENTS';
DELETE FROM public.billing_feature_mapping WHERE feature_id = 'EVENT_SIMILAR_INCIDENTS';
DELETE FROM public.billing_plan_features WHERE feature_id = 'EVENT_SIMILAR_INCIDENTS';
DELETE FROM public.feature WHERE value = 'EVENT_SIMILAR_INCIDENTS';

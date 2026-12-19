-- Every table that references feature(value) is cleared first (FK), as in V1030.
DELETE FROM public.feature_flag WHERE feature_id = 'AI_READ_ONLY_MODE';
DELETE FROM public.billing_feature_mapping WHERE feature_id = 'AI_READ_ONLY_MODE';
DELETE FROM public.billing_plan_features WHERE feature_id = 'AI_READ_ONLY_MODE';
DELETE FROM public.feature WHERE value = 'AI_READ_ONLY_MODE';

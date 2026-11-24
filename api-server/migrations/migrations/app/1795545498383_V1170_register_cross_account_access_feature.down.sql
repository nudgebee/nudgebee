-- Every table that references feature(value) is cleared first (FK), as in V1079.
DELETE FROM public.feature_flag WHERE feature_id = 'CROSS_ACCOUNT_ACCESS';
DELETE FROM public.billing_feature_mapping WHERE feature_id = 'CROSS_ACCOUNT_ACCESS';
DELETE FROM public.billing_plan_features WHERE feature_id = 'CROSS_ACCOUNT_ACCESS';
DELETE FROM public.feature WHERE value = 'CROSS_ACCOUNT_ACCESS';

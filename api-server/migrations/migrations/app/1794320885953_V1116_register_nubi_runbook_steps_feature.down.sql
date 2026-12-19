-- Every table that references feature(value) is cleared first (FK), as in V1104.
DELETE FROM public.feature_flag WHERE feature_id = 'NUBI_RUNBOOK_STEPS';
DELETE FROM public.billing_feature_mapping WHERE feature_id = 'NUBI_RUNBOOK_STEPS';
DELETE FROM public.billing_plan_features WHERE feature_id = 'NUBI_RUNBOOK_STEPS';
DELETE FROM public.feature WHERE value = 'NUBI_RUNBOOK_STEPS';

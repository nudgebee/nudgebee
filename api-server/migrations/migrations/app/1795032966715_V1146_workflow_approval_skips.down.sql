DROP TABLE IF EXISTS public.workflow_approval_skips;
-- Every table that references feature(value) is cleared first (FK), as in V1079.
DELETE FROM public.feature_flag WHERE feature_id = 'AUTOMATION_STEP_RUNS_WITHOUT_APPROVAL';
DELETE FROM public.billing_feature_mapping WHERE feature_id = 'AUTOMATION_STEP_RUNS_WITHOUT_APPROVAL';
DELETE FROM public.billing_plan_features WHERE feature_id = 'AUTOMATION_STEP_RUNS_WITHOUT_APPROVAL';
DELETE FROM public.feature WHERE value = 'AUTOMATION_STEP_RUNS_WITHOUT_APPROVAL';

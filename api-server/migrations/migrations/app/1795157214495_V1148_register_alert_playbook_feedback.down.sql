-- Every table that references feature(value) is cleared first (FK), as in V1125.
DELETE FROM public.feature_flag WHERE feature_id = 'ALERT_PLAYBOOK_FEEDBACK';
DELETE FROM public.billing_feature_mapping WHERE feature_id = 'ALERT_PLAYBOOK_FEEDBACK';
DELETE FROM public.billing_plan_features WHERE feature_id = 'ALERT_PLAYBOOK_FEEDBACK';
DELETE FROM public.feature WHERE value = 'ALERT_PLAYBOOK_FEEDBACK';

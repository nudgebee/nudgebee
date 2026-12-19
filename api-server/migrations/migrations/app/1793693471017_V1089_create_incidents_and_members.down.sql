DELETE FROM public.feature_flag WHERE feature_id = 'INCIDENT_RECORD';
DELETE FROM public.feature WHERE value = 'INCIDENT_RECORD';
DROP TABLE IF EXISTS public.incident_members;
DROP TABLE IF EXISTS public.incidents;

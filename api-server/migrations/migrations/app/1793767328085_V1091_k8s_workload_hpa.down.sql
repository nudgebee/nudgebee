DROP FUNCTION IF EXISTS fn_k8s_workload_hpa_status(jsonb, timestamptz, jsonb);
ALTER TABLE public.k8s_workloads DROP COLUMN IF EXISTS created_at;
ALTER TABLE public.k8s_workloads DROP COLUMN IF EXISTS hpa;

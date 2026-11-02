-- cloud_resource_id is only the trailing column of k8s_workloads_pkey, so lookups by
-- tenant_id + cloud_resource_id can't use it. Pre-built CONCURRENTLY on live DBs; a
-- no-op there, a plain build anywhere it wasn't pre-applied.
CREATE INDEX IF NOT EXISTS idx_k8s_workloads_tenant_cloud_resource
    ON k8s_workloads (tenant_id, cloud_resource_id)
    WHERE is_active;

-- Indexes for the inactive cloud-resource cleanup guards (nb job cloud_resources_inactive).
-- Without them every cleanup batch seq-scans k8s_workloads, k8s_nodes and insight.
--
-- Large installs: build these out-of-band first with
--   CREATE INDEX CONCURRENTLY IF NOT EXISTS <same definition>;
-- so this file is a no-op there. Elsewhere the plain build takes a SHARE lock
-- (blocks writes, not reads) on each table for the length of one build;
-- k8s_workloads is the largest (seconds to about a minute on a multi-GB heap).
CREATE INDEX IF NOT EXISTS idx_k8s_workloads_cloud_resource_id ON k8s_workloads (cloud_resource_id);
CREATE INDEX IF NOT EXISTS idx_k8s_nodes_cloud_resource_id ON k8s_nodes (cloud_resource_id);
CREATE INDEX IF NOT EXISTS idx_insight_resource_id ON insight (resource_id) WHERE resource_id IS NOT NULL;

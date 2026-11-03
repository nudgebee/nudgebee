-- Drop indexes confirmed unused (idx_scan=0) on both dev (119d) and test
-- (222d), with no stats reset in either window. See NB-43163.

-- GIN index on knowledge_graph_edge.contributing_sources (jsonb). Added in
-- V742 to back the containment probe in impact.go's
-- accountHasFlowObservedEdges, but EXPLAIN ANALYZE on that exact query shows
-- the planner never picks it -- it drives off a different btree index and
-- filters contributing_sources row-by-row instead. 10-11GB for a table whose
-- jsonb arrays average 1.004 elements (max 3); costs GIN-maintenance on every
-- write to a table that saw 101.5M updates in 119 days.
DROP INDEX IF EXISTS public.idx_kg_edge_contributing_sources_gin;

-- Expression index on lower(subject_name). No code path wraps subject_name
-- in lower() -- string filters go through the dynamic query builder, which
-- emits ILIKE, and ILIKE cannot use a text_pattern_ops expression index.
DROP INDEX IF EXISTS public.idx_events_subject_name_lower;

-- GIN index on anomaly.insights (jsonb). insights is only ever written
-- wholesale and read back as an opaque blob; no @>/?/?| containment query
-- exists against it anywhere in the codebase.
DROP INDEX IF EXISTS public.idx_anomaly_insights;

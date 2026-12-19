-- Migration: Knowledge-graph flow-source claims
-- Version: V1094
-- Description: Per-resource schedule and backoff for the Azure data-plane
-- caller flow sources (azure-cosmos-dataplane and the services that follow,
-- #43473). A flow source is rebuilt for every tenant message, so state kept in
-- its memory never reaches the next hourly run; this table is what lets a
-- resource be queried once per interval and a failing one back off (1 h, 2 h,
-- ... 24 h).
--
-- resource_id is the lowercased ARM id of the queried resource, or
-- 'account:<cloud account id>' for an account-level backoff written when one
-- account's queries keep failing.
--
-- Locks: a new, empty table and its index; nothing else is touched.

CREATE TABLE IF NOT EXISTS public.knowledge_graph_flow_source_claims (
    tenant_id     uuid        NOT NULL,
    source        text        NOT NULL,
    resource_id   text        NOT NULL,
    next_run_at   timestamptz NOT NULL,
    failures      integer     NOT NULL DEFAULT 0,
    last_outcome  text        NOT NULL DEFAULT '',
    updated_at    timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (tenant_id, source, resource_id)
);

CREATE INDEX IF NOT EXISTS idx_kg_flow_source_claims_due
    ON public.knowledge_graph_flow_source_claims (tenant_id, source, next_run_at);

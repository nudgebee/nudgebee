-- Trigram index for the recommendation search box (#43351):
--   ... r.id IN (SELECT rs.id FROM recommendation rs
--                WHERE rs.account_object_id ILIKE '%<text>%' AND rs.tenant_id = ...
--                UNION
--                SELECT rs.id FROM cloud_resourses crs JOIN recommendation rs ...
--                WHERE crs.is_active = true AND crs.name ILIKE '%<text>%' ...)
-- (recommendationSearchColumn in api-server/services/query/recommendation_search.go)
--
-- The search used to OR account_object_id with the joined resource name, so
-- Postgres joined every recommendation in scope before testing either side:
-- 14.4s cold, 3.8s warm on dev's largest tenant (732k rows read). Each side is
-- now its own lookup. The resource-name side already has
-- idx_cloud_resourses_name_trgm (V868). This index is the other side; without
-- it the UNION still scans the tenant's recommendations for account_object_id.
--
-- NOT CONCURRENTLY: the migrations-lint gate rejects CONCURRENTLY outright, and
-- the fresh-DB smoke test runs each migration in a transaction. Per that gate's
-- instructions the index is pre-applied CONCURRENTLY by hand against each live
-- database *before* this merges, which makes the statement below a no-op there.
-- Where it does run (on-prem upgrades), it holds a SHARE lock on recommendation
-- for the build: recommendation writes (scans, status changes) wait until it
-- finishes. account_object_id is short text (a UUID, an image name or a
-- <ns>/<kind>/<name> path), so expect seconds per million rows; record the dev
-- CONCURRENTLY build time here when pre-applying.
--
-- NOT YET APPLIED ANYWHERE.
-- STILL REQUIRED BEFORE MERGE: dev, test, prod — run
--   CREATE INDEX CONCURRENTLY IF NOT EXISTS idx_recommendation_account_object_id_trgm
--       ON recommendation USING gin (account_object_id gin_trgm_ops);

CREATE EXTENSION IF NOT EXISTS pg_trgm;

CREATE INDEX IF NOT EXISTS idx_recommendation_account_object_id_trgm
    ON recommendation USING gin (account_object_id gin_trgm_ops);

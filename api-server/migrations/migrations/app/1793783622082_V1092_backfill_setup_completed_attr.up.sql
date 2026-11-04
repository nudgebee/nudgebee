-- Backfills tenant_attrs.setup_completed = 'true' for every tenant that
-- already exists as of this migration running. app/src/context/SetupGateContext.tsx
-- is switching its `locked` condition from "has a connected account" to
-- "has the tenant explicitly clicked Go to dashboard" (tracked by this
-- attribute, set via the existing tenant_attribute_upsert action) — without
-- this backfill, every tenant already using the product would get walled
-- back onto /setup on their next login the moment that change ships.
-- A tenant created after this migration runs starts with no row here, so it
-- correctly stays locked until it completes the real flow.
--
-- Single INSERT...SELECT, one transaction, no CONCURRENTLY and nothing to
-- build out-of-band: `tenant` is a small, slow-growing table (one row per
-- customer, not per account/resource), so this is a cheap, short lock on
-- tenant_attrs regardless of deployment size.
INSERT INTO tenant_attrs (name, value, tenant_id)
SELECT 'setup_completed', 'true', id
FROM tenant
ON CONFLICT ON CONSTRAINT tenant_attrs_tenant_id_name_key DO NOTHING;

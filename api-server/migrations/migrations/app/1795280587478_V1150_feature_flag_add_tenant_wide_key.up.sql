-- Step 1 of 2 for #44910. A tenant can hold only one feature_flag row per
-- feature (V545's feature_flag_tenant_id_feature_id_key counts account rows
-- too), so a flag set for one account can be set neither for another account
-- nor tenant-wide. This adds the unique index the tenant-wide row will rely on;
-- the license and entitlement syncs target it from this release. A later
-- migration drops the old constraint, once no running code still names it, so
-- old and new code both keep working while this rolls out.
--
-- Lock window: the index build locks feature_flag briefly; it holds one row
-- per flag a tenant or account has set (under 200 on dev).
CREATE UNIQUE INDEX IF NOT EXISTS feature_flag_tenant_wide_key
    ON public.feature_flag (tenant_id, feature_id) WHERE account_id IS NULL;

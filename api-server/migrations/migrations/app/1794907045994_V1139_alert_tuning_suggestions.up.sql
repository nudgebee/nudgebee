-- #44030: a change proposed from operator feedback on an alert (e.g. mute it after a
-- false-positive mark). Applying it runs an existing audited mechanism; old_value and
-- new_value keep what it replaced so revert restores it; who and when are in the audit
-- log. One row per origin and target:
-- reprocessing the same mark refreshes the row instead of adding one.
CREATE TABLE IF NOT EXISTS public.alert_tuning_suggestions (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant_id        UUID NOT NULL,
    account_id       UUID NOT NULL,
    origin           TEXT NOT NULL,
    origin_ref       TEXT NOT NULL,
    kind             TEXT NOT NULL,
    target           TEXT NOT NULL,
    title            TEXT NOT NULL,
    reason           TEXT,
    proposal         JSONB NOT NULL,
    backtest         JSONB,
    requires_confirm BOOLEAN NOT NULL DEFAULT FALSE,
    status           TEXT NOT NULL DEFAULT 'suggested'
                     CHECK (status IN ('suggested', 'applying', 'applied', 'reverting', 'reverted', 'failed')),
    old_value        JSONB,
    new_value        JSONB,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    UNIQUE (account_id, origin, origin_ref, kind, target)
);

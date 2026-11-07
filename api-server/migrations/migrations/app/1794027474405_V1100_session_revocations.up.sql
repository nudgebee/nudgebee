-- Session revocations (#43454). Logout used to record these only in the Redis
-- cache, so a Redis outage or wipe made revoked tokens valid again. Postgres is
-- now the only store. `key` is `user:<user_id>` (every token issued before
-- revoked_at) or `jti:<jti>` (that token only). Rows are useless after
-- expires_at and are deleted by later logouts.
CREATE TABLE IF NOT EXISTS public.session_revocations (
    key text PRIMARY KEY,
    revoked_at bigint NOT NULL,
    expires_at timestamptz NOT NULL
);

CREATE INDEX IF NOT EXISTS session_revocations_expires_at_idx
    ON public.session_revocations (expires_at);

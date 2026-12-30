-- #43341: end any session that sits idle inside an open transaction for 5
-- minutes, so a stray open transaction cannot hold a pooled connection, its
-- row locks and its snapshot indefinitely. Set on the database (as V961 does)
-- so it reaches every service on bundled, RDS and on-prem installs alike, but
-- not Temporal, which has its own databases. New sessions only.
-- 5min matches the PostgresLongRunningQuery alert; it is a backstop, not a
-- tuned value. A session that needs longer can opt out with
-- `SET idle_in_transaction_session_timeout = 0`.
DO $$
BEGIN
  EXECUTE format('ALTER DATABASE %I SET idle_in_transaction_session_timeout = %L', current_database(), '5min');
EXCEPTION WHEN insufficient_privilege THEN
  -- ALTER DATABASE needs its owner. This is a tuning setting: skip it, do not block the upgrade.
  RAISE NOTICE 'idle_in_transaction_session_timeout not set on database %: %', current_database(), SQLERRM;
END $$;

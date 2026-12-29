DO $$
BEGIN
  EXECUTE format('ALTER DATABASE %I SET random_page_cost = 1.5', current_database());
EXCEPTION WHEN insufficient_privilege THEN
  -- ALTER DATABASE needs its owner. This is a tuning setting: skip it, do not block the upgrade.
  RAISE NOTICE 'random_page_cost not set on database %: %', current_database(), SQLERRM;
END $$;

-- #44760: events.last_seen_at is when the alert's source last delivered it (first delivery, every repeat,
-- every re-detection by a scheduled job). Only InsertEvent and repeatDeliveryUpdateSQL write it; a metadata
-- edit or a triage write does not. A date-ranged event list uses it to keep showing an alert that started
-- before the range and is still being re-sent: such an alert keeps one row with created_at = its start.
--
-- Rows stored before this migration stay NULL until their next delivery, so a live alert reappears at its
-- next repeat and a stale one never does. No backfill.
--
-- The partial index covers only FIRING rows (a small share of events). Lock window: ADD COLUMN with no
-- default changes the catalog only; CREATE INDEX holds SHARE (blocks writes to events) while it scans the
-- table once — seconds on an on-prem install, far longer on the SaaS databases, where the index is built
-- out-of-band first with CREATE INDEX CONCURRENTLY IF NOT EXISTS (same name and definition), so this
-- statement is a no-op there. lock_timeout fails the migration rather than queue behind a long transaction.
SET LOCAL lock_timeout = '5s';

ALTER TABLE events ADD COLUMN IF NOT EXISTS last_seen_at timestamp;

CREATE INDEX IF NOT EXISTS events_firing_last_seen_idx ON events (tenant, last_seen_at) WHERE status = 'FIRING';

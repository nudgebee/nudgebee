DROP INDEX IF EXISTS events_firing_last_seen_idx;
ALTER TABLE events DROP COLUMN IF EXISTS last_seen_at;

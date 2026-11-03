-- Incident priority (#43220). Each member points at its highest-scored firing; the
-- incident's priority is read live from that event's score. A plain value, not a
-- foreign key, like group_head_event_id: retention purges events, and a member whose
-- event is gone simply has no priority. No backfill: the record is off by default.
ALTER TABLE public.incident_members ADD COLUMN IF NOT EXISTS peak_event_id uuid;

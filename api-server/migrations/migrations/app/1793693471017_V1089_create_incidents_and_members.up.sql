-- Incident record, first version (#43016). An incident follows its own lifecycle,
-- so it does not depend on same_incident links, which stay live for 15 minutes.
-- Nothing references events: retention purges events and their links, and the
-- incident keeps its title and member keys. group_head_event_id is a plain value
-- for the same reason. Rows are written only for tenants with INCIDENT_RECORD on.
CREATE TABLE IF NOT EXISTS public.incidents (
    id                  uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    tenant              uuid NOT NULL,
    cloud_account_id    uuid NOT NULL,
    status              text NOT NULL DEFAULT 'active'
                        CHECK (status IN ('active', 'quiet', 'recovered', 'closed', 'merged')),
    title               text NOT NULL,
    first_alert_name    text,
    first_subject       text,
    group_head_event_id uuid,
    started_at          timestamp NOT NULL,
    closed_at           timestamp,
    merged_into         uuid REFERENCES public.incidents (id) ON DELETE SET NULL,
    merge_reason        text,
    analysis            jsonb,
    -- One analysis run at a time, across processes. A request made during a run stays
    -- set and runs next. conversation id lets a later process resume a run, not repeat it.
    analysis_requested_at    timestamp,
    analysis_claimed_at      timestamp,
    analysis_run_id          uuid,
    analysis_conversation_id text,
    analysis_attempts        integer NOT NULL DEFAULT 0,
    created_at          timestamp NOT NULL DEFAULT now(),
    updated_at          timestamp NOT NULL DEFAULT now()
);

-- Runs started for this incident in total. Unlike attempts, nothing resets it.
ALTER TABLE public.incidents ADD COLUMN IF NOT EXISTS analysis_runs integer NOT NULL DEFAULT 0;

-- A live group has at most one open incident, which also makes redelivery safe.
CREATE UNIQUE INDEX IF NOT EXISTS incidents_open_group_head_key
    ON public.incidents (cloud_account_id, group_head_event_id)
    WHERE group_head_event_id IS NOT NULL AND status NOT IN ('closed', 'merged');

CREATE INDEX IF NOT EXISTS incidents_account_started_idx
    ON public.incidents (cloud_account_id, started_at DESC);

-- The analysis pickup scans only requested incidents.
CREATE INDEX IF NOT EXISTS incidents_analysis_requested_idx
    ON public.incidents (analysis_requested_at)
    WHERE analysis_requested_at IS NOT NULL;

-- The sweep scans only open incidents.
CREATE INDEX IF NOT EXISTS incidents_open_status_idx
    ON public.incidents (status)
    WHERE status NOT IN ('closed', 'merged');

-- One row per alert + workload, however many times it fires. last_seen_at is when
-- a firing was received and drives the quiet clock. last_started_at is the newest
-- event start, and the count rises only past it, so redelivery cannot double count.
-- is_open mirrors the incident so the unique rule below can be a partial index.
CREATE TABLE IF NOT EXISTS public.incident_members (
    id               uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    incident_id      uuid NOT NULL REFERENCES public.incidents (id) ON DELETE CASCADE,
    cloud_account_id uuid NOT NULL,
    member_key       text NOT NULL,
    alert_name       text,
    title            text,
    subject          text,
    is_chronic       boolean NOT NULL DEFAULT false,
    is_open          boolean NOT NULL DEFAULT true,
    -- The incident this row was in before a merge moved it, so a merge can be undone.
    merged_from_incident_id uuid,
    firing_count     integer NOT NULL DEFAULT 1,
    first_seen_at    timestamp NOT NULL,
    last_seen_at     timestamp NOT NULL,
    last_started_at  timestamp NOT NULL
);

-- One member key belongs to one open incident in an account.
CREATE UNIQUE INDEX IF NOT EXISTS incident_members_open_key
    ON public.incident_members (cloud_account_id, member_key)
    WHERE is_open;

CREATE INDEX IF NOT EXISTS incident_members_incident_idx
    ON public.incident_members (incident_id);

-- A late report also finds its alert in an incident that closed a few hours ago.
CREATE INDEX IF NOT EXISTS incident_members_key_idx
    ON public.incident_members (cloud_account_id, member_key);

-- Registering does NOT enable it. Tenant-wide, via Settings > Tenant Settings > Feature Flags.
INSERT INTO public.feature (value, display_name, category, polarity, description)
VALUES (
    'INCIDENT_RECORD',
    'Incidents tab',
    'events',
    'opt_in',
    'Shows each real problem as one incident in a new Incidents tab. Off keeps today''s screens only. Triage Inbox and All Events do not change either way.'
)
ON CONFLICT (value) DO UPDATE SET
    display_name = EXCLUDED.display_name,
    category     = EXCLUDED.category,
    polarity     = EXCLUDED.polarity,
    description  = EXCLUDED.description;

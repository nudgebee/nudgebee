-- One row per scheduled report send (and per manual "send now"), so an hourly
-- dispatcher sends each report once per tenant per day and can catch up a
-- missed run. A row whose sent_at is still empty is a claim in progress.
-- The table is new and small, so the index builds and the pre-fill below hold
-- their locks for well under a second.
CREATE TABLE IF NOT EXISTS public.report_dispatch_log (
    id          uuid NOT NULL DEFAULT gen_random_uuid(),
    tenant_id   uuid NOT NULL REFERENCES public.tenant(id) ON DELETE CASCADE,
    report      text NOT NULL,
    report_date date NOT NULL,
    kind        text NOT NULL CHECK (kind IN ('scheduled', 'manual')),
    created_at  timestamptz NOT NULL DEFAULT now(),
    sent_at     timestamptz,
    outcome     text,
    created_by  uuid REFERENCES public.users(id) ON DELETE SET NULL,
    PRIMARY KEY (id)
);

CREATE UNIQUE INDEX IF NOT EXISTS report_dispatch_log_scheduled_key
    ON public.report_dispatch_log (tenant_id, report, report_date) WHERE kind = 'scheduled';

CREATE INDEX IF NOT EXISTS report_dispatch_log_manual_recent
    ON public.report_dispatch_log (tenant_id, created_at) WHERE kind = 'manual';

-- The daily emails went out at 05:00 UTC from the old once-a-day run, which
-- kept no record. Applied after that hour, mark today's sends done so the
-- first hourly dispatch does not send them a second time.
INSERT INTO public.report_dispatch_log (tenant_id, report, report_date, kind, sent_at, outcome)
SELECT t.id, r.report, (now() AT TIME ZONE 'UTC')::date, 'scheduled', now(), 'sent by the previous daily run'
FROM public.tenant t
CROSS JOIN (VALUES ('daily_highlights'), ('daily_agent_status'), ('daily_events_summary')) AS r(report)
WHERE extract(hour FROM now() AT TIME ZONE 'UTC') >= 5
ON CONFLICT (tenant_id, report, report_date) WHERE kind = 'scheduled' DO NOTHING;

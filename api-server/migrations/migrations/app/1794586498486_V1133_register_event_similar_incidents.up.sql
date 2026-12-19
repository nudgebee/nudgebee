-- Similar past incidents (#42424): below a completed root-cause report, the reader can ask for past incidents in the
-- same account that had the same cause.
--
-- 1. Registers EVENT_SIMILAR_INCIDENTS; registering does NOT enable it. Per account (an account row wins over the
--    tenant row), via feature_flag. No row means the block is not shown and nothing is computed.
INSERT INTO public.feature (value, display_name, category, polarity, description)
VALUES (
    'EVENT_SIMILAR_INCIDENTS',
    'Similar past incidents (trial)',
    'events',
    'opt_in',
    'Below a completed root-cause report, finds up to three past incidents in the same account that had the same cause, with their date, cause, fix and a link. Runs only when someone clicks the button, and is cached per event. Off means the button is not shown.'
)
ON CONFLICT (value) DO UPDATE SET
    display_name = EXCLUDED.display_name,
    category     = EXCLUDED.category,
    polarity     = EXCLUDED.polarity,
    description  = EXCLUDED.description;

-- 2. One row per event: the last search for it, judged against the investigation in analysis_id. status is
--    running | done | failed. A refresh keeps the previous result and computed_at until it finishes, so a failed
--    refresh still shows the earlier answer. Event retention removes rows through the cascade on the primary key.
--
--    Lock window: the foreign key takes a brief SHARE ROW EXCLUSIVE lock on events; the new table is empty, so no
--    scan or validation runs while it is held.
CREATE TABLE IF NOT EXISTS public.event_similar_incidents (
    event_id         uuid PRIMARY KEY REFERENCES public.events (id) ON DELETE CASCADE,
    cloud_account_id uuid NOT NULL,
    analysis_id      uuid NOT NULL,
    status           text NOT NULL,
    status_reason    text,
    started_at       timestamptz NOT NULL DEFAULT now(),
    computed_at      timestamptz,
    result           jsonb
);

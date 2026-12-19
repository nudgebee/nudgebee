-- Registers AI_READ_ONLY_MODE; registering does NOT enable it.
-- Tenant-wide: only the tenant row (account_id IS NULL) enables it, via Settings > Tenant Settings > Feature Flags.
INSERT INTO public.feature (value, display_name, category, polarity, description)
VALUES (
    'AI_READ_ONLY_MODE',
    'Nubi is read-only',
    'assistant',
    'opt_in',
    'Nubi, automations and Remediation Run can look things up but never change anything: every change is refused on the spot, with no approval asked and no earlier approval honoured. Messages (Slack, email) still go out. Off means changes ask for approval as today.'
)
ON CONFLICT (value) DO UPDATE SET
    display_name = EXCLUDED.display_name,
    category     = EXCLUDED.category,
    polarity     = EXCLUDED.polarity,
    description  = EXCLUDED.description;

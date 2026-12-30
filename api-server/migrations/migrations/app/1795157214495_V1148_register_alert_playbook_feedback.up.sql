-- Feedback into alert playbooks: a person's thumbs-down on an investigation, with what they wrote, can mark a finding
-- of the alert's playbook as confirmed or rejected by a person. Registering does NOT enable it. Per account (an account
-- row wins over the tenant row), via feature_flag, and only where EVENT_ALERT_PLAYBOOK is also on.
INSERT INTO public.feature (value, display_name, category, polarity, description)
VALUES (
    'ALERT_PLAYBOOK_FEEDBACK',
    'Alert playbooks learn from feedback (trial)',
    'events',
    'opt_in',
    'When a person says an investigation was not helpful and writes why, the alert''s playbook records which of its findings they confirmed or rejected, quoted and dated, and the next investigation of the alert is told. Feedback never adds a finding by itself. Needs Alert playbooks on. Off means feedback is saved as before and not used.'
)
ON CONFLICT (value) DO UPDATE SET
    display_name = EXCLUDED.display_name,
    category     = EXCLUDED.category,
    polarity     = EXCLUDED.polarity,
    description  = EXCLUDED.description;

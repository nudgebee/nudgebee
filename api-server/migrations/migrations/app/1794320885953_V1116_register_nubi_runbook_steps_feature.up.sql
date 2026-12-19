-- Registers NUBI_RUNBOOK_STEPS; registering does NOT enable it.
-- Per account (an account row wins over the tenant row), via the feature_flag table. Off by default:
-- no row means the runbook-steps text is left out of the prompts, exactly as before the feature.
INSERT INTO public.feature (value, display_name, category, polarity, description)
VALUES (
    'NUBI_RUNBOOK_STEPS',
    'Runbook steps in Nubi answers',
    'assistant',
    'opt_in',
    'When an investigation or chat answer follows a runbook or SOP from the knowledge base, it lists each runbook step as done or skipped and ends with an Escalation rule line. Off means answers are as before.'
)
ON CONFLICT (value) DO UPDATE SET
    display_name = EXCLUDED.display_name,
    category     = EXCLUDED.category,
    polarity     = EXCLUDED.polarity,
    description  = EXCLUDED.description;

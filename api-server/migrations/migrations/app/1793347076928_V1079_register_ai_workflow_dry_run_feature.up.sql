-- Registers AI_WORKFLOW_DRY_RUN (#42752); registering does NOT enable it.
-- Tenant-wide: only the tenant row (account_id IS NULL) enables it, via Settings > Tenant Settings > Feature Flags.
INSERT INTO public.feature (value, display_name, category, polarity, description)
VALUES (
    'AI_WORKFLOW_DRY_RUN',
    'Nubi can dry-run automations',
    'assistant',
    'opt_in',
    'Lets Nubi and the automation builder dry-run an automation, after the user approves. A dry run executes most steps for real: Kubernetes and cloud commands apply, messages send, scripts and HTTP calls run. Off means Nubi cannot dry-run; people can still dry-run from the automation editor.'
)
ON CONFLICT (value) DO UPDATE SET
    display_name = EXCLUDED.display_name,
    category     = EXCLUDED.category,
    polarity     = EXCLUDED.polarity,
    description  = EXCLUDED.description;

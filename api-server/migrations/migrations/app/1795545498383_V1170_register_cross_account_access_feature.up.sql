-- Registers CROSS_ACCOUNT_ACCESS, on by default. A tenant-wide 'disabled' row keeps Nubi's
-- investigations and automatic knowledge-graph links on the account they started from.
INSERT INTO public.feature (value, display_name, category, polarity, description)
VALUES (
    'CROSS_ACCOUNT_ACCESS',
    'Cross-account access',
    'access',
    'default_on',
    'Lets Nubi''s investigations and Nudgebee''s automatic knowledge-graph links reach across your accounts: Nubi running commands, following events, using memory and integrations on another account, and knowledge-graph links between accounts. Turn it off when your accounts belong to different companies so Nubi''s investigations and automatic knowledge-graph links stay on the account they started from. Views and rules where you pick the accounts yourself are not affected.'
)
ON CONFLICT (value) DO UPDATE SET
    display_name = EXCLUDED.display_name,
    category     = EXCLUDED.category,
    polarity     = EXCLUDED.polarity,
    description  = EXCLUDED.description;

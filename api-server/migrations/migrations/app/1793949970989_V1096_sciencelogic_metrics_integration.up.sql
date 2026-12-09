-- Register the ScienceLogic SL1 (Skylar One) metrics integration (#42963). It holds
-- the credentials Nudgebee uses to read SL1 performance data; alerts arrive
-- separately through sciencelogic_webhook.
INSERT INTO integration_types(name, category, description) VALUES
  ('sciencelogic', 'metrics', 'ScienceLogic SL1')
ON CONFLICT (name) DO NOTHING;

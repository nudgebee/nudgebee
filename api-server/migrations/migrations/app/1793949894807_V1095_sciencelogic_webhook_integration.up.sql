-- Register the ScienceLogic SL1 (Skylar One) webhook (#42963): SL1 Run Book Snippet
-- actions post one body per event; events and rules are stored under source
-- sciencelogic_webhook.
INSERT INTO integration_types(name, category, description) VALUES
  ('sciencelogic_webhook', 'incident_webhook', 'ScienceLogic SL1 Webhook')
ON CONFLICT (name) DO NOTHING;

INSERT INTO event_source(value) VALUES ('sciencelogic_webhook') ON CONFLICT DO NOTHING;

INSERT INTO event_rule_source(value) VALUES ('sciencelogic_webhook') ON CONFLICT DO NOTHING;

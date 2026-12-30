-- Register the Site24x7 webhook (#44943): Site24x7's own Webhook integration posts
-- one body per monitor status change; events and rules are stored under source
-- site24x7_webhook.
INSERT INTO integration_types(name, category, description) VALUES
  ('site24x7_webhook', 'incident_webhook', 'Site24x7 Webhook')
ON CONFLICT (name) DO NOTHING;

INSERT INTO event_source(value) VALUES ('site24x7_webhook') ON CONFLICT DO NOTHING;

INSERT INTO event_rule_source(value) VALUES ('site24x7_webhook') ON CONFLICT DO NOTHING;

-- Register the Splunk Observability Cloud webhook (#41425): SignalFx detector
-- notifications; events and rules are stored under source splunk_observability_webhook.
--
-- Deliberately a separate row from splunk_webhook, for the reason V934 split
-- splunk_enterprise from splunk_observability_platform: splunk_webhook is Splunk
-- Enterprise saved-search alerts, a different product with a different payload. The
-- integration's token picks the parser, so the two must be distinct types.
INSERT INTO integration_types(name, category, description) VALUES
  ('splunk_observability_webhook', 'incident_webhook', 'Splunk Observability Cloud Webhook')
ON CONFLICT (name) DO NOTHING;

INSERT INTO event_source(value) VALUES ('splunk_observability_webhook') ON CONFLICT DO NOTHING;

INSERT INTO event_rule_source(value) VALUES ('splunk_observability_webhook') ON CONFLICT DO NOTHING;

-- Register the Site24x7 connection (#44944): a Zoho Self Client that reads a
-- Site24x7 account's monitor data for the evidence on Site24x7 alerts, and later
-- serves metrics and logs. Alerts arrive separately through site24x7_webhook.
INSERT INTO integration_types(name, category, description) VALUES
  ('site24x7', 'observability_platform', 'Site24x7')
ON CONFLICT (name) DO NOTHING;

DELETE FROM event_rule_source WHERE value = 'site24x7_webhook';
DELETE FROM event_source WHERE value = 'site24x7_webhook';
DELETE FROM integration_types WHERE name = 'site24x7_webhook';

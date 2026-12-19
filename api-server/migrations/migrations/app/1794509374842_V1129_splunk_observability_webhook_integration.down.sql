DELETE FROM event_rule_source WHERE value = 'splunk_observability_webhook';
DELETE FROM event_source WHERE value = 'splunk_observability_webhook';
DELETE FROM integration_types WHERE name = 'splunk_observability_webhook';

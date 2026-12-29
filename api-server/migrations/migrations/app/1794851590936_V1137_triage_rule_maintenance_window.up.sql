-- Maintenance window triage rules (#44131). A rule of type 'maintenance_window'
-- carries a weekly schedule; an alert that matches and fires inside a window is
-- triaged P3 ("expected"). The schedule lives only on this rule type.
ALTER TABLE event_triage_rules ADD COLUMN IF NOT EXISTS schedule jsonb;

ALTER TABLE event_triage_rules DROP CONSTRAINT IF EXISTS event_triage_rules_rule_type_check;
ALTER TABLE event_triage_rules
    ADD CONSTRAINT event_triage_rules_rule_type_check
    CHECK (rule_type IN ('suppression', 'scoring', 'classification', 'priority_pin', 'maintenance_window'));

ALTER TABLE event_triage_rules DROP CONSTRAINT IF EXISTS event_triage_rules_schedule_type_check;
ALTER TABLE event_triage_rules
    ADD CONSTRAINT event_triage_rules_schedule_type_check
    CHECK ((rule_type = 'maintenance_window') = (schedule IS NOT NULL));

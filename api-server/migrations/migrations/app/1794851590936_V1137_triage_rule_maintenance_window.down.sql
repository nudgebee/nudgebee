-- An older build does not know 'maintenance_window'; its preview and
-- apply-to-existing paths would treat such a rule as a suppression. Remove
-- them before restoring the old type list.
ALTER TABLE event_triage_rules DROP CONSTRAINT IF EXISTS event_triage_rules_schedule_type_check;
DELETE FROM event_triage_rules WHERE rule_type = 'maintenance_window';

ALTER TABLE event_triage_rules DROP CONSTRAINT IF EXISTS event_triage_rules_rule_type_check;
ALTER TABLE event_triage_rules
    ADD CONSTRAINT event_triage_rules_rule_type_check
    CHECK (rule_type IN ('suppression', 'scoring', 'classification', 'priority_pin'));

ALTER TABLE event_triage_rules DROP COLUMN IF EXISTS schedule;

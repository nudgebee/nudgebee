-- V1142 down: restore the V630 FKs (no ON DELETE clause).

ALTER TABLE event_bulk_operations
    DROP CONSTRAINT IF EXISTS event_bulk_operations_rule_id_fkey;
ALTER TABLE event_bulk_operations
    ADD CONSTRAINT event_bulk_operations_rule_id_fkey
    FOREIGN KEY (rule_id) REFERENCES event_triage_rules(id);

ALTER TABLE event_triage_rules
    DROP CONSTRAINT IF EXISTS event_triage_rules_override_rule_id_fkey;
ALTER TABLE event_triage_rules
    ADD CONSTRAINT event_triage_rules_override_rule_id_fkey
    FOREIGN KEY (override_rule_id) REFERENCES event_triage_rules(id);

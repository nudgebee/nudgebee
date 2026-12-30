-- V1142: let a triage rule be hard-deleted once something references it (#44581).
--
-- V630 declared two FKs to event_triage_rules(id) with no ON DELETE clause, so
-- deleting a rule that a bulk operation (apply-to-existing classification) or
-- another rule's override points at failed with 23503. Switch both to
-- ON DELETE SET NULL, matching event_classification.rule_id (V639): the
-- bulk-operation history and the overriding rule survive with no rule linked.
--
-- Lock window: re-adding each FK validates existing rows while holding
-- SHARE ROW EXCLUSIVE on event_bulk_operations / event_triage_rules. Both tables
-- are small (rules per account, one bulk op per apply-to-existing), so this is
-- sub-second.

ALTER TABLE event_bulk_operations
    DROP CONSTRAINT IF EXISTS event_bulk_operations_rule_id_fkey;
ALTER TABLE event_bulk_operations
    ADD CONSTRAINT event_bulk_operations_rule_id_fkey
    FOREIGN KEY (rule_id) REFERENCES event_triage_rules(id) ON DELETE SET NULL;

ALTER TABLE event_triage_rules
    DROP CONSTRAINT IF EXISTS event_triage_rules_override_rule_id_fkey;
ALTER TABLE event_triage_rules
    ADD CONSTRAINT event_triage_rules_override_rule_id_fkey
    FOREIGN KEY (override_rule_id) REFERENCES event_triage_rules(id) ON DELETE SET NULL;
